package test262

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

// Execution budgets. A single compiled BaseImage is shared by every test;
// each test gets a freshly cloned VM so a runaway test can never leak state
// (or fuel) into its neighbours.
const (
	testMemoryLimitBytes uint32 = 4 * 1024 * 1024
	testFuelLimit        uint64 = 5_000_000
	testMaxCallDepth     uint32 = 256

	// maxDetailBytes bounds the diagnostic text retained per test.
	maxDetailBytes = 400
)

// Outcome classifies the terminal state of one test.
type Outcome string

const (
	OutcomePass        Outcome = "pass"
	OutcomeFail        Outcome = "fail"
	OutcomePanic       Outcome = "panic"
	OutcomeOutOfFuel   Outcome = "out-of-fuel"
	OutcomeOutOfMemory Outcome = "out-of-memory"
	OutcomeSkip        Outcome = "skip"
)

// Failed reports whether the outcome counts against the pass rate.
func (o Outcome) Failed() bool {
	switch o {
	case OutcomeFail, OutcomePanic, OutcomeOutOfFuel, OutcomeOutOfMemory:
		return true
	}
	return false
}

// Result is the outcome of a single test.
type Result struct {
	Path       string  `json:"path"`
	Category   string  `json:"category"`
	Outcome    Outcome `json:"outcome"`
	SkipReason string  `json:"skip_reason,omitempty"`
	Signature  string  `json:"signature,omitempty"`
	Detail     string  `json:"detail,omitempty"`
	FuelUsed   uint64  `json:"fuel_used,omitempty"`
}

// Runner executes Test262 tests against a shared libcm BaseImage.
type Runner struct {
	root     string
	rootAbs  string
	rootReal string
	filter   string
	limit    int
	workers  int

	image   *vm.BaseImage
	harness *harnessCache

	// injectedPanicPath is a test-only hook that forces a Go panic while
	// executing the named test, proving per-test panic isolation end to end.
	injectedPanicPath string
}

// NewRunner builds the shared BaseImage and returns a ready Runner.
func NewRunner(opts Options) (*Runner, error) {
	if strings.TrimSpace(opts.Root) == "" {
		return nil, fmt.Errorf("test262: empty root")
	}
	image, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		return nil, fmt.Errorf("test262: building base image: %w", err)
	}
	workers := opts.Workers
	if workers <= 0 {
		workers = 1
	}
	rootAbs, err := filepath.Abs(opts.Root)
	if err != nil {
		rootAbs = filepath.Clean(opts.Root)
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		rootReal = rootAbs
	}
	return &Runner{
		root:     opts.Root,
		rootAbs:  rootAbs,
		rootReal: rootReal,
		filter:   opts.Filter,
		limit:    opts.Limit,
		workers:  workers,
		image:    image,
		harness:  newHarnessCache(opts.Root),
	}, nil
}

// Run discovers, filters, and executes the corpus, returning an aggregated report.
//
// The run is bounded by ctx: when it is cancelled, in-flight workers finish
// their current test and the report covers whatever completed.
func (r *Runner) Run(ctx context.Context) (*Report, error) {
	cases, err := Discover(r.root, r.filter, r.limit)
	if err != nil {
		return nil, err
	}
	report := NewReport(r.root, r.workers, len(cases))
	started := time.Now()

	jobs := make(chan Case)
	results := make(chan Result, r.workers*2)

	var wg sync.WaitGroup
	for i := 0; i < r.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range jobs {
				results <- r.runCase(c)
			}
		}()
	}

	go func() {
		defer close(jobs)
		for _, c := range cases {
			select {
			case jobs <- c:
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(results)
	}()
	report.Workers = r.workers

	for res := range results {
		report.Add(res)
	}
	report.Elapsed = time.Since(started)
	report.Truncated = report.Discovered > report.Skipped+report.Executed
	report.Limited = r.limit > 0 && len(cases) >= r.limit
	return report, nil
}

// runCase executes one test under panic isolation.
func (r *Runner) runCase(c Case) Result {
	return runSafely(c, func() Result { return r.executeCase(c) })
}

// runSafely recovers panics from a single test so the suite never crashes.
// A panic is reported as OutcomePanic and fails the test, but is never fatal
// to the run.
func runSafely(c Case, fn func() Result) (res Result) {
	defer func() {
		if p := recover(); p != nil {
			res = Result{
				Path:      c.Path,
				Category:  c.Category,
				Outcome:   OutcomePanic,
				Signature: normalizeSignature("panic: " + panicSignature(p)),
				Detail:    truncate(fmt.Sprint(p), maxDetailBytes),
			}
		}
	}()
	return fn()
}

func panicSignature(p any) string {
	var msg string
	switch v := p.(type) {
	case error:
		msg = v.Error()
	case string:
		msg = v
	default:
		msg = fmt.Sprint(v)
	}
	msg = strings.TrimSpace(msg)
	if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
		msg = msg[:idx]
	}
	return msg
}

