package markdown

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

const protectedTextList = `<ul><li id="parent" folded="true">keep parent<ul><li id="nested">keep nested<p id="empty"></p></li></ul></li><li id="item"><p id="text">keep remove</p></li></ul>`

func TestAISimulationVerifiesDeletionBesideProtectedXML(t *testing.T) {
	before := readable(t, readableFixture)
	desired := bytes.Replace(before.Markdown, []byte("before\n\n"), nil, 1)
	report, err := defaultCodec().Simulate(desired, before, before)
	if err != nil || !report.Converged || report.Steps != 1 {
		t.Fatalf("ordinary deletion beside unchanged rich XML: %+v %v", report, err)
	}
}

func TestReadableProtectedListDeletesPlainTextAtOriginalChild(t *testing.T) {
	before := readable(t, `<p id="head">Before</p>`+protectedTextList+`<p id="tail">After</p>`)
	if !before.Blocks[1].Opaque || !before.Blocks[1].Readable {
		t.Fatal("fixture needs a protected list projection")
	}
	desired := bytes.Replace(before.Markdown, []byte(" remove</p>"), []byte("</p>"), 1)
	plan, err := PlanMergedStepWithBase(desired, before, before)
	if err != nil || plan.ConflictReason != "" || len(plan.Operations) != 1 {
		t.Fatalf("nested text deletion plan: %+v %v", plan, err)
	}
	op := plan.Operations[0]
	var payload model.OperationPayload
	if err := json.Unmarshal(op.Payload, &payload); err != nil || op.Kind != model.OperationBlockReplace || op.BlockID != "text" || payload.XML != "<p>keep</p>" {
		t.Fatalf("wrong target or replacement: %+v %v", op, err)
	}
	afterXML := strings.Replace(string(before.XML), `<p id="text">keep remove</p>`, `<p id="new">keep</p>`, 1)
	if err := VerifyOperation(before, readable(t, afterXML), op); err != nil {
		t.Fatalf("nested deletion readback: %v", err)
	}
	if err := VerifyOperation(before, readable(t, strings.Replace(afterXML, "keep nested", "changed sibling", 1)), op); err == nil {
		t.Fatal("accepted changes to a sibling")
	}
	changed := readable(t, strings.Replace(string(before.XML), "keep remove", "remote concurrent", 1))
	stale, err := PlanStepWithBase(before.Markdown, desired, before, changed)
	if err != nil || len(stale.Operations) != 0 {
		t.Fatalf("accepted stale deletion: %+v %v", stale, err)
	}
	report, err := defaultCodec().Simulate(desired, before, before)
	if err != nil || !report.Converged || report.Steps != 1 {
		t.Fatalf("did not simulate and verify nested deletion: %+v %v", report, err)
	}
}

func TestReadableProtectedListDeleteUsesNativeIDsAndPreservesSiblings(t *testing.T) {
	// Keep a nonempty nested list during a single item deletion.
	const item = `<li id="nested">keep nested<p id="empty"></p></li>`
	withSibling := `<p id="head">Before</p>` + strings.Replace(protectedTextList, item, item+`<li id="sibling">keep sibling</li>`, 1) + `<p id="tail">After</p>`
	before := readable(t, withSibling)
	desired := bytes.Replace(before.Markdown, []byte("<li>keep nested<p></p></li>"), nil, 1)
	result, err := PlanMergedStepWithBase(desired, before, before)
	if err != nil || result.ConflictReason != "" || len(result.Operations) != 1 || result.Operations[0].BlockID != "nested" || result.Operations[0].Kind != model.OperationBlockDelete {
		t.Fatalf("list item deletion plan: %+v %v", result, err)
	}
	after := readable(t, strings.Replace(withSibling, item, "", 1))
	if err := VerifyOperation(before, after, result.Operations[0]); err != nil {
		t.Fatal(err)
	}
	if err := VerifyOperation(before, readable(t, strings.Replace(string(after.XML), `id="sibling"`, `id="different"`, 1)), result.Operations[0]); err == nil {
		t.Fatal("accepted a surviving item with a changed ID")
	}
	withImage := readable(t, strings.Replace(withSibling, `keep nested`, `<img id="image" src="token"/>`, 1))
	block := withImage.Blocks[1]
	desired = append(bytes.Clone(withImage.Markdown[:block.Start]), withImage.Markdown[block.End:]...)
	blocked, err := PlanMergedStepWithBase(desired, withImage, withImage)
	if !errors.Is(err, model.ErrUnsupportedContent) || len(blocked.Operations) != 0 {
		t.Fatalf("dropped a protected resource: %+v %v", blocked, err)
	}
}

