package test262

import (
	"testing"
)

func TestClassifyPathCutList(t *testing.T) {
	skipped := []string{
		"test/annexB/language/statements/with.js",
		"test/intl402/DateTimeFormat/prototype/format.js",
		"test/staging/sm/Array/from.js",
		"test/built-ins/Atomics/wait/bigint.js",
		"test/built-ins/SharedArrayBuffer/prototype/slice.js",
		"test/built-ins/Temporal/Now/instant.js",
		"test/built-ins/FinalizationRegistry/prototype/register.js",
	}
	for _, p := range skipped {
		if _, ok := ClassifyPath(p); !ok {
			t.Errorf("expected %q to be cut by the path cut-list", p)
		}
	}
	kept := []string{
		"test/language/expressions/addition/S11.6.1_A1.1_T1.js",
		"test/built-ins/Object/create/15.2.3.5-1.js",
		"test/built-ins/AtomicsNonExistent/x.js",
	}
	for _, p := range kept {
		if reason, ok := ClassifyPath(p); ok {
			t.Errorf("expected %q to be kept, got skip reason %q", p, reason)
		}
	}
}

func TestClassifyTestFlags(t *testing.T) {
	for _, flag := range SkipFlags {
		fm := Frontmatter{Flags: []string{flag}}
		reason, skip := ClassifyTest("test/language/x.js", fm, "var a = 1;")
		if !skip {
			t.Fatalf("expected flag %q to skip", flag)
		}
		if want := "flag:" + flag; reason != want {
			t.Fatalf("reason = %q, want %q", reason, want)
		}
	}
	// Flags that must NOT skip.
	for _, flag := range []string{"onlyStrict", "async", "generated", "module"} {
		fm := Frontmatter{Flags: []string{flag}}
		if reason, skip := ClassifyTest("test/language/x.js", fm, "var a = 1;"); skip {
			t.Fatalf("flag %q should not skip (reason %q)", flag, reason)
		}
	}
}

func TestClassifyTestFeatures(t *testing.T) {
	cut := []string{
		"Intl.DateTimeFormat",
		"Intl",
		"Atomics.wait",
		"Temporal",
		"SharedArrayBuffer",
		"Float16Array",
		"decorators",
		"explicit-resource-management",
		"regexp-lookbehind",
		"regexp-named-groups",
		"regexp-unicode-property-escapes",
		"regexp-v-flag",
		"regexp-match-indices",
		"regexp-duplicate-named-groups",
		"tail-call-optimization",
		"shadow-realm",
		"caller",
		"legacy-regexp",
		"hashbang",
		"FinalizationRegistry",
		"host-gc-required",
		"IsHTMLDDA",
		"cross-realm",
		"import-attributes",
		"import-assertions",
		"json-modules",
		"source-phase-imports",
	}
	for _, feature := range cut {
		fm := Frontmatter{Features: []string{feature}}
		reason, skip := ClassifyTest("test/built-ins/Thing/x.js", fm, "var a = 1;")
		if !skip {
			t.Fatalf("expected feature %q to skip", feature)
		}
		if want := "feature:" + feature; reason != want {
			t.Fatalf("reason = %q, want %q", reason, want)
		}
	}
	kept := []string{"Symbol.iterator", "BigInt", "arrow-function", "let", "class", "Promise"}
	for _, feature := range kept {
		fm := Frontmatter{Features: []string{feature}}
		if reason, skip := ClassifyTest("test/built-ins/Thing/x.js", fm, "var a = 1;"); skip {
			t.Fatalf("feature %q should not skip (reason %q)", feature, reason)
		}
	}
}

func TestClassifyTestSyntaxCutList(t *testing.T) {
	cases := []struct {
		body   string
		reason string
	}{
		{"var f = eval('1');", "syntax:eval("},
		{"var f = new Function('return 1');", "syntax:new Function("},
		{"with (Math) { PI; }", "syntax:with ("},
	}
	for _, tc := range cases {
		reason, skip := ClassifyTest("test/language/x.js", Frontmatter{}, tc.body)
		if !skip {
			t.Fatalf("expected %q to be cut", tc.body)
		}
		if reason != tc.reason {
			t.Fatalf("reason = %q, want %q", reason, tc.reason)
		}
	}
	// False-positive guards: substrings that must not trip the cut-list.
	benign := []string{
		"var retrieval = 1; retrieval(1);",
		"var s = 'every(';",
		"function f() { return $DONOTEVALUATE(); }",
		"/* evaluation( */ var a = 1;",
	}
	for _, body := range benign {
		if reason, skip := ClassifyTest("test/language/x.js", Frontmatter{}, body); skip {
			t.Fatalf("body %q should not be cut (reason %q)", body, reason)
		}
	}
}

func TestClassifyTestPrecedence(t *testing.T) {
	// Path cut-list wins over flags, flags win over features, features over syntax.
	fm := Frontmatter{Flags: []string{"raw"}, Features: []string{"Intl.DateTimeFormat"}}
	if reason, _ := ClassifyTest("test/annexB/x.js", fm, "eval('1')"); reason != "path:test/annexB/" {
		t.Fatalf("reason = %q", reason)
	}
	if reason, _ := ClassifyTest("test/language/x.js", fm, "eval('1')"); reason != "flag:raw" {
		t.Fatalf("reason = %q", reason)
	}
	fm2 := Frontmatter{Features: []string{"Temporal"}}
	if reason, _ := ClassifyTest("test/language/x.js", fm2, "eval('1')"); reason != "feature:Temporal" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestClassifyTestNegativeResolution(t *testing.T) {
	fm := Frontmatter{Flags: []string{"module"}, Negative: &NegativeSpec{Phase: "resolution", Type: "SyntaxError"}}
	reason, skip := ClassifyTest("test/language/module-code/x.js", fm, "import x from 'y';")
	if skip {
		t.Fatalf("resolution-phase module negative should execute, got skip reason %q", reason)
	}
}

func TestCategoryOf(t *testing.T) {
	cases := map[string]string{
		"test/language/expressions/addition/x.js": "language",
		"test/built-ins/Object/create/x.js":       "built-ins",
		"test/annexB/language/x.js":               "annexB",
		"test/intl402/DateTimeFormat/x.js":        "intl402",
		"harness/assert.js":                       "harness",
	}
	for path, want := range cases {
		if got := CategoryOf(path); got != want {
			t.Errorf("CategoryOf(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestFormatReason(t *testing.T) {
	if got := formatReason("flag:noStrict"); got != "flag    noStrict" {
		t.Fatalf("formatReason = %q", got)
	}
	if got := reasonCategory("path:test/annexB/"); got != "path" {
		t.Fatalf("reasonCategory = %q", got)
	}
	if got := reasonLabel("path:test/annexB/"); got != "test/annexB/" {
		t.Fatalf("reasonLabel = %q", got)
	}
}
