package markdown

import (
	"bytes"
	"encoding/xml"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// An opaque unordered list can still prove deletion-only edits when its
// native tree contains only unstyled text and uniquely identified list items.
// The readable projection omits IDs, so compare its shape against native XML.
func (codec *Codec) protectedTextListPlan(block model.Block, desired string) ([]model.Operation, error) {
	if !block.Opaque || !block.Readable || block.Kind != "ul" {
		return nil, model.ErrUnsupportedContent
	}
	before, err := oneXML(string(block.RawXML))
	if err != nil || !plainListTree(before, "", true) {
		return nil, model.ErrUnsupportedContent
	}
	if desired == "" {
		items := elements(before)
		// Keep one opaque item until the last write, so intermediate
		// readbacks cannot turn the remainder into a different block shape.
		for i, item := range items {
			if !codec.projectableList(&xnode{tag: "ul", kids: []*xnode{item}}) {
				items[i], items[len(items)-1] = items[len(items)-1], item
				return listItemDeletes(items), nil
			}
		}
		return nil, model.ErrUnsupportedContent
	}
	after, err := oneXML(desired)
	if err != nil || !plainListTree(after, "", false) {
		return nil, model.ErrUnsupportedContent
	}
	ops, err := planListText(before, after)
	if err != nil || !codec.retainsProtectedList(before, ops) {
		return nil, model.ErrUnsupportedContent
	}
	return ops, nil
}

// Confirm each intermediate list stays in the same projection before its
// first write. Only the affected top-level item needs to be simulated again.
func (codec *Codec) retainsProtectedList(root *xnode, ops []model.Operation) bool {
	type itemState struct {
		xml    []byte
		opaque bool
	}
	byID := map[string]*itemState{}
	var index func(*xnode, *itemState)
	index = func(n *xnode, state *itemState) {
		if id := n.attr("id"); id != "" {
			byID[id] = state
		}
		for _, child := range n.kids {
			index(child, state)
		}
	}
	projectable := func(n *xnode) bool {
		return codec.projectableList(&xnode{tag: "ul", kids: []*xnode{n}})
	}
	opaqueItems := 0
	for _, node := range elements(root) {
		state := &itemState{xml: node.raw, opaque: !projectable(node)}
		index(node, state)
		if state.opaque {
			opaqueItems++
		}
	}
	for i, op := range ops {
		state := byID[op.BlockID]
		if state == nil {
			return false
		}
		replacement, _, err := simulateOperation(model.DocView{XML: state.xml}, op, i)
		if err != nil {
			return false
		}
		opaque := false
		if len(replacement) > 0 {
			node, err := oneXML(string(replacement))
			if err != nil {
				return false
			}
			opaque = !projectable(node)
		}
		if state.opaque {
			opaqueItems--
		}
		if opaque {
			opaqueItems++
		}
		if opaqueItems == 0 {
			return false
		}
		state.xml, state.opaque = replacement, opaque
	}
	return true
}

func plainListTree(n *xnode, parent string, native bool) bool {
	if n == nil || !textListAttributes(n) || !native && len(n.attrs) != 0 {
		return false
	}
	switch n.tag {
	case "ul":
		if (parent != "" && parent != "li") || n.attr("id") != "" || !whitespaceOnly(n) || len(elements(n)) == 0 {
			return false
		}
	case "li":
		if parent != "ul" || native && n.attr("id") == "" {
			return false
		}
	case "p":
		return parent == "li" && len(elements(n)) == 0 && (!native || n.attr("id") != "")
	default:
		return false
	}
	for _, child := range elements(n) {
		if !plainListTree(child, n.tag, native) {
			return false
		}
	}
	return true
}

func textListAttributes(n *xnode) bool {
	if n.tag != "li" {
		return n.allowed()
	}
	for _, attr := range n.attrs {
		if attr.Name.Local == "folded" && attr.Value != "true" && attr.Value != "false" {
			return false
		}
	}
	return n.allowed("folded")
}

func planListText(before, after *xnode) ([]model.Operation, error) {
	if before.tag != after.tag {
		return nil, model.ErrUnsupportedContent
	}
	old, next := elements(before), elements(after)
	if before.tag == "ul" && len(old) != len(next) {
		return planListItemRemoval(old, next)
	}
	if len(old) != len(next) {
		return nil, model.ErrUnsupportedContent
	}
	if len(old) == 0 {
		if plainText(before) == plainText(after) {
			return nil, nil
		}
		if !textOnlyDeletion(before, after) {
			return nil, model.ErrUnsupportedContent
		}
		replacement := *after
		if fold := before.attr("folded"); fold != "" {
			replacement.attrs = []xml.Attr{{Name: xml.Name{Local: "folded"}, Value: fold}}
		}
		return []model.Operation{operation(model.OperationBlockReplace, before.attr("id"), "", model.OperationPayload{
			BeforeHash: hashNode(before.tag, before), AfterHash: hashNode(after.tag, after), XML: serialize(&replacement),
		})}, nil
	}
	if before.tag == "li" && !sameListTextSlots(before, after) {
		return nil, model.ErrUnsupportedContent
	}
	var operations []model.Operation
	for i, child := range old {
		plan, err := planListText(child, next[i])
		if err != nil {
			return nil, err
		}
		operations = append(operations, plan...)
	}
	return operations, nil
}

// Preserve direct text on a parent item when the operation edits its children.
func sameListTextSlots(before, after *xnode) bool {
	if len(before.kids) != len(after.kids) {
		return false
	}
	for i, a := range before.kids {
		b := after.kids[i]
		if a.tag != b.tag || a.tag == "" && a.text != b.text {
			return false
		}
	}
	return true
}

func planListItemRemoval(before, after []*xnode) ([]model.Operation, error) {
	if len(after) >= len(before) {
		return nil, model.ErrUnsupportedContent
	}
	positions := make(map[string]int, len(before))
	for i, item := range before {
		key := readableXML(item)
		if _, exists := positions[key]; exists {
			positions[key] = -1
		} else {
			positions[key] = i
		}
	}
	last := -1
	kept := make(map[int]bool, len(after))
	for _, item := range after {
		position, exists := positions[readableXML(item)]
		if !exists || position <= last {
			return nil, model.ErrUnsupportedContent
		}
		last, kept[position] = position, true
	}
	var removed []*xnode
	for i, item := range before {
		if !kept[i] {
			removed = append(removed, item)
		}
	}
	return listItemDeletes(removed), nil
}

func listItemDeletes(items []*xnode) []model.Operation {
	ops := make([]model.Operation, 0, len(items))
	for _, item := range items {
		ops = append(ops, operation(model.OperationBlockDelete, item.attr("id"), "", model.OperationPayload{BeforeHash: hashNode("li", item)}))
	}
	return ops
}

func textOnlyDeletion(before, after *xnode) bool {
	if before.tag != after.tag || (before.tag != "li" && before.tag != "p") || len(elements(before)) != 0 || len(elements(after)) != 0 {
		return false
	}
	old, next := plainText(before), plainText(after)
	if len(next) >= len(old) {
		return false
	}
	for _, ch := range next {
		at := strings.IndexRune(old, ch)
		if at < 0 {
			return false
		}
		old = old[at+len(string(ch)):]
	}
	return true
}

func nativeTextListTarget(view model.DocView, id string) (node, parent *xnode) {
	if id == "" || view.ProjectionVersion < 2 {
		return nil, nil
	}
	protectedLists := map[string]bool{}
	for _, block := range view.Blocks {
		if block.RemoteID == id {
			return nil, nil
		}
		if block.Kind == "ul" && block.Opaque && block.Readable {
			protectedLists[string(block.RawXML)] = true
		}
	}
	if len(protectedLists) == 0 {
		return nil, nil
	}
	roots, err := parseXML(view.XML)
	if err != nil {
		return nil, nil
	}
	var find func(*xnode, *xnode) (*xnode, *xnode)
	find = func(n, parent *xnode) (*xnode, *xnode) {
		if n.attr("id") == id {
			return n, parent
		}
		for _, child := range n.kids {
			if target, container := find(child, n); target != nil {
				return target, container
			}
		}
		return nil, nil
	}
	for _, root := range roots {
		if protectedLists[string(root.raw)] && plainListTree(root, "", true) {
			if n, container := find(root, nil); n != nil {
				return n, container
			}
		}
	}
	return nil, nil
}

// The merged Markdown is planned against the current checkpoint, but it cannot
// identify a cloud-side change hidden by the projection, such as a replaced ID.
func (codec *Codec) protectedListTargetsUnchanged(baseline, current model.DocView, ops []model.Operation) bool {
	if len(ops) == 0 || bytes.Equal(baseline.XML, current.XML) {
		return true
	}
	ids := make(map[string]bool, len(ops))
	for _, op := range ops {
		if op.Kind == model.OperationBlockReplace || op.Kind == model.OperationBlockDelete {
			ids[op.BlockID] = true
		}
	}
	for _, block := range current.Blocks {
		delete(ids, block.RemoteID)
	}
	if len(ids) == 0 {
		return true
	}
	roots := map[int]bool{}
	for i, block := range current.Blocks {
		if !block.Opaque || !block.Readable || block.Kind != "ul" {
			continue
		}
		root, err := oneXML(string(block.RawXML))
		if err == nil && plainListTree(root, "", true) && listHasTarget(root, ids) {
			roots[i] = true
		}
	}
	if len(roots) == 0 {
		return true
	}
	old, err := codec.projectedAtoms(baseline.Markdown)
	if err != nil || len(old) != len(baseline.Blocks) {
		return false
	}
	now, err := codec.projectedAtoms(current.Markdown)
	if err != nil || len(now) != len(current.Blocks) {
		return false
	}
	mapping, err := alignProjected(old, now)
	if err != nil {
		return false
	}
	for i, j := range mapping.index {
		if roots[j] && bytes.Equal(baseline.Blocks[i].RawXML, current.Blocks[j].RawXML) {
			delete(roots, j)
		}
	}
	return len(roots) == 0
}

func listHasTarget(node *xnode, ids map[string]bool) bool {
	if ids[node.attr("id")] {
		return true
	}
	for _, child := range node.kids {
		if listHasTarget(child, ids) {
			return true
		}
	}
	return false
}

func verifyTextListOperation(before, after model.DocView, old, parent *xnode, op model.Operation, p model.OperationPayload) error {
	if p.BeforeHash != hashNode(old.tag, old) {
		return model.ErrUnknownResult
	}
	if op.Kind == model.OperationBlockDelete && old.tag == "li" && p.XML == "" && p.AfterHash == "" {
		removed := old
		if emptyListAfterDelete(old, parent) {
			removed = parent
		}
		if exactXMLDeletion(before.XML, after.XML, removed) {
			return nil
		}
		return model.ErrUnknownResult
	}
	if op.Kind != model.OperationBlockReplace || !validListTextReplacement(old, p) {
		return model.ErrUnknownResult
	}
	prefix, suffix := before.XML[:old.start], before.XML[old.end:]
	if len(after.XML) < len(prefix)+len(suffix) || !bytes.HasPrefix(after.XML, prefix) || !bytes.HasSuffix(after.XML, suffix) {
		return model.ErrUnknownResult
	}
	replacement := after.XML[len(prefix) : len(after.XML)-len(suffix)]
	node, err := oneXML(string(replacement))
	if err != nil || !textListAttributes(node) || node.attr("id") == "" || old.attr("folded") != node.attr("folded") || !textOnlyDeletion(old, node) || hashNode(node.tag, node) != p.AfterHash {
		return model.ErrUnknownResult
	}
	if _, err := parseXML(after.XML); err != nil {
		return model.ErrUnknownResult
	}
	return nil
}

func exactXMLDeletion(before, after []byte, removed *xnode) bool {
	return len(after) == len(before)-(removed.end-removed.start) &&
		bytes.Equal(before[:removed.start], after[:removed.start]) && bytes.Equal(before[removed.end:], after[removed.start:])
}

func emptyListAfterDelete(item, parent *xnode) bool {
	return item.tag == "li" && parent != nil && (parent.tag == "ul" || parent.tag == "ol") &&
		len(parent.attrs) == 0 && whitespaceOnly(parent) && len(elements(parent)) == 1
}

func validListTextReplacement(before *xnode, p model.OperationPayload) bool {
	next, err := oneXML(p.XML)
	return err == nil && textListAttributes(next) && next.attr("id") == "" && before.attr("folded") == next.attr("folded") && textOnlyDeletion(before, next) &&
		hashNode(before.tag, before) == p.BeforeHash && hashNode(next.tag, next) == p.AfterHash
}
