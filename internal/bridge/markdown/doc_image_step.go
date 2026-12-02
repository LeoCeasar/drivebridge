package markdown

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

func documentBodyNodes(raw []byte) ([]*xnode, error) {
	roots, err := parseXML(raw)
	if err == nil && len(roots) > 0 && roots[0].tag == "title" {
		return roots[1:], nil
	}
	return roots, err
}

func mediaBlockKey(n *xnode) string {
	var images []string
	var visit func(*xnode)
	visit = func(child *xnode) {
		if child.tag == "img" {
			images = append(images, child.attr("src"), child.attr("path"),
				strings.TrimRight(child.attr("caption"), "\r\n"), child.attr("alt"))
		}
		for _, next := range child.kids {
			visit(next)
		}
	}
	visit(n)
	return semanticXML(n) + "\x00" + strings.Join(images, "\x00")
}

// imageSpan proves that the entire requested difference is one native image
// insertion, replacement or deletion. Overlapping matches are ambiguous.
func imageSpan(desired []byte, before model.DocView) (native, target []*xnode, index, oldCount, nextCount int, ok bool, err error) {
	native, err = documentBodyNodes(before.XML)
	if err != nil {
		return
	}
	target, err = documentBodyNodes(desired)
	if err != nil {
		return
	}
	shorter := min(len(native), len(target))
	for index < shorter && mediaBlockKey(native[index]) == mediaBlockKey(target[index]) {
		index++
	}
	if index == len(native) && index == len(target) {
		return
	}
	suffix := 0
	for suffix < shorter && mediaBlockKey(native[len(native)-1-suffix]) == mediaBlockKey(target[len(target)-1-suffix]) {
		suffix++
	}
	if index+suffix > shorter {
		return
	}
	oldCount, nextCount = len(native)-index-suffix, len(target)-index-suffix
	if oldCount > 1 || nextCount > 1 || oldCount+nextCount == 0 {
		return
	}
	if oldCount == 1 && (native[index].tag != "img" || native[index].attr("id") == "") ||
		nextCount == 1 && target[index].tag != "img" {
		return
	}
	return native, target, index, oldCount, nextCount, true, nil
}

func PlanDocumentImageStep(desired []byte, before model.DocView) (model.Operation, error) {
	native, target, index, oldCount, nextCount, ok, err := imageSpan(desired, before)
	if err != nil || !ok {
		return model.Operation{}, err
	}
	var op model.Operation
	var payload model.OperationPayload
	if oldCount == 0 {
		op.Kind, op.AfterBlockID = model.OperationBlockInsertAfter, "0"
		if index > 0 {
			op.AfterBlockID = native[index-1].attr("id")
			if op.AfterBlockID == "" {
				return model.Operation{}, nil
			}
		}
	} else {
		op.Kind, op.BlockID = model.OperationBlockReplace, native[index].attr("id")
		if nextCount == 0 {
			op.Kind = model.OperationBlockDelete
		}
	}
	if nextCount != 0 {
		payload.XML = string(target[index].raw)
	}
	op.Payload, err = json.Marshal(payload)
	return op, err
}

func VerifyDocumentImageNeighbors(desired []byte, before, after model.DocView, op model.Operation) error {
	native, _, index, oldCount, nextCount, ok, err := imageSpan(desired, before)
	if !ok || err != nil || !SameDocumentTitle(before, after) {
		return model.ErrUnknownResult
	}
	wanted, err := PlanDocumentImageStep(desired, before)
	if err != nil || wanted.Kind != op.Kind || wanted.BlockID != op.BlockID || wanted.AfterBlockID != op.AfterBlockID {
		return model.ErrUnknownResult
	}
	current, err := documentBodyNodes(after.XML)
	if err != nil || len(current) != len(native)-oldCount+nextCount {
		return model.ErrUnknownResult
	}
	if nextCount == 1 && (current[index].tag != "img" || current[index].attr("id") == "") {
		return model.ErrUnknownResult
	}
	for i, node := range native {
		j := i
		if i >= index {
			if i < index+oldCount {
				continue
			}
			j += nextCount - oldCount
		}
		if !bytes.Equal(node.raw, current[j].raw) {
			return model.ErrUnknownResult
		}
	}
	return nil
}
