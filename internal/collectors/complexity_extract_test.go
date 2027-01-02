// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davetashner/stringer/internal/output"
	"github.com/davetashner/stringer/internal/signal"
	"github.com/davetashner/stringer/internal/validate"
)

// --- Monolithic extractable-block hint tests (studio-2t7.20) ---

// buildMonolithicGoFile builds a syntactically valid Go file with a monolithic
// handler (>=200 lines) containing:
//  1. A heavily coupled `for` loop (47 lines) that mutates 3 outer vars.
//  2. A clean `switch` with a 42-line `case "invoice"` arm (0 outer mutations).
//  3. A clean `for` block (46 lines, 0 outer mutations).
//  4. A 170-line oversized `if` (>150 lines) that must NOT be emitted as a single slice,
//     though an inner 36-line clean `for` block inside it can be extracted.
func buildMonolithicGoFile() (src string, cleanCaseStart, cleanCaseEnd, cleanLoopStart, cleanLoopEnd, coupledStart, coupledEnd int) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package handler")
	add("")
	add("func ProcessOrder(orderID string, items []int, mode string) int {")
	add("\ttotal := 0")
	add("\terrors := 0")
	add("\tstatus := 0")

	// Block 1: Heavily coupled 47-line loop (mutates total, errors, status).
	coupledStart = add("\tfor idx, item := range items {")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif item > %d && idx >= 0 {", i))
		add("\t\t\ttotal += item")
		add("\t\t\terrors++")
		add("\t\t\tstatus = idx")
		add("\t\t}")
	}
	coupledEnd = add("\t}")

	// Block 2: Oversized switch (>150 lines total) so whole switch cannot be
	// extracted, forcing selection of its clean 42-line `case "invoice"` arm.
	add("\tswitch mode {")
	add("\tcase \"invoice\":")
	cleanCaseStart = add("\t\tlocalSum := 0")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif len(orderID) > %d || localSum > %d {", i, i*2))
		add(fmt.Sprintf("\t\t\tlocalSum += %d", i+1))
		add("\t\t}")
	}
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("\t\tlocalSum += %d", i))
	}
	cleanCaseEnd = add("\t\t_ = localSum")
	add("\tdefault:")
	for i := 0; i < 115; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	// Block 3: Clean 46-line loop (0 outer mutations, 0 early returns).
	cleanLoopStart = add("\tfor i := 0; i < len(items); i++ {")
	add("\t\tacc := items[i]")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif acc > %d && i < 100 {", i*3))
		add(fmt.Sprintf("\t\t\tacc += %d", i))
		add("\t\t}")
	}
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("\t\tacc += %d", i))
	}
	add("\t\t_ = acc")
	cleanLoopEnd = add("\t}")

	// Padding statements so total function lines easily exceed 180 lines.
	for i := 0; i < 60; i++ {
		add(fmt.Sprintf("\t_ = %d", i))
	}
	add("\treturn total + errors + status")
	add("}")

	return strings.Join(lines, "\n") + "\n", cleanCaseStart, cleanCaseEnd, cleanLoopStart, cleanLoopEnd, coupledStart, coupledEnd
}

func TestComplexityCollector_ExtractableBlocks_GoMonolithic(t *testing.T) {
	dir := t.TempDir()
	goSrc, caseStart, caseEnd, loopStart, loopEnd, coupledStart, coupledEnd := buildMonolithicGoFile()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "handler.go"), []byte(goSrc), 0o600))

	c := &ComplexityCollector{}
	signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
	require.NoError(t, err)

	sigs := filterByKind(signals, "complex-function")
	require.Len(t, sigs, 1)
	sig := sigs[0]

	// Tag and structured hint assertions.
	assert.Contains(t, sig.Tags, "extractable-slice")
	assert.Contains(t, sig.Description, "EXTRACTABLE_SLICES:")
	assert.Contains(t, sig.Description, "add characterization tests before extracting a single <=150-line helper")

	// Metrics must carry 1..3 bounded, non-overlapping slices.
	m, ok := c.Metrics().(*ComplexityMetrics)
	require.True(t, ok)
	require.Len(t, m.Functions, 1)
	blocks := m.Functions[0].ExtractableBlocks
	require.GreaterOrEqual(t, len(blocks), 2)
	require.LessOrEqual(t, len(blocks), 3)

	for i, blk := range blocks {
		assert.GreaterOrEqual(t, blk.Lines, 30, "block %d shorter than 30 lines", i)
		assert.LessOrEqual(t, blk.Lines, 150, "block %d exceeds 150 lines", i)
		assert.Equal(t, blk.EndLine-blk.StartLine+1, blk.Lines)
		assert.GreaterOrEqual(t, blk.Branches, 1)
		assert.Contains(t, sig.Description, fmt.Sprintf("lines %d..%d", blk.StartLine, blk.EndLine))
		for j := i + 1; j < len(blocks); j++ {
			assert.False(t, blk.StartLine <= blocks[j].EndLine && blocks[j].StartLine <= blk.EndLine,
				"blocks %d and %d must not overlap", i, j)
		}
	}

	// Clean zero-mutation blocks (loop & switch-case) must outrank the heavily-coupled loop.
	assert.Equal(t, 0, blocks[0].OuterMutations, "cleanest block should rank first")
	assert.Equal(t, loopStart, blocks[0].StartLine)
	assert.Equal(t, loopEnd, blocks[0].EndLine)
	assert.Equal(t, "for", blocks[0].Kind)

	assert.Equal(t, 0, blocks[1].OuterMutations, "second cleanest block should rank second")
	assert.Equal(t, caseStart, blocks[1].StartLine)
	assert.Equal(t, caseEnd, blocks[1].EndLine)
	assert.Equal(t, "switch-case", blocks[1].Kind)

	// Coupled block (#3) must rank after both clean blocks and report outer mutations.
	require.Len(t, blocks, 3)
	assert.Equal(t, coupledStart, blocks[2].StartLine)
	assert.Equal(t, coupledEnd, blocks[2].EndLine)
	assert.GreaterOrEqual(t, blocks[2].OuterMutations, 3)
}

func TestComplexityCollector_ExtractableBlocks_GoScoreTrigger(t *testing.T) {
	// Function shorter than 180 lines (~70 lines) but cognitive score >= 60
	// should still trigger extractable-block analysis.
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package scoreonly")
	add("")
	add("func DenseBrancher(a, b, c, d int) int {")
	blockStart := add("\tif a > 0 {")
	add("\t\tlocal := a")
	for i := 0; i < 6; i++ {
		add(fmt.Sprintf("\t\tif b > %d {", i))
		add(fmt.Sprintf("\t\t\tif c > %d {", i))
		add(fmt.Sprintf("\t\t\t\tif d > %d || local > %d {", i, i))
		add("\t\t\t\t\tlocal++")
		add("\t\t\t\t}")
		add("\t\t\t}")
		add("\t\t}")
	}
	add("\t\t_ = local")
	blockEnd := add("\t}")
	add("\treturn a + b + c + d")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.Less(t, infos[0].Lines, 180, "test fixture should be below 180 lines")
	assert.GreaterOrEqual(t, infos[0].Cognitive, 60, "test fixture should trigger via cognitive >= 60")
	require.Len(t, infos[0].ExtractableBlocks, 1)
	assert.Equal(t, blockStart, infos[0].ExtractableBlocks[0].StartLine)
	assert.Equal(t, blockEnd, infos[0].ExtractableBlocks[0].EndLine)
	assert.Equal(t, "if", infos[0].ExtractableBlocks[0].Kind)
}

func TestComplexityCollector_ExtractableBlocks_GoOversizedAndFallback(t *testing.T) {
	// Monolithic function built exclusively from small (14-line) top-level `if`
	// statements: fallback groups contiguous statements into bounded 30..150-line slices.
	var lines []string
	add := func(s string) { lines = append(lines, s) }
	add("package flat")
	add("")
	add("func ManySmallGuards(x int) int {")
	add("\tacc := 0")
	for i := 0; i < 16; i++ {
		add(fmt.Sprintf("\tif x > %d {", i))
		add("\t\ttmp := x")
		for j := 0; j < 8; j++ {
			add(fmt.Sprintf("\t\ttmp += %d", j))
		}
		add("\t\tif tmp > 100 {")
		add("\t\t\ttmp -= 10")
		add("\t\t}")
		add("\t\t_ = tmp")
		add("\t}")
	}
	add("\treturn acc")
	add("}")

	infos, err := analyzeGoSource([]byte(strings.Join(lines, "\n") + "\n"))
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.GreaterOrEqual(t, infos[0].Lines, 180)
	require.NotEmpty(t, infos[0].ExtractableBlocks)
	assert.LessOrEqual(t, len(infos[0].ExtractableBlocks), 3)
	for _, blk := range infos[0].ExtractableBlocks {
		assert.GreaterOrEqual(t, blk.Lines, 30)
		assert.LessOrEqual(t, blk.Lines, 150)
		assert.Equal(t, "slice", blk.Kind)
	}
}

