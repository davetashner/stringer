// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	monolithicMinLines   = 180
	monolithicMinScore   = 60.0
	extractBlockMinLines = 30
	extractBlockMaxLines = 150
	maxExtractableBlocks = 3
)

// ExtractableBlock describes a contiguous, bounded (30..150 line) control-flow
// block within a monolithic function that can be extracted into a helper with
// minimal outer-scope mutation and coupling.
type ExtractableBlock struct {
	StartLine, EndLine, Lines            int
	Kind                                 string
	Branches, OuterMutations, OuterReads int
	EarlyExits                           int
}

func isMonolithicFunction(lines int, score float64) bool {
	return lines >= monolithicMinLines || score >= monolithicMinScore
}

func couplingPenalty(b ExtractableBlock) int {
	return b.OuterMutations*3 + b.EarlyExits*2 + max(0, b.OuterReads-3)
}

func selectExtractableBlocks(candidates []ExtractableBlock) []ExtractableBlock {
	valid := slices.DeleteFunc(slices.Clone(candidates), func(b ExtractableBlock) bool {
		return b.Lines < extractBlockMinLines || b.Lines > extractBlockMaxLines ||
			b.Branches < 1 || b.StartLine <= 0 || b.EndLine < b.StartLine
	})
	sort.Slice(valid, func(i, j int) bool {
		a, b := valid[i], valid[j]
		return cmp.Or(
			cmp.Compare(couplingPenalty(a), couplingPenalty(b)),
			cmp.Compare(a.OuterMutations, b.OuterMutations),
			cmp.Compare(a.EarlyExits, b.EarlyExits),
			cmp.Compare(b.Branches, a.Branches),
			cmp.Compare(b.Lines, a.Lines),
			cmp.Compare(a.StartLine, b.StartLine),
			cmp.Compare(a.EndLine, b.EndLine),
		) < 0
	})
	var selected []ExtractableBlock
	for _, c := range valid {
		if slices.ContainsFunc(selected, func(e ExtractableBlock) bool { return c.StartLine <= e.EndLine && e.StartLine <= c.EndLine }) {
			continue
		}
		selected = append(selected, c)
		if len(selected) == maxExtractableBlocks {
			break
		}
	}
	return selected
}

func formatExtractableHints(blocks []ExtractableBlock) string {
	if len(blocks) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nEXTRACTABLE_SLICES: bounded refactor candidates (<=150 lines each; add characterization tests before extracting a single <=150-line helper rather than rewriting the whole function):")
	for _, blk := range blocks {
		fmt.Fprintf(&b, "\n- lines %d..%d (%d lines, %s, %d %s, %d %s)",
			blk.StartLine, blk.EndLine, blk.Lines, blk.Kind,
			blk.Branches, pluralBr[blk.Branches == 1],
			blk.OuterMutations, pluralMut[blk.OuterMutations == 1])
	}
	return b.String()
}

// --- Go AST extraction ---

const (
	declVar uint8 = 1 << iota
	declValue
	declInBlock
	declLocalType
	declLocalTypedVar
	declLocalConst
)

type goExtractCtx struct {
	fset         *token.FileSet
	ptrMethods   map[string]bool
	gotos        map[string][]token.Pos
	mlComments   [][2]int
	runtimeNames map[string]bool
	runtimeDot   bool
}

type goCoupling struct {
	branches, mutations, reads, earlyExits int
	sticky, escaping                       bool
}

func goPhysicalLine(fset *token.FileSet, pos token.Pos) int { return fset.PositionFor(pos, false).Line }
func (g *goExtractCtx) ln(pos token.Pos) int                { return goPhysicalLine(g.fset, pos) }

func extractGoBlocks(fset *token.FileSet, fn *ast.FuncDecl, file *ast.File) []ExtractableBlock {
	if fn.Body == nil || len(fn.Body.List) == 0 {
		return nil
	}
	rtNames, rtDot := goRuntimeImports(file)
	g := &goExtractCtx{
		fset: fset, ptrMethods: goFilePtrMethods(file), gotos: map[string][]token.Pos{},
		runtimeNames: rtNames, runtimeDot: rtDot,
		mlComments: goMultilineComments(fset, file, goPhysicalLine(fset, fn.Body.Lbrace), goPhysicalLine(fset, fn.Body.Rbrace)),
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if _, isFL := n.(*ast.FuncLit); isFL || n == nil {
			return false
		}
		if bs, ok := n.(*ast.BranchStmt); ok && bs.Tok == token.GOTO && bs.Label != nil {
			g.gotos[bs.Label.Name] = append(g.gotos[bs.Label.Name], bs.Pos())
		}
		return true
	})
	outer := map[string]uint8{}
	addFields(outer, fn.Recv)
	if fn.Type != nil {
		addFields(outer, fn.Type.Params)
		addFields(outer, fn.Type.Results)
	}
	mustTerm := fn.Type != nil && fn.Type.Results != nil && len(fn.Type.Results.List) > 0
	if sel := selectExtractableBlocks(g.collectCands(fn.Body.List, outer, 0, g.ln(fn.Body.Lbrace), g.ln(fn.Body.Rbrace), mustTerm)); len(sel) > 0 {
		return sel
	}
	return selectExtractableBlocks(g.collectSlices(fn.Body, outer, mustTerm))
}

