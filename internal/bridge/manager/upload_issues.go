package manager

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

const maxUploadCopyBytes = 10 << 20

const (
	workerDocOverwritePreview = "/upload-overwrite-preview"
	workerDocOverwrite        = "/upload-overwrite"
)

type docOverwritePreviewRequest struct {
	JobID model.JobID `json:"job_id"`
}

type UploadCopy struct {
	Name    string `json:"name"`
	Content []byte `json:"content"`
}

// Read only the immutable captured job, never a caller-supplied local path.
func pendingUploadCopy(ctx context.Context, s *store.Store, id model.JobID) (UploadCopy, error) {
	jobs, err := s.Pending(ctx)
	if err != nil {
		return UploadCopy{}, err
	}
	for _, j := range jobs {
		if j.ID != id {
			continue
		}
		en, err := s.Entry(ctx, j.EntryID)
		if err != nil {
			return UploadCopy{}, err
		}
		r, err := s.ReadBlob(ctx, j.Local)
		if err != nil {
			return UploadCopy{}, err
		}
		defer r.Close()
		content, err := io.ReadAll(io.LimitReader(r, maxUploadCopyBytes+1))
		if err != nil {
			return UploadCopy{}, err
		}
		if len(content) > maxUploadCopyBytes {
			return UploadCopy{}, model.ErrUnsupportedContent
		}
		return UploadCopy{Name: path.Base(en.Remote), Content: content}, nil
	}
	return UploadCopy{}, store.ErrNotFound
}
func (m *Manager) UploadLocalCopy(ctx context.Context, mount model.MountID, job model.JobID) (out UploadCopy, err error) {
	err = m.withStore(ctx, mount, "/upload-copy", struct {
		ID model.JobID `json:"id"`
	}{job}, &out, func(ctx context.Context, s *store.Store) error {
		var e error
		out, e = pendingUploadCopy(ctx, s, job)
		return e
	})
	return
}

// ValidateCreateRecoveryRequest validates the immutable snapshot supplied by the caller.
func ValidateCreateRecoveryRequest(req model.CreateRecoveryRequest) error {
	if !validID(string(req.JobID)) || req.ExpectedGeneration == 0 || len(req.ExpectedLocal) != 64 || strings.ToLower(string(req.ExpectedLocal)) != string(req.ExpectedLocal) {
		return ErrConfig
	}
	if _, err := hex.DecodeString(string(req.ExpectedLocal)); err != nil {
		return ErrConfig
	}
	if req.Action != "recheck" && req.Action != "recreate" {
		return ErrConfig
	}
	if req.Action == "recreate" && !req.ConfirmRecreate {
		return ErrConfig
	}
	return nil
}

// RecoverUpload only calls the running worker, which owns both the database and cloud checks.
func (m *Manager) RecoverUpload(ctx context.Context, mount model.MountID, req model.CreateRecoveryRequest) (out model.CreateRecoveryResult, err error) {
	if !validID(string(mount)) {
		return out, ErrConfig
	}
	if err = ValidateCreateRecoveryRequest(req); err != nil {
		return out, err
	}
	err = m.call(ctx, mount, "/upload-recover", req, &out)
	if errors.Is(err, os.ErrNotExist) {
		err = ErrUnavailable
	}
	return
}

func ValidateDocOverwriteRequest(req model.DocOverwriteRequest) error {
	if !validID(string(req.JobID)) || req.ExpectedGeneration == 0 || strings.TrimSpace(req.ExpectedRemoteRevision) == "" || !req.Confirm {
		return ErrConfig
	}
	return nil
}

// PreviewDocOverwrite reads through the running worker that owns the job and cloud connection.
func (m *Manager) PreviewDocOverwrite(ctx context.Context, mount model.MountID, id model.JobID) (out model.DocOverwritePreview, err error) {
	if !validID(string(mount)) || !validID(string(id)) {
		return out, ErrConfig
	}
	err = m.call(ctx, mount, workerDocOverwritePreview, docOverwritePreviewRequest{JobID: id}, &out)
	if errors.Is(err, os.ErrNotExist) {
		err = ErrUnavailable
	}
	return
}

// OverwriteDoc sends the confirmed version pair to the running worker for authoritative validation.
func (m *Manager) OverwriteDoc(ctx context.Context, mount model.MountID, req model.DocOverwriteRequest) error {
	if !validID(string(mount)) || ValidateDocOverwriteRequest(req) != nil {
		return ErrConfig
	}
	err := m.call(ctx, mount, workerDocOverwrite, req, nil)
	if errors.Is(err, os.ErrNotExist) {
		return ErrUnavailable
	}
	// A lost IPC response can follow a dispatched write. Worker-declared errors
	// arrive as an authenticated envelope and retain their own outcome.
	if err == ErrUnavailable {
		return model.ErrUnknownResult
	}
	return err
}
