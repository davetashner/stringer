// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

// Package collectors provides signal extraction modules for stringer.
package collectors

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/davetashner/stringer/internal/collector"
	"github.com/davetashner/stringer/internal/signal"
	"github.com/davetashner/stringer/internal/testable"
)

// maxCommitWalk is the upper bound on commits examined per scan.
// Hardcoded for now since there is no config system yet.
const maxCommitWalk = 1000

// churnWindowDays defines the look-back window for churn analysis.
const churnWindowDays = 90

// churnThreshold is the minimum number of modifications in the window to flag.
const churnThreshold = 10

// staleBranchDays is the minimum inactivity period to consider a branch stale.
const staleBranchDays = 30

// protectedBranches are branch names excluded from stale-branch detection.
var protectedBranches = map[string]bool{
	"main":    true,
	"master":  true,
	"develop": true,
	"HEAD":    true,
}

// revertSubjectPattern matches "Revert "<original message>"" in a subject line.
var revertSubjectPattern = regexp.MustCompile(`(?i)^Revert\s+"(.+)"`)

// revertPrefixPattern matches "revert: <message>" conventional-commit style.
var revertPrefixPattern = regexp.MustCompile(`(?i)^revert:\s*(.+)`)

// revertBodyPattern matches "This reverts commit <hash>" in the commit body.
var revertBodyPattern = regexp.MustCompile(`(?i)This reverts commit ([0-9a-f]{7,40})`)

func init() {
	collector.Register(&GitlogCollector{})
}

// GitlogMetrics holds structured metrics from the git log analysis.
type GitlogMetrics struct {
	FileChurns       []FileChurn
	RevertCount      int
	StaleBranchCount int
}

// FileChurn describes change frequency for a single file.
type FileChurn struct {
	Path        string
	ChangeCount int
	AuthorCount int
}

// gitlogHistory is the outcome of one commit walk over a repository: the
// revert signals found and the per-file change counts and author sets for
// the churn window. It is shared read-only between workspaces of the same
// repository through gitlogHistories.
type gitlogHistory struct {
	reverts     []signal.RawSignal
	fileChanges map[string]int             // repo-root-relative path -> modification count
	fileAuthors map[string]map[string]bool // repo-root-relative path -> set of authors
}

// gitlogHistoryKey identifies one commit walk. Every option that changes
// which commits or files the walk sees is part of the key, so a different
// repository, HEAD, depth or since window always gets its own walk.
type gitlogHistoryKey struct {
	gitRoot string
	head    plumbing.Hash
	depth   int
	since   string
}

// gitlogHistories memoises the most recent commit walk so that a monorepo
// scan walks the repository history once rather than once per workspace.
var gitlogHistories historyMemo[gitlogHistoryKey, *gitlogHistory]

// resetGitlogHistoryCache drops the memoised commit walk. Tests call it to
// force a fresh walk.
func resetGitlogHistoryCache() { gitlogHistories.reset() }

// GitlogCollector examines git history for reverts, high-churn files, and
// stale branches.
type GitlogCollector struct {
	metrics *GitlogMetrics

	// GitOpener is the opener used to access the git repository.
	// If nil, testable.DefaultGitOpener is used.
	GitOpener testable.GitOpener
}

// Name returns the collector name used for registration and filtering.
func (c *GitlogCollector) Name() string { return "gitlog" }

