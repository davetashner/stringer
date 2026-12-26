// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"bufio"
	"bytes"
	"path/filepath"
	"strings"
)

// loadGeneratedGitAttributes parses <gitRoot>/.gitattributes and returns
// patterns marked as generated (linguist-generated, linguist-generated=true,
// or -diff). Missing or unreadable .gitattributes files return nil.
func loadGeneratedGitAttributes(gitRoot string) []string {
	data, err := FS.ReadFile(filepath.Join(gitRoot, ".gitattributes"))
	if err != nil {
		return nil
	}

	var patterns []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if hasGeneratedGitAttr(fields[1:]) {
			patterns = append(patterns, strings.TrimPrefix(fields[0], "/"))
		}
	}
	return patterns
}

func hasGeneratedGitAttr(attrs []string) bool {
	generated := false
	for _, attr := range attrs {
		switch attr {
		case "linguist-generated", "linguist-generated=true", "-diff":
			generated = true
		case "linguist-generated=false", "-linguist-generated", "diff":
			generated = false
		}
	}
	return generated
}

// isChurnGenerated reports whether relPath should be excluded from churn
// signals and hotspot rankings because it is marked generated in
// .gitattributes or carries a generated-file header on disk.
func isChurnGenerated(gitRoot, relPath string, attrPatterns []string) bool {
	norm := filepath.ToSlash(relPath)
	if len(attrPatterns) > 0 && shouldExclude(norm, attrPatterns) {
		return true
	}
	if gitRoot == "" {
		return false
	}
	return isGeneratedFile(filepath.Join(gitRoot, filepath.FromSlash(norm)))
}
