package syncer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

type mkdirDeadlineCloud struct {
	*namespaceRecoveryCloud
	delayFirstList time.Duration
	renameCalls    int
}

func (c *mkdirDeadlineCloud) List(ctx context.Context, parent string) ([]larkcli.DriveItem, error) {
	if delay := c.delayFirstList; delay != 0 {
		c.delayFirstList = 0
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.namespaceRecoveryCloud.List(ctx, parent)
}

func (c *mkdirDeadlineCloud) Rename(ctx context.Context, token string, kind model.Kind, name string) error {
	c.renameCalls++
	select {
	case <-time.After(2 * time.Second):
		return c.namespaceRecoveryCloud.Rename(ctx, token, kind, name)
	case <-ctx.Done():
		return errors.Join(model.ErrUnknownResult, ctx.Err())
	}
}

func TestMkdirWithLittleTimeLeftResumesBeforeRenameDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, engine, source, _ := setup(t, model.KindFile)
		cloud := &mkdirDeadlineCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: source}, delayFirstList: 8 * time.Second}
		engine.source = cloud
		engine.opt.BackgroundTimeout = 9 * time.Second
		op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "requested-folder"})
		dispatcher := newBackgroundDispatcher(bg, engine)
		defer dispatcher.close()
		dispatcher.metadataWanted = true
		dispatcher.pump()
		first := <-dispatcher.results
		dispatcher.completed(first)

		work, err := s.NamespaceJournal(bg, op.ID)
		if err != nil || !work.ActionPending || !work.Completed["create_folder"] || work.Dispatched || cloud.folders != 1 || cloud.renameCalls != 0 || work.Online != nil {
			t.Fatalf("short metadata pass left a rename in flight: journal=%+v rename calls=%d err=%v pass=%v", work, cloud.renameCalls, err, first.err)
		}
		if !dispatcher.metadataWanted || dispatcher.metadataActive {
			t.Fatal("background dispatcher did not queue a fresh metadata pass")
		}
		destination, err := s.NamespaceDestinationProof(bg, op.ID)
		if err != nil {
			t.Fatal(err)
		}

		dispatcher.pump()
		second := <-dispatcher.results
		dispatcher.completed(second)
		if second.err != nil {
			t.Fatal(second.err)
		}
		work, err = s.NamespaceJournal(bg, op.ID)
		items, listErr := cloud.List(bg, destination.ParentToken)
		if err != nil || listErr != nil || work.ActionPending || !work.Completed["rename"] || cloud.folders != 1 || cloud.renameCalls != 1 {
			t.Fatalf("fresh pass did not finish the original namespace: %v %v %+v", err, listErr, work)
		}
		current, err := s.Entry(bg, folder.ID)
		if err != nil || current.Token == "" {
			t.Fatal("lost original folder identity", err)
		}
		item, found, err := listedNamespaceResource(items, current.Token, model.KindFolder)
		if err != nil || !found || item.Name != "requested-folder" {
			t.Fatal("original remote folder did not have the requested name", found, err)
		}
	})
}

func TestMkdirRenameWaitsForOriginalNameAndUnoccupiedDestination(t *testing.T) {
	for _, scenario := range []string{"occupied_destination", "original_renamed_elsewhere"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, engine, source, _ := setup(t, model.KindFile)
				cloud := &mkdirDeadlineCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: source}}
				engine.source = cloud
				op, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "requested-folder"})
				cloud.listHook = func() {
					cloud.listHook = nil
					if scenario == "occupied_destination" {
						source.items = append(source.items, larkcli.DriveItem{Token: "external", Name: "requested-folder", Type: "folder", ParentToken: "root"})
						return
					}
					source.items[len(source.items)-1].Name = "external-change"
				}
				if err := engine.syncNamespace(bg); !errors.Is(err, model.ErrVersionChanged) {
					t.Fatalf("conflicting cloud name was not detected: %v", err)
				}
				work, err := s.NamespaceJournal(bg, op.ID)
				if err != nil || !work.ActionPending || work.Dispatched || !work.Completed["create_folder"] || cloud.renameCalls != 0 || cloud.folders != 1 {
					t.Fatalf("namespace conflict changed the original action: work=%+v creates=%d renames=%d err=%v", work, cloud.folders, cloud.renameCalls, err)
				}
				if scenario == "occupied_destination" {
					source.items = source.items[:len(source.items)-1]
				} else {
					source.items[len(source.items)-1].Name = work.TemporaryName
				}
				if err := engine.syncNamespace(bg); err != nil {
					t.Fatal(err)
				}
				work, err = s.NamespaceJournal(bg, op.ID)
				if err != nil || work.ActionPending || !work.Completed["rename"] || cloud.renameCalls != 1 || cloud.folders != 1 {
					t.Fatalf("original action failed to resume: work=%+v creates=%d renames=%d err=%v", work, cloud.folders, cloud.renameCalls, err)
				}
			})
		})
	}
}

