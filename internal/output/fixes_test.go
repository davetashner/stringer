// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package output

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/signal"
)

func TestSARIF_AbsentRuleIndexRemappedAndKindsMapped(t *testing.T) {
	// Baseline has a complex-function signal at ruleIndex 0; current scan only
	// has a todo signal. Absent result must remap RuleIndex to a valid index in
	// the current run's rules slice.
	prevSignals := []signal.RawSignal{
		{Source: "complexity", Kind: "complex-function", FilePath: "a.go", Line: 10, Title: "Complex function: foo", Confidence: 0.8},
	}
	sfPrev := NewSARIFFormatter()
	var prevBuf bytes.Buffer
	require.NoError(t, sfPrev.Format(prevSignals, &prevBuf))
	var prevDoc sarifDocument
	require.NoError(t, json.Unmarshal(prevBuf.Bytes(), &prevDoc))

	curSignals := []signal.RawSignal{
		{Source: "todos", Kind: "todo", FilePath: "b.go", Line: 2, Title: "TODO: bar", Confidence: 0.5},
	}
	sfCur := NewSARIFFormatter()
	sfCur.SARIFBaseline = &prevDoc
	var curBuf bytes.Buffer
	require.NoError(t, sfCur.Format(curSignals, &curBuf))

	var curDoc sarifDocument
	require.NoError(t, json.Unmarshal(curBuf.Bytes(), &curDoc))
	require.Len(t, curDoc.Runs, 1)
	rules := curDoc.Runs[0].Tool.Driver.Rules
	for _, r := range curDoc.Runs[0].Results {
		require.GreaterOrEqual(t, r.RuleIndex, 0)
		require.Less(t, r.RuleIndex, len(rules))
		assert.Equal(t, r.RuleID, rules[r.RuleIndex].ID)
	}

	// Verify previously missing kinds map cleanly.
	assert.Equal(t, "vuln", kindToCollector("vulnerable-dependency"))
	assert.Equal(t, "complexity", kindToCollector("complex-function"))
	assert.Equal(t, "deadcode", kindToCollector("unused-function"))
	assert.Equal(t, "duplication", kindToCollector("code-clone"))
	assert.Equal(t, "coupling", kindToCollector("circular-dependency"))
	assert.Equal(t, "docstale", kindToCollector("broken-doc-link"))
}

func TestHTML_ChurnCountAndMultipleWorkspaces(t *testing.T) {
	entries := buildChurnEntries([]signal.RawSignal{
		{Source: "gitlog", Kind: "churn", FilePath: "a.go", Title: "High churn: a.go (25 commits in 90d)"},
		{Source: "gitlog", Kind: "churn", FilePath: "b.go", Title: "High churn: b.go (12 commits in 90d)"},
	})
	require.Len(t, entries, 2)
	assert.Equal(t, "a.go", entries[0].Path)
	assert.Equal(t, 25, entries[0].Count)
	assert.Equal(t, "b.go", entries[1].Path)
	assert.Equal(t, 12, entries[1].Count)

	assert.True(t, hasMultipleWorkspaces([]signal.RawSignal{{Workspace: ""}, {Workspace: "pkg-a"}}))
	assert.False(t, hasMultipleWorkspaces([]signal.RawSignal{{Workspace: "pkg-a"}, {Workspace: "pkg-a"}}))
}

func TestMarkdown_PriorityDistributionHonorsExplicitPriority(t *testing.T) {
	p1 := 1
	dist := priorityDistribution([]signal.RawSignal{
		{Confidence: 0.3, Priority: &p1},
		{Confidence: 0.5},
	})
	assert.Equal(t, [4]int{1, 0, 1, 0}, dist)
}
