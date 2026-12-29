// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"golang.org/x/mod/modfile"
)

// --- Lockfiles ---
//
// A lockfile records the versions actually installed, so its entries are
// exact and take precedence over manifest ranges. Cargo.lock, composer.lock,
// uv.lock, and poetry.lock are parsed here; package-lock.json, pnpm-lock.yaml,
// and yarn.lock live in vuln_npm.go / vuln_npm_lockfiles.go.

// cargoLockFile is the subset of Cargo.lock needed for version resolution.
type cargoLockFile struct {
	Package []struct {
		Name    string `toml:"name"`
		Version string `toml:"version"`
		Source  string `toml:"source"`
	} `toml:"package"`
}

// parseCargoLock returns one exact query per registry package in Cargo.lock
// (deduplicated by name+version) and the set of packages without a source,
// which are workspace/path crates and never queried.
func parseCargoLock(data []byte) ([]PackageQuery, map[string]bool, error) {
	var lock cargoLockFile
	if err := toml.Unmarshal(data, &lock); err != nil {
		return nil, nil, err
	}

	local := make(map[string]bool)
	seen := make(map[string]bool)
	var queries []PackageQuery
	for _, p := range lock.Package {
		if p.Name == "" || p.Version == "" {
			continue
		}
		if p.Source == "" {
			local[p.Name] = true
			continue
		}
		key := p.Name + "|" + p.Version
		if seen[key] {
			continue
		}
		seen[key] = true
		queries = append(queries, PackageQuery{Ecosystem: "crates.io", Name: p.Name, Version: p.Version})
	}
	return queries, local, nil
}

// composerLockFile is the subset of composer.lock needed for version resolution.
type composerLockFile struct {
	Packages    []composerLockPackage `json:"packages"`
	PackagesDev []composerLockPackage `json:"packages-dev"`
}

type composerLockPackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// parseComposerLock returns one exact query per installed package in
// composer.lock. Entries in packages-dev are marked development-only.
func parseComposerLock(data []byte) ([]PackageQuery, error) {
	var lock composerLockFile
	if err := json.Unmarshal(data, &lock); err != nil {
		return nil, err
	}

	seen := make(map[string]bool)
	var queries []PackageQuery
	for _, group := range []struct {
		pkgs []composerLockPackage
		dev  bool
	}{{lock.Packages, false}, {lock.PackagesDev, true}} {
		for _, p := range group.pkgs {
			v := strings.TrimPrefix(strings.TrimSpace(p.Version), "v")
			if p.Name == "" || v == "" || strings.HasPrefix(v, "dev-") {
				continue
			}
			key := p.Name + "|" + v
			if seen[key] {
				continue
			}
			seen[key] = true
			queries = append(queries, PackageQuery{Ecosystem: "Packagist", Name: p.Name, Version: v, Dev: group.dev})
		}
	}
	return queries, nil
}

// uvLockFile is the subset of uv.lock needed for exact version resolution.
type uvLockFile struct {
	Package []struct {
		Name    string `toml:"name"`
		Version string `toml:"version"`
		Source  struct {
			Registry  string `toml:"registry"`
			Virtual   string `toml:"virtual"`
			Editable  string `toml:"editable"`
			Directory string `toml:"directory"`
			Path      string `toml:"path"`
		} `toml:"source"`
	} `toml:"package"`
}

// parseUvLock parses a uv.lock file and returns one exact PyPI PackageQuery
// per resolved non-local package (deduplicated by name+version). Virtual,
// editable, directory, and path workspace members are skipped so local source
// packages are never queried against PyPI.
func parseUvLock(data []byte) ([]PackageQuery, error) {
	var lock uvLockFile
	if err := toml.Unmarshal(data, &lock); err != nil {
		return nil, err
	}

	seen := make(map[string]bool)
	var queries []PackageQuery
	for _, p := range lock.Package {
		name := strings.TrimSpace(p.Name)
		version := strings.TrimSpace(p.Version)
		if name == "" || version == "" {
			continue
		}
		if p.Source.Virtual != "" || p.Source.Editable != "" ||
			p.Source.Directory != "" || p.Source.Path != "" {
			continue
		}
		key := name + "|" + version
		if seen[key] {
			continue
		}
		seen[key] = true
		queries = append(queries, PackageQuery{
			Ecosystem: "PyPI",
			Name:      name,
			Version:   version,
		})
	}
	return queries, nil
}

// poetryLockFile is the subset of poetry.lock (Poetry 1.x and 2.x) needed for
// exact version resolution and dev-group reachability classification.
type poetryLockFile struct {
	Package []struct {
		Name     string   `toml:"name"`
		Version  string   `toml:"version"`
		Category string   `toml:"category"`
		Groups   []string `toml:"groups"`
		Source   struct {
			Type string `toml:"type"`
		} `toml:"source"`
	} `toml:"package"`
}

// parsePoetryLock parses a poetry.lock file and returns one exact PyPI
// PackageQuery per resolved non-local package. Entries belonging exclusively
// to non-main groups (Poetry 1.2+/2.x `groups`) or `category = "dev"` (Poetry
// 1.x) are marked Dev: true; if the same name+version appears in both prod
// and dev groups, prod wins.
func parsePoetryLock(data []byte) ([]PackageQuery, error) {
	var lock poetryLockFile
	if err := toml.Unmarshal(data, &lock); err != nil {
		return nil, err
	}

	seen := make(map[string]int)
	var queries []PackageQuery
	for _, p := range lock.Package {
		name := strings.TrimSpace(p.Name)
		version := strings.TrimSpace(p.Version)
		if name == "" || version == "" {
			continue
		}
		srcType := strings.ToLower(strings.TrimSpace(p.Source.Type))
		if srcType == "directory" || srcType == "file" {
			continue
		}

		isDev := poetryPackageIsDev(p.Category, p.Groups)
		key := name + "|" + version
		if idx, exists := seen[key]; exists {
			if !isDev {
				queries[idx].Dev = false
			}
			continue
		}
		seen[key] = len(queries)
		queries = append(queries, PackageQuery{
			Ecosystem: "PyPI",
			Name:      name,
			Version:   version,
			Dev:       isDev,
		})
	}
	return queries, nil
}