func goMultilineComments(fset *token.FileSet, file *ast.File, fnStart, fnEnd int) [][2]int {
	var out [][2]int
	if file == nil {
		return nil
	}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if cs, ce := goPhysicalLine(fset, c.Pos()), goPhysicalLine(fset, c.End()); cs < ce && ce >= fnStart && cs <= fnEnd {
				out = append(out, [2]int{cs, ce})
			}
		}
	}
	return out
}

func (g *goExtractCtx) straddlesComment(sL, eL int) bool {
	return slices.ContainsFunc(g.mlComments, func(c [2]int) bool {
		return (c[0] < sL && sL <= c[1]) || (c[0] <= eL && eL < c[1])
	})
}

func goRuntimeImports(file *ast.File) (map[string]bool, bool) {
	names, dot := map[string]bool{}, false
	if file == nil {
		return names, false
	}
	for _, imp := range file.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p != "runtime" {
			continue
		}
		switch {
		case imp.Name == nil:
			names["runtime"] = true
		case imp.Name.Name == ".":
			dot = true
		case imp.Name.Name != "_":
			names[imp.Name.Name] = true
		}
	}
	return names, dot
}

func goFilePtrMethods(file *ast.File) map[string]bool {
	out := map[string]bool{}
	if file == nil {
		return out
	}
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil && len(fd.Recv.List) > 0 && fd.Name != nil {
			if _, isPtr := unwrapParens(fd.Recv.List[0].Type).(*ast.StarExpr); isPtr {
				out[fd.Name.Name] = true
			}
		}
	}
	return out
}

func addFields(s map[string]uint8, fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		val := uint8(0)
		if !isGoRefExpr(f.Type) {
			val = declValue
		}
		for _, id := range f.Names {
			if id.Name != "_" {
				s[id.Name] = declVar | declInBlock | val
			}
		}
	}
}

func goChildScope(s map[string]uint8, init ast.Stmt) map[string]uint8 {
	cp := make(map[string]uint8, len(s))
	for k, v := range s {
		cp[k] = v &^ declInBlock
	}
	recordGoDecl(cp, init)
	return cp
}

func recordGoDecl(s map[string]uint8, stmt ast.Stmt) {
	if stmt == nil {
		return
	}
	switch st := unwrapLabel(stmt).(type) {
	case *ast.AssignStmt:
		if st.Tok == token.DEFINE {
			recordDefineDecl(s, st.Lhs, st.Rhs)
		}
	case *ast.DeclStmt:
		if gd, ok := st.Decl.(*ast.GenDecl); ok {
			recordGenDeclSpecs(s, gd)
		}
	}
}

func recordDefineDecl(s map[string]uint8, lhs, rhs []ast.Expr) {
	for i, expr := range lhs {
		if id, ok := expr.(*ast.Ident); ok && id.Name != "_" && s[id.Name]&declInBlock == 0 {
			r := pickExpr(rhs, i, len(lhs))
			s[id.Name] = declFlags(r, r, token.VAR, s)
		}
	}
}

func recordGenDeclSpecs(s map[string]uint8, gd *ast.GenDecl) {
	for _, spec := range gd.Specs {
		if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil && ts.Name.Name != "_" {
			s[ts.Name.Name] = declLocalType | declInBlock
		} else if sp, ok := spec.(*ast.ValueSpec); ok {
			recordValueSpec(s, gd.Tok, sp)
		}
	}
}

func recordValueSpec(s map[string]uint8, tok token.Token, sp *ast.ValueSpec) {
	for i, id := range sp.Names {
		if id.Name != "_" {
			s[id.Name] = declFlags(sp.Type, pickExpr(sp.Values, i, len(sp.Names)), tok, s)
		}
	}
}

func declFlags(typ, val ast.Expr, tok token.Token, scope map[string]uint8) uint8 {
	ve := typ
	if ve == nil {
		ve = val
	}
	f := declVar | declInBlock
	if tok == token.CONST {
		f |= declLocalConst
	} else if !isGoRefExpr(ve) {
		f |= declValue
	}
	if exprUsesLocalType(typ, scope) || exprUsesLocalType(val, scope) {
		f |= declLocalTypedVar
	}
	return f
}

func exprUsesLocalType(expr ast.Expr, scope map[string]uint8) bool {
	found := false
	if expr == nil {
		return false
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.SelectorExpr:
			found = exprUsesLocalType(x.X, scope)
			return false
		case *ast.KeyValueExpr:
			found = exprUsesLocalType(x.Value, scope)
			return false
		case *ast.Ident:
			found = scope[x.Name]&(declLocalType|declLocalTypedVar) != 0
			return !found
		}
		return true
	})
	return found
}

func pickExpr(xs []ast.Expr, i, n int) ast.Expr {
	if n == len(xs) {
		return xs[i]
	}
	if len(xs) > 0 {
		return xs[0]
	}
	return nil
}

