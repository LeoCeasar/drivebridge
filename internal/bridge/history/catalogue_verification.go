package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

var ErrCatalogueVerificationPending = errors.New("history_catalogue_verification_pending")

// CatalogueVerificationError describes a failed verification of a legacy
// archive. It preserves the underlying error classification for callers.
type CatalogueVerificationError struct {
	err error
}

func (e *CatalogueVerificationError) Error() string { return e.err.Error() }
func (e *CatalogueVerificationError) Unwrap() error { return e.err }

var ErrCatalogueVerificationFailed = errors.New("history_verification_failed")

const (
	catalogueProgressName = "catalogue-verification.json"
	catalogueVerifierLock = "catalogue-verification.lock"
	catalogueFSCKTimeout  = 2 * time.Hour
)

type verifiedEpoch struct {
	Head       string `json:"head"`
	Generation string `json:"generation"`
	Corrupt    bool   `json:"corrupt,omitempty"`
}

type catalogueProgress struct {
	Schema    int                      `json:"schema"`
	Profile   model.ProfileID          `json:"profile"`
	Identity  string                   `json:"identity"`
	Catalogue string                   `json:"catalogue"`
	Absent    bool                     `json:"catalogue_absent,omitempty"`
	Heads     []catalogueBackupHead    `json:"heads"`
	Epochs    map[string]verifiedEpoch `json:"epochs"`
	LastError string                   `json:"last_error,omitempty"`
}

// VerifyCatalogue is the background entry point for a populated legacy
// catalogue. Foreground repository operations cannot promote the reader floor
// or access this archive until verification and publication succeed.
func VerifyCatalogue(ctx context.Context, options Options) error {
	r, err := open(ctx, options)
	if !errors.Is(err, ErrCatalogueVerificationPending) {
		return err
	}
	name := filepath.Join(r.dir, catalogueVerifierLock)
	if err = platform.CheckNoSymlinks(name); err != nil {
		return err
	}
	lock := flock.New(name)
	ok, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !ok {
		return ErrCatalogueVerificationPending
	}
	defer lock.Close()
	if err = platform.SecurePrivate(name, false); err != nil {
		return err
	}
	return r.verifyCatalogue(ctx)
}

