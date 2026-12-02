package history

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/lib/diskusage"
)

const (
	packTimeout     = 30 * time.Minute
	packDiskReserve = 256 << 20
	packSpaceCheck  = 16 << 20
)

var errPackSpace = errors.New("not enough space to pack history")

type PackResult struct {
	Packed   bool   `json:"packed"`
	Deferred string `json:"deferred,omitempty"`
}

// Pack stores reachable Git objects in an incremental pack without expiring
// versions, removing unreachable objects, or changing refs or the catalogue.
func (r *Repository) Pack(ctx context.Context) (PackResult, error) {
	return r.pack(ctx, false, diskusage.New)
}

// MaintainPacks avoids scanning or packing small archives on every idle tick.
func (r *Repository) MaintainPacks(ctx context.Context) (PackResult, error) {
	return r.pack(ctx, true, diskusage.New)
}

func (r *Repository) pack(ctx context.Context, automatic bool, diskSpace func(string) (diskusage.Info, error)) (result PackResult, err error) {
	ctx, admission, err := r.admit(ctx)
	if err != nil {
		return result, err
	}
	defer admission()
	ctx, cancel := context.WithTimeout(ctx, packTimeout)
	defer cancel()

	// Compaction can switch the active Git directory. Share its lock, while
	// allowing ordinary history reads and writes during pack construction.
	lockPath := filepath.Join(r.dir, "compact.lock")
	if err = platform.CheckNoSymlinks(lockPath); err != nil {
		return result, err
	}
	lock := flock.New(lockPath)
	held, err := lock.TryLock()
	if err != nil {
		return result, err
	}
	if !held {
		return PackResult{Deferred: "busy"}, nil
	}
	defer lock.Close()

	var snapshot *Repository
	var heads []string
	err = r.locked(ctx, func(ctx context.Context) error {
		if err := r.checkAccount(false); err != nil {
			return err
		}
		c, err := r.loadCatalogue()
		if err != nil {
			return err
		}
		if c.Schema != 2 {
			return ErrCatalogueVerificationPending
		}
		snapshot = cloneRepository(r)
		head, err := snapshot.head(ctx)
		if err != nil {
			return err
		}
		if head != "" {
			heads = append(heads, head)
		}
		for _, head := range c.UpgradeBackup.Heads {
			if head.Git == c.Active {
				heads = append(heads, head.Head)
			}
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	if automatic {
		due, err := snapshot.packDue(ctx)
		if err != nil || !due {
			return result, err
		}
	}
	result, err = r.packSnapshot(ctx, snapshot, heads, diskSpace)
	if errors.Is(err, errPackSpace) {
		return PackResult{Deferred: "low_disk_space"}, nil
	}
	return result, err
}

func (r *Repository) packDue(ctx context.Context) (bool, error) {
	_, unfinished, err := archivePacks(filepath.Join(r.gitDir, "objects", "pack"))
	if err != nil || len(unfinished) != 0 {
		return len(unfinished) != 0, err
	}
	data, err := r.git(ctx, nil, "count-objects", "-v")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, _ := strings.Cut(line, ": ")
		if key != "count" && key != "size" {
			continue
		}
		n, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return false, ErrIntegrity
		}
		if (key == "count" && n >= 1024) || (key == "size" && n >= 64<<10) {
			return true, nil
		}
	}
	return false, nil
}

func (r *Repository) packSnapshot(ctx context.Context, snapshot *Repository, heads []string, diskSpace func(string) (diskusage.Info, error)) (PackResult, error) {
	if err := snapshot.checkGitVerificationConfig(ctx); err != nil {
		return PackResult{}, err
	}
	for _, name := range []string{"commondir", "shallow", "objects/info/alternates", "objects/info/http-alternates"} {
		if _, err := os.Lstat(filepath.Join(snapshot.gitDir, filepath.FromSlash(name))); !os.IsNotExist(err) {
			return PackResult{}, errors.Join(ErrIntegrity, err)
		}
	}
	packDir := filepath.Join(snapshot.gitDir, "objects", "pack")
	if err := platform.CheckNoSymlinks(packDir); err != nil {
		return PackResult{}, err
	}
	stage := filepath.Join(r.dir, "pack-staging")
	if err := platform.CheckNoSymlinks(stage); err != nil {
		return PackResult{}, err
	}
	if err := os.RemoveAll(stage); err != nil {
		return PackResult{}, err
	}
	if err := platform.EnsurePrivateDir(stage); err != nil {
		return PackResult{}, err
	}
	defer os.RemoveAll(stage)

	getSpace := func() (uint64, error) {
		info, err := diskSpace(stage)
		if err == nil && info.Available <= packDiskReserve {
			err = errPackSpace
		}
		return info.Available, err
	}
	hasIndex, recovered, err := r.recoverPackIndexes(ctx, snapshot, packDir, stage, getSpace)
	if err != nil {
		return PackResult{}, err
	}
	packPath := filepath.Join(stage, "incoming.pack")
	count, err := snapshot.writePack(ctx, heads, packPath, getSpace)
	if err != nil {
		return PackResult{}, err
	}
	if count != 0 {
		index := filepath.Join(stage, "incoming.idx")
		digest, err := snapshot.buildPackIndex(ctx, packPath, index, count, getSpace)
		if err != nil {
			return PackResult{}, err
		}
		if err := r.publishPack(ctx, snapshot, packDir, digest, packPath, index); err != nil {
			return PackResult{}, err
		}
	}
	if count == 0 && !hasIndex && !recovered {
		return PackResult{}, nil
	}
	if err := syncPackDirectory(packDir); err != nil {
		return PackResult{}, err
	}
	// Verified packs are durable and the compaction lock still protects the
	// active directory. Loose cleanup can run alongside history ingestion.
	_, err = snapshot.gitWithTimeout(ctx, packTimeout, nil, "-c", "core.multiPackIndex=false", "prune-packed", "-q")
	return PackResult{Packed: (count != 0 || recovered) && err == nil}, err
}

// Rebuild any index missing after a stop between the two publication renames.
// This uses the existing pack's contents, even when new commits are now present.
func (r *Repository) recoverPackIndexes(ctx context.Context, snapshot *Repository, packDir, stage string, space func() (uint64, error)) (hasIndex, recovered bool, err error) {
	indexes, unfinished, err := archivePacks(packDir)
	if err != nil {
		return false, false, err
	}
	for _, index := range indexes {
		if err := snapshot.verifyPack(ctx, filepath.Join(packDir, index)); err != nil {
			return false, false, err
		}
	}
	for _, name := range unfinished {
		base := strings.TrimSuffix(name, ".pack")
		digest, ok := strings.CutPrefix(base, "pack-")
		if !ok || !validGitHead(digest) {
			return false, false, ErrIntegrity
		}
		pack := filepath.Join(packDir, name)
		if err := platform.CheckNoSymlinks(pack); err != nil {
			return false, false, err
		}
		info, err := os.Lstat(pack)
		if err != nil || !info.Mode().IsRegular() {
			return false, false, errors.Join(ErrIntegrity, err)
		}
		file, err := os.Open(pack)
		if err != nil {
			return false, false, err
		}
		count, readErr := readPackCount(file)
		if err := errors.Join(readErr, file.Close()); err != nil || count == 0 {
			return false, false, errors.Join(ErrIntegrity, err)
		}
		index := filepath.Join(stage, "recover.idx")
		actual, err := snapshot.buildPackIndex(ctx, pack, index, count, space)
		if err != nil || actual != digest {
			return false, false, errors.Join(ErrIntegrity, err)
		}
		if err := r.publishPack(ctx, snapshot, packDir, digest, "", index); err != nil {
			return false, false, err
		}
		recovered = true
	}
	return len(indexes) > 0, recovered, nil
}

func archivePacks(dir string) (indexes, unfinished []string, err error) {
	if err := platform.CheckNoSymlinks(dir); err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	indexed := make(map[string]bool)
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".promisor") {
			return nil, nil, ErrIntegrity
		}
		if base, ok := strings.CutSuffix(entry.Name(), ".idx"); ok {
			indexed[base] = true
			indexes = append(indexes, entry.Name())
		}
	}
	for _, entry := range entries {
		if base, ok := strings.CutSuffix(entry.Name(), ".pack"); ok && !indexed[base] {
			unfinished = append(unfinished, entry.Name())
		}
	}
	return indexes, unfinished, nil
}

