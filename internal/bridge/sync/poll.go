package syncer

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

// Run refreshes changed cached documents and recent non-document entries.
// Network mutations always go through the per-entry durable journal.
func (e *Engine) Run(ctx context.Context) error {
	// A grep can activate many bodies. Keep their observations off the upload
	// loop so one slow download cannot delay another entry's durable job.
	refreshCtx, cancelRefresh := context.WithCancel(ctx)
	refreshDone := make(chan struct{})
	cacheDone := make(chan struct{})
	go func() { defer close(cacheDone); e.backfillDocImages(refreshCtx) }()
	go func() {
		defer close(refreshDone)
		e.refreshActive(refreshCtx)
	}()
	defer func() {
		cancelRefresh()
		<-refreshDone
		<-cacheDone
	}()
	dispatcher := newBackgroundDispatcher(ctx, e)
	e.dispatchMu.Lock()
	e.dispatcher = dispatcher
	e.dispatchMu.Unlock()
	defer func() {
		dispatcher.close()
		e.dispatchMu.Lock()
		if e.dispatcher == dispatcher {
			e.dispatcher = nil
		}
		e.dispatchMu.Unlock()
	}()
	jobs := time.NewTicker(time.Second)
	defer jobs.Stop()
	dirs := time.NewTicker(e.opt.DirectoryInterval)
	defer dirs.Stop()
	for {
		if err := dispatcher.tick(); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r := <-dispatcher.results:
			dispatcher.completed(r)
		case r := <-dispatcher.requests:
			dispatcher.accept(r)
		case <-jobs.C:
		case <-dirs.C:
			dispatcher.metadataWanted = true
		}
	}
}

const docRefreshBatchSize = 16
const docUntrackedProbeLimit = 4

// refreshActive consumes durable change hints before looking at recent access.
// A successful directory refresh can wake this worker without waiting for a
// document poll, and repeated listings coalesce before network requests.
func (e *Engine) refreshActive(ctx context.Context) {
	docs := time.NewTicker(e.opt.PollInterval)
	defer docs.Stop()
	var afterHint, afterUntracked model.EntryID
	e.refreshChangedDocs(ctx, &afterHint)
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.store.DocumentRefreshWake():
			e.refreshChangedDocs(ctx, &afterHint)
		case <-docs.C:
			e.refreshChangedDocs(ctx, &afterHint)
			if e.deps.ActiveEntries == nil || e.backgroundShouldYield() {
				continue
			}
			var untracked []model.EntryID
			for _, id := range e.deps.ActiveEntries() {
				if ctx.Err() != nil {
					return
				}
				entry, err := e.store.Entry(ctx, id)
				if err != nil {
					continue
				}
				if entry.Kind != model.KindDocx {
					_ = e.RefreshEntry(ctx, id)
					continue
				}
				metadata, err := e.store.Metadata(ctx, id)
				if err == nil && (metadata.DocModifiedTime.IsZero() || metadata.DocMissingModTime) {
					untracked = append(untracked, id)
				}
			}
			// A provider route without reliable listing metadata still needs
			// periodic checks. Restrict that fallback to a rotating hot subset.
			start := slices.Index(untracked, afterUntracked) + 1
			for i := range min(len(untracked), docUntrackedProbeLimit) {
				afterUntracked = untracked[(start+i)%len(untracked)]
				_ = e.RefreshEntry(ctx, afterUntracked)
			}
		}
	}
}

func (e *Engine) refreshChangedDocs(ctx context.Context, after *model.EntryID) {
	if ctx.Err() != nil || e.backgroundShouldYield() {
		return
	}
	batch, next, err := e.store.DocumentRefreshBatch(ctx, *after, docRefreshBatchSize)
	if err != nil {
		return
	}
	*after = next
	for _, hint := range batch {
		if ctx.Err() != nil || e.backgroundShouldYield() {
			return
		}
		if wait := min(time.Until(hint.ReadyAt), time.Second); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		readCtx, cancel := context.WithTimeout(ctx, e.opt.BackgroundTimeout)
		_ = e.refreshEntry(readCtx, hint.Entry, &hint)
		cancel()
	}
}