func (r *Repository) verifyCatalogue(ctx context.Context) (result error) {
	var legacy legacyCatalogue
	var modern bool
	if err := r.locked(ctx, func(ctx context.Context) error {
		if err := r.checkAccount(false); err != nil {
			return err
		}
		c, err := r.loadCatalogue()
		if err != nil {
			return err
		}
		modern = c.Schema == 2
		if modern {
			return nil
		}
		legacy, err = r.readLegacyCatalogue(ctx, c)
		return err
	}); err != nil || modern {
		return err
	}
	progress, err := r.loadCatalogueProgress()
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	previous := progress.Epochs
	progress = catalogueProgress{
		Schema: 1, Profile: r.profile, Identity: r.identity,
		Catalogue: legacy.backup.SHA256, Absent: legacy.backup.Absent,
		Heads: legacy.backup.Heads, Epochs: make(map[string]verifiedEpoch),
	}
	for _, head := range progress.Heads {
		if prior, ok := previous[head.Git]; ok && prior.Head == head.Head {
			progress.Epochs[head.Git] = prior
		}
	}
	save := func() error { return r.saveCatalogueProgress(progress) }
	// Keep each checkpoint across restarts until we find evidence that its
	// exact head or generation changed. A kill during inventory keeps progress.
	if err = save(); err != nil {
		return err
	}
	defer func() {
		if result != nil && ctx.Err() == nil && !errors.Is(result, ErrCatalogueVerificationPending) {
			progress.LastError = catalogueVerificationErrorCode(result)
			result = errors.Join(result, save())
		}
	}()
	var fsckFailure error
	for _, head := range progress.Heads {
		old := r.epochRepository(head.Git)
		generation, err := old.catalogueGeneration(ctx)
		if err != nil {
			return err
		}
		if prior, ok := progress.Epochs[head.Git]; ok {
			if prior.Generation == generation {
				continue
			}
			delete(progress.Epochs, head.Git)
			if err = save(); err != nil {
				return err
			}
		}
		headBefore, err := old.head(ctx)
		if err != nil {
			return err
		}
		if headBefore != head.Head {
			return ErrCatalogueVerificationPending
		}
		if err = old.checkGitVerificationConfig(ctx); err != nil {
			return err
		}
		_, fsckErr := old.gitWithTimeout(ctx, catalogueFSCKTimeout, nil, "fsck", "--no-reflogs", "--full", "--no-dangling")
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exit *exec.ExitError
		corrupt := errors.As(fsckErr, &exit) && exit.ExitCode() > 0 && exit.ExitCode() <= 128
		if fsckErr != nil && !corrupt {
			if errors.Is(fsckErr, context.DeadlineExceeded) || exit != nil && exit.ExitCode() < 0 {
				progress.LastError = "history_verification_interrupted"
				return errors.Join(ErrCatalogueVerificationPending, fsckErr, save())
			}
			return fsckErr
		}
		current, err := old.catalogueGeneration(ctx)
		if err != nil {
			return err
		}
		headAfter, err := old.head(ctx)
		if err != nil {
			return err
		}
		if current != generation || headAfter != head.Head {
			return ErrCatalogueVerificationPending
		}
		progress.Epochs[head.Git] = verifiedEpoch{Head: head.Head, Generation: generation, Corrupt: corrupt}
		if corrupt {
			fsckFailure = errors.Join(fsckFailure, fsckErr)
		}
		if err = save(); err != nil {
			return err
		}
	}
	for _, epoch := range progress.Epochs {
		if epoch.Corrupt {
			return errors.Join(ErrIntegrity, fsckFailure)
		}
	}
	var changedEpoch string
	result = r.locked(ctx, func(ctx context.Context) error {
		if err := r.checkAccount(false); err != nil {
			return err
		}
		c, err := r.loadCatalogue()
		if err != nil || c.Schema == 2 {
			return err
		}
		current, err := r.readLegacyCatalogue(ctx, c)
		if err != nil {
			return err
		}
		if current.backup.Absent != legacy.backup.Absent || !bytes.Equal(current.backup.Before, legacy.backup.Before) || !slices.Equal(current.backup.Heads, legacy.backup.Heads) {
			return ErrCatalogueVerificationPending
		}
		if err = r.syncIndex(ctx); err != nil {
			return err
		}
		// Recheck immediately before publishing, after any index replay.
		// Change times catch in-place updates with unchanged names, sizes
		// and modification times. Object contents have already passed fsck.
		for _, head := range current.backup.Heads {
			generation, err := r.epochRepository(head.Git).catalogueGeneration(ctx)
			if err != nil {
				return err
			}
			if generation != progress.Epochs[head.Git].Generation {
				changedEpoch = head.Git
				return ErrCatalogueVerificationPending
			}
		}
		return r.publishCatalogue(ctx, current)
	})
	if changedEpoch != "" {
		delete(progress.Epochs, changedEpoch)
		result = errors.Join(result, save())
	}
	return result
}

func catalogueVerificationErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrIntegrity):
		return "history_integrity"
	case errors.Is(err, ErrGitUnavailable):
		return "git_unavailable"
	case errors.Is(err, model.ErrIdentityChanged):
		return "identity_changed"
	default:
		return "history_verification_failed"
	}
}

func (r *Repository) foregroundCatalogueError() error {
	p, err := r.loadCatalogueProgress()
	if os.IsNotExist(err) {
		return ErrCatalogueVerificationPending
	}
	if err != nil {
		return &CatalogueVerificationError{err: err}
	}
	matches, err := r.matchesLegacyProgress(p)
	if err != nil {
		return &CatalogueVerificationError{err: err}
	}
	if matches {
		switch p.LastError {
		case "history_integrity":
			return &CatalogueVerificationError{err: ErrIntegrity}
		case "git_unavailable":
			return &CatalogueVerificationError{err: ErrGitUnavailable}
		case "identity_changed":
			return &CatalogueVerificationError{err: model.ErrIdentityChanged}
		case "history_verification_failed":
			return &CatalogueVerificationError{err: ErrCatalogueVerificationFailed}
		}
		for _, epoch := range p.Epochs {
			if epoch.Corrupt {
				return &CatalogueVerificationError{err: ErrIntegrity}
			}
		}
	}
	return ErrCatalogueVerificationPending
}

