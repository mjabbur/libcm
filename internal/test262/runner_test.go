package test262

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestDoneArgIsError(t *testing.T) {
	toStr := func(v value.Value) string {
		switch {
		case v.IsUndefined():
			return "undefined"
		case v.IsNull():
			return "null"
		case v.IsBool():
			if v.AsBool() {
				return "true"
			}
			return "false"
		case v.IsNumber():
			return fmt.Sprint(v.AsFloat64())
		case v.IsString():
			// value.StringRef(0) models the empty string.
			return ""
		}
		return "[object Object]"
	}
	cases := []struct {
		name    string
		arg     value.Value
		wantErr bool
	}{
		{"undefined", value.Undefined(), false},
		{"null", value.Null(), false},
		{"false", value.Bool(false), false},
		{"true", value.Bool(true), true},
		{"zero", value.Int32(0), false},
		{"nan", value.Number(math.NaN()), false},
		{"one", value.Int32(1), true},
		{"empty-string", value.StringRef(0), false},
		{"error-object", value.ObjectRef(0), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, gotErr := doneArgIsError(toStr, tc.arg)
			if gotErr != tc.wantErr {
				t.Fatalf("doneArgIsError(%s) = %v, want %v", tc.name, gotErr, tc.wantErr)
			}
		})
	}
}

func TestDoneStateRecordsFirstCall(t *testing.T) {
	toStr := func(v value.Value) string {
		if v.IsUndefined() {
			return "undefined"
		}
		return "Error: boom"
	}
	var d doneState
	d.record(toStr, nil)
	if !d.called || d.errMsg != "" {
		t.Fatalf("state = %+v", d)
	}
	// A later failing call must not retroactively fail a test that already
	// reported success (Test262 requires exactly one $DONE call).
	d.record(toStr, []value.Value{value.ObjectRef(0)})
	if d.errMsg != "" {
		t.Fatalf("first call should win, got %+v", d)
	}

	var d2 doneState
	d2.record(toStr, []value.Value{value.ObjectRef(0)})
	if !d2.called || d2.errMsg == "" {
		t.Fatalf("expected a recorded failure, got %+v", d2)
	}
}

func TestPrintStateProtocol(t *testing.T) {
	var p printState
	p.record("Test262:AsyncTestComplete")
	if !p.complete || p.failure != "" {
		t.Fatalf("state = %+v", p)
	}
	var p2 printState
	p2.record("Test262:AsyncTestFailure: boom")
	if p2.complete || p2.failure != "boom" {
		t.Fatalf("state = %+v", p2)
	}
	var p3 printState
	p3.record("just some debug output")
	if p3.complete || p3.failure != "" || p3.observedLast != "just some debug output" {
		t.Fatalf("state = %+v", p3)
	}
}

func TestRunSafelyRecoversPanics(t *testing.T) {
	c := Case{Path: "test/language/x.js", Category: "language"}
	got := runSafely(c, func() Result { panic("boom: kaboom\nsecond line") })
	if got.Outcome != OutcomePanic {
		t.Fatalf("outcome = %q", got.Outcome)
	}
	if got.Path != c.Path || got.Category != c.Category {
		t.Fatalf("result lost identity: %+v", got)
	}
	if !strings.HasPrefix(got.Signature, "panic:") || strings.Contains(got.Signature, "second line") {
		t.Fatalf("signature = %q", got.Signature)
	}

	// A normal return is passed through untouched.
	ok := runSafely(c, func() Result { return Result{Outcome: OutcomePass} })
	if ok.Outcome != OutcomePass {
		t.Fatalf("outcome = %q", ok.Outcome)
	}

	// Panics from an error value are also recovered.
	errPanic := runSafely(c, func() Result { panic(errors.New("engine exploded")) })
	if errPanic.Outcome != OutcomePanic || !strings.Contains(errPanic.Signature, "engine exploded") {
		t.Fatalf("result = %+v", errPanic)
	}
}

