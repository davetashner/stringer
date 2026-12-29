// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/signal"
)

func TestParseGitHubWorkflow_QueriesAndUnpinned(t *testing.T) {
	wf := `name: CI
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
      - uses: actions/download-artifact@v4.1.0
      - uses: github/codeql-action/init@v3.25.0
      - uses: "tj-actions/changed-files@v45"
      - uses: third-party/evil-action@main
      - uses: another/action@master
      - uses: actions/setup-node@main
      - uses: ./local/action
      - uses: docker://alpine:3.20
      - uses: owner/dynamic@${{ inputs.ref }}
      - uses: sha-only/action@0123456789abcdef0123456789abcdef01234567
      - uses: third-party/evil-action@main
`
	queries, statics := parseGitHubWorkflow(".github/workflows/ci.yml", []byte(wf))

	byName := make(map[string]PackageQuery)
	for _, gq := range queries {
		assert.Equal(t, ".github/workflows/ci.yml", gq.filePath)
		assert.Equal(t, "GitHub Actions", gq.query.Ecosystem)
		byName[gq.query.Name] = gq.query
	}
	assert.Equal(t, "7.0.1", byName["actions/checkout"].Version)
	assert.Equal(t, "4.1.0", byName["actions/download-artifact"].Version)
	assert.Equal(t, "3.25.0", byName["github/codeql-action"].Version)
	assert.Equal(t, "45", byName["tj-actions/changed-files"].Version)
	assert.NotContains(t, byName, "third-party/evil-action")
	assert.NotContains(t, byName, "sha-only/action")

	// Only third-party mutable branch refs should be flagged (deduplicated per workflow).
	require.Len(t, statics, 2)
	assert.Equal(t, "unpinned-action", statics[0].Kind)
	assert.Equal(t, ".github/workflows/ci.yml", statics[0].FilePath)
	assert.Equal(t, 11, statics[0].Line)
	assert.Contains(t, statics[0].Title, "third-party/evil-action@main")
	assert.InDelta(t, 0.65, statics[0].Confidence, 0.001)
	assert.Contains(t, statics[0].Tags, "github-actions")

	assert.Equal(t, "unpinned-action", statics[1].Kind)
	assert.Equal(t, 12, statics[1].Line)
	assert.Contains(t, statics[1].Title, "another/action@master")
}

