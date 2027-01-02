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
	"strings"
)

const monolithicMinLines, monolithicMinScore, extractBlockMinLines, extractBlockMaxLines, maxExtractableBlocks = 180, 60.0, 30, 150, 3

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
		return b.Lines < extractBlockMinLines || b.Lines > extractBlockMaxLines || b.Branches < 1 || b.StartLine <= 0 || b.EndLine < b.StartLine
	})
	sort.Slice(valid, func(i, j int) bool {
		a, b := valid[i], valid[j]
		return cmp.Or(cmp.Compare(couplingPenalty(a), couplingPenalty(b)), cmp.Compare(a.OuterMutations, b.OuterMutations),
			cmp.Compare(a.EarlyExits, b.EarlyExits), cmp.Compare(b.Branches, a.Branches),
			cmp.Compare(b.Lines, a.Lines), cmp.Compare(a.StartLine, b.StartLine), cmp.Compare(a.EndLine, b.EndLine)) < 0
	})
	var selected []ExtractableBlock
	for _, c := range valid {
		if !slices.ContainsFunc(selected, func(e ExtractableBlock) bool { return c.StartLine <= e.EndLine && e.StartLine <= c.EndLine }) {
			if selected = append(selected, c); len(selected) == maxExtractableBlocks {
				break
			}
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
		fmt.Fprintf(&b, "\n- lines %d..%d (%d lines, %s, %d %s, %d %s)", blk.StartLine, blk.EndLine, blk.Lines, blk.Kind,
			blk.Branches, pluralBr[blk.Branches == 1], blk.OuterMutations, pluralMut[blk.OuterMutations == 1])
	}
	return b.String()
}

// --- Go AST extraction ---

const declVar, declValue, declInBlock uint8 = 1, 2, 4

