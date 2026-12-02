package store

import (
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func stageMediaDocument(t *testing.T, s *Store) (model.Entry, model.Job) {
	t.Helper()
	doc, err := s.EnsureEntry(ctx, "docs/spec.md", model.KindDocx)
	require.NoError(t, err)
	return stage(t, s, doc, "![diagram](images/diagram.png)")
}

func TestCaptureDocMediaPinsAcceptedBodiesThroughRestartAndGC(t *testing.T) {
	s, dir, scope := openTest(t)
	doc, job := stageMediaDocument(t, s)
	asset, original := stage(t, s, entry(t, s, "docs/images/diagram.png"), "accepted diagram")
	_, _ = stage(t, s, entry(t, s, "images/diagram.png"), "different directory")
	refs := []string{"images/diagram.png", "images/diagram.png"}
	got, err := s.CaptureDocMedia(ctx, job, refs)
	require.NoError(t, err)
	require.Equal(t, map[string]model.BlobID{"images/diagram.png": original.Local}, got)

	_, replacement := stage(t, s, asset, "new diagram")
	require.NotEqual(t, original.Local, replacement.Local)
	// Isolate the media reference from the previous asset job so GC has to
	// follow the document job's capture to preserve these bytes.
	require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("jobs")).Delete([]byte(original.ID))
	}))
	events, err := s.HistoryEvents(ctx, 0, 100)
	require.NoError(t, err)
	var originalVersion string
	for _, event := range events {
		if event.Entry.ID == asset.ID && event.Bodies["local"] == original.Local {
			originalVersion = event.ID
		}
		require.NoError(t, s.AckHistory(ctx, event.Sequence, event.ID))
	}
	require.NotEmpty(t, originalVersion)
	require.NoError(t, s.Close())
	s, err = Open(dir)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.BindScope(ctx, scope))
	_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(90 * 24 * time.Hour)})
	require.NoError(t, err)
	require.Equal(t, "accepted diagram", read(t, s, original.Local))
	got, err = s.CaptureDocMedia(ctx, job, refs[:1])
	require.NoError(t, err)
	require.Equal(t, map[string]model.BlobID{"images/diagram.png": original.Local}, got)
	require.NoError(t, s.Validate(ctx))
	protection, err := s.HistoryProtection(ctx)
	require.NoError(t, err)
	require.Contains(t, protection.Versions, originalVersion)

	_, err = s.CaptureDocMedia(ctx, job, []string{"images/new.png"})
	require.ErrorIs(t, err, model.ErrVersionChanged)

	_, _ = stage(t, s, doc, "remove the image reference")
	protection, err = s.HistoryProtection(ctx)
	require.NoError(t, err)
	require.NotContains(t, protection.Versions, originalVersion)
	_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(90 * 24 * time.Hour)})
	require.NoError(t, err)
	_, err = s.ReadBlob(ctx, original.Local)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCaptureDocMediaRejectsAliasesAndBindsOnlyAfterAllImagesAreAccepted(t *testing.T) {
	s, _, _ := openTest(t)
	_, job := stageMediaDocument(t, s)
	asset, original := stage(t, s, entry(t, s, "docs/images/diagram.png"), "first bytes")
	second := entry(t, s, "docs/second.png")
	_, _ = stage(t, s, entry(t, s, "other.png"), "wrong directory")

	for _, invalid := range []string{"/images/diagram.png", "C:diagram.png", "C:/image.png", `images\diagram.png`, "../other.png", "images/../second.png", "./second.png", "images//diagram.png", "images./diagram.png", ".DRIVEBRIDGE-ASSETS/diagram.png"} {
		_, err := s.CaptureDocMedia(ctx, job, []string{invalid})
		require.ErrorIs(t, err, model.ErrUnsupportedContent, invalid)
	}
	_, err := s.CaptureDocMedia(ctx, job, []string{"images/DIAGRAM.PNG"})
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.CaptureDocMedia(ctx, job, []string{"images/diagram.png", "second.png"})
	require.ErrorIs(t, err, ErrNotFound)
	_, updated := stage(t, s, asset, "second bytes")
	_, secondJob := stage(t, s, second, "accepted second image")
	got, err := s.CaptureDocMedia(ctx, job, []string{"images/diagram.png", "second.png"})
	require.NoError(t, err)
	require.Equal(t, map[string]model.BlobID{"images/diagram.png": updated.Local, "second.png": secondJob.Local}, got)
	require.NotEqual(t, original.Local, got["images/diagram.png"])
}

func TestCaptureDocMediaChecksCurrentJobBeforeInitialCapture(t *testing.T) {
	s, _, _ := openTest(t)
	doc, stale := stageMediaDocument(t, s)
	_, current := stage(t, s, doc, "new image references")
	_, image := stage(t, s, entry(t, s, "docs/images/diagram.png"), "image bytes")
	refs := []string{"images/diagram.png"}
	_, err := s.CaptureDocMedia(ctx, stale, refs)
	require.ErrorIs(t, err, model.ErrGenerationChanged)

	forged := current
	forged.Local = image.Local
	_, err = s.CaptureDocMedia(ctx, forged, refs)
	require.ErrorIs(t, err, model.ErrGenerationChanged)

	got, err := s.CaptureDocMedia(ctx, current, refs)
	require.NoError(t, err)
	require.Equal(t, image.Local, got[refs[0]])
}

func TestCaptureDocMediaWaitsForPendingManagedAssetSave(t *testing.T) {
	s, _, _ := openTest(t)
	_, doc := stageMediaDocument(t, s)
	asset := entry(t, s, "docs/images/diagram.png")
	key := uuid.NewString()
	require.NoError(t, s.RetainManagedEntry(ctx, key, asset.ID, asset.Visible))
	refs := []string{"images/diagram.png"}
	_, err := s.CaptureDocMedia(ctx, doc, refs)
	require.ErrorIs(t, err, ErrBusy)
	_, image := stage(t, s, asset, "accepted bytes")
	require.NoError(t, s.ReleaseManagedBase(ctx, key))
	got, err := s.CaptureDocMedia(ctx, doc, refs)
	require.NoError(t, err)
	require.Equal(t, image.Local, got[refs[0]])
}