func TestMkdirTemporaryNameIsRecordedWithoutReplayingUnknownRename(t *testing.T) {
	for _, wrongName := range []bool{false, true} {
		t.Run(map[bool]string{false: "recorded_temporary_name", true: "different_name"}[wrongName], func(t *testing.T) {
			s, engine, source, _ := setup(t, model.KindFile)
			cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: source}}
			engine.source = cloud
			op, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "requested-folder"})
			require.ErrorIs(t, engine.syncNamespace(bg), model.ErrUnknownResult)
			id := op.ID
			before, err := s.NamespaceJournal(bg, id)
			if err != nil || before.TemporaryName == "" || before.Online == nil || before.Online.First == nil {
				t.Fatal("missing original dispatch evidence", err)
			}
			future := time.Now().Add(time.Hour)
			engine.opt.Now = func() time.Time { return future }
			cloud.listErr = nil
			name := before.TemporaryName
			if wrongName {
				name = "changed-separately"
			}
			for i := range cloud.items {
				if cloud.items[i].Token == "created-folder" {
					cloud.items[i].Name = name
				}
			}
			if err := engine.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal("still awaiting the original outcome", err)
			}
			after, err := s.NamespaceJournal(bg, id)
			if err != nil || after.Online == nil || after.Online.First == nil || after.Online.Last == nil {
				t.Fatal("expected durable latest observation", err)
			}
			last := after.Online.Last
			want := "mkdir_still_temporary"
			if wrongName {
				want = "unclassified_error"
			}
			if last.Cause != want || last.Outcome != "dispatched_unconfirmed" || before.Online.First.ID != after.Online.First.ID {
				t.Fatal("incorrect observed diagnosis or lost original failure", last.Cause, last.Outcome)
			}
			if !wrongName && (last.Phase != "namespace_verify" || last.Action != "observe_only") {
				t.Fatal("verified temporary name should remain readback-only", last.Phase, last.Action)
			}
			if !after.ActionPending || !after.Dispatched || !after.Completed["create_folder"] || after.Completed["rename"] || cloud.folders != 1 || cloud.renames != 1 {
				t.Fatal("diagnostic altered original operation or replayed a cloud mutation")
			}
		})
	}
}

type mkdirLostRenameCloud struct {
	*namespaceRecoveryCloud
	calls         int
	applyOnSecond bool
}

func (c *mkdirLostRenameCloud) Rename(ctx context.Context, token string, kind model.Kind, name string) error {
	c.calls++
	if c.calls == 1 || !c.applyOnSecond {
		return model.ErrUnknownResult
	}
	return c.namespaceRecoveryCloud.Rename(ctx, token, kind, name)
}

