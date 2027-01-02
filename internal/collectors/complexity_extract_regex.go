// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

type rxLine struct {
	lineNo, indent, openB, closeB int
	clean, interp                 string
	blank, inStr, cont            bool
	lost                          bool // JavaScript text the scanner cannot tokenize reliably
}

type rxStmt struct {
	start, end     int
	kind           string
	clauses, cases [][2]int
}

// rxID matches one identifier. It must accept exactly what isJSIdentStart and
// isRxWordByte accept ($ and non-ASCII included, so no \b or \w on its own):
// a name that declarations and references spell differently hides a leak.
const rxID = `[A-Za-z_$\x{80}-\x{10FFFF}][\w$\x{80}-\x{10FFFF}]*`

var (
	rxJSWordRe = regexp.MustCompile(`[\w$\x{80}-\x{10FFFF}]+`)
	// Python patterns may assume ASCII names: see canonPyIdents.
	rxPyTokenRe  = regexp.MustCompile(`[\w\x{80}-\x{10FFFF}]+`)
	rxPyLogicRe  = regexp.MustCompile(`\b(?:and|or)\b`)
	rxPyCtrlRe   = regexp.MustCompile(`^(?:async\s+)?(if|for|while|try|with|match)\b`)
	rxPyContRe   = regexp.MustCompile(`^(elif|else|except|finally)\b`)
	rxPyWalrusRe = regexp.MustCompile(`([A-Za-z_]\w*)\s*:=`)
	rxPyWordRe   = regexp.MustCompile(`\w+`)
	rxPyNameRe   = regexp.MustCompile(`^[A-Za-z_]\w*`)
	rxPyHeadRe   = regexp.MustCompile(`^(?:async\s+)?(def|class|if|elif|else|for|while|with|try|except|finally)\b`)
	rxPyFromRe   = regexp.MustCompile(`^from\b.*?\bimport\b(.*)$`)
	rxPyTypeRe   = regexp.MustCompile(`^type\s+([A-Za-z_]\w*)\s*[=\[]`)
	rxPyLambdaRe = regexp.MustCompile(`\blambda\b([^:]*):`)
	rxPyDynRe    = regexp.MustCompile(`(?:^|[^.\w])(?:(?:locals|vars|dir)\s*\(\s*\)|(?:eval|exec)\s*\()`)
	rxJSCtrlRe   = regexp.MustCompile(`^(?:` + rxID + `\s*:\s*)?(if|for|while|do|switch|try)(?:[^\w$]|$)`)
	rxJSFnDefRe  = regexp.MustCompile(`(?:^|[;{}])\s*(?:async\s+)?function(?:\s*\*\s*|\s+)(` + rxID + `)\s*[(<]`)
	rxJSTypeDef  = regexp.MustCompile(`(?:^|[;{}])\s*(?:abstract\s+)?(?:class|enum|interface|namespace|type)\s+(` + rxID + `)`)
	rxJSEvalRe   = regexp.MustCompile(`(?:^|[^.\w$])eval\s*\(`)
	rxJSCaseRe   = regexp.MustCompile(`^(?:case\b[^:]*:|default\s*:)(.*)$`)
	rxJSIncDecRe = regexp.MustCompile(`(?:\+\+|--)\s*(` + rxID + `)|(` + rxID + `)(?:\s*(?:\.` + rxID + `|\[[^\]]*\]))*\s*(?:\+\+|--)`)
	rxMethodRe   = regexp.MustCompile(`(` + rxID + `)(?:\.` + rxID + `|\[[^\]]*\])*\.(` + rxID + `)\s*\(`)
	rxBuiltinMut = regexp.MustCompile(`\b(?:Object\.(?:assign|defineProperty)|Reflect\.(?:set|deleteProperty)|setattr|delattr|del|delete)\s*(?:\(\s*)?(` + rxID + `)`)
	rxExitRe     = regexp.MustCompile(`\b(return|yield|break|continue)\b([^;{}]*)`)
	rxYieldRe    = regexp.MustCompile(`\byield\b`)
	rxGenRe      = regexp.MustCompile(`<[^<>]*>`)
	rxTypeRe     = regexp.MustCompile(`:\s*[^,=)\]}]+`)
	rxDefRe      = regexp.MustCompile(`=\s*[^,)\]}]+`)
	pyMutSet     = rxWords("append extend insert pop remove clear sort reverse update setdefault add discard popitem write writelines close flush reset put send set delete inc dec")
	jsMutSet     = rxWords("push pop shift unshift splice sort reverse fill copyWithin set delete add clear append remove insert write close flush reset update assign inc dec")
	// jsKeySet holds reserved words only: match, from, is, async, … are ordinary
	// JavaScript identifiers and must be tracked as bindings.
	jsKeySet = rxWords("if else for while do switch case default try catch finally with return yield break continue throw new typeof instanceof in import export class enum extends function const let var await true false null undefined delete void debugger this")
	// pyKeySet holds hard keywords only: match, case, type, default, new, var, …
	// are ordinary Python identifiers and must be tracked as bindings.
	pyKeySet = rxWords("if else elif for while try except finally with return yield break continue pass raise in is not and or as from import def class async await lambda True False None global nonlocal del assert")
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
	var rx []rxLine
	if isPy {
		// endIdx comes from a raw dedent scan that stops early at dedented
		// comments and string text; a missed later use would hide a leak.
		if rx = prepRxLines(lines[startIdx:], startIdx+1, true); pyUsesDynamicScope(rx) {
			return nil
		}
	} else {
		if rx = prepRxLines(lines[startIdx:endIdx+1], startIdx+1, false); jsHidesNames(rx) {
			return nil
		}
	}
	params, bodyStart := parseRxParams(rx, isPy)
	bodyEnd := len(rx) - 1
	if !isPy {
		bodyEnd--
	}
	if bodyStart >= bodyEnd {
		return nil
	}
	// Scan through the closing line: code may share it with the brace.
	uses := newRxUses(rx, bodyStart, len(rx)-1, isPy)
	if isPy {
		uses.scanPyScope(rx, bodyStart, bodyEnd)
	}
	if sel := selectExtractableBlocks(collectRxBlocks(rx, bodyStart, bodyEnd, uses, params, 0, isPy)); len(sel) > 0 {
		return sel
	}
	return selectExtractableBlocks(collectRxSlices(rx, bodyStart, bodyEnd, uses, params, isPy))
}

func newRxUses(rx []rxLine, from, to int, isPy bool) *rxUses {
	u := &rxUses{first: map[string]int{}, last: map[string]int{}}
	for i := from; i <= to; i++ {
		for _, src := range [2]string{rx[i].clean, rx[i].interp} {
			if src == "" {
				continue
			}
			for _, id := range rxBareIdents(src, isPy) {
				if _, seen := u.first[id]; !seen {
					u.first[id] = i
				}
				u.last[id] = i
			}
		}
	}
	return u
}

