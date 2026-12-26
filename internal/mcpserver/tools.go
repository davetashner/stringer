// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package mcpserver

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/davetashner/stringer/internal/baseline"
	"github.com/davetashner/stringer/internal/beads"
	"github.com/davetashner/stringer/internal/collector"
	_ "github.com/davetashner/stringer/internal/collectors"
	"github.com/davetashner/stringer/internal/config"
	strcontext "github.com/davetashner/stringer/internal/context"
	"github.com/davetashner/stringer/internal/docs"
	"github.com/davetashner/stringer/internal/output"
	"github.com/davetashner/stringer/internal/pipeline"
	"github.com/davetashner/stringer/internal/redact"
	"github.com/davetashner/stringer/internal/report"
	"github.com/davetashner/stringer/internal/signal"
	"github.com/davetashner/stringer/internal/state"
)

// redactErr strips sensitive values (e.g. tokens, API keys) from error
// messages before they are returned to MCP clients.
func redactErr(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s", redact.String(err.Error()))
}

// ScanInput is the input schema for the stringer scan MCP tool.
type ScanInput struct {
	Path              string   `json:"path" jsonschema:"Repository path to scan (defaults to current directory)"`
	Collectors        string   `json:"collectors,omitempty" jsonschema:"Comma-separated list of collectors to run (default: all)"`
	ExcludeCollectors string   `json:"exclude_collectors,omitempty" jsonschema:"Comma-separated list of collectors to skip"`
	Format            string   `json:"format,omitempty" jsonschema:"Output format: json, beads, markdown, sarif, tasks, html (default: json)"`
	MaxIssues         int      `json:"max_issues,omitempty" jsonschema:"Cap output count (0 = unlimited)"`
	MinConfidence     float64  `json:"min_confidence,omitempty" jsonschema:"Filter signals below this confidence threshold (0.0-1.0)"`
	Kind              string   `json:"kind,omitempty" jsonschema:"Filter signals by kind (comma-separated)"`
	Exclude           []string `json:"exclude,omitempty" jsonschema:"Glob patterns to exclude from scanning"`
	Paths             []string `json:"paths,omitempty" jsonschema:"Restrict scanning to specific files or directories"`
	NoBaseline        bool     `json:"no_baseline,omitempty" jsonschema:"Skip baseline suppression filtering"`
	IncludeIgnored    bool     `json:"include_ignored,omitempty" jsonschema:"Scan files ignored by .gitignore"`
	GitDepth          int      `json:"git_depth,omitempty" jsonschema:"Max commits to examine (default 1000)"`
	GitSince          string   `json:"git_since,omitempty" jsonschema:"Only examine commits after this duration (e.g. 90d, 6m, 1y)"`
}

// ReportInput is the input schema for the stringer report MCP tool.
type ReportInput struct {
	Path              string   `json:"path" jsonschema:"Repository path to analyze (defaults to current directory)"`
	Collectors        string   `json:"collectors,omitempty" jsonschema:"Comma-separated list of collectors to run (default: all)"`
	ExcludeCollectors string   `json:"exclude_collectors,omitempty" jsonschema:"Comma-separated list of collectors to skip"`
	Sections          string   `json:"sections,omitempty" jsonschema:"Comma-separated list of report sections to include"`
	Exclude           []string `json:"exclude,omitempty" jsonschema:"Glob patterns to exclude from scanning"`
	Paths             []string `json:"paths,omitempty" jsonschema:"Restrict scanning to specific files or directories"`
	IncludeIgnored    bool     `json:"include_ignored,omitempty" jsonschema:"Scan files ignored by .gitignore"`
	GitDepth          int      `json:"git_depth,omitempty" jsonschema:"Max commits to examine (default 1000)"`
	GitSince          string   `json:"git_since,omitempty" jsonschema:"Only examine commits after this duration (e.g. 90d, 6m, 1y)"`
}

// ContextInput is the input schema for the stringer context MCP tool.
type ContextInput struct {
	Path   string `json:"path" jsonschema:"Repository path to analyze (defaults to current directory)"`
	Weeks  int    `json:"weeks,omitempty" jsonschema:"Weeks of git history to include (default: 4)"`
	Format string `json:"format,omitempty" jsonschema:"Output format: json or markdown (default: json)"`
}

// DocsInput is the input schema for the stringer docs MCP tool.
type DocsInput struct {
	Path   string `json:"path" jsonschema:"Repository path to analyze (defaults to current directory)"`
	Update bool   `json:"update,omitempty" jsonschema:"Update existing AGENTS.md preserving manual sections"`
}

// boolPtr returns a pointer to a bool.
func boolPtr(b bool) *bool { return &b }

