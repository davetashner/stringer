// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"regexp"
	"strings"
	"unicode"
)

// jsxMode is the syntactic context the JSX/TSX lexer is in.
type jsxMode int

const (
	jsxCode     jsxMode = iota // JavaScript, including `{...}` containers
	jsxTemplate                // template literal text
	jsxOpenTag                 // `<Name ...`
	jsxCloseTag                // `</Name`
	jsxText                    // children between an opening and closing tag
)

type jsxFrame struct {
	mode  jsxMode
	angle int // open type-argument brackets in `<Name<T> ...`
}

// jsxLexer reduces JSX/TSX lines to the delimiters that are real code, carrying
// its state across lines. Only a stateful scan can tell the string in
// `() => "("` from the apostrophe in `<p>don't (`.
//
// Comments are dropped, strings and regex literals become `""`, and template
// literals and outermost JSX elements become a parenthesized group holding only
// their `{...}` expressions, so one left open at the end of a line keeps the
// surrounding expression open too.
type jsxLexer struct {
	stack     []jsxFrame
	quote     rune   // open string literal or attribute value
	inComment bool   // inside a block comment
	prev      string // last non-blank cleaned line

	lines   []string // the source being lexed
	next    int      // index of the next line to lex
	lineEnd int      // byte offset in src of the current line's end
	src     string   // lines joined, built on first use by unread

	runes []rune
	pos   int
	out   strings.Builder
}

// newJSXLexer returns a lexer for lines, the first of which must start in plain
// code.
func newJSXLexer(lines []string) *jsxLexer {
	return &jsxLexer{stack: []jsxFrame{{mode: jsxCode}}, lines: lines, lineEnd: -1}
}

// unread returns the source from pos on, including the lines not yet lexed.
func (l *jsxLexer) unread() string {
	if l.src == "" {
		// The rune round trip normalizes invalid UTF-8 as in l.runes, so that
		// offsets computed from either agree.
		l.src = string([]rune(strings.Join(l.lines, "\n")))
	}
	return l.src[l.lineEnd-len(string(l.runes[l.pos:])):]
}

func (l *jsxLexer) top() *jsxFrame { return &l.stack[len(l.stack)-1] }

func (l *jsxLexer) push(mode jsxMode) { l.stack = append(l.stack, jsxFrame{mode: mode}) }

func (l *jsxLexer) pop() {
	if len(l.stack) > 1 {
		l.stack = l.stack[:len(l.stack)-1]
	}
}

// at reports whether the unread input starts with the ASCII string s.
func (l *jsxLexer) at(s string) bool {
	return strings.HasPrefix(string(l.runes[l.pos:min(l.pos+len(s), len(l.runes))]), s)
}

// cleanLine consumes the next source line and returns its cleaned form.
func (l *jsxLexer) cleanLine() string {
	l.runes, l.pos = []rune(l.lines[l.next]), 0
	l.next++
	l.lineEnd += 1 + len(string(l.runes))
	l.out.Reset()
	for l.pos < len(l.runes) {
		switch {
		case l.inComment:
			l.stepComment()
		case l.quote != 0:
			l.stepQuote()
		default:
			l.step()
		}
	}
	// A string literal spans lines only through a trailing backslash, which
	// moves pos past the end; a quoted attribute value may contain newlines.
	if l.pos == len(l.runes) && l.top().mode == jsxCode {
		l.quote = 0
	}
	clean := l.out.String()
	if strings.TrimSpace(clean) != "" {
		l.prev = clean
	}
	return clean
}

func (l *jsxLexer) step() {
	switch l.top().mode {
	case jsxCode:
		l.stepCode()
	case jsxTemplate:
		l.stepTemplate()
	case jsxText:
		l.stepText()
	default:
		l.stepTag()
	}
}

func (l *jsxLexer) stepComment() {
	if l.at("*/") {
		l.inComment = false
		l.pos++
	}
	l.pos++
}

func (l *jsxLexer) stepQuote() {
	switch ch := l.runes[l.pos]; {
	case ch == '\\' && l.top().mode == jsxCode: // attribute values have no escapes
		l.pos++
	case ch == l.quote:
		l.quote = 0
	}
	l.pos++
}

// skipComment consumes a comment opener, reporting whether there was one.
func (l *jsxLexer) skipComment() bool {
	if l.at("//") {
		l.pos = len(l.runes)
		return true
	}
	if l.at("/*") {
		l.inComment = true
		l.pos += 2
		return true
	}
	return false
}

func (l *jsxLexer) openBrace() {
	l.out.WriteByte('{')
	l.push(jsxCode)
}

func (l *jsxLexer) stepCode() {
	if l.skipComment() {
		return
	}
	ch := l.runes[l.pos]
	switch ch {
	case '"', '\'':
		l.quote = ch
		l.out.WriteString(`""`)
	case '`':
		l.out.WriteByte('(')
		l.push(jsxTemplate)
	case '{':
		l.openBrace()
	case '}':
		l.out.WriteByte('}')
		l.pop()
	case '/':
		if end := jsRegexLiteralEnd(l.runes, l.pos, l.out.String()); end > 0 {
			l.out.WriteString(`""`)
			l.pos = end
			return
		}
		l.out.WriteRune(ch)
	case '<':
		if l.startsElement() {
			l.openElement()
		} else {
			l.out.WriteRune(ch)
		}
	default:
		l.out.WriteRune(ch)
	}
	l.pos++
}

