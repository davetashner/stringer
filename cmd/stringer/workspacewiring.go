// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package main

import (
	"log/slog"
	"path"
	"path/filepath"
	"strings"

	"github.com/davetashner/stringer/internal/signal"
	"github.com/davetashner/stringer/internal/state"
	"github.com/davetashner/stringer/internal/workspace"
)

// workspaceEntry describes a single target to scan. For non-monorepos or when
// workspace detection is disabled, a single entry with empty Name is returned,
// preserving the existing single-directory behavior.
type workspaceEntry struct {
	Name string // workspace name (empty for non-monorepo)
	Path string // absolute path to scan
	Rel  string // relative to monorepo root ("." for single-dir)

	// Members holds the absolute path of every workspace the monorepo
	// declares, the scanned entries first, so that a --workspace filter
	// still lets the root workspace leave member files to their owners.
	// Nil for non-monorepo scans.
	Members []string
}

// workspaceScopedCollectors read repository-wide git history or remote
// metadata and need the workspace layout to emit repo-wide signals once.
var workspaceScopedCollectors = []string{"gitlog", "lotteryrisk", "github"}

// resolveWorkspaces determines the list of workspace entries to scan based on
// auto-detection results and CLI flags. When noWorkspaces is true or no layout
// is detected, it returns a single entry for rootPath.
func resolveWorkspaces(rootPath string, noWorkspaces bool, workspaceFilter string) []workspaceEntry {
	if noWorkspaces {
		return []workspaceEntry{{Path: rootPath, Rel: "."}}
	}

	layout, err := workspace.Detect(rootPath)
	if err != nil {
		slog.Warn("workspace detection failed, scanning root", "error", err)
		return []workspaceEntry{{Path: rootPath, Rel: "."}}
	}
	if layout == nil {
		return []workspaceEntry{{Path: rootPath, Rel: "."}}
	}

	slog.Info("monorepo detected", "kind", layout.Kind, "workspaces", len(layout.Workspaces))

	entries := make([]workspaceEntry, 0, len(layout.Workspaces))
	for _, ws := range layout.Workspaces {
		entries = append(entries, workspaceEntry{
			Name: ws.Name,
			Path: ws.Path,
			Rel:  ws.Rel,
		})
	}

	// Apply --workspace filter if set.
	all := entries
	if workspaceFilter != "" {
		entries = filterWorkspaceEntries(entries, workspaceFilter)
	}

	if len(entries) == 0 {
		slog.Warn("no matching workspaces, falling back to root scan")
		return []workspaceEntry{{Path: rootPath, Rel: "."}}
	}

	members := workspaceMemberPaths(entries, all)
	for i := range entries {
		entries[i].Members = members
	}
	return entries
}

// workspaceMemberPaths lists the absolute path of every workspace in all,
// with the scanned entries first in scan order.
func workspaceMemberPaths(scanned, all []workspaceEntry) []string {
	members := make([]string, 0, len(all))
	seen := make(map[string]bool, len(all))
	for _, list := range [][]workspaceEntry{scanned, all} {
		for _, e := range list {
			if !seen[e.Path] {
				seen[e.Path] = true
				members = append(members, e.Path)
			}
		}
	}
	return members
}

// applyWorkspaceMembers tells the workspace-scoped collectors which
// workspaces the monorepo has, as paths relative to gitRoot, so they emit
// each repository-wide signal once, and excludes the member workspaces
// nested inside ws from every collector's file walk so their files are
// reported by their own workspace only (stringer-nxx.18). Non-monorepo
// entries change nothing.
func applyWorkspaceMembers(cfg *signal.ScanConfig, ws workspaceEntry, gitRoot string) {
	if len(ws.Members) == 0 {
		return
	}
	members := make([]string, 0, len(ws.Members))
	for _, abs := range ws.Members {
		rel, err := filepath.Rel(gitRoot, abs)
		if err != nil {
			continue
		}
		members = append(members, rel)
	}
	if cfg.CollectorOpts == nil {
		cfg.CollectorOpts = make(map[string]signal.CollectorOpts)
	}
	for _, name := range workspaceScopedCollectors {
		co := cfg.CollectorOpts[name]
		co.WorkspaceMembers = members
		cfg.CollectorOpts[name] = co
	}
	cfg.ExcludePatterns = append(cfg.ExcludePatterns, nestedMemberExcludes(ws)...)
}

