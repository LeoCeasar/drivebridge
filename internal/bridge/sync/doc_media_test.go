package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

type docMediaFixture struct {
	*fixtureCloud
	imageBytes []byte
}

type mediaOverwriteFixture struct {
	*overwriteCloud
	imageBytes []byte
	wrongBytes bool
}

func (f *mediaOverwriteFixture) OpenDocMedia(_ context.Context, token string) (io.ReadCloser, error) {
	if token == "replacementToken" && f.wrongBytes {
		return io.NopCloser(bytes.NewReader([]byte("unexpected bytes"))), nil
	}
	if token != "originalToken" && token != "replacementToken" {
		return nil, model.ErrIdentityChanged
	}
	return io.NopCloser(bytes.NewReader(f.imageBytes)), nil
}

func (f *mediaOverwriteFixture) ApplyDocWithMedia(_ context.Context, _, revision string, ops []model.Operation, staged map[string][]byte) (cloud.ApplyResult, error) {
	if len(ops) != 1 || ops[0].Kind != model.OperationDocOverwrite || ops[0].BlockID != "left" || revision != strconv.Itoa(f.revision) {
		return cloud.ApplyResult{}, model.ErrUnsupportedContent
	}
	var payload model.OperationPayload
	if err := json.Unmarshal(ops[0].Payload, &payload); err != nil || payload.EndBlockID != "right" || payload.Markdown != "" ||
		!strings.Contains(payload.XML, `<img src="originalToken" caption="chart"`) || len(staged) != 0 || len(payload.DocMedia) != 1 {
		return cloud.ApplyResult{}, model.ErrUnsupportedContent
	}
	f.xml = `<title id="doc">Test</title><p id="new">same</p><img id="copied" src="replacementToken" mime="image/png" name="plot.png" caption="chart&#xA;"/>`
	f.writes++
	f.revision++
	return cloud.ApplyResult{Revision: strconv.Itoa(f.revision)}, nil
}

func (f *docMediaFixture) OpenDocMedia(_ context.Context, token string) (io.ReadCloser, error) {
	if token != "imageToken" {
		return nil, model.ErrIdentityChanged
	}
	return io.NopCloser(bytes.NewReader(f.imageBytes)), nil
}

func (f *docMediaFixture) ApplyDocWithMedia(_ context.Context, _, revision string, ops []model.Operation, staged map[string][]byte) (cloud.ApplyResult, error) {
	if len(ops) != 1 || ops[0].Kind != model.OperationBlockInsertAfter || ops[0].AfterBlockID != "a" || revision != strconv.Itoa(f.revision) {
		return cloud.ApplyResult{}, model.ErrUnsupportedContent
	}
	var payload model.OperationPayload
	if err := json.Unmarshal(ops[0].Payload, &payload); err != nil ||
		!strings.Contains(payload.XML, `caption="chart"`) || !matchFixtureStage(staged, f.imageBytes) {
		return cloud.ApplyResult{}, model.ErrUnsupportedContent
	}
	f.xml = strings.Replace(f.xml, `<p id="b">beta two</p>`,
		`<img id="imageChild" src="imageToken" mime="image/png" name="plot.png" caption="chart&#xA;"/><p id="b">beta two</p>`, 1)
	f.writes++
	f.revision++
	return cloud.ApplyResult{Revision: strconv.Itoa(f.revision)}, nil
}

func (f *docMediaFixture) CreateDocWithMedia(_ context.Context, parent, title string, body []byte, staged map[string][]byte) (cloud.Document, error) {
	if !bytes.Contains(body, []byte(`caption="chart"`)) || !matchFixtureStage(staged, f.imageBytes) {
		return cloud.Document{}, model.ErrUnsupportedContent
	}
	f.xml = `<title id="doc">` + title +
		`</title><p id="a">alpha one</p><img id="imageChild" src="imageToken" mime="image/png" name="plot.png" caption="chart&#xA;"/><p id="b">beta two</p>`
	f.creates++
	f.revision = 1
	f.items = append(f.items, larkcli.DriveItem{Token: "created", Name: title, Type: "docx", ParentToken: parent})
	return cloud.Document{Token: "created", Revision: "1"}, nil
}

