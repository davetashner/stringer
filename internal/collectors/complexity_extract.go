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

const (
	declVar           uint8 = 1
	declValue         uint8 = 2
	declInBlock       uint8 = 4
	declLocalType     uint8 = 8
	declLocalTypedVar uint8 = 16
	declLocalConst    uint8 = 32
)

type goExtractCtx struct {
	fset       *token.FileSet
	ptrMethods map[string]bool
	gotos      map[string][]token.Pos
	mlComments [][2]int

	runtimeNames map[string]bool // file-local names bound to the "runtime" import
	runtimeDot   bool            // true for `import . "runtime"`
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
	g.runtimeNames, g.runtimeDot = goRuntimeImports(file)
	fnStart, fnEnd := g.ln(fn.Body.Lbrace), g.ln(fn.Body.Rbrace)
	if file != nil {
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				cs, ce := g.ln(c.Pos()), g.ln(c.End())
				if cs < ce && ce >= fnStart && cs <= fnEnd {
					g.mlComments = append(g.mlComments, [2]int{cs, ce})
				}
			}
		}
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
	outer := goFuncOuter(fn)
	mustTerm := fn.Type != nil && fn.Type.Results != nil && len(fn.Type.Results.List) > 0
	if sel := selectExtractableBlocks(g.collectCands(fn.Body.List, outer, 0, fnStart, fnEnd, mustTerm)); len(sel) > 0 {
		return sel
	}
	return selectExtractableBlocks(g.collectSlices(fn.Body, outer, mustTerm))
}
func (g *goExtractCtx) commentStraddles(sL, eL int) bool {
	for _, mc := range g.mlComments {
		if (mc[0] < sL && mc[1] >= sL) || (mc[0] <= eL && mc[1] > eL) {
			return true
		}
	}
	return false
}

