package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// directoryAbsence binds independent complete observations to one mount,
// parent and original child identity. Provider lookup failure alone is never
// proof of remote deletion.
type directoryAbsence struct {
	Parent      model.EntryID `json:"parent"`
	ParentToken string        `json:"parent_token"`
	ParentGen   uint64        `json:"parent_generation"`
	Token       string        `json:"token"`
	Generation  uint64        `json:"generation"`
	FirstAt     time.Time     `json:"first_at"`
	ConfirmedAt time.Time     `json:"confirmed_at,omitzero"`
}

func sameDirectoryRetirementEntry(a, b model.Entry) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.MountID == b.MountID && a.ProfileID == b.ProfileID &&
		a.Remote == b.Remote && a.Token == b.Token && a.Generation == b.Generation
}

func checkDirectoryRetirementRoute(tx *bolt.Tx, expected model.Entry) (model.Entry, error) {
	current, err := byPath(tx, expected.Remote)
	if err == nil && (!sameDirectoryRetirementEntry(current, expected) || current.Kind != model.KindFolder || current.Token == "") {
		err = model.ErrIdentityChanged
	}
	return current, err
}

// ObserveDirectoryAbsence records a complete actual cloud listing's result
// for a single direct child captured before the request. The caller supplies
// the mount scope, scan start, and normal cadence used by the worker.
func (s *Store) ObserveDirectoryAbsence(ctx context.Context, scope Scope, parent, expected model.Entry, present bool, at time.Time, cadence time.Duration) (retired bool, recheckAt time.Time, err error) {
	err = s.update(ctx, func(tx *bolt.Tx) error {
		if scope != s.scope || cadence <= 0 || at.IsZero() || entryParent(expected) != parent.Remote || expected.Remote == "" {
			return model.ErrIdentityChanged
		}
		p, err := checkDirectoryRetirementRoute(tx, parent)
		if err != nil {
			return err
		}
		var pm Metadata
		if err = get(tx, "metadata", string(p.ID), &pm); err != nil {
			return err
		}
		if pm.DirectoryRetiredBy != "" || p.FrozenBy != "" {
			return model.ErrIdentityChanged
		}
		e, err := checkDirectoryRetirementRoute(tx, expected)
		if err != nil {
			return err
		}
		var m Metadata
		if err = get(tx, "metadata", string(e.ID), &m); err != nil {
			return err
		}
		if e.FrozenBy != "" || namespaceReserved(tx, e.Remote) {
			return ErrFrozen
		}
		if present {
			if m.DirectoryAbsence == nil || !at.After(m.DirectoryAbsence.FirstAt) {
				return nil
			}
			if m.DirectoryRetiredBy == e.ID {
				if !at.After(m.DirectoryAbsence.ConfirmedAt) {
					return nil
				}
				return restoreRetiredTreeTx(tx, e, e.Remote)
			}
			m.DirectoryAbsence = nil
			return put(tx, "metadata", string(e.ID), m)
		}
		if m.DirectoryRetiredBy != "" {
			retired = m.DirectoryRetiredBy == e.ID
			return nil
		}
		if m.DirectoryUnavailableAt.IsZero() || !at.After(m.DirectoryUnavailableAt) {
			return nil
		}
		proof := m.DirectoryAbsence
		if proof == nil || proof.Parent != p.ID || proof.ParentToken != p.Token || proof.ParentGen != p.Generation ||
			proof.Token != e.Token || proof.Generation != e.Generation {
			m.DirectoryAbsence = &directoryAbsence{Parent: p.ID, ParentToken: p.Token, ParentGen: p.Generation, Token: e.Token, Generation: e.Generation, FirstAt: at.UTC()}
			recheckAt = at.Add(cadence)
			return put(tx, "metadata", string(e.ID), m)
		}
		if at.Before(proof.FirstAt.Add(cadence)) {
			recheckAt = proof.FirstAt.Add(cadence)
			return nil
		}
		proof.ConfirmedAt = at.UTC()
		entries, err := namespaceEntriesTx(tx, e)
		if err != nil {
			return err
		}
		for _, child := range entries {
			var cm Metadata
			if err := get(tx, "metadata", string(child.ID), &cm); err != nil {
				return err
			}
			if cm.DirectoryRetiredBy != "" {
				continue // A nested confirmed branch owns its own proof and descendants.
			}
			if child.ID == e.ID {
				cm.DirectoryAbsence = proof
			}
			cm.DirectoryRetiredBy = e.ID
			if err := put(tx, "metadata", string(child.ID), cm); err != nil {
				return err
			}
		}
		retired = true
		return nil
	})
	return
}

