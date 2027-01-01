// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import "regexp"

// jsShorthandMethod matches the `name(args) {` form shared by class methods
// and object-literal method shorthands. Only the enclosing brace tells the
// two apart, see scanJSObjectLines.
var jsShorthandMethod = regexp.MustCompile(`^\s*(?:async\s+)?\w+\s*\([^)]*\)\s*\{`)

// jsObjectKeywords are keywords after which `{` opens an object literal
// rather than a block. Notably `void` is excluded because TypeScript return
// types (`foo(): void {`) precede function/method bodies, not object literals.
var jsObjectKeywords = map[string]bool{
	"return": true, "default": true, "yield": true, "await": true,
	"throw": true, "in": true, "of": true,
}

// jsRegexpKeywords are keywords after which `/` opens a regexp literal.
var jsRegexpKeywords = map[string]bool{
	"return": true, "default": true, "yield": true, "await": true, "typeof": true,
	"void": true, "delete": true, "throw": true, "new": true, "in": true, "of": true,
	"case": true,
}

type jsBrace int

const (
	jsBlock    jsBrace = iota // function, class, control-flow or type body
	jsObject                  // object literal
	jsTemplate                // `${ ... }` inside a template literal
)

// Synthetic values of jsBraceScanner.last for multi-byte tokens.
const (
	jsTokArrow     byte = 1 // `=>`
	jsTokCaseColon byte = 2 // the `:` ending a `case x:` or `default:` label
	jsTokLiteral   byte = 3 // a string, template or regexp literal
)

// jsBraceScanner is a small JS/TS tokenizer that classifies every `{` from
// the token before it. JSX text is tokenized as code; quotes that follow a
// letter ("don't") are ignored and other strings end at the newline, so a
// stray apostrophe cannot affect more than its own line.
type jsBraceScanner struct {
	src     string
	pos     int
	stack   []jsBrace
	word    string // previous token when it is a word, else ""
	last    byte   // previous token when it is not a word
	caseAt  int    // stack depth of an open `case` label, or -1
	line    int
	objLine []bool
}

// scanJSObjectLines reports, per line, whether the line starts directly
// inside an object literal, i.e. its innermost open brace is one. A method
// on such a line is a property: whoever receives the object calls it.
func scanJSObjectLines(src string, lineCount int) []bool {
	s := &jsBraceScanner{src: src, caseAt: -1, objLine: make([]bool, lineCount)}
	for s.pos < len(s.src) {
		s.next()
	}
	return s.objLine
}

func (s *jsBraceScanner) peek(offset int) byte {
	if s.pos+offset < len(s.src) {
		return s.src[s.pos+offset]
	}
	return 0
}

func (s *jsBraceScanner) top() jsBrace {
	if len(s.stack) == 0 {
		return jsBlock
	}
	return s.stack[len(s.stack)-1]
}

func (s *jsBraceScanner) setLast(b byte) { s.word, s.last = "", b }

// newline advances the line counter. inCode is false inside comments and
// template literal text, where nothing is a definition.
func (s *jsBraceScanner) newline(inCode bool) {
	s.line++
	if s.line < len(s.objLine) {
		s.objLine[s.line] = inCode && s.top() == jsObject
	}
}

// next consumes one token, or one piece of whitespace or comment.
func (s *jsBraceScanner) next() {
	if s.skipTrivia() {
		return
	}
	ch := s.src[s.pos]
	switch {
	case isJSWordByte(ch):
		s.readWord()
	case ch == '/' && s.regexpAllowed():
		s.skipDelimited('/')
	case ch == '"' || ch == '\'':
		s.readQuote(ch)
	case ch == '`':
		s.pos++
		s.readTemplate()
	case ch == '=' && s.peek(1) == '>':
		s.pos += 2
		s.setLast(jsTokArrow)
	default:
		s.readPunct(ch)
	}
}

// skipTrivia consumes a whitespace byte or a comment, which leave the
// previous token unchanged. It reports whether there was one.
func (s *jsBraceScanner) skipTrivia() bool {
	switch s.src[s.pos] {
	case '\n':
		s.newline(true)
		s.pos++
		return true
	case ' ', '\t', '\r':
		s.pos++
		return true
	case '/':
		return s.skipComment()
	}
	return false
}

// skipComment consumes the comment starting at the current `/`, if any.
func (s *jsBraceScanner) skipComment() bool {
	switch s.peek(1) {
	case '/':
		for s.pos < len(s.src) && s.src[s.pos] != '\n' {
			s.pos++
		}
		return true
	case '*':
		s.skipBlockComment()
		return true
	}
	return false
}