func (r *Repository) matchesLegacyProgress(p catalogueProgress) (bool, error) {
	path := filepath.Join(r.dir, "active.json")
	if err := platform.CheckNoSymlinks(path); err != nil {
		return false, err
	}
	// The legacy catalogue is limited to 1 MiB. A newer or concurrent
	// replacement cannot make a previous failure apply to this input.
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return p.Absent, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256(raw)
	return !p.Absent && len(raw) <= limit && p.Catalogue == hex.EncodeToString(sum[:]), nil
}

func (r *Repository) saveCatalogueProgress(p catalogueProgress) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(r.dir, catalogueProgressName), raw)
}

func (r *Repository) loadCatalogueProgress() (catalogueProgress, error) {
	var p catalogueProgress
	name := filepath.Join(r.dir, catalogueProgressName)
	if err := platform.CheckNoSymlinks(name); err != nil {
		return p, err
	}
	f, err := os.Open(name)
	if err != nil {
		return p, err
	}
	defer f.Close()
	const limit = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return p, err
	}
	if len(raw) > limit || json.Unmarshal(raw, &p) != nil || p.Schema != 1 || !validHash(p.Catalogue) {
		return p, ErrIntegrity
	}
	if p.Profile != r.profile || p.Identity != r.identity {
		return p, model.ErrIdentityChanged
	}
	seen := make(map[string]bool, len(p.Heads))
	for _, head := range p.Heads {
		if !validEpoch(head.Git) || !validGitHead(head.Head) || seen[head.Git] {
			return p, ErrIntegrity
		}
		seen[head.Git] = true
	}
	for epoch, proof := range p.Epochs {
		if !seen[epoch] || !validGitHead(proof.Head) || !validHash(proof.Generation) {
			return p, ErrIntegrity
		}
	}
	switch p.LastError {
	case "", "history_verification_interrupted", "history_integrity", "git_unavailable", "identity_changed", "history_verification_failed":
	default:
		return p, ErrIntegrity
	}
	return p, nil
}

// CatalogueVerification reads the bounded progress file and its account scope.
// It opens no Git process and never waits for the verifier's lock.
func CatalogueVerification(options Options) (model.HistoryCatalogueVerification, error) {
	var status model.HistoryCatalogueVerification
	if !filepath.IsAbs(options.Dir) || !validUUID(string(options.ProfileID)) || options.IdentityHash == "" {
		return status, model.ErrIdentityChanged
	}
	r := &Repository{dir: options.Dir, profile: options.ProfileID, identity: options.IdentityHash}
	p, err := r.loadCatalogueProgress()
	if os.IsNotExist(err) {
		return status, nil
	}
	if err != nil {
		return status, err
	}
	if err = r.checkAccount(false); err != nil {
		return status, err
	}
	c, err := r.loadCatalogue()
	if err != nil {
		return status, err
	}
	status.Total = len(p.Heads)
	for _, head := range p.Heads {
		epoch, ok := p.Epochs[head.Git]
		if !ok || epoch.Head != head.Head {
			continue
		}
		if epoch.Corrupt {
			status.LastError = "history_integrity"
		} else {
			status.Checked++
		}
	}
	if c.Schema == 2 {
		if c.UpgradeBackup.SHA256 != p.Catalogue || c.UpgradeBackup.Absent != p.Absent {
			return model.HistoryCatalogueVerification{}, nil
		}
		status.State = "complete"
		status.LastError = ""
		return status, nil
	}
	matches, err := r.matchesLegacyProgress(p)
	if err != nil || !matches {
		return model.HistoryCatalogueVerification{}, err
	}
	if status.LastError == "" {
		status.LastError = p.LastError
	}
	status.State = "waiting"
	if status.LastError != "" && status.LastError != "history_verification_interrupted" {
		status.State = "error"
		return status, nil
	}
	name := filepath.Join(options.Dir, catalogueVerifierLock)
	if err = platform.CheckNoSymlinks(name); err != nil {
		return status, err
	}
	lock := flock.New(name, flock.SetFlag(os.O_RDONLY))
	defer lock.Close()
	free, err := lock.TryRLock()
	if os.IsNotExist(err) {
		return status, nil
	}
	if err != nil {
		return status, err
	}
	if !free {
		status.State = "checking"
	}
	return status, nil
}
