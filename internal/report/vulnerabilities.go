// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package report

import (
	"fmt"
	"io"
	"sort"

	"github.com/davetashner/stringer/internal/signal"
)

const vulnTopN = 15

func init() {
	Register(&vulnerabilitiesSection{})
}

// vulnerabilitiesSection summarizes known dependency vulnerabilities reported
// by the vuln collector.
type vulnerabilitiesSection struct {
	findings []signal.RawSignal
	highCnt  int
	medCnt   int
	lowCnt   int
}

func (s *vulnerabilitiesSection) Name() string { return "vulnerabilities" }
func (s *vulnerabilitiesSection) Description() string {
	return "Known dependency vulnerabilities (CVEs)"
}

func (s *vulnerabilitiesSection) Analyze(result *signal.ScanResult) error {
	vulnRan := false
	for _, cr := range result.Results {
		if cr.Collector == "vuln" && cr.Err == nil {
			vulnRan = true
			break
		}
	}
	if !vulnRan {
		if _, ok := result.Metrics["vuln"]; !ok {
			return fmt.Errorf("vuln: %w", ErrMetricsNotAvailable)
		}
	}

	s.findings = nil
	s.highCnt, s.medCnt, s.lowCnt = 0, 0, 0
	for _, sig := range result.Signals {
		if sig.Source != "vuln" {
			continue
		}
		s.findings = append(s.findings, sig)
		switch {
		case sig.Confidence >= 0.8:
			s.highCnt++
		case sig.Confidence >= 0.5:
			s.medCnt++
		default:
			s.lowCnt++
		}
	}

	sort.SliceStable(s.findings, func(i, j int) bool {
		if s.findings[i].Confidence != s.findings[j].Confidence {
			return s.findings[i].Confidence > s.findings[j].Confidence
		}
		return s.findings[i].Title < s.findings[j].Title
	})
	return nil
}

func (s *vulnerabilitiesSection) Render(w io.Writer) error {
	_, _ = fmt.Fprintf(w, "%s\n", SectionTitle("Vulnerabilities"))
	_, _ = fmt.Fprintf(w, "---------------\n")

	if len(s.findings) == 0 {
		_, _ = fmt.Fprintf(w, "  No known dependency vulnerabilities found.\n\n")
		return nil
	}

	_, _ = fmt.Fprintf(w, "  Total: %d (high: %d, medium: %d, low: %d)\n\n",
		len(s.findings), s.highCnt, s.medCnt, s.lowCnt)

	tbl := NewTable(
		Column{Header: "Finding"},
		Column{Header: "Manifest"},
		Column{Header: "Conf", Align: AlignRight},
	)
	limit := len(s.findings)
	if limit > vulnTopN {
		limit = vulnTopN
	}
	for _, sig := range s.findings[:limit] {
		tbl.AddRow(sig.Title, sig.FilePath, fmt.Sprintf("%.2f", sig.Confidence))
	}
	if err := tbl.Render(w); err != nil {
		return err
	}
	if len(s.findings) > limit {
		_, _ = fmt.Fprintf(w, "  ... and %d more (run 'stringer scan -c vuln' for full list)\n", len(s.findings)-limit)
	}
	_, _ = fmt.Fprintf(w, "\n")
	return nil
}
