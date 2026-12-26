// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveAndLoadHistoryAuto_ReadOnlyExternal(t *testing.T) {
	xdgState := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdgState)

	repoDir := t.TempDir()
	h := AppendEntry(nil, HistoryEntry{
		Timestamp:    time.Now().UTC(),
		TotalSignals: 7,
	})

	dst, err := SaveHistoryAuto(repoDir, "", h)
	require.NoError(t, err)
	assert.NotEmpty(t, dst)

	// Target repo must NOT have .stringer/ created.
	_, statErr := os.Stat(filepath.Join(repoDir, ".stringer"))
	assert.True(t, os.IsNotExist(statErr), "SaveHistoryAuto must not create .stringer in uninitialized repo")

	loaded, err := LoadHistoryAuto(repoDir, "")
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.Len(t, loaded.Entries, 1)
	assert.Equal(t, 7, loaded.Entries[0].TotalSignals)
}

func TestSaveAndLoadHistoryAuto_UsesExistingRepoDir(t *testing.T) {
	xdgState := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdgState)

	repoDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, ".stringer"), 0o750))

	h := AppendEntry(nil, HistoryEntry{
		Timestamp:    time.Now().UTC(),
		TotalSignals: 12,
	})

	dst, err := SaveHistoryAuto(repoDir, "pkg-a", h)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(repoDir, ".stringer", "pkg-a", "scan-history.json"), dst)

	loaded, err := LoadHistoryAuto(repoDir, "pkg-a")
	require.NoError(t, err)
	require.NotNil(t, loaded)
	assert.Equal(t, 12, loaded.Entries[0].TotalSignals)
}
