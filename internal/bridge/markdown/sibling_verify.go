package markdown

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"slices"
	"strconv"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

func (c *Codec) MatchesCompiledTarget(desired []byte, observed model.DocView) bool {
	normalized, err := c.Normalize(desired)
	return err == nil && c.matchesPreflightProjection(normalized, observed)
}

// VerifyCompiledStep independently checks the effect of the journaled mutation
// and the complete untouched XML. A missing or partial effect is inconclusive.
func (c *Codec) VerifyCompiledStep(before, after model.DocView, op model.Operation) error {
	return c.VerifyCompiledStepWithMedia(before, after, op, nil)
}

// VerifyCompiledStepWithMedia also checks each newly inserted resource through
// the caller's matching evidence, normally its pinned uploaded digest.
func (c *Codec) VerifyCompiledStepWithMedia(before, after model.DocView, op model.Operation, match func(wanted, returned string) bool) error {
	if before.Revision == "" || after.Revision == "" || before.Revision == after.Revision ||
		before.ProjectionVersion != after.ProjectionVersion || !bytes.Equal(before.ReferenceMap, after.ReferenceMap) {
		return model.ErrUnknownResult
	}
	var payload model.OperationPayload
	if json.Unmarshal(op.Payload, &payload) != nil {
		return model.ErrUnknownResult
	}
	if op.Kind == model.OperationBlockUpdateTextBatch {
		beforeRevision, beforeErr := strconv.ParseUint(before.Revision, 10, 64)
		afterRevision, afterErr := strconv.ParseUint(after.Revision, 10, 64)
		if !validCompiledTextOp(op, payload) || beforeErr != nil || afterErr != nil || afterRevision <= beforeRevision || afterRevision-beforeRevision != 1 {
			return model.ErrUnknownResult
		}
		expected, ok := compiledTextXML(before.XML, payload.DocTextEdits, false)
		if !ok {
			return model.ErrUnknownResult
		}
		observed, ok := compiledTextXML(after.XML, payload.DocTextEdits, true)
		if !ok || !bytes.Equal(expected, observed) {
			return model.ErrUnknownResult
		}
		return nil
	}
	splice, ok := locateCompiledSplice(before.XML, op, payload)
	if !ok {
		return model.ErrUnknownResult
	}
	prefix, suffix := before.XML[:splice.start], before.XML[splice.end:]
	end := len(after.XML) - len(suffix)
	if end < len(prefix) || !bytes.HasPrefix(after.XML, prefix) || !bytes.HasSuffix(after.XML, suffix) {
		return model.ErrUnknownResult
	}
	if _, err := parseXML(after.XML); err != nil {
		return model.ErrUnknownResult
	}
	actual, err := parseXML(after.XML[len(prefix):end])
	if err != nil || len(actual) != len(splice.wanted) {
		return model.ErrUnknownResult
	}
	for i, node := range actual {
		if id := node.attr("id"); id == "" || splice.ids[id] {
			return model.ErrUnknownResult
		}
		wanted := splice.wanted[i]
		if wanted.tag == "img" {
			if match == nil || node.attr("src") == "" || VerifyDocumentMedia(wanted.raw, node.raw, match) != nil {
				return model.ErrUnknownResult
			}
			continue
		}
		if !ordinaryRangeNode(node) || opaqueSemantic(node) != opaqueSemantic(wanted) {
			return model.ErrUnknownResult
		}
	}
	return nil
}

