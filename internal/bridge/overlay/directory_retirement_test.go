package overlay

import (
	"context"
	"errors"

	"path"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/discovery"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

func TestDirectoryRetirementKeepsStableSubtreeAndSameNameReplacement(t *testing.T) {
	source := &availabilityTestSource{
		metadataTreeSource: metadataTreeSource{tree: map[string][]larkcli.DriveItem{
			"root":  {{Token: "old", Name: "Folder", Type: "folder"}},
			"old":   {{Token: "child", Name: "Child", Type: "folder"}},
			"child": {{Token: "file", Name: "Note", Type: "file"}},
		}},
		at: time.Now().UTC().Add(-time.Hour),
	}
	f, st, dir, scope := cacheFixture(t, source)
	for _, remote := range []string{"", "Folder", "Folder/Child"} {
		source.at = source.at.Add(time.Minute)
		if err := f.RefreshDirectory(ctx, remote); err != nil {
			t.Fatal(err)
		}
	}
	old, err := st.EntryByRemote(ctx, "Folder")
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.EntryByRemote(ctx, "Folder/Child")
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.EntryByRemote(ctx, "Folder/Child/Note")
	if err != nil {
		t.Fatal(err)
	}
	source.bodies = map[string]string{"file": "preserve these bytes"}
	object, err := f.NewObject(ctx, file.Remote)
	if err != nil || body(t, object) != "preserve these bytes" {
		t.Fatal(err)
	}
	source.unavailable = map[string]bool{"old": true, "child": true}
	for _, remote := range []string{"Folder", "Folder/Child"} {
		source.at = source.at.Add(time.Minute)
		if err := f.RefreshDirectory(ctx, remote); err == nil {
			t.Fatal("missing token refresh succeeded", remote)
		}
	}
	source.tree["root"] = []larkcli.DriveItem{{Token: "new", Name: "Folder", Type: "folder"}}
	source.at = source.at.Add(time.Minute)
	if err := f.RefreshDirectory(ctx, ""); err != nil {
		t.Fatal(err)
	}
	initialReplacement, err := st.EntryByToken(ctx, "new")
	if err != nil || initialReplacement.Remote == "Folder" {
		t.Fatal("first observation displaced original", initialReplacement, err)
	}
	if err := f.RefreshDirectory(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if live, err := st.EntryByRemote(ctx, "Folder"); err != nil || live.ID != old.ID {
		t.Fatal("duplicate observation retired original", live, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.BindScope(ctx, scope); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(Dependencies{Store: st, Source: source, MountID: scope.MountID, ProfileID: scope.ProfileID})
	if err != nil {
		t.Fatal(err)
	}
	f = reopened.(*Fs)
	if delay, ok := f.DirectoryRefreshDelay(); !ok || delay != 0 {
		t.Fatal("restart had no next ancestor check", delay, ok)
	}
	source.at = source.at.Add(time.Minute)
	if err := f.RefreshDirectory(ctx, ""); err != nil {
		t.Fatal(err)
	}
	replacement, err := st.EntryByRemote(ctx, "Folder")
	if err != nil || replacement.Token != "new" || replacement.ID == old.ID || replacement.ID != initialReplacement.ID {
		t.Fatal("replacement identity or route differs", replacement, err)
	}
	if _, err := st.EntryByRemote(ctx, "Folder/Child"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("old descendants leaked into replacement", err)
	}
	binding, err := st.EntryByToken(ctx, "old")
	if err != nil || binding.ID != old.ID {
		t.Fatal("retirement lost old identity", binding, err)
	}
	kept, err := st.Entry(ctx, file.ID)
	if err != nil || kept.Token != file.Token || kept.Local == "" {
		t.Fatal("retirement lost cached file", kept, err)
	}
	status, err := f.DirectoryStatus(ctx)
	if err != nil || status.Failed != 0 || status.Retired != 2 {
		t.Fatal("retired directories were still active", status, err)
	}
	oldReads, childReads := source.count("old"), source.count("child")
	_ = f.WarmDirectories(ctx)
	if source.count("old") != oldReads || source.count("child") != childReads {
		t.Fatal("retired folders still being read")
	}
	source.unavailable = nil
	source.tree["root"] = append(source.tree["root"], larkcli.DriveItem{Token: "old", Name: "Folder", Type: "folder"})
	source.at = source.at.Add(time.Minute)
	if err := f.RefreshDirectory(ctx, ""); err != nil {
		t.Fatal(err)
	}
	restored, err := st.EntryByToken(ctx, "old")
	if err != nil || restored.ID != old.ID || restored.Remote == "Folder" {
		t.Fatal("same old token was not restored independently", restored, err)
	}
	restoredChild, err := st.EntryByRemote(ctx, path.Join(restored.Remote, "Child"))
	if err != nil || restoredChild.ID != child.ID {
		t.Fatal("old descendants did not return as a group", restoredChild, err)
	}
	restoredObject, err := f.NewObject(ctx, path.Join(restoredChild.Remote, "Note"))
	if err != nil || body(t, restoredObject) != "preserve these bytes" {
		t.Fatal("restored original body unavailable", err)
	}
	if err := st.Validate(ctx); err != nil {
		t.Fatal("store integrity", err)
	}
}

func TestDirectoryRetirementIgnoresUnqualifiedOrIncompleteEvidence(t *testing.T) {
	for _, mode := range []string{"permission", "transient", "untyped_1061007", "synthetic", "partial", "mismatched_parent"} {
		t.Run(mode, func(t *testing.T) {
			source := &availabilityTestSource{metadataTreeSource: metadataTreeSource{tree: map[string][]larkcli.DriveItem{
				"root": {{Token: "old", Name: "Folder", Type: "folder"}},
			}}, at: time.Now().UTC().Add(-time.Hour)}
			f, st, _, _ := cacheFixture(t, source)
			if err := f.RefreshDirectory(ctx, ""); err != nil {
				t.Fatal(err)
			}
			source.at = source.at.Add(time.Minute)
			switch mode {
			case "permission":
				source.fail = map[string]error{"old": &larkcli.Error{Type: "permission", Code: "1061007"}}
			case "transient":
				source.fail = map[string]error{"old": errors.New("transport temporarily offline")}
			case "untyped_1061007":
				source.fail = map[string]error{"old": &larkcli.Error{Type: "api", Code: "1061007"}}
			default:
				source.unavailable = map[string]bool{"old": true}
			}
			if err := f.RefreshDirectory(ctx, "Folder"); err == nil {
				t.Fatal("wanted first folder lookup failure")
			}
			delete(source.tree, "root")
			switch mode {
			case "synthetic":
				source.syntheticRoot = true
			case "partial":
				source.fail = map[string]error{"root": larkcli.ErrProtocol}
			case "mismatched_parent":
				source.tree["root"] = []larkcli.DriveItem{{Token: "other", Name: "Other", Type: "folder", ParentToken: "different"}}
			}
			for range 3 {
				source.at = source.at.Add(time.Minute)
				_ = f.RefreshDirectory(ctx, "")
			}
			if en, err := st.EntryByRemote(ctx, "Folder"); err != nil || en.Token != "old" {
				t.Fatal("unqualified evidence displaced original", en, err)
			}
			status, err := f.DirectoryStatus(ctx)
			if err != nil || status.Retired != 0 {
				t.Fatal(status, err)
			}
		})
	}
}

func TestDirectoryRetirementKeepsPendingLocalWorkAtItsRoute(t *testing.T) {
	source := &availabilityTestSource{metadataTreeSource: metadataTreeSource{tree: map[string][]larkcli.DriveItem{
		"root": {{Token: "old", Name: "Folder", Type: "folder"}},
		"old":  {{Token: "file", Name: "Note", Type: "file"}},
	}}, at: time.Now().UTC().Add(-time.Hour)}
	f, st, _, _ := cacheFixture(t, source)
	for _, remote := range []string{"", "Folder"} {
		source.at = source.at.Add(time.Minute)
		if err := f.RefreshDirectory(ctx, remote); err != nil {
			t.Fatal(err)
		}
	}
	file := requireDirectoryRetirementFile(t, st)
	local, job, err := st.Stage(ctx, file.ID, &file.Generation, strings.NewReader("pending local bytes"))
	if err != nil || job.ID == "" {
		t.Fatal(local, job, err)
	}
	source.unavailable = map[string]bool{"old": true}
	source.at = source.at.Add(time.Minute)
	if err := f.RefreshDirectory(ctx, "Folder"); err == nil {
		t.Fatal("wanted first folder lookup failure")
	}
	source.tree["root"] = []larkcli.DriveItem{{Token: "new", Name: "Folder", Type: "folder"}}
	for range 2 {
		source.at = source.at.Add(time.Minute)
		if err := f.RefreshDirectory(ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	retained := requireDirectoryRetirementFile(t, st)
	if retained.ID != file.ID || retained.Local != local.Local || retained.Generation != local.Generation {
		t.Fatal("pending edit changed", retained, local)
	}
	allowed, err := f.ShouldSync(ctx, file.ID)
	if err != nil || allowed {
		t.Fatal("pending edit to retired branch was dispatched", allowed, err)
	}
	status, err := f.DirectoryStatus(ctx)
	if err != nil || status.Retired != 1 || status.Failed != 0 {
		t.Fatal("protected branch stayed in active retries", status, err)
	}
	reader, err := f.NewObject(ctx, file.Remote)
	if err != nil || body(t, reader) != "pending local bytes" {
		t.Fatal("protected local bytes unavailable", err)
	}
}

func requireDirectoryRetirementFile(t *testing.T, st *store.Store) model.Entry {
	t.Helper()
	file, err := st.EntryByRemote(ctx, "Folder/Note")
	if err != nil {
		t.Fatal(err)
	}
	return file
}

type availabilityTestSource struct {
	metadataTreeSource
	at            time.Time
	unavailable   map[string]bool
	syntheticRoot bool
}

func (s *availabilityTestSource) listDirectory(ctx context.Context, token string) (directoryListing, error) {
	rows, err := s.List(ctx, token)
	return directoryListing{items: rows, startedAt: s.at, complete: err == nil && !(s.syntheticRoot && token == "root"), unavailable: s.unavailable[token]},
		errors.Join(err, directoryUnavailableForTest(s.unavailable[token]))
}

func directoryUnavailableForTest(unavailable bool) error {
	if unavailable {
		return &larkcli.Error{Type: "api", Code: "1061007"}
	}
	return nil
}

func TestTypedDirectoryLookupFailurePrioritizesAncestryObservation(t *testing.T) {
	source := &availabilityTestSource{metadataTreeSource: metadataTreeSource{tree: map[string][]larkcli.DriveItem{
		"root": {{Token: "old", Name: "Old", Type: "folder"}, {Token: "other", Name: "Other", Type: "folder"}},
	}}, at: time.Now().UTC()}
	f, _, _, _ := cacheFixture(t, source)
	if err := f.RefreshDirectory(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.RequestDirectoryRefresh(ctx, "Other"); err != nil {
		t.Fatal(err)
	}
	source.unavailable = map[string]bool{"old": true}
	if err := f.RefreshDirectory(ctx, "Old"); err == nil {
		t.Fatal("wanted lookup failure")
	}
	first := f.takeDirectoryRequest(false)
	if first == nil || first.entry.Remote != "" {
		t.Fatalf("nearest parent did not precede unrelated backlog: %+v", first)
	}
	delete(source.tree, "root")
	source.at = source.at.Add(time.Second)
	if err := f.RefreshDirectory(ctx, ""); err != nil {
		t.Fatal(err)
	}
	f.finishDirectoryRequest(ctx, first)
	if delay, ok := f.DirectoryRefreshDelay(); !ok || delay != 0 {
		t.Fatal("scheduled ancestor blocked unrelated queued directory", delay, ok)
	}
	second := f.takeDirectoryRequest(false)
	if second == nil || second.entry.Remote != "Other" {
		t.Fatalf("further ancestry check skipped normal spacing: %+v", second)
	}
	f.finishDirectoryRequest(ctx, second)
	if delay, ok := f.DirectoryRefreshDelay(); !ok || delay < 20*time.Second {
		t.Fatal("second complete scan was not scheduled at normal spacing", delay, ok)
	}
}

func TestDirectoryRetirementPreservesProtectedAccountEntrance(t *testing.T) {
	source := &availabilityTestSource{metadataTreeSource: metadataTreeSource{tree: map[string][]larkcli.DriveItem{
		"": {{Token: "entrance", Name: "Entrance", Type: "folder"}},
	}}, at: time.Now().UTC().Add(-time.Hour)}
	_, st, _, scope := cacheFixture(t, source)
	raw, err := New(Dependencies{Store: st, Source: source, MountID: scope.MountID, ProfileID: scope.ProfileID, Account: &AccountOptions{
		AccountToken: scope.FolderToken, PersonalToken: "personal",
		ReadSnapshot: func(context.Context) (discovery.Snapshot, error) {
			return discovery.Snapshot{Entries: []discovery.Entry{{Token: "entrance", Name: "Entrance", Placement: "personal"}}}, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	f := raw.(*Fs)
	source.unavailable = map[string]bool{"entrance": true}
	if err := f.RefreshDirectory(ctx, "个人目录/Entrance"); err == nil {
		t.Fatal("wanted provider error")
	}
	delete(source.tree, "")
	for range 2 {
		source.at = source.at.Add(time.Minute)
		if err := f.RefreshDirectory(ctx, "个人目录"); err != nil {
			t.Fatal(err)
		}
	}
	status, err := f.DirectoryStatus(ctx)
	if err != nil || status.Retired != 0 || status.Failed != 1 {
		t.Fatal("protected account entrance changed classification", status, err)
	}
	if en, err := st.EntryByRemote(ctx, "个人目录/Entrance"); err != nil || en.Token != "entrance" {
		t.Fatal("protected account entrance lost binding", en, err)
	}
}

func TestLegacyDirectoryFailureOnlyPrioritizesFreshWitness(t *testing.T) {
	source := &availabilityTestSource{metadataTreeSource: metadataTreeSource{tree: map[string][]larkcli.DriveItem{
		"root": {{Token: "old", Name: "Old", Type: "folder"}},
	}}, at: time.Now().UTC().Add(-time.Hour)}
	f, st, _, scope := cacheFixture(t, source)
	if err := f.RefreshDirectory(ctx, ""); err != nil {
		t.Fatal(err)
	}
	old, err := st.EntryByRemote(ctx, "Old")
	if err != nil {
		t.Fatal(err)
	}
	failure := model.OnlineFailure{APICode: "1061007", Cause: "api_error_unknown", At: source.at}
	if err := st.RecordDirectoryOnline(ctx, old, &failure); err != nil {
		t.Fatal(err)
	}
	raw, err := New(Dependencies{Store: st, Source: source, MountID: scope.MountID, ProfileID: scope.ProfileID})
	if err != nil {
		t.Fatal(err)
	}
	f = raw.(*Fs)
	r := f.takeDirectoryRequest(false)
	if r == nil || r.entry.ID != old.ID {
		t.Fatal("startup did not prioritize original exact lookup", r)
	}
	delete(source.tree, "root")
	for range 2 {
		source.at = source.at.Add(time.Minute)
		if err := f.RefreshDirectory(ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	if en, err := st.EntryByRemote(ctx, "Old"); err != nil || en.ID != old.ID {
		t.Fatal("legacy diagnostic was accepted as provider evidence", en, err)
	}
}

func TestDirectoryRetirementUsesRealPersonalRootForProviderChildren(t *testing.T) {
	source := &availabilityTestSource{metadataTreeSource: metadataTreeSource{tree: map[string][]larkcli.DriveItem{
		"": {{Token: "genuine", Name: "Genuine", Type: "folder"}},
	}}, at: time.Now().UTC().Add(-time.Hour)}
	_, st, _, scope := cacheFixture(t, source)
	raw, err := New(Dependencies{Store: st, Source: source, MountID: scope.MountID, ProfileID: scope.ProfileID, Account: &AccountOptions{
		AccountToken: scope.FolderToken, PersonalToken: "personal",
		ReadSnapshot: func(context.Context) (discovery.Snapshot, error) {
			return discovery.Snapshot{}, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	f := raw.(*Fs)
	if err := f.RefreshDirectory(ctx, "个人目录"); err != nil {
		t.Fatal(err)
	}
	source.unavailable = map[string]bool{"genuine": true}
	source.at = source.at.Add(time.Minute)
	if err := f.RefreshDirectory(ctx, "个人目录/Genuine"); err == nil {
		t.Fatal("wanted provider error")
	}
	delete(source.tree, "")
	for range 2 {
		source.at = source.at.Add(time.Minute)
		if err := f.RefreshDirectory(ctx, "个人目录"); err != nil {
			t.Fatal(err)
		}
	}
	status, err := f.DirectoryStatus(ctx)
	if err != nil || status.Retired != 1 || status.Failed != 0 {
		t.Fatal("real provider child did not retire", status, err)
	}
}
