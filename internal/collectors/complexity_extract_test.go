// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/davetashner/stringer/internal/output"
	"github.com/davetashner/stringer/internal/signal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertValidGoSource(t *testing.T, src string) {
	t.Helper()
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, "check.go", src, parser.ParseComments)
	require.NoError(t, err, "fixture must be valid Go source")
}

func assertValidGoExtractedSlice(t *testing.T, lines []string, startLine, endLine int, params string) {
	t.Helper()
	require.GreaterOrEqual(t, startLine, 1)
	require.LessOrEqual(t, endLine, len(lines))
	require.LessOrEqual(t, startLine, endLine)
	snippet := strings.Join(lines[startLine-1:endLine], "\n")
	wrapped := fmt.Sprintf("package check\nfunc extracted(%s) {\n%s\n}\n", params, snippet)
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, "extracted.go", wrapped, parser.ParseComments)
	require.NoError(t, err, "extracted slice lines %d..%d must parse as standalone Go helper body:\n%s", startLine, endLine, snippet)
}

func assertBalancedBraces(t *testing.T, lines []string, startLine, endLine int) {
	t.Helper()
	depth := 0
	for ln := startLine; ln <= endLine; ln++ {
		for _, ch := range lines[ln-1] {
			switch ch {
			case '{':
				depth++
			case '}':
				depth--
				require.GreaterOrEqual(t, depth, 0, "unmatched '}' at line %d", ln)
			}
		}
	}
	assert.Equal(t, 0, depth, "unbalanced braces across lines %d..%d", startLine, endLine)
}

func TestSelectAndFormatExtractableBlocks(t *testing.T) {
	assert.False(t, isMonolithicFunction(179, 59.9))
	assert.True(t, isMonolithicFunction(180, 10.0))
	assert.True(t, isMonolithicFunction(50, 60.0))
	assert.Empty(t, formatExtractableHints(nil))

	cands := []ExtractableBlock{
		{StartLine: 10, EndLine: 35, Lines: 26, Kind: "if", Branches: 5},   // too short (<30)
		{StartLine: 10, EndLine: 170, Lines: 161, Kind: "if", Branches: 5}, // too long (>150)
		{StartLine: 10, EndLine: 50, Lines: 41, Kind: "if", Branches: 0},   // 0 branches
		{StartLine: 20, EndLine: 60, Lines: 41, Kind: "if", Branches: 4, OuterMutations: 2},
		{StartLine: 25, EndLine: 65, Lines: 41, Kind: "for", Branches: 6, OuterMutations: 0}, // overlaps 20..60, wins by penalty
		{StartLine: 80, EndLine: 120, Lines: 41, Kind: "switch", Branches: 5, OuterMutations: 1},
		{StartLine: 130, EndLine: 170, Lines: 41, Kind: "if", Branches: 3, OuterMutations: 0},
		{StartLine: 180, EndLine: 220, Lines: 41, Kind: "for", Branches: 2, OuterMutations: 0},
	}

	sel := selectExtractableBlocks(cands)
	require.Len(t, sel, 3)
	assert.Equal(t, 25, sel[0].StartLine)
	assert.Equal(t, 130, sel[1].StartLine)
	assert.Equal(t, 180, sel[2].StartLine)

	hint := formatExtractableHints([]ExtractableBlock{
		{StartLine: 25, EndLine: 65, Lines: 41, Kind: "for", Branches: 1, OuterMutations: 1},
		{StartLine: 80, EndLine: 120, Lines: 41, Kind: "switch", Branches: 5, OuterMutations: 0},
	})
	assert.Contains(t, hint, "EXTRACTABLE_SLICES:")
	assert.Contains(t, hint, "- lines 25..65 (41 lines, for, 1 branch, 1 outer mutation)")
	assert.Contains(t, hint, "- lines 80..120 (41 lines, switch, 5 branches, 0 outer mutations)")
}

func TestComplexityCollector_ExtractableBlocks_GoMonolithicAndRanking(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}
	add("package demo")
	add("type buf struct{ n int }")
	add("func (b *buf) Grow(n int) { b.n += n }")
	add("func (b buf) String() string { return \"\" }")
	add("func Monolith(x int, b *buf, flag bool) int {")
	add("\ttotal := 0")
	add("\tval := buf{}")

	// Block 1: mutates outer total + val (via &val) + b (via ptr method Grow)
	mutStart := add("\tif x > 0 {")
	add("\t\tp := &val")
	add("\t\t_ = p")
	add("\t\tb.Grow(x)")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif x > %d {", i))
		add(fmt.Sprintf("\t\t\ttotal += %d", i+1))
		add("\t\t}")
	}
	mutEnd := add("\t}")

	// Block 2: clean, 0 outer mutations (only reads x and b.String())
	cleanStart := add("\tif flag {")
	add("\t\t_ = b.String()")
	add("\t\tlocal := x")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif local > %d {", i))
		add(fmt.Sprintf("\t\t\tlocal += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = local")
	cleanEnd := add("\t}")

	// Block 3: early return -> rejected
	retStart := add("\tif x < 0 {")
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("\t\tif x < -%d {", i+1))
		add("\t\t\treturn -1")
		add("\t\t}")
	}
	add("\t}")

	// Block 4: defer -> rejected
	deferStart := add("\tif x == 42 {")
	add("\t\tdefer func() {}()")
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("\t\tif x > %d {", i))
		add(fmt.Sprintf("\t\t\t_ = %d", i))
		add("\t\t}")
	}
	add("\t}")

	// Pad to >= 180 lines
	for i := 0; i < 60; i++ {
		add(fmt.Sprintf("\t_ = %d", i))
	}
	add("\treturn total")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	var mono *GoFuncInfo
	for i := range infos {
		if infos[i].Name == "Monolith" {
			mono = &infos[i]
		}
	}
	require.NotNil(t, mono)
	require.Len(t, mono.ExtractableBlocks, 2)
	// Clean block ranks first (0 mutations < 3 mutations).
	assert.Equal(t, cleanStart, mono.ExtractableBlocks[0].StartLine)
	assert.Equal(t, cleanEnd, mono.ExtractableBlocks[0].EndLine)
	assert.Equal(t, 0, mono.ExtractableBlocks[0].OuterMutations)
	assert.Equal(t, mutStart, mono.ExtractableBlocks[1].StartLine)
	assert.Equal(t, mutEnd, mono.ExtractableBlocks[1].EndLine)
	assert.GreaterOrEqual(t, mono.ExtractableBlocks[1].OuterMutations, 3)

	for _, blk := range mono.ExtractableBlocks {
		assert.NotEqual(t, retStart, blk.StartLine)
		assert.NotEqual(t, deferStart, blk.StartLine)
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
	}
}

func TestComplexityCollector_ExtractableBlocks_GoOversizedSwitchAndSelectCases(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}
	add("package swdemo")
	add("func Dispatch(mode string, x int, ch <-chan int) int {")
	add("\tswitch mode {")

	// Case 1: 31-line body + trailing unlabeled break -> 30 lines after stripping break (ACCEPTED, must NOT start on `case`)
	case1Label := add("\tcase \"alpha\":")
	case1BodyStart := add("\t\ta := x")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif a > %d {", i))
		add(fmt.Sprintf("\t\t\ta += %d", i+1))
		add("\t\t}")
	}
	add("\t\ta++")
	case1BodyEnd := add("\t\t_ = a")
	add("\t\tbreak")

	// Case 2: 29 lines + trailing break = 30 lines total, but only 29 after stripping break -> REJECTED
	add("\tcase \"too-short-after-break\":")
	add("\t\tb := x")
	for i := 0; i < 9; i++ {
		add(fmt.Sprintf("\t\tif b > %d {", i))
		add(fmt.Sprintf("\t\t\tb += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = b")
	add("\t\tbreak")

	// Case 3: interior escaping break -> REJECTED
	case3Label := add("\tcase \"escaping-break\":")
	add("\t\tc := x")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif c > %d {", i))
		add("\t\t\tbreak")
		add("\t\t}")
	}
	add("\t\t_ = c")

	// Case 4: fallthrough -> whole arm rejected, inner clean block before fallthrough ACCEPTED
	case4Label := add("\tcase \"fall\":")
	innerBeforeFallStart := add("\t\tif x > 10 {")
	add("\t\t\td := x")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\t\tif d > %d {", i))
		add(fmt.Sprintf("\t\t\t\td += %d", i+1))
		add("\t\t\t}")
	}
	add("\t\t\t_ = d")
	innerBeforeFallEnd := add("\t\t}")
	add("\t\tfallthrough")

	// Case 5: default pad to make switch > 150 lines
	add("\tdefault:")
	for i := 0; i < 45; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	// Select with clean case arm
	add("\tselect {")
	selLabel := add("\tcase v := <-ch:")
	selBodyStart := add("\t\ts := v")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif s > %d {", i))
		add(fmt.Sprintf("\t\t\ts += %d", i+1))
		add("\t\t}")
	}
	selBodyEnd := add("\t\t_ = s")
	add("\tdefault:")
	for i := 0; i < 125; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")
	add("\treturn x")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	require.Len(t, infos, 1)

	blocks := infos[0].ExtractableBlocks
	require.Len(t, blocks, 3)

	var spans [][2]int
	for _, blk := range blocks {
		firstLine := strings.TrimSpace(lines[blk.StartLine-1])
		assert.False(t, strings.HasPrefix(firstLine, "case "), "block must not start on case label: %s", firstLine)
		assert.False(t, strings.HasPrefix(firstLine, "default:"), "block must not start on default label: %s", firstLine)
		assert.NotEqual(t, case1Label, blk.StartLine)
		assert.NotEqual(t, case3Label+1, blk.StartLine)
		assert.NotEqual(t, case4Label, blk.StartLine)
		assert.NotEqual(t, selLabel, blk.StartLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x, v int")
		spans = append(spans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{case1BodyStart, case1BodyEnd},
		{innerBeforeFallStart, innerBeforeFallEnd},
		{selBodyStart, selBodyEnd},
	}, spans)
}

func TestComplexityCollector_ExtractableBlocks_GoGotoAndFuncLitLabelScopes(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}
	add("package gotoscope")
	add("func Dispatch(x int) int {")

	// 1. Incoming goto from outside targets label inside block -> REJECTED
	add("\tif x == -1 {")
	add("\t\tgoto intoBlock")
	add("\t}")
	incomingStart := add("\tif x > 1 {")
	add("intoBlock:")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif x > %d {", i))
		add(fmt.Sprintf("\t\t\t_ = %d", i))
		add("\t\t}")
	}
	add("\t}")

	// 2. Outgoing goto from inside block to outer label -> REJECTED
	outgoingStart := add("\tif x > 2 {")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif x > %d {", i))
		add("\t\t\tgoto outerDone")
		add("\t\t}")
	}
	add("\t}")

	// 3. Clean block whose nested func literal defines `lblInner:` while outer func
	//    also has `goto lblInner` -> func literal has its own label scope -> ACCEPTED!
	funcLitStart := add("\tif x > 50 {")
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
	funcLitEnd := add("\t}")

	// 4. Clean block with self-contained internal goto -> ACCEPTED!
	internalGotoStart := add("\tif x > 100 {")
	add("\t\tg := x")
	add("\t\tif g == 101 {")
	add("\t\t\tgoto doneLocal")
	add("\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif g > %d {", i))
		add(fmt.Sprintf("\t\t\tg += %d", i+1))
		add("\t\t}")
	}
	add("\tdoneLocal:")
	add("\t\t_ = g")
	internalGotoEnd := add("\t}")

	for i := 0; i < 40; i++ {
		add(fmt.Sprintf("\t_ = %d", i))
	}
	add("\tif x == -3 {")
	add("\t\tgoto lblInner")
	add("\t}")
	add("lblInner:")
	add("outerDone:")
	add("\treturn x")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	require.Len(t, infos, 1)

	blocks := infos[0].ExtractableBlocks
	require.Len(t, blocks, 2)
	var spans [][2]int
	for _, blk := range blocks {
		assert.NotEqual(t, incomingStart, blk.StartLine)
		assert.NotEqual(t, outgoingStart, blk.StartLine)
		assertValidGoExtractedSlice(t, lines, blk.StartLine, blk.EndLine, "x int")
		spans = append(spans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{funcLitStart, funcLitEnd},
		{internalGotoStart, internalGotoEnd},
	}, spans)
}

