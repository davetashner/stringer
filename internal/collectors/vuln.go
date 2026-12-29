// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/modfile"

	"github.com/davetashner/stringer/internal/collector"
	"github.com/davetashner/stringer/internal/signal"
)

func init() {
	collector.Register(&VulnCollector{})
}

// VulnMetrics holds structured vulnerability data from the last scan.
type VulnMetrics struct {
	TotalVulns    int
	Vulns         []VulnEntry
	FailedFetches int  // vuln detail fetches that errored (results incomplete)
	Truncated     int  // queries whose paginated results were cut short
	Unavailable   bool // true when the OSV service could not be reached at all
}

// VulnEntry represents a single vulnerability finding.
type VulnEntry struct {
	OSVID        string
	CVE          string
	Module       string
	Version      string
	FixedVersion string
	Summary      string
	Severity     string
	Ecosystem    string
	FilePath     string
	Dev          bool
	Constraint   string // declared range when Version is only a floor, else ""
}

// VulnCollector detects known vulnerabilities in Go module dependencies
// using the OSV.dev API.
type VulnCollector struct {
	metrics *VulnMetrics
	osv     osvClient
}

// Name returns the collector name used for registration and filtering.
func (c *VulnCollector) Name() string { return "vuln" }

// Collect parses dependency manifests (go.mod, pom.xml, build.gradle/kts, Cargo.lock/Cargo.toml,
// *.csproj, uv.lock/poetry.lock/requirements.txt/pyproject.toml, package-lock.json/pnpm-lock.yaml/
// yarn.lock/package.json, composer.lock/composer.json, Package.swift, build.sbt, mix.exs, and
// .github/workflows/*.yml) in repoPath, queries OSV.dev for known vulnerabilities, checks for
// unpinned third-party GitHub Actions and EOL Dockerfile base images, and returns signals with
// severity-based confidence scoring.
func (c *VulnCollector) Collect(ctx context.Context, repoPath string, opts signal.CollectorOpts) ([]signal.RawSignal, error) {
	// Gather queries from Go manifest (fatal on parse error).
	goQueries, err := parseGoModQueries(repoPath)
	if err != nil {
		return nil, err
	}

	// Gather queries from Java manifests (non-fatal on parse error).
	pomQueries := parsePomQueries(repoPath)
	gradleFile, gradleQueries := parseGradleQueries(repoPath)

	// Gather queries from Rust manifest (non-fatal on parse error).
	cargoFile, cargoQueries := parseCargoQueries(repoPath)

	// Gather queries from .NET manifests (non-fatal on parse error).
	csprojFile, csprojQueries := parseCsprojQueries(repoPath)

	// Gather queries from Python manifests (non-fatal on parse error).
	pythonFile, pythonQueries := parsePythonQueries(repoPath)

	// Gather queries from Node.js manifest (non-fatal on parse error).
	npmFile, npmQueries := parseNpmQueriesWithRoot(repoPath, opts.GitRoot)

	// Gather queries from PHP manifest (non-fatal on parse error).
	composerFile, composerQueries := parseComposerQueries(repoPath)

	// Gather queries from Swift manifest (non-fatal on parse error).
	swiftFile, swiftQueries := parseSwiftQueries(repoPath)

	// Gather queries from Scala manifest (non-fatal on parse error).
	sbtFile, sbtQueries := parseSbtQueries(repoPath)

	// Gather queries from Elixir manifest (non-fatal on parse error).
	mixFile, mixQueries := parseMixQueries(repoPath)

	// Gather GitHub Actions workflow queries and static supply-chain signals.
	ghaQueries, ghaStaticSignals := scanGitHubWorkflows(repoPath)

	// Gather static EOL base image signals from Dockerfiles / Containerfiles.
	dockerStaticSignals := scanDockerfiles(repoPath)

	var staticSignals []signal.RawSignal
	staticSignals = append(staticSignals, ghaStaticSignals...)
	staticSignals = append(staticSignals, dockerStaticSignals...)

	// Build combined query list with file/ecosystem tracking.
	// fileMap tracks which manifest a query came from; used for dedup and signal emission.
	type queryMeta struct {
		filePath  string
		ecosystem string
	}
	fileMap := make(map[string]queryMeta) // key: "ecosystem|name|version"
	var queries []PackageQuery

	for _, q := range goQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: "go.mod", ecosystem: "Go"}
			queries = append(queries, q)
		}
	}
	for _, q := range pomQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: "pom.xml", ecosystem: "Maven"}
			queries = append(queries, q)
		}
	}
	for _, q := range gradleQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: gradleFile, ecosystem: "Maven"}
			queries = append(queries, q)
		}
	}
	for _, q := range cargoQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: cargoFile, ecosystem: "crates.io"}
			queries = append(queries, q)
		}
	}
	for _, q := range csprojQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: csprojFile, ecosystem: "NuGet"}
			queries = append(queries, q)
		}
	}
	for _, q := range pythonQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: pythonFile, ecosystem: "PyPI"}
			queries = append(queries, q)
		}
	}
	for _, q := range npmQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: npmFile, ecosystem: "npm"}
			queries = append(queries, q)
		}
	}
	for _, q := range composerQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: composerFile, ecosystem: "Packagist"}
			queries = append(queries, q)
		}
	}
	for _, q := range swiftQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: swiftFile, ecosystem: "SwiftURL"}
			queries = append(queries, q)
		}
	}
	for _, q := range sbtQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: sbtFile, ecosystem: "Maven"}
			queries = append(queries, q)
		}
	}
	for _, q := range mixQueries {
		key := q.Ecosystem + "|" + q.Name + "|" + q.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: mixFile, ecosystem: "Hex"}
			queries = append(queries, q)
		}
	}
	for _, gq := range ghaQueries {
		key := gq.query.Ecosystem + "|" + gq.query.Name + "|" + gq.query.Version
		if _, exists := fileMap[key]; !exists {
			fileMap[key] = queryMeta{filePath: gq.filePath, ecosystem: "GitHub Actions"}
			queries = append(queries, gq.query)
		}
	}

	if len(queries) == 0 {
		if len(staticSignals) == 0 {
			return nil, nil
		}
		c.metrics = &VulnMetrics{TotalVulns: len(staticSignals)}
		return staticSignals, nil
	}

	client := c.osv
	if client == nil {
		client = newOSVClient(30 * time.Second)
	}

	res, err := client.QueryBatch(ctx, queries)
	if err != nil {
		// Graceful degradation for offline scans, but loudly: a security
		// scan that silently reports nothing looks like a clean bill of
		// health (stringer-kgr).
		slog.Warn("vuln scan unavailable — dependencies were NOT checked for vulnerabilities", "error", err)
		c.metrics = &VulnMetrics{
			Unavailable: true,
			TotalVulns:  len(staticSignals),
		}
		if len(staticSignals) == 0 {
			return nil, nil
		}
		return staticSignals, nil
	}

	var signals []signal.RawSignal
	metrics := &VulnMetrics{
		FailedFetches: res.FailedFetches,
		Truncated:     res.Truncated,
	}
	if res.FailedFetches > 0 || res.Truncated > 0 {
		slog.Warn("vuln scan incomplete — some vulnerability data could not be fetched",
			"failed_detail_fetches", res.FailedFetches, "truncated_queries", res.Truncated)
	}

	for _, r := range res.Details {
		cve := extractCVE(r.Aliases)
		titleID := cve
		if titleID == "" {
			titleID = r.ID
		}

		// The version is part of the title: the pipeline deduplicates on
		// Source+Kind+FilePath+Line+Title, and a lockfile can hold the same
		// package at multiple versions — without the version, a dev-only
		// and a production instance of the same CVE collapse into one
		// signal with a misleading mix of both (stringer-kgr).
		//
		// A range/floor finding is titled by its declared constraint: the
		// queried version is only the minimum the manifest allows, so the
		// title must not claim it is installed (stringer-nxx.2).
		var title, desc string
		switch {
		case r.IsRange:
			title = fmt.Sprintf("Vulnerable dependency floor: %s allows %s", declaredSpec(r.PackageName, r.Constraint), titleID)
			desc = fmt.Sprintf("%s\n\nThe declared minimum %s of %s is vulnerable; the installed version is not known without a lockfile.", r.Summary, r.Version, r.PackageName)
			if r.FixedVersion != "" {
				desc += fmt.Sprintf(" Raise the floor to %s.", r.FixedVersion)
			} else {
				desc += " No fixed version is available yet."
			}
		case r.FixedVersion != "":
			title = fmt.Sprintf("Vulnerable dependency: %s@%s [%s]", r.PackageName, r.Version, titleID)
			desc = fmt.Sprintf("%s\n\nUpgrade %s from %s to %s.", r.Summary, r.PackageName, r.Version, r.FixedVersion)
		default:
			title = fmt.Sprintf("Vulnerable dependency: %s@%s [%s]", r.PackageName, r.Version, titleID)
			desc = fmt.Sprintf("%s\n\nNo fix available for %s %s.", r.Summary, r.PackageName, r.Version)
		}

		// Prefer the actual CVSS base score; fall back to the coarse
		// impact-flag heuristic when the vector cannot be parsed.
		severity := severityFromCVSS(r.Severity)
		var scoreNote string
		if score, ok := cvssBaseScore(r.Severity); ok {
			severity = severityFromScore(score)
			scoreNote = fmt.Sprintf("Severity: %s (CVSS %.1f)", severity, score)
		} else if severity != "" {
			scoreNote = fmt.Sprintf("Severity: %s", severity)
		}
		confidence := confidenceForSeverity(severity)

		// Development-only dependencies cannot reach production users; rank
		// them below production advisories of equal severity (stringer-bqg).
		if r.Dev {
			confidence -= 0.2
			if confidence < 0.3 {
				confidence = 0.3
			}
		}

		// A declared floor is not an installed version: discount after the
		// dev adjustment so the two effects compose (DR-023 amendment).
		if r.IsRange {
			confidence = applyRangeDiscount(confidence)
		}

		reachNote := "Reachability: production — this dependency ships with the built artifact."
		if r.Dev {
			reachNote = "Reachability: dev-only — this dependency is used at build/development time and does not ship to users."
		}
		if scoreNote != "" {
			desc = desc + "\n\n" + scoreNote + "\n" + reachNote
		} else {
			desc = desc + "\n\n" + reachNote
		}

		// Look up the manifest file for this result.
		meta := fileMap[r.Ecosystem+"|"+r.PackageName+"|"+r.Version]

		tags := []string{"security", "vulnerable-dependency"}
		if meta.ecosystem == "Maven" {
			tags = append(tags, "java")
		}
		if meta.ecosystem == "crates.io" {
			tags = append(tags, "rust")
		}
		if meta.ecosystem == "NuGet" {
			tags = append(tags, "csharp")
		}
		if meta.ecosystem == "PyPI" {
			tags = append(tags, "python")
		}
		if meta.ecosystem == "npm" {
			tags = append(tags, "nodejs")
		}
		if meta.ecosystem == "Packagist" {
			tags = append(tags, "php")
		}
		if meta.ecosystem == "SwiftURL" {
			tags = append(tags, "swift")
		}
		if meta.ecosystem == "Hex" {
			tags = append(tags, "elixir")
		}
		if meta.ecosystem == "GitHub Actions" {
			tags = append(tags, "github-actions")
		}
		if cve != "" {
			tags = append(tags, cve)
		}
		tags = append(tags, r.ID)
		if r.Dev {
			tags = append(tags, "dev-only")
		}
		if r.IsRange {
			tags = append(tags, "version-floor")
		}

		signals = append(signals, signal.RawSignal{
			Source:      "vuln",
			Kind:        "vulnerable-dependency",
			FilePath:    meta.filePath,
			Title:       title,
			Description: desc,
			Confidence:  confidence,
			Tags:        tags,
		})

		metrics.Vulns = append(metrics.Vulns, VulnEntry{
			OSVID:        r.ID,
			CVE:          cve,
			Module:       r.PackageName,
			Version:      r.Version,
			FixedVersion: r.FixedVersion,
			Summary:      r.Summary,
			Severity:     severity,
			Ecosystem:    meta.ecosystem,
			FilePath:     meta.filePath,
			Dev:          r.Dev,
			Constraint:   r.Constraint,
		})
	}

	signals = append(signals, staticSignals...)
	metrics.TotalVulns = len(signals)
	c.metrics = metrics
	return signals, nil
}

