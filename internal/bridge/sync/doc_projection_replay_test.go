package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
)

type replayDocCloud struct {
	*fixtureCloud
	image []byte
	edits []model.DocTextEdit
}

func (f *replayDocCloud) OpenDocMedia(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(f.image)), nil
}

func (f *replayDocCloud) Capabilities() []cloud.CapabilityGrant {
	return append(f.fixtureCloud.Capabilities(), cloud.CapabilityGrant{
		Descriptor:        model.OperationCapability{ID: "replay-text", Kind: model.OperationBlockUpdateTextBatch, Route: cloud.NativeDocTextRoute},
		CLISourceRevision: cloud.CLIRevision, Evidence: "offline fixture", Verified: true,
	})
}

func (f *replayDocCloud) CheckDocBlockPlan(context.Context, string, string, []model.DocTextEdit, [][]string) error {
	return nil
}

func (f *replayDocCloud) ApplyDoc(ctx context.Context, token, revision string, ops []model.Operation) (cloud.ApplyResult, error) {
	if ops[0].Kind != model.OperationBlockUpdateTextBatch {
		return f.fixtureCloud.ApplyDoc(ctx, token, revision, ops)
	}
	var p model.OperationPayload
	if err := json.Unmarshal(ops[0].Payload, &p); err != nil {
		return cloud.ApplyResult{}, err
	}
	f.writes++
	f.edits = append(f.edits, p.DocTextEdits...)
	for _, edit := range p.DocTextEdits {
		before := `<p id="` + edit.BlockID + `">` + edit.Before + `</p>`
		after := `<p id="` + edit.BlockID + `">` + edit.After + `</p>`
		if !strings.Contains(f.xml, before) {
			return cloud.ApplyResult{}, model.ErrUnknownResult
		}
		f.xml = strings.Replace(f.xml, before, after, 1)
	}
	f.revision++
	return fixtureDocReceipt(token, ops[0], f.revision), nil
}

