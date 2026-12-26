// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

// pnpmLockDoc represents the subset of a pnpm-lock.yaml document (v6 or v9)
// needed to extract resolved package versions. pnpm v9+ may emit multiple YAML
// documents (e.g. packageManagerDependencies followed by importers/packages).
type pnpmLockDoc struct {
	Importers map[string]pnpmImporter `yaml:"importers"`
	Packages  map[string]pnpmPackage  `yaml:"packages"`
}

type pnpmImporter struct {
	Dependencies    map[string]pnpmDepSpec `yaml:"dependencies"`
	DevDependencies map[string]pnpmDepSpec `yaml:"devDependencies"`
}

type pnpmDepSpec struct {
	Version string `yaml:"version"`
}

type pnpmPackage struct {
	Dev bool `yaml:"dev"`
}

// parsePnpmLockDeps parses a pnpm-lock.yaml (v6 or v9, single- or multi-doc)
// and returns exact PackageQuery entries for OSV lookup.
//
// When importerPath is non-empty (e.g. "packages/server" in a monorepo), only
// that importer's resolved dependencies are returned so each workspace reports
// its own dependencies without duplicating the entire monorepo lockfile.
// When importerPath is empty (root scan), all resolved registry packages in
// `packages:` (plus root importer dev/prod reachability) are returned.
func parsePnpmLockDeps(data []byte, importerPath string) ([]PackageQuery, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var docs []pnpmLockDoc
	for {
		var doc pnpmLockDoc
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}

	if importerPath != "" {
		return extractPnpmImporter(docs, importerPath), nil
	}
	return extractPnpmAllPackages(docs), nil
}

func extractPnpmImporter(docs []pnpmLockDoc, importerPath string) []PackageQuery {
	seen := make(map[string]int)
	var queries []PackageQuery
	for _, doc := range docs {
		imp, ok := doc.Importers[importerPath]
		if !ok {
			continue
		}
		queries = appendPnpmDepMap(queries, seen, imp.Dependencies, false)
		queries = appendPnpmDepMap(queries, seen, imp.DevDependencies, true)
	}
	return queries
}

func appendPnpmDepMap(queries []PackageQuery, seen map[string]int, deps map[string]pnpmDepSpec, isDev bool) []PackageQuery {
	for name, spec := range deps {
		v := cleanPnpmVersion(spec.Version)
		if name == "" || v == "" {
			continue
		}
		queries = appendLockQuery(queries, seen, name, v, isDev)
	}
	return queries
}

func extractPnpmAllPackages(docs []pnpmLockDoc) []PackageQuery {
	// Track which packages appear in root prod dependencies so dev flags on
	// direct deps are accurate even in pnpm v9 (which omits per-package `dev:`).
	prodDirect := make(map[string]bool)
	devDirect := make(map[string]bool)
	for _, doc := range docs {
		if root, ok := doc.Importers["."]; ok {
			for name := range root.Dependencies {
				prodDirect[name] = true
			}
			for name := range root.DevDependencies {
				devDirect[name] = true
			}
		}
	}

	seen := make(map[string]int)
	var queries []PackageQuery
	for _, doc := range docs {
		for rawKey, pkg := range doc.Packages {
			name, version := parsePnpmPackageKey(rawKey)
			if name == "" || version == "" {
				continue
			}
			isDev := pkg.Dev || (devDirect[name] && !prodDirect[name])
			queries = appendLockQuery(queries, seen, name, version, isDev)
		}
	}
	return queries
}

// cleanPnpmVersion strips peer-dependency suffixes ("8.3.4(react@19.0.0)") and
// rejects local workspace/file/URL references.
func cleanPnpmVersion(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || strings.HasPrefix(v, "link:") || strings.HasPrefix(v, "file:") ||
		strings.HasPrefix(v, "workspace:") || strings.Contains(v, "://") {
		return ""
	}
	if idx := strings.IndexByte(v, '('); idx >= 0 {
		v = v[:idx]
	}
	if idx := strings.IndexByte(v, '_'); idx >= 0 {
		v = v[:idx]
	}
	return strings.TrimSpace(v)
}

// parsePnpmPackageKey splits a pnpm packages map key into (name, version).
// Supports v9 ("@scope/pkg@1.2.3(peer@1.0)", "vite@8.3.4") and v6
// ("/@scope/pkg@1.2.3", "/vite/8.3.4").
func parsePnpmPackageKey(raw string) (string, string) {
	k := trimPnpmPackageKey(raw)
	if k == "" {
		return "", ""
	}
	searchFrom := npmScopeEnd(k)
	if name, ver := splitPnpmKeySep(k, searchFrom, '@'); name != "" {
		return name, ver
	}
	return splitPnpmKeySep(k, searchFrom, '/')
}