// parseGoModQueries reads go.mod and returns PackageQuery entries for OSV lookup.
// Returns nil, nil if no go.mod exists. Parse errors are fatal (returned as error).
func parseGoModQueries(repoPath string) ([]PackageQuery, error) {
	data, err := FS.ReadFile(filepath.Join(repoPath, "go.mod"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading go.mod: %w", err)
	}

	f, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		return nil, fmt.Errorf("parsing go.mod: %w", err)
	}

	if len(f.Require) == 0 {
		return nil, nil
	}

	// Modules that resolve to source in this repository (go.work members,
	// local replace directives) are never fetched at the required version.
	local := goWorkMembers(repoPath)
	for _, rep := range f.Replace {
		if isLocalPath(rep.New.Path) {
			if local == nil {
				local = make(map[string]bool)
			}
			local[rep.Old.Path] = true
		}
	}

	queries := make([]PackageQuery, 0, len(f.Require))
	for _, req := range f.Require {
		if local[req.Mod.Path] {
			continue
		}
		queries = append(queries, PackageQuery{
			Ecosystem: "Go",
			Name:      req.Mod.Path,
			Version:   req.Mod.Version,
		})
	}
	return queries, nil
}

// parsePomQueries reads pom.xml and returns PackageQuery entries for OSV lookup.
// Returns nil if no pom.xml exists or on parse error (non-fatal, logged as warning).
func parsePomQueries(repoPath string) []PackageQuery {
	data, err := FS.ReadFile(filepath.Join(repoPath, "pom.xml"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading pom.xml", "error", err)
		}
		return nil
	}

	queries, err := parseMavenDeps(data)
	if err != nil {
		slog.Warn("vuln: parsing pom.xml", "error", err)
		return nil
	}
	return queries
}