// goRuntimeImports returns the names the file binds to the standard "runtime"
// package (honoring import aliases), and whether it is dot-imported.
func goRuntimeImports(file *ast.File) (names map[string]bool, dot bool) {
	names = map[string]bool{}
	if file == nil {
		return names, false
	}
	for _, imp := range file.Imports {
		if path, err := strconv.Unquote(imp.Path.Value); err != nil || path != "runtime" {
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

func isGoCallerFunc(name string) bool { return name == "Caller" || name == "Callers" }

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
			pre := maps.Clone(s)
			for i, lhs := range st.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" && s[id.Name]&declInBlock == 0 {
					rhs := pickExpr(st.Rhs, i, len(st.Lhs))
					flags := declVar | declInBlock
					if !isGoRefExpr(rhs) {
						flags |= declValue
					}
					if exprUsesLocalType(rhs, pre) {
						flags |= declLocalTypedVar
					}
					s[id.Name] = flags
				}
			}
		}
	case *ast.DeclStmt:
		if gd, ok := st.Decl.(*ast.GenDecl); ok {
			pre := maps.Clone(s)
			for _, spec := range gd.Specs {
				switch sp := spec.(type) {
				case *ast.ValueSpec:
					recordGoValueSpec(s, pre, gd.Tok, sp)
				case *ast.TypeSpec:
					if sp.Name != nil && sp.Name.Name != "_" {
						s[sp.Name.Name] = declLocalType | declInBlock
					}
				}
			}
		}
	}
}
func recordGoValueSpec(s, pre map[string]uint8, tok token.Token, sp *ast.ValueSpec) {
	for i, id := range sp.Names {
		if id.Name != "_" {
			ve := sp.Type
			if ve == nil {
				ve = pickExpr(sp.Values, i, len(sp.Names))
			}
			flags := declVar | declInBlock
			if tok == token.CONST {
				flags |= declLocalConst
			} else if !isGoRefExpr(ve) {
				flags |= declValue
			}
			if tok != token.CONST && (exprUsesLocalType(sp.Type, pre) || exprUsesLocalType(pickExpr(sp.Values, i, len(sp.Names)), pre)) {
				flags |= declLocalTypedVar
			}
			s[id.Name] = flags
		}
	}
}
func exprUsesLocalType(expr ast.Expr, s map[string]uint8) bool {
	if expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if exprUsesLocalType(x.X, s) {
				found = true
			}
			return false
		case *ast.KeyValueExpr:
			if exprUsesLocalType(x.Value, s) {
				found = true
			}
			return false
		case *ast.Ident:
			if s[x.Name]&(declLocalType|declLocalTypedVar) != 0 {
				found = true
				return false
			}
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
func lastNonEmptyStmtIdx(stmts []ast.Stmt) int {
	for i := len(stmts) - 1; i >= 0; i-- {
		if _, empty := stmts[i].(*ast.EmptyStmt); !empty {
			return i
		}
	}
	return -1
}
func isGoStmtListTerminating(stmts []ast.Stmt, outer map[string]uint8) bool {
	idx := lastNonEmptyStmtIdx(stmts)
	return idx >= 0 && isGoTerminating(stmts[idx], outer, "")
}
func isGoTerminating(stmt ast.Stmt, outer map[string]uint8, label string) bool {
	if stmt == nil {
		return false
	}
	switch s := stmt.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return s.Tok == token.GOTO
	case *ast.ExprStmt:
		if ce, ok := unwrapParens(s.X).(*ast.CallExpr); ok {
			if id, ok := unwrapParens(ce.Fun).(*ast.Ident); ok {
				return id.Name == "panic" && outer["panic"]&declVar == 0
			}
		}
	case *ast.LabeledStmt:
		lbl := ""
		if s.Label != nil {
			lbl = s.Label.Name
		}
		return isGoTerminating(s.Stmt, outer, lbl)
	case *ast.BlockStmt:
		return isGoStmtListTerminating(s.List, outer)
	case *ast.IfStmt:
		return s.Else != nil && isGoStmtListTerminating(s.Body.List, outer) && isGoTerminating(s.Else, outer, "")
	case *ast.ForStmt:
		return s.Cond == nil && !hasBreakTargeting(s.Body, label)
	case *ast.SwitchStmt:
		return isGoSwitchTerminating(s.Body, outer, label, true)
	case *ast.TypeSwitchStmt:
		return isGoSwitchTerminating(s.Body, outer, label, false)
	case *ast.SelectStmt:
		if s.Body == nil || hasBreakTargeting(s.Body, label) {
			return false
		}
		for _, cl := range s.Body.List {
			cc, ok := cl.(*ast.CommClause)
			if !ok || !isGoStmtListTerminating(cc.Body, outer) {
				return false
			}
		}
		return true
	}
	return false
}
func isGoSwitchTerminating(body *ast.BlockStmt, outer map[string]uint8, label string, allowFallthrough bool) bool {
	if body == nil || hasBreakTargeting(body, label) {
		return false
	}
	hasDefault := false
	for i, cl := range body.List {
		cc, ok := cl.(*ast.CaseClause)
		if !ok {
			return false
		}
		if cc.List == nil {
			hasDefault = true
		}
		lastIdx := lastNonEmptyStmtIdx(cc.Body)
		if lastIdx < 0 {
			return false
		}
		if allowFallthrough && i+1 < len(body.List) {
			if bs, ok := unwrapLabel(cc.Body[lastIdx]).(*ast.BranchStmt); ok && bs.Tok == token.FALLTHROUGH {
				continue
			}
		}
		if !isGoStmtListTerminating(cc.Body, outer) {
			return false
		}
	}
	return hasDefault
}
func hasBreakTargeting(body *ast.BlockStmt, label string) bool {
	if body == nil {
		return false
	}
	found := false
	var walk func(node ast.Node, depth int)
	walk = func(node ast.Node, depth int) {
		if found || node == nil {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			if found || n == nil {
				return false
			}
			if _, isFL := n.(*ast.FuncLit); isFL {
				return false
			}
			if n != node {
				switch n.(type) {
				case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
					walk(n, depth+1)
					return false
				}
			}
			if bs, ok := n.(*ast.BranchStmt); ok && bs.Tok == token.BREAK {
				if (bs.Label == nil && depth == 0) || (label != "" && bs.Label != nil && bs.Label.Name == label) {
					found = true
					return false
				}
			}
			return true
		})
	}
	walk(body, 0)
	return found
}

