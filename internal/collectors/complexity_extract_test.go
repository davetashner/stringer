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
	require.NoError(t, os.WriteFile(filepath.Join(dir, "handler.go"), []byte(goSrc), 0o600))

	c := &ComplexityCollector{}
	signals, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
	require.NoError(t, err)
	sigs := filterByKind(signals, "complex-function")
	require.Len(t, sigs, 1)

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
	require.Len(t, typedEnv.Signals, 1)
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
	assert.Equal(t, 1, valResult.TotalLines)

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