// executeCase reads, classifies, and runs a single test file.
func (r *Runner) executeCase(c Case) Result {
	res := Result{Path: c.Path, Category: c.Category}
	if r.injectedPanicPath != "" && r.injectedPanicPath == c.Path {
		panic("test262: injected panic for panic-recovery coverage")
	}

	data, err := os.ReadFile(c.AbsPath)
	if err != nil {
		return failResult(res, "io:read-error", err.Error())
	}
	src := string(data)

	fm, body, err := ParseTest(src)
	if err != nil {
		return failResult(res, "frontmatter:"+normalizeSignature(err.Error()), err.Error())
	}
	if reason, skip := ClassifyTest(c.Path, fm, body); skip {
		res.Outcome = OutcomeSkip
		res.SkipReason = reason
		return res
	}

	var harness, script string
	if fm.HasFlag("module") {
		harness, err = r.buildHarness(fm)
		if err != nil {
			return failResult(res, "harness:"+normalizeSignature(err.Error()), err.Error())
		}
		script = body
	} else {
		script, err = r.buildSource(fm, body)
		if err != nil {
			return failResult(res, "harness:"+normalizeSignature(err.Error()), err.Error())
		}
	}

	er := r.exec(c, fm, harness, script)
	res.FuelUsed = er.fuelUsed

	outcome, sig, detail := classifyResult(fm, er)
	res.Outcome = outcome
	res.Signature = sig
	res.Detail = truncate(detail, maxDetailBytes)
	if outcome == OutcomePass || outcome == OutcomeSkip {
		res.Signature = ""
		res.Detail = ""
	}
	return res
}

func failResult(res Result, sig, detail string) Result {
	res.Outcome = OutcomeFail
	res.Signature = sig
	res.Detail = truncate(detail, maxDetailBytes)
	return res
}

// buildHarness assembles only the mandatory harness files and `includes`
// (without the test body), used to populate globalThis before executing a
// `flag:module` test as an isolated ES module.
func (r *Runner) buildHarness(fm Frontmatter) (string, error) {
	var b strings.Builder
	b.Grow(4096)
	b.WriteString("\"use strict\";\n")
	var exports []string
	appendFile := func(name string) error {
		if name == "fnGlobalObject.js" {
			b.WriteString("function fnGlobalObject() { return globalThis; }\n")
			exports = append(exports, "fnGlobalObject")
			return nil
		}
		text, err := r.harness.read(name)
		if err != nil {
			return err
		}
		b.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			b.WriteString("\n")
		}
		exports = append(exports, extractHarnessDefines(text)...)
		return nil
	}
	for _, name := range []string{"assert.js", "sta.js"} {
		if err := appendFile(name); err != nil {
			return "", err
		}
	}
	for _, name := range fm.Includes {
		if err := appendFile(name); err != nil {
			return "", err
		}
	}
	// Expose harness-defined bindings on globalThis so isolated ES modules can
	// access assert, Test262Error, $DONOTEVALUATE, verifyProperty, etc.
	seen := make(map[string]struct{}, len(exports))
	for _, sym := range exports {
		if sym == "" {
			continue
		}
		if _, dup := seen[sym]; dup {
			continue
		}
		seen[sym] = struct{}{}
		b.WriteString("if (typeof ")
		b.WriteString(sym)
		b.WriteString(" !== \"undefined\") { globalThis.")
		b.WriteString(sym)
		b.WriteString(" = ")
		b.WriteString(sym)
		b.WriteString("; }\n")
	}
	return b.String(), nil
}