func (g *goExtractCtx) collectCands(stmts []ast.Stmt, outer map[string]uint8, depth, prev, nxt int, mustTerm bool) []ExtractableBlock {
	var out []ExtractableBlock
	vis := maps.Clone(outer)
	lastIdx := lastNonEmptyStmtIdx(stmts)
	for i, stmt := range stmts {
		sp, sn := prev, nxt
		if i > 0 {
			sp = g.ln(stmts[i-1].End())
		}
		if i+1 < len(stmts) {
			sn = g.ln(stmts[i+1].Pos())
		}
		lbl := ""
		for ls, ok := stmt.(*ast.LabeledStmt); ok; ls, ok = stmt.(*ast.LabeledStmt) {
			if ls.Label != nil {
				lbl = ls.Label.Name
			}
			sp, stmt = max(sp, g.ln(ls.Colon)), ls.Stmt
		}
		stmtMustTerm := mustTerm && i == lastIdx
		out = append(out, g.evalGoStmt(stmt, vis, depth, sp, sn, stmtMustTerm, lbl)...)
		recordGoDecl(vis, stmt)
	}
	return out
}
func (g *goExtractCtx) evalGoStmt(stmt ast.Stmt, outer map[string]uint8, depth, prev, nxt int, mustTerm bool, label string) []ExtractableBlock {
	switch s := stmt.(type) {
	case *ast.IfStmt:
		if !mustTerm {
			if blk, ok := g.tryBlock([]ast.Stmt{s}, "if", s.Pos(), s.End(), prev, nxt, outer, false); ok {
				return []ExtractableBlock{blk}
			}
		}
		return g.evalGoIfBranches(s, outer, depth, mustTerm && isGoTerminating(s, outer, label))
	case *ast.ForStmt:
		return g.evalGoLoop(s, s.Body, goChildScope(outer, s.Init), outer, depth, prev, nxt, mustTerm)
	case *ast.RangeStmt:
		in := goChildScope(outer, nil)
		if s.Tok == token.DEFINE {
			xLocal := exprUsesLocalType(s.X, outer)
			if id, ok := s.Key.(*ast.Ident); ok && id.Name != "_" {
				in[id.Name] = declVar | declInBlock
				if xLocal {
					in[id.Name] |= declLocalTypedVar
				}
			}
			if id, ok := s.Value.(*ast.Ident); ok && id.Name != "_" {
				in[id.Name] = declVar | declValue | declInBlock
				if xLocal {
					in[id.Name] |= declLocalTypedVar
				}
			}
		}
		return g.evalGoLoop(s, s.Body, in, outer, depth, prev, nxt, mustTerm)
	case *ast.SwitchStmt:
		return g.evalGoSwitch(s, "switch", s.Body, goChildScope(outer, s.Init), outer, depth, prev, nxt, mustTerm, label)
	case *ast.TypeSwitchStmt:
		return g.evalGoSwitch(s, "switch", s.Body, goChildScope(outer, s.Init), outer, depth, prev, nxt, mustTerm, label)
	case *ast.SelectStmt:
		return g.evalGoSwitch(s, "select", s.Body, outer, outer, depth, prev, nxt, mustTerm, label)
	}
	return nil
}
func (g *goExtractCtx) evalGoLoop(loop ast.Stmt, body *ast.BlockStmt, in, outer map[string]uint8, depth, prev, nxt int, mustTerm bool) []ExtractableBlock {
	if !mustTerm {
		if blk, ok := g.tryBlock([]ast.Stmt{loop}, "for", loop.Pos(), loop.End(), prev, nxt, outer, false); ok {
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
	if !mustTerm {
		sL, eL := g.ln(list[0].Pos()), g.ln(list[len(list)-1].End())
		if !slices.ContainsFunc(sub, func(b ExtractableBlock) bool { return b.StartLine == sL && b.EndLine == eL }) {
			if blk, ok := g.tryBlock(list, "slice", list[0].Pos(), list[len(list)-1].End(), prev, nxt, sc, false); ok {
				sub = append(sub, blk)
			}
		}
	}
	return sub
}
func (g *goExtractCtx) evalGoSwitch(sw ast.Stmt, kind string, body *ast.BlockStmt, caseOuter, outer map[string]uint8, depth, prev, nxt int, mustTerm bool, label string) []ExtractableBlock {
	var out []ExtractableBlock
	if !mustTerm {
		if blk, ok := g.tryBlock([]ast.Stmt{sw}, kind, sw.Pos(), sw.End(), prev, nxt, outer, false); ok {
			out = append(out, blk)
		}
	}
	if body == nil {
		return out
	}
	armMustTerm := mustTerm && isGoTerminating(sw, outer, label)
	for i, stmt := range body.List {
		nl := g.ln(body.Rbrace)
		if i+1 < len(body.List) {
			nl = g.ln(body.List[i+1].Pos())
		}
		out = append(out, g.evalCaseArm(sw, stmt, caseOuter, outer, nl, depth, armMustTerm)...)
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
	if !mustTerm {
		if bs, ok := last.(*ast.BranchStmt); ok && bs.Tok == token.BREAK && bs.Label == nil {
			nl, stmts = g.ln(bs.Pos()), stmts[:len(stmts)-1]
		}
	}
	if len(stmts) == 0 {
		return nil
	}
	if !mustTerm {
		if blk, ok := g.tryBlock(stmts, ck, stmts[0].Pos(), stmts[len(stmts)-1].End(), cL, nl, sc, true); ok {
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
		if as, ok := ts.Assign.(*ast.AssignStmt); ok && as.Tok == token.DEFINE && len(as.Lhs) == 1 {
			if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
				if slices.ContainsFunc(cc.List, func(e ast.Expr) bool { return exprUsesLocalType(e, caseOuter) }) {
					sc[id.Name] |= declLocalTypedVar
				}
			}
		}
	}
	return cc.Colon, cc.Body, sc, "switch-case"
}
func (g *goExtractCtx) tryBlock(stmts []ast.Stmt, kind string, pos, end token.Pos, prev, nxt int, outer map[string]uint8, sameBlock bool) (ExtractableBlock, bool) {
	sL, eL := g.ln(pos), g.ln(end)
	if span := eL - sL + 1; span >= extractBlockMinLines && span <= extractBlockMaxLines && sL > prev && eL < nxt && !g.commentStraddles(sL, eL) {
		if res := g.measure(stmts, pos, end, outer, sameBlock); !res.escaping && !res.sticky {
			return ExtractableBlock{sL, eL, span, kind, res.branches, res.mutations, res.reads, res.earlyExits}, true
		}
	}
	return ExtractableBlock{}, false
}
func (g *goExtractCtx) collectSlices(body *ast.BlockStmt, outer map[string]uint8, mustTerm bool) []ExtractableBlock {
	stmts, lbrace, rbrace, prefix, scanned := body.List, g.ln(body.Lbrace), g.ln(body.Rbrace), maps.Clone(outer), 0
	lastIdx := lastNonEmptyStmtIdx(stmts)
	var out []ExtractableBlock
	for i := 0; i < len(stmts); i++ {
		if mustTerm && i >= lastIdx {
			break
		}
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
			if bestJ, res := g.extendSlice(stmts, i, sL, rbrace, prefix, mustTerm, lastIdx); bestJ >= i && res.branches >= 2 {
				eL := g.ln(stmts[bestJ].End())
				out, i = append(out, ExtractableBlock{sL, eL, eL - sL + 1, "slice", res.branches, res.mutations, res.reads, res.earlyExits}), bestJ
			}
		}
	}
	return out
}
func (g *goExtractCtx) extendSlice(stmts []ast.Stmt, i, sL, rbrace int, prefix map[string]uint8, mustTerm bool, lastIdx int) (int, goCoupling) {
	bestJ, bestRes := -1, goCoupling{}
	for j := i; j < len(stmts); j++ {
		if mustTerm && j >= lastIdx {
			break
		}
		eL, nl := g.ln(stmts[j].End()), rbrace
		if j+1 < len(stmts) {
			nl = g.ln(stmts[j+1].Pos())
		}
		span := eL - sL + 1
		if span > extractBlockMaxLines || (span < extractBlockMinLines && g.measure([]ast.Stmt{stmts[j]}, stmts[j].Pos(), stmts[j].End(), prefix, true).sticky) {
			break
		}
		if span < extractBlockMinLines || eL >= nl || g.commentStraddles(sL, eL) {
			continue
		}
		res := g.measure(stmts[i:j+1], stmts[i].Pos(), stmts[j].End(), prefix, true)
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
	res := g.measure(stmts[end+1:], stmts[end+1].Pos(), stmts[len(stmts)-1].End(), tmp, true)
	return res.mutations > 0 || res.reads > 0
}

type goWalkState struct {
	ctx       *goExtractCtx
	outer     map[string]uint8
	labels    map[string]bool
	mut, read map[string]bool
	res       *goCoupling
}

func (g *goExtractCtx) measure(stmts []ast.Stmt, pos, end token.Pos, outer map[string]uint8, sameBlock bool) goCoupling {
	var res goCoupling
	labels := collectGoLabels(stmts)
	for lbl := range labels {
		if slices.ContainsFunc(g.gotos[lbl], func(p token.Pos) bool { return p < pos || p >= end }) {
			res.escaping = true
		}
	}
	w := &goWalkState{
		ctx:    g,
		outer:  outer,
		labels: labels,
		mut:    map[string]bool{},
		read:   map[string]bool{},
		res:    &res,
	}
	w.walkStmts(stmts, map[string]bool{}, sameBlock, 0, 0, false)
	res.mutations, res.reads = len(w.mut), len(w.read)
	return res
}

func collectGoLabels(stmts []ast.Stmt) map[string]bool {
	labels := map[string]bool{}
	for _, s := range stmts {
		ast.Inspect(s, func(n ast.Node) bool {
			if _, isFL := n.(*ast.FuncLit); isFL || n == nil {
				return false
			}
			if ls, ok := n.(*ast.LabeledStmt); ok && ls.Label != nil {
				labels[ls.Label.Name] = true
			}
			return true
		})
	}
	return labels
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
	case *ast.ExprStmt:
		w.walkExpr(s.X, local, inFL, false)
	case *ast.SendStmt:
		w.markMut(s.Chan, local)
		w.walkExpr(s.Chan, local, inFL, false)
		w.walkExpr(s.Value, local, inFL, false)
	case *ast.IncDecStmt:
		w.markMut(s.X, local)
		w.walkExpr(s.X, local, inFL, false)
	case *ast.AssignStmt:
		w.walkAssign(s, local, sameBlock, inFL)
	case *ast.DeclStmt:
		w.walkDecl(s.Decl, local, inFL)
	default:
		w.walkFlowOrCtrlStmt(stmt, local, loopD, swD, inFL)
	}
}

func (w *goWalkState) walkFlowOrCtrlStmt(stmt ast.Stmt, local map[string]bool, loopD, swD int, inFL bool) {
	switch s := stmt.(type) {
	case *ast.GoStmt:
		w.walkExpr(s.Call, local, inFL, false)
	case *ast.DeferStmt:
		w.res.sticky = w.res.sticky || !inFL
		w.walkExpr(s.Call, local, inFL, false)
	case *ast.ReturnStmt:
		if !inFL {
			w.res.sticky, w.res.earlyExits = true, w.res.earlyExits+1
		}
		w.walkExprs(s.Results, local, inFL, false)
	case *ast.BranchStmt:
		if !inFL && goBranchEscapes(s, w.labels, loopD, swD) {
			w.res.escaping, w.res.earlyExits = true, w.res.earlyExits+1
		}
	case *ast.IfStmt:
		w.walkIf(s, local, loopD, swD, inFL)
	case *ast.ForStmt:
		w.walkFor(s, local, loopD, swD, inFL)
	case *ast.RangeStmt:
		w.walkRange(s, local, loopD, swD, inFL)
	case *ast.SwitchStmt:
		w.walkSwitch(s, local, loopD, swD, inFL)
	case *ast.TypeSwitchStmt:
		w.walkTypeSwitch(s, local, loopD, swD, inFL)
	case *ast.SelectStmt:
		w.walkSelect(s, local, loopD, swD, inFL)
	}
}

func (w *goWalkState) walkAssign(s *ast.AssignStmt, local map[string]bool, sameBlock, inFL bool) {
	w.walkExprs(s.Rhs, local, inFL, false)
	if s.Tok == token.DEFINE {
		w.walkDefineLhs(s.Lhs, local, sameBlock)
		return
	}
	for _, lhs := range s.Lhs {
		w.markMut(lhs, local)
		w.walkExpr(lhs, local, inFL, false)
	}
}

func (w *goWalkState) walkDefineLhs(lhsExprs []ast.Expr, local map[string]bool, sameBlock bool) {
	for _, lhs := range lhsExprs {
		id, ok := lhs.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		if sameBlock && w.outer[id.Name]&declInBlock != 0 && !local[id.Name] {
			w.mut[id.Name] = true
			if w.outer[id.Name]&declLocalTypedVar != 0 {
				w.res.sticky = true
			}
		} else {
			local[id.Name] = true
		}
	}
}

func (w *goWalkState) walkDecl(d ast.Decl, local map[string]bool, inFL bool) {
	gd, ok := d.(*ast.GenDecl)
	if !ok {
		return
	}
	for _, spec := range gd.Specs {
		switch sp := spec.(type) {
		case *ast.ValueSpec:
			w.walkValueSpec(sp, local, inFL, gd.Tok == token.CONST)
		case *ast.TypeSpec:
			if sp.Name != nil && sp.Name.Name != "_" {
				local[sp.Name.Name] = true
			}
			w.walkExpr(sp.Type, local, inFL, false)
		}
	}
}

func (w *goWalkState) walkValueSpec(sp *ast.ValueSpec, local map[string]bool, inFL, isConst bool) {
	w.walkExpr(sp.Type, local, inFL, false)
	w.walkExprs(sp.Values, local, inFL, isConst)
	for _, id := range sp.Names {
		if id != nil && id.Name != "_" {
			local[id.Name] = true
		}
	}
}

func (w *goWalkState) walkIf(s *ast.IfStmt, local map[string]bool, loopD, swD int, inFL bool) {
	w.res.branches++
	sc := maps.Clone(local)
	w.walkStmt(s.Init, sc, false, loopD, swD, inFL)
	w.walkExpr(s.Cond, sc, inFL, false)
	if s.Body != nil {
		w.walkStmts(s.Body.List, maps.Clone(sc), false, loopD, swD, inFL)
	}
	w.walkStmt(s.Else, sc, false, loopD, swD, inFL)
}

func (w *goWalkState) walkFor(s *ast.ForStmt, local map[string]bool, loopD, swD int, inFL bool) {
	w.res.branches++
	sc := maps.Clone(local)
	w.walkStmt(s.Init, sc, false, loopD, swD, inFL)
	w.walkExpr(s.Cond, sc, inFL, false)
	w.walkStmt(s.Post, sc, false, loopD, swD, inFL)
	if s.Body != nil {
		w.walkStmts(s.Body.List, maps.Clone(sc), false, loopD+1, swD, inFL)
	}
}

func (w *goWalkState) walkRange(s *ast.RangeStmt, local map[string]bool, loopD, swD int, inFL bool) {
	w.res.branches++
	w.walkExpr(s.X, local, inFL, false)
	sc := maps.Clone(local)
	if s.Tok == token.DEFINE {
		for _, e := range []ast.Expr{s.Key, s.Value} {
			if id, ok := e.(*ast.Ident); ok && id.Name != "_" {
				sc[id.Name] = true
			}
		}
	} else {
		for _, e := range []ast.Expr{s.Key, s.Value} {
			if e != nil {
				w.markMut(e, sc)
				w.walkExpr(e, sc, inFL, false)
			}
		}
	}
	if s.Body != nil {
		w.walkStmts(s.Body.List, maps.Clone(sc), false, loopD+1, swD, inFL)
	}
}

func (w *goWalkState) walkSwitch(s *ast.SwitchStmt, local map[string]bool, loopD, swD int, inFL bool) {
	sc := maps.Clone(local)
	w.walkStmt(s.Init, sc, false, loopD, swD, inFL)
	w.walkExpr(s.Tag, sc, inFL, false)
	if s.Body == nil {
		return
	}
	for _, st := range s.Body.List {
		cc, ok := st.(*ast.CaseClause)
		if !ok {
			continue
		}
		if cc.List != nil {
			w.res.branches++
		}
		w.walkExprs(cc.List, sc, inFL, false)
		w.walkStmts(cc.Body, maps.Clone(sc), false, loopD, swD+1, inFL)
	}
}

func (w *goWalkState) walkTypeSwitch(s *ast.TypeSwitchStmt, local map[string]bool, loopD, swD int, inFL bool) {
	sc := maps.Clone(local)
	w.walkStmt(s.Init, sc, false, loopD, swD, inFL)
	tsVar := w.walkTypeSwitchAssign(s.Assign, sc, inFL)
	if s.Body == nil {
		return
	}
	for _, st := range s.Body.List {
		cc, ok := st.(*ast.CaseClause)
		if !ok {
			continue
		}
		if cc.List != nil {
			w.res.branches++
		}
		w.walkExprs(cc.List, sc, inFL, false)
		caseSc := maps.Clone(sc)
		if tsVar != "" {
			caseSc[tsVar] = true
		}
		w.walkStmts(cc.Body, caseSc, false, loopD, swD+1, inFL)
	}
}

func (w *goWalkState) walkTypeSwitchAssign(assign ast.Stmt, sc map[string]bool, inFL bool) string {
	switch a := assign.(type) {
	case *ast.ExprStmt:
		w.walkExpr(a.X, sc, inFL, false)
	case *ast.AssignStmt:
		w.walkExprs(a.Rhs, sc, inFL, false)
		if a.Tok == token.DEFINE && len(a.Lhs) == 1 {
			if id, ok := a.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
				return id.Name
			}
		}
	}
	return ""
}

func (w *goWalkState) walkSelect(s *ast.SelectStmt, local map[string]bool, loopD, swD int, inFL bool) {
	if s.Body == nil {
		return
	}
	for _, st := range s.Body.List {
		cc, ok := st.(*ast.CommClause)
		if !ok {
			continue
		}
		if cc.Comm != nil {
			w.res.branches++
		}
		caseSc := maps.Clone(local)
		w.walkStmt(cc.Comm, caseSc, false, loopD, swD+1, inFL)
		w.walkStmts(cc.Body, caseSc, false, loopD, swD+1, inFL)
	}
}

func (w *goWalkState) walkExprs(exprs []ast.Expr, local map[string]bool, inFL, inConst bool) {
	for _, e := range exprs {
		w.walkExpr(e, local, inFL, inConst)
	}
}

func (w *goWalkState) walkFieldTypes(fl *ast.FieldList, local map[string]bool, inFL, inConst bool) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		w.walkExpr(f.Type, local, inFL, inConst)
	}
}