func TestComplexityCollector_ExtractableBlocks_GoTerminatingStatements(t *testing.T) {
	t.Run("value-returning infinite loop rejected while earlier clean block accepted", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("package termfor")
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
		assert.Equal(t, cleanStart, blk.StartLine)
		assert.Equal(t, cleanEnd, blk.EndLine)
	})

	t.Run("terminating if/else panic arm rejected while inner block before panic accepted", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("package termif")
		add("func MustChoose(x int) int {")
		for i := 0; i < 150; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		outerIfStart := add("\tif x > 0 {")
		innerStart := add("\t\tif x > 10 {")
		add("\t\t\ta := x")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\t\ta += %d", i+1))
			add("\t\t\t}")
		}
		add("\t\t\t_ = a")
		innerEnd := add("\t\t}")
		add("\t\tpanic(\"pos\")")
		add("\t} else {")
		add("\t\tpanic(\"neg\")")
		add("\t}")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.Len(t, infos[0].ExtractableBlocks, 1)
		blk := infos[0].ExtractableBlocks[0]
		assert.NotEqual(t, outerIfStart, blk.StartLine)
		assert.Equal(t, innerStart, blk.StartLine)
		assert.Equal(t, innerEnd, blk.EndLine)
	})
}

func TestComplexityCollector_ExtractableBlocks_GoRuntimeAliasesRecoverAndLocalTypes(t *testing.T) {
	t.Run("aliased runtime.Caller, recover, local type, const-context, and multiline comment rejected", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("package guards")
		add(`import rt "runtime"`)
		add("func Guarded(x int) {")
		add("\ttype localItem struct{ v int }")
		add("\tconst k = 4")
		add("\titem := localItem{v: x}")

		// 1. Aliased runtime.Caller(1) -> REJECTED
		rtStart := add("\tif x > 1 {")
		add("\t\t_, _, _, _ = rt.Caller(1)")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("\t\tif x > %d {", i))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		add("\t}")

		// 2. Direct recover() -> REJECTED
		recStart := add("\tif x > 2 {")
		add("\t\t_ = recover()")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("\t\tif x > %d {", i))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		add("\t}")

		// 3. Uses local-typed var -> REJECTED
		ltStart := add("\tif x > 3 {")
		add("\t\t_ = item.v")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("\t\tif x > %d {", i))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		add("\t}")

		// 4. Uses local const k in array length (constant context) -> REJECTED
		constStart := add("\tif x > 4 {")
		add("\t\tvar arr [k]int")
		add("\t\t_ = arr")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("\t\tif x > %d {", i))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		add("\t}")

		// 5. Straddles multiline block comment at both start and end -> outer if AND body rejected
		add("\t/* multiline")
		cmtStart := add("\t   comment */ if x > 5 {")
		add("\t\t/* inner")
		add("\t\t   straddle */ if x > 0 { _ = 0 }")
		for i := 1; i < 11; i++ {
			add(fmt.Sprintf("\t\tif x > %d {", i))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		add("\t} /* trailing")
		add("\t   comment */")

		// 6. Clean block using local const k in runtime expression + //line directive -> ACCEPTED with physical line!
		add("//line virtual.go:9999")
		cleanStart := add("\tif x > 6 {")
		add("\t\ta := x + k")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\ta += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = a")
		cleanEnd := add("\t}")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)

		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.Len(t, infos[0].ExtractableBlocks, 1)
		blk := infos[0].ExtractableBlocks[0]
		assert.NotEqual(t, rtStart, blk.StartLine)
		assert.NotEqual(t, recStart, blk.StartLine)
		assert.NotEqual(t, ltStart, blk.StartLine)
		assert.NotEqual(t, constStart, blk.StartLine)
		assert.NotEqual(t, cmtStart, blk.StartLine)
		assert.Equal(t, cleanStart, blk.StartLine, "must use physical line, ignoring //line")
		assert.Equal(t, cleanEnd, blk.EndLine)
	})

	t.Run("dot-imported runtime.Callers rejected", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("package dotrt")
		add(`import . "runtime"`)
		add("func DotCheck(x int) {")
		dotStart := add("\tif x > 1 {")
		add("\t\tvar pcs [4]uintptr")
		add("\t\t_ = Callers(1, pcs[:])")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("\t\tif x > %d {", i))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		add("\t}")
		cleanStart := add("\tif x > 2 {")
		add("\t\ta := x")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("\t\tif a > %d {", i))
			add(fmt.Sprintf("\t\t\ta += %d", i+1))
			add("\t\t}")
		}
		add("\t\t_ = a")
		cleanEnd := add("\t}")
		for i := 0; i < 110; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)
		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.Len(t, infos[0].ExtractableBlocks, 1)
		assert.NotEqual(t, dotStart, infos[0].ExtractableBlocks[0].StartLine)
		assert.Equal(t, cleanStart, infos[0].ExtractableBlocks[0].StartLine)
		assert.Equal(t, cleanEnd, infos[0].ExtractableBlocks[0].EndLine)
	})
}

func TestComplexityCollector_ExtractableBlocks_GoSliceFallbackAndEscapingDecl(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}
	add("package slicefb")
	add("func FlatSteps(x int) int {")
	// Short 3-line if blocks split around `escaped := x + 1` (neither side >= 30 lines) -> rejected.
	escapedStart := add("\tif x > 0 {")
	add("\t\t_ = x")
	add("\t}")
	for i := 0; i < 4; i++ {
		add(fmt.Sprintf("\tif x > %d {", i+1))
		add(fmt.Sprintf("\t\t_ = %d", i))
		add("\t}")
	}
	escapedDecl := add("\tescaped := x + 1")
	for i := 5; i < 10; i++ {
		add(fmt.Sprintf("\tif x > %d {", i))
		add(fmt.Sprintf("\t\t_ = %d", i))
		add("\t}")
	}
	add("\t_ = escaped")

	// Clean contiguous 36-line section of short if blocks -> extracted as "slice".
	add("\tif x > 100 {")
	add("\t\t_ = x")
	add("\t}")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\tif x > %d {", 101+i))
		add(fmt.Sprintf("\t\t_ = %d", i))
		add("\t}")
	}
	for i := 0; i < 120; i++ {
		add(fmt.Sprintf("\t_ = %d", i))
	}
	add("\treturn escaped")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)
	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	require.Len(t, infos, 1)
	require.NotEmpty(t, infos[0].ExtractableBlocks)
	for _, blk := range infos[0].ExtractableBlocks {
		assert.Equal(t, "slice", blk.Kind)
		assert.NotEqual(t, escapedStart, blk.StartLine)
		assert.Greater(t, blk.StartLine, escapedDecl, "slice must not include escaping declaration")
		assert.GreaterOrEqual(t, blk.Lines, extractBlockMinLines)
		assert.LessOrEqual(t, blk.Lines, extractBlockMaxLines)
	}
}

