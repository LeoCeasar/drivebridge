package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
)

type stepPayload struct {
	model.OperationPayload
	BeforeSnapshot model.SnapshotID `json:"before_snapshot"`
	CompiledStep   int              `json:"compiled_step,omitempty"`
	CompiledPlan   *compiledDocPlan `json:"compiled_plan,omitempty"`
}
type stepResult struct {
	NotDispatched bool             `json:"not_dispatched,omitempty"`
	AfterSnapshot model.SnapshotID `json:"after_snapshot"`
}

func (e *Engine) bind(op model.Operation) (model.Operation, error) {
	route := cloud.ShortcutXMLRoute
	switch op.Kind {
	case model.OperationDocOverwrite:
		route = cloud.ShortcutMarkdownRoute
	case model.OperationBlockUpdateTextBatch:
		route = cloud.NativeDocTextRoute
	}
	for _, grant := range e.source.Capabilities() {
		if grant.Verified && grant.Evidence != "" && grant.CLISourceRevision == cloud.CLIRevision && grant.Descriptor.Kind == op.Kind && grant.Descriptor.Route == route && grant.Descriptor.ID != "" {
			op.Route = grant.Descriptor.Route
			op.CapabilityID = grant.Descriptor.ID
			op.ID = uuid.NewString()
			return op, nil
		}
	}
	return op, model.ErrUnsupportedContent
}
func (e *Engine) syncDoc(ctx context.Context, j model.Job, en model.Entry) error {
	ctx = withAIBundle(ctx, j.Bundle)
	codec, codecErr := e.codecForBundle(ctx, j.Bundle)
	if codecErr != nil {
		return codecErr
	}
	journal, err := e.store.Journal(ctx, j.ID)
	if err != nil {
		return err
	}
	if repair := journal.CreateListRepair; repair != nil {
		if en.Token != repair.Original.Token {
			return model.ErrIdentityChanged
		}
		if err := e.confirmCreateListRepairParent(ctx, repair.Original, true); err != nil {
			return err
		}
		snapshot, err := e.readSealedCreateListRepair(ctx, *repair)
		if err != nil {
			return err
		}
		return e.confirm(ctx, j, snapshot)
	}
	if e.opt.DocumentMediaWriteEnabled && j.BaseRemote == "" {
		if handled, err := e.confirmCreatedDocMedia(ctx, codec, j, en); handled || err != nil {
			return err
		}
	}
	// A dispatched operation with no readback record is reconciled before planning
	// anything else, including on restart. An absent effect never authorizes replay.
	for i, op := range journal.Operations {
		if recorded, ok := journal.Results[i]; ok {
			if completesDocPlan(op) {
				var result stepResult
				if json.Unmarshal(recorded, &result) != nil || result.AfterSnapshot == "" {
					return model.ErrUnknownResult
				}
				if !result.NotDispatched {
					snapshot, err := e.store.Snapshot(ctx, result.AfterSnapshot)
					if err != nil {
						return err
					}
					return e.confirm(ctx, j, snapshot)
				}
			}
			continue
		}
		var p stepPayload
		if json.Unmarshal(op.Payload, &p) != nil || p.BeforeSnapshot == "" {
			return model.ErrUnknownResult
		}
		prior, before, err := e.loadDoc(ctx, p.BeforeSnapshot)
		if err != nil {
			return err
		}
		var after model.Snapshot
		if p.CompiledStep != 0 {
			after, _, err = e.readCompiledDocStep(ctx, codec, en.Token, prior, before, op, "")
		} else {
			var v model.DocView
			after, v, err = e.fetchDocProjection(ctx, en.Token, before.ProjectionVersion)
			if err == nil {
				err = verifyDocStep(codec, before, v, after, op)
			}
		}
		if err != nil {
			_ = e.store.MarkUnknown(context.WithoutCancel(ctx), j.ID)
			return err
		}
		if err = e.recordReadback(ctx, j.ID, i, after); err != nil {
			return err
		}
		if completesDocPlan(op) {
			return e.confirm(ctx, j, after)
		}
	}
	if handled, err := e.resumeCompiledDocPlan(ctx, codec, j, en.Token, journal); handled || err != nil {
		return err
	}
	drift := 0
	started := time.Now()
	quantum, bounded := ctx.Value(quantumKey{}).(dispatchQuantum)
	for step := 0; step < 10000; step++ {
		if bounded && step > 0 && (step >= quantum.operations || time.Since(started) >= quantum.duration) {
			return errDispatchYield
		}
		journal, err = e.store.Journal(ctx, j.ID)
		if err != nil {
			return err
		}
		base, err := e.read(ctx, j.BaseLocal)
		if err != nil {
			return err
		}
		local, err := e.read(ctx, j.Local)
		if err != nil {
			return err
		}
		var baseRemote model.DocView
		if j.BaseRemote != "" {
			_, baseRemote, err = e.loadDoc(ctx, j.BaseRemote)
			if err != nil {
				return e.pause(ctx, j, err)
			}
		}
		// After a verified partial patch, rebase the remaining desired content on its
		// readback rather than trying to apply the original local edit twice.
		if len(journal.Operations) > 0 {
			var last stepResult
			if json.Unmarshal(journal.Results[len(journal.Operations)-1], &last) != nil || last.AfterSnapshot == "" {
				return model.ErrUnknownResult
			}
			_, prior, err := e.loadDoc(ctx, last.AfterSnapshot)
			if err != nil {
				return err
			}
			base = prior.Markdown
			baseRemote = prior
			local, err = e.read(ctx, journal.Desired)
			if err != nil {
				return err
			}
		}
		sn, current, err := e.fetchDocProjection(ctx, en.Token, baseRemote.ProjectionVersion)
		if err != nil {
			checked := e.deletionAfterReadFailure(ctx, en, err)
			if errors.Is(checked, model.ErrVersionChanged) {
				return checked
			}
			return e.pause(ctx, j, checked)
		}
		var merge model.MergeResult
		mediaUpdate := false
		if !journal.HumanResolution && codec.Matches(local, current) {
			merge = model.MergeResult{Markdown: bytes.Clone(local)}
		} else if journal.HumanResolution {
			merge, err = codec.PlanResolvedStepWithBase(base, local, baseRemote, current)
		} else {
			var desired []byte
			var reason string
			desired, reason, err = e.mergeText(ctx, base, local, current.Markdown)
			if err != nil {
				return e.pause(ctx, j, err)
			}
			if reason != "" {
				return e.conflict(ctx, j, sn, reason)
			}
			if journal.ResolutionOrigin == "" && (len(journal.Operations) == 0 || lastCompiledDocStep(journal).CompiledStep != 0) {
				if handled, err := e.startCompiledDocPlan(ctx, codec, j, en.Token, sn, baseRemote, current, desired, len(journal.Operations)); handled || err != nil {
					return err
				}
			}
			// Git has merged both sides. The captured current snapshot now owns
			// block identity; retain the baseline IDs so invisible cloud moves
			// cannot be mistaken for an unchanged equal-content object.
			merge, err = codec.PlanMerged(desired, baseRemote, current)
			_, rangeCapability := e.bind(model.Operation{Kind: model.OperationBlockReplaceRange})
			if len(journal.Operations) == 0 && journal.ResolutionOrigin == "" && (err != nil || merge.ConflictReason != "") {
				mediaOp, mediaErr := e.planDocMediaStep(ctx, codec, j, desired, baseRemote, current, sn)
				if mediaErr != nil {
					return e.pause(ctx, j, mediaErr)
				}
				if mediaOp.Kind != "" {
					merge, err, mediaUpdate = model.MergeResult{Markdown: desired, Operations: []model.Operation{mediaOp}}, nil, true
				}
			}
			if err == nil && journal.ResolutionOrigin == "" && (merge.ConflictReason == "ambiguous_mapping" || merge.ConflictReason == "unsupported_content") {
				if rangeCapability == nil {
					if fallback, rangeErr := codec.PlanUnchangedRange(desired, baseRemote, current); rangeErr == nil && len(fallback.Operations) != 0 {
						merge = fallback
					}
				}
			}
			if err == nil && merge.ConflictReason == "" && len(merge.Operations) != 0 &&
				!mediaUpdate && len(journal.Operations) == 0 && journal.ResolutionOrigin == "" {
				report, planErr := codec.PreflightMerged(desired, baseRemote, current, rangeCapability == nil)
				if planErr != nil || !report.Converged {
					return e.pause(ctx, j, errors.Join(model.ErrUnsupportedContent, planErr))
				}
				for _, kind := range report.Kinds {
					if _, capErr := e.bind(model.Operation{Kind: kind}); capErr != nil {
						return e.pause(ctx, j, capErr)
					}
				}
			}
		}
		if err != nil {
			return e.pause(ctx, j, err)
		}
		if merge.ConflictReason != "" {
			if journal.HumanResolution && merge.ConflictReason != "unsupported_content" {
				return e.conflict(ctx, j, sn, merge.ConflictReason)
			}
			// A clean text merge that cannot map to safe cloud operations is a
			// conversion problem, never a request to manually merge the text.
			return e.pause(ctx, j, markdown.ExplainPlanFailure(merge.Markdown, current, merge.ConflictReason))
		}
		// A fresh recheck still is not CAS. It narrows the last check/write window.
		check, checked, err := e.fetchDocProjection(ctx, en.Token, current.ProjectionVersion)
		if err != nil {
			return e.pause(ctx, j, err)
		}
		if current.Revision != checked.Revision || !bytes.Equal(current.XML, checked.XML) || !bytes.Equal(current.ReferenceMap, checked.ReferenceMap) {
			drift++
			if drift >= 3 {
				return e.pause(ctx, j, errRemoteDrift)
			}
			continue
		}
		if len(merge.Operations) == 0 {
			return e.confirm(ctx, j, check)
		}
		for _, candidate := range merge.Operations {
			if _, err = e.bind(candidate); err != nil {
				return e.pause(ctx, j, err)
			}
		}
		op, err := e.bind(merge.Operations[0])
		if err != nil {
			return e.pause(ctx, j, err)
		}
		if !mediaUpdate {
			op, err = codec.ProjectHash(op, current)
			if err != nil {
				return e.pause(ctx, j, err)
			}
		}
		var payload model.OperationPayload
		if json.Unmarshal(op.Payload, &payload) != nil {
			return e.pause(ctx, j, model.ErrUnsupportedContent)
		}
		var staged map[string][]byte
		if mediaUpdate {
			staged, err = e.stageDocMedia(ctx, payload.DocMedia)
			if err != nil {
				return e.pause(ctx, j, err)
			}
		}
		op.Payload, err = json.Marshal(stepPayload{OperationPayload: payload, BeforeSnapshot: sn.ID})
		if err != nil {
			return err
		}
		desired, err := e.store.PutBlob(ctx, bytes.NewReader(merge.Markdown))
		if err != nil {
			return e.pause(ctx, j, err)
		}
		if err = e.store.ProtectBackup(ctx, j.ID, sn.ID); err != nil {
			return e.pause(ctx, j, err)
		}
		index := len(journal.Operations)
		if index == 0 {
			err = e.admitAIMutation(ctx, j, func(ctx context.Context) error { return e.store.RecordPlan(ctx, j.ID, []model.Operation{op}, desired) })
		} else {
			err = e.admitAIMutation(ctx, j, func(ctx context.Context) error { return e.store.AppendOperation(ctx, j.ID, op, desired) })
		}
		if err != nil {
			return err
		}
		var applyErr error
		if op.Kind == model.OperationBlockReplaceRange || mediaUpdate {
			if err := e.recheckDocWriteCheckpoint(ctx, en.Token, current); err != nil {
				applyErr = errors.Join(cloud.ErrNotDispatched, err)
			}
		}
		if applyErr == nil {
			if mediaUpdate && op.Kind != model.OperationBlockDelete {
				_, applyErr = (phasedSource{Source: e.source}).ApplyDocWithMedia(ctx, en.Token, current.Revision, []model.Operation{op}, staged)
			} else {
				_, applyErr = e.source.ApplyDoc(ctx, en.Token, current.Revision, []model.Operation{op})
			}
		}
		if errors.Is(applyErr, cloud.ErrNotDispatched) {
			result, _ := json.Marshal(stepResult{AfterSnapshot: sn.ID, NotDispatched: true})
			if err = e.store.RecordOperation(context.WithoutCancel(ctx), j.ID, index, result); err != nil {
				return err
			}
			return e.pause(ctx, j, applyErr)
		}
		if applyErr != nil {
			_ = e.store.MarkUnknown(context.WithoutCancel(ctx), j.ID)
		}
		actual, view, err := e.fetchDocProjection(ctx, en.Token, current.ProjectionVersion)
		if err != nil {
			_ = e.store.MarkUnknown(context.WithoutCancel(ctx), j.ID)
			return errors.Join(applyErr, err)
		}
		if err = verifyDocStep(codec, current, view, actual, op); err != nil {
			_ = e.store.MarkUnknown(context.WithoutCancel(ctx), j.ID)
			return errors.Join(applyErr, err)
		}
		if err = e.recordReadback(ctx, j.ID, index, actual); err != nil {
			return err
		}
		if mediaUpdate {
			return e.confirm(ctx, j, actual)
		}
		drift = 0
	}
	return e.pause(ctx, j, model.ErrUnsupportedContent)
}

// The provider accepts a base revision without locking the document. These
// fallback writes recheck the raw checkpoint after recording the dispatch
// journal so resource caching and backup preparation precede the last fetch.
func (e *Engine) recheckDocWriteCheckpoint(ctx context.Context, token string, expected model.DocView) error {
	fresh, err := e.source.FetchDoc(ctx, token, "")
	if err != nil {
		return err
	}
	if fresh.Token != token || fresh.Revision != expected.Revision ||
		!bytes.Equal(fresh.XML, expected.XML) || !bytes.Equal(fresh.ReferenceMap, expected.ReferenceMap) {
		return model.ErrVersionChanged
	}
	return nil
}

func (e *Engine) recordReadback(ctx context.Context, id model.JobID, index int, sn model.Snapshot) error {
	if err := e.store.ProtectBackup(ctx, id, sn.ID); err != nil {
		return err
	}
	encoded, _ := json.Marshal(stepResult{AfterSnapshot: sn.ID})
	return e.store.RecordOperation(ctx, id, index, encoded)
}