// registerTools adds all stringer tools to the MCP server.
func registerTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "scan",
		Description: "Scan a repository for actionable work items (TODOs, FIXMEs, git patterns, code smells). Returns structured signals.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    true,
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(false),
		},
	}, handleScan)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "report",
		Description: "Generate a repository health report with metrics on lottery risk, churn hotspots, TODO age, coverage gaps, and recommendations.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    true,
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(false),
		},
	}, handleReport)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "context",
		Description: "Generate a CONTEXT.md summary for agent onboarding: tech stack, architecture, recent activity, contributors, and technical debt.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    true,
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(false),
		},
	}, handleContext)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "docs",
		Description: "Generate or update an AGENTS.md scaffold documenting the project's architecture, tech stack, and build commands.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    true,
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(false),
		},
	}, handleDocs)
}

func handleScan(ctx context.Context, _ *mcp.CallToolRequest, input ScanInput) (*mcp.CallToolResult, any, error) {
	pathInfo, err := ResolvePath(input.Path)
	if err != nil {
		return nil, nil, redactErr(err)
	}

	// Determine format (default to json for MCP consumers).
	format := "json"
	if input.Format != "" {
		format = input.Format
	}

	// Validate format (directory-only formatters cannot stream via MCP text).
	formatter, err := output.GetFormatter(format)
	if err != nil {
		return nil, nil, fmt.Errorf("unsupported format %q", format)
	}
	if _, isDir := formatter.(output.DirectoryFormatter); isDir {
		return nil, nil, fmt.Errorf("format %q writes a directory and is not supported over MCP; use json, markdown, beads, sarif, tasks, or html", format)
	}

	// Validate confidence bounds.
	if input.MinConfidence < 0 || input.MinConfidence > 1 {
		return nil, nil, fmt.Errorf("min_confidence must be between 0.0 and 1.0, got %g", input.MinConfidence)
	}

	scanCfg, fileCfg, err := buildMCPScanConfig(pathInfo, mcpScanParams{
		Collectors:        input.Collectors,
		ExcludeCollectors: input.ExcludeCollectors,
		Format:            format,
		Exclude:           input.Exclude,
		Paths:             input.Paths,
		IncludeIgnored:    input.IncludeIgnored,
		GitDepth:          input.GitDepth,
		GitSince:          input.GitSince,
	})
	if err != nil {
		return nil, nil, redactErr(err)
	}

	// Defer MaxIssues cap until after enrichment, baseline, dedup, and post-filters.
	maxIssues := scanCfg.MaxIssues
	if input.MaxIssues > 0 {
		maxIssues = input.MaxIssues
	}
	scanCfg.MaxIssues = 0

	// Create and run pipeline.
	p, err := pipeline.New(scanCfg)
	if err != nil {
		available := collector.List()
		sort.Strings(available)
		return nil, nil, redactErr(fmt.Errorf("%v (available: %s)", err, strings.Join(available, ", ")))
	}

	result, err := p.Run(ctx)
	if err != nil {
		return nil, nil, redactErr(fmt.Errorf("scan failed: %w", err))
	}

	pipeline.BoostColocatedSignals(result.Signals)
	result.Signals = applyMCPPostFilters(result.Signals, pathInfo.AbsPath, fileCfg, input, maxIssues)

	// Format output (use fresh instance for stateful formatters).
	if format == "sarif" {
		sf := output.NewSARIFFormatter()
		sf.RepoPath = pathInfo.AbsPath
		formatter = sf
	}
	var buf bytes.Buffer
	if err := formatter.Format(result.Signals, &buf); err != nil {
		return nil, nil, redactErr(fmt.Errorf("formatting failed: %w", err))
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: buf.String()},
		},
	}, nil, nil
}