// parseGradleQueries reads the root build.gradle or build.gradle.kts plus
// the build files of subprojects included from settings.gradle, resolving
// version-catalog references (gradle/*.versions.toml, gradle/*.gradle ext
// maps) to coordinates. Returns the root build file name and the combined
// PackageQuery entries (deduplicated by name@version), or "", nil if no
// Gradle build file exists.
func parseGradleQueries(repoPath string) (string, []PackageQuery) {
	files := findGradleBuildFiles(repoPath)
	if len(files) == 0 {
		return "", nil
	}

	catalogs := loadGradleCatalogs(repoPath)
	seen := make(map[string]bool)
	var queries []PackageQuery

	for _, name := range files {
		data, err := FS.ReadFile(filepath.Join(repoPath, name))
		if err != nil {
			slog.Warn("vuln: reading manifest", "file", name, "error", err)
			continue
		}
		// Root scripts may define ext { versions = [...] } maps themselves.
		catalogs.addGroovy(data)

		parsed, err := parseGradleDepsWithCatalogs(data, catalogs)
		if err != nil {
			slog.Warn("vuln: parsing manifest", "file", name, "error", err)
			continue
		}
		for _, q := range parsed {
			if !seen[q.Name+"@"+q.Version] {
				seen[q.Name+"@"+q.Version] = true
				queries = append(queries, q)
			}
		}
	}
	return files[0], queries
}