func (w *goWalkState) walkExpr(expr ast.Expr, local map[string]bool, inFL, inConst bool) {
	if expr == nil {
		return
	}
	switch x := expr.(type) {
	case *ast.Ident:
		w.visitIdent(x, local, inConst)
	case *ast.FuncLit:
		w.walkFuncLit(x, local, inConst)
	case *ast.CompositeLit:
		w.walkCompositeLit(x, local, inFL, inConst)
	case *ast.CallExpr:
		w.ctx.checkGoCall(x, w.outer, local, w.mut, w.res, inFL)
		w.walkExpr(x.Fun, local, inFL, inConst)
		w.walkExprs(x.Args, local, inFL, inConst)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			w.markMut(x.X, local)
		}
		w.walkExpr(x.X, local, inFL, inConst)
	case *ast.BinaryExpr:
		if x.Op == token.LAND || x.Op == token.LOR {
			w.res.branches++
		}
		w.walkExpr(x.X, local, inFL, inConst)
		w.walkExpr(x.Y, local, inFL, inConst)
	case *ast.SelectorExpr:
		w.checkRuntimeCaller(x, local)
		w.walkExpr(x.X, local, inFL, inConst)
	case *ast.ParenExpr:
		w.walkExpr(x.X, local, inFL, inConst)
	case *ast.StarExpr:
		w.walkExpr(x.X, local, inFL, inConst)
	case *ast.Ellipsis:
		w.walkExpr(x.Elt, local, inFL, inConst)
	default:
		w.walkCompoundExpr(expr, local, inFL, inConst)
	}
}