func isGoRefExpr(expr ast.Expr) bool {
	switch e := unwrapParens(expr).(type) {
	case nil, *ast.StarExpr, *ast.FuncType, *ast.InterfaceType, *ast.ChanType, *ast.MapType, *ast.FuncLit, *ast.BasicLit:
		return true
	case *ast.Ident:
		return e.Name == "error" || e.Name == "any"
	case *ast.UnaryExpr:
		return e.Op == token.AND
	case *ast.SelectorExpr:
		return goRootIdent(e.X) == "context"
	case *ast.CallExpr:
		return isGoRefCall(e)
	}
	return false
}

func isGoRefCall(e *ast.CallExpr) bool {
	if id, ok := unwrapParens(e.Fun).(*ast.Ident); ok {
		return id.Name == "new" || (id.Name == "make" && len(e.Args) > 0 && isGoRefExpr(e.Args[0]))
	}
	if sel, ok := unwrapParens(e.Fun).(*ast.SelectorExpr); ok {
		return goRootIdent(sel.X) == "context"
	}
	return false
}

func (g *goExtractCtx) collectCands(stmts []ast.Stmt, outer map[string]uint8, depth, prev, nxt int, mustTerm bool) []ExtractableBlock {
	var out []ExtractableBlock
	vis := maps.Clone(outer)
	for i, stmt := range stmts {
		sp, sn := prev, nxt
		if i > 0 {
			sp = g.ln(stmts[i-1].End())
		}
		if i+1 < len(stmts) {
			sn = g.ln(stmts[i+1].Pos())
		}
		for ls, ok := stmt.(*ast.LabeledStmt); ok; ls, ok = stmt.(*ast.LabeledStmt) {
			sp, stmt = max(sp, g.ln(ls.Colon)), ls.Stmt
		}
		out = append(out, g.evalGoStmt(stmt, vis, depth, sp, sn, mustTerm && i == len(stmts)-1)...)
		recordGoDecl(vis, stmt)
	}
	return out
}

func (g *goExtractCtx) evalGoStmt(stmt ast.Stmt, outer map[string]uint8, depth, prev, nxt int, mustTerm bool) []ExtractableBlock {
	switch s := stmt.(type) {
	case *ast.IfStmt:
		if !mustTerm {
			if blk, ok := g.tryBlock(s, "if", s.Pos(), s.End(), prev, nxt, outer, false); ok {
				return []ExtractableBlock{blk}
			}
		}
		return g.evalGoIfBranches(s, outer, depth, mustTerm && s.Else != nil)
	case *ast.ForStmt:
		return g.evalGoLoop(s, s.Body, goChildScope(outer, s.Init), outer, depth, prev, nxt, mustTerm)
	case *ast.RangeStmt:
		return g.evalGoLoop(s, s.Body, rangeScope(outer, s), outer, depth, prev, nxt, mustTerm)
	case *ast.SwitchStmt:
		return g.evalGoSwitch(s, "switch", s.Body, goChildScope(outer, s.Init), outer, depth, prev, nxt, mustTerm)
	case *ast.TypeSwitchStmt:
		return g.evalGoSwitch(s, "switch", s.Body, goChildScope(outer, s.Init), outer, depth, prev, nxt, mustTerm)
	case *ast.SelectStmt:
		return g.evalGoSwitch(s, "select", s.Body, outer, outer, depth, prev, nxt, mustTerm)
	case *ast.BlockStmt:
		if depth < 2 {
			return g.collectCands(s.List, goChildScope(outer, nil), depth+1, g.ln(s.Lbrace), g.ln(s.Rbrace), mustTerm)
		}
	}
	return nil
}

func rangeScope(outer map[string]uint8, s *ast.RangeStmt) map[string]uint8 {
	in := goChildScope(outer, nil)
	if s.Tok != token.DEFINE {
		return in
	}
	lt := uint8(0)
	if exprUsesLocalType(s.X, outer) {
		lt = declLocalTypedVar
	}
	for idx, ex := range []ast.Expr{s.Key, s.Value} {
		if id, ok := ex.(*ast.Ident); ok && id.Name != "_" {
			in[id.Name] = declVar | declInBlock | lt | uint8(idx)*declValue
		}
	}
	return in
}

func (g *goExtractCtx) evalGoLoop(loop ast.Stmt, body *ast.BlockStmt, in, outer map[string]uint8, depth, prev, nxt int, mustTerm bool) []ExtractableBlock {
	if !mustTerm {
		if blk, ok := g.tryBlock(loop, "for", loop.Pos(), loop.End(), prev, nxt, outer, false); ok {
			return []ExtractableBlock{blk}
		}
	}
	if depth < 2 && body != nil && g.ln(loop.End())-g.ln(loop.Pos())+1 >= extractBlockMinLines {
		return g.collectCands(body.List, goChildScope(in, nil), depth+1, g.ln(body.Lbrace), g.ln(body.Rbrace), false)
	}
	return nil
}

func (g *goExtractCtx) evalGoIfBranches(s *ast.IfStmt, outer map[string]uint8, depth int, mustTerm bool) []ExtractableBlock {
	if g.ln(s.End())-g.ln(s.Pos())+1 < extractBlockMinLines {
		return nil
	}
	var out []ExtractableBlock
	for cur, co := ast.Stmt(s), outer; cur != nil; {
		var list []ast.Stmt
		var lb, rb token.Pos
		if br, ok := cur.(*ast.IfStmt); ok {
			co, list, lb, rb, cur = goChildScope(co, br.Init), br.Body.List, br.Body.Lbrace, br.Body.Rbrace, br.Else
		} else if blk, ok := cur.(*ast.BlockStmt); ok {
			list, lb, rb, cur = blk.List, blk.Lbrace, blk.Rbrace, nil
		} else {
			break
		}
		out = append(out, g.evalGoBranchBody(list, lb, rb, goChildScope(co, nil), depth, mustTerm)...)
	}
	return out
}

