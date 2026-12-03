package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type overwriteTarget struct {
	journal store.JobJournal
	entry   model.Entry
	before  model.Snapshot
	view    model.DocView
	body    []byte
	codec   *markdown.Codec
	start   string
	end     string
	media   *docMediaIntent
}

func (e *Engine) PreviewDocOverwrite(ctx context.Context, id model.JobID) (model.DocOverwritePreview, error) {
	ctx, cancel := context.WithTimeout(ctx, e.opt.InteractiveTimeout)
	defer cancel()

	if err := e.check(ctx); err != nil {
		return model.DocOverwritePreview{}, err
	}
	target, err := e.overwriteTarget(ctx, id, nil)
	if err != nil {
		return model.DocOverwritePreview{}, err
	}
	return model.DocOverwritePreview{
		Generation: target.entry.Generation, RemoteRevision: target.before.Revision, AssetCount: len(target.view.Assets),
	}, nil
}

func (e *Engine) OverwriteDoc(ctx context.Context, request model.DocOverwriteRequest) error {
	if !request.Confirm || request.JobID == "" || request.ExpectedGeneration == 0 || request.ExpectedRemoteRevision == "" {
		return model.ErrUnsupportedContent
	}
	ctx, cancel := context.WithTimeout(ctx, e.opt.InteractiveTimeout)
	defer cancel()

	if err := e.check(ctx); err != nil {
		return err
	}
	job, err := e.store.Job(ctx, request.JobID)
	if errors.Is(err, store.ErrNotFound) {
		return model.ErrVersionChanged
	}
	if err != nil {
		return err
	}
	ctx, unlock, err := e.entryLock(ctx, job.EntryID)
	if err != nil {
		return err
	}
	defer unlock()
	if e.deps.ShouldSync != nil {
		ok, err := e.deps.ShouldSync(ctx, job.EntryID)
		if err != nil {
			return err
		}
		if !ok {
			return store.ErrBusy
		}
	}
	target, err := e.overwriteTarget(ctx, request.JobID, &request)
	if err != nil {
		return err
	}
	ctx = withAIBundle(ctx, target.journal.Job.Bundle)
	op, err := e.bind(model.Operation{Kind: model.OperationDocOverwrite, BlockID: target.start})
	if err != nil {
		return err
	}
	payload := stepPayload{
		BeforeSnapshot: target.before.ID,
		OperationPayload: model.OperationPayload{
			Markdown: string(target.body), EndBlockID: target.end, ExplicitResolution: true,
		},
	}
	var staged map[string][]byte
	if target.media != nil {
		staged, err = e.stageDocMedia(ctx, target.media.digests)
		if err != nil {
			return err
		}
		payload.XML = string(target.media.xml)
		payload.Markdown = ""
		payload.DocMedia = target.media.digests
	}
	op.Payload, err = json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := e.store.ProtectBackup(ctx, job.ID, target.before.ID); err != nil {
		return err
	}
	if err := e.admitAIMutation(ctx, job, func(ctx context.Context) error {
		return e.store.RecordDocOverwrite(ctx, target.journal, op)
	}); err != nil {
		return err
	}
	index := len(target.journal.Operations)
	notDispatched := func(err error) error {
		result, _ := json.Marshal(stepResult{AfterSnapshot: target.before.ID, NotDispatched: true})
		if recordErr := e.store.RecordOperation(context.WithoutCancel(ctx), job.ID, index, result); recordErr != nil {
			return errors.Join(err, recordErr)
		}
		return e.pause(ctx, job, err)
	}
	if err := e.recheckDocWriteCheckpoint(ctx, target.entry.Token, target.view); err != nil {
		return notDispatched(err)
	}
	var applied cloud.ApplyResult
	var applyErr error
	if target.media == nil {
		applied, applyErr = e.source.ApplyDoc(ctx, target.entry.Token, target.before.Revision, []model.Operation{op})
	} else {
		applied, applyErr = (phasedSource{Source: e.source}).ApplyDocWithMedia(ctx, target.entry.Token, target.before.Revision, []model.Operation{op}, staged)
	}
	if errors.Is(applyErr, cloud.ErrNotDispatched) {
		return notDispatched(applyErr)
	}
	if err := e.retainDocWriteReceipt(ctx, job, target.entry.Token, index, op, target.before, applied, applyErr); err != nil {
		return errors.Join(model.ErrUnknownResult, err, e.store.MarkUnknown(context.WithoutCancel(ctx), job.ID))
	}
	if !trustedDocWriteReceipt(target.entry.Token, op, target.before, applied, applyErr) {
		return e.observeAfterUncertainWrite(ctx, target.codec, job, target.entry.Token, applyErr)
	}
	actual, view, readErr := e.fetchDocProjection(ctx, target.entry.Token, target.view.ProjectionVersion)
	if readErr == nil && actual.Token != target.entry.Token {
		readErr = model.ErrIdentityChanged
	}
	if readErr == nil {
		readErr = verifyDocStep(target.codec, target.view, view, actual, op)
	}
	if readErr == nil && applied.Revision != "" && applied.Revision != actual.Revision {
		readErr = model.ErrUnknownResult
	}
	if readErr != nil {
		markErr := e.store.MarkUnknown(context.WithoutCancel(ctx), job.ID)
		return errors.Join(model.ErrUnknownResult, applyErr, readErr, markErr)
	}
	if err := e.recordReadback(ctx, job.ID, index, actual); err != nil {
		return errors.Join(model.ErrUnknownResult, e.store.MarkUnknown(context.WithoutCancel(ctx), job.ID), err)
	}
	return e.confirm(ctx, job, actual)
}

