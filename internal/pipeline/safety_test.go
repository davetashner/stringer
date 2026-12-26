// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package pipeline

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/collector"
	"github.com/davetashner/stringer/internal/signal"
)

type stubMinConfCollector struct {
	name    string
	signals []signal.RawSignal
	gotExcl []string
}

func (s *stubMinConfCollector) Name() string { return s.name }
func (s *stubMinConfCollector) Collect(_ context.Context, _ string, opts signal.CollectorOpts) ([]signal.RawSignal, error) {
	s.gotExcl = append([]string(nil), opts.ExcludePatterns...)
	return s.signals, nil
}

func TestPipeline_EnforcesPerCollectorMinConfidence(t *testing.T) {
	c := &stubMinConfCollector{
		name: "stub",
		signals: []signal.RawSignal{
			{Source: "stub", Kind: "todo", FilePath: "a.go", Title: "low", Confidence: 0.3},
			{Source: "stub", Kind: "todo", FilePath: "b.go", Title: "high", Confidence: 0.8},
		},
	}
	cfg := signal.ScanConfig{
		RepoPath: ".",
		CollectorOpts: map[string]signal.CollectorOpts{
			"stub": {MinConfidence: 0.5},
		},
	}
	p := NewWithCollectors(cfg, []collector.Collector{c})
	res, err := p.Run(context.Background())
	require.NoError(t, err)
	require.Len(t, res.Signals, 1)
	assert.Equal(t, "high", res.Signals[0].Title)
}

func TestPipeline_ExcludePatternsNoRace(t *testing.T) {
	// Preallocate spare capacity on global ExcludePatterns to trigger the classic
	// concurrent append data race under -race if slices are not copied.
	globalExcl := make([]string, 1, 10)
	globalExcl[0] = "vendor/**"

	c1 := &stubMinConfCollector{name: "c1"}
	c2 := &stubMinConfCollector{name: "c2"}
	c3 := &stubMinConfCollector{name: "c3"}

	cfg := signal.ScanConfig{
		RepoPath:        ".",
		ExcludePatterns: globalExcl,
		CollectorOpts: map[string]signal.CollectorOpts{
			"c1": {ExcludePatterns: []string{"a/**"}},
			"c2": {ExcludePatterns: []string{"b/**"}},
			"c3": {ExcludePatterns: []string{"c/**"}},
		},
	}
	p := NewWithCollectors(cfg, []collector.Collector{c1, c2, c3})
	_, err := p.Run(context.Background())
	require.NoError(t, err)

	assert.Equal(t, []string{"vendor/**", "a/**"}, c1.gotExcl)
	assert.Equal(t, []string{"vendor/**", "b/**"}, c2.gotExcl)
	assert.Equal(t, []string{"vendor/**", "c/**"}, c3.gotExcl)
}

func TestBoostColocatedSignals_DirectoryScopedLotteryRisk(t *testing.T) {
	signals := []signal.RawSignal{
		{Kind: "complex-function", FilePath: "internal/foo/bar.go", Confidence: 0.60},
		{Kind: "todo", FilePath: "internal/foo/sub/baz.go", Confidence: 0.50},
		{Kind: "todo", FilePath: "internal/other/x.go", Confidence: 0.50},
		{Kind: "low-lottery-risk", FilePath: "internal/foo", Confidence: 0.70},
	}
	BoostColocatedSignals(signals)

	assert.InDelta(t, 0.65, signals[0].Confidence, 1e-9)
	assert.InDelta(t, 0.55, signals[1].Confidence, 1e-9)
	assert.InDelta(t, 0.50, signals[2].Confidence, 1e-9)
	assert.InDelta(t, 0.70, signals[3].Confidence, 1e-9)
}

func TestBoostColocatedSignals_RootDotLotteryRisk(t *testing.T) {
	signals := []signal.RawSignal{
		{Kind: "todo", FilePath: "main.go", Confidence: 0.50},
		{Kind: "low-lottery-risk", FilePath: ".", Confidence: 0.70},
	}
	BoostColocatedSignals(signals)

	assert.InDelta(t, 0.55, signals[0].Confidence, 1e-9)
	assert.InDelta(t, 0.70, signals[1].Confidence, 1e-9)
}

func TestApplyMaxIssues(t *testing.T) {
	sigs := []signal.RawSignal{
		{Title: "low", Confidence: 0.3},
		{Title: "mid", Confidence: 0.6},
		{Title: "high", Confidence: 0.9},
	}
	got := ApplyMaxIssues(sigs, 2)
	require.Len(t, got, 2)
	assert.Equal(t, "high", got[0].Title)
	assert.Equal(t, "mid", got[1].Title)

	assert.Len(t, ApplyMaxIssues(sigs, 0), 3)
	assert.Len(t, ApplyMaxIssues(sigs, 10), 3)
}