// extractHarnessDefines parses the `defines:` list from a Test262 harness file's
// YAML frontmatter so those symbols can be exported onto globalThis for modules.
func extractHarnessDefines(src string) []string {
	yaml, _, ok := SplitFrontmatter(src)
	if !ok {
		return nil
	}
	var out []string
	lines := strings.Split(yaml, "\n")
	inDefines := false
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if inDefines {
			if strings.HasPrefix(trimmed, "- ") {
				sym := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
				if sym != "" {
					out = append(out, sym)
				}
				continue
			}
			if trimmed != "" && !strings.HasPrefix(raw, " ") && !strings.HasPrefix(raw, "\t") {
				inDefines = false
			}
		}
		if strings.HasPrefix(trimmed, "defines:") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "defines:"))
			if strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]") {
				inner := strings.TrimSpace(rest[1 : len(rest)-1])
				for _, part := range strings.Split(inner, ",") {
					sym := strings.TrimSpace(part)
					if sym != "" {
						out = append(out, sym)
					}
				}
			} else if rest == "" {
				inDefines = true
			}
		}
	}
	return out
}

// buildSource assembles the executable script: an optional strict-mode
// prologue, the mandatory harness files, the test's own `includes`, and the
// test body itself — the same concatenation order the reference Test262
// runner uses.
func (r *Runner) buildSource(fm Frontmatter, body string) (string, error) {
	var b strings.Builder
	b.Grow(len(body) + 4096)
	if !fm.HasFlag("raw") && !fm.HasFlag("module") {
		b.WriteString("\"use strict\";\n")
	}
	required := []string{"assert.js", "sta.js"}
	for _, name := range required {
		text, err := r.harness.read(name)
		if err != nil {
			return "", err
		}
		b.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			b.WriteString("\n")
		}
	}
	for _, name := range fm.Includes {
		text, err := r.harness.read(name)
		if err != nil {
			return "", err
		}
		b.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString(body)
	return b.String(), nil
}

// execResult captures everything classification needs from one execution.
type execResult struct {
	compileErr  error
	runErr      error
	runtimeErr  *vm.RuntimeError
	thrownText  string
	rejections  int
	fuelUsed    uint64
	done        doneState
	printed     printState
	vmInitErr   error
	status      vm.Status
	compiledOK  bool
	moduleFlag  bool
	asyncFlag   bool
	negative    *NegativeSpec
	phaseString string
}

