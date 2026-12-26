// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/davetashner/stringer/internal/collector"
	"github.com/davetashner/stringer/internal/gitcli"
	"github.com/davetashner/stringer/internal/signal"
)

// defaultLargeFileThreshold is the default large-file threshold in lines.
// Files exceeding this are flagged. Can be overridden via CollectorOpts.
const defaultLargeFileThreshold = 1500

// minSourceLinesForTestCheck is the minimum number of lines a source file must
// have before we report a missing-test signal. Very small files (stubs, config)
// are typically not worth flagging.
const minSourceLinesForTestCheck = 20

// minSourceFilesForRatio is the minimum number of source files a directory must
// contain before we report a low-test-ratio signal.
const minSourceFilesForRatio = 3

// lowTestRatioThreshold is the minimum fraction of source files in a
// directory that must be covered by a test file (anywhere in the repo).
// Directories below this threshold are flagged.
const lowTestRatioThreshold = 0.1

// missingTestConfidence is the confidence score for missing-test signals.
const missingTestConfidence = 0.3

// e2eCoveredUIConfidence is the reduced confidence for UI components/routes in
// repositories that have a Playwright/Cypress or *.e2e.* suite (issue #506).
const e2eCoveredUIConfidence = 0.15

// lowTestRatioConfidence is the confidence score for low-test-ratio signals.
const lowTestRatioConfidence = 0.4

// sourceExtensions defines the file extensions we consider as "source code"
// for test-detection heuristics.
var sourceExtensions = map[string]bool{
	".go":     true,
	".js":     true,
	".ts":     true,
	".jsx":    true,
	".tsx":    true,
	".svelte": true,
	".vue":    true,
	".py":     true,
	".rb":     true,
	".java":   true,
	".cs":     true,
	".rs":     true,
	".cpp":    true,
	".c":      true,
	".h":      true,
	".hpp":    true,
	".swift":  true,
	".kt":     true,
	".scala":  true,
	".php":    true,
	".ex":     true,
	".exs":    true,
}

func init() {
	collector.Register(&PatternsCollector{})
}

// PatternsMetrics holds structured metrics from the patterns analysis.
type PatternsMetrics struct {
	LargeFiles          int
	DirectoryTestRatios []DirectoryTestRatio
}

// DirectoryTestRatio describes the test coverage ratio for a directory.
//
// Ratio is CoveredFiles / SourceFiles: the fraction of source files in the
// directory that have a matching test file anywhere in the repository (the
// same decision missing-tests makes), so a directory whose tests live in a
// mirrored tree (src/main ↔ src/test, src/ ↔ tests/, <Project> ↔
// <Project>.Tests) is credited for them. TestFiles is the raw number of test
// files physically colocated in the directory and is kept for context.
type DirectoryTestRatio struct {
	Path         string
	SourceFiles  int
	CoveredFiles int
	TestFiles    int
	Ratio        float64
}

// PatternsCollector detects structural code-quality patterns such as
// oversized files, missing tests, and low test-to-source ratios.
type PatternsCollector struct {
	metrics *PatternsMetrics
}

// Name returns the collector name used for registration and filtering.
func (c *PatternsCollector) Name() string { return "patterns" }

// detectTestRoots finds parallel test directories at the repo root.
func detectTestRoots(repoPath string) []string {
	candidates := []string{"tests", "test", "spec", "__tests__", "benches"}
	var roots []string
	for _, dir := range candidates {
		info, err := FS.Stat(filepath.Join(repoPath, dir))
		if err == nil && info.IsDir() {
			roots = append(roots, dir)
		}
	}
	return roots
}