func (r *Repository) buildPackIndex(ctx context.Context, pack, index string, count uint32, space func() (uint64, error)) (string, error) {
	available, err := space()
	if err != nil {
		return "", err
	}
	// A v2 index needs at most 48 bytes per object plus headers. Suppress
	// the optional reverse index so no unbudgeted output is written.
	if available-packDiskReserve < 48*uint64(count)+4096 {
		return "", errPackSpace
	}
	out, err := r.gitWithTimeout(ctx, packTimeout, nil, "-c", "core.multiPackIndex=false", "index-pack", "--strict", "--no-rev-index", "--threads=1", "-o", index, pack)
	if err != nil {
		return "", err
	}
	digest := strings.TrimSpace(string(out))
	if !validGitHead(digest) {
		return "", ErrIntegrity
	}
	return digest, nil
}

func (r *Repository) verifyPack(ctx context.Context, index string) error {
	pack := strings.TrimSuffix(index, ".idx") + ".pack"
	for _, name := range []string{index, pack} {
		if err := platform.CheckNoSymlinks(name); err != nil {
			return err
		}
		info, err := os.Stat(name)
		if err != nil || !info.Mode().IsRegular() {
			return errors.Join(ErrIntegrity, err)
		}
	}
	// Call the verifier directly so cancellation stops the actual Git process.
	_, err := r.gitWithTimeout(ctx, packTimeout, nil, "index-pack", "--verify", pack)
	return err
}

