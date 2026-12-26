// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePnpmLockDeps_V9MultiDocAndWorkspaceImporter(t *testing.T) {
	lock := `---
lockfileVersion: '9.0'
importers:
  .:
    packageManagerDependencies:
      pnpm:
        specifier: 12.4.1
        version: 12.4.1
packages:
  '@pnpm/exe@12.4.1':
    resolution: {integrity: sha512-abc}
---
lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      '@sveltejs/adapter-node':
        specifier: ^6.0.0
        version: 6.0.0
    devDependencies:
      vite:
        specifier: ^8.3.0
        version: 8.3.4(lightningcss@1.0.0)
  packages/server:
    dependencies:
      zod:
        specifier: ^3.23.0
        version: 3.24.1
      '@trpc/client':
        specifier: workspace:*
        version: link:../client
    devDependencies:
      vitest:
        specifier: ^4.1.8
        version: 4.1.11(@types/node@24.0.0)
packages:
  '@sveltejs/adapter-node@6.0.0':
    resolution: {integrity: sha512-x}
  vite@8.3.4:
    resolution: {integrity: sha512-y}
  zod@3.24.1:
    resolution: {integrity: sha512-z}
`
	// Root scan extracts packages with dev/prod reachability.
	all, err := parsePnpmLockDeps([]byte(lock), "")
	require.NoError(t, err)
	byName := map[string]PackageQuery{}
	for _, q := range all {
		byName[q.Name] = q
	}
	assert.Equal(t, "8.3.4", byName["vite"].Version)
	assert.True(t, byName["vite"].Dev)
	assert.False(t, byName["vite"].IsRange)
	assert.Equal(t, "6.0.0", byName["@sveltejs/adapter-node"].Version)
	assert.False(t, byName["@sveltejs/adapter-node"].Dev)

	// Workspace importer extracts only that workspace's non-workspace deps.
	ws, err := parsePnpmLockDeps([]byte(lock), "packages/server")
	require.NoError(t, err)
	require.Len(t, ws, 2)
	wsMap := map[string]PackageQuery{}
	for _, q := range ws {
		wsMap[q.Name] = q
	}
	assert.Equal(t, "3.24.1", wsMap["zod"].Version)
	assert.False(t, wsMap["zod"].Dev)
	assert.Equal(t, "4.1.11", wsMap["vitest"].Version)
	assert.True(t, wsMap["vitest"].Dev)
}

func TestParseYarnLockDeps_ClassicAndBerry(t *testing.T) {
	classic := `# yarn lockfile v1

"@babel/core@^7.0.0", "@babel/core@^7.20.0":
  version "7.24.5"
  resolved "https://registry.yarnpkg.com/@babel/core/-/core-7.24.5.tgz"

lodash@^4.17.20:
  version "4.17.21"
`
	qs, err := parseYarnLockDeps([]byte(classic))
	require.NoError(t, err)
	require.Len(t, qs, 2)
	m := map[string]string{}
	for _, q := range qs {
		m[q.Name] = q.Version
		assert.False(t, q.IsRange)
	}
	assert.Equal(t, "7.24.5", m["@babel/core"])
	assert.Equal(t, "4.17.21", m["lodash"])

	berry := `__metadata:
  version: 8

"@sveltejs/kit@npm:^2.0.0":
  version: 2.8.1
  resolution: "@sveltejs/kit@npm:2.8.1"

"my-ws@workspace:packages/app":
  version: 0.0.0-use.local
`
	bqs, err := parseYarnLockDeps([]byte(berry))
	require.NoError(t, err)
	require.Len(t, bqs, 1)
	assert.Equal(t, "@sveltejs/kit", bqs[0].Name)
	assert.Equal(t, "2.8.1", bqs[0].Version)
}

func TestParseNpmQueriesWithRoot_PrefersPnpmAndYarnOverPackageJSON(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"dependencies":{"vite":"^8.3.0"}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\npackages:\n  vite@8.3.4:\n    resolution: {}\n"), 0o600))

	file, qs := parseNpmQueriesWithRoot(dir, "")
	assert.Equal(t, "pnpm-lock.yaml", file)
	require.Len(t, qs, 1)
	assert.Equal(t, "8.3.4", qs[0].Version)
	assert.False(t, qs[0].IsRange)

	// Workspace falls back to monorepo root pnpm-lock.yaml importer.
	root := t.TempDir()
	wsDir := filepath.Join(root, "packages", "web")
	require.NoError(t, os.MkdirAll(wsDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, "package.json"), []byte(`{"dependencies":{"vite":"^8.3.0"}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\nimporters:\n  packages/web:\n    dependencies:\n      vite:\n        specifier: ^8.3.0\n        version: 8.3.4\n"), 0o600))

	file, qs = parseNpmQueriesWithRoot(wsDir, root)
	assert.Equal(t, "package.json", file)
	require.Len(t, qs, 1)
	assert.Equal(t, "8.3.4", qs[0].Version)
	assert.False(t, qs[0].IsRange)
}
