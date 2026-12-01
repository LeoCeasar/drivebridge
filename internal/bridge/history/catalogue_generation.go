package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/rclone/rclone/internal/bridge/platform"
)

func (r *Repository) checkGitVerificationConfig(ctx context.Context) error {
	raw, err := r.git(ctx, nil, "config", "--local", "--no-includes", "--null", "--list")
	if err != nil {
		return err
	}
	for _, item := range strings.Split(string(raw), "\x00") {
		key, _, _ := strings.Cut(item, "\n")
		key = strings.ToLower(key)
		if strings.HasPrefix(key, "include.") || strings.HasPrefix(key, "includeif.") ||
			strings.HasPrefix(key, "fsck.") || key == "extensions.partialclone" ||
			strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".promisor") {
			return ErrIntegrity
		}
	}
	return nil
}

// catalogueGeneration binds a checkpoint to the private Git store, including
// unreachable objects and packfiles, without reading object bodies. Git's
// managed writes replace immutable objects or refs. File change timestamps
// also invalidate receipts after in-place storage damage.
func (r *Repository) catalogueGeneration(ctx context.Context) (string, error) {
	if err := platform.CheckNoSymlinks(r.gitDir); err != nil {
		return "", err
	}
	digest := sha256.New()
	err := filepath.WalkDir(r.gitDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		name, err := filepath.Rel(r.gitDir, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		switch name {
		case "commondir", "shallow", "objects/info/alternates", "objects/info/http-alternates":
			return ErrIntegrity
		}
		if strings.HasPrefix(name, "objects/pack/") && strings.HasSuffix(name, ".promisor") {
			return ErrIntegrity
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return addGitGeneration(digest, name, path, info)
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func addGitGeneration(digest hash.Hash, name, path string, info fs.FileInfo) error {
	if !info.IsDir() && !info.Mode().IsRegular() {
		return ErrIntegrity
	}
	fmt.Fprintf(digest, "%q %d %d %d ", name, info.Mode(), info.Size(), info.ModTime().UnixNano())
	return addFileIdentity(digest, path, info)
}