// jsHidesNames reports whether the function may reference a binding in a way
// name matching cannot see, so that no span is safe to recommend: it calls eval,
// or its code contains a backslash or a line the scanner lost track of. Outside
// literals a backslash is only valid in an escaped identifier (\u0072esult is
// result); anywhere else it means a literal was mistaken for code.
func jsHidesNames(rx []rxLine) bool {
	return slices.ContainsFunc(rx, func(l rxLine) bool {
		return l.lost || strings.Contains(l.clean, `\`) || strings.Contains(l.interp, `\`) ||
			rxJSEvalRe.MatchString(l.clean) || rxJSEvalRe.MatchString(l.interp)
	})
}

// jsASCIISpace maps JavaScript's exotic whitespace to a plain space. The
// identifier patterns accept every non-ASCII character, so a no-break space
// would otherwise glue two tokens into one name.
func jsASCIISpace(r rune) rune {
	if r == '\v' || r == '\f' || r == '\uFEFF' || unicode.Is(unicode.Zs, r) {
		return ' '
	}
	return r
}

// prepRxLines strips strings and comments. For Python, raw starts at the def
// line and may run past the function; scanning stops where the body dedents.
func prepRxLines(raw []string, firstLine int, isPy bool) []rxLine {
	out := make([]rxLine, 0, 64)
	var pySt pyScanState
	var jsSt jsScanState
	prevCont, pDepth := false, 0
	for i, line := range raw {
		line = strings.TrimSuffix(line, "\r")
		rl := rxLine{lineNo: firstLine + i, indent: leadingSpaces(line)}
		if isPy {
			rl.inStr, rl.cont = len(pySt.stack) > 0, pDepth > 0 || prevCont
			clean, interp := pySt.scanLine(line)
			rl.clean, rl.interp = canonPyIdents(clean), canonPyIdents(interp)
			pDepth = max(0, pDepth+deltaDelims(rl.clean))
			prevCont = strings.HasSuffix(strings.TrimRight(rl.clean, " \t"), "\\")
		} else {
			rl.inStr = jsSt.inBlk || len(jsSt.tplDepth) > 0
			rl.clean, rl.interp = jsSt.scanLine(strings.Map(jsASCIISpace, line))
			// These also end a line in JavaScript, and with it a // comment.
			rl.lost = jsSt.lost || strings.ContainsAny(line, "\r\u2028\u2029")
			rl.openB, rl.closeB = strings.Count(rl.clean, "{"), strings.Count(rl.clean, "}")
		}
		rl.blank = strings.TrimSpace(rl.clean) == ""
		if isPy && i > 0 && !rl.blank && !rl.cont && !rl.inStr && rl.indent <= out[0].indent {
			break // first statement after the function
		}
		out = append(out, rl)
	}
	if isPy {
		joinPyLogicalLines(out)
	}
	return out
}

// canonPyIdents rewrites every non-ASCII name in Python code to one ASCII
// spelling of its NFKC form. Python compares identifiers after NFKC, so names
// that only look different must compare equal here too, and ASCII output lets
// every later scan treat names as plain \w words.
func canonPyIdents(code string) string {
	if strings.IndexFunc(code, func(r rune) bool { return r >= utf8.RuneSelf }) < 0 {
		return code
	}
	return rxPyTokenRe.ReplaceAllStringFunc(code, func(tok string) string {
		if strings.IndexFunc(tok, func(r rune) bool { return r >= utf8.RuneSelf }) < 0 {
			return tok
		}
		var b strings.Builder
		for _, r := range norm.NFKC.String(tok) {
			if r < utf8.RuneSelf {
				b.WriteRune(r)
			} else {
				fmt.Fprintf(&b, "_u%x_", r)
			}
		}
		if pyKeySet[b.String()] {
			b.WriteString("_u_") // keywords must be ASCII in source: this is a name
		}
		return b.String()
	})
}

// joinPyLogicalLines folds every multi-line Python statement into its first
// physical line, so bindings are parsed from whole statements. Continuation
// lines turn blank but keep their cont/inStr flags and f-string code.
func joinPyLogicalLines(rx []rxLine) {
	for i := 0; i < len(rx); {
		parts, j := []string{stripPyTrailingBackslash(rx[i].clean)}, i+1
		for ; j < len(rx) && (rx[j].cont || rx[j].inStr); j++ {
			parts = append(parts, strings.TrimSpace(stripPyTrailingBackslash(rx[j].clean)))
			rx[j].clean, rx[j].blank = "", true
		}
		if j > i+1 {
			rx[i].clean = strings.Join(parts, " ")
			rx[i].blank = strings.TrimSpace(rx[i].clean) == ""
		}
		i = j
	}
}

// pyUsesDynamicScope reports whether the function inspects its own namespace
// (locals(), eval(), …), in which case any moved binding could be observed.
func pyUsesDynamicScope(rx []rxLine) bool {
	for _, l := range rx {
		if rxPyDynRe.MatchString(l.clean) || rxPyDynRe.MatchString(l.interp) {
			return true
		}
	}
	return false
}

func deltaDelims(s string) int {
	return strings.Count(s, "(") + strings.Count(s, "[") + strings.Count(s, "{") -
		strings.Count(s, ")") - strings.Count(s, "]") - strings.Count(s, "}")
}

type pyStrFrame struct {
	quote     string
	interp    bool
	exprDepth int
}

type pyScanState struct {
	stack []pyStrFrame
}

func (st *pyScanState) scanLine(line string) (string, string) {
	var clean, interp strings.Builder
	for i := 0; i < len(line); i++ {
		if len(st.stack) == 0 {
			next, stop := st.stepCode(line, i, &clean)
			if stop {
				break
			}
			i = next
			continue
		}
		top := &st.stack[len(st.stack)-1]
		if top.exprDepth == 0 {
			i = st.stepStrText(line, i, top, &interp)
			continue
		}
		next, stop := st.stepStrExpr(line, i, top, &interp)
		if stop {
			break
		}
		i = next
	}
	if !strings.HasSuffix(line, "\\") {
		for len(st.stack) > 0 && len(st.stack[len(st.stack)-1].quote) == 1 {
			st.stack = st.stack[:len(st.stack)-1]
		}
	}
	return clean.String(), interp.String()
}

func (st *pyScanState) stepCode(line string, i int, clean *strings.Builder) (int, bool) {
	ch := line[i]
	if ch == '#' {
		return i, true
	}
	if ch == '"' || ch == '\'' {
		clean.WriteString(`""`)
		return st.openStr(line, i), false
	}
	clean.WriteByte(ch)
	return i, false
}

func (st *pyScanState) openStr(line string, i int) int {
	ch := line[i]
	q, next := line[i:i+1], i
	if i+2 < len(line) && line[i+1] == ch && line[i+2] == ch {
		q, next = line[i:i+3], i+2
	}
	st.stack = append(st.stack, pyStrFrame{quote: q, interp: pyIsInterpPrefix(line, i)})
	return next
}

func (st *pyScanState) stepStrText(line string, i int, top *pyStrFrame, interp *strings.Builder) int {
	ch := line[i]
	if ch == '\\' && i+1 < len(line) && (line[i+1] == '\\' || line[i+1] == top.quote[0]) {
		return i + 1
	}
	if strings.HasPrefix(line[i:], top.quote) {
		end := i + len(top.quote) - 1
		st.stack = st.stack[:len(st.stack)-1]
		if len(st.stack) > 0 {
			interp.WriteString(`""`)
		}
		return end
	}
	if top.interp && (ch == '{' || ch == '}') {
		if i+1 < len(line) && line[i+1] == ch {
			return i + 1
		}
		if ch == '{' {
			top.exprDepth = 1
			interp.WriteString("; ")
		}
	}
	return i
}

func (st *pyScanState) stepStrExpr(line string, i int, top *pyStrFrame, interp *strings.Builder) (int, bool) {
	ch := line[i]
	// A `#` with the closing brace still ahead is a format spec: f"{n:#x}".
	if ch == '#' && !strings.Contains(line[i:], "}") {
		return i, true
	}
	if ch == '"' || ch == '\'' {
		return st.openStr(line, i), false
	}
	if ch == '{' {
		top.exprDepth++
		interp.WriteByte(ch)
		return i, false
	}
	if ch == '}' {
		top.exprDepth--
		if top.exprDepth == 0 {
			interp.WriteString("; ")
		} else {
			interp.WriteByte(ch)
		}
		return i, false
	}
	interp.WriteByte(ch)
	return i, false
}

func pyIsInterpPrefix(line string, quoteIdx int) bool {
	j := quoteIdx - 1
	for j >= 0 && isRxWordByte(line[j]) && line[j] != '$' {
		j--
	}
	switch strings.ToLower(line[j+1 : quoteIdx]) {
	case "f", "rf", "fr", "t", "rt", "tr":
		return true
	}
	return false
}

type jsScanState struct {
	inBlk    bool
	tplDepth []int
	lost     bool // a quote did not close on its line: continued string or JSX text
}

func (st *jsScanState) scanLine(line string) (string, string) {
	var clean, interp strings.Builder
	for i := 0; i < len(line); i++ {
		if st.inBlk {
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				break
			}
			i, st.inBlk = i+end+1, false
			continue
		}
		if len(st.tplDepth) > 0 && st.tplDepth[len(st.tplDepth)-1] == 0 {
			i = st.stepTplText(line, i, &interp)
			continue
		}
		out, inExpr := &clean, false
		if len(st.tplDepth) > 0 {
			out, inExpr = &interp, true
		}
		next, stop := st.stepCode(line, i, out, inExpr)
		if stop {
			break
		}
		i = next
	}
	return clean.String(), interp.String()
}

func (st *jsScanState) stepTplText(line string, i int, interp *strings.Builder) int {
	ch := line[i]
	if ch == '\\' && i+1 < len(line) {
		return i + 1
	}
	if ch == '`' {
		st.tplDepth = st.tplDepth[:len(st.tplDepth)-1]
		if len(st.tplDepth) > 0 {
			interp.WriteString(`""`)
		}
		return i
	}
	if ch == '$' && i+1 < len(line) && line[i+1] == '{' {
		st.tplDepth[len(st.tplDepth)-1] = 1
		interp.WriteString("; ")
		return i + 1
	}
	return i
}

func (st *jsScanState) stepCode(line string, i int, out *strings.Builder, inExpr bool) (int, bool) {
	ch := line[i]
	if ch == '/' {
		if next, handled, stop := st.stepSlash(line, i, out); handled {
			return next, stop
		}
	}
	if ch == '`' {
		if !inExpr {
			out.WriteString(`""`)
		}
		st.tplDepth = append(st.tplDepth, 0)
		return i, false
	}
	if ch == '"' || ch == '\'' {
		out.WriteString(`""`)
		end, closed := skipQuoted(line, i)
		st.lost = st.lost || !closed
		return end, false
	}
	if inExpr && st.stepExprBrace(ch, out) {
		return i, false
	}
	out.WriteByte(ch)
	return i, false
}

func (st *jsScanState) stepSlash(line string, i int, out *strings.Builder) (int, bool, bool) {
	if i+1 < len(line) && line[i+1] == '/' {
		return i, true, true
	}
	if i+1 < len(line) && line[i+1] == '*' {
		st.inBlk = true
		return i + 1, true, false
	}
	if jsRegexStart(out.String()) {
		if end := scanJSRegex(line, i+1); end > 0 {
			out.WriteString(`""`)
			return end, true, false
		}
	}
	return i, false, false
}

func (st *jsScanState) stepExprBrace(ch byte, out *strings.Builder) bool {
	top := len(st.tplDepth) - 1
	switch ch {
	case '{':
		st.tplDepth[top]++
	case '}':
		st.tplDepth[top]--
		if st.tplDepth[top] == 0 {
			out.WriteString("; ")
			return true
		}
	}
	return false
}

func skipQuoted(s string, start int) (int, bool) {
	q := s[start]
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case q:
			return i, true
		}
	}
	return len(s) - 1, false
}

func jsRegexStart(before string) bool {
	t := strings.TrimRight(before, " \t")
	if t == "" {
		return true
	}
	last := t[len(t)-1]
	if strings.ContainsRune("([{,=!:?&|;~+-*%^<>", rune(last)) {
		return true
	}
	for _, kw := range []string{"return", "case", "throw", "in", "of", "typeof", "void", "delete", "new"} {
		if strings.HasSuffix(t, kw) && (len(t) == len(kw) || !isRxWordByte(t[len(t)-len(kw)-1])) {
			return true
		}
	}
	return false
}

func scanJSRegex(s string, start int) int {
	inClass := false
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '/':
			if inClass {
				continue
			}
			return scanRegexFlags(s, i+1)
		}
	}
	return -1
}

func scanRegexFlags(s string, i int) int {
	for i < len(s) && s[i] >= 'a' && s[i] <= 'z' {
		i++
	}
	return i - 1
}

func isRxWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$' || b >= 0x80
}

func parseRxParams(rx []rxLine, isPy bool) (map[string]bool, int) {
	var sig strings.Builder
	end := 0
	for i, l := range rx {
		sig.WriteString(l.clean)
		sig.WriteByte(' ')
		end = i
		if (isPy && strings.HasSuffix(strings.TrimSpace(l.clean), ":")) || (!isPy && l.openB > 0) {
			break
		}
	}
	params := map[string]bool{}
	s := sig.String()
	if isPy {
		for _, id := range pyParamNames(s) {
			params[id] = id != "self" && id != "cls"
		}
		return params, end + 1
	}
	if lp := strings.IndexByte(s, '('); lp >= 0 {
		if rp := strings.LastIndexByte(s, ')'); rp > lp {
			for _, id := range rxBindings(s[lp+1 : rp]) {
				params[id] = true
			}
		}
	}
	return params, end + 1
}

