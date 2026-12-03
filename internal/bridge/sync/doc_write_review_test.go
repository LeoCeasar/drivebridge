package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestDocWriteReviewAcceptsReadbackWithoutReleasingUnknownRequest(t *testing.T) {
	testDocWriteReview(t, false)
}

func TestDocWriteReviewResumesNewestDraftAfterTrustedReceipt(t *testing.T) {
	testDocWriteReview(t, true)
}

func TestDocWriteReviewContinuesOnceWithExplicitAuthorization(t *testing.T) {
	testDocWriteReview(t, false, "continue")
}

func TestDocWriteReviewContinuesOnceWithWindowsCRLFDrafts(t *testing.T) {
	testDocWriteReview(t, false, "windows_crlf")
}

func TestDocWriteReviewNeverReplaysAuthorizedWriteWithLostReceipt(t *testing.T) {
	testDocWriteReview(t, false, "lost_continuation_receipt")
}

func TestDocWriteReviewStopsIfOldInsertAppearsAgain(t *testing.T) {
	testDocWriteReview(t, false, "late_duplicate")
}

func TestDocWriteReviewRecoversContinuationThroughReadbackAlone(t *testing.T) {
	testDocWriteReview(t, false, "readback_interrupted")
}

func testDocWriteReview(t *testing.T, withReceipt bool, continuation ...string) {
	s, engine, source, entry := setup(t, model.KindDocx)
	source.revision = 22
	code := "alpha one\n\n" + "```\necho hello\n  \n```\n\nbeta two\n"
	if len(continuation) != 0 && continuation[0] == "windows_crlf" {
		code = strings.ReplaceAll(code, "\n", "\r\n")
	}
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(code))
	require.NoError(t, err)
	job, entry, err = s.Prepare(bg, job.ID)
	require.NoError(t, err)
	before, prior, err := engine.fetchDoc(bg, entry.Token)
	require.NoError(t, err)
	codec, err := engine.codecForBundle(bg, job.Bundle)
	require.NoError(t, err)
	plan, err := codec.PlanMerged([]byte(code), prior, prior)
	require.NoError(t, err)
	require.Len(t, plan.Operations, 1)
	op, err := engine.bind(plan.Operations[0])
	require.NoError(t, err)
	require.Equal(t, model.OperationBlockInsertAfter, op.Kind)
	var body model.OperationPayload
	require.NoError(t, json.Unmarshal(op.Payload, &body))
	op.Payload, err = json.Marshal(stepPayload{BeforeSnapshot: before.ID, OperationPayload: body})
	require.NoError(t, err)
	require.NoError(t, s.RecordPlan(bg, job.ID, []model.Operation{op}, job.Local))
	require.NoError(t, s.ProtectBackup(bg, job.ID, before.ID))
	if withReceipt {
		require.NoError(t, s.RecordDocWriteReceipt(bg, job.ID, store.DocWriteTarget{Index: 0, Operation: op}, entry.Token, before.ID, "23"))
	}
	require.NoError(t, s.MarkUnknown(bg, job.ID))
	source.revision++
	source.xml = strings.Replace(source.xml, "</p>", `</p><pre id="newCode" caption="&#xA;" wrap="false"><code>echo hello<br/><br/></code></pre>`, 1)
	latestDraft := strings.Replace(code, "beta two", "beta newer", 1)
	if len(continuation) != 0 {
		latestDraft = strings.Replace(code, "alpha one", "alpha newer", 1)
	}
	staged, newer, err := s.Stage(bg, entry.ID, nil, strings.NewReader(latestDraft))
	require.NoError(t, err)
	require.ErrorIs(t, engine.SyncEntry(bg, entry.ID), model.ErrUnknownResult)
	journal, err := s.Journal(bg, job.ID)
	require.NoError(t, err)
	target, ok := journal.PendingDocWrite(staged)
	require.True(t, ok)
	state := journal.DocWriteObservation(target, staged)
	require.Equal(t, "code_blank_spaces", state.Reason)
	require.Equal(t, "22", state.BaseRevision)
	require.Equal(t, "23", state.Revision)
	require.Equal(t, 2, state.Difference.RemovedSpaces)
	if len(continuation) != 0 {
		req := model.DocWriteReviewRequest{JobID: job.ID, Action: "continue_latest", ExpectedOperation: state.OperationID, ExpectedVersion: state.Version, ExpectedGeneration: staged.Generation}
		_, err = engine.ReviewDocWrite(bg, req)
		require.Error(t, err)
		require.Zero(t, source.writes)
		req.ConfirmContinue, req.ExpectedRevision = true, "wrong-revision"
		_, err = engine.ReviewDocWrite(bg, req)
		require.ErrorIs(t, err, model.ErrVersionChanged)
		require.Zero(t, source.writes)
		req.ExpectedRevision = state.Revision
		engine.deps.ShouldSync = func(context.Context, model.EntryID) (bool, error) { return false, nil }
		_, err = engine.ReviewDocWrite(bg, req)
		require.ErrorIs(t, err, store.ErrFrozen)
		require.Zero(t, source.writes)
		engine.deps.ShouldSync = nil
		lostReceipt := continuation[0] == "lost_continuation_receipt"
		lateDuplicate := continuation[0] == "late_duplicate"
		readInterrupted := continuation[0] == "readback_interrupted"
		source.loseResponse = lostReceipt
		if lateDuplicate {
			source.applyHook = func() { source.xml += `<pre id="late"><code>echo hello<br/><br/></code></pre>` }
		}
		if readInterrupted {
			source.applyHook = func() { source.readErr = errors.New("interrupted reading the single replacement") }
		}
		result, err := engine.ReviewDocWrite(bg, req)
		if readInterrupted {
			require.ErrorIs(t, err, model.ErrUnknownResult)
			source.readErr = nil
			pending, err := s.Journal(bg, job.ID)
			require.NoError(t, err)
			req.ExpectedVersion = pending.DocWriteObservation(target, staged).Version
			req.Action = "observe"
			result, err = engine.ReviewDocWrite(bg, req)
			require.NoError(t, err)
			require.Equal(t, "continuation_verified", result.Reason)
		} else if lostReceipt || lateDuplicate {
			require.ErrorIs(t, err, model.ErrUnknownResult)
		} else {
			require.NoError(t, err)
			require.Equal(t, "continuation_verified", result.Reason)
		}
		require.Equal(t, 1, source.writes)
		if lateDuplicate {
			require.Equal(t, 2, strings.Count(source.xml, "<pre "))
		} else {
			require.Equal(t, 1, strings.Count(source.xml, "<pre "))
		}
		require.Contains(t, source.xml, "alpha newer")
		_, err = engine.ReviewDocWrite(bg, req)
		require.Error(t, err)
		require.Equal(t, 1, source.writes)
		old, err := s.Journal(bg, job.ID)
		require.NoError(t, err)
		require.Equal(t, !lostReceipt && !lateDuplicate, old.Superseded)
		require.Empty(t, old.Results)
		latest, err := s.Entry(bg, entry.ID)
		require.NoError(t, err)
		if lostReceipt || lateDuplicate {
			require.Equal(t, newer.Local, latest.Local)
		} else {
			require.Equal(t, model.StatusSynced, latest.Status)
			later := strings.Replace(blobText(t, s, latest.Visible), "beta two", "beta newest", 1)
			stageContent(t, s, latest, later)
			ctx, cancel := context.WithTimeout(bg, 5*time.Second)
			defer cancel()
			require.NoError(t, engine.SyncEntry(ctx, latest.ID))
			require.Equal(t, 2, source.writes)
		}
		require.Equal(t, latestDraft, blobText(t, s, newer.Local))
		require.NoError(t, s.Validate(bg))
		return
	}
	request := model.DocWriteReviewRequest{JobID: job.ID, Action: "accept", ExpectedOperation: state.OperationID, ExpectedVersion: state.Version, ExpectedGeneration: entry.Generation}
	_, err = engine.ReviewDocWrite(bg, request)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	request.ExpectedGeneration = staged.Generation
	request.ExpectedOperation = "stale-operation"
	_, err = engine.ReviewDocWrite(bg, request)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	request.ExpectedOperation = state.OperationID
	stateAfter, err := engine.ReviewDocWrite(bg, request)
	require.NoError(t, err)
	require.True(t, stateAfter.Accepted)
	require.Zero(t, source.writes)
	err = engine.SyncEntry(bg, entry.ID)
	if !withReceipt || !errors.Is(err, model.ErrGenerationChanged) {
		require.NoError(t, err)
	}
	latest, err := s.Entry(bg, entry.ID)
	require.NoError(t, err)
	if !withReceipt {
		old, err := s.Job(bg, job.ID)
		require.NoError(t, err)
		require.Equal(t, model.StatusAwaitingVerification, old.State)
		require.Equal(t, newer.Local, latest.Local)
		require.Zero(t, source.writes)
		require.NoError(t, s.Validate(bg))
		return
	}
	require.NoError(t, engine.SyncEntry(bg, entry.ID))
	latest, err = s.Entry(bg, entry.ID)
	require.NoError(t, err)
	require.Equal(t, model.StatusSynced, latest.Status)
	require.Equal(t, 1, source.writes)
	require.Contains(t, source.xml, "<code>echo hello<br/><br/></code>")
	require.Contains(t, source.xml, "beta newer")
	require.Equal(t, strings.Replace(code, "beta two", "beta newer", 1), blobText(t, s, newer.Local))
}

