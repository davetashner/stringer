// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"maps"
	"regexp"
	"strings"
)

type rxLine struct {
	lineNo, indent, openB, closeB int
	clean                         string
	blank, inStr, cont            bool
}
type rxStmt struct {
	start, end     int
	kind           string
	clauses, cases [][2]int
}

var (
	rxIdentRe    = regexp.MustCompile(`\b[A-Za-z_$][A-Za-z0-9_$]*\b`)
	rxPyLogicRe  = regexp.MustCompile(`\b(?:and|or)\b`)
	rxPyCtrlRe   = regexp.MustCompile(`^(?:async\s+)?(if|for|while|try|with|match)\b`)
	rxPyContRe   = regexp.MustCompile(`^(elif|else|except|finally)\b`)
	rxPyBindRe   = regexp.MustCompile(`(?:\bas\s+([A-Za-z_]\w*))|(?:\b([A-Za-z_]\w*)\s*:=)`)
	rxJSCtrlRe   = regexp.MustCompile(`^(?:[A-Za-z_$]\w*\s*:\s*)?(if|for|while|do|switch|try)\b`)
	rxJSDeclRe   = regexp.MustCompile(`\b(const|let|var)\s+([^=;\n]+?)(?:=|\s+(?:of|in)\s+|;|$)`)
	rxJSCaseRe   = regexp.MustCompile(`^(?:case\b|default\s*:)`)
	rxJSIncDecRe = regexp.MustCompile(`(?:\+\+|--)\s*([A-Za-z_$]\w*)|\b([A-Za-z_$]\w*)(?:\s*(?:\.\w+|\[[^\]]*\]))*\s*(?:\+\+|--)`)
	rxMethodRe   = regexp.MustCompile(`\b([A-Za-z_$]\w*)(?:\.[A-Za-z_$]\w*|\[[^\]]*\])*\.([A-Za-z_$]\w*)\s*\(`)
	rxBuiltinMut = regexp.MustCompile(`\b(?:Object\.(?:assign|defineProperty)|Reflect\.(?:set|deleteProperty)|setattr|delattr|del|delete)\s*(?:\(\s*)?([A-Za-z_$]\w*)`)
	rxExitRe     = regexp.MustCompile(`^(return|yield|break|continue)\b(.*)$`)
	rxGenRe      = regexp.MustCompile(`<[^<>]*>`)
	rxAliasRe    = regexp.MustCompile(`\b[A-Za-z_$]\w*\s*:\s*([A-Za-z_$]\w*)`)
	rxTypeRe     = regexp.MustCompile(`:\s*[^,=)\]}]+`)
	rxDefRe      = regexp.MustCompile(`=\s*[^,)\]}]+`)
	pyMutSet     = rxWords("append extend insert pop remove clear sort reverse update setdefault add discard popitem write writelines close flush reset put send set delete inc dec")
	jsMutSet     = rxWords("push pop shift unshift splice sort reverse fill copyWithin set delete add clear append remove insert write close flush reset update assign inc dec")
	rxKeySet     = rxWords("if else elif for while do switch case default try catch except finally with match return yield break continue pass raise throw new typeof instanceof in of is not and or as from import def class function const let var async await lambda true false null undefined True False None global nonlocal del delete void")
)