// moduleResolver returns a Test262-corpus-rooted ModuleResolver for dynamic import().
func (r *Runner) moduleResolver() libcm.ModuleResolver {
	rootAbs := r.rootAbs
	if rootAbs == "" {
		var err error
		rootAbs, err = filepath.Abs(r.root)
		if err != nil {
			rootAbs = filepath.Clean(r.root)
		}
	}
	rootReal := r.rootReal
	if rootReal == "" {
		var err error
		rootReal, err = filepath.EvalSymlinks(rootAbs)
		if err != nil {
			rootReal = rootAbs
		}
	}
	return func(specifier, referrer string) (string, string, error) {
		if specifier == "" {
			return "", "", fmt.Errorf("test262: empty module specifier")
		}
		var resolvedPath string
		if specifier == "." || specifier == ".." || strings.HasPrefix(specifier, "./") || strings.HasPrefix(specifier, "../") {
			baseDir := filepath.Dir(filepath.FromSlash(referrer))
			if !filepath.IsAbs(baseDir) {
				baseDir = filepath.Join(rootAbs, baseDir)
			}
			resolvedPath = filepath.Join(baseDir, filepath.FromSlash(specifier))
		} else if !filepath.IsAbs(specifier) {
			resolvedPath = filepath.Join(rootAbs, filepath.FromSlash(specifier))
		} else {
			resolvedPath = filepath.Clean(specifier)
		}

		absResolved, err := filepath.Abs(resolvedPath)
		if err != nil {
			return "", "", err
		}
		if !isWithinRoot(rootAbs, absResolved) {
			return "", "", fmt.Errorf("test262: module specifier %q escapes root", specifier)
		}
		resolvedReal, err := filepath.EvalSymlinks(absResolved)
		if err != nil {
			return "", "", err
		}
		if !isWithinRoot(rootReal, resolvedReal) {
			return "", "", fmt.Errorf("test262: module specifier %q escapes root", specifier)
		}
		data, err := os.ReadFile(resolvedReal)
		if err != nil {
			return "", "", err
		}
		return resolvedReal, string(data), nil
	}
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// exec compiles and runs one assembled script (or module with preloaded harness)
// in a freshly cloned VM.
func (r *Runner) exec(c Case, fm Frontmatter, harness, script string) execResult {
	er := execResult{asyncFlag: fm.HasFlag("async"), moduleFlag: fm.HasFlag("module"), negative: fm.Negative}

	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = testMemoryLimitBytes
	cfg.FuelLimit = testFuelLimit
	cfg.MaxCallDepth = testMaxCallDepth
	cfg.ModuleResolver = r.moduleResolver()

	v, err := vm.NewFromBase(r.image, cfg)
	if err != nil {
		er.vmInitErr = err
		return er
	}

	// $DONE is the Test262 async completion callback. It is registered as a
	// synchronous host function: the harness drains the microtask queue during
	// Step(), so the callback fires before the test is considered finished.
	done := &doneState{}
	if err := v.RegisterHostFunc("$DONE", func(v *vm.VM, args []value.Value) (value.Value, error) {
		done.record(v.FormatDiagnostic, args)
		return value.Undefined(), nil
	}); err != nil {
		er.vmInitErr = err
		return er
	}

	// `print` backs the legacy doneprintHandle.js async protocol and keeps
	// debug-printing tests from dying on a ReferenceError.
	printed := &printState{}
	if err := v.RegisterHostFunc("print", func(v *vm.VM, args []value.Value) (value.Value, error) {
		for _, a := range args {
			printed.record(v.ToString(a))
		}
		return value.Undefined(), nil
	}); err != nil {
		er.vmInitErr = err
		return er
	}

	// A minimal host `$262` object keeps harness includes that merely probe the
	// host object from failing with a ReferenceError, and exposes
	// `detachArrayBuffer` for detached-buffer conformance tests. Members that
	// would require eval/realms/atomics are deliberately absent.
	if obj, oerr := v.NewObject(); oerr == nil {
		if detachFn, derr := v.NewHostFunc("detachArrayBuffer", func(v *vm.VM, args []value.Value) (value.Value, error) {
			var ab value.Value = value.Undefined()
			if len(args) > 0 {
				ab = args[0]
			}
			if err := v.DetachArrayBuffer(ab); err != nil {
				return value.Undefined(), err
			}
			return value.Undefined(), nil
		}); derr == nil {
			_ = v.ObjectSet(obj, "detachArrayBuffer", detachFn)
		}
		_ = v.SetGlobal("$262", obj)
	}

	if er.moduleFlag && harness != "" {
		if err := v.Start(harness, compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "harness"}); err != nil {
			er.vmInitErr = err
			return er
		}
		if _, _, serr := v.Step(); serr != nil {
			er.vmInitErr = serr
			return er
		}
	}

	mode := compiler.ModeScript
	filename := c.Path
	if er.moduleFlag {
		mode = compiler.ModeModule
		if c.AbsPath != "" {
			if realPath, rerr := filepath.EvalSymlinks(c.AbsPath); rerr == nil {
				filename = realPath
			} else {
				filename = c.AbsPath
			}
		}
	}

	if err := v.Start(script, compiler.CompileOptions{Mode: mode, Filename: filename}); err != nil {
		var re *vm.RuntimeError
		if errors.As(err, &re) {
			er.compiledOK = true
			er.runErr = err
			er.runtimeErr = re
			er.thrownText = safeToString(v, re.Thrown)
			er.fuelUsed = v.FuelUsed()
			return er
		}
		if errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfMemory) {
			er.compiledOK = true
			er.runErr = err
			er.fuelUsed = v.FuelUsed()
			return er
		}
		er.compileErr = err
		return er
	}
	er.compiledOK = true

	st, _, serr := v.Step()
	if st == vm.StatusIdle {
		// No async host functions are registered, so Idle means the script is
		// waiting on nothing: treat it as the deadlock it is.
		serr = libcm.ErrDeadlock
	}
	er.status = st
	er.runErr = serr
	er.fuelUsed = v.FuelUsed()
	er.done = *done
	er.printed = *printed
	er.rejections = len(v.UnhandledRejections())

	var re *vm.RuntimeError
	if errors.As(serr, &re) {
		er.runtimeErr = re
		er.thrownText = safeToString(v, re.Thrown)
	}
	return er
}