// checkRuntimeCaller marks the block sticky when it references
// runtime.Caller/Callers under any import name: a new helper frame changes the
// caller they observe. Uses as function values and inside function literals
// count too, since those may run with the helper's frame on the stack.
func (w *goWalkState) checkRuntimeCaller(sel *ast.SelectorExpr, local map[string]bool) {
	pkg, ok := unwrapParens(sel.X).(*ast.Ident)
	if ok && isGoCallerFunc(sel.Sel.Name) && w.ctx.runtimeNames[pkg.Name] && w.outer[pkg.Name] == 0 && !local[pkg.Name] {
		w.res.sticky = true
	}
}

func (w *goWalkState) visitIdent(x *ast.Ident, local map[string]bool, inConst bool) {
	if x.Name == "_" || local[x.Name] {
		return
	}
	flags := w.outer[x.Name]
	if flags == 0 && w.ctx.runtimeDot && isGoCallerFunc(x.Name) {
		w.res.sticky = true
	}
	if flags&(declLocalType|declLocalTypedVar) != 0 || (inConst && flags&declLocalConst != 0) {
		w.res.sticky = true
	}
	if flags&(declVar|declLocalType) != 0 {
		w.read[x.Name] = true
	}
}

func (w *goWalkState) walkCompoundExpr(expr ast.Expr, local map[string]bool, inFL, inConst bool) {
	switch x := expr.(type) {
	case *ast.IndexExpr:
		w.walkExpr(x.X, local, inFL, inConst)
		w.walkExpr(x.Index, local, inFL, inConst)
	case *ast.IndexListExpr:
		w.walkExpr(x.X, local, inFL, inConst)
		w.walkExprs(x.Indices, local, inFL, inConst)
	case *ast.SliceExpr:
		w.walkExpr(x.X, local, inFL, inConst)
		w.walkExpr(x.Low, local, inFL, inConst)
		w.walkExpr(x.High, local, inFL, inConst)
		w.walkExpr(x.Max, local, inFL, inConst)
	case *ast.TypeAssertExpr:
		w.walkExpr(x.X, local, inFL, inConst)
		w.walkExpr(x.Type, local, inFL, inConst)
	case *ast.KeyValueExpr:
		w.walkExpr(x.Key, local, inFL, inConst)
		w.walkExpr(x.Value, local, inFL, inConst)
	case *ast.ArrayType:
		w.walkExpr(x.Len, local, inFL, true)
		w.walkExpr(x.Elt, local, inFL, inConst)
	case *ast.MapType:
		w.walkExpr(x.Key, local, inFL, inConst)
		w.walkExpr(x.Value, local, inFL, inConst)
	case *ast.ChanType:
		w.walkExpr(x.Value, local, inFL, inConst)
	case *ast.StructType:
		w.walkFieldTypes(x.Fields, local, inFL, inConst)
	case *ast.InterfaceType:
		w.walkFieldTypes(x.Methods, local, inFL, inConst)
	case *ast.FuncType:
		w.walkFieldTypes(x.TypeParams, local, inFL, inConst)
		w.walkFieldTypes(x.Params, local, inFL, inConst)
		w.walkFieldTypes(x.Results, local, inFL, inConst)
	}
}