func TestMergedProtectedListDeletionRequiresItsOriginalCloudTree(t *testing.T) {
	raw := `<p id="head">Before</p>` + protectedTextList + `<p id="tail">After</p>`
	before := readable(t, raw)
	desired := bytes.Replace(before.Markdown, []byte(" remove</p>"), []byte("</p>"), 1)
	for _, change := range []struct{ from, to string }{
		{`id="text"`, `id="different"`},
		{`folded="true"`, `folded="false"`},
	} {
		current := readable(t, strings.Replace(raw, change.from, change.to, 1))
		result, err := PlanMergedStepWithBase(desired, before, current)
		if err != nil || result.ConflictReason == "" || len(result.Operations) != 0 {
			t.Fatalf("accepted changed cloud list (%s): conflict=%q operations=%d err=%v", change.from, result.ConflictReason, len(result.Operations), err)
		}
	}
}

func TestProtectedPartialDeletionDoesNotLeaveAnUnreconcilableProjection(t *testing.T) {
	before := readable(t, `<ul><li id="remove" folded="true">remove</li><li id="keep">keep</li></ul>`)
	desired := bytes.Replace(before.Markdown, []byte("<li>remove</li>"), nil, 1)
	plan, err := PlanMergedStepWithBase(desired, before, before)
	if !errors.Is(err, model.ErrUnsupportedContent) || len(plan.Operations) != 0 {
		t.Fatalf("planned a partial write that changes the saved projection: %d operations, %v", len(plan.Operations), err)
	}
}

func TestProtectedListTextDeletionPreservesTheEditedItemsFold(t *testing.T) {
	before := readable(t, `<ul><li id="item" folded="true">keep remove</li></ul>`)
	desired := bytes.Replace(before.Markdown, []byte(" remove"), nil, 1)
	plan, err := PlanMergedStep(desired, before)
	if err != nil || plan.ConflictReason != "" || len(plan.Operations) != 1 {
		t.Fatalf("folded item deletion plan: conflict=%q operations=%d err=%v", plan.ConflictReason, len(plan.Operations), err)
	}
	op, err := ProjectOperationHash(plan.Operations[0], before)
	if err != nil {
		t.Fatal(err)
	}
	after := readable(t, `<ul><li id="updated" folded="true">keep</li></ul>`)
	if err := VerifyOperation(before, after, op); err != nil {
		t.Fatal(err)
	}
	unfolded := readable(t, `<ul><li id="updated" folded="false">keep</li></ul>`)
	if err := VerifyOperation(before, unfolded, op); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatalf("write verification ignored the changed fold: %v", err)
	}
}

func TestReadableProtectedPlainListWholeDeletionKeepsOtherBlocks(t *testing.T) {
	const head, tail = `<p id="head">Before</p>`, `<p id="tail">After</p>`
	before := readable(t, head+protectedTextList+tail)
	desired := readable(t, head+tail).Markdown
	report, err := defaultCodec().Simulate(desired, before, before)
	if err != nil || !report.Converged || report.Steps != 2 {
		t.Fatalf("whole text-list deletion: %+v %v", report, err)
	}
}

func TestWholeListDeletionKeepsItsOpaqueItemUntilLast(t *testing.T) {
	const head, tail = `<p id="head">Before</p>`, `<p id="tail">After</p>`
	before := readable(t, head+`<ul><li id="first" folded="true">first</li><li id="second">second</li></ul>`+protectedTextList+tail)
	current := readable(t, head+protectedTextList+tail)
	desired := current.Markdown
	report, err := defaultCodec().Simulate(desired, before, before)
	if err != nil || !report.Converged || report.Steps != 2 {
		t.Fatalf("lost the list identity during whole-list deletion: %+v %v", report, err)
	}
	plan, err := PlanStepWithBase(before.Markdown, desired, before, current)
	if err != nil || plan.ConflictReason != "" || len(plan.Operations) != 0 {
		t.Fatalf("cloud already applied that deletion: conflict=%q operations=%d err=%v", plan.ConflictReason, len(plan.Operations), err)
	}
}
