package vm_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/internal/oracle"
	"github.com/mjabbur/libcm/vm"
)

func evalJSONHelper(t *testing.T, src string, opts ...vm.Option) any {
	t.Helper()
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg, opts...)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "test.js"})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	return res
}

func TestCorpusEndToEnd(t *testing.T) {
	corpusDir := filepath.Join("..", "internal", "oracle", "testdata", "corpus")
	cases, err := oracle.LoadCorpus(corpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}

	posPassed := 0
	negPassed := 0

	for _, tc := range cases {
		tc := tc
		t.Run(tc.ID, func(t *testing.T) {
			cfg := libcm.DefaultConfig()
			v, err := vm.New(cfg)
			if err != nil {
				t.Fatalf("vm.New: %v", err)
			}

			mode := compiler.ModeScript
			if tc.ID == "16_fail_closed_runtime_import_export" {
				mode = compiler.ModeModule
			}
			val, err := v.EvalJSON(tc.Source, compiler.CompileOptions{
				Mode:     mode,
				Filename: tc.ID + "." + string(tc.Mode),
			})

			if tc.Category == "fail-closed" {
				if tc.Expect.ErrorKind == oracle.ErrorRuntime {
					if !errors.Is(err, libcm.ErrRuntime) {
						t.Fatalf("expected ErrRuntime for fail-closed case %s, got err=%v val=%v", tc.ID, err, val)
					}
				} else if !errors.Is(err, libcm.ErrUnsupportedSyntax) {
					t.Fatalf("expected ErrUnsupportedSyntax for fail-closed case %s, got err=%v val=%v", tc.ID, err, val)
				}
				negPassed++
				return
			}

			var got oracle.Result
			if err != nil {
				var re *vm.RuntimeError
				if errors.As(err, &re) {
					got = oracle.Result{OK: false, ErrorKind: re.Name, Message: re.Message}
				} else if errors.Is(err, libcm.ErrSyntax) {
					got = oracle.Result{OK: false, ErrorKind: string(oracle.ErrorSyntax), Message: err.Error()}
				} else {
					t.Fatalf("unexpected error: %v", err)
				}
			} else {
				got = oracle.Result{OK: true, Value: val}
			}

			if err := oracle.CompareResult(tc.Expect, got); err != nil {
				t.Fatalf("corpus mismatch for %s:\n%v", tc.ID, err)
			}
			posPassed++
		})
	}

	if posPassed != 21 || negPassed != 4 {
		t.Fatalf("expected 21 positive + 4 negative corpus cases, got %d pos + %d neg", posPassed, negPassed)
	}
}

func TestFuelExhaustionUncatchable(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 10_000
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
	let caught = false;
	try {
		while (true) {}
	} catch (e) {
		caught = true;
	}
	caught;
	`
	_, err = v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel, got %v", err)
	}
	if v.FuelUsed() <= cfg.FuelLimit {
		t.Fatalf("expected FuelUsed (%d) > FuelLimit (%d)", v.FuelUsed(), cfg.FuelLimit)
	}
}

func TestHardMemoryLimitOOMUncatchable(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 128 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
	const leak = [];
	try {
		let s = "0123456789abcdef";
		for (let i = 0; i < 10000; i++) {
			s = s + s;
			leak.push(s);
		}
	} catch (e) {
		// OOM must never be catchable in JS!
	}
	leak.length;
	`
	_, err = v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory, got %v", err)
	}
}

func TestGCDuringExecutionStress(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 96 * 1024 // Tight 96 KiB arena
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// Allocate thousands of temporary objects, arrays, strings, and closures
	// far exceeding 96 KiB cumulatively, while keeping live working set tiny.
	src := `(() => {
		let sum = 0;
		for (let i = 0; i < 1500; i++) {
			const tmp = { idx: i, label: "item-" + i, arr: [i, i + 1, i + 2] };
			const fn = () => tmp.arr[0] + tmp.arr[1];
			sum += fn();
		}
		return sum;
	})()`

	got, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("GC stress failed: %v", err)
	}
	// sum_{i=0..1499} (2*i + 1) = 1500^2 = 2,250,000
	if got != float64(2250000) {
		t.Fatalf("unexpected sum: want 2250000, got %v", got)
	}
	if v.Arena().GCCount() == 0 {
		t.Fatalf("expected at least 1 GC cycle during stress loop, got GCCount=0")
	}
}