func (g *goExtractCtx) evalGoBranchBody(list []ast.Stmt, lb, rb token.Pos, sc map[string]uint8, depth int, mustTerm bool) []ExtractableBlock {
	if len(list) == 0 {
		return nil
	}
	prev, nxt := g.ln(lb), g.ln(rb)
	var sub []ExtractableBlock
	if depth < 2 {
		sub = g.collectCands(list, sc, depth+1, prev, nxt, mustTerm)
	}
	sL, eL := g.ln(list[0].Pos()), g.ln(list[len(list)-1].End())
	if !mustTerm && !slices.ContainsFunc(sub, func(b ExtractableBlock) bool { return b.StartLine == sL && b.EndLine == eL }) {
		if blk, ok := g.tryBlock(&ast.BlockStmt{List: list}, "slice", list[0].Pos(), list[len(list)-1].End(), prev, nxt, sc, false); ok {
			sub = append(sub, blk)
		}
	}
	return sub
}

func (g *goExtractCtx) evalGoSwitch(sw ast.Stmt, kind string, body *ast.BlockStmt, caseOuter, outer map[string]uint8, depth, prev, nxt int, mustTerm bool) []ExtractableBlock {
	var out []ExtractableBlock
	if !mustTerm {
		if blk, ok := g.tryBlock(sw, kind, sw.Pos(), sw.End(), prev, nxt, outer, false); ok {
			out = append(out, blk)
		}
	}
	if body == nil {
		return out
	}
	for i, stmt := range body.List {
		nl := g.ln(body.Rbrace)
		if i+1 < len(body.List) {
			nl = g.ln(body.List[i+1].Pos())
		}
		out = append(out, g.evalCaseArm(sw, stmt, caseOuter, outer, nl, depth, mustTerm)...)
	}
	return out
}

func (g *goExtractCtx) evalCaseArm(sw, stmt ast.Stmt, caseOuter, outer map[string]uint8, nl, depth int, mustTerm bool) []ExtractableBlock {
	colon, stmts, sc, ck := caseArmParts(sw, stmt, caseOuter, outer)
	if len(stmts) == 0 {
		return nil
	}
	cL, last := g.ln(colon), stmts[len(stmts)-1]
	if bs, ok := unwrapLabel(last).(*ast.BranchStmt); ok && bs.Tok == token.FALLTHROUGH {
		if depth < 2 && len(stmts) > 1 {
			return g.collectCands(stmts[:len(stmts)-1], sc, depth+1, cL, g.ln(last.Pos()), false)
		}
		return nil
	}
	if bs, ok := last.(*ast.BranchStmt); ok && bs.Tok == token.BREAK && bs.Label == nil {
		nl, stmts = g.ln(bs.Pos()), stmts[:len(stmts)-1]
	}
	if len(stmts) == 0 {
		return nil
	}
	if !mustTerm {
		if blk, ok := g.tryBlock(&ast.BlockStmt{List: stmts}, ck, stmts[0].Pos(), stmts[len(stmts)-1].End(), cL, nl, sc, true); ok {
			return []ExtractableBlock{blk}
		}
	}
	if depth < 2 {
		return g.collectCands(stmts, sc, depth+1, cL, nl, mustTerm)
	}
	return nil
}

func caseArmParts(sw, stmt ast.Stmt, caseOuter, outer map[string]uint8) (token.Pos, []ast.Stmt, map[string]uint8, string) {
	if cc, ok := stmt.(*ast.CommClause); ok {
		return cc.Colon, cc.Body, goChildScope(outer, cc.Comm), "select-case"
	}
	cc, ok := stmt.(*ast.CaseClause)
	if !ok {
		return 0, nil, nil, ""
	}
	sc := goChildScope(caseOuter, nil)
	if ts, ok := sw.(*ast.TypeSwitchStmt); ok {
		recordGoDecl(sc, ts.Assign)
		if len(cc.List) == 1 && exprUsesLocalType(cc.List[0], sc) {
			markTypeSwitchLocalVar(sc, ts.Assign)
		}
	}
	return cc.Colon, cc.Body, sc, "switch-case"
}

func markTypeSwitchLocalVar(sc map[string]uint8, assign ast.Stmt) {
	as, ok := assign.(*ast.AssignStmt)
	if !ok || len(as.Lhs) == 0 {
		return
	}
	if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
		sc[id.Name] |= declLocalTypedVar
	}
}

