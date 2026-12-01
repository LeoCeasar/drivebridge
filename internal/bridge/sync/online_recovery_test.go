package syncer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

type recordedCreationRenames struct {
	*fixtureCloud
	renames int
}

func (c *recordedCreationRenames) Rename(ctx context.Context, token string, kind model.Kind, name string) error {
	c.renames++
	return c.fixtureCloud.Rename(ctx, token, kind, name)
}

func TestCreationDispatchedRenameCanBeReadBackAfterPauseAndRestart(t *testing.T) {
	s, e, base, en, job, op := unknownCreateFixture(t)
	source := &recordedCreationRenames{fixtureCloud: base}
	e.source = source
	const token = "created-file"
	if _, err := s.BindCreated(bg, op.ID, token, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkCreateRenaming(bg, op.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	e.opt.Now = func() time.Time { return now }
	for range 3 {
		// Old journals counted an observed temporary name as an unknown protocol response.
		f := createObservationFailure(bg, model.ErrUnknownResult, "rename_unconfirmed", now)
		if _, err := s.RecordCreateObservation(bg, op.ID, "rename_unconfirmed", f, false); err != nil {
			t.Fatal(err)
		}
	}
	paused, err := s.CreateForJob(bg, job.ID)
	if err != nil || !paused.NeedsAttention || paused.PausedReason != "rename_unconfirmed" {
		t.Fatal("missing paused legacy rename journal", paused.State, err)
	}
	read := func() error {
		t.Helper()
		d := newBackgroundDispatcher(bg, e)
		defer d.close()
		d.admitDueObservations(now)
		w := d.entries[en.ID]
		if w == nil || !w.observeOnly {
			t.Fatal("original paused rename never admitted to the readback queue")
		}
		return d.observePass(en.ID)
	}
	now = paused.NextCheckAt.Add(time.Second)
	if err = read(); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal("temporary name did not remain unconfirmed", err)
	}
	afterTemporary, err := s.CreateForJob(bg, job.ID)
	if err != nil || !afterTemporary.NeedsAttention || afterTemporary.ObservationReady || afterTemporary.State != "renaming" ||
		!afterTemporary.NextCheckAt.After(now) || afterTemporary.UnclassifiedProbes != paused.UnclassifiedProbes || source.renames != 0 || source.writes != 1 {
		t.Fatal("temporary observation changed dispatch state", afterTemporary.State, afterTemporary.NextCheckAt, err)
	}
	diagnostic, err := s.Journal(bg, job.ID)
	if err != nil || diagnostic.Online == nil || diagnostic.Online.Last == nil || diagnostic.Online.Last.Cause != "rename_unconfirmed" ||
		diagnostic.Online.Last.Phase != "verified_temporary_file" || diagnostic.Online.Last.Action != "observe_only" {
		t.Fatal("temporary observation was not classified as verified pending readback", err)
	}
	// The original remote rename is now visible after the response was lost.
	for i, item := range source.items {
		if item.Token == token {
			source.items[i].Name = op.FinalName
		}
	}
	now = afterTemporary.NextCheckAt.Add(time.Second)
	if err = read(); err != nil {
		t.Fatal(err)
	}
	afterName, err := s.CreateForJob(bg, job.ID)
	if err != nil || afterName.NeedsAttention || !afterName.ObservationReady || afterName.State != "renaming" ||
		afterName.Token != token || afterName.DiagnosticCycle != paused.DiagnosticCycle || afterName.CheckAttempts != afterTemporary.CheckAttempts {
		t.Fatal("did not retain the original rename's verified result", afterName.State, err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	finished, err := s.CreateForJob(bg, job.ID)
	current, entryErr := s.Entry(bg, en.ID)
	if err != nil || entryErr != nil || finished.State != "finished" || current.Token != token || current.Status != model.StatusSynced ||
		source.renames != 0 || source.writes != 1 {
		t.Fatal("normal reconciliation repeated the remote operation or lost its identity", finished.State, current.Status, err, entryErr)
	}
}

func TestCreationRecoversTheOriginalFileWhenRenameHadNoEffect(t *testing.T) {
	for _, occupied := range []bool{false, true} {
		t.Run(map[bool]string{false: "verified_original", true: "new_name_occupied_after_observation"}[occupied], func(t *testing.T) {
			s, e, base, en, job, op := unknownCreateFixture(t)
			provider := &recordedCreationRenames{fixtureCloud: base}
			e.source = provider
			_, err := s.BindCreated(bg, op.ID, "created-file", "")
			require.NoError(t, err)
			require.NoError(t, s.MarkCreateRenaming(bg, op.ID))
			now := time.Now().UTC()
			e.opt.Now = func() time.Time { return now }
			for range 3 {
				_, err := s.RecordCreateObservation(bg, op.ID, "rename_unconfirmed", createObservationFailure(bg, model.ErrUnknownResult, "rename_unconfirmed", now), false)
				require.NoError(t, err)
			}
			read := func() error {
				current, err := s.CreateForJob(bg, job.ID)
				require.NoError(t, err)
				now = current.NextCheckAt.Add(time.Second)
				d := newBackgroundDispatcher(bg, e)
				defer d.close()
				d.admitDueObservations(now)
				require.NotNil(t, d.entries[en.ID])
				return d.observePass(en.ID)
			}
			require.ErrorIs(t, read(), model.ErrUnknownResult)
			require.NoError(t, read())
			require.Zero(t, provider.renames, "observation never causes a write")
			require.Equal(t, 1, provider.writes)
			if occupied {
				provider.items = append(provider.items, larkcli.DriveItem{Token: "other-resource", Name: op.FinalName, Type: "file", ParentToken: op.ParentToken})
			}
			d := newBackgroundDispatcher(bg, e)
			defer d.close()
			require.True(t, now.Before(d.next))
			require.NoError(t, d.tick())
			select {
			case completed := <-d.results:
				require.Equal(t, en.ID, completed.id)
				require.False(t, completed.observeOnly)
				err = completed.err
			case <-time.After(5 * time.Second):
				t.Fatal("verified original was not scheduled before the full sync interval")
			}
			current, readErr := s.CreateForJob(bg, job.ID)
			require.NoError(t, readErr)
			require.Equal(t, 1, provider.writes, "the original file must not be uploaded again")
			if occupied {
				require.Error(t, err)
				require.Zero(t, provider.renames)
				require.Equal(t, "renaming", current.State)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, provider.renames)
			require.Equal(t, "finished", current.State)
			require.Equal(t, "created-file", current.Token)
			original, err := s.Entry(bg, en.ID)
			require.NoError(t, err)
			require.Equal(t, model.StatusSynced, original.Status)
		})
	}
}

type failingCreationList struct {
	Source
	err error
}

func (s failingCreationList) List(context.Context, string) ([]larkcli.DriveItem, error) {
	return nil, s.err
}

func TestCreationManualRecheckDoesNotDispatchRename(t *testing.T) {
	s, e, source, en, job, op := unknownCreateFixture(t)
	if _, err := e.RecoverCreation(bg, recoveryRequest(en, job, "recheck")); err != nil {
		t.Fatal(err)
	}
	if err := e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	found := ""
	for _, item := range source.items {
		if item.Token == "created-file" {
			found = item.Name
		}
	}
	if found != op.TemporaryName {
		t.Fatalf("read-only recheck dispatched rename: got %q want %q", found, op.TemporaryName)
	}
	current, _ := s.Entry(bg, en.ID)
	if current.Token != "" || source.writes != 1 {
		t.Fatal("observer bound or rewrote resource", current.Token, source.writes)
	}
	observed, _ := s.CreateForJob(bg, job.ID)
	if !observed.ObservationReady {
		t.Fatal("verified observation not retained")
	}
	// Only a later normal business pass can continue the original rename.
	if err := e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	current, _ = s.Entry(bg, en.ID)
	if current.Status != model.StatusSynced || source.writes != 1 {
		t.Fatal(current.Status, source.writes)
	}
}

func TestCreationAuthChecksDoNotExhaustValidBudget(t *testing.T) {
	s, e, source, en, job, _ := unknownCreateFixture(t)
	e.source = failingCreationList{Source: source, err: larkcli.ErrAuthRequired}
	now := time.Now()
	e.opt.Now = func() time.Time { return now }
	for range 5 {
		_ = e.SyncEntry(bg, en.ID)
		now = now.Add(5 * time.Minute)
	}
	op, _ := s.CreateForJob(bg, job.ID)
	if op.NeedsAttention || op.EffectiveChecks != 0 || op.RequestFailures != 5 {
		t.Fatalf("auth consumed valid checks: %+v", op)
	}
	j, _ := s.Journal(bg, job.ID)
	if j.Online == nil || j.Online.Last.Cause != "auth_required" || j.Online.Last.Phase != "list_parent" || j.Online.Last.Outcome != "dispatched_unconfirmed" {
		t.Fatalf("lost precise diagnostic: %+v", j.Online)
	}
}

func TestDueCreationObservationDoesNotAdmitCloudWrites(t *testing.T) {
	t.Run("auth_required", func(t *testing.T) {
		testDueCreationObservation(t, larkcli.ErrAuthRequired, "auth_required")
	})
	t.Run("verification_unavailable", func(t *testing.T) {
		testDueCreationObservation(t, larkcli.ErrVerification, "verification_unavailable")
	})
}

func testDueCreationObservation(t *testing.T, failure error, cause string) {
	t.Helper()
	s, e, source, en, job, op := unknownCreateFixture(t)
	now := time.Now()
	e.opt.Now = func() time.Time { return now }
	for range 3 {
		f := createObservationFailure(bg, failure, cause, now)
		if _, err := s.RecordCreateObservation(bg, op.ID, cause, f, false); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	d := newBackgroundDispatcher(ctx, e)
	defer d.close()
	now = now.Add(30 * time.Second)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if err := d.tick(); err != nil {
			t.Fatal(err)
		}
		current, _ := s.CreateForJob(bg, job.ID)
		if current.ObservationReady {
			for _, item := range source.items {
				if item.Token == "created-file" && item.Name != op.TemporaryName {
					t.Fatal("due observation renamed cloud file")
				}
			}
			entry, _ := s.Entry(bg, en.ID)
			if entry.Token != "" {
				t.Fatal("due observation bound resource")
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("due observer waited for five-minute write admission")
}

func TestRecheckAdmissionRemainsReadOnlyAfterConcurrentObservation(t *testing.T) {
	s, e, source, en, job, op := unknownCreateFixture(t)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	d := newBackgroundDispatcher(ctx, e)
	defer d.close()
	e.dispatchMu.Lock()
	e.dispatcher = d
	e.dispatchMu.Unlock()
	done := make(chan error, 1)
	go func() { _, err := e.RecoverCreation(ctx, recoveryRequest(en, job, "recheck")); done <- err }()
	var request dispatchRequest
	select {
	case request = <-d.requests:
	case <-time.After(time.Second):
		t.Fatal("no recheck admission")
	}
	// A due observer finishes between committing recheck and accepting its request.
	if err := s.RecordCreationObserved(bg, op.ID, "created-file", "r1"); err != nil {
		t.Fatal(err)
	}
	d.accept(request)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	e.opt.ForegroundGrace = -1
	d.pump()
	select {
	case result := <-d.results:
		d.completed(result)
	case <-time.After(time.Second):
		t.Fatal("no observation completion")
	}
	for _, item := range source.items {
		if item.Token == "created-file" && item.Name != op.TemporaryName {
			t.Fatal("recheck raced into rename")
		}
	}
	if len(d.entries) != 0 {
		t.Fatal("observation retained writable admission")
	}
}

func TestLocalObservationReadFailurePersistsRepairAndDue(t *testing.T) {
	s, e, _, _, job, op := unknownCreateFixture(t)
	op.Kind = model.KindDocx
	op.Input = model.BlobID("0000000000000000000000000000000000000000000000000000000000000000")
	if err := e.observePendingCreation(bg, job, op); err == nil {
		t.Fatal("missing local read failure")
	}
	current, err := s.CreateForJob(bg, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Journal(bg, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !current.NextCheckAt.After(e.now()) || j.Online == nil || j.Online.Last.Phase != "local_commit" || j.Online.Last.Action != "repair_local" {
		t.Fatalf("read failure can spin without repair diagnostic: op=%+v online=%+v", current, j.Online)
	}
}
