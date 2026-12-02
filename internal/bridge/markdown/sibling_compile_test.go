package markdown

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestCompileSiblingEditsKeepsImageAndTheFirstEquivalentDivider(t *testing.T) {
	const head = `<title id="page">Original</title><p id="left">Left anchor</p>`
	const picture = `<img id="image" src="imageToken" mime="image/png" name="plot.png"/>`
	const old = `<p id="before">Previous first</p><hr id="left-rule"/><hr id="right-rule"/><p id="middle">Middle anchor</p>` + picture + `<p id="after">Previous last</p><p id="right">Right anchor</p>`
	before := rangeView(t, head+old, "3")
	desired := strings.NewReplacer("Previous first", "Next first", "---\n\n---", "---", "Previous last", "Next last").Replace(string(before.Markdown))
	c := defaultCodec()
	ops, err := c.CompileSiblingEdits([]byte(desired), before, before, true, true)
	if err != nil || len(ops) != 2 {
		t.Fatalf("expected a complete two-operation plan: %+v, %v; target %q", ops, err, desired)
	}
	if ops[0].Kind != model.OperationBlockUpdateTextBatch || ops[1].Kind != model.OperationBlockDelete || ops[1].BlockID != "right-rule" {
		t.Fatalf("wrong operations: %+v", ops)
	}
	var p model.OperationPayload
	if json.Unmarshal(ops[0].Payload, &p) != nil || len(p.DocTextEdits) != 2 || p.DocTextEdits[0].BlockID != "before" || p.DocTextEdits[1].BlockID != "after" {
		t.Fatalf("wrong text batch: %+v", p)
	}
	var deletion model.OperationPayload
	if json.Unmarshal(ops[1].Payload, &deletion) != nil || len(deletion.DocSiblingIDs) != 2 || deletion.DocSiblingIDs[0] != "left-rule" || deletion.DocSiblingIDs[1] != "right-rule" {
		t.Fatalf("deletion lacks target metadata: %+v", deletion)
	}
	changed := strings.NewReplacer("Previous first", "Next first", "Previous last", "Next last").Replace(old)
	intermediate := rangeView(t, head+changed, "4")
	if err := c.VerifyCompiledStep(before, intermediate, ops[0]); err != nil {
		t.Fatal(err)
	}
	jumped := rangeView(t, head+changed, "7")
	if err := c.VerifyCompiledStep(before, jumped, ops[0]); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatalf("an unexpected write revision verified the batch: %v", err)
	}
	afterXML := head + strings.Replace(changed, `<hr id="right-rule"/>`, "", 1)
	after := rangeView(t, afterXML, "5")
	if err := c.VerifyCompiledStep(intermediate, after, ops[1]); err != nil || !c.MatchesCompiledTarget([]byte(desired), after) {
		t.Fatalf("verified readback did not reach target: %v", err)
	}
	wrong := rangeView(t, strings.ReplaceAll(afterXML, `src="imageToken"`, `src="changed"`), "5")
	if err := c.VerifyCompiledStep(intermediate, wrong, ops[1]); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatalf("result with an altered picture was accepted: %v", err)
	}
}

func TestCompiledSiblingBatchHonorsProviderBatchLimit(t *testing.T) {
	var native, desired strings.Builder
	for i := 0; i <= model.MaxDocTextBatch; i++ {
		fmt.Fprintf(&native, `<p id="node-%d">Previous text %d</p>`, i, i)
		fmt.Fprintf(&desired, "Changed text %d\n\n", i)
	}
	before := rangeView(t, native.String(), "1")
	ops, err := defaultCodec().CompileSiblingEdits([]byte(desired.String()), before, before, true, true)
	if err != nil || len(ops) != 2 {
		t.Fatalf("wanted two text batches: count=%d, err=%v", len(ops), err)
	}
	for i, want := range []int{model.MaxDocTextBatch, 1} {
		var p model.OperationPayload
		if json.Unmarshal(ops[i].Payload, &p) != nil || ops[i].Kind != model.OperationBlockUpdateTextBatch || len(p.DocTextEdits) != want {
			t.Fatalf("batch %d had %d edits, expected %d", i, len(p.DocTextEdits), want)
		}
	}
}