// parseCargoQueries reads Cargo.lock (preferred: resolved versions) or
// Cargo.toml and returns the chosen filename and PackageQuery entries for OSV
// lookup. Without a lockfile, bare Cargo requirements are caret ranges and
// are queried at their floor; workspace members are never queried.
// Returns "", nil if no Rust manifest exists or on parse error (non-fatal).
func parseCargoQueries(repoPath string) (string, []PackageQuery) {
	data, err := FS.ReadFile(filepath.Join(repoPath, "Cargo.lock"))
	if err == nil {
		queries, _, parseErr := parseCargoLock(data)
		if parseErr != nil {
			slog.Warn("vuln: parsing Cargo.lock", "error", parseErr)
			return "", nil
		}
		if len(queries) > 0 {
			return "Cargo.lock", queries
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("vuln: reading Cargo.lock", "error", err)
	}

	data, err = FS.ReadFile(filepath.Join(repoPath, "Cargo.toml"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading Cargo.toml", "error", err)
		}
		return "", nil
	}

	queries, err := parseCargoDeps(data)
	if err != nil {
		slog.Warn("vuln: parsing Cargo.toml", "error", err)
		return "", nil
	}
	return "Cargo.toml", dropMembers(queries, cargoWorkspaceMembers(repoPath))
}

// findCsprojFiles walks repoPath up to depth 2 and returns relative paths
// to *.csproj files. This covers root-level and one-subdirectory layouts
// (e.g., src/MyApp/MyApp.csproj) without expensive deep tree walks.
func findCsprojFiles(repoPath string) []string {
	var files []string
	_ = FS.WalkDir(repoPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip inaccessible paths
		}

		rel, relErr := relSlash(repoPath, path)
		if relErr != nil {
			return nil
		}

		depth := strings.Count(rel, "/")
		if d.IsDir() && depth >= 2 {
			return fs.SkipDir
		}

		if !d.IsDir() && strings.HasSuffix(d.Name(), ".csproj") {
			files = append(files, rel)
		}

		return nil
	})
	return files
}