func retiredDirectoryMembersTx(tx *bolt.Tx, root model.EntryID) (entries []model.Entry, err error) {
	err = each[model.Entry](tx, "entries", func(e model.Entry) error {
		var m Metadata
		if err := get(tx, "metadata", string(e.ID), &m); err != nil {
			return err
		}
		if m.DirectoryRetiredBy == root {
			entries = append(entries, e)
		}
		return nil
	})
	return
}

func directoryRouteQuiescentTx(tx *bolt.Tx, e model.Entry) error {
	var m Metadata
	if err := get(tx, "metadata", string(e.ID), &m); err != nil {
		return err
	}
	if m.FuseSoftRemove != "" || m.SafeSavePending != "" || m.SafeSaveParked || m.SafeSaveOriginal != "" {
		return ErrFrozen
	}
	if e.Token == "" || managedEntryPending(tx, e.ID) || e.Local != e.LocalCheckpoint || hasPending(tx, e.ID) || e.Status == model.StatusConflict {
		return ErrBusy
	}
	if err := deletionWorkSafe(tx, e); err != nil {
		return err
	}
	return each[model.Conflict](tx, "conflicts", func(c model.Conflict) error {
		if c.EntryID == e.ID && !c.Resolved {
			return ErrBusy
		}
		return nil
	})
}

// ArchiveRetiredDirectory removes only the local projection of a proven missing
// branch. The ordinary inactive path flag keeps older readers from dispatching
// or reusing these bindings. The separate retirement marker distinguishes
// retained history from user deletes, and every entry keeps its token and ID.
func (s *Store) ArchiveRetiredDirectory(ctx context.Context, expected model.Entry) (archived bool, err error) {
	err = s.update(ctx, func(tx *bolt.Tx) error {
		e, err := checkDirectoryRetirementRoute(tx, expected)
		if err != nil {
			return err
		}
		entries, err := namespaceEntriesTx(tx, e)
		if err != nil {
			return err
		}
		for _, child := range entries {
			var cm Metadata
			if err := get(tx, "metadata", string(child.ID), &cm); err != nil {
				return err
			}
			if cm.DirectoryRetiredBy == "" || (child.ID == e.ID && (cm.DirectoryRetiredBy != e.ID || cm.DirectoryAbsence == nil || cm.DirectoryAbsence.ConfirmedAt.IsZero())) {
				return model.ErrIdentityChanged
			}
			if cm.DirectoryRetiredBy != e.ID {
				inner, err := entryTx(tx, cm.DirectoryRetiredBy)
				if err != nil {
					return err
				}
				if inner.Kind != model.KindFolder || !strings.HasPrefix(inner.Remote, e.Remote+"/") ||
					(child.Remote != inner.Remote && !strings.HasPrefix(child.Remote, inner.Remote+"/")) {
					return model.ErrIdentityChanged
				}
			}
			if err := directoryRouteQuiescentTx(tx, child); err != nil {
				return err
			}
		}
		for _, child := range entries {
			if err := tombstone(tx, child); err != nil {
				return err
			}
		}
		archived = true
		return nil
	})
	return
}

