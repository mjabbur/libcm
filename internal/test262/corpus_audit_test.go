package test262

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

// This opt-in test audits untagged fixtures and their classification; it does
// not require a Test262 checkout for normal tests.
func TestCorpusUntaggedFeatureEvidence(t *testing.T) {
	opts, ok := OptionsFromEnv()
	if !ok {
		t.Skipf("%s not set", EnvDir)
	}
	read := func(path string) (Frontmatter, string) {
		t.Helper()
		src, err := os.ReadFile(filepath.Join(opts.Root, filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		fm, body, err := ParseTest(string(src))
		if err != nil {
			t.Fatal(err)
		}
		return fm, body
	}
	// Independently inspect lexer tokens and regexp flags rather than repeating
	// the filter's path-and-source regular expressions.
	lex := func(body string) []compiler.Token {
		t.Helper()
		l := compiler.NewLexer(body)
		var result []compiler.Token
		for {
			tok, err := l.Next()
			if err != nil {
				t.Fatalf("lex fixture: %v", err)
			}
			if tok.Kind == compiler.TokEOF {
				break
			}
			if tok.Kind == compiler.TokSlash && len(result) > 0 && result[len(result)-1].Kind == compiler.TokAssign {
				tok, err = l.ScanRegExp(tok)
				if err != nil {
					t.Fatalf("lex regexp: %v", err)
				}
			}
			result = append(result, tok)
		}
		return result
	}
	for _, class := range []string{"digit", "non-digit", "whitespace", "non-whitespace", "word", "non-word"} {
		for _, polarity := range []string{"positive", "negative"} {
			path := "test/built-ins/RegExp/CharacterClassEscapes/character-class-" + class + "-class-escape-" + polarity + "-cases.js"
			t.Run(class+"-"+polarity, func(t *testing.T) {
				fm, body := read(path)
				found := false
				tokens := lex(body)
				for i := 0; i+3 < len(tokens); i++ {
					if tokens[i].Kind == compiler.TokConst && tokens[i+1].Lit == "vflag" && tokens[i+2].Kind == compiler.TokAssign && tokens[i+3].Kind == compiler.TokRegExp && tokens[i+3].Flags == "v" {
						found = true
					}
				}
				if slices.Contains(fm.Features, "regexp-v-flag") || !found {
					t.Fatalf("fixture is no longer an untagged /v test")
				}
				if reason, skip := ClassifyTest(path, fm, body); skip {
					t.Fatalf("classification: %q, %v", reason, skip)
				}
			})
		}
	}
	t.Run("import-attributes", func(t *testing.T) {
		path := "test/language/import/import-defer/syntax/import-attributes.js"
		fm, body := read(path)
		tokens := lex(body)
		found := false
		for i := 0; i+8 < len(tokens); i++ {
			if tokens[i].Kind == compiler.TokImport && tokens[i+1].Lit == "defer" && tokens[i+2].Kind == compiler.TokStar && tokens[i+3].Lit == "as" && tokens[i+5].Lit == "from" && tokens[i+6].Kind == compiler.TokString && tokens[i+7].Kind == compiler.TokWith && tokens[i+8].Kind == compiler.TokLBrace {
				found = true
			}
		}
		if slices.Contains(fm.Features, "import-attributes") || !found {
			t.Fatal("fixture no longer matches untagged import attributes exclusion")
		}
		if reason, skip := ClassifyTest(path, fm, body); !skip || reason != "feature:import-attributes-untagged" {
			t.Fatalf("classification: %q, %v", reason, skip)
		}
	})
}

// Exercise actual Function.prototype sources, not merely an empty body.
func TestCorpusFunctionPrototypeEligibility(t *testing.T) {
	opts, ok := OptionsFromEnv()
	if !ok {
		t.Skipf("%s not set", EnvDir)
	}
	r, err := NewRunner(opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"test/built-ins/Function/prototype/S15.3.4_A1.js",
		"test/built-ins/Function/prototype/S15.3.4_A2_T1.js",
		"test/built-ins/Function/prototype/apply/15.3.4.3-1-s.js",
	} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			result := r.executeCase(Case{Path: path, AbsPath: filepath.Join(opts.Root, filepath.FromSlash(path)), Category: "built-ins"})
			if result.Outcome != OutcomePass {
				t.Fatalf("outcome %s: %s %s %s", result.Outcome, result.SkipReason, result.Signature, result.Detail)
			}
		})
	}
}

