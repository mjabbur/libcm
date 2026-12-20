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
		"test/built-ins/ShadowRealm/prototype/evaluate.js",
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
		"decorators",
		"tail-call-optimization",
		"shadow-realm",
		"ShadowRealm",
		"caller",
		"legacy-regexp",
		"FinalizationRegistry",
		"host-gc-required",
		"IsHTMLDDA",
		"cross-realm",
		"import-assertions",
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
	kept := []string{
		"hashbang", "import-attributes", "json-modules", "import-text", "import-bytes", "source-phase-imports",
		"regexp-v-flag", "regexp-unicode-property-escapes", "Symbol.iterator", "BigInt", "arrow-function",
		"let", "class", "Promise", "Float16Array", "regexp-named-groups", "regexp-duplicate-named-groups",
		"regexp-match-indices", "regexp-lookbehind", "explicit-resource-management",
	}
	for _, feature := range kept {
		fm := Frontmatter{Features: []string{feature}}
		if reason, skip := ClassifyTest("test/built-ins/Thing/x.js", fm, "var a = 1;"); skip {
			t.Fatalf("feature %q should not skip (reason %q)", feature, reason)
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

func TestDynamicClassifierBindingAndPropertyAlias(t *testing.T) {
	for _, body := range []string{
		`const { Function } = obj; Function();`,
		`const { x: Function } = obj; Function();`,
		`const [Function] = obj; Function();`,
		`function f({Function}) { Function(); }`,
		`const x = 1; const {x, Function} = obj; Function();`,
		`obj.e = eval; e("x");`,
		`obj?.e = eval; e("x");`,
	} {
		if reason, skip := ClassifyTest("test/language/x.js", Frontmatter{}, body); skip {
			t.Errorf("%s: unexpected skip %s", body, reason)
		}
	}
}

func TestDynamicSyntaxIsNotPrefiltered(t *testing.T) {
	for _, body := range []string{
		`eval("1")`, `new Function;`, `with ({}) {}`, `$262.evalScript("1")`,
		`if (true) /eval()/.test("eval()")`, `factory(1, eval)()`,
		`let $262 = { evalScript() {} }; $262.evalScript()`,
	} {
		if reason, skip := ClassifyTest("test/language/example.js", Frontmatter{}, body); skip {
			t.Errorf("%q was prefiltered: %s", body, reason)
		}
	}
}

func TestUntaggedFeatureChecksFailOpenOnChangedSource(t *testing.T) {
	for path := range untaggedFeatureBodies {
		if reason, skip := ClassifyTest(path, Frontmatter{}, `const vflag = /[a]/v;`); skip {
			t.Errorf("%s: different body incorrectly skipped: %s", path, reason)
		}
	}
}