func TestComplexityCollector_ExtractableBlocks_TypeScriptAndOversizedSwitch(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}
	add("export function handleRequest(mode: string, items: number[], out: number[]): number {")
	add("  const re = /[(][{]/;")
	add("  let count = 0;")

	// Oversized switch (>150 lines) with 30..150-line case arms.
	add("  switch (mode) {")
	case1Label := add(`    case "clean":`)
	case1Start := add("      let acc = items.length;")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("      if (acc > %d && re.test(mode)) {", i))
		add(fmt.Sprintf("        acc += %d;", i+1))
		add("      }")
	}
	case1End := add("      console.log(acc);")
	add("      break;")

	// Braced case arm with 30 lines after stripping trailing break
	case2Label := add(`    case "braced": {`)
	case2Start := add("      let b = items.length;")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("      if (b > %d) {", i))
		add(fmt.Sprintf("        b += %d;", i+1))
		add("      }")
	}
	case2End := add("      console.log(b);")
	add("      break;")
	add("    }")

	// Case with interior single-line escaping break -> REJECTED
	case3Label := add(`    case "escape":`)
	add("      let c = items.length;")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("      if (c > %d) { break; }", i))
		add("      c++;")
		add("      console.log(c);")
	}
	add("      break;")

	// Case with single-line return -> REJECTED
	case4Label := add(`    case "ret":`)
	add("      let d = items.length;")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("      if (d > %d) return d;", i))
		add("      d++;")
		add("      console.log(d);")
	}
	add("      break;")

	add("    default:")
	for i := 0; i < 40; i++ {
		add(fmt.Sprintf("      count += %d;", i))
	}
	add("      break;")
	add("  }")

	// Clean `if` with nested arrow callback containing `return` (must NOT reject outer if)
	ifStart := add("  if (items.length > 0) {")
	add("    const doubled = items.map((v) => {")
	add("      return v * 2;")
	add("    });")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("    if (doubled.length > %d) {", i))
		add(fmt.Sprintf("      console.log(doubled[%d]);", i))
		add("    }")
	}
	ifEnd := add("  }")
	add("  return count + out.length;")
	add("}")

	funcs := extractFunctions(lines, "handler.ts", extToSpec[".ts"], defaultMinFunctionLines)
	require.Len(t, funcs, 1)
	blocks := funcs[0].ExtractableBlocks
	require.Len(t, blocks, 3)

	var spans [][2]int
	for _, blk := range blocks {
		first := strings.TrimSpace(lines[blk.StartLine-1])
		assert.False(t, strings.HasPrefix(first, "case "), "JS/TS block must not start on case label: %s", first)
		assert.False(t, strings.HasPrefix(first, "default:"), "JS/TS block must not start on default label: %s", first)
		assert.NotEqual(t, case1Label, blk.StartLine)
		assert.NotEqual(t, case2Label, blk.StartLine)
		assert.NotEqual(t, case3Label+1, blk.StartLine)
		assert.NotEqual(t, case4Label+1, blk.StartLine)
		assertBalancedBraces(t, lines, blk.StartLine, blk.EndLine)
		spans = append(spans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{case1Start, case1End},
		{case2Start, case2End},
		{ifStart, ifEnd},
	}, spans)
}

func TestComplexityCollector_ExtractableBlocks_PythonMatchAndScoping(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}
	add("def process_events(event, items, out):")
	add("    total = 0")

	// Oversized match (>150 lines) with clean case arm + escaping-return arm + escaping-var arm
	add("    match event:")
	case1Hdr := add(`        case "clean":`)
	case1Start := add("            acc = len(items)")
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("            if acc > %d:", i))
		add(fmt.Sprintf("                acc += %d", i+1))
	}
	case1End := add("            print(acc)")

	// Single-line return inside case arm -> REJECTED
	case2Hdr := add(`        case "early_ret":`)
	add("            r = len(items)")
	for i := 0; i < 16; i++ {
		add(fmt.Sprintf("            if r > %d: return r", i))
		add("            r += 1")
	}

	// Case arm binding a function-scoped var read AFTER match -> REJECTED
	case3Hdr := add(`        case "leaks_var":`)
	add("            leaked_after = len(items)")
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("            if leaked_after > %d:", i))
		add(fmt.Sprintf("                leaked_after += %d", i+1))
	}
	add("            print(leaked_after)")

	add("        case _:")
	for i := 0; i < 55; i++ {
		add(fmt.Sprintf("            total += %d", i))
	}

	// Reference leaked_after so case "leaks_var" cannot be blindly extracted
	add("    print(leaked_after)")

	// Clean if block with triple-quoted docstring containing fake return + nested def returning
	ifStart := add("    if len(items) > 0:")
	add(`        """`)
	add("        return fake_inside_docstring")
	add(`        """`)
	add("        def helper(v):")
	add("            return v + 1")
	for i := 0; i < 13; i++ {
		add(fmt.Sprintf("        if helper(len(items)) > %d:", i))
		add(fmt.Sprintf("            print(%d)", i))
	}
	ifEnd := add("        print(len(items))")
	add("    return total")

	funcs := extractFunctions(lines, "worker.py", extToSpec[".py"], defaultMinFunctionLines)
	require.Len(t, funcs, 1)
	blocks := funcs[0].ExtractableBlocks
	require.Len(t, blocks, 2)

	var spans [][2]int
	for _, blk := range blocks {
		first := strings.TrimSpace(lines[blk.StartLine-1])
		assert.False(t, strings.HasPrefix(first, "case "), "Python block must not start on case header: %s", first)
		assert.NotEqual(t, case1Hdr, blk.StartLine)
		assert.NotEqual(t, case2Hdr+1, blk.StartLine)
		assert.NotEqual(t, case3Hdr+1, blk.StartLine)
		spans = append(spans, [2]int{blk.StartLine, blk.EndLine})
	}
	assert.ElementsMatch(t, [][2]int{
		{case1Start, case1End},
		{ifStart, ifEnd},
	}, spans)
}

func TestComplexityCollector_ExtractableBlocks_EndToEndSchemaAndSignalIDs(t *testing.T) {
	dir := t.TempDir()

	// Build a monolithic Go file + a small (non-monolithic) Go file
	var goLines []string
	goLines = append(goLines, "package app", "", "func HugeHandler(x int) int {")
	goLines = append(goLines, "\tif x > 0 {")
	goLines = append(goLines, "\t\ta := x")
	for i := 0; i < 12; i++ {
		goLines = append(goLines, fmt.Sprintf("\t\tif a > %d {", i), fmt.Sprintf("\t\t\ta += %d", i+1), "\t\t}")
	}
	goLines = append(goLines, "\t\t_ = a", "\t}")
	for i := 0; i < 150; i++ {
		goLines = append(goLines, fmt.Sprintf("\t_ = %d", i))
	}
	goLines = append(goLines, "\treturn x", "}", "")
	goLines = append(goLines, "func SmallComplex(x int) int {")
	for i := 0; i < 7; i++ {
		goLines = append(goLines, fmt.Sprintf("\tif x > %d { x += %d }", i, i+1))
	}
	goLines = append(goLines, "\treturn x", "}")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "handler.go"), []byte(strings.Join(goLines, "\n")+"\n"), 0o600))

	c := &ComplexityCollector{}
	sigs, err := c.Collect(context.Background(), dir, signal.CollectorOpts{})
	require.NoError(t, err)
	require.Len(t, sigs, 2)

	byTitle := map[string]signal.RawSignal{}
	for _, s := range sigs {
		byTitle[s.Title] = s
	}

	var hugeSig, smallSig signal.RawSignal
	for _, s := range sigs {
		if strings.Contains(s.Title, "HugeHandler") {
			hugeSig = s
		}
		if strings.Contains(s.Title, "SmallComplex") {
			smallSig = s
		}
	}
	require.NotEmpty(t, hugeSig.Title)
	require.NotEmpty(t, smallSig.Title)

	// Monolithic function gets EXTRACTABLE_SLICES and extractable-slice tag.
	assert.Contains(t, hugeSig.Description, "EXTRACTABLE_SLICES:")
	assert.Contains(t, hugeSig.Tags, "extractable-slice")

	// Small function gets NO EXTRACTABLE_SLICES and NO extractable-slice tag.
	assert.NotContains(t, smallSig.Description, "EXTRACTABLE_SLICES:")
	assert.NotContains(t, smallSig.Tags, "extractable-slice")

	// Deterministic str- and sts- signal IDs are unaffected by Description and Tags.
	stripped := hugeSig
	stripped.Description = ""
	stripped.Tags = nil
	assert.Equal(t, output.SignalID(stripped, "str-"), output.SignalID(hugeSig, "str-"))
	assert.Equal(t, output.StableSignalID(stripped), output.StableSignalID(hugeSig))

	// JSON and Beads formatters preserve existing schemas cleanly.
	var jsonBuf bytes.Buffer
	require.NoError(t, output.NewJSONFormatter().Format([]signal.RawSignal{hugeSig}, &jsonBuf))
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &parsed))
	assert.Contains(t, jsonBuf.String(), "EXTRACTABLE_SLICES:")
	assert.Contains(t, jsonBuf.String(), "extractable-slice")

	var beadsBuf bytes.Buffer
	require.NoError(t, output.NewBeadsFormatter().Format([]signal.RawSignal{hugeSig}, &beadsBuf))
	var bead map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(beadsBuf.Bytes()), &bead))
	assert.Contains(t, bead["description"], "EXTRACTABLE_SLICES:")
}