func rxWords(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

func extractRegexBlocks(lines []string, startIdx, endIdx int, ext string) []ExtractableBlock {
	isPy := ext == ".py"
	if endIdx <= startIdx || startIdx < 0 || endIdx >= len(lines) || (!isPy && !isJSExt(ext)) {
		return nil
	}
	rx := prepRxLines(lines[startIdx:endIdx+1], startIdx+1, ext, isPy)
	params, bodyStart := parseRxParams(rx, isPy)
	bodyEnd := len(rx) - 1
	if !isPy {
		bodyEnd--
	}
	if bodyStart >= bodyEnd {
		return nil
	}
	if sel := selectExtractableBlocks(collectRxBlocks(rx, bodyStart, bodyEnd, bodyEnd, params, 0, isPy)); len(sel) > 0 {
		return sel
	}
	return selectExtractableBlocks(collectRxSlices(rx, bodyStart, bodyEnd, params, isPy))
}

func prepRxLines(raw []string, firstLine int, ext string, isPy bool) []rxLine {
	out, triQ, inBlk, prevCont, pDepth := make([]rxLine, len(raw)), "", false, false, 0
	for i, line := range raw {
		rl := rxLine{lineNo: firstLine + i, indent: leadingSpaces(line)}
		if isPy {
			rl.inStr, rl.cont = triQ != "", pDepth > 0 || prevCont
			rl.clean, triQ = cleanPyTri(line, triQ)
			pDepth = max(0, pDepth+strings.Count(rl.clean, "(")+strings.Count(rl.clean, "[")+strings.Count(rl.clean, "{")-strings.Count(rl.clean, ")")-strings.Count(rl.clean, "]")-strings.Count(rl.clean, "}"))
			prevCont = strings.HasSuffix(strings.TrimRight(rl.clean, " \t"), "\\")
		} else {
			rl.inStr = inBlk
			rl.clean, inBlk = cleanJSBlk(line, ext, inBlk)
			rl.openB, rl.closeB = strings.Count(rl.clean, "{"), strings.Count(rl.clean, "}")
		}
		rl.blank = strings.TrimSpace(rl.clean) == ""
		out[i] = rl
	}
	return out
}

func cleanPyTri(line, triQ string) (string, string) {
	if triQ != "" {
		if idx := strings.Index(line, triQ); idx >= 0 {
			return cleanPyTri(line[idx+3:], "")
		}
		return "", triQ
	}
	for _, q := range []string{`"""`, `'''`} {
		if idx := strings.Index(line, q); idx >= 0 && !strings.Contains(line[:idx], "#") {
			before := stripStringsAndComments(line[:idx], ".py")
			if end := strings.Index(line[idx+3:], q); end >= 0 {
				rest, nq := cleanPyTri(line[idx+end+6:], "")
				return before + " " + rest, nq
			}
			return before, q
		}
	}
	return stripStringsAndComments(line, ".py"), ""
}

func cleanJSBlk(line, ext string, inBlk bool) (string, bool) {
	if inBlk {
		if idx := strings.Index(line, "*/"); idx >= 0 {
			return cleanJSBlk(line[idx+2:], ext, false)
		}
		return "", true
	}
	c := stripStringsAndComments(line, ext)
	if idx := strings.Index(line, "/*"); idx >= 0 && !strings.Contains(line[:idx], "//") && !strings.Contains(line[idx+2:], "*/") {
		return c, true
	}
	return c, false
}

func parseRxParams(rx []rxLine, isPy bool) (map[string]bool, int) {
	params, endHdr, pDepth, hdr := map[string]bool{}, 0, 0, ""
	for i, l := range rx {
		hdr, endHdr = hdr+l.clean+" ", i
		pDepth += strings.Count(l.clean, "(") - strings.Count(l.clean, ")")
		if (isPy && pDepth <= 0 && strings.Contains(l.clean, ":")) || (!isPy && l.openB > 0) {
			break
		}
	}
	if s, e := strings.IndexByte(hdr, '('), strings.LastIndexByte(hdr, ')'); s >= 0 && e > s {
		for _, id := range rxBindings(hdr[s+1:e], true) {
			params[id] = true
		}
	}
	if !isPy {
		params["this"] = true
	}
	return params, endHdr + 1
}

func rxBindings(raw string, stripTypes bool) []string {
	s := rxDefRe.ReplaceAllString(rxGenRe.ReplaceAllString(rxGenRe.ReplaceAllString(raw, ""), ""), "")
	if stripTypes && !strings.Contains(s, "{") {
		s = rxTypeRe.ReplaceAllString(s, "")
	} else if !stripTypes {
		s = rxAliasRe.ReplaceAllString(s, "$1")
	} else if idx := strings.LastIndexByte(s, '}'); idx >= 0 {
		s = rxAliasRe.ReplaceAllString(s[:idx+1], "$1") + rxTypeRe.ReplaceAllString(s[idx+1:], "")
	}
	var out []string
	for _, id := range rxIdentRe.FindAllString(s, -1) {
		if !rxKeySet[id] {
			out = append(out, id)
		}
	}
	return out
}

func parseRxStmts(rx []rxLine, from, to int, isPy bool) []rxStmt {
	if isPy {
		return parsePyStmts(rx, from, to)
	}
	return parseJSStmts(rx, from, to)
}

func parsePyStmts(rx []rxLine, from, to int) []rxStmt {
	base, stmts := -1, []rxStmt(nil)
	for i := from; i <= to && base < 0; i++ {
		if !rx[i].blank && !rx[i].inStr && !rx[i].cont {
			base = rx[i].indent
		}
	}
	for i := from; base >= 0 && i <= to; {
		if rx[i].blank || rx[i].inStr || rx[i].cont || rx[i].indent != base {
			i++
		} else if m := rxPyCtrlRe.FindStringSubmatch(strings.TrimSpace(rx[i].clean)); m != nil {
			st := pyCompound(rx, i, to, base, m[1])
			stmts, i = append(stmts, st), st.end+1
		} else {
			end := pyEnd(rx, i, to, base)
			stmts, i = append(stmts, rxStmt{start: i, end: end}), end+1
		}
	}
	return stmts
}

func pyEnd(rx []rxLine, start, to, base int) int {
	end := start
	for j := start + 1; j <= to && (rx[j].inStr || rx[j].cont || rx[j].blank || rx[j].indent > base); j++ {
		if !rx[j].blank {
			end = j
		}
	}
	return end
}

func pyCompound(rx []rxLine, start, to, base int, kind string) rxStmt {
	st := rxStmt{start: start, end: start, kind: kind}
	for cur := start; ; {
		bs := cur + 1
		for ; bs <= to && rx[bs].cont; bs++ {
		}
		end := pyEnd(rx, cur, to, base)
		if bs <= end {
			st.clauses = append(st.clauses, [2]int{bs, end})
		}
		st.end = end
		nxt := rxNext(rx, end+1, to)
		if nxt < 0 || rx[nxt].indent != base || !pyValidCont(kind, rxPyContRe.FindString(strings.TrimSpace(rx[nxt].clean))) {
			break
		}
		cur = nxt
	}
	if kind == "match" && len(st.clauses) > 0 {
		st.cases = pyMatchCases(rx, st.clauses[0][0], st.clauses[0][1])
	}
	return st
}

func pyValidCont(kind, c string) bool {
	return (kind == "if" && (c == "elif" || c == "else")) || ((kind == "for" || kind == "while") && c == "else") || (kind == "try" && (c == "except" || c == "else" || c == "finally"))
}

func pyMatchCases(rx []rxLine, from, to int) [][2]int {
	var cases [][2]int
	for _, cs := range parsePyStmts(rx, from, to) {
		if bs := rxNext(rx, cs.start+1, cs.end); bs >= 0 && strings.HasPrefix(strings.TrimSpace(rx[cs.start].clean), "case ") {
			cases = append(cases, [2]int{bs, cs.end})
		}
	}
	return cases
}

func parseJSStmts(rx []rxLine, from, to int) []rxStmt {
	var stmts []rxStmt
	for i := from; i <= to; {
		if rx[i].blank {
			i++
			continue
		}
		trim := strings.TrimSpace(rx[i].clean)
		if !strings.HasPrefix(trim, "}") && rxJSCtrlRe.MatchString(trim) {
			st := jsCompound(rx, i, to, rxJSCtrlRe.FindStringSubmatch(trim)[1])
			stmts, i = append(stmts, st), st.end+1
			continue
		}
		end := jsSimpleEnd(rx, i, to)
		stmts, i = append(stmts, rxStmt{start: i, end: end}), end+1
	}
	return stmts
}

func jsSimpleEnd(rx []rxLine, i, to int) int {
	for j, d := i, 0; j <= to; j++ {
		if d += rx[j].openB - rx[j].closeB; d <= 0 && (rx[j].openB > 0 || strings.HasSuffix(strings.TrimSpace(rx[j].clean), ";") || j > i || j == to) {
			return j
		}
	}
	return i
}

func jsCompound(rx []rxLine, start, to int, kind string) rxStmt {
	st := rxStmt{start: start, end: start, kind: kind}
	for cur := start; ; {
		oL, cL := jsBraceSpan(rx, cur, to)
		if oL < 0 {
			st.end = cur
			break
		}
		if oL+1 <= cL-1 {
			st.clauses = append(st.clauses, [2]int{oL + 1, cL - 1})
		}
		if st.end = cL; kind != "if" && kind != "try" {
			break
		}
		if cur = jsNextCont(rx, cL, to, kind); cur < 0 {
			break
		}
	}
	if kind == "switch" && len(st.clauses) > 0 {
		st.cases = jsSwitchCases(rx, st.clauses[0][0], st.clauses[0][1])
	}
	return st
}

func jsBraceSpan(rx []rxLine, start, to int) (int, int) {
	openL, d := -1, 0
	for j := start; j <= to; j++ {
		s := rx[j].clean
		if j == start && strings.HasPrefix(strings.TrimSpace(s), "}") {
			s = s[strings.IndexByte(s, '}')+1:]
		}
		if openL, d = stepBraces(s, j, openL, d); openL >= 0 && d == 0 {
			return openL, j
		}
	}
	return -1, -1
}

func stepBraces(s string, idx, openL, d int) (int, int) {
	for _, ch := range s {
		if ch == '{' {
			if openL < 0 {
				openL = idx
			}
			d++
		} else if ch == '}' && openL >= 0 {
			if d--; d == 0 {
				return openL, 0
			}
		}
	}
	return openL, d
}

func jsNextCont(rx []rxLine, cL, to int, kind string) int {
	ok := func(s string) bool {
		return (kind == "if" && strings.HasPrefix(s, "else")) || (kind == "try" && (strings.HasPrefix(s, "catch") || strings.HasPrefix(s, "finally")))
	}
	rest := strings.TrimSpace(rx[cL].clean[strings.LastIndexByte(rx[cL].clean, '}')+1:])
	if ok(rest) {
		return cL
	}
	if rest == "" {
		if nxt := rxNext(rx, cL+1, to); nxt >= 0 && ok(strings.TrimSpace(rx[nxt].clean)) {
			return nxt
		}
	}
	return -1
}

func jsSwitchCases(rx []rxLine, from, to int) [][2]int {
	var labels []int
	for i, d := from, 0; i <= to; i++ {
		if d == 0 && rxJSCaseRe.MatchString(strings.TrimSpace(rx[i].clean)) {
			labels = append(labels, i)
		}
		d += rx[i].openB - rx[i].closeB
	}
	var cases [][2]int
	for idx, lbl := range labels {
		e := to
		if idx+1 < len(labels) {
			e = labels[idx+1] - 1
		}
		if s, end := trimCaseArm(rx, lbl+1, e); s >= 0 && end >= s {
			cases = append(cases, [2]int{s, end})
		}
	}
	return cases
}

func trimCaseArm(rx []rxLine, from, e int) (int, int) {
	s := rxNext(rx, from, e)
	if s < 0 {
		return -1, -1
	}
	for ; e >= s && rx[e].blank; e-- {
	}
	if e >= s && (strings.TrimSpace(rx[e].clean) == "break;" || strings.TrimSpace(rx[e].clean) == "break") {
		for e--; e >= s && rx[e].blank; e-- {
		}
	}
	return s, e
}

func collectRxBlocks(rx []rxLine, from, to, bodyEnd int, outer map[string]bool, depth int, isPy bool) []ExtractableBlock {
	var out []ExtractableBlock
	vis := maps.Clone(outer)
	for _, st := range parseRxStmts(rx, from, to, isPy) {
		if st.kind != "" {
			out = append(out, evalRxStmt(rx, st, bodyEnd, vis, depth, isPy)...)
		}
		recordRxOuter(rx, st.start, st.end, vis, isPy)
	}
	return out
}

func evalRxStmt(rx []rxLine, st rxStmt, bodyEnd int, vis map[string]bool, depth int, isPy bool) []ExtractableBlock {
	var out []ExtractableBlock
	if blk, ok := tryRxBlock(rx, st.start, st.end, bodyEnd, st.kind, vis, isPy); ok {
		out = append(out, blk)
	} else if len(st.cases) == 0 && depth < 2 && st.end-st.start+1 >= extractBlockMinLines {
		for _, cl := range st.clauses {
			out = append(out, collectRxBlocks(rx, cl[0], cl[1], bodyEnd, vis, depth+1, isPy)...)
		}
	}
	ck := map[bool]string{true: "match-case", false: "switch-case"}[isPy]
	for _, cs := range st.cases {
		if blk, ok := tryRxBlock(rx, cs[0], cs[1], bodyEnd, ck, vis, isPy); ok {
			out = append(out, blk)
		} else if depth < 2 && cs[1]-cs[0]+1 >= extractBlockMinLines {
			out = append(out, collectRxBlocks(rx, cs[0], cs[1], bodyEnd, vis, depth+1, isPy)...)
		}
	}
	return out
}

func collectRxSlices(rx []rxLine, bodyStart, bodyEnd int, params map[string]bool, isPy bool) []ExtractableBlock {
	stmts, vis, scanned := parseRxStmts(rx, bodyStart, bodyEnd, isPy), maps.Clone(params), 0
	var out []ExtractableBlock
	for i := 0; i < len(stmts); i++ {
		if stmts[i].kind == "" {
			continue
		}
		for ; scanned < i; scanned++ {
			recordRxOuter(rx, stmts[scanned].start, stmts[scanned].end, vis, isPy)
		}
		if bestJ, best := extendRxSlice(rx, stmts, i, bodyEnd, vis, isPy); bestJ >= i && best.Branches >= 2 {
			out, i = append(out, best), bestJ
		}
	}
	return out
}

func extendRxSlice(rx []rxLine, stmts []rxStmt, i, bodyEnd int, vis map[string]bool, isPy bool) (int, ExtractableBlock) {
	bestJ, best := -1, ExtractableBlock{}
	for j := i; j < len(stmts); j++ {
		s, e := rx[stmts[i].start].lineNo, rx[stmts[j].end].lineNo
		span := e - s + 1
		if span > extractBlockMaxLines {
			break
		}
		if span < extractBlockMinLines {
			continue
		}
		br, mut, rd, ex, sticky, esc := measureRx(rx, stmts[i].start, stmts[j].end, bodyEnd, vis, isPy, true)
		if sticky {
			break
		}
		if esc {
			continue
		}
		bestJ, best = j, ExtractableBlock{s, e, span, "slice", br, mut, rd, ex}
		if span >= 80 {
			break
		}
	}
	return bestJ, best
}

func tryRxBlock(rx []rxLine, start, end, bodyEnd int, kind string, outer map[string]bool, isPy bool) (ExtractableBlock, bool) {
	if span := rx[end].lineNo - rx[start].lineNo + 1; span >= extractBlockMinLines && span <= extractBlockMaxLines {
		if br, mut, rd, ex, sticky, esc := measureRx(rx, start, end, bodyEnd, outer, isPy, false); !sticky && !esc {
			return ExtractableBlock{rx[start].lineNo, rx[end].lineNo, span, kind, br, mut, rd, ex}, true
		}
	}
	return ExtractableBlock{}, false
}

func measureRx(rx []rxLine, start, end, bodyEnd int, outer map[string]bool, isPy, isSlice bool) (br, mutCnt, rdCnt, ex int, sticky, esc bool) {
	mut, read, local, newB := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	var nestFn, loopStk []int
	for i, bDepth := start, 0; i <= end; i++ {
		l := rx[i]
		if l.blank || l.inStr {
			continue
		}
		trim, lvl := strings.TrimSpace(l.clean), bDepth
		if isPy {
			lvl = l.indent
		}
		nestFn, loopStk = popStack(nestFn, lvl), popStack(loopStk, lvl)
		if isRxNested(trim, isPy) {
			nestFn = append(nestFn, lvl)
			if isPy {
				continue
			}
		}
		br += rxLineBranches(l.clean, isPy)
		if len(nestFn) == 0 {
			loopStk = maybePushLoop(loopStk, trim, lvl, isPy)
			sticky, esc, ex = checkRxExit(trim, len(loopStk) > 0, isPy, sticky, esc, ex)
			scanRxLine(trim, outer, local, newB, mut, read, isPy)
		} else {
			scanRxMuts(trim, outer, map[string]bool{}, mut, isPy, true)
		}
		bDepth += l.openB - l.closeB
	}
	if rxCheckEscaping(rx, end+1, bodyEnd, newB, mut, isSlice) {
		esc = true
	}
	return br, len(mut), len(read), ex, sticky, esc
}

func rxCheckEscaping(rx []rxLine, from, to int, newB, mut map[string]bool, isSlice bool) bool {
	if len(newB) == 0 || from > to {
		return false
	}
	after := map[string]bool{}
	for i := from; i <= to; i++ {
		if !rx[i].blank && !rx[i].inStr {
			for _, id := range rxBareIdents(rx[i].clean) {
				after[id] = true
			}
		}
	}
	for id := range newB {
		if after[id] && isSlice {
			return true
		}
		if after[id] {
			mut[id] = true
		}
	}
	return false
}

func scanRxLine(trim string, outer, local, newB, mut, read map[string]bool, isPy bool) {
	decls, assigns, isVar := rxLineAssigns(trim, isPy)
	for _, id := range decls {
		if (isVar && outer[id] && !local[id]) || (isPy && outer[id]) {
			mut[id] = true
		} else {
			newB[id] = true
			if !isPy {
				local[id] = true
			}
		}
	}
	for _, id := range assigns {
		if outer[id] && !local[id] {
			mut[id] = true
		}
	}
	scanRxMuts(trim, outer, local, mut, isPy, false)
	for _, id := range rxBareIdents(trim) {
		if outer[id] && !local[id] {
			read[id] = true
		}
	}
}

func scanRxMuts(trim string, outer, local, mut map[string]bool, isPy, nested bool) {
	if nested && isPy && (strings.HasPrefix(trim, "nonlocal ") || strings.HasPrefix(trim, "global ")) {
		for _, id := range rxIdentRe.FindAllString(trim[strings.IndexByte(trim, ' '):], -1) {
			if outer[id] {
				mut[id] = true
			}
		}
	}
	mset := map[bool]map[string]bool{true: pyMutSet, false: jsMutSet}[isPy]
	for _, m := range rxMethodRe.FindAllStringSubmatch(trim, -1) {
		if outer[m[1]] && !local[m[1]] && mset[m[2]] {
			mut[m[1]] = true
		}
	}
	for _, m := range rxBuiltinMut.FindAllStringSubmatch(trim, -1) {
		if outer[m[1]] && !local[m[1]] {
			mut[m[1]] = true
		}
	}
}

func rxLineAssigns(trim string, isPy bool) (decls, assigns []string, isVar bool) {
	if isPy {
		return rxPyAssigns(trim)
	}
	if m := rxJSDeclRe.FindStringSubmatch(trim); m != nil {
		return rxBindings(m[2], true), nil, m[1] == "var"
	}
	if lhs := splitRxLHS(trim); lhs != "" {
		if strings.HasPrefix(lhs, "[") || strings.HasPrefix(lhs, "{") || strings.HasPrefix(lhs, "(") {
			assigns = append(assigns, rxBindings(strings.Trim(lhs, "()"), false)...)
		} else if id := rxIdentRe.FindString(lhs); id != "" && !rxKeySet[id] {
			assigns = append(assigns, id)
		}
	}
	for _, m := range rxJSIncDecRe.FindAllStringSubmatch(trim, -1) {
		if id := m[1] + m[2]; id != "" {
			assigns = append(assigns, id)
		}
	}
	return nil, assigns, false
}

func rxPyAssigns(trim string) (decls, assigns []string, isVar bool) {
	raw := ""
	if strings.HasPrefix(trim, "for ") || strings.HasPrefix(trim, "async for ") {
		if rest := strings.TrimPrefix(strings.TrimPrefix(trim, "async "), "for "); strings.Index(rest, " in ") > 0 {
			raw = rest[:strings.Index(rest, " in ")]
		}
	} else if lhs := splitRxLHS(trim); lhs != "" {
		raw = rxTypeRe.ReplaceAllString(lhs, "")
	}
	for _, p := range strings.Split(strings.Trim(strings.TrimSpace(raw), "()[]"), ",") {
		if id := rxIdentRe.FindString(strings.TrimLeft(strings.TrimSpace(p), "*")); id != "" && !rxKeySet[id] {
			if strings.ContainsAny(p, ".[") {
				assigns = append(assigns, id)
			} else {
				decls = append(decls, id)
			}
		}
	}
	for _, m := range rxPyBindRe.FindAllStringSubmatch(trim, -1) {
		if id := m[1] + m[2]; id != "" {
			decls = append(decls, id)
		}
	}
	return decls, assigns, false
}

func splitRxLHS(trim string) string {
	for i, d := 0, 0; i < len(trim); i++ {
		if d == 0 && trim[i] == '=' {
			p, n := byte(0), byte(0)
			if i > 0 {
				p = trim[i-1]
			}
			if i+1 < len(trim) {
				n = trim[i+1]
			}
			if n != '=' && n != '>' && !strings.ContainsRune("=!<>:", rune(p)) {
				return strings.TrimSpace(strings.TrimRight(trim[:i], "+-*/%&|^<>? "))
			}
		} else if strings.IndexByte("([{", trim[i]) >= 0 {
			d++
		} else if d > 0 && strings.IndexByte(")]}", trim[i]) >= 0 {
			d--
		}
	}
	return ""
}

func recordRxOuter(rx []rxLine, from, to int, outer map[string]bool, isPy bool) {
	for i, nest, d := from, -1, 0; i <= to; i++ {
		if rx[i].blank || rx[i].inStr {
			continue
		}
		trim := strings.TrimSpace(rx[i].clean)
		if isPy && nest >= 0 && (rx[i].cont || rx[i].indent > nest) {
			continue
		}
		if isPy && isRxNested(trim, true) {
			nest = rx[i].indent
			continue
		}
		nest = -1
		if decls, _, isVar := rxLineAssigns(trim, isPy); isPy || d == 0 || isVar {
			for _, id := range decls {
				outer[id] = true
			}
		}
		d += rx[i].openB - rx[i].closeB
	}
}

func rxBareIdents(s string) []string {
	var out []string
	for _, loc := range rxIdentRe.FindAllStringIndex(s, -1) {
		if loc[0] == 0 || s[loc[0]-1] != '.' {
			if id := s[loc[0]:loc[1]]; !rxKeySet[id] {
				out = append(out, id)
			}
		}
	}
	return out
}
func rxLineBranches(clean string, isPy bool) int {
	return len(branchPattern.FindAllString(clean, -1)) + len(map[bool]*regexp.Regexp{true: rxPyLogicRe, false: logicalOpPattern}[isPy].FindAllString(clean, -1))
}
func checkRxExit(trim string, inLoop, isPy, sticky, esc bool, ex int) (bool, bool, int) {
	if m := rxExitRe.FindStringSubmatch(trim); m != nil {
		if m[1] == "return" || m[1] == "yield" {
			return true, esc, ex + 1
		}
		if !inLoop || (!isPy && strings.Trim(strings.TrimSpace(m[2]), ";") != "") {
			return sticky, true, ex + 1
		}
	}
	return sticky, esc, ex
}
func maybePushLoop(stk []int, trim string, lvl int, isPy bool) []int {
	if m := map[bool]*regexp.Regexp{true: rxPyCtrlRe, false: rxJSCtrlRe}[isPy].FindStringSubmatch(trim); m != nil && (m[1] == "for" || m[1] == "while" || m[1] == "do" || m[1] == "switch") {
		return append(stk, lvl)
	}
	return stk
}
func popStack(stk []int, lvl int) []int {
	for len(stk) > 0 && lvl <= stk[len(stk)-1] {
		stk = stk[:len(stk)-1]
	}
	return stk
}
func isRxNested(trim string, isPy bool) bool {
	if isPy {
		return strings.HasPrefix(trim, "def ") || strings.HasPrefix(trim, "async def ") || strings.HasPrefix(trim, "class ")
	}
	return (strings.Contains(trim, "function") || strings.Contains(trim, "=>")) && strings.Contains(trim, "{")
}
func rxNext(rx []rxLine, from, to int) int {
	for i := from; i <= to; i++ {
		if !rx[i].blank {
			return i
		}
	}
	return -1
}