func TestComplexityCollector_ExtractableBlocks_NotEmittedBelowThreshold(t *testing.T) {
	dir := t.TempDir()

	// Moderate Go function (~40 lines, cognitive ~10): complex enough to emit,
	// but below lines >= 180 and score >= 60.
	goSrc := `package small

func moderate(items []int) int {
	sum := 0
	for _, item := range items {
		if item > 0 {
			if item%2 == 0 {
				sum += item
			} else if item%3 == 0 {
				sum += item * 2
			}
		}
		switch item {
		case 1:
			sum++
		case 2:
			sum += 2
		case 3:
			sum += 3
		}
	}
	return sum
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "small.go"), []byte(goSrc), 0o600))

	c := &ComplexityCollector{}
	signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
	require.NoError(t, err)

	sigs := filterByKind(signals, "complex-function")
	require.Len(t, sigs, 1)
	assert.NotContains(t, sigs[0].Tags, "extractable-slice")
	assert.NotContains(t, sigs[0].Description, "EXTRACTABLE_SLICES:")
}

func TestComplexityCollector_ExtractableBlocks_BackwardCompatibleSerialization(t *testing.T) {
	dir := t.TempDir()
	goSrc, _, _, _, _, _, _ := buildMonolithicGoFile()
	tsSrc, _, _, _, _, _, _ := buildMonolithicTSFile()
	pySrc, _, _, _, _, _, _ := buildMonolithicPythonFile()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "handler.go"), []byte(goSrc), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "handler.ts"), []byte(tsSrc), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "handler.py"), []byte(pySrc), 0o600))

	c := &ComplexityCollector{}
	signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
	require.NoError(t, err)
	sigs := filterByKind(signals, "complex-function")
	require.Len(t, sigs, 3)

	// 1. Verify deterministic SignalID / StableSignalID stability (Title unchanged).
	for _, sig := range sigs {
		withoutHints := sig
		withoutHints.Description = "plain description"
		withoutHints.Tags = []string{"complexity"}
		assert.Equal(t, output.SignalID(withoutHints, "str-"), output.SignalID(sig, "str-"))
		assert.Equal(t, output.StableSignalID(withoutHints), output.StableSignalID(sig))
	}

	// 2. Verify JSON formatter output preserves existing envelope & RawSignal schema.
	var jsonBuf bytes.Buffer
	require.NoError(t, output.NewJSONFormatter().Format(sigs, &jsonBuf))

	var envelope map[string]any
	require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &envelope))
	assert.ElementsMatch(t, []string{"signals", "metadata"}, mapKeys(envelope))

	var typedEnv output.JSONEnvelope
	require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &typedEnv))
	require.Len(t, typedEnv.Signals, 3)
	for _, s := range typedEnv.Signals {
		assert.Equal(t, "complexity", s.Source)
		assert.Equal(t, "complex-function", s.Kind)
		assert.Contains(t, s.Tags, "extractable-slice")
		assert.Contains(t, s.Description, "EXTRACTABLE_SLICES:")
		assert.Contains(t, s.Description, "lines ")
		assert.Contains(t, s.Description, "characterization tests")
	}

	// 3. Verify Beads JSONL formatter output preserves schema & passes validation.
	var beadsBuf bytes.Buffer
	require.NoError(t, output.NewBeadsFormatter().Format(sigs, &beadsBuf))

	valResult := validate.Validate(bytes.NewReader(beadsBuf.Bytes()))
	assert.True(t, valResult.Valid(), "beads JSONL output must pass validation: %v", valResult.Errors)
	assert.Equal(t, 3, valResult.TotalLines)

	allowedBeadKeys := map[string]bool{
		"id": true, "title": true, "description": true, "type": true,
		"priority": true, "status": true, "created_at": true, "created_by": true,
		"labels": true, "closed_at": true, "close_reason": true, "blocks": true,
		"depends_on": true,
	}
	for _, rawLine := range strings.Split(strings.TrimSpace(beadsBuf.String()), "\n") {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(rawLine), &rec))
		for k := range rec {
			assert.True(t, allowedBeadKeys[k], "unexpected beads schema field: %s", k)
		}
		desc, _ := rec["description"].(string)
		assert.Contains(t, desc, "EXTRACTABLE_SLICES:")
		assert.Contains(t, desc, "characterization tests")
		labels, _ := rec["labels"].([]any)
		assert.Contains(t, labels, "extractable-slice")
	}
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func assertBalancedBraces(t *testing.T, lines []string, startLine, endLine int) {
	t.Helper()
	slice := lines[startLine-1 : endLine]
	first := strings.TrimSpace(slice[0])
	assert.False(t, strings.HasPrefix(first, "}"), "slice must not start with closing brace: %q", first)
	assert.False(t, strings.HasPrefix(first, "else"), "slice must not start with else: %q", first)
	assert.False(t, strings.HasPrefix(first, "catch"), "slice must not start with catch: %q", first)
	assert.False(t, strings.HasPrefix(first, "finally"), "slice must not start with finally: %q", first)
	assert.False(t, strings.HasPrefix(first, "case "), "slice must not start with case label: %q", first)
	assert.False(t, strings.HasPrefix(first, "default:"), "slice must not start with default label: %q", first)
	last := strings.TrimSpace(slice[len(slice)-1])
	assert.NotEqual(t, "break;", last, "slice must not end with orphaned switch break: %q", last)
	assert.NotEqual(t, "break", last, "slice must not end with orphaned switch break: %q", last)

	depth := 0
	for idx, l := range slice {
		for _, ch := range l {
			switch ch {
			case '{':
				depth++
			case '}':
				depth--
				assert.GreaterOrEqual(t, depth, 0, "unmatched closing brace on line %d: %q", startLine+idx, l)
			}
		}
	}
	assert.Equal(t, 0, depth, "braces must be balanced across lines %d..%d", startLine, endLine)
}

func TestComplexityCollector_ExtractableBlocks_GoFallbackMixedShortDeclMutation(t *testing.T) {
	// Monolithic Go function composed of small (<30-line) top-level control blocks
	// so collectGoContiguousSlices produces synthetic *ast.BlockStmt slices.
	// Slice 1 reassigns existing outer `err` via mixed short declaration `val, err := pair(x)`
	// (while declaring fresh local `val` and shadowing `err` inside a nested `if`).
	// Slice 2 has zero outer mutations and must rank ahead of Slice 1.
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package mixed")
	add("")
	add("func pair(n int) (int, int) { return n + 1, n + 2 }")
	add("")
	add("func ProcessSteps(x int) int {")
	add("\terr := 0")

	// First contiguous group (~85 lines): contains mixed short decl reassigning outer `err`,
	// plus a fresh slice-local `fresh` and a nested shadowed `err := 99`.
	mutSliceStart := add("\tif x > 0 {")
	add("\t\tt := x")
	add("\t\tif t > 10 {")
	add("\t\t\tt += 1")
	add("\t\t}")
	add("\t\t_ = t")
	add("\t}")
	add("\tfresh, err := pair(x)")
	add("\tfresh = fresh + 1")
	add("\t_ = fresh")
	for i := 0; i < 6; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+1))
		add("\t\terr := 99")
		add("\t\ttmp := err")
		for j := 0; j < 5; j++ {
			add(fmt.Sprintf("\t\ttmp += %d", j))
		}
		add("\t\tif tmp > 100 {")
		add("\t\t\ttmp -= 5")
		add("\t\t}")
		add("\t\t_ = tmp")
		add("\t}")
	}

	// Second contiguous group (~95 lines): zero outer mutations.
	cleanSliceStart := add("\tif x > 100 {")
	add("\t\tc := x")
	add("\t\tif c > 110 {")
	add("\t\t\tc += 1")
	add("\t\t}")
	add("\t\t_ = c")
	add("\t}")
	add("\tlocalOnly := x + 5")
	add("\tlocalOnly = localOnly + 1")
	add("\t_ = localOnly")
	for i := 0; i < 7; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+101))
		add("\t\tu := x")
		for j := 0; j < 5; j++ {
			add(fmt.Sprintf("\t\tu += %d", j))
		}
		add("\t\tif u > 200 {")
		add("\t\t\tu -= 3")
		add("\t\t}")
		add("\t\t_ = u")
		add("\t}")
	}

	add("\treturn err")
	add("}")

	infos, err := analyzeGoSource([]byte(strings.Join(lines, "\n") + "\n"))
	require.NoError(t, err)
	require.Len(t, infos, 2)

	var proc *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "ProcessSteps" {
			proc = &infos[i]
			break
		}
	}
	require.NotNil(t, proc)
	assert.GreaterOrEqual(t, proc.Lines, 180)
	require.Len(t, proc.ExtractableBlocks, 2)

	// Clean slice (zero outer mutations) must rank first.
	assert.Equal(t, "slice", proc.ExtractableBlocks[0].Kind)
	assert.Equal(t, cleanSliceStart, proc.ExtractableBlocks[0].StartLine)
	assert.Equal(t, 0, proc.ExtractableBlocks[0].OuterMutations)

	// Mutating slice must detect `err` from `fresh, err := pair(x)` as exactly 1 outer mutation
	// (neither 0 nor counting fresh slice-local `fresh`).
	assert.Equal(t, "slice", proc.ExtractableBlocks[1].Kind)
	assert.Equal(t, mutSliceStart, proc.ExtractableBlocks[1].StartLine)
	assert.Equal(t, 1, proc.ExtractableBlocks[1].OuterMutations)
}

func TestComplexityCollector_ExtractableBlocks_GoOversizedIfElseChain(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package chain")
	add("")
	add("func Dispatch(mode string, n int) int {")
	add("\tshared := 0")
	add("\tif mode == \"a\" {")
	arm0Start := add("\t\ta := 0")
	for i := 0; i < 14; i++ {
		add(fmt.Sprintf("\t\tif n > %d {", i))
		add(fmt.Sprintf("\t\t\ta += %d", i+1))
		add("\t\t}")
	}
	arm0End := add("\t\t_ = a")
	add("\t} else if mode == \"b\" {")
	arm1Start := add("\t\tb := 0")
	for i := 0; i < 16; i++ {
		add(fmt.Sprintf("\t\tif n > %d && b >= 0 {", i))
		add(fmt.Sprintf("\t\t\tb += %d", i+2))
		add("\t\t}")
	}
	arm1End := add("\t\t_ = b")
	add("\t} else {")
	arm2Start := add("\t\tc := 0")
	for i := 0; i < 20; i++ {
		add(fmt.Sprintf("\t\tif n > %d {", i))
		add("\t\t\tshared++")
		add(fmt.Sprintf("\t\t\tc += %d", i+3))
		add("\t\t}")
	}
	arm2End := add("\t\t_ = c")
	add("\t}")
	add("\treturn shared")
	add("}")

	infos, err := analyzeGoSource([]byte(strings.Join(lines, "\n") + "\n"))
	require.NoError(t, err)
	require.Len(t, infos, 1)
	blocks := infos[0].ExtractableBlocks
	require.Len(t, blocks, 3)

	for _, blk := range blocks {
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
	}
	assert.Equal(t, arm1Start, blocks[0].StartLine)
	assert.Equal(t, arm1End, blocks[0].EndLine)
	assert.Equal(t, 0, blocks[0].OuterMutations)

	assert.Equal(t, arm0Start, blocks[1].StartLine)
	assert.Equal(t, arm0End, blocks[1].EndLine)
	assert.Equal(t, 0, blocks[1].OuterMutations)

	assert.Equal(t, arm2Start, blocks[2].StartLine)
	assert.Equal(t, arm2End, blocks[2].EndLine)
	assert.Equal(t, 1, blocks[2].OuterMutations)
}

func TestComplexityCollector_ExtractableBlocks_GoSwitchFallthroughSelectAndBreak(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package cases")
	add("")
	add("func RouteStream(mode string, ch <-chan int, n int) int {")
	add("\ttotal := 0")
	add("\tswitch mode {")

	// Case 1: Ends with `fallthrough` — NOT self-contained, must not be emitted.
	fallthroughStart := add("\tcase \"fall\":")
	add("\t\tfLocal := 0")
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("\t\tif n > %d && fLocal >= 0 {", i))
		add(fmt.Sprintf("\t\t\tfLocal += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = fLocal")
	add("\t\tfallthrough")

	// Case 2: Clean body with trailing standalone `break` — body only, no `case`, no `break`.
	add("\tcase \"clean\":")
	cleanStart := add("\t\tcLocal := 0")
	for i := 0; i < 13; i++ {
		add(fmt.Sprintf("\t\tif n > %d || cLocal > %d {", i, i*2))
		add(fmt.Sprintf("\t\t\tcLocal += %d", i+2))
		add("\t\t}")
	}
	cleanEnd := add("\t\t_ = cLocal")
	add("\t\tbreak")

	// Case 3: Inline first statement on `case` line — cannot slice cleanly without `case`.
	inlineCaseStart := add("\tcase \"inline\": x := n")
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("\t\tif x > %d {", i))
		add(fmt.Sprintf("\t\t\tx += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = x")

	// Oversize switch padding so whole switch > 150 lines.
	add("\tdefault:")
	for i := 0; i < 70; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	// Select statement (>150 lines) with a clean `select-case` body strictly after `case msg := <-ch:`.
	add("\tselect {")
	add("\tcase msg := <-ch:")
	selectBodyStart := add("\t\tsLocal := msg")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif sLocal > %d && n >= 0 {", i))
		add(fmt.Sprintf("\t\t\tsLocal += %d", i+1))
		add("\t\t}")
	}
	selectBodyEnd := add("\t\t_ = sLocal")
	add("\tdefault:")
	for i := 0; i < 125; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	add("\treturn total")
	add("}")

	infos, err := analyzeGoSource([]byte(strings.Join(lines, "\n") + "\n"))
	require.NoError(t, err)
	require.Len(t, infos, 1)

	blocks := infos[0].ExtractableBlocks
	require.Len(t, blocks, 2)
	for _, blk := range blocks {
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		assert.NotEqual(t, fallthroughStart, blk.StartLine)
		assert.NotEqual(t, fallthroughStart+1, blk.StartLine)
		assert.NotEqual(t, inlineCaseStart, blk.StartLine)
		assert.NotEqual(t, inlineCaseStart+1, blk.StartLine)
		spanText := strings.Join(lines[blk.StartLine-1:blk.EndLine], "\n")
		assert.NotContains(t, spanText, "fallthrough")
	}

	assert.Equal(t, "switch-case", blocks[0].Kind)
	assert.Equal(t, cleanStart, blocks[0].StartLine)
	assert.Equal(t, cleanEnd, blocks[0].EndLine)
	assert.Equal(t, 0, blocks[0].EarlyExits)

	assert.Equal(t, "select-case", blocks[1].Kind)
	assert.Equal(t, selectBodyStart, blocks[1].StartLine)
	assert.Equal(t, selectBodyEnd, blocks[1].EndLine)
	assert.Equal(t, 0, blocks[1].OuterMutations)
}

func assertValidGoSource(t *testing.T, src string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, 0)
	require.NoError(t, err, "Go test fixture must parse")
	var conf types.Config
	_, err = conf.Check("fixture", fset, []*ast.File{file}, nil)
	require.NoError(t, err, "Go test fixture must type-check")
}

func assertValidGoExtractedSlice(t *testing.T, lines []string, startLine, endLine int, helperSig string) {
	t.Helper()
	snippet := strings.Join(lines[startLine-1:endLine], "\n")
	wrapped := fmt.Sprintf("package extracted\n\nfunc helper(%s) {\n%s\n}\n", helperSig, snippet)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "extracted.go", wrapped, 0)
	require.NoError(t, err, "extracted slice lines %d..%d must parse:\n%s", startLine, endLine, snippet)
	var conf types.Config
	_, err = conf.Check("extracted", fset, []*ast.File{file}, nil)
	require.NoError(t, err, "extracted slice lines %d..%d must type-check as a standalone helper:\n%s", startLine, endLine, snippet)
}

func TestComplexityCollector_ExtractableBlocks_GoSwitchCaseConditionalExits(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package switchexit")
	add("")
	add("func DispatchEvents(mode string, ch <-chan int, n int, stop, abort bool) int {")
	add("\ttotal := 0")
	add("\tswitch mode {")

	// Case 1: 30..150-line case body containing `if stop { break }` followed by
	// more statements (no 30-line inner control block). The break targets the
	// enclosing switch and would be invalid if extracted into a helper -> reject.
	add("\tcase \"condBreak\":")
	condBreakStart := add("\t\tcb := 0")
	add("\t\tif stop {")
	add("\t\t\tbreak")
	add("\t\t}")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif n > %d && cb >= 0 {", i))
		add(fmt.Sprintf("\t\t\tcb += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = cb")

	// Case 2: ~65-line case body with `if stop { break }` followed by a clean
	// 36-line inner `for` loop (whose own `break` targets that inner `for`).
	// Whole case must be rejected; clean inner `for` loop must be extracted.
	add("\tcase \"condBreakWithInner\":")
	condInnerCaseStart := add("\t\tif stop {")
	add("\t\t\tbreak")
	add("\t\t}")
	innerLoopStart := add("\t\tfor i := 0; i < n; i++ {")
	add("\t\t\tacc := i")
	add("\t\t\tif acc > 1000 {")
	add("\t\t\t\tbreak")
	add("\t\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif acc > %d && i >= 0 {", i))
		add(fmt.Sprintf("\t\t\t\tacc += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = acc")
	innerLoopEnd := add("\t\t}")
	add("\t\t_ = n")

	// Case 3: 30..150-line case body containing `goto done` where `done:` lies
	// outside the switch -> must be rejected.
	add("\tcase \"gotoEscape\":")
	gotoEscapeStart := add("\t\tge := 0")
	add("\t\tif abort {")
	add("\t\t\tgoto done")
	add("\t\t}")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif n > %d {", i))
		add(fmt.Sprintf("\t\t\tge += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = ge")

	// Case 4: 30..150-line case body with ONLY self-contained control flow:
	// an internal `goto localCleanup` + `localCleanup:` label inside the case,
	// an inner `for` loop with `break`/`continue`, and a trailing standalone `break`.
	// Must be accepted with the trailing `break` trimmed.
	add("\tcase \"selfContained\":")
	cleanCaseStart := add("\t\tsc := 0")
	add("\t\tif abort {")
	add("\t\t\tgoto localCleanup")
	add("\t\t}")
	add("\t\tfor j := 0; j < n; j++ {")
	add("\t\t\tif j == 1 {")
	add("\t\t\t\tcontinue")
	add("\t\t\t}")
	add("\t\t\tif j == 5 {")
	add("\t\t\t\tbreak")
	add("\t\t\t}")
	add("\t\t\tsc += j")
	add("\t\t}")
	for i := 0; i < 8; i++ {
		add(fmt.Sprintf("\t\tif n > %d && sc >= 0 {", i))
		add(fmt.Sprintf("\t\t\tsc += %d", i+1))
		add("\t\t}")
	}
	add("\tlocalCleanup:")
	cleanCaseEnd := add("\t\t_ = sc")
	add("\t\tbreak")

	add("\t}")

	// Oversized select (>150 lines) whose `case msg := <-ch:` contains a
	// conditional `if msg < 0 { break }` followed by more statements -> reject.
	add("\tselect {")
	add("\tcase msg := <-ch:")
	selectCondBreakStart := add("\t\tsb := msg")
	add("\t\tif msg < 0 {")
	add("\t\t\tbreak")
	add("\t\t}")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif sb > %d {", i))
		add(fmt.Sprintf("\t\t\tsb += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = sb")
	add("\tdefault:")
	for i := 0; i < 120; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	add("done:")
	add("\treturn total")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)
	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	require.Len(t, infos, 1)

	blocks := infos[0].ExtractableBlocks
	require.Len(t, blocks, 2)

	gotSpans := make([][2]int, 0, len(blocks))
	for _, blk := range blocks {
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "mode string, ch <-chan int, n int, stop, abort bool")
		assert.NotEqual(t, condBreakStart, blk.StartLine)
		assert.NotEqual(t, condInnerCaseStart, blk.StartLine)
		assert.NotEqual(t, gotoEscapeStart, blk.StartLine)
		assert.NotEqual(t, selectCondBreakStart, blk.StartLine)
		gotSpans = append(gotSpans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{innerLoopStart, innerLoopEnd},
		{cleanCaseStart, cleanCaseEnd},
	}, gotSpans)
}

func TestComplexityCollector_ExtractableBlocks_GoOversizedLoopConditionalExits(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package loopexit")
	add("")
	add("func ProcessBatch(items []int, mode string, stop, skip, abort bool) int {")
	add("\ttotal := 0")
	add("outerLoop:")
	add("\tfor idx, item := range items {")

	// 1. 38-line `if` with conditional `break` targeting enclosing `outerLoop` -> reject.
	breakIfStart := add("\t\tif item > 10 {")
	add("\t\t\ta := item")
	add("\t\t\tif stop {")
	add("\t\t\t\tbreak")
	add("\t\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif a > %d {", i))
		add(fmt.Sprintf("\t\t\t\ta += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = a")
	add("\t\t}")

	// 2. 38-line `if` with conditional `continue` targeting enclosing `outerLoop` -> reject.
	continueIfStart := add("\t\tif item > 20 {")
	add("\t\t\tb := item")
	add("\t\t\tif skip {")
	add("\t\t\t\tcontinue")
	add("\t\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif b > %d {", i))
		add(fmt.Sprintf("\t\t\t\tb += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = b")
	add("\t\t}")

	// 3. 40-line `switch` whose case has `continue` targeting enclosing `outerLoop` -> reject
	// both the whole switch and that case.
	switchContStart := add("\t\tswitch mode {")
	add("\t\tcase \"skipper\":")
	switchContCaseStart := add("\t\t\tc := item")
	add("\t\t\tif skip {")
	add("\t\t\t\tcontinue")
	add("\t\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif c > %d {", i))
		add(fmt.Sprintf("\t\t\t\tc += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = c")
	add("\t\t}")

	// 4. 38-line `if` containing an inner `for` with labeled `break outerLoop` -> reject.
	labeledBreakIfStart := add("\t\tif item > 30 {")
	add("\t\t\tfor j := 0; j < item; j++ {")
	add("\t\t\t\tif stop {")
	add("\t\t\t\t\tbreak outerLoop")
	add("\t\t\t\t}")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\t\t\tif j > %d {", i))
		add(fmt.Sprintf("\t\t\t\t\t_ = %d + idx", i))
		add("\t\t\t\t}")
	}
	add("\t\t\t}")
	add("\t\t}")

	// 5. 38-line `if` with `goto afterLoop` targeting label outside loop -> reject.
	gotoIfStart := add("\t\tif item > 40 {")
	add("\t\t\td := item")
	add("\t\t\tif abort {")
	add("\t\t\t\tgoto afterLoop")
	add("\t\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif d > %d {", i))
		add(fmt.Sprintf("\t\t\t\td += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = d")
	add("\t\t}")

	// 6. Clean 40-line `if` with labeled inner loop (`break innerLoop` / `continue innerLoop`)
	// and internal `goto localDone` / `localDone:` — all targets inside the span -> accept.
	cleanIfStart := add("\t\tif item > 50 {")
	add("\t\t\te := item")
	add("\t\t\tif abort {")
	add("\t\t\t\tgoto localDone")
	add("\t\t\t}")
	add("\t\tinnerLoop:")
	add("\t\t\tfor k := 0; k < e; k++ {")
	add("\t\t\t\tfor m := 0; m < 3; m++ {")
	add("\t\t\t\t\tif m == 1 {")
	add("\t\t\t\t\t\tcontinue innerLoop")
	add("\t\t\t\t\t}")
	add("\t\t\t\t\tif m == 2 {")
	add("\t\t\t\t\t\tbreak innerLoop")
	add("\t\t\t\t\t}")
	add("\t\t\t\t}")
	add("\t\t\t}")
	for i := 0; i < 7; i++ {
		add(fmt.Sprintf("\t\t\tif e > %d {", i))
		add(fmt.Sprintf("\t\t\t\te += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\tlocalDone:")
	add("\t\t\t_ = e")
	cleanIfEnd := add("\t\t}")

	// 7. 39-line `switch` whose case has `if stop { break }`: the `break` targets
	// the switch itself (inside the switch span, outside the case span), so the
	// whole `switch` is valid while the individual `switch-case` must be rejected.
	cleanSwitchStart := add("\t\tswitch mode {")
	add("\t\tcase \"localBreak\":")
	localBreakCaseStart := add("\t\t\tf := item")
	add("\t\t\tif stop {")
	add("\t\t\t\tbreak")
	add("\t\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif f > %d {", i))
		add(fmt.Sprintf("\t\t\t\tf += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = f")
	cleanSwitchEnd := add("\t\t}")

	add("\t}")
	add("afterLoop:")
	add("\treturn total")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)
	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	require.Len(t, infos, 1)

	blocks := infos[0].ExtractableBlocks
	require.Len(t, blocks, 2)

	gotSpans := make([][2]int, 0, len(blocks))
	for _, blk := range blocks {
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "items []int, idx, item int, mode string, stop, skip, abort bool")
		assert.NotEqual(t, breakIfStart, blk.StartLine)
		assert.NotEqual(t, continueIfStart, blk.StartLine)
		assert.NotEqual(t, switchContStart, blk.StartLine)
		assert.NotEqual(t, switchContCaseStart, blk.StartLine)
		assert.NotEqual(t, labeledBreakIfStart, blk.StartLine)
		assert.NotEqual(t, gotoIfStart, blk.StartLine)
		assert.NotEqual(t, localBreakCaseStart, blk.StartLine)
		gotSpans = append(gotSpans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{cleanIfStart, cleanIfEnd},
		{cleanSwitchStart, cleanSwitchEnd},
	}, gotSpans)
}

func TestComplexityCollector_ExtractableBlocks_GoContiguousSliceEscapingGoto(t *testing.T) {
	// Monolithic Go function built exclusively from small (<30-line) top-level
	// `if` statements so collectGoContiguousSlices runs.
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package slicegoto")
	add("")
	add("func ManyGuardsWithGoto(x int, early, jumpMid bool) int {")
	add("\tif jumpMid {")
	add("\t\tgoto midTarget")
	add("\t}")

	// Group 1 (~50 lines): starts with `goto endTarget` escaping the slice -> that
	// statement must never be included, while clean statements strictly between it
	// and `midTarget:` remain eligible.
	escapingStart := add("\tif x > 0 {")
	add("\t\tif early {")
	add("\t\t\tgoto endTarget")
	add("\t\t}")
	add("\t\t_ = x")
	escapingEnd := add("\t}")
	for i := 0; i < 4; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+1))
		add("\t\tt := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\tt += %d", j))
		}
		add("\t\t_ = t")
		add("\t}")
	}

	// Group 2 (~45 lines): starts with `midTarget:` jumped to from outside the slice -> any
	// slice containing `midTarget:` must be rejected, while clean statements strictly after it
	// remain eligible.
	incomingStart := add("midTarget:")
	add("\tif x > 100 {")
	add("\t\tu := x")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\tu += %d", j))
	}
	add("\t\t_ = u")
	incomingEnd := add("\t}")
	for i := 0; i < 3; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+101))
		add("\t\tu := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\tu += %d", j))
		}
		add("\t\t_ = u")
		add("\t}")
	}

	// Group 3 (~90 lines): completely self-contained small `if`s -> accept.
	add("\tif x > 200 {")
	add("\t\tv := x")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\tv += %d", j))
	}
	add("\t\t_ = v")
	add("\t}")
	for i := 0; i < 8; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+201))
		add("\t\tv := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\tv += %d", j))
		}
		add("\t\t_ = v")
		add("\t}")
	}

	add("endTarget:")
	add("\treturn x")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)
	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.GreaterOrEqual(t, infos[0].Lines, 180)
	require.NotEmpty(t, infos[0].ExtractableBlocks)

	for _, blk := range infos[0].ExtractableBlocks {
		assert.Equal(t, "slice", blk.Kind)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x int, early, jumpMid bool")
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assert.False(t, blk.StartLine <= escapingEnd && escapingStart <= blk.EndLine,
			"slice %d..%d must not overlap escaping goto statement %d..%d", blk.StartLine, blk.EndLine, escapingStart, escapingEnd)
		assert.False(t, blk.StartLine <= incomingEnd && incomingStart <= blk.EndLine,
			"slice %d..%d must not overlap incoming goto statement %d..%d", blk.StartLine, blk.EndLine, incomingStart, incomingEnd)
		spanText := strings.Join(lines[blk.StartLine-1:blk.EndLine], "\n")
		assert.NotContains(t, spanText, "goto endTarget")
		assert.NotContains(t, spanText, "midTarget:")
	}
}

func TestComplexityCollector_ExtractableBlocks_GoSharedBoundaryLines(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package boundary")
	add("")
	add("func nextCall(a, b int) { _ = a + b }")
	add("")
	add("func ProcessWithSharedLines(mode string, n int, flag bool) int {")
	add("\ttotal := 0")

	// 1. Top-level 30-line `if` ending with `}; nextCall(` followed by multiline args -> reject.
	// Inner body is 28 lines (<30), so neither the `if` nor its body may be emitted.
	dirtyTopIfStart := add("\tif flag {")
	add("\t\ta := n")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif a > %d {", i))
		add(fmt.Sprintf("\t\t\ta += %d", i+1))
		add("\t\t}")
	}
	dirtyTopIfEnd := add("\t}; nextCall(")
	add("\t\tn,")
	add("\t\t1,")
	add("\t)")

	// 2. Top-level 30-line `if` starting after another statement on the same line -> reject.
	dirtyStartIfLine := add("\tx := n; if x > 0 {")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif x > %d {", i))
		add(fmt.Sprintf("\t\t\tx += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = x")
	add("\t}")

	// 3. Top-level 30-line `for` ending with `}; nextCall(` -> reject.
	dirtyTopForStart := add("\tfor i := 0; i < n; i++ {")
	add("\t\tb := i")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif b > %d {", i))
		add(fmt.Sprintf("\t\t\tb += %d", i+1))
		add("\t\t}")
	}
	dirtyTopForEnd := add("\t}; nextCall(")
	add("\t\tn,")
	add("\t\t2,")
	add("\t)")

	// 4. Labeled statement sharing its line with `if` -> reject.
	add("\tif n < -999 { goto lblInline }")
	dirtyLabelIfLine := add("lblInline: if n > 5 {")
	add("\t\tc := n")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif c > %d {", i))
		add(fmt.Sprintf("\t\t\tc += %d", i+1))
		add("\t\t}")
	}
	add("\t}")

	// 5. Multiline block comment straddling start line of a 30-line `if` -> reject.
	add("\t/* straddling comment")
	dirtyCommentIfLine := add("\t*/ if n > 15 {")
	add("\t\td := n")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif d > %d {", i))
		add(fmt.Sprintf("\t\t\td += %d", i+1))
		add("\t\t}")
	}
	add("\t}")

	// 6. Oversized `if` (>150 lines) containing:
	//    (a) a recursively discovered 30-line `if` ending with `}; nextCall(` -> reject
	//    (b) a recursively discovered 30-line `if` starting with `y := n; if y > 0 {` -> reject
	//    (c) a clean recursively discovered 34-line `for` on whole lines -> accept
	add("\tif n > 0 {")
	dirtyNestedIfStart := add("\t\tif flag {")
	add("\t\t\te := n")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\t\tif e > %d {", i))
		add(fmt.Sprintf("\t\t\t\te += %d", i+1))
		add("\t\t\t}")
	}
	dirtyNestedIfEnd := add("\t\t}; nextCall(")
	add("\t\t\tn,")
	add("\t\t\t3,")
	add("\t\t)")

	dirtyNestedStartLine := add("\t\ty := n; if y > 0 {")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\t\tif y > %d {", i))
		add(fmt.Sprintf("\t\t\t\ty += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = y")
	add("\t\t}")

	cleanNestedForStart := add("\t\tfor j := 0; j < n; j++ {")
	add("\t\t\tf := j")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif f > %d && j >= 0 {", i))
		add(fmt.Sprintf("\t\t\t\tf += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = f")
	cleanNestedForEnd := add("\t\t}")

	// Oversized switch (>150 lines) inside oversized `if` with a case whose
	// 30-line `if` ends with `}; break` -> reject both the case and the nested `if`.
	add("\t\tswitch mode {")
	add("\t\tcase \"inlineBreak\":")
	dirtyCaseIfStart := add("\t\t\tif flag {")
	add("\t\t\t\tg := n")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\t\t\tif g > %d {", i))
		add(fmt.Sprintf("\t\t\t\t\tg += %d", i+1))
		add("\t\t\t\t}")
	}
	dirtyCaseIfEnd := add("\t\t\t}; break")
	add("\t\tdefault:")
	for i := 0; i < 125; i++ {
		add(fmt.Sprintf("\t\t\t_ = %d", i))
	}
	add("\t\t}")

	for i := 0; i < 35; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	// 7. Clean top-level 34-line `if` on dedicated lines -> accept.
	cleanTopIfStart := add("\tif n > 100 {")
	add("\t\th := n")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif h > %d && n > 0 {", i))
		add(fmt.Sprintf("\t\t\th += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = h")
	cleanTopIfEnd := add("\t}")

	add("\treturn total")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var target *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "ProcessWithSharedLines" {
			target = &infos[i]
			break
		}
	}
	require.NotNil(t, target)

	blocks := target.ExtractableBlocks
	require.Len(t, blocks, 2)

	gotSpans := make([][2]int, 0, len(blocks))
	for _, blk := range blocks {
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "mode string, n int, flag bool")
		assert.NotEqual(t, dirtyTopIfStart, blk.StartLine)
		assert.NotEqual(t, dirtyTopIfEnd, blk.EndLine)
		assert.NotEqual(t, dirtyStartIfLine, blk.StartLine)
		assert.NotEqual(t, dirtyTopForStart, blk.StartLine)
		assert.NotEqual(t, dirtyTopForEnd, blk.EndLine)
		assert.NotEqual(t, dirtyLabelIfLine, blk.StartLine)
		assert.NotEqual(t, dirtyCommentIfLine, blk.StartLine)
		assert.NotEqual(t, dirtyNestedIfStart, blk.StartLine)
		assert.NotEqual(t, dirtyNestedIfEnd, blk.EndLine)
		assert.NotEqual(t, dirtyNestedStartLine, blk.StartLine)
		assert.NotEqual(t, dirtyCaseIfStart, blk.StartLine)
		assert.NotEqual(t, dirtyCaseIfEnd, blk.EndLine)
		gotSpans = append(gotSpans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{cleanTopIfStart, cleanTopIfEnd},
		{cleanNestedForStart, cleanNestedForEnd},
	}, gotSpans)
}

func TestComplexityCollector_ExtractableBlocks_GoContiguousSliceSharedBoundaries(t *testing.T) {
	// Monolithic function of small (<30-line) top-level `if` statements so
	// collectGoContiguousSlices runs. Verify statements sharing lines with
	// `{`, `; nextCall(`, or `}` never produce incomplete-line slices.
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package slicebounds")
	add("")
	// First statement shares line with function opening `{`.
	funcOpenLine := add("func SmallGuardsWithSharedLines(x int, tailCall func(int, int)) int { if x > 0 {")
	add("\t\tt := x")
	for j := 0; j < 8; j++ {
		add(fmt.Sprintf("\t\tt += %d", j))
	}
	add("\t\t_ = t")
	add("\t}")

	// Middle small `if` statements, one of which ends with `}; tailCall(`.
	var dirtyCallLine int
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+1))
		add("\t\tu := x")
		for j := 0; j < 9; j++ {
			add(fmt.Sprintf("\t\tu += %d", j))
		}
		add("\t\t_ = u")
		if i == 2 {
			dirtyCallLine = add("\t}; tailCall(")
			add("\t\tx,")
			add("\t\t1,")
			add("\t)")
		} else {
			add("\t}")
		}
	}

	// Final `if` closes on the same line as the function's closing `}`.
	add("\tif x > 99 {")
	add("\t\tv := x")
	for j := 0; j < 8; j++ {
		add(fmt.Sprintf("\t\tv += %d", j))
	}
	add("\t\t_ = v")
	funcCloseLine := add("\t}; return x }")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var target *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "SmallGuardsWithSharedLines" {
			target = &infos[i]
			break
		}
	}
	require.NotNil(t, target)
	require.NotEmpty(t, target.ExtractableBlocks)

	for _, blk := range target.ExtractableBlocks {
		assert.Equal(t, "slice", blk.Kind)
		assert.NotEqual(t, funcOpenLine, blk.StartLine)
		assert.NotEqual(t, dirtyCallLine, blk.EndLine)
		assert.NotEqual(t, funcCloseLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x int, tailCall func(int, int)")
	}
}
func assertValidGoCallerWithoutSlice(t *testing.T, lines []string, startLine, endLine int) {
	t.Helper()
	var caller []string
	caller = append(caller, lines[:startLine-1]...)
	if strings.HasPrefix(strings.TrimSpace(lines[endLine-1]), "return") {
		caller = append(caller, "\treturn 0")
	} else {
		caller = append(caller, "\t// extracted helper call")
	}
	caller = append(caller, lines[endLine:]...)
	src := strings.Join(caller, "\n") + "\n"
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "caller.go", src, 0)
	require.NoError(t, err, "caller without lines %d..%d must parse:\n%s", startLine, endLine, src)
	var conf types.Config
	_, err = conf.Check("caller", fset, []*ast.File{file}, nil)
	require.NoError(t, err, "caller without lines %d..%d must type-check (no undefined identifiers):\n%s", startLine, endLine, src)
}

func TestComplexityCollector_ExtractableBlocks_GoDeferHandling(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package deferguard")
	add("")
	add("type locker struct{}")
	add("func (*locker) Lock() {}")
	add("func (*locker) Unlock() {}")
	add("func cleanup() {}")
	add("")
	add("func ProtectedWork(mu *locker, items []int, mode string, flag bool) int {")
	add("\ttotal := 0")

	// 1. 35-line `if` with function-scoped `defer mu.Unlock()` -> MUST BE REJECTED.
	deferIfStart := add("\tif flag {")
	add("\t\tmu.Lock()")
	add("\t\tdefer mu.Unlock()")
	add("\t\ta := len(items)")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif a > %d {", i))
		add(fmt.Sprintf("\t\t\ta += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = a")
	add("\t}")

	// 2. 34-line `for` with function-scoped `defer cleanup()` -> MUST BE REJECTED.
	deferForStart := add("\tfor _, item := range items {")
	add("\t\tdefer cleanup()")
	add("\t\tb := item")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif b > %d {", i))
		add(fmt.Sprintf("\t\t\tb += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = b")
	add("\t}")

	// 3. 36-line `if` with `defer func() { cleanup() }()` (defer itself is
	// function-scoped even though its callee is a func literal) -> MUST BE REJECTED.
	deferFuncLitCallStart := add("\tif len(items) > 1 {")
	add("\t\tdefer func() {")
	add("\t\t\tcleanup()")
	add("\t\t}()")
	add("\t\tc := len(items)")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif c > %d {", i))
		add(fmt.Sprintf("\t\t\tc += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = c")
	add("\t}")

	// 4. Oversized `switch` (>150 lines):
	//    - `case "deferred":` has function-scoped `defer mu.Unlock()` -> REJECT.
	//    - `case "nestedFuncLit":` has `defer` ONLY inside an IIFE `func() { ... }()` -> ACCEPT.
	add("\tswitch mode {")
	add("\tcase \"deferred\":")
	deferCaseStart := add("\t\tmu.Lock()")
	add("\t\tdefer mu.Unlock()")
	add("\t\td := len(items)")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif d > %d {", i))
		add(fmt.Sprintf("\t\t\td += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = d")
	add("\tcase \"nestedFuncLit\":")
	cleanCaseStart := add("\t\te := len(items)")
	add("\t\tfunc() {")
	add("\t\t\tmu.Lock()")
	add("\t\t\tdefer mu.Unlock()")
	add("\t\t\te += 1")
	add("\t\t}()")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif e > %d && len(items) >= 0 {", i))
		add(fmt.Sprintf("\t\t\te += %d", i+1))
		add("\t\t}")
	}
	cleanCaseEnd := add("\t\t_ = e")
	add("\tdefault:")
	for i := 0; i < 100; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	// 5. Clean 40-line `if` whose `defer`s live strictly inside a nested func
	// literal variable and a `go func() { ... }()` goroutine -> MUST BE ACCEPTED.
	cleanIfStart := add("\tif len(items) > 2 {")
	add("\t\tf := len(items)")
	add("\t\trun := func() {")
	add("\t\t\tmu.Lock()")
	add("\t\t\tdefer mu.Unlock()")
	add("\t\t\tf++")
	add("\t\t}")
	add("\t\trun()")
	add("\t\tgo func() {")
	add("\t\t\tdefer cleanup()")
	add("\t\t}()")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif f > %d && len(items) > 0 {", i))
		add(fmt.Sprintf("\t\t\tf += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = f")
	cleanIfEnd := add("\t}")

	add("\treturn total")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var target *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "ProtectedWork" {
			target = &infos[i]
			break
		}
	}
	require.NotNil(t, target)

	blocks := target.ExtractableBlocks
	require.Len(t, blocks, 2)

	gotSpans := make([][2]int, 0, len(blocks))
	for _, blk := range blocks {
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assert.NotEqual(t, deferIfStart, blk.StartLine)
		assert.NotEqual(t, deferForStart, blk.StartLine)
		assert.NotEqual(t, deferFuncLitCallStart, blk.StartLine)
		assert.NotEqual(t, deferCaseStart, blk.StartLine)
		gotSpans = append(gotSpans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{cleanCaseStart, cleanCaseEnd},
		{cleanIfStart, cleanIfEnd},
	}, gotSpans)
}

func TestComplexityCollector_ExtractableBlocks_GoContiguousSliceDefer(t *testing.T) {
	// Monolithic Go function of small (<30-line) top-level statements so
	// collectGoContiguousSlices runs. Verify function-scoped `defer` statements
	// are never included in contiguous slices, while defers inside nested func
	// literals remain allowed.
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package slicedefer")
	add("")
	add("func unlock() {}")
	add("")
	add("func SmallGuardsWithDefer(x int, flag bool) int {")

	// Group 1: 4 clean small `if`s (40 lines) BEFORE a bare `defer unlock()`.
	beforeStart := add("\tif x > 0 {")
	add("\t\ta := x")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\ta += %d", j))
	}
	add("\t\t_ = a")
	add("\t}")
	for i := 0; i < 3; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+1))
		add("\t\ta := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\ta += %d", j))
		}
		add("\t\t_ = a")
		add("\t}")
	}
	bareDeferLine := add("\tdefer unlock()")

	// Group 2: small `if` containing function-scoped `defer unlock()` inside its body.
	nestedDeferLine := add("\tif flag {")
	add("\t\tdefer unlock()")
	add("\t\tb := x")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\tb += %d", j))
	}
	add("\t\t_ = b")
	add("\t}")

	// Group 3: many clean small `if`s after the defers, one containing a nested
	// func literal with its own `defer unlock()` (which IS safe to extract).
	add("\tif x > 50 {")
	add("\t\tfunc() {")
	add("\t\t\tdefer unlock()")
	add("\t\t}()")
	add("\t\tc := x")
	for j := 0; j < 4; j++ {
		add(fmt.Sprintf("\t\tc += %d", j))
	}
	add("\t\t_ = c")
	add("\t}")
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("\tif x > %d {", 60+i))
		add("\t\tc := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\tc += %d", j))
		}
		add("\t\t_ = c")
		add("\t}")
	}

	add("\treturn x")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var target *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "SmallGuardsWithDefer" {
			target = &infos[i]
			break
		}
	}
	require.NotNil(t, target)
	require.GreaterOrEqual(t, len(target.ExtractableBlocks), 2)

	sawBefore := false
	sawAfterWithFuncLit := false
	for _, blk := range target.ExtractableBlocks {
		assert.Equal(t, "slice", blk.Kind)
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assert.False(t, blk.StartLine <= bareDeferLine && bareDeferLine <= blk.EndLine,
			"slice %d..%d must not include bare defer on line %d", blk.StartLine, blk.EndLine, bareDeferLine)
		assert.False(t, blk.StartLine <= nestedDeferLine && nestedDeferLine <= blk.EndLine,
			"slice %d..%d must not include function-scoped defer block on line %d", blk.StartLine, blk.EndLine, nestedDeferLine)
		if blk.StartLine == beforeStart && blk.EndLine < bareDeferLine {
			sawBefore = true
		}
		if blk.StartLine > nestedDeferLine {
			sawAfterWithFuncLit = true
		}
	}
	assert.True(t, sawBefore, "expected clean slice before bare defer")
	assert.True(t, sawAfterWithFuncLit, "expected clean slice after defers (with nested func-literal defer)")
}

func TestComplexityCollector_ExtractableBlocks_GoContiguousSliceEscapingDecls(t *testing.T) {
	// Monolithic Go function built from small (<30-line) top-level statements so
	// collectGoContiguousSlices runs. Verify:
	//  1. A slice stops before `result := compute(x)` when `result` is used afterward.
	//  2. A short prefix (<30 lines) before `var leaked = compute(x)` or a local
	//     `type`/`const` used later is rejected rather than emitting an uncompilable slice.
	//  3. A slice declaring `localOnly := compute(x)` used ONLY within the same
	//     slice (and only shadowed in an inner block later) IS accepted and does
	//     not cut off before `localOnly`'s consumers.
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package slicedecls")
	add("")
	add("func compute(v int) int { return v + 1 }")
	add("")
	add("func ManyGuardsWithDecls(x int, flag bool) int {")

	// Section 1: 4 clean 10-line `if`s (40 lines) followed by `result := compute(x)`
	// which is used at the end of the function. Slice must stop BEFORE `resultDeclLine`.
	sec1Start := add("\tif x > 0 {")
	add("\t\ta := x")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\ta += %d", j))
	}
	add("\t\t_ = a")
	add("\t}")
	for i := 0; i < 3; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+1))
		add("\t\ta := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\ta += %d", j))
		}
		add("\t\t_ = a")
		add("\t}")
	}
	resultDeclLine := add("\tresult := compute(x)")

	// Section 2: Only 2 small `if`s (20 lines, <30) before `var leaked = compute(x)`
	// (used at function end). No slice may include `leakedDeclLine`, and the
	// 20-line prefix cannot form a valid >=30-line slice before it.
	sec2Start := add("\tif result > 10 {")
	add("\t\tb := result")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\tb += %d", j))
	}
	add("\t\t_ = b")
	add("\t}")
	add("\tif result > 11 {")
	add("\t\tb := result")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\tb += %d", j))
	}
	add("\t\t_ = b")
	add("\t}")
	leakedDeclLine := add("\tvar leaked = compute(result)")

	// Section 3: Local `const` and `type` used at function end after a short
	// (<30-line) prefix -> neither may be captured in an emitted slice.
	add("\tif leaked > 20 {")
	add("\t\tc := leaked")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\tc += %d", j))
	}
	add("\t\t_ = c")
	add("\t}")
	constDeclLine := add("\tconst bonus = 7")
	typeDeclLine := add("\ttype pair struct{ a, b int }")

	// Section 4: 2 small `if`s + `localOnly := compute(leaked)` + 3 small `if`s
	// consuming `localOnly`. `localOnly` is NEVER referenced afterward except
	// shadowed inside an inner `if` block -> MUST be accepted as a self-contained
	// slice containing both the declaration and its consumers.
	sec4Start := add("\tif leaked > 30 {")
	add("\t\td := leaked")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\td += %d", j))
	}
	add("\t\t_ = d")
	add("\t}")
	add("\tif leaked > 31 {")
	add("\t\td := leaked")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\td += %d", j))
	}
	add("\t\t_ = d")
	add("\t}")
	localOnlyDeclLine := add("\tlocalOnly := compute(leaked)")
	var localOnlyLastUseLine int
	for i := 0; i < 3; i++ {
		add(fmt.Sprintf("\tif localOnly > %d {", i+40))
		add("\t\te := localOnly")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\te += %d", j))
		}
		add("\t\t_ = e")
		localOnlyLastUseLine = add("\t}")
	}

	// Padding (>150 lines) so the final uses of `result`, `leaked`, `bonus`,
	// and `pair` lie beyond extractBlockMaxLines from their declarations,
	// ensuring no <=150-line slice can pull in both the declaration and its
	// trailing use.
	for i := 0; i < 155; i++ {
		add(fmt.Sprintf("\t_ = %d", i))
	}

	// Trailing statements: shadow `localOnly` in an inner block (must NOT count
	// as a reference to the outer `localOnly`) and use `result`, `leaked`,
	// `bonus`, and `pair` so any slice capturing their declarations fails type-checking.
	add("\tif flag {")
	add("\t\tlocalOnly := 99")
	add("\t\t_ = localOnly")
	add("\t}")
	add("\tp := pair{a: result, b: leaked + bonus}")
	add("\treturn p.a + p.b")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var target *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "ManyGuardsWithDecls" {
			target = &infos[i]
			break
		}
	}
	require.NotNil(t, target)
	assert.GreaterOrEqual(t, target.Lines, 180)
	require.GreaterOrEqual(t, len(target.ExtractableBlocks), 2)

	sawSec1 := false
	sawSec4 := false
	for _, blk := range target.ExtractableBlocks {
		assert.Equal(t, "slice", blk.Kind)
		// Removing the slice from the caller MUST leave the caller compilable!
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assert.False(t, blk.StartLine <= resultDeclLine && resultDeclLine <= blk.EndLine,
			"slice %d..%d must not capture `result := compute(x)` on line %d", blk.StartLine, blk.EndLine, resultDeclLine)
		assert.False(t, blk.StartLine <= leakedDeclLine && leakedDeclLine <= blk.EndLine,
			"slice %d..%d must not capture `var leaked` on line %d", blk.StartLine, blk.EndLine, leakedDeclLine)
		assert.False(t, blk.StartLine <= constDeclLine && constDeclLine <= blk.EndLine,
			"slice %d..%d must not capture `const bonus` on line %d", blk.StartLine, blk.EndLine, constDeclLine)
		assert.False(t, blk.StartLine <= typeDeclLine && typeDeclLine <= blk.EndLine,
			"slice %d..%d must not capture `type pair` on line %d", blk.StartLine, blk.EndLine, typeDeclLine)
		assert.NotEqual(t, sec2Start, blk.StartLine, "short prefix before leaked var must not be emitted")

		if blk.StartLine == sec1Start && blk.EndLine < resultDeclLine {
			sawSec1 = true
		}
		if blk.StartLine == sec4Start && blk.EndLine >= localOnlyLastUseLine {
			assert.GreaterOrEqual(t, localOnlyDeclLine, blk.StartLine)
			sawSec4 = true
		}
	}
	assert.True(t, sawSec1, "expected slice boundary adjusted to stop before `result := compute(x)`")
	assert.True(t, sawSec4, "expected self-contained slice including `localOnly` and all of its uses")
}

func TestComplexityCollector_ExtractableBlocks_GoRecoverAndElseInitOuter(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package recoverguard")
	add("")
	add("func initVal(x int) int { return x + 1 }")
	add("")
	add("func DeferredRecovery(x int, flag bool) int {")
	add("\ttotal := 0")

	// 1. 35-line `if` calling built-in `recover()` directly -> MUST BE REJECTED
	//    (extracting `recover()` into a sub-helper breaks Go panic recovery).
	recoverIfStart := add("\tif flag {")
	add("\t\tif r := recover(); r != nil {")
	add("\t\t\ttotal = -1")
	add("\t\t}")
	add("\t\ta := x")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif a > %d {", i))
		add(fmt.Sprintf("\t\t\ta += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = a")
	add("\t}")

	// 2. Oversized `if initErr := initVal(x); initErr > 0 { ... } else { ... }`:
	//    `else` arm mutates `initErr` from the `if` init statement, so it must
	//    report OuterMutations >= 1 while a clean sibling block ranks ahead of it.
	add("\tif initErr := initVal(x); initErr > 0 {")
	for i := 0; i < 120; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t} else {")
	elseStart := add("\t\tb := initErr")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif b > %d {", i))
		add("\t\t\tinitErr++")
		add(fmt.Sprintf("\t\t\tb += %d", i+1))
		add("\t\t}")
	}
	elseEnd := add("\t\t_ = b")
	add("\t}")

	// 3. Clean 38-line `if` with `recover()` ONLY inside a nested func literal's
	//    own deferred closure -> MUST BE ACCEPTED and rank ahead of the mutating else arm.
	cleanStart := add("\tif x > 10 {")
	add("\t\tc := x")
	add("\t\tfunc() {")
	add("\t\t\tdefer func() { _ = recover() }()")
	add("\t\t\tc++")
	add("\t\t}()")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif c > %d && x > 0 {", i))
		add(fmt.Sprintf("\t\t\tc += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = c")
	cleanEnd := add("\t}")

	add("\treturn total")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var target *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "DeferredRecovery" {
			target = &infos[i]
			break
		}
	}
	require.NotNil(t, target)
	require.Len(t, target.ExtractableBlocks, 2)

	for _, blk := range target.ExtractableBlocks {
		assert.NotEqual(t, recoverIfStart, blk.StartLine)
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
	}
	assert.Equal(t, cleanStart, target.ExtractableBlocks[0].StartLine)
	assert.Equal(t, cleanEnd, target.ExtractableBlocks[0].EndLine)
	assert.Equal(t, 0, target.ExtractableBlocks[0].OuterMutations)

	assert.Equal(t, elseStart, target.ExtractableBlocks[1].StartLine)
	assert.Equal(t, elseEnd, target.ExtractableBlocks[1].EndLine)
	assert.GreaterOrEqual(t, target.ExtractableBlocks[1].OuterMutations, 1)
}

func TestComplexityCollector_ExtractableBlocks_GoReturnHandling(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package returnguard")
	add("")
	add("func DispatchWithReturns(items []int, mode string, flag bool) int {")
	add("\ttotal := 0")

	// 1. 35-line `if` with an early `return` targeting the enclosing function -> MUST BE REJECTED.
	returnIfStart := add("\tif flag {")
	add("\t\ta := len(items)")
	add("\t\tif a == 0 {")
	add("\t\t\treturn -1")
	add("\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif a > %d {", i))
		add(fmt.Sprintf("\t\t\ta += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = a")
	add("\t}")

	// 2. 36-line `for` with an early `return` targeting the enclosing function -> MUST BE REJECTED.
	returnForStart := add("\tfor _, item := range items {")
	add("\t\tb := item")
	add("\t\tif b < 0 {")
	add("\t\t\treturn b")
	add("\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif b > %d {", i))
		add(fmt.Sprintf("\t\t\tb += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = b")
	add("\t}")

	// 3. 75-line `if / else` where the `if` arm has an enclosing `return` (so
	//    both the whole `if` and the `if` arm are rejected) while the 35-line
	//    `else` arm has NO return -> only the `else` arm is accepted.
	ifElseStart := add("\tif len(items) > 1 {")
	add("\t\tc := len(items)")
	add("\t\tif c > 100 {")
	add("\t\t\treturn c")
	add("\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif c > %d {", i))
		add(fmt.Sprintf("\t\t\tc += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = c")
	add("\t} else {")
	cleanElseStart := add("\t\td := len(items)")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif d > %d {", i))
		add(fmt.Sprintf("\t\t\td += %d", i+1))
		add("\t\t}")
	}
	cleanElseEnd := add("\t\t_ = d")
	add("\t}")

	// 4. Oversized `switch` (>150 lines):
	//    - `case "earlyReturn":` has an enclosing `return` -> REJECT.
	//    - `case "closureReturn":` has `return` ONLY inside a nested `func() int` -> ACCEPT.
	add("\tswitch mode {")
	add("\tcase \"earlyReturn\":")
	returnCaseStart := add("\t\te := len(items)")
	add("\t\tif e == 0 {")
	add("\t\t\treturn 0")
	add("\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif e > %d {", i))
		add(fmt.Sprintf("\t\t\te += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = e")
	add("\tcase \"closureReturn\":")
	cleanCaseStart := add("\t\tf := len(items)")
	add("\t\tcalc := func(v int) int {")
	add("\t\t\tif v < 0 {")
	add("\t\t\t\treturn 0")
	add("\t\t\t}")
	add("\t\t\treturn v + 1")
	add("\t\t}")
	add("\t\tf = calc(f)")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif f > %d && len(items) >= 0 {", i))
		add(fmt.Sprintf("\t\t\tf += %d", i+1))
		add("\t\t}")
	}
	cleanCaseEnd := add("\t\t_ = f")
	add("\tdefault:")
	for i := 0; i < 100; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	// 5. Clean 39-line `if` whose `return`s live strictly inside a nested
	//    closure and goroutine -> MUST BE ACCEPTED.
	cleanIfStart := add("\tif len(items) > 2 {")
	add("\t\tg := len(items)")
	add("\t\tgo func() {")
	add("\t\t\tif g == 0 {")
	add("\t\t\t\treturn")
	add("\t\t\t}")
	add("\t\t}()")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif g > %d && len(items) > 0 {", i))
		add(fmt.Sprintf("\t\t\tg += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = g")
	cleanIfEnd := add("\t}")

	add("\treturn total")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var target *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "DispatchWithReturns" {
			target = &infos[i]
			break
		}
	}
	require.NotNil(t, target)

	blocks := target.ExtractableBlocks
	require.Len(t, blocks, 3)

	gotSpans := make([][2]int, 0, len(blocks))
	for _, blk := range blocks {
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assert.Equal(t, 0, blk.EarlyExits, "accepted Go block %d..%d must have zero enclosing early exits", blk.StartLine, blk.EndLine)
		assert.NotEqual(t, returnIfStart, blk.StartLine)
		assert.NotEqual(t, returnForStart, blk.StartLine)
		assert.NotEqual(t, ifElseStart, blk.StartLine)
		assert.NotEqual(t, returnCaseStart, blk.StartLine)
		gotSpans = append(gotSpans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{cleanElseStart, cleanElseEnd},
		{cleanCaseStart, cleanCaseEnd},
		{cleanIfStart, cleanIfEnd},
	}, gotSpans)
}

func TestComplexityCollector_ExtractableBlocks_GoContiguousSliceReturn(t *testing.T) {
	// Monolithic Go function built from small (<30-line) top-level statements so
	// collectGoContiguousSlices runs. Verify statements containing an enclosing
	// `return` are never included in contiguous slices, while `return` inside a
	// nested func literal remains allowed.
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package slicereturn")
	add("")
	add("func SmallGuardsWithReturn(x int, flag bool) int {")

	// Group 1: 4 clean small `if`s (40 lines) BEFORE an early-return guard.
	beforeStart := add("\tif x > 0 {")
	add("\t\ta := x")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\ta += %d", j))
	}
	add("\t\t_ = a")
	add("\t}")
	for i := 0; i < 3; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+1))
		add("\t\ta := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\ta += %d", j))
		}
		add("\t\t_ = a")
		add("\t}")
	}
	earlyReturnGuardLine := add("\tif x < 0 {")
	add("\t\treturn -1")
	add("\t}")

	// Group 2: Only 2 small `if`s (20 lines, <30) before a second return guard.
	shortPrefixStart := add("\tif flag {")
	add("\t\tb := x")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\tb += %d", j))
	}
	add("\t\t_ = b")
	add("\t}")
	add("\tif x == 42 {")
	add("\t\tb := x")
	for j := 0; j < 6; j++ {
		add(fmt.Sprintf("\t\tb += %d", j))
	}
	add("\t\t_ = b")
	add("\t}")
	secondReturnGuardLine := add("\tif x == 99 {")
	add("\t\treturn 99")
	add("\t}")

	// Group 3: Clean small `if`s after the return guards, starting with one that
	// has a `return` ONLY inside a nested func literal (which IS safe to extract).
	closureIfStart := add("\tif x > 50 {")
	add("\t\tval := func() int {")
	add("\t\t\treturn x + 1")
	add("\t\t}()")
	add("\t\tc := val")
	for j := 0; j < 4; j++ {
		add(fmt.Sprintf("\t\tc += %d", j))
	}
	add("\t\t_ = c")
	add("\t}")
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("\tif x > %d {", 60+i))
		add("\t\tc := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\tc += %d", j))
		}
		add("\t\t_ = c")
		add("\t}")
	}

	add("\treturn x")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var target *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "SmallGuardsWithReturn" {
			target = &infos[i]
			break
		}
	}
	require.NotNil(t, target)
	assert.GreaterOrEqual(t, target.Lines, 180)
	require.GreaterOrEqual(t, len(target.ExtractableBlocks), 2)

	sawBefore := false
	sawAfterWithClosure := false
	for _, blk := range target.ExtractableBlocks {
		assert.Equal(t, "slice", blk.Kind)
		assert.Equal(t, 0, blk.EarlyExits)
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assert.False(t, blk.StartLine <= earlyReturnGuardLine && earlyReturnGuardLine <= blk.EndLine,
			"slice %d..%d must not include early return guard on line %d", blk.StartLine, blk.EndLine, earlyReturnGuardLine)
		assert.False(t, blk.StartLine <= secondReturnGuardLine && secondReturnGuardLine <= blk.EndLine,
			"slice %d..%d must not include second return guard on line %d", blk.StartLine, blk.EndLine, secondReturnGuardLine)
		assert.NotEqual(t, shortPrefixStart, blk.StartLine, "short prefix before return guard must not be emitted")
		if blk.StartLine == beforeStart && blk.EndLine < earlyReturnGuardLine {
			sawBefore = true
		}
		if blk.StartLine == closureIfStart {
			sawAfterWithClosure = true
		}
	}
	assert.True(t, sawBefore, "expected clean slice before early return guard")
	assert.True(t, sawAfterWithClosure, "expected clean slice starting at closure-return guard")
}

func TestComplexityCollector_ExtractableBlocks_GoParenthesizedRecover(t *testing.T) {
	t.Run("single control blocks reject parenthesized recover", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package parenrecover")
		add("")
		add("func DeferredParenRecover(x int, flag bool) int {")
		add("\ttotal := 0")

		// 1. 35-line `if` calling `(recover)()` -> MUST BE REJECTED.
		parenRecoverStart := add("\tif flag {")
		add("\t\tif r := (recover)(); r != nil {")
		add("\t\t\ttotal = -1")
		add("\t\t}")
		add("\t\ta := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\ta += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = a")
		add("\t}")

		// 2. 35-line `if` calling `((recover))()` -> MUST BE REJECTED.
		doubleParenStart := add("\tif x < 0 {")
		add("\t\tif r := ((recover))(); r != nil {")
		add("\t\t\ttotal = -2")
		add("\t\t}")
		add("\t\tb := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif b > %d {", i))
			add(fmt.Sprintf("\t\t\tb += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = b")
		add("\t}")

		// 3. Clean 38-line `if` with `(recover)()` ONLY inside a nested deferred closure -> MUST BE ACCEPTED.
		cleanStart := add("\tif x > 10 {")
		add("\t\tc := x")
		add("\t\tfunc() {")
		add("\t\t\tdefer func() { _ = (recover)() }()")
		add("\t\t\tc++")
		add("\t\t}()")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif c > %d && x > 0 {", i))
			add(fmt.Sprintf("\t\t\tc += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = c")
		cleanEnd := add("\t}")

		for i := 0; i < 75; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		add("\treturn total")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		var target *GoFuncInfo
		for i := range infos {
			if infos[i].Name == "DeferredParenRecover" {
				target = &infos[i]
				break
			}
		}
		require.NotNil(t, target)
		assert.GreaterOrEqual(t, target.Lines, 180)
		require.Len(t, target.ExtractableBlocks, 1)
		assert.Equal(t, cleanStart, target.ExtractableBlocks[0].StartLine)
		assert.Equal(t, cleanEnd, target.ExtractableBlocks[0].EndLine)
		assert.NotEqual(t, parenRecoverStart, target.ExtractableBlocks[0].StartLine)
		assert.NotEqual(t, doubleParenStart, target.ExtractableBlocks[0].StartLine)
		assertValidGoCallerWithoutSlice(t, lines, target.ExtractableBlocks[0].StartLine, target.ExtractableBlocks[0].EndLine)
	})

	t.Run("contiguous slice fallback excludes parenthesized recover", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package parenrecoverslice")
		add("")
		add("func SmallBlocksWithParenRecover(x int) int {")
		beforeStart := add("\tif x > 0 {")
		add("\t\ta := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\ta += %d", j))
		}
		add("\t\t_ = a")
		add("\t}")
		for i := 1; i < 5; i++ {
			add(fmt.Sprintf("\tif x > %d {", i))
			add("\t\ta := x")
			for j := 0; j < 6; j++ {
				add(fmt.Sprintf("\t\ta += %d", j))
			}
			add("\t\t_ = a")
			add("\t}")
		}
		recoverLine := add("\tif r := (recover)(); r != nil {")
		add("\t\t_ = r")
		add("\t}")
		for i := 0; i < 14; i++ {
			add(fmt.Sprintf("\tif x > %d {", 20+i))
			add("\t\tb := x")
			for j := 0; j < 6; j++ {
				add(fmt.Sprintf("\t\tb += %d", j))
			}
			add("\t\t_ = b")
			add("\t}")
		}
		add("\treturn x")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		var target *GoFuncInfo
		for i := range infos {
			if infos[i].Name == "SmallBlocksWithParenRecover" {
				target = &infos[i]
				break
			}
		}
		require.NotNil(t, target)
		assert.GreaterOrEqual(t, target.Lines, 180)
		require.GreaterOrEqual(t, len(target.ExtractableBlocks), 2)

		sawBefore := false
		for _, blk := range target.ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
			assert.False(t, blk.StartLine <= recoverLine && recoverLine <= blk.EndLine,
				"slice %d..%d must not include parenthesized recover on line %d", blk.StartLine, blk.EndLine, recoverLine)
			if blk.StartLine == beforeStart && blk.EndLine < recoverLine {
				sawBefore = true
			}
		}
		assert.True(t, sawBefore, "expected clean slice before parenthesized recover")
	})
}

// //line directives remap reported positions; every span and threshold must
// use physical lines (studio-2t7.20).
func TestAnalyzeGoSource_LineDirectivesUsePhysicalLines(t *testing.T) {
	build := func(branches int, directive string) (src string, start, end int) {
		lines := []string{"package p", "", "func run(n int) int {"}
		start = len(lines) + 1
		lines = append(lines, "\tif n > 0 {")
		for i := 0; i < branches; i++ {
			lines = append(lines, fmt.Sprintf("\t\tif n > %d {", i), "\t\t\tprintln(n)", "\t\t}")
			if i == branches/2 {
				lines = append(lines, directive)
			}
		}
		lines = append(lines, "\t}")
		end = len(lines)
		for i := 0; i < 180; i++ {
			lines = append(lines, "\tprintln(n)")
		}
		lines = append(lines, "\treturn n", "}")
		return strings.Join(lines, "\n") + "\n", start, end
	}

	for _, directive := range []string{"//line gen.y:9000", "//line gen.y:5"} {
		t.Run(directive, func(t *testing.T) {
			src, start, end := build(12, directive)
			funcs, err := analyzeGoSource([]byte(src))
			require.NoError(t, err)
			require.Len(t, funcs, 1)
			total := strings.Count(src, "\n")
			assert.Equal(t, 3, funcs[0].StartLine)
			assert.Equal(t, total, funcs[0].EndLine)
			assert.Equal(t, total-4, funcs[0].Lines)
			require.Len(t, funcs[0].ExtractableBlocks, 1)
			blk := funcs[0].ExtractableBlocks[0]
			assert.Equal(t, []int{start, end, end - start + 1}, []int{blk.StartLine, blk.EndLine, blk.Lines})
		})
	}

	t.Run("oversized block is not shrunk", func(t *testing.T) {
		// 60 three-line branches span 183 physical lines, remapped to under 150.
		src, start, end := build(60, "//line gen.y:20")
		require.Greater(t, end-start+1, extractBlockMaxLines)
		funcs, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, funcs, 1)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.Equal(t, blk.EndLine-blk.StartLine+1, blk.Lines)
			assert.False(t, blk.StartLine == start, "oversized block reported: %+v", blk)
			assert.LessOrEqual(t, blk.EndLine, strings.Count(src, "\n"))
		}
	})
}

// Nested candidates must see locals declared earlier in every enclosing
// block, not only the function's and the block header's names.
func TestAnalyzeGoSource_NestedCandidatesSeeEnclosingLocals(t *testing.T) {
	tests := []struct {
		name, open, decl, mutate, tail, closing string
		mutations                               int
	}{
		{"if", "if n > 0 {", "total := 0", "total++", "println(total)", "}", 1},
		{"else", "if n > 0 {\nprintln(n)\n} else {", "total := 0", "total++", "println(total)", "}", 1},
		{"for", "for i := 0; i < n; i++ {", "var total int", "total += i", "println(total)", "}", 1},
		{"range", "for i := range n {", "total, other := 0, 1", "total, other = other, i", "println(total, other)", "}", 2},
		{"switch case", "switch n {\ncase 1:", "total := 0", "total++", "println(total)", "}", 1},
		{"select case", "select {\ncase <-ch:", "total := 0", "total++", "println(total)", "}", 1},
		{"two levels", "if n > 0 {\ntotal := 0\nfor range n {", "println(n)", "total++", "println(n)", "}\nprintln(total)\n}", 1},
		{"declared after", "if n > 0 {", "println(n)", "total++", "total := 0\nprintln(total)", "}", 0},
		{"declared in sibling block", "if n > 0 {", "{\ntotal := 0\nprintln(total)\n}", "total++", "println(n)", "}", 0},
		{"shadowed inside", "if n > 0 {", "total := 0", "total := 1; total++", "println(total)", "}", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []string{"package p", "", "var total int", "", "func run(n int, ch chan int) {"}
			add := func(s string) { lines = append(lines, strings.Split(s, "\n")...) }
			add(tt.open)
			add(tt.decl)
			start := len(lines) + 1
			add("if n > 1 {")
			for i := 0; i < 32; i++ {
				add("println(n)")
			}
			add(tt.mutate)
			add("}")
			end := len(lines)
			// Push every enclosing block past the 150-line limit.
			for i := 0; i < 160; i++ {
				add("println(n)")
			}
			add(tt.tail)
			add(tt.closing)
			add("}")

			funcs, err := analyzeGoSource([]byte(strings.Join(lines, "\n") + "\n"))
			require.NoError(t, err)
			require.Len(t, funcs, 1)
			require.Len(t, funcs[0].ExtractableBlocks, 1)
			blk := funcs[0].ExtractableBlocks[0]
			assert.Equal(t, []int{start, end}, []int{blk.StartLine, blk.EndLine})
			assert.Equal(t, tt.mutations, blk.OuterMutations)
		})
	}
}

func TestComplexityCollector_ExtractableBlocks_GoGotoAndFuncLitLabelScopes(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package gotoscopes")
	add("")
	add("func DispatchWithLabels(x int, mode string, flag bool) int {")

	// 1. Oversized `if / else`: `else` arm defines `lblElse:` and jumps to it from
	//    a nested `if` strictly inside `else`. The nested `if` MUST BE REJECTED
	//    (escaping `goto lblElse`), while a clean nested `if` before it IS accepted.
	add("\tif x > 100 {")
	for i := 0; i < 120; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t} else {")
	cleanNestedInElseStart := add("\t\tif x > 10 {")
	add("\t\t\tc := x")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif c > %d && x > 0 {", i))
		add(fmt.Sprintf("\t\t\t\tc += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = c")
	cleanNestedInElseEnd := add("\t\t}")
	escapingGotoNestedStart := add("\t\tif x > 20 {")
	add("\t\t\tif flag {")
	add("\t\t\t\tgoto lblElse")
	add("\t\t\t}")
	add("\t\t\td := x")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif d > %d {", i))
		add(fmt.Sprintf("\t\t\t\td += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = d")
	add("\t\t}")
	add("\tlblElse:")
	for i := 0; i < 90; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t\t_ = x")
	add("\t}")

	// 2. Oversized `switch`: `case "selfContained":` defines and jumps to `lblLocal:`
	//    entirely inside the case -> MUST BE ACCEPTED.
	add("\tswitch mode {")
	add("\tcase \"selfContained\":")
	cleanCaseStart := add("\t\te := x")
	add("\t\tif flag {")
	add("\t\t\tgoto lblLocal")
	add("\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif e > %d && x >= 0 {", i))
		add(fmt.Sprintf("\t\t\te += %d", i+1))
		add("\t\t}")
	}
	add("\tlblLocal:")
	cleanCaseEnd := add("\t\t_ = e")
	add("\tdefault:")
	for i := 0; i < 120; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	// 3. Clean 38-line `if` whose nested func literal defines `lblInner:` while the
	//    outer function also has `goto lblInner` -> func literal has its own label
	//    scope, so this block MUST BE ACCEPTED.
	cleanFuncLitLabelStart := add("\tif x > 50 {")
	add("\t\tf := x")
	add("\t\tfunc() {")
	add("\t\t\tgoto lblInner")
	add("\t\tlblInner:")
	add("\t\t\tf++")
	add("\t\t}()")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif f > %d && x > 0 {", i))
		add(fmt.Sprintf("\t\t\tf += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = f")
	cleanFuncLitLabelEnd := add("\t}")

	add("\tif x == -3 {")
	add("\t\tgoto lblInner")
	add("\t}")
	add("lblInner:")
	add("\treturn x")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	require.Len(t, infos, 1)

	blocks := infos[0].ExtractableBlocks
	require.Len(t, blocks, 3)

	gotSpans := make([][2]int, 0, len(blocks))
	for _, blk := range blocks {
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x int, mode string, flag bool")
		assert.NotEqual(t, escapingGotoNestedStart, blk.StartLine)
		gotSpans = append(gotSpans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{cleanNestedInElseStart, cleanNestedInElseEnd},
		{cleanCaseStart, cleanCaseEnd},
		{cleanFuncLitLabelStart, cleanFuncLitLabelEnd},
	}, gotSpans)
}

func TestComplexityCollector_ExtractableBlocks_GoTerminatingStatements(t *testing.T) {
	t.Run("value-returning infinite loop rejected while earlier clean block accepted", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package termfor")
		add("")
		add("func ServeLoop(x int) int {")
		cleanStart := add("\tif x > 0 {")
		add("\t\ta := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\ta += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = a")
		cleanEnd := add("\t}")
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		termForStart := add("\tfor {")
		add("\t\tb := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif b > %d {", i))
			add(fmt.Sprintf("\t\t\tb += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = b")
		add("\t}")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.Len(t, infos[0].ExtractableBlocks, 1)
		blk := infos[0].ExtractableBlocks[0]
		assert.NotEqual(t, termForStart, blk.StartLine)
		assert.Equal(t, []int{cleanStart, cleanEnd}, []int{blk.StartLine, blk.EndLine})
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x int")
	})

	t.Run("terminating if/else panic arm rejected while inner block before panic accepted", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package termif")
		add("")
		add("func MustCompute(x int) int {")
		add("\tif x > 0 {")
		for i := 0; i < 160; i++ {
			add(fmt.Sprintf("\t\t_ = %d", i))
		}
		add("\t\treturn x")
		add("\t} else {")
		elseBodyStart := add("\t\ta := x")
		cleanInnerStart := add("\t\tif a < 0 {")
		add("\t\t\tb := a")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\t\tif b > %d {", i))
			add(fmt.Sprintf("\t\t\t\tb += %d", i+1))
			add("\t\t\t}")
		}
		add("\t\t\t_ = b")
		cleanInnerEnd := add("\t\t}")
		add("\t\tpanic(a)")
		add("\t}")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.Len(t, infos[0].ExtractableBlocks, 1)
		blk := infos[0].ExtractableBlocks[0]
		assert.NotEqual(t, elseBodyStart, blk.StartLine)
		assert.Equal(t, []int{cleanInnerStart, cleanInnerEnd}, []int{blk.StartLine, blk.EndLine})
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x, a int")
	})

	t.Run("empty select in sibling branch preserves terminating if/else requirement", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package termemptyselect")
		add("")
		add("func BlockOrSpin(flag bool, x int) int {")
		cleanStart := add("\tif x > 0 {")
		add("\t\ta := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\ta += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = a")
		cleanEnd := add("\t}")
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		add("\tif flag {")
		add("\t\tselect {}")
		add("\t} else {")
		termForStart := add("\t\tfor {")
		add("\t\t\tb := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\t\tif b > %d {", i))
			add(fmt.Sprintf("\t\t\t\tb += %d", i+1))
			add("\t\t\t}")
		}
		add("\t\t\t_ = b")
		add("\t\t}")
		add("\t}")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.Len(t, infos[0].ExtractableBlocks, 1)
		blk := infos[0].ExtractableBlocks[0]
		assert.NotEqual(t, termForStart, blk.StartLine)
		assert.Equal(t, []int{cleanStart, cleanEnd}, []int{blk.StartLine, blk.EndLine})
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "flag bool, x int")
	})

	t.Run("goto in sibling branch preserves terminating if/else requirement", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package termgoto")
		add("")
		add("func RetryOrSpin(flag bool, x int) int {")
		cleanStart := add("\tif x > 0 {")
		add("\t\ta := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\ta += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = a")
		cleanEnd := add("\t}")
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		add("retry:")
		add("\tif flag {")
		add("\t\tgoto retry")
		add("\t} else {")
		termForStart := add("\t\tfor {")
		add("\t\t\tb := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\t\tif b > %d {", i))
			add(fmt.Sprintf("\t\t\t\tb += %d", i+1))
			add("\t\t\t}")
		}
		add("\t\t\t_ = b")
		add("\t\t}")
		add("\t}")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.Len(t, infos[0].ExtractableBlocks, 1)
		blk := infos[0].ExtractableBlocks[0]
		assert.NotEqual(t, termForStart, blk.StartLine)
		assert.Equal(t, []int{cleanStart, cleanEnd}, []int{blk.StartLine, blk.EndLine})
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "flag bool, x int")
	})

	t.Run("terminating switch and select panic cases rejected", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package termswitch")
		add("")
		add("func MustDispatch(mode string, ch <-chan int, x int) int {")
		add("\tswitch mode {")
		add("\tcase \"a\":")
		casePanicStart := add("\t\ta := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\ta += %d", i+1))
			add("\t\t}")
		}
		add("\t\tpanic(a)")
		add("\tcase \"sel\":")
		add("\t\tselect {")
		add("\t\tcase v := <-ch:")
		selectPanicStart := add("\t\t\tb := v")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\t\tif b > %d {", i))
			add(fmt.Sprintf("\t\t\t\tb += %d", i+1))
			add("\t\t\t}")
		}
		add("\t\t\tpanic(b)")
		add("\t\t}")
		add("\tdefault:")
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("\t\t_ = %d", i))
		}
		add("\t\treturn 0")
		add("\t}")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		for _, blk := range infos[0].ExtractableBlocks {
			assert.NotEqual(t, casePanicStart, blk.StartLine)
			assert.NotEqual(t, selectPanicStart, blk.StartLine)
			assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		}
	})

	t.Run("contiguous slice stops before terminating final statement", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package termslice")
		add("")
		add("func SmallGuardsThenLoop(x int) int {")
		for i := 0; i < 18; i++ {
			add(fmt.Sprintf("\tif x > %d {", i))
			add("\t\ta := x")
			for j := 0; j < 6; j++ {
				add(fmt.Sprintf("\t\ta += %d", j))
			}
			add("\t\t_ = a")
			add("\t}")
		}
		termLoopLine := add("\tfor {")
		add("\t\t_ = x")
		add("\t}")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.NotEmpty(t, infos[0].ExtractableBlocks)
		for _, blk := range infos[0].ExtractableBlocks {
			assert.Less(t, blk.EndLine, termLoopLine, "slice %d..%d must not remove final terminating loop at line %d", blk.StartLine, blk.EndLine, termLoopLine)
			assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		}
	})

	t.Run("void function still accepts infinite loop block", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package termvoid")
		add("")
		add("func RunForever(x int) {")
		for i := 0; i < 150; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		forStart := add("\tfor {")
		add("\t\ta := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\ta += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = a")
		forEnd := add("\t}")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.Len(t, infos[0].ExtractableBlocks, 1)
		assert.Equal(t, []int{forStart, forEnd}, []int{infos[0].ExtractableBlocks[0].StartLine, infos[0].ExtractableBlocks[0].EndLine})
		assertValidGoCallerWithoutSlice(t, lines, forStart, forEnd)
	})
}

func TestComplexityCollector_ExtractableBlocks_GoLocalTypeAndConst(t *testing.T) {
	t.Run("single control blocks reject enclosing local types and const-context local consts", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package localdecls")
		add("")
		add("func ProcessWithLocals(x int, anyVal any) int {")
		add("\ttype localRec struct { v int }")
		add("\trec := localRec{v: x}")
		add("\tconst bufSize = 16")

		// 1. Direct reference to function-local type `localRec` -> MUST BE REJECTED.
		directTypeStart := add("\tif x > 1 {")
		add("\t\ta := localRec{v: x}")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif a.v > %d {", i))
			add(fmt.Sprintf("\t\t\ta.v += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = a")
		add("\t}")

		// 2. Uses `rec` whose type is function-local `localRec` (without naming `localRec`) -> MUST BE REJECTED.
		typedVarStart := add("\tif x > 2 {")
		add("\t\tb := rec.v")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif b > %d {", i))
			add(fmt.Sprintf("\t\t\tb += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = b")
		add("\t}")

		// 3. Uses function-local `const bufSize` as array length -> MUST BE REJECTED.
		arrayLenConstStart := add("\tif x > 3 {")
		add("\t\tvar buf [bufSize]byte")
		add("\t\tc := len(buf) + x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif c > %d {", i))
			add(fmt.Sprintf("\t\t\tc += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = c")
		add("\t}")

		// 4. Uses function-local `const bufSize` in nested `const` declaration -> MUST BE REJECTED.
		nestedConstStart := add("\tif x > 4 {")
		add("\t\tconst doubled = bufSize * 2")
		add("\t\td := doubled + x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif d > %d {", i))
			add(fmt.Sprintf("\t\t\td += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = d")
		add("\t}")

		// 5. Uses function-local `const bufSize` as slice literal key -> MUST BE REJECTED.
		litKeyConstStart := add("\tif x > 5 {")
		add("\t\ts := []int{bufSize: x}")
		add("\t\te := len(s)")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif e > %d {", i))
			add(fmt.Sprintf("\t\t\te += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = e")
		add("\t}")

		// 6. Type switch binding `v` to function-local `localRec` in `case localRec:` -> MUST BE REJECTED.
		add("\tswitch v := anyVal.(type) {")
		add("\tcase localRec:")
		typeSwitchCaseStart := add("\t\tf := v.v")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif f > %d {", i))
			add(fmt.Sprintf("\t\t\tf += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = f")
		add("\tdefault:")
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("\t\t_ = %d", i))
		}
		add("\t}")

		// 7. Clean 36-line `if` that declares its OWN local type and only uses
		//    `bufSize` as a runtime value -> MUST BE ACCEPTED.
		cleanOwnTypeStart := add("\tif x > 10 {")
		add("\t\ttype innerRec struct { n int }")
		add("\t\tg := innerRec{n: x + bufSize}")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif g.n > %d && x > 0 {", i))
			add(fmt.Sprintf("\t\t\tg.n += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = g")
		cleanOwnTypeEnd := add("\t}")

		// 8. Clean 36-line `if` that shadows `type localRec int` inside the block -> MUST BE ACCEPTED.
		cleanShadowTypeStart := add("\tif x > 20 {")
		add("\t\ttype localRec int")
		add("\t\tvar h localRec = localRec(x)")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif int(h) > %d && x > 0 {", i))
			add(fmt.Sprintf("\t\t\th += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = h")
		cleanShadowTypeEnd := add("\t}")

		add("\treturn rec.v")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)

		blocks := infos[0].ExtractableBlocks
		require.Len(t, blocks, 2)

		gotSpans := make([][2]int, 0, len(blocks))
		for _, blk := range blocks {
			assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
			assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
			assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x, bufSize int")
			assert.NotEqual(t, directTypeStart, blk.StartLine)
			assert.NotEqual(t, typedVarStart, blk.StartLine)
			assert.NotEqual(t, arrayLenConstStart, blk.StartLine)
			assert.NotEqual(t, nestedConstStart, blk.StartLine)
			assert.NotEqual(t, litKeyConstStart, blk.StartLine)
			assert.NotEqual(t, typeSwitchCaseStart, blk.StartLine)
			gotSpans = append(gotSpans, [2]int{blk.StartLine, blk.EndLine})
		}
		assert.ElementsMatch(t, [][2]int{
			{cleanOwnTypeStart, cleanOwnTypeEnd},
			{cleanShadowTypeStart, cleanShadowTypeEnd},
		}, gotSpans)
	})

	t.Run("contiguous slice fallback skips statements referencing enclosing local type", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package localtypeslice")
		add("")
		add("func SmallGuardsWithLocalType(x int) int {")
		add("\ttype localPair struct { a int }")
		// Group 1: uses `localPair` -> must NOT be included in any emitted slice.
		dirtyStart := add("\tif x > 0 {")
		add("\t\tp := localPair{a: x}")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\tp.a += %d", j))
		}
		add("\t\t_ = p")
		dirtyEnd := add("\t}")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("\tif x > %d {", i+1))
			add("\t\tp := localPair{a: x}")
			for j := 0; j < 6; j++ {
				add(fmt.Sprintf("\t\tp.a += %d", j))
			}
			add("\t\t_ = p")
			add("\t}")
		}
		// Group 2: clean small `if`s not referencing `localPair`.
		cleanStart := add("\tif x > 50 {")
		add("\t\tb := x")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\tb += %d", j))
		}
		add("\t\t_ = b")
		add("\t}")
		for i := 0; i < 14; i++ {
			add(fmt.Sprintf("\tif x > %d {", 60+i))
			add("\t\tb := x")
			for j := 0; j < 6; j++ {
				add(fmt.Sprintf("\t\tb += %d", j))
			}
			add("\t\t_ = b")
			add("\t}")
		}
		add("\treturn x")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.NotEmpty(t, infos[0].ExtractableBlocks)
		for _, blk := range infos[0].ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assert.False(t, blk.StartLine <= dirtyEnd && dirtyStart <= blk.EndLine)
			assert.GreaterOrEqual(t, blk.StartLine, cleanStart)
			assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
			assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x int")
		}
	})
}

func TestComplexityCollector_ExtractableBlocks_GoRecoverInMapKeyAndLHS(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("package recoverhidden")
	add("")
	add("type box struct { val int }")
	add("func getBox(any) *box { return &box{} }")
	add("")
	add("func HiddenRecoverCalls(x int, items []int) int {")

	// 1. `recover()` inside map literal key -> MUST BE REJECTED.
	mapKeyStart := add("\tif x > 1 {")
	add("\t\tm := map[any]int{recover(): x}")
	add("\t\ta := len(m)")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif a > %d {", i))
		add(fmt.Sprintf("\t\t\ta += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = a")
	add("\t}")

	// 2. `recover()` inside call expression on LHS of assignment -> MUST BE REJECTED.
	lhsCallStart := add("\tif x > 2 {")
	add("\t\tgetBox(recover()).val = x")
	add("\t\tb := x")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif b > %d {", i))
		add(fmt.Sprintf("\t\t\tb += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = b")
	add("\t}")

	// 3. `recover()` inside range LHS expression -> MUST BE REJECTED.
	rangeLHSStart := add("\tif x > 3 {")
	add("\t\tfor getBox(recover()).val = range items {")
	add("\t\t\tc := x")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif c > %d {", i))
		add(fmt.Sprintf("\t\t\t\tc += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = c")
	add("\t\t}")
	add("\t}")

	for i := 0; i < 80; i++ {
		add(fmt.Sprintf("\t_ = %d", i))
	}

	// 4. Clean 35-line `if` -> MUST BE ACCEPTED.
	cleanStart := add("\tif x > 10 {")
	add("\t\td := x")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif d > %d && x > 0 {", i))
		add(fmt.Sprintf("\t\t\td += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = d")
	cleanEnd := add("\t}")

	add("\treturn x")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var target *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "HiddenRecoverCalls" {
			target = &infos[i]
			break
		}
	}
	require.NotNil(t, target)
	require.Len(t, target.ExtractableBlocks, 1)
	blk := target.ExtractableBlocks[0]
	assert.Equal(t, []int{cleanStart, cleanEnd}, []int{blk.StartLine, blk.EndLine})
	assert.NotEqual(t, mapKeyStart, blk.StartLine)
	assert.NotEqual(t, lhsCallStart, blk.StartLine)
	assert.NotEqual(t, rangeLHSStart, blk.StartLine)
	assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
}

func TestComplexityCollector_ExtractableBlocks_GoShortRedeclLocalType(t *testing.T) {
	t.Run("same-scope short redeclaration preserves local-typed variables", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package shortredecl")
		add("")
		add("func makeUnnamed() (struct{ N int }, bool) { return struct{ N int }{N: 1}, true }")
		add("")
		add("func RedeclareLocalTypes(flag bool, anyVal any, n int) int {")
		add("\ttype Local struct{ N int }")
		add("\tvar x *Local")
		add("\tx, ok := nil, true")
		add("\tvar y Local")
		add("\ty, ok2 := makeUnnamed()")
		add("\tvar plain int = n")

		// 1. Reads x.N after same-scope `x, ok := nil, true` -> x is still *Local -> MUST BE REJECTED.
		redeclNilStart := add("\tif ok && x != nil {")
		add("\t\ta := x.N")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\ta += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = a")
		add("\t}")

		// 2. Reads y.N after same-scope multi-return `y, ok2 := makeUnnamed()` -> y is still Local -> MUST BE REJECTED.
		redeclMultiStart := add("\tif ok2 {")
		add("\t\tb := y.N")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif b > %d {", i))
			add(fmt.Sprintf("\t\t\tb += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = b")
		add("\t}")

		// 3. Type switch `case *Local:` redeclares v with `v, ok3 := nil, true` -> MUST BE REJECTED.
		add("\tswitch v := anyVal.(type) {")
		add("\tcase *Local:")
		typeSwitchCaseStart := add("\t\tv, ok3 := nil, true")
		typeSwitchNestedStart := add("\t\tif ok3 && v != nil {")
		add("\t\t\tc := v.N")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\t\tif c > %d {", i))
			add(fmt.Sprintf("\t\t\t\tc += %d", i+1))
			add("\t\t\t}")
		}
		add("\t\t\t_ = c")
		add("\t\t}")
		add("\tdefault:")
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("\t\t_ = %d", i))
		}
		add("\t}")

		// 4. Inner block shadows outer plain `plain int` with `*Local` via multi-return
		//    AND shadows outer `x *Local` with `int` while binding `z` to outer `x` (*Local).
		add("\tif flag {")
		add("\t\tgetLocal := func() (*Local, bool) { return &Local{N: n}, true }")
		add("\t\tplain, okLocal := getLocal()")
		shadowedToLocalStart := add("\t\tif okLocal && plain != nil {")
		add("\t\t\td := plain.N")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\t\tif d > %d {", i))
			add(fmt.Sprintf("\t\t\t\td += %d", i+1))
			add("\t\t\t}")
		}
		add("\t\t\t_ = d")
		add("\t\t}")
		add("\t\tx, z := n, x")
		rhsBeforeLhsStart := add("\t\tif z != nil {")
		add("\t\t\te := z.N")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\t\tif e > %d {", i))
			add(fmt.Sprintf("\t\t\t\te += %d", i+1))
			add("\t\t\t}")
		}
		add("\t\t\t_ = e")
		add("\t\t}")
		// Clean 35-line nested `if` reading shadowed `x` (now `int`) -> MUST BE ACCEPTED.
		cleanShadowedStart := add("\t\tif x > 0 {")
		add("\t\t\tf := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\t\tif f > %d && n >= 0 {", i))
			add(fmt.Sprintf("\t\t\t\tf += %d", i+1))
			add("\t\t\t}")
		}
		add("\t\t\t_ = f")
		cleanShadowedEnd := add("\t\t}")
		add("\t\t_ = x")
		for i := 0; i < 70; i++ {
			add(fmt.Sprintf("\t\t_ = %d", i))
		}
		add("\t}")

		add("\treturn plain")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		var target *GoFuncInfo
		for i := range infos {
			if infos[i].Name == "RedeclareLocalTypes" {
				target = &infos[i]
				break
			}
		}
		require.NotNil(t, target)
		require.Len(t, target.ExtractableBlocks, 1)
		blk := target.ExtractableBlocks[0]
		assert.Equal(t, []int{cleanShadowedStart, cleanShadowedEnd}, []int{blk.StartLine, blk.EndLine})
		assert.NotEqual(t, redeclNilStart, blk.StartLine)
		assert.NotEqual(t, redeclMultiStart, blk.StartLine)
		assert.NotEqual(t, typeSwitchCaseStart, blk.StartLine)
		assert.NotEqual(t, typeSwitchNestedStart, blk.StartLine)
		assert.NotEqual(t, shadowedToLocalStart, blk.StartLine)
		assert.NotEqual(t, rhsBeforeLhsStart, blk.StartLine)
		assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x, n int")
	})

	t.Run("contiguous slice rejects same-block short redeclaration of local-typed var", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package shortredeclslice")
		add("")
		add("func SmallGuardsWithRedecl(n int) int {")
		add("\ttype Local struct{ N int }")
		add("\tvar x *Local")
		// Group 1: two small clean `if`s, then same-block `x, ok := nil, true` and
		// small `if` reading `x.N`. No slice may capture `redeclLine` or `useLine`.
		for i := 0; i < 2; i++ {
			add(fmt.Sprintf("\tif n > %d {", i))
			add("\t\ta := n")
			for j := 0; j < 6; j++ {
				add(fmt.Sprintf("\t\ta += %d", j))
			}
			add("\t\t_ = a")
			add("\t}")
		}
		redeclLine := add("\tx, ok := nil, true")
		useStart := add("\tif ok && x != nil {")
		add("\t\tb := x.N")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\tb += %d", j))
		}
		add("\t\t_ = b")
		useEnd := add("\t}")
		// Group 2: clean small `if`s that do not touch `x`.
		cleanStart := add("\tif n > 50 {")
		add("\t\tc := n")
		for j := 0; j < 6; j++ {
			add(fmt.Sprintf("\t\tc += %d", j))
		}
		add("\t\t_ = c")
		add("\t}")
		for i := 0; i < 15; i++ {
			add(fmt.Sprintf("\tif n > %d {", 60+i))
			add("\t\tc := n")
			for j := 0; j < 6; j++ {
				add(fmt.Sprintf("\t\tc += %d", j))
			}
			add("\t\t_ = c")
			add("\t}")
		}
		add("\treturn n")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.NotEmpty(t, infos[0].ExtractableBlocks)
		for _, blk := range infos[0].ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assert.False(t, blk.StartLine <= redeclLine && redeclLine <= blk.EndLine,
				"slice %d..%d must not include same-block redeclaration on line %d", blk.StartLine, blk.EndLine, redeclLine)
			assert.False(t, blk.StartLine <= useEnd && useStart <= blk.EndLine,
				"slice %d..%d must not include local-typed use %d..%d", blk.StartLine, blk.EndLine, useStart, useEnd)
			assert.GreaterOrEqual(t, blk.StartLine, cleanStart)
			assertValidGoCallerWithoutSlice(t, lines, blk.StartLine, blk.EndLine)
			assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "n int")
		}
	})
}

func TestComplexityCollector_ExtractableBlocks_GoAddressOfOuterMutation(t *testing.T) {
	type addrCase struct {
		name      string
		stmt      string
		wantMut   int
		extraDecl string
	}
	cases := []addrCase{
		{name: "call arg &a", stmt: "\t\tparse(&a)", wantMut: 1},
		{name: "pointer alias q := &a; *q = 3", stmt: "\t\tq := &a\n\t\t*q = 3", wantMut: 1},
		{name: "field address &s.Val", stmt: "\t\tparse(&s.Val)", wantMut: 1, extraDecl: "\ts := box{Val: 1}"},
		{name: "index address &arr[0]", stmt: "\t\tparse(&arr[0])", wantMut: 1, extraDecl: "\tarr := [2]int{1, 2}"},
		{name: "parenthesized &(a)", stmt: "\t\tparse(&(a))", wantMut: 1},
		{name: "closure taking &a", stmt: "\t\tfunc() { parse(&a) }()", wantMut: 1},
		{name: "composite literal &box{Val: a} is read only", stmt: "\t\t_ = &box{Val: a}", wantMut: 0},
		{name: "shadowed local a := 1; parse(&a)", stmt: "\t\ta := 1\n\t\tparse(&a)", wantMut: 0},
		{name: "shadowed closure param", stmt: "\t\tfunc(a int) { parse(&a) }(1)", wantMut: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lines []string
			add := func(s string) int {
				lines = append(lines, s)
				return len(lines)
			}
			add("package sample")
			add("type box struct{ Val int }")
			add("func parse(p *int) { *p = 7 }")
			add("func Monolith(n int) int {")
			add("\ta := n")
			if tc.extraDecl != "" {
				add(tc.extraDecl)
			}
			// Block 1: target span containing the address-of pattern.
			targetStart := add("\tif n > 0 {")
			for _, ln := range strings.Split(tc.stmt, "\n") {
				add(ln)
			}
			add("\t\tlocal := 0")
			for i := 0; i < 12; i++ {
				add(fmt.Sprintf("\t\tif n > %d {", i+1))
				add(fmt.Sprintf("\t\t\tlocal += %d", i+1))
				add("\t\t}")
			}
			add("\t\t_ = local")
			targetEnd := add("\t}")

			// Block 2: clean sibling block with 0 outer mutations.
			cleanStart := add("\tif n < 100 {")
			add("\t\tlocal := 0")
			for i := 0; i < 12; i++ {
				add(fmt.Sprintf("\t\tif n > %d {", i+1))
				add(fmt.Sprintf("\t\t\tlocal += %d", i+1))
				add("\t\t}")
			}
			add("\t\t_ = local")
			cleanEnd := add("\t}")

			for i := 0; i < 110; i++ {
				add(fmt.Sprintf("\t_ = %d", i))
			}
			if tc.extraDecl != "" {
				if strings.Contains(tc.extraDecl, "s :=") {
					add("\treturn a + s.Val")
				} else {
					add("\treturn a + arr[0]")
				}
			} else {
				add("\treturn a")
			}
			add("}")

			src := strings.Join(lines, "\n") + "\n"
			assertValidGoSource(t, src)

			infos, err := analyzeGoSource([]byte(src))
			require.NoError(t, err)
			var monolith *GoFuncInfo
			for i := range infos {
				if infos[i].Name == "Monolith" {
					monolith = &infos[i]
					break
				}
			}
			require.NotNil(t, monolith)
			blocks := monolith.ExtractableBlocks
			require.Len(t, blocks, 2)

			var targetBlk, cleanBlk *ExtractableBlock
			for i := range blocks {
				switch {
				case blocks[i].StartLine == targetStart && blocks[i].EndLine == targetEnd:
					targetBlk = &blocks[i]
				case blocks[i].StartLine == cleanStart && blocks[i].EndLine == cleanEnd:
					cleanBlk = &blocks[i]
				}
			}
			require.NotNil(t, targetBlk, "expected target block %d..%d", targetStart, targetEnd)
			require.NotNil(t, cleanBlk, "expected clean block %d..%d", cleanStart, cleanEnd)
			assert.Equal(t, tc.wantMut, targetBlk.OuterMutations)
			assert.Equal(t, 0, cleanBlk.OuterMutations)
			if tc.wantMut > 0 {
				// Clean sibling must outrank the mutating address-of block.
				assert.Equal(t, cleanStart, blocks[0].StartLine)
			}
		})
	}
}

func TestComplexityCollector_ExtractableBlocks_GoPointerReceiverMethodMutation(t *testing.T) {
	type methodCase struct {
		name      string
		extraDecl string
		params    string
		stmt      string
		retExpr   string
		wantMut   int
	}
	cases := []methodCase{
		{
			name:      "value local custom pointer-receiver method",
			extraDecl: "\tvar c counter",
			stmt:      "\t\tc.bump(n)",
			retExpr:   "c.n",
			wantMut:   1,
		},
		{
			name:      "composite-init value local custom pointer-receiver method",
			extraDecl: "\tc := counter{n: n}",
			stmt:      "\t\tc.bump(n)",
			retExpr:   "c.n",
			wantMut:   1,
		},
		{
			name:    "interface param known mutator WriteString",
			params:  "n int, b stringWriter",
			stmt:    "\t\tb.WriteString(\"x\")",
			retExpr: "b.Len()",
			wantMut: 1,
		},
		{
			name:      "pointer local same-file pointer-receiver method",
			extraDecl: "\tc := &counter{n: n}",
			stmt:      "\t\tc.bump(n)",
			retExpr:   "c.n",
			wantMut:   1,
		},
		{
			name:    "pointer param same-file pointer-receiver method",
			params:  "n int, c *counter",
			stmt:    "\t\tc.bump(n)",
			retExpr: "c.n",
			wantMut: 1,
		},
		{
			name:      "pointer local known mutator WriteString without same-file ptr method",
			extraDecl: "\tvar b *extBuf",
			stmt:      "\t\tif b != nil {\n\t\t\tb.WriteString(\"x\")\n\t\t}",
			retExpr:   "n",
			wantMut:   1,
		},
		{
			name:      "nested struct field value local pointer-receiver method",
			extraDecl: "\tvar w wrapper",
			stmt:      "\t\tw.c.bump(n)",
			retExpr:   "w.c.n",
			wantMut:   1,
		},
		{
			name:      "array element value local pointer-receiver method",
			extraDecl: "\tvar arr [2]counter",
			stmt:      "\t\tarr[0].bump(n)",
			retExpr:   "arr[0].n",
			wantMut:   1,
		},
		{
			name:      "read-only String and Len on value local",
			extraDecl: "\tvar b extBuf",
			stmt:      "\t\t_ = b.String()\n\t\t_ = b.Len()",
			retExpr:   "b.Len()",
			wantMut:   0,
		},
		{
			name:    "read-only Error on error param",
			params:  "n int, err error",
			stmt:    "\t\tif err != nil {\n\t\t\t_ = err.Error()\n\t\t}",
			retExpr: "n",
			wantMut: 0,
		},
		{
			name:      "shadowed local pointer-receiver method is not outer mutation",
			extraDecl: "\tvar c counter",
			stmt:      "\t\tvar c counter\n\t\tc.bump(n)",
			retExpr:   "c.n",
			wantMut:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lines []string
			add := func(s string) int {
				lines = append(lines, s)
				return len(lines)
			}
			add("package sample")
			add("type counter struct{ n int }")
			add("func (c *counter) bump(d int) { c.n += d }")
			add("type wrapper struct{ c counter }")
			add("type stringWriter interface { WriteString(string); String() string; Len() int }")
			add("type extBuf struct{ s string }")
			add("func (b extBuf) WriteString(s string) {}")
			add("func (b extBuf) String() string { return b.s }")
			add("func (b extBuf) Len() int { return len(b.s) }")
			params := tc.params
			if params == "" {
				params = "n int"
			}
			add(fmt.Sprintf("func Monolith(%s) int {", params))
			if tc.extraDecl != "" {
				add(tc.extraDecl)
			}
			targetStart := add("\tif n > 0 {")
			for _, ln := range strings.Split(tc.stmt, "\n") {
				add(ln)
			}
			add("\t\tlocal := 0")
			for i := 0; i < 12; i++ {
				add(fmt.Sprintf("\t\tif n > %d {", i+1))
				add(fmt.Sprintf("\t\t\tlocal += %d", i+1))
				add("\t\t}")
			}
			add("\t\t_ = local")
			targetEnd := add("\t}")

			cleanStart := add("\tif n < 100 {")
			add("\t\tlocal := 0")
			for i := 0; i < 12; i++ {
				add(fmt.Sprintf("\t\tif n > %d {", i+1))
				add(fmt.Sprintf("\t\t\tlocal += %d", i+1))
				add("\t\t}")
			}
			add("\t\t_ = local")
			cleanEnd := add("\t}")

			for i := 0; i < 110; i++ {
				add(fmt.Sprintf("\t_ = %d", i))
			}
			add(fmt.Sprintf("\treturn %s", tc.retExpr))
			add("}")

			src := strings.Join(lines, "\n") + "\n"
			assertValidGoSource(t, src)

			infos, err := analyzeGoSource([]byte(src))
			require.NoError(t, err)
			var monolith *GoFuncInfo
			for i := range infos {
				if infos[i].Name == "Monolith" {
					monolith = &infos[i]
					break
				}
			}
			require.NotNil(t, monolith)
			blocks := monolith.ExtractableBlocks
			require.Len(t, blocks, 2)

			var targetBlk, cleanBlk *ExtractableBlock
			for i := range blocks {
				switch {
				case blocks[i].StartLine == targetStart && blocks[i].EndLine == targetEnd:
					targetBlk = &blocks[i]
				case blocks[i].StartLine == cleanStart && blocks[i].EndLine == cleanEnd:
					cleanBlk = &blocks[i]
				}
			}
			require.NotNil(t, targetBlk, "expected target block %d..%d", targetStart, targetEnd)
			require.NotNil(t, cleanBlk, "expected clean block %d..%d", cleanStart, cleanEnd)
			assert.Equal(t, tc.wantMut, targetBlk.OuterMutations)
			assert.Equal(t, 0, cleanBlk.OuterMutations)
			if tc.wantMut > 0 {
				assert.Equal(t, cleanStart, blocks[0].StartLine)
			}
		})
	}
}

// --- TypeScript / JavaScript monolithic extractable-block tests ---

// buildMonolithicTSFile builds a monolithic TypeScript function (>=200 lines) with:
//  1. A coupled `for` loop (47 lines) mutating 3 outer variables (`total`, `errors`, `status`).
//  2. An oversized `switch` (>150 lines) whose clean 42-line `case "invoice":` arm has
//     zero outer mutations and a trailing `break;` that must be trimmed.
//  3. A clean 46-line `for` loop with zero outer mutations and a nested arrow callback
//     that returns internally (must NOT disqualify the outer loop).
func buildMonolithicTSFile() (src string, cleanCaseStart, cleanCaseEnd, cleanLoopStart, cleanLoopEnd, coupledStart, coupledEnd int) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("export function processOrder(")
	add("  { orderId, mode }: { orderId: string; mode: string },")
	add("  items: number[],")
	add("): number {")
	add("  let total = 0;")
	add("  let errors = 0;")
	add("  let status = 0;")

	// Block 1: Heavily coupled 47-line loop (mutates total, errors, status).
	coupledStart = add("  for (let idx = 0; idx < items.length; idx++) {")
	add("    const item = items[idx];")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("    if (item > %d && idx >= 0) {", i))
		add("      total += item;")
		add("      errors++;")
		add("      status = idx;")
		add("    }")
	}
	coupledEnd = add("  }")

	// Block 2: Oversized switch (>150 lines total) so whole switch cannot be
	// extracted, forcing selection of its clean 42-line `case "invoice":` arm.
	add("  switch (mode) {")
	add("    case \"invoice\":")
	cleanCaseStart = add("      let localSum = 0;")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("      if (orderId.length > %d || localSum > %d) {", i, i*2))
		add(fmt.Sprintf("        localSum += %d;", i+1))
		add("      }")
	}
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("      localSum += %d;", i))
	}
	cleanCaseEnd = add("      void localSum;")
	add("      break;")
	add("    default:")
	for i := 0; i < 115; i++ {
		add(fmt.Sprintf("      void %d;", i))
	}
	add("      break;")
	add("  }")

	// Block 3: Clean 46-line loop with zero outer mutations and a nested arrow
	// callback containing `return` (must not reject outer loop).
	cleanLoopStart = add("  for (let i = 0; i < items.length; i++) {")
	add("    let acc = items[i];")
	add("    const mapped = items.map((x) => {")
	add("      return x + 1;")
	add("    });")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("    if (acc > %d && mapped.length > 0) {", i*3))
		add(fmt.Sprintf("      acc += %d;", i))
		add("    }")
	}
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("    acc += %d;", i))
	}
	add("    void acc;")
	cleanLoopEnd = add("  }")

	// Padding so total function lines easily exceed 180.
	for i := 0; i < 50; i++ {
		add(fmt.Sprintf("  void %d;", i))
	}
	add("  return total + errors + status;")
	add("}")

	return strings.Join(lines, "\n") + "\n", cleanCaseStart, cleanCaseEnd, cleanLoopStart, cleanLoopEnd, coupledStart, coupledEnd
}

func TestComplexityCollector_ExtractableBlocks_TypeScriptMonolithic(t *testing.T) {
	dir := t.TempDir()
	tsSrc, caseStart, caseEnd, loopStart, loopEnd, coupledStart, coupledEnd := buildMonolithicTSFile()
	tsLines := strings.Split(strings.TrimSuffix(tsSrc, "\n"), "\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "handler.ts"), []byte(tsSrc), 0o600))

	c := &ComplexityCollector{}
	signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
	require.NoError(t, err)

	sigs := filterByKind(signals, "complex-function")
	require.Len(t, sigs, 1)
	sig := sigs[0]

	assert.Contains(t, sig.Tags, "extractable-slice")
	assert.Contains(t, sig.Description, "EXTRACTABLE_SLICES:")
	assert.Contains(t, sig.Description, "add characterization tests before extracting a single <=150-line helper")

	m, ok := c.Metrics().(*ComplexityMetrics)
	require.True(t, ok)
	require.Len(t, m.Functions, 1)
	blocks := m.Functions[0].ExtractableBlocks
	require.Len(t, blocks, 3)

	for i, blk := range blocks {
		assert.GreaterOrEqual(t, blk.Lines, 30, "block %d shorter than 30 lines", i)
		assert.LessOrEqual(t, blk.Lines, 150, "block %d exceeds 150 lines", i)
		assert.Equal(t, blk.EndLine-blk.StartLine+1, blk.Lines)
		assert.GreaterOrEqual(t, blk.Branches, 1)
		assertBalancedBraces(t, tsLines, blk.StartLine, blk.EndLine)
		assert.Contains(t, sig.Description, fmt.Sprintf("lines %d..%d", blk.StartLine, blk.EndLine))
		for j := i + 1; j < len(blocks); j++ {
			assert.False(t, blk.StartLine <= blocks[j].EndLine && blocks[j].StartLine <= blk.EndLine,
				"blocks %d and %d must not overlap", i, j)
		}
	}

	// Clean zero-mutation blocks outrank the coupled loop.
	assert.Equal(t, 0, blocks[0].OuterMutations)
	assert.Equal(t, 0, blocks[1].OuterMutations)
	assert.ElementsMatch(t, [][2]int{
		{loopStart, loopEnd},
		{caseStart, caseEnd},
	}, [][2]int{
		{blocks[0].StartLine, blocks[0].EndLine},
		{blocks[1].StartLine, blocks[1].EndLine},
	})

	// Coupled loop ranks third and reports outer mutations.
	assert.Equal(t, coupledStart, blocks[2].StartLine)
	assert.Equal(t, coupledEnd, blocks[2].EndLine)
	assert.GreaterOrEqual(t, blocks[2].OuterMutations, 3)
}

func TestComplexityCollector_ExtractableBlocks_JSExitsAndFallback(t *testing.T) {
	t.Run("rejects escaping return and switch-continue while accepting clean sibling blocks", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("function dispatch(items, mode, stop) {")
		add("  const results = [];")

		// 1. 35-line `if` containing direct `return` -> MUST BE REJECTED.
		retIfStart := add("  if (stop) {")
		add("    let a = items.length;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (a > %d) {", i))
			add(fmt.Sprintf("      a += %d;", i+1))
			add("    }")
		}
		add("    return a;")
		add("  }")

		// 2. Oversized loop (>150 lines) containing a 36-line `switch` whose case
		//    executes `continue;` targeting the outer loop -> MUST BE REJECTED,
		//    alongside a clean 36-line `if` reusing `const tmp` -> MUST BE ACCEPTED.
		add("  for (let idx = 0; idx < items.length; idx++) {")
		badSwStart := add("    switch (mode) {")
		add("      case \"skip\":")
		add("        let s = items[idx];")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("        if (s > %d) {", i))
			add(fmt.Sprintf("          s += %d;", i+1))
			add("        }")
		}
		add("        continue;")
		add("    }")

		cleanIfStart := add("    if (items[idx] > 10) {")
		add("      let tmp = items[idx];")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("      if (tmp > %d && idx >= 0) {", i))
			add(fmt.Sprintf("        tmp += %d;", i+1))
			add("      }")
		}
		add("      void tmp;")
		cleanIfEnd := add("    }")

		// Sibling reusing `let tmp` inside its own block must not penalize cleanIfStart.
		add("    if (items[idx] < 0) {")
		add("      let tmp = 0;")
		add("      void tmp;")
		add("    }")
		for i := 0; i < 95; i++ {
			add(fmt.Sprintf("    void %d;", i))
		}
		add("  }")
		add("  return results.length;")
		add("}")

		funcs := extractFunctions(lines, "dispatch.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.Len(t, funcs[0].ExtractableBlocks, 1)
		blk := funcs[0].ExtractableBlocks[0]
		assert.Equal(t, cleanIfStart, blk.StartLine)
		assert.Equal(t, cleanIfEnd, blk.EndLine)
		assert.Equal(t, "if", blk.Kind)
		assert.Equal(t, 0, blk.OuterMutations)
		assert.NotEqual(t, retIfStart, blk.StartLine)
		assert.NotEqual(t, badSwStart, blk.StartLine)
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
	})

	t.Run("contiguous slice fallback on small JS guards", func(t *testing.T) {
		var lines []string
		add := func(s string) { lines = append(lines, s) }
		add("export const processGuards = (x) => {")
		add("  let total = 0;")
		for i := 0; i < 18; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i))
			add("    let local = x;")
			for j := 0; j < 7; j++ {
				add(fmt.Sprintf("    local += %d;", j))
			}
			add("    if (local > 50) {")
			add("      local -= 5;")
			add("    }")
			add("    void local;")
			add("  }")
		}
		add("  return total;")
		add("};")

		funcs := extractFunctions(lines, "guards.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.NotEmpty(t, funcs[0].ExtractableBlocks)
		assert.LessOrEqual(t, len(funcs[0].ExtractableBlocks), 3)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assert.GreaterOrEqual(t, blk.Lines, 30)
			assert.LessOrEqual(t, blk.Lines, 150)
			assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		}
	})

	t.Run("below-threshold TS function emits no extractable hints", func(t *testing.T) {
		dir := t.TempDir()
		tsSrc := `export function moderate(items: number[]): number {
  let sum = 0;
  for (const item of items) {
    if (item > 0) {
      if (item % 2 === 0) {
        if (item % 4 === 0) {
          sum += item;
        } else {
          sum += item * 2;
        }
      } else {
        sum += 1;
      }
    }
  }
  return sum;
}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "small.ts"), []byte(tsSrc), 0o600))
		c := &ComplexityCollector{}
		signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
		require.NoError(t, err)
		for _, sig := range filterByKind(signals, "complex-function") {
			assert.NotContains(t, sig.Tags, "extractable-slice")
			assert.NotContains(t, sig.Description, "EXTRACTABLE_SLICES:")
		}
	})
}

