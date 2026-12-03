package manager

import (
	"context"
	"io"
	"path"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

const (
	workerDocWriteReview = "/doc-write-review"
	workerDocWriteCopy   = "/doc-write-copy"
)

func ValidDocWriteReviewRequest(req model.DocWriteReviewRequest) bool {
	if !validID(string(req.JobID)) || !validID(req.ExpectedOperation) || req.ExpectedGeneration == 0 {
		return false
	}
	switch req.Action {
	case "observe", "accept", "pause", "resume":
		return true
	case "continue_latest":
		return req.ConfirmContinue && req.ExpectedVersion > 0 && req.ExpectedRevision != ""
	}
	return false
}

func (m *Manager) ReviewDocWrite(ctx context.Context, mount model.MountID, req model.DocWriteReviewRequest) (out model.DocWriteReview, err error) {
	if !validID(string(mount)) || !ValidDocWriteReviewRequest(req) {
		return out, ErrConfig
	}
	err = m.call(ctx, mount, workerDocWriteReview, req, &out)
	return
}

type docWriteCopyRequest struct {
	JobID model.JobID `json:"job_id"`
	Side  string      `json:"side"`
}

func (m *Manager) DocWriteCopy(ctx context.Context, mount model.MountID, job model.JobID, side string) (out UploadCopy, err error) {
	if !validID(string(mount)) || !validID(string(job)) || side != "cloud" && side != "latest" {
		return out, ErrConfig
	}
	req := docWriteCopyRequest{JobID: job, Side: side}
	err = m.withStore(ctx, mount, workerDocWriteCopy, req, &out, func(ctx context.Context, s *store.Store) error {
		var readErr error
		out, readErr = readDocWriteCopy(ctx, s, req)
		return readErr
	})
	return
}

func readDocWriteCopy(ctx context.Context, s *store.Store, in docWriteCopyRequest) (UploadCopy, error) {
	journal, err := s.Journal(ctx, in.JobID)
	if err != nil {
		return UploadCopy{}, err
	}
	entry, err := s.Entry(ctx, journal.Job.EntryID)
	if err != nil {
		return UploadCopy{}, err
	}
	target, ok := journal.PendingDocWrite(entry)
	if !ok {
		return UploadCopy{}, store.ErrNotFound
	}
	blob := entry.Local
	if in.Side == "cloud" {
		state := journal.DocWriteObservation(target, entry)
		if state.Snapshot == "" {
			return UploadCopy{}, store.ErrNotFound
		}
		snapshot, err := s.Snapshot(ctx, state.Snapshot)
		if err != nil {
			return UploadCopy{}, err
		}
		if snapshot.Token != entry.Token {
			return UploadCopy{}, model.ErrIdentityChanged
		}
		blob = snapshot.Markdown
	}
	reader, err := s.ReadBlob(ctx, blob)
	if err != nil {
		return UploadCopy{}, err
	}
	defer reader.Close()
	content, err := io.ReadAll(io.LimitReader(reader, maxUploadCopyBytes+1))
	if err != nil {
		return UploadCopy{}, err
	}
	if len(content) > maxUploadCopyBytes {
		return UploadCopy{}, model.ErrUnsupportedContent
	}
	return UploadCopy{Name: in.Side + "-" + path.Base(entry.Remote), Content: content}, nil
}
