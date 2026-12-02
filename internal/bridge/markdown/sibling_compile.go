package markdown

import (
	"bytes"
	"slices"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// CompileSiblingEdits compiles a complete target into stable block-ID edits.
// A nil result leaves the existing planner in charge; no partial prefix escapes.
func (c *Codec) CompileSiblingEdits(desired []byte, baseline, current model.DocView, allowTextBatch, allowRange bool) ([]model.Operation, error) {
	return c.compileSiblingEdits(desired, baseline, current, allowTextBatch, allowRange, nil, nil)
}

func (c *Codec) compileSiblingEdits(desired []byte, baseline, current model.DocView, allowTextBatch, allowRange bool, boundXML []byte, digests map[string]model.BlobID) ([]model.Operation, error) {
	if current.Revision == "" || baseline.Revision == "" || cloudContextMoved(baseline, current) {
		return nil, nil
	}
	fresh, err := c.decodeCheckpoint(current)
	if err != nil || !sameProjection(fresh, current) {
		return nil, nil
	}
	normalized, target, err := c.overwriteProjection(desired)
	if err != nil {
		return nil, nil
	}
	old, err := c.projectedDocumentAtoms(current.Markdown)
	if err != nil || len(old) != len(current.Blocks) || len(target) == 0 {
		return nil, nil
	}

	roots, err := documentBodyNodes(current.XML)
	if err != nil {
		return nil, nil
	}
	top := make(map[string]*xnode, len(roots))
	for _, n := range roots {
		if id := n.attr("id"); id != "" {
			top[id] = n
		}
	}
	existing := make([]siblingAtom, len(old))
	for i, a := range old {
		block := current.Blocks[i]
		key := siblingKey(a, current.Markdown, block.Readable || block.Opaque)
		if node := top[block.RemoteID]; node != nil {
			existing[i] = siblingAtom{key: key, atom: a, node: node, top: true}
			continue
		}
		// Flattened list items have stable IDs for an in-place text update,
		// but the rendered list wrapper is not a native sibling boundary.
		node, _ := oneXML(string(block.RawXML))
		existing[i] = siblingAtom{key: key, atom: a, node: node}
	}
	wanted := make([]siblingAtom, len(target))
	for i, a := range target {
		wanted[i] = siblingAtom{key: siblingKey(a, normalized, a.Readable || a.Opaque), atom: a}
	}
	if len(boundXML) != 0 && !bindCompiledImageAtoms(wanted, boundXML) {
		return nil, nil
	}
	compiler := siblingCompiler{budget: contextAlignmentBudget, allowTextBatch: allowTextBatch, allowRange: allowRange,
		repeatSurvived: preservedSiblingWindow(baseline, current, roots),
		removed:        make(map[alignmentKey]bool), inserted: make(map[alignmentKey]bool), media: digests}
	if !compiler.region(existing, wanted, "0", false, false) {
		return nil, nil
	}
	for key := range compiler.removed {
		if compiler.inserted[key] {
			return nil, nil // Do not model a possible move by discarding its native ID.
		}
	}
	slices.Reverse(compiler.splices)
	var ops []model.Operation
	for edits := range slices.Chunk(compiler.text, model.MaxDocTextBatch) {
		ops = append(ops, operation(model.OperationBlockUpdateTextBatch, "", "", model.OperationPayload{DocTextEdits: edits}))
	}
	ops = append(ops, compiler.splices...)
	if len(ops) == 0 || len(ops) > maxSimulationOperations || int64(len(ops))*int64(max(len(current.XML), len(normalized), len(boundXML))) > 128<<20 {
		return nil, nil
	}
	if hasCompiledProtectedReferences(current.ReferenceMap, roots, compiler.splices) {
		return nil, unsupported("local edit would remove a referenced cloud block")
	}
	if !c.preflightSiblingEdits(normalized, boundXML, current, ops) {
		return nil, nil
	}
	return ops, nil
}

type siblingAtom struct {
	key   alignmentKey
	atom  atom
	node  *xnode
	image *xnode
	top   bool
}

// For a duplicate run, prove that the run and its immediate native neighbors
// survived on both sides of the same parent. Unrelated remote edits do not
// invalidate this window, but an insertion or a new identity in it does.
func preservedSiblingWindow(baseline, current model.DocView, roots []*xnode) func([]siblingAtom) bool {
	if !bytes.Equal(baseline.ReferenceMap, current.ReferenceMap) {
		return func([]siblingAtom) bool { return false }
	}
	if bytes.Equal(baseline.XML, current.XML) {
		return func([]siblingAtom) bool { return true }
	}
	prior, err := documentBodyNodes(baseline.XML)
	if err != nil {
		return func([]siblingAtom) bool { return false }
	}
	positions := func(nodes []*xnode) map[string]int {
		result := make(map[string]int, len(nodes))
		for i, n := range nodes {
			if id := n.attr("id"); id != "" {
				result[id] = i
			}
		}
		return result
	}
	priorIndex, currentIndex := positions(prior), positions(roots)
	return func(run []siblingAtom) bool {
		id := run[0].node.attr("id")
		a, ok := priorIndex[id]
		b, found := currentIndex[id]
		if !ok || !found || a == 0 || b == 0 || a+len(run) >= len(prior) || b+len(run) >= len(roots) {
			return false
		}
		return slices.EqualFunc(prior[a-1:a+len(run)+1], roots[b-1:b+len(run)+1], func(x, y *xnode) bool {
			return x.attr("id") != "" && bytes.Equal(x.raw, y.raw)
		})
	}
}

func siblingKey(a atom, source []byte, literal bool) alignmentKey {
	hash := a.Hash
	if literal {
		raw := bytes.TrimSpace(source[a.Start:a.End])
		// Asset paths in editor HTML can have a harmless ./ spelling alias.
		if len(raw) != 0 && raw[0] == '<' {
			if node, err := oneXML(string(raw)); err == nil {
				normalizeLocalAssetAliases(node)
				raw = []byte(serializeSimulation(node))
			}
		}
		hash = digest(hash + "\x00" + string(raw))
	}
	return alignmentKey{kind: a.parent + "\x00" + a.Kind, hash: hash}
}

type siblingRun struct {
	key        alignmentKey
	start, end int
}

func siblingRuns(atoms []siblingAtom) []siblingRun {
	var runs []siblingRun
	for start := 0; start < len(atoms); {
		end := start + 1
		for end < len(atoms) && atoms[end].key == atoms[start].key {
			end++
		}
		runs = append(runs, siblingRun{atoms[start].key, start, end})
		start = end
	}
	return runs
}

type siblingCompiler struct {
	budget                     int
	allowTextBatch, allowRange bool
	repeatSurvived             func([]siblingAtom) bool
	splices                    []model.Operation
	text                       []model.DocTextEdit
	removed, inserted          map[alignmentKey]bool
	media                      map[string]model.BlobID
}

func (p *siblingCompiler) region(old, next []siblingAtom, predecessor string, leftBoundary, rightBoundary bool) bool {
	p.budget -= len(old) + len(next) + 1
	if p.budget < 0 || len(p.splices)+len(p.text) > maxSimulationOperations {
		return false
	}
	if slices.EqualFunc(old, next, func(a, b siblingAtom) bool { return a.key == b.key }) {
		return true
	}
	oldRuns, nextRuns := siblingRuns(old), siblingRuns(next)
	oldCounts, nextCounts := make(map[alignmentKey]int), make(map[alignmentKey]int)
	nextPositions := make(map[alignmentKey]int)
	for _, run := range oldRuns {
		oldCounts[run.key]++
	}
	for i, run := range nextRuns {
		nextCounts[run.key]++
		nextPositions[run.key] = i
	}
	type pair struct{ old, next siblingRun }
	var anchors []pair
	last := -1
	for _, run := range oldRuns {
		if oldCounts[run.key] != 1 || nextCounts[run.key] != 1 {
			continue
		}
		position := nextPositions[run.key]
		if position <= last {
			return false // Existing content moved across an unchanged block.
		}
		anchors = append(anchors, pair{run, nextRuns[position]})
		last = position
	}
	if len(anchors) == 0 {
		return p.leaf(old, next, predecessor, oldCounts, nextCounts)
	}

	oldAt, nextAt := 0, 0
	for i, anchor := range anchors {
		if !p.region(old[oldAt:anchor.old.start], next[nextAt:anchor.next.start], predecessor, leftBoundary, true) {
			return false
		}
		a, b := old[anchor.old.start:anchor.old.end], next[anchor.next.start:anchor.next.end]
		kept := min(len(a), len(b))
		predecessor = siblingInsertAnchor(a[kept-1])
		if len(a) != len(b) {
			// Choose a surviving ID only for a bounded homogeneous run of plain
			// siblings. The transport also checks annotations on all candidates.
			actualLeft := leftBoundary || i > 0
			actualRight := i+1 < len(anchors) || rightBoundary
			if !actualLeft || !actualRight || predecessor == "" || !equivalentEditableSiblings(a) || !p.repeatSurvived(a) {
				return false
			}
			if len(a) > kept {
				// All old candidates need the native metadata check, even if only
				// the last one is being deleted; otherwise choosing a survivor
				// can silently discard a comment invisible in the Markdown.
				ids := make([]string, len(a))
				for j, item := range a {
					ids[j] = item.node.attr("id")
				}
				p.removed[a[0].key] = true
				for j := kept; j < len(a); j++ {
					p.splices = append(p.splices, operation(model.OperationBlockDelete, ids[j], "", model.OperationPayload{DocSiblingIDs: ids[:j+1]}))
				}
			} else if !p.splice(nil, b[kept:], predecessor) {
				return false
			}
		}
		oldAt, nextAt = anchor.old.end, anchor.next.end
		leftBoundary = true
	}
	return p.region(old[oldAt:], next[nextAt:], predecessor, leftBoundary, rightBoundary)
}

func (p *siblingCompiler) leaf(old, next []siblingAtom, predecessor string, oldCounts, nextCounts map[alignmentKey]int) bool {
	// A shared non-unique run with no bounding match may represent a move
	// rather than an edit. Do not turn it into a deletion and recreation.
	for key := range oldCounts {
		if nextCounts[key] != 0 {
			return false
		}
	}
	if p.allowTextBatch && len(old) > 0 && len(next) >= len(old) {
		edits, images, ok := compileInPlaceLeaf(old, next, predecessor)
		if ok {
			for _, group := range images {
				if !p.splice(nil, group.images, group.anchor) {
					return false
				}
			}
			p.text = append(p.text, edits...)
			return true
		}
	}
	return p.splice(old, next, predecessor)
}

type siblingImageInsertion struct {
	anchor string
	images []siblingAtom
}

// An edited text block still provides a stable anchor if the ordered non-image
// targets cover the whole old region one-to-one. New images never become
// anchors and no existing block is deleted on this path.
func compileInPlaceLeaf(old, next []siblingAtom, anchor string) ([]model.DocTextEdit, []siblingImageInsertion, bool) {
	var edits []model.DocTextEdit
	var images []siblingImageInsertion
	matched := 0
	for j := 0; j < len(next); {
		wanted := next[j]
		if wanted.image != nil {
			start := j
			for j < len(next) && next[j].image != nil {
				j++
			}
			if anchor == "" {
				return nil, nil, false
			}
			images = append(images, siblingImageInsertion{anchor, next[start:j]})
			continue
		}
		if matched == len(old) {
			return nil, nil, false
		}
		prior := old[matched]
		changes, ok := compileSiblingTextEdit(prior, wanted)
		if !ok {
			return nil, nil, false
		}
		edits = append(edits, changes...)
		anchor = siblingInsertAnchor(prior)
		matched++
		j++
	}
	return edits, images, matched == len(old)
}

func compileSiblingTextEdit(prior, wanted siblingAtom) ([]model.DocTextEdit, bool) {
	replacement, err := oneXML(wanted.atom.xml)
	if err != nil || prior.node == nil || prior.atom.parent != wanted.atom.parent || prior.node.tag != replacement.tag {
		return nil, false
	}
	if prior.node.tag == "table" && !prior.atom.Readable && !wanted.atom.Readable {
		return compiledTableEdits(prior.node, replacement)
	}
	edit, ok := compilePlainTextEdit(prior.node, replacement)
	if !ok {
		return nil, false
	}
	return []model.DocTextEdit{edit}, true
}

func siblingInsertAnchor(a siblingAtom) string {
	if a.top {
		return a.node.attr("id")
	}
	return ""
}

func equivalentEditableSiblings(atoms []siblingAtom) bool {
	if !compiledStructuralTarget(atoms[0].node) {
		return false
	}
	kind, body := atoms[0].node.tag, opaqueSemantic(atoms[0].node)
	for _, a := range atoms {
		if !a.top || !compiledStructuralTarget(a.node) || a.node.tag != kind || opaqueSemantic(a.node) != body {
			return false
		}
	}
	return true
}

func (p *siblingCompiler) splice(old, next []siblingAtom, predecessor string) bool {
	ids := make([]string, len(old))
	for i, a := range old {
		if !a.top || !compiledStructuralTarget(a.node) {
			return false
		}
		ids[i] = a.node.attr("id")
		p.removed[a.key] = true
	}
	var replacement strings.Builder
	var media map[string]model.BlobID
	for _, a := range next {
		if a.image != nil {
			ref := compiledImagePath(a.image)
			if len(old) != 0 || p.media[ref] == "" {
				return false
			}
			if media == nil {
				media = make(map[string]model.BlobID)
			}
			media[ref] = p.media[ref]
			replacement.Write(a.image.raw)
			p.inserted[a.key] = true
			continue
		}
		n, err := oneXML(a.atom.xml)
		if err != nil || a.atom.parent != "" || a.atom.Readable || a.atom.Opaque || n.attr("id") != "" || !ordinaryRangeNode(n) {
			return false
		}
		replacement.WriteString(a.atom.xml)
		p.inserted[a.key] = true
	}
	switch {
	case len(old) == 0 && len(next) == 0:
		return true
	case len(old) == 0:
		if predecessor == "" {
			return false
		}
		p.splices = append(p.splices, operation(model.OperationBlockInsertAfter, "", predecessor, model.OperationPayload{XML: replacement.String(), DocMedia: media}))
	case len(next) == 0:
		for _, id := range ids {
			p.splices = append(p.splices, operation(model.OperationBlockDelete, id, "", model.OperationPayload{DocSiblingIDs: []string{id}}))
		}
	default:
		body := model.OperationPayload{XML: replacement.String(), DocSiblingIDs: ids}
		kind := model.OperationBlockReplace
		if len(ids) > 1 {
			if !p.allowRange {
				return false
			}
			kind = model.OperationBlockReplaceRange
			body.EndBlockID = ids[len(ids)-1]
		}
		p.splices = append(p.splices, operation(kind, ids[0], "", body))
	}
	return true
}