func TestComplexityCollector_ExtractableBlocks_GoTypeSwitchAndLexicalShadowing(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}
	add("package tsw")
	add("func Inspect(v any, x int) {")
	add("\ttype hidden struct{ n int }")
	// Type switch with case hidden: using v (which has local type hidden) -> REJECTED
	add("\tswitch val := v.(type) {")
	add("\tcase hidden:")
	hiddenBodyStart := add("\t\ta := val.n")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif a > %d {", i))
		add(fmt.Sprintf("\t\t\ta += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = a")
	add("\tcase int:")
	intBodyStart := add("\t\tb := val")
	for i := 0; i < 11; i++ {
		add(fmt.Sprintf("\t\tif b > %d {", i))
		add(fmt.Sprintf("\t\t\tb += %d", i+1))
		add("\t\t}")
	}
	intBodyEnd := add("\t\t_ = b")
	add("\tdefault:")
	for i := 0; i < 95; i++ {
		add(fmt.Sprintf("\t\t_ = %d", i))
	}
	add("\t}")

	// Lexical shadowing: reads outer x BEFORE an inner block shadows x := 99
	shadowStart := add("\tif x > 0 {")
	add("\t\tsum := x")
	add("\t\tif sum > 1 {")
	add("\t\t\tx := 99")
	add("\t\t\t_ = x")
	add("\t\t}")
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("\t\tif sum > %d {", i))
		add(fmt.Sprintf("\t\t\tsum += %d", i+1))
		add("\t\t}")
	}
	add("\t\t_ = sum")
	shadowEnd := add("\t}")
	add("}")

	src := strings.Join(lines, "\n") + "\n"
	assertValidGoSource(t, src)

	infos, err := analyzeGoSource([]byte(src))
	require.NoError(t, err)
	require.Len(t, infos, 1)
	blocks := infos[0].ExtractableBlocks
	require.Len(t, blocks, 2)

	var foundShadow *ExtractableBlock
	var spans [][2]int
	for i := range blocks {
		assert.NotEqual(t, hiddenBodyStart, blocks[i].StartLine)
		spans = append(spans, [2]int{blocks[i].StartLine, blocks[i].EndLine})
		if blocks[i].StartLine == shadowStart {
			foundShadow = &blocks[i]
		}
	}
	assert.ElementsMatch(t, [][2]int{{intBodyStart, intBodyEnd}, {shadowStart, shadowEnd}}, spans)
	require.NotNil(t, foundShadow)
	assert.Equal(t, 1, foundShadow.OuterReads, "outer x read before inner shadowing must still be counted")
}

func TestComplexityCollector_ExtractableBlocks_JSEdgeGuardsAndSliceFallback(t *testing.T) {
	t.Run("rejects arguments, escaping continue-in-switch, and leaking var; accepts do-while and template literal", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("function processJS(items, flag) {")
		// 1. Uses `arguments` -> REJECTED
		argStart := add("  if (flag) {")
		add("    const n = arguments.length;")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("    if (n > %d) {", i))
			add(fmt.Sprintf("      console.log(%d);", i))
			add("    }")
		}
		add("  }")

		// 2. `continue` inside nested switch inside an oversized (>150 line) loop -> switch rejected!
		add("  for (let k = 0; k < 1; k++) {")
		contSwStart := add("    switch (items.length) {")
		add("      case 1:")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("        if (items.length > %d) {", i))
			add("          continue;")
			add("        }")
		}
		add("        break;")
		add("    }")
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("    const loopPad%d = %d;", i, i))
		}
		add("  }")

		// 3. `var leaked` inside if read later -> REJECTED
		varLeakStart := add("  if (items.length > 2) {")
		add("    var leaked = items.length;")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("    if (leaked > %d) {", i))
			add(fmt.Sprintf("      leaked += %d;", i))
			add("    }")
		}
		add("  }")
		add("  console.log(leaked);")

		// 4. Clean do-while with multiline template literal containing fake `return;` -> ACCEPTED
		doStart := add("  do {")
		add("    const msg = `line1")
		add("      return;")
		add("      line3`;")
		add("    let step = items.length;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (step > %d) {", i))
			add("      console.log(msg);")
			add("    }")
		}
		doEnd := add("  } while (false);")

		for i := 0; i < 60; i++ {
			add(fmt.Sprintf("  const pad%d = %d;", i, i))
		}
		add("  return flag;")
		add("}")

		funcs := extractFunctions(lines, "app.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.Len(t, funcs[0].ExtractableBlocks, 1)
		blk := funcs[0].ExtractableBlocks[0]
		assert.NotEqual(t, argStart, blk.StartLine)
		assert.NotEqual(t, contSwStart, blk.StartLine)
		assert.NotEqual(t, varLeakStart, blk.StartLine)
		assert.Equal(t, doStart, blk.StartLine)
		assert.Equal(t, doEnd, blk.EndLine)
		assert.Equal(t, "do", blk.Kind)
	})

	t.Run("JS slice fallback emits slice and rejects escaping const", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("function flatJS(x) {")
		badStart := add("  if (x > 0) {")
		add("    console.log(x);")
		add("  }")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i+1))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}
		afterRefDecl := add("  const afterRef = x + 1;")
		for i := 5; i < 10; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}
		add("  console.log(afterRef);")
		add("  if (x > 100) {")
		add("    console.log(x);")
		add("  }")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("  if (x > %d) {", 101+i))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("  console.log(%d);", i))
		}
		add("  return afterRef;")
		add("}")

		funcs := extractFunctions(lines, "flat.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.NotEmpty(t, funcs[0].ExtractableBlocks)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assert.NotEqual(t, badStart, blk.StartLine)
			assert.Greater(t, blk.StartLine, afterRefDecl, "slice must not include escaping const")
		}
	})
}

func TestComplexityCollector_ExtractableBlocks_PythonNonlocalAndSliceFallback(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}
	add("def outer_py(x):")
	// Block with nonlocal -> REJECTED
	nonlocalStart := add("    if x > 0:")
	add("        nonlocal shared")
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("        if x > %d:", i))
		add(fmt.Sprintf("            print(%d)", i))
	}
	// Block with nested def whose name is used at the very end (>150 lines away) -> REJECTED
	defLeakStart := add("    if x > 10:")
	add("        def leaked_fn(v):")
	add("            return v")
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("        if x > %d:", i))
		add(fmt.Sprintf("            print(%d)", i))
	}
	// Clean short if blocks -> slice fallback
	sliceStart := add("    if x > 100:")
	add("        print(x)")
	for i := 0; i < 16; i++ {
		add(fmt.Sprintf("    if x > %d:", 101+i))
		add(fmt.Sprintf("        print(%d)", i))
	}
	for i := 0; i < 120; i++ {
		add(fmt.Sprintf("    print(%d)", i))
	}
	add("    print(leaked_fn(x))")
	add("    return x")

	funcs := extractFunctions(lines, "flat.py", extToSpec[".py"], defaultMinFunctionLines)
	require.Len(t, funcs, 1)
	require.NotEmpty(t, funcs[0].ExtractableBlocks)
	blk := funcs[0].ExtractableBlocks[0]
	assert.Equal(t, "slice", blk.Kind)
	assert.NotEqual(t, nonlocalStart, blk.StartLine)
	assert.NotEqual(t, defLeakStart, blk.StartLine)
	assert.GreaterOrEqual(t, blk.StartLine, sliceStart)
}

func TestComplexityCollector_ExtractableBlocks_PythonFStringInterpolation(t *testing.T) {
	var lines []string
	add := func(s string) int {
		lines = append(lines, s)
		return len(lines)
	}
	add("def render_report(items, outer_label):")

	// 1. Declares x used afterward only in single-line f-string -> REJECTED
	singleFStart := add("    if len(items) > 1:")
	add("        x = len(items)")
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("        if x > %d:", i))
		add(fmt.Sprintf("            x += %d", i+1))
	}
	add("        print(x)")

	// 2. Declares y used afterward only in multiline triple-quoted f-string -> REJECTED
	multiFStart := add("    if len(items) > 2:")
	add("        y = len(items)")
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("        if y > %d:", i))
		add(fmt.Sprintf("            y += %d", i+1))
	}
	add("        print(y)")

	// 3. Declares z used afterward only in raw f-string + nested f-string + debug expr -> REJECTED
	rawFStart := add("    if len(items) > 3:")
	add("        z = len(items)")
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("        if z > %d:", i))
		add(fmt.Sprintf("            z += %d", i+1))
	}
	add("        print(z)")

	// 4. Declares walrus binding inside f-string used afterward in f-string -> REJECTED
	walrusStart := add("    if len(items) > 4:")
	add(`        msg = f"{(wal := len(items))}"`)
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("        if len(items) > %d:", i))
		add(fmt.Sprintf("            print(%d)", i))
	}
	add("        print(msg)")

	// 5. Declares tail_var used afterward on closing line of a multiline docstring -> REJECTED
	tailStart := add("    if len(items) > 5:")
	add("        tail_var = len(items)")
	for i := 0; i < 15; i++ {
		add(fmt.Sprintf("        if tail_var > %d:", i))
		add(fmt.Sprintf("            tail_var += %d", i+1))
	}
	add("        print(tail_var)")

	// 6. Clean block: safe_local only appears inside escaped {{safe_local}} afterward,
	//    and reads outer_label inside an f-string -> ACCEPTED with OuterReads >= 1
	cleanStart := add("    if len(items) > 6:")
	add("        safe_local = len(items)")
	add(`        tag = f"label={outer_label}"`)
	for i := 0; i < 14; i++ {
		add(fmt.Sprintf("        if safe_local > %d:", i))
		add(fmt.Sprintf("            safe_local += %d", i+1))
	}
	cleanEnd := add("        print(tag, safe_local)")

	// Subsequent interpolated & trailing uses
	add(`    print(f"{x}")`)
	add(`    summary = f"""`)
	add(`        total={y}`)
	add(`    """`)
	add(`    print(rf"path\{z=}")`)
	add(`    print(f"{f'{wal}'}")`)
	add(`    note = """`)
	add(`        footer`)
	add(`    """ + str(tail_var)`)
	add(`    print(f"{{safe_local}}")`)
	add("    return summary + note")

	funcs := extractFunctions(lines, "report.py", extToSpec[".py"], defaultMinFunctionLines)
	require.Len(t, funcs, 1)
	require.Len(t, funcs[0].ExtractableBlocks, 1)
	blk := funcs[0].ExtractableBlocks[0]
	assert.NotEqual(t, singleFStart, blk.StartLine)
	assert.NotEqual(t, multiFStart, blk.StartLine)
	assert.NotEqual(t, rawFStart, blk.StartLine)
	assert.NotEqual(t, walrusStart, blk.StartLine)
	assert.NotEqual(t, tailStart, blk.StartLine)
	assert.Equal(t, cleanStart, blk.StartLine)
	assert.Equal(t, cleanEnd, blk.EndLine)
	assert.GreaterOrEqual(t, blk.OuterReads, 2, "must count both items and outer_label read in f-string")
}

