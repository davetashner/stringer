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
	"strings"

	"github.com/davetashner/stringer/internal/signal"
)

// eolImageRule describes an end-of-life base image release and recommended replacement.
type eolImageRule struct {
	prefixes    []string
	recommended string
}

// eolBaseImages maps canonical Docker official image names to release tag
// prefixes that have reached end-of-life and no longer receive upstream
// security patches.
var eolBaseImages = map[string]eolImageRule{
	"node": {
		prefixes:    []string{"10", "12", "14", "16", "18", "19", "21"},
		recommended: "node:22-alpine (or node:22-slim)",
	},
	"python": {
		prefixes:    []string{"2", "3.6", "3.7", "3.8", "3.9"},
		recommended: "python:3.12-slim (or python:3.13-slim)",
	},
	"ubuntu": {
		prefixes:    []string{"14.04", "16.04", "18.04", "20.04", "trusty", "xenial", "bionic", "focal"},
		recommended: "ubuntu:24.04",
	},
	"debian": {
		prefixes:    []string{"8", "9", "10", "jessie", "stretch", "buster"},
		recommended: "debian:bookworm-slim (or debian:trixie-slim)",
	},
	"alpine": {
		prefixes:    []string{"3.10", "3.11", "3.12", "3.13", "3.14", "3.15", "3.16", "3.17", "3.18"},
		recommended: "alpine:3.21 (or alpine:3.22)",
	},
	"golang": {
		prefixes:    []string{"1.16", "1.17", "1.18", "1.19", "1.20", "1.21", "1.22"},
		recommended: "golang:1.24 (or newer)",
	},
	"ruby": {
		prefixes:    []string{"2.6", "2.7", "3.0", "3.1"},
		recommended: "ruby:3.3-slim (or ruby:3.4-slim)",
	},
	"php": {
		prefixes:    []string{"7.3", "7.4", "8.0", "8.1"},
		recommended: "php:8.3 (or php:8.4)",
	},
}

var dockerSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"target":       true,
	".venv":        true,
	"venv":         true,
	"dist":         true,
	"build":        true,
}

// scanDockerfiles walks repoPath up to depth 3 for Dockerfile / Containerfile
// manifests and returns static signals for any FROM instruction referencing an
// end-of-life base image.
func scanDockerfiles(repoPath string) []signal.RawSignal {
	files := findDockerfiles(repoPath)
	if len(files) == 0 {
		return nil
	}

	var signals []signal.RawSignal
	for _, rel := range files {
		data, err := FS.ReadFile(filepath.Join(repoPath, filepath.FromSlash(rel)))
		if err != nil {
			slog.Warn("vuln: reading Dockerfile", "file", rel, "error", err)
			continue
		}
		signals = append(signals, parseDockerfileEOL(rel, data)...)
	}
	return signals
}

func findDockerfiles(repoPath string) []string {
	var files []string
	_ = FS.WalkDir(repoPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip inaccessible paths
		}
		if path == repoPath {
			return nil
		}

		rel, relErr := relSlash(repoPath, path)
		if relErr != nil {
			return nil
		}

		if d.IsDir() {
			if dockerSkipDirs[d.Name()] || strings.Count(rel, "/") >= 3 {
				return fs.SkipDir
			}
			return nil
		}

		if isDockerfileName(d.Name()) {
			files = append(files, rel)
		}
		return nil
	})
	sort.Strings(files)
	return files
}

func isDockerfileName(name string) bool {
	lower := strings.ToLower(name)
	return lower == "dockerfile" ||
		strings.HasPrefix(lower, "dockerfile.") ||
		strings.HasSuffix(lower, ".dockerfile") ||
		lower == "containerfile" ||
		strings.HasPrefix(lower, "containerfile.") ||
		strings.HasSuffix(lower, ".containerfile")
}

