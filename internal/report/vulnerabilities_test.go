// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package report

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/signal"
)

func TestVulnerabilitiesSection_RenderAndMetricsCheck(t *testing.T) {
	sec := &vulnerabilitiesSection{}
	assert.Equal(t, "vulnerabilities", sec.Name())

	// Missing vuln collector returns ErrMetricsNotAvailable.
	err := sec.Analyze(&signal.ScanResult{})
	assert.ErrorIs(t, err, ErrMetricsNotAvailable)

	// With vuln signals, sorts by descending confidence and renders table.
	res := &signal.ScanResult{
		Results: []signal.CollectorResult{{Collector: "vuln"}},
		Signals: []signal.RawSignal{
			{Source: "vuln", Kind: "vulnerable-dependency", FilePath: "go.mod", Title: "Vulnerable dependency: a@1.0.0 [CVE-1]", Confidence: 0.55},
			{Source: "vuln", Kind: "vulnerable-dependency", FilePath: "pnpm-lock.yaml", Title: "Vulnerable dependency: b@2.0.0 [CVE-2]", Confidence: 0.90},
		},
	}
	require.NoError(t, sec.Analyze(res))

	var buf bytes.Buffer
	require.NoError(t, sec.Render(&buf))
	out := buf.String()
	assert.Contains(t, out, "Vulnerabilities")
	assert.Contains(t, out, "Total: 2 (high: 1, medium: 1, low: 0)")
	assert.Contains(t, out, "CVE-2")
	assert.Contains(t, out, "pnpm-lock.yaml")
}