func trimPnpmPackageKey(raw string) string {
	k := strings.TrimPrefix(strings.TrimSpace(raw), "/")
	if k == "" || strings.HasPrefix(k, "file:") || strings.HasPrefix(k, "link:") || strings.Contains(k, "://") {
		return ""
	}
	if idx := strings.IndexByte(k, '('); idx >= 0 {
		k = k[:idx]
	}
	// Strip pnpm v6 peer hash suffix "_..."
	if idx := strings.IndexByte(k, '_'); idx >= 0 && strings.ContainsAny(k[:idx], "@/") {
		k = k[:idx]
	}
	return k
}

func npmScopeEnd(s string) int {
	if !strings.HasPrefix(s, "@") {
		return 0
	}
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		return slash + 1
	}
	return 0
}

func splitPnpmKeySep(k string, searchFrom int, sep byte) (string, string) {
	idx := strings.LastIndexByte(k[searchFrom:], sep)
	if idx < 0 {
		return "", ""
	}
	name := k[:searchFrom+idx]
	ver := cleanPnpmVersion(k[searchFrom+idx+1:])
	if name == "" || ver == "" {
		return "", ""
	}
	return name, ver
}

// parseYarnLockDeps parses yarn.lock (both Yarn Classic v1 and Yarn Berry v2+)
// and returns exact resolved npm PackageQuery entries.
func parseYarnLockDeps(data []byte) ([]PackageQuery, error) {
	seen := make(map[string]int)
	var queries []PackageQuery

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var currentNames []string
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		// Top-level stanza header (no leading indentation, ends with ':').
		if line[0] != ' ' && line[0] != '\t' && strings.HasSuffix(trimmed, ":") {
			if trimmed == "__metadata:" {
				currentNames = nil
				continue
			}
			currentNames = parseYarnHeaderNames(strings.TrimSuffix(trimmed, ":"))
			continue
		}

		if len(currentNames) == 0 {
			continue
		}
		if ver := parseYarnVersionLine(trimmed); ver != "" {
			for _, name := range currentNames {
				queries = appendLockQuery(queries, seen, name, ver, false)
			}
			currentNames = nil
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return queries, nil
}

// parseYarnHeaderNames extracts unique package names from a yarn.lock header
// such as `"@babel/core@^7.0.0", "@babel/core@^7.20.0"` or `lodash@npm:^4.17.21`.
func parseYarnHeaderNames(header string) []string {
	var names []string
	seen := make(map[string]bool)
	for _, raw := range strings.Split(header, ",") {
		spec := strings.Trim(strings.TrimSpace(raw), `"'`)
		if spec == "" {
			continue
		}
		// Skip workspace/patch/link references.
		if strings.Contains(spec, "@workspace:") || strings.Contains(spec, "@link:") {
			continue
		}
		searchFrom := 0
		if strings.HasPrefix(spec, "@") {
			if slash := strings.IndexByte(spec, '/'); slash >= 0 {
				searchFrom = slash + 1
			}
		}
		at := strings.IndexByte(spec[searchFrom:], '@')
		if at <= 0 {
			continue
		}
		name := spec[:searchFrom+at]
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// parseYarnVersionLine extracts the version string from either Yarn Classic
// (`version "1.2.3"`) or Yarn Berry (`version: 1.2.3` / `version: "1.2.3"`).
func parseYarnVersionLine(trimmed string) string {
	var rest string
	switch {
	case strings.HasPrefix(trimmed, "version:"):
		rest = strings.TrimPrefix(trimmed, "version:")
	case strings.HasPrefix(trimmed, "version "):
		rest = strings.TrimPrefix(trimmed, "version ")
	default:
		return ""
	}
	v := strings.Trim(strings.TrimSpace(rest), `"'`)
	if v == "" || strings.HasPrefix(v, "0.0.0-use.local") {
		return ""
	}
	return v
}

func appendLockQuery(queries []PackageQuery, seen map[string]int, name, version string, dev bool) []PackageQuery {
	key := name + "|" + version
	if idx, ok := seen[key]; ok {
		if !dev {
			queries[idx].Dev = false
		}
		return queries
	}
	seen[key] = len(queries)
	return append(queries, PackageQuery{
		Ecosystem: "npm",
		Name:      name,
		Version:   version,
		Dev:       dev,
	})
}