func (c *Codec) preflightSiblingEdits(target, boundXML []byte, before model.DocView, ops []model.Operation) bool {
	allocate, err := preflightIDs(before.XML)
	if err != nil {
		return false
	}
	body := before.XML
	for _, op := range ops {
		var p model.OperationPayload
		if json.Unmarshal(op.Payload, &p) != nil {
			return false
		}
		if op.Kind == model.OperationBlockUpdateTextBatch {
			var ok bool
			body, ok = compiledTextXML(body, p.DocTextEdits, false)
			if !ok {
				return false
			}
			continue
		}
		splice, ok := locateCompiledSplice(body, op, p)
		if !ok {
			return false
		}
		var replacement strings.Builder
		for _, node := range splice.wanted {
			allocKind := node.tag
			if node.tag == "img" {
				allocKind = "p" // Only require a unique simulated identity.
			}
			node.attrs = append(node.attrs, xml.Attr{Name: xml.Name{Local: "id"}, Value: allocate(allocKind, 1)})
			replacement.WriteString(serializeSimulation(node))
		}
		body = spliceRange(body, splice.start, splice.end, []byte(replacement.String()))
	}
	if len(boundXML) != 0 {
		return VerifyDocumentMedia(boundXML, body, func(wanted, observed string) bool { return wanted == observed }) == nil
	}
	predicted := before
	predicted.XML = body
	fresh, err := c.decodeCheckpoint(predicted)
	return err == nil && c.matchesPreflightProjection(target, fresh)
}

func compiledPlainText(n *xnode) (string, bool) {
	if n == nil {
		return "", false
	}
	switch n.tag {
	case "p", "h1", "h2", "h3", "h4", "h5", "h6":
		if !n.allowed() {
			return "", false
		}
	case "li":
		if !n.allowed("seq") {
			return "", false
		}
		// Some XML representations wrap the first text run in a paragraph.
		if len(n.kids) == 1 && n.kids[0].tag == "p" && n.kids[0].attr("id") == "" {
			return compiledPlainText(n.kids[0])
		}
	default:
		return "", false
	}
	var text strings.Builder
	for _, child := range n.kids {
		if child.tag != "" {
			return "", false
		}
		text.WriteString(child.text)
	}
	return text.String(), text.Len() != 0
}

func compiledStructuralTarget(n *xnode) bool {
	if n == nil || !concreteCompiledID(n.attr("id")) {
		return false
	}
	if n.tag == "hr" {
		return n.allowed() && len(n.kids) == 0
	}
	_, ok := compiledPlainText(n)
	return ok
}

func concreteCompiledID(id string) bool {
	return id != "" && id != "0" && id != "-1"
}

func validCompiledTextOp(op model.Operation, payload model.OperationPayload) bool {
	return op.BlockID == "" && op.AfterBlockID == "" && payload.XML == "" && payload.Markdown == "" &&
		payload.EndBlockID == "" && len(payload.DocSiblingIDs) == 0 && len(payload.DocTextEdits) != 0 && len(payload.DocTextEdits) <= model.MaxDocTextBatch &&
		payload.CreateListLoss == nil && !payload.ExplicitResolution && len(payload.DocMedia) == 0 && payload.DocMediaTarget == ""
}

func compiledTextXML(body []byte, edits []model.DocTextEdit, readback bool) ([]byte, bool) {
	roots, err := parseXML(body)
	if err != nil || len(edits) == 0 {
		return nil, false
	}
	wanted := make(map[string]model.DocTextEdit, len(edits))
	for _, edit := range edits {
		if _, exists := wanted[edit.BlockID]; exists || !concreteCompiledID(edit.BlockID) ||
			edit.Before == "" || edit.After == "" || edit.Before == edit.After {
			return nil, false
		}
		wanted[edit.BlockID] = edit
	}
	type replacement struct {
		start, end int
		body       string
	}
	var replacements []replacement
	var visit func([]*xnode) bool
	visit = func(nodes []*xnode) bool {
		for _, node := range nodes {
			edit, matched := wanted[node.attr("id")]
			if !matched {
				if !visit(node.kids) {
					return false
				}
				continue
			}
			expected := edit.Before
			if readback {
				expected = edit.After
			}
			if actual, ok := compiledPlainText(node); !ok || actual != expected {
				return false
			}
			// Preserve the original tag and attributes, including the list
			// ordinal and any original marker paragraph surrounding the text.
			text := &xnode{text: edit.After}
			target := node
			if node.tag == "li" && len(node.kids) == 1 && node.kids[0].tag == "p" {
				target = node.kids[0]
			}
			target.kids = []*xnode{text}
			replacements = append(replacements, replacement{node.start, node.end, serializeSimulation(node)})
		}
		return true
	}
	if !visit(roots) || len(replacements) != len(edits) {
		return nil, false
	}
	var out bytes.Buffer
	at := 0
	for _, changed := range replacements {
		out.Write(body[at:changed.start])
		out.WriteString(changed.body)
		at = changed.end
	}
	out.Write(body[at:])
	return out.Bytes(), true
}