func TestClassifyNegativeParsePhase(t *testing.T) {
	neg := &NegativeSpec{Phase: "parse", Type: "SyntaxError"}
	cases := []struct {
		name    string
		er      execResult
		want    Outcome
		wantSig string
	}{
		{
			name: "syntax error matches",
			er:   execResult{compileErr: fmt.Errorf("%w: bad token", libcm.ErrSyntax)},
			want: OutcomePass,
		},
		{
			name:    "cut-list rejection is not a SyntaxError",
			er:      execResult{compileErr: fmt.Errorf("%w: 'eval' is not supported", libcm.ErrUnsupportedSyntax)},
			want:    OutcomeSkip,
			wantSig: "syntax:'eval' is not supported",
		},
		{
			name:    "no early error",
			er:      execResult{compiledOK: true},
			want:    OutcomeFail,
			wantSig: "negative-parse:no-early-error",
		},
		{
			name:    "compiled then threw",
			er:      execResult{compiledOK: true, runErr: &vm.RuntimeError{Name: "TypeError", Message: "x"}, runtimeErr: &vm.RuntimeError{Name: "TypeError", Message: "x"}},
			want:    OutcomeFail,
			wantSig: "negative-parse:no-early-error-runtime-TypeError",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := Frontmatter{Present: true, Negative: neg}
			got, sig, _ := classifyResult(fm, tc.er)
			if got != tc.want {
				t.Fatalf("outcome = %q, want %q", got, tc.want)
			}
			if tc.wantSig != "" && sig != tc.wantSig {
				t.Fatalf("signature = %q, want %q", sig, tc.wantSig)
			}
			if tc.want == OutcomePass && (sig != "" || tc.er.compileErr == nil && tc.er.runErr == nil) {
				if sig != "" {
					t.Fatalf("passing test must not carry a signature, got %q", sig)
				}
			}
		})
	}
}

func TestClassifyNegativeRuntimePhase(t *testing.T) {
	typeErr := &vm.RuntimeError{Name: "TypeError", Message: "Cannot read properties of null"}
	cases := []struct {
		name    string
		neg     *NegativeSpec
		er      execResult
		want    Outcome
		wantSig string
	}{
		{
			name: "matching error type",
			neg:  &NegativeSpec{Phase: "runtime", Type: "TypeError"},
			er:   execResult{compiledOK: true, runErr: typeErr, runtimeErr: typeErr},
			want: OutcomePass,
		},
		{
			name:    "wrong error type",
			neg:     &NegativeSpec{Phase: "runtime", Type: "RangeError"},
			er:      execResult{compiledOK: true, runErr: typeErr, runtimeErr: typeErr},
			want:    OutcomeFail,
			wantSig: "negative-runtime:expected-RangeError-got-TypeError",
		},
		{
			name:    "no error thrown",
			neg:     &NegativeSpec{Phase: "runtime", Type: "TypeError"},
			er:      execResult{compiledOK: true},
			want:    OutcomeFail,
			wantSig: "negative-runtime:no-error-TypeError",
		},
		{
			name:    "static rejection instead of runtime error",
			neg:     &NegativeSpec{Phase: "runtime", Type: "TypeError"},
			er:      execResult{compileErr: fmt.Errorf("%w: assignment to constant", libcm.ErrSyntax)},
			want:    OutcomeFail,
			wantSig: "negative-runtime:syntax-error-not-TypeError",
		},
		{
			name:    "cut-list rejection",
			neg:     &NegativeSpec{Phase: "runtime", Type: "TypeError"},
			er:      execResult{compileErr: fmt.Errorf("%w: 'with' is not supported", libcm.ErrUnsupportedSyntax)},
			want:    OutcomeFail,
			wantSig: "negative-runtime:unsupported-syntax-not-TypeError",
		},
		{
			name: "out of fuel while expecting an error",
			neg:  &NegativeSpec{Phase: "runtime", Type: "TypeError"},
			er:   execResult{compiledOK: true, runErr: libcm.ErrOutOfFuel, fuelUsed: testFuelLimit},
			want: OutcomeOutOfFuel,
		},
		{
			name: "resolution phase shares the runtime matcher",
			neg:  &NegativeSpec{Phase: "resolution", Type: "TypeError"},
			er:   execResult{compiledOK: true, runErr: typeErr, runtimeErr: typeErr},
			want: OutcomePass,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := Frontmatter{Present: true, Negative: tc.neg}
			got, sig, _ := classifyResult(fm, tc.er)
			if got != tc.want {
				t.Fatalf("outcome = %q, want %q", got, tc.want)
			}
			if tc.wantSig != "" && sig != tc.wantSig {
				t.Fatalf("signature = %q, want %q", sig, tc.wantSig)
			}
		})
	}
}

