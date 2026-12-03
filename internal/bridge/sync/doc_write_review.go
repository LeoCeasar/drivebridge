package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"time"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/online"
	"github.com/rclone/rclone/internal/bridge/store"
)

const docObservationInterval = 5 * time.Minute

type docWriteReviewTarget struct {
	store.DocWriteTarget
	Entry   model.Entry
	Journal store.JobJournal
	Payload stepPayload
	State   store.DocWriteObservation
}

func docWriteTarget(entry model.Entry, journal store.JobJournal) (docWriteReviewTarget, bool) {
	target, ok := journal.PendingDocWrite(entry)
	if !ok {
		return docWriteReviewTarget{}, false
	}
	out := docWriteReviewTarget{DocWriteTarget: target, Entry: entry, Journal: journal, State: journal.DocWriteObservation(target, entry)}
	if json.Unmarshal(target.Operation.Payload, &out.Payload) != nil || out.Payload.BeforeSnapshot == "" {
		return docWriteReviewTarget{}, false
	}
	return out, true
}

func (e *Engine) retainDocWriteReceipt(ctx context.Context, j model.Job, token string, index int, op model.Operation, before model.Snapshot, result cloud.ApplyResult, applyErr error) error {
	if j.BaseRemote == "" || !trustedDocWriteReceipt(token, op, before, result, applyErr) {
		return nil
	}
	return e.store.RecordDocWriteReceipt(context.WithoutCancel(ctx), j.ID, store.DocWriteTarget{Index: index, Operation: op}, token, before.ID, result.Revision)
}

func trustedDocWriteReceipt(token string, op model.Operation, before model.Snapshot, result cloud.ApplyResult, applyErr error) bool {
	return applyErr == nil && result.Result == "success" && len(result.Warnings) == 0 &&
		token != "" && before.Token == token && result.ReceiptToken == token &&
		op.Route != "" && result.ReceiptRoute == op.Route && compareDocRevisions(result.Revision, before.Revision) > 0
}

// Both document routes expose positive numeric revisions. Treat other
// strings as unordered, even when a legacy adapter supplied them.
func compareDocRevisions(left, right string) int {
	a, aErr := strconv.ParseUint(left, 10, 64)
	b, bErr := strconv.ParseUint(right, 10, 64)
	switch {
	case aErr != nil || bErr != nil || a == 0 || b == 0 || a == b:
		return 0
	case a < b:
		return -1
	default:
		return 1
	}
}

func (e *Engine) docWriteReviewDue(target docWriteReviewTarget) bool {
	state := target.State
	if state.Paused {
		return false
	}
	if state.Accepted && state.ReadyToPublish && state.Reason == "code_blank_spaces" && state.Revision == state.ReceiptRevision {
		return state.NextDue.IsZero() || !e.now().Before(state.NextDue)
	}
	if e.now().Before(state.NextDue) {
		return false
	}
	switch state.Reason {
	case "exact_effect":
		return state.ReceiptRevision != "" && state.ReceiptRevision == state.Revision
	case "code_blank_spaces", "content_or_context_changed", "identity_changed", "cloud_advanced_after_receipt":
		return false
	}
	return state.Effective < 3 && state.Protocol < 3
}

