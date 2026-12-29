// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/davetashner/stringer/internal/signal"
)

// ghaWorkflowQuery binds a GitHub Actions OSV PackageQuery to the workflow file
// that declared it.
type ghaWorkflowQuery struct {
	filePath string
	query    PackageQuery
}

// scanGitHubWorkflows inspects .github/workflows/*.yml and *.yaml files for:
//  1. Action references to query against OSV.dev ("GitHub Actions" ecosystem).
//  2. Third-party actions pinned to mutable branch refs (@main, @master, @HEAD),
//     emitted as static supply-chain signals without requiring network access.
func scanGitHubWorkflows(repoPath string) ([]ghaWorkflowQuery, []signal.RawSignal) {
	workflowsDir := filepath.Join(repoPath, ".github", "workflows")
	var files []string
	_ = FS.WalkDir(workflowsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // missing or unreadable workflows dir is non-fatal
		}
		if path == workflowsDir {
			return nil
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		lower := strings.ToLower(d.Name())
		if strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".yaml") {
			files = append(files, path)
		}
		return nil
	})
	if len(files) == 0 {
		return nil, nil
	}
	sort.Strings(files)

	var queries []ghaWorkflowQuery
	var staticSignals []signal.RawSignal
	for _, absPath := range files {
		rel, err := relSlash(repoPath, absPath)
		if err != nil {
			continue
		}
		data, err := FS.ReadFile(absPath)
		if err != nil {
			slog.Warn("vuln: reading workflow file", "file", rel, "error", err)
			continue
		}
		q, s := parseGitHubWorkflow(rel, data)
		queries = append(queries, q...)
		staticSignals = append(staticSignals, s...)
	}
	return queries, staticSignals
}

// parseGitHubWorkflow extracts OSV queries and unpinned-branch static signals
// from a single GitHub Actions workflow YAML file.
func parseGitHubWorkflow(relPath string, data []byte) ([]ghaWorkflowQuery, []signal.RawSignal) {
	var queries []ghaWorkflowQuery
	var staticSignals []signal.RawSignal
	seenQuery := make(map[string]bool)
	seenUnpinned := make(map[string]bool)

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		q, s := parseWorkflowLine(relPath, lineNum, scanner.Text())
		if s != nil {
			uKey := s.Title
			if !seenUnpinned[uKey] {
				seenUnpinned[uKey] = true
				staticSignals = append(staticSignals, *s)
			}
			continue
		}
		if q != nil {
			qKey := q.query.Name + "|" + q.query.Version
			if !seenQuery[qKey] {
				seenQuery[qKey] = true
				queries = append(queries, *q)
			}
		}
	}

	return queries, staticSignals
}

func parseWorkflowLine(relPath string, lineNum int, line string) (*ghaWorkflowQuery, *signal.RawSignal) {
	spec, comment, ok := extractUsesDirective(line)
	if !ok {
		return nil, nil
	}
	repoName, owner, ref, ok := parseActionUsesSpec(spec)
	if !ok {
		return nil, nil
	}
	if isMutableActionBranch(ref) {
		if strings.EqualFold(owner, "actions") {
			return nil, nil
		}
		sig := newUnpinnedActionSignal(relPath, lineNum, repoName, ref)
		return nil, &sig
	}

	version := extractActionVersion(ref, comment)
	if version == "" {
		return nil, nil
	}
	return &ghaWorkflowQuery{
		filePath: relPath,
		query: PackageQuery{
			Ecosystem: "GitHub Actions",
			Name:      repoName,
			Version:   version,
		},
	}, nil
}

func newUnpinnedActionSignal(relPath string, lineNum int, repoName, ref string) signal.RawSignal {
	return signal.RawSignal{
		Source:   "vuln",
		Kind:     "unpinned-action",
		FilePath: relPath,
		Line:     lineNum,
		Title:    fmt.Sprintf("Unpinned GitHub Action: %s@%s", repoName, ref),
		Description: fmt.Sprintf(
			"Workflow %s references %s at mutable branch %q. Upstream commits pushed to %q execute in CI without review.\n\nPin %s to a full 40-character commit SHA (with a version comment) or an immutable release tag.",
			relPath, repoName, ref, ref, repoName,
		),
		Confidence: 0.65,
		Tags:       []string{"security", "github-actions", "supply-chain", "unpinned-action"},
	}
}