func (w *goWalkState) walkFuncLit(x *ast.FuncLit, local map[string]bool, inConst bool) {
	flLocal := maps.Clone(local)
	if x.Type != nil {
		w.walkFieldTypes(x.Type.Params, local, true, inConst)
		w.walkFieldTypes(x.Type.Results, local, true, inConst)
		bindFieldNames(x.Type.Params, flLocal)
		bindFieldNames(x.Type.Results, flLocal)
	}
	if x.Body != nil {
		w.walkStmts(x.Body.List, flLocal, false, 0, 0, true)
	}
}

func bindFieldNames(fl *ast.FieldList, dst map[string]bool) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		for _, id := range f.Names {
			if id != nil && id.Name != "_" {
				dst[id.Name] = true
			}
		}
	}
}

func (w *goWalkState) walkCompositeLit(x *ast.CompositeLit, local map[string]bool, inFL, inConst bool) {
	w.walkExpr(x.Type, local, inFL, inConst)
	switch unwrapParens(x.Type).(type) {
	case *ast.ArrayType:
		w.walkCompositeElts(x.Elts, local, inFL, inConst, true, false)
	case *ast.MapType:
		w.walkExprs(x.Elts, local, inFL, inConst)
	default:
		w.walkCompositeElts(x.Elts, local, inFL, inConst, false, true)
	}
}

func (w *goWalkState) walkCompositeElts(elts []ast.Expr, local map[string]bool, inFL, inConst, keyInConst, skipIdentKey bool) {
	for _, elt := range elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			w.walkExpr(elt, local, inFL, inConst)
			continue
		}
		if _, isIdent := kv.Key.(*ast.Ident); !skipIdentKey || !isIdent {
			w.walkExpr(kv.Key, local, inFL, keyInConst || inConst)
		}
		w.walkExpr(kv.Value, local, inFL, inConst)
	}
}

func (w *goWalkState) markMut(e ast.Expr, local map[string]bool) {
	if name := goRootIdent(e); name != "" && !local[name] && w.outer[name]&declVar != 0 {
		w.mut[name] = true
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
