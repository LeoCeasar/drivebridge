package manager

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestDocOverwriteIPCRejectsMissingConfirmation(t *testing.T) {
	w := &worker{ready: true, services: &workerServices{}}
	body := `{"job_id":"` + uuid.NewString() + `","expected_generation":3,"expected_remote_revision":"r3"}`
	if _, err := w.dispatch(httptest.NewRequest("POST", "/upload-overwrite", strings.NewReader(body))); !errors.Is(err, ErrConfig) {
		t.Fatalf("unconfirmed overwrite reached the worker service: %v", err)
	}
}

func TestDocOverwriteOnlyUsesRunningWorker(t *testing.T) {
	m, id, _, cancel := fixture(t, nil)
	defer cancel()
	ctx := context.Background()
	job := model.JobID(uuid.NewString())
	req := model.DocOverwriteRequest{JobID: job, ExpectedGeneration: 17, ExpectedRemoteRevision: "revision:17", Confirm: true}
	if _, err := m.PreviewDocOverwrite(ctx, id, job); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stopped preview: %v", err)
	}
	if err := m.OverwriteDoc(ctx, id, req); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stopped overwrite: %v", err)
	}
	if m.localWorker(id) != nil {
		t.Fatal("overwrite started a stopped worker")
	}
	factory := m.factory
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		s, err := factory(ctx, spec)
		if err != nil {
			return nil, err
		}
		s.previewDocOverwrite = func(_ context.Context, id model.JobID) (model.DocOverwritePreview, error) {
			if id != job {
				return model.DocOverwritePreview{}, model.ErrUnsupportedContent
			}
			return model.DocOverwritePreview{Generation: 17, RemoteRevision: "revision:17", AssetCount: 2}, nil
		}
		s.overwriteDoc = func(_ context.Context, in model.DocOverwriteRequest) error {
			if in != req {
				return model.ErrVersionChanged
			}
			return model.ErrUnknownResult
		}
		return s, nil
	}
	if _, err := m.Start(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	preview, err := m.PreviewDocOverwrite(ctx, id, job)
	if err != nil || preview != (model.DocOverwritePreview{Generation: 17, RemoteRevision: "revision:17", AssetCount: 2}) {
		t.Fatalf("active worker preview: %+v, %v", preview, err)
	}
	if _, err = m.PreviewDocOverwrite(ctx, id, model.JobID(uuid.NewString())); !errors.Is(err, model.ErrUnsupportedContent) {
		t.Fatalf("ineligible preview did not preserve typed outcome: %v", err)
	}
	if err = m.OverwriteDoc(ctx, id, req); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatalf("unconfirmed overwrite did not preserve typed outcome: %v", err)
	}
	unconfirmed := req
	unconfirmed.Confirm = false
	if err = m.OverwriteDoc(ctx, id, unconfirmed); !errors.Is(err, ErrConfig) {
		t.Fatalf("overwrite accepted missing confirmation: %v", err)
	}
}

func TestDocOverwriteStatusRequiresExistingDocumentCheckpoint(t *testing.T) {
	m, mountID, _, cancel := fixture(t, nil)
	defer cancel()
	ctx := context.Background()
	if _, err := m.Start(ctx, mountID, true); err != nil {
		t.Fatal(err)
	}
	s := m.localWorker(mountID).services.store
	entry, err := s.ObserveEntry(ctx, store.Observation{Remote: "existing.md", Kind: model.KindDocx, Token: "existing-doc"})
	if err != nil {
		t.Fatal(err)
	}
	base, err := s.PutBlob(ctx, strings.NewReader("cloud version"))
	if err != nil {
		t.Fatal(err)
	}
	publication, err := s.OfferRemote(ctx, entry.ID, entry.Generation, model.Snapshot{Token: entry.Token, Revision: "1", Markdown: base}, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitPublication(ctx, publication); err != nil {
		t.Fatal(err)
	}
	newDoc, err := s.EnsureEntry(ctx, "new.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []model.EntryID{entry.ID, newDoc.ID} {
		_, job, err := s.Stage(ctx, id, nil, strings.NewReader("local version"))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = s.Prepare(ctx, job.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.PauseJobWithDiagnostic(ctx, job.ID, model.StatusBlocked, "unsupported_content", nil); err != nil {
			t.Fatal(err)
		}
	}
	status, err := m.Status(ctx, mountID)
	if err != nil || len(status.Issues) != 2 {
		t.Fatalf("expected two blocked issues: %+v, %v", status.Issues, err)
	}
	for _, issue := range status.Issues {
		if issue.CanOverwrite {
			t.Fatalf("worker did not provide overwrite services: %+v", issue)
		}
	}
	worker := m.localWorker(mountID)
	worker.mu.Lock()
	worker.services.previewDocOverwrite = func(context.Context, model.JobID) (model.DocOverwritePreview, error) {
		return model.DocOverwritePreview{}, nil
	}
	worker.services.overwriteDoc = func(context.Context, model.DocOverwriteRequest) error { return nil }
	worker.mu.Unlock()
	status, err = m.Status(ctx, mountID)
	if err != nil || len(status.Issues) != 2 {
		t.Fatalf("expected two blocked issues with overwrite available: %+v, %v", status.Issues, err)
	}
	want := map[model.EntryID]bool{entry.ID: true, newDoc.ID: false}
	for _, issue := range status.Issues {
		if expected, ok := want[issue.EntryID]; !ok || issue.CanOverwrite != expected {
			t.Fatalf("unexpected overwrite eligibility: %+v", issue)
		}
		delete(want, issue.EntryID)
	}
}

func TestDocOverwritePreviewRequiresWorkerService(t *testing.T) {
	w := &worker{ready: true, services: &workerServices{}}
	body := `{"job_id":"` + uuid.NewString() + `"}`
	if _, err := w.dispatch(httptest.NewRequest("POST", "/upload-overwrite-preview", strings.NewReader(body))); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("preview with unavailable worker service: %v", err)
	}
}