// --- Python monolithic extractable-block tests ---

// buildMonolithicPythonFile builds a monolithic Python function (>=200 lines) with:
//  1. A coupled `for` loop (45 lines) mutating 3 outer variables (`total`, `errors`, `records`).
//  2. An oversized `match` (>150 lines) whose clean 42-line `case "invoice":` arm has
//     zero outer mutations.
//  3. A clean 45-line `for` loop with zero outer mutations, reusing local `acc` and
//     containing a nested `def helper()` with `return` (must NOT reject outer loop).
func buildMonolithicPythonFile() (src string, cleanCaseStart, cleanCaseEnd, cleanLoopStart, cleanLoopEnd, coupledStart, coupledEnd int) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}

	add("def process_order(")
	add("    order_id: str,")
	add("    items: list[int],")
	add("    mode: str,")
	add(") -> int:")
	add("    \"\"\"")
	add("    if fake_docstring_branch:")
	add("        return 0")
	add("    \"\"\"")
	add("    total = 0")
	add("    errors = 0")
	add("    records = []")

	// Block 1: Heavily coupled 45-line loop (mutates total, errors, records).
	coupledStart = add("    for idx, item in enumerate(items):")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("        if item > %d and idx >= 0:", i))
		add("            total += item")
		add("            errors += 1")
		add("            records.append(item)")
	}
	coupledEnd = len(lines)

	// Block 2: Oversized `match` (>150 lines) so whole match cannot be extracted,
	// forcing selection of its clean 42-line `case "invoice":` arm.
	add("    match mode:")
	add("        case \"invoice\":")
	cleanCaseStart = add("            acc = 0")
	for i := 0; i < 14; i++ {
		add(fmt.Sprintf("            if len(order_id) > %d or acc > %d:", i, i*2))
		add(fmt.Sprintf("                acc += %d", i+1))
	}
	for i := 0; i < 13; i++ {
		add(fmt.Sprintf("            acc += %d", i))
	}
	cleanCaseEnd = len(lines)
	add("        case _:")
	for i := 0; i < 115; i++ {
		add(fmt.Sprintf("            _ = %d", i))
	}

	// Block 3: Clean 45-line loop reusing local `acc` and containing nested `def`
	// with `return` (must NOT disqualify the outer loop or penalize Block 2's `acc`).
	cleanLoopStart = add("    for item in items:")
	add("        acc = item")
	add("        def step(v):")
	add("            return v + 1")
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("        if acc > %d and item >= 0:", i*2))
		add("            acc = step(acc)")
	}
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("        acc += %d", i))
	}
	cleanLoopEnd = len(lines)

	// Padding so total function lines easily exceed 180.
	for i := 0; i < 30; i++ {
		add(fmt.Sprintf("    _ = %d", i))
	}
	add("    return total + errors + len(records)")

	return strings.Join(lines, "\n") + "\n", cleanCaseStart, cleanCaseEnd, cleanLoopStart, cleanLoopEnd, coupledStart, coupledEnd
}