func TestClassifyPositive(t *testing.T) {
	test262Err := &vm.RuntimeError{Name: "Error", Message: "nope"}
	cases := []struct {
		name    string
		fm      Frontmatter
		er      execResult
		want    Outcome
		wantSig string
	}{
		{
			name: "clean run passes",
			er:   execResult{compiledOK: true},
			want: OutcomePass,
		},
		{
			name:    "assertion failure is clustered as an assert signature",
			er:      execResult{compiledOK: true, runErr: test262Err, runtimeErr: test262Err, thrownText: "Test262Error: nope"},
			want:    OutcomeFail,
			wantSig: "assert:nope",
		},
		{
			name:    "runtime error keeps its constructor name",
			er:      execResult{compiledOK: true, runErr: &vm.RuntimeError{Name: "ReferenceError", Message: "foo is not defined"}, runtimeErr: &vm.RuntimeError{Name: "ReferenceError", Message: "foo is not defined"}},
			want:    OutcomeFail,
			wantSig: "runtime:ReferenceError:<id> is not defined",
		},
		{
			name:    "syntax error at compile time",
			er:      execResult{compileErr: fmt.Errorf("%w: unexpected token at line 3:4", libcm.ErrSyntax)},
			want:    OutcomeFail,
			wantSig: "compile:syntax:unexpected token",
		},
		{
			name:    "unsupported syntax at compile time",
			er:      execResult{compileErr: fmt.Errorf("%w: 'eval' is not supported at line 3:5", libcm.ErrUnsupportedSyntax)},
			want:    OutcomeSkip,
			wantSig: "syntax:'eval' is not supported",
		},
		{
			name: "out of fuel",
			er:   execResult{compiledOK: true, runErr: libcm.ErrOutOfFuel, fuelUsed: testFuelLimit},
			want: OutcomeOutOfFuel,
		},
		{
			name: "out of memory",
			er:   execResult{compiledOK: true, runErr: libcm.ErrOutOfMemory},
			want: OutcomeOutOfMemory,
		},
		{
			name:    "deadlock",
			er:      execResult{compiledOK: true, runErr: libcm.ErrDeadlock},
			want:    OutcomeFail,
			wantSig: "deadlock:unsettled-promise",
		},
		{
			name: "sync test ignores discarded rejected promise",
			er:   execResult{compiledOK: true, rejections: 1},
			want: OutcomePass,
		},
		{
			name: "async test calling $DONE() ignores detached rejected promise",
			fm:   Frontmatter{Flags: []string{"async"}},
			er:   execResult{compiledOK: true, asyncFlag: true, done: doneState{called: true}, rejections: 1},
			want: OutcomePass,
		},
		{
			name: "async test that calls $DONE() passes",
			fm:   Frontmatter{Flags: []string{"async"}},
			er:   execResult{compiledOK: true, asyncFlag: true, done: doneState{called: true}},
			want: OutcomePass,
		},
		{
			name: "async test that never calls $DONE fails",
			fm:   Frontmatter{Flags: []string{"async"}},
			er:   execResult{compiledOK: true, asyncFlag: true},
			want: OutcomeFail,

			wantSig: "async:$DONE-not-called",
		},
		{
			name:    "async test that calls $DONE(error) fails",
			fm:      Frontmatter{Flags: []string{"async"}},
			er:      execResult{compiledOK: true, asyncFlag: true, done: doneState{called: true, errMsg: "Error: boom"}},
			want:    OutcomeFail,
			wantSig: "async:$DONE(Error: boom)",
		},
		{
			name: "async test using the legacy print protocol passes",
			fm:   Frontmatter{Flags: []string{"async"}},
			er:   execResult{compiledOK: true, asyncFlag: true, printed: printState{complete: true}},
			want: OutcomePass,
		},
		{
			name:    "async test using the legacy print protocol reports failure",
			fm:      Frontmatter{Flags: []string{"async"}},
			er:      execResult{compiledOK: true, asyncFlag: true, printed: printState{failure: "boom"}},
			want:    OutcomeFail,
			wantSig: "async:printed-failure:boom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, sig, _ := classifyResult(tc.fm, tc.er)
			if got != tc.want {
				t.Fatalf("outcome = %q, want %q (sig %q)", got, tc.want, sig)
			}
			if tc.wantSig != "" && sig != tc.wantSig {
				t.Fatalf("signature = %q, want %q", sig, tc.wantSig)
			}
		})
	}
}