func TestMkdirAutomaticallyConvergesAfterUnconfirmedRenameWithoutEffect(t *testing.T) {
	for _, change := range []string{"none", "legacy_unknown", "already_applied", "occupied_name", "renamed_elsewhere", "moved", "canceled", "late_cancel", "repeat_unknown"} {
		t.Run(change, func(t *testing.T) {
			s, engine, source, _ := setup(t, model.KindFile)
			cloud := &mkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: source}, applyOnSecond: change != "repeat_unknown"}
			engine.source = cloud
			op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "requested-folder"})
			require.ErrorIs(t, engine.syncNamespace(bg), model.ErrUnknownResult)
			require.Equal(t, 1, cloud.calls)
			now := time.Now().Add(time.Minute)
			engine.opt.Now = func() time.Time { return now }
			first, err := s.NamespaceJournal(bg, op.ID)
			require.NoError(t, err)
			require.True(t, first.Dispatched)
			require.NotNil(t, first.Online)
			require.NotNil(t, first.Online.First)
			reopen := func() {
				scope, err := s.Scope(bg)
				require.NoError(t, err)
				require.NoError(t, s.Close())
				s, err = store.Open(source.directory)
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				require.NoError(t, s.BindScope(bg, scope))
				engine.store = s
			}
			switch change {
			case "legacy_unknown":
				require.NoError(t, s.RecordNamespaceOnlineFailure(bg, op.ID, model.OnlineFailure{
					ID: "legacy-unclassified-readback", Cause: "unclassified_error", Outcome: "dispatched_unconfirmed", At: now,
				}))
				reopen()
				require.ErrorIs(t, engine.syncNamespace(bg), model.ErrUnknownResult)
				require.Equal(t, 1, cloud.calls, "a legacy uncertain journal needs a positive temporary-name observation before retry")
				now = now.Add(3 * time.Second)
			case "already_applied":
				require.NoError(t, source.Rename(bg, "created-folder", model.KindFolder, "requested-folder"))
			case "occupied_name":
				cloud.items = append(cloud.items, larkcli.DriveItem{Token: "other-folder", Name: "requested-folder", Type: "folder", ParentToken: "root"})
			case "renamed_elsewhere":
				cloud.items[len(cloud.items)-1].Name = "collaborator-changed"
			case "moved":
				cloud.items[len(cloud.items)-1].ParentToken = "different-parent"
			case "canceled", "late_cancel":
				cancel := func() {
					cloud.listHook = nil
					require.NoError(t, s.RecordNamespaceOnlineFailure(bg, op.ID, model.OnlineFailure{
						Cause: "canceled", Outcome: "dispatched_unconfirmed", CancelOrigin: "user_stop", At: now,
					}))
				}
				if change == "late_cancel" {
					cloud.listHook = cancel
				} else {
					cancel()
				}
			}
			if change == "none" {
				reopen()
			}
			err = engine.syncNamespace(bg)
			after, readErr := s.NamespaceJournal(bg, op.ID)
			require.NoError(t, readErr)
			require.Equal(t, 1, cloud.folders)
			require.Equal(t, first.Online.First.ID, after.Online.First.ID)
			if change == "none" || change == "legacy_unknown" || change == "already_applied" {
				require.NoError(t, err)
				require.False(t, after.ActionPending)
				require.True(t, after.Completed["rename"])
				wantCalls := 2
				if change == "already_applied" {
					wantCalls = 1
				}
				require.Equal(t, wantCalls, cloud.calls)
				current, err := s.Entry(bg, folder.ID)
				require.NoError(t, err)
				require.Equal(t, "created-folder", current.Token)
				require.Equal(t, "requested-folder", current.CloudName)
				return
			}
			require.True(t, after.ActionPending)
			require.True(t, after.Dispatched)
			if change == "repeat_unknown" {
				require.ErrorIs(t, err, model.ErrUnknownResult)
				require.Equal(t, 2, cloud.calls)
				reopen()
				now = now.Add(30 * time.Second)
				require.NoError(t, engine.syncNamespace(bg))
				require.Equal(t, 2, cloud.calls, "a restarted pass must respect the persisted minute of backoff")
				now = now.Add(31 * time.Second)
				cloud.applyOnSecond = true
				require.NoError(t, engine.syncNamespace(bg))
				require.Equal(t, 3, cloud.calls)
				require.Equal(t, 1, cloud.folders)
				finished, err := s.NamespaceJournal(bg, op.ID)
				require.NoError(t, err)
				require.False(t, finished.ActionPending)
				return
			}
			require.Equal(t, 1, cloud.calls)
		})
	}
}

type mkdirLateReplyCloud struct {
	*namespaceRecoveryCloud
	calls int
}

func (c *mkdirLateReplyCloud) Rename(ctx context.Context, token string, kind model.Kind, name string) error {
	c.calls++
	if err := c.namespaceRecoveryCloud.Rename(ctx, token, kind, name); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestMkdirRetainsReadbackTimeAfterRenameResponseTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, engine, source, _ := setup(t, model.KindFile)
		cloud := &mkdirLateReplyCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: source}}
		engine.source = cloud
		op, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "requested-folder"})
		ctx, cancel := context.WithTimeout(bg, 9*time.Second)
		defer cancel()
		require.NoError(t, engine.syncNamespace(ctx))
		require.NoError(t, ctx.Err(), "readback retains a separate part of the metadata pass")
		work, err := s.NamespaceJournal(bg, op.ID)
		require.NoError(t, err)
		require.False(t, work.ActionPending)
		require.True(t, work.Completed["rename"])
		require.Equal(t, 1, cloud.folders)
		require.Equal(t, 1, cloud.calls, "a late response with verified effect does not resend")
	})
}
