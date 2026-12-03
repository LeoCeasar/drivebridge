package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type compiledDocPlan struct {
	Steps  []model.Operation       `json:"steps"`
	XML    string                  `json:"xml,omitempty"`
	Images map[string]model.BlobID `json:"images,omitempty"`
}

func (p *compiledDocPlan) verifyTarget(codec *markdown.Codec, desired []byte, view model.DocView, snapshot model.Snapshot) error {
	if p.XML != "" {
		return verifyDocMedia([]byte(p.XML), p.Images, view, snapshot)
	}
	if !codec.MatchesCompiledTarget(desired, view) {
		return model.ErrUnknownResult
	}
	return nil
}

func (e *Engine) startCompiledDocPlan(ctx context.Context, codec *markdown.Codec, job model.Job, token string, before model.Snapshot, baseline, current model.DocView, desired []byte, journalIndex int) (bool, error) {
	if _, err := e.bind(model.Operation{Kind: model.OperationBlockUpdateTextBatch}); err != nil {
		return false, nil
	}
	_, rangeErr := e.bind(model.Operation{Kind: model.OperationBlockReplaceRange})
	steps, err := codec.CompileSiblingEdits(desired, baseline, current, true, rangeErr == nil)
	if err != nil {
		return true, e.pause(ctx, job, err)
	}
	plan := &compiledDocPlan{Steps: steps}
	if len(steps) == 0 && e.opt.DocumentMediaWriteEnabled {
		intent, intentErr := e.prepareDocMedia(ctx, codec, job, desired, current, before)
		if intentErr == nil && intent != nil {
			plan.Steps, err = codec.CompileSiblingEditsWithMedia(desired, intent.xml, intent.digests, baseline, current, true, rangeErr == nil)
			if err != nil {
				return true, e.pause(ctx, job, err)
			}
			if len(plan.Steps) != 0 {
				plan.XML, plan.Images = string(intent.xml), intent.digests
				if _, err := e.stageDocMedia(ctx, plan.Images); err != nil {
					return true, e.pause(ctx, job, err)
				}
			}
		}
	}
	if len(plan.Steps) == 0 {
		return false, nil
	}
	var edits []model.DocTextEdit
	var ranges [][]string
	for _, op := range plan.Steps {
		if _, err := e.bind(op); err != nil {
			return true, e.pause(ctx, job, err)
		}
		var payload model.OperationPayload
		if json.Unmarshal(op.Payload, &payload) != nil {
			return true, e.pause(ctx, job, model.ErrUnsupportedContent)
		}
		edits = append(edits, payload.DocTextEdits...)
		if len(payload.DocSiblingIDs) > 0 {
			ranges = append(ranges, payload.DocSiblingIDs)
		}
	}
	if len(edits) != 0 || len(ranges) != 0 {
		if err := (phasedSource{Source: e.source}).CheckDocBlockPlan(ctx, token, before.Revision, edits, ranges); err != nil {
			if errors.Is(err, model.ErrVersionChanged) {
				err = errors.Join(errRemoteDrift, err)
			}
			return true, e.pause(ctx, job, err)
		}
	}
	blob, err := e.store.PutBlob(ctx, bytes.NewReader(desired))
	if err != nil {
		return true, e.pause(ctx, job, err)
	}
	return true, e.runCompiledDocPlan(ctx, codec, job, token, before, current, desired, blob, plan,
		compiledDocCursor{journalIndex: journalIndex, persistPlan: true})
}

func lastCompiledDocStep(journal store.JobJournal) stepPayload {
	var p stepPayload
	if n := len(journal.Operations); n != 0 {
		_ = json.Unmarshal(journal.Operations[n-1].Payload, &p)
	}
	return p
}