func (l *jsxLexer) stepTemplate() {
	switch {
	case l.at(`\`):
		l.pos++
	case l.at("`"):
		l.out.WriteByte(')')
		l.pop()
	case l.at("${"):
		l.pos++
		l.openBrace()
	}
	l.pos++
}

func (l *jsxLexer) stepText() {
	switch {
	case l.at("</"):
		l.pos++
		l.push(jsxCloseTag)
	case l.at("<"):
		l.openElement()
	case l.at("{"):
		l.openBrace()
	}
	l.pos++
}

func (l *jsxLexer) stepTag() {
	if l.skipComment() {
		return
	}
	tag := l.top()
	switch ch := l.runes[l.pos]; ch {
	case '"', '\'':
		l.quote = ch
	case '{':
		l.openBrace()
	case '<':
		if l.pos > 0 && l.runes[l.pos-1] == '=' { // attr=<b/>
			l.openElement()
		} else {
			tag.angle++
		}
	case '>':
		l.endTag(tag)
	}
	l.pos++
}

// endTag handles a '>' inside a tag.
func (l *jsxLexer) endTag(tag *jsxFrame) {
	var before rune
	if l.pos > 0 {
		before = l.runes[l.pos-1]
	}
	switch {
	case tag.angle > 0:
		if before != '=' { // `=>` inside type arguments
			tag.angle--
		}
	case tag.mode == jsxCloseTag:
		l.pop()
		l.closeElement()
	case before == '/':
		l.closeElement()
	default:
		tag.mode = jsxText
	}
}

func (l *jsxLexer) openElement() {
	if l.top().mode != jsxText {
		l.out.WriteByte('(')
	}
	l.push(jsxOpenTag)
}

func (l *jsxLexer) closeElement() {
	l.pop()
	if l.top().mode != jsxText {
		l.out.WriteByte(')')
	}
}

// tsxGap matches the whitespace and comments allowed between two tokens.
const tsxGap = `(?:\s|//[^\n]*\n|/\*(?s:.*?)\*/)`

// tsxTypeParams matches a `<` opening type parameters rather than an element:
// `<T,>`, `<T = U>`, `<T extends U>` and `<const T>`.
var tsxTypeParams = regexp.MustCompile(`^<(?:const` + tsxGap + `+[A-Za-z_$]|[A-Za-z_$][\w$]*(?:` +
	tsxGap + `*[,=]|` + tsxGap + `+extends(?:` + tsxGap + `*[{(\["'` + "`" + `]|` + tsxGap + `+[^\s=>/])))`)

// tsxBareTypeParam matches `<T>(`, which opens either a generic signature, as in
// the type `<T>(x: T) => T`, or an element whose text starts with a parenthesis.
var tsxBareTypeParam = regexp.MustCompile(`^<([A-Za-z_$][\w$]*)` + tsxGap + `*>` + tsxGap + `*\(`)

// hasClosingTag reports whether src, which starts with `<name`, goes on to close
// that element. Tags of the same name are paired up, so that a type parameter is
// not closed by the end of an unrelated element further down.
func hasClosingTag(src, name string) bool {
	tags := regexp.MustCompile(`</?` + regexp.QuoteMeta(name) + `(?:[^\w$.:-]|$)`)
	depth := 0
	for _, m := range tags.FindAllStringIndex(src, -1) {
		switch {
		case src[m[0]+1] == '/':
			if depth--; depth <= 0 {
				return true
			}
		case !selfClosingTag(src[m[0]:]):
			depth++
		}
	}
	return false
}

// selfClosingTag reports whether the tag that src starts with ends in `/>`.
func selfClosingTag(src string) bool {
	braces := 0
	var quote byte
	for i := 0; i < len(src); i++ {
		switch ch := src[i]; {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '"' || ch == '\'':
			quote = ch
		case ch == '{':
			braces++
		case ch == '}':
			braces--
		case ch == '>' && braces == 0:
			return src[i-1] == '/'
		}
	}
	return false
}

// startsElement reports whether the '<' at pos opens a JSX element rather than
// being a comparison or the start of type parameters.
func (l *jsxLexer) startsElement() bool {
	if l.pos+1 >= len(l.runes) {
		return false
	}
	if next := l.runes[l.pos+1]; next != '>' && next != '_' && next != '$' && !unicode.IsLetter(next) {
		return false
	}
	if !jsRegexCanFollow(l.prev+" "+l.out.String(), 'x') {
		return false
	}
	rest := l.unread() // type parameters and signatures may span lines
	if tsxTypeParams.MatchString(rest) {
		return false
	}
	m := tsxBareTypeParam.FindStringSubmatch(rest)
	return m == nil || hasClosingTag(rest, m[1])
}

// braceLineCleaner prepares the lines of one function for delimiter counting.
// Lines must be requested starting at the function's declaration, where the
// JSX/TSX lexer state is known to be plain code.
type braceLineCleaner struct {
	lines []string
	start int
	ext   string
	lexer *jsxLexer // nil outside JSX/TSX
	clean []string  // lexed lines from start on
}

func newBraceLineCleaner(lines []string, start int, ext string) *braceLineCleaner {
	c := &braceLineCleaner{lines: lines, start: start, ext: ext}
	if ext == ".jsx" || ext == ".tsx" {
		c.lexer = newJSXLexer(lines[start:])
	}
	return c
}

// line returns the cleaned form of lines[i], for i >= start.
func (c *braceLineCleaner) line(i int) string {
	if c.lexer == nil {
		return stripStringsAndComments(c.lines[i], c.ext)
	}
	for c.start+len(c.clean) <= i {
		c.clean = append(c.clean, c.lexer.cleanLine())
	}
	return c.clean[i-c.start]
}
