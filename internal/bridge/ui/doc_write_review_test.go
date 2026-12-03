package ui

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/manager"
	"github.com/rclone/rclone/internal/bridge/model"
)

type docWriteReviewBackend struct {
	*fakeBackend
	requests []model.DocWriteReviewRequest
	err      error
}

func (b *docWriteReviewBackend) ReviewDocWrite(_ context.Context, _ model.MountID, in model.DocWriteReviewRequest) (model.DocWriteReview, error) {
	b.requests = append(b.requests, in)
	return model.DocWriteReview{Version: 5}, b.err
}

func (b *docWriteReviewBackend) DocWriteCopy(context.Context, model.MountID, model.JobID, string) (manager.UploadCopy, error) {
	return manager.UploadCopy{Name: "cloud-note.md", Content: []byte("cloud")}, nil
}

func TestDocWriteReviewRouteRequiresSessionAndObservedVersion(t *testing.T) {
	h, b, c, csrf, _ := fixture(t)
	extra := &docWriteReviewBackend{fakeBackend: b}
	h.backend = extra
	job := model.JobID(uuid.NewString())
	base := "/api/mounts/" + uuid.NewString() + "/uploads/" + string(job)
	operation := uuid.NewString()
	payload := map[string]any{"action": "accept", "expected_generation": 35, "expected_operation": operation}
	post := func(token string, want int) {
		t.Helper()
		res := request(t, c, h, http.MethodPost, base+"/doc-review", payload, token, h.URL())
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("POST got %s, want %d", res.Status, want)
		}
	}
	post(csrf, http.StatusBadRequest)
	payload["expected_version"] = 4
	post("", http.StatusForbidden)
	post(csrf, http.StatusOK)
	if len(extra.requests) != 1 || extra.requests[0] != (model.DocWriteReviewRequest{JobID: job, Action: "accept", ExpectedOperation: operation, ExpectedGeneration: 35, ExpectedVersion: 4}) {
		t.Fatalf("requests: %+v", extra.requests)
	}
	payload["action"] = "continue_latest"
	payload["expected_revision"] = "23"
	post(csrf, http.StatusBadRequest)
	payload["confirm_continue"] = true
	post(csrf, http.StatusOK)
	if len(extra.requests) != 2 || extra.requests[1].ExpectedRevision != "23" || !extra.requests[1].ConfirmContinue {
		t.Fatalf("missing exact continuation authorization: %+v", extra.requests)
	}
	extra.err = model.ErrVersionChanged
	post(csrf, http.StatusConflict)
	res := request(t, c, h, http.MethodGet, base+"/doc-cloud", nil, "", "")
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Disposition") != "attachment; filename=cloud-note.md" {
		t.Fatalf("download got %s, headers %v", res.Status, res.Header)
	}
}