func TestComplexityCollector_ExtractableBlocks_PythonMonolithic(t *testing.T) {
	dir := t.TempDir()
	pySrc, caseStart, caseEnd, loopStart, loopEnd, coupledStart, coupledEnd := buildMonolithicPythonFile()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "handler.py"), []byte(pySrc), 0o600))

	c := &ComplexityCollector{}
	signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
	require.NoError(t, err)

	sigs := filterByKind(signals, "complex-function")
	require.Len(t, sigs, 1)
	sig := sigs[0]

	assert.Contains(t, sig.Tags, "extractable-slice")
	assert.Contains(t, sig.Description, "EXTRACTABLE_SLICES:")
	assert.Contains(t, sig.Description, "add characterization tests before extracting a single <=150-line helper")

	m, ok := c.Metrics().(*ComplexityMetrics)
	require.True(t, ok)
	require.Len(t, m.Functions, 1)
	blocks := m.Functions[0].ExtractableBlocks
	require.Len(t, blocks, 3)

	for i, blk := range blocks {
		assert.GreaterOrEqual(t, blk.Lines, 30, "block %d shorter than 30 lines", i)
		assert.LessOrEqual(t, blk.Lines, 150, "block %d exceeds 150 lines", i)
		assert.Equal(t, blk.EndLine-blk.StartLine+1, blk.Lines)
		assert.GreaterOrEqual(t, blk.Branches, 1)
		assert.Contains(t, sig.Description, fmt.Sprintf("lines %d..%d", blk.StartLine, blk.EndLine))
		for j := i + 1; j < len(blocks); j++ {
			assert.False(t, blk.StartLine <= blocks[j].EndLine && blocks[j].StartLine <= blk.EndLine,
				"blocks %d and %d must not overlap", i, j)
		}
	}

	// Both clean zero-mutation blocks outrank the coupled loop (and sibling `acc`
	// reuse must NOT falsely penalize the match-case arm).
	assert.Equal(t, 0, blocks[0].OuterMutations)
	assert.Equal(t, 0, blocks[1].OuterMutations)
	assert.ElementsMatch(t, [][2]int{
		{loopStart, loopEnd},
		{caseStart, caseEnd},
	}, [][2]int{
		{blocks[0].StartLine, blocks[0].EndLine},
		{blocks[1].StartLine, blocks[1].EndLine},
	})

	// Coupled loop ranks third and detects all 3 outer mutations (`total`, `errors`, `records`).
	assert.Equal(t, coupledStart, blocks[2].StartLine)
	assert.Equal(t, coupledEnd, blocks[2].EndLine)
	assert.GreaterOrEqual(t, blocks[2].OuterMutations, 3)
}