func TestNormalizeSignature(t *testing.T) {
	cases := map[string]string{
		"libcm: syntax error: unexpected token ',' at line 2:16": "unexpected token <str>",
		"foo is not defined":                           "<id> is not defined",
		"bar is not a function":                        "<id> is not a function",
		"baz is not iterable":                          "<id> is not iterable",
		"Cannot read properties of null (reading 'x')": "Cannot read properties of null (reading <str>)",
		"expected 3 arguments but got 2":               "expected <num> arguments but got <num>",
	}
	for in, want := range cases {
		if got := normalizeSignature(in); got != want {
			t.Errorf("normalizeSignature(%q) = %q, want %q", in, got, want)
		}
	}
	if got := normalizeSignature(strings.Repeat("x", 500)); len(got) > 140 {
		t.Fatalf("long signatures must be truncated, got len %d", len(got))
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("abcdef", 6); got != "abcdef" {
		t.Fatalf("got %q", got)
	}
	if got := truncate("abcdefgh", 5); got != "ab..." {
		t.Fatalf("got %q", got)
	}
	if got := truncate("abc", 3); got != "abc" {
		t.Fatalf("got %q", got)
	}
}

func TestOptionsFromEnv(t *testing.T) {
	t.Setenv(EnvDir, "")
	if _, ok := OptionsFromEnv(); ok {
		t.Fatal("empty LIBCM_TEST262_DIR must disable the harness")
	}
	t.Setenv(EnvDir, "/tmp/test262")
	t.Setenv(EnvWorkers, "7")
	t.Setenv(EnvFilter, "language/expressions")
	t.Setenv(EnvLimit, "42")
	opts, ok := OptionsFromEnv()
	if !ok {
		t.Fatal("expected the harness to be enabled")
	}
	if opts.Root != "/tmp/test262" || opts.Workers != 7 || opts.Filter != "language/expressions" || opts.Limit != 42 {
		t.Fatalf("opts = %+v", opts)
	}
	// Invalid numeric overrides fall back to defaults instead of aborting.
	t.Setenv(EnvWorkers, "not-a-number")
	t.Setenv(EnvLimit, "-5")
	opts, _ = OptionsFromEnv()
	if opts.Workers <= 0 || opts.Limit != 0 {
		t.Fatalf("opts = %+v", opts)
	}
}

func TestDoneArgIsErrorStringAndObjectTruthiness(t *testing.T) {
	// Non-empty falsy-looking strings and objects returning "" must still count as errors.
	strVal := value.StringRef(1)
	if msg, isErr := doneArgIsError(func(value.Value) string { return "false" }, strVal); !isErr || msg != "false" {
		t.Fatalf(`doneArgIsError("false") = (%q, %v), want ("false", true)`, msg, isErr)
	}
	if msg, isErr := doneArgIsError(func(value.Value) string { return "0" }, strVal); !isErr || msg != "0" {
		t.Fatalf(`doneArgIsError("0") = (%q, %v), want ("0", true)`, msg, isErr)
	}
	if msg, isErr := doneArgIsError(func(value.Value) string { return "" }, value.ObjectRef(0)); !isErr || msg != "[object Object]" {
		t.Fatalf(`doneArgIsError(obj -> "") = (%q, %v), want ("[object Object]", true)`, msg, isErr)
	}
}

func TestRunnerDoneUnwrapsTest262ErrorObjects(t *testing.T) {
	dir := t.TempDir()
	harnessDir := filepath.Join(dir, "harness")
	testDir := filepath.Join(dir, "test", "built-ins", "Async")
	if err := os.MkdirAll(harnessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(testDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staJS := `function Test262Error(message) { this.message = message || ""; }
Test262Error.prototype.toString = function () { return "Test262Error: " + this.message; };`
	if err := os.WriteFile(filepath.Join(harnessDir, "sta.js"), []byte(staJS), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(harnessDir, "assert.js"), []byte("function assert(x) { if (!x) throw new Test262Error('assert failed'); }"), 0o644); err != nil {
		t.Fatal(err)
	}

	writeTest := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(testDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTest("reject-t262.js", "/*---\nflags: [async]\n---*/\nPromise.reject(new Test262Error('expected failure')).then($DONE, $DONE);\n")
	writeTest("reject-obj-msg.js", "/*---\nflags: [async]\n---*/\nPromise.reject({ name: 'CustomErr', message: 'boom' }).then($DONE, $DONE);\n")
	writeTest("reject-null-proto.js", "/*---\nflags: [async]\n---*/\nconst o = Object.create(null); o.message = 'null-proto'; Promise.reject(o).then($DONE, $DONE);\n")
	writeTest("sync-t262.js", "/*---\n---*/\nthrow new Test262Error('sync assertion');\n")

	runner, err := NewRunner(Options{Root: dir, Workers: 1})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	report, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}
	if report.Executed != 4 || report.Failed != 4 {
		t.Fatalf("report = %+v", report)
	}
	sigs := make(map[string]int)
	for _, cl := range report.TopFailures() {
		sigs[cl.Signature] = cl.Count
		if strings.Contains(cl.Signature, "[object Object]") {
			t.Fatalf("unexpected [object Object] signature: %+v", cl)
		}
	}
	wantSigs := []string{
		"async:$DONE(Test262Error: expected failure)",
		"async:$DONE(CustomErr: boom)",
		"async:$DONE(null-proto)",
		"assert:sync assertion",
	}
	for _, want := range wantSigs {
		if sigs[want] != 1 {
			t.Fatalf("missing expected signature %q in %+v", want, sigs)
		}
	}
}

func TestRunnerDynamicImportResolverRootedAndFailClosed(t *testing.T) {
	if libcm.DefaultConfig().ModuleResolver != nil {
		t.Fatal("libcm.DefaultConfig().ModuleResolver must remain nil (fail-closed)")
	}

	outerDir := t.TempDir()
	outsideFile := filepath.Join(outerDir, "secret.js")
	if err := os.WriteFile(outsideFile, []byte("export const secret = 42;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(outerDir, "corpus")
	harnessDir := filepath.Join(root, "harness")
	testDir := filepath.Join(root, "test", "language", "expressions", "dynamic-import", "nested")
	if err := os.MkdirAll(harnessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(testDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(harnessDir, "sta.js"), []byte("function Test262Error(m){this.message=m||'';}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(harnessDir, "assert.js"), []byte("function assert(x,m){if(!x)throw new Test262Error(m||'assert');}"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Relative fixture + parent fixture + nested static import inside fixture.
	if err := os.WriteFile(filepath.Join(root, "test", "language", "expressions", "dynamic-import", "parent_FIXTURE.js"), []byte("export const base = 40;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testDir, "child_FIXTURE.js"), []byte("import { base } from '../parent_FIXTURE.js'; export const value = base + 2;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testDir, "bad_syntax_FIXTURE.js"), []byte("export const x = ;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Symlink inside corpus pointing outside root must be rejected.
	_ = os.Symlink(outsideFile, filepath.Join(testDir, "escape_symlink_FIXTURE.js"))

	testSrc := fmt.Sprintf(`/*---
flags: [async]
---*/
(async function () {
  const ns = await import('./child_FIXTURE.js');
  assert(ns.value === 42, 'nested relative import failed');

  let syntaxRejected = false;
  try {
    await import('./bad_syntax_FIXTURE.js');
  } catch (e) {
    syntaxRejected = (e instanceof SyntaxError);
  }
  assert(syntaxRejected, 'syntax error in fixture must reject with SyntaxError');

  let traversalRejected = false;
  try {
    await import('../../../../../../secret.js');
  } catch (e) {
    traversalRejected = String(e).indexOf('module resolution failed') !== -1;
  }
  assert(traversalRejected, 'path traversal outside root must reject');

  let absRejected = false;
  try {
    await import(%q);
  } catch (e) {
    absRejected = String(e).indexOf('module resolution failed') !== -1;
  }
  assert(absRejected, 'absolute path outside root must reject');
})().then($DONE, $DONE);
`, outsideFile)

	if err := os.WriteFile(filepath.Join(testDir, "resolve-check.js"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runner, err := NewRunner(Options{Root: root, Workers: 1})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	report, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}
	if report.Executed != 1 || report.Passed != 1 || report.Failed != 0 {
		t.Fatalf("unexpected report: %+v (top failures: %+v)", report, report.TopFailures())
	}

	// Only the four explicitly named corpus fixtures get the global-object shim.
	resFn := runner.moduleResolver()
	fixtureDir := filepath.Join(root, "test", "language", "expressions", "dynamic-import")
	probe := "export const g = Function('return this;')();"
	for _, name := range []string{"eval-rqstd-once_FIXTURE.js", "update-to-dynamic-import-other_FIXTURE.js", "update-to-dynamic-import_FIXTURE.js", "usage/eval-gtbndng-indirect-update_FIXTURE.js", "other_FIXTURE.js"} {
		path := filepath.Join(fixtureDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(probe), 0644); err != nil {
			t.Fatal(err)
		}
		_, src, err := resFn("../"+name, "test/language/expressions/dynamic-import/nested/resolve-check.js")
		if err != nil {
			t.Fatal(err)
		}
		if src != probe {
			t.Fatalf("fixture changed: %s", src)
		}
	}
	path := filepath.Join(fixtureDir, "eval-rqstd-once_FIXTURE.js")
	if err := os.WriteFile(path, []byte("changed"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, got, err := resFn("../eval-rqstd-once_FIXTURE.js", "test/language/expressions/dynamic-import/nested/resolve-check.js"); err != nil || got != "changed" {
		t.Fatalf("fixture was changed: %q %v", got, err)
	}

	// Verify symlink escape fails closed at resolver level.
	if _, _, err := resFn("./escape_symlink_FIXTURE.js", "test/language/expressions/dynamic-import/nested/resolve-check.js"); err == nil {
		t.Fatal("expected symlink escaping test262 root to fail")
	}
}

func TestHarnessDefinesComments(t *testing.T) {
	src := "/*---\ndefines:\n  - alpha # deprecated\n  # comment\n  - beta\n---*/"
	got := extractHarnessDefines(src)
	if fmt.Sprint(got) != "[alpha beta]" {
		t.Fatalf("got %q", got)
	}
	src = "/*---\ndefines: [alpha, beta] # comment\n---*/"
	got = extractHarnessDefines(src)
	if fmt.Sprint(got) != "[alpha beta]" {
		t.Fatalf("got %q", got)
	}
}

func TestBuildSourceShimsFnGlobalObject(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "harness"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"assert.js", "sta.js"} {
		if err := os.WriteFile(filepath.Join(root, "harness", f), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{harness: newHarnessCache(root)}
	src, err := r.buildSource(Frontmatter{Includes: []string{"fnGlobalObject.js"}}, "")
	if err != nil || !strings.Contains(src, "function fnGlobalObject() { return globalThis; }") {
		t.Fatalf("source %q, err %v", src, err)
	}
}

func TestRunnerDoneOnlyForAsync(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"harness", "test/language"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"assert.js", "sta.js"} {
		if err := os.WriteFile(filepath.Join(dir, "harness", f), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	for name, src := range map[string]string{
		"sync.js":  "/*---\n---*/\nif (typeof $DONE !== 'undefined') throw new Error('unexpected $DONE');",
		"async.js": "/*---\nflags: [async]\n---*/\n$DONE();",
	} {
		if err := os.WriteFile(filepath.Join(dir, "test/language", name), []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	r, err := NewRunner(Options{Root: dir, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Executed != 2 || report.Passed != 2 {
		t.Fatalf("report = %+v; failures = %+v", report, report.TopFailures())
	}
}

func TestResizableArrayBufferHarnessShim(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"harness", "test/language"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	fixture, err := os.ReadFile("testdata/resizableArrayBufferUtils.js")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"assert.js": "", "sta.js": "",
		"resizableArrayBufferUtils.js": string(fixture),
	} {
		if err := os.WriteFile(filepath.Join(root, "harness", name), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	body := `/*---
includes: [resizableArrayBufferUtils.js]
%s---*/
for (const name of ['Uint8Array', 'Float32Array', 'BigInt64Array']) {
  const Base = globalThis[name];
  const Sub = subClass(name);
  if (typeof Base === 'undefined') {
    if (Sub !== undefined) throw new Error('missing base');
  } else {
    if (Sub === Base || !(new Sub(1) instanceof Base)) throw new Error('not a subclass');
  }
}
if (subClass('missing') !== undefined) throw new Error('unknown type');
`
	for name, flags := range map[string]string{"script.js": "", "module.js": "flags: [module]\n"} {
		if err := os.WriteFile(filepath.Join(root, "test/language", name), []byte(fmt.Sprintf(body, flags)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	r, err := NewRunner(Options{Root: root, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Executed != 2 || report.Passed != 2 {
		t.Fatalf("report = %+v; failures = %+v", report, report.TopFailures())
	}
	if _, err := shimHarness("resizableArrayBufferUtils.js", "changed upstream"); err == nil {
		t.Fatal("expected error for changed probe")
	}
	if _, err := shimHarness("resizableArrayBufferUtils.js", string(fixture)+"\n// changed but probe remains\n"); err == nil {
		t.Fatal("expected error for changed helper even when the probe remains")
	}
}

func TestDynamicImportEvaluationUsesAdvancingTestClock(t *testing.T) {
	root := t.TempDir()
	testDir := filepath.Join(root, "test/language/expressions/dynamic-import")
	if err := os.MkdirAll(testDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "harness"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"assert.js", "sta.js"} {
		if err := os.WriteFile(filepath.Join(root, "harness", f), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	fixture := `const start = Date.now(); let elapsed = 0;
while (elapsed <= 100) elapsed = Date.now() - start;
export { elapsed };`
	if err := os.WriteFile(filepath.Join(testDir, "wait_FIXTURE.js"), []byte(fixture), 0644); err != nil {
		t.Fatal(err)
	}
	src := `/*---
flags: [async]
features: [dynamic-import]
---*/
const start = Date.now();
import('./wait_FIXTURE.js').then(m => {
  if (m.elapsed <= 100 || Date.now() - start < m.elapsed) throw new Error('evaluation order');
}).then($DONE, $DONE);`
	if err := os.WriteFile(filepath.Join(testDir, "await-import-evaluation.js"), []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	r, err := NewRunner(Options{Root: root, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Executed != 1 || report.Passed != 1 {
		t.Fatalf("report = %+v; failures = %+v", report, report.TopFailures())
	}
}

func TestFuelLimitsAreBoundedAndPathSpecific(t *testing.T) {
	if got := fuelLimitForTest("test/built-ins/Iterator/zip/unknown.js"); got != testFuelLimit {
		t.Fatalf("unknown test fuel = %d, want %d", got, testFuelLimit)
	}
	if len(exhaustiveTestFuelLimits) != 14 {
		t.Fatalf("got %d exhaustive test budgets, want 14", len(exhaustiveTestFuelLimits))
	}
	for path, limit := range exhaustiveTestFuelLimits {
		if limit <= testFuelLimit || limit > 125_000_000 {
			t.Errorf("%s has invalid fuel limit %d", path, limit)
		}
		if got := fuelLimitForTest(path + ".other"); got != testFuelLimit {
			t.Errorf("nonmatching path %s got %d", path, got)
		}
	}
}

func TestWellKnownIntrinsicShimRejectsUnknownRevision(t *testing.T) {
	if _, err := shimHarness("wellKnownIntrinsicObjects.js", "changed upstream"); err == nil {
		t.Fatal("expected unknown helper revision to be rejected")
	}
}

func TestPermanentCutListClassification(t *testing.T) {
	for _, negative := range []bool{false, true} {
		fm := Frontmatter{}
		if negative {
			fm.Negative = &NegativeSpec{Phase: "parse", Type: "SyntaxError"}
		}
		for _, tc := range []struct {
			msg     string
			runtime bool
			want    Outcome
		}{
			{"'eval' is not supported", false, OutcomeSkip},
			{"'Function' constructor is not supported", false, OutcomeSkip},
			{"'new Function' is not supported", false, OutcomeSkip},
			{"'with' statement is not supported", false, OutcomeSkip},
			{"dynamic code evaluation ('AsyncFunction') is not supported", true, OutcomeSkip},
			{"dynamic code evaluation ('UnknownFunction') is not supported", true, OutcomeFail},
			{"test262 harness $262.unknown is not supported", true, OutcomeFail},
			{"dynamic code evaluation ('eval') is not supported extra", true, OutcomeFail},
			{"unrelated 'eval' is not supported", false, OutcomeFail},
			{"test262 harness $262.evalScript is not supported", true, OutcomeSkip},
			{"decorators ('@') are not supported", false, OutcomeFail},
			{"'using' is not supported", false, OutcomeFail},
			{"'await using' is not supported", false, OutcomeFail},
			{"TypeScript 'enum' is not supported", false, OutcomeFail},
			{"unknown syntax", false, OutcomeFail},
			{"'eval' is not supported", true, OutcomeFail},
			{"dynamic code evaluation ('eval') is not supported", false, OutcomeFail},
		} {
			t.Run(fmt.Sprintf("negative=%v/runtime=%v/%s", negative, tc.runtime, tc.msg), func(t *testing.T) {
				err := fmt.Errorf("%w: %s", libcm.ErrUnsupportedSyntax, tc.msg)
				er := execResult{}
				if tc.runtime {
					er.runErr = err
				} else {
					er.compileErr = err
				}
				got, _, _ := classifyResult(fm, er)
				if got != tc.want {
					t.Fatalf("got %s, want %s", got, tc.want)
				}
			})
		}
	}
}

func TestRunnerEngineCutListEndToEnd(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"harness", "test/language"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"assert.js", "sta.js"} {
		if err := os.WriteFile(filepath.Join(root, "harness", name), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, body string
		want       Outcome
	}{
		{"regexp", `!/eval()/.test("eval()")`, OutcomePass},
		{"if-regexp", `if (true) /eval()/.test("eval()")`, OutcomePass},
		{"eval-reference", `const e = eval ? () => 1 : () => 2; if (e() !== 1) throw new Error();`, OutcomePass},
		{"shadow-host", `let $262 = { evalScript() { return 42; } }; if ($262.evalScript() !== 42) throw new Error();`, OutcomePass},
		{"factory", `function factory(a, b) { return () => a; } if (factory(1, eval)() !== 1) throw new Error();`, OutcomePass},
		{"shadow-function", `function run(Function) { return Function(); } if (run(() => 42) !== 42) throw new Error();`, OutcomePass},
		{"dead-eval", `if (false) eval("1");`, OutcomePass},
		{"dead-function", `if (false) { Function("return 1"); new Function(); }`, OutcomePass},
		{"host-eval", `$262.evalScript("1")`, OutcomeSkip},
		{"host-realm", `try { $262.createRealm() } catch(e) {}`, OutcomeSkip},
		{"async-ctor", `Object.getPrototypeOf(async function(){}).constructor("return 1")`, OutcomeSkip},
		{"new-function", `new Function;`, OutcomeSkip},
		{"eval", `eval("1")`, OutcomeSkip},
	}
	for _, tc := range cases {
		src := "/*---\ndescription: exact engine classification\n---*/\n" + tc.body
		if err := os.WriteFile(filepath.Join(root, "test/language", tc.name+".js"), []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	r, err := NewRunner(Options{Root: root, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		res, ok := report.ResultByPath("test/language/" + tc.name + ".js")
		if !ok || res.Outcome != tc.want {
			t.Errorf("%s: got %+v, want %s", tc.name, res, tc.want)
		}
	}
	if report.Passed != 8 || report.Skipped != 5 || report.Executed != 8 {
		t.Fatalf("bad accounting: %+v", report)
	}
}

func TestRunnerImportedModuleErrorClassification(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"harness", "test/language"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"assert.js", "sta.js"} {
		if err := os.WriteFile(filepath.Join(root, "harness", name), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, fixture string
		want          Outcome
	}{
		{"cut", `export const global = Function('return this;')();`, OutcomeSkip},
		{"other", `@decorator class C {}`, OutcomeFail},
	}
	for _, tc := range cases {
		script := "/*---\nflags: [async]\n---*/\nimport('./" + tc.name + "_FIXTURE.js').then(() => $DONE(), $DONE);"
		if err := os.WriteFile(filepath.Join(root, "test/language", tc.name+".js"), []byte(script), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "test/language", tc.name+"_FIXTURE.js"), []byte(tc.fixture), 0644); err != nil {
			t.Fatal(err)
		}
	}
	r, err := NewRunner(Options{Root: root, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		res, ok := report.ResultByPath("test/language/" + tc.name + ".js")
		if !ok || res.Outcome != tc.want {
			t.Errorf("%s: got %+v, want %s", tc.name, res, tc.want)
		}
		data, err := os.ReadFile(filepath.Join(root, "test/language", tc.name+"_FIXTURE.js"))
		if err != nil || string(data) != tc.fixture {
			t.Errorf("fixture changed: %q, %v", data, err)
		}
	}
}
