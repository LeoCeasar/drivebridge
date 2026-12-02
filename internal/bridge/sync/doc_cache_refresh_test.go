package syncer

import (
	"context"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type documentRefreshSource struct {
	Source
	requested chan string
}

func (s documentRefreshSource) FetchDoc(ctx context.Context, token, revision string) (cloud.Document, error) {
	select {
	case s.requested <- token:
	case <-ctx.Done():
		return cloud.Document{}, ctx.Err()
	}
	return s.Source.FetchDoc(ctx, token, revision)
}

func TestDirectoryMetadataWakeDoesNotWaitForPeriodicDocumentPoll(t *testing.T) {
	s, engine, source, entry := setup(t, model.KindDocx)
	parent, err := s.ObserveEntry(bg, store.Observation{Remote: "", Kind: model.KindFolder, Token: "root"})
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-time.Minute).Truncate(time.Second)
	adopt := func(stamp time.Time) {
		t.Helper()
		if err := s.AdoptDirectory(bg, parent, []store.Observation{{Remote: entry.Remote, Kind: entry.Kind, Token: entry.Token, ModTime: stamp}}); err != nil {
			t.Fatal(err)
		}
	}
	adopt(stamp)
	select {
	case <-s.DocumentRefreshWake():
	default:
		t.Fatal("directory adoption did not signal cached document work")
	}
	requests := make(chan string, 2)
	engine.source = documentRefreshSource{Source: source, requested: requests}
	engine.opt.PollInterval = time.Hour
	ctx, cancel := context.WithCancel(bg)
	finished := make(chan struct{})
	go func() { defer close(finished); engine.refreshActive(ctx) }()
	defer func() { cancel(); <-finished }()
	awaitFetch := func() {
		t.Helper()
		select {
		case got := <-requests:
			if got != entry.Token {
				t.Fatalf("fetched unrelated document %s", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("changed cached document waited for periodic poll")
		}
	}
	awaitFetch() // work present before worker start
	adopt(time.Now().Truncate(time.Second))
	awaitFetch() // notification after worker start
}

func TestDirectoryMetadataRefreshesOnlyChangedCachedDocuments(t *testing.T) {
	s, engine, source, _ := setup(t, model.KindDocx)
	parent, err := s.ObserveEntry(bg, store.Observation{Remote: "", Kind: model.KindFolder, Token: "root"})
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-time.Minute).Truncate(time.Second)
	rows := []store.Observation{
		{Remote: "changed.md", Kind: model.KindDocx, Token: "changed", ModTime: stamp},
		{Remote: "unchanged.md", Kind: model.KindDocx, Token: "unchanged", ModTime: stamp},
		{Remote: "cold.md", Kind: model.KindDocx, Token: "cold", ModTime: stamp},
	}
	if err := s.AdoptDirectory(bg, parent, rows); err != nil {
		t.Fatal(err)
	}
	entries := make([]model.Entry, 0, 2)
	for _, row := range rows[:2] {
		entry, err := s.EntryByRemote(bg, row.Remote)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := source.FetchDoc(bg, entry.Token, "")
		if err != nil {
			t.Fatal(err)
		}
		snapshot, _, err := engine.saveDoc(bg, doc)
		if err != nil {
			t.Fatal(err)
		}
		candidate, err := s.OfferRemote(bg, entry.ID, entry.Generation, snapshot, "")
		if err != nil {
			t.Fatal(err)
		}
		entry, err = s.CommitPublication(bg, candidate)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	source.xml = `<title id="doc">Title</title><p id="a">changed remotely</p>`
	source.revision++
	requests := make(chan string, 128)
	engine.source = documentRefreshSource{Source: source, requested: requests}
	published := make(chan struct{}, 1)
	previousPublisher := engine.publisher
	engine.publisher = PublisherFunc(func(ctx context.Context, c model.PublishCandidate) error {
		err := previousPublisher.Publish(ctx, c)
		if err == nil && c.EntryID == entries[0].ID {
			select {
			case published <- struct{}{}:
			default:
			}
		}
		return err
	})
	engine.deps.ActiveEntries = func() []model.EntryID { return []model.EntryID{entries[0].ID, entries[1].ID} }
	engine.opt.PollInterval = 20 * time.Millisecond
	engine.opt.DirectoryInterval = time.Hour
	ctx, cancel := context.WithCancel(bg)
	finished := make(chan error, 1)
	go func() { finished <- engine.Run(ctx) }()
	defer func() {
		cancel()
		<-finished
	}()
	select {
	case token := <-requests:
		t.Fatalf("unchanged listed document fetched without a change: %s", token)
	case <-time.After(80 * time.Millisecond):
	}
	rows[0].ModTime = stamp.Add(time.Second)
	rows[2].ModTime = stamp.Add(time.Second)
	if err := s.AdoptDirectory(bg, parent, rows); err != nil {
		t.Fatal(err)
	}
	select {
	case token := <-requests:
		if token != "changed" {
			t.Fatalf("first refresh requested %s, want changed", token)
		}
	case <-time.After(time.Second):
		t.Fatal("changed document was not fetched")
	}
	select {
	case <-published:
	case <-time.After(4 * time.Second):
		t.Fatal("changed document was not published")
	}
	select {
	case token := <-requests:
		t.Fatalf("unchanged, cold or already refreshed document fetched: %s", token)
	case <-time.After(120 * time.Millisecond):
	}
	updated, err := s.Entry(bg, entries[0].ID)
	if err != nil || updated.RemoteCheckpoint == entries[0].RemoteCheckpoint || blobText(t, s, updated.Visible) != "changed remotely\n" {
		t.Fatalf("changed document was not published: %+v %v", updated, err)
	}
	unchanged, err := s.Entry(bg, entries[1].ID)
	if err != nil || unchanged.RemoteCheckpoint != entries[1].RemoteCheckpoint {
		t.Fatalf("unchanged document checkpoint moved: %+v %v", unchanged, err)
	}
}

func TestDirectoryHintLeavesPendingLocalSaveUntouched(t *testing.T) {
	s, engine, source, entry := setup(t, model.KindDocx)
	parent, err := s.ObserveEntry(bg, store.Observation{Remote: "", Kind: model.KindFolder, Token: "root"})
	if err != nil {
		t.Fatal(err)
	}
	entry = stageContent(t, s, entry, "my draft\n")
	if err := s.AdoptDirectory(bg, parent, []store.Observation{{Remote: entry.Remote, Kind: entry.Kind, Token: entry.Token, ModTime: time.Now().Add(-time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	counted := &countedPullSource{Source: source}
	engine.source = counted
	var after model.EntryID
	engine.refreshChangedDocs(bg, &after)
	if counted.docs != 0 {
		t.Fatal("cached document with pending local save was fetched")
	}
	hints, _, err := s.DocumentRefreshBatch(bg, "", 2)
	if err != nil || len(hints) != 1 || hints[0].Entry != entry.ID {
		t.Fatalf("remote hint was consumed while the save was pending: %+v %v", hints, err)
	}
	afterEntry, err := s.Entry(bg, entry.ID)
	if err != nil || afterEntry.Generation != entry.Generation || afterEntry.Visible != entry.Visible || blobText(t, s, afterEntry.Visible) != "my draft\n" {
		t.Fatalf("background refresh changed pending local save: %+v %v", afterEntry, err)
	}
}
