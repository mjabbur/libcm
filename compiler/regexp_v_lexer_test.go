package compiler_test

import (
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

// RegExp literal lexical classes do not nest, even when the pattern grammar
// later interprets nested classes under the v flag.
func TestScanRegExpClassBoundaries(t *testing.T) {
	for _, tc := range []struct{ source, pattern, flags string }{
		{`/[[]/;`, `[[]`, ``},
		{`/[/]/g;`, `[/]`, `g`},
		{`/[\]]/u;`, `[\]]`, `u`},
		{`/[[a]--[b]]/v;`, `[[a]--[b]]`, `v`},
		{`/[[a]--[\/]]/v;`, `[[a]--[\/]]`, `v`},
	} {
		t.Run(tc.source, func(t *testing.T) {
			lex := compiler.NewLexer(tc.source)
			slash, err := lex.Next()
			if err != nil {
				t.Fatal(err)
			}
			tok, err := lex.ScanRegExp(slash)
			if err != nil {
				t.Fatal(err)
			}
			if tok.Kind != compiler.TokRegExp || tok.Lit != tc.pattern || tok.Flags != tc.flags {
				t.Fatalf("got kind=%v pattern=%q flags=%q", tok.Kind, tok.Lit, tok.Flags)
			}
			next, err := lex.Next()
			if err != nil || next.Kind != compiler.TokSemi {
				t.Fatalf("following token: %v, %v", next, err)
			}
		})
	}
}
