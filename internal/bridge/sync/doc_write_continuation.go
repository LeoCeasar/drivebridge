package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func (e *Engine) continueLatestDocWrite(ctx context.Context, codec *markdown.Codec, target docWriteReviewTarget, observed store.DocWriteObservation) (model.DocWriteReview, error) {
	review := target.State.DocWriteReview
	if !review.CanContinue || observed.Snapshot != target.State.Snapshot ||
		observed.Revision != review.Revision || observed.Reason != review.Reason {
		return review, model.ErrVersionChanged
	}
	if err := e.checkDocContinuationAdmission(ctx, target.Entry.ID); err != nil {
		return review, err
	}
	snapshot, view, err := e.loadDoc(ctx, observed.Snapshot)
	if err != nil {
		return review, err
	}
	complete, err := e.matchesAcceptedDocIntent(ctx, codec, target, snapshot.ID, observed.BlockID)
	if err != nil || !complete {
		return review, errors.Join(model.ErrUnsupportedContent, err)
	}
	latest, err := e.read(ctx, target.Entry.Local)
	if err != nil {
		return review, err
	}
	desired := markdown.AcceptedCodeInsertIntent(latest, target.Operation, view, observed.BlockID)
	if desired == nil {
		return review, model.ErrUnsupportedContent
	}
	op, err := e.planDocWriteContinuation(codec, view, desired, target, snapshot.ID)
	if err != nil {
		return review, err
	}
	desiredBlob, err := e.store.PutBlob(ctx, bytes.NewReader(desired))
	if err != nil {
		return review, err
	}
	jobs, err := e.store.Pending(ctx)
	if err != nil {
		return review, err
	}
	index := slices.IndexFunc(jobs, func(job model.Job) bool {
		return job.EntryID == target.Entry.ID && job.Generation == target.Entry.Generation && job.Local == target.Entry.Local
	})
	if index < 0 {
		return review, model.ErrVersionChanged
	}
	if err := e.recheckDocWriteCheckpoint(ctx, target.Entry.Token, view); err != nil {
		return review, err
	}
	var draft model.Job
	err = e.admitAIMutation(ctx, jobs[index], func(ctx context.Context) error {
		var beginErr error
		draft, beginErr = e.store.BeginDocWriteContinuation(ctx, store.DocWriteContinuationPlan{
			Original: target.Journal.Job.ID, Target: target.DocWriteTarget, Entry: target.Entry, Draft: jobs[index].ID,
			Before: target.Payload.BeforeSnapshot, Review: target.State, Desired: desiredBlob, Write: op,
		})
		return beginErr
	})
	if err != nil {
		return review, err
	}
	if err = e.recheckDocWriteCheckpoint(ctx, target.Entry.Token, view); err != nil {
		return review, errors.Join(err, e.store.MarkUnknown(context.WithoutCancel(ctx), draft.ID))
	}
	if err := e.checkDocContinuationAdmission(ctx, target.Entry.ID); err != nil {
		return review, errors.Join(err, e.store.MarkUnknown(context.WithoutCancel(ctx), draft.ID))
	}
	currentEntry, err := e.store.Entry(ctx, target.Entry.ID)
	if err != nil || currentEntry.Generation != draft.Generation || currentEntry.Local != draft.Local ||
		currentEntry.Token != target.Entry.Token || currentEntry.FrozenBy != "" {
		return review, errors.Join(model.ErrGenerationChanged, err, e.store.MarkUnknown(context.WithoutCancel(ctx), draft.ID))
	}
	applied, applyErr := e.source.ApplyDoc(ctx, target.Entry.Token, snapshot.Revision, []model.Operation{op})
	if !trustedDocWriteReceipt(target.Entry.Token, op, snapshot, applied, applyErr) {
		return review, errors.Join(model.ErrUnknownResult, applyErr, e.store.MarkUnknown(context.WithoutCancel(ctx), draft.ID))
	}
	if err = e.retainDocWriteReceipt(ctx, draft, target.Entry.Token, 0, op, snapshot, applied, applyErr); err != nil {
		return review, errors.Join(model.ErrUnknownResult, err, e.store.MarkUnknown(context.WithoutCancel(ctx), draft.ID))
	}
	return e.verifyDocWriteContinuation(ctx, codec, target, draft.ID)
}

