// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package main

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fatih/color"
	"github.com/spf13/cobra"

	"github.com/davetashner/stringer/internal/collector"
	_ "github.com/davetashner/stringer/internal/collectors"
	"github.com/davetashner/stringer/internal/config"
	"github.com/davetashner/stringer/internal/output"
	"github.com/davetashner/stringer/internal/pipeline"
	"github.com/davetashner/stringer/internal/report"
	"github.com/davetashner/stringer/internal/signal"
)

// Report-specific flag values.
var (
	reportCollectors        string
	reportSections          string
	reportOutput            string
	reportFormat            string
	reportGitDepth          int
	reportGitSince          string
	reportAnonymize         string
	reportExcludeCollectors string
	reportCollectorTimeout  string
	reportPaths             []string
	reportNoLLM             bool
	reportWorkspace         string
	reportNoWorkspaces      bool
)

// reportCmd is the subcommand for generating a repository health report.
var reportCmd = &cobra.Command{
	Use:   "report [path]",
	Short: "Generate a human-readable health dashboard",
	Long: `Analyze a repository and display a health dashboard with lottery risk,
code churn hotspots, TODO age, and coverage gaps.

For machine-readable output to import into an issue tracker, use 'stringer scan' instead.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runReport,
}

func init() {
	reportCmd.Flags().StringVarP(&reportCollectors, "collectors", "c", "", "comma-separated list of collectors to run")
	reportCmd.Flags().StringVar(&reportSections, "sections", "", "comma-separated list of report sections to include")
	reportCmd.Flags().StringVarP(&reportOutput, "output", "o", "", "output file path (default: stdout)")
	reportCmd.Flags().StringVarP(&reportFormat, "format", "f", "", "output format (json, html-dir)")
	reportCmd.Flags().IntVar(&reportGitDepth, "git-depth", 0, "max commits to examine (default 1000)")
	reportCmd.Flags().StringVar(&reportGitSince, "git-since", "", "only examine commits after this duration (e.g., 90d, 6m, 1y)")
	reportCmd.Flags().StringVar(&reportAnonymize, "anonymize", "auto", "anonymize author names: auto, always, or never")
	reportCmd.Flags().StringVarP(&reportExcludeCollectors, "exclude-collectors", "x", "", "comma-separated list of collectors to skip")
	reportCmd.Flags().StringVar(&reportCollectorTimeout, "collector-timeout", "", "per-collector timeout (e.g. 60s, 2m); 0 or empty = no timeout")
	reportCmd.Flags().StringSliceVar(&reportPaths, "paths", nil, "restrict scanning to specific files or directories (comma-separated)")
	reportCmd.Flags().BoolVar(&reportNoLLM, "no-llm", false, "skip LLM clustering pass (noop for MVP)")
	reportCmd.Flags().StringVar(&reportWorkspace, "workspace", "", "report only named workspace(s) (comma-separated)")
	reportCmd.Flags().BoolVar(&reportNoWorkspaces, "no-workspaces", false, "disable monorepo auto-detection, scan root as single directory")
}

func runReport(cmd *cobra.Command, args []string) error {
	// 0. Validate --format flag.
	if reportFormat != "" && reportFormat != "json" && reportFormat != "html-dir" {
		return fmt.Errorf("stringer: unsupported report format %q (supported: json, html-dir)", reportFormat)
	}

	// 1. Parse path argument.
	repoPath := "."
	if len(args) > 0 {
		repoPath = args[0]
	}

	absPath, err := cmdFS.Abs(repoPath)
	if err != nil {
		return fmt.Errorf("stringer: cannot resolve path %q (%v)", repoPath, err)
	}

	absPath, err = cmdFS.EvalSymlinks(absPath)
	if err != nil {
		return fmt.Errorf("stringer: cannot resolve path %q (%v)", repoPath, err)
	}

	info, err := cmdFS.Stat(absPath)
	if err != nil {
		return fmt.Errorf("stringer: path %q does not exist", repoPath)
	}
	if !info.IsDir() {
		return fmt.Errorf("stringer: %q is not a directory", repoPath)
	}

	// Walk up to find .git root for subdirectory scans.
	gitRoot := absPath
	for {
		if _, err := cmdFS.Stat(filepath.Join(gitRoot, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(gitRoot)
		if parent == gitRoot {
			gitRoot = absPath
			break
		}
		gitRoot = parent
	}

	// 2. Detect workspaces.
	workspaces := resolveWorkspaces(absPath, reportNoWorkspaces, reportWorkspace)

	// 3. Run pipeline per workspace and aggregate results.
	var (
		result         = &signal.ScanResult{Metrics: make(map[string]any)}
		collectorNames []string
	)
	for _, ws := range workspaces {
		wsPath := ws.Path
		if ws.Name != "" {
			slog.Info("scanning workspace for report", "name", ws.Name, "path", ws.Rel)
		}

		// Parse collectors flag.
		var collectors []string
		if reportCollectors != "" {
			collectors = strings.Split(reportCollectors, ",")
			for i := range collectors {
				collectors[i] = strings.TrimSpace(collectors[i])
			}
		}
		collectors = applyReportCollectorExclusions(collectors, reportExcludeCollectors)

		fileCfg, err := config.LoadEffective(wsPath)
		if err != nil {
			return fmt.Errorf("stringer: failed to load %s (%v)", config.FileName, err)
		}
		if err := config.Validate(fileCfg); err != nil {
			return fmt.Errorf("stringer: %v", err)
		}

		scanCfg := signal.ScanConfig{
			RepoPath:   wsPath,
			Collectors: collectors,
			NoLLM:      reportNoLLM,
		}
		scanCfg = config.Merge(fileCfg, scanCfg)

		if gitRoot != wsPath {
			if scanCfg.CollectorOpts == nil {
				scanCfg.CollectorOpts = make(map[string]signal.CollectorOpts)
			}
			for _, name := range []string{"todos", "gitlog", "lotteryrisk"} {
				co := scanCfg.CollectorOpts[name]
				co.GitRoot = gitRoot
				scanCfg.CollectorOpts[name] = co
			}
		}

		applyFlagOverrides(&scanCfg, flagOverrides{
			GitDepth:         reportGitDepth,
			GitSince:         reportGitSince,
			Anonymize:        reportAnonymize,
			AnonymizeChanged: cmd.Flags().Changed("anonymize"),
			CollectorTimeout: reportCollectorTimeout,
			Paths:            reportPaths,
		})
		applyWorkspaceMembers(&scanCfg, ws, gitRoot)

		p, err := pipeline.New(scanCfg)
		if err != nil {
			available := collector.List()
			sort.Strings(available)
			return fmt.Errorf("stringer: %v (available: %s)", err, strings.Join(available, ", "))
		}

		cn := scanCfg.Collectors
		if len(cn) == 0 {
			cn = collector.List()
			sort.Strings(cn)
		}
		if collectorNames == nil {
			collectorNames = cn
		}
		slog.Info("generating report", "collectors", len(cn))
		p.SetProgress(collectorProgressLogger(ws.Name))

		wsResult, err := p.Run(cmd.Context())
		if err != nil {
			return fmt.Errorf("stringer: report failed (%v)", err)
		}

		stampWorkspace(ws, wsResult.Signals)
		for i := range wsResult.Results {
			stampWorkspace(ws, wsResult.Results[i].Signals)
		}

		result.Signals = append(result.Signals, wsResult.Signals...)
		result.Results = append(result.Results, wsResult.Results...)
		result.Duration += wsResult.Duration
		for k, v := range wsResult.Metrics {
			result.Metrics[k] = v
		}
	}

	// 4. Load scan history for trend section.
	loadAndInjectHistory(absPath, result)

	// 5. Render report.

	// Directory formatters write to a directory instead of a stream.
	if reportFormat == "html-dir" {
		if reportOutput == "" {
			return fmt.Errorf("stringer: html-dir format requires --output (-o) flag to specify output directory")
		}
		formatter, fmtErr := output.GetFormatter("html-dir")
		if fmtErr != nil {
			return fmt.Errorf("stringer: %v", fmtErr)
		}
		df := formatter.(output.DirectoryFormatter) //nolint:errcheck // registered as DirectoryFormatter
		if err := df.FormatDir(result.Signals, reportOutput); err != nil {
			return fmt.Errorf("stringer: formatting failed (%v)", err)
		}
		slog.Info("report complete", "signals", len(result.Signals), "duration", result.Duration)
		return nil
	}

	w := cmd.OutOrStdout()
	if reportOutput != "" {
		f, createErr := cmdFS.Create(reportOutput)
		if createErr != nil {
			return fmt.Errorf("stringer: cannot create output file %q (%v)", reportOutput, createErr)
		}
		defer f.Close() //nolint:errcheck // best-effort close on output file
		w = f
	}

	// Parse --sections flag.
	var sections []string
	if reportSections != "" {
		sections = strings.Split(reportSections, ",")
		for i := range sections {
			sections[i] = strings.TrimSpace(sections[i])
		}
	}

	if reportFormat == "json" {
		if err := report.RenderJSON(result, absPath, collectorNames, sections, w); err != nil {
			return fmt.Errorf("stringer: rendering failed (%v)", err)
		}
	} else {
		if err := renderReport(result, absPath, collectorNames, sections, w); err != nil {
			return fmt.Errorf("stringer: rendering failed (%v)", err)
		}
	}

	// 6. Save scan history (best-effort).
	if err := saveHistory(absPath, result, workspaces); err != nil {
		slog.Warn("failed to save scan history", "error", err)
	}

	slog.Info("report complete", "signals", len(result.Signals), "duration", result.Duration)
	return nil
}

// renderReport writes a terminal-friendly summary of the scan results.
func renderReport(result *signal.ScanResult, repoPath string, collectorNames []string, sections []string, w interface{ Write([]byte) (int, error) }) error {
	// Header.
	bold := color.New(color.Bold)
	_, _ = bold.Fprintf(w, "Stringer Report\n")
	_, _ = bold.Fprintf(w, "===============\n\n")
	_, _ = fmt.Fprintf(w, "Repository: %s\n", repoPath)
	_, _ = fmt.Fprintf(w, "Generated:  %s\n", time.Now().Format(time.RFC3339))
	_, _ = fmt.Fprintf(w, "Duration:   %s\n", result.Duration.Round(time.Millisecond))
	_, _ = fmt.Fprintf(w, "Collectors: %s\n\n", strings.Join(collectorNames, ", "))

	// Per-collector summary.
	_, _ = fmt.Fprintf(w, "Collector Results\n")
	_, _ = fmt.Fprintf(w, "-----------------\n")
	for _, cr := range result.Results {
		status := fmt.Sprintf("%d signals", len(cr.Signals))
		if cr.Err != nil {
			status = fmt.Sprintf("error: %v", cr.Err)
		}
		metricsStatus := "no"
		if cr.Metrics != nil {
			metricsStatus = "yes"
		}
		_, _ = fmt.Fprintf(w, "  %-15s %s (%s, metrics: %s)\n",
			cr.Collector, status, cr.Duration.Round(time.Millisecond), metricsStatus)
	}

	// Signal summary.
	_, _ = fmt.Fprintf(w, "\nSignal Summary\n")
	_, _ = fmt.Fprintf(w, "--------------\n")
	_, _ = fmt.Fprintf(w, "  Total signals: %d\n", len(result.Signals))

	// Count by kind.
	kindCounts := make(map[string]int)
	for _, sig := range result.Signals {
		kindCounts[sig.Kind]++
	}
	if len(kindCounts) > 0 {
		kinds := make([]string, 0, len(kindCounts))
		for k := range kindCounts {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		_, _ = fmt.Fprintf(w, "  By kind:\n")
		for _, k := range kinds {
			_, _ = fmt.Fprintf(w, "    %-20s %d\n", k, kindCounts[k])
		}
	}

	// Report sections.
	sectionNames := resolveSections(sections, w)
	for _, name := range sectionNames {
		sec := report.Get(name)
		if sec == nil {
			continue // warning already printed by resolveSections
		}

		if err := sec.Analyze(result); err != nil {
			if errors.Is(err, report.ErrMetricsNotAvailable) {
				_, _ = fmt.Fprintf(w, "\n%s: skipped (collector not run)\n", sec.Name())
				continue
			}
			return fmt.Errorf("section %s: %w", name, err)
		}

		_, _ = fmt.Fprintf(w, "\n")
		if err := sec.Render(w); err != nil {
			return fmt.Errorf("section %s render: %w", name, err)
		}
	}

	_, _ = fmt.Fprintf(w, "\n")
	return nil
}

// resolveSections determines which sections to run. If filter is empty, all
// registered sections are used. Unknown names produce a warning.
func resolveSections(filter []string, w interface{ Write([]byte) (int, error) }) []string {
	if len(filter) == 0 {
		return report.List()
	}

	available := make(map[string]bool)
	for _, name := range report.List() {
		available[name] = true
	}

	var names []string
	for _, name := range filter {
		if !available[name] {
			_, _ = fmt.Fprintf(w, "\nWarning: unknown section %q (available: %s)\n",
				name, strings.Join(report.List(), ", "))
			continue
		}
		names = append(names, name)
	}
	return names
}

// applyReportCollectorExclusions removes excluded collectors from the include list.
// If include is empty, it starts from the full registry (collector.List()).
func applyReportCollectorExclusions(include []string, exclude string) []string {
	if exclude == "" {
		return include
	}
	skip := make(map[string]bool)
	for _, name := range strings.Split(exclude, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			skip[name] = true
		}
	}
	if len(include) == 0 {
		include = collector.List()
	}
	var result []string
	for _, name := range include {
		if !skip[name] {
			result = append(result, name)
		}
	}
	return result
}