// Only already dispatched operations enter the journal. The first operation
// carries the immutable, preflighted remainder, including after a restart.
func (e *Engine) resumeCompiledDocPlan(ctx context.Context, codec *markdown.Codec, job model.Job, token string, journal store.JobJournal) (bool, error) {
	count := len(journal.Operations)
	last := lastCompiledDocStep(journal)
	if last.CompiledStep == 0 {
		return false, nil
	}
	var plan *compiledDocPlan
	for i := count - 1; i >= 0; i-- {
		var p stepPayload
		if json.Unmarshal(journal.Operations[i].Payload, &p) != nil || p.CompiledStep < 1 {
			break
		}
		if p.CompiledStep == 1 && p.CompiledPlan != nil {
			plan = p.CompiledPlan
			break
		}
	}
	if plan == nil || last.CompiledStep > len(plan.Steps) || last.CompiledStep < 1 {
		return true, model.ErrUnknownResult
	}
	// Reconciliation immediately preceding this method can have saved results.
	var err error
	if journal.Results[count-1] == nil {
		journal, err = e.store.Journal(ctx, job.ID)
		if err != nil {
			return true, err
		}
	}
	var result stepResult
	if json.Unmarshal(journal.Results[count-1], &result) != nil || result.AfterSnapshot == "" {
		return true, model.ErrUnknownResult
	}
	before, current, err := e.loadDoc(ctx, result.AfterSnapshot)
	if err != nil {
		return true, err
	}
	desired, err := e.read(ctx, journal.Desired)
	if err != nil {
		return true, err
	}
	next := last.CompiledStep
	if result.NotDispatched {
		next--
	}
	if next == len(plan.Steps) {
		if err := plan.verifyTarget(codec, desired, current, before); err != nil {
			return true, errors.Join(model.ErrUnknownResult, err)
		}
		return true, e.confirm(ctx, job, before)
	}
	if err := e.recheckDocWriteCheckpoint(ctx, token, current); err != nil {
		if errors.Is(err, model.ErrVersionChanged) {
			// The ordinary planner can incorporate the new remote edit from
			// this saved readback. Previously verified effects remain recorded.
			return false, nil
		}
		return true, e.pause(ctx, job, err)
	}
	return true, e.runCompiledDocPlan(ctx, codec, job, token, before, current, desired, journal.Desired, plan,
		compiledDocCursor{next: next, journalIndex: count})
}

type compiledDocCursor struct {
	next, journalIndex int
	persistPlan        bool
}

func (e *Engine) runCompiledDocPlan(ctx context.Context, codec *markdown.Codec, job model.Job, token string, before model.Snapshot, current model.DocView, desired []byte, blob model.BlobID, plan *compiledDocPlan, cursor compiledDocCursor) error {
	started := time.Now()
	quantum, bounded := ctx.Value(quantumKey{}).(dispatchQuantum)
	journalIndex := cursor.journalIndex
	for index := cursor.next; index < len(plan.Steps); index++ {
		if bounded && index > cursor.next && (index-cursor.next >= quantum.operations || time.Since(started) >= quantum.duration) {
			return errDispatchYield
		}
		op, err := e.bind(plan.Steps[index])
		if err != nil {
			return e.pause(ctx, job, err)
		}
		payload := stepPayload{BeforeSnapshot: before.ID, CompiledStep: index + 1}
		if json.Unmarshal(op.Payload, &payload.OperationPayload) != nil {
			return e.pause(ctx, job, model.ErrUnsupportedContent)
		}
		if cursor.persistPlan && index == 0 {
			payload.CompiledPlan = plan
		}
		var staged map[string][]byte
		if len(payload.DocMedia) != 0 {
			staged, err = e.stageDocMedia(ctx, payload.DocMedia)
			if err != nil {
				return e.pause(ctx, job, err)
			}
		}
		op.Payload, err = json.Marshal(payload)
		if err != nil {
			return err
		}
		if err := e.store.ProtectBackup(ctx, job.ID, before.ID); err != nil {
			return e.pause(ctx, job, err)
		}
		err = e.admitAIMutation(ctx, job, func(ctx context.Context) error {
			if journalIndex == 0 {
				return e.store.RecordPlan(ctx, job.ID, []model.Operation{op}, blob)
			}
			return e.store.AppendOperation(ctx, job.ID, op, blob)
		})
		if err != nil {
			return err
		}
		var applied cloud.ApplyResult
		var applyErr error
		if err := e.recheckDocWriteCheckpoint(ctx, token, current); err != nil {
			applyErr = errors.Join(cloud.ErrNotDispatched, err)
		} else if len(payload.DocMedia) != 0 {
			applied, applyErr = (phasedSource{Source: e.source}).ApplyDocWithMedia(ctx, token, current.Revision, []model.Operation{op}, staged)
		} else {
			applied, applyErr = e.source.ApplyDoc(ctx, token, current.Revision, []model.Operation{op})
		}
		if errors.Is(applyErr, cloud.ErrNotDispatched) {
			result, _ := json.Marshal(stepResult{AfterSnapshot: before.ID, NotDispatched: true})
			if err := e.store.RecordOperation(context.WithoutCancel(ctx), job.ID, journalIndex, result); err != nil {
				return errors.Join(applyErr, err)
			}
			if errors.Is(applyErr, model.ErrVersionChanged) {
				applyErr = errors.Join(errRemoteDrift, applyErr)
			}
			return e.pause(ctx, job, applyErr)
		}
		if err := e.retainDocWriteReceipt(ctx, job, token, journalIndex, op, before, applied, applyErr); err != nil {
			return errors.Join(model.ErrUnknownResult, err, e.store.MarkUnknown(context.WithoutCancel(ctx), job.ID))
		}
		if job.BaseRemote != "" && !trustedDocWriteReceipt(token, op, before, applied, applyErr) {
			return e.observeAfterUncertainWrite(ctx, codec, job, token, applyErr)
		}
		after, observed, readErr := e.readCompiledDocStep(ctx, codec, token, before, current, op, applied.Revision)
		if readErr == nil && index == len(plan.Steps)-1 {
			readErr = plan.verifyTarget(codec, desired, observed, after)
		}
		if readErr != nil {
			return errors.Join(model.ErrUnknownResult, applyErr, readErr, e.store.MarkUnknown(context.WithoutCancel(ctx), job.ID))
		}
		if err := e.recordReadback(ctx, job.ID, journalIndex, after); err != nil {
			return errors.Join(model.ErrUnknownResult, err, e.store.MarkUnknown(context.WithoutCancel(ctx), job.ID))
		}
		journalIndex++
		before, current = after, observed
	}
	return e.confirm(ctx, job, before)
}

