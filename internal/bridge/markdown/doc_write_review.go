package markdown

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"slices"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// ObserveCodeInsertDifference describes a narrow difference for manual review.
// It deliberately leaves the ordinary write verifier unchanged.
func (c *Codec) ObserveCodeInsertDifference(before, after model.DocView, op model.Operation) model.DocWriteDifference {
	var noDifference model.DocWriteDifference
	var p model.OperationPayload
	if op.Kind != model.OperationBlockInsertAfter || json.Unmarshal(op.Payload, &p) != nil ||
		p.CreateListLoss != nil || len(p.DocMedia) != 0 || p.DocMediaTarget != "" ||
		len(after.Blocks) != len(before.Blocks)+1 || !slices.Equal(before.Assets, after.Assets) {
		return noDifference
	}
	position := 0
	if op.AfterBlockID != "0" {
		index := slices.IndexFunc(before.Blocks, func(b model.Block) bool { return b.RemoteID == op.AfterBlockID })
		if index < 0 {
			return noDifference
		}
		position = index + 1
	}
	target := after.Blocks[position]
	if target.Kind != "pre" || target.ParentID != "" || target.RemoteID == "" {
		return noDifference
	}
	expected, err := parseXML([]byte(p.XML))
	if err != nil || len(expected) != 1 || hashNode("pre", expected[0]) != p.AfterHash {
		return noDifference
	}
	observed, err := parseXML(target.RawXML)
	if err != nil || len(observed) != 1 {
		return noDifference
	}
	// This readback shape adds a single LF caption placeholder and disables
	// wrapping on newly inserted code blocks. Compare these display defaults
	// only when the submitted block omitted the corresponding attribute.
	observed[0].attrs = slices.DeleteFunc(observed[0].attrs, func(attr xml.Attr) bool {
		return attr.Name.Space == "" && expected[0].attr(attr.Name.Local) == "" &&
			(attr.Name.Local == "caption" && attr.Value == "\n" || attr.Name.Local == "wrap" && attr.Value == "false")
	})
	want, wantShape, ok := reviewCodeText(expected[0])
	got, gotShape, actualOK := reviewCodeText(observed[0])
	if !ok || !actualOK || wantShape != gotShape {
		return noDifference
	}
	line, spaces := terminalCodeSpaces(want, got)
	if spaces == 0 {
		return noDifference
	}
	if p.ContextHash != "" && p.ContextHash != operationContextHash(before, op, p) {
		return noDifference
	}
	p.AfterHash = target.Hash
	if p.ContextHash != "" {
		p.ContextHash = operationContextHash(before, op, p)
	}
	op.Payload, _ = json.Marshal(p)
	if c.Verify(before, after, op) != nil {
		return noDifference
	}
	docLine := 0
	if target.Start >= 0 && target.Start < len(after.Markdown) {
		docLine = bytes.Count(after.Markdown[:target.Start], []byte("\n")) + 1 + line
	}
	return model.DocWriteDifference{BlockID: target.RemoteID, Line: line, DocumentLine: docLine, RemovedSpaces: spaces}
}

func reviewCodeText(n *xnode) (text, shape string, ok bool) {
	if n.tag != "pre" || isYAMLFrontMatterNode(n) || bytes.ContainsRune(n.raw, '\r') {
		return "", "", false
	}
	if _, err := xmlMarkdown(n); err != nil {
		return "", "", false
	}
	code := elements(n)[0]
	text = plainText(code)
	code.kids = nil
	return text, opaqueSemantic(n), true
}

func terminalCodeSpaces(expected, observed string) (line, spaces int) {
	want, got := strings.Split(expected, "\n"), strings.Split(observed, "\n")
	if len(want) < 2 || len(want) != len(got) {
		return 0, 0
	}
	index := len(want) - 1
	if want[index] == "" && got[index] == "" {
		index--
	}
	blank := want[index]
	if index == 0 || blank == "" || strings.Trim(blank, " ") != "" || got[index] != "" {
		return 0, 0
	}
	want[index] = ""
	if !slices.Equal(want, got) {
		return 0, 0
	}
	return index + 1, len(blank)
}

// AcceptedCodeInsertIntent substitutes the one reviewed code block in a
// frozen intent. The caller must still verify the whole document.
func AcceptedCodeInsertIntent(intent []byte, op model.Operation, after model.DocView, blockID string) []byte {
	var p model.OperationPayload
	if json.Unmarshal(op.Payload, &p) != nil {
		return nil
	}
	expected, err := parseXML([]byte(p.XML))
	if err != nil || len(expected) != 1 {
		return nil
	}
	i := slices.IndexFunc(after.Blocks, func(b model.Block) bool { return b.RemoteID == blockID })
	if i < 0 {
		return nil
	}
	actual, err := parseXML(after.Blocks[i].RawXML)
	if err != nil || len(actual) != 1 {
		return nil
	}
	want, err := xmlMarkdown(expected[0])
	if err != nil {
		return nil
	}
	got, err := xmlMarkdown(actual[0])
	if err != nil {
		return nil
	}
	// Cloud projections use LF. Match on a working copy so editor line endings
	// do not change the preserved draft or the native readback checks.
	framed := "\n" + strings.ReplaceAll(string(intent), "\r\n", "\n") + "\n"
	needle := "\n" + want + "\n"
	// Adjacent fences can share the newline at the edge of the match.
	if first := strings.Index(framed, needle); first < 0 || first != strings.LastIndex(framed, needle) {
		return nil
	}
	adjusted := strings.Replace(framed, needle, "\n"+got+"\n", 1)
	return []byte(adjusted[1 : len(adjusted)-1])
}