func (g *goExtractCtx) tryBlock(node ast.Node, kind string, pos, end token.Pos, prev, nxt int, outer map[string]uint8, sameBlock bool) (ExtractableBlock, bool) {
	sL, eL := g.ln(pos), g.ln(end)
	if span := eL - sL + 1; span >= extractBlockMinLines && span <= extractBlockMaxLines && sL > prev && eL < nxt && !g.straddlesComment(sL, eL) {
		if res := g.measure(node, pos, end, outer, sameBlock); !res.escaping && !res.sticky {
			return ExtractableBlock{sL, eL, span, kind, res.branches, res.mutations, res.reads, res.earlyExits}, true
		}
	}
	return ExtractableBlock{}, false
}

func (g *goExtractCtx) collectSlices(body *ast.BlockStmt, outer map[string]uint8, mustTerm bool) []ExtractableBlock {
	stmts, lbrace, rbrace, prefix, scanned := body.List, g.ln(body.Lbrace), g.ln(body.Rbrace), maps.Clone(outer), 0
	var out []ExtractableBlock
	for i := 0; i < len(stmts); i++ {
		if !isGoCtrl(unwrapLabel(stmts[i])) {
			continue
		}
		for ; scanned < i; scanned++ {
			recordGoDecl(prefix, stmts[scanned])
		}
		prev := lbrace
		if i > 0 {
			prev = g.ln(stmts[i-1].End())
		}
		if sL := g.ln(stmts[i].Pos()); sL > prev {
			if bestJ, res := g.extendSlice(stmts, i, sL, rbrace, prefix, mustTerm); bestJ >= i && res.branches >= 2 {
				eL := g.ln(stmts[bestJ].End())
				out, i = append(out, ExtractableBlock{sL, eL, eL - sL + 1, "slice", res.branches, res.mutations, res.reads, res.earlyExits}), bestJ
			}
		}
	}
	return out
}

func (g *goExtractCtx) extendSlice(stmts []ast.Stmt, i, sL, rbrace int, prefix map[string]uint8, mustTerm bool) (int, goCoupling) {
	bestJ, bestRes := -1, goCoupling{}
	for j := i; j < len(stmts); j++ {
		if mustTerm && j == len(stmts)-1 {
			break
		}
		eL, nl := g.ln(stmts[j].End()), rbrace
		if j+1 < len(stmts) {
			nl = g.ln(stmts[j+1].Pos())
		}
		span := eL - sL + 1
		if span > extractBlockMaxLines || (span < extractBlockMinLines && g.measure(stmts[j], stmts[j].Pos(), stmts[j].End(), prefix, true).sticky) {
			break
		}
		if span < extractBlockMinLines || eL >= nl || g.straddlesComment(sL, eL) {
			continue
		}
		res := g.measure(&ast.BlockStmt{List: stmts[i : j+1]}, stmts[i].Pos(), stmts[j].End(), prefix, true)
		if res.sticky {
			break
		}
		if res.escaping || g.sliceEscapes(stmts, i, j, prefix) {
			continue
		}
		bestJ, bestRes = j, res
		if span >= 80 {
			break
		}
	}
	return bestJ, bestRes
}

func (g *goExtractCtx) sliceEscapes(stmts []ast.Stmt, start, end int, prefix map[string]uint8) bool {
	if end+1 >= len(stmts) {
		return false
	}
	tmp := map[string]uint8{}
	for _, s := range stmts[start : end+1] {
		recordGoDecl(tmp, s)
	}
	for k, f := range prefix {
		if f&declInBlock != 0 {
			delete(tmp, k)
		}
	}
	if len(tmp) == 0 {
		return false
	}
	res := g.measure(&ast.BlockStmt{List: stmts[end+1:]}, stmts[end+1].Pos(), stmts[len(stmts)-1].End(), tmp, true)
	return res.mutations > 0 || res.reads > 0 || res.sticky
}

type goWalkState struct {
	ctx               *goExtractCtx
	outer             map[string]uint8
	labels, mut, read map[string]bool
	res               *goCoupling
}

func (g *goExtractCtx) measure(node ast.Node, pos, end token.Pos, outer map[string]uint8, sameBlock bool) goCoupling {
	labels := map[string]bool{}
	ast.Inspect(node, func(n ast.Node) bool {
		if _, isFL := n.(*ast.FuncLit); isFL || n == nil {
			return false
		}
		if ls, ok := n.(*ast.LabeledStmt); ok && ls.Label != nil {
			labels[ls.Label.Name] = true
		}
		return true
	})
	res := goCoupling{}
	for lbl := range labels {
		if slices.ContainsFunc(g.gotos[lbl], func(p token.Pos) bool { return p < pos || p >= end }) {
			res.escaping = true
		}
	}
	w := &goWalkState{ctx: g, outer: outer, labels: labels, mut: map[string]bool{}, read: map[string]bool{}, res: &res}
	if bs, ok := node.(*ast.BlockStmt); ok {
		w.walkStmts(bs.List, map[string]bool{}, sameBlock, 0, 0, false)
	} else if st, ok := node.(ast.Stmt); ok {
		w.walkStmt(st, map[string]bool{}, sameBlock, 0, 0, false)
	}
	res.mutations, res.reads = len(w.mut), len(w.read)
	return res
}

func (w *goWalkState) walkStmts(stmts []ast.Stmt, local map[string]bool, sameBlock bool, loopD, swD int, inFL bool) {
	for _, s := range stmts {
		w.walkStmt(s, local, sameBlock, loopD, swD, inFL)
	}
}