// Every increased budget is justified by execution of the unmodified fixture:
// it must complete within that budget and consume more than the default.
func TestCorpusExhaustiveFuelBudgets(t *testing.T) {
	opts, ok := OptionsFromEnv()
	if !ok {
		t.Skipf("%s not set", EnvDir)
	}
	r, err := NewRunner(opts)
	if err != nil {
		t.Fatal(err)
	}
	for path, limit := range exhaustiveTestFuelLimits {
		t.Run(path, func(t *testing.T) {
			result := r.executeCase(Case{Path: path, AbsPath: filepath.Join(opts.Root, filepath.FromSlash(path)), Category: "built-ins"})
			if result.Outcome != OutcomePass {
				t.Fatalf("outcome %s after %d fuel: %s %s", result.Outcome, result.FuelUsed, result.Signature, result.Detail)
			}
			if result.FuelUsed <= testFuelLimit || result.FuelUsed > limit {
				t.Fatalf("fuel used %d, expected > %d and <= %d", result.FuelUsed, testFuelLimit, limit)
			}
			t.Logf("passed using %d of %d fuel", result.FuelUsed, limit)
		})
	}
}

// These actual corpus tests use the intrinsic helper, rather than dynamic
// code generation in the test body. Their original assertions must execute.
func TestCorpusWellKnownIntrinsicHarness(t *testing.T) {
	opts, ok := OptionsFromEnv()
	if !ok {
		t.Skipf("%s not set", EnvDir)
	}
	r, err := NewRunner(opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"test/built-ins/Iterator/zip/result-is-iterator.js",
		"test/built-ins/Iterator/zipKeyed/result-is-iterator.js",
		"test/built-ins/Function/prototype/arguments/prop-desc.js",
		"test/built-ins/Function/prototype/caller/prop-desc.js",
		"test/built-ins/Function/prototype/toString/built-in-function-object.js",
		"test/harness/wellKnownIntrinsicObjects.js",
		"test/language/expressions/async-arrow-function/prototype.js",
	} {
		t.Run(path, func(t *testing.T) {
			result := r.executeCase(Case{Path: path, AbsPath: filepath.Join(opts.Root, filepath.FromSlash(path))})
			if result.Outcome != OutcomePass {
				t.Fatalf("outcome %s: %s %s", result.Outcome, result.Signature, result.Detail)
			}
		})
	}
}

// Audit the excluded eval-code subtree against actual lexed source, not just
// path names or frontmatter descriptions.
func TestCorpusEvalCodeEvidence(t *testing.T) {
	opts, ok := OptionsFromEnv()
	if !ok {
		t.Skipf("%s not set", EnvDir)
	}
	root := filepath.Join(opts.Root, "test/language/eval-code")
	count := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".js") || strings.HasSuffix(path, "_FIXTURE.js") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, body, err := ParseTest(string(src))
		if err != nil {
			return err
		}
		for _, tok := range func() []compiler.Token {
			l := compiler.NewLexer(body)
			var ts []compiler.Token
			for {
				tok, err := l.Next()
				if err != nil || tok.Kind == compiler.TokEOF {
					break
				}
				ts = append(ts, tok)
			}
			return ts
		}() {
			if tok.Kind == compiler.TokIdent && tok.Lit == "eval" {
				count++
				return nil
			}
		}
		t.Errorf("%s: no executable eval identifier", path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		t.Fatal("no eval-code fixtures audited")
	}
	t.Logf("audited %d eval-code fixtures with executable eval identifiers", count)
}

// Property matching itself should handle representative workloads under the
// ordinary per-test limits. The exhaustive corpus generator also constructs a
// string containing every Unicode code point in JavaScript, which is a much
// larger workload and has separate, bounded budgets.
func TestUnicodePropertyDefaultBudgets(t *testing.T) {
	opts, ok := OptionsFromEnv()
	if !ok {
		t.Skipf("%s not set", EnvDir)
	}
	r, err := NewRunner(opts)
	if err != nil {
		t.Fatal(err)
	}
	path := "test/built-ins/RegExp/property-escapes/character-class.js"
	if fuelLimitForTest(path) != testFuelLimit {
		t.Fatal("not using the ordinary fuel limit")
	}
	result := r.executeCase(Case{Path: path, AbsPath: filepath.Join(opts.Root, filepath.FromSlash(path)), Category: "built-ins"})
	if result.Outcome != OutcomePass || result.FuelUsed == 0 || result.FuelUsed > testFuelLimit {
		t.Fatalf("ordinary corpus case: %+v", result)
	}
	const script = `
		let text = "a".repeat(40000);
		if (!/^\p{ASCII}+$/u.test(text)) throw new Error("ASCII");
		if (!/^[\p{Lowercase_Letter}]+$/iu.test(text)) throw new Error("category");
		if (!/^\p{scx=Latn}+$/u.test(text)) throw new Error("script extensions");
		if (/^\P{ASCII}+$/u.test(text)) throw new Error("negation");
	`
	er := r.exec(Case{Path: path}, Frontmatter{}, "", script)
	if er.vmInitErr != nil || er.compileErr != nil || er.runErr != nil || !er.compiledOK || er.fuelUsed == 0 || er.fuelUsed > testFuelLimit {
		t.Fatalf("ordinary property workload: %+v", er)
	}
	t.Logf("property workload used %d/%d fuel, with a %d-byte arena", er.fuelUsed, testFuelLimit, testMemoryLimitBytes)
}
