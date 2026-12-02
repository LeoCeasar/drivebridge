package store

import (
	"context"
	"errors"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func docMediaRecoveryKey(id model.JobID) string {
	return "doc-media:" + string(id)
}

func validDocMediaRef(ref string) bool {
	if validRemote(ref, false) != nil || !utf8.ValidString(ref) || strings.Contains(ref, ":") || strings.IndexFunc(ref, unicode.IsControl) >= 0 {
		return false
	}
	for _, segment := range strings.Split(ref, "/") {
		if strings.TrimRight(segment, " .") != segment || strings.EqualFold(segment, ".drivebridge-assets") {
			return false
		}
	}
	return true
}

// CaptureDocMedia resolves exact document-relative paths against the durable
// Store namespace. It captures the accepted bytes once for this job, never a
// mounted path or an editor buffer. Subsequent calls use the same inputs.
func (s *Store) CaptureDocMedia(ctx context.Context, job model.Job, refs []string) (map[string]model.BlobID, error) {
	wanted := make(map[string]model.BlobID, len(refs))
	for _, ref := range refs {
		if !validDocMediaRef(ref) {
			return nil, model.ErrUnsupportedContent
		}
		wanted[ref] = ""
	}
	err := s.update(ctx, func(tx *bolt.Tx) error {
		journal, err := jobTx(tx, job.ID)
		if err != nil {
			return err
		}
		if journal.Job.EntryID != job.EntryID || journal.Job.Generation != job.Generation || journal.Job.Local != job.Local || journal.Superseded || journal.LocalReceipt || journal.Job.State == model.StatusSynced {
			return model.ErrGenerationChanged
		}
		key := docMediaRecoveryKey(job.ID)
		var captured recoveryRecord
		err = get(tx, "recovery", key, &captured)
		if err == nil {
			return s.reuseDocMedia(job.ID, captured, wanted)
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		doc, err := liveJobEntry(tx, journal)
		if err != nil {
			return err
		}
		if doc.Generation != job.Generation || doc.Local != job.Local {
			return model.ErrGenerationChanged
		}
		if doc.Kind != model.KindDocx || doc.MountID != s.scope.MountID || doc.ProfileID != s.scope.ProfileID {
			return model.ErrUnsupportedContent
		}
		if doc.FrozenBy != "" || managedEntryPending(tx, doc.ID) {
			return ErrBusy
		}
		if len(wanted) == 0 {
			return nil
		}
		captured.JobID = job.ID
		for _, ref := range refs {
			if wanted[ref] != "" {
				continue
			}
			asset, err := s.docMediaEntry(tx, doc, ref)
			if err != nil {
				return err
			}
			wanted[ref] = asset.Local
			captured.DocMediaRefs = append(captured.DocMediaRefs, ref)
			// The existing recovery edge protects the exact asset blob in both
			// local GC and history catalogue protection, including older readers.
			captured.Entries = append(captured.Entries, model.Entry{ID: asset.ID, Local: asset.Local})
		}
		return put(tx, "recovery", key, captured)
	})
	if err != nil {
		return nil, err
	}
	return wanted, nil
}

func (s *Store) docMediaEntry(tx *bolt.Tx, doc model.Entry, ref string) (model.Entry, error) {
	remote := path.Join(path.Dir(doc.Remote), ref)
	asset, err := byPath(tx, remote)
	if err != nil {
		return model.Entry{}, err
	}
	if asset.MountID != doc.MountID || asset.ProfileID != doc.ProfileID || asset.Remote != remote || asset.Kind != model.KindFile {
		return model.Entry{}, model.ErrUnsupportedContent
	}
	var metadata Metadata
	if err := get(tx, "metadata", string(asset.ID), &metadata); err != nil {
		return model.Entry{}, err
	}
	if metadata.Tombstone || metadata.DirectoryRetiredBy != "" || metadata.FuseSoftRemove != "" {
		return model.Entry{}, ErrNotFound
	}
	if metadata.VirtualType != "" {
		return model.Entry{}, model.ErrUnsupportedContent
	}
	if asset.FrozenBy != "" || metadata.SafeSavePending != "" || metadata.SafeSaveParked || managedEntryPending(tx, asset.ID) {
		return model.Entry{}, ErrBusy
	}
	if asset.Local == "" || asset.Local != asset.Visible {
		return model.Entry{}, ErrNotFound
	}
	if err := s.checkBlob(asset.Local); err != nil {
		return model.Entry{}, err
	}
	return asset, nil
}

func (s *Store) reuseDocMedia(job model.JobID, captured recoveryRecord, wanted map[string]model.BlobID) error {
	if captured.JobID != job || len(captured.DocMediaRefs) != len(captured.Entries) || len(captured.Entries) == 0 {
		return ErrIntegrity
	}
	if len(wanted) != len(captured.Entries) {
		return model.ErrVersionChanged
	}
	for i, ref := range captured.DocMediaRefs {
		if prior, ok := wanted[ref]; !ok || prior != "" {
			return model.ErrVersionChanged
		}
		blob := captured.Entries[i].Local
		if blob == "" {
			return ErrIntegrity
		}
		if err := s.checkBlob(blob); err != nil {
			return err
		}
		wanted[ref] = blob
	}
	return nil
}