func (w *goWalkState) walkStmt(stmt ast.Stmt, local map[string]bool, sameBlock bool, loopD, swD int, inFL bool) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.LabeledStmt:
		w.walkStmt(s.Stmt, local, sameBlock, loopD, swD, inFL)
	case *ast.BlockStmt:
		w.walkStmts(s.List, maps.Clone(local), false, loopD, swD, inFL)
	case *ast.IfStmt:
		w.res.branches++
		cl := maps.Clone(local)
		w.walkStmt(s.Init, cl, false, loopD, swD, inFL)
		w.walkExpr(s.Cond, cl, inFL, false)
		w.walkStmts(s.Body.List, maps.Clone(cl), false, loopD, swD, inFL)
		w.walkStmt(s.Else, cl, false, loopD, swD, inFL)
	case *ast.ForStmt:
		w.res.branches++
		cl := maps.Clone(local)
		w.walkStmt(s.Init, cl, false, loopD+1, swD, inFL)
		w.walkExpr(s.Cond, cl, inFL, false)
		w.walkStmt(s.Post, cl, false, loopD+1, swD, inFL)
		w.walkStmts(s.Body.List, maps.Clone(cl), false, loopD+1, swD, inFL)
	case *ast.RangeStmt:
		w.walkRange(s, local, loopD, swD, inFL)
	case *ast.SwitchStmt:
		cl := maps.Clone(local)
		w.walkStmt(s.Init, cl, false, loopD, swD+1, inFL)
		w.walkExpr(s.Tag, cl, inFL, false)
		w.walkStmts(s.Body.List, cl, false, loopD, swD+1, inFL)
	case *ast.TypeSwitchStmt:
		cl := maps.Clone(local)
		w.walkStmt(s.Init, cl, false, loopD, swD+1, inFL)
		w.walkStmt(s.Assign, cl, false, loopD, swD+1, inFL)
		w.walkStmts(s.Body.List, cl, false, loopD, swD+1, inFL)
	case *ast.SelectStmt:
		w.walkStmts(s.Body.List, maps.Clone(local), false, loopD, swD+1, inFL)
	case *ast.CaseClause:
		if s.List != nil {
			w.res.branches++
		}
		for _, e := range s.List {
			w.walkExpr(e, local, inFL, false)
		}
		w.walkStmts(s.Body, maps.Clone(local), false, loopD, swD, inFL)
	case *ast.CommClause:
		if s.Comm != nil {
			w.res.branches++
		}
		cl := maps.Clone(local)
		w.walkStmt(s.Comm, cl, false, loopD, swD, inFL)
		w.walkStmts(s.Body, cl, false, loopD, swD, inFL)
	default:
		w.walkSimpleStmt(stmt, local, sameBlock, loopD, swD, inFL)
	}
}

func (w *goWalkState) walkRange(s *ast.RangeStmt, local map[string]bool, loopD, swD int, inFL bool) {
	w.res.branches++
	w.walkExpr(s.X, local, inFL, false)
	cl := maps.Clone(local)
	if s.Tok == token.DEFINE {
		w.bindDefine([]ast.Expr{s.Key, s.Value}, cl, false)
	} else {
		w.walkAssignLHS(s.Key, cl, inFL, false)
		w.walkAssignLHS(s.Value, cl, inFL, false)
	}
	w.walkStmts(s.Body.List, maps.Clone(cl), false, loopD+1, swD, inFL)
}

func (w *goWalkState) walkSimpleStmt(stmt ast.Stmt, local map[string]bool, sameBlock bool, loopD, swD int, inFL bool) {
	switch s := stmt.(type) {
	case *ast.AssignStmt:
		w.walkAssignStmt(s, local, sameBlock, inFL)
	case *ast.DeclStmt:
		w.walkGenDecl(s.Decl, local, inFL)
	case *ast.ExprStmt:
		w.walkExpr(s.X, local, inFL, false)
	case *ast.IncDecStmt:
		w.walkAssignLHS(s.X, local, inFL, true)
	case *ast.SendStmt:
		w.markMut(s.Chan, local)
		w.walkExpr(s.Chan, local, inFL, false)
		w.walkExpr(s.Value, local, inFL, false)
	case *ast.ReturnStmt:
		w.walkReturnStmt(s, local, inFL)
	case *ast.DeferStmt:
		w.walkExpr(s.Call, local, inFL, false)
		w.res.sticky = w.res.sticky || !inFL
	case *ast.GoStmt:
		w.walkExpr(s.Call, local, inFL, false)
	case *ast.BranchStmt:
		if !inFL && goBranchEscapes(s, w.labels, loopD, swD) {
			w.res.escaping, w.res.earlyExits = true, w.res.earlyExits+1
		}
	}
}

func (w *goWalkState) walkAssignStmt(s *ast.AssignStmt, local map[string]bool, sameBlock, inFL bool) {
	for _, e := range s.Rhs {
		w.walkExpr(e, local, inFL, false)
	}
	if s.Tok == token.DEFINE {
		w.bindDefine(s.Lhs, local, sameBlock)
		return
	}
	for _, lhs := range s.Lhs {
		w.walkAssignLHS(lhs, local, inFL, s.Tok != token.ASSIGN)
	}
}

