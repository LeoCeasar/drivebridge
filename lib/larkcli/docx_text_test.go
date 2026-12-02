package larkcli

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

func handleDocxTextProcess(s string, args []string, emit func(string)) bool {
	if !strings.HasPrefix(s, "doc-native-text-") {
		return false
	}
	const path = "/open-apis/docx/v1/documents/doc"
	switch {
	case len(args) > 2 && args[1] == "GET" && args[2] == path+"/blocks":
		const p1 = `{"document_revision_id":17,"page_size":500}`
		const p2 = `{"document_revision_id":17,"page_size":500,"page_token":"page2"}`
		switch arg(args, "--params") {
		case p1:
			parent := `{"block_id":"doc","block_type":1,"children":["first","divider","second"]}`
			first := `{"block_id":"first","parent_id":"doc","block_type":2,"text":{"style":{"align":1,"folded":false},"elements":[{"text_run":{"content":"old first","text_element_style":{"bold":false}}}]}}`
			if s == "doc-native-text-styled" {
				first = strings.Replace(first, `"bold":false`, `"bold":true`, 1)
			}
			if s == "doc-native-text-annotated" {
				first = strings.Replace(first, `"bold":false`, `"comment_ids":["existing"]`, 1)
			}
			if s == "doc-native-text-block-comment" {
				first = strings.Replace(first, `"text":`, `"comment_ids":["existing"],"text":`, 1)
			}
			if s == "doc-native-text-changed" {
				first = strings.Replace(first, "old first", "cloud changed", 1)
			}
			divider := `{"block_id":"divider","parent_id":"doc","block_type":22,"divider":{}}`
			emit(`{"has_more":true,"page_token":"page2","items":[` + parent + "," + first + "," + divider + `]}`)
		case p2:
			second := `{"block_id":"second","parent_id":"doc","block_type":4,"heading2":{"elements":[{"text_run":{"content":"old second"}}]}}`
			if s == "doc-native-text-missing-block" {
				second = strings.Replace(second, `"second"`, `"other"`, 1)
			}
			emit(`{"has_more":false,"items":[` + second + `]}`)
		default:
			os.Exit(2)
		}
	case slices.Equal(args, []string{"api", "GET", path, "--as", "user", "--json"}):
		if s == "doc-native-text-drift" {
			emit(`{"document":{"document_id":"doc","revision_id":18}}`)
		} else {
			emit(`{"document":{"document_id":"doc","revision_id":17}}`)
		}
	case slices.Equal(args, []string{"api", "PATCH", path + "/blocks/batch_update", "--params", `{"document_revision_id":17}`, "--data", "-", "--as", "user", "--json"}):
		body, err := io.ReadAll(os.Stdin)
		const expected = `{"requests":[{"block_id":"first","update_text_elements":{"elements":[{"text_run":{"content":"new first"}}]}},{"block_id":"second","update_text_elements":{"elements":[{"text_run":{"content":"new second"}}]}}]}`
		if err != nil || string(body) != expected {
			os.Exit(2)
		}
		switch s {
		case "doc-native-text-apply":
			emit(`{"document_revision_id":18}`)
		case "doc-native-text-unknown":
			emit(`{"document_revision_id":"unparseable"}`)
		default:
			os.Exit(2)
		}
	default:
		os.Exit(2)
	}
	return true
}

func TestNativeDocTextBatchUsesOneRequestWithPrivateStdin(t *testing.T) {
	docs := NewDocx(NewDirect(testExecutable(t, "doc-native-text-apply")))
	edits := []DocTextEdit{{BlockID: "first", Before: "old first", After: "new first"}, {BlockID: "second", Before: "old second", After: "new second"}}
	result, err := docs.ApplyTextBatch(context.Background(), "doc", "17", edits)
	if err != nil || result.Revision != "18" || result.Result != "success" {
		t.Fatalf("unexpected mutation receipt %+v (%v)", result, err)
	}
}

func TestNativeDocTextBatchRejectsProtectedOrChangedTargetsBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		want     error
	}{
		{"styled", ErrUnsupportedCapability},
		{"annotated", ErrUnsupportedCapability},
		{"block-comment", ErrUnsupportedCapability},
		{"changed", ErrDocCheckpointChanged},
		{"missing-block", ErrProtocol},
		{"drift", ErrDocCheckpointChanged},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			docs := NewDocx(NewDirect(testExecutable(t, "doc-native-text-"+tc.scenario)))
			edits := []DocTextEdit{{BlockID: "first", Before: "old first", After: "new first"}, {BlockID: "second", Before: "old second", After: "new second"}}
			_, err := docs.ApplyTextBatch(context.Background(), "doc", "17", edits)
			if !errors.Is(err, tc.want) || !errors.Is(err, ErrNotDispatched) || errors.Is(err, ErrUnknownResult) {
				t.Fatalf("unsafe write was not declined before dispatch: %v", err)
			}
		})
	}
}

func TestNativeDocTextBatchMalformedWriteReceiptIsUnknown(t *testing.T) {
	docs := NewDocx(NewDirect(testExecutable(t, "doc-native-text-unknown")))
	edits := []DocTextEdit{{BlockID: "first", Before: "old first", After: "new first"}, {BlockID: "second", Before: "old second", After: "new second"}}
	_, err := docs.ApplyTextBatch(context.Background(), "doc", "17", edits)
	if !errors.Is(err, ErrUnknownResult) || errors.Is(err, ErrNotDispatched) {
		t.Fatalf("malformed receipt lost dispatch uncertainty: %v", err)
	}
}

func TestNativeDocSiblingRangeRequiresContiguousUnprotectedLeaves(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		ids      []string
		want     error
	}{
		{"apply", []string{"first", "divider", "second"}, nil},
		{"apply", []string{"first", "second"}, ErrDocCheckpointChanged},
		{"apply", []string{"divider", "first"}, ErrDocCheckpointChanged},
		{"styled", []string{"first"}, ErrUnsupportedCapability},
		{"block-comment", []string{"first"}, ErrUnsupportedCapability},
	} {
		docs := NewDocx(NewDirect(testExecutable(t, "doc-native-text-"+tc.scenario)))
		err := docs.CheckSiblingRange(context.Background(), "doc", "17", tc.ids)
		if !errors.Is(err, tc.want) {
			t.Fatalf("range %v with %s: %v", tc.ids, tc.scenario, err)
		}
	}
}
