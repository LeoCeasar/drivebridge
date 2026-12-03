package larkcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrDocCheckpointChanged means the blocks or revision no longer match the plan.
var ErrDocCheckpointChanged = errors.New("document checkpoint changed")

const MaxDocTextBatch = 50

const docxDividerBlock = 22

var nativeDocID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type DocTextEdit struct {
	BlockID string `json:"block_id"`
	Before  string `json:"before"`
	After   string `json:"after"`
}

// CheckBlockPlan checks a complete native block tree at the supplied revision.
// It qualifies the targets for planning and does not lock the document.
func (d *Docx) CheckBlockPlan(ctx context.Context, token, revision string, edits []DocTextEdit, siblingRanges [][]string) error {
	if !validNativeDocID(token) || len(edits) == 0 && len(siblingRanges) == 0 {
		return ErrProtocol
	}
	if len(edits) != 0 && !validDocTextEdits(edits) {
		return ErrProtocol
	}
	blocks, err := d.nativeBlocks(ctx, token, revision)
	if err != nil {
		return err
	}
	if !completeNativeDocTree(blocks, token) {
		return ErrProtocol
	}
	for _, edit := range edits {
		block, ok := blocks[edit.BlockID]
		if !ok {
			return ErrDocCheckpointChanged
		}
		body, ok := plainNativeDocText(block, false)
		if !ok {
			return ErrUnsupportedCapability
		}
		if edit.Before != body {
			return ErrDocCheckpointChanged
		}
	}
	for _, ids := range siblingRanges {
		if err := nativeSiblingRange(blocks, ids); err != nil {
			return err
		}
	}
	return nil
}

func (d *Docx) CheckSiblingRange(ctx context.Context, token, revision string, ids []string) error {
	return d.CheckBlockPlan(ctx, token, revision, nil, [][]string{ids})
}

// ApplyTextBatch changes plain text elements of existing blocks in one native
// request. The caller must journal and independently confirm the effect.
func (d *Docx) ApplyTextBatch(ctx context.Context, token, revision string, edits []DocTextEdit) (ApplyResult, error) {
	if len(edits) > MaxDocTextBatch {
		return ApplyResult{}, errors.Join(ErrNotDispatched, ErrProtocol)
	}
	if err := d.CheckBlockPlan(ctx, token, revision, edits, nil); err != nil {
		return ApplyResult{}, errors.Join(ErrNotDispatched, err)
	}
	type textRun struct {
		Content string `json:"content"`
	}
	type textElement struct {
		TextRun textRun `json:"text_run"`
	}
	type textUpdate struct {
		Elements []textElement `json:"elements"`
	}
	type request struct {
		BlockID string     `json:"block_id"`
		Update  textUpdate `json:"update_text_elements"`
	}
	requests := make([]request, 0, len(edits))
	for _, edit := range edits {
		requests = append(requests, request{BlockID: edit.BlockID, Update: textUpdate{Elements: []textElement{{TextRun: textRun{Content: edit.After}}}}})
	}
	body, err := json.Marshal(struct {
		Requests []request `json:"requests"`
	}{Requests: requests})
	if err != nil {
		return ApplyResult{}, errors.Join(ErrNotDispatched, err)
	}
	// The provider accepts old revisions. Narrow the gap between our latest
	// observation and the write without pretending this check makes it CAS.
	if err := d.CheckCurrentRevision(ctx, token, revision); err != nil {
		return ApplyResult{}, errors.Join(ErrNotDispatched, err)
	}
	path := "/open-apis/docx/v1/documents/" + url.PathEscape(token) + "/blocks/batch_update"
	params := `{"document_revision_id":` + revision + `}`
	resp, err := d.runner.Run(ctx, Request{Args: []string{"api", "PATCH", path, "--params", params, "--data", "-"}, Stdin: body})
	result := ApplyResult{Warnings: resp.Warnings, Data: resp.Data}
	if err != nil {
		return result, mutationError(err)
	}
	var receipt struct {
		Revision json.RawMessage `json:"document_revision_id"`
	}
	if singleJSON(resp.Data, &receipt) != nil || len(resp.Warnings) != 0 {
		return result, errors.Join(ErrUnknownResult, ErrProtocol)
	}
	observed, err := strictInt(receipt.Revision, false)
	before, _ := strconv.ParseInt(revision, 10, 64)
	if err != nil || observed <= before {
		return result, errors.Join(ErrUnknownResult, ErrProtocol)
	}
	result.Token = token // The native PATCH is scoped to this token in its request URL.
	result.Revision = strconv.FormatInt(observed, 10)
	result.Result = "success"
	return result, nil
}

// CheckCurrentRevision reads only native document metadata. This is an
// observation before dispatch, since the API does not enforce the revision.
func (d *Docx) CheckCurrentRevision(ctx context.Context, token, revision string) error {
	if _, err := revisionArg(revision, false); err != nil || !validNativeDocID(token) || d.runner == nil {
		return ErrProtocol
	}
	path := "/open-apis/docx/v1/documents/" + url.PathEscape(token)
	resp, err := d.runner.Run(ctx, Request{Args: []string{"api", "GET", path}})
	if err != nil {
		return err
	}
	doc, err := decodeDocument(resp.Data, false)
	if err != nil || len(resp.Warnings) != 0 {
		return ErrProtocol
	}
	if doc.Token != token {
		return ErrIdentity
	}
	if doc.Revision != revision {
		return ErrDocCheckpointChanged
	}
	return nil
}