func TestComplexityCollector_ExtractableBlocks_PythonLeaksExitsAndFallback(t *testing.T) {
	t.Run("rejects returning blocks and penalizes leaked local bindings vs clean blocks", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("def pipeline(items, flag):")
		// 1. 35-line `if` with direct `return` -> MUST BE REJECTED.
		retIfStart := add("    if flag:")
		add("        a = len(items)")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if a > %d:", i))
			add(fmt.Sprintf("            a += %d", i+1))
		}
		add("        return a")

		// 2. 35-line `if` that binds `leaked_val` consumed at function end -> outer mutation >= 1.
		leakIfStart := add("    if len(items) > 1:")
		add("        leaked_val = 0")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if len(items) > %d:", i))
			add(fmt.Sprintf("            leaked_val += %d", i+1))
		}
		leakIfEnd := len(lines)

		// 3. Clean 35-line `if` with zero outer mutations -> MUST rank ahead of leakIfStart.
		cleanIfStart := add("    if len(items) > 2:")
		add("        local_acc = 0")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if len(items) > %d and local_acc >= 0:", i))
			add(fmt.Sprintf("            local_acc += %d", i+1))
		}
		cleanIfEnd := len(lines)

		for i := 0; i < 95; i++ {
			add(fmt.Sprintf("    _ = %d", i))
		}
		add("    return leaked_val")

		funcs := extractFunctions(lines, "pipeline.py", extToSpec[".py"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		blocks := funcs[0].ExtractableBlocks
		require.Len(t, blocks, 2)
		assert.NotEqual(t, retIfStart, blocks[0].StartLine)
		assert.NotEqual(t, retIfStart, blocks[1].StartLine)

		// Clean block ranks first with 0 outer mutations; leaking block ranks second with >= 1.
		assert.Equal(t, cleanIfStart, blocks[0].StartLine)
		assert.Equal(t, cleanIfEnd, blocks[0].EndLine)
		assert.Equal(t, 0, blocks[0].OuterMutations)

		assert.Equal(t, leakIfStart, blocks[1].StartLine)
		assert.Equal(t, leakIfEnd, blocks[1].EndLine)
		assert.GreaterOrEqual(t, blocks[1].OuterMutations, 1)
	})

	t.Run("contiguous slice fallback on small Python guards", func(t *testing.T) {
		var lines []string
		add := func(s string) { lines = append(lines, s) }
		add("def many_small_guards(x):")
		add("    total = 0")
		for i := 0; i < 20; i++ {
			add(fmt.Sprintf("    if x > %d:", i))
			add("        tmp = x")
			for j := 0; j < 6; j++ {
				add(fmt.Sprintf("        tmp += %d", j))
			}
			add("        if tmp > 100:")
			add("            tmp -= 10")
		}
		add("    return total")

		funcs := extractFunctions(lines, "guards.py", extToSpec[".py"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.NotEmpty(t, funcs[0].ExtractableBlocks)
		assert.LessOrEqual(t, len(funcs[0].ExtractableBlocks), 3)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assert.GreaterOrEqual(t, blk.Lines, 30)
			assert.LessOrEqual(t, blk.Lines, 150)
		}
	})

	t.Run("below-threshold Python function emits no extractable hints", func(t *testing.T) {
		dir := t.TempDir()
		pySrc := `def moderate(items):
    total = 0
    for item in items:
        if item > 0:
            if item % 2 == 0:
                if item % 4 == 0:
                    total += item
                else:
                    total += item * 2
            else:
                total += 1
    return total
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "small.py"), []byte(pySrc), 0o600))
		c := &ComplexityCollector{}
		signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
		require.NoError(t, err)
		for _, sig := range filterByKind(signals, "complex-function") {
			assert.NotContains(t, sig.Tags, "extractable-slice")
			assert.NotContains(t, sig.Description, "EXTRACTABLE_SLICES:")
		}
	})
}

func TestComplexityCollector_ExtractableBlocks_InlineEscapingExits(t *testing.T) {
	t.Run("JavaScript rejects inline escaping exits and keeps clean loop with inline local exits and callbacks", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("function processInlineExits(items, mode, failed, gen) {")
		add("  const result = 0;")

		// 1. 35-line `if` with braceless inline `if (failed) return result;` -> MUST BE REJECTED.
		inlineRetStart := add("  if (mode === \"inline-ret\") {")
		add("    let a = items.length;")
		add("    if (failed) return result;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (a > %d) {", i))
			add(fmt.Sprintf("      a += %d;", i+1))
			add("    }")
		}
		add("    void a;")
		add("  }")

		// 2. 35-line `if` with braced inline `if (failed) { return result; }` -> MUST BE REJECTED.
		bracedRetStart := add("  if (mode === \"braced-ret\") {")
		add("    let b = items.length;")
		add("    if (failed) { return result; }")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (b > %d) {", i))
			add(fmt.Sprintf("      b += %d;", i+1))
			add("    }")
		}
		add("    void b;")
		add("  }")

		// 3. 35-line `if` with escaping return + inline callback on the same line -> MUST BE REJECTED.
		retWithCbStart := add("  if (mode === \"ret-cb\") {")
		add("    let c = items.length;")
		add("    if (failed) return items.map((x) => { return x + 1; });")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (c > %d) {", i))
			add(fmt.Sprintf("      c += %d;", i+1))
			add("    }")
		}
		add("    void c;")
		add("  }")

		// 4. Oversized switch (>150 lines) whose case arm has inline `if (failed) break;` -> MUST BE REJECTED.
		add("  switch (mode) {")
		add("    case \"inline-break\":")
		swBreakCaseStart := add("      let s = items.length;")
		add("      if (failed) break;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("      if (s > %d) {", i))
			add(fmt.Sprintf("        s += %d;", i+1))
			add("      }")
		}
		add("      void s;")
		add("      break;")
		add("    default:")
		for i := 0; i < 115; i++ {
			add(fmt.Sprintf("      void %d;", i))
		}
		add("      break;")
		add("  }")

		// 5. 35-line `for` loop with inline labeled `if (failed) break outer;` -> MUST BE REJECTED.
		labeledLoopStart := add("  outer: for (let i = 0; i < items.length; i++) {")
		add("    let l = items[i];")
		add("    if (failed) break outer;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (l > %d) {", i))
			add(fmt.Sprintf("      l += %d;", i+1))
			add("    }")
		}
		add("    void l;")
		add("  }")

		// 6. Clean 38-line `for` loop with non-escaping inline `continue`/`break`,
		//    single-line arrow callback containing `return`, property `.return()`,
		//    and object key `{ return: 1 }` -> MUST BE ACCEPTED.
		cleanLoopStart := add("  for (let i = 0; i < items.length; i++) {")
		add("    let acc = items[i];")
		add("    if (acc === 0) continue;")
		add("    if (acc < 0) { break; }")
		add("    const mapped = items.map((x) => { return x + 1; });")
		add("    const cfg = { return: 1, break: false };")
		add("    gen.return(cfg.return);")
		for i := 0; i < 9; i++ {
			add(fmt.Sprintf("    if (acc > %d && mapped.length > 0) {", i))
			add(fmt.Sprintf("      acc += %d;", i+1))
			add("    }")
		}
		add("    void acc;")
		cleanLoopEnd := add("  }")

		add("  return result;")
		add("}")

		funcs := extractFunctions(lines, "inline_exits.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.Len(t, funcs[0].ExtractableBlocks, 1)
		blk := funcs[0].ExtractableBlocks[0]
		assert.Equal(t, cleanLoopStart, blk.StartLine)
		assert.Equal(t, cleanLoopEnd, blk.EndLine)
		assert.Equal(t, "for", blk.Kind)
		assert.NotEqual(t, inlineRetStart, blk.StartLine)
		assert.NotEqual(t, bracedRetStart, blk.StartLine)
		assert.NotEqual(t, retWithCbStart, blk.StartLine)
		assert.NotEqual(t, swBreakCaseStart, blk.StartLine)
		assert.NotEqual(t, labeledLoopStart, blk.StartLine)
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
	})

	t.Run("JavaScript contiguous slice fallback rejects top-level inline return", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("function guardPipeline(x, failed) {")
		add("  let result = 0;")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i))
			add("    let local = x;")
			for j := 0; j < 4; j++ {
				add(fmt.Sprintf("    local += %d;", j))
			}
			add("    void local;")
			add("  }")
		}
		inlineRetLine := add("  if (failed) return result;")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i+10))
			add("    let local = x;")
			for j := 0; j < 6; j++ {
				add(fmt.Sprintf("    local += %d;", j))
			}
			add("    void local;")
			add("  }")
		}
		add("  return result;")
		add("}")

		funcs := extractFunctions(lines, "guard_pipeline.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		assert.GreaterOrEqual(t, funcs[0].Lines, 180)
		require.NotEmpty(t, funcs[0].ExtractableBlocks)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.False(t, blk.StartLine <= inlineRetLine && inlineRetLine <= blk.EndLine,
				"slice %d..%d must not contain inline escaping return at line %d", blk.StartLine, blk.EndLine, inlineRetLine)
			assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		}
	})

	t.Run("Python rejects inline escaping exits and keeps clean loop with inline local exits and nested def", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("def process_inline_exits(items, mode, failed):")
		add("    result = 0")

		// 1. 35-line `if` with inline `if failed: return result` -> MUST BE REJECTED.
		inlineRetStart := add("    if mode == \"inline-ret\":")
		add("        a = len(items)")
		add("        if failed: return result")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if a > %d:", i))
			add(fmt.Sprintf("            a += %d", i+1))
		}

		// 2. 35-line `if` with semicolon inline `b = 1; return b` -> MUST BE REJECTED.
		semiRetStart := add("    if mode == \"semi-ret\":")
		add("        b = len(items)")
		add("        b = b + 1; return b")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if b > %d:", i))
			add(fmt.Sprintf("            b += %d", i+1))
		}

		// 3. 35-line `if` with inline `if failed: yield result` -> MUST BE REJECTED.
		inlineYieldStart := add("    if mode == \"inline-yield\":")
		add("        c = len(items)")
		add("        if failed: yield result")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if c > %d:", i))
			add(fmt.Sprintf("            c += %d", i+1))
		}

		// 4. 35-line `if` (not inside any loop) with inline `if failed: break` -> MUST BE REJECTED.
		inlineBreakStart := add("    if mode == \"inline-break\":")
		add("        d = len(items)")
		add("        if failed: break")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if d > %d:", i))
			add(fmt.Sprintf("            d += %d", i+1))
		}

		// 5. Clean 38-line `for` loop with inline local `continue`/`break` and
		//    single-line nested `def step(v): return v + 1` -> MUST BE ACCEPTED.
		cleanLoopStart := add("    for item in items:")
		add("        acc = item")
		add("        if acc == 0: continue")
		add("        if acc < 0: break")
		add("        def step(v): return v + 1")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if acc > %d and item >= 0:", i))
			add("            acc = step(acc)")
		}
		cleanLoopEnd := len(lines)

		for i := 0; i < 20; i++ {
			add(fmt.Sprintf("    _ = %d", i))
		}
		add("    return result")

		funcs := extractFunctions(lines, "inline_exits.py", extToSpec[".py"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.Len(t, funcs[0].ExtractableBlocks, 1)
		blk := funcs[0].ExtractableBlocks[0]
		assert.Equal(t, cleanLoopStart, blk.StartLine)
		assert.Equal(t, cleanLoopEnd, blk.EndLine)
		assert.Equal(t, "for", blk.Kind)
		assert.NotEqual(t, inlineRetStart, blk.StartLine)
		assert.NotEqual(t, semiRetStart, blk.StartLine)
		assert.NotEqual(t, inlineYieldStart, blk.StartLine)
		assert.NotEqual(t, inlineBreakStart, blk.StartLine)
	})

	t.Run("Python contiguous slice fallback rejects top-level inline return", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("def guard_pipeline(x, failed):")
		add("    result = 0")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("    if x > %d:", i))
			add("        local = x")
			for j := 0; j < 4; j++ {
				add(fmt.Sprintf("        local += %d", j))
			}
		}
		inlineRetLine := add("    if failed: return result")
		for i := 0; i < 20; i++ {
			add(fmt.Sprintf("    if x > %d:", i+10))
			add("        local = x")
			for j := 0; j < 7; j++ {
				add(fmt.Sprintf("        local += %d", j))
			}
		}
		add("    return result")

		funcs := extractFunctions(lines, "guard_pipeline.py", extToSpec[".py"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		assert.GreaterOrEqual(t, funcs[0].Lines, 180)
		require.NotEmpty(t, funcs[0].ExtractableBlocks)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.False(t, blk.StartLine <= inlineRetLine && inlineRetLine <= blk.EndLine,
				"slice %d..%d must not contain inline escaping return at line %d", blk.StartLine, blk.EndLine, inlineRetLine)
		}
	})
}

func assertBalancedJSDelimiters(t *testing.T, lines []string, startLine, endLine int) {
	t.Helper()
	assertBalancedBraces(t, lines, startLine, endLine)
	pDepth, sqDepth := 0, 0
	for idx, l := range lines[startLine-1 : endLine] {
		clean := stripStringsAndComments(l, ".js")
		for _, ch := range clean {
			switch ch {
			case '(':
				pDepth++
			case ')':
				pDepth--
				assert.GreaterOrEqual(t, pDepth, 0, "unmatched ')' on line %d: %q", startLine+idx, l)
			case '[':
				sqDepth++
			case ']':
				sqDepth--
				assert.GreaterOrEqual(t, sqDepth, 0, "unmatched ']' on line %d: %q", startLine+idx, l)
			}
		}
	}
	assert.Equal(t, 0, pDepth, "parentheses must be balanced across lines %d..%d", startLine, endLine)
	assert.Equal(t, 0, sqDepth, "brackets must be balanced across lines %d..%d", startLine, endLine)
}

func TestComplexityCollector_ExtractableBlocks_JSMultilineCallAndBracketsAcrossBoundary(t *testing.T) {
	t.Run("fallback slice does not split multiline call or array literal crossing 80-line boundary", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("function processPipeline(x, first, second, third, alpha, beta, gamma) {")
		add("  let total = 0;")

		// Section 1: 11 small 7-line `if` guards = 77 lines, followed immediately
		// by a 5-line multiline call spanning lines 78..82 of the slice so the
		// 80-line threshold lands inside `first,` / `second,`.
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i))
			add("    let local = x;")
			add(fmt.Sprintf("    local += %d;", i+1))
			add(fmt.Sprintf("    local += %d;", i+2))
			add(fmt.Sprintf("    local += %d;", i+3))
			add("    void local;")
			add("  }")
		}
		callStart := add("  process(")
		add("    first,")
		add("    second,")
		add("    third,")
		callEnd := add("  );")

		// Section 2: 11 small 7-line `if` guards = 77 lines, followed by a 5-line
		// multiline array literal crossing the 80-line threshold.
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i+50))
			add("    let local = x;")
			add(fmt.Sprintf("    local += %d;", i+1))
			add(fmt.Sprintf("    local += %d;", i+2))
			add(fmt.Sprintf("    local += %d;", i+3))
			add("    void local;")
			add("  }")
		}
		arrStart := add("  const batch = [")
		add("    alpha,")
		add("    beta,")
		add("    gamma,")
		arrEnd := add("  ];")
		add("  void batch;")

		// Section 3: 11 small 7-line `if` guards = 77 lines, followed by a
		// semicolon-free multiline call chained with `.then(...)` crossing line 80.
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i+100))
			add("    let local = x;")
			add(fmt.Sprintf("    local += %d;", i+1))
			add(fmt.Sprintf("    local += %d;", i+2))
			add(fmt.Sprintf("    local += %d;", i+3))
			add("    void local;")
			add("  }")
		}
		chainStart := add("  runAsync(")
		add("    first,")
		add("    second")
		add("  )")
		add("    .then(")
		add("      third")
		chainEnd := add("    );")

		add("  return total;")
		add("}")

		funcs := extractFunctions(lines, "multiline_boundary.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		assert.GreaterOrEqual(t, funcs[0].Lines, 180)
		require.Len(t, funcs[0].ExtractableBlocks, 3)

		spans := [][2]int{
			{callStart, callEnd},
			{arrStart, arrEnd},
			{chainStart, chainEnd},
		}
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assertBalancedJSDelimiters(t, lines, blk.StartLine, blk.EndLine)
			// None of the multiline statements may be partially included in any slice.
			for _, sp := range spans {
				overlaps := blk.StartLine <= sp[1] && sp[0] <= blk.EndLine
				if overlaps {
					assert.LessOrEqual(t, blk.StartLine, sp[0],
						"slice %d..%d starts inside multiline statement %d..%d", blk.StartLine, blk.EndLine, sp[0], sp[1])
					assert.GreaterOrEqual(t, blk.EndLine, sp[1],
						"slice %d..%d ends inside multiline statement %d..%d", blk.StartLine, blk.EndLine, sp[0], sp[1])
				}
			}
		}
	})

	t.Run("parseJSStmts keeps multiline calls, brackets, and chains intact without merging semicolon-free neighbors", func(t *testing.T) {
		raw := []string{
			"function f() {",
			"  process(",
			"    first,",
			"    second,",
			"  );",
			"  const items = [",
			"    a,",
			"    b,",
			"  ]",
			"  nextCall()",
			"  build(",
			"    x,",
			"    y",
			"  )",
			"    .then(",
			"      z",
			"    );",
			"}",
		}
		rx := prepRxLines(raw, 1, ".js", false)
		stmts := parseJSStmts(rx, 1, len(rx)-2)
		require.Len(t, stmts, 4)
		assert.Equal(t, [2]int{2, 5}, [2]int{rx[stmts[0].start].lineNo, rx[stmts[0].end].lineNo})
		assert.Equal(t, [2]int{6, 9}, [2]int{rx[stmts[1].start].lineNo, rx[stmts[1].end].lineNo})
		assert.Equal(t, [2]int{10, 10}, [2]int{rx[stmts[2].start].lineNo, rx[stmts[2].end].lineNo})
		assert.Equal(t, [2]int{11, 17}, [2]int{rx[stmts[3].start].lineNo, rx[stmts[3].end].lineNo})
	})
}

func TestComplexityCollector_ExtractableBlocks_GoScopedBindingsAndShadowedLiveOut(t *testing.T) {
	t.Run("rejects fallback slice when live-out variable is used before or after a nested shadow", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package scoped")
		add("")
		add("func compute(n int) int { return n + 1 }")
		add("func other() int { return 42 }")
		add("func consume(v int) { _ = v }")
		add("func makeList(n int) []int { return []int{n, n + 1} }")
		add("")
		add("func Orchestrate(n int, ok, abort bool) int {")

		// Group 1 (~40 lines): declares `x1` inside slice, stopped by sticky `if abort { return 0 }`.
		// Caller then runs `consume(x1)` BEFORE `if ok { x1 := other(); consume(x1) }`.
		// The later nested declaration of `x1` MUST NOT hide the earlier `consume(x1)`.
		x1DeclLine := 0
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("\tif n > %d {", i))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
			if i == 0 {
				x1DeclLine = add("\tx1 := compute(n)")
			}
		}
		for i := 0; i < 3; i++ {
			add(fmt.Sprintf("\tif n > %d {", i+10))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
		}
		add("\tif abort {")
		add("\t\treturn 0")
		add("\t}")
		add("\tconsume(x1)")
		add("\tif ok {")
		add("\t\tx1 := other()")
		add("\t\tconsume(x1)")
		add("\t}")

		// Group 2 (~40 lines): declares `x2`, stopped by sticky `if abort { return 1 }`.
		// Caller shadows `x2` inside `if ok { x2 := other(); consume(x2) }` and THEN runs `consume(x2)`.
		x2DeclLine := 0
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("\tif n > %d {", i+20))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
			if i == 0 {
				x2DeclLine = add("\tx2 := compute(n)")
			}
		}
		for i := 0; i < 3; i++ {
			add(fmt.Sprintf("\tif n > %d {", i+30))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
		}
		add("\tif abort {")
		add("\t\treturn 1")
		add("\t}")
		add("\tif ok {")
		add("\t\tx2 := other()")
		add("\t\tconsume(x2)")
		add("\t}")
		add("\tconsume(x2)")

		// Group 3 (~40 lines): declares `x3`, stopped by sticky `if abort { return 2 }`.
		// Caller uses `x3` in RHS of shadowing `if x3 := compute(x3); x3 > 0 { consume(x3) }`.
		x3DeclLine := 0
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("\tif n > %d {", i+40))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
			if i == 0 {
				x3DeclLine = add("\tx3 := compute(n)")
			}
		}
		for i := 0; i < 3; i++ {
			add(fmt.Sprintf("\tif n > %d {", i+50))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
		}
		add("\tif abort {")
		add("\t\treturn 2")
		add("\t}")
		add("\tif x3 := compute(x3); x3 > 0 {")
		add("\t\tconsume(x3)")
		add("\t}")

		// Group 4 (~40 lines): declares `xs`, stopped by sticky `if abort { return 3 }`.
		// Caller uses `xs` as range expression in `for _, xs := range xs { consume(xs) }`.
		xsDeclLine := 0
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("\tif n > %d {", i+60))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
			if i == 0 {
				xsDeclLine = add("\txs := makeList(n)")
			}
		}
		for i := 0; i < 3; i++ {
			add(fmt.Sprintf("\tif n > %d {", i+70))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
		}
		add("\tif abort {")
		add("\t\treturn 3")
		add("\t}")
		add("\tfor _, xs := range xs {")
		add("\t\tconsume(xs)")
		add("\t}")

		// Group 5 (~40 lines, SAFE control): declares `safeLocal`, consumes it inside
		// the slice, and a later `if ok { safeLocal := other(); consume(safeLocal) }`
		// only refers to its own nested shadow -> MUST be accepted.
		safeLocalDeclLine := 0
		for i := 0; i < 7; i++ {
			add(fmt.Sprintf("\tif n > %d {", i+80))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
			if i == 0 {
				safeLocalDeclLine = add("\tsafeLocal := compute(n)")
				add("\tconsume(safeLocal)")
			}
		}
		add("\tif abort {")
		add("\t\treturn 4")
		add("\t}")
		add("\tif ok {")
		add("\t\tsafeLocal := other()")
		add("\t\tconsume(safeLocal)")
		add("\t}")

		add("\treturn n")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		var orch *GoFuncInfo
		for i := range infos {
			if infos[i].Name == "Orchestrate" {
				orch = &infos[i]
				break
			}
		}
		require.NotNil(t, orch)
		assert.GreaterOrEqual(t, orch.Lines, 180)
		require.NotEmpty(t, orch.ExtractableBlocks)

		foundSafe := false
		for _, blk := range orch.ExtractableBlocks {
			assert.False(t, blk.StartLine <= x1DeclLine && x1DeclLine <= blk.EndLine,
				"slice %d..%d must not extract live-out x1 (line %d) hidden by later nested shadow", blk.StartLine, blk.EndLine, x1DeclLine)
			assert.False(t, blk.StartLine <= x2DeclLine && x2DeclLine <= blk.EndLine,
				"slice %d..%d must not extract live-out x2 (line %d) used after earlier nested shadow", blk.StartLine, blk.EndLine, x2DeclLine)
			assert.False(t, blk.StartLine <= x3DeclLine && x3DeclLine <= blk.EndLine,
				"slice %d..%d must not extract live-out x3 (line %d) read in shadowing if-init RHS", blk.StartLine, blk.EndLine, x3DeclLine)
			assert.False(t, blk.StartLine <= xsDeclLine && xsDeclLine <= blk.EndLine,
				"slice %d..%d must not extract live-out xs (line %d) read in shadowing range expr", blk.StartLine, blk.EndLine, xsDeclLine)
			if blk.StartLine <= safeLocalDeclLine && safeLocalDeclLine <= blk.EndLine {
				foundSafe = true
			}
		}
		assert.True(t, foundSafe, "expected safe slice containing safeLocal (line %d, non-escaping nested shadow) to be accepted, got %+v",
			safeLocalDeclLine, orch.ExtractableBlocks)
	})

	t.Run("nested shadow inside candidate block does not hide outer mutations or builtin recover", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package scopedinner")
		add("")
		add("func RunBlocks(n int, ok bool) int {")
		add("\tcounter := 0")

		// Block 1 (36 lines): mutates outer `counter` BEFORE a nested `if ok { counter := 99; _ = counter }`.
		// Must still report OuterMutations == 1.
		mutStart := add("\tif n > 0 {")
		add("\t\tcounter++")
		add("\t\tif ok {")
		add("\t\t\tcounter := 99")
		add("\t\t\t_ = counter")
		add("\t\t}")
		for i := 0; i < 9; i++ {
			add(fmt.Sprintf("\t\tif n > %d {", i+1))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		add("\t\t_ = counter")
		mutEnd := add("\t}")

		// Block 2 (36 lines): calls builtin `recover()` BEFORE a nested shadow `recover := func() {}`.
		// Must be rejected as sticky (extracting `recover()` changes panic-recovery semantics).
		recStart := add("\tif n > 10 {")
		add("\t\t_ = recover()")
		add("\t\tif ok {")
		add("\t\t\trecover := func() int { return 1 }")
		add("\t\t\t_ = recover()")
		add("\t\t}")
		for i := 0; i < 9; i++ {
			add(fmt.Sprintf("\t\tif n > %d {", i+11))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		add("\t}")

		// Block 3 (36 lines): clean zero-mutation block -> must rank ahead of Block 1.
		cleanStart := add("\tif n > 20 {")
		add("\t\tacc := n")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif acc > %d {", i))
			add(fmt.Sprintf("\t\t\tacc += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = acc")
		cleanEnd := add("\t}")

		for i := 0; i < 80; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		add("\treturn counter")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		blocks := infos[0].ExtractableBlocks
		require.Len(t, blocks, 2)

		assert.Equal(t, cleanStart, blocks[0].StartLine)
		assert.Equal(t, cleanEnd, blocks[0].EndLine)
		assert.Equal(t, 0, blocks[0].OuterMutations)

		assert.Equal(t, mutStart, blocks[1].StartLine)
		assert.Equal(t, mutEnd, blocks[1].EndLine)
		assert.Equal(t, 1, blocks[1].OuterMutations)
		assert.NotEqual(t, recStart, blocks[0].StartLine)
		assert.NotEqual(t, recStart, blocks[1].StartLine)
	})

	t.Run("struct field names and func-lit params in remaining statements do not hide live-out vars", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("package structfield")
		add("")
		add("func compute(n int) int { return n + 1 }")
		add("func consume(v int) { _ = v }")
		add("")
		add("func Handler(n int, abort bool) int {")

		// Slice declares `val`, followed by sticky return, then `var s struct{ val int }; s.val = val`
		// and `fn := func(val int) { consume(val) }; fn(1); consume(val)`.
		valDeclLine := 0
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("\tif n > %d {", i))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
			if i == 0 {
				valDeclLine = add("\tval := compute(n)")
			}
		}
		for i := 0; i < 3; i++ {
			add(fmt.Sprintf("\tif n > %d {", i+10))
			add("\t\tt := n")
			add(fmt.Sprintf("\t\tt += %d", i+1))
			add("\t\t_ = t")
			add("\t}")
		}
		add("\tif abort {")
		add("\t\treturn 0")
		add("\t}")
		add("\tvar s struct{ val int }")
		add("\ts.val = val")
		add("\t_ = s")
		add("\tfn := func(val int) {")
		add("\t\tconsume(val)")
		add("\t}")
		add("\tfn(1)")
		add("\tconsume(val)")

		for i := 0; i < 140; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		add("\treturn n")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		var handler *GoFuncInfo
		for i := range infos {
			if infos[i].Name == "Handler" {
				handler = &infos[i]
				break
			}
		}
		require.NotNil(t, handler)
		for _, blk := range handler.ExtractableBlocks {
			assert.False(t, blk.StartLine <= valDeclLine && valDeclLine <= blk.EndLine,
				"slice %d..%d must not extract live-out val (line %d) used after struct field / func-lit param", blk.StartLine, blk.EndLine, valDeclLine)
		}
	})
}

func TestComplexityCollector_ExtractableBlocks_PythonEscapingNestedDefAndClass(t *testing.T) {
	t.Run("rejects control blocks whose nested def, async def, or class escapes the span", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("def orchestrate(items, mode, other):")
		add("    total = 0")

		// 1. 35-line `if` defining `def local_helper` called after the block -> MUST BE REJECTED.
		escDefStart := add("    if mode == \"def\":")
		add("        def local_helper(x):")
		add("            return x + 1")
		add("        acc = len(items)")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if acc > %d:", i))
			add("            acc = local_helper(acc)")
		}

		// 2. 35-line `if` defining `async def async_helper` awaited after the block -> MUST BE REJECTED.
		escAsyncStart := add("    if mode == \"async\":")
		add("        async def async_helper(x):")
		add("            return x + 2")
		add("        acc = len(items)")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if acc > %d:", i))
			add("            acc += 1")
		}

		// 3. 35-line `if` defining `class LocalBox:` instantiated after the block -> MUST BE REJECTED.
		escClassStart := add("    if mode == \"class\":")
		add("        class LocalBox:")
		add("            def __init__(self, v):")
		add("                self.v = v")
		add("        acc = len(items)")
		for i := 0; i < 15; i++ {
			add(fmt.Sprintf("        if acc > %d:", i))
			add("            acc += 1")
		}

		// 4. 35-line `if` defining `def cond_rebound` shadowed only inside a later `if other:`,
		//    then called after `if other:` -> MUST BE REJECTED.
		escCondRebindStart := add("    if mode == \"cond-rebind\":")
		add("        def cond_rebound(x):")
		add("            return x + 3")
		add("        acc = len(items)")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if acc > %d:", i))
			add("            acc = cond_rebound(acc)")
		}

		// 5. 35-line `if` defining `def inline_used` referenced inside a later single-line `def wrapper(): return inline_used(1)` -> MUST BE REJECTED.
		escInlineWrapStart := add("    if mode == \"inline-wrap\":")
		add("        def inline_used(x):")
		add("            return x + 4")
		add("        acc = len(items)")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if acc > %d:", i))
			add("            acc = inline_used(acc)")
		}

		// 6. 35-line `if` defining `def default_ref` captured by a later rebinding's default arg
		//    `def default_ref(x=default_ref):` -> MUST BE REJECTED.
		escDefaultRefStart := add("    if mode == \"default-ref\":")
		add("        def default_ref(x):")
		add("            return x + 5")
		add("        acc = len(items)")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if acc > %d:", i))
			add("            acc = default_ref(acc)")
		}

		// 7. SAFE 38-line `if` defining a multiline `def local_only(...)` and an outer/inner nested def
		//    used ONLY within the block -> MUST BE ACCEPTED with 0 outer mutations.
		safeLocalStart := add("    if mode == \"safe-local\":")
		add("        def local_only(")
		add("            a: int,")
		add("            b: int,")
		add("        ) -> int:")
		add("            def inner_scoped(z):")
		add("                return z + 1")
		add("            return inner_scoped(a) + b")
		add("        acc = len(items)")
		for i := 0; i < 15; i++ {
			add(fmt.Sprintf("        if acc > %d:", i))
			add("            acc = local_only(acc, 1)")
		}
		safeLocalEnd := len(lines)

		// 8. SAFE 35-line `if` defining `def rebound_fn` that is unconditionally redefined
		//    before any later call -> MUST BE ACCEPTED with 0 outer mutations.
		safeReboundStart := add("    if mode == \"safe-rebound\":")
		add("        def rebound_fn(x):")
		add("            return x + 10")
		add("        acc = len(items)")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("        if acc > %d:", i))
			add("            acc = rebound_fn(acc)")
		}
		safeReboundEnd := len(lines)

		// Post-block uses:
		add("    if other:")
		add("        def cond_rebound(x):")
		add("            return x + 99")
		add("        total += cond_rebound(1)")
		add("    def rebound_fn(x): return rebound_fn(x - 1) if x > 0 else 0")
		add("    def wrapper(): return inline_used(total)")
		add("    def default_ref(x=default_ref): return x")
		add("    inner_scoped = lambda v: v")
		add("    box = LocalBox(total)")
		add("    total += local_helper(box.v) + cond_rebound(total) + wrapper() + rebound_fn(1) + inner_scoped(1)")
		add("    total += run_async(async_helper(total))")
		add("    return total")

		funcs := extractFunctions(lines, "escaping_defs.py", extToSpec[".py"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		blocks := funcs[0].ExtractableBlocks
		require.Len(t, blocks, 2)

		gotSpans := make([][2]int, 0, len(blocks))
		for _, blk := range blocks {
			assert.Equal(t, 0, blk.OuterMutations)
			assert.NotEqual(t, escDefStart, blk.StartLine)
			assert.NotEqual(t, escAsyncStart, blk.StartLine)
			assert.NotEqual(t, escClassStart, blk.StartLine)
			assert.NotEqual(t, escCondRebindStart, blk.StartLine)
			assert.NotEqual(t, escInlineWrapStart, blk.StartLine)
			assert.NotEqual(t, escDefaultRefStart, blk.StartLine)
			gotSpans = append(gotSpans, [2]int{blk.StartLine, blk.EndLine})
		}
		assert.ElementsMatch(t, [][2]int{
			{safeLocalStart, safeLocalEnd},
			{safeReboundStart, safeReboundEnd},
		}, gotSpans)
	})

	t.Run("contiguous slice fallback rejects spans containing escaping top-level def or class", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("def guard_pipeline_with_defs(x):")
		add("    total = 0")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("    if x > %d:", i))
			add("        local = x")
			for j := 0; j < 4; j++ {
				add(fmt.Sprintf("        local += %d", j))
			}
		}
		defLine := add("    def late_helper(v):")
		add("        return v * 2")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("    if x > %d:", i+10))
			add("        local = x")
			for j := 0; j < 4; j++ {
				add(fmt.Sprintf("        local += %d", j))
			}
		}
		classLine := add("    class LateBox:")
		add("        value = 1")
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("    if x > %d:", i+20))
			add("        local = x")
			for j := 0; j < 7; j++ {
				add(fmt.Sprintf("        local += %d", j))
			}
		}
		add("    return total + late_helper(x) + LateBox.value")

		funcs := extractFunctions(lines, "slice_defs.py", extToSpec[".py"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		assert.GreaterOrEqual(t, funcs[0].Lines, 180)
		require.NotEmpty(t, funcs[0].ExtractableBlocks)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.False(t, blk.StartLine <= defLine && defLine <= blk.EndLine,
				"slice %d..%d must not include escaping def at line %d", blk.StartLine, blk.EndLine, defLine)
			assert.False(t, blk.StartLine <= classLine && classLine <= blk.EndLine,
				"slice %d..%d must not include escaping class at line %d", blk.StartLine, blk.EndLine, classLine)
		}
	})
}

func TestComplexityCollector_JSExpressionBodiedArrowsBeforeMonolith(t *testing.T) {
	t.Run("semicolon-free expression-bodied arrows do not swallow following monolithic function", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		// Various valid semicolon-free expression-bodied arrow forms immediately
		// preceding a monolithic function.
		add("const make = () => ({ value: 1 })")
		add("const makeMulti = () => ({")
		add("  value: 1,")
		add("  nested: { a: 2 },")
		add("})")
		add("const double = (x) => x * 2")
		add("const lazy = () =>")
		add("  ({ ok: true })")
		add("const pick = (x) => x > 0")
		add("  ? { ok: true }")
		add("  : { ok: false }")
		add("const mapped = (xs) => xs.map((x) => {")
		add("  return x + 1")
		add("})")
		add("const pair = (a) => (b) => ({ a, b })")
		add("const singleBlock = (x) => { return x + 1 }")
		add("")

		monolithStart := add("function processMonolith(items, mode) {")
		add("  let total = 0")
		cleanIfStart := add("  if (mode === 'clean') {")
		add("    let acc = 0")
		for i := 0; i < 14; i++ {
			add(fmt.Sprintf("    if (items.length > %d && acc >= 0) {", i))
			add(fmt.Sprintf("      acc += %d", i+1))
			add("    }")
		}
		add("    void acc")
		cleanIfEnd := add("  }")

		cleanLoopStart := add("  for (let i = 0; i < items.length; i++) {")
		add("    let cur = items[i]")
		for i := 0; i < 14; i++ {
			add(fmt.Sprintf("    if (cur > %d || i > %d) {", i, i*2))
			add(fmt.Sprintf("      cur += %d", i+2))
			add("    }")
		}
		add("    void cur")
		cleanLoopEnd := add("  }")

		for i := 0; i < 100; i++ {
			add(fmt.Sprintf("  void %d", i))
		}
		add("  return total")
		add("}")

		dir := t.TempDir()
		src := strings.Join(lines, "\n") + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "service.js"), []byte(src), 0o600))

		c := &ComplexityCollector{}
		signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
		require.NoError(t, err)

		sigs := filterByKind(signals, "complex-function")
		require.Len(t, sigs, 1, "only processMonolith should be emitted, not any preceding arrow")
		sig := sigs[0]
		assert.Contains(t, sig.Title, "processMonolith")
		assert.NotContains(t, sig.Title, "make")
		assert.Equal(t, monolithStart, sig.Line)
		assert.Contains(t, sig.Tags, "extractable-slice")
		assert.Contains(t, sig.Description, "EXTRACTABLE_SLICES:")
		assert.Contains(t, sig.Description, fmt.Sprintf("lines %d..%d", cleanIfStart, cleanIfEnd))
		assert.Contains(t, sig.Description, fmt.Sprintf("lines %d..%d", cleanLoopStart, cleanLoopEnd))

		m, ok := c.Metrics().(*ComplexityMetrics)
		require.True(t, ok)
		require.Len(t, m.Functions, 1)
		assert.Equal(t, "processMonolith", m.Functions[0].FuncName)
		assert.Equal(t, monolithStart, m.Functions[0].StartLine)
		require.Len(t, m.Functions[0].ExtractableBlocks, 2)
		assert.ElementsMatch(t, [][2]int{
			{cleanIfStart, cleanIfEnd},
			{cleanLoopStart, cleanLoopEnd},
		}, [][2]int{
			{m.Functions[0].ExtractableBlocks[0].StartLine, m.Functions[0].ExtractableBlocks[0].EndLine},
			{m.Functions[0].ExtractableBlocks[1].StartLine, m.Functions[0].ExtractableBlocks[1].EndLine},
		})
	})

	t.Run("TSX semicolon-free JSX arrow and curried/destructured block-bodied arrows preserve exact boundaries", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}

		add("const Badge = ({ label }) => (")
		add("  <span className=\"badge\">")
		add("    {label ? label : \"none\"}")
		add("  </span>")
		add(")")
		add("")
		curryStart := add("const curried = (a) => (b) => {")
		add("  let sum = a + b")
		for i := 0; i < 6; i++ {
			add(fmt.Sprintf("  if (sum > %d) {", i))
			add("    sum += 1")
			add("  }")
		}
		add("  return sum")
		add("}")
		add("")
		destructStart := add("const handle = ({ a, b = { x: 1 } }) => {")
		add("  let total = a + b.x")
		cleanStart := add("  if (total > 0) {")
		add("    let acc = total")
		for i := 0; i < 14; i++ {
			add(fmt.Sprintf("    if (acc > %d && total > 0) {", i))
			add(fmt.Sprintf("      acc += %d", i+1))
			add("    }")
		}
		add("    void acc")
		cleanEnd := add("  }")
		for i := 0; i < 140; i++ {
			add(fmt.Sprintf("  void %d", i))
		}
		add("  return total")
		add("}")

		funcs := extractFunctions(lines, "widget.tsx", extToSpec[".tsx"], defaultMinFunctionLines)
		require.Len(t, funcs, 2)
		assert.Equal(t, "curried", funcs[0].FuncName)
		assert.Equal(t, curryStart, funcs[0].StartLine)
		assert.Equal(t, "handle", funcs[1].FuncName)
		assert.Equal(t, destructStart, funcs[1].StartLine)
		require.Len(t, funcs[1].ExtractableBlocks, 1)
		assert.Equal(t, cleanStart, funcs[1].ExtractableBlocks[0].StartLine)
		assert.Equal(t, cleanEnd, funcs[1].ExtractableBlocks[0].EndLine)
	})
}

func TestAnalyzeGoSource_RuntimeCallerImportForms(t *testing.T) {
	for _, tc := range []struct {
		name, imp, stmt string
		wantBlocks      int
	}{
		{"plain import", `import "runtime"`, "_, _, _, _ = runtime.Caller(1)", 0},
		{"aliased Caller", `import rt "runtime"`, "_, _, _, _ = rt.Caller(1)", 0},
		{"aliased Callers", `import rt "runtime"`, "_ = rt.Callers(1, nil)", 0},
		{"parenthesized alias", `import rt "runtime"`, "_, _, _, _ = (rt).Caller(1)", 0},
		{"raw string import path", "import rt `runtime`", "_, _, _, _ = rt.Caller(1)", 0},
		{"dot import", `import . "runtime"`, "_, _, _, _ = Caller(1)", 0},
		{"function value", `import rt "runtime"`, "f := rt.Caller; _, _, _, _ = f(1)", 0},
		{"immediately invoked literal", `import rt "runtime"`, "func() { _, _, _, _ = rt.Caller(2) }()", 0},
		{"unrelated runtime function", `import rt "runtime"`, "rt.GC()", 1},
		{"other package named runtime", `import "example.com/runtime"`, "runtime.Caller(1)", 1},
		{"alias shadowed by local", `import rt "runtime"`, "rt := newThing(); rt.Caller(1)", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			b.WriteString("package p\n\n" + tc.imp + "\n\nfunc Dense(a, b, c, d int) int {\n\tif a > 0 {\n\t\tlocal := a\n\t\t" + tc.stmt + "\n")
			for i := 0; i < 6; i++ {
				fmt.Fprintf(&b, "\t\tif b > %d {\n\t\t\tif c > %d {\n\t\t\t\tif d > %d || local > %d {\n\t\t\t\t\tlocal++\n\t\t\t\t}\n\t\t\t}\n\t\t}\n", i, i, i, i)
			}
			b.WriteString("\t\t_ = local\n\t}\n\treturn a + b + c + d\n}\n")

			infos, err := analyzeGoSource([]byte(b.String()))
			require.NoError(t, err)
			require.Len(t, infos, 1)
			require.GreaterOrEqual(t, infos[0].Cognitive, 60)
			assert.Len(t, infos[0].ExtractableBlocks, tc.wantBlocks)
		})
	}
}

func TestExtractFunctions_JSRegexLiteralsDoNotShiftBoundaries(t *testing.T) {
	var mono []string
	mono = append(mono, "function processMonolith(items, mode) {", "  let total = 0;", "  if (mode === 'clean') {", "    let acc = 0;")
	for i := 0; i < 14; i++ {
		mono = append(mono, fmt.Sprintf("    if (items.length > %d && /[/*({]/.test(mode)) {", i), fmt.Sprintf("      acc += %d;", i+1), "    }")
	}
	mono = append(mono, "    void acc;", "  }")
	blockLines := len(mono) - 2
	for i := 0; i < 150; i++ {
		mono = append(mono, fmt.Sprintf("  void %d;", i))
	}
	mono = append(mono, "  return total;", "}")

	for _, ext := range []string{".js", ".ts", ".jsx", ".tsx"} {
		for _, prefix := range []string{
			`const matches = x => /[(]/.test(x);`,
			`const matches = x => /[(]/.test(x)`,
			`const matches = (x) => x.replace(/\(/g, "");`,
			`const matches = x => /["'{]/.test(x);`,
			`const matches = x => /[/({]/.test(x);`,
			"const matches = (x) => {\n  return /[{]/.test(x);\n}",
			"function matches(x) {\n  return /{/.test(x);\n}",
			"function matches(x = /[(]/) {\n  return x;\n}",
		} {
			t.Run(ext+" "+prefix, func(t *testing.T) {
				lines := append(strings.Split(prefix, "\n"), mono...)
				start := len(lines) - len(mono) + 1
				funcs := extractFunctions(lines, "m"+ext, extToSpec[ext], defaultMinFunctionLines)
				require.Len(t, funcs, 1)
				assert.Equal(t, "processMonolith", funcs[0].FuncName)
				assert.Equal(t, start, funcs[0].StartLine)
				assert.Equal(t, len(mono)-2, funcs[0].Lines)
				require.Len(t, funcs[0].ExtractableBlocks, 1)
				assert.Equal(t, start+2, funcs[0].ExtractableBlocks[0].StartLine)
				assert.Equal(t, blockLines, funcs[0].ExtractableBlocks[0].Lines)
			})
		}
	}
}

func TestStripStringsAndComments_JSRegexLiterals(t *testing.T) {
	assert.Equal(t, `s.split("").map((x) => {`, stripStringsAndComments(`s.split(/['"]/).map((x) => {`, ".ts"))
	assert.Equal(t, `a / b / c`, stripStringsAndComments(`a / b / c`, ".py"))
}

func TestExtractFunctions_CommentsBetweenArrowAndBody(t *testing.T) {
	var body []string
	body = append(body, "  let total = 0;", "  if (mode === 'clean') {", "    let acc = 0;")
	for i := 0; i < 14; i++ {
		body = append(body, fmt.Sprintf("    if (items.length > %d) {", i), fmt.Sprintf("      acc += %d;", i+1), "    }")
	}
	body = append(body, "    void acc;", "  }")
	blockLines := len(body) - 1
	for i := 0; i < 150; i++ {
		body = append(body, fmt.Sprintf("  void %d;", i))
	}
	body = append(body, "  return total;")
	after := []string{"", "function following(x) {", "  if (x) {", "    x++;", "  }", "  x++;", "  x--;", "  return x;", "}"}

	for _, ext := range []string{".js", ".ts", ".jsx", ".tsx"} {
		for _, head := range []string{
			"const handler = (items, mode) => /* explanation */ {",
			"const handler = (items, mode) => /* a */ /* don't; ( => { */ {",
			"const handler = (items, mode) => /* explanation\n   don't; stop ( => {\n*/ {",
			"const handler = (items, mode) => /*\n * explanation;\n */\n{",
			"const handler = (items, mode) =>\n  /* explanation */\n  {",
			"const handler = (items, mode) => // don't; stop ( {\n{",
			"const handler = (items) => /* a; */ (mode) /* b; */ => /* c; */ {",
			"const handler = (items) => (mode) /* b;\n ( { */ => /* c;\n ) } */ {",
		} {
			for _, end := range []string{"};", "}"} {
				t.Run(ext+" "+head+end, func(t *testing.T) {
					lines := strings.Split(head, "\n")
					headLines := len(lines)
					lines = append(append(lines, body...), end)
					handlerEnd := len(lines)
					lines = append(lines, after...)

					funcs := extractFunctions(lines, "m"+ext, extToSpec[ext], defaultMinFunctionLines)
					require.Len(t, funcs, 2)
					assert.Equal(t, "handler", funcs[0].FuncName)
					assert.Equal(t, 1, funcs[0].StartLine)
					assert.Equal(t, headLines-1+len(body), funcs[0].Lines)
					require.Len(t, funcs[0].ExtractableBlocks, 1)
					assert.Equal(t, headLines+2, funcs[0].ExtractableBlocks[0].StartLine)
					assert.Equal(t, blockLines, funcs[0].ExtractableBlocks[0].Lines)
					assert.Equal(t, "following", funcs[1].FuncName)
					assert.Equal(t, handlerEnd+2, funcs[1].StartLine)
				})
			}
		}

		// Expression-bodied arrows with comments still have no body.
		for _, head := range []string{
			"const make = () => /* note { */ ({ value: 1 })",
			"const make = () => /* note\n { ( */ ({ value: 1 });",
			"const make = (x) => x /* note\n { ( */",
			"const make = (x) => x // note { (",
			"const make = (x) => /* note */ /[({]/.test(x)",
		} {
			t.Run(ext+" "+head, func(t *testing.T) {
				lines := append(strings.Split(head, "\n"), after...)
				funcs := extractFunctions(lines, "m"+ext, extToSpec[ext], defaultMinFunctionLines)
				require.Len(t, funcs, 1)
				assert.Equal(t, "following", funcs[0].FuncName)
			})
		}
	}
}