func rxBindings(raw string) []string {
	for strings.Contains(raw, "<") && rxGenRe.MatchString(raw) {
		raw = rxGenRe.ReplaceAllString(raw, "")
	}
	s := rxTypeRe.ReplaceAllString(rxDefRe.ReplaceAllString(raw, ""), "")
	var out []string
	for _, id := range rxJSWordRe.FindAllString(s, -1) {
		if isJSIdentStart(id[0]) && !jsKeySet[id] {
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
	var stmts []rxStmt
	for i := from; i <= to; {
		if rx[i].blank || rx[i].inStr {
			i++
			continue
		}
		trim, base := strings.TrimSpace(rx[i].clean), rx[i].indent
		if m := rxPyCtrlRe.FindStringSubmatch(trim); m != nil && (m[1] != "match" || isPyMatchHeader(rx, i)) {
			st := pyCompound(rx, i, to, base, m[1])
			stmts, i = append(stmts, st), st.end+1
			continue
		}
		end := pyEnd(rx, i, to, base)
		stmts, i = append(stmts, rxStmt{start: i, end: end}), end+1
	}
	return stmts
}

func pyEnd(rx []rxLine, start, to, base int) int {
	end := start
	for j := start + 1; j <= to; j++ {
		if rx[j].inStr || rx[j].cont {
			end = j
			continue
		}
		if rx[j].blank {
			continue
		}
		if rx[j].indent <= base {
			break
		}
		end = j
	}
	return end
}

func pyCompound(rx []rxLine, start, to, base int, kind string) rxStmt {
	st := rxStmt{start: start, end: start, kind: kind}
	for cur := start; ; {
		end := pyEnd(rx, cur, to, base)
		if strings.HasSuffix(strings.TrimSpace(rx[cur].clean), ":") {
			if bs := rxNext(rx, cur+1, end); bs >= 0 {
				st.clauses = append(st.clauses, [2]int{bs, end})
			}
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
		if !isPyCaseStart(strings.TrimSpace(rx[cs.start].clean)) {
			continue
		}
		hdr := scanPyCaseHeader(rx, cs.start, cs.end)
		if !hdr.complete {
			continue
		}
		if bs := rxNext(rx, hdr.hdrEnd+1, cs.end); bs >= 0 {
			cases = append(cases, [2]int{bs, cs.end})
		}
	}
	return cases
}

func parseJSStmts(rx []rxLine, from, to int) []rxStmt {
	var stmts []rxStmt
	for i := from; i <= to; {
		if rx[i].blank || rx[i].inStr {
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
		d += rx[j].openB - rx[j].closeB
		if d <= 0 && (rx[j].openB > 0 || strings.HasSuffix(strings.TrimSpace(rx[j].clean), ";") || j > i || j == to) {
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
		st.end = cL
		if kind == "do" {
			if nxt := rxNext(rx, cL+1, to); strings.HasPrefix(strings.TrimSpace(rx[cL].clean[strings.LastIndexByte(rx[cL].clean, '}')+1:]), "while") {
				st.end = cL
			} else if nxt >= 0 && strings.HasPrefix(strings.TrimSpace(rx[nxt].clean), "while") {
				st.end = nxt
			}
			break
		}
		if kind != "if" && kind != "try" {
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
		openL, d = stepJSBraces(s, j, openL, d)
		if openL >= 0 && d == 0 {
			return openL, j
		}
	}
	return -1, -1
}

func stepJSBraces(s string, idx, openL, d int) (int, int) {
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
		rest := strings.TrimSpace(rxJSCaseRe.FindStringSubmatch(strings.TrimSpace(rx[lbl].clean))[1])
		s, end := lbl+1, e
		if rest == "{" {
			if _, closeL := jsBraceSpan(rx, lbl, e); closeL > lbl+1 {
				end = closeL - 1
			}
		} else if rest != "" {
			continue // statement shares the case label line
		}
		if s, end = trimCaseArm(rx, s, end); s >= 0 && end >= s {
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
	for ; e >= s && rx[e].blank && !rx[e].inStr; e-- {
	}
	if e >= s && (strings.TrimSpace(rx[e].clean) == "break;" || strings.TrimSpace(rx[e].clean) == "break") {
		for e--; e >= s && rx[e].blank && !rx[e].inStr; e-- {
		}
	}
	return s, e
}

func collectRxBlocks(rx []rxLine, from, to int, uses *rxUses, outer map[string]bool, depth int, isPy bool) []ExtractableBlock {
	var out []ExtractableBlock
	vis := maps.Clone(outer)
	for _, st := range parseRxStmts(rx, from, to, isPy) {
		if st.kind != "" {
			out = append(out, evalRxStmt(rx, st, uses, vis, depth, isPy)...)
		}
		recordRxOuter(rx, st.start, st.end, vis, isPy)
	}
	return out
}

func evalRxStmt(rx []rxLine, st rxStmt, uses *rxUses, vis map[string]bool, depth int, isPy bool) []ExtractableBlock {
	var out []ExtractableBlock
	if blk, ok := tryRxBlock(rx, st.start, st.end, uses, st.kind, vis, isPy); ok {
		out = append(out, blk)
	} else if len(st.cases) == 0 && depth < 2 && st.end-st.start+1 >= extractBlockMinLines {
		for _, cl := range st.clauses {
			out = append(out, collectRxBlocks(rx, cl[0], cl[1], uses, vis, depth+1, isPy)...)
		}
	}
	ck := map[bool]string{true: "match-case", false: "switch-case"}[isPy]
	for _, cs := range st.cases {
		if blk, ok := tryRxBlock(rx, cs[0], cs[1], uses, ck, vis, isPy); ok {
			out = append(out, blk)
		} else if depth < 2 && cs[1]-cs[0]+1 >= extractBlockMinLines {
			out = append(out, collectRxBlocks(rx, cs[0], cs[1], uses, vis, depth+1, isPy)...)
		}
	}
	return out
}

func collectRxSlices(rx []rxLine, bodyStart, bodyEnd int, uses *rxUses, params map[string]bool, isPy bool) []ExtractableBlock {
	stmts, vis, scanned := parseRxStmts(rx, bodyStart, bodyEnd, isPy), maps.Clone(params), 0
	var out []ExtractableBlock
	for i := 0; i < len(stmts); i++ {
		if stmts[i].kind == "" {
			continue
		}
		for ; scanned < i; scanned++ {
			recordRxOuter(rx, stmts[scanned].start, stmts[scanned].end, vis, isPy)
		}
		if bestJ, best := extendRxSlice(rx, stmts, i, uses, vis, isPy); bestJ >= i && best.Branches >= 2 {
			out, i = append(out, best), bestJ
		}
	}
	return out
}

func extendRxSlice(rx []rxLine, stmts []rxStmt, i int, uses *rxUses, vis map[string]bool, isPy bool) (int, ExtractableBlock) {
	bestJ, best := -1, ExtractableBlock{}
	for j := i; j < len(stmts); j++ {
		s, e := rx[stmts[i].start].lineNo, rx[stmts[j].end].lineNo
		span := e - s + 1
		if span > extractBlockMaxLines {
			break
		}
		if span < extractBlockMinLines || rx[stmts[i].start].inStr || rx[stmts[j].end].inStr ||
			(isPy && strings.HasPrefix(strings.TrimSpace(rx[stmts[j].start].clean), "@")) { // decorator belongs to the next def
			continue
		}
		br, mut, rd, ex, sticky, esc := measureRx(rx, stmts[i].start, stmts[j].end, uses, vis, isPy, true)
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

func tryRxBlock(rx []rxLine, start, end int, uses *rxUses, kind string, outer map[string]bool, isPy bool) (ExtractableBlock, bool) {
	if rx[start].inStr || rx[end].inStr {
		return ExtractableBlock{}, false
	}
	if span := rx[end].lineNo - rx[start].lineNo + 1; span >= extractBlockMinLines && span <= extractBlockMaxLines {
		if br, mut, rd, ex, sticky, esc := measureRx(rx, start, end, uses, outer, isPy, false); !sticky && !esc {
			return ExtractableBlock{rx[start].lineNo, rx[end].lineNo, span, kind, br, mut, rd, ex}, true
		}
	}
	return ExtractableBlock{}, false
}

func measureRx(rx []rxLine, start, end int, uses *rxUses, outer map[string]bool, isPy, isSlice bool) (br, mutCnt, rdCnt, ex int, sticky, esc bool) {
	mut, read, local, newB := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	var nestFn, loopStk, swStk []int
	var matchStk []pyMatchFrame
	var declSt jsDeclState
	for i, bDepth := start, 0; i <= end; i++ {
		l := rx[i]
		if l.blank || l.inStr {
			bDepth = measureRxInStr(l, outer, local, newB, mut, read, len(nestFn) > 0, len(loopStk) > 0, len(swStk) > 0, isPy, isSlice, bDepth, &declSt, &sticky, &esc, &ex)
			continue
		}
		trim, lvl := strings.TrimSpace(l.clean), rxLineLevel(l, bDepth, isPy)
		nestFn, loopStk, swStk = popStack(nestFn, lvl), popStack(loopStk, lvl), popStack(swStk, lvl)
		topSlice := isSlice && bDepth == 0
		entered := enterRxNested(trim, lvl, outer, local, newB, mut, &nestFn, &declSt, isPy, topSlice, &sticky)
		scanRxInterp(l.interp, outer, local, newB, mut, read, len(nestFn) > 0 && !entered, isPy, &sticky, &ex)
		if entered && isPy {
			continue
		}
		if isPy && len(nestFn) == 0 && !l.cont {
			if next, handled := stepRxPyMatch(rx, i, end, trim, lvl, &matchStk, outer, local, newB, mut, read, len(loopStk) > 0, &br, &sticky, &esc, &ex); handled {
				i = next
				continue
			}
		}
		br += rxLineBranches(l.clean, isPy)
		if len(nestFn) == 0 {
			loopStk, swStk = maybePushCtrl(loopStk, swStk, trim, lvl, isPy)
			measureRxTrailing(trim, outer, local, newB, mut, read, false, len(loopStk) > 0, len(swStk) > 0, isPy, topSlice, &declSt, &sticky, &esc, &ex)
		} else {
			measureRxNestedLine(trim, outer, local, newB, mut, isPy, entered, &declSt, &sticky)
		}
		bDepth = max(0, bDepth+l.openB-l.closeB)
	}
	finishRxJSDecl(isPy, declSt, &sticky)
	esc, sticky = checkRxDeclEscape(rx, start, end, uses, newB, esc, sticky)
	esc = esc || uses.pyLeaks(start, end, outer)
	return br, len(mut), len(read), ex, sticky, esc
}

func measureRxNestedLine(trim string, outer, local, newB, mut map[string]bool, isPy, entered bool, declSt *jsDeclState, sticky *bool) {
	if !isPy && !entered && declSt.kind != jsDeclNone && declSt.depth > 0 {
		applyRxJSDeclContinue(trim, local, newB, declSt, sticky)
	}
	scanRxMuts(trim, outer, local, mut, isPy)
}

func finishRxJSDecl(isPy bool, st jsDeclState, sticky *bool) {
	if !isPy && (st.expectNext || st.depth > 0) && (st.kind == jsDeclVar || st.topSlice) {
		*sticky = true
	}
}

func rxLineLevel(l rxLine, bDepth int, isPy bool) int {
	if isPy {
		return l.indent
	}
	return bDepth
}

func measureRxInStr(l rxLine, outer, local, newB, mut, read map[string]bool, nested, inLoop, inSw, isPy, isSlice bool, bDepth int, declSt *jsDeclState, sticky, esc *bool, ex *int) int {
	scanRxInterp(l.interp, outer, local, newB, mut, read, nested, isPy, sticky, ex)
	if l.blank {
		return bDepth
	}
	measureRxTrailing(strings.TrimSpace(l.clean), outer, local, newB, mut, read, nested, inLoop, inSw, isPy, isSlice && bDepth == 0, declSt, sticky, esc, ex)
	return max(0, bDepth+l.openB-l.closeB)
}

func measureRxTrailing(trim string, outer, local, newB, mut, read map[string]bool, nested, inLoop, inSw, isPy, topSlice bool, declSt *jsDeclState, sticky, esc *bool, ex *int) {
	if nested {
		if !isPy && declSt.kind != jsDeclNone && declSt.depth > 0 {
			applyRxJSDeclContinue(trim, local, newB, declSt, sticky)
		}
		scanRxMuts(trim, outer, local, mut, isPy)
		return
	}
	*sticky, *esc, *ex = checkRxExit(trim, inLoop, inSw, isPy, *sticky, *esc, *ex)
	*sticky = *sticky || rxStickyKeyword(trim, isPy)
	scanRxLine(trim, outer, local, newB, mut, read, isPy, topSlice, declSt, sticky)
}

func scanRxInterp(interp string, outer, local, newB, mut, read map[string]bool, nested, isPy bool, sticky *bool, ex *int) {
	if interp == "" {
		return
	}
	if nested {
		scanRxMuts(interp, outer, local, mut, isPy)
		return
	}
	if hasBareYield(interp) {
		*sticky = true
		*ex++
	}
	if rxStickyKeyword(interp, isPy) {
		*sticky = true
	}
	scanRxInterpAssigns(interp, outer, local, newB, mut, isPy)
	scanRxMuts(interp, outer, local, mut, isPy)
	for _, id := range rxBareIdents(interp, isPy) {
		if outer[id] && !local[id] {
			read[id] = true
		}
	}
}

func scanRxInterpAssigns(interp string, outer, local, newB, mut map[string]bool, isPy bool) {
	if isPy {
		for _, m := range rxPyWalrusRe.FindAllStringSubmatch(interp, -1) {
			if id := m[1]; outer[id] && !local[id] {
				mut[id] = true
			} else {
				local[id], newB[id] = true, true
			}
		}
		return
	}
	for _, part := range strings.Split(interp, ";") {
		trim := strings.TrimSpace(part)
		if trim == "" {
			continue
		}
		res := parseJSLine(trim, nil, false)
		for _, id := range res.assigns {
			if outer[id] && !local[id] {
				mut[id] = true
			}
		}
	}
}

func hasBareYield(s string) bool {
	if !strings.Contains(s, "yield") {
		return false
	}
	for _, loc := range rxYieldRe.FindAllStringIndex(s, -1) {
		if loc[0] > 0 && s[loc[0]-1] == '.' {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(s[loc[1]:]), ":") {
			continue
		}
		return true
	}
	return false
}

// checkRxDeclEscape rejects spans whose new bindings are mentioned outside them.
// For JavaScript that includes earlier lines: var and function declarations are
// hoisted, and a closure or the next loop pass can read the binding from there.
func checkRxDeclEscape(rx []rxLine, start, end int, uses *rxUses, newB map[string]bool, esc, sticky bool) (bool, bool) {
	for id := range newB {
		if lu := uses.last[id]; lu > end {
			esc = true
			if rx[lu].lineNo-rx[start].lineNo+1 > extractBlockMaxLines {
				sticky = true
			}
		}
		if uses.facts == nil && uses.first[id] < start {
			esc, sticky = true, true
		}
	}
	return esc, sticky
}

func enterRxNested(trim string, lvl int, outer, local, newB, mut map[string]bool, nestFn *[]int, declSt *jsDeclState, isPy, topSlice bool, sticky *bool) bool {
	if !isRxNested(trim, isPy) {
		return false
	}
	wasTop := len(*nestFn) == 0
	*nestFn = append(*nestFn, lvl)
	if !wasTop {
		return true
	}
	if isPy {
		scanRxPyAssigns(trim, outer, local, newB, mut)
		return true
	}
	applyJSDecls(parseJSLine(trim, declSt, topSlice), local, newB, sticky)
	return true
}

func applyRxJSDeclContinue(trim string, local, newB map[string]bool, declSt *jsDeclState, sticky *bool) {
	applyJSDecls(parseJSLine(trim, declSt, declSt.topSlice), local, newB, sticky)
}

func applyJSDecls(res rxLineResult, local, newB map[string]bool, sticky *bool) {
	for _, id := range res.varDecls {
		local[id], newB[id] = true, true
	}
	for _, id := range res.topLexDecls {
		local[id], newB[id] = true, true
	}
	for _, id := range res.lexDecls {
		local[id] = true
	}
	if res.ambiguous {
		*sticky = true
	}
}

func rxStickyKeyword(trim string, isPy bool) bool {
	if isPy {
		return strings.HasPrefix(trim, "nonlocal ")
	}
	if !strings.Contains(trim, "arguments") && !strings.Contains(trim, "super") {
		return false
	}
	for _, id := range rxBareIdents(trim, false) {
		if id == "arguments" || id == "super" {
			return true
		}
	}
	return false
}

func scanRxLine(trim string, outer, local, newB, mut, read map[string]bool, isPy, topSlice bool, declSt *jsDeclState, sticky *bool) {
	if isPy {
		scanRxPyAssigns(trim, outer, local, newB, mut)
	} else {
		scanRxJSAssigns(trim, outer, local, newB, mut, topSlice, declSt, sticky)
	}
	scanRxMuts(trim, outer, local, mut, isPy)
	for _, id := range rxBareIdents(trim, isPy) {
		if outer[id] && !local[id] {
			read[id] = true
		}
	}
}

func scanRxPyAssigns(trim string, outer, local, newB, mut map[string]bool) {
	decls, assigns := rxPyAssigns(trim)
	recordPyBindings(decls, outer, local, newB, mut)
	markRxAssignMuts(assigns, outer, local, mut)
}

func scanRxJSAssigns(trim string, outer, local, newB, mut map[string]bool, topSlice bool, declSt *jsDeclState, sticky *bool) {
	res := parseJSLine(trim, declSt, topSlice)
	applyJSDecls(res, local, newB, sticky)
	markRxAssignMuts(res.assigns, outer, local, mut)
}

func markRxAssignMuts(assigns []string, outer, local, mut map[string]bool) {
	for _, id := range assigns {
		if outer[id] && !local[id] {
			mut[id] = true
		}
	}
}

func scanRxMuts(trim string, outer, local, mut map[string]bool, isPy bool) {
	if strings.Contains(trim, ".") && strings.Contains(trim, "(") {
		mset := map[bool]map[string]bool{true: pyMutSet, false: jsMutSet}[isPy]
		for _, m := range rxMethodRe.FindAllStringSubmatch(trim, -1) {
			if mset[m[2]] && outer[m[1]] && !local[m[1]] {
				mut[m[1]] = true
			}
		}
	}
	if strings.Contains(trim, "del") || strings.Contains(trim, "Object.") || strings.Contains(trim, "Reflect.") || strings.Contains(trim, "attr") {
		for _, m := range rxBuiltinMut.FindAllStringSubmatch(trim, -1) {
			if outer[m[1]] && !local[m[1]] {
				mut[m[1]] = true
			}
		}
	}
}

type jsDeclKind uint8

const (
	jsDeclNone jsDeclKind = iota
	jsDeclLex
	jsDeclVar
)

type jsDeclState struct {
	kind                  jsDeclKind
	topSlice              bool
	depth                 int
	expectNext, tentative bool
}

type rxLineResult struct {
	varDecls, topLexDecls, lexDecls, assigns []string
	ambiguous                                bool
}

func parseJSLine(trim string, st *jsDeclState, topSlice bool) rxLineResult {
	var res rxLineResult
	pos := 0
	if st != nil && st.kind != jsDeclNone {
		pos = resumeJSDecl(trim, st, &res)
	}
	scanJSStmts(trim, pos, st, topSlice, &res)
	for _, m := range rxJSFnDefRe.FindAllStringSubmatch(trim, -1) {
		res.varDecls = append(res.varDecls, m[1])
	}
	if topSlice {
		for _, m := range rxJSTypeDef.FindAllStringSubmatch(trim, -1) {
			res.topLexDecls = append(res.topLexDecls, m[1])
		}
	}
	if strings.Contains(trim, "++") || strings.Contains(trim, "--") {
		for _, m := range rxJSIncDecRe.FindAllStringSubmatch(trim, -1) {
			if id := m[1] + m[2]; id != "" {
				res.assigns = append(res.assigns, id)
			}
		}
	}
	return res
}

func resumeJSDecl(s string, st *jsDeclState, res *rxLineResult) int {
	kind, top := st.kind, st.topSlice
	switch {
	case st.depth > 0:
		pos, cont := scanJSInitToSep(s, 0, st.depth, kind, top, st)
		if cont {
			return scanJSDeclList(s, pos, kind, top, st, res)
		}
		return pos
	case st.expectNext:
		st.expectNext = false
		return scanJSDeclList(s, 0, kind, top, st, res)
	case st.tentative:
		st.tentative = false
		if strings.HasPrefix(s, ",") {
			return scanJSDeclList(s, 1, kind, top, st, res)
		}
		if strings.HasPrefix(s, ".") {
			pos, cont := scanJSInitToSep(s, 0, 0, kind, top, st)
			if cont {
				return scanJSDeclList(s, pos, kind, top, st, res)
			}
			return pos
		}
		*st = jsDeclState{}
	}
	return 0
}

func scanJSStmts(s string, pos int, st *jsDeclState, topSlice bool, res *rxLineResult) {
	stmtStart, inlineDepth := pos, 0
	for pos < len(s) {
		if kind, after := matchJSDeclKw(s, pos); kind != jsDeclNone {
			recordJSAssignSegment(s[stmtStart:pos], res)
			pos = scanJSDeclList(s, after, kind, topSlice && inlineDepth == 0, st, res)
			stmtStart = pos
			continue
		}
		if ch := s[pos]; ch == ';' || ch == '{' || ch == '}' {
			recordJSAssignSegment(s[stmtStart:pos], res)
			if ch == '{' {
				inlineDepth++
			} else if ch == '}' && inlineDepth > 0 {
				inlineDepth--
			}
			pos++
			stmtStart = pos
			continue
		}
		pos++
	}
	recordJSAssignSegment(s[stmtStart:], res)
}

func recordJSAssignSegment(seg string, res *rxLineResult) {
	if strings.Contains(seg, "=") {
		if lhs := splitRxLHS(seg); lhs != "" {
			if id := rxJSWordRe.FindString(lhs); id != "" && isJSIdentStart(id[0]) && !jsKeySet[id] {
				res.assigns = append(res.assigns, id)
			}
		}
	}
}

func matchJSDeclKw(s string, pos int) (jsDeclKind, int) {
	if pos > 0 && isRxWordByte(s[pos-1]) {
		return jsDeclNone, 0
	}
	kind, kwLen := jsDeclKindAt(s, pos)
	if kind == jsDeclNone {
		return jsDeclNone, 0
	}
	end := pos + kwLen
	if (end < len(s) && isRxWordByte(s[end])) || !validJSDeclPrev(s, pos) {
		return jsDeclNone, 0
	}
	if end < len(s) && strings.IndexByte(" \t{[", s[end]) < 0 {
		return jsDeclNone, 0
	}
	next := skipSpaces(s, end)
	if next < len(s) && strings.IndexByte(":=;,)]}.", s[next]) >= 0 {
		return jsDeclNone, 0
	}
	return kind, next
}

func jsDeclKindAt(s string, pos int) (jsDeclKind, int) {
	switch {
	case strings.HasPrefix(s[pos:], "var"):
		return jsDeclVar, 3
	case strings.HasPrefix(s[pos:], "let"):
		return jsDeclLex, 3
	case strings.HasPrefix(s[pos:], "const"), strings.HasPrefix(s[pos:], "using"):
		return jsDeclLex, 5
	}
	return jsDeclNone, 0
}

func validJSDeclPrev(s string, pos int) bool {
	p := pos - 1
	for p >= 0 && (s[p] == ' ' || s[p] == '\t') {
		p--
	}
	if p < 0 || strings.IndexByte(";{}:()", s[p]) >= 0 {
		return true
	}
	if !isRxWordByte(s[p]) {
		return false
	}
	ws := p
	for ws > 0 && isRxWordByte(s[ws-1]) {
		ws--
	}
	w := s[ws : p+1]
	return w == "export" || w == "declare" || w == "else" || w == "do" || w == "await"
}

func scanJSDeclList(s string, pos int, kind jsDeclKind, topSlice bool, st *jsDeclState, res *rxLineResult) int {
	for {
		pos = skipSpaces(s, pos)
		if pos >= len(s) {
			markJSDeclExpectNext(kind, topSlice, st, res)
			return len(s)
		}
		next, ok := parseJSDeclPattern(s, pos, kind, topSlice, res)
		if !ok {
			markJSDeclAmbiguous(kind, topSlice, st, res)
			return len(s)
		}
		pos = skipJSTypeAnnot(s, next, kind, topSlice, st, res)
		if pos < 0 {
			return len(s)
		}
		pos = skipSpaces(s, pos)
		if pos >= len(s) {
			markJSDeclTentative(kind, topSlice, st)
			return len(s)
		}
		nextPos, cont, done := stepAfterJSDecPattern(s, pos, kind, topSlice, st, res)
		if cont {
			pos = nextPos
			continue
		}
		if done {
			return nextPos
		}
		markJSDeclAmbiguous(kind, topSlice, st, res)
		return len(s)
	}
}

func stepAfterJSDecPattern(s string, pos int, kind jsDeclKind, topSlice bool, st *jsDeclState, res *rxLineResult) (int, bool, bool) {
	switch {
	case s[pos] == ';':
		clearJSDeclState(st)
		return pos + 1, false, true
	case s[pos] == '}' || s[pos] == ')':
		clearJSDeclState(st)
		return pos, false, true
	case s[pos] == ',':
		return pos + 1, true, false
	case isJSWordAt(s, pos, "in") || isJSWordAt(s, pos, "of"):
		clearJSDeclState(st)
		return pos + 2, false, true
	case s[pos] == '=' && (pos+1 >= len(s) || (s[pos+1] != '=' && s[pos+1] != '>')):
		nextPos, cont := scanJSInitToSep(s, pos+1, 0, kind, topSlice, st)
		return nextPos, cont, !cont
	}
	return pos, false, false
}

func parseJSDeclPattern(s string, pos int, kind jsDeclKind, topSlice bool, res *rxLineResult) (int, bool) {
	if s[pos] == '{' || s[pos] == '[' {
		end := findMatchingDelim(s, pos)
		if end < 0 {
			return len(s), false
		}
		addJSDeclNames(extractJSDestructBindings(s[pos:end+1]), kind, topSlice, res)
		return end + 1, true
	}
	id := leadingJSIdent(s[pos:])
	if id == "" || jsKeySet[id] {
		return pos, false
	}
	addJSDeclNames([]string{id}, kind, topSlice, res)
	end := pos + len(id)
	if end < len(s) && s[end] == '!' {
		end++
	}
	return end, true
}

func addJSDeclNames(names []string, kind jsDeclKind, topSlice bool, res *rxLineResult) {
	for _, id := range names {
		if id == "" || jsKeySet[id] {
			continue
		}
		switch {
		case kind == jsDeclVar:
			res.varDecls = append(res.varDecls, id)
		case topSlice:
			res.topLexDecls = append(res.topLexDecls, id)
		default:
			res.lexDecls = append(res.lexDecls, id)
		}
	}
}

func extractJSDestructBindings(pat string) []string {
	if len(pat) < 2 {
		return nil
	}
	isObj := pat[0] == '{'
	var out []string
	for _, part := range splitTopCommas(pat[1 : len(pat)-1]) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(part, "..."); ok {
			if id := leadingJSIdent(strings.TrimSpace(rest)); id != "" {
				out = append(out, id)
			}
			continue
		}
		target := part
		if isObj {
			if colon := findTopByte(part, ':', '='); colon >= 0 {
				target = strings.TrimSpace(part[colon+1:])
			}
		}
		if eq := findTopByte(target, '=', 0); eq >= 0 {
			target = strings.TrimSpace(target[:eq])
		}
		if strings.HasPrefix(target, "{") || strings.HasPrefix(target, "[") {
			out = append(out, extractJSDestructBindings(target)...)
		} else if id := leadingJSIdent(target); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func stepDelim(ch byte, d int) int {
	if ch == '(' || ch == '[' || ch == '{' {
		return d + 1
	}
	if (ch == ')' || ch == ']' || ch == '}') && d > 0 {
		return d - 1
	}
	return d
}

func splitTopCommas(s string) []string {
	var parts []string
	start, d := 0, 0
	for i := 0; i < len(s); i++ {
		if d == 0 && s[i] == ',' {
			parts, start = append(parts, s[start:i]), i+1
			continue
		}
		d = stepDelim(s[i], d)
	}
	return append(parts, s[start:])
}

func findTopByte(s string, target, stop byte) int {
	for i, d := 0, 0; i < len(s); i++ {
		if d == 0 {
			if s[i] == target {
				return i
			}
			if stop != 0 && s[i] == stop {
				return -1
			}
		}
		d = stepDelim(s[i], d)
	}
	return -1
}

func leadingJSIdent(s string) string {
	if s == "" || !isJSIdentStart(s[0]) {
		return ""
	}
	end := 1
	for end < len(s) && isRxWordByte(s[end]) {
		end++
	}
	return s[:end]
}

func skipJSTypeAnnot(s string, pos int, kind jsDeclKind, topSlice bool, st *jsDeclState, res *rxLineResult) int {
	pos = skipSpaces(s, pos)
	if pos >= len(s) || s[pos] != ':' {
		return pos
	}
	pos++
	d, angle := 0, 0
	for pos < len(s) {
		if pos+1 < len(s) && s[pos] == '=' && s[pos+1] == '>' {
			pos += 2
			continue
		}
		if d == 0 && angle == 0 && (strings.IndexByte("=,;})", s[pos]) >= 0 || isJSWordAt(s, pos, "in") || isJSWordAt(s, pos, "of")) {
			return pos
		}
		d, angle = stepTypeDelims(s[pos], d, angle)
		pos++
	}
	if d > 0 || angle > 0 {
		markJSDeclAmbiguous(kind, topSlice, st, res)
		return -1
	}
	return pos
}

func stepTypeDelims(ch byte, d, angle int) (int, int) {
	if d == 0 && ch == '<' {
		return 0, angle + 1
	}
	if d == 0 && ch == '>' && angle > 0 {
		return 0, angle - 1
	}
	return stepDelim(ch, d), angle
}

func scanJSInitToSep(s string, pos, depth int, kind jsDeclKind, topSlice bool, st *jsDeclState) (int, bool) {
	for pos < len(s) {
		ch := s[pos]
		if depth == 0 {
			next, done, cont := stepJSInitTop(s, pos, ch, st)
			if done {
				return next, cont
			}
			if next > pos {
				pos = next
				continue
			}
		}
		depth = stepDelim(ch, depth)
		pos++
	}
	finishJSInitEOL(depth, kind, topSlice, st)
	return len(s), false
}

func stepJSInitTop(s string, pos int, ch byte, st *jsDeclState) (int, bool, bool) {
	switch ch {
	case '<':
		if end := trySkipTSGeneric(s, pos); end > pos {
			return end + 1, false, false
		}
	case ')', ']', '}':
		clearJSDeclState(st)
		return pos, true, false
	case ';':
		clearJSDeclState(st)
		return pos + 1, true, false
	case ',':
		return pos + 1, true, true
	}
	return pos, false, false
}

func finishJSInitEOL(depth int, kind jsDeclKind, topSlice bool, st *jsDeclState) {
	if st == nil {
		return
	}
	if depth > 0 {
		*st = jsDeclState{kind: kind, topSlice: topSlice, depth: depth}
		return
	}
	*st = jsDeclState{kind: kind, topSlice: topSlice, tentative: true}
}

func trySkipTSGeneric(s string, pos int) int {
	if pos+1 >= len(s) || s[pos+1] == '<' || s[pos+1] == '=' {
		return -1
	}
	angle, d := 1, 0
	for i := pos + 1; i < len(s); i++ {
		if i+1 < len(s) {
			switch s[i : i+2] {
			case "=>":
				i++
				continue
			case "&&", "||", "==", "!=":
				return -1
			}
		}
		if s[i] == ';' {
			return -1
		}
		d, angle = stepTypeDelims(s[i], d, angle)
		if angle == 0 {
			if next := skipSpaces(s, i+1); next >= len(s) || strings.IndexByte("([.,;)}?", s[next]) >= 0 {
				return i
			}
			return -1
		}
	}
	return -1
}

func findMatchingDelim(s string, open int) int {
	for i, d := open, 0; i < len(s); i++ {
		if d = stepDelim(s[i], d); d == 0 {
			return i
		}
	}
	return -1
}

func clearJSDeclState(st *jsDeclState) {
	if st != nil {
		*st = jsDeclState{}
	}
}

func markJSDeclAmbiguous(kind jsDeclKind, topSlice bool, st *jsDeclState, res *rxLineResult) {
	clearJSDeclState(st)
	if kind == jsDeclVar || topSlice {
		res.ambiguous = true
	}
}

func markJSDeclExpectNext(kind jsDeclKind, topSlice bool, st *jsDeclState, res *rxLineResult) {
	if st != nil {
		*st = jsDeclState{kind: kind, topSlice: topSlice, expectNext: true}
	} else if kind == jsDeclVar || topSlice {
		res.ambiguous = true
	}
}

func markJSDeclTentative(kind jsDeclKind, topSlice bool, st *jsDeclState) {
	if st != nil {
		*st = jsDeclState{kind: kind, topSlice: topSlice, tentative: true}
	}
}

func skipSpaces(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	return pos
}

func isJSIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$' || b >= 0x80
}

func isJSWordAt(s string, pos int, word string) bool {
	end := pos + len(word)
	return strings.HasPrefix(s[pos:], word) &&
		(pos == 0 || !isRxWordByte(s[pos-1])) &&
		(end >= len(s) || !isRxWordByte(s[end]))
}

func rxPyAssigns(stmt string) (decls, assigns []string) {
	b := parsePyBinds(stmt)
	return b.decls, b.assigns
}

func splitRxLHS(trim string) string {
	for i, d := 0, 0; i < len(trim); i++ {
		switch {
		case d == 0 && trim[i] == '=':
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
		case strings.IndexByte("([{", trim[i]) >= 0:
			d++
		case d > 0 && strings.IndexByte(")]}", trim[i]) >= 0:
			d--
		}
	}
	return ""
}

func recordRxOuter(rx []rxLine, from, to int, outer map[string]bool, isPy bool) {
	var declSt jsDeclState
	var matchStk []pyMatchFrame
	for i, nest, d := from, -1, 0; i <= to; i++ {
		if rx[i].blank || rx[i].inStr {
			d = recordRxOuterBlankOrStr(rx[i], outer, isPy, nest, d, &declSt)
			continue
		}
		trim := strings.TrimSpace(rx[i].clean)
		if isPy && skipRxPyOuterNested(rx[i], trim, outer, &nest) {
			continue
		}
		nest = -1
		if isPy && !rx[i].cont {
			if next, handled := stepRxPyMatchOuter(rx, i, to, trim, &matchStk, outer); handled {
				i = next
				continue
			}
		}
		recordRxOuterDecls(rx[i], trim, outer, isPy, d, &declSt)
		d += rx[i].openB - rx[i].closeB
	}
}

func recordRxOuterBlankOrStr(l rxLine, outer map[string]bool, isPy bool, nest, d int, declSt *jsDeclState) int {
	if isPy && nest < 0 {
		recordRxPyInterpOuter(l.interp, outer)
		return d
	}
	if !isPy && !l.blank {
		recordRxOuterDecls(l, strings.TrimSpace(l.clean), outer, false, d, declSt)
		return d + l.openB - l.closeB
	}
	return d
}

func skipRxPyOuterNested(l rxLine, trim string, outer map[string]bool, nest *int) bool {
	if *nest >= 0 && (l.cont || l.indent > *nest) {
		return true
	}
	if isRxNested(trim, true) {
		decls, _ := rxPyAssigns(trim)
		for _, id := range decls {
			outer[id] = true
		}
		*nest = l.indent
		return true
	}
	return false
}

func recordRxOuterDecls(l rxLine, trim string, outer map[string]bool, isPy bool, d int, declSt *jsDeclState) {
	if isPy {
		recordRxPyInterpOuter(l.interp, outer)
		decls, _ := rxPyAssigns(trim)
		for _, id := range decls {
			outer[id] = true
		}
		return
	}
	res := parseJSLine(trim, declSt, d == 0)
	for _, id := range res.varDecls {
		outer[id] = true
	}
	for _, id := range res.topLexDecls {
		outer[id] = true
	}
}

func recordRxPyInterpOuter(interp string, outer map[string]bool) {
	if interp == "" {
		return
	}
	for _, m := range rxPyWalrusRe.FindAllStringSubmatch(interp, -1) {
		outer[m[1]] = true
	}
}

func rxBareIdents(s string, isPy bool) []string {
	if isPy {
		return pyBareIdents(s)
	}
	var out []string
	for _, loc := range rxJSWordRe.FindAllStringIndex(s, -1) {
		id, before := s[loc[0]:loc[1]], s[:loc[0]]
		member := strings.HasSuffix(before, ".") && !strings.HasSuffix(before, "...") // spread reads the name
		if !member && isJSIdentStart(id[0]) && !jsKeySet[id] {
			out = append(out, id)
		}
	}
	return out
}

func rxLineBranches(clean string, isPy bool) int {
	return len(branchPattern.FindAllString(clean, -1)) +
		len(map[bool]*regexp.Regexp{true: rxPyLogicRe, false: logicalOpPattern}[isPy].FindAllString(clean, -1))
}

func hasRxExitWord(s string) bool {
	return strings.Contains(s, "return") || strings.Contains(s, "yield") || strings.Contains(s, "break") || strings.Contains(s, "continue")
}

func checkRxExit(trim string, inLoop, inSw, isPy, sticky, esc bool, ex int) (bool, bool, int) {
	if !hasRxExitWord(trim) {
		return sticky, esc, ex
	}
	for _, idx := range rxExitRe.FindAllStringSubmatchIndex(trim, -1) {
		if idx[0] > 0 && trim[idx[0]-1] == '.' {
			continue
		}
		kw, rest := trim[idx[2]:idx[3]], strings.TrimSpace(trim[idx[4]:idx[5]])
		if strings.HasPrefix(rest, ":") {
			continue // object literal key like { return: 1 }
		}
		if kw == "return" || kw == "yield" {
			sticky, ex = true, ex+1
			continue
		}
		if rxBranchEscapes(kw, rest, inLoop, inSw, isPy) {
			esc, ex = true, ex+1
		}
	}
	return sticky, esc, ex
}

func rxBranchEscapes(kw, rest string, inLoop, inSw, isPy bool) bool {
	if !isPy && rest != "" && !strings.HasPrefix(rest, ")") {
		return true
	}
	return (kw == "continue" && !inLoop) || (kw == "break" && !inLoop && !inSw)
}

func maybePushCtrl(loopStk, swStk []int, trim string, lvl int, isPy bool) ([]int, []int) {
	m := map[bool]*regexp.Regexp{true: rxPyCtrlRe, false: rxJSCtrlRe}[isPy].FindStringSubmatch(trim)
	if m == nil {
		return loopStk, swStk
	}
	if m[1] == "for" || m[1] == "while" || m[1] == "do" {
		return append(loopStk, lvl), swStk
	}
	if m[1] == "switch" {
		return loopStk, append(swStk, lvl)
	}
	return loopStk, swStk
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
	fn := max(strings.LastIndex(trim, "function"), strings.LastIndex(trim, "=>"))
	if fn < 0 || !strings.Contains(trim, "{") {
		return false
	}
	// In `if (xs.some(x => { … })) {` the callback is already closed and the
	// open brace belongs to the block, whose lines are not nested.
	body := strings.IndexByte(trim[fn:], '{')
	closed := body < 0 || findMatchingDelim(trim, fn+body) >= 0
	return !closed || strings.Count(trim, "{") <= strings.Count(trim, "}")
}

func rxNext(rx []rxLine, from, to int) int {
	for i := from; i <= to; i++ {
		if !rx[i].blank {
			return i
		}
	}
	return -1
}

type pyMatchFrame struct {
	matchIndent int
	caseIndent  int
}

type pyCaseHeader struct {
	pattern, guard, inlineSuite string
	hdrEnd                      int
	complete                    bool
}

type pyPatResult struct {
	captures  []string
	reads     []string
	ambiguous bool
}

func popPyMatchStack(stk []pyMatchFrame, indent int) []pyMatchFrame {
	for len(stk) > 0 && indent <= stk[len(stk)-1].matchIndent {
		stk = stk[:len(stk)-1]
	}
	return stk
}

func isPyMatchCaseLine(stk *[]pyMatchFrame, trim string, indent int) bool {
	if len(*stk) == 0 {
		return false
	}
	top := &(*stk)[len(*stk)-1]
	if top.caseIndent < 0 {
		top.caseIndent = indent
	}
	return indent == top.caseIndent && isPyCaseStart(trim)
}

func stepRxPyMatch(rx []rxLine, i, end int, trim string, lvl int, matchStk *[]pyMatchFrame, outer, local, newB, mut, read map[string]bool, inLoop bool, br *int, sticky, esc *bool, ex *int) (int, bool) {
	*matchStk = popPyMatchStack(*matchStk, lvl)
	if isPyMatchCaseLine(matchStk, trim, lvl) {
		return measureRxPyCase(rx, i, end, outer, local, newB, mut, read, inLoop, br, sticky, esc, ex), true
	}
	if isPyMatchHeader(rx, i) {
		*matchStk = append(*matchStk, pyMatchFrame{matchIndent: lvl, caseIndent: -1})
	}
	return i, false
}

func stepRxPyMatchOuter(rx []rxLine, i, to int, trim string, matchStk *[]pyMatchFrame, outer map[string]bool) (int, bool) {
	*matchStk = popPyMatchStack(*matchStk, rx[i].indent)
	if isPyMatchCaseLine(matchStk, trim, rx[i].indent) {
		return recordRxPyCaseOuter(rx, i, to, outer), true
	}
	if isPyMatchHeader(rx, i) {
		*matchStk = append(*matchStk, pyMatchFrame{matchIndent: rx[i].indent, caseIndent: -1})
	}
	return i, false
}

func measureRxPyCase(rx []rxLine, start, end int, outer, local, newB, mut, read map[string]bool, inLoop bool, br *int, sticky, esc *bool, ex *int) int {
	hdr := scanPyCaseHeader(rx, start, end)
	for k := start; k <= hdr.hdrEnd; k++ {
		if k > start {
			scanRxInterp(rx[k].interp, outer, local, newB, mut, read, false, true, sticky, ex)
		}
		*br += rxLineBranches(rx[k].clean, true)
	}
	if !hdr.complete {
		*sticky = true
		return hdr.hdrEnd
	}
	var patRes pyPatResult
	parsePyPattern(hdr.pattern, &patRes)
	if patRes.ambiguous {
		*sticky = true
	}
	recordPyBindings(patRes.captures, outer, local, newB, mut)
	recordPyReads(patRes.reads, outer, local, read)
	if hdr.guard != "" {
		scanRxPyGuard(hdr.guard, outer, local, newB, mut, read, inLoop, sticky, esc, ex)
	}
	for _, stmt := range splitPyInlineStmts(hdr.inlineSuite) {
		measureRxTrailing(stmt, outer, local, newB, mut, read, false, inLoop, false, true, false, nil, sticky, esc, ex)
	}
	return hdr.hdrEnd
}

func recordRxPyCaseOuter(rx []rxLine, start, to int, outer map[string]bool) int {
	hdr := scanPyCaseHeader(rx, start, to)
	for k := start; k <= hdr.hdrEnd; k++ {
		recordRxPyInterpOuter(rx[k].interp, outer)
	}
	if !hdr.complete {
		return hdr.hdrEnd
	}
	var patRes pyPatResult
	parsePyPattern(hdr.pattern, &patRes)
	for _, id := range patRes.captures {
		outer[id] = true
	}
	recordRxPyInterpOuter(hdr.guard, outer)
	for _, stmt := range splitPyInlineStmts(hdr.inlineSuite) {
		decls, _ := rxPyAssigns(stmt)
		for _, id := range decls {
			outer[id] = true
		}
	}
	return hdr.hdrEnd
}

func recordPyBindings(ids []string, outer, local, newB, mut map[string]bool) {
	for _, id := range ids {
		if outer[id] && !local[id] {
			mut[id] = true
		} else {
			local[id], newB[id] = true, true
		}
	}
}

func recordPyReads(ids []string, outer, local, read map[string]bool) {
	for _, id := range ids {
		if outer[id] && !local[id] {
			read[id] = true
		}
	}
}

func scanRxPyGuard(guard string, outer, local, newB, mut, read map[string]bool, inLoop bool, sticky, esc *bool, ex *int) {
	*sticky, *esc, *ex = checkRxExit(guard, inLoop, false, true, *sticky, *esc, *ex)
	*sticky = *sticky || rxStickyKeyword(guard, true)
	for _, m := range rxPyWalrusRe.FindAllStringSubmatch(guard, -1) {
		recordPyBindings([]string{m[1]}, outer, local, newB, mut)
	}
	scanRxMuts(guard, outer, local, mut, true)
	recordPyReads(rxBareIdents(guard, true), outer, local, read)
}

func isPyMatchHeader(rx []rxLine, start int) bool {
	trim := strings.TrimSpace(rx[start].clean)
	if !strings.HasPrefix(trim, "match") || len(trim) <= 5 || isRxWordByte(trim[5]) {
		return false
	}
	next := skipSpaces(trim, 5)
	return next < len(trim) && strings.IndexByte("=:.,;", trim[next]) < 0 && pyHeaderColon(trim) == len(trim)-1
}

func isPyCaseStart(trim string) bool {
	if !strings.HasPrefix(trim, "case") || len(trim) <= 4 || isRxWordByte(trim[4]) {
		return false
	}
	next := skipSpaces(trim, 4)
	return next < len(trim) && strings.IndexByte(":=.,;)]}", trim[next]) < 0
}

func scanPyCaseHeader(rx []rxLine, start, end int) pyCaseHeader {
	var buf strings.Builder
	depth, inGuard, inLambda := 0, false, false
	for j := start; j <= end; j++ {
		part, ok := pyCaseHeaderPart(rx, j, start)
		if !ok {
			break
		}
		if part == "" && j > start {
			continue
		}
		if colon := findPyCaseColon(part, &depth, &inGuard, &inLambda); colon >= 0 {
			buf.WriteString(part[:colon])
			pat, guard := splitPyCaseGuard(buf.String())
			return pyCaseHeader{
				pattern:     pat,
				guard:       guard,
				inlineSuite: strings.TrimSpace(part[colon+1:]),
				hdrEnd:      j,
				complete:    true,
			}
		}
		buf.WriteString(part)
		buf.WriteByte(' ')
	}
	return pyCaseHeader{hdrEnd: start, complete: false}
}

func pyCaseHeaderPart(rx []rxLine, j, start int) (string, bool) {
	if j == start {
		part := strings.TrimSpace(rx[j].clean)[4:]
		return stripPyTrailingBackslash(part), true
	}
	if rx[j].blank {
		return "", true
	}
	if !rx[j].cont && !rx[j].inStr {
		return "", false
	}
	return stripPyTrailingBackslash(strings.TrimSpace(rx[j].clean)), true
}

func stripPyTrailingBackslash(s string) string {
	return strings.TrimRight(strings.TrimSuffix(strings.TrimRight(s, " \t"), "\\"), " \t")
}

func findPyCaseColon(part string, depth *int, inGuard, inLambda *bool) int {
	for k := 0; k < len(part); k++ {
		if *depth == 0 && stepPyCaseTop(part, k, inGuard, inLambda) {
			return k
		}
		*depth = stepDelim(part[k], *depth)
	}
	return -1
}

func stepPyCaseTop(part string, k int, inGuard, inLambda *bool) bool {
	if !*inGuard && isPyKeywordAt(part, k, "if") {
		*inGuard = true
		return false
	}
	if *inGuard && isPyKeywordAt(part, k, "lambda") {
		*inLambda = true
		return false
	}
	if part[k] != ':' || strings.HasPrefix(part[k:], ":=") {
		return false
	}
	if *inLambda {
		*inLambda = false
		return false
	}
	return true
}

func splitPyCaseGuard(hdr string) (pattern, guard string) {
	for i, d := 0, 0; i < len(hdr); i++ {
		if d == 0 && isPyKeywordAt(hdr, i, "if") {
			return strings.TrimSpace(hdr[:i]), strings.TrimSpace(hdr[i+2:])
		}
		d = stepDelim(hdr[i], d)
	}
	return strings.TrimSpace(hdr), ""
}

func splitPyInlineStmts(suite string) []string {
	if suite == "" {
		return nil
	}
	var out []string
	for _, p := range splitTopByte(suite, ';') {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parsePyPattern(pat string, res *pyPatResult) {
	pat = strings.TrimSpace(pat)
	if pat == "" {
		res.ambiguous = true
		return
	}
	elems := splitTopCommas(pat)
	if len(elems) > 1 {
		parsePySeqElems(elems, res)
		return
	}
	parsePySinglePattern(pat, res)
}

func parsePySeqElems(elems []string, res *pyPatResult) {
	for _, e := range elems {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(e, "*"); ok {
			name := strings.TrimSpace(rest)
			if isPySimpleIdent(name) {
				addPyCapture(name, res)
			} else {
				res.ambiguous = true
			}
			continue
		}
		parsePySinglePattern(e, res)
	}
}

func parsePySinglePattern(pat string, res *pyPatResult) {
	pat = strings.TrimSpace(pat)
	if pat == "" {
		res.ambiguous = true
		return
	}
	if idx := findTopPyWord(pat, "as"); idx >= 0 {
		target := strings.TrimSpace(pat[idx+2:])
		if isPySimpleIdent(target) {
			addPyCapture(target, res)
		} else {
			res.ambiguous = true
		}
		parsePyOrPattern(pat[:idx], res)
		return
	}
	parsePyOrPattern(pat, res)
}

func parsePyOrPattern(pat string, res *pyPatResult) {
	parts := splitTopByte(pat, '|')
	for _, p := range parts {
		parsePyClosedPattern(strings.TrimSpace(p), res)
	}
}

func parsePyClosedPattern(pat string, res *pyPatResult) {
	if pat == "" {
		res.ambiguous = true
		return
	}
	switch pat[0] {
	case '[', '(':
		parsePyDelimSeq(pat, res)
		return
	case '{':
		parsePyDelimMapping(pat, res)
		return
	}
	if isPyStringLiteral(pat) || isPyNumberLiteral(pat) {
		return
	}
	parsePyNameOrClass(pat, res)
}

func parsePyDelimSeq(pat string, res *pyPatResult) {
	closeIdx := findMatchingDelim(pat, 0)
	if closeIdx != len(pat)-1 {
		res.ambiguous = true
		return
	}
	inner := strings.TrimSpace(pat[1:closeIdx])
	if inner != "" {
		parsePySeqElems(splitTopCommas(inner), res)
	}
}

func parsePyDelimMapping(pat string, res *pyPatResult) {
	closeIdx := findMatchingDelim(pat, 0)
	if closeIdx != len(pat)-1 {
		res.ambiguous = true
		return
	}
	for _, item := range splitTopCommas(pat[1:closeIdx]) {
		parsePyMappingItem(strings.TrimSpace(item), res)
	}
}

func parsePyMappingItem(item string, res *pyPatResult) {
	if item == "" {
		return
	}
	if rest, ok := strings.CutPrefix(item, "**"); ok {
		name := strings.TrimSpace(rest)
		if isPySimpleIdent(name) {
			addPyCapture(name, res)
		} else {
			res.ambiguous = true
		}
		return
	}
	colon := findTopByte(item, ':', 0)
	if colon < 0 {
		res.ambiguous = true
		return
	}
	if name, end := scanPyDottedIdent(strings.TrimSpace(item[:colon])); end > 0 && strings.ContainsRune(name, '.') {
		root, _, _ := strings.Cut(name, ".")
		res.reads = append(res.reads, root)
	}
	parsePySinglePattern(strings.TrimSpace(item[colon+1:]), res)
}

func parsePyNameOrClass(pat string, res *pyPatResult) {
	name, nextPos := scanPyDottedIdent(pat)
	if name == "" {
		res.ambiguous = true
		return
	}
	rest := strings.TrimSpace(pat[nextPos:])
	if rest == "" {
		if strings.ContainsRune(name, '.') {
			root, _, _ := strings.Cut(name, ".")
			res.reads = append(res.reads, root)
		} else {
			addPyCapture(name, res)
		}
		return
	}
	if !strings.HasPrefix(rest, "(") {
		res.ambiguous = true
		return
	}
	closeIdx := findMatchingDelim(rest, 0)
	if closeIdx != len(rest)-1 {
		res.ambiguous = true
		return
	}
	root, _, _ := strings.Cut(name, ".")
	res.reads = append(res.reads, root)
	parsePyClassArgs(rest[1:closeIdx], res)
}

func parsePyClassArgs(inner string, res *pyPatResult) {
	for _, arg := range splitTopCommas(inner) {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			continue
		}
		if eq := findTopByte(arg, '=', 0); eq > 0 && isPySimpleIdent(strings.TrimSpace(arg[:eq])) {
			parsePySinglePattern(strings.TrimSpace(arg[eq+1:]), res)
			continue
		}
		parsePySinglePattern(arg, res)
	}
}

func addPyCapture(name string, res *pyPatResult) {
	if name != "" && name != "_" && !pyKeySet[name] {
		res.captures = append(res.captures, name)
	}
}

func isPyKeywordAt(s string, pos int, word string) bool {
	end := pos + len(word)
	return strings.HasPrefix(s[pos:], word) &&
		(pos == 0 || (s[pos-1] != '.' && !isRxWordByte(s[pos-1]))) &&
		(end >= len(s) || !isRxWordByte(s[end]))
}

func findTopPyWord(s, word string) int {
	last := -1
	for i, d := 0, 0; i < len(s); i++ {
		if d == 0 && isPyKeywordAt(s, i, word) {
			last = i
		}
		d = stepDelim(s[i], d)
	}
	return last
}

func splitTopByte(s string, sep byte) []string {
	var parts []string
	start, d := 0, 0
	for i := 0; i < len(s); i++ {
		if d == 0 && s[i] == sep {
			parts, start = append(parts, s[start:i]), i+1
			continue
		}
		d = stepDelim(s[i], d)
	}
	return append(parts, s[start:])
}

func scanPyDottedIdent(s string) (string, int) {
	pos := skipSpaces(s, 0)
	if pos >= len(s) || !isPyIdentStart(s[pos]) {
		return "", 0
	}
	var b strings.Builder
	for {
		segStart := pos
		for pos < len(s) && isPyIdentCont(s[pos]) {
			pos++
		}
		b.WriteString(s[segStart:pos])
		dot := skipSpaces(s, pos)
		if dot >= len(s) || s[dot] != '.' {
			return b.String(), pos
		}
		nxt := skipSpaces(s, dot+1)
		if nxt >= len(s) || !isPyIdentStart(s[nxt]) {
			return "", 0
		}
		b.WriteByte('.')
		pos = nxt
	}
}

func isPyStringLiteral(s string) bool {
	pos, count := 0, 0
	for pos < len(s) {
		pos = skipSpaces(s, pos)
		if pos >= len(s) {
			break
		}
		pref := 0
		for pos < len(s) && pref < 2 && ((s[pos] >= 'a' && s[pos] <= 'z') || (s[pos] >= 'A' && s[pos] <= 'Z')) {
			pos++
			pref++
		}
		if !strings.HasPrefix(s[pos:], `""`) {
			return false
		}
		pos += 2
		count++
	}
	return count > 0
}

func isPyNumberLiteral(s string) bool {
	pos := skipSpaces(s, 0)
	if pos < len(s) && (s[pos] == '+' || s[pos] == '-') {
		pos = skipSpaces(s, pos+1)
	}
	pos = scanPyNumToken(s, pos)
	if pos < 0 {
		return false
	}
	pos = skipSpaces(s, pos)
	if pos == len(s) {
		return true
	}
	if s[pos] != '+' && s[pos] != '-' {
		return false
	}
	pos = skipSpaces(s, pos+1)
	end := scanPyNumToken(s, pos)
	if end <= pos || (s[end-1] != 'j' && s[end-1] != 'J') {
		return false
	}
	return skipSpaces(s, end) == len(s)
}

func scanPyNumToken(s string, pos int) int {
	if pos >= len(s) {
		return -1
	}
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	if !isDigit(s[pos]) && (s[pos] != '.' || pos+1 >= len(s) || !isDigit(s[pos+1])) {
		return -1
	}
	for pos < len(s) {
		ch := s[pos]
		if (ch == 'e' || ch == 'E') && pos+1 < len(s) && (s[pos+1] == '+' || s[pos+1] == '-') {
			pos += 2
			continue
		}
		if isPyIdentCont(ch) || ch == '.' {
			pos++
			continue
		}
		break
	}
	return pos
}

func isPySimpleIdent(s string) bool {
	if s == "" || !isPyIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isPyIdentCont(s[i]) {
			return false
		}
	}
	return true
}

func isPyIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isPyIdentCont(b byte) bool {
	return isPyIdentStart(b) || (b >= '0' && b <= '9')
}

// pyBinds lists the names one Python statement binds in its own scope.
type pyBinds struct {
	decls   []string // names bound (or unbound, for del)
	assigns []string // roots of attribute/subscript targets
	rmw     []string // subset of decls that is also read: `x += 1`, `del x`
}

// parsePyBinds parses a whole logical statement, including inline suites
// (`if a: b = 1`) and `;`-separated statements. Nested def/class bodies only
// contribute the bound name.
func parsePyBinds(stmt string) pyBinds {
	var b pyBinds
	stmt = strings.TrimSpace(stmt)
	for _, m := range rxPyWalrusRe.FindAllStringSubmatch(stmt, -1) {
		b.decls = append(b.decls, m[1])
	}
	suite := stmt
	if m := rxPyHeadRe.FindStringSubmatchIndex(stmt); m != nil {
		kw, rest := stmt[m[2]:m[3]], strings.TrimSpace(stmt[m[3]:])
		if kw == "def" || kw == "class" {
			b.target(rxPyNameRe.FindString(rest))
			return b
		}
		if colon := pyHeaderColon(rest); colon >= 0 {
			b.header(kw, rest[:colon])
			suite = rest[colon+1:]
		}
	}
	for _, s := range splitPyInlineStmts(suite) {
		b.simple(s)
	}
	return b
}

// pyHeaderColon finds the colon ending a compound-statement header, skipping
// walrus operators and lambda colons.
func pyHeaderColon(s string) int {
	lambdas := 0
	for i, d := 0, 0; i < len(s); i++ {
		if d == 0 && isPyKeywordAt(s, i, "lambda") {
			lambdas++
		}
		if d == 0 && s[i] == ':' && !strings.HasPrefix(s[i:], ":=") {
			if lambdas == 0 {
				return i
			}
			lambdas--
		}
		d = stepDelim(s[i], d)
	}
	return -1
}

func (b *pyBinds) header(kw, hdr string) {
	switch kw {
	case "for":
		for i, d := 0, 0; i < len(hdr); i++ {
			if d == 0 && isPyKeywordAt(hdr, i, "in") {
				b.target(hdr[:i])
				return
			}
			d = stepDelim(hdr[i], d)
		}
	case "with", "except":
		// `as` may sit inside parentheses: with (open(a) as f, open(b) as g):
		for i := range hdr {
			if isPyKeywordAt(hdr, i, "as") {
				b.target(pyAsTarget(hdr[i+2:]))
			}
		}
	}
}

func pyAsTarget(s string) string {
	for i, d := 0, 0; i < len(s); i++ {
		if d == 0 && strings.IndexByte(",)]}", s[i]) >= 0 {
			return s[:i]
		}
		d = stepDelim(s[i], d)
	}
	return s
}

func (b *pyBinds) simple(s string) {
	if rest, ok := strings.CutPrefix(s, "import "); ok {
		b.imports(rest)
		return
	}
	if m := rxPyFromRe.FindStringSubmatch(s); m != nil {
		b.imports(strings.Trim(strings.TrimSpace(m[1]), "()"))
		return
	}
	if m := rxPyTypeRe.FindStringSubmatch(s); m != nil {
		b.target(m[1])
		return
	}
	if isPyKeywordAt(s, 0, "del") {
		n := len(b.decls)
		b.target(s[3:])
		b.rmw = append(b.rmw, b.decls[n:]...)
		return
	}
	b.assignment(s)
}

func (b *pyBinds) imports(list string) {
	for _, part := range strings.Split(list, ",") {
		if f := strings.Fields(part); len(f) == 3 && f[1] == "as" {
			b.target(f[2])
		} else if len(f) > 0 {
			b.target(rxPyNameRe.FindString(f[0]))
		}
	}
}

// assignment handles plain, chained, annotated and augmented assignments.
func (b *pyBinds) assignment(s string) {
	start := 0
	for i, d := 0, 0; i < len(s); i++ {
		if d == 0 && isPyKeywordAt(s, i, "lambda") {
			return // later `=` signs are lambda defaults
		}
		if d == 0 && isPyAssignOp(s, i) {
			b.assignTarget(s[start:i])
			start = i + 1
		}
		d = stepDelim(s[i], d)
	}
}

// isPyAssignOp reports whether s[i] is the `=` of a plain or augmented
// assignment rather than part of `==`, `!=`, `<=`, `>=` or `:=`.
func isPyAssignOp(s string, i int) bool {
	if s[i] != '=' || strings.HasPrefix(s[i+1:], "=") {
		return false
	}
	before := s[:i]
	if strings.HasSuffix(before, "<<") || strings.HasSuffix(before, ">>") {
		return true
	}
	return i > 0 && strings.IndexByte("=!<>:", s[i-1]) < 0
}

func (b *pyBinds) assignTarget(seg string) {
	lhs := strings.TrimRight(seg, "+-*/%&|^@<>")
	n, aug := len(b.decls), lhs != seg
	if colon := findTopByte(lhs, ':', 0); colon >= 0 {
		lhs = lhs[:colon] // annotation
	}
	b.target(lhs)
	if aug {
		b.rmw = append(b.rmw, b.decls[n:]...)
	}
}

func (b *pyBinds) target(s string) {
	s = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(s), "*"))
	if s == "" {
		return
	}
	if parts := splitTopCommas(s); len(parts) > 1 {
		for _, p := range parts {
			b.target(p)
		}
		return
	}
	if (s[0] == '(' || s[0] == '[') && findMatchingDelim(s, 0) == len(s)-1 {
		b.target(s[1 : len(s)-1])
		return
	}
	if id := rxPyNameRe.FindString(s); id == s {
		if !pyKeySet[id] {
			b.decls = append(b.decls, id)
		}
	} else if ids := pyBareIdents(s); len(ids) > 0 {
		b.assigns = append(b.assigns, ids[0])
	}
}

func pyBareIdents(s string) []string {
	var out []string
	for _, loc := range rxPyWordRe.FindAllStringIndex(s, -1) {
		id := s[loc[0]:loc[1]]
		attr := loc[0] > 0 && s[loc[0]-1] == '.'
		strPrefix := loc[1] < len(s) && s[loc[1]] == '"'
		if !attr && !strPrefix && !pyKeySet[id] && rxPyNameRe.MatchString(id) {
			out = append(out, id)
		}
	}
	return out
}

func pyParamNames(sig string) []string {
	lp := findTopByte(sig, '(', 0)
	if lp < 0 {
		return nil
	}
	rp := findMatchingDelim(sig, lp)
	if rp < 0 {
		return nil
	}
	return pyLeadingNames(sig[lp+1 : rp])
}

func pyLeadingNames(list string) []string {
	var out []string
	for _, p := range splitTopCommas(list) {
		if id := rxPyNameRe.FindString(strings.TrimLeft(p, "* \t")); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// rxUses records where a function's names are used. facts and the fields below
// it are filled for Python only, where every binding is function-wide.
type rxUses struct {
	first    map[string]int // first line mentioning each name
	last     map[string]int // last line mentioning each name
	facts    []pyFact
	loops    [][2]int
	captured map[string]int   // first line of a closure reading the name
	scoped   map[string][]int // lines declaring the name global/nonlocal
}

// pyFact summarizes one logical statement of the function's own scope.
type pyFact struct {
	line, indent int
	compound     bool // bindings are only certain inside the suite
	binds        []string
	nonlocals    []string // enclosing names a nested def rebinds
	loads        map[string]bool
}

func (u *rxUses) scanPyScope(rx []rxLine, from, to int) {
	u.captured, u.scoped = map[string]int{}, map[string][]int{}
	for i := from; i <= to; {
		if rx[i].blank {
			i++
			continue
		}
		trim, next := strings.TrimSpace(rx[i].clean), pyStmtEnd(rx, i, to)+1
		for _, id := range pyScopeDecls(trim) {
			u.scoped[id] = append(u.scoped[id], i)
		}
		if m := rxPyCtrlRe.FindStringSubmatch(trim); m != nil && (m[1] == "for" || m[1] == "while") {
			u.loops = append(u.loops, [2]int{i, pyEnd(rx, i, to, rx[i].indent)})
		}
		f := newPyFact(rx, i, next-1)
		closure := pyLambdaFree(pyStmtText(rx, i, next-1))
		if isRxNested(trim, true) {
			next = pyEnd(rx, i, to, rx[i].indent) + 1
			closure = pyFreeNames(rx, i, next-1)
			f.nonlocals = pyNestedNonlocals(rx, i, next-1)
		}
		for id := range closure {
			if _, seen := u.captured[id]; !seen {
				u.captured[id] = i
			}
		}
		u.facts = append(u.facts, f)
		i = next
	}
}

func pyStmtEnd(rx []rxLine, i, to int) int {
	for i < to && (rx[i+1].cont || rx[i+1].inStr) {
		i++
	}
	return i
}

// pyStmtText returns a statement's code plus its f-string expressions.
func pyStmtText(rx []rxLine, start, end int) string {
	text := rx[start].clean
	for k := start; k <= end; k++ {
		if rx[k].interp != "" {
			text += " ; " + rx[k].interp
		}
	}
	return text
}

func newPyFact(rx []rxLine, start, end int) pyFact {
	trim := strings.TrimSpace(rx[start].clean)
	f := pyFact{line: start, indent: rx[start].indent, loads: map[string]bool{}}
	b := pyStmtBinds(rx, start, end)
	f.binds = b.decls
	f.compound = isPyCaseStart(trim) || (rxPyHeadRe.MatchString(trim) && !isRxNested(trim, true))
	stores := map[string]int{}
	for _, id := range b.decls {
		stores[id]++
	}
	for _, id := range pyBareIdents(pyStmtText(rx, start, end)) {
		if stores[id]--; stores[id] < 0 {
			f.loads[id] = true
		}
	}
	for _, id := range b.rmw {
		f.loads[id] = true
	}
	return f
}

func pyStmtBinds(rx []rxLine, start, end int) pyBinds {
	trim := strings.TrimSpace(rx[start].clean)
	b := pyBinds{}
	var hdr pyCaseHeader
	if isPyCaseStart(trim) {
		hdr = scanPyCaseHeader(rx, start, start)
	}
	if hdr.complete {
		var pat pyPatResult
		parsePyPattern(hdr.pattern, &pat)
		b = parsePyBinds(hdr.inlineSuite)
		b.decls = append(b.decls, pat.captures...)
		b.decls = append(b.decls, parsePyBinds(hdr.guard).decls...)
	} else {
		b = parsePyBinds(trim)
	}
	for k := start; k <= end; k++ {
		for _, m := range rxPyWalrusRe.FindAllStringSubmatch(rx[k].interp, -1) {
			b.decls = append(b.decls, m[1])
		}
	}
	return b
}

func pyScopeDecls(stmt string) []string {
	var out []string
	if colon := pyHeaderColon(stmt); colon >= 0 && rxPyHeadRe.MatchString(stmt) {
		stmt = stmt[colon+1:]
	}
	for _, s := range splitPyInlineStmts(stmt) {
		if isPyKeywordAt(s, 0, "global") || isPyKeywordAt(s, 0, "nonlocal") {
			out = append(out, pyBareIdents(s)...)
		}
	}
	return out
}

func pyNestedNonlocals(rx []rxLine, start, end int) []string {
	var out []string
	for i := start; i <= end; i++ {
		if strings.Contains(rx[i].clean, "nonlocal") {
			out = append(out, pyScopeDecls(strings.TrimSpace(rx[i].clean))...)
		}
	}
	return out
}

func pyLambdaFree(text string) map[string]bool {
	if !rxPyLambdaRe.MatchString(text) {
		return nil
	}
	free := map[string]bool{}
	for _, id := range pyBareIdents(text) {
		free[id] = true
	}
	for _, m := range rxPyLambdaRe.FindAllStringSubmatch(text, -1) {
		for _, id := range pyLeadingNames(m[1]) {
			delete(free, id)
		}
	}
	return free
}

// pyFreeNames returns the names a nested def/class may read from the
// enclosing function. Class-level names stay free: methods do not see them.
func pyFreeNames(rx []rxLine, start, end int) map[string]bool {
	free, own := map[string]bool{}, map[string]bool{}
	header := pyStmtEnd(rx, start, end)
	isClass := strings.HasPrefix(strings.TrimSpace(rx[start].clean), "class ")
	for _, id := range pyBareIdents(pyStmtText(rx, start, header)) {
		free[id] = true
	}
	if !isClass {
		for _, id := range pyParamNames(rx[start].clean) {
			own[id] = true
		}
	}
	var shared []string
	for i := header + 1; i <= end; {
		if rx[i].blank {
			i++
			continue
		}
		trim, last := strings.TrimSpace(rx[i].clean), pyStmtEnd(rx, i, end)
		for _, id := range pyStmtBinds(rx, i, last).decls {
			own[id] = !isClass
		}
		shared = append(shared, pyScopeDecls(trim)...)
		if isRxNested(trim, true) {
			last = pyEnd(rx, i, end, rx[i].indent)
			maps.Copy(free, pyFreeNames(rx, i, last))
		} else {
			for _, id := range pyBareIdents(pyStmtText(rx, i, last)) {
				free[id] = true
			}
		}
		i = last + 1
	}
	for _, id := range shared {
		own[id] = false
	}
	maps.DeleteFunc(free, func(id string, _ bool) bool { return own[id] })
	return free
}

// pyLeaks reports whether moving rx[start..end] into a helper would lose a
// binding the caller can still observe: through a later use, the next pass of
// an enclosing loop, a closure created earlier, or a global/nonlocal
// declaration that stays behind.
func (u *rxUses) pyLeaks(start, end int, outer map[string]bool) bool {
	binds, nonlocals := map[string]bool{}, map[string]bool{}
	for _, f := range u.facts {
		if f.line < start || f.line > end {
			continue
		}
		for _, id := range f.binds {
			binds[id] = true
		}
		for _, id := range f.nonlocals {
			nonlocals[id] = true
		}
	}
	for id := range nonlocals {
		if outer[id] || (!binds[id] && u.last[id] > end) {
			return true
		}
	}
	for id := range binds {
		if u.pyBindLeaks(id, start, end, outer[id]) {
			return true
		}
	}
	return false
}

func (u *rxUses) pyBindLeaks(id string, start, end int, isOuter bool) bool {
	for _, ln := range u.scoped[id] {
		if ln < start || ln > end {
			return true
		}
	}
	if ln, ok := u.captured[id]; ok && ln < start {
		return true
	}
	if isOuter {
		return false // reported to the reader as an outer mutation
	}
	if u.last[id] > end {
		return true
	}
	for _, lp := range u.loops {
		if lp[0] < start && lp[1] >= end && u.pyReadBeforeBind(id, lp[0], end) {
			return true
		}
	}
	return false
}

// pyReadBeforeBind reports whether a statement in [from, to] may read id
// before that pass has bound it, i.e. may see the previous iteration's value.
// A binding covers what follows it until the code dedents below it.
func (u *rxUses) pyReadBeforeBind(id string, from, to int) bool {
	cover := -1
	for _, f := range u.facts {
		if f.line < from || f.line > to {
			continue
		}
		if f.indent < cover {
			cover = -1
		}
		if cover < 0 && f.loads[id] {
			return true
		}
		if !slices.Contains(f.binds, id) {
			continue
		}
		need := f.indent
		if f.compound {
			need++
		}
		if cover < 0 || need < cover {
			cover = need
		}
	}
	return false
}
