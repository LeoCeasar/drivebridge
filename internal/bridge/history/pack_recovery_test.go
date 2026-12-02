package history

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/diskusage"
	"github.com/stretchr/testify/require"
)

func packFixture(t *testing.T) (*Repository, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	ctx := context.Background()
	r, err := Open(ctx, Options{
		Dir: filepath.Join(dir, "history"), ProtectionDomain: filepath.Join(dir, "account-domain"),
		ProfileID: model.ProfileID(uuid.NewString()), IdentityHash: "pack-test", GitExecutable: os.Getenv("DRIVEBRIDGE_TEST_GIT"),
	})
	require.NoError(t, err)
	oid, err := r.blob(ctx, strings.NewReader("pack test body"))
	require.NoError(t, err)
	_, err = r.git(ctx, nil, "update-ref", "refs/tags/pack-test", oid)
	require.NoError(t, err)
	return r, oid
}

func TestPackLowSpaceAndCancellationLeaveLooseObjects(t *testing.T) {
	r, oid := packFixture(t)
	loose := filepath.Join(r.gitDir, "objects", oid[:2], oid[2:])
	for _, available := range []uint64{packDiskReserve, packDiskReserve + 8} {
		result, err := r.pack(context.Background(), false, func(string) (diskusage.Info, error) {
			return diskusage.Info{Available: available}, nil
		})
		require.NoError(t, err)
		require.Equal(t, "low_disk_space", result.Deferred)
		require.FileExists(t, loose)
		require.NoDirExists(t, filepath.Join(r.dir, "pack-staging"))
	}
	ctx, cancel := context.WithCancel(context.Background())
	_, err := r.pack(ctx, false, func(string) (diskusage.Info, error) {
		cancel()
		return diskusage.Info{Available: 1 << 30}, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.FileExists(t, loose)
	require.NoDirExists(t, filepath.Join(r.dir, "pack-staging"))
}

func TestPackResumesBeforeIndexAndBeforeLooseCleanup(t *testing.T) {
	ctx := context.Background()
	r, oid := packFixture(t)
	loose := filepath.Join(r.gitDir, "objects", oid[:2], oid[2:])
	looseData, err := os.ReadFile(loose)
	require.NoError(t, err)
	stage, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	pack := filepath.Join(stage, "incoming.pack")
	count, err := r.writePack(ctx, nil, pack, func() (uint64, error) { return 1 << 30, nil })
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	digest, err := r.git(ctx, nil, "index-pack", pack)
	require.NoError(t, err)
	packDir := filepath.Join(r.gitDir, "objects", "pack")
	base := filepath.Join(packDir, "pack-"+strings.TrimSpace(string(digest)))
	require.NoError(t, syncPackFile(pack))
	require.NoError(t, os.Rename(pack, base+".pack"))
	// New history may become reachable before the next maintenance attempt.
	newOID, err := r.blob(ctx, strings.NewReader("saved after interruption"))
	require.NoError(t, err)
	_, err = r.git(ctx, nil, "update-ref", "refs/tags/later-save", newOID)
	require.NoError(t, err)

	result, err := r.Pack(ctx)
	require.NoError(t, err)
	require.True(t, result.Packed)
	require.FileExists(t, base+".idx")
	require.NoFileExists(t, loose)

	// The index and loose copy can coexist after a stop before cleanup.
	require.NoError(t, os.MkdirAll(filepath.Dir(loose), 0700))
	require.NoError(t, os.WriteFile(loose, looseData, 0600))
	result, err = r.Pack(ctx)
	require.NoError(t, err)
	require.False(t, result.Packed)
	require.NoFileExists(t, loose)
	body, err := r.git(ctx, nil, "cat-file", "blob", oid)
	require.NoError(t, err)
	require.Equal(t, "pack test body", string(body))
}

func TestPackKeepsLooseCopiesWhenExistingIndexFailsVerification(t *testing.T) {
	ctx := context.Background()
	r, oid := packFixture(t)
	loose := filepath.Join(r.gitDir, "objects", oid[:2], oid[2:])
	_, err := r.git(ctx, nil, "repack", "-a")
	require.NoError(t, err)
	files, err := filepath.Glob(filepath.Join(r.gitDir, "objects", "pack", "*.idx"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	index, err := os.ReadFile(files[0])
	require.NoError(t, err)
	index[len(index)-1] ^= 0xff
	require.NoError(t, os.Chmod(files[0], 0600))
	require.NoError(t, os.WriteFile(files[0], index, 0600))
	_, err = r.Pack(ctx)
	require.Error(t, err)
	require.FileExists(t, loose)
}
