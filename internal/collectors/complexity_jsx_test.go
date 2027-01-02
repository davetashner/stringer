// Copyright 2026 The Stringer Authors
// SPDX-License-Identifier: MIT

package collectors

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJSXLexer_CleanLine(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		// Strings and templates.
		{`() => "(";`, `() => "";`},
		{`() => '[{' + "\"(";`, `() => "" + "";`},
		{"f(`({ ${g({ a: `)` })} \\` [`)", "f(({g({ a: () })}))"},
		{"x = \"a (\\\n b (\" + c", "x = \"\"\n + c"},
		{"x = `a (\n } b` + c", "x = (\n) + c"},
		// Regex literals and division.
		{`f(/[(]/gi, 1)`, `f("", 1)`},
		{`return /\/{/.test(x)`, `return "".test(x)`},
		{`if (!/[{]/.test(x)) {`, `if (!"".test(x)) {`},
		{`a / (b) / c`, `a / (b) / c`},
		{`i++ / (n) / 2`, `i++ / (n) / 2`},
		{`x! / (n) / 2`, `x! / (n) / 2`},
		{`o.in / (n) / 2`, `o.in / (n) / 2`},
		{`/ (n) / 2`, `/ (n) / 2`},
		// Comments.
		{`x = 1 // = /{/ don't`, `x = 1 `},
		{`x => /* c */ /[{]/.test(x)`, `x =>  "".test(x)`},
		{`a /* c */ / (b) / c`, `a  / (b) / c`},
		{"a /* (\n don't { */ + b", "a \n + b"},
		// Elements: text, tags and attributes vanish, containers stay.
		{`x = <p>don't ( [ "</p>;`, `x = ();`},
		{`x = <><br /><b title="}>">{f("(")}</b> ( </>;`, `x = ({f("")});`},
		{`x = <a href='\'>{/* don't { */}</a>;`, `x = ({});`},
		{"x = (\n <A // it's >\n  b={() => c > d} /* > */\n  d=<i/>>\n it's http://( {y}\n </A>\n)", "x = (\n (\n{() => c > d}\n()\n{y}\n)\n)"},
		{`x = <Sel<Foo<() => void>> a="(" /> || "("`, `x = () || ""`},
		// '<' that does not open an element.
		{`if (a < b && c > "(") {`, `if (a < b && c > "") {`},
		{`f<T>("(")`, `f<T>("")`},
		{`const id = <T,>(x: T) => {`, `const id = <T,>(x: T) => {`},
		{`const id = <T extends U>(x: T) => {`, `const id = <T extends U>(x: T) => {`},
		{`useIt: <T = unknown>(`, `useIt: <T = unknown>(`},
		{`const id: <T>(x: T) => T = (x) => {`, `const id: <T>(x: T) => T = (x) => {`},
		{`c ? a : <T>(x) => y {z}</T>`, `c ? a : ({z})`},
		{"type F = <T>(\n v: T\n) => T", "type F = <T>(\n v: T\n) => T"},
		{"type F = <T // (\n>(v: T) => T", "type F = <T \n>(v: T) => T"},
		{"type F = <T\n extends U>(v: T) => T", "type F = <T\n extends U>(v: T) => T"},
		{"type F = <T extends\n U>(v: T) => T", "type F = <T extends\n U>(v: T) => T"},
		{"type F = <T\n, U>(v: T) => U", "type F = <T\n, U>(v: T) => U"},
		{`type F = <const T>(v: T) => T`, `type F = <const T>(v: T) => T`},
		{`type F = { <T>(v: T): T }`, `type F = { <T>(v: T): T }`},
		{`type F = new <T>(v: T) => T`, `type F = new <T>(v: T) => T`},
		{"\xff\xffé = <T>(\n v: T) => T", "\ufffd\ufffdé = <T>(\n v: T) => T"},
		// A type parameter sharing its name with an element used later.
		{"type F = <T>(\n v: T) => T\nx = <T>a</T>", "type F = <T>(\n v: T) => T\nx = ()"},
		{"type F = <T>(\n v: T) => T\nx = <T a={<b/>}>a</T>", "type F = <T>(\n v: T) => T\nx = ({()})"},
		{"type F = <T>(\n v: T) => T\nx = <p>a<T>b</T></p>", "type F = <T>(\n v: T) => T\nx = ()"},
		// Elements whose text starts with a parenthesis.
		{"x = <T>(\n {y}\n</T>", "x = (\n{y}\n)"},
		{"x = <T>(<T a=\">\" b={1 > 0} />\n<T>{y}</T></T>", "x = ({1 > 0}\n{y})"},
	} {
		lines := strings.Split(tc.in, "\n")
		l := newJSXLexer(lines)
		var got []string
		for range lines {
			got = append(got, l.cleanLine())
		}
		assert.Equal(t, tc.want, strings.Join(got, "\n"), tc.in)
		assert.Zero(t, l.quote, tc.in)
		assert.False(t, l.inComment, tc.in)
	}
}

