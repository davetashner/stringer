// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/baseline"
	"github.com/davetashner/stringer/internal/output"
	"github.com/davetashner/stringer/internal/signal"
)

func TestHandleScan_ExcludeAndBaselineSuppression(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "gen"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gen", "a.go"), []byte("package gen\n// TODO: excluded file\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "keep.go"), []byte("package main\n// TODO: kept todo\n// FIXME: suppressed fixme\n"), 0o600))

	// Suppress the FIXME via baseline.
	supSig := signal.RawSignal{
		Source:   "todos",
		Kind:     "fixme",
		FilePath: "keep.go",
		Line:     3,
		Title:    "FIXME: suppressed fixme",
	}
	bl := &baseline.BaselineState{
		Version: "1",
		Suppressions: []baseline.Suppression{
			{
				SignalID:     output.StableSignalID(supSig),
				Reason:       baseline.ReasonAcknowledged,
				SuppressedAt: time.Now().UTC(),
			},
		},
	}
	require.NoError(t, baseline.Save(dir, bl))

	res, _, err := handleScan(context.Background(), nil, ScanInput{
		Path:       dir,
		Collectors: "todos",
		Exclude:    []string{"gen/**"},
	})
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	txt := res.Content[0].(*mcp.TextContent).Text

	var env struct {
		Signals []signal.RawSignal `json:"signals"`
	}
	require.NoError(t, json.Unmarshal([]byte(txt), &env))
	require.Len(t, env.Signals, 1)
	assert.Equal(t, "keep.go", env.Signals[0].FilePath)
	assert.Contains(t, env.Signals[0].Title, "kept todo")

	// With no_baseline=true, both signals in keep.go appear.
	resAll, _, err := handleScan(context.Background(), nil, ScanInput{
		Path:       dir,
		Collectors: "todos",
		Exclude:    []string{"gen/**"},
		NoBaseline: true,
	})
	require.NoError(t, err)
	var envAll struct {
		Signals []signal.RawSignal `json:"signals"`
	}
	require.NoError(t, json.Unmarshal([]byte(resAll.Content[0].(*mcp.TextContent).Text), &envAll))
	assert.Len(t, envAll.Signals, 2)
}

func TestHandleScan_RejectsHTMLDirFormat(t *testing.T) {
	dir := t.TempDir()
	_, _, err := handleScan(context.Background(), nil, ScanInput{
		Path:       dir,
		Collectors: "todos",
		Format:     "html-dir",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not supported over MCP")
}
