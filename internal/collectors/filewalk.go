// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/davetashner/stringer/internal/gitcli"
	"github.com/davetashner/stringer/internal/signal"
	"github.com/davetashner/stringer/internal/testable"
)

// ignoredSet holds the gitignored directories and files reported by git for a
// scanned directory. A nil ignoredSet means gitignore filtering is inactive
// (e.g. non-git directory, mock FS, or opts.IncludeIgnored == true).
type ignoredSet struct {
	dirs  map[string]bool
	files map[string]bool
}

func (ig *ignoredSet) isIgnoredDir(relPath string) bool {
	return ig != nil && ig.dirs[relPath]
}

func (ig *ignoredSet) isIgnoredFile(relPath string) bool {
	return ig != nil && ig.files[relPath]
}

// loadIgnoredSet queries git for ignored directories and files under repoPath.
// Returns nil on non-git paths, when FS is mocked, or when opts.IncludeIgnored
// is set.
func loadIgnoredSet(ctx context.Context, repoPath string, opts signal.CollectorOpts) *ignoredSet {
	if opts.IncludeIgnored {
		return nil
	}
	if _, isOS := FS.(testable.OsFileSystem); !isOS {
		return nil
	}
	dirs, files, err := gitcli.ListIgnoredPaths(ctx, repoPath)
	if err != nil {
		slog.Debug("filewalk: not filtering gitignored paths", "path", repoPath, "error", err)
		return nil
	}
	if len(dirs) == 0 && len(files) == 0 {
		return nil
	}
	return &ignoredSet{dirs: dirs, files: files}
}

// walkRepoFiles walks repoPath applying consistent exclude globs, .gitignore
// filtering, symlink-escape protection, include patterns, and context
// cancellation across collectors.
//
// onDir (optional) is invoked for each non-root directory before exclude
// pruning (so callers such as deadcode can spot entry-point directories).
// onFile is invoked for every eligible file with its absolute path, forward-
// slash repo-relative path, and DirEntry.
func walkRepoFiles(
	ctx context.Context,
	repoPath string,
	opts signal.CollectorOpts,
	excludes []string,
	onDir func(relPath string),
	onFile func(absPath, relPath string, d os.DirEntry) error,
) error {
	ignored := loadIgnoredSet(ctx, repoPath, opts)
	w := &repoWalker{
		ctx:      ctx,
		repoPath: repoPath,
		opts:     opts,
		excludes: excludes,
		ignored:  ignored,
		onDir:    onDir,
		onFile:   onFile,
	}
	return FS.WalkDir(repoPath, w.visit)
}

type repoWalker struct {
	ctx      context.Context
	repoPath string
	opts     signal.CollectorOpts
	excludes []string
	ignored  *ignoredSet
	onDir    func(relPath string)
	onFile   func(absPath, relPath string, d os.DirEntry) error
}

func (w *repoWalker) visit(path string, d os.DirEntry, walkErr error) error {
	if walkErr != nil {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	relPath, err := relSlash(w.repoPath, path)
	if err != nil {
		return nil
	}
	if d.IsDir() {
		return w.visitDir(relPath)
	}
	return w.visitFile(path, relPath, d)
}

func (w *repoWalker) visitDir(relPath string) error {
	if w.onDir != nil {
		w.onDir(relPath)
	}
	if shouldExclude(relPath, w.excludes) || w.ignored.isIgnoredDir(relPath) {
		return filepath.SkipDir
	}
	return nil
}

func (w *repoWalker) visitFile(absPath, relPath string, d os.DirEntry) error {
	if shouldExclude(relPath, w.excludes) || w.ignored.isIgnoredFile(relPath) {
		return nil
	}
	if d.Type()&os.ModeSymlink != 0 && isSymlinkOutsideRepo(absPath, w.repoPath) {
		return nil
	}
	if len(w.opts.IncludePatterns) > 0 && !matchesAny(relPath, w.opts.IncludePatterns) {
		return nil
	}
	return w.onFile(absPath, relPath, d)
}
