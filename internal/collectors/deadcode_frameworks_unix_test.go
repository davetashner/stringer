// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

//go:build unix

package collectors

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/signal"
	"github.com/davetashner/stringer/internal/testable"
)

func TestDeadCode_FIFOsNeverOpened(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	mkfifo := func(rel string) string {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, syscall.Mkfifo(full, 0o600))
		return full
	}

	// Regular app entry point and files so the repo is scanned as an app and
	// normal deadcode + reference-only behavior is verified alongside FIFOs.
	writeFile("main.go", "package main\nfunc main() {}\n")
	writeFile("real/lib.ts", "export function usedBySvelte() {}\nexport function neverUsed() {}\n")
	writeFile("real/Live.svelte", "<script>import { usedBySvelte } from './lib';</script>\n")
	writeFile("app/src/hooks.server.ts", "export async function handle() {}\n")
	writeFile("sub/src/hooks.client.ts", "export function handleError() {}\n")

	// Direct FIFOs covering newly supported reference-only files, GDScript,
	// Godot project markers, SvelteKit config, and package.json (root & nested).
	fifoPaths := []string{
		mkfifo("scene.tscn"),
		mkfifo("Component.svelte"),
		mkfifo("player.gd"),
		mkfifo("project.godot"),
		mkfifo("package.json"),
		mkfifo("app/package.json"),
		mkfifo("app/svelte.config.js"),
		mkfifo("target.fifo"),
	}

	// Symlinks resolving inside the repo to a FIFO.
	targetFIFO := filepath.Join(dir, "target.fifo")
	for _, linkRel := range []string{"linked.tscn", "linked.svelte", "sub/package.json"} {
		linkFull := filepath.Join(dir, filepath.FromSlash(linkRel))
		require.NoError(t, os.MkdirAll(filepath.Dir(linkFull), 0o750))
		require.NoError(t, os.Symlink(targetFIFO, linkFull))
		fifoPaths = append(fifoPaths, linkFull)
	}

	// Canonicalize all FIFO targets so OpenFn can catch any open attempt.
	forbidden := make(map[string]bool, len(fifoPaths))
	for _, p := range fifoPaths {
		forbidden[filepath.Clean(p)] = true
		if real, err := filepath.EvalSymlinks(p); err == nil {
			forbidden[filepath.Clean(real)] = true
		}
	}

	origFS := FS
	t.Cleanup(func() { FS = origFS })

	var mu sync.Mutex
	var openedFIFOs []string
	FS = &testable.MockFileSystem{
		OpenFn: func(name string) (*os.File, error) {
			clean := filepath.Clean(name)
			real, err := filepath.EvalSymlinks(name)
			if forbidden[clean] || (err == nil && forbidden[filepath.Clean(real)]) {
				mu.Lock()
				openedFIFOs = append(openedFIFOs, name)
				mu.Unlock()
				return nil, os.ErrInvalid
			}
			return origFS.Open(name)
		},
	}

	type result struct {
		signals []signal.RawSignal
		err     error
	}
	done := make(chan result, 1)
	go func() {
		c := &DeadCodeCollector{}
		sigs, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
		done <- result{signals: sigs, err: err}
	}()

	select {
	case res := <-done:
		require.NoError(t, res.err)
		assert.Empty(t, openedFIFOs, "collector must never open FIFOs or symlinks to FIFOs")
		// Because app/package.json, app/svelte.config.js, and sub/package.json
		// are FIFOs, neither directory has valid SvelteKit context, so hooks
		// exports must be flagged; meanwhile real/Live.svelte keeps usedBySvelte alive.
		assertDead(t, res.signals, []string{"neverUsed", "handle", "handleError"}, []string{"usedBySvelte"})
	case <-time.After(5 * time.Second):
		t.Fatal("DeadCodeCollector.Collect blocked on FIFO")
	}
}
