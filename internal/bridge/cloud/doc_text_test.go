package cloud

import (
	"context"
	"errors"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestNativeDocTextBatchRequiresExactCapabilityAndRawProof(t *testing.T) {
	const checkpoint = `{"ok":true,"identity":"user","data":{"has_more":false,"items":[{"block_id":"doc","block_type":1,"children":["target"]},{"block_id":"target","parent_id":"doc","block_type":2,"comment_ids":["keep"],"text":{"elements":[{"text_run":{"content":"old"}}]}}]}}`
	cli := fakeCLIWith(t, cliFixture{Envelope: checkpoint, Args: []string{"api", "GET", "/open-apis/docx/v1/documents/doc/blocks", "--params", `{"document_revision_id":17,"page_size":500}`, "--as", "user", "--json"}})
	grant := CapabilityGrant{Descriptor: model.OperationCapability{ID: "native-fixture", Kind: model.OperationBlockUpdateTextBatch, Route: NativeDocTextRoute}, CLISourceRevision: CLIRevision, Evidence: "native text fixture", Verified: true}
	op := model.Operation{Kind: grant.Descriptor.Kind, Route: grant.Descriptor.Route, CapabilityID: grant.Descriptor.ID, Payload: []byte(`{"doc_text_edits":[{"block_id":"target","before":"old","after":"new"}]}`)}
	guards := 0
	for _, grants := range [][]CapabilityGrant{nil, {grant}} {
		client, err := New(managed(t, cli), Options{Capabilities: grants, CheckMutation: func(context.Context) error {
			guards++
			return nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.ApplyDoc(context.Background(), "doc", "17", []model.Operation{op})
		if !errors.Is(err, model.ErrUnsupportedContent) || !errors.Is(err, ErrNotDispatched) || errors.Is(err, model.ErrUnknownResult) || len(result.Completed) != 0 {
			t.Fatalf("annotated or ungranted operation was dispatched: %+v %v", result, err)
		}
	}
	if guards != 1 {
		t.Fatalf("mutation admission calls = %d, want 1", guards)
	}
}

func TestCloudDocBlockPlanMapsChangedNativeText(t *testing.T) {
	const checkpoint = `{"ok":true,"identity":"user","data":{"has_more":false,"items":[{"block_id":"doc","block_type":1,"children":["target"]},{"block_id":"target","parent_id":"doc","block_type":2,"text":{"elements":[{"text_run":{"content":"changed"}}]}}]}}`
	cli := fakeCLIWith(t, cliFixture{Envelope: checkpoint, Args: []string{"api", "GET", "/open-apis/docx/v1/documents/doc/blocks", "--params", `{"document_revision_id":17,"page_size":500}`, "--as", "user", "--json"}})
	client, err := New(managed(t, cli), Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := client.CheckDocBlockPlan(ctx, "doc", "17", []model.DocTextEdit{{BlockID: "target", Before: "changed", After: "new"}}, [][]string{{"target"}}); err != nil {
		t.Fatalf("valid combined proof failed: %v", err)
	}
	if err := client.CheckDocBlockPlan(ctx, "doc", "17", []model.DocTextEdit{{BlockID: "target", Before: "old", After: "new"}}, nil); !errors.Is(err, model.ErrVersionChanged) {
		t.Fatalf("changed checkpoint not recognized: %v", err)
	}
}