func TestComplexityCollector_ExtractableBlocks_JSTemplateInterpolation(t *testing.T) {
	t.Run("rejects var escaping into single/multiline/nested template literals, comments, and nested fn defs", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("function formatReport(items, flag, prefix) {")

		// 1. var x used afterward only in single-line template literal -> REJECTED
		singleTplStart := add("  if (flag && items.length > 1) {")
		add("    var x = items.length;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (x > %d) {", i))
			add(fmt.Sprintf("      x += %d;", i+1))
			add("    }")
		}
		add("  }")

		// 2. var y used afterward only in multiline template literal -> REJECTED
		multiTplStart := add("  if (flag && items.length > 2) {")
		add("    var y = items.length;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (y > %d) {", i))
			add(fmt.Sprintf("      y += %d;", i+1))
			add("    }")
		}
		add("  }")

		// 3. var z used afterward only in nested template literal -> REJECTED
		nestedTplStart := add("  if (flag && items.length > 3) {")
		add("    var z = items.length;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (z > %d) {", i))
			add(fmt.Sprintf("      z += %d;", i+1))
			add("    }")
		}
		add("  }")

		// 4. Uses arguments inside template literal -> REJECTED
		argTplStart := add("  if (flag && items.length > 4) {")
		add("    const info = `argc=${arguments.length}`;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (items.length > %d) {", i))
			add("      console.log(info);")
			add("    }")
		}
		add("  }")

		// 5. var afterCmt used afterward on closing line of a block comment -> REJECTED
		cmtTailStart := add("  if (flag && items.length > 5) {")
		add("    var afterCmt = items.length;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (afterCmt > %d) {", i))
			add(fmt.Sprintf("      afterCmt += %d;", i+1))
			add("    }")
		}
		add("  }")

		// 6. Nested function/var-arrow declared in block and called afterward -> REJECTED
		fnLeakStart := add("  if (flag && items.length > 6) {")
		add("    var leakedArrow = (v) => {")
		add("      return v + 1;")
		add("    };")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (items.length > %d) {", i))
			add("      console.log(leakedArrow(items.length));")
			add("    }")
		}
		add("  }")

		// 7. Clean block: var safeVar only appears inside escaped \${safeVar} afterward -> ACCEPTED
		cleanStart := add("  if (flag && items.length > 7) {")
		add("    var safeVar = items.length;")
		add("    const banner = `${prefix}:${safeVar}`;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (safeVar > %d) {", i))
			add(fmt.Sprintf("      safeVar += %d;", i+1))
			add("    }")
		}
		add("    console.log(banner);")
		cleanEnd := add("  }")

		// Subsequent template literal & trailing comment uses
		add("  console.log(`${x}`);")
		add("  const multi = `header")
		add("    count=${y}")
		add("  `;")
		add("  console.log(`outer ${`inner ${z}`}`);")
		add("  /* multi")
		add("     comment */ console.log(afterCmt);")
		add("  console.log(leakedArrow(1));")
		add("  console.log(`\\${safeVar}`);")
		add("  return multi;")
		add("}")

		funcs := extractFunctions(lines, "report.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.Len(t, funcs[0].ExtractableBlocks, 1)
		blk := funcs[0].ExtractableBlocks[0]
		assert.NotEqual(t, singleTplStart, blk.StartLine)
		assert.NotEqual(t, multiTplStart, blk.StartLine)
		assert.NotEqual(t, nestedTplStart, blk.StartLine)
		assert.NotEqual(t, argTplStart, blk.StartLine)
		assert.NotEqual(t, cmtTailStart, blk.StartLine)
		assert.NotEqual(t, fnLeakStart, blk.StartLine)
		assert.Equal(t, cleanStart, blk.StartLine)
		assert.Equal(t, cleanEnd, blk.EndLine)
		assert.GreaterOrEqual(t, blk.OuterReads, 3, "must count flag, items, and prefix read in template literal")
	})

	t.Run("JS slice fallback rejects const escaping into template literal", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("function flatTemplateJS(x) {")
		badStart := add("  if (x > 0) {")
		add("    console.log(x);")
		add("  }")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i+1))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}
		tplRefDecl := add("  const tplRef = x + 1;")
		for i := 5; i < 10; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}
		add("  if (x > 100) {")
		add("    console.log(x);")
		add("  }")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("  if (x > %d) {", 101+i))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("  console.log(%d);", i))
		}
		add("  console.log(`${tplRef}`);")
		add("  return x;")
		add("}")

		funcs := extractFunctions(lines, "flat_tpl.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.NotEmpty(t, funcs[0].ExtractableBlocks)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assert.NotEqual(t, badStart, blk.StartLine)
			assert.Greater(t, blk.StartLine, tplRefDecl, "slice must not include const used in later template literal")
		}
	})
}

func TestComplexityCollector_ExtractableBlocks_GoNamedCompositeLitKeys(t *testing.T) {
	t.Run("slice fallback rejects decl whose only later use is a named or elided map literal key", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("package mapkey")
		add("type M map[string]int")
		add("func consumeMap(M) {}")
		add("func consumeNested(map[string]M) {}")
		add("func BuildMaps(x int) {")

		badStart1 := add("\tif x > 0 {")
		add("\t\t_ = x")
		add("\t}")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("\tif x > %d {", i+1))
			add(fmt.Sprintf("\t\t_ = %d", i))
			add("\t}")
		}
		keyDecl := add("\tkey := \"x\"")
		for i := 5; i < 8; i++ {
			add(fmt.Sprintf("\tif x > %d {", i))
			add(fmt.Sprintf("\t\t_ = %d", i))
			add("\t}")
		}

		badStart2 := add("\tif x > 20 {")
		add("\t\t_ = x")
		add("\t}")
		for i := 0; i < 3; i++ {
			add(fmt.Sprintf("\tif x > %d {", 21+i))
			add(fmt.Sprintf("\t\t_ = %d", i))
			add("\t}")
		}
		elidedKeyDecl := add("\telidedKey := \"y\"")
		for i := 5; i < 8; i++ {
			add(fmt.Sprintf("\tif x > %d {", 21+i))
			add(fmt.Sprintf("\t\t_ = %d", i))
			add("\t}")
		}

		// Clean contiguous slice after both escaping keys.
		for i := 0; i < 12; i++ {
			add(fmt.Sprintf("\tif x > %d {", 100+i))
			add(fmt.Sprintf("\t\t_ = %d", i))
			add("\t}")
		}
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		add("\tconsumeMap(M{key: 1})")
		add("\tconsumeNested(map[string]M{\"a\": {elidedKey: 1}})")
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)
		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		var fn *GoFuncInfo
		for i := range infos {
			if infos[i].Name == "BuildMaps" {
				fn = &infos[i]
			}
		}
		require.NotNil(t, fn)
		require.NotEmpty(t, fn.ExtractableBlocks)
		for _, blk := range fn.ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assert.NotEqual(t, badStart1, blk.StartLine)
			assert.NotEqual(t, badStart2, blk.StartLine)
			assert.Greater(t, blk.StartLine, keyDecl, "slice must not include key used later in M{key: 1}")
			assert.Greater(t, blk.StartLine, elidedKeyDecl, "slice must not include elidedKey used later in {elidedKey: 1}")
		}
	})

	t.Run("named slice local-const key rejected while named map param read and anon struct field accepted", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("package litkeys")
		add("type M map[string]int")
		add("type NumSlice []int")
		add("func UseLiterals(x int, outerKey string) {")
		add("\tconst idx = 2")

		// 1. Named slice literal indexed by local const -> REJECTED conservatively
		constIdxStart := add("\tif x > 1 {")
		add("\t\ts := NumSlice{idx: x}")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("\t\tif len(s) > %d {", i))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		add("\t}")

		// 2. Clean block reading outerKey inside M{outerKey: x} and using anon struct field named idx -> ACCEPTED
		cleanStart := add("\tif x > 2 {")
		add("\t\tm := M{outerKey: x}")
		add("\t\tst := struct{ idx int }{idx: x}")
		add("\t\t_ = st")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("\t\tif len(m) > %d {", i))
			add(fmt.Sprintf("\t\t\t_ = %d", i))
			add("\t\t}")
		}
		cleanEnd := add("\t}")

		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("\t_ = %d", i))
		}
		add("}")

		src := strings.Join(lines, "\n") + "\n"
		assertValidGoSource(t, src)
		infos, err := analyzeGoSource([]byte(src))
		require.NoError(t, err)
		require.Len(t, infos, 1)
		require.Len(t, infos[0].ExtractableBlocks, 1)
		blk := infos[0].ExtractableBlocks[0]
		assert.NotEqual(t, constIdxStart, blk.StartLine)
		assert.Equal(t, cleanStart, blk.StartLine)
		assert.Equal(t, cleanEnd, blk.EndLine)
		assert.Equal(t, 2, blk.OuterReads, "must count both x and outerKey read in M{outerKey: x}")
	})
}

