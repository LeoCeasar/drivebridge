package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestWorkerDoesNotWaitForHistoryPackingLock(t *testing.T) {
	m, id, _, cancel := fixture(t, nil)
	defer cancel()
	ctx := context.Background()
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.historyRepository(ctx, spec.Profile.ID); err != nil {
		t.Fatal(err)
	}
	w := &worker{manager: m, spec: spec}
	lock := flock.New(filepath.Join(w.historyOptions().Dir, "compact.lock"))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	bound, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if code := w.maintainHistory(bound); code != "" || bound.Err() != nil {
		t.Fatalf("ingestion worker waited for independent history maintenance: %q, %v", code, bound.Err())
	}
}

func TestDesktopHistoryMaintenancePacksAccountArchive(t *testing.T) {
	m, id, _, closeFixture := fixture(t, nil)
	defer closeFixture()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.historyRepository(ctx, spec.Profile.ID); err != nil {
		t.Fatal(err)
	}
	root := (&worker{manager: m, spec: spec}).historyOptions().Dir
	gitDir := filepath.Join(root, "history.git")
	var inputs strings.Builder
	files := t.TempDir()
	for i := range 1024 {
		name := filepath.Join(files, fmt.Sprintf("object-%d", i))
		if err := os.WriteFile(name, []byte(fmt.Sprintf("fixture body %d", i)), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&inputs, filepath.ToSlash(name))
	}
	git := exec.Command("git", "--git-dir="+gitDir, "hash-object", "-w", "--stdin-paths")
	git.Stdin = strings.NewReader(inputs.String())
	out, err := git.Output()
	if err != nil {
		t.Fatal(err)
	}
	oid := strings.Fields(string(out))[0]
	if out, err := exec.Command("git", "--git-dir="+gitDir, "update-ref", "refs/tags/pack-test", oid).CombinedOutput(); err != nil {
		t.Fatalf("update-ref: %v %s", err, out)
	}
	loose := filepath.Join(gitDir, "objects", oid[:2], oid[2:])
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.RunHistoryMaintenance(ctx)
	}()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(12 * time.Second)
	for {
		_, err := os.Stat(loose)
		if os.IsNotExist(err) {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("automatic history maintenance did not pack an eligible object: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if out, err := exec.Command("git", "--git-dir="+gitDir, "cat-file", "blob", oid).CombinedOutput(); err != nil || string(out) != "fixture body 0" {
		t.Fatalf("packed object is not readable: %v %q", err, out)
	}
}

func TestWorkerRechecksMaintenanceFailureFromEarlierVersion(t *testing.T) {
	m, id, _, cancel := fixture(t, nil)
	defer cancel()
	ctx := context.Background()
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.historyRepository(ctx, spec.Profile.ID); err != nil {
		t.Fatal(err)
	}
	policy, err := m.HistoryPolicy(ctx, spec.Profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	w := &worker{manager: m, spec: spec}
	name := filepath.Join(w.historyOptions().Dir, "maintenance.json")
	old, err := json.Marshal(map[string]any{"at": time.Now().UTC(), "policy": policy, "error": "history_timeout"})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, old, 0600); err != nil {
		t.Fatal(err)
	}
	if code := w.maintainHistory(ctx); code != "" {
		t.Fatalf("previous maintenance error blocked a fresh attempt: %s", code)
	}
}

func TestWorkerAutomaticallyArchivesLocalHistory(t *testing.T) {
	m, id, _, cancel := fixture(t, nil)
	defer cancel()
	ctx := context.Background()
	if _, err := m.Start(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	s := m.localWorker(id).services.store
	e, err := s.EnsureEntry(ctx, "notes.md", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("saved without network"))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		_, ack, err := s.HistoryCursor(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ack >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background history never archived")
		}
		time.Sleep(20 * time.Millisecond)
	}
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	page, err := m.HistoryList(ctx, HistoryQuery{ProfileID: spec.Profile.ID, Query: history.Query{EntryID: e.ID, Kind: "local_saved"}})
	if err != nil || len(page.Versions) != 1 {
		t.Fatalf("history list %+v %v", page, err)
	}
	content, err := m.HistoryBody(ctx, spec.Profile.ID, page.Versions[0].ID, "local")
	if err != nil || string(content) != "saved without network" {
		t.Fatalf("body %q %v", content, err)
	}
}

func TestHistoryCursorRejectsChangedFilters(t *testing.T) {
	m, id, _, cancel := fixture(t, nil)
	defer cancel()
	ctx := context.Background()
	if _, err := m.Start(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	s := m.localWorker(id).services.store
	e, err := s.EnsureEntry(ctx, "notes.md", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"one", "two"} {
		if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = m.HistorySync(ctx, id); err != nil {
		t.Fatal(err)
	}
	page, err := m.HistoryList(ctx, HistoryQuery{Query: history.Query{Limit: 1}})
	if err != nil || page.Cursor == "" {
		t.Fatal(page, err)
	}
	if _, err = m.HistoryList(ctx, HistoryQuery{Cursor: page.Cursor, Query: history.Query{Limit: 1, Search: "changed"}}); !errors.Is(err, ErrConfig) {
		t.Fatalf("cursor reused across filters: %v", err)
	}
}

func TestPendingHistoryReadableWhenGitUnavailable(t *testing.T) {
	m, id, _, cancel := fixture(t, nil)
	defer cancel()
	m.options.GitExecutable = "/missing/drivebridge-git"
	ctx := context.Background()
	if _, err := m.Start(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	s := m.localWorker(id).services.store
	e, err := s.EnsureEntry(ctx, "pending.md", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("saved before Git recovers"))
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := m.spec(ctx, id)
	page, err := m.HistoryPending(ctx, HistoryQuery{ProfileID: spec.Profile.ID, Query: history.Query{EntryID: e.ID}})
	if err != nil || len(page.Versions) != 1 {
		t.Fatalf("pending history %+v %v", page, err)
	}
	v := page.Versions[0]
	if !v.Pending {
		t.Fatal("pending version claimed archived")
	}
	body, err := m.HistoryBody(ctx, spec.Profile.ID, v.ID, "local")
	if err != nil || string(body) != "saved before Git recovers" {
		t.Fatalf("pending body %q %v", body, err)
	}
}

func TestWorkerVerifiesLegacyArchiveAndReportsItSeparately(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture controls Git with a POSIX shell")
	}
	m, id, _, cancel := fixture(t, nil)
	defer cancel()
	ctx := context.Background()
	spec, err := m.spec(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := m.paths(spec.Config)
	if err != nil {
		t.Fatal(err)
	}
	opt := history.Options{Dir: filepath.Join(paths.StateDir, "history", string(spec.Profile.ID)), ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash, ProtectionDomain: m.domain}
	repo, err := history.Open(ctx, opt)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.OpenProtected(ctx, filepath.Join(paths.StateDir, "fixture-source"), ownershipFor(m.options.ConfigFile, spec).Scope, m.domain, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.EnsureEntry(ctx, "original.txt", model.KindFile); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Ingest(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(opt.Dir, "active.json"), []byte(`{"schema":1,"active":"history.git"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(opt.Dir, "catalogue-v1-backup.json")); err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	t.Setenv("DRIVEBRIDGE_TEST_GIT", git)
	t.Setenv("DRIVEBRIDGE_TEST_GIT_STARTED", started)
	t.Setenv("DRIVEBRIDGE_TEST_GIT_RELEASE", release)
	m.options.GitExecutable = filepath.Join(dir, "git")
	wrapper := `#!/bin/sh
for arg do
	if [ "$arg" = fsck ]; then
		touch "$DRIVEBRIDGE_TEST_GIT_STARTED"
		while ! test -f "$DRIVEBRIDGE_TEST_GIT_RELEASE"; do sleep 0.02; done
	fi
done
exec "$DRIVEBRIDGE_TEST_GIT" "$@"
`
	if err = os.WriteFile(m.options.GitExecutable, []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Start(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		if _, err = os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not autonomously start legacy Git verification")
		}
		time.Sleep(20 * time.Millisecond)
	}
	w := m.localWorker(id)
	if _, err = w.services.store.EnsureEntry(ctx, "waiting.txt", model.KindFile); err != nil {
		t.Fatal(err)
	}
	state, err := m.Status(ctx, id)
	if err != nil || !state.Running || state.History == nil || state.History.Pending != 1 || state.History.LastError != "" || state.History.CatalogueVerification.State != "checking" || state.History.CatalogueVerification.Total != 1 {
		t.Fatalf("maintenance obscured the running sync or outbox state: %+v %+v %v", state, state.History, err)
	}
	if err = os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(8 * time.Second)
	for {
		state, err = m.Status(ctx, id)
		if err == nil && state.History != nil && state.History.Pending == 0 && state.History.Archived == 1 && state.History.CatalogueVerification.State == "complete" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not resume ingest: %+v %v", state.History, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	page, err := m.HistoryList(ctx, HistoryQuery{ProfileID: spec.Profile.ID})
	if err != nil || len(page.Versions) != 2 || len(page.Warnings) != 0 {
		t.Fatalf("recovered archive and new version missing: %+v %v", page, err)
	}
}
