package integration

import (
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestDocWriteContinuationOnCRLFDrafts(t *testing.T) {
	h := newHarness(t)
	checkDocWriteContinuationOnCRLFDrafts(t, h,
		func(body string) model.Entry { return h.save("document.md", body) },
		func() string { return h.read("document.md") },
	)
}

func checkDocWriteContinuationOnCRLFDrafts(t *testing.T, h *harness, save func(string) model.Entry, read func() string) {
	t.Helper()
	const original = "alpha beta gamma\n\nstable anchor 中文😀\n\ntail\n"
	const first = "alpha beta gamma\n\n```text\necho example\n  \n```\n\nstable anchor 中文😀\n\ntail\n"
	require.Equal(t, original, read())
	h.cloud.mu.Lock()
	h.cloud.loseApplyResponse = true
	h.cloud.normalizeInsertedCode = true
	h.cloud.mu.Unlock()
	entry := save(strings.ReplaceAll(first, "\n", "\r\n"))
	require.ErrorIs(t, h.engine.SyncEntry(h.ctx, entry.ID), model.ErrUnknownResult)
	jobs, err := h.store.Pending(h.ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	oldJob := jobs[0]

	newest := strings.ReplaceAll(strings.Replace(first, "alpha beta gamma", "alpha updated", 1), "\n", "\r\n")
	entry = save(newest)
	require.Equal(t, newest, read())
	draftBlob := entry.Local
	journal, err := h.store.Journal(h.ctx, oldJob.ID)
	require.NoError(t, err)
	target, ok := journal.PendingDocWrite(entry)
	require.True(t, ok)
	observed := journal.DocWriteObservation(target, entry)
	require.True(t, observed.CanContinue)
	require.Equal(t, "code_blank_spaces", observed.Reason)
	require.Equal(t, 2, observed.Difference.RemovedSpaces)
	req := model.DocWriteReviewRequest{
		JobID: oldJob.ID, Action: "continue_latest", ExpectedOperation: observed.OperationID,
		ExpectedVersion: observed.Version, ExpectedGeneration: entry.Generation, ExpectedRevision: observed.Revision,
		ConfirmContinue: true,
	}
	applied, err := h.engine.ReviewDocWrite(h.ctx, req)
	require.NoError(t, err)
	require.Equal(t, "continuation_verified", applied.Reason)
	_, err = h.engine.ReviewDocWrite(h.ctx, req)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Equal(t, model.StatusSynced, h.entry("document.md").Status)
	require.Equal(t, newest, h.blob(draftBlob))
	want := strings.Replace(strings.Replace(first, "alpha beta gamma", "alpha updated", 1), "\n  \n", "\n\n", 1)
	require.Equal(t, want, h.cloud.doc(t, h.docToken))
	require.Equal(t, want, read())
	h.cloud.mu.Lock()
	defer h.cloud.mu.Unlock()
	require.Equal(t, 2, h.cloud.applies)
	require.Equal(t, model.OperationBlockInsertAfter, h.cloud.applied[0].Kind)
	require.Equal(t, model.OperationBlockReplace, h.cloud.applied[1].Kind)
}