func TestMaxCallDepthNonTailRecursion(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MaxCallDepth = 64
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
	function f() { return 1 + f(); }
	f();
	`
	_, err = v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, libcm.ErrRuntime) {
		t.Fatalf("expected ErrRuntime, got %v", err)
	}
	var re *vm.RuntimeError
	if !errors.As(err, &re) || re.Name != "RangeError" {
		t.Fatalf("expected RangeError RuntimeError, got %T %v", err, err)
	}

	// Verify it IS catchable by JS try/catch (unlike OOM/OutOfFuel).
	catchSrc := `(() => {
		function f() { return 1 + f(); }
		try { f(); return "no"; } catch (e) { return e.name; }
	})()`
	got, err := v.EvalJSON(catchSrc, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("caught recursion failed: %v", err)
	}
	if got != "RangeError" {
		t.Fatalf("expected caught RangeError, got %v", got)
	}
}

func TestNestedClosuresAndUpvalues(t *testing.T) {
	src := `(() => {
		function outer(a) {
			let b = a + 1;
			function mid(c) {
				let d = b + c;
				return function inner(e) {
					b += e;
					return a + b + d;
				};
			}
			return mid;
		}
		const fn = outer(10)(5);
		const r1 = fn(2); // a=10, b=13, d=16 => 39
		const r2 = fn(3); // a=10, b=16, d=16 => 42
		return [r1, r2];
	})()`
	got := evalJSONHelper(t, src)
	arr, ok := got.([]any)
	if !ok || len(arr) != 2 || arr[0] != float64(39) || arr[1] != float64(42) {
		t.Fatalf("unexpected nested closure result: %#v", got)
	}
}

func TestForInAndForOf(t *testing.T) {
	src := `(() => {
		const obj = { x: 1, y: 2, z: 3 };
		const keys = [];
		for (const k in obj) {
			keys.push(k);
		}
		const chars = [];
		for (const ch of "abc") {
			chars.push(ch);
		}
		const m = new Map([["a", 10], ["b", 20]]);
		const pairs = [];
		for (const [k, v] of m) {
			pairs.push(k + "=" + v);
		}
		return { keys, chars, pairs };
	})()`
	got := evalJSONHelper(t, src).(map[string]any)
	if len(got["keys"].([]any)) != 3 || len(got["chars"].([]any)) != 3 || len(got["pairs"].([]any)) != 2 {
		t.Fatalf("unexpected for..in / for..of result: %#v", got)
	}
}

func TestStdlibFreezeCycleDateRepeatAndPrototypeProtection(t *testing.T) {
	fixed := time.Date(2026, 12, 12, 17, 0, 0, 0, time.UTC)
	src := `(() => {
		const frozen = Object.freeze({ a: 1 });
		let freezeThrew = false;
		try { frozen.a = 2; } catch (e) { freezeThrew = e instanceof TypeError; }

		Object.prototype.customProp = 42;
		const protoMutable = ({}).customProp === 42;
		delete Object.prototype.customProp;

		const cyc = {};
		cyc.self = cyc;
		let cycleThrew = false;
		try { JSON.stringify(cyc); } catch (e) { cycleThrew = e instanceof TypeError; }

		let repeatThrew = false;
		try { "x".repeat(70000); } catch (e) { repeatThrew = e instanceof RangeError; }

		const nowMs = Date.now();
		const iso = new Date().toISOString();

		const re = /foo/g;
		const t1 = re.test("foo bar foo");
		const t2 = re.test("foo bar foo");
		const t3 = re.test("foo bar foo");

		return {
			isFrozen: Object.isFrozen(frozen),
			freezeThrew,
			protoMutable,
			cycleThrew,
			repeatThrew,
			nowMs,
			iso,
			reTests: [t1, t2, t3]
		};
	})()`
	got := evalJSONHelper(t, src, vm.WithNowFn(func() time.Time { return fixed })).((map[string]any))
	if got["isFrozen"] != true || got["freezeThrew"] != true || got["protoMutable"] != true || got["cycleThrew"] != true || got["repeatThrew"] != true {
		t.Fatalf("expected all safety guards true, got %#v", got)
	}
	if got["iso"] != "2026-12-12T17:00:00.000Z" || got["nowMs"] != float64(fixed.UnixMilli()) {
		t.Fatalf("unexpected Date result: %#v", got)
	}
	reTests := got["reTests"].([]any)
	if reTests[0] != true || reTests[1] != true || reTests[2] != false {
		t.Fatalf("unexpected global RegExp.test sequence: %#v", reTests)
	}
}

func TestEvalJSONBounds(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MaxOutputBytes = 32
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v.EvalJSON(`"this string is definitely longer than thirty-two bytes"`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err == nil || !strings.Contains(err.Error(), "MaxOutputBytes") {
		t.Fatalf("expected MaxOutputBytes error, got %v", err)
	}
}