func TestDocumentReplayWithHistoricalImageAlias(t *testing.T) {
	for _, tc := range []struct {
		name, text                                                   string
		unknownAlias, newSave, remoteEdit, ambiguous, pendingArchive bool
		retained, renumber, nextSave, pastPage                       bool
		wantWrites                                                   int
	}{
		{name: "repeat from the editor", text: "accepted text"},
		{name: "repeat before history is archived", text: "accepted text", pendingArchive: true},
		{name: "repeat while the cloud advances", text: "accepted text", remoteEdit: true},
		{name: "edit one block", text: "new local text", wantWrites: 1},
		{name: "preserve an independent cloud edit across editor saves", text: "new local text", remoteEdit: true, nextSave: true, wantWrites: 1},
		{name: "accepted history older than one page", text: "accepted text", pastPage: true},
		{name: "retained token contradicts equal-byte position", text: "new local text", retained: true},
		{name: "retain a draft with changed list numbering", text: "accepted text", renumber: true},
		{name: "missing image identity", text: "accepted text", unknownAlias: true},
		{name: "different identities for repeated old image", text: "new local text", ambiguous: true},
		{name: "new save wins publication", text: "accepted text", newSave: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, engine, source, entry := setup(t, model.KindDocx)
			f := &replayDocCloud{fixtureCloud: source, image: stageFixtureImage(t, s)}
			engine.source, engine.opt.DocumentMediaWriteEnabled = f, true
			const prefix = `<title id="doc">Replay</title><pre id="code" lang="sh"><code>echo 1` + "\n" + `echo 2</code></pre>`
			f.revision++
			f.xml = prefix + `<p id="edit">before first upload</p><p id="other">cloud text</p><img id="oldImage" src="oldMedia" name="old.png" mime="image/png"/>`
			if tc.ambiguous {
				f.xml += `<img id="oldImage2" src="oldMedia" name="old.png" mime="image/png"/>`
			}
			if tc.retained {
				f.xml += `<img id="oldImage2" src="newMedia" name="new.jpg" mime="image/jpeg"/>`
			}
			if tc.renumber {
				f.xml += `<ol><li id="listItem" seq="1"><p>First item</p></li></ol>`
			}
			old, projection, err := engine.fetchDoc(bg, entry.Token)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := s.OfferRemote(bg, entry.ID, entry.Generation, old, old.Markdown)
			if err != nil {
				t.Fatal(err)
			}
			entry, err = s.CommitPublication(bg, candidate)
			if err != nil {
				t.Fatal(err)
			}
			alias := projection.Assets[0].Path
			oldDraft := "<pre lang=\"sh\"><code>echo 1<br/>echo 2</code></pre>\n\naccepted text\n\ncloud text\n\n<img src=\"./" + alias + "\"/>\n"
			if tc.ambiguous {
				oldDraft += "\n<img src=\"./" + alias + "\"/>\n"
			}
			if tc.retained {
				oldDraft += "\n<img src=\"./" + projection.Assets[1].Path + "\"/>\n"
			}
			if tc.renumber {
				oldDraft += "\n1. First item\n"
			}
			_, first, err := s.Stage(bg, entry.ID, nil, strings.NewReader(oldDraft))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.Prepare(bg, first.ID); err != nil {
				t.Fatal(err)
			}
			f.revision++
			f.xml = prefix + `<p id="edit">accepted text</p><p id="other">cloud text</p><img id="image" src="newMedia" name="new.jpg" mime="image/jpeg"/>`
			if tc.ambiguous {
				f.xml += `<img id="image2" src="otherMedia" name="other.jpg" mime="image/jpeg"/>`
			}
			if tc.retained {
				f.xml += `<img id="image2" src="otherMedia" name="other.jpg" mime="image/jpeg"/>`
			}
			if tc.renumber {
				f.xml += `<ol><li id="listItem" seq="1"><p>First item</p></li></ol>`
			}
			accepted, actual, err := engine.fetchDoc(bg, entry.Token)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err = s.Confirm(bg, first.ID, accepted)
			if err != nil {
				t.Fatal(err)
			}
			entry, err = s.CommitPublication(bg, candidate)
			if err != nil {
				t.Fatal(err)
			}
			scope, err := s.Scope(bg)
			if err != nil {
				t.Fatal(err)
			}
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repo, err := history.Open(bg, history.Options{Dir: filepath.Join(dir, "history"), ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash})
			if err != nil {
				t.Fatal(err)
			}
			if tc.pastPage {
				for i := 0; i < 34; i++ {
					entry = stageContent(t, s, entry, "archived save "+strconv.Itoa(i)+"\n")
				}
			}
			if !tc.pendingArchive {
				if _, err = repo.Ingest(bg, s); err != nil {
					t.Fatal(err)
				}
			}
			engine.deps.DocHistory = func(context.Context) (*history.Repository, error) { return repo, nil }
			draft := strings.Replace(oldDraft, "accepted text", tc.text, 1)
			if tc.unknownAlias {
				draft = strings.Replace(draft, alias, ".drivebridge-assets/unknown.png", 1)
			}
			if tc.renumber {
				draft = strings.Replace(draft, "1. First item", "7. First item", 1)
			}
			if tc.remoteEdit {
				f.revision++
				f.xml = strings.Replace(f.xml, ">cloud text</p>", ">independent edit</p>", 1)
			}
			if tc.newSave {
				engine.publisher = PublisherFunc(func(ctx context.Context, c model.PublishCandidate) error {
					stageContent(t, s, entry, "newer draft\n")
					_, err := s.CommitPublication(ctx, c)
					return err
				})
			}
			entry, retryJob, err := s.Stage(bg, entry.ID, nil, strings.NewReader(draft))
			if err != nil {
				t.Fatal(err)
			}
			err = engine.SyncEntry(bg, entry.ID)
			got, readErr := s.Entry(bg, entry.ID)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if f.writes != tc.wantWrites {
				journal, _ := s.Journal(bg, retryJob.ID)
				t.Fatalf("cloud writes=%d, want %d, err=%v, diagnostic=%+v", f.writes, tc.wantWrites, err, journal.Diagnostic)
			}
			switch {
			case tc.unknownAlias || tc.ambiguous || tc.retained || tc.renumber:
				if !errors.Is(err, model.ErrUnsupportedContent) || got.Status != model.StatusBlocked || blobText(t, s, got.Local) != draft {
					t.Fatalf("unresolved alias did not preserve the draft: state=%s error=%v", got.Status, err)
				}
				journal, err := s.Journal(bg, retryJob.ID)
				kind := "historical_image_unverified"
				if tc.renumber {
					kind = "historical_projection_unverified"
				}
				if err != nil || journal.Diagnostic == nil || journal.Diagnostic.Kind != kind {
					t.Fatalf("missing alias diagnostic: %+v, %v", journal.Diagnostic, err)
				}
				if journal.CanOverwrite(got) {
					t.Fatal("whole-document overwrite was offered for an unverified old image alias")
				}
			case tc.newSave:
				if !errors.Is(err, model.ErrGenerationChanged) || blobText(t, s, got.Local) != "newer draft\n" {
					t.Fatalf("publication displaced a newer edit: state=%s error=%v", got.Status, err)
				}
			default:
				if err != nil || got.Status != model.StatusSynced || !strings.Contains(blobText(t, s, got.Local), actual.Assets[0].Path) {
					t.Fatalf("completed draft did not publish the current image alias: state=%s error=%v", got.Status, err)
				}
				if tc.wantWrites > 0 && (len(f.edits) != 1 || f.edits[0].BlockID != "edit" || f.edits[0].After != tc.text) {
					t.Fatalf("write targeted unexpected blocks: %+v", f.edits)
				}
				if tc.remoteEdit && !strings.Contains(f.xml, `<p id="other">independent edit</p>`) {
					t.Fatal("the independent cloud edit was lost")
				}
				if !strings.Contains(f.xml, `<img id="image" src="newMedia"`) {
					t.Fatal("the current image identity was lost")
				}
				if tc.nextSave {
					repeat := stageContent(t, s, got, draft)
					if err := engine.SyncEntry(bg, repeat.ID); err != nil || f.writes != 1 {
						t.Fatalf("same stale editor draft wrote again: error=%v writes=%d", err, f.writes)
					}
					again := strings.Replace(draft, tc.text, "another local edit", 1)
					repeat = stageContent(t, s, repeat, again)
					if err := engine.SyncEntry(bg, repeat.ID); err != nil || f.writes != 2 || f.edits[1].BlockID != "edit" ||
						!strings.Contains(f.xml, `<p id="other">independent edit</p>`) {
						t.Fatalf("next stale editor edit did not preserve the independent edit: error=%v writes=%d", err, f.writes)
					}
				}
			}
		})
	}
}