func (w *goWalkState) walkReturnStmt(s *ast.ReturnStmt, local map[string]bool, inFL bool) {
	for _, e := range s.Results {
		w.walkExpr(e, local, inFL, false)
	}
	if !inFL {
		w.res.sticky, w.res.earlyExits = true, w.res.earlyExits+1
	}
}

func (w *goWalkState) walkAssignLHS(lhs ast.Expr, local map[string]bool, inFL, alsoRead bool) {
	if lhs == nil {
		return
	}
	w.markMut(lhs, local)
	if _, isIdent := unwrapParens(lhs).(*ast.Ident); !isIdent || alsoRead {
		w.walkExpr(lhs, local, inFL, false)
	}
}

func (w *goWalkState) bindDefine(exprs []ast.Expr, local map[string]bool, sameBlock bool) {
	for _, e := range exprs {
		id, ok := e.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		if sameBlock && w.outer[id.Name]&declInBlock != 0 && !local[id.Name] {
			w.mut[id.Name] = true
			w.res.sticky = w.res.sticky || w.outer[id.Name]&declLocalTypedVar != 0
		} else {
			local[id.Name] = true
		}
	}
}

func (w *goWalkState) walkGenDecl(d ast.Decl, local map[string]bool, inFL bool) {
	gd, ok := d.(*ast.GenDecl)
	if !ok {
		return
	}
	for _, spec := range gd.Specs {
		if ts, ok := spec.(*ast.TypeSpec); ok {
			w.walkExpr(ts.Type, local, inFL, false)
			if ts.Name != nil && ts.Name.Name != "_" {
				local[ts.Name.Name] = true
			}
		} else if sp, ok := spec.(*ast.ValueSpec); ok {
			w.walkValueSpec(sp, gd.Tok == token.CONST, local, inFL)
		}
	}
}

func (w *goWalkState) walkValueSpec(sp *ast.ValueSpec, isConst bool, local map[string]bool, inFL bool) {
	w.walkExpr(sp.Type, local, inFL, false)
	for _, v := range sp.Values {
		w.walkExpr(v, local, inFL, isConst)
	}
	for _, id := range sp.Names {
		if id != nil && id.Name != "_" {
			local[id.Name] = true
		}
	}
}

func (w *goWalkState) walkExpr(expr ast.Expr, local map[string]bool, inFL, inConst bool) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		return w.visitExprNode(n, local, inFL, inConst)
	})
}

func (w *goWalkState) visitExprNode(n ast.Node, local map[string]bool, inFL, inConst bool) bool {
	switch x := n.(type) {
	case *ast.SelectorExpr:
		w.checkRuntimeCaller(x, local)
		w.walkExpr(x.X, local, inFL, inConst)
		return false
	case *ast.FuncLit:
		w.walkFuncLit(x, local)
		return false
	case *ast.ArrayType:
		w.walkExpr(x.Len, local, inFL, true)
		w.walkExpr(x.Elt, local, inFL, false)
		return false
	case *ast.CompositeLit:
		w.walkCompositeLit(x, local, inFL, inConst)
		return false
	case *ast.FieldList:
		for _, f := range x.List {
			w.walkExpr(f.Type, local, inFL, false)
		}
		return false
	case *ast.BinaryExpr:
		if x.Op == token.LAND || x.Op == token.LOR {
			w.res.branches++
		}
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			w.markMut(x.X, local)
		}
	case *ast.CallExpr:
		w.checkCall(x, local, inFL)
	case *ast.Ident:
		w.visitIdent(x, local, inConst)
	}
	return true
}

func (w *goWalkState) walkFuncLit(x *ast.FuncLit, local map[string]bool) {
	flLocal := maps.Clone(local)
	if x.Type != nil {
		w.bindFuncLitFields(x.Type.Params, local, flLocal)
		w.bindFuncLitFields(x.Type.Results, local, flLocal)
	}
	if x.Body != nil {
		w.walkStmts(x.Body.List, flLocal, false, 0, 0, true)
	}
}

func (w *goWalkState) bindFuncLitFields(fl *ast.FieldList, local, flLocal map[string]bool) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		w.walkExpr(f.Type, local, true, false)
		for _, id := range f.Names {
			if id != nil && id.Name != "_" {
				flLocal[id.Name] = true
			}
		}
	}
}

func (w *goWalkState) walkCompositeLit(x *ast.CompositeLit, local map[string]bool, inFL, inConst bool) {
	w.walkExpr(x.Type, local, inFL, false)
	t := unwrapParens(x.Type)
	_, isStruct := t.(*ast.StructType)
	_, isMap := t.(*ast.MapType)
	for _, elt := range x.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if _, isIdent := kv.Key.(*ast.Ident); !isStruct || !isIdent {
				w.walkExpr(kv.Key, local, inFL, inConst || !isMap)
			}
			w.walkExpr(kv.Value, local, inFL, inConst)
		} else {
			w.walkExpr(elt, local, inFL, inConst)
		}
	}
}