// parseCsprojQueries discovers .csproj files in repoPath, parses each for
// NuGet package references (resolving Central Package Management versions
// from Directory.Packages.props), and returns an aggregate display filename
// and combined queries (deduplicated by package name).
func parseCsprojQueries(repoPath string) (string, []PackageQuery) {
	csprojFiles := findCsprojFiles(repoPath)
	if len(csprojFiles) == 0 {
		return "", nil
	}

	seen := make(map[string]bool)
	var queries []PackageQuery
	central := newNuGetCentralResolver(repoPath)

	for _, f := range csprojFiles {
		data, err := FS.ReadFile(filepath.Join(repoPath, f))
		if err != nil {
			slog.Warn("vuln: reading csproj", "file", f, "error", err)
			continue
		}

		// Central Package Management props and packages.lock.json supply
		// versions for version-less <PackageReference Include=""/> entries.
		parsed, err := resolveCsprojDeps(data, central.forProject(f))
		if err != nil {
			slog.Warn("vuln: parsing csproj", "file", f, "error", err)
			continue
		}

		for _, q := range parsed {
			if !seen[q.Name] {
				seen[q.Name] = true
				queries = append(queries, q)
			}
		}
	}

	if len(queries) == 0 {
		return "", nil
	}

	filePath := csprojFiles[0]
	if len(csprojFiles) > 1 {
		filePath = "*.csproj"
	}

	return filePath, queries
}