// readQuote consumes a string literal, or only the single quote itself when it
// follows a letter and so is an apostrophe in JSX text.
func (s *jsBraceScanner) readQuote(quote byte) {
	if quote == '\'' && s.pos > 0 && isJSWordByte(s.src[s.pos-1]) {
		s.pos++
		return
	}
	s.skipDelimited(quote)
}

func (s *jsBraceScanner) readWord() {
	prevLast := s.last
	start := s.pos
	for s.pos < len(s.src) && isJSWordByte(s.src[s.pos]) {
		s.pos++
	}
	s.word, s.last = s.src[start:s.pos], 0
	if s.word == "case" && s.top() != jsObject && prevLast != '.' {
		s.caseAt = len(s.stack)
	}
}

func (s *jsBraceScanner) readPunct(ch byte) {
	s.pos++
	switch ch {
	case '{':
		kind := jsBlock
		if s.opensObject() {
			kind = jsObject
		}
		s.stack = append(s.stack, kind)
	case '}':
		closed := s.top()
		if len(s.stack) > 0 {
			s.stack = s.stack[:len(s.stack)-1]
		}
		if s.caseAt > len(s.stack) {
			s.caseAt = -1
		}
		if closed == jsTemplate {
			s.readTemplate()
			return
		}
	case ';':
		if s.caseAt == len(s.stack) {
			s.caseAt = -1
		}
	case ':':
		if s.caseAt == len(s.stack) || (s.word == "default" && s.top() != jsObject) {
			s.caseAt = -1
			s.setLast(jsTokCaseColon)
			return
		}
	}
	s.setLast(ch)
}

// opensObject reports whether a `{` at the current position starts an
// object literal rather than a block, class or function body.
func (s *jsBraceScanner) opensObject() bool {
	if s.word != "" {
		return jsObjectKeywords[s.word]
	}
	switch s.last {
	case '(', '[', ',', '=', ':', '?', '&', '|', '.':
		return true
	case '{':
		// JSX `opts={{ ... }}`: a block cannot follow an attribute's `{`.
		return s.top() != jsBlock
	}
	return false
}

// regexpAllowed reports whether a `/` at the current position can start a
// regexp literal. After `<` or `}` it is a JSX tag, not a pattern.
func (s *jsBraceScanner) regexpAllowed() bool {
	if s.word != "" {
		return jsRegexpKeywords[s.word]
	}
	switch s.last {
	case 0, '(', '[', ',', '=', ':', '?', '&', '|', '!', '{', ';', jsTokArrow, jsTokCaseColon:
		return true
	}
	return false
}

// skipDelimited consumes a string or regexp literal up to its closing
// delimiter or the end of the line.
func (s *jsBraceScanner) skipDelimited(delim byte) {
	inClass := false
	s.pos++
	for s.pos < len(s.src) && s.src[s.pos] != '\n' {
		ch := s.src[s.pos]
		s.pos++
		switch {
		case ch == '\\' && s.pos < len(s.src) && s.src[s.pos] != '\n':
			s.pos++
		case delim == '/' && ch == '[':
			inClass = true
		case delim == '/' && ch == ']':
			inClass = false
		case ch == delim && !inClass:
			s.setLast(jsTokLiteral)
			return
		}
	}
	s.setLast(jsTokLiteral)
}

func (s *jsBraceScanner) skipBlockComment() {
	s.pos += 2
	for s.pos < len(s.src) {
		if s.src[s.pos] == '*' && s.peek(1) == '/' {
			s.pos += 2
			return
		}
		if s.src[s.pos] == '\n' {
			s.newline(false)
		}
		s.pos++
	}
}

// readTemplate consumes template literal text up to the closing backtick or
// the next `${`, whose matching `}` resumes the template.
func (s *jsBraceScanner) readTemplate() {
	for s.pos < len(s.src) {
		ch := s.src[s.pos]
		switch {
		case ch == '\\' && s.peek(1) != '\n':
			s.pos++
		case ch == '\n':
			s.newline(false)
		case ch == '`':
			s.pos++
			s.setLast(jsTokLiteral)
			return
		case ch == '$' && s.peek(1) == '{':
			s.pos += 2
			s.stack = append(s.stack, jsTemplate)
			s.setLast('{')
			return
		}
		s.pos++
	}
}

func isJSWordByte(b byte) bool { return isWordByte(b) || b == '$' || b >= 0x80 }