func validNativeDocID(id string) bool {
	return id != "0" && id != "-1" && len(id) <= 256 && nativeDocID.MatchString(id)
}

func validDocTextEdits(edits []DocTextEdit) bool {
	if len(edits) == 0 {
		return false
	}
	seen := make(map[string]bool, len(edits))
	for _, edit := range edits {
		if !validNativeDocID(edit.BlockID) || seen[edit.BlockID] || edit.Before == "" ||
			edit.After == "" || edit.Before == edit.After || !utf8.ValidString(edit.Before) || !utf8.ValidString(edit.After) ||
			strings.ContainsRune(edit.Before, 0) || strings.ContainsRune(edit.After, 0) {
			return false
		}
		seen[edit.BlockID] = true
	}
	return true
}

func completeNativeDocTree(blocks map[string]docxNativeBlock, token string) bool {
	root := blocks[token]
	if root.Type != docxPageBlock || root.Parent != "" {
		return false
	}
	seen := map[string]bool{token: true}
	queue := []string{token}
	for len(queue) > 0 {
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, child := range blocks[id].Children {
			b := blocks[child]
			if b.ID == "" || seen[child] || b.Parent != id {
				return false
			}
			seen[child] = true
			queue = append(queue, child)
		}
	}
	return len(seen) == len(blocks)
}

func nativeSiblingRange(blocks map[string]docxNativeBlock, ids []string) error {
	if len(ids) == 0 {
		return ErrProtocol
	}
	first := blocks[ids[0]]
	parent := blocks[first.Parent]
	start := slices.Index(parent.Children, ids[0])
	if start < 0 || len(ids) > len(parent.Children)-start || !slices.Equal(parent.Children[start:start+len(ids)], ids) {
		return ErrDocCheckpointChanged
	}
	for _, id := range ids {
		block := blocks[id]
		_, plain := plainNativeDocText(block, true)
		if len(block.Children) != 0 || !plain && !plainNativeDivider(block) {
			return ErrUnsupportedCapability
		}
	}
	return nil
}

func plainNativeDivider(block docxNativeBlock) bool {
	var fields map[string]json.RawMessage
	if block.Type != docxDividerBlock || singleJSON(block.Raw, &fields) != nil ||
		!unannotatedNativeBlock(fields) || !onlyNativeBlockFields(fields, "divider") {
		return false
	}
	var divider map[string]json.RawMessage
	return singleJSON(fields["divider"], &divider) == nil && divider != nil && len(divider) == 0
}

func plainNativeDocText(block docxNativeBlock, deleting bool) (string, bool) {
	var key string
	switch {
	case block.Type == 2:
		key = "text"
	case block.Type >= 3 && block.Type <= 11:
		key = "heading" + strconv.Itoa(block.Type-2)
	case block.Type == 12:
		key = "bullet"
	case block.Type == docxOrderedBlock:
		key = "ordered"
	default:
		return "", false
	}
	var fields map[string]json.RawMessage
	if singleJSON(block.Raw, &fields) != nil || !unannotatedNativeBlock(fields) || !onlyNativeBlockFields(fields, key) {
		return "", false
	}
	var text map[string]json.RawMessage
	if singleJSON(fields[key], &text) != nil {
		return "", false
	}
	for field, raw := range text {
		switch field {
		case "elements":
		case "style":
			if deleting && !defaultNativeBlockStyle(raw) {
				return "", false
			}
		default:
			return "", false
		}
	}
	var elements []map[string]json.RawMessage
	if singleJSON(text["elements"], &elements) != nil || len(elements) == 0 {
		return "", false
	}
	var body strings.Builder
	for _, element := range elements {
		var run map[string]json.RawMessage
		if len(element) != 1 || singleJSON(element["text_run"], &run) != nil {
			return "", false
		}
		var content *string
		if singleJSON(run["content"], &content) != nil || content == nil {
			return "", false
		}
		if style, ok := run["text_element_style"]; ok {
			if len(run) != 2 || !defaultNativeTextStyle(style) {
				return "", false
			}
		} else if len(run) != 1 {
			return "", false
		}
		body.WriteString(*content)
	}
	return body.String(), true
}

func unannotatedNativeBlock(fields map[string]json.RawMessage) bool {
	if raw, ok := fields["comment_ids"]; ok {
		var comments []string
		return singleJSON(raw, &comments) == nil && comments != nil && len(comments) == 0
	}
	return true
}

func onlyNativeBlockFields(fields map[string]json.RawMessage, typeField string) bool {
	for field := range fields {
		switch field {
		case "block_id", "block_type", "parent_id", "children", "comment_ids", typeField:
		default:
			return false
		}
	}
	return true
}

func defaultNativeBlockStyle(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if singleJSON(raw, &fields) != nil || fields == nil {
		return false
	}
	for key, value := range fields {
		switch {
		case key == "align" && bytes.Equal(value, []byte("1")):
		case key == "folded" && bytes.Equal(value, []byte("false")):
		default:
			return false
		}
	}
	return true
}

func defaultNativeTextStyle(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if singleJSON(raw, &fields) != nil || fields == nil {
		return false
	}
	for key, value := range fields {
		switch key {
		case "bold", "inline_code", "italic", "strikethrough", "underline":
			if !bytes.Equal(value, []byte("false")) {
				return false
			}
		default:
			return false
		}
	}
	return true
}
