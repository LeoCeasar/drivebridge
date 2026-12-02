package markdown

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// PlanUnchangedRange handles an otherwise ambiguous edit against a checkpoint
// whose revision and native body are unchanged. It emits one inclusive range of
// ordinary top-level blocks.
func (c *Codec) PlanUnchangedRange(desired []byte, baseline, current model.DocView) (model.MergeResult, error) {
	refused := model.MergeResult{Markdown: bytes.Clone(desired), ConflictReason: "ambiguous_mapping"}
	if current.Revision == "" || baseline.Revision != current.Revision ||
		baseline.ProjectionVersion != current.ProjectionVersion ||
		!bytes.Equal(baseline.XML, current.XML) || !bytes.Equal(baseline.ReferenceMap, current.ReferenceMap) {
		return refused, nil
	}
	fresh, err := c.decodeCheckpoint(current)
	if err != nil || !sameProjection(fresh, current) || !sameProjection(fresh, baseline) {
		return refused, nil
	}
	normalized, target, err := c.overwriteProjection(desired)
	if err != nil {
		return refused, nil
	}
	old, err := c.projectedDocumentAtoms(current.Markdown)
	if err != nil || len(old) != len(fresh.Blocks) {
		return refused, nil
	}

	// Determine both exact common edges independently. When repeated atoms
	// overlap in the shorter body, preserve only the portion of each edge that
	// could not instead have matched the opposite edge.
	shorter := min(len(old), len(target))
	var prefix, suffix int
	equals := func(i, j int) bool {
		native := fresh.Blocks[i]
		return sameProjectedAtom(old[i], target[j], current.Markdown, normalized, native.Opaque || native.Readable)
	}
	for prefix < shorter && equals(prefix, prefix) {
		prefix++
	}
	if prefix == len(old) && prefix == len(target) {
		return refused, nil
	}
	for suffix < shorter && equals(len(old)-1-suffix, len(target)-1-suffix) {
		suffix++
	}
	first := min(prefix, shorter-suffix)
	remaining := min(suffix, shorter-prefix)
	last := len(old) - remaining
	targetEnd := len(target) - remaining
	if first >= last || first >= targetEnd || rangeCrossesUnchangedAnchor(old, target, first, last, targetEnd) {
		return refused, nil
	}

	var replacement strings.Builder
	for _, a := range target[first:targetEnd] {
		if a.Readable || a.Opaque || a.parent != "" {
			return refused, nil
		}
		replacement.WriteString(a.xml)
	}
	startID := fresh.Blocks[first].RemoteID
	endID := fresh.Blocks[last-1].RemoteID
	op := model.Operation{Kind: model.OperationBlockReplaceRange, BlockID: startID}
	p := model.OperationPayload{EndBlockID: endID, XML: replacement.String()}
	start, end, wanted, ok := nativeRange(current, op, p)
	if !ok || len(wanted) != targetEnd-first {
		return refused, nil
	}
	roots, err := parseXML(current.XML[start:end])
	if err != nil || len(roots) != last-first {
		return refused, nil
	}
	for i, n := range roots {
		b := fresh.Blocks[first+i]
		if b.Opaque || b.Readable || b.ParentID != "" || b.RemoteID != n.attr("id") || !bytes.Equal(b.RawXML, n.raw) {
			return refused, nil
		}
	}

	predicted := current
	predicted.XML = spliceRange(current.XML, start, end, []byte(p.XML))
	predicted, err = c.decodeCheckpoint(predicted)
	if err != nil || !c.matchesTargetProjection(normalized, target, predicted) {
		return refused, nil
	}
	p.BeforeHash = digest(string(current.XML[start:end]))
	p.AfterHash = digest(string(predicted.Markdown))
	p.ContextHash = rangeContextHash(current, op, p)
	return model.MergeResult{
		Markdown:   bytes.Clone(desired),
		Operations: []model.Operation{operation(op.Kind, startID, "", p)},
	}, nil
}

func rangeCrossesUnchangedAnchor(old, target []atom, first, last, targetEnd int) bool {
	oldCounts, targetCounts := map[string]int{}, map[string]int{}
	oldSpan := map[string]bool{}
	for _, a := range old {
		oldCounts[a.Hash]++
	}
	for _, a := range target {
		targetCounts[a.Hash]++
	}
	for _, a := range old[first:last] {
		oldSpan[a.Hash] = true
	}
	for _, a := range target[first:targetEnd] {
		if oldCounts[a.Hash] == 1 && targetCounts[a.Hash] == 1 && oldSpan[a.Hash] {
			return true
		}
	}
	return false
}

func (c *Codec) decodeCheckpoint(view model.DocView) (model.DocView, error) {
	return c.DecodeWithOptions(view.XML, view.Revision, Options{
		ProjectionVersion: view.ProjectionVersion, SourceURL: view.SourceURL, ReferenceMap: view.ReferenceMap,
	})
}