// parsePythonQueries reads uv.lock, poetry.lock (preferred: resolved exact
// versions), requirements.txt, or pyproject.toml and returns the chosen
// filename and PackageQuery entries for OSV lookup.
// Returns "", nil if no Python manifest exists or on parse error (non-fatal).
func parsePythonQueries(repoPath string) (string, []PackageQuery) {
	if file, queries := loadSingleLockfile(repoPath, "uv.lock", parseUvLock); len(queries) > 0 {
		return file, queries
	}
	if file, queries := loadSingleLockfile(repoPath, "poetry.lock", parsePoetryLock); len(queries) > 0 {
		return file, queries
	}

	// Fall back to requirements.txt (more common, often pinned).
	data, err := FS.ReadFile(filepath.Join(repoPath, "requirements.txt"))
	if err == nil {
		queries, parseErr := parsePythonRequirements(data)
		if parseErr != nil {
			slog.Warn("vuln: parsing requirements.txt", "error", parseErr)
			return "", nil
		}
		if len(queries) > 0 {
			return "requirements.txt", queries
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("vuln: reading requirements.txt", "error", err)
	}

	// Fall back to pyproject.toml.
	data, err = FS.ReadFile(filepath.Join(repoPath, "pyproject.toml"))
	if err == nil {
		queries, parseErr := parsePyprojectDeps(data)
		if parseErr != nil {
			slog.Warn("vuln: parsing pyproject.toml", "error", parseErr)
			return "", nil
		}
		if len(queries) > 0 {
			return "pyproject.toml", queries
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("vuln: reading pyproject.toml", "error", err)
	}

	return "", nil
}

// parseNpmQueries reads package-lock.json, pnpm-lock.yaml, yarn.lock (preferred)
// or package.json and returns the chosen filename and PackageQuery entries.
func parseNpmQueries(repoPath string) (string, []PackageQuery) {
	return parseNpmQueriesWithRoot(repoPath, "")
}

// parseNpmQueriesWithRoot resolves npm dependencies from lockfiles before
// falling back to package.json ranges. In a pnpm monorepo workspace, it also
// consults <gitRoot>/pnpm-lock.yaml's importers map for that workspace's exact
// locked versions so floor false positives are avoided (issue #501).
func parseNpmQueriesWithRoot(repoPath, gitRoot string) (string, []PackageQuery) {
	if file, queries, stop := loadPackageLock(repoPath); stop || len(queries) > 0 {
		return file, queries
	}
	if file, queries := loadSingleLockfile(repoPath, "pnpm-lock.yaml", func(b []byte) ([]PackageQuery, error) {
		return parsePnpmLockDeps(b, "")
	}); len(queries) > 0 {
		return file, queries
	}
	if file, queries := loadSingleLockfile(repoPath, "yarn.lock", parseYarnLockDeps); len(queries) > 0 {
		return file, queries
	}
	if file, queries := loadMonorepoPnpmLock(repoPath, gitRoot); len(queries) > 0 {
		return file, queries
	}
	return loadPackageJSONQueries(repoPath)
}

func loadPackageLock(repoPath string) (string, []PackageQuery, bool) {
	data, err := FS.ReadFile(filepath.Join(repoPath, "package-lock.json"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading package-lock.json", "error", err)
		}
		return "", nil, false
	}
	queries, parseErr := parseNpmLockDeps(data)
	if parseErr != nil {
		slog.Warn("vuln: parsing package-lock.json", "error", parseErr)
		return "", nil, true
	}
	if len(queries) == 0 {
		return "", nil, false
	}
	return "package-lock.json", queries, true
}

func loadSingleLockfile(repoPath, filename string, parse func([]byte) ([]PackageQuery, error)) (string, []PackageQuery) {
	data, err := FS.ReadFile(filepath.Join(repoPath, filename))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading "+filename, "error", err)
		}
		return "", nil
	}
	queries, parseErr := parse(data)
	if parseErr != nil {
		slog.Warn("vuln: parsing "+filename, "error", parseErr)
		return "", nil
	}
	if len(queries) == 0 {
		return "", nil
	}
	return filename, queries
}

func loadMonorepoPnpmLock(repoPath, gitRoot string) (string, []PackageQuery) {
	if gitRoot == "" || gitRoot == repoPath {
		return "", nil
	}
	rel, err := filepath.Rel(gitRoot, repoPath)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", nil
	}
	data, readErr := FS.ReadFile(filepath.Join(gitRoot, "pnpm-lock.yaml"))
	if readErr != nil {
		return "", nil
	}
	queries, parseErr := parsePnpmLockDeps(data, filepath.ToSlash(rel))
	if parseErr != nil {
		slog.Warn("vuln: parsing root pnpm-lock.yaml", "error", parseErr)
		return "", nil
	}
	if len(queries) == 0 {
		return "", nil
	}
	return "package.json", queries
}

func loadPackageJSONQueries(repoPath string) (string, []PackageQuery) {
	data, err := FS.ReadFile(filepath.Join(repoPath, "package.json"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading package.json", "error", err)
		}
		return "", nil
	}
	queries, parseErr := parseNpmDeps(data)
	if parseErr != nil {
		slog.Warn("vuln: parsing package.json", "error", parseErr)
		return "", nil
	}
	if len(queries) == 0 {
		return "", nil
	}
	return "package.json", dropMembers(queries, npmWorkspaceMembers(repoPath))
}

// Metrics returns structured vulnerability data from the last Collect call.
func (c *VulnCollector) Metrics() any { return c.metrics }

// extractCVE returns the first CVE-YYYY-NNNN alias from a list, or "".
func extractCVE(aliases []string) string {
	for _, a := range aliases {
		if strings.HasPrefix(a, "CVE-") {
			return a
		}
	}
	return ""
}