func poetryPackageIsDev(category string, groups []string) bool {
	if len(groups) > 0 {
		for _, g := range groups {
			if strings.EqualFold(strings.TrimSpace(g), "main") {
				return false
			}
		}
		return true
	}
	return strings.EqualFold(strings.TrimSpace(category), "dev")
}

// --- Workspaces ---
//
// A dependency on another member of the same workspace is source in this
// repository, not a published artifact: querying a registry for it produces
// findings about a version that is never installed (stringer-nxx.2).

// expandMemberDirs resolves workspace member patterns (Cargo `members`, npm
// `workspaces`) to absolute directories. Only the final path segment may be
// a glob, which covers the "packages/*" convention; negations are ignored.
func expandMemberDirs(repoPath string, patterns []string) []string {
	var dirs []string
	for _, p := range patterns {
		p = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(p), "./"), "/")
		if p == "" || strings.HasPrefix(p, "!") {
			continue
		}
		if !strings.ContainsAny(p, "*?[") {
			dirs = append(dirs, filepath.Join(repoPath, filepath.FromSlash(p)))
			continue
		}
		parent, pattern := path.Split(p)
		if strings.ContainsAny(parent, "*?[") {
			continue // nested globs such as "crates/**/tools" are not supported
		}
		root := filepath.Join(repoPath, filepath.FromSlash(parent))
		_ = FS.WalkDir(root, func(entry string, d fs.DirEntry, err error) error {
			if err != nil || entry == root {
				return nil //nolint:nilerr // skip inaccessible paths
			}
			if !d.IsDir() {
				return nil
			}
			if ok, _ := path.Match(pattern, d.Name()); ok {
				dirs = append(dirs, entry)
			}
			return fs.SkipDir
		})
	}
	return dirs
}

// cargoWorkspaceMembers returns the crate names of every [workspace] member
// declared in the root Cargo.toml.
func cargoWorkspaceMembers(repoPath string) map[string]bool {
	var root struct {
		Workspace struct {
			Members []string `toml:"members"`
		} `toml:"workspace"`
	}
	data, err := FS.ReadFile(filepath.Join(repoPath, "Cargo.toml"))
	if err != nil || toml.Unmarshal(data, &root) != nil {
		return nil
	}
	members := make(map[string]bool)
	for _, dir := range expandMemberDirs(repoPath, root.Workspace.Members) {
		var pkg struct {
			Package struct {
				Name string `toml:"name"`
			} `toml:"package"`
		}
		data, err := FS.ReadFile(filepath.Join(dir, "Cargo.toml"))
		if err == nil && toml.Unmarshal(data, &pkg) == nil && pkg.Package.Name != "" {
			members[pkg.Package.Name] = true
		}
	}
	return members
}

// npmWorkspaceMembers returns the package names of every `workspaces` member
// declared in the root package.json (array or {"packages": [...]} form).
func npmWorkspaceMembers(repoPath string) map[string]bool {
	var root struct {
		Workspaces json.RawMessage `json:"workspaces"`
	}
	data, err := FS.ReadFile(filepath.Join(repoPath, "package.json"))
	if err != nil || json.Unmarshal(data, &root) != nil || len(root.Workspaces) == 0 {
		return nil
	}
	var patterns []string
	if json.Unmarshal(root.Workspaces, &patterns) != nil {
		var obj struct {
			Packages []string `json:"packages"`
		}
		if json.Unmarshal(root.Workspaces, &obj) != nil {
			return nil
		}
		patterns = obj.Packages
	}
	members := make(map[string]bool)
	for _, dir := range expandMemberDirs(repoPath, patterns) {
		var pkg struct {
			Name string `json:"name"`
		}
		data, err := FS.ReadFile(filepath.Join(dir, "package.json"))
		if err == nil && json.Unmarshal(data, &pkg) == nil && pkg.Name != "" {
			members[pkg.Name] = true
		}
	}
	return members
}

// goWorkMembers returns the module paths listed by `use` directives in
// go.work, read from each member's go.mod.
func goWorkMembers(repoPath string) map[string]bool {
	data, err := FS.ReadFile(filepath.Join(repoPath, "go.work"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading go.work", "error", err)
		}
		return nil
	}
	wf, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		slog.Warn("vuln: parsing go.work", "error", err)
		return nil
	}
	members := make(map[string]bool)
	for _, use := range wf.Use {
		modData, err := FS.ReadFile(filepath.Join(repoPath, filepath.FromSlash(use.Path), "go.mod"))
		if err != nil {
			continue
		}
		if mp := modfile.ModulePath(modData); mp != "" {
			members[mp] = true
		}
	}
	return members
}

// dropMembers removes queries whose package is a workspace member.
func dropMembers(queries []PackageQuery, members map[string]bool) []PackageQuery {
	if len(members) == 0 {
		return queries
	}
	kept := make([]PackageQuery, 0, len(queries))
	for _, q := range queries {
		if !members[q.Name] {
			kept = append(kept, q)
		}
	}
	return kept
}
