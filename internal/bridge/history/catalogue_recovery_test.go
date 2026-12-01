package history_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

func legacyArchive(t *testing.T, retired bool) (*store.Store, history.Options, history.Version) {
	t.Helper()
	s, options, entry := fixture(t)
	ctx := context.Background()
	repo, err := history.Open(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("existing history body")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Ingest(ctx, s); err != nil {
		t.Fatal(err)
	}
	page, err := repo.List(ctx, history.Query{Limit: 2})
	if err != nil || len(page.Versions) != 2 {
		t.Fatalf("legacy seed: %+v %v", page, err)
	}
	before := `{"schema":1,"active":"history.git"}`
	if retired {
		epoch := "epochs/039f7e24-07b4-4c90-9261-19a9988d098d/history.git"
		git := exec.Command("git", "clone", "--bare", "--no-hardlinks", filepath.Join(options.Dir, "history.git"), filepath.Join(options.Dir, epoch))
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("legacy retired epoch: %s %v", out, err)
		}
		before = `{"schema":1,"active":"history.git","previous":[{"git":"` + epoch + `","after":"2028-01-01T00:00:00Z"}]}`
	}
	if err = os.WriteFile(filepath.Join(options.Dir, "active.json"), []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(options.Dir, "catalogue-v1-backup.json")); err != nil {
		t.Fatal(err)
	}
	return s, options, page.Versions[0]
}

func TestCleanPreservesProtectedUpgradeBackupObjects(t *testing.T) {
	ctx := context.Background()
	_, options, _ := legacyArchive(t, false)
	if err := history.VerifyCatalogue(ctx, options); err != nil {
		t.Fatal(err)
	}
	repo, err := history.Open(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(options.Dir, "history.git")
	cmd := exec.Command("git", "--git-dir="+gitDir, "hash-object", "-w", "--stdin")
	cmd.Stdin = strings.NewReader("Unreferenced object in the protected rollback repository.\n")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	oid := strings.TrimSpace(string(output))
	oldObject := filepath.Join(gitDir, "objects", oid[:2], oid[2:])
	old := time.Now().Add(-48 * time.Hour)
	if err = os.Chtimes(oldObject, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Clean(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(oldObject); err != nil {
		t.Fatal("cleanup pruned the archive reserved for rollback", err)
	}
}

func TestForegroundOpenDefersNonemptyCatalogueVerification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture controls Git with a POSIX shell")
	}
	_, options, _ := legacyArchive(t, false)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DRIVEBRIDGE_REAL_TEST_GIT", git)
	marker := filepath.Join(t.TempDir(), "full-check-started")
	t.Setenv("DRIVEBRIDGE_TEST_FSCK_MARKER", marker)
	options.GitExecutable = filepath.Join(t.TempDir(), "git")
	wrapper := `#!/bin/sh
for arg do
	if [ "$arg" = fsck ]; then
		touch "$DRIVEBRIDGE_TEST_FSCK_MARKER"
	fi
done
exec "$DRIVEBRIDGE_REAL_TEST_GIT" "$@"
`
	if err = os.WriteFile(options.GitExecutable, []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	repo, err := history.Open(context.Background(), options)
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("foreground Open started a full Git check: %v", statErr)
	}
	if repo != nil || err == nil || readCatalogueSchema(t, options.Dir) != 1 {
		t.Fatalf("foreground Open exposed a repository before verification: %v %v", repo, err)
	}
}

func interruptCatalogueVerification(t *testing.T, options *history.Options) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DRIVEBRIDGE_REAL_TEST_GIT", git)
	dir := t.TempDir()
	started := filepath.Join(dir, "retired-started")
	t.Setenv("DRIVEBRIDGE_TEST_FSCK_MARKER", started)
	t.Setenv("DRIVEBRIDGE_TEST_FSCK_MODE", "interrupt")
	options.GitExecutable = filepath.Join(dir, "git")
	wrapper := `#!/bin/sh
case "$*" in
	*fsck*)
		case "$*" in
			*"/epochs/"*)
				if [ "$DRIVEBRIDGE_TEST_FSCK_MODE" = interrupt ]; then
					touch "$DRIVEBRIDGE_TEST_FSCK_MARKER"
					while :; do sleep 0.05; done
				fi
				;;
			*)
				if [ "$DRIVEBRIDGE_TEST_FSCK_MODE" = verified ]; then
					exit 99
				fi
				;;
		esac
		;;
esac
exec "$DRIVEBRIDGE_REAL_TEST_GIT" "$@"
`
	if err = os.WriteFile(options.GitExecutable, []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- history.VerifyCatalogue(ctx, *options) }()
	wait, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err = os.Stat(started); err == nil {
			break
		}
		select {
		case err = <-done:
			t.Fatalf("verification stopped before reaching second epoch: %v", err)
		case <-wait.Done():
			t.Fatal("verification did not reach second epoch")
		case <-tick.C:
		}
	}
	progress, err := history.CatalogueVerification(*options)
	if err != nil || progress.State != "checking" || progress.Checked != 1 || progress.Total != 2 {
		t.Fatalf("durable progress while Git was blocked: %+v %v", progress, err)
	}
	bounded, release := context.WithTimeout(context.Background(), time.Second)
	defer release()
	account, err := platform.AcquireHistoryProtectionAt(bounded, options.ProtectionDomain, options.IdentityHash, false)
	if err != nil {
		t.Fatalf("full Git check blocked unrelated account publication: %v", err)
	}
	account()
	if r, err := history.Open(bounded, *options); r != nil || !errors.Is(err, history.ErrCatalogueVerificationPending) {
		t.Fatalf("foreground open waited on or bypassed the active verifier: %v %v", r, err)
	}
	cancel()
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted verification unexpectedly finished: %v", err)
	}
	if progress, err = history.CatalogueVerification(*options); err != nil || progress.State != "waiting" || progress.Checked != 1 || progress.Total != 2 {
		t.Fatalf("durable progress after cancel: %+v %v", progress, err)
	}
	if readCatalogueSchema(t, options.Dir) != 1 {
		t.Fatal("verification published an unverified catalogue")
	}
}