func TestCompiledSiblingBatchPreservesCloudEditOutsideAListItem(t *testing.T) {
	const native = `<p id="head">Remote only heading</p><ul><li id="a">Original item</li><li id="b">Unchanged item</li></ul><p id="tail">Tail</p>`
	baseline := rangeView(t, strings.Replace(native, "Remote only heading", "Old heading", 1), "1")
	current := rangeView(t, native, "2")
	desired := strings.Replace(string(current.Markdown), "Original item", "Modified item", 1)
	c := defaultCodec()
	ops, err := c.CompileSiblingEdits([]byte(desired), baseline, current, true, true)
	if err != nil || len(ops) != 1 || ops[0].Kind != model.OperationBlockUpdateTextBatch {
		t.Fatalf("wanted an in-place list text update: %+v, %v; target %q", ops, err, desired)
	}
	var p model.OperationPayload
	if json.Unmarshal(ops[0].Payload, &p) != nil || len(p.DocTextEdits) != 1 || p.DocTextEdits[0].BlockID != "a" {
		t.Fatalf("unexpected targets: %+v", p.DocTextEdits)
	}
	after := rangeView(t, strings.Replace(native, "Original item", "Modified item", 1), "3")
	if err := c.VerifyCompiledStep(current, after, ops[0]); err != nil || !c.MatchesCompiledTarget([]byte(desired), after) {
		t.Fatalf("verified list update did not reach target: %v", err)
	}
}

func TestCompiledSiblingBatchUpdatesPlainTableCellWithoutRebuildingTable(t *testing.T) {
	const native = `<p id="head">Intro</p><table id="table"><colgroup><col width="255"/></colgroup><thead><tr><th id="header-cell"><p id="header">Header</p></th></tr></thead><tbody><tr><td id="cell"><p id="content">Original cell</p></td></tr></tbody></table><p id="tail">Tail</p>`
	before := rangeView(t, native, "1")
	desired := strings.Replace(string(before.Markdown), "Original cell", "Modified cell", 1)
	c := defaultCodec()
	ops, err := c.CompileSiblingEdits([]byte(desired), before, before, true, true)
	if err != nil || len(ops) != 1 || ops[0].Kind != model.OperationBlockUpdateTextBatch {
		t.Fatalf("wanted an in-place table cell update: %+v, %v; target %q", ops, err, desired)
	}
	var p model.OperationPayload
	if json.Unmarshal(ops[0].Payload, &p) != nil || len(p.DocTextEdits) != 1 || p.DocTextEdits[0].BlockID != "content" {
		t.Fatalf("unexpected targets: %+v", p.DocTextEdits)
	}
	after := rangeView(t, strings.Replace(native, "Original cell", "Modified cell", 1), "2")
	if err := c.VerifyCompiledStep(before, after, ops[0]); err != nil || !c.MatchesCompiledTarget([]byte(desired), after) {
		t.Fatalf("verified table update did not reach target: %v", err)
	}
	wrong := rangeView(t, strings.Replace(string(after.XML), "255", "200", 1), "2")
	if err := c.VerifyCompiledStep(before, wrong, ops[0]); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatalf("changed column metadata accepted: %v", err)
	}
}

func TestCompileSiblingEditsPreflightsSeparatedStructuralEdits(t *testing.T) {
	const source = `<p id="begin">First anchor</p><p id="removed">Remove me</p><p id="middle">Middle anchor</p><p id="merged">Before heading</p><p id="also-merged">Other segment</p><p id="end">Final anchor</p>`
	const desired = "First anchor\n\nMiddle anchor\n\n# One heading\n\nFinal anchor\n"
	c := defaultCodec()
	before := rangeView(t, source, "1")
	ops, err := c.CompileSiblingEdits([]byte(desired), before, before, true, true)
	if err != nil || len(ops) != 2 || ops[0].Kind != model.OperationBlockReplaceRange || ops[0].BlockID != "merged" || ops[1].BlockID != "removed" {
		t.Fatalf("incorrect complete right-to-left structural plan: %+v, %v", ops, err)
	}
	const secondRegion = `<p id="begin">First anchor</p><p id="removed">Remove me</p><p id="middle">Middle anchor</p><h1 id="new-heading">One heading</h1><p id="end">Final anchor</p>`
	last := rangeView(t, strings.Replace(secondRegion, `<p id="removed">Remove me</p>`, "", 1), "3")
	intermediate := rangeView(t, secondRegion, "2")
	if err := c.VerifyCompiledStep(before, intermediate, ops[0]); err != nil {
		t.Fatal(err)
	}
	if err := c.VerifyCompiledStep(intermediate, last, ops[1]); err != nil || !c.MatchesCompiledTarget([]byte(desired), last) {
		t.Fatalf("wrong final result: %v", err)
	}
}

func TestCompileSiblingEditsRejectsWholePlanIfProtectedRegionWouldChange(t *testing.T) {
	const source = `<p id="intro">Intro</p><p id="edit">Before</p><p id="between">Anchor</p><img id="picture" src="imageToken" mime="image/png" name="plot.png"/><p id="conclusion">Conclusion</p>`
	before := rangeView(t, source, "1")
	const removal = "Intro\n\nAfter\n\nAnchor\n\nConclusion\n"
	if ops, err := defaultCodec().CompileSiblingEdits([]byte(removal), before, before, true, true); len(ops) != 0 || err != nil {
		t.Fatalf("compiler leaked a valid prefix before a protected removal: %+v, %v", ops, err)
	}
}

