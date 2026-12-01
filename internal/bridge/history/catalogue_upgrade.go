package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type catalogueBackupHead struct {
	Git  string
	Head string
}

type catalogueBackup struct {
	Schema   int
	Profile  model.ProfileID
	Identity string
	Before   []byte
	Absent   bool
	SHA256   string
	Heads    []catalogueBackupHead
	At       time.Time
}

const catalogueBackupName = "catalogue-v1-backup.json"

type legacyCatalogue struct {
	catalogue catalogue
	backup    catalogueBackup
}

func (r *Repository) openCatalogue(ctx context.Context) error {
	c, err := r.loadCatalogue()
	if err != nil {
		return err
	}
	if c.Schema == 2 {
		if err = r.syncIndex(ctx); err != nil {
			return err
		}
		return r.mirrorCatalogueBackup(c.UpgradeBackup, filepath.Join(r.dir, catalogueBackupName))
	}
	legacy, err := r.readLegacyCatalogue(ctx, c)
	if err != nil {
		return err
	}
	if len(legacy.backup.Heads) > 0 {
		return ErrCatalogueVerificationPending
	}
	if err = r.syncIndex(ctx); err != nil {
		return err
	}
	return r.publishCatalogue(ctx, legacy)
}

// readLegacyCatalogue and publishCatalogue run inside history.lock after
// checking account ownership. active.json commits both the floor and the
// exact before-image. The separate backup file is a recoverable mirror.
func (r *Repository) readLegacyCatalogue(ctx context.Context, c catalogue) (legacyCatalogue, error) {
	var legacy legacyCatalogue
	backupPath := filepath.Join(r.dir, catalogueBackupName)
	if err := platform.CheckNoSymlinks(backupPath); err != nil {
		return legacy, err
	}
	if _, err := os.Stat(backupPath); err == nil {
		return legacy, ErrIntegrity
	} else if !os.IsNotExist(err) {
		return legacy, err
	}
	before, err := os.ReadFile(filepath.Join(r.dir, "active.json"))
	absent := os.IsNotExist(err)
	if err != nil && !absent {
		return legacy, err
	}
	hash := sha256.Sum256(before)
	legacy.catalogue = c
	legacy.backup = catalogueBackup{Schema: 1, Profile: r.profile, Identity: r.identity, Before: before, Absent: absent, SHA256: hex.EncodeToString(hash[:]), At: time.Now().UTC()}
	seen := map[string]bool{}
	for _, epoch := range append([]retiredEpoch{{Git: c.Active}}, c.Previous...) {
		if seen[epoch.Git] {
			return legacy, ErrIntegrity
		}
		seen[epoch.Git] = true
		old := r.epochRepository(epoch.Git)
		if err = platform.CheckNoSymlinks(old.gitDir); err != nil {
			return legacy, err
		}
		if stat, err := os.Stat(old.gitDir); err != nil || !stat.IsDir() {
			return legacy, errors.Join(ErrIntegrity, err)
		}
		head, err := old.head(ctx)
		if err != nil {
			return legacy, err
		}
		if head != "" {
			if !validGitHead(head) {
				return legacy, ErrIntegrity
			}
			legacy.backup.Heads = append(legacy.backup.Heads, catalogueBackupHead{Git: epoch.Git, Head: head})
		}
	}
	return legacy, nil
}

func (r *Repository) epochRepository(name string) *Repository {
	old := cloneRepository(r)
	old.gitDir = filepath.Join(r.dir, filepath.FromSlash(name))
	return old
}

func (r *Repository) publishCatalogue(ctx context.Context, legacy legacyCatalogue) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c := legacy.catalogue
	c.Schema, c.UpgradeBackup = 2, &legacy.backup
	for _, head := range legacy.backup.Heads {
		c.UpgradeBackups = append(c.UpgradeBackups, head.Git)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err = writePrivate(filepath.Join(r.dir, "active.json"), raw); err != nil {
		return err
	}
	return r.mirrorCatalogueBackup(c.UpgradeBackup, filepath.Join(r.dir, catalogueBackupName))
}

func (r *Repository) mirrorCatalogueBackup(backup *catalogueBackup, path string) error {
	if err := platform.CheckNoSymlinks(path); err != nil {
		return err
	}
	raw, err := json.Marshal(backup)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Size() > 8<<20 {
			return ErrIntegrity
		}
		prior, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if string(prior) == string(raw) {
			return nil
		}
		hash := sha256.Sum256(prior)
		saved := filepath.Join(r.dir, "catalogue-v1-backup.previous-"+hex.EncodeToString(hash[:])+".json")
		if err = platform.CheckNoSymlinks(saved); err != nil {
			return err
		}
		existing, readErr := os.ReadFile(saved)
		if readErr == nil && string(existing) != string(prior) {
			return ErrIntegrity
		}
		if readErr != nil && !os.IsNotExist(readErr) {
			return readErr
		}
		if os.IsNotExist(readErr) {
			if err = writePrivate(saved, prior); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return writePrivate(path, raw)
}

func (r *Repository) validCatalogueBackup(c catalogue) bool {
	b := c.UpgradeBackup
	if b == nil || b.Schema != 1 || b.Profile != r.profile || b.Identity != r.identity || b.At.IsZero() || b.Absent && len(b.Before) != 0 || !b.Absent && len(b.Before) == 0 || len(c.UpgradeBackups) != len(b.Heads) {
		return false
	}
	hash := sha256.Sum256(b.Before)
	if b.SHA256 != hex.EncodeToString(hash[:]) {
		return false
	}
	for i, head := range b.Heads {
		if !validGitHead(head.Head) || c.UpgradeBackups[i] != head.Git {
			return false
		}
	}
	return true
}

func validGitHead(head string) bool {
	decoded, err := hex.DecodeString(head)
	return err == nil && (len(decoded) == 20 || len(decoded) == 32) && hex.EncodeToString(decoded) == head
}
