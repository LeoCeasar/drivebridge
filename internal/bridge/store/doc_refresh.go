package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const documentRefreshBucket = "doc_body_refresh"

// DocumentRefresh is a provider listing observation, scoped to one cached
// document. It carries no authority to publish a body or change a local save.
type DocumentRefresh struct {
	Entry      model.EntryID `json:"entry"`
	Token      string        `json:"token"`
	ModifiedAt time.Time     `json:"modified_at"`
	ReadyAt    time.Time     `json:"ready_at"`
}

func (s *Store) DocumentRefreshWake() <-chan struct{} { return s.docRefreshWake }

func (s *Store) signalDocumentRefresh() {
	select {
	case s.docRefreshWake <- struct{}{}:
	default:
	}
}

func queueDocumentRefresh(tx *bolt.Tx, e model.Entry, modifiedAt, now time.Time) error {
	// Listing timestamps have second precision. Leave that second before a
	// body read can settle the stamp, even when two edits share it. Cap the
	// delay locally so a skewed provider clock cannot suppress refreshes.
	ready := modifiedAt.Add(time.Second)
	if ready.After(now.Add(time.Second)) {
		ready = now.Add(time.Second)
	}
	return put(tx, documentRefreshBucket, string(e.ID), DocumentRefresh{e.ID, e.Token, modifiedAt, ready})
}

func observeDocModifiedTime(tx *bolt.Tx, e model.Entry, modifiedAt, now time.Time) (bool, error) {
	var m Metadata
	if err := get(tx, "metadata", string(e.ID), &m); err != nil {
		return false, err
	}
	missing := modifiedAt.IsZero() || modifiedAt.Unix() <= 0
	advanced := !missing && modifiedAt.After(m.DocModifiedTime)
	if !advanced && m.DocMissingModTime == missing {
		return false, nil
	}
	m.DocMissingModTime = missing
	if advanced {
		m.DocModifiedTime = modifiedAt.UTC()
	}
	if err := put(tx, "metadata", string(e.ID), m); err != nil {
		return false, err
	}
	if !advanced || m.Tombstone || e.Visible == "" || e.RemoteCheckpoint == "" {
		return false, nil
	}
	return true, queueDocumentRefresh(tx, e, m.DocModifiedTime, now)
}

// DocumentRefreshBatch traverses only pending observations. Its cursor lets
// blocked and failed documents wait without starving other changed documents.
func (s *Store) DocumentRefreshBatch(ctx context.Context, after model.EntryID, limit int) (batch []DocumentRefresh, next model.EntryID, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		cursor := tx.Bucket([]byte(documentRefreshBucket)).Cursor()
		key, val := cursor.Seek([]byte(after))
		if len(after) != 0 && bytes.Equal(key, []byte(after)) {
			key, val = cursor.Next()
		}
		for ; key != nil && len(batch) < limit; key, val = cursor.Next() {
			var hint DocumentRefresh
			if err := json.Unmarshal(val, &hint); err != nil {
				return err
			}
			if hint.Entry != model.EntryID(key) || hint.Token == "" || hint.ModifiedAt.IsZero() || hint.ReadyAt.IsZero() {
				return ErrIntegrity
			}
			batch = append(batch, hint)
			next = model.EntryID(key)
		}
		if key == nil {
			next = ""
		}
		return nil
	})
	return
}

// CompleteDocumentRefresh settles just the observed stamp after an accepted
// body read. A newer stamp, local save, or different checkpoint remains due.
// A zero snapshot allows removal only for a body that is no longer cached.
func (s *Store) CompleteDocumentRefresh(ctx context.Context, hint DocumentRefresh, generation uint64, snapshot model.SnapshotID) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		var current DocumentRefresh
		if err := get(tx, documentRefreshBucket, string(hint.Entry), &current); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		if current != hint {
			return nil
		}
		e, err := entryTx(tx, hint.Entry)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err == nil && e.Token == hint.Token && e.Visible != "" && e.RemoteCheckpoint != "" {
			var m Metadata
			if err := get(tx, "metadata", string(hint.Entry), &m); err != nil {
				return err
			}
			if !m.Tombstone && (snapshot == "" || e.RemoteCheckpoint != snapshot || e.Generation != generation || e.Status != model.StatusSynced) {
				return nil
			}
		}
		return tx.Bucket([]byte(documentRefreshBucket)).Delete([]byte(hint.Entry))
	})
}

// QueueDocumentRefreshAfterColdRead closes the race where a listing changed
// while a first read was fetching a body that was not yet cached.
func (s *Store) QueueDocumentRefreshAfterColdRead(ctx context.Context, e model.Entry, observed time.Time) error {
	m, err := s.Metadata(ctx, e.ID)
	if err != nil || !m.DocModifiedTime.After(observed) {
		return err
	}
	var queued bool
	err = s.update(ctx, func(tx *bolt.Tx) error {
		current, err := entryTx(tx, e.ID)
		if err != nil {
			return err
		}
		if current.Token != e.Token || current.Visible == "" || current.RemoteCheckpoint != e.RemoteCheckpoint {
			return nil
		}
		if err := get(tx, "metadata", string(e.ID), &m); err != nil {
			return err
		}
		if m.Tombstone || !m.DocModifiedTime.After(observed) {
			return nil
		}
		queued = true
		return queueDocumentRefresh(tx, current, m.DocModifiedTime, time.Now().UTC())
	})
	if err == nil && queued {
		s.signalDocumentRefresh()
	}
	return err
}