func TestCompileSiblingEditsKeepsKnownDividerLinks(t *testing.T) {
	const source = `<p id="left"><a href="https://example.invalid/doc#right-rule">Link to divider</a></p><hr id="left-rule"/><hr id="right-rule"/><p id="right">Right anchor</p>`
	before := rangeView(t, source, "1")
	desired := strings.Replace(string(before.Markdown), "---\n\n---", "---", 1)
	if desired == string(before.Markdown) {
		t.Fatal("fixture did not remove a rule")
	}
	if ops, err := defaultCodec().CompileSiblingEdits([]byte(desired), before, before, true, true); len(ops) != 0 || !errors.Is(err, model.ErrUnsupportedContent) {
		t.Fatalf("compiler planned deletion of a known linked block: %+v, %v", ops, err)
	}
}

func TestCompileSiblingEditsWithMediaKeepsAnAnchoredImageInsertionInThePlan(t *testing.T) {
	const source = `<p id="begin">Old text</p><p id="anchor">Untouched anchor</p><p id="end">End marker</p>`
	const desired = "New text\n\nUntouched anchor\n\n![Figure](./plot.png)\n\nEnd marker\n"
	const fileRef = "@./image-test.png"
	const bound = `<p>New text</p><p>Untouched anchor</p><img path="` + fileRef + `" caption="Figure"/><p>End marker</p>`
	c := defaultCodec()
	before := rangeView(t, source, "1")
	ops, err := c.CompileSiblingEditsWithMedia([]byte(desired), []byte(bound), map[string]model.BlobID{fileRef: "pinned-image"}, before, before, true, true)
	if err != nil || len(ops) != 2 || ops[0].Kind != model.OperationBlockUpdateTextBatch || ops[1].Kind != model.OperationBlockInsertAfter || ops[1].AfterBlockID != "anchor" {
		t.Fatalf("wanted text and image insertion plan: %+v, %v", ops, err)
	}
	var payload model.OperationPayload
	if json.Unmarshal(ops[1].Payload, &payload) != nil || payload.DocMedia[fileRef] != "pinned-image" || len(payload.DocSiblingIDs) != 0 {
		t.Fatalf("unexpected image payload: %+v", payload)
	}
	changed := strings.Replace(source, "Old text", "New text", 1)
	intermediate := rangeView(t, changed, "2")
	observed := rangeView(t, strings.Replace(changed, `<p id="end">`, `<img id="new-image" src="uploaded" caption="Figure&#xA;" name="plot.png" mime="image/png"/><p id="end">`, 1), "3")
	if err := c.VerifyCompiledStepWithMedia(intermediate, observed, ops[1], func(wanted, returned string) bool {
		return wanted == fileRef && returned == "uploaded"
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.VerifyCompiledStepWithMedia(intermediate, observed, ops[1], func(string, string) bool { return false }); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatalf("image digest mismatch accepted: %v", err)
	}
}

func TestCompileSiblingEditsWithMediaKeepsChangedTextIDNextToInsertedImage(t *testing.T) {
	const original = `<p id="anchor">Untouched anchor</p><p id="tail">Old tail</p>`
	const ref = "@./image-one.png"
	const second = "@./image-two.png"
	c := defaultCodec()
	before := rangeView(t, original, "1")
	desired := []byte("Untouched anchor\n\n![Before](one.png)\n\nNew tail\n\n![After](two.png)\n")
	bound := []byte(`<p>Untouched anchor</p><img path="` + ref + `" caption="Before"/><p>New tail</p><img path="` + second + `" caption="After"/>`)
	ops, err := c.CompileSiblingEditsWithMedia(desired, bound, map[string]model.BlobID{ref: "first", second: "second"}, before, before, true, true)
	if err != nil || len(ops) != 3 || ops[0].Kind != model.OperationBlockUpdateTextBatch || ops[1].AfterBlockID != "tail" || ops[2].AfterBlockID != "anchor" {
		t.Fatalf("wanted in-place tail plus right-to-left image insertions: %+v, %v", ops, err)
	}
	var text model.OperationPayload
	if json.Unmarshal(ops[0].Payload, &text) != nil || len(text.DocTextEdits) != 1 || text.DocTextEdits[0].BlockID != "tail" || text.DocTextEdits[0].After != "New tail" {
		t.Fatalf("did not preserve tail identity: %+v", text)
	}
	for i, file := range []string{second, ref} {
		var image model.OperationPayload
		if json.Unmarshal(ops[1+i].Payload, &image) != nil || image.DocMedia[file] == "" || len(image.DocMedia) != 1 {
			t.Fatalf("wrong image manifest for insertion %d: %+v", i, image)
		}
	}
}