func (r *Repository) publishPack(ctx context.Context, snapshot *Repository, packDir, digest, stagedPack, stagedIndex string) error {
	if err := platform.EnsurePrivateDir(packDir); err != nil {
		return err
	}
	base := filepath.Join(packDir, "pack-"+digest)
	packPath, index := base+".pack", base+".idx"
	for _, name := range []string{packPath, index} {
		if err := platform.CheckNoSymlinks(name); err != nil {
			return err
		}
	}
	packToSync := stagedPack
	if packToSync == "" {
		packToSync = packPath
	}
	if err := syncPackFile(packToSync); err != nil {
		return err
	}
	if err := syncPackFile(stagedIndex); err != nil {
		return err
	}
	return r.locked(ctx, func(ctx context.Context) error {
		if r.gitDir != snapshot.gitDir {
			return ErrIntegrity
		}
		if _, err := os.Lstat(index); !os.IsNotExist(err) {
			return errors.Join(ErrIntegrity, err)
		}
		if stagedPack != "" {
			if _, err := os.Lstat(packPath); !os.IsNotExist(err) {
				return errors.Join(ErrIntegrity, err)
			}
			if err := platform.ReplaceFile(stagedPack, packPath); err != nil {
				return err
			}
			if err := platform.SyncDir(packDir); err != nil {
				return err
			}
		}
		if err := platform.ReplaceFile(stagedIndex, index); err != nil {
			return err
		}
		return syncPackDirectory(packDir)
	})
}

func syncPackDirectory(dir string) error {
	if err := platform.SyncDir(dir); err != nil {
		return err
	}
	return platform.SyncDir(filepath.Dir(dir))
}

func syncPackFile(name string) error {
	// Git creates pack indexes read-only. Syncing requires a writable handle
	// on Windows, and both files belong to the current user's private store.
	if err := os.Chmod(name, 0600); err != nil {
		return err
	}
	file, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(platform.SyncFile(file), file.Close())
}

func (r *Repository) writePack(ctx context.Context, heads []string, path string, space func() (uint64, error)) (uint32, error) {
	available, err := space()
	if err != nil {
		return 0, err
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	out := &packWriter{file: file, space: space, remaining: available - packDiskReserve, untilCheck: packSpaceCheck}
	cmd := r.gitCommand(ctx, strings.NewReader(strings.Join(heads, "\n")+"\n"), "-c", "core.multiPackIndex=false", "pack-objects", "--stdout", "--revs", "--all", "--reflog", "--unpacked", "--non-empty", "--threads=1", "--window-memory=64m", "--delta-base-offset", "--quiet")
	cmd.Stdout = out
	cmd.Stderr = &boundedOutput{limit: 16 << 10}
	if err := cmd.Run(); err != nil {
		if out.err != nil || ctx.Err() != nil {
			return 0, errors.Join(out.err, ctx.Err())
		}
		return 0, fmt.Errorf("history git pack-objects: %w", err)
	}
	return readPackCount(file)
}

func readPackCount(file io.ReaderAt) (uint32, error) {
	var header [12]byte
	n, err := file.ReadAt(header[:], 0)
	if n == 0 && err == io.EOF {
		return 0, nil // --non-empty writes nothing for a fully packed archive.
	}
	if err != nil || string(header[:4]) != "PACK" || binary.BigEndian.Uint32(header[8:]) == 0 {
		return 0, errors.Join(ErrIntegrity, err)
	}
	return binary.BigEndian.Uint32(header[8:]), nil
}

type packWriter struct {
	file       io.Writer
	space      func() (uint64, error)
	remaining  uint64
	untilCheck int
	err        error
}

func (w *packWriter) Write(p []byte) (n int, err error) {
	defer func() { w.err = err }()
	if len(p) > w.untilCheck {
		available, err := w.space()
		if err != nil {
			return 0, err
		}
		w.remaining = min(w.remaining, available-packDiskReserve)
		w.untilCheck = packSpaceCheck
	}
	if uint64(len(p)) > w.remaining {
		return 0, errPackSpace
	}
	n, err = w.file.Write(p)
	w.remaining -= uint64(n)
	w.untilCheck -= n
	return n, err
}