func TestComplexityCollector_ExtractableBlocks_JSMultiDeclarators(t *testing.T) {
	t.Run("tracks multi-declarator, multiline, destructured, and multi-statement JS var declarations", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("function processDecls(items: number[], obj: any, flag: boolean): number {")

		// 1. Single-line multi-declarator `var a = 1, b = 2;` where `b` is referenced afterward -> REJECTED
		multiVarStart := add("  if (flag && items.length > 1) {")
		add("    var a = 1, b = 2;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (a + b > %d) {", i))
			add(fmt.Sprintf("      a += %d;", i))
			add("    }")
		}
		add("  }")

		// 2. Call-with-comma + destructuring alias `var c = fn(1, 2), { k, d: aliasLeak } = obj;` -> REJECTED
		destructStart := add("  if (flag && items.length > 2) {")
		add("    var c = Math.max(1, 2), { k, d: aliasLeak } = obj;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (c + k > %d) {", i))
			add(fmt.Sprintf("      c += %d;", i))
			add("    }")
		}
		add("  }")

		// 3. Multiline trailing-comma `var d1 = 1,\n d2 = 2;` where `d2` leaks -> REJECTED
		trailCommaStart := add("  if (flag && items.length > 3) {")
		add("    var d1 = 1,")
		add("        d2 = 2;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (d1 > %d) {", i))
			add(fmt.Sprintf("      d1 += %d;", i))
			add("    }")
		}
		add("  }")

		// 4. Multiline initializer `var e1 = {\n x: 1,\n }, e2 = 2;` where `e2` leaks -> REJECTED
		multiInitStart := add("  if (flag && items.length > 4) {")
		add("    var e1 = {")
		add("      x: 1,")
		add("    }, e2 = 2;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (e1.x > %d) {", i))
			add(fmt.Sprintf("      e1.x += %d;", i))
			add("    }")
		}
		add("  }")

		// 5. Leading-comma continuation `var f1 = 1\n , f2 = 2;` where `f2` leaks -> REJECTED
		leadCommaStart := add("  if (flag && items.length > 5) {")
		add("    var f1 = 1")
		add("      , f2 = 2;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (f1 > %d) {", i))
			add(fmt.Sprintf("      f1 += %d;", i))
			add("    }")
		}
		add("  }")

		// 6. Multiple statements on same line `let g1 = 1; var g2 = 2;` where `g2` leaks -> REJECTED
		multiStmtStart := add("  if (flag && items.length > 6) {")
		add("    let g1 = 1; var g2 = 2;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (g1 > %d) {", i))
			add(fmt.Sprintf("      g1 += %d;", i))
			add("    }")
		}
		add("  }")

		// 7. Ambiguous multiline destructuring `var {\n h1,\n h2,\n } = obj;` -> REJECTED
		ambigStart := add("  if (flag && items.length > 7) {")
		add("    var {")
		add("      h1,")
		add("      h2,")
		add("    } = obj;")
		for i := 0; i < 10; i++ {
			add(fmt.Sprintf("    if (h1 > %d) {", i))
			add(fmt.Sprintf("      h1 += %d;", i))
			add("    }")
		}
		add("  }")

		// 8. Clean block with TS generic initializer, `as const`, non-leaking `var`, and block-scoped multiline `const` -> ACCEPTED
		cleanStart := add("  if (flag && items.length > 8) {")
		add("    const m = new Map<string, number>();")
		add(`    const modes = ["a", "b"] as const`)
		add("    const {")
		add("      localP,")
		add("      localQ,")
		add("    } = obj;")
		add("    var safeA = 1, safeB = 2;")
		for i := 0; i < 9; i++ {
			add(fmt.Sprintf("    if (safeA + safeB > %d) {", i))
			add("      m.set(modes[0], localP + localQ);")
			add("    }")
		}
		cleanEnd := add("  }")

		// Subsequent references to leaked second declarators
		add("  console.log(b, aliasLeak, d2, e2, f2, g2, h2);")
		add("  return items.length;")
		add("}")

		funcs := extractFunctions(lines, "decls.ts", extToSpec[".ts"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.Len(t, funcs[0].ExtractableBlocks, 1)
		blk := funcs[0].ExtractableBlocks[0]
		assert.NotEqual(t, multiVarStart, blk.StartLine)
		assert.NotEqual(t, destructStart, blk.StartLine)
		assert.NotEqual(t, trailCommaStart, blk.StartLine)
		assert.NotEqual(t, multiInitStart, blk.StartLine)
		assert.NotEqual(t, leadCommaStart, blk.StartLine)
		assert.NotEqual(t, multiStmtStart, blk.StartLine)
		assert.NotEqual(t, ambigStart, blk.StartLine)
		assert.Equal(t, cleanStart, blk.StartLine)
		assert.Equal(t, cleanEnd, blk.EndLine)
	})

	t.Run("JS slice fallback rejects multi-declarator const and multiline-init const leaking later declarator", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("function flatMultiConst(x) {")
		badStart1 := add("  if (x > 0) {")
		add("    console.log(x);")
		add("  }")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i+1))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}
		multiConstDecl := add("  const a = 1, sliceLeak = x + 1;")
		for i := 5; i < 8; i++ {
			add(fmt.Sprintf("  if (x > %d) {", i))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}

		badStart2 := add("  if (x > 20) {")
		add("    console.log(x);")
		add("  }")
		for i := 0; i < 3; i++ {
			add(fmt.Sprintf("  if (x > %d) {", 21+i))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}
		add("  const cfg = {")
		add("    v: x,")
		multiInitDeclEnd := add("  }, sliceMultiLeak = x + 2;")
		for i := 5; i < 8; i++ {
			add(fmt.Sprintf("  if (x > %d) {", 21+i))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}

		for i := 0; i < 12; i++ {
			add(fmt.Sprintf("  if (x > %d) {", 100+i))
			add(fmt.Sprintf("    console.log(%d);", i))
			add("  }")
		}
		for i := 0; i < 120; i++ {
			add(fmt.Sprintf("  console.log(%d);", i))
		}
		add("  console.log(sliceLeak, sliceMultiLeak);")
		add("  return x;")
		add("}")

		funcs := extractFunctions(lines, "flat_multi.js", extToSpec[".js"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.NotEmpty(t, funcs[0].ExtractableBlocks)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assert.NotEqual(t, badStart1, blk.StartLine)
			assert.NotEqual(t, badStart2, blk.StartLine)
			assert.Greater(t, blk.StartLine, multiConstDecl, "slice must not include const a = 1, sliceLeak = ...")
			assert.Greater(t, blk.StartLine, multiInitDeclEnd, "slice must not include multiline const ..., sliceMultiLeak = ...")
		}
	})
}