func (e *Engine) observeDocWrite(ctx context.Context, codec *markdown.Codec, target docWriteReviewTarget) (store.DocWriteObservation, error) {
	out := target.State
	before, prior, err := e.loadDoc(ctx, target.Payload.BeforeSnapshot)
	if err != nil {
		return e.failedDocObservation(out, ctx, err), err
	}
	out.BaseRevision = before.Revision
	if before.Token != target.Entry.Token {
		out.Reason = "identity_changed"
		return out, model.ErrIdentityChanged
	}
	document, err := e.source.FetchDoc(ctx, target.Entry.Token, "")
	if err == nil {
		switch {
		case document.Token != target.Entry.Token:
			err = model.ErrIdentityChanged
		case document.Revision == "" || len(document.Warnings) != 0 || len(document.XML) == 0:
			err = model.ErrUnknownResult
		}
	}
	if err != nil {
		return e.failedDocObservation(out, ctx, err), err
	}
	var snapshot model.Snapshot
	var view model.DocView
	var verifyErr error
	if target.Payload.CompiledStep != 0 {
		snapshot, view, verifyErr = e.validateCompiledDocReadback(ctx, codec, target.Entry.Token, before, prior, target.Operation, document)
	}
	if snapshot.ID == "" {
		snapshot, view, err = e.saveDocProjection(ctx, document, prior.ProjectionVersion)
		if err != nil {
			return e.failedDocObservation(out, ctx, err), err
		}
	}
	if target.Payload.CompiledStep == 0 {
		verifyErr = verifyDocStep(codec, prior, view, snapshot, target.Operation)
	}
	if !docWriteReferencesMatch(prior, view, target.Operation, target.Payload.OperationPayload) {
		verifyErr = model.ErrUnknownResult
	}
	if out.Snapshot != "" {
		previous, loadErr := e.store.Snapshot(ctx, out.Snapshot)
		if loadErr != nil {
			return out, loadErr
		}
		if previous.Token == snapshot.Token && previous.Revision == snapshot.Revision &&
			previous.XML == snapshot.XML && previous.Markdown == snapshot.Markdown &&
			previous.BlockMap == snapshot.BlockMap && maps.Equal(previous.DocMedia, snapshot.DocMedia) {
			snapshot = previous
		}
	}
	out.Effective++
	out.NextDue = e.now().Add(docObservationInterval)
	out.Revision, out.Snapshot = snapshot.Revision, snapshot.ID
	out.Difference, out.BlockID = nil, ""
	out.Accepted = out.AcceptedSnapshot != "" && out.AcceptedSnapshot == out.Snapshot
	out.ReadyToPublish = out.Accepted && out.ReadyToPublish
	switch {
	case document.Revision == before.Revision && bytes.Equal(document.XML, prior.XML):
		out.Reason = "old_revision"
	case document.Revision == before.Revision:
		out.Reason = "content_or_context_changed"
	case compareDocRevisions(document.Revision, out.ReceiptRevision) < 0:
		out.Reason = "receipt_revision_pending"
	case compareDocRevisions(document.Revision, out.ReceiptRevision) > 0 && verifyErr != nil:
		out.Reason = "cloud_advanced_after_receipt"
	case verifyErr == nil:
		out.Reason = "exact_effect"
	case target.Payload.CompiledStep == 0 && bytes.Equal(prior.ReferenceMap, view.ReferenceMap):
		diff := codec.ObserveCodeInsertDifference(prior, view, target.Operation)
		if diff.RemovedSpaces > 0 {
			out.Reason, out.BlockID, out.Difference = "code_blank_spaces", diff.BlockID, &diff
			break
		}
		fallthrough
	default:
		out.Reason = "content_or_context_changed"
	}
	return out, nil
}

func (e *Engine) failedDocObservation(out store.DocWriteObservation, ctx context.Context, err error) store.DocWriteObservation {
	failure := online.Capture(ctx, err, "update", "document_readback", "dispatched_unconfirmed", e.now())
	out.Failed++
	out.NextDue = e.now().Add(docObservationInterval)
	out.Reason = failure.Cause
	switch failure.Cause {
	case "protocol_error", "api_error_unknown", "unclassified_error", "verification_unavailable", "unsupported_content":
		out.Protocol++
	}
	return out
}

func (e *Engine) reconcileDocWrite(ctx context.Context, codec *markdown.Codec, target docWriteReviewTarget) (model.Snapshot, error) {
	if !e.docWriteReviewDue(target) {
		return model.Snapshot{}, nil
	}
	next, err := e.observeDocWrite(ctx, codec, target)
	if saveErr := e.saveDocWriteObservation(ctx, target, next); saveErr != nil {
		return model.Snapshot{}, errors.Join(err, saveErr)
	}
	if err != nil {
		return model.Snapshot{}, errors.Join(model.ErrUnknownResult, err)
	}
	if next.ReceiptRevision != next.Revision || next.Reason != "exact_effect" &&
		!(next.Reason == "code_blank_spaces" && next.Accepted) {
		return model.Snapshot{}, model.ErrUnknownResult
	}
	return e.store.Snapshot(ctx, next.Snapshot)
}