func TestBackgroundCatalogueVerificationResumesOnlyUnfinishedEpoch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture controls Git with a POSIX shell")
	}
	s, options, original := legacyArchive(t, true)
	interruptCatalogueVerification(t, &options)
	t.Setenv("DRIVEBRIDGE_TEST_FSCK_MODE", "verified")
	ctx := context.Background()
	if _, _, err := s.Stage(ctx, original.Event.Entry.ID, nil, strings.NewReader("waiting in existing outbox")); err != nil {
		t.Fatal(err)
	}
	if err := history.VerifyCatalogue(ctx, options); err != nil {
		t.Fatalf("resume repeated a previously verified epoch or failed: %v", err)
	}
	if progress, err := history.CatalogueVerification(options); err != nil || progress.State != "complete" || progress.Checked != 2 || progress.Total != 2 {
		t.Fatalf("durable progress after publication: %+v %v", progress, err)
	}
	r, err := history.Open(ctx, options)
	if err != nil || readCatalogueSchema(t, options.Dir) != 2 {
		t.Fatal("verified catalogue did not reopen", err)
	}
	if body, err := r.Read(ctx, original.ID, "local"); err != nil || string(body) != "existing history body" {
		t.Fatalf("original version changed during migration: %q %v", body, err)
	}
	if ingested, err := r.Ingest(ctx, s); err != nil || ingested.Archived != 1 || ingested.Acknowledged != 1 {
		t.Fatalf("existing outbox did not resume after migration: %+v %v", ingested, err)
	}
	if state, err := s.HistoryStatus(ctx); err != nil || state.Pending != 0 || state.Archived != 3 {
		t.Fatalf("archive counts changed during recovery: %+v %v", state, err)
	}
}