func TestComplexityCollector_ExtractableBlocks_PythonPatternMatchCaptures(t *testing.T) {
	t.Run("rejects blocks whose match/case pattern captures leak to subsequent uses", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("def decode_payloads(payload, items, tag, Point, Color):")

		// Preceding match binds `prev_val` into outer scope for later clean block.
		add("    match payload:")
		add("        case [prev_val]:")
		add("            pass")
		add("        case _:")
		add("            prev_val = 0")

		// 1. Exact blocking scenario: 30..150-line if-block containing match with `case [value]:`
		// and a fallback that raises, while `value` is referenced after the block -> REJECTED.
		ifMatchStart := add("    if len(items) > 0:")
		add("        match payload:")
		add("            case [value]:")
		for i := 0; i < 12; i++ {
			add(fmt.Sprintf("                if value > %d:", i))
			add(fmt.Sprintf("                    print(%d)", i))
		}
		add("            case _:")
		add(`                raise ValueError("unexpected")`)
		add("        print(len(items))")

		// 2. Direct 30..150-line match statement with `case [direct_val]:` + raise fallback -> REJECTED.
		directMatchStart := add("    match payload:")
		add("        case [direct_val]:")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("            if direct_val > %d:", i))
			add(fmt.Sprintf("                print(%d)", i))
		}
		add("        case _:")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("            if len(items) > %d:", i))
			add(fmt.Sprintf("                print(%d)", i))
		}
		add(`            raise ValueError("bad direct")`)

		// 3. Mapping + star + **rest captures -> REJECTED when `extra` leaks.
		mapMatchStart := add("    if len(items) > 1:")
		add("        match payload:")
		add(`            case {"items": [first, *rest], **extra}:`)
		for i := 0; i < 12; i++ {
			add(fmt.Sprintf("                if len(rest) > %d:", i))
			add(fmt.Sprintf("                    print(first, %d)", i))
		}
		add("            case _:")
		add(`                raise ValueError("bad map")`)
		add("        print(len(items))")

		// 4. Class pattern (positional + keyword) + multiline header + guard walrus -> REJECTED.
		clsMatchStart := add("    if len(items) > 2:")
		add("        match payload:")
		add("            case Point(")
		add("                pos_x,")
		add("                y=kw_y,")
		add("            ) if (guard_ok := kw_y > 0):")
		for i := 0; i < 11; i++ {
			add(fmt.Sprintf("                if pos_x > %d:", i))
			add(fmt.Sprintf("                    print(%d)", i))
		}
		add("            case _:")
		add(`                raise ValueError("bad point")`)

		// 5. OR + `as` + open sequence + compact `case[...]:` + inline suite + f-string use -> REJECTED.
		orAsStart := add("    if len(items) > 3:")
		add("        match payload:")
		add("            case [1, or_val] | [2, or_val] as whole:")
		for i := 0; i < 12; i++ {
			add(fmt.Sprintf("                if or_val > %d:", i))
			add(fmt.Sprintf("                    print(%d)", i))
		}
		add("            case open_a, open_b:")
		add("                print(open_a)")
		add("            case _:")
		add(`                raise ValueError("bad or")`)

		inlineStart := add("    if len(items) > 4:")
		add("        match (")
		add("            payload,")
		add("            tag,")
		add("        ):")
		add(`            case([ml_match_val], "ok"): inline_derived = ml_match_val + 1`)
		add("            case _:")
		for i := 0; i < 12; i++ {
			add(fmt.Sprintf("                if len(items) > %d:", i))
			add(fmt.Sprintf("                    print(%d)", i))
		}
		add(`                raise ValueError("bad inline")`)

		// 6. Clean block using non-leaking captures, literals, Color.RED, wildcard `_`, and
		// Point(x=0, y=0) where outer `x` is used later (keyword attr `x=` is NOT a capture).
		add("    x = 1")
		cleanStart := add("    if len(items) > 5:")
		add("        match payload:")
		add("            case Point(x=0, y=0):")
		add("                print(prev_val)")
		add(`            case b"ok" | r"raw" | -1 | 1+2j | Color.RED:`)
		add("                print(len(items))")
		add("            case [local_only, *_]:")
		for i := 0; i < 12; i++ {
			add(fmt.Sprintf("                if local_only > %d:", i))
			add(fmt.Sprintf("                    print(%d)", i))
		}
		add("            case _:")
		add(`                raise ValueError("bad clean")`)
		cleanEnd := add("        print(len(items))")

		// Subsequent references to leaked captures (including f-string interpolation) and outer `x`.
		add("    print(value, direct_val, extra, kw_y, guard_ok, whole, open_b, inline_derived, x)")
		add(`    print(f"{ml_match_val}")`)
		add("    return len(items)")

		funcs := extractFunctions(lines, "matcher.py", extToSpec[".py"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.Len(t, funcs[0].ExtractableBlocks, 1)
		blk := funcs[0].ExtractableBlocks[0]
		assert.NotEqual(t, ifMatchStart, blk.StartLine)
		assert.NotEqual(t, directMatchStart, blk.StartLine)
		assert.NotEqual(t, mapMatchStart, blk.StartLine)
		assert.NotEqual(t, clsMatchStart, blk.StartLine)
		assert.NotEqual(t, orAsStart, blk.StartLine)
		assert.NotEqual(t, inlineStart, blk.StartLine)
		assert.Equal(t, cleanStart, blk.StartLine)
		assert.Equal(t, cleanEnd, blk.EndLine)
		assert.GreaterOrEqual(t, blk.OuterReads, 5, "must count items, payload, prev_val, Point, and Color")
	})

	t.Run("Python slice fallback rejects slice containing match whose capture leaks", func(t *testing.T) {
		var lines []string
		add := func(s string) int {
			lines = append(lines, s)
			return len(lines)
		}
		add("def flat_match_slice(payload, items):")
		badStart := add("    if len(items) > 0:")
		add("        print(items)")
		for i := 0; i < 4; i++ {
			add(fmt.Sprintf("    if len(items) > %d:", i+1))
			add(fmt.Sprintf("        print(%d)", i))
		}
		add("    match payload:")
		add("        case [slice_val]:")
		add("            print(slice_val)")
		add("        case _:")
		matchEnd := add(`            raise ValueError("bad")`)
		for i := 0; i < 16; i++ {
			add(fmt.Sprintf("    if len(items) > %d:", 100+i))
			add(fmt.Sprintf("        print(%d)", i))
		}
		for i := 0; i < 160; i++ {
			add(fmt.Sprintf("    print(%d)", i))
		}
		add("    return slice_val")

		funcs := extractFunctions(lines, "flat_match.py", extToSpec[".py"], defaultMinFunctionLines)
		require.Len(t, funcs, 1)
		require.NotEmpty(t, funcs[0].ExtractableBlocks)
		for _, blk := range funcs[0].ExtractableBlocks {
			assert.Equal(t, "slice", blk.Kind)
			assert.NotEqual(t, badStart, blk.StartLine)
			assert.Greater(t, blk.StartLine, matchEnd, "slice must not include match whose capture slice_val is used later")
		}
	})
}

// pyLeakFixture builds a function whose 70+ line loop contains bind, with
// statements before and after it.
func pyLeakFixture(pre, bind, post string) (lines []string, loopStart int) {
	lines = []string{"def f(xs, flag):"}
	add := func(indent, block string) {
		for _, l := range strings.Split(block, "\n") {
			lines = append(lines, indent+l)
		}
	}
	add("    ", pre)
	loopStart = len(lines) + 1
	add("    ", "for i in xs:")
	add("        ", bind)
	for k := range 35 {
		add("        ", fmt.Sprintf("if i > %d:\n    log(i)", k))
	}
	for range 120 {
		add("    ", "tick()") // keeps the later use out of slice range
	}
	add("    ", post)
	return lines, loopStart
}

func TestComplexityCollector_ExtractableBlocks_PythonBindingLeaks(t *testing.T) {
	tests := []struct{ name, pre, bind, post string }{
		{"soft keyword match", "pass", "match = find(i)", "use(match)"},
		{"non-Python keyword default", "pass", "default = find(i)", "use(default)"},
		{"chained assignment", "pass", "a = b = find(i)", "use(b)"},
		{"semicolon", "pass", "a = 1; b = 2", "use(b)"},
		{"inline if suite", "pass", "if i: b = 2", "use(b)"},
		{"inline else suite", "pass", "if i:\n    pass\nelse: b = 2", "use(b)"},
		{"multiline import", "pass", "from m import (\n    a,\n    c as b,\n)", "use(b)"},
		{"multiline tuple target", "pass", "(a,\n b) = find(i)", "use(b)"},
		{"backslash continuation", "pass", "a = \\\n    b = find(i)", "use(b)"},
		{"nested starred target", "pass", "a, (c, *b) = find(i)", "use(b)"},
		{"with tuple target", "pass", "with find(i) as (a, b):\n    pass", "use(b)"},
		{"parenthesized with", "pass", "with (\n    find(i) as a,\n    find(i) as b,\n):\n    pass", "use(b)"},
		{"annotated generic", "pass", "b: dict[str, int] = {}", "use(b)"},
		{"type alias", "pass", "type b = int", "use(b)"},
		{"unicode name", "pass", "größe = 2", "use(größe)"},
		{"NFKC binding", "pass", "\u212a = find(i)", "use(K)"},
		{"NFKC reference", "pass", "K = find(i)", "use(\u212a)"},
		{"NFKC decomposed accent", "pass", "cafe\u0301 = find(i)", "use(caf\u00e9)"},
		{"NFKC ligature walrus", "pass", "log(f\"{(\ufb01 := find(i))}\")", "use(fi)"},
		{"NFKC f-string reference", "pass", "K = find(i)", "log(f\"{\u212a}\")"},
		{"NFKC match capture", "pass", "match i:\n    case [\u212a]:\n        pass", "use(K)"},
		{"NFKC global", "global \u212a", "K = find(i)", "pass"},
		{"NFKC closure", "def show():\n    return \u212a", "K = find(i)", "show()"},
		{"NFKC keyword lookalike", "pass", "\U0001d422f = find(i)", "use(\U0001d422f)"},
		{"NFKC dynamic scope", "pass", "b = 2", "use(\U0001d425ocals())"},
		{"non-letter identifier start", "pass", "\u2118 = find(i)", "use(\u2118)"},
		{"connector punctuation", "pass", "a\u203fb = find(i)", "use(a\u203fb)"},
		{"keyword prefix before accent", "pass", "if\u00e9 = find(i)", "use(if\u00e9)"},
		{"unicode match capture", "pass", "match i:\n    case [gr\u00f6\u00dfe]:\n        pass", "use(gr\u00f6\u00dfe)"},
		{"guard walrus", "pass", "match i:\n    case [_] if b := find(i):\n        pass", "use(b)"},
		{"subject walrus", "pass", "match b := find(i):\n    case _:\n        pass", "use(b)"},
		{"earlier kwarg is not a binding", "cfg = dict(\n    b=1,\n)", "b = 2", "use(b)"},
		{"use after dedented comment", "pass", "b = 2", "pass\n#\nuse(b)"},
		{"use after hash format spec", "pass", "b = 2", "log(f\"{xs:#x}\")\nuse(b)"},
		{"earlier closure", "def show():\n    return b", "b = 2", "show()"},
		{"earlier lambda", "show = lambda: b", "b = 2", "show()"},
		{"global declared outside", "global b", "b = 2", "pass"},
		{"nested nonlocal rebinding", "b = 0", "def inc():\n    nonlocal b\n    b += 1", "use(b)"},
		{"dynamic scope", "pass", "b = 2", "use(locals())"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, start := pyLeakFixture(tt.pre, tt.bind, tt.post)
			if tt.name == "use after dedented comment" {
				for i, l := range lines {
					if l == "    #" {
						lines[i] = "# dedented"
					}
				}
			}
			_, end := extractDedentBody(lines, 0)
			for _, blk := range extractRegexBlocks(lines, 0, end, ".py") {
				assert.False(t, blk.StartLine <= start && blk.EndLine >= start, "leaking span recommended: %+v", blk)
			}
		})
	}
}