func docWriteReferencesMatch(before, after model.DocView, op model.Operation, payload model.OperationPayload) bool {
	// The media and overwrite verifiers own their intentional reference
	// changes. Ordinary reconciled block edits preserve the reference map.
	return op.Kind == model.OperationDocOverwrite || len(payload.DocMedia) != 0 ||
		payload.DocMediaTarget != "" || bytes.Equal(before.ReferenceMap, after.ReferenceMap)
}

func (e *Engine) matchesAcceptedDocIntent(ctx context.Context, codec *markdown.Codec, target docWriteReviewTarget, snapshot model.SnapshotID, blockID string) (bool, error) {
	_, view, err := e.loadDoc(ctx, snapshot)
	if err != nil {
		return false, err
	}
	frozen, err := e.read(ctx, target.Journal.Desired)
	if err != nil {
		return false, err
	}
	accepted := markdown.AcceptedCodeInsertIntent(frozen, target.Operation, view, blockID)
	return accepted != nil && codec.Matches(accepted, view), nil
}

// finishAcceptedDocWrite runs in normal sync after the fresh observation.
// A user decision is scoped to one block and cannot waive the rest of the plan.
func (e *Engine) finishAcceptedDocWrite(ctx context.Context, codec *markdown.Codec, target docWriteReviewTarget, actual model.Snapshot) (bool, error) {
	if !target.State.Accepted || !target.State.ReadyToPublish ||
		target.State.AcceptedSnapshot != actual.ID || target.State.ReceiptRevision != actual.Revision {
		return false, nil
	}
	matches, err := e.matchesAcceptedDocIntent(ctx, codec, target, actual.ID, target.State.BlockID)
	if err != nil || !matches {
		return true, errors.Join(model.ErrUnknownResult, err)
	}
	return true, e.confirm(ctx, target.Journal.Job, actual)
}

func (e *Engine) saveDocWriteObservation(ctx context.Context, target docWriteReviewTarget, next store.DocWriteObservation) error {
	return e.store.SaveDocWriteObservation(context.WithoutCancel(ctx), target.Journal.Job.ID, target.DocWriteTarget, target.Entry.Token, target.Payload.BeforeSnapshot, target.State.DocWriteReview, next)
}

