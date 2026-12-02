package store

import (
	"bytes"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func TestDocumentRefreshRetainsNewerListingWhileAnOlderReadCompletes(t *testing.T) {
	s, dir, scope := openTest(t)
	parent, err := s.ObserveEntry(ctx, Observation{Remote: "", Kind: model.KindFolder, Token: scope.FolderToken})
	if err != nil {
		t.Fatal(err)
	}
	row := Observation{Remote: "doc.md", Kind: model.KindDocx, Token: "doc", ModTime: time.Now().UTC().Add(-time.Minute).Truncate(time.Second)}
	adopt := func() {
		t.Helper()
		if err := s.AdoptDirectory(ctx, parent, []Observation{row}); err != nil {
			t.Fatal(err)
		}
	}
	adopt()
	entry, err := s.EntryByRemote(ctx, row.Remote)
	if err != nil {
		t.Fatal(err)
	}
	body, err := s.PutBlob(ctx, bytes.NewBufferString("body\n"))
	if err != nil {
		t.Fatal(err)
	}
	actual := model.Snapshot{Token: row.Token, Revision: "1", Markdown: body, XML: body, BlockMap: body, Size: 5}
	candidate, err := s.OfferRemote(ctx, entry.ID, entry.Generation, actual, "")
	if err != nil {
		t.Fatal(err)
	}
	entry, err = s.CommitPublication(ctx, candidate)
	if err != nil {
		t.Fatal(err)
	}
	readOnlyWork := func() DocumentRefresh {
		t.Helper()
		due, _, err := s.DocumentRefreshBatch(ctx, "", 4)
		if err != nil || len(due) != 1 || due[0].Entry != entry.ID || !due[0].ModifiedAt.Equal(row.ModTime) {
			t.Fatalf("want only current listing stamp %s, got %+v %v", row.ModTime, due, err)
		}
		return due[0]
	}
	row.ModTime = row.ModTime.Add(time.Second)
	adopt()
	older := readOnlyWork()
	row.ModTime = row.ModTime.Add(time.Second)
	adopt()
	if err := s.CompleteDocumentRefresh(ctx, older, entry.Generation, entry.RemoteCheckpoint); err != nil {
		t.Fatal(err)
	}
	newer := readOnlyWork()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.BindScope(ctx, scope); err != nil {
		t.Fatal(err)
	}
	readOnlyWork()
	if err := s.CompleteDocumentRefresh(ctx, newer, entry.Generation, entry.RemoteCheckpoint); err != nil {
		t.Fatal(err)
	}
	adopt() // Publishing the same seconds-resolution stamp must not enqueue again.
	row.ModTime = row.ModTime.Add(-time.Second)
	adopt() // A stale listing also must not re-arm or regress the index.
	if due, _, err := s.DocumentRefreshBatch(ctx, "", 4); err != nil || len(due) != 0 {
		t.Fatalf("settled document was requeued: %+v %v", due, err)
	}
}

func TestDocumentRefreshQueueIsOptionalForLegacyReadOnlyValidation(t *testing.T) {
	s, dir, scope := openTest(t)
	if err := s.update(ctx, func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte(documentRefreshBucket)) }); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDirectory(ctx, dir, scope); err != nil {
		t.Fatalf("pre-migration validation requires rebuildable refresh metadata: %v", err)
	}
}