// nestedMemberExcludes returns one anchored exclude glob ("/<dir>/**",
// relative to ws.Path) per member workspace nested inside ws. A root
// workspace declared as a member (go.work `use .`, a root package.json)
// would otherwise walk the same files its nested members report. The
// patterns are anchored so a member named api does not also hide an
// unrelated internal/api directory. Nothing is returned for a workspace
// with no nested members.
func nestedMemberExcludes(ws workspaceEntry) []string {
	var excludes []string
	for _, abs := range ws.Members {
		rel, err := filepath.Rel(ws.Path, abs)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		excludes = append(excludes, "/"+filepath.ToSlash(rel)+"/**")
	}
	return excludes
}

// filterWorkspaceEntries keeps only entries whose Name matches one of the
// comma-separated names in filter.
func filterWorkspaceEntries(entries []workspaceEntry, filter string) []workspaceEntry {
	want := make(map[string]bool)
	for _, name := range strings.Split(filter, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			want[name] = true
		}
	}

	var result []workspaceEntry
	for _, e := range entries {
		if want[e.Name] {
			result = append(result, e)
		}
	}
	return result
}

// stampWorkspace annotates signals with the workspace name and adjusts
// FilePath to be relative to the monorepo root. FilePath stays
// slash-separated on every OS (ws.Rel comes from filepath.Rel and uses the
// OS separator). When ws.Name is empty (non-monorepo), signals are returned
// unchanged.
func stampWorkspace(ws workspaceEntry, signals []signal.RawSignal) {
	if ws.Name == "" {
		return
	}
	rel := filepath.ToSlash(ws.Rel)
	for i := range signals {
		signals[i].Workspace = ws.Name
		if rel != "." {
			signals[i].FilePath = path.Join(rel, filepath.ToSlash(signals[i].FilePath))
		}
	}
}

// saveDeltaState saves delta state, scoping per-workspace when signals span
// multiple workspaces. For single-workspace or non-monorepo scans, it saves
// to the default location.
func saveDeltaState(absPath string, collectorNames []string, allSignals []signal.RawSignal, workspaces []workspaceEntry) error {
	hasWorkspaces := false
	for _, ws := range workspaces {
		if ws.Name != "" {
			hasWorkspaces = true
			break
		}
	}

	if !hasWorkspaces {
		newState := state.Build(absPath, collectorNames, allSignals)
		if err := state.Save(absPath, newState); err != nil {
			return err
		}
		slog.Info("delta state saved", "hashes", newState.SignalCount)
		return nil
	}

	// Group signals by workspace and save per-workspace state files.
	byWS := make(map[string][]signal.RawSignal)
	for _, sig := range allSignals {
		ws := sig.Workspace
		if ws == "" {
			ws = "_root"
		}
		byWS[ws] = append(byWS[ws], sig)
	}

	for _, ws := range workspaces {
		wsName := ws.Name
		if wsName == "" {
			wsName = "_root"
		}
		wsSigs := byWS[wsName]
		newState := state.Build(absPath, collectorNames, wsSigs)
		if err := state.SaveWorkspace(absPath, wsName, newState); err != nil {
			return err
		}
		slog.Info("delta state saved", "workspace", wsName, "hashes", newState.SignalCount)
	}
	return nil
}