// ReviewDocWrite handles the UI's read-only observation and local decisions
// through the same entry lock as synchronization.
func (e *Engine) ReviewDocWrite(ctx context.Context, req model.DocWriteReviewRequest) (model.DocWriteReview, error) {
	journal, err := e.store.Journal(ctx, req.JobID)
	if err != nil {
		return model.DocWriteReview{}, err
	}
	ctx, unlock, err := e.entryLock(ctx, journal.Job.EntryID)
	if err != nil {
		return model.DocWriteReview{}, err
	}
	defer unlock()
	journal, err = e.store.Journal(ctx, req.JobID)
	if err != nil {
		return model.DocWriteReview{}, err
	}
	entry, err := e.store.Entry(ctx, journal.Job.EntryID)
	if err != nil {
		return model.DocWriteReview{}, err
	}
	target, ok := docWriteTarget(entry, journal)
	if !ok || journal.DocContinuationOwner != "" || journal.Job.State != model.StatusAwaitingVerification {
		return model.DocWriteReview{}, model.ErrVersionChanged
	}
	state := target.State
	if state.OperationID != req.ExpectedOperation || state.Version != req.ExpectedVersion ||
		state.Generation != req.ExpectedGeneration {
		return state.DocWriteReview, model.ErrVersionChanged
	}
	if id := journal.DocWriteContinuation(target.DocWriteTarget); id != "" {
		if req.Action != "observe" {
			return state.DocWriteReview, model.ErrVersionChanged
		}
		if err := e.check(ctx); err != nil {
			return state.DocWriteReview, err
		}
		ctx = withAIBundle(ctx, journal.Job.Bundle)
		codec, err := e.codecForBundle(ctx, journal.Job.Bundle)
		if err != nil {
			return state.DocWriteReview, err
		}
		return e.verifyDocWriteContinuation(ctx, codec, target, id)
	}
	next := state
	switch req.Action {
	case "pause":
		next.Paused = true
	case "resume":
		if !state.Paused {
			return state.DocWriteReview, store.ErrInvalidState
		}
		next.Paused = false
	case "continue_latest":
		if !req.ConfirmContinue || !state.CanContinue || req.ExpectedRevision != state.Revision {
			return state.DocWriteReview, model.ErrVersionChanged
		}
	case "observe", "accept":
		if state.Paused || req.Action == "accept" && (state.Reason != "code_blank_spaces" || state.Difference == nil) {
			return state.DocWriteReview, store.ErrInvalidState
		}
	default:
		return state.DocWriteReview, store.ErrInvalidState
	}
	if req.Action == "observe" || req.Action == "accept" || req.Action == "continue_latest" {
		if err := e.check(ctx); err != nil {
			return state.DocWriteReview, err
		}
		ready, err := e.store.JobOnlineDue(ctx, req.JobID, e.now())
		if err != nil {
			return state.DocWriteReview, err
		}
		if !ready || req.Action == "observe" && e.now().Before(state.ManualAfter) {
			return state.DocWriteReview, store.ErrBusy
		}
		ctx = withAIBundle(ctx, journal.Job.Bundle)
		codec, err := e.codecForBundle(ctx, journal.Job.Bundle)
		if err != nil {
			return state.DocWriteReview, err
		}
		next, err = e.observeDocWrite(ctx, codec, target)
		if req.Action == "observe" {
			next.ManualAfter = e.now().Add(10 * time.Second)
		}
		if err != nil {
			e.retainJobFailure(ctx, req.JobID, err, lastDocWriteDiagnosticID(journal))
			return next.DocWriteReview, errors.Join(err, e.saveDocWriteObservation(ctx, target, next))
		}
		if req.Action == "continue_latest" {
			return e.continueLatestDocWrite(ctx, codec, target, next)
		}
		if req.Action == "accept" {
			if next.Snapshot != state.Snapshot || next.Revision != state.Revision || next.BlockID != state.BlockID || next.Reason != state.Reason {
				return next.DocWriteReview, errors.Join(model.ErrVersionChanged, e.saveDocWriteObservation(ctx, target, next))
			}
			next.Accepted, next.AcceptedSnapshot = true, next.Snapshot
			if next.ReceiptRevision == next.Revision {
				next.ReadyToPublish, err = e.matchesAcceptedDocIntent(ctx, codec, target, next.Snapshot, next.BlockID)
				if err != nil {
					return state.DocWriteReview, err
				}
			}
			next.NextDue = time.Time{}
		}
	}
	if err := e.saveDocWriteObservation(ctx, target, next); err != nil {
		return state.DocWriteReview, err
	}
	next.Version++
	return next.DocWriteReview, nil
}

func lastDocWriteDiagnosticID(j store.JobJournal) string {
	if j.Online != nil && j.Online.Last != nil {
		return j.Online.Last.ID
	}
	return ""
}

func (e *Engine) observeAfterUncertainWrite(ctx context.Context, codec *markdown.Codec, job model.Job, token string, cause error) error {
	if err := e.store.MarkUnknown(context.WithoutCancel(ctx), job.ID); err != nil {
		return errors.Join(model.ErrUnknownResult, cause, err)
	}
	entry, err := e.store.Entry(ctx, job.EntryID)
	if err != nil {
		return errors.Join(model.ErrUnknownResult, cause, err)
	}
	if entry.Token != token {
		return errors.Join(model.ErrUnknownResult, cause, model.ErrIdentityChanged)
	}
	journal, err := e.store.Journal(ctx, job.ID)
	if err != nil {
		return errors.Join(model.ErrUnknownResult, cause, err)
	}
	if target, ok := docWriteTarget(entry, journal); ok {
		next, err := e.observeDocWrite(ctx, codec, target)
		return errors.Join(model.ErrUnknownResult, cause, err, e.saveDocWriteObservation(ctx, target, next))
	}
	return errors.Join(model.ErrUnknownResult, cause)
}