func matchFixtureStage(staged map[string][]byte, image []byte) bool {
	if len(staged) != 1 {
		return false
	}
	for name, body := range staged {
		return strings.HasSuffix(name, ".png") && bytes.Equal(body, image)
	}
	return false
}

func stageFixtureImage(t *testing.T, s *store.Store) []byte {
	t.Helper()
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	file, err := s.EnsureEntry(bg, "plot.png", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StageLocalOnly(bg, file.ID, nil, bytes.NewReader(picture.Bytes())); err != nil {
		t.Fatal(err)
	}
	return picture.Bytes()
}

func TestNativeDocumentSyncUploadsStandaloneLocalImageWithoutRewritingNeighbors(t *testing.T) {
	s, e, source, entry := setup(t, model.KindDocx)
	e.opt.DocumentMediaWriteEnabled = true
	e.source = &docMediaFixture{source, stageFixtureImage(t, s)}
	stageContent(t, s, entry, "alpha one\n\n![chart](./plot.png)\n\nbeta two\n")
	if err := e.SyncEntry(bg, entry.ID); err != nil {
		t.Fatal(err)
	}
	current, err := s.Entry(bg, entry.ID)
	if err != nil || current.Status != model.StatusSynced || source.writes != 1 ||
		!strings.Contains(source.xml, `<p id="a">alpha one</p><img id="imageChild"`) ||
		!strings.Contains(source.xml, `<p id="b">beta two</p>`) {
		t.Fatalf("expected one verified image insertion, got status=%s writes=%d err=%v", current.Status, source.writes, err)
	}
}

func TestCreateNativeImageDocumentCompletesFromFullReadback(t *testing.T) {
	s, e, source, _ := setup(t, model.KindDocx)
	e.opt.DocumentMediaWriteEnabled = true
	e.source = &docMediaFixture{source, stageFixtureImage(t, s)}
	entry, err := s.EnsureEntry(bg, "new.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	stageContent(t, s, entry, "alpha one\n\n![chart](plot.png)\n\nbeta two\n")
	if err := e.SyncEntry(bg, entry.ID); err != nil {
		t.Fatal(err)
	}
	current, err := s.Entry(bg, entry.ID)
	if err != nil || current.Status != model.StatusSynced || source.creates != 1 || source.writes != 0 || current.Token != "created" {
		t.Fatalf("expected one verified creation, got status=%s creates=%d updates=%d err=%v", current.Status, source.creates, source.writes, err)
	}
}

func TestDocOverwriteRetainsNativeImageAndChecksBytesBeforeConfirmation(t *testing.T) {
	for _, scenario := range []string{"retained bytes", "different bytes"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, source, entry := setup(t, model.KindDocx)
			e.opt.DocumentMediaWriteEnabled = true
			e.source = &mediaOverwriteFixture{&overwriteCloud{fixtureCloud: source}, stageFixtureImage(t, s), scenario == "different bytes"}
			source.xml = `<title id="doc">Test</title><p id="left">same</p><img id="old" src="originalToken" mime="image/png" name="plot.png" caption="chart&#xA;"/><p id="right">same</p>`
			snapshot, view, err := e.fetchDoc(bg, entry.Token)
			if err != nil || len(view.Assets) != 1 {
				t.Fatalf("baseline media: assets=%d err=%v", len(view.Assets), err)
			}
			publication, err := s.OfferRemote(bg, entry.ID, entry.Generation, snapshot, snapshot.Markdown)
			if err != nil {
				t.Fatal(err)
			}
			entry, err = s.CommitPublication(bg, publication)
			if err != nil {
				t.Fatal(err)
			}
			entry = stageContent(t, s, entry, `same`+"\n\n"+`<img src="`+view.Assets[0].Path+`"/>`+"\n")
			jobs, err := s.Pending(bg)
			if err != nil || len(jobs) != 1 {
				t.Fatalf("pending jobs: %d err=%v", len(jobs), err)
			}
			job := jobs[0]
			if _, _, err := s.Prepare(bg, job.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.PauseJobWithDiagnostic(bg, job.ID, model.StatusBlocked, "unsupported_content",
				&model.SyncDiagnostic{Kind: "ambiguous_mapping"}); err != nil {
				t.Fatal(err)
			}
			preview, err := e.PreviewDocOverwrite(bg, job.ID)
			if err != nil || preview.AssetCount != 1 || source.writes != 0 {
				t.Fatalf("preview assets=%d writes=%d err=%v", preview.AssetCount, source.writes, err)
			}
			err = e.OverwriteDoc(bg, model.DocOverwriteRequest{JobID: job.ID, ExpectedGeneration: preview.Generation,
				ExpectedRemoteRevision: preview.RemoteRevision, Confirm: true})
			current, readErr := s.Entry(bg, entry.ID)
			if scenario == "different bytes" {
				if !errors.Is(err, model.ErrUnknownResult) || readErr != nil || current.Status != model.StatusAwaitingVerification || source.writes != 1 {
					t.Fatalf("unexpected readback outcome: status=%s writes=%d err=%v/%v", current.Status, source.writes, err, readErr)
				}
				if err := e.SyncEntry(bg, entry.ID); !errors.Is(err, model.ErrUnknownResult) || source.writes != 1 {
					t.Fatalf("an unverified overwrite was repeated: writes=%d error=%v", source.writes, err)
				}
				return
			}
			if err != nil || readErr != nil || current.Status != model.StatusSynced || source.writes != 1 || current.Token != entry.Token {
				t.Fatalf("retained image did not sync: status=%s writes=%d err=%v/%v", current.Status, source.writes, err, readErr)
			}
		})
	}
}

func TestDocumentFullPreflightStopsBeforeAnExecutableFirstWrite(t *testing.T) {
	s, e, source, entry := setup(t, model.KindDocx)
	source.xml = `<title id="doc">Title</title><p id="anchor">Anchor</p>`
	snapshot, _, err := e.saveDoc(bg, cloud.Document{Token: entry.Token, Revision: "1", XML: []byte(source.xml)})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := s.OfferRemote(bg, entry.ID, entry.Generation, snapshot, snapshot.Markdown)
	if err != nil {
		t.Fatal(err)
	}
	entry, err = s.CommitPublication(bg, candidate)
	if err != nil {
		t.Fatal(err)
	}
	stageContent(t, s, entry, "Anchor\n\none<br><br>two\n\n- item\n")
	if err := e.SyncEntry(bg, entry.ID); err == nil || source.writes != 0 {
		t.Fatalf("incomplete plan dispatched: writes=%d err=%v", source.writes, err)
	}
}

func TestUpgradeReplansAnUnsentBlockedDocumentOnce(t *testing.T) {
	s, _, _, entry := setup(t, model.KindDocx)
	entry = stageContent(t, s, entry, "A pending edit\n")
	jobs, _ := s.Pending(bg)
	if len(jobs) != 1 {
		t.Fatalf("pending jobs: %v", jobs)
	}
	job := jobs[0]
	pause := func() {
		t.Helper()
		if _, _, err := s.Prepare(bg, job.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.PauseJobWithDiagnostic(bg, job.ID, model.StatusBlocked, "unsupported_content",
			&model.SyncDiagnostic{Kind: "protected_cloud_block"}); err != nil {
			t.Fatal(err)
		}
	}
	pause()
	if err := s.ReplanUnsentDocsAfterPlannerUpgrade(bg); err != nil {
		t.Fatal(err)
	}
	state, _ := s.Job(bg, job.ID)
	if state.State != model.StatusQueued || state.Generation != entry.Generation {
		t.Fatalf("not requeued intact: %+v", state)
	}
	pause()
	if err := s.ReplanUnsentDocsAfterPlannerUpgrade(bg); err != nil {
		t.Fatal(err)
	}
	state, _ = s.Job(bg, job.ID)
	if state.State != model.StatusBlocked {
		t.Fatalf("an already re-evaluated task was requeued: %+v", state)
	}
}