func handleReport(ctx context.Context, _ *mcp.CallToolRequest, input ReportInput) (*mcp.CallToolResult, any, error) {
	pathInfo, err := ResolvePath(input.Path)
	if err != nil {
		return nil, nil, redactErr(err)
	}

	scanCfg, _, err := buildMCPScanConfig(pathInfo, mcpScanParams{
		Collectors:        input.Collectors,
		ExcludeCollectors: input.ExcludeCollectors,
		Exclude:           input.Exclude,
		Paths:             input.Paths,
		IncludeIgnored:    input.IncludeIgnored,
		GitDepth:          input.GitDepth,
		GitSince:          input.GitSince,
	})
	if err != nil {
		return nil, nil, redactErr(err)
	}

	// Create and run pipeline.
	p, err := pipeline.New(scanCfg)
	if err != nil {
		return nil, nil, redactErr(fmt.Errorf("pipeline: %w", err))
	}

	collectorNames := scanCfg.Collectors
	if len(collectorNames) == 0 {
		collectorNames = collector.List()
		sort.Strings(collectorNames)
	}

	result, err := p.Run(ctx)
	if err != nil {
		return nil, nil, redactErr(fmt.Errorf("report failed: %w", err))
	}

	pipeline.BoostColocatedSignals(result.Signals)
	if h, hErr := state.LoadHistoryAuto(pathInfo.AbsPath, ""); hErr == nil && h != nil {
		if result.Metrics == nil {
			result.Metrics = make(map[string]any)
		}
		result.Metrics["_history"] = h
	}

	// Parse sections.
	var sections []string
	if input.Sections != "" {
		sections = splitAndTrim(input.Sections)
	}

	// Render JSON report.
	var buf bytes.Buffer
	if err := report.RenderJSON(result, pathInfo.AbsPath, collectorNames, sections, &buf); err != nil {
		return nil, nil, redactErr(fmt.Errorf("rendering failed: %w", err))
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: buf.String()},
		},
	}, nil, nil
}

func handleContext(_ context.Context, _ *mcp.CallToolRequest, input ContextInput) (*mcp.CallToolResult, any, error) {
	pathInfo, err := ResolvePath(input.Path)
	if err != nil {
		return nil, nil, redactErr(err)
	}

	// Analyze architecture.
	analysis, err := docs.Analyze(pathInfo.AbsPath)
	if err != nil {
		return nil, nil, redactErr(fmt.Errorf("analysis failed: %w", err))
	}

	// Analyze git history.
	weeks := input.Weeks
	if weeks <= 0 {
		weeks = 4
	}
	history, err := strcontext.AnalyzeHistory(pathInfo.AbsPath, weeks)
	if err != nil {
		slog.Warn("git history analysis failed, continuing without it", "error", err)
		history = nil
	}

	// Load scan state (optional).
	scanState, err := state.Load(pathInfo.AbsPath)
	if err != nil {
		slog.Warn("failed to load scan state, continuing without it", "error", err)
		scanState = nil
	}

	var buf bytes.Buffer
	format := input.Format
	if format == "" {
		format = "json"
	}

	switch format {
	case "json":
		if err := strcontext.RenderJSON(analysis, history, scanState, &buf); err != nil {
			return nil, nil, redactErr(fmt.Errorf("generation failed: %w", err))
		}
	case "markdown":
		if err := strcontext.Generate(analysis, history, scanState, &buf); err != nil {
			return nil, nil, redactErr(fmt.Errorf("generation failed: %w", err))
		}
	default:
		return nil, nil, fmt.Errorf("unsupported format %q (supported: json, markdown)", format)
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: buf.String()},
		},
	}, nil, nil
}

func handleDocs(_ context.Context, _ *mcp.CallToolRequest, input DocsInput) (*mcp.CallToolResult, any, error) {
	pathInfo, err := ResolvePath(input.Path)
	if err != nil {
		return nil, nil, redactErr(err)
	}

	analysis, err := docs.Analyze(pathInfo.AbsPath)
	if err != nil {
		return nil, nil, redactErr(fmt.Errorf("analysis failed: %w", err))
	}

	var buf bytes.Buffer
	if input.Update {
		if err := docs.Update(filepath.Join(pathInfo.AbsPath, "AGENTS.md"), analysis, &buf); err != nil {
			return nil, nil, redactErr(fmt.Errorf("update failed: %w", err))
		}
	} else {
		if err := docs.Generate(analysis, &buf); err != nil {
			return nil, nil, redactErr(fmt.Errorf("generation failed: %w", err))
		}
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: buf.String()},
		},
	}, nil, nil
}

type mcpScanParams struct {
	Collectors        string
	ExcludeCollectors string
	Format            string
	Exclude           []string
	Paths             []string
	IncludeIgnored    bool
	GitDepth          int
	GitSince          string
}

func buildMCPScanConfig(pathInfo *PathInfo, p mcpScanParams) (signal.ScanConfig, *config.Config, error) {
	var collectors []string
	if p.Collectors != "" {
		collectors = splitAndTrim(p.Collectors)
	}
	collectors = excludeCollectorNames(collectors, p.ExcludeCollectors)

	fileCfg, err := config.LoadEffective(pathInfo.AbsPath)
	if err != nil {
		return signal.ScanConfig{}, nil, fmt.Errorf("failed to load config: %w", err)
	}

	scanCfg := signal.ScanConfig{
		RepoPath:        pathInfo.AbsPath,
		Collectors:      collectors,
		OutputFormat:    p.Format,
		ExcludePatterns: p.Exclude,
	}
	scanCfg = config.Merge(fileCfg, scanCfg)
	applyMCPOpts(&scanCfg, pathInfo, p)
	filterMCPDisabledCollectors(&scanCfg, fileCfg)
	return scanCfg, fileCfg, nil
}

