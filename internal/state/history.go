// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/davetashner/stringer/internal/signal"
	"github.com/davetashner/stringer/internal/testable"
)

// historyFile is the filename for scan history.
const historyFile = "scan-history.json"

// historySchemaVersion is the current history file schema version.
const historySchemaVersion = "1"

// maxHistoryEntries is the FIFO cap for history entries.
const maxHistoryEntries = 100

// HistoryEntry captures summary metrics from a single scan.
type HistoryEntry struct {
	Timestamp       time.Time      `json:"timestamp"`
	GitHead         string         `json:"git_head"`
	TotalSignals    int            `json:"total_signals"`
	CollectorCounts map[string]int `json:"collector_counts"`
	KindCounts      map[string]int `json:"kind_counts"`
}

// ScanHistory stores a time-series of scan summary entries.
type ScanHistory struct {
	Version string         `json:"version"`
	Entries []HistoryEntry `json:"entries"`
}

// LoadHistory reads the scan history file from <repoPath>/.stringer/scan-history.json.
// If the file does not exist, it returns (nil, nil).
func LoadHistory(repoPath string) (*ScanHistory, error) {
	return LoadHistoryWorkspace(repoPath, "")
}

// LoadHistoryWorkspace reads the scan history file for a specific workspace.
// When workspace is empty, it reads from <repoPath>/.stringer/scan-history.json.
// When set, it reads from <repoPath>/.stringer/<workspace>/scan-history.json.
func LoadHistoryWorkspace(repoPath, workspace string) (*ScanHistory, error) {
	path := historyPath(repoPath, workspace)
	data, err := FS.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	var h ScanHistory
	if err := json.Unmarshal(data, &h); err != nil {
		return nil, err
	}
	return &h, nil
}

// SaveHistory writes the scan history to <repoPath>/.stringer/scan-history.json.
// It creates the .stringer directory if it does not exist.
func SaveHistory(repoPath string, h *ScanHistory) error {
	return SaveHistoryWorkspace(repoPath, "", h)
}

// SaveHistoryWorkspace writes the scan history for a specific workspace.
// When workspace is empty, it writes to <repoPath>/.stringer/scan-history.json.
// When set, it writes to <repoPath>/.stringer/<workspace>/scan-history.json.
func SaveHistoryWorkspace(repoPath, workspace string, h *ScanHistory) error {
	dir := stateDirectory(repoPath, workspace)
	if err := FS.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}

	data, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}

	if err := writeFileAtomic(filepath.Join(dir, historyFile), data, 0o644); err != nil {
		return fmt.Errorf("write history file: %w", err)
	}
	return nil
}

// ExternalStateDir returns an out-of-repo directory for ephemeral scan state
// (e.g. scan-history.json) so scanning a fresh repository stays read-only.
// Uses $XDG_STATE_HOME/stringer/<hash>, defaulting to ~/.local/state/stringer/<hash>.
func ExternalStateDir(repoPath string) string {
	abs, err := FS.Abs(repoPath)
	if err != nil {
		abs = repoPath
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	key := hex.EncodeToString(sum[:8])

	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			base = filepath.Join(home, ".local", "state")
		} else {
			base = os.TempDir()
		}
	}
	return filepath.Join(base, "stringer", key)
}

// hasRepoStateDir reports whether <repoPath>/.stringer already exists on disk.
func hasRepoStateDir(repoPath string) bool {
	info, err := FS.Stat(filepath.Join(repoPath, stateDir))
	return err == nil && info.IsDir()
}

// LoadHistoryAuto loads scan history from <repoPath>/.stringer/ when present,
// falling back to the out-of-repo XDG state directory.
func LoadHistoryAuto(repoPath, workspace string) (*ScanHistory, error) {
	if hasRepoStateDir(repoPath) {
		h, err := LoadHistoryWorkspace(repoPath, workspace)
		if err != nil || h != nil {
			return h, err
		}
	}
	dir := externalWorkspaceDir(repoPath, workspace)
	data, err := FS.ReadFile(filepath.Join(dir, historyFile))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var h ScanHistory
	if err := json.Unmarshal(data, &h); err != nil {
		return nil, err
	}
	return &h, nil
}

// SaveHistoryAuto saves scan history into <repoPath>/.stringer/ if that
// directory already exists, or into the out-of-repo XDG state directory
// otherwise so scanning an uninitialized repository leaves no untracked files.
// Returns the full path written.
func SaveHistoryAuto(repoPath, workspace string, h *ScanHistory) (string, error) {
	if hasRepoStateDir(repoPath) {
		if err := SaveHistoryWorkspace(repoPath, workspace, h); err != nil {
			return "", err
		}
		return historyPath(repoPath, workspace), nil
	}
	dir := externalWorkspaceDir(repoPath, workspace)
	if err := FS.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create external state directory: %w", err)
	}
	data, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return "", err
	}
	dst := filepath.Join(dir, historyFile)
	if err := writeFileAtomic(dst, data, 0o644); err != nil {
		return "", fmt.Errorf("write external history file: %w", err)
	}
	return dst, nil
}

func externalWorkspaceDir(repoPath, workspace string) string {
	base := ExternalStateDir(repoPath)
	if workspace == "" {
		return base
	}
	return filepath.Join(base, workspace)
}

// writeFileAtomic writes data atomically via temp file + rename when using the
// real OS filesystem, falling back to FS.WriteFile for mock filesystems.
func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	if _, isOS := FS.(testable.OsFileSystem); !isOS {
		return FS.WriteFile(dst, data, perm)
	}
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".stringer-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName) //nolint:gosec // temp file created above
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName) //nolint:gosec // temp file created above
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName) //nolint:gosec // temp file created above
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil { //nolint:gosec // atomic replace
		_ = os.Remove(tmpName) //nolint:gosec // temp file created above
		return err
	}
	return nil
}

// AppendEntry adds an entry to the history and enforces the FIFO cap.
func AppendEntry(h *ScanHistory, entry HistoryEntry) *ScanHistory {
	if h == nil {
		h = &ScanHistory{Version: historySchemaVersion}
	}
	h.Version = historySchemaVersion
	h.Entries = append(h.Entries, entry)
	if len(h.Entries) > maxHistoryEntries {
		h.Entries = h.Entries[len(h.Entries)-maxHistoryEntries:]
	}
	return h
}

// BuildHistoryEntry creates a HistoryEntry from a scan result.
func BuildHistoryEntry(repoPath string, result *signal.ScanResult) HistoryEntry {
	collectorCounts := make(map[string]int)
	for _, cr := range result.Results {
		collectorCounts[cr.Collector] = len(cr.Signals)
	}

	kindCounts := make(map[string]int)
	for _, sig := range result.Signals {
		kindCounts[sig.Kind]++
	}

	return HistoryEntry{
		Timestamp:       time.Now().UTC(),
		GitHead:         resolveHead(repoPath),
		TotalSignals:    len(result.Signals),
		CollectorCounts: collectorCounts,
		KindCounts:      kindCounts,
	}
}

// historyPath returns the full path to the history file for a workspace.
func historyPath(repoPath, workspace string) string {
	return filepath.Join(stateDirectory(repoPath, workspace), historyFile)
}

// SortedKeys returns the sorted keys from a map[string]int.
func SortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