func (e *Engine) overwriteTarget(ctx context.Context, id model.JobID, request *model.DocOverwriteRequest) (out overwriteTarget, err error) {
	journal, err := e.store.Journal(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return out, model.ErrVersionChanged
	}
	if err != nil {
		return out, err
	}
	entry, err := e.store.Entry(ctx, journal.Job.EntryID)
	if err != nil {
		return out, err
	}
	if request != nil && entry.Generation != request.ExpectedGeneration {
		return out, model.ErrVersionChanged
	}
	if journal.Job.State == model.StatusAwaitingVerification {
		return out, model.ErrUnknownResult
	}
	if !journal.CanOverwrite(entry) {
		return out, model.ErrUnsupportedContent
	}
	if _, err := e.bind(model.Operation{Kind: model.OperationDocOverwrite}); err != nil {
		return out, err
	}
	ctx = withAIBundle(ctx, journal.Job.Bundle)
	codec, err := e.codecForBundle(ctx, journal.Job.Bundle)
	if err != nil {
		return out, err
	}
	body, err := e.read(ctx, journal.Job.Local)
	if err != nil {
		return out, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return out, model.ErrUnsupportedContent
	}
	expected, err := e.overwriteCheckpoint(ctx, journal)
	if err != nil {
		return out, err
	}
	if request != nil && expected.Revision != request.ExpectedRemoteRevision {
		return out, model.ErrVersionChanged
	}
	_, initial, err := e.loadDoc(ctx, expected.ID)
	if err != nil {
		return out, err
	}
	before, view, err := e.fetchDocProjection(ctx, entry.Token, initial.ProjectionVersion)
	if err != nil {
		return out, err
	}
	if before.Revision == "" || before.Revision == "-1" || before.Token != expected.Token ||
		before.Revision != expected.Revision || !bytes.Equal(initial.XML, view.XML) ||
		!bytes.Equal(initial.ReferenceMap, view.ReferenceMap) {
		return out, model.ErrVersionChanged
	}
	start, end, err := markdown.OverwriteBounds(view)
	if err != nil {
		return out, err
	}
	media, err := e.prepareDocMedia(ctx, codec, journal.Job, body, view, before)
	if err != nil {
		return out, err
	}
	if media == nil {
		if err := codec.ValidateOverwriteTarget(body); err != nil {
			return out, err
		}
	}
	return overwriteTarget{journal: journal, entry: entry, before: before, view: view,
		body: body, codec: codec, start: start, end: end, media: media}, nil
}

// Earlier verified writes can advance our checkpoint. Every link must start
// exactly where the previous one finished, including the original baseline.
func (e *Engine) overwriteCheckpoint(ctx context.Context, journal store.JobJournal) (model.Snapshot, error) {
	prior, err := e.store.Snapshot(ctx, journal.Job.BaseRemote)
	if err != nil {
		return prior, err
	}
	for i, op := range journal.Operations {
		var payload stepPayload
		var result stepResult
		if json.Unmarshal(op.Payload, &payload) != nil || json.Unmarshal(journal.Results[i], &result) != nil || result.AfterSnapshot == "" {
			return prior, model.ErrUnknownResult
		}
		before, err := e.store.Snapshot(ctx, payload.BeforeSnapshot)
		if err != nil {
			return prior, err
		}
		if prior.Token != before.Token || prior.Revision != before.Revision || prior.XML != before.XML || prior.BlockMap != before.BlockMap {
			return prior, model.ErrVersionChanged
		}
		after, err := e.store.Snapshot(ctx, result.AfterSnapshot)
		if err != nil {
			return prior, err
		}
		if after.Token != prior.Token {
			return prior, model.ErrIdentityChanged
		}
		prior = after
	}
	return prior, nil
}

func verifyDocStep(codec *markdown.Codec, before, after model.DocView, observed model.Snapshot, op model.Operation) error {
	var payload stepPayload
	if json.Unmarshal(op.Payload, &payload) != nil {
		return model.ErrUnknownResult
	}
	if payload.DocMediaTarget != "" {
		body := []byte(payload.DocMediaTarget)
		if after.Revision == "" || before.Revision == after.Revision ||
			markdown.VerifyDocumentImageNeighbors(body, before, after, op) != nil {
			return model.ErrUnknownResult
		}
		return verifyDocMedia(body, payload.DocMedia, after, observed)
	}
	if op.Kind != model.OperationDocOverwrite {
		return codec.Verify(before, after, op)
	}
	if !payload.ExplicitResolution ||
		after.Revision == "" || after.Revision == before.Revision ||
		!markdown.SameDocumentTitle(before, after) {
		return model.ErrUnknownResult
	}
	if len(payload.DocMedia) > 0 {
		if strings.TrimSpace(payload.XML) == "" || payload.Markdown != "" {
			return model.ErrUnknownResult
		}
		return verifyDocMedia([]byte(payload.XML), payload.DocMedia, after, observed)
	}
	if strings.TrimSpace(payload.Markdown) == "" || !codec.MatchesOverwriteTarget([]byte(payload.Markdown), after) {
		return model.ErrUnknownResult
	}
	return nil
}