func restoreRetiredTreeTx(tx *bolt.Tx, root model.Entry, remote string) error {
	var m Metadata
	if err := get(tx, "metadata", string(root.ID), &m); err != nil {
		return err
	}
	if m.DirectoryRetiredBy != root.ID || m.DirectoryAbsence == nil || m.DirectoryAbsence.ConfirmedAt.IsZero() {
		return model.ErrIdentityChanged
	}
	entries, err := retiredDirectoryMembersTx(tx, root.ID)
	if err != nil {
		return err
	}
	if m.Tombstone {
		if err := moveDirectoryRoutesTx(tx, entries, root.Remote, remote, true); err != nil {
			return err
		}
	} else if root.Remote != remote {
		return model.ErrIdentityChanged
	}
	for _, child := range entries {
		var cm Metadata
		if err := get(tx, "metadata", string(child.ID), &cm); err != nil {
			return err
		}
		cm.Tombstone = false
		cm.DirectoryRetiredBy = ""
		cm.DirectoryUnavailableAt = time.Time{}
		cm.DirectoryAbsence = nil
		cm.DirectoryVerifiedAt = time.Time{}
		cm.DirectoryOnline = nil
		if err := put(tx, "metadata", string(child.ID), cm); err != nil {
			return err
		}
	}
	return nil
}

// RestoreRetiredDirectory re-admits the original stable subtree after the
// caller validates an actual complete listing of its now-visible parent.
func (s *Store) RestoreRetiredDirectory(ctx context.Context, scope Scope, parent, expected model.Entry, remote string, at time.Time) (restored bool, err error) {
	err = s.update(ctx, func(tx *bolt.Tx) error {
		if scope != s.scope || validRemote(remote, false) != nil || entryParent(model.Entry{Remote: remote}) != parent.Remote {
			return model.ErrIdentityChanged
		}
		p, err := checkDirectoryRetirementRoute(tx, parent)
		if err != nil {
			return err
		}
		var pm Metadata
		if err = get(tx, "metadata", string(p.ID), &pm); err != nil {
			return err
		}
		if pm.Tombstone || pm.DirectoryRetiredBy != "" || p.FrozenBy != "" || namespaceReserved(tx, p.Remote) {
			return ErrFrozen
		}
		e, err := entryTx(tx, expected.ID)
		if err != nil {
			return err
		}
		if !sameDirectoryRetirementEntry(e, expected) || e.Kind != model.KindFolder || e.Token == "" {
			return model.ErrIdentityChanged
		}
		var m Metadata
		if err := get(tx, "metadata", string(e.ID), &m); err != nil {
			return err
		}
		if !m.Tombstone || m.DirectoryAbsence == nil || !at.After(m.DirectoryAbsence.ConfirmedAt) {
			return model.ErrIdentityChanged
		}
		if err := restoreRetiredTreeTx(tx, e, remote); err != nil {
			return err
		}
		restored = true
		return nil
	})
	return
}

// PromoteDirectoryReplacement adjusts only a live, independently bound
// same-name projection after the former identity's original path is freed.
func (s *Store) PromoteDirectoryReplacement(ctx context.Context, previous, replacement model.Entry) (moved bool, err error) {
	err = s.update(ctx, func(tx *bolt.Tx) error {
		old, err := entryTx(tx, previous.ID)
		if err != nil {
			return err
		}
		en, err := checkDirectoryRetirementRoute(tx, replacement)
		if err != nil {
			return err
		}
		if !sameDirectoryRetirementEntry(old, previous) || old.Token == en.Token || old.Remote == en.Remote ||
			old.CloudName != en.CloudName || entryParent(old) != entryParent(en) {
			return model.ErrIdentityChanged
		}
		var m Metadata
		if err := get(tx, "metadata", string(old.ID), &m); err != nil {
			return err
		}
		if !m.Tombstone || m.DirectoryRetiredBy != old.ID {
			return model.ErrIdentityChanged
		}
		var replacementMetadata Metadata
		if err := get(tx, "metadata", string(en.ID), &replacementMetadata); err != nil {
			return err
		}
		if replacementMetadata.Tombstone || replacementMetadata.DirectoryRetiredBy != "" {
			return ErrFrozen
		}
		entries, err := namespaceEntriesTx(tx, en)
		if err != nil {
			return err
		}
		for _, child := range entries {
			if err := directoryRouteQuiescentTx(tx, child); err != nil {
				return err
			}
		}
		if err := moveDirectoryRoutesTx(tx, entries, en.Remote, old.Remote, false); err != nil {
			return err
		}
		moved = true
		return nil
	})
	return
}

