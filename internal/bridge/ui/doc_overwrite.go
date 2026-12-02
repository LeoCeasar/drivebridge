package ui

import (
	"errors"
	"net/http"

	"github.com/rclone/rclone/internal/bridge/manager"
	"github.com/rclone/rclone/internal/bridge/model"
)

func (h *Host) docOverwriteRoute(w http.ResponseWriter, r *http.Request, mount model.MountID, job model.JobID) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		respondError(w, 400, "invalid_request")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		method(w, "GET, POST")
		return
	}
	backend, ok := h.backend.(DocOverwriteBackend)
	if !ok {
		respondError(w, 503, "unavailable")
		return
	}
	if r.Method == http.MethodGet {
		if r.ContentLength != 0 {
			respondError(w, 400, "invalid_request")
			return
		}
		preview, err := backend.PreviewDocOverwrite(r.Context(), mount, job)
		if err != nil {
			docOverwriteError(w, err)
			return
		}
		respond(w, 200, preview)
		return
	}
	var in struct {
		ExpectedGeneration     uint64 `json:"expected_generation"`
		ExpectedRemoteRevision string `json:"expected_remote_revision"`
		Confirm                bool   `json:"confirm"`
	}
	if decode(w, r, &in) != nil {
		respondError(w, 400, "invalid_request")
		return
	}
	req := model.DocOverwriteRequest{JobID: job, ExpectedGeneration: in.ExpectedGeneration, ExpectedRemoteRevision: in.ExpectedRemoteRevision, Confirm: in.Confirm}
	if manager.ValidateDocOverwriteRequest(req) != nil {
		respondError(w, 400, "invalid_request")
		return
	}
	if err := backend.OverwriteDoc(r.Context(), mount, req); err != nil {
		docOverwriteError(w, err)
		return
	}
	respond(w, 200, map[string]bool{"verified": true})
}

func docOverwriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, model.ErrUnknownResult):
		respondError(w, 409, "overwrite_unconfirmed")
	case errors.Is(err, model.ErrVersionChanged), errors.Is(err, model.ErrGenerationChanged):
		respondError(w, 409, "overwrite_version_changed")
	case errors.Is(err, model.ErrUnsupportedContent):
		respondError(w, 422, "overwrite_unsupported")
	default:
		apiError(w, err)
	}
}