// loadDeltaState loads previous delta state. For monorepo scans, it merges
// the per-workspace state files written by saveDeltaState (falling back to the
// root state file if no per-workspace state exists yet).
func loadDeltaState(absPath string, workspaces []workspaceEntry) (*state.ScanState, error) {
	if !hasNamedWorkspaces(workspaces) {
		return state.Load(absPath)
	}

	var merged *state.ScanState
	seenHash := make(map[string]bool)
	for _, ws := range workspaces {
		wsName := ws.Name
		if wsName == "" {
			wsName = "_root"
		}
		wsState, err := state.LoadWorkspace(absPath, wsName)
		if err != nil {
			return nil, err
		}
		if wsState == nil {
			continue
		}
		if merged == nil {
			cp := *wsState
			cp.SignalHashes = nil
			cp.SignalMetas = nil
			merged = &cp
		}
		for _, h := range wsState.SignalHashes {
			if !seenHash[h] {
				seenHash[h] = true
				merged.SignalHashes = append(merged.SignalHashes, h)
			}
		}
		merged.SignalMetas = append(merged.SignalMetas, wsState.SignalMetas...)
		merged.SignalCount = len(merged.SignalHashes)
	}
	if merged != nil {
		return merged, nil
	}
	return state.Load(absPath)
}

func hasNamedWorkspaces(workspaces []workspaceEntry) bool {
	for _, ws := range workspaces {
		if ws.Name != "" {
			return true
		}
	}
	return false
}

// saveHistory loads existing scan history, appends a new entry from the result,
// and saves it back. For monorepo scans, history is saved per-workspace with
// only that workspace's signals (plus a root aggregate entry so `stringer
// report` can render trends across the whole repo). History is written out of
// repo when <repo>/.stringer/ does not already exist so scanning remains
// read-only.
func saveHistory(absPath string, result *signal.ScanResult, workspaces []workspaceEntry) error {
	if !hasNamedWorkspaces(workspaces) {
		return saveHistoryForWorkspace(absPath, "", result)
	}

	// Save root aggregate history for repo-wide trend reports.
	if err := saveHistoryForWorkspace(absPath, "", result); err != nil {
		return err
	}

	byWS := make(map[string][]signal.RawSignal)
	for _, sig := range result.Signals {
		ws := sig.Workspace
		if ws == "" {
			ws = "_root"
		}
		byWS[ws] = append(byWS[ws], sig)
	}

	for _, ws := range workspaces {
		wsName := ws.Name
		if wsName == "" {
			wsName = "_root"
		}
		wsResult := &signal.ScanResult{
			Signals: byWS[wsName],
			Results: filterCollectorResultsByWorkspace(result.Results, wsName),
		}
		if err := saveHistoryForWorkspace(absPath, wsName, wsResult); err != nil {
			return err
		}
	}
	return nil
}

func filterCollectorResultsByWorkspace(results []signal.CollectorResult, wsName string) []signal.CollectorResult {
	var out []signal.CollectorResult
	for _, cr := range results {
		var wsSigs []signal.RawSignal
		for _, s := range cr.Signals {
			sw := s.Workspace
			if sw == "" {
				sw = "_root"
			}
			if sw == wsName {
				wsSigs = append(wsSigs, s)
			}
		}
		if len(wsSigs) > 0 {
			cp := cr
			cp.Signals = wsSigs
			out = append(out, cp)
		}
	}
	return out
}

// saveHistoryForWorkspace saves a single history entry for a workspace.
func saveHistoryForWorkspace(absPath, workspace string, result *signal.ScanResult) error {
	h, err := state.LoadHistoryAuto(absPath, workspace)
	if err != nil {
		slog.Warn("failed to load scan history, starting fresh", "error", err)
		h = nil
	}

	entry := state.BuildHistoryEntry(absPath, result)
	h = state.AppendEntry(h, entry)

	dst, err := state.SaveHistoryAuto(absPath, workspace, h)
	if err != nil {
		return err
	}
	slog.Info("scan history saved", "entries", len(h.Entries), "path", dst)
	return nil
}

// loadAndInjectHistory loads scan history and injects it into result.Metrics
// so that report sections can access it via the standard metrics pattern.
func loadAndInjectHistory(absPath string, result *signal.ScanResult) {
	h, err := state.LoadHistoryAuto(absPath, "")
	if err != nil {
		slog.Warn("failed to load scan history", "error", err)
		return
	}
	if h == nil {
		return
	}
	if result.Metrics == nil {
		result.Metrics = make(map[string]any)
	}
	result.Metrics["_history"] = h
}
