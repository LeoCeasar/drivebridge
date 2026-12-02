package syncer

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/doccache"
	"github.com/rclone/rclone/internal/bridge/model"
)

// Inventory legacy snapshots once per worker lifetime. New snapshots prepare
// media when read, and previously successful backfills need no periodic scan.
func (e *Engine) backfillDocImages(ctx context.Context) {
	pending := e.backfillCachedDocImages(ctx)
	retry := time.NewTicker(time.Minute)
	defer retry.Stop()
	for len(pending) != 0 {
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
			pending = e.backfillDocImageEntries(ctx, pending)
		}
	}
}
func (e *Engine) backfillCachedDocImages(ctx context.Context) []model.Entry {
	entries, err := e.store.CachedDocuments(ctx)
	if err != nil {
		return nil
	}
	return e.backfillDocImageEntries(ctx, entries)
}

func (e *Engine) backfillDocImageEntries(ctx context.Context, entries []model.Entry) (retry []model.Entry) {
	for _, en := range entries {
		if ctx.Err() != nil {
			return
		}
		current, err := e.store.Entry(ctx, en.ID)
		if err != nil || current.Visible == "" || current.RemoteCheckpoint != en.RemoteCheckpoint {
			continue
		}
		if e.deps.ShouldRefresh != nil {
			ok, err := e.deps.ShouldRefresh(ctx, en.ID)
			if err != nil || !ok {
				retry = append(retry, en)
				continue
			}
		}
		sn, err := e.store.Snapshot(ctx, current.RemoteCheckpoint)
		if err != nil || doccache.Ensure(ctx, e.store, e.source, sn) != nil {
			retry = append(retry, en)
		}
	}
	return
}