// Collect scans the repository at repoPath for git-level signals.
func (c *GitlogCollector) Collect(ctx context.Context, repoPath string, opts signal.CollectorOpts) ([]signal.RawSignal, error) {
	// Use GitRoot if set (subdirectory scans), otherwise fall back to repoPath.
	gitRoot := repoPath
	if opts.GitRoot != "" {
		gitRoot = opts.GitRoot
	}
	opener := c.GitOpener
	if opener == nil {
		opener = testable.DefaultGitOpener
	}
	repo, err := opener.PlainOpen(gitRoot)
	if err != nil {
		return nil, fmt.Errorf("opening repo: %w", err)
	}

	var signals []signal.RawSignal

	// Reverts and churn data come from a single commit walk, shared across
	// the workspaces of a monorepo scan. The walk is repository-wide, so
	// each workspace keeps only the signals for its own files, with paths
	// relative to the workspace; the caller prefixes them with the
	// workspace path afterwards. Metrics stay repository-wide.
	hist, err := c.loadHistory(ctx, repo, gitRoot, opts)
	if err != nil {
		return nil, fmt.Errorf("walking commits: %w", err)
	}
	generatedAttrs := loadGeneratedGitAttributes(gitRoot)
	scope := newWorkspaceScope(repoPath, gitRoot, opts.WorkspaceMembers)
	reverts := scope.filterSignals(cloneSignals(hist.reverts))
	signals = append(signals, reverts...)
	signals = append(signals, scope.filterSignals(buildChurnSignals(gitRoot, hist.fileChanges, hist.fileAuthors, generatedAttrs))...)

	// Check context before stale-branch scan.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Stale branches are repository-wide: in a monorepo only the first
	// scanned workspace emits them, so they appear once per scan.
	staleBranches, err := c.detectStaleBranches(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("detecting stale branches: %w", err)
	}
	if scope.repoWide() {
		signals = append(signals, staleBranches...)
	}

	// Build metrics from all non-generated files (not just above-threshold).
	var churns []FileChurn
	for path, count := range hist.fileChanges {
		if isChurnGenerated(gitRoot, path, generatedAttrs) {
			continue
		}
		authorCount := len(hist.fileAuthors[path])
		churns = append(churns, FileChurn{
			Path:        path,
			ChangeCount: count,
			AuthorCount: authorCount,
		})
	}
	sort.Slice(churns, func(i, j int) bool {
		return churns[i].Path < churns[j].Path
	})

	c.metrics = &GitlogMetrics{
		FileChurns:       churns,
		RevertCount:      len(hist.reverts),
		StaleBranchCount: len(staleBranches),
	}

	return signals, nil
}

// loadHistory returns the commit history for the repository at gitRoot,
// walking it on the first call for a given (root, HEAD, depth, since) and
// serving every later workspace of the same scan from gitlogHistories.
// Repositories without a resolvable HEAD yield an empty history.
func (c *GitlogCollector) loadHistory(ctx context.Context, repo testable.GitRepository, gitRoot string, opts signal.CollectorOpts) (*gitlogHistory, error) {
	head, err := repo.Head()
	if err != nil {
		// Empty repo or detached HEAD with no commits.
		return &gitlogHistory{}, nil //nolint:nilerr // gracefully handle repos with no commits
	}
	maxWalk := maxCommitWalk
	if opts.GitDepth > 0 {
		maxWalk = opts.GitDepth
	}
	key := gitlogHistoryKey{
		gitRoot: filepath.Clean(gitRoot),
		head:    head.Hash(),
		depth:   maxWalk,
		since:   opts.GitSince,
	}
	return gitlogHistories.load(ctx, key, func(ctx context.Context) (*gitlogHistory, error) {
		return c.walkCommits(ctx, repo, head.Hash(), maxWalk, opts)
	})
}

// walkCommits iterates over the most recent commits from head and returns the
// revert signals and raw file-change/author maps for the churn window.
func (c *GitlogCollector) walkCommits(ctx context.Context, repo testable.GitRepository, from plumbing.Hash, maxWalk int, opts signal.CollectorOpts) (*gitlogHistory, error) {
	logOpts := &git.LogOptions{
		From:  from,
		Order: git.LogOrderCommitterTime,
	}
	if opts.GitSince != "" {
		if since, parseErr := ParseDuration(opts.GitSince); parseErr == nil {
			t := time.Now().Add(-since)
			logOpts.Since = &t
		}
	}

	iter, err := repo.Log(logOpts)
	if err != nil {
		return nil, fmt.Errorf("creating log iterator: %w", err)
	}

	hist := &gitlogHistory{
		fileChanges: make(map[string]int),
		fileAuthors: make(map[string]map[string]bool),
	}
	churnWindow := time.Now().AddDate(0, 0, -churnWindowDays)
	count := 0

	err = iter.ForEach(func(commit *object.Commit) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if count >= maxWalk {
			return errStopIter
		}
		count++

		if opts.ProgressFunc != nil && count%100 == 0 {
			opts.ProgressFunc(fmt.Sprintf("gitlog: examined %d commits", count))
		}

		// --- Revert detection ---
		if sig, ok := detectRevert(commit); ok {
			hist.reverts = append(hist.reverts, sig)
		}

		// --- Churn counting (only within the time window) ---
		if commit.Committer.When.After(churnWindow) {
			files, filesErr := changedFiles(commit)
			if filesErr == nil {
				author := commit.Author.Name
				for _, name := range files {
					hist.fileChanges[name]++
					if hist.fileAuthors[name] == nil {
						hist.fileAuthors[name] = make(map[string]bool)
					}
					hist.fileAuthors[name][author] = true
				}
			}
		}

		return nil
	})
	if err != nil && err != errStopIter {
		// Shallow clones may lack parent objects — degrade gracefully.
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			return hist, nil
		}
		return nil, err
	}

	return hist, nil
}

