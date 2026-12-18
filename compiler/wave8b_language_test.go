package compiler_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func TestWave8B_RegExpEarlyErrorClassification(t *testing.T) {
	syntaxCases := []struct {
		name    string
		pattern string
		flags   string
	}{
		{"u_invalid_identity_escape_a", `\a`, "u"},
		{"u_invalid_identity_escape_z", `\z`, "u"},
		{"u_invalid_identity_escape_c", `\c`, "u"},
		{"u_oob_decimal_1", `\1`, "u"},
		{"u_oob_decimal_8", `\8`, "u"},
		{"u_oob_decimal_9", `\9`, "u"},
		{"u_oob_decimal_with_group", `(a)\2`, "u"},
		{"u_leading_zero_decimal", `\00`, "u"},
		{"u_class_range_char_to_escape", `[a-\d]`, "u"},
		{"u_class_range_escape_to_char", `[\d-a]`, "u"},
		{"u_lone_lbrace", `{`, "u"},
		{"u_lone_rbrace", `}`, "u"},
		{"u_lone_rbracket", `]`, "u"},
		{"u_quantifier_oob", `a{5,2}`, "u"},
		{"u_bad_hex_escape", `\x1`, "u"},
		{"u_bad_unicode_braced", `\u{110000}`, "u"},
		{"u_empty_property_escape", `\p{}`, "u"},
		{"non_u_quantifier_oob", `a{5,2}`, ""},
	}
	for _, tc := range syntaxCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.flags == "u" {
				_, err := compiler.TranslateRegExpPattern(tc.pattern, tc.flags)
				if !errors.Is(err, libcm.ErrSyntax) {
					t.Fatalf("TranslateRegExpPattern(%q, %q): expected ErrSyntax, got %v", tc.pattern, tc.flags, err)
				}
			}
			src := "/" + tc.pattern + "/" + tc.flags + ";"
			_, cerr := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(cerr, libcm.ErrSyntax) {
				t.Fatalf("Compile(%q): expected ErrSyntax, got %v", src, cerr)
			}
		})
	}

	unsupportedCases := []struct {
		name    string
		pattern string
		flags   string
	}{
		{"lookbehind", `(?<=a)b`, ""},
	}
	for _, tc := range unsupportedCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compiler.TranslateRegExpPattern(tc.pattern, tc.flags)
			if !errors.Is(err, libcm.ErrUnsupportedSyntax) {
				t.Fatalf("TranslateRegExpPattern(%q, %q): expected ErrUnsupportedSyntax, got %v", tc.pattern, tc.flags, err)
			}
		})
	}

	validCases := []struct {
		name    string
		pattern string
		flags   string
	}{
		{"valid_backref_annexb", `(a)\1`, ""},
		{"valid_backref_unicode", `(a)\1`, "u"},
		{"valid_named_group_backref", `(?<w>a)\k<w>`, ""},
		{"valid_lookahead", `foo(?=bar)`, ""},
		{"valid_neg_lookahead", `foo(?!bar)`, "u"},
		{"u_syntax_char_escapes", `\^\$\\\.\*\+\?\(\)\[\]\{\}\|\/`, "u"},
		{"u_escaped_dash_in_class", `[\-]`, "u"},
		{"u_surrogate_pair_escape", `\uD800\uDC00`, "u"},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := compiler.TranslateRegExpPattern(tc.pattern, tc.flags); err != nil {
				t.Fatalf("TranslateRegExpPattern(%q, %q): unexpected error %v", tc.pattern, tc.flags, err)
			}
		})
	}
}

func TestWave8B_StringSurrogatesAndLineContinuations(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		expected string
	}{
		{"line_cont_ls_double", "\"a\\\u2028b\"", "ab"},
		{"line_cont_ps_single", "'a\\\u2029b'", "ab"},
		{"line_cont_ls_template", "`a\\\u2028b`", "ab"},
		{"line_cont_ps_template", "`a\\\u2029b`", "ab"},
		{"surrogate_pair_u4", `"\uD800\uDC00"`, "\U00010000"},
		{"surrogate_pair_braced", `"\u{D800}\u{DC00}"`, "\U00010000"},
		{"lone_high_surrogate_wtf8", `"\uD800"`, string([]byte{0xED, 0xA0, 0x80})},
		{"lone_low_surrogate_wtf8", `"\uDC00"`, string([]byte{0xED, 0xB0, 0x80})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src+";", compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil {
				t.Fatalf("Compile(%s): %v", tc.name, err)
			}
			found := false
			for _, c := range unit.Main.Consts {
				if c.Kind == compiler.ConstString && c.Str == tc.expected {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: expected string % x in unit.Main.Consts %v", tc.name, []byte(tc.expected), unit.Main.Consts)
			}
		})
	}
}

func TestWave8B_SuperUpdateAndClassStaticEarlyErrors(t *testing.T) {
	if _, err := compiler.Compile(`
		class A {}
		class B extends A {
			inc(k) { return ++super[k]; }
			dec() { return super.x--; }
		}
	`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("super update compile failed: %v", err)
	}

	if _, err := compiler.Compile(`
		class C {
			get #x() {}
			static set #x(v) {}
		}
	`, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for static/instance private accessor split, got %v", err)
	}
}

func TestWave8B_ModeScriptGlobalDeclsAndForAwaitOf(t *testing.T) {
	unit, err := compiler.Compile(`
		var g = 1;
		function fn() { return g; }
		for (var item of [2]) { fn(); }
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("ModeScript compile failed: %v", err)
	}
	hasDeclGlobal := false
	hasSetGlobal := false
	for _, op := range opcodesOf(unit.Main) {
		if op == compiler.OpDeclareGlobal {
			hasDeclGlobal = true
		}
		if op == compiler.OpSetGlobal {
			hasSetGlobal = true
		}
	}
	if !hasDeclGlobal {
		t.Fatal("expected OpDeclareGlobal in ModeScript top-level code")
	}
	if !hasSetGlobal {
		t.Fatal("expected OpSetGlobal for for-of var binding in ModeScript")
	}

	if _, err := compiler.Compile(`
		async function drain(xs) {
			for await (const x of xs) {
				if (x === 1) break;
			}
		}
	`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("for-await-of compile failed: %v", err)
	}
}