func moveDirectoryRoutesTx(tx *bolt.Tx, entries []model.Entry, from, to string, archived bool) error {
	paths := tx.Bucket([]byte("paths"))
	for _, child := range entries {
		remote := to + strings.TrimPrefix(child.Remote, from)
		if (child.Remote != from && !strings.HasPrefix(child.Remote, from+"/")) || paths.Get(pathKey(remote)) != nil || namespaceReserved(tx, remote) {
			return ErrBusy
		}
	}
	for _, child := range entries {
		remote := to + strings.TrimPrefix(child.Remote, from)
		if !archived {
			if err := paths.Delete(pathKey(child.Remote)); err != nil {
				return err
			}
		}
		child.Remote = remote
		if err := paths.Put(pathKey(remote), []byte(child.ID)); err != nil {
			return err
		}
		if err := saveEntry(tx, child); err != nil {
			return err
		}
	}
	return nil
}

// ArchivedDirectoryRoots reads original routes that can accept a separately
// observed, same-name provider token if the original token is still absent.
func (s *Store) ArchivedDirectoryRoots(ctx context.Context, parent string) (roots []model.Entry, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		return eachIndexedEntryTx(tx, entryParents, string(pathKey(parent)), func(entry model.Entry) error {
			if entry.Kind != model.KindFolder {
				return nil
			}
			var m Metadata
			if err := get(tx, "metadata", string(entry.ID), &m); err != nil {
				return err
			}
			if m.Tombstone && m.DirectoryRetiredBy == entry.ID {
				roots = append(roots, entry)
			}
			return nil
		})
	})
	return
}

// DirectoryRecoveryCheck restores durable corroboration work after restart.
type DirectoryRecoveryCheck struct {
	Entry   model.Entry
	ReadyAt time.Time
	Witness bool
}

func (s *Store) DirectoryRecoveryChecks(ctx context.Context, cadence time.Duration) (checks []DirectoryRecoveryCheck, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		return each[model.Entry](tx, "entries", func(e model.Entry) error {
			if e.Kind != model.KindFolder || e.Remote == "" {
				return nil
			}
			var m Metadata
			if err := get(tx, "metadata", string(e.ID), &m); err != nil {
				return err
			}
			if m.Tombstone || m.DirectoryRetiredBy != "" {
				return nil
			}
			check := DirectoryRecoveryCheck{Entry: e}
			if m.DirectoryUnavailableAt.IsZero() {
				last := m.DirectoryOnline
				if last == nil || last.Resolved || last.Last == nil || last.Last.Cause != "api_error_unknown" || last.Last.APICode != "1061007" {
					return nil
				}
				// An older diagnostic is a scheduling hint only. No ancestor
				// absence can corroborate it until a new provider read fails.
				check.Witness = true
			}
			if m.DirectoryAbsence != nil {
				check.ReadyAt = m.DirectoryAbsence.FirstAt.Add(cadence)
			}
			checks = append(checks, check)
			return nil
		})
	})
	return
}

// PathUnderRetiredDirectory also covers a newly accepted local child inside a
// visible, protected branch. Local browsing and durable staging stay available.
func (s *Store) PathUnderRetiredDirectory(ctx context.Context, remote string) (retired bool, err error) {
	if err = validRemote(remote, true); err != nil {
		return
	}
	err = s.view(ctx, func(tx *bolt.Tx) error {
		for remote != "" {
			e, err := byPath(tx, remote)
			if err == nil {
				var m Metadata
				if err = get(tx, "metadata", string(e.ID), &m); err != nil {
					return err
				}
				if m.DirectoryRetiredBy != "" {
					retired = true
					return nil
				}
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			remote = entryParent(model.Entry{Remote: remote})
		}
		return nil
	})
	return
}
