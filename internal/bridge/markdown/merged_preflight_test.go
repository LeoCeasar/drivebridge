package markdown

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestPreflightMergedRejectsSafeFirstStepWhenLaterStepIsBlocked(t *testing.T) {
	const body = `<title id="doc">Title</title><p id="anchor">Anchor</p>`
	before := rangeView(t, body, "3")
	desired := []byte("Anchor\n\none<br><br>two\n\n- item\n")
	codec := defaultCodec()
	first, err := codec.PlanMerged(desired, before, before)
	if err != nil || first.ConflictReason != "" || !first.Deferred || len(first.Operations) != 1 || first.Operations[0].AfterBlockID != "anchor" {
		t.Fatalf("fixture must offer the individually safe first insertion: %+v, %v", first, err)
	}
	report, err := codec.PreflightMerged(desired, before, before, false)
	if !errors.Is(err, model.ErrUnsupportedContent) || report.Converged || report.Steps != 1 {
		t.Fatalf("preflight admitted the first insertion of an unexecutable plan: %+v, %v", report, err)
	}
	if string(before.XML) != body {
		t.Fatal("private simulation modified its input")
	}
}

func TestPreflightMergedKeepsOrdinaryEditsBesideRichXML(t *testing.T) {
	before := rangeView(t, `<title id="doc">Title</title><p id="remove">Remove</p><p id="preflight_1">Keep</p><p id="image"><img src="protected" name="keep.png"/></p><p id="anchor">Anchor</p>`, "3")
	desired := bytes.Replace(before.Markdown, []byte("Remove\n\n"), nil, 1)
	desired = bytes.Replace(desired, []byte(`src=".drivebridge-assets/`), []byte(`src="./.drivebridge-assets/`), 1)
	desired = append(desired, []byte("\n\nNew first\n\nNew second\n")...)
	report, err := defaultCodec().PreflightMerged(desired, before, before, false)
	if err != nil || !report.Converged || report.Steps != 3 || report.VirtualNodes != 2 ||
		!slices.Equal(report.Kinds, []string{model.OperationBlockDelete, model.OperationBlockInsertAfter}) {
		t.Fatalf("ordinary deletion and insertions beside rich XML must converge: %+v, %v", report, err)
	}
}

func TestPreflightMergedPreservesCompleteEncodedIntent(t *testing.T) {
	before := rangeView(t, `<p id="before">Before</p>`, "3")
	report, err := defaultCodec().PreflightMerged([]byte("one<br><br>two\n"), before, before, false)
	if err != nil || !report.Converged || report.Steps != 1 {
		t.Fatalf("full encoded body should converge through its readable projection: %+v, %v", report, err)
	}
}

func TestPreflightMergedInsertsAtAnExistingNativeListItem(t *testing.T) {
	before := rangeView(t, `<h1 id="heading">Heading</h1><ul><li id="first">First</li><li id="last">Last</li></ul>`, "3")
	desired := []byte("# Heading\n\n- First\n- Inserted\n- Last\n")
	first, err := defaultCodec().PlanMerged(desired, before, before)
	if err != nil || first.ConflictReason != "" || len(first.Operations) != 1 || first.Operations[0].AfterBlockID != "first" {
		t.Fatalf("fixture must address the native list item: %+v, %v", first, err)
	}
	report, err := defaultCodec().PreflightMerged(desired, before, before, false)
	if err != nil || !report.Converged || report.Steps != 1 || report.VirtualNodes != 1 {
		t.Fatalf("native list insertion did not converge at the verified anchor: %+v, %v", report, err)
	}
}

func TestPreflightMergedVerifiesExplicitlyAllowedRange(t *testing.T) {
	before := rangeView(t, `<p id="anchor">Before</p><p id="first">Same</p><p id="last">Same</p><p id="tail">After</p>`, "3")
	desired := []byte("Before\n\nSame\n\nAfter\n")
	report, err := defaultCodec().PreflightMerged(desired, before, before, true)
	if err != nil || !report.Converged || report.Steps != 1 || report.VirtualNodes != 1 ||
		!slices.Equal(report.Kinds, []string{model.OperationBlockReplaceRange}) {
		t.Fatalf("authorized range must pass full verification: %+v, %v", report, err)
	}
}
