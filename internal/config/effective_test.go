// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadEffective_OverlaysRepoOverGlobal(t *testing.T) {
	xdgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgDir)

	globalPath := filepath.Join(xdgDir, "stringer", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(globalPath), 0o750))
	globalYAML := `output_format: markdown
max_issues: 25
collectors:
  todos:
    min_confidence: 0.4
    git_depth: 500
  patterns:
    large_file_threshold: 800
`
	require.NoError(t, os.WriteFile(globalPath, []byte(globalYAML), 0o600))

	repoDir := t.TempDir()
	repoYAML := `output_format: json
collectors:
  todos:
    min_confidence: 0.7
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, FileName), []byte(repoYAML), 0o600))

	cfg, err := LoadEffective(repoDir)
	require.NoError(t, err)
	assert.Equal(t, "json", cfg.OutputFormat)
	assert.Equal(t, 25, cfg.MaxIssues)
	assert.InDelta(t, 0.7, cfg.Collectors["todos"].MinConfidence, 1e-9)
	assert.Equal(t, 500, cfg.Collectors["todos"].GitDepth)
	assert.Equal(t, 800, cfg.Collectors["patterns"].LargeFileThreshold)
}

func TestMergeConfigs_NilHandling(t *testing.T) {
	assert.NotNil(t, MergeConfigs(nil, nil))
	b := &Config{OutputFormat: "json", MaxIssues: 10}
	assert.Equal(t, "json", MergeConfigs(b, nil).OutputFormat)
	assert.Equal(t, "json", MergeConfigs(nil, b).OutputFormat)
}