func applyMCPOpts(cfg *signal.ScanConfig, pathInfo *PathInfo, p mcpScanParams) {
	if cfg.CollectorOpts == nil {
		cfg.CollectorOpts = make(map[string]signal.CollectorOpts)
	}
	all := collector.List()
	applyMCPGitRoot(cfg, pathInfo, all)
	applyMCPGitWindow(cfg, p.GitDepth, p.GitSince)
	applyMCPFileOpts(cfg, p.Paths, p.IncludeIgnored, all)
}

func applyMCPGitRoot(cfg *signal.ScanConfig, pathInfo *PathInfo, all []string) {
	if pathInfo.GitRoot == pathInfo.AbsPath {
		return
	}
	for _, name := range all {
		co := cfg.CollectorOpts[name]
		co.GitRoot = pathInfo.GitRoot
		cfg.CollectorOpts[name] = co
	}
}

func applyMCPGitWindow(cfg *signal.ScanConfig, gitDepth int, gitSince string) {
	if gitDepth <= 0 && gitSince == "" {
		return
	}
	for _, name := range []string{"gitlog", "lotteryrisk"} {
		co := cfg.CollectorOpts[name]
		if gitDepth > 0 && co.GitDepth == 0 {
			co.GitDepth = gitDepth
		}
		if gitSince != "" && co.GitSince == "" {
			co.GitSince = gitSince
		}
		cfg.CollectorOpts[name] = co
	}
}

func applyMCPFileOpts(cfg *signal.ScanConfig, paths []string, includeIgnored bool, all []string) {
	if len(paths) == 0 && !includeIgnored {
		return
	}
	for _, name := range all {
		co := cfg.CollectorOpts[name]
		if len(paths) > 0 {
			co.IncludePatterns = append(co.IncludePatterns, paths...)
		}
		if includeIgnored {
			co.IncludeIgnored = true
		}
		cfg.CollectorOpts[name] = co
	}
}

func excludeCollectorNames(include []string, exclude string) []string {
	if exclude == "" {
		return include
	}
	skip := make(map[string]bool)
	for _, name := range splitAndTrim(exclude) {
		skip[name] = true
	}
	if len(include) == 0 {
		include = collector.List()
	}
	out := make([]string, 0, len(include))
	for _, name := range include {
		if !skip[name] {
			out = append(out, name)
		}
	}
	return out
}

func filterMCPDisabledCollectors(cfg *signal.ScanConfig, fileCfg *config.Config) {
	if fileCfg == nil || len(fileCfg.Collectors) == 0 || len(cfg.Collectors) > 0 {
		return
	}
	hasDisabled := false
	for _, cc := range fileCfg.Collectors {
		if cc.Enabled != nil && !*cc.Enabled {
			hasDisabled = true
			break
		}
	}
	if !hasDisabled {
		return
	}
	for _, name := range collector.List() {
		if fc, ok := fileCfg.Collectors[name]; ok && fc.Enabled != nil && !*fc.Enabled {
			continue
		}
		cfg.Collectors = append(cfg.Collectors, name)
	}
}

func applyMCPPostFilters(signals []signal.RawSignal, absPath string, fileCfg *config.Config, input ScanInput, maxIssues int) []signal.RawSignal {
	if !input.NoBaseline {
		if blState, err := baseline.Load(absPath); err == nil && blState != nil {
			signals, _ = pipeline.FilterSuppressed(signals, blState, "str-")
		}
	}
	if fileCfg.BeadsAware == nil || *fileCfg.BeadsAware {
		if existing, err := beads.LoadBeads(absPath); err == nil && existing != nil {
			signals = beads.FilterAgainstExisting(signals, existing)
		}
	}
	if input.MinConfidence > 0 {
		var filtered []signal.RawSignal
		for _, sig := range signals {
			if sig.Confidence >= input.MinConfidence {
				filtered = append(filtered, sig)
			}
		}
		signals = filtered
	}
	if input.Kind != "" {
		kinds := make(map[string]bool)
		for _, k := range splitAndTrim(input.Kind) {
			kinds[strings.ToLower(k)] = true
		}
		var filtered []signal.RawSignal
		for _, sig := range signals {
			if kinds[sig.Kind] {
				filtered = append(filtered, sig)
			}
		}
		signals = filtered
	}
	return pipeline.ApplyMaxIssues(signals, maxIssues)
}

// splitAndTrim splits a comma-separated string and trims whitespace from each element.
func splitAndTrim(s string) []string {
	parts := strings.Split(s, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}