// Collect walks source files in repoPath, detects pattern-based signals, and
// returns them as raw signals.
func (c *PatternsCollector) Collect(ctx context.Context, repoPath string, opts signal.CollectorOpts) ([]signal.RawSignal, error) {
	excludes := mergeExcludes(opts.ExcludePatterns)

	// Detect parallel test directories before the walk.
	testRoots := detectTestRoots(repoPath)

	// Determine large-file threshold (configurable via opts).
	threshold := defaultLargeFileThreshold
	if opts.LargeFileThreshold > 0 {
		threshold = opts.LargeFileThreshold
	}

	// Resolve configurable test-ratio thresholds with defaults.
	testRatioThreshold := opts.TestRatioThreshold
	if testRatioThreshold == 0 {
		testRatioThreshold = lowTestRatioThreshold
	}
	testRatioMinFiles := opts.TestRatioMinFiles
	if testRatioMinFiles == 0 {
		testRatioMinFiles = minSourceFilesForRatio
	}

	var signals []signal.RawSignal
	var fileCount int

	// Track per-directory file counts for test-ratio analysis.
	type dirStats struct {
		sourceFiles  int
		coveredFiles int
		testFiles    int
	}
	dirMap := make(map[string]*dirStats)

	// Source files whose test coverage is resolved once the walk has seen
	// every test file in the repo. Every source file feeds the directory
	// ratio; only those with report set may produce a missing-tests signal.
	type testCandidate struct {
		absPath string
		relPath string
		dir     string
		report  bool
	}
	var pending []testCandidate
	index := newTestIndex()
	hasE2E := hasE2EConfig(repoPath, opts.GitRoot)

	err := walkRepoFiles(ctx, repoPath, opts, excludes, nil, func(path, relPath string, _ os.DirEntry) error {
		if !hasE2E && isE2ETestPath(relPath) {
			hasE2E = true
		}
		// Skip binary files.
		if isBinaryFile(path) {
			return nil
		}

		ext := filepath.Ext(path)
		if !sourceExtensions[ext] {
			return nil
		}

		// Count lines.
		lineCount, countErr := countLines(path)
		if countErr != nil {
			return nil // skip files we can't read
		}

		// C3.1: Large file detection.
		if lineCount > threshold && !isGeneratedFile(path) {
			confidence := largeFileConfidence(lineCount, threshold)
			signals = append(signals, signal.RawSignal{
				Source:      "patterns",
				Kind:        "large-file",
				FilePath:    relPath,
				Line:        0,
				Title:       fmt.Sprintf("Large file: %s (%d lines)", relPath, lineCount),
				Description: fmt.Sprintf("File exceeds %d-line threshold. Consider breaking it into smaller, focused modules.", threshold),
				Confidence:  confidence,
				Tags:        []string{"large-file"},
			})
		}

		// Track directory stats for test-ratio and missing-test analysis.
		dir := filepath.ToSlash(filepath.Dir(relPath))
		if dirMap[dir] == nil {
			dirMap[dir] = &dirStats{}
		}

		// Every walked file feeds the repo-wide test index; add() ignores
		// basenames without a recognised test affix.
		index.add(relPath)

		switch {
		case isTestFile(relPath):
			dirMap[dir].testFiles++
		case isUnderTestRoot(relPath, testRoots), isTestOnlyDir(relPath):
			// Helpers, fixtures and base classes inside a test tree are test
			// support code: neither source to be covered nor test files.
		case isNonSourceForTests(path, relPath, opts.IncludeDemoPaths):
			// Config, data-only classes, and doc/demo trees are neither
			// source nor test for coverage purposes.
		default:
			dirMap[dir].sourceFiles++

			// C3.2/C3.3: the coverage lookup runs after the walk so the
			// index is complete. A missing-tests signal is only reported for
			// files with meaningful size that are not generated.
			pending = append(pending, testCandidate{
				absPath: path,
				relPath: relPath,
				dir:     dir,
				report:  lineCount >= minSourceLinesForTestCheck && !isGeneratedFile(path),
			})
		}

		fileCount++
		if opts.ProgressFunc != nil && fileCount%500 == 0 {
			opts.ProgressFunc(fmt.Sprintf("patterns: scanned %d files", fileCount))
		}

		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("walking repo: %w", err)
	}

	// C3.2: Missing test detection. A source file is covered when any test
	// file anywhere in the repo matches its basename (repo-wide index) or a
	// path-based heuristic finds a counterpart (same dir, parallel test tree,
	// Maven layout, Rust inline tests, ...). The same decision feeds the
	// per-directory ratio so mirrored test trees are credited.
	for _, cand := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if index.covers(filepath.Base(cand.relPath)) ||
			hasTestCounterpart(cand.absPath, cand.relPath, repoPath, testRoots) {
			dirMap[cand.dir].coveredFiles++
			continue
		}
		if !cand.report {
			continue
		}
		signals = append(signals, buildMissingTestSignal(cand.relPath, hasE2E))
	}

	// C3.3: Covered-to-source ratio per directory.
	// Also build metrics from ALL directories (not just below-threshold).
	largeFileCount := 0
	for _, sig := range signals {
		if sig.Kind == "large-file" {
			largeFileCount++
		}
	}

	var dirRatios []DirectoryTestRatio
	for dir, stats := range dirMap {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// Build metrics for every directory with source files,
		// excluding non-source/demo directories.
		if stats.sourceFiles == 0 {
			continue
		}
		ratio := float64(stats.coveredFiles) / float64(stats.sourceFiles)
		if opts.IncludeDemoPaths || !isDemoPath(dir) {
			dirRatios = append(dirRatios, DirectoryTestRatio{
				Path:         dir,
				SourceFiles:  stats.sourceFiles,
				CoveredFiles: stats.coveredFiles,
				TestFiles:    stats.testFiles,
				Ratio:        ratio,
			})
		}

		if stats.sourceFiles < testRatioMinFiles {
			continue
		}

		// Suppress low-test-ratio in demo/example paths by default.
		if !opts.IncludeDemoPaths && isDemoPath(dir) {
			continue
		}

		if ratio < testRatioThreshold {
			signals = append(signals, signal.RawSignal{
				Source:      "patterns",
				Kind:        "low-test-ratio",
				FilePath:    dir,
				Line:        0,
				Title:       fmt.Sprintf("Low test ratio in %s: %d of %d source files have tests", dir, stats.coveredFiles, stats.sourceFiles),
				Description: fmt.Sprintf("Only %.1f%% of source files have a matching test file (anywhere in the repository), below the %.0f%% threshold. Consider adding more tests.", ratio*100, testRatioThreshold*100),
				Confidence:  lowTestRatioConfidence,
				Tags:        []string{"low-test-ratio"},
			})
		}
	}

	sort.Slice(dirRatios, func(i, j int) bool {
		return dirRatios[i].Path < dirRatios[j].Path
	})

	c.metrics = &PatternsMetrics{
		LargeFiles:          largeFileCount,
		DirectoryTestRatios: dirRatios,
	}

	// Enrich signals with timestamps from git log. Signal FilePaths are
	// relative to repoPath, so git runs there.
	enrichTimestamps(ctx, repoPath, signals)

	return signals, nil
}

