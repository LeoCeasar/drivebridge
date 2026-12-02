package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/model"
)

type overwriteCloud struct {
	*fixtureCloud
	refuse, wrongReadback bool
}

type rangeReplaceCloud struct {
	*fixtureCloud
	changeOnRead, reads int
}

func (f *rangeReplaceCloud) FetchDoc(ctx context.Context, token, revision string) (cloud.Document, error) {
	f.reads++
	if f.reads == f.changeOnRead {
		f.xml = strings.Replace(f.xml, ">Before</p>", ">Updated remotely</p>", 1)
		f.revision++
	}
	return f.fixtureCloud.FetchDoc(ctx, token, revision)
}

func (f *rangeReplaceCloud) Capabilities() []cloud.CapabilityGrant {
	return append(f.fixtureCloud.Capabilities(), cloud.CapabilityGrant{
		Descriptor:        model.OperationCapability{ID: "fixture-range", Kind: model.OperationBlockReplaceRange, Route: cloud.ShortcutXMLRoute},
		CLISourceRevision: cloud.CLIRevision, Evidence: "fixture", Verified: true,
	})
}

func (f *rangeReplaceCloud) ApplyDoc(ctx context.Context, token, revision string, ops []model.Operation) (cloud.ApplyResult, error) {
	if len(ops) != 1 || ops[0].Kind != model.OperationBlockReplaceRange {
		return f.fixtureCloud.ApplyDoc(ctx, token, revision, ops)
	}
	var payload model.OperationPayload
	if err := json.Unmarshal(ops[0].Payload, &payload); err != nil || revision != strconv.Itoa(f.revision) ||
		ops[0].BlockID != "left" || payload.EndBlockID != "right" || payload.XML != "<p>same</p>" {
		return cloud.ApplyResult{}, model.ErrUnsupportedContent
	}
	f.xml = strings.Replace(f.xml, `<p id="left">same</p><p id="right">same</p>`, `<p id="replaced">same</p>`, 1)
	f.writes++
	f.revision++
	return cloud.ApplyResult{Revision: strconv.Itoa(f.revision)}, nil
}

func TestDocRangeFallbackAutomaticallyWritesOnlyTheAmbiguousSpan(t *testing.T) {
	t.Run("only the selected span changes", func(t *testing.T) {
		testDocRangeFallback(t, 0)
	})
	t.Run("fresh remote edit stops dispatch", func(t *testing.T) {
		testDocRangeFallback(t, 3)
	})
}

