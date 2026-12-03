package store

import (
	"bytes"
	"context"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// DocReplayAlias identifies a historical path by its proved successor and its
// immutable bytes. The successor must still belong to the same document.
type DocReplayAlias struct {
	Path string       `json:"path"`
	Blob model.BlobID `json:"blob"`
}

// DocReplayProof retains what the editor actually submitted in the current
// projection, before any independent cloud changes were merged into it.
type DocReplayProof struct {
	Bundle    string                    `json:"bundle"`
	Token     string                    `json:"token"`
	Canonical model.BlobID              `json:"canonical"`
	Aliases   map[string]DocReplayAlias `json:"aliases"`
}

func validDocReplayPath(path string) bool {
	name, ok := strings.CutPrefix(path, ".drivebridge-assets/")
	return ok && !strings.Contains(name, "/") && validDocMediaRef(name)
}

func (s *Store) RecordDocReplay(ctx context.Context, id model.JobID, token, bundle string, canonical []byte, aliases map[string]DocReplayAlias) error {
	blob, err := s.PutBlob(ctx, bytes.NewReader(canonical))
	if err != nil {
		return err
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		r, err := jobTx(tx, id)
		if err != nil {
			return err
		}
		entry, err := entryTx(tx, r.Job.EntryID)
		if err != nil {
			return err
		}
		if r.Superseded || !active(r.Job.State) || len(r.Operations) != 0 || token == "" || token != entry.Token {
			return model.ErrVersionChanged
		}
		if err := s.checkBlob(blob); err != nil {
			return err
		}
		var base snapshotRecord
		if err := get(tx, "snapshots", string(r.Job.BaseRemote), &base); err != nil {
			return err
		}
		if base.Snapshot.Token != token || len(aliases) == 0 {
			return model.ErrVersionChanged
		}
		for old, alias := range aliases {
			if !validDocReplayPath(old) || !validDocReplayPath(alias.Path) ||
				old == alias.Path || alias.Blob == "" || base.Snapshot.DocMedia[alias.Path] != alias.Blob {
				return ErrIntegrity
			}
		}
		r.DocReplay = &DocReplayProof{Token: token, Bundle: bundle, Canonical: blob, Aliases: aliases}
		return saveJob(tx, r)
	})
}

func confirmDocReplayTx(tx *bolt.Tx, r *jobRecord, actual model.Snapshot) error {
	proof := r.DocReplay
	if proof == nil {
		return nil
	}
	r.DocReplay = nil
	if r.HumanResolution || r.ResolutionOrigin != "" {
		return nil
	}
	for _, operation := range r.Operations {
		if operation.Kind == model.OperationDocOverwrite {
			return nil
		}
	}
	// Only retain aliases whose confirmed successor is still in this document.
	aliases := make(map[string]DocReplayAlias, len(proof.Aliases))
	if proof.Token == actual.Token {
		for old, alias := range proof.Aliases {
			if alias.Blob != "" && alias.Blob == actual.DocMedia[alias.Path] {
				aliases[old] = alias
			}
		}
	}
	if len(aliases) == 0 {
		return nil
	}
	var metadata Metadata
	if err := get(tx, "metadata", string(r.Job.EntryID), &metadata); err != nil {
		return err
	}
	metadata.DocReplay = &DocReplayProof{Token: proof.Token, Bundle: proof.Bundle, Canonical: proof.Canonical, Aliases: aliases}
	return put(tx, "metadata", string(r.Job.EntryID), metadata)
}

func protectDocReplayTx(tx *bolt.Tx, mark func(model.BlobID)) error {
	if err := each[Metadata](tx, "metadata", func(m Metadata) error {
		if m.DocReplay != nil {
			mark(m.DocReplay.Canonical)
		}
		return nil
	}); err != nil {
		return err
	}
	return each[jobRecord](tx, "jobs", func(r jobRecord) error {
		if !r.Superseded && r.DocReplay != nil {
			mark(r.DocReplay.Canonical)
		}
		return nil
	})
}