// cloneSignals returns a copy of signals whose Tags slices are independent
// of the originals, so callers can mutate what they receive from the shared
// history without affecting later workspaces.
func cloneSignals(signals []signal.RawSignal) []signal.RawSignal {
	if signals == nil {
		return nil
	}
	out := make([]signal.RawSignal, len(signals))
	for i, sig := range signals {
		sig.Tags = slices.Clone(sig.Tags)
		out[i] = sig
	}
	return out
}

// errStopIter is a sentinel used to stop the commit iterator after reaching
// the max walk limit.
var errStopIter = fmt.Errorf("stop iteration")

// detectRevert checks if a commit is a revert and returns the corresponding signal.
func detectRevert(commit *object.Commit) (signal.RawSignal, bool) {
	msg := commit.Message
	subject := firstLine(msg)

	var originalSummary string
	var originalHash string

	// Check subject-line patterns.
	if m := revertSubjectPattern.FindStringSubmatch(subject); m != nil {
		originalSummary = m[1]
	} else if m := revertPrefixPattern.FindStringSubmatch(subject); m != nil {
		originalSummary = m[1]
	}

	// Check body for "This reverts commit <hash>".
	if m := revertBodyPattern.FindStringSubmatch(msg); m != nil {
		originalHash = m[1]
	}

	// Must match at least one pattern to be considered a revert.
	if originalSummary == "" && originalHash == "" {
		return signal.RawSignal{}, false
	}

	if originalSummary == "" {
		originalSummary = "commit " + shortHash(originalHash)
	}

	// Gather affected files for the description.
	var filesDesc string
	files, err := changedFiles(commit)
	if err == nil && len(files) > 0 {
		filesDesc = fmt.Sprintf("\nFiles affected: %s", strings.Join(files, ", "))
	}

	desc := fmt.Sprintf("Revert commit: %s\nAuthor: %s",
		commit.Hash.String(), commit.Author.Name)
	if originalHash != "" {
		desc += fmt.Sprintf("\nOriginal commit: %s", originalHash)
	}
	desc += filesDesc

	return signal.RawSignal{
		Source:      "gitlog",
		Kind:        "revert",
		FilePath:    firstFileName(files),
		Line:        0,
		Title:       fmt.Sprintf("Reverted commit: %s", originalSummary),
		Description: desc,
		Author:      commit.Author.Name,
		Timestamp:   commit.Author.When,
		Confidence:  0.7,
		Tags:        []string{"revert", "historical-path"},
	}, true
}

// buildChurnSignals converts per-file modification counts into signals for
// files that exceed the churn threshold, skipping files marked generated in
// .gitattributes or carrying a generated-file header.
func buildChurnSignals(gitRoot string, fileChanges map[string]int, fileAuthors map[string]map[string]bool, generatedAttrs []string) []signal.RawSignal {
	var signals []signal.RawSignal

	for filePath, count := range fileChanges {
		if count < churnThreshold {
			continue
		}
		if isChurnGenerated(gitRoot, filePath, generatedAttrs) {
			continue
		}

		authors := sortedKeys(fileAuthors[filePath])
		confidence := churnConfidence(count)

		signals = append(signals, signal.RawSignal{
			Source:   "gitlog",
			Kind:     "churn",
			FilePath: filePath,
			Line:     0,
			Title:    fmt.Sprintf("High churn: %s (modified %d times in %d days)", filePath, count, churnWindowDays),
			Description: fmt.Sprintf("File modified %d times in the last %d days.\nRecent authors: %s",
				count, churnWindowDays, strings.Join(authors, ", ")),
			Confidence: confidence,
			Tags:       []string{"churn"},
		})
	}

	// Sort by file path for deterministic output.
	sort.Slice(signals, func(i, j int) bool {
		return signals[i].FilePath < signals[j].FilePath
	})

	return signals
}