func (e *Engine) cycle(ctx context.Context) error {
	return e.cycleWithPolicy(ctx, false)
}
func (e *Engine) cycleWithPolicy(ctx context.Context, skipWriteBack bool) error {
	ctx, admission, err := e.store.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer admission()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.cycleGate:
	}
	defer func() { e.cycleGate <- struct{}{} }()
	if err := e.check(ctx); err != nil {
		return err
	}
	// A user is resolving conflicts: leave the shared account lock to them.
	if e.backgroundShouldYield() {
		return nil
	}
	jobs, err := e.store.Pending(ctx)
	if err != nil {
		return err
	}
	pendingIDs := map[model.JobID]bool{}
	for _, j := range jobs {
		pendingIDs[j.ID] = true
	}
	e.retryMu.Lock()
	for id := range e.retries {
		if !pendingIDs[id] {
			delete(e.retries, id)
		}
	}
	e.retryMu.Unlock()
	ids := map[model.EntryID]bool{}
	cutoffs := map[model.EntryID]uint64{}
	for _, j := range jobs {
		ids[j.EntryID] = true
		if j.Generation > cutoffs[j.EntryID] {
			cutoffs[j.EntryID] = j.Generation
		}
	}
	publications, err := e.store.PendingPublications(ctx)
	if err != nil {
		return err
	}
	for _, p := range publications {
		ids[p.EntryID] = true
		if p.ExpectedGeneration > cutoffs[p.EntryID] {
			cutoffs[p.EntryID] = p.ExpectedGeneration
		}
	}
	// Capture durable content before namespace network calls. A save arriving
	// after this boundary cannot join a file's pass during the current cycle.
	namespaceErr := e.syncNamespace(ctx)
	sem := make(chan struct{}, e.opt.Concurrency)
	var wg sync.WaitGroup
	for id := range ids {
		select {
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			cutoff := cutoffs[id]
			_ = e.syncEntry(ctx, id, &cutoff, skipWriteBack)
		}()
	}
	wg.Wait()
	if e.deps.OnConflict != nil {
		conflicts, err := e.store.Conflicts(ctx)
		if err != nil {
			return err
		}
		for _, conflict := range conflicts {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_ = e.deps.OnConflict(ctx, conflict)
		}
	}

	return namespaceErr
}
func (e *Engine) RefreshEntry(ctx context.Context, id model.EntryID) error {
	return e.refreshEntry(ctx, id, nil)
}

func (e *Engine) refreshEntry(ctx context.Context, id model.EntryID, hint *store.DocumentRefresh) error {
	if err := e.check(ctx); err != nil {
		return err
	}
	ctx, unlock, err := e.entryLock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	en, err := e.store.Entry(ctx, id)
	if err != nil {
		if hint != nil && errors.Is(err, store.ErrNotFound) {
			return e.store.CompleteDocumentRefresh(ctx, *hint, 0, "")
		}
		return err
	}
	settle := func(snapshot model.SnapshotID) error {
		if hint == nil {
			return nil
		}
		return e.store.CompleteDocumentRefresh(ctx, *hint, en.Generation, snapshot)
	}
	if en.Token == "" || en.Visible == "" || hint != nil && (en.Token != hint.Token || en.RemoteCheckpoint == "") {
		return settle("")
	}
	if en.FrozenBy != "" {
		return nil
	}
	if hint != nil {
		if en.Status != model.StatusSynced || en.Local != en.LocalCheckpoint {
			return nil
		}
		metadata, err := e.store.Metadata(ctx, id)
		if err != nil {
			return err
		}
		if metadata.Tombstone {
			return settle("")
		}
		if _, _, pending, err := e.store.PendingManagedSize(ctx, id); err != nil || pending {
			return err
		}
	} else {
		pending, err := e.store.Pending(ctx)
		if err != nil {
			return err
		}
		for _, j := range pending {
			if j.EntryID == id {
				return nil
			}
		}
	}
	// Background refresh policy never gates SyncEntry: local writes still need
	// upload readback, conflict checks, and durable backup observations.
	if e.deps.ShouldRefresh != nil {
		ok, err := e.deps.ShouldRefresh(ctx, id)
		if err != nil || !ok {
			return err
		}
	}
	var sn model.Snapshot
	if en.Kind == model.KindDocx {
		var fetchErr error
		sn, _, fetchErr = e.fetchDoc(ctx, en.Token)
		if fetchErr != nil {
			return e.deletionAfterReadFailure(ctx, en, fetchErr)
		}
	} else if en.Kind == model.KindFile {
		sn, err = e.observeFile(ctx, en.Token)
		if err != nil {
			return e.deletionAfterReadFailure(ctx, en, err)
		}
	} else {
		return nil
	}
	if en.RemoteCheckpoint != "" {
		prior, err := e.store.Snapshot(ctx, en.RemoteCheckpoint)
		if err != nil {
			return err
		}
		if en.Kind == model.KindDocx && sn.Revision == prior.Revision && sn.XML == prior.XML && sn.Markdown == prior.Markdown && sn.BlockMap == prior.BlockMap && maps.Equal(sn.DocMedia, prior.DocMedia) {
			return settle(prior.ID)
		}
		if en.Kind == model.KindFile && sn.FileData == prior.FileData {
			return nil
		}
	}
	c, err := e.store.OfferRemote(ctx, id, en.Generation, sn, "")
	if err != nil {
		return err
	}
	if err = e.publisher.Publish(ctx, c); err != nil {
		return errors.Join(err, model.ErrVersionChanged)
	}
	return settle(c.NewRemote)
}
