package markdown

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func rangeView(t *testing.T, xml, revision string) model.DocView {
	t.Helper()
	view, err := defaultCodec().Decode([]byte(xml), revision, Options{ProjectionVersion: 2, ReferenceMap: json.RawMessage(`{"resource":"kept"}`)})
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func TestUnchangedRangeReplacesAmbiguousRepeatedBlocks(t *testing.T) {
	const prefix = `<title>Original</title><p id="anchor">Before</p>`
	const suffix = `<p id="resource"><img src="secret" name="kept.png"/></p><p id="tail">After</p>`
	before := rangeView(t, prefix+`<p id="first">Same</p><p id="last">Same</p>`+suffix, "3")
	desired := []byte(strings.Replace(string(before.Markdown), "Same\n\nSame", "Same", 1))
	codec := defaultCodec()
	normal, err := codec.PlanMerged(desired, before, before)
	if err != nil || normal.ConflictReason != "ambiguous_mapping" {
		t.Fatalf("fixture must reach the range fallback: %+v, %v", normal, err)
	}
	plan, err := codec.PlanUnchangedRange(desired, before, before)
	if err != nil || plan.ConflictReason != "" || plan.Deferred || len(plan.Operations) != 1 {
		t.Fatalf("expected one range replacement, got %+v, %v", plan, err)
	}
	op := plan.Operations[0]
	var p model.OperationPayload
	if err := json.Unmarshal(op.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if op.Kind != "block_replace_range" || op.BlockID != "first" || p.EndBlockID != "last" || p.XML != "<p>Same</p>" || p.ExplicitResolution {
		t.Fatalf("wrong replacement boundaries or body: %+v, %+v", op, p)
	}
	projected, err := codec.ProjectHash(op, before)
	if err != nil || string(projected.Payload) != string(op.Payload) {
		t.Fatalf("projecting the range discarded its proof: %v", err)
	}
	after := rangeView(t, prefix+`<p id="replacement">Same</p>`+suffix, "4")
	if err := codec.Verify(before, after, projected); err != nil {
		t.Fatalf("verified range rejected: %v", err)
	}
	for name, wrong := range map[string]model.DocView{
		"unchanged":                    before,
		"same revision":                rangeView(t, prefix+`<p id="replacement">Same</p>`+suffix, "3"),
		"wrong replacement":            rangeView(t, prefix+`<p id="replacement">Other</p>`+suffix, "4"),
		"opaque token drift":           rangeView(t, prefix+`<p id="replacement">Same</p>`+strings.Replace(suffix, "secret", "different", 1), "4"),
		"untouched identity drift":     rangeView(t, prefix+`<p id="replacement">Same</p>`+strings.Replace(suffix, "tail", "new-tail", 1), "4"),
		"title drift":                  rangeView(t, strings.Replace(prefix, "Original", "Other", 1)+`<p id="replacement">Same</p>`+suffix, "4"),
		"missing replacement identity": rangeView(t, prefix+`<p>Same</p>`+suffix, "4"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := codec.Verify(before, wrong, projected); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatalf("unsafe readback was accepted: %v", err)
			}
		})
	}
	p.EndBlockID = "tail"
	tampered, _ := json.Marshal(p)
	op.Payload = tampered
	if _, err := codec.ProjectHash(op, before); err == nil {
		t.Fatal("modified range endpoint still had a valid proof")
	}
}