func (e *Engine) checkDocContinuationAdmission(ctx context.Context, id model.EntryID) error {
	if e.deps.ShouldSync == nil {
		return nil
	}
	allowed, err := e.deps.ShouldSync(ctx, id)
	if err != nil {
		return err
	}
	if !allowed {
		return store.ErrFrozen
	}
	return nil
}

func (e *Engine) planDocWriteContinuation(codec *markdown.Codec, current model.DocView, desired []byte, target docWriteReviewTarget, snapshot model.SnapshotID) (model.Operation, error) {
	plan, err := codec.PlanMerged(desired, current, current)
	if err != nil || plan.ConflictReason != "" || len(plan.Operations) != 1 {
		return model.Operation{}, errors.Join(model.ErrUnsupportedContent, err)
	}
	op := plan.Operations[0]
	if op.Kind != model.OperationBlockReplace || op.BlockID != target.Operation.AfterBlockID || op.BlockID == target.State.BlockID {
		return model.Operation{}, model.ErrUnsupportedContent
	}
	report, err := codec.PreflightMerged(desired, current, current, false)
	if err != nil || !report.Converged || report.Steps != 1 || !slices.Equal(report.Kinds, []string{model.OperationBlockReplace}) {
		return model.Operation{}, errors.Join(model.ErrUnsupportedContent, err)
	}
	op, err = e.bind(op)
	if err != nil {
		return model.Operation{}, err
	}
	op, err = codec.ProjectHash(op, current)
	if err != nil {
		return model.Operation{}, err
	}
	var payload model.OperationPayload
	if json.Unmarshal(op.Payload, &payload) != nil || payload.XML == "" ||
		payload.DocMediaTarget != "" || len(payload.DocMedia) != 0 || len(payload.DocSiblingIDs) != 0 {
		return model.Operation{}, model.ErrUnsupportedContent
	}
	op.Payload, err = json.Marshal(stepPayload{OperationPayload: payload, BeforeSnapshot: snapshot})
	return op, err
}

// verifyDocWriteContinuation only reads and commits proven results. Even after
// restart or a lost IPC response, the reserved operation is never sent again.
func (e *Engine) verifyDocWriteContinuation(ctx context.Context, codec *markdown.Codec, target docWriteReviewTarget, id model.JobID) (model.DocWriteReview, error) {
	review := target.State.DocWriteReview
	journal, err := e.store.Journal(ctx, id)
	if err != nil {
		return review, err
	}
	pending, ok := docWriteTarget(target.Entry, journal)
	if !ok || journal.DocContinuationOwner != target.Journal.Job.ID || len(journal.Operations) != 1 {
		return review, model.ErrUnknownResult
	}
	next, err := e.observeDocWrite(ctx, codec, pending)
	if saveErr := e.saveDocWriteObservation(ctx, pending, next); saveErr != nil {
		return review, errors.Join(err, saveErr)
	}
	if err != nil || next.Reason != "exact_effect" || next.ReceiptRevision == "" || next.ReceiptRevision != next.Revision {
		return review, errors.Join(model.ErrUnknownResult, err)
	}
	actual, current, err := e.loadDoc(ctx, next.Snapshot)
	if err != nil {
		return review, err
	}
	desired, err := e.read(ctx, journal.Desired)
	if err != nil {
		return review, err
	}
	if !codec.Matches(desired, current) {
		return review, model.ErrUnknownResult
	}
	candidate, err := e.store.ConfirmDocWriteContinuation(context.WithoutCancel(ctx), target.Journal.Job.ID, target.DocWriteTarget, id, actual)
	if err != nil {
		return review, err
	}
	review.Reason, review.Revision, review.Accepted = "continuation_verified", actual.Revision, true
	review.CanContinue, review.ContinuationPending = false, false
	if err := e.publisher.Publish(ctx, candidate); err != nil && !errors.Is(err, model.ErrGenerationChanged) {
		return review, err
	}
	return review, nil
}