func TestOSVGitHubActionAffected(t *testing.T) {
	downloadArtifactVuln := &osvVulnerability{
		ID: "GHSA-cxww-7g56-2vh6",
		Affected: []osvAffected{{
			Package: osvPackage{Name: "actions/download-artifact", Ecosystem: "GitHub Actions"},
			Ranges: []osvRange{{
				Type: "ECOSYSTEM",
				Events: []osvEvent{
					{Introduced: "4.0.0"},
					{Fixed: "4.1.3"},
				},
			}},
		}},
	}

	changedFilesVuln := &osvVulnerability{
		ID: "GHSA-mrrh-fwg8-r2c3",
		Affected: []osvAffected{{
			Package: osvPackage{Name: "tj-actions/changed-files", Ecosystem: "GitHub Actions"},
			Ranges: []osvRange{{
				Type: "ECOSYSTEM",
				Events: []osvEvent{
					{Introduced: "0"},
					{Fixed: "46.0.1"},
				},
			}},
		}},
	}

	// Exact version inside [4.0.0, 4.1.3) -> affected.
	assert.True(t, osvGitHubActionAffected(downloadArtifactVuln, "actions/download-artifact", "4.1.0"))
	assert.True(t, osvGitHubActionAffected(downloadArtifactVuln, "actions/download-artifact", "v4.0.0"))
	// Fixed or newer -> not affected.
	assert.False(t, osvGitHubActionAffected(downloadArtifactVuln, "actions/download-artifact", "4.1.3"))
	assert.False(t, osvGitHubActionAffected(downloadArtifactVuln, "actions/download-artifact", "8.0.2"))
	// Floating major tag v4 floats past 4.1.3 -> not affected.
	assert.False(t, osvGitHubActionAffected(downloadArtifactVuln, "actions/download-artifact", "4"))

	// Floating major tag v45 has no 45.x fix (fixed in 46.0.1) -> affected!
	assert.True(t, osvGitHubActionAffected(changedFilesVuln, "tj-actions/changed-files", "45"))
	assert.True(t, osvGitHubActionAffected(changedFilesVuln, "tj-actions/changed-files", "45.0.7"))
	assert.False(t, osvGitHubActionAffected(changedFilesVuln, "tj-actions/changed-files", "46.0.1"))
	assert.False(t, osvGitHubActionAffected(changedFilesVuln, "tj-actions/changed-files", "46"))

	// Multi-branch GHSA with open-ended EOL branch capped by database_specific
	// last_known_affected_version_range ("< 3.0.0"), modeled on GHSA-vqf5-2xx6-9wfm.
	codeqlVuln := &osvVulnerability{
		ID: "GHSA-vqf5-2xx6-9wfm",
		Affected: []osvAffected{
			{
				Package: osvPackage{Name: "github/codeql-action", Ecosystem: "GitHub Actions"},
				Ranges: []osvRange{{
					Type:   "ECOSYSTEM",
					Events: []osvEvent{{Introduced: "3.26.11"}, {Fixed: "3.28.3"}},
				}},
			},
			{
				Package: osvPackage{Name: "github/codeql-action", Ecosystem: "GitHub Actions"},
				Ranges: []osvRange{{
					Type:   "ECOSYSTEM",
					Events: []osvEvent{{Introduced: "2.26.11"}},
				}},
				DatabaseSpecific: &osvDatabaseSpecific{
					LastKnownAffectedVersionRange: "< 3.0.0",
				},
			},
		},
	}
	assert.True(t, osvGitHubActionAffected(codeqlVuln, "github/codeql-action", "2.27.0"))
	assert.True(t, osvGitHubActionAffected(codeqlVuln, "github/codeql-action", "2"))
	assert.True(t, osvGitHubActionAffected(codeqlVuln, "github/codeql-action", "3.27.0"))
	assert.False(t, osvGitHubActionAffected(codeqlVuln, "github/codeql-action", "3"))
	assert.False(t, osvGitHubActionAffected(codeqlVuln, "github/codeql-action", "3.28.3"))
	assert.False(t, osvGitHubActionAffected(codeqlVuln, "github/codeql-action", "4.0.0"))
}

func TestVulnCollector_GitHubActions_OnlineAndOffline(t *testing.T) {
	dir := t.TempDir()
	wfDir := filepath.Join(dir, ".github", "workflows")
	require.NoError(t, os.MkdirAll(wfDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(wfDir, "release.yml"), []byte(`name: Release
jobs:
  release:
    steps:
      - uses: actions/download-artifact@v4.1.0
      - uses: sketchy/tool@main
`), 0o600))

	t.Run("online combines OSV and static signals", func(t *testing.T) {
		c := &VulnCollector{osv: &mockOSVClient{
			results: []VulnDetail{{
				ID:           "GHSA-cxww-7g56-2vh6",
				Aliases:      []string{"CVE-2024-42471"},
				Summary:      "Arbitrary File Write via artifact extraction",
				Ecosystem:    "GitHub Actions",
				PackageName:  "actions/download-artifact",
				Version:      "4.1.0",
				FixedVersion: "4.1.3",
				Severity:     "CVSS:3.1/AV:N/AC:L/PR:N/UI:R/S:U/C:N/I:H/A:N",
			}},
		}}

		sigs, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
		require.NoError(t, err)
		require.Len(t, sigs, 2)

		assert.Equal(t, "vulnerable-dependency", sigs[0].Kind)
		assert.Equal(t, ".github/workflows/release.yml", sigs[0].FilePath)
		assert.Contains(t, sigs[0].Tags, "github-actions")

		assert.Equal(t, "unpinned-action", sigs[1].Kind)
		assert.Equal(t, ".github/workflows/release.yml", sigs[1].FilePath)
		assert.Contains(t, sigs[1].Title, "sketchy/tool@main")
	})

	t.Run("offline still emits static unpinned signal", func(t *testing.T) {
		c := &VulnCollector{osv: &mockOSVClient{err: errors.New("network unreachable")}}
		sigs, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
		require.NoError(t, err)
		require.Len(t, sigs, 1)
		assert.Equal(t, "unpinned-action", sigs[0].Kind)

		m, ok := c.Metrics().(*VulnMetrics)
		require.True(t, ok)
		assert.True(t, m.Unavailable)
		assert.Equal(t, 1, m.TotalVulns)
	})
}