type goExtractCtx struct {
	fset       *token.FileSet
	ptrMethods map[string]bool
	gotos      map[string][]token.Pos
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
	g := &goExtractCtx{fset: fset, ptrMethods: goFilePtrMethods(file), gotos: map[string][]token.Pos{}}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if _, isFL := n.(*ast.FuncLit); isFL || n == nil {
			return false
		}
		if bs, ok := n.(*ast.BranchStmt); ok && bs.Tok == token.GOTO && bs.Label != nil {
			g.gotos[bs.Label.Name] = append(g.gotos[bs.Label.Name], bs.Pos())
		}
		return true
	})
	outer := goFuncOuter(fn)
	if sel := selectExtractableBlocks(g.collectCands(fn.Body.List, outer, 0, g.ln(fn.Body.Lbrace), g.ln(fn.Body.Rbrace))); len(sel) > 0 {
		return sel
	}
	return selectExtractableBlocks(g.collectSlices(fn.Body, outer))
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
func goFuncOuter(fn *ast.FuncDecl) map[string]uint8 {
	s := map[string]uint8{}
	addFields(s, fn.Recv)
	if fn.Type != nil {
		addFields(s, fn.Type.Params)
		addFields(s, fn.Type.Results)
	}
	return s
}
func addFields(s map[string]uint8, fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		val := map[bool]uint8{true: declValue}[!isGoRefExpr(f.Type)]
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
			for i, lhs := range st.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" && s[id.Name]&declInBlock == 0 {
					s[id.Name] = declVar | declInBlock | map[bool]uint8{true: declValue}[!isGoRefExpr(pickExpr(st.Rhs, i, len(st.Lhs)))]
				}
			}
		}
	case *ast.DeclStmt:
		if gd, ok := st.Decl.(*ast.GenDecl); ok {
			for _, spec := range gd.Specs {
				if sp, ok := spec.(*ast.ValueSpec); ok {
					recordGoValueSpec(s, gd.Tok, sp)
				}
			}
		}
	}
}
func recordGoValueSpec(s map[string]uint8, tok token.Token, sp *ast.ValueSpec) {
	for i, id := range sp.Names {
		if id.Name != "_" {
			ve := sp.Type
			if ve == nil {
				ve = pickExpr(sp.Values, i, len(sp.Names))
			}
			s[id.Name] = declVar | declInBlock | map[bool]uint8{true: declValue}[tok != token.CONST && !isGoRefExpr(ve)]
		}
	}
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
		fn := unwrapParens(e.Fun)
		if id, ok := fn.(*ast.Ident); ok {
			return id.Name == "new" || (id.Name == "make" && len(e.Args) > 0 && isGoRefExpr(e.Args[0]))
		}
		if sel, ok := fn.(*ast.SelectorExpr); ok {
			return goRootIdent(sel.X) == "context"
		}
	}
	return false
}
func (g *goExtractCtx) collectCands(stmts []ast.Stmt, outer map[string]uint8, depth, prev, nxt int) []ExtractableBlock {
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
		out = append(out, g.evalGoStmt(stmt, vis, depth, sp, sn)...)
		recordGoDecl(vis, stmt)
	}
	return out
}
func (g *goExtractCtx) evalGoStmt(stmt ast.Stmt, outer map[string]uint8, depth, prev, nxt int) []ExtractableBlock {
	switch s := stmt.(type) {
	case *ast.IfStmt:
		if blk, ok := g.tryBlock(s, "if", s.Pos(), s.End(), prev, nxt, outer, false); ok {
			return []ExtractableBlock{blk}
		}
		return g.evalGoIfBranches(s, outer, depth)
	case *ast.ForStmt:
		return g.evalGoLoop(s, s.Body, goChildScope(outer, s.Init), outer, depth, prev, nxt)
	case *ast.RangeStmt:
		in := goChildScope(outer, nil)
		if s.Tok == token.DEFINE {
			if id, ok := s.Key.(*ast.Ident); ok && id.Name != "_" {
				in[id.Name] = declVar | declInBlock
			}
			if id, ok := s.Value.(*ast.Ident); ok && id.Name != "_" {
				in[id.Name] = declVar | declValue | declInBlock
			}
		}
		return g.evalGoLoop(s, s.Body, in, outer, depth, prev, nxt)
	case *ast.SwitchStmt:
		return g.evalGoSwitch(s, "switch", s.Body, goChildScope(outer, s.Init), outer, depth, prev, nxt)
	case *ast.TypeSwitchStmt:
		return g.evalGoSwitch(s, "switch", s.Body, goChildScope(outer, s.Init), outer, depth, prev, nxt)
	case *ast.SelectStmt:
		return g.evalGoSwitch(s, "select", s.Body, outer, outer, depth, prev, nxt)
	}
	return nil
}
func (g *goExtractCtx) evalGoLoop(loop ast.Stmt, body *ast.BlockStmt, in, outer map[string]uint8, depth, prev, nxt int) []ExtractableBlock {
	if blk, ok := g.tryBlock(loop, "for", loop.Pos(), loop.End(), prev, nxt, outer, false); ok {
		return []ExtractableBlock{blk}
	}
	if depth < 2 && body != nil && g.ln(loop.End())-g.ln(loop.Pos())+1 >= extractBlockMinLines {
		return g.collectCands(body.List, goChildScope(in, nil), depth+1, g.ln(body.Lbrace), g.ln(body.Rbrace))
	}
	return nil
}
func (g *goExtractCtx) evalGoIfBranches(s *ast.IfStmt, outer map[string]uint8, depth int) []ExtractableBlock {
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
		out = append(out, g.evalGoBranchBody(list, lb, rb, goChildScope(co, nil), depth)...)
	}
	return out
}
func (g *goExtractCtx) evalGoBranchBody(list []ast.Stmt, lb, rb token.Pos, sc map[string]uint8, depth int) []ExtractableBlock {
	if len(list) == 0 {
		return nil
	}
	prev, nxt := g.ln(lb), g.ln(rb)
	var sub []ExtractableBlock
	if depth < 2 {
		sub = g.collectCands(list, sc, depth+1, prev, nxt)
	}
	sL, eL := g.ln(list[0].Pos()), g.ln(list[len(list)-1].End())
	if !slices.ContainsFunc(sub, func(b ExtractableBlock) bool { return b.StartLine == sL && b.EndLine == eL }) {
		if blk, ok := g.tryBlock(&ast.BlockStmt{List: list}, "slice", list[0].Pos(), list[len(list)-1].End(), prev, nxt, sc, false); ok {
			sub = append(sub, blk)
		}
	}
	return sub
}
func (g *goExtractCtx) evalGoSwitch(sw ast.Stmt, kind string, body *ast.BlockStmt, caseOuter, outer map[string]uint8, depth, prev, nxt int) []ExtractableBlock {
	var out []ExtractableBlock
	if blk, ok := g.tryBlock(sw, kind, sw.Pos(), sw.End(), prev, nxt, outer, false); ok {
		out = append(out, blk)
	}
	if body == nil {
		return out
	}
	for i, stmt := range body.List {
		nl := g.ln(body.Rbrace)
		if i+1 < len(body.List) {
			nl = g.ln(body.List[i+1].Pos())
		}
		out = append(out, g.evalCaseArm(sw, stmt, caseOuter, outer, nl, depth)...)
	}
	return out
}
func (g *goExtractCtx) evalCaseArm(sw, stmt ast.Stmt, caseOuter, outer map[string]uint8, nl, depth int) []ExtractableBlock {
	colon, stmts, sc, ck := caseArmParts(sw, stmt, caseOuter, outer)
	if len(stmts) == 0 {
		return nil
	}
	cL, last := g.ln(colon), stmts[len(stmts)-1]
	if bs, ok := unwrapLabel(last).(*ast.BranchStmt); ok && bs.Tok == token.FALLTHROUGH {
		if depth < 2 && len(stmts) > 1 {
			return g.collectCands(stmts[:len(stmts)-1], sc, depth+1, cL, g.ln(last.Pos()))
		}
		return nil
	}
	if bs, ok := last.(*ast.BranchStmt); ok && bs.Tok == token.BREAK && bs.Label == nil {
		nl, stmts = g.ln(bs.Pos()), stmts[:len(stmts)-1]
	}
	if len(stmts) == 0 {
		return nil
	}
	if blk, ok := g.tryBlock(&ast.BlockStmt{List: stmts}, ck, stmts[0].Pos(), stmts[len(stmts)-1].End(), cL, nl, sc, true); ok {
		return []ExtractableBlock{blk}
	}
	if depth < 2 {
		return g.collectCands(stmts, sc, depth+1, cL, nl)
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
	}
	return cc.Colon, cc.Body, sc, "switch-case"
}
func (g *goExtractCtx) tryBlock(node ast.Node, kind string, pos, end token.Pos, prev, nxt int, outer map[string]uint8, sameBlock bool) (ExtractableBlock, bool) {
	sL, eL := g.ln(pos), g.ln(end)
	if span := eL - sL + 1; span >= extractBlockMinLines && span <= extractBlockMaxLines && sL > prev && eL < nxt {
		if res := g.measure(node, pos, end, outer, sameBlock); !res.escaping && !res.sticky {
			return ExtractableBlock{sL, eL, span, kind, res.branches, res.mutations, res.reads, res.earlyExits}, true
		}
	}
	return ExtractableBlock{}, false
}
func (g *goExtractCtx) collectSlices(body *ast.BlockStmt, outer map[string]uint8) []ExtractableBlock {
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
			if bestJ, res := g.extendSlice(stmts, i, sL, rbrace, prefix); bestJ >= i && res.branches >= 2 {
				eL := g.ln(stmts[bestJ].End())
				out, i = append(out, ExtractableBlock{sL, eL, eL - sL + 1, "slice", res.branches, res.mutations, res.reads, res.earlyExits}), bestJ
			}
		}
	}
	return out
}
func (g *goExtractCtx) extendSlice(stmts []ast.Stmt, i, sL, rbrace int, prefix map[string]uint8) (int, goCoupling) {
	bestJ, bestRes := -1, goCoupling{}
	for j := i; j < len(stmts); j++ {
		eL, nl := g.ln(stmts[j].End()), rbrace
		if j+1 < len(stmts) {
			nl = g.ln(stmts[j+1].Pos())
		}
		span := eL - sL + 1
		if span > extractBlockMaxLines || (span < extractBlockMinLines && g.measure(stmts[j], stmts[j].Pos(), stmts[j].End(), prefix, true).sticky) {
			break
		}
		if span < extractBlockMinLines || eL >= nl {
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
	return res.mutations > 0 || res.reads > 0
}
func (g *goExtractCtx) measure(node ast.Node, pos, end token.Pos, outer map[string]uint8, sameBlock bool) goCoupling {
	var res goCoupling
	mut, read, local, labels, skip := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, map[*ast.Ident]bool{}
	collectGoLocals(node, outer, sameBlock, local, labels, mut, skip)
	for lbl := range labels {
		if slices.ContainsFunc(g.gotos[lbl], func(p token.Pos) bool { return p < pos || p >= end }) {
			res.escaping = true
		}
	}
	g.walkGoEffects(node, outer, local, labels, skip, mut, read, &res, 0, 0, false)
	res.mutations, res.reads = len(mut), len(read)
	return res
}
func collectGoLocals(node ast.Node, outer map[string]uint8, sameBlock bool, local, labels, mut map[string]bool, skip map[*ast.Ident]bool) {
	topAssign := map[*ast.AssignStmt]bool{}
	if bs, ok := node.(*ast.BlockStmt); ok && sameBlock {
		for _, s := range bs.List {
			if as, ok := unwrapLabel(s).(*ast.AssignStmt); ok && as.Tok == token.DEFINE {
				topAssign[as] = true
			}
		}
	}
	ast.Inspect(node, func(n ast.Node) bool {
		collectGoLocalNode(n, outer, topAssign, local, labels, mut, skip)
		return true
	})
}
func collectGoLocalNode(n ast.Node, outer map[string]uint8, topAssign map[*ast.AssignStmt]bool, local, labels, mut map[string]bool, skip map[*ast.Ident]bool) {
	switch x := n.(type) {
	case *ast.LabeledStmt:
		if x.Label != nil {
			labels[x.Label.Name], skip[x.Label] = true, true
		}
	case *ast.SelectorExpr:
		skip[x.Sel] = true
	case *ast.KeyValueExpr:
		if id, ok := x.Key.(*ast.Ident); ok {
			skip[id] = true
		}
	case *ast.AssignStmt:
		if x.Tok == token.DEFINE {
			markAssignLocals(x.Lhs, topAssign[x], outer, local, mut)
		}
	case *ast.ValueSpec:
		for _, id := range x.Names {
			local[id.Name] = true
		}
	case *ast.RangeStmt:
		if x.Tok == token.DEFINE {
			markAssignLocals([]ast.Expr{x.Key, x.Value}, false, outer, local, mut)
		}
	case *ast.FieldList:
		for _, f := range x.List {
			for _, id := range f.Names {
				local[id.Name] = true
			}
		}
	}
}
func markAssignLocals(exprs []ast.Expr, isTop bool, outer map[string]uint8, local, mut map[string]bool) {
	for _, e := range exprs {
		id, ok := e.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		if isTop && outer[id.Name]&declInBlock != 0 && !local[id.Name] {
			mut[id.Name] = true
		} else {
			local[id.Name] = true
		}
	}
}
func (g *goExtractCtx) walkGoEffects(node ast.Node, outer map[string]uint8, local, labels map[string]bool, skip map[*ast.Ident]bool, mut, read map[string]bool, res *goCoupling, loopD, swD int, inFL bool) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if n != node {
			switch x := n.(type) {
			case *ast.FuncLit:
				g.walkGoEffects(x.Body, outer, local, labels, skip, mut, read, res, 0, 0, true)
				return false
			case *ast.ForStmt, *ast.RangeStmt:
				g.walkGoEffects(n, outer, local, labels, skip, mut, read, res, loopD+1, swD, inFL)
				return false
			case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
				g.walkGoEffects(n, outer, local, labels, skip, mut, read, res, loopD, swD+1, inFL)
				return false
			}
		}
		res.branches += goBranchDelta(n)
		g.visitGoNode(n, outer, local, labels, skip, mut, read, res, loopD, swD, inFL)
		return true
	})
}
func goBranchDelta(n ast.Node) int {
	switch x := n.(type) {
	case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
		return 1
	case *ast.CaseClause:
		if x.List != nil {
			return 1
		}
	case *ast.CommClause:
		if x.Comm != nil {
			return 1
		}
	case *ast.BinaryExpr:
		if x.Op == token.LAND || x.Op == token.LOR {
			return 1
		}
	}
	return 0
}
func (g *goExtractCtx) visitGoNode(n ast.Node, outer map[string]uint8, local, labels map[string]bool, skip map[*ast.Ident]bool, mut, read map[string]bool, res *goCoupling, loopD, swD int, inFL bool) {
	switch x := n.(type) {
	case *ast.ReturnStmt:
		if !inFL {
			res.sticky, res.earlyExits = true, res.earlyExits+1
		}
	case *ast.DeferStmt:
		res.sticky = res.sticky || !inFL
	case *ast.BranchStmt:
		if !inFL && goBranchEscapes(x, labels, loopD, swD) {
			res.escaping, res.earlyExits = true, res.earlyExits+1
		}
	case *ast.CallExpr:
		g.checkGoCall(x, outer, local, mut, res, inFL)
	case *ast.Ident:
		if !skip[x] && x.Name != "_" && !local[x.Name] && outer[x.Name]&declVar != 0 {
			read[x.Name] = true
		}
	default:
		recordGoMutNode(n, outer, local, mut)
	}
}
func recordGoMutNode(n ast.Node, outer map[string]uint8, local, mut map[string]bool) {
	mark := func(e ast.Expr) {
		if name := goRootIdent(e); name != "" && !local[name] && outer[name]&declVar != 0 {
			mut[name] = true
		}
	}
	switch x := n.(type) {
	case *ast.AssignStmt:
		if x.Tok != token.DEFINE {
			for _, lhs := range x.Lhs {
				mark(lhs)
			}
		}
	case *ast.IncDecStmt:
		mark(x.X)
	case *ast.SendStmt:
		mark(x.Chan)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			mark(x.X)
		}
	}
}
func (g *goExtractCtx) checkGoCall(e *ast.CallExpr, outer map[string]uint8, local, mut map[string]bool, res *goCoupling, inFL bool) {
	fn := unwrapParens(e.Fun)
	if id, ok := fn.(*ast.Ident); ok {
		res.sticky = res.sticky || (!inFL && len(e.Args) == 0 && id.Name == "recover" && outer["recover"]&declVar == 0 && !local["recover"])
		return
	}
	sel, ok := fn.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return
	}
	m := sel.Sel.Name
	if !inFL && (m == "Caller" || m == "Callers") && goRootIdent(sel.X) == "runtime" && outer["runtime"]&declVar == 0 && !local["runtime"] {
		res.sticky = true
	}
	g.markGoMethodMut(sel, len(e.Args), outer, local, mut)
}
func (g *goExtractCtx) markGoMethodMut(sel *ast.SelectorExpr, argc int, outer map[string]uint8, local, mut map[string]bool) {
	m := sel.Sel.Name
	if argc == 0 && !g.ptrMethods[m] && goReadOnlyMethods[m] {
		return
	}
	name := goRootIdent(sel.X)
	if name == "" || local[name] {
		return
	}
	if f := outer[name]; f&declVar != 0 && (f&declValue != 0 || g.ptrMethods[m] || isGoMutatorMethod(m)) {
		mut[name] = true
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

var (
	pluralBr          = map[bool]string{true: "branch", false: "branches"}
	pluralMut         = map[bool]string{true: "outer mutation", false: "outer mutations"}
	goReadOnlyMethods = map[string]bool{"Error": true, "String": true, "GoString": true, "Len": true, "Cap": true}
	goMutatorExact    = map[string]bool{"Add": true, "Done": true, "Wait": true, "Lock": true, "Unlock": true, "RLock": true, "RUnlock": true, "TryLock": true, "Inc": true, "Dec": true, "Reset": true, "Grow": true, "Clear": true, "Close": true, "Flush": true, "Swap": true, "CompareAndSwap": true, "Decode": true, "Encode": true, "Scan": true, "Seek": true, "Stop": true, "Signal": true, "Broadcast": true}
)

func isGoMutatorMethod(name string) bool {
	return goMutatorExact[name] || slices.ContainsFunc([]string{"Write", "Set", "Append", "Insert", "Delete", "Remove", "Unmarshal", "Store", "Push", "Pop"}, func(p string) bool {
		return strings.HasPrefix(name, p) && (len(name) == len(p) || (name[len(p)] >= 'A' && name[len(p)] <= 'Z'))
	})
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