type compiledSplice struct {
	start, end int
	wanted     []*xnode
	ids        map[string]bool
}

func locateCompiledSplice(body []byte, op model.Operation, p model.OperationPayload) (compiledSplice, bool) {
	var spec compiledSplice
	if p.ExplicitResolution || p.CreateListLoss != nil || p.Markdown != "" || len(p.DocTextEdits) != 0 || p.DocMediaTarget != "" {
		return spec, false
	}
	roots, err := parseXML(body)
	if err != nil {
		return spec, false
	}
	spec.ids = make(map[string]bool)
	var collect func([]*xnode)
	collect = func(nodes []*xnode) {
		for _, n := range nodes {
			if id := n.attr("id"); id != "" {
				spec.ids[id] = true
			}
			collect(n.kids)
		}
	}
	collect(roots)
	if len(roots) != 0 && roots[0].tag == "title" {
		spec.start, spec.end = roots[0].end, roots[0].end
		roots = roots[1:]
	}
	if op.Kind == model.OperationBlockInsertAfter {
		if op.BlockID != "" || p.EndBlockID != "" || len(p.DocSiblingIDs) != 0 {
			return spec, false
		}
		if op.AfterBlockID != "0" {
			i := slices.IndexFunc(roots, func(n *xnode) bool { return n.attr("id") == op.AfterBlockID })
			if !concreteCompiledID(op.AfterBlockID) || i < 0 {
				return spec, false
			}
			spec.start, spec.end = roots[i].end, roots[i].end
		}
	} else {
		if len(p.DocMedia) != 0 {
			return spec, false
		}
		guard := p.DocSiblingIDs
		if op.AfterBlockID != "" || len(guard) == 0 || !concreteCompiledID(op.BlockID) {
			return spec, false
		}
		first := slices.IndexFunc(roots, func(n *xnode) bool { return n.attr("id") == guard[0] })
		if first < 0 || len(guard) > len(roots)-first {
			return spec, false
		}
		span := roots[first : first+len(guard)]
		for i, node := range span {
			if node.attr("id") != guard[i] || !compiledStructuralTarget(node) {
				return spec, false
			}
		}
		last := guard[len(guard)-1]
		switch op.Kind {
		case model.OperationBlockDelete:
			if op.BlockID != last || p.EndBlockID != "" || p.XML != "" {
				return spec, false
			}
			if len(span) > 1 {
				lastValue := opaqueSemantic(span[len(span)-1])
				for _, node := range span[:len(span)-1] {
					if opaqueSemantic(node) != lastValue {
						return spec, false
					}
				}
			}
			spec.start, spec.end = span[len(span)-1].start, span[len(span)-1].end
			return spec, true
		case model.OperationBlockReplace:
			if len(span) != 1 || op.BlockID != last || p.EndBlockID != "" {
				return spec, false
			}
		case model.OperationBlockReplaceRange:
			if len(span) < 2 || op.BlockID != guard[0] || p.EndBlockID != last {
				return spec, false
			}
		default:
			return spec, false
		}
		spec.start, spec.end = span[0].start, span[len(span)-1].end
	}
	spec.wanted, err = parseXML([]byte(p.XML))
	if err != nil || len(spec.wanted) == 0 {
		return spec, false
	}
	attached := make(map[string]bool)
	for _, n := range spec.wanted {
		if n.tag == "img" {
			if name := compiledImagePath(n); p.DocMedia[name] != "" {
				attached[name] = true
				continue
			}
			return spec, false
		}
		if n.attr("id") != "" || !ordinaryRangeNode(n) {
			return spec, false
		}
	}
	return spec, len(attached) == len(p.DocMedia)
}