// countLines counts the number of lines in a file using bufio.Scanner.
func countLines(path string) (int, error) {
	f, err := FS.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close() //nolint:errcheck // read-only file

	count := 0
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		count++
	}
	if err := scanner.Err(); err != nil {
		return count, err
	}
	return count, nil
}

// largeFileConfidence scales confidence from 0.4 (just over threshold) to 0.8
// (at 2x threshold or more).
func largeFileConfidence(lineCount, threshold int) float64 {
	// Linear interpolation from threshold..2*threshold → 0.4..0.8
	ratio := float64(lineCount) / float64(threshold)
	// ratio > 1.0 (since lineCount > threshold)
	// At ratio=1.0 → 0.4, at ratio>=2.0 → 0.8
	confidence := 0.4 + 0.4*(ratio-1.0)
	return math.Min(confidence, 0.8)
}

// Metrics returns structured metrics from the patterns analysis.
func (c *PatternsCollector) Metrics() any { return c.metrics }

// enrichTimestamps sets the Timestamp field on signals that have a zero
// timestamp by querying git for the most recent commit touching that path.
// Results are cached per FilePath within the call so files with many signals
// only invoke git once. Errors are logged and silently skipped.
func enrichTimestamps(ctx context.Context, repoDir string, signals []signal.RawSignal) {
	type cachedTime struct {
		t  time.Time
		ok bool
	}
	cache := make(map[string]cachedTime)
	for i := range signals {
		if !signals[i].Timestamp.IsZero() || signals[i].FilePath == "" {
			continue
		}
		fp := signals[i].FilePath
		if c, found := cache[fp]; found {
			if c.ok {
				signals[i].Timestamp = c.t
			}
			continue
		}
		t, err := gitcli.LastCommitTime(ctx, repoDir, fp)
		if err != nil {
			slog.Debug("enrichTimestamps: git log failed", "path", fp, "error", err)
			cache[fp] = cachedTime{}
			continue
		}
		cache[fp] = cachedTime{t: t, ok: true}
		signals[i].Timestamp = t
	}
}

func buildMissingTestSignal(relPath string, hasE2E bool) signal.RawSignal {
	sig := signal.RawSignal{
		Source:      "patterns",
		Kind:        "missing-tests",
		FilePath:    relPath,
		Line:        0,
		Title:       fmt.Sprintf("No test file found for %s", relPath),
		Description: "No corresponding test file was found using naming heuristics. Consider adding tests.",
		Confidence:  missingTestConfidence,
		Tags:        []string{"missing-tests"},
	}
	if hasE2E && isUIComponentPath(relPath) {
		sig.Confidence = e2eCoveredUIConfidence
		sig.Description = "No unit test file found; repository has an e2e suite that may cover this UI component."
		sig.Tags = append(sig.Tags, "e2e-covered")
	}
	return sig
}

// Compile-time interface checks.
var _ collector.Collector = (*PatternsCollector)(nil)
var _ collector.MetricsProvider = (*PatternsCollector)(nil)