// churnConfidence scales from 0.4 (10 changes) to 0.8 (30+ changes).
func churnConfidence(count int) float64 {
	if count >= 30 {
		return 0.8
	}
	// Linear interpolation: 10 -> 0.4, 30 -> 0.8
	return 0.4 + 0.4*float64(count-churnThreshold)/float64(30-churnThreshold)
}

// detectStaleBranches returns signals for branches with no recent activity.
func (c *GitlogCollector) detectStaleBranches(ctx context.Context, repo testable.GitRepository) ([]signal.RawSignal, error) {
	refs, err := repo.References()
	if err != nil {
		return nil, fmt.Errorf("listing references: %w", err)
	}

	now := time.Now()
	staleThreshold := now.AddDate(0, 0, -staleBranchDays)
	var signals []signal.RawSignal

	err = refs.ForEach(func(ref *plumbing.Reference) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		// Only consider local branch references.
		if !ref.Name().IsBranch() {
			return nil
		}

		branchName := ref.Name().Short()

		// Skip protected branches.
		if protectedBranches[branchName] {
			return nil
		}

		// Resolve the commit at the tip of this branch.
		commit, commitErr := repo.CommitObject(ref.Hash())
		if commitErr != nil {
			return nil // skip refs that don't resolve to a commit
		}

		lastActivity := commit.Committer.When
		if lastActivity.After(staleThreshold) {
			return nil // branch is active
		}

		daysSinceActivity := int(math.Round(now.Sub(lastActivity).Hours() / 24))
		confidence := staleBranchConfidence(daysSinceActivity)

		signals = append(signals, signal.RawSignal{
			Source:   "gitlog",
			Kind:     "stale-branch",
			FilePath: branchName,
			Line:     0,
			Title:    fmt.Sprintf("Stale branch: %s (last activity %d days ago)", branchName, daysSinceActivity),
			Description: fmt.Sprintf("Last commit by %s: %q\n%d days since last activity.",
				commit.Author.Name, firstLine(commit.Message), daysSinceActivity),
			Author:     commit.Author.Name,
			Timestamp:  lastActivity,
			Confidence: confidence,
			Tags:       []string{"stale-branch"},
		})

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Sort by branch name for deterministic output.
	sort.Slice(signals, func(i, j int) bool {
		return signals[i].FilePath < signals[j].FilePath
	})

	return signals, nil
}

// staleBranchConfidence scales from 0.3 (30 days) to 0.6 (90+ days).
func staleBranchConfidence(daysSinceActivity int) float64 {
	if daysSinceActivity >= 90 {
		return 0.6
	}
	// Linear interpolation: 30 -> 0.3, 90 -> 0.6
	return 0.3 + 0.3*float64(daysSinceActivity-staleBranchDays)/float64(90-staleBranchDays)
}

// changedFiles returns the names of files changed in a commit by comparing
// it to its first parent. For root commits (no parents), it returns an empty
// slice. This avoids the expensive Patch computation needed by Stats().
func changedFiles(commit *object.Commit) ([]string, error) {
	// Root commits have no parent to diff against.
	if commit.NumParents() == 0 {
		return nil, nil
	}

	parent, err := commit.Parent(0)
	if err != nil {
		return nil, err
	}

	parentTree, err := parent.Tree()
	if err != nil {
		return nil, err
	}

	commitTree, err := commit.Tree()
	if err != nil {
		return nil, err
	}

	changes, err := parentTree.Diff(commitTree)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(changes))
	for _, ch := range changes {
		name := ch.To.Name
		if name == "" {
			name = ch.From.Name
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// firstFileName returns the first file name from the slice, or empty string.
func firstFileName(files []string) string {
	if len(files) > 0 {
		return files[0]
	}
	return ""
}

// firstLine returns the first line of a string.
func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx]
	}
	return s
}

// shortHash returns the first 7 characters of a hash string.
func shortHash(hash string) string {
	if len(hash) > 7 {
		return hash[:7]
	}
	return hash
}

// sortedKeys returns the keys of a map[string]bool in sorted order.
func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Metrics returns structured metrics from the git log analysis.
func (c *GitlogCollector) Metrics() any { return c.metrics }

// Compile-time interface checks.
var _ collector.Collector = (*GitlogCollector)(nil)
var _ collector.MetricsProvider = (*GitlogCollector)(nil)