func TestUnchangedRangeRefusesUnsafeSpansAndCheckpoints(t *testing.T) {
	codec := defaultCodec()
	const ordinary = `<p id="left">Before</p><p id="a">Same</p><p id="b">Same</p><p id="right">After</p>`
	before := rangeView(t, ordinary, "3")
	refsChanged := before
	refsChanged.ReferenceMap = json.RawMessage(`{"resource":"changed"}`)
	missingRevision := before
	missingRevision.Revision = ""
	tamperedSidecar := before
	tamperedSidecar.Blocks = append([]model.Block(nil), before.Blocks...)
	tamperedSidecar.Blocks[1].RemoteID = "different-id"
	for _, tc := range []struct {
		name, desired string
		old, current  model.DocView
	}{
		{"revision drift", "Before\n\nSame\n\nAfter\n", before, rangeView(t, ordinary, "4")},
		{"empty revision", "Before\n\nSame\n\nAfter\n", missingRevision, missingRevision},
		{"native drift", "Before\n\nSame\n\nAfter\n", before, rangeView(t, strings.Replace(ordinary, `id="a"`, `id="new"`, 1), "3")},
		{"reference map drift", "Before\n\nSame\n\nAfter\n", before, refsChanged},
		{"untrusted sidecar", "Before\n\nSame\n\nAfter\n", before, tamperedSidecar},
		{"unchanged block between edits", "Changed\n\nSame\n\nSame\n\nAnchor\n\nAfter changed\n", rangeView(t, strings.Replace(ordinary, `<p id="right">`, `<p id="anchor">Anchor</p><p id="right">`, 1), "3"), model.DocView{}},
		{"rich content between edits", "Changed\n\nAfter changed\n", rangeView(t, strings.Replace(ordinary, `<p id="b">Same</p>`, `<p id="b"><img src="private"/></p>`, 1), "3"), model.DocView{}},
		{"hidden code metadata", "Before\n\n```go\nchanged\n```\n\nAfter\n", rangeView(t, strings.Replace(ordinary, `<p id="a">Same</p><p id="b">Same</p>`, `<pre id="a" lang="go" caption="Keep"><code>original</code></pre>`, 1), "3"), model.DocView{}},
		{"nested identities", "Before\n\n**Changed**\n\nAfter\n", rangeView(t, strings.Replace(ordinary, `<p id="a">Same</p><p id="b">Same</p>`, `<p id="a"><b id="nested">Bold</b></p>`, 1), "3"), model.DocView{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := tc.current
			if current.XML == nil {
				current = tc.old
			}
			plan, err := codec.PlanUnchangedRange([]byte(tc.desired), tc.old, current)
			if err != nil || len(plan.Operations) != 0 {
				t.Fatalf("unsafe range: %+v, %v", plan, err)
			}
		})
	}
}

func TestUnchangedRangeAcceptsPlainSeparator(t *testing.T) {
	before := rangeView(t, `<h1 id="before">Before</h1><hr id="rule"/><p id="same">Same</p><p id="again">Same</p><h1 id="after">After</h1>`, "3")
	desired := []byte("# Before\n\nChanged\n\nSame\n\n# After\n")
	plan, err := defaultCodec().PlanUnchangedRange(desired, before, before)
	if err != nil || len(plan.Operations) != 1 || plan.Operations[0].BlockID != "rule" {
		t.Fatalf("plain separator could not participate in safe range: %+v, %v", plan, err)
	}
}

func TestSimulationDoesNotAdmitRangeFallback(t *testing.T) {
	codec := defaultCodec()
	const body = `<p id="same">Same</p><p id="again">Same</p><p id="kept"><u>Styled</u></p>`
	before := rangeView(t, body, "3")
	desired := []byte("Same\n\n<p><u>Styled</u></p>\n")
	report, err := codec.Simulate(desired, before, before)
	if err == nil || report.Converged || report.Steps != 0 {
		t.Fatalf("simulation expanded AI write authority: %+v, %v", report, err)
	}
}

func TestOverwriteTargetUsesCompleteReadableProjection(t *testing.T) {
	codec := defaultCodec()
	after := rangeView(t, `<title>Title</title><p id="a">Ready</p><p id="b"><u>Styled</u></p>`, "4")
	desired := []byte("Ready\n\n<p><u>Styled</u></p>\n")
	if err := codec.ValidateOverwriteTarget(desired); err != nil {
		t.Fatalf("readable overwrite target rejected: %v", err)
	}
	if !codec.MatchesOverwriteTarget(desired, after) || codec.MatchesOverwriteTarget([]byte("Ready\n"), after) {
		t.Fatal("overwrite verification did not require the complete target")
	}
	for _, invalid := range [][]byte{
		{0xff}, {'a', 0}, []byte("[unused]: https://example.com/\n"),
	} {
		if err := codec.ValidateOverwriteTarget(invalid); err == nil {
			t.Fatalf("invalid target accepted: %q", invalid)
		}
	}
}

func TestOverwriteTargetDoesNotAcceptLegacyOpaquePlaceholder(t *testing.T) {
	codec := defaultCodec()
	current, err := codec.Decode([]byte(`<p id="protected"><img src="token"/></p>`), "4", Options{ProjectionVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(current.Blocks) != 1 || !current.Blocks[0].Opaque {
		t.Fatalf("expected an opaque legacy projection: %+v", current.Blocks)
	}
	if codec.MatchesOverwriteTarget(current.Markdown, current) {
		t.Fatal("legacy placeholder text was treated as the underlying native resource")
	}
}
