package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type DocWriteObservation struct {
	model.DocWriteReview
	AcceptedSnapshot model.SnapshotID `json:"accepted_snapshot,omitempty"`
	Snapshot         model.SnapshotID `json:"snapshot,omitempty"`
	BlockID          string           `json:"block_id,omitempty"`
	ManualAfter      time.Time        `json:"manual_after,omitzero"`
	NextDue          time.Time        `json:"next_due,omitzero"`
	Protocol         int              `json:"protocol_checks,omitempty"`
}

// DocWriteTarget binds observation and receipts to an outstanding operation
// in an existing document. The original journal is the write protection.
type DocWriteTarget struct {
	Index     int
	Operation model.Operation
}

func (j JobJournal) PendingDocWrite(e model.Entry) (DocWriteTarget, bool) {
	if e.Kind != model.KindDocx || e.Token == "" || j.Job.EntryID != e.ID || j.Job.BaseRemote == "" ||
		j.Job.State != model.StatusAwaitingVerification && j.Job.State != model.StatusUploading ||
		j.Superseded || j.LocalReceipt || j.CreateListRepair != nil {
		return DocWriteTarget{}, false
	}
	for i, op := range j.Operations {
		if _, ok := j.Results[i]; ok {
			continue
		}
		if op.ID == "" {
			return DocWriteTarget{}, false
		}
		return DocWriteTarget{Index: i, Operation: op}, true
	}
	return DocWriteTarget{}, false
}

type docWriteRecord struct {
	OperationID  string               `json:"operation_id"`
	Token        string               `json:"token"`
	Before       model.SnapshotID     `json:"before"`
	Receipt      string               `json:"receipt,omitempty"`
	Continuation model.JobID          `json:"continuation,omitempty"`
	Observation  *DocWriteObservation `json:"observation,omitempty"`
}

func (j JobJournal) DocWriteObservation(target DocWriteTarget, e model.Entry) (out DocWriteObservation) {
	out.Reason = "awaiting_observation"
	if record, ok := j.docWrites[target.Index]; ok && record.OperationID == target.Operation.ID && record.Token == e.Token {
		if record.Observation != nil {
			out = *record.Observation
		}
		out.ReceiptRevision = record.Receipt
		out.ContinuationPending = record.Continuation != ""
	}
	out.OperationID = target.Operation.ID
	out.Generation, out.Submitted = e.Generation, j.Job.Generation
	out.CanContinue = !out.Paused && !out.ContinuationPending && out.Generation > out.Submitted &&
		out.ReceiptRevision == "" && out.Reason == "code_blank_spaces" && out.Difference != nil &&
		target.Index == 0 && len(j.Operations) == 1 && target.Operation.Kind == model.OperationBlockInsertAfter
	return
}

// RecordDocWriteReceipt must run before readback. It stores only validated
// synchronous success returned for this invocation by the write adapter.
func (s *Store) RecordDocWriteReceipt(ctx context.Context, id model.JobID, target DocWriteTarget, token string, before model.SnapshotID, revision string) error {
	if revision == "" {
		return ErrInvalidState
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		r, _, record, err := docWriteTx(tx, id, target, token, before)
		if err != nil {
			return err
		}
		if record.Receipt != "" && record.Receipt != revision {
			return model.ErrVersionChanged
		}
		record.Receipt = revision
		r.DocWrites[target.Index] = record
		return saveJob(tx, r)
	})
}

// SaveDocWriteObservation keeps history and the observed/accepted fact in the
// same transaction. A stale UI request cannot consume a newer observation.
func (s *Store) SaveDocWriteObservation(ctx context.Context, id model.JobID, target DocWriteTarget, token string, before model.SnapshotID, current model.DocWriteReview, next DocWriteObservation) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		r, e, record, err := docWriteTx(tx, id, target, token, before)
		if err != nil {
			return err
		}
		old := jobJournal(r).DocWriteObservation(target, e)
		if old.OperationID != current.OperationID || old.Version != current.Version ||
			old.Generation != current.Generation {
			return model.ErrVersionChanged
		}
		if next.Snapshot != "" {
			var sn snapshotRecord
			if err = get(tx, "snapshots", string(next.Snapshot), &sn); err != nil {
				return err
			}
			if sn.Snapshot.Token != token || sn.Snapshot.Revision != next.Revision || sn.Snapshot.XML == "" {
				return model.ErrIdentityChanged
			}
		}
		next.Version = old.Version + 1
		next.ReceiptRevision = record.Receipt
		next.Generation, next.Submitted = e.Generation, r.Job.Generation
		record.Observation = &next
		r.DocWrites[target.Index] = record
		return saveJob(tx, r)
	})
}

func docWriteTx(tx *bolt.Tx, id model.JobID, target DocWriteTarget, token string, before model.SnapshotID) (r jobRecord, e model.Entry, record docWriteRecord, err error) {
	r, err = jobTx(tx, id)
	if err != nil {
		return
	}
	e, err = liveJobEntry(tx, r)
	if err != nil {
		return
	}
	current, ok := jobJournal(r).PendingDocWrite(e)
	var payload struct {
		Before model.SnapshotID `json:"before_snapshot"`
	}
	if !ok || current.Index != target.Index || current.Operation.ID != target.Operation.ID ||
		json.Unmarshal(current.Operation.Payload, &payload) != nil || payload.Before == "" || payload.Before != before {
		err = ErrInvalidState
		return
	}
	if token != e.Token {
		err = model.ErrIdentityChanged
		return
	}
	if r.DocWrites == nil {
		r.DocWrites = make(map[int]docWriteRecord)
	}
	record = r.DocWrites[target.Index]
	if record.OperationID == "" {
		record = docWriteRecord{OperationID: current.Operation.ID, Token: token, Before: before}
	} else if record.OperationID != current.Operation.ID || record.Token != token || record.Before != before {
		err = model.ErrIdentityChanged
	}
	return
}