// extractUsesDirective extracts the value and optional trailing inline comment
// from a YAML line containing a `uses:` key (either `uses: ...` or `- uses: ...`).
func extractUsesDirective(line string) (spec, comment string, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", "", false
	}

	if strings.HasPrefix(trimmed, "-") {
		rest := strings.TrimSpace(trimmed[1:])
		if !strings.HasPrefix(rest, "uses:") {
			return "", "", false
		}
		trimmed = rest
	} else if !strings.HasPrefix(trimmed, "uses:") {
		return "", "", false
	}

	raw := strings.TrimSpace(strings.TrimPrefix(trimmed, "uses:"))
	if raw == "" {
		return "", "", false
	}

	// Split inline comment outside quotes.
	if idx := strings.Index(raw, "#"); idx >= 0 {
		comment = strings.TrimSpace(raw[idx+1:])
		raw = strings.TrimSpace(raw[:idx])
	}

	spec = strings.Trim(raw, `"'`)
	if spec == "" {
		return "", "", false
	}
	return spec, comment, true
}

// parseActionUsesSpec splits an action reference like
// "github/codeql-action/init@v3.25.0" into repoName ("github/codeql-action"),
// owner ("github"), and ref ("v3.25.0"). Local actions, Docker actions, and
// dynamic expressions are skipped.
func parseActionUsesSpec(spec string) (repoName, owner, ref string, ok bool) {
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") ||
		strings.HasPrefix(spec, "docker://") || strings.Contains(spec, "${{") {
		return "", "", "", false
	}

	atIdx := strings.LastIndexByte(spec, '@')
	if atIdx <= 0 || atIdx == len(spec)-1 {
		return "", "", "", false
	}

	actionPath := strings.TrimSpace(spec[:atIdx])
	ref = strings.TrimSpace(spec[atIdx+1:])
	if actionPath == "" || ref == "" {
		return "", "", "", false
	}

	parts := strings.Split(actionPath, "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", false
	}
	owner = parts[0]
	repoName = parts[0] + "/" + parts[1]
	return repoName, owner, ref, true
}

func isMutableActionBranch(ref string) bool {
	switch strings.ToLower(strings.TrimSpace(ref)) {
	case "main", "master", "head":
		return true
	default:
		return false
	}
}

// extractActionVersion returns a normalized numeric version string (without
// leading "v") for OSV comparison. For 40-char commit SHAs, it checks the
// trailing comment (e.g. `# v7.0.1` or `# v3` — standard Renovate/Dependabot
// convention). Returns "" if no version can be determined.
func extractActionVersion(ref, comment string) string {
	if isHexSHA40(ref) {
		return parseVersionToken(comment)
	}
	return parseVersionToken(ref)
}

func isHexSHA40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLowerHex := c >= 'a' && c <= 'f'
		isUpperHex := c >= 'A' && c <= 'F'
		if !isDigit && !isLowerHex && !isUpperHex {
			return false
		}
	}
	return true
}

// parseVersionToken finds the first semver-like token (e.g. "v4.1.0", "4.1.0",
// "v45") in s and returns it without the leading "v".
func parseVersionToken(s string) string {
	for _, field := range strings.Fields(s) {
		tok := strings.Trim(field, "(),;:\"'")
		tok = strings.TrimPrefix(tok, "v")
		tok = strings.TrimPrefix(tok, "V")
		if tok == "" {
			continue
		}
		if _, _, ok := parseActionSemver(tok); ok {
			return tok
		}
	}
	return ""
}

// actionSemver holds parsed numeric version components for GitHub Actions
// version range comparison. majorOnly is true for floating major tags like "v4".
type actionSemver struct {
	major     int
	minor     int
	patch     int
	majorOnly bool
}

func parseActionSemver(raw string) (actionSemver, string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if s == "" {
		return actionSemver{}, "", false
	}
	// Strip prerelease/build suffix for numeric comparison.
	core := s
	if idx := strings.IndexAny(core, "-+"); idx >= 0 {
		core = core[:idx]
	}
	parts := strings.Split(core, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return actionSemver{}, "", false
	}

	nums := make([]int, len(parts))
	for i, p := range parts {
		if p == "" {
			return actionSemver{}, "", false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return actionSemver{}, "", false
		}
		nums[i] = n
	}

	v := actionSemver{major: nums[0], majorOnly: len(nums) == 1}
	if len(nums) >= 2 {
		v.minor = nums[1]
	}
	if len(nums) == 3 {
		v.patch = nums[2]
	}
	return v, s, true
}

