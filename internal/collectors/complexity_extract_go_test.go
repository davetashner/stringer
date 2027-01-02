// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