// Delimiters in literals or JSX text must not move a function's end, or the
// functions after it are never reported.
func TestExtractFunctions_LiteralDelimitersDoNotShiftBoundaries(t *testing.T) {
	mono := []string{"function processMonolith(items, mode) {", "  let total = 0;", "  if (mode === 'clean') {", "    let acc = 0;"}
	for i := 0; i < 14; i++ {
		mono = append(mono, "    if (items.length > 1 && mode) {", `      acc += f("}{(");`, "    }")
	}
	mono = append(mono, "    void acc;", "  }")
	blockLines := len(mono) - 2
	for i := 0; i < 150; i++ {
		mono = append(mono, "  void 0;")
	}
	mono = append(mono, "  return total;", "}")

	common := []string{
		`const open = () => "(";`,
		`const open = () => "("`,
		`const open = () => '[';`,
		"const open = () => `{`;",
		`const open = () => "\"(";`,
		`const open = (x = "(") => x + ")" + "{";`,
		`const open = (x) => x > "(";`,
		`const open = (x) => x === '(' || x === "[" ? "{" : '"(';`,
		"const open = (x) => `(${x ? \"(\" : '['}`;",
		"const open = (x) => {\n  return x + \"{\";\n};",
		"function open(x = \"(\") {\n  return x + '{';\n}",
	}
	jsx := []string{
		"const open = () => `(\n  { [\n`;",
		`const Open = () => <p>don't ( {"("} won't [</p>;`,
		"const Open = () => <p>\n  don't ( {\"{\"}\n</p>",
		"const Open = () => (\n  <p title=\"(\">\n    it's (\n  </p>\n);",
		"const Open = () => {\n  return <p>don't {\"{\"} http://x</p>;\n};",
		"function Open() {\n  return <p>'til {f('a', () => { g(\"}\"); })}</p>;\n}",
	}
	tsx := []string{
		"function Open() {\n  type Identity = <T>(\n    value: T\n  ) => T;\n  return null;\n}",
		"function Open() {\n  type Identity = <T>(\n    value: T\n  ) => T\n  return <T>(</T>;\n}",
		"function Open() {\n  type Identity = <\n    T\n  >(value: T) => T\n}",
		"function Open() {\n  type Keyed = <T\n    extends string\n  >(value: T) => T\n}",
		"function Open() {\n  interface Identity {\n    <T>(value: T): T;\n  }\n}",
		"const open = (f: <T>(\n  value: T\n) => T) => {\n  return f(1);\n};",
	}
	for _, ext := range []string{".js", ".ts", ".jsx", ".tsx"} {
		prefixes := common
		if ext == ".jsx" || ext == ".tsx" {
			prefixes = append(append([]string{}, common...), jsx...)
		}
		if ext == ".tsx" {
			prefixes = append(prefixes, tsx...)
		}
		for _, prefix := range prefixes {
			t.Run(ext+" "+prefix, func(t *testing.T) {
				lines := append(strings.Split(prefix, "\n"), mono...)
				start := len(lines) - len(mono) + 1
				funcs := extractFunctions(lines, "m"+ext, extToSpec[ext], defaultMinFunctionLines)
				require.Len(t, funcs, 1)
				assert.Equal(t, "processMonolith", funcs[0].FuncName)
				assert.Equal(t, start, funcs[0].StartLine)
				assert.Equal(t, len(mono)-2, funcs[0].Lines)
				require.Len(t, funcs[0].ExtractableBlocks, 1)
				assert.Equal(t, start+2, funcs[0].ExtractableBlocks[0].StartLine)
				assert.Equal(t, blockLines, funcs[0].ExtractableBlocks[0].Lines)
			})
		}
	}
}
