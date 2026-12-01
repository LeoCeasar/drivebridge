package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func TestDirectoryRetirementBindsCorroborationToCurrentAccountAndParentGeneration(t *testing.T) {
	s, _, scope := openTest(t)
	root, err := s.ObserveEntry(ctx, Observation{Kind: model.KindFolder, Token: scope.FolderToken})
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.ObserveEntry(ctx, Observation{Remote: "Old", Kind: model.KindFolder, Token: "old"})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	failure := directoryFailure("1061007")
	if err := s.RecordDirectoryAvailability(ctx, old, &failure, at); err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Minute)
	if retired, due, err := s.ObserveDirectoryAbsence(ctx, scope, root, old, false, at, time.Minute); retired || due.IsZero() || err != nil {
		t.Fatal("could not record first observation", retired, due, err)
	}
	other := scope
	other.IdentityHash = "another-account"
	at = at.Add(time.Minute)
	if retired, _, err := s.ObserveDirectoryAbsence(ctx, other, root, old, false, at, time.Minute); retired || !errors.Is(err, model.ErrIdentityChanged) {
		t.Fatal("combined distinct accounts", retired, err)
	}
	changedParent := root
	changedParent.Generation++
	if err := s.update(ctx, func(tx *bolt.Tx) error { return saveEntry(tx, changedParent) }); err != nil {
		t.Fatal(err)
	}
	if retired, _, err := s.ObserveDirectoryAbsence(ctx, scope, root, old, false, at, time.Minute); retired || !errors.Is(err, model.ErrIdentityChanged) {
		t.Fatal("accepted stale parent generation", retired, err)
	}
	if retired, due, err := s.ObserveDirectoryAbsence(ctx, scope, changedParent, old, false, at, time.Minute); retired || due.IsZero() || err != nil {
		t.Fatal("combined distinct parent generations", retired, due, err)
	}
	if retired, _, err := s.ObserveDirectoryAbsence(ctx, scope, changedParent, old, false, at.Add(time.Minute), time.Minute); !retired || err != nil {
		t.Fatal("two current observations did not settle retirement", retired, err)
	}
}

