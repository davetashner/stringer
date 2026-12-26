// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/gitcli"
	"github.com/davetashner/stringer/internal/signal"
)

func TestComplexity_JSRejectsControlFlowKeywords(t *testing.T) {
	dir := t.TempDir()
	code := `export function realHandler(items) {
  let total = 0;
  if (items && items.length > 0) {
    for (let i = 0; i < items.length; i++) {
      while (items[i] > 0) {
        switch (items[i]) {
          case 1: total += 1; break;
          case 2: total += 2; break;
          case 3: total += 3; break;
          case 4: total += 4; break;
          case 5: total += 5; break;
          case 6: total += 6; break;
          default: total += 7; break;
        }
        items[i]--;
      }
    }
  }
  return total;
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "handler.ts"), []byte(code), 0o600))

	c := &ComplexityCollector{}
	sigs, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
	require.NoError(t, err)
	for _, s := range sigs {
		assert.NotContains(t, s.Title, "Complex function: if ")
		assert.NotContains(t, s.Title, "Complex function: for ")
		assert.NotContains(t, s.Title, "Complex function: while ")
		assert.NotContains(t, s.Title, "Complex function: switch ")
	}
}

func TestDeadCode_PrivateAndFrameworkAppsNotLibraries(t *testing.T) {
	t.Run("private package.json", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"my-app","private":true}`), 0o600))
		lib, app := manifestKind(dir)
		assert.False(t, lib)
		assert.True(t, app)
	})

	t.Run("sveltekit config", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "svelte.config.js"), []byte("export default {};\n"), 0o600))
		lib, app := manifestKind(dir)
		assert.False(t, lib)
		assert.True(t, app)
	})

	t.Run("vite with index.html", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "vite.config.ts"), []byte("export default {};\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html></html>\n"), 0o600))
		_, app := manifestKind(dir)
		assert.True(t, app)
	})

	t.Run("spring boot application entry point", func(t *testing.T) {
		assert.True(t, isEntryPointPath("src/main/java/com/example/PetClinicApplication.java", false))
	})

	t.Run("skips ambient .d.ts files", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"private":true}`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "types.d.ts"), []byte("export interface AmbientOnly { x: number }\n"), 0o600))
		c := &DeadCodeCollector{}
		sigs, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
		require.NoError(t, err)
		assert.Empty(t, sigs)
	})

	t.Run("skips C# static Extensions classes", func(t *testing.T) {
		lines := []string{
			"namespace Demo;",
			"public static class HostEnvironmentExtensions",
			"{",
			"}",
		}
		assert.True(t, csharpNeverDead("HostEnvironmentExtensions", lines, 1))
	})
}

func TestSecrets_DropsRepeatedSequentialAndNotARealPlaceholders(t *testing.T) {
	secrets := collectSecrets(t, map[string]string{
		"src/routes/events-create.spec.ts":  "const appPassword = 'abcd-efgh-ijkl-mnop';\n",
		"src/routes/sources-reauth.spec.ts": "const appPassword = 'old-old-old-old';\n",
		"tests/e2e/sitter.ts":               "const wifiPassword = 'not-a-real-password';\n",
	}, signal.CollectorOpts{})
	assert.Empty(t, secrets)
}

func TestDuplication_SkipsMultiLineBlockCommentLicenseHeaders(t *testing.T) {
	lines := []string{
		"/*",
		" * Copyright 2026 The Authors",
		" *",
		" * Licensed under the Apache License, Version 2.0",
		" * without warranties or conditions of any kind.",
		" */",
		"package demo;",
		"class Foo {}",
	}
	norm := normalizeType1(lines)
	require.Len(t, norm, 2)
	assert.Equal(t, "package demo;", norm[0].text)
	assert.Equal(t, "class Foo {}", norm[1].text)
}

func TestDocStale_DriftCountsCommitsNotFiles(t *testing.T) {
	// A single commit touching 15 files in internal/api must count as 1 commit,
	// not 15, so it must NOT trigger doc-code-drift when driftMinCommits is 10.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "internal", "api"), 0o750))
	files := make([]string, 15)
	for i := range files {
		files[i] = "internal/api/f" + string(rune('a'+i)) + ".go"
	}
	commits := []gitcli.NumstatCommit{
		{Files: files},
	}
	sigs := detectDocCodeDrift(commits, []string{"docs/api.md"}, dir, 0, 10)
	assert.Empty(t, sigs)
}

func TestLotteryRisk_CollapseSingleMaintainer(t *testing.T) {
	ownership := map[string]*dirOwnership{
		"src/a": {Path: "src/a", TotalLines: 200, Authors: map[string]*authorStats{"Solo": {BlameLines: 200}}},
		"src/b": {Path: "src/b", TotalLines: 300, Authors: map[string]*authorStats{"Solo": {BlameLines: 300}}},
	}
	perDir := []signal.RawSignal{
		{FilePath: "src/a", Kind: "low-lottery-risk"},
		{FilePath: "src/b", Kind: "low-lottery-risk"},
	}
	collapsed, ok := collapseSingleMaintainer(ownership, perDir, nil, historyInfo{})
	require.True(t, ok)
	assert.Equal(t, ".", collapsed.FilePath)
	assert.Contains(t, collapsed.Title, "Single-maintainer repository (lottery risk 1, primary: Solo 100% across 2 directories)")
	assert.Contains(t, collapsed.Tags, "single-maintainer")

	// Multi-author repo must NOT collapse.
	ownership["src/c"] = &dirOwnership{Path: "src/c", TotalLines: 200, Authors: map[string]*authorStats{"Other": {BlameLines: 200}}}
	_, ok = collapseSingleMaintainer(ownership, perDir, nil, historyInfo{})
	assert.False(t, ok)
}