func testDocRangeFallback(t *testing.T, changeOnRead int) {
	t.Helper()
	s, e, source, entry := setup(t, model.KindDocx)
	e.source = &rangeReplaceCloud{fixtureCloud: source, changeOnRead: changeOnRead}
	const prefix, suffix = `<title id="doc">Test</title><p id="head">Before</p>`, `<p id="tail">After</p>`
	source.xml = prefix + `<p id="left">same</p><p id="right">same</p>` + suffix
	snapshot, _, err := e.saveDoc(bg, cloud.Document{Token: entry.Token, Revision: strconv.Itoa(source.revision), XML: []byte(source.xml)})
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
	stageContent(t, s, entry, "Before\n\nsame\n\nAfter\n")
	err = e.SyncEntry(bg, entry.ID)
	if changeOnRead != 0 {
		if !errors.Is(err, model.ErrVersionChanged) || source.writes != 0 {
			t.Fatalf("range mutated a document that already changed: writes=%d error=%v", source.writes, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.Entry(bg, entry.ID)
	if err != nil || current.Status != model.StatusSynced || source.writes != 1 ||
		source.xml != prefix+`<p id="replaced">same</p>`+suffix {
		t.Fatalf("localized write did not converge: status=%s writes=%d err=%v", current.Status, source.writes, err)
	}
}

func (f *overwriteCloud) Capabilities() []cloud.CapabilityGrant {
	return append(f.fixtureCloud.Capabilities(), cloud.CapabilityGrant{
		Descriptor:        model.OperationCapability{ID: "fixture-overwrite", Kind: model.OperationDocOverwrite, Route: cloud.ShortcutMarkdownRoute},
		CLISourceRevision: cloud.CLIRevision, Evidence: "fixture", Verified: true,
	})
}

func (f *overwriteCloud) ApplyDoc(ctx context.Context, token, revision string, ops []model.Operation) (cloud.ApplyResult, error) {
	if len(ops) != 1 || ops[0].Kind != model.OperationDocOverwrite {
		return f.fixtureCloud.ApplyDoc(ctx, token, revision, ops)
	}
	if f.refuse || revision != strconv.Itoa(f.revision) {
		return cloud.ApplyResult{}, errors.Join(cloud.ErrNotDispatched, model.ErrVersionChanged)
	}
	var payload model.OperationPayload
	if err := json.Unmarshal(ops[0].Payload, &payload); err != nil || strings.TrimSpace(payload.Markdown) != "same" {
		return cloud.ApplyResult{}, model.ErrUnsupportedContent
	}
	f.writes++
	f.revision++
	if f.wrongReadback {
		f.xml = `<title id="doc">Test</title><p id="new">incorrect</p>`
	} else {
		f.xml = `<title id="doc">Test</title><p id="new">same</p>`
	}
	return cloud.ApplyResult{Revision: strconv.Itoa(f.revision)}, nil
}

func TestDocOverwriteRequiresConfirmationAndPreservesUnknownResult(t *testing.T) {
	for _, scenario := range []string{"confirmed", "remote changed", "local changed", "readback mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, source, entry := setup(t, model.KindDocx)
			writes := &overwriteCloud{fixtureCloud: source}
			e.source = writes
			source.xml = `<title id="doc">Test</title><p id="left">same</p><p id="right">same</p>`
			sn, _, err := e.saveDoc(bg, cloud.Document{Token: entry.Token, Revision: strconv.Itoa(source.revision), XML: []byte(source.xml)})
			if err != nil {
				t.Fatal(err)
			}
			offered, err := s.OfferRemote(bg, entry.ID, entry.Generation, sn, sn.Markdown)
			if err != nil {
				t.Fatal(err)
			}
			entry, err = s.CommitPublication(bg, offered)
			if err != nil {
				t.Fatal(err)
			}
			stageContent(t, s, entry, "same\n")
			if err := e.SyncEntry(bg, entry.ID); !errors.Is(err, model.ErrUnsupportedContent) || source.writes != 0 {
				t.Fatalf("fixture must pause without a write: %v (writes=%d)", err, source.writes)
			}
			pending, err := s.Pending(bg)
			if err != nil || len(pending) != 1 {
				t.Fatalf("pending jobs %d, %v", len(pending), err)
			}
			job := pending[0]
			preview, err := e.PreviewDocOverwrite(bg, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			req := model.DocOverwriteRequest{JobID: job.ID, ExpectedGeneration: preview.Generation, ExpectedRemoteRevision: preview.RemoteRevision}
			if err := e.OverwriteDoc(bg, req); err == nil || source.writes != 0 {
				t.Fatal("an unconfirmed request wrote to the cloud")
			}
			req.Confirm = true
			switch scenario {
			case "remote changed":
				source.revision++
			case "local changed":
				current, err := s.Entry(bg, entry.ID)
				if err != nil {
					t.Fatal(err)
				}
				stageContent(t, s, current, "newer local version\n")
			case "readback mismatch":
				writes.wrongReadback = true
			}
			err = e.OverwriteDoc(bg, req)
			switch scenario {
			case "confirmed":
				current, readErr := s.Entry(bg, entry.ID)
				if err != nil || readErr != nil || current.Status != model.StatusSynced || source.writes != 1 || current.Token != entry.Token {
					t.Fatalf("overwrite did not sync the original document: state=%s writes=%d error=%v/%v", current.Status, source.writes, err, readErr)
				}
			case "readback mismatch":
				if !errors.Is(err, model.ErrUnknownResult) || source.writes != 1 {
					t.Fatalf("unverified result: writes=%d error=%v", source.writes, err)
				}
				if err := e.SyncEntry(bg, entry.ID); !errors.Is(err, model.ErrUnknownResult) || source.writes != 1 {
					t.Fatalf("unverified overwrite was replayed: writes=%d error=%v", source.writes, err)
				}
			default:
				if err == nil || source.writes != 0 {
					t.Fatalf("accepted a changed input: writes=%d error=%v", source.writes, err)
				}
			}
		})
	}
}