func TestDirectoryRetirementPreservesIndependentNestedRetirement(t *testing.T) {
	s, _, scope := openTest(t)
	root := retirementFolder(t, s, "", scope.FolderToken)
	outer := retirementFolder(t, s, "Outer", "outer")
	inner := retirementFolder(t, s, "Outer/Inner", "inner")
	f, err := s.ObserveEntry(ctx, Observation{Remote: "Outer/Inner/Note", Kind: model.KindFile, Token: "note"})
	if err != nil {
		t.Fatal(err)
	}
	clean, err := s.ObserveEntry(ctx, Observation{Remote: "Outer/Inner/Clean", Kind: model.KindFile, Token: "clean"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = stage(t, s, f, "pending")
	at := time.Now().UTC()
	confirmForRetirement(t, s, scope, outer, inner, at)
	if _, err := s.ArchiveRetiredDirectory(ctx, inner); !errors.Is(err, ErrBusy) {
		t.Fatal("cached child pending work should retain inner route", err)
	}
	if _, removed, err := s.ObserveRemoteDeletion(ctx, clean); removed || !errors.Is(err, ErrFrozen) {
		t.Fatal("stale child listing released the retired original token", removed, err)
	}
	confirmForRetirement(t, s, scope, root, outer, at.Add(3*time.Minute))
	if _, err := s.ArchiveRetiredDirectory(ctx, outer); !errors.Is(err, ErrBusy) {
		t.Fatal("outer archive ignored nested pending work", err)
	}
	if _, _, err := s.ObserveDirectoryAbsence(ctx, scope, root, outer, true, at.Add(9*time.Minute), time.Minute); err != nil {
		t.Fatal(err)
	}
	innerMeta, err := s.Metadata(ctx, inner.ID)
	if err != nil || innerMeta.DirectoryRetiredBy != inner.ID || innerMeta.DirectoryAbsence == nil {
		t.Fatal("outer reappearance cleared independent inner retirement", innerMeta, err)
	}
	fileMeta, err := s.Metadata(ctx, f.ID)
	if err != nil || fileMeta.DirectoryRetiredBy != inner.ID {
		t.Fatal("outer reappearance readmitted inner pending descendants", fileMeta, err)
	}
}

func TestHistoricalRestoreCannotRebindRetiredChildToSameNameReplacement(t *testing.T) {
	s, _, scope := openTest(t)
	root := retirementFolder(t, s, "", scope.FolderToken)
	old := retirementFolder(t, s, "Folder", "old")
	original, err := s.ObserveEntry(ctx, Observation{Remote: "Folder/Note", Kind: model.KindFile, Token: "note"})
	if err != nil {
		t.Fatal(err)
	}
	confirmForRetirement(t, s, scope, root, old, time.Now().UTC())
	if archived, err := s.ArchiveRetiredDirectory(ctx, old); err != nil || !archived {
		t.Fatal(archived, err)
	}
	replacement := retirementFolder(t, s, "Folder", "replacement")
	req := model.HistoryRestoreRequest{RequestID: uuid.NewString(), VersionID: "version", ProfileID: scope.ProfileID, MountID: scope.MountID,
		EntryID: original.ID, ExpectedPath: original.Remote, ExpectedGeneration: original.Generation, ParentID: replacement.ID,
		ParentGeneration: replacement.Generation, ExpectedDeleted: true}
	if _, err := s.RestoreHistory(ctx, req, strings.NewReader("old history"), nil); !errors.Is(err, ErrDestinationChanged) {
		t.Fatal("archived child could be restored under unrelated identity", err)
	}
	binding, err := s.EntryByToken(ctx, original.Token)
	if err != nil || binding.ID != original.ID {
		t.Fatal("original token binding was lost", binding, err)
	}
	if _, err := s.EntryByRemote(ctx, original.Remote); !errors.Is(err, ErrNotFound) {
		t.Fatal("history unexpectedly populated unrelated branch", err)
	}
}

func retirementFolder(t *testing.T, s *Store, remote, token string) model.Entry {
	t.Helper()
	e, err := s.ObserveEntry(ctx, Observation{Remote: remote, Kind: model.KindFolder, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func confirmForRetirement(t *testing.T, s *Store, scope Scope, parent, child model.Entry, from time.Time) {
	t.Helper()
	failure := directoryFailure("1061007")
	if err := s.RecordDirectoryAvailability(ctx, child, &failure, from); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		retired, _, err := s.ObserveDirectoryAbsence(ctx, scope, parent, child, false, from.Add(time.Duration(i)*time.Minute), time.Minute)
		if retired != (i == 2) || err != nil {
			t.Fatal("bad retirement fixture", i, retired, err)
		}
	}
}

func TestDirectoryReadmissionRejectsRetiredDestinationParent(t *testing.T) {
	s, _, scope := openTest(t)
	root := retirementFolder(t, s, "", scope.FolderToken)
	parent := retirementFolder(t, s, "Parent", "parent")
	child := retirementFolder(t, s, "Parent/Child", "child")
	start := time.Now().UTC()
	confirmForRetirement(t, s, scope, parent, child, start)
	if moved, err := s.ArchiveRetiredDirectory(ctx, child); err != nil || !moved {
		t.Fatal(moved, err)
	}
	confirmForRetirement(t, s, scope, root, parent, start.Add(3*time.Minute))
	if restored, err := s.RestoreRetiredDirectory(ctx, scope, parent, child, child.Remote, start.Add(8*time.Minute)); restored || !errors.Is(err, ErrFrozen) {
		t.Fatal("stale lower observation restored into retired parent", restored, err)
	}
}

func TestDirectoryPromotionRejectsRetiredReplacement(t *testing.T) {
	s, _, scope := openTest(t)
	root := retirementFolder(t, s, "", scope.FolderToken)
	old := retirementFolder(t, s, "Folder", "old")
	start := time.Now().UTC()
	confirmForRetirement(t, s, scope, root, old, start)
	if moved, err := s.ArchiveRetiredDirectory(ctx, old); err != nil || !moved {
		t.Fatal(moved, err)
	}
	replacement, err := s.ObserveEntry(ctx, Observation{Remote: "Folder~new", Kind: model.KindFolder, CloudName: "Folder", Token: "new"})
	if err != nil {
		t.Fatal(err)
	}
	confirmForRetirement(t, s, scope, root, replacement, start.Add(3*time.Minute))
	if promoted, err := s.PromoteDirectoryReplacement(ctx, old, replacement); promoted || !errors.Is(err, ErrFrozen) {
		t.Fatal("independently retired identity promoted into freed route", promoted, err)
	}
}
