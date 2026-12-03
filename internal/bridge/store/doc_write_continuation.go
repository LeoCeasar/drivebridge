package store

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// DocWriteContinuation returns the single authorized draft operation, if one
// has already been reserved. The unresolved original job still owns dispatch.
func (j JobJournal) DocWriteContinuation(target DocWriteTarget) model.JobID {
	return j.docWrites[target.Index].Continuation
}

type DocWriteContinuationPlan struct {
	Original model.JobID
	Target   DocWriteTarget
	Entry    model.Entry
	Before   model.SnapshotID
	Review   DocWriteObservation
	Draft    model.JobID
	Desired  model.BlobID
	Write    model.Operation
}

// BeginDocWriteContinuation reserves a single dispatch. Recovery may observe
// it, including after an interruption between this transaction and dispatch.
func (s *Store) BeginDocWriteContinuation(ctx context.Context, plan DocWriteContinuationPlan) (job model.Job, err error) {
	ops := []model.Operation{plan.Write}
	raw, err := json.Marshal(ops)
	if err != nil {
		return job, err
	}
	planBlob, err := s.PutBlob(ctx, bytes.NewReader(raw))
	if err != nil {
		return job, err
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		old, entry, record, err := docWriteTx(tx, plan.Original, plan.Target, plan.Entry.Token, plan.Before)
		if err != nil {
			return err
		}
		review := jobJournal(old).DocWriteObservation(plan.Target, entry)
		if !review.CanContinue || entry.Generation != plan.Entry.Generation || entry.Local != plan.Entry.Local ||
			entry.RemoteCheckpoint != plan.Entry.RemoteCheckpoint || entry.FrozenBy != "" ||
			review.Version != plan.Review.Version || review.Snapshot != plan.Review.Snapshot || old.ResolutionOrigin != "" {
			return model.ErrVersionChanged
		}
		if plan.Write.ID == "" || plan.Write.Kind != model.OperationBlockReplace ||
			plan.Write.BlockID != plan.Target.Operation.AfterBlockID || plan.Write.BlockID == review.BlockID {
			return ErrInvalidState
		}
		if err := s.checkBlob(plan.Desired); err != nil {
			return err
		}
		if managedEntryPending(tx, entry.ID) {
			return ErrBusy
		}
		var latest jobRecord
		if err := each[jobRecord](tx, "jobs", func(candidate jobRecord) error {
			if candidate.Job.EntryID != entry.ID || candidate.Job.ID == old.Job.ID ||
				candidate.Superseded || !pending(candidate.Job.State) {
				return nil
			}
			if latest.Job.ID != "" || candidate.Job.Generation != entry.Generation ||
				candidate.Job.Local != entry.Local || candidate.Job.State != model.StatusQueued || !unsentJob(candidate) {
				return ErrBusy
			}
			latest = candidate
			return nil
		}); err != nil {
			return err
		}
		if latest.Job.ID == "" || latest.Job.ID != plan.Draft || latest.Job.Bundle != old.Job.Bundle || latest.ResolutionOrigin != "" {
			return model.ErrVersionChanged
		}
		if err := put(tx, "recovery", string(latest.Job.ID)+":"+string(review.Snapshot), recoveryRecord{JobID: latest.Job.ID, SnapshotID: review.Snapshot}); err != nil {
			return err
		}
		review.Accepted, review.AcceptedSnapshot = true, review.Snapshot
		review.Version++
		record.Continuation, record.Observation = latest.Job.ID, &review
		old.DocWrites[plan.Target.Index] = record
		if err := saveJob(tx, old); err != nil {
			return err
		}
		latest.Job.BaseRemote, latest.Job.BaseLocal = review.Snapshot, old.Job.Local
		latest.Job.Plan, latest.Job.OperationIDs = planBlob, []string{plan.Write.ID}
		latest.DocContinuationOwner = old.Job.ID
		latest.Job.State, latest.Operations, latest.Desired = model.StatusUploading, ops, plan.Desired
		entry.Status, entry.Desired = model.StatusUploading, plan.Desired
		if err := saveEntry(tx, entry); err != nil {
			return err
		}
		job = latest.Job
		return saveJob(tx, latest)
	})
	return
}

// ConfirmDocWriteContinuation retires the old write guard only after the new
// operation has its own receipt and verified readback. The old request
// and the lack of its receipt remain in history.
func (s *Store) ConfirmDocWriteContinuation(ctx context.Context, previous model.JobID, target DocWriteTarget, draft model.JobID, actual model.Snapshot) (candidate model.PublishCandidate, err error) {
	actual, err = s.prepareSnapshot(actual)
	if err != nil {
		return
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		old, err := jobTx(tx, previous)
		if err != nil {
			return err
		}
		entry, err := liveJobEntry(tx, old)
		if err != nil {
			return err
		}
		activeTarget, ok := jobJournal(old).PendingDocWrite(entry)
		record := old.DocWrites[target.Index]
		if !ok || activeTarget.Index != target.Index || activeTarget.Operation.ID != target.Operation.ID ||
			record.Continuation != draft || record.Observation == nil || record.Token != actual.Token || entry.FrozenBy != "" {
			return model.ErrVersionChanged
		}
		next, err := jobTx(tx, draft)
		if err != nil {
			return err
		}
		receipt := next.DocWrites[0]
		if next.Superseded || next.DocContinuationOwner != old.Job.ID || next.Job.EntryID != entry.ID || next.Job.BaseRemote != record.Observation.Snapshot ||
			len(next.Operations) != 1 || receipt.OperationID != next.Operations[0].ID || receipt.Token != actual.Token ||
			receipt.Before != next.Job.BaseRemote || receipt.Receipt == "" || receipt.Receipt != actual.Revision {
			return model.ErrUnknownResult
		}
		raw, _ := json.Marshal(struct {
			After model.SnapshotID `json:"after_snapshot"`
		}{actual.ID})
		next.Results = map[int]json.RawMessage{0: raw}
		next.DocContinuationOwner = ""
		old.Superseded = true
		old.Job.State = model.StatusBlocked
		old.ErrorCode = "doc_continued_by_user"
		old.CompletedAt = time.Now().UTC()
		if err := saveJob(tx, old); err != nil {
			return err
		}
		candidate, err = s.confirmJobTx(tx, next, entry, actual)
		return err
	})
	return
}
