// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/signal"
)

func initGitRepoForWalk(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...) //nolint:gosec // test helper
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
	}
	run("init")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("build/\n.svelte-kit/\n*.ignored.js\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "app.js"), []byte("// TODO: real work\n"), 0o600))
	run("add", ".")
	run("commit", "-m", "initial")

	// Create gitignored build output and ignored file (untracked).
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "build", "chunks"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build", "chunks", "bundle.js"), []byte("// TODO: build artifact\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".svelte-kit", "output"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".svelte-kit", "output", "server.js"), []byte("// TODO: sveltekit artifact\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "scratch.ignored.js"), []byte("// TODO: ignored file\n"), 0o600))

	// Create an untracked, non-ignored WIP file: should still be walked!
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "wip.js"), []byte("// TODO: work in progress\n"), 0o600))

	return dir
}

func TestWalkRepoFiles_SkipsGitignoredByDefault(t *testing.T) {
	dir := initGitRepoForWalk(t)

	var seen []string
	err := walkRepoFiles(context.Background(), dir, signal.CollectorOpts{}, defaultExcludePatterns, nil, func(_, relPath string, _ os.DirEntry) error {
		seen = append(seen, relPath)
		return nil
	})
	require.NoError(t, err)

	assert.Contains(t, seen, "src/app.js")
	assert.Contains(t, seen, "src/wip.js")
	assert.NotContains(t, seen, "build/chunks/bundle.js")
	assert.NotContains(t, seen, ".svelte-kit/output/server.js")
	assert.NotContains(t, seen, "scratch.ignored.js")
}

func TestWalkRepoFiles_IncludeIgnoredOptOut(t *testing.T) {
	dir := initGitRepoForWalk(t)

	var seen []string
	opts := signal.CollectorOpts{IncludeIgnored: true}
	err := walkRepoFiles(context.Background(), dir, opts, defaultExcludePatterns, nil, func(_, relPath string, _ os.DirEntry) error {
		seen = append(seen, relPath)
		return nil
	})
	require.NoError(t, err)

	assert.Contains(t, seen, "src/app.js")
	assert.Contains(t, seen, "build/chunks/bundle.js")
	assert.Contains(t, seen, ".svelte-kit/output/server.js")
	assert.Contains(t, seen, "scratch.ignored.js")
}

func TestDefaultExcludePatterns_SkipsGenFiles(t *testing.T) {
	assert.True(t, shouldExclude("frontend/src/client/params.gen.ts", defaultExcludePatterns))
	assert.True(t, shouldExclude("src/routeTree.gen.ts", defaultExcludePatterns))
	assert.False(t, shouldExclude("src/generator.ts", defaultExcludePatterns))
}

func TestEnrichTimestamps_CachesPerFile(t *testing.T) {
	dir := initGitRepoForWalk(t)
	sigs := []signal.RawSignal{
		{FilePath: "src/app.js", Title: "one"},
		{FilePath: "src/app.js", Title: "two"},
		{FilePath: "src/nonexistent.js", Title: "missing"},
	}
	enrichTimestamps(context.Background(), dir, sigs)
	assert.False(t, sigs[0].Timestamp.IsZero())
	assert.Equal(t, sigs[0].Timestamp, sigs[1].Timestamp)
	assert.True(t, sigs[2].Timestamp.IsZero())
}