func safeToString(v *vm.VM, val value.Value) (out string) {
	defer func() {
		if recover() != nil {
			out = ""
		}
	}()
	if val.IsUndefined() || val.IsNull() {
		return ""
	}
	return v.FormatDiagnostic(val)
}

// doneState records `$DONE(...)` invocations for one async test.
type doneState struct {
	called bool
	errMsg string
}

// record stores the first completion reported by the guest. Test262 requires
// $DONE to be called exactly once; the first call wins.
func (d *doneState) record(toStr func(value.Value) string, args []value.Value) {
	if d.called {
		return
	}
	d.called = true
	if len(args) == 0 {
		return
	}
	if msg, isErr := doneArgIsError(toStr, args[0]); isErr {
		d.errMsg = msg
	}
}

// doneArgIsError applies ECMAScript truthiness to the `$DONE` argument: an
// absent, falsy, or NaN argument means "the async test completed successfully".
func doneArgIsError(toStr func(value.Value) string, a value.Value) (string, bool) {
	if a.IsUndefined() || a.IsNull() {
		return "", false
	}
	if a.IsBool() && !a.AsBool() {
		return "", false
	}
	if a.IsNumber() {
		f := a.AsFloat64()
		if f == 0 || math.IsNaN(f) {
			return "", false
		}
	}
	if a.IsString() {
		text := toStr(a)
		if text == "" {
			return "", false
		}
		return truncate(text, 160), true
	}
	if a.IsBigInt() {
		text := toStr(a)
		if text == "0" {
			return "", false
		}
		return truncate(text, 160), true
	}
	if a.IsObject() {
		text := toStr(a)
		if text == "" {
			text = "[object Object]"
		}
		return truncate(text, 160), true
	}
	text := toStr(a)
	switch text {
	case "", "undefined", "null", "false", "0", "NaN":
		return "", false
	}
	return truncate(text, 160), true
}

// printState tracks the legacy print-based async protocol.
type printState struct {
	complete     bool
	failure      string
	observedLast string
}

func (p *printState) record(line string) {
	switch {
	case strings.Contains(line, "Test262:AsyncTestComplete"):
		p.complete = true
	case strings.Contains(line, "Test262:AsyncTestFailure"):
		if p.failure == "" {
			p.failure = strings.TrimSpace(strings.TrimPrefix(line, "Test262:AsyncTestFailure:"))
		}
	default:
		p.observedLast = line
	}
}

// classifyResult maps one execution onto an outcome, a normalized failure
// signature, and a human-readable detail string.
func classifyResult(fm Frontmatter, er execResult) (Outcome, string, string) {
	if er.vmInitErr != nil {
		if errors.Is(er.vmInitErr, libcm.ErrOutOfMemory) {
			return OutcomeOutOfMemory, "vm:init-out-of-memory", er.vmInitErr.Error()
		}
		return OutcomeFail, "vm:init-error", er.vmInitErr.Error()
	}
	if fm.Negative != nil {
		return classifyNegative(fm, er)
	}
	return classifyPositive(fm, er)
}

