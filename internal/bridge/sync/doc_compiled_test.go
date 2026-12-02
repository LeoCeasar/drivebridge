package syncer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/model"
)

type compiledDocCloud struct {
	*fixtureCloud
	protectSiblings  bool
	wrongReadback    bool
	checks           int
	operations       []string
	image            []byte
	mediaReads       int
	interrupt        bool
	driftBeforeWrite bool
}

func (f *compiledDocCloud) OpenDocMedia(_ context.Context, token string) (io.ReadCloser, error) {
	if token != "stableImage" {
		return nil, model.ErrIdentityChanged
	}
	f.mediaReads++
	return io.NopCloser(bytes.NewReader(f.image)), nil
}

func (f *compiledDocCloud) Capabilities() []cloud.CapabilityGrant {
	return append(f.fixtureCloud.Capabilities(), cloud.CapabilityGrant{
		Descriptor:        model.OperationCapability{ID: "fixture-text-batch", Kind: "block_update_text_batch", Route: "docs_native_text"},
		CLISourceRevision: cloud.CLIRevision, Evidence: "offline fixture", Verified: true,
	})
}

func (f *compiledDocCloud) CheckDocBlockPlan(_ context.Context, _, _ string, edits []model.DocTextEdit, ranges [][]string) error {
	f.checks++
	if f.protectSiblings || len(edits) != 2 || len(ranges) != 1 || strings.Join(ranges[0], ",") != "first,second" {
		return model.ErrUnsupportedContent
	}
	if f.driftBeforeWrite {
		f.xml = strings.ReplaceAll(f.xml, ">cloud before</p>", ">cloud after</p>")
		f.revision++
		f.driftBeforeWrite = false
	}
	return nil
}

func (f *compiledDocCloud) ApplyDoc(ctx context.Context, token, rev string, ops []model.Operation) (cloud.ApplyResult, error) {
	op := ops[0]
	f.operations = append(f.operations, op.Kind)
	if op.Kind != "block_update_text_batch" {
		return f.fixtureCloud.ApplyDoc(ctx, token, rev, ops)
	}
	f.writes++
	f.revision++
	f.xml = strings.ReplaceAll(f.xml, `>alpha one</p>`, `>alpha updated</p>`)
	f.xml = strings.ReplaceAll(f.xml, `>beta two</p>`, `>beta updated</p>`)
	if f.wrongReadback {
		f.xml = strings.ReplaceAll(f.xml, `id="a"`, `id="changed"`)
	}
	if f.interrupt {
		f.readErr = context.DeadlineExceeded
		f.interrupt = false
	}
	return cloud.ApplyResult{Revision: strconv.Itoa(f.revision)}, nil
}