func compareActionSemver(a, b actionSemver) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	return 0
}

// osvGitHubActionAffected evaluates whether a GitHub Actions version is
// affected by an OSV vulnerability record. OSV.dev indexes GitHub Actions
// advisories with ECOSYSTEM ranges that are not server-side evaluated by
// /v1/querybatch when a version is supplied, so we match them client-side.
func osvGitHubActionAffected(vuln *osvVulnerability, pkgName, version string) bool {
	ver, norm, ok := parseActionSemver(version)
	if !ok {
		return false
	}

	for _, aff := range vuln.Affected {
		if !strings.EqualFold(aff.Package.Ecosystem, "GitHub Actions") ||
			!strings.EqualFold(aff.Package.Name, pkgName) {
			continue
		}

		for _, exact := range aff.Versions {
			cleaned := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(exact), "v"), "V")
			if cleaned == norm {
				return true
			}
		}

		var lastKnownRange string
		if aff.DatabaseSpecific != nil {
			lastKnownRange = aff.DatabaseSpecific.LastKnownAffectedVersionRange
		}
		for _, r := range aff.Ranges {
			if actionVersionInEvents(ver, r.Events, lastKnownRange) {
				return true
			}
		}
	}
	return false
}

func actionVersionInEvents(ver actionSemver, events []osvEvent, lastKnownRange string) bool {
	var introduced *actionSemver

	for _, ev := range events {
		if ev.Introduced != "" {
			introduced = parseIntroducedVersion(ev.Introduced)
			continue
		}
		if introduced == nil {
			continue
		}
		if bound, inclusive, ok := parseEventUpperBound(ev); ok {
			if actionMatchesBoundedRange(ver, *introduced, bound, inclusive) {
				return true
			}
			introduced = nil
		}
	}

	if introduced == nil {
		return false
	}
	return actionMatchesOpenRange(ver, *introduced, lastKnownRange)
}

func parseIntroducedVersion(raw string) *actionSemver {
	if raw == "0" {
		return &actionSemver{}
	}
	v, _, ok := parseActionSemver(raw)
	if !ok {
		return nil
	}
	return &v
}

func parseEventUpperBound(ev osvEvent) (bound actionSemver, inclusive, ok bool) {
	if ev.Fixed != "" {
		v, _, parsed := parseActionSemver(ev.Fixed)
		return v, false, parsed
	}
	if ev.LastAffected != "" {
		v, _, parsed := parseActionSemver(ev.LastAffected)
		return v, true, parsed
	}
	return actionSemver{}, false, false
}

func actionMatchesOpenRange(ver, introduced actionSemver, lastKnownRange string) bool {
	if bound, inclusive, ok := parseUpperBoundConstraint(lastKnownRange); ok {
		return actionMatchesBoundedRange(ver, introduced, bound, inclusive)
	}
	if ver.majorOnly {
		return ver.major >= introduced.major
	}
	return compareActionSemver(ver, introduced) >= 0
}

func parseUpperBoundConstraint(constraint string) (bound actionSemver, inclusive, ok bool) {
	s := strings.TrimSpace(constraint)
	switch {
	case strings.HasPrefix(s, "<="):
		v, _, parsed := parseActionSemver(strings.TrimSpace(strings.TrimPrefix(s, "<=")))
		return v, true, parsed
	case strings.HasPrefix(s, "<"):
		v, _, parsed := parseActionSemver(strings.TrimSpace(strings.TrimPrefix(s, "<")))
		return v, false, parsed
	default:
		return actionSemver{}, false, false
	}
}

// actionMatchesBoundedRange checks whether ver falls inside [intro, bound)
// (inclusiveBound == false for Fixed) or [intro, bound] (inclusiveBound == true
// for LastAffected).
//
// For floating major-only tags like "v4", the tag tracks the latest 4.x.x
// release, so it is only treated as affected when no fix exists within that
// major line (i.e., bound.major > ver.major).
func actionMatchesBoundedRange(ver, intro, bound actionSemver, inclusiveBound bool) bool {
	if ver.majorOnly {
		return ver.major >= intro.major && bound.major > ver.major
	}
	if compareActionSemver(ver, intro) < 0 {
		return false
	}
	cmp := compareActionSemver(ver, bound)
	if inclusiveBound {
		return cmp <= 0
	}
	return cmp < 0
}