func (w *goWalkState) visitIdent(x *ast.Ident, local map[string]bool, inConst bool) {
	if x.Name == "_" || local[x.Name] {
		return
	}
	f := w.outer[x.Name]
	if (f == 0 && w.ctx.runtimeDot && isGoCallerFunc(x.Name)) ||
		f&(declLocalType|declLocalTypedVar) != 0 || (inConst && f&declLocalConst != 0) {
		w.res.sticky = true
	}
	if f&declVar != 0 {
		w.read[x.Name] = true
	}
}

func (w *goWalkState) checkRuntimeCaller(sel *ast.SelectorExpr, local map[string]bool) {
	if sel.Sel == nil || !isGoCallerFunc(sel.Sel.Name) {
		return
	}
	if pkg, ok := unwrapParens(sel.X).(*ast.Ident); ok && w.ctx.runtimeNames[pkg.Name] && w.outer[pkg.Name] == 0 && !local[pkg.Name] {
		w.res.sticky = true
	}
}

func (w *goWalkState) checkCall(e *ast.CallExpr, local map[string]bool, inFL bool) {
	fn := unwrapParens(e.Fun)
	if id, ok := fn.(*ast.Ident); ok {
		w.checkRecoverCall(id.Name, len(e.Args), local, inFL)
		return
	}
	if sel, ok := fn.(*ast.SelectorExpr); ok && sel.Sel != nil {
		w.checkMethodMut(sel, len(e.Args), local)
	}
}

func (w *goWalkState) checkRecoverCall(name string, argc int, local map[string]bool, inFL bool) {
	if !inFL && argc == 0 && name == "recover" && w.outer["recover"]&declVar == 0 && !local["recover"] {
		w.res.sticky = true
	}
}

func (w *goWalkState) checkMethodMut(sel *ast.SelectorExpr, argc int, local map[string]bool) {
	m := sel.Sel.Name
	if argc == 0 && !w.ctx.ptrMethods[m] && goReadOnlyMethods[m] {
		return
	}
	name := goRootIdent(sel.X)
	if name == "" || local[name] {
		return
	}
	f := w.outer[name]
	if f&declVar != 0 && (f&declValue != 0 || w.ctx.ptrMethods[m] || isGoMutatorMethod(m)) {
		w.mut[name] = true
	}
}

func (w *goWalkState) markMut(e ast.Expr, local map[string]bool) {
	if name := goRootIdent(e); name != "" && !local[name] {
		if f := w.outer[name]; f&declVar != 0 {
			w.mut[name] = true
			w.res.sticky = w.res.sticky || f&declLocalTypedVar != 0
		}
	}
}

func goBranchEscapes(s *ast.BranchStmt, labels map[string]bool, loopD, swD int) bool {
	switch s.Tok {
	case token.GOTO:
		return s.Label == nil || !labels[s.Label.Name]
	case token.FALLTHROUGH:
		return swD == 0
	case token.BREAK:
		return (s.Label != nil && !labels[s.Label.Name]) || (s.Label == nil && loopD == 0 && swD == 0)
	case token.CONTINUE:
		return (s.Label != nil && !labels[s.Label.Name]) || (s.Label == nil && loopD == 0)
	}
	return false
}

func isGoCallerFunc(name string) bool { return name == "Caller" || name == "Callers" }

var (
	pluralBr          = map[bool]string{true: "branch", false: "branches"}
	pluralMut         = map[bool]string{true: "outer mutation", false: "outer mutations"}
	goReadOnlyMethods = map[string]bool{"Error": true, "String": true, "GoString": true, "Len": true, "Cap": true}
	goMutatorExact    = map[string]bool{
		"Add": true, "Done": true, "Wait": true, "Lock": true, "Unlock": true,
		"RLock": true, "RUnlock": true, "TryLock": true, "Inc": true, "Dec": true,
		"Reset": true, "Grow": true, "Clear": true, "Close": true, "Flush": true,
		"Swap": true, "CompareAndSwap": true, "Decode": true, "Encode": true,
		"Scan": true, "Seek": true, "Stop": true, "Signal": true, "Broadcast": true,
	}
)

func isGoMutatorMethod(name string) bool {
	return goMutatorExact[name] || slices.ContainsFunc(
		[]string{"Write", "Set", "Append", "Insert", "Delete", "Remove", "Unmarshal", "Store", "Push", "Pop"},
		func(p string) bool {
			return strings.HasPrefix(name, p) && (len(name) == len(p) || (name[len(p)] >= 'A' && name[len(p)] <= 'Z'))
		},
	)
}

func goRootIdent(expr ast.Expr) string {
	for expr != nil {
		switch e := unwrapParens(expr).(type) {
		case *ast.Ident:
			if e.Name == "_" {
				return ""
			}
			return e.Name
		case *ast.SelectorExpr:
			expr = e.X
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return ""
		}
	}
	return ""
}

func isGoCtrl(n ast.Node) bool {
	switch n.(type) {
	case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		return true
	}
	return false
}

func unwrapParens(e ast.Expr) ast.Expr {
	for p, ok := e.(*ast.ParenExpr); ok; p, ok = e.(*ast.ParenExpr) {
		e = p.X
	}
	return e
}

func unwrapLabel(s ast.Stmt) ast.Stmt {
	for ls, ok := s.(*ast.LabeledStmt); ok; ls, ok = s.(*ast.LabeledStmt) {
		s = ls.Stmt
	}
	return s
}