func TestDocWriteOldRevisionBudgetAndPausePersist(t *testing.T) {
	s, engine, source, entry := setup(t, model.KindDocx)
	entry = stageContent(t, s, entry, "alpha changed\n\nbeta two\n")
	source.applyHook = func() {
		source.xml = `<title id="doc">Title</title><p id="a">alpha one</p><p id="b">beta two</p>`
		source.revision--
	}
	source.loseResponse = true
	now := time.Now().UTC()
	engine.opt.Now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		require.ErrorIs(t, engine.SyncEntry(bg, entry.ID), model.ErrUnknownResult)
		now = now.Add(docObservationInterval)
	}
	require.NoError(t, engine.SyncEntry(bg, entry.ID))
	jobs, err := s.Pending(bg)
	require.NoError(t, err)
	journal, err := s.Journal(bg, jobs[0].ID)
	require.NoError(t, err)
	target, ok := journal.PendingDocWrite(entry)
	require.True(t, ok)
	state := journal.DocWriteObservation(target, entry)
	require.Equal(t, 3, state.Effective)
	require.Equal(t, "old_revision", state.Reason)
	req := model.DocWriteReviewRequest{JobID: jobs[0].ID, Action: "pause", ExpectedOperation: state.OperationID, ExpectedVersion: state.Version, ExpectedGeneration: entry.Generation}
	paused, err := engine.ReviewDocWrite(bg, req)
	require.NoError(t, err)
	require.True(t, paused.Paused)
	req.ExpectedVersion, req.Action = paused.Version, "observe"
	_, err = engine.ReviewDocWrite(bg, req)
	require.True(t, errors.Is(err, store.ErrInvalidState))
	require.NoError(t, engine.SyncEntry(bg, entry.ID))
	require.Equal(t, 1, source.writes)
}
