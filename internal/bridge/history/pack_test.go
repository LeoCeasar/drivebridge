package history_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/stretchr/testify/require"
)

func TestPackPreservesHistoryAndDisconnectedRollback(t *testing.T) {
	ctx := context.Background()
	s, opts, entry := fixture(t)
	r, err := history.Open(ctx, opts)
	require.NoError(t, err)
	gitDir := filepath.Join(opts.Dir, "history.git")
	git := opts.GitExecutable
	if git == "" {
		git = "git"
	}
	runGit := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command(git, append([]string{"--git-dir=" + gitDir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return strings.TrimSpace(string(out))
	}
	rollbackBlob := runGit("rollback only", "hash-object", "-w", "--stdin")
	tree := runGit("100644 blob "+rollbackBlob+"\trollback.txt\n", "mktree")
	rollback := runGit("", "commit-tree", tree, "-m", "Rollback snapshot")
	dangling := runGit("unreferenced object", "hash-object", "-w", "--stdin")
	name := filepath.Join(opts.Dir, "active.json")
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	var catalogue map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &catalogue))
	var backup map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(catalogue["upgrade_backup"], &backup))
	backup["Heads"], err = json.Marshal([]map[string]string{{"Git": "history.git", "Head": rollback}})
	require.NoError(t, err)
	catalogue["upgrade_backup"], err = json.Marshal(backup)
	require.NoError(t, err)
	catalogue["upgrade_backups"] = json.RawMessage(`["history.git"]`)
	before, err := json.Marshal(catalogue)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(name, before, 0600))

	for _, content := range []string{"first version", "second version"} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(content))
		require.NoError(t, err)
	}
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	page, err := r.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, page.Versions, 2)
	require.NoError(t, r.Pin(ctx, page.Versions[1].ID, true))
	loose := func(oid string) string { return filepath.Join(gitDir, "objects", oid[:2], oid[2:]) }
	objectsBefore := runGit("", "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
	result, err := r.Pack(ctx)
	require.NoError(t, err)
	require.True(t, result.Packed)
	require.NoFileExists(t, loose(rollbackBlob))
	require.FileExists(t, loose(dangling))
	require.Equal(t, "rollback only", runGit("", "show", rollback+":rollback.txt"))
	require.Equal(t, objectsBefore, runGit("", "cat-file", "--batch-all-objects", "--batch-check=%(objectname)"))
	after, err := os.ReadFile(name)
	require.NoError(t, err)
	require.Equal(t, before, after)
	for i, want := range []string{"second version", "first version"} {
		body, err := r.Read(ctx, page.Versions[i].ID, "local")
		require.NoError(t, err)
		require.Equal(t, want, string(body))
	}
	result, err = r.Pack(ctx)
	require.NoError(t, err)
	require.False(t, result.Packed)
	require.FileExists(t, loose(dangling))
}