// parseDockerfileEOL scans FROM instructions in a Dockerfile/Containerfile and
// emits an eol-base-image signal for each end-of-life base image. Multi-stage
// build stage aliases (`FROM builder`) and ARG-interpolated images are skipped.
func parseDockerfileEOL(relPath string, data []byte) []signal.RawSignal {
	var signals []signal.RawSignal
	stages := make(map[string]bool)
	seen := make(map[string]bool)

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}

		imageRef, stageAlias, ok := parseDockerFromLine(raw)
		if !ok {
			continue
		}
		if stageAlias != "" {
			stages[strings.ToLower(stageAlias)] = true
		}

		// Skip scratch, dynamic ARG expansions, and earlier stage aliases.
		lowerRef := strings.ToLower(imageRef)
		if lowerRef == "scratch" || strings.Contains(imageRef, "$") || stages[lowerRef] {
			continue
		}

		imageName, tag := splitDockerImageTag(imageRef)
		if imageName == "" || tag == "" || strings.EqualFold(tag, "latest") {
			continue
		}

		canonical := canonicalDockerImageName(imageName)
		recommended, isEOL := checkEOLBaseImage(canonical, tag)
		if !isEOL {
			continue
		}

		key := canonical + ":" + strings.ToLower(tag)
		if seen[key] {
			continue
		}
		seen[key] = true

		signals = append(signals, signal.RawSignal{
			Source:   "vuln",
			Kind:     "eol-base-image",
			FilePath: relPath,
			Line:     lineNum,
			Title:    fmt.Sprintf("EOL container base image: %s:%s", canonical, tag),
			Description: fmt.Sprintf(
				"Base image %s:%s in %s has reached end-of-life and no longer receives upstream security patches.\n\nUpgrade the FROM base image to %s.",
				canonical, tag, relPath, recommended,
			),
			Confidence: 0.85,
			Tags:       []string{"security", "docker", "eol-base-image"},
		})
	}

	return signals
}

// parseDockerFromLine parses `FROM [--platform=...] <image> [AS <stage>]`.
func parseDockerFromLine(line string) (imageRef, stageAlias string, ok bool) {
	// Strip inline comment if present.
	if idx := strings.Index(line, " #"); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.EqualFold(fields[0], "FROM") {
		return "", "", false
	}

	idx := 1
	for idx < len(fields) && strings.HasPrefix(fields[idx], "--") {
		idx++
	}
	if idx >= len(fields) {
		return "", "", false
	}

	imageRef = fields[idx]
	if idx+2 < len(fields) && strings.EqualFold(fields[idx+1], "AS") {
		stageAlias = fields[idx+2]
	}
	return imageRef, stageAlias, true
}

// splitDockerImageTag separates an image reference into (name, tag), ignoring
// any @sha256:... digest suffix and registry host port colons.
func splitDockerImageTag(ref string) (name, tag string) {
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		ref = ref[:at]
	}
	lastSlash := strings.LastIndexByte(ref, '/')
	lastColon := strings.LastIndexByte(ref, ':')
	if lastColon <= lastSlash || lastColon == len(ref)-1 {
		return ref, ""
	}
	return ref[:lastColon], ref[lastColon+1:]
}

// canonicalDockerImageName strips common registry mirror prefixes for official
// library images (e.g. "docker.io/library/node" -> "node").
func canonicalDockerImageName(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{
		"docker.io/library/",
		"index.docker.io/library/",
		"public.ecr.aws/docker/library/",
		"mirror.gcr.io/library/",
		"docker.io/",
		"library/",
	} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimPrefix(lower, prefix)
		}
	}
	return lower
}

func checkEOLBaseImage(canonicalName, tag string) (recommended string, isEOL bool) {
	rule, ok := eolBaseImages[canonicalName]
	if !ok {
		return "", false
	}
	lowerTag := strings.ToLower(strings.TrimSpace(tag))
	for _, prefix := range rule.prefixes {
		if tagMatchesVersionPrefix(lowerTag, prefix) {
			return rule.recommended, true
		}
	}
	return "", false
}

// tagMatchesVersionPrefix matches exact tags ("18", "3.9", "focal") or
// suffixed variants ("18-alpine", "18.20.4-slim", "3.9.19-bookworm") without
// false-matching longer version prefixes ("3.9" must not match "3.90").
func tagMatchesVersionPrefix(tag, prefix string) bool {
	if tag == prefix {
		return true
	}
	if !strings.HasPrefix(tag, prefix) {
		return false
	}
	next := tag[len(prefix)]
	return next == '.' || next == '-' || next == '_'
}