// severityFromCVSS parses a CVSS v3 vector string and returns a severity level
// based on the CIA (Confidentiality, Integrity, Availability) impact metrics.
func severityFromCVSS(cvss string) string {
	if cvss == "" {
		return ""
	}

	metrics := parseCVSSMetrics(cvss, "C", "I", "A")
	if metrics == nil {
		return "low"
	}

	hasHigh := false
	hasLow := false
	for _, v := range metrics {
		switch v {
		case "H":
			hasHigh = true
		case "L":
			hasLow = true
		}
	}

	switch {
	case hasHigh:
		return "high"
	case hasLow:
		return "medium"
	default:
		return "low"
	}
}

// parseCVSSMetrics extracts the values of the named metrics from a CVSS v3 vector string.
// Returns nil if none of the requested metrics are found.
func parseCVSSMetrics(cvss string, names ...string) map[string]string {
	result := make(map[string]string)
	for _, part := range strings.Split(cvss, "/") {
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 {
			continue
		}
		for _, name := range names {
			if kv[0] == name {
				result[name] = kv[1]
			}
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// confidenceForSeverity maps a severity level to a confidence score.
func confidenceForSeverity(severity string) float64 {
	switch severity {
	case "critical":
		return 0.95
	case "none":
		return 0.30
	case "high":
		return 0.85
	case "medium":
		return 0.65
	case "low":
		return 0.45
	default:
		return 0.80 // no severity data → default to medium-high
	}
}

// parseComposerQueries reads composer.lock (preferred: resolved versions) or
// composer.json and returns the filename and PackageQuery entries for OSV
// lookup. Returns "", nil if no PHP manifest exists or on parse error.
func parseComposerQueries(repoPath string) (string, []PackageQuery) {
	data, err := FS.ReadFile(filepath.Join(repoPath, "composer.lock"))
	if err == nil {
		queries, parseErr := parseComposerLock(data)
		if parseErr != nil {
			slog.Warn("vuln: parsing composer.lock", "error", parseErr)
			return "", nil
		}
		if len(queries) > 0 {
			return "composer.lock", queries
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("vuln: reading composer.lock", "error", err)
	}

	data, err = FS.ReadFile(filepath.Join(repoPath, "composer.json"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading composer.json", "error", err)
		}
		return "", nil
	}

	queries, err := parseComposerDeps(data)
	if err != nil {
		slog.Warn("vuln: parsing composer.json", "error", err)
		return "", nil
	}
	if len(queries) > 0 {
		return "composer.json", queries
	}
	return "", nil
}

// parseSwiftQueries reads Package.swift and returns the filename and PackageQuery
// entries for OSV lookup. Returns "", nil if no Package.swift exists.
func parseSwiftQueries(repoPath string) (string, []PackageQuery) {
	data, err := FS.ReadFile(filepath.Join(repoPath, "Package.swift"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading Package.swift", "error", err)
		}
		return "", nil
	}

	queries := parseSwiftPackageDeps(data)
	if len(queries) > 0 {
		return "Package.swift", queries
	}
	return "", nil
}

// parseSbtQueries reads build.sbt and returns the filename and PackageQuery
// entries for OSV lookup. Returns "", nil if no build.sbt exists.
func parseSbtQueries(repoPath string) (string, []PackageQuery) {
	data, err := FS.ReadFile(filepath.Join(repoPath, "build.sbt"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading build.sbt", "error", err)
		}
		return "", nil
	}

	queries := parseSbtDeps(data)
	if len(queries) > 0 {
		return "build.sbt", queries
	}
	return "", nil
}

// parseMixQueries reads mix.exs and returns the filename and PackageQuery
// entries for OSV lookup. Returns "", nil if no mix.exs exists.
func parseMixQueries(repoPath string) (string, []PackageQuery) {
	data, err := FS.ReadFile(filepath.Join(repoPath, "mix.exs"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vuln: reading mix.exs", "error", err)
		}
		return "", nil
	}

	queries := parseMixDeps(data)
	if len(queries) > 0 {
		return "mix.exs", queries
	}
	return "", nil
}

// Compile-time interface checks.
var _ collector.Collector = (*VulnCollector)(nil)
var _ collector.MetricsProvider = (*VulnCollector)(nil)