func (e *Engine) readCompiledDocStep(ctx context.Context, codec *markdown.Codec, token string, before model.Snapshot, current model.DocView, op model.Operation, receiptRevision string) (model.Snapshot, model.DocView, error) {
	document, err := e.source.FetchDoc(ctx, token, "")
	if err != nil {
		return model.Snapshot{}, model.DocView{}, err
	}
	if document.Token != token || document.Revision == "" || len(document.Warnings) != 0 ||
		(receiptRevision != "" && document.Revision != receiptRevision) {
		return model.Snapshot{}, model.DocView{}, model.ErrUnknownResult
	}
	return e.validateCompiledDocReadback(ctx, codec, token, before, current, op, document)
}

func (e *Engine) validateCompiledDocReadback(ctx context.Context, codec *markdown.Codec, token string, before model.Snapshot, current model.DocView, op model.Operation, document cloud.Document) (model.Snapshot, model.DocView, error) {
	view, err := codec.Decode(document.XML, document.Revision, markdown.Options{
		ProjectionVersion: current.ProjectionVersion, SourceURL: document.SourceURL, ReferenceMap: document.ReferenceMap,
	})
	if err != nil {
		return model.Snapshot{}, view, err
	}
	var payload model.OperationPayload
	if json.Unmarshal(op.Payload, &payload) != nil ||
		!docWriteReferencesMatch(current, view, op, payload) {
		return model.Snapshot{}, view, model.ErrUnknownResult
	}
	if err := codec.VerifyCompiledStepWithMedia(current, view, op, func(wanted, returned string) bool {
		return payload.DocMedia[wanted] != "" && returned != ""
	}); err != nil {
		return model.Snapshot{}, view, err
	}
	// The compiled step verified the exact native blocks it preserved. Reuse
	// cached bytes only for matching retained resource identities.
	assets := make(map[string]string, len(current.Assets))
	for _, asset := range current.Assets {
		assets[asset.Path] = asset.Token
	}
	retained := make(map[string]model.BlobID, len(view.Assets))
	for _, asset := range view.Assets {
		if asset.Token != "" && assets[asset.Path] == asset.Token {
			retained[asset.Path] = before.DocMedia[asset.Path]
		}
	}
	after, err := e.saveDocView(ctx, token, view, retained)
	if err == nil && len(payload.DocMedia) != 0 {
		err = codec.VerifyCompiledStepWithMedia(current, view, op, docMediaMatcher(payload.DocMedia, view, after))
	}
	return after, view, err
}
