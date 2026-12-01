package overlay

import (
	"context"
	"errors"
	"path"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

type directoryListing struct {
	items       []larkcli.DriveItem
	startedAt   time.Time
	complete    bool
	unavailable bool
}

// Only managed provider calls supply completeness for directory retirement.
// Ordinary Source implementations and synthetic account groups remain usable
// for discovery without becoming evidence that an identity is absent.
type directoryListingSource interface {
	listDirectory(context.Context, string) (directoryListing, error)
}

func listDirectory(ctx context.Context, source Source, token string) (directoryListing, error) {
	if provider, ok := source.(directoryListingSource); ok {
		return provider.listDirectory(ctx, token)
	}
	items, err := source.List(ctx, token)
	return directoryListing{items: items}, err
}

func (s cloudSource) listDirectory(ctx context.Context, token string) (directoryListing, error) {
	at := time.Now().UTC()
	items, err := s.c.List(ctx, token)
	return directoryListing{items: items, startedAt: at, complete: err == nil, unavailable: errors.Is(err, larkcli.ErrDriveFolderLookupUnavailable)}, err
}

// SetDirectoryReconcile binds the native whole-subtree reservation before the
// metadata scheduler starts. The callback only wraps a local transaction.
func (f *Fs) SetDirectoryReconcile(reconcile func(context.Context, []string, func() (bool, error)) error) {
	f.directoryReconcile = reconcile
}

func directoryReconciliationDeferred(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBusy) || errors.Is(err, store.ErrFrozen) ||
		errors.Is(err, model.ErrIdentityChanged) || errors.Is(err, model.ErrGenerationChanged) ||
		errors.Is(err, model.ErrVersionChanged) || errors.Is(err, model.ErrUnknownResult)
}

func (f *Fs) reconcileDirectoryRoutes(ctx context.Context, paths []string, commit func() (bool, error)) error {
	if f.directoryReconcile != nil {
		return f.directoryReconcile(ctx, paths, commit)
	}
	_, err := commit()
	return err
}

func (f *Fs) reconcileDirectoryAvailability(ctx context.Context, parent model.Entry, before []model.Entry, listing directoryListing) error {
	if !listing.complete || listing.startedAt.IsZero() {
		return nil
	}
	byToken := make(map[string]larkcli.DriveItem, len(listing.items))
	for _, item := range listing.items {
		byToken[item.Token] = item
	}
	for _, entry := range before {
		if entry.Kind != model.KindFolder || entry.Token == "" || f.localOnlyPath(entry.Remote, entry.Kind) {
			continue
		}
		_, present := byToken[entry.Token]
		if account, ok := f.source.(*accountSource); ok && !present && account.retirementProtected(entry) {
			continue
		}
		m, err := f.store.Metadata(ctx, entry.ID)
		if err != nil {
			return err
		}
		if m.DirectoryUnavailableAt.IsZero() && m.DirectoryAbsence == nil {
			continue
		}
		retired, recheckAt, err := f.store.ObserveDirectoryAbsence(ctx, f.scope, parent, entry, present, listing.startedAt, directoryFreshFor)
		if directoryReconciliationDeferred(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !recheckAt.IsZero() {
			if err := f.queueDirectoryRecovery(ctx, parent, recheckAt); err != nil {
				return err
			}
		}
		if !retired {
			continue
		}
		f.forgetRetiredDirectoryRequests(entry.Remote)
		err = f.reconcileDirectoryRoutes(ctx, []string{entry.Remote}, func() (bool, error) {
			return f.store.ArchiveRetiredDirectory(ctx, entry)
		})
		if err != nil && !directoryReconciliationDeferred(err) {
			return err
		}
	}
	for _, item := range listing.items {
		if item.Type != "folder" {
			continue
		}
		entry, err := f.store.EntryByToken(ctx, item.Token)
		if err != nil {
			return err
		}
		m, err := f.store.Metadata(ctx, entry.ID)
		if err != nil {
			return err
		}
		if !m.Tombstone || m.DirectoryRetiredBy != entry.ID {
			continue
		}
		existing, err := f.store.Entries(ctx, parent.Remote)
		if err != nil {
			return err
		}
		used := map[string]bool{docAssetsDirectory: true}
		for _, e := range existing {
			used[foldName(path.Base(e.Remote))] = true
		}
		name, err := chooseName(encodeName(item.Name), item.Token, used)
		if err != nil {
			return err
		}
		remote := path.Join(parent.Remote, name)
		err = f.reconcileDirectoryRoutes(ctx, []string{remote}, func() (bool, error) {
			return f.store.RestoreRetiredDirectory(ctx, f.scope, parent, entry, remote, listing.startedAt)
		})
		if err != nil && !directoryReconciliationDeferred(err) {
			return err
		}
	}
	return f.promoteDirectoryReplacements(ctx, parent, listing)
}

func (f *Fs) promoteDirectoryReplacements(ctx context.Context, parent model.Entry, listing directoryListing) error {
	archived, err := f.store.ArchivedDirectoryRoots(ctx, parent.Remote)
	if err != nil || len(archived) == 0 {
		return err
	}
	for _, previous := range archived {
		var candidate larkcli.DriveItem
		for _, item := range listing.items {
			if item.Token == previous.Token {
				candidate = larkcli.DriveItem{}
				break
			}
			if candidate.Token == "" && item.Type == "folder" && item.Name == previous.CloudName && path.Base(previous.Remote) == encodeName(item.Name) {
				candidate = item
			}
		}
		if candidate.Token == "" {
			continue
		}
		if _, err := f.store.EntryByRemote(ctx, previous.Remote); err == nil {
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		replacement, err := f.store.EntryByToken(ctx, candidate.Token)
		if err != nil {
			return err
		}
		if account, ok := f.source.(*accountSource); ok && account.retirementProtected(replacement) {
			continue
		}
		err = f.reconcileDirectoryRoutes(ctx, []string{previous.Remote, replacement.Remote}, func() (bool, error) {
			return f.store.PromoteDirectoryReplacement(ctx, previous, replacement)
		})
		if err != nil && !directoryReconciliationDeferred(err) {
			return err
		}
	}
	return nil
}

func (f *Fs) queueDirectoryAncestorCheck(ctx context.Context, entry model.Entry, at time.Time) error {
	if entry.Remote == "" || f.localOnlyPath(entry.Remote, entry.Kind) {
		return nil
	}
	parent, err := f.store.EntryByRemote(ctx, parentPath(entry.Remote))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || parent.Kind != model.KindFolder || parent.Token == "" {
		return err
	}
	if account, ok := f.source.(*accountSource); ok && (account.retirementProtected(entry) || account.accountSynthetic(parent.Token)) {
		return nil
	}
	return f.queueDirectoryRecovery(ctx, parent, at)
}

func (f *Fs) resumeDirectoryRecovery(ctx context.Context) error {
	if _, ok := f.source.(directoryListingSource); !ok {
		return nil
	}
	checks, err := f.store.DirectoryRecoveryChecks(ctx, directoryFreshFor)
	if err != nil {
		return err
	}
	for _, check := range checks {
		if check.Witness {
			if account, ok := f.source.(*accountSource); ok && account.retirementProtected(check.Entry) {
				continue
			}
			err = f.queueDirectoryRecovery(ctx, check.Entry, check.ReadyAt)
		} else {
			err = f.queueDirectoryAncestorCheck(ctx, check.Entry, check.ReadyAt)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