func TestComplexityCollector_ExtractableBlocks_PythonNonLeakingBindings(t *testing.T) {
	tests := []struct{ name, pre, bind, post string }{
		{"block-local name", "pass", "b = 2", "pass"},
		{"kwarg continuation line", "pass", "find(\n    b=1,\n)", "b = 3\nuse(b)"},
		{"comprehension variable", "pass", "find([\n    b\n    for b in i\n])", "b = 3\nuse(b)"},
		{"comparison", "pass", "find(b == 1, b <= 2)", "use(b)"},
		{"lambda default", "pass", "fn = lambda b=1: b", "b = 3\nuse(b)"},
		{"f-string prefix is not a use", "pass", "with find(i) as f:\n    pass", "log(f\"{xs}\")"},
		{"NFKC keeps distinct names apart", "pass", "\u212a = find(i)", "use(k)"},
		{"non-ASCII text in strings", "pass", "K = find(i)", "log(\"\u212a\")"},
		{"closure with its own local", "def show(b):\n    return b", "b = 2", "show(1)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, start := pyLeakFixture(tt.pre, tt.bind, tt.post)
			_, end := extractDedentBody(lines, 0)
			blocks := extractRegexBlocks(lines, 0, end, ".py")
			require.NotEmpty(t, blocks)
			assert.Equal(t, start, blocks[0].StartLine)
			assert.Equal(t, "for", blocks[0].Kind)
			assert.Zero(t, blocks[0].OuterMutations)
		})
	}
}

func TestComplexityCollector_ExtractableBlocks_PythonLoopCarriedBinding(t *testing.T) {
	build := func(head ...string) ([]string, int) {
		lines := append([]string{"def f(xs, flag):", "    for x in xs:"}, head...)
		start := len(lines) + 1
		lines = append(lines, "        if x:", "            prev = x")
		for k := range 20 {
			lines = append(lines, fmt.Sprintf("            if x > %d:", k), "                log(x)")
		}
		for range 120 {
			lines = append(lines, "        tick()")
		}
		return append(lines, "    return None"), start
	}

	lines, start := build("        if flag.seen:", "            use(prev)")
	for _, blk := range extractRegexBlocks(lines, 0, len(lines)-1, ".py") {
		assert.NotEqual(t, start, blk.StartLine, "prev carries into the next iteration")
	}

	lines, start = build("        if flag.seen:", "            use(x)")
	blocks := extractRegexBlocks(lines, 0, len(lines)-1, ".py")
	require.Len(t, blocks, 1)
	assert.Equal(t, start, blocks[0].StartLine)
}

// jsLeakFixture builds a function whose 70+ line loop contains bind, with
// statements before and after it.
func jsLeakFixture(pre, bind, post string) (lines []string, loopStart int) {
	lines = append([]string{"function f(xs, flag) {"}, strings.Split(pre, "\n")...)
	loopStart = len(lines) + 1
	lines = append(lines, "for (const i of xs) {")
	lines = append(lines, strings.Split(bind, "\n")...)
	for k := range 25 {
		lines = append(lines, fmt.Sprintf("if (i > %d) {", k), "log(i);", "}")
	}
	lines = append(lines, "}")
	for range 120 {
		lines = append(lines, "tick();") // keeps the later use out of slice range
	}
	lines = append(lines, strings.Split(post, "\n")...)
	return append(lines, "}"), loopStart
}

func TestComplexityCollector_ExtractableBlocks_JSBindingLeaks(t *testing.T) {
	tests := []struct{ name, pre, bind, post string }{
		{"dollar prefix", "", "var $result = compute();", "consume($result);"},
		{"dollar suffix", "", "var result$ = compute();", "consume(result$);"},
		{"dollar only", "", "var $ = compute();", "$(flag);"},
		{"double dollar infix", "", "var a$$b = compute();", "consume(a$$b);"},
		{"dollar second declarator", "", "var a = 1, $b = 2;", "consume($b);"},
		{"dollar destructured", "", "var { a: $b } = compute();", "consume($b);"},
		{"dollar in template", "", "var $b = 2;", "consume(`v=${$b}`);"},
		{"dollar member access", "", "var $b = compute();", "$b.show();"},
		{"dollar function", "", "function make$b() {\nlog(i);\n}", "make$b();"},
		{"unicode name", "", "var größe = 2;", "consume(größe);"},
		{"unicode destructured", "", "var { ñame } = compute();", "consume(ñame);"},
		{"non-JS keyword", "", "var { match } = compute();", "consume(match);"},
		{"non-JS keyword function", "", "function pass() {\nlog(i);\n}", "pass();"},
		{"spread use", "", "var b = compute();", "consume(...b);"},
		{"multiline function signature", "", "function b(\nx\n) {\nlog(x);\n}", "b(1);"},
		{"generic function", "", "function b<T>(x: T) {\nlog(x);\n}", "b(1);"},
		{"after inline callback", "", "if (xs.some(x => { log(x); })) {\nvar b = 2;\n}", "consume(b);"},
		{"earlier closure", "const show = () => $b;", "var $b = 2;", "show();"},
		{"hoisted function", "b();", "function b() {\nlog(1);\n}", ""},
		{"eval", "", "var b = 2;", "eval(flag);"},
		{"escaped use", "", "var result = compute();", `consume(\u0072esult);`},
		{"escaped use, braced", "", "var result = compute();", `consume(r\u{000065}sult);`},
		{"escaped use in template", "", "var result = compute();", "consume(`v=${\\u0072esult}`);"},
		{"escaped declaration", "", `var \u0072esult = compute();`, "consume(result);"},
		{"escaped function", "", "function mak\\u0065() {\nlog(i);\n}", "make();"},
		{"escaped eval", "", "var b = 2;", `\u0065val(flag);`},
		{"no-break space in declaration", "", "var\u00a0result = compute();", "consume(result);"},
		{"no-break space before use", "", "var result = compute();", "consume(flag,\u00a0result);"},
		{"line separator ends comment", "", "var result = compute();", "// note\u2028consume(result);"},
		{"continued string", "", "var result = compute();", "log('a \\\nb', result, 'c');"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, start := jsLeakFixture(tt.pre, tt.bind, tt.post)
			for _, blk := range extractRegexBlocks(lines, 0, len(lines)-1, ".ts") {
				assert.False(t, blk.StartLine <= start && blk.EndLine >= start, "leaking span recommended: %+v", blk)
			}
		})
	}

	t.Run("use on the closing line", func(t *testing.T) {
		lines, start := jsLeakFixture("", "var $b = 2;", "")
		lines[len(lines)-1] = "consume($b); }"
		for _, blk := range extractRegexBlocks(lines, 0, len(lines)-1, ".js") {
			assert.NotEqual(t, start, blk.StartLine)
		}
	})
}

func TestComplexityCollector_ExtractableBlocks_JSNonLeakingBindings(t *testing.T) {
	tests := []struct {
		name, pre, bind, post string
		muts                  int
	}{
		{"block-local dollar name", "", "var $b = 2;", "", 0},
		{"dollar name is not its suffix", "", "var $b = 2;", "consume(b, b$, $b$);", 0},
		{"plain name is not a dollar name", "", "var b = 2;", "consume($b);", 0},
		{"member of the same name", "", "var $b = 2;", "consume(flag.$b);", 0},
		{"lexical shadow", "", "const $b = 2;", "consume($b);", 0},
		{"escapes in literals", "", "var b = 2;", "log('\\u0062', \"\\n\", `\\u0062`, /\\bb\\//); // \\u0062", 0},
		{"dollar outer mutations", "let $a = 0; let b$ = [];", "$a++;\nb$.push(i);", "consume($a, b$);", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, start := jsLeakFixture(tt.pre, tt.bind, tt.post)
			blocks := extractRegexBlocks(lines, 0, len(lines)-1, ".js")
			require.NotEmpty(t, blocks)
			assert.Equal(t, start, blocks[0].StartLine)
			assert.Equal(t, "for", blocks[0].Kind)
			assert.Equal(t, tt.muts, blocks[0].OuterMutations)
		})
	}
}

func TestComplexityCollector_ExtractableBlocks_JSSliceTopLevelDecls(t *testing.T) {
	for _, tt := range []struct{ decl, use string }{
		{"const $b = 2;", "consume($b);"},
		{"class $B {}", "consume(new $B());"},
		{"enum B { X }", "consume(B.X);"},
		{"type B = string;", "consume(flag as B);"},
		{"using $b = open();", "consume($b);"},
		{"await using $b = open();", "consume($b);"},
	} {
		t.Run(tt.decl, func(t *testing.T) {
			lines := []string{"function f(xs, flag) {"}
			branches := func(n int) {
				for k := range n {
					lines = append(lines, fmt.Sprintf("if (flag > %d) {", k), "log(flag);", "}")
				}
			}
			branches(5)
			lines = append(lines, tt.decl)
			declLine := len(lines)
			branches(60)
			lines = append(lines, tt.use, "}")
			blocks := extractRegexBlocks(lines, 0, len(lines)-1, ".ts")
			require.NotEmpty(t, blocks)
			for _, blk := range blocks {
				assert.False(t, blk.StartLine <= declLine && blk.EndLine >= declLine, "leaking slice recommended: %+v", blk)
			}
		})
	}
}