func TestCatalogueVerificationRejectsCorruptionAfterCheckpointWithSameHead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture controls Git with a POSIX shell")
	}
	_, options, original := legacyArchive(t, true)
	interruptCatalogueVerification(t, &options)
	t.Setenv("DRIVEBRIDGE_TEST_FSCK_MODE", "resume")
	oid := original.Bodies["local"].OID
	path := filepath.Join(options.Dir, "history.git", "objects", oid[:2], oid[2:])
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, make([]byte, info.Size()), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, info.Mode()); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err = history.VerifyCatalogue(context.Background(), options); !errors.Is(err, history.ErrIntegrity) {
		t.Fatalf("corrupted Git contents bypassed fresh verification: %v", err)
	}
	if progress, err := history.CatalogueVerification(options); err != nil || progress.State != "error" || progress.LastError != "history_integrity" || progress.Checked != 1 || progress.Total != 2 {
		t.Fatalf("corruption progress: %+v %v", progress, err)
	}
	if r, openErr := history.Open(context.Background(), options); r != nil || !errors.Is(openErr, history.ErrIntegrity) || errors.Is(openErr, history.ErrCatalogueVerificationPending) {
		t.Fatalf("foreground concealed recorded integrity failure: %v %v", r, openErr)
	}
	if readCatalogueSchema(t, options.Dir) != 1 {
		t.Fatal("corruption published an unverified catalogue")
	}
}

func TestCatalogueVerificationRechecksFilesUnderPublicationLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture controls Git with a POSIX shell")
	}
	for _, packed := range []bool{false, true} {
		name := "loose"
		if packed {
			name = "pack"
		}
		t.Run(name, func(t *testing.T) {
			_, options, original := legacyArchive(t, false)
			git, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			gitDir := filepath.Join(options.Dir, "history.git")
			oid := original.Bodies["local"].OID
			object := filepath.Join(gitDir, "objects", oid[:2], oid[2:])
			if packed {
				cmd := exec.Command(git, "--git-dir="+gitDir, "gc", "--prune=now")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("packing legacy archive: %s %v", out, err)
				}
				packs, err := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "*.pack"))
				if err != nil || len(packs) != 1 {
					t.Fatalf("pack fixture: %v %v", packs, err)
				}
				object = packs[0]
			}
			dir := t.TempDir()
			started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			t.Setenv("DRIVEBRIDGE_REAL_TEST_GIT", git)
			t.Setenv("DRIVEBRIDGE_TEST_FSCK_MARKER", started)
			t.Setenv("DRIVEBRIDGE_TEST_FSCK_RELEASE", release)
			options.GitExecutable = filepath.Join(dir, "git")
			wrapper := `#!/bin/sh
for arg do
	if [ "$arg" = fsck ]; then
		touch "$DRIVEBRIDGE_TEST_FSCK_MARKER"
		while ! test -f "$DRIVEBRIDGE_TEST_FSCK_RELEASE"; do sleep 0.02; done
	fi
done
exec "$DRIVEBRIDGE_REAL_TEST_GIT" "$@"
`
			if err = os.WriteFile(options.GitExecutable, []byte(wrapper), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- history.VerifyCatalogue(ctx, options) }()
			for {
				if _, err = os.Stat(started); err == nil {
					break
				}
				if ctx.Err() != nil {
					t.Fatal("verification did not reach the fsck barrier")
				}
				time.Sleep(10 * time.Millisecond)
			}
			lock := flock.New(filepath.Join(options.Dir, "history.lock"))
			if err = lock.Lock(); err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err = os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			for {
				progress, err := history.CatalogueVerification(options)
				if err != nil {
					t.Fatal(err)
				}
				if progress.Checked == 1 {
					probe, stop := context.WithTimeout(ctx, 50*time.Millisecond)
					releaseAccount, err := platform.AcquireHistoryProtectionAt(probe, options.ProtectionDomain, options.IdentityHash, false)
					stop()
					if err == nil {
						releaseAccount()
					} else if errors.Is(err, context.DeadlineExceeded) {
						break
					} else {
						t.Fatal(err)
					}
				}
				if ctx.Err() != nil {
					t.Fatal("verification did not reach the publication lock")
				}
				time.Sleep(10 * time.Millisecond)
			}
			info, err := os.Stat(object)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Chmod(object, 0600); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(object, make([]byte, info.Size()), 0600); err != nil {
				t.Fatal(err)
			}
			if err = os.Chmod(object, info.Mode()); err != nil {
				t.Fatal(err)
			}
			if err = os.Chtimes(object, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err = lock.Unlock(); err != nil {
				t.Fatal(err)
			}
			if err = <-done; !errors.Is(err, history.ErrCatalogueVerificationPending) {
				t.Fatalf("verified receipt survived an in-place object change at publication: %v", err)
			}
			if readCatalogueSchema(t, options.Dir) != 1 {
				t.Fatal("published corrupt original Git objects")
			}
		})
	}
}