func TestCompiledDocumentPreflightsAllStepsAndPreservesExistingIDs(t *testing.T) {
	for _, name := range []string{"entire mixed plan", "retained image", "protected deletion", "unexpected readback", "resume undelivered readback", "recompile after remote edit"} {
		t.Run(name, func(t *testing.T) {
			s, e, source, entry := setup(t, model.KindDocx)
			f := &compiledDocCloud{fixtureCloud: source, protectSiblings: name == "protected deletion", wrongReadback: name == "unexpected readback", interrupt: name == "resume undelivered readback", driftBeforeWrite: name == "recompile after remote edit"}
			e.source = f
			source.xml = `<title id="doc">Title</title><p id="a">alpha one</p><p id="left">Before</p><hr id="first"/><hr id="second"/><p id="right">After</p><p id="b">beta two</p>`
			if name == "retained image" {
				f.image = stageFixtureImage(t, s)
				source.xml += `<img id="imageID" src="stableImage" mime="image/png" name="plot.png"/>`
			}
			if f.driftBeforeWrite {
				source.xml += `<p id="keep">Keep this</p><p id="cloud">cloud before</p>`
			}
			snapshot, view, err := e.fetchDoc(bg, entry.Token)
			if err != nil {
				t.Fatal(err)
			}
			publication, err := s.OfferRemote(bg, entry.ID, entry.Generation, snapshot, snapshot.Markdown)
			if err != nil {
				t.Fatal(err)
			}
			entry, err = s.CommitPublication(bg, publication)
			if err != nil {
				t.Fatal(err)
			}
			desired := "alpha updated\n\nBefore\n\n---\n\nAfter\n\nbeta updated\n"
			if name == "retained image" {
				if len(view.Assets) != 1 || f.mediaReads != 1 {
					t.Fatalf("expected one initial cached image: assets=%d reads=%d", len(view.Assets), f.mediaReads)
				}
				desired += "\n" + string(view.Markdown[view.Blocks[len(view.Blocks)-1].Start:])
			}
			if name == "recompile after remote edit" {
				desired += "\nKeep this\n\ncloud before\n"
			}
			entry = stageContent(t, s, entry, desired)
			err = e.SyncEntry(bg, entry.ID)
			if name == "resume undelivered readback" {
				if !errors.Is(err, model.ErrUnknownResult) || f.writes != 1 {
					t.Fatalf("expected first provider write to await readback: err=%v writes=%v", err, f.operations)
				}
				f.readErr = nil
				e.opt.Now = func() time.Time { return time.Now().Add(time.Hour) }
				err = e.Retry(bg, entry.ID)
			}
			if name == "recompile after remote edit" {
				if !errors.Is(err, model.ErrVersionChanged) || f.writes != 0 {
					t.Fatalf("stale plan dispatched: err=%v writes=%v", err, f.operations)
				}
				e.opt.Now = func() time.Time { return time.Now().Add(time.Hour) }
				err = e.Retry(bg, entry.ID)
				if !strings.Contains(f.xml, `<p id="cloud">cloud after</p>`) {
					t.Fatal("remote edit was lost during planning")
				}
			}
			switch name {
			case "protected deletion":
				if !errors.Is(err, model.ErrUnsupportedContent) || f.checks == 0 || f.writes != 0 {
					t.Fatalf("an unverified deletion dispatched: error=%v checks=%d writes=%v", err, f.checks, f.operations)
				}
			case "unexpected readback":
				if !errors.Is(err, model.ErrUnknownResult) || f.writes != 1 {
					t.Fatalf("expected unknown result after one write: err=%v writes=%v", err, f.operations)
				}
				if again := e.SyncEntry(bg, entry.ID); !errors.Is(again, model.ErrUnknownResult) || f.writes != 1 {
					t.Fatalf("an unverifiable action was replayed: error=%v writes=%v", again, f.operations)
				}
			default:
				current, getErr := s.Entry(bg, entry.ID)
				if err != nil || getErr != nil || current.Status != model.StatusSynced || len(f.operations) != 2 || f.operations[0] != "block_update_text_batch" ||
					!strings.Contains(f.xml, `<p id="a">alpha updated</p>`) || !strings.Contains(f.xml, `<p id="b">beta updated</p>`) ||
					!strings.Contains(f.xml, `<hr id="first"/>`) || strings.Contains(f.xml, `id="second"`) {
					t.Fatalf("complete target did not converge: error=%v/%v state=%v writes=%v body=%s", err, getErr, current.Status, f.operations, f.xml)
				}
				if name == "retained image" && (f.mediaReads != 1 || !strings.Contains(f.xml, `id="imageID" src="stableImage"`)) {
					t.Fatalf("unchanged image was transferred again or rewritten: reads=%d xml=%s", f.mediaReads, f.xml)
				}
			}
		})
	}
}

type compiledImageCloud struct{ *docMediaFixture }

func (f *compiledImageCloud) Capabilities() []cloud.CapabilityGrant {
	return (&compiledDocCloud{fixtureCloud: f.fixtureCloud}).Capabilities()
}

func (f *compiledImageCloud) CheckDocBlockPlan(_ context.Context, _, _ string, edits []model.DocTextEdit, ranges [][]string) error {
	if len(edits) != 1 || edits[0].BlockID != "text" || len(ranges) != 0 {
		return model.ErrUnsupportedContent
	}
	return nil
}

func (f *compiledImageCloud) ApplyDoc(ctx context.Context, token, revision string, ops []model.Operation) (cloud.ApplyResult, error) {
	if len(ops) != 1 || ops[0].Kind != model.OperationBlockUpdateTextBatch {
		return f.fixtureCloud.ApplyDoc(ctx, token, revision, ops)
	}
	f.writes++
	f.revision++
	f.xml = strings.Replace(f.xml, `>intro</p>`, `>updated intro</p>`, 1)
	return cloud.ApplyResult{Revision: strconv.Itoa(f.revision)}, nil
}

func TestCompiledDocumentBatchesTextAndInsertsLocalImage(t *testing.T) {
	s, e, source, entry := setup(t, model.KindDocx)
	f := &compiledImageCloud{&docMediaFixture{source, stageFixtureImage(t, s)}}
	e.source, e.opt.DocumentMediaWriteEnabled = f, true
	source.xml = `<title id="doc">Title</title><p id="text">intro</p><p id="a">alpha one</p><p id="b">beta two</p>`
	snapshot, _, err := e.fetchDoc(bg, entry.Token)
	if err != nil {
		t.Fatal(err)
	}
	publication, err := s.OfferRemote(bg, entry.ID, entry.Generation, snapshot, snapshot.Markdown)
	if err != nil {
		t.Fatal(err)
	}
	entry, err = s.CommitPublication(bg, publication)
	if err != nil {
		t.Fatal(err)
	}
	stageContent(t, s, entry, "updated intro\n\nalpha one\n\n![chart](./plot.png)\n\nbeta two\n")
	err = e.SyncEntry(bg, entry.ID)
	current, getErr := s.Entry(bg, entry.ID)
	if err != nil || getErr != nil || current.Status != model.StatusSynced || f.writes != 2 ||
		!strings.Contains(f.xml, `<p id="text">updated intro</p><p id="a">alpha one</p><img id="imageChild"`) {
		t.Fatalf("mixed text/image job did not converge: state=%s writes=%d error=%v/%v", current.Status, f.writes, err, getErr)
	}
}