func classifyNegative(fm Frontmatter, er execResult) (Outcome, string, string) {
	neg := fm.Negative
	want := neg.Type
	if want == "" {
		want = "Error"
	}

	switch neg.Phase {
	case "parse":
		if er.compileErr != nil {
			switch {
			case errors.Is(er.compileErr, libcm.ErrUnsupportedSyntax):
				return OutcomeFail, "negative-parse:unsupported-syntax-not-SyntaxError",
					"expected " + want + " at parse time; libcm rejected the construct from its static cut-list: " + er.compileErr.Error()
			case errors.Is(er.compileErr, libcm.ErrSyntax):
				return OutcomePass, "", ""
			default:
				return OutcomeFail, "negative-parse:other-compile-error", er.compileErr.Error()
			}
		}
		if er.runErr != nil {
			if re := er.runtimeErr; re != nil {
				return OutcomeFail, "negative-parse:no-early-error-runtime-" + re.Name,
					"expected a parse-time " + want + "; libcm compiled the test and threw " + re.Name + ": " + re.Message
			}
			return OutcomeFail, "negative-parse:no-early-error-run-error", er.runErr.Error()
		}
		return OutcomeFail, "negative-parse:no-early-error", "expected a parse-time " + want + "; the test compiled and ran cleanly"
	case "resolution", "runtime":
		// fall through to the shared runtime matcher
	default:
		return OutcomeFail, "negative-phase:" + neg.Phase, "unknown negative phase " + neg.Phase
	}

	if er.compileErr != nil {
		switch {
		case errors.Is(er.compileErr, libcm.ErrUnsupportedSyntax):
			return OutcomeFail, "negative-runtime:unsupported-syntax-not-" + want,
				"expected a runtime " + want + "; libcm rejected the construct statically: " + er.compileErr.Error()
		case errors.Is(er.compileErr, libcm.ErrSyntax):
			if neg.Phase == "resolution" && want == "SyntaxError" {
				return OutcomePass, "", ""
			}
			return OutcomeFail, "negative-runtime:syntax-error-not-" + want,
				"expected a runtime " + want + "; libcm raised a parse-time SyntaxError instead: " + er.compileErr.Error()
		default:
			return OutcomeFail, "negative-runtime:compile-error-not-" + want, er.compileErr.Error()
		}
	}

	if er.runErr == nil {
		return OutcomeFail, "negative-runtime:no-error-" + want, "expected " + want + " to be thrown; the test ran cleanly"
	}
	if errors.Is(er.runErr, libcm.ErrOutOfFuel) {
		return OutcomeOutOfFuel, "out-of-fuel", "fuel exhausted while expecting " + want
	}
	if errors.Is(er.runErr, libcm.ErrOutOfMemory) {
		return OutcomeOutOfMemory, "out-of-memory", "arena exhausted while expecting " + want
	}
	if re := er.runtimeErr; re != nil {
		if re.Name == want {
			return OutcomePass, "", ""
		}
		return OutcomeFail, "negative-runtime:expected-" + want + "-got-" + re.Name,
			re.Name + ": " + re.Message
	}
	if errors.Is(er.runErr, libcm.ErrDeadlock) {
		return OutcomeFail, "negative-runtime:expected-" + want + "-got-deadlock", "unsettled promise deadlock"
	}
	return OutcomeFail, "negative-runtime:expected-" + want + "-got-engine-error", er.runErr.Error()
}

