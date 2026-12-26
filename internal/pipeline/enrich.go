// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package pipeline

import (
	"path"
	"strings"

	"github.com/davetashner/stringer/internal/signal"
)

// boostRule maps a signal kind to the confidence boost applied when a signal
// co-locates with that kind in the same file (or, for directory-scoped kinds
// such as low-lottery-risk, inside that directory).
type boostRule struct {
	Kind      string
	Boost     float64
	DirScoped bool
}

// boostRules defines which signal kinds trigger confidence boosts and by how
// much. A signal is never boosted by its own kind (no self-boost).
var boostRules = []boostRule{
	{Kind: "churn", Boost: 0.10},
	{Kind: "vulnerable-dependency", Boost: 0.05},
	{Kind: "low-lottery-risk", Boost: 0.05, DirScoped: true},
}

// BoostColocatedSignals applies cross-collector confidence boosts to signals
// that share a file with certain risk-indicator kinds, or sit inside a
// directory flagged by a directory-scoped risk kind (e.g. low-lottery-risk).
// The index is built once before iteration so boosted signals cannot create
// new eligibility (no cascading). A signal is never boosted by its own kind.
func BoostColocatedSignals(signals []signal.RawSignal) {
	if len(signals) == 0 {
		return
	}

	fileKinds, dirKinds := buildBoostIndexes(signals)

	for i := range signals {
		s := &signals[i]
		if s.FilePath == "" {
			continue
		}
		if boost := computeBoost(s.FilePath, s.Kind, fileKinds, dirKinds); boost > 0 {
			s.Confidence += boost
			if s.Confidence > 1.0 {
				s.Confidence = 1.0
			}
		}
	}
}

func buildBoostIndexes(signals []signal.RawSignal) (map[string]map[string]bool, map[string]map[string]bool) {
	fileKinds := make(map[string]map[string]bool)
	dirKinds := make(map[string]map[string]bool)

	dirScoped := make(map[string]bool)
	for _, r := range boostRules {
		if r.DirScoped {
			dirScoped[r.Kind] = true
		}
	}

	for _, s := range signals {
		if s.FilePath == "" {
			continue
		}
		clean := path.Clean(strings.ReplaceAll(s.FilePath, "\\", "/"))
		if fileKinds[clean] == nil {
			fileKinds[clean] = make(map[string]bool)
		}
		fileKinds[clean][s.Kind] = true

		if dirScoped[s.Kind] {
			if dirKinds[clean] == nil {
				dirKinds[clean] = make(map[string]bool)
			}
			dirKinds[clean][s.Kind] = true
		}
	}
	return fileKinds, dirKinds
}

func computeBoost(filePath, sigKind string, fileKinds, dirKinds map[string]map[string]bool) float64 {
	clean := path.Clean(strings.ReplaceAll(filePath, "\\", "/"))
	kinds := fileKinds[clean]

	var totalBoost float64
	for _, rule := range boostRules {
		if sigKind == rule.Kind {
			continue // no self-boost
		}
		if kinds[rule.Kind] || (rule.DirScoped && matchesDirKind(clean, rule.Kind, dirKinds)) {
			totalBoost += rule.Boost
		}
	}
	return totalBoost
}

// matchesDirKind reports whether any ancestor directory of cleanPath (including
// "." for repo-root signals) carries kind in dirKinds.
func matchesDirKind(cleanPath, kind string, dirKinds map[string]map[string]bool) bool {
	if len(dirKinds) == 0 {
		return false
	}
	dir := path.Dir(cleanPath)
	for {
		if dirKinds[dir][kind] {
			return true
		}
		if dir == "." || dir == "/" {
			return false
		}
		parent := path.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}