func sameProjection(fresh, observed model.DocView) bool {
	return fresh.ProjectionVersion == observed.ProjectionVersion &&
		bytes.Equal(fresh.Markdown, observed.Markdown) &&
		reflect.DeepEqual(fresh.Blocks, observed.Blocks) &&
		reflect.DeepEqual(fresh.Assets, observed.Assets)
}

func spliceRange(source []byte, start, end int, body []byte) []byte {
	out := make([]byte, 0, len(source)-(end-start)+len(body))
	out = append(out, source[:start]...)
	out = append(out, body...)
	return append(out, source[end:]...)
}

// nativeRange locates both IDs among the native roots and independently
// validates what may be removed and what the generated XML may introduce.
func nativeRange(before model.DocView, op model.Operation, p model.OperationPayload) (start, end int, wanted []*xnode, ok bool) {
	if op.Kind != model.OperationBlockReplaceRange || op.AfterBlockID != "" ||
		op.BlockID == "" || p.EndBlockID == "" || p.ExplicitResolution || p.CreateListLoss != nil || p.XML == "" {
		return 0, 0, nil, false
	}
	roots, err := parseXML(before.XML)
	if err != nil {
		return 0, 0, nil, false
	}
	first, last := -1, -1
	for i, n := range roots {
		switch id := n.attr("id"); {
		case id == op.BlockID:
			first = i
			if id == p.EndBlockID {
				last = i
			}
		case id == p.EndBlockID:
			last = i
		}
	}
	if first < 0 || last < first {
		return 0, 0, nil, false
	}
	for _, n := range roots[first : last+1] {
		if n.attr("id") == "" || !ordinaryRangeNode(n) {
			return 0, 0, nil, false
		}
	}
	wanted, err = parseXML([]byte(p.XML))
	if err != nil || len(wanted) == 0 {
		return 0, 0, nil, false
	}
	for _, n := range wanted {
		if n.attr("id") != "" || !ordinaryRangeNode(n) {
			return 0, 0, nil, false
		}
	}
	return roots[first].start, roots[last].end, wanted, true
}

func ordinaryRangeNode(n *xnode) bool {
	switch n.tag {
	case "p", "h1", "h2", "h3", "h4", "h5", "h6", "hr":
		if !n.allowed() {
			return false
		}
	case "pre":
		if !n.allowed("lang") || isYAMLFrontMatterNode(n) {
			return false
		}
	default:
		return false
	}
	if _, err := xmlMarkdown(n); err != nil {
		return false
	}
	var hasNestedID func(*xnode) bool
	hasNestedID = func(v *xnode) bool {
		for _, child := range v.kids {
			if child.attr("id") != "" || hasNestedID(child) {
				return true
			}
		}
		return false
	}
	return !hasNestedID(n)
}

func rangeContextHash(before model.DocView, op model.Operation, p model.OperationPayload) string {
	parts, _ := json.Marshal([]string{operationSnapshotHash(before), string(before.ReferenceMap), before.SourceURL,
		op.Kind, op.BlockID, p.EndBlockID, p.XML, p.BeforeHash, p.AfterHash})
	return digest("block-range-v1\x00" + string(parts))
}

func provedNativeRange(before model.DocView, op model.Operation, p model.OperationPayload) (int, int, []*xnode, bool) {
	if before.Revision == "" || p.ContextHash == "" || p.ContextHash != rangeContextHash(before, op, p) || p.AfterHash == "" {
		return 0, 0, nil, false
	}
	start, end, wanted, ok := nativeRange(before, op, p)
	if !ok || p.BeforeHash != digest(string(before.XML[start:end])) {
		return 0, 0, nil, false
	}
	return start, end, wanted, true
}

func (c *Codec) verifyRange(before, after model.DocView, op model.Operation, p model.OperationPayload) error {
	start, end, wanted, valid := provedNativeRange(before, op, p)
	if !valid || after.Revision == "" || after.Revision == before.Revision ||
		before.ProjectionVersion != after.ProjectionVersion || !bytes.Equal(before.ReferenceMap, after.ReferenceMap) {
		return model.ErrUnknownResult
	}
	prefix, suffix := before.XML[:start], before.XML[end:]
	actualEnd := len(after.XML) - len(suffix)
	if actualEnd <= len(prefix) || !bytes.HasPrefix(after.XML, prefix) || !bytes.HasSuffix(after.XML, suffix) {
		return model.ErrUnknownResult
	}
	actual, err := parseXML(after.XML[len(prefix):actualEnd])
	if err != nil || len(actual) != len(wanted) {
		return model.ErrUnknownResult
	}
	for i, n := range actual {
		if n.attr("id") == "" || !ordinaryRangeNode(n) || opaqueSemantic(n) != opaqueSemantic(wanted[i]) {
			return model.ErrUnknownResult
		}
	}
	// Decode the full document, so duplicated IDs anywhere in the body and a
	// projected effect different from the verified intent both fail readback.
	fresh, err := c.decodeCheckpoint(after)
	if err != nil || !sameProjection(fresh, after) || digest(string(fresh.Markdown)) != p.AfterHash {
		return model.ErrUnknownResult
	}
	return nil
}