func classifyPositive(fm Frontmatter, er execResult) (Outcome, string, string) {
	if er.compileErr != nil {
		switch {
		case errors.Is(er.compileErr, libcm.ErrUnsupportedSyntax):
			return OutcomeFail, "compile:unsupported-syntax:" + normalizeSignature(er.compileErr.Error()), er.compileErr.Error()
		case errors.Is(er.compileErr, libcm.ErrSyntax):
			return OutcomeFail, "compile:syntax:" + normalizeSignature(er.compileErr.Error()), er.compileErr.Error()
		default:
			return OutcomeFail, "compile:other", er.compileErr.Error()
		}
	}
	if er.runErr != nil {
		switch {
		case errors.Is(er.runErr, libcm.ErrOutOfFuel):
			return OutcomeOutOfFuel, "out-of-fuel", fmt.Sprintf("fuel exhausted after %d steps", er.fuelUsed)
		case errors.Is(er.runErr, libcm.ErrOutOfMemory):
			return OutcomeOutOfMemory, "out-of-memory", "arena exhausted"
		case errors.Is(er.runErr, libcm.ErrDeadlock):
			return OutcomeFail, "deadlock:unsettled-promise", "microtask queue drained with an unsettled promise"
		}
		if re := er.runtimeErr; re != nil {
			if isTest262Error(er.thrownText) {
				return OutcomeFail, "assert:" + normalizeDetail(stripTest262ErrorPrefix(er.thrownText)), er.thrownText
			}
			return OutcomeFail, "runtime:" + re.Name + ":" + normalizeDetail(re.Message), re.Name + ": " + re.Message
		}
		return OutcomeFail, "run:" + normalizeSignature(er.runErr.Error()), er.runErr.Error()
	}

	if er.asyncFlag {
		if er.done.called {
			if er.done.errMsg != "" {
				return OutcomeFail, "async:$DONE(" + normalizeDetail(er.done.errMsg) + ")", er.done.errMsg
			}
			// Per Test262 INTERPRETING.md, once $DONE() is called with no error,
			// detached rejected promises (e.g. rxn-handler-*-next-abrupt.js) do not fail the test.
			return OutcomePass, "", ""
		}
		if er.printed.complete {
			return OutcomePass, "", ""
		}
		if er.printed.failure != "" {
			return OutcomeFail, "async:printed-failure:" + normalizeDetail(er.printed.failure), er.printed.failure
		}
		return OutcomeFail, "async:$DONE-not-called", "async test finished without calling $DONE"
	}

	// Per Test262 INTERPRETING.md, synchronous (non-async) tests only fail on
	// uncaught synchronous exceptions; they legitimately create and discard
	// rejected Promises (e.g. Promise.all(throwingIter), Promise.reject.call(...))
	// without attaching rejection handlers.
	return OutcomePass, "", ""
}

func isTest262Error(thrown string) bool {
	return strings.HasPrefix(thrown, "Test262Error") || strings.Contains(thrown, "Test262Error:") || thrown == "$DONOTEVALUATE"
}

func stripTest262ErrorPrefix(s string) string {
	s = strings.TrimPrefix(s, "Test262Error:")
	s = strings.TrimPrefix(s, "Test262Error")
	return strings.TrimSpace(s)
}

var (
	reLineCol     = regexp.MustCompile(`\s*at line \d+:\d+`)
	reQuoted      = regexp.MustCompile(`'[^']*'|"[^"]*"`)
	reNumber      = regexp.MustCompile(`\b\d+(?:\.\d+)?(?:[eE][+-]?\d+)?\b`)
	reNotDefined  = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$.]* is not defined$`)
	reNotAFunc    = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$.]* is not a function$`)
	reNotIterable = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$.]*( is not iterable| is not a constructor)$`)
	reSpace       = regexp.MustCompile(`\s+`)
)

// normalizeDetail collapses test-specific literals out of an error message so
// that thousands of failures cluster into a handful of signatures.
func normalizeDetail(s string) string {
	s = reLineCol.ReplaceAllString(s, "")
	s = reQuoted.ReplaceAllString(s, "<str>")
	s = reNumber.ReplaceAllString(s, "<num>")
	s = reSpace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	if reNotDefined.MatchString(s) {
		return "<id> is not defined"
	}
	if reNotAFunc.MatchString(s) {
		return "<id> is not a function"
	}
	if reNotIterable.MatchString(s) {
		return "<id>" + reNotIterable.FindStringSubmatch(s)[1]
	}
	return truncate(s, 140)
}

// normalizeSignature normalizes a raw error string into a stable signature.
func normalizeSignature(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "libcm: ")
	for _, prefix := range []string{"syntax error: ", "unsupported syntax: ", "runtime error: "} {
		s = strings.TrimPrefix(s, prefix)
	}
	return normalizeDetail(s)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}
