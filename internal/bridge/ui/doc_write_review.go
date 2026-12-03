package ui

import (
	"context"
	"mime"
	"net/http"
	"strings"

	"github.com/rclone/rclone/internal/bridge/manager"
	"github.com/rclone/rclone/internal/bridge/model"
)

type DocWriteReviewBackend interface {
	ReviewDocWrite(context.Context, model.MountID, model.DocWriteReviewRequest) (model.DocWriteReview, error)
	DocWriteCopy(context.Context, model.MountID, model.JobID, string) (manager.UploadCopy, error)
}

func (b *ManagerBackend) ReviewDocWrite(ctx context.Context, mount model.MountID, req model.DocWriteReviewRequest) (model.DocWriteReview, error) {
	return b.manager.ReviewDocWrite(ctx, mount, req)
}

func (b *ManagerBackend) DocWriteCopy(ctx context.Context, mount model.MountID, job model.JobID, side string) (manager.UploadCopy, error) {
	return b.manager.DocWriteCopy(ctx, mount, job, side)
}

func (h *Host) docWriteRoute(w http.ResponseWriter, r *http.Request, mount model.MountID, job model.JobID, action string) {
	backend, ok := h.backend.(DocWriteReviewBackend)
	if !ok {
		respondError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if r.URL.RawQuery != "" {
		respondError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if action != "doc-review" {
		if r.Method != http.MethodGet {
			method(w, http.MethodGet)
			return
		}
		copy, err := backend.DocWriteCopy(r.Context(), mount, job, strings.TrimPrefix(action, "doc-"))
		if err != nil {
			apiError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": copy.Name}))
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(copy.Content)
		return
	}
	if r.Method != http.MethodPost {
		method(w, http.MethodPost)
		return
	}
	var in struct {
		Action             string  `json:"action"`
		ExpectedOperation  string  `json:"expected_operation"`
		ExpectedVersion    *uint64 `json:"expected_version"`
		ExpectedGeneration uint64  `json:"expected_generation"`
		ExpectedRevision   string  `json:"expected_revision,omitempty"`
		ConfirmContinue    bool    `json:"confirm_continue,omitempty"`
	}
	if decode(w, r, &in) != nil || in.ExpectedVersion == nil {
		respondError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	req := model.DocWriteReviewRequest{JobID: job, Action: in.Action, ExpectedOperation: in.ExpectedOperation,
		ExpectedVersion: *in.ExpectedVersion, ExpectedGeneration: in.ExpectedGeneration,
		ExpectedRevision: in.ExpectedRevision, ConfirmContinue: in.ConfirmContinue}
	if !manager.ValidDocWriteReviewRequest(req) {
		respondError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	view, err := backend.ReviewDocWrite(r.Context(), mount, req)
	if err != nil {
		apiError(w, err)
		return
	}
	respond(w, http.StatusOK, view)
}
