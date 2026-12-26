// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package bootstrap

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateMCPConfig_ExistingEmptyJSONObject(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".claude"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte("{}\n"), 0o600))

	action, err := GenerateMCPConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "updated", action.Operation)

	data, err := os.ReadFile(filepath.Join(dir, ".mcp.json")) //nolint:gosec // test path
	require.NoError(t, err)
	var cfg mcpConfig
	require.NoError(t, json.Unmarshal(data, &cfg))
	assert.Contains(t, cfg.MCPServers, "stringer")
}
