package vm_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func newTightSecurityVM(t *testing.T, memBytes uint32) *vm.VM {
	t.Helper()
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = memBytes
	cfg.FuelLimit = 10_000_000
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	return v
}

func TestPhase2_SEC04_TypedArrayArrayLikeOOM(t *testing.T) {
	v := newTightSecurityVM(t, 512*1024)
	for _, src := range []string{
		`new Uint8Array({ length: 4e9 })`,
		`new Uint32Array({ length: 1e9 })`,
		`new Uint8Array({ length: 100000 })`,
	} {
		_, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if !errors.Is(err, libcm.ErrOutOfMemory) {
			t.Fatalf("%s: expected ErrOutOfMemory, got %v", src, err)
		}
	}

	// Valid small array-like construction still works.
	res, err := v.Eval(`
		const ta = new Uint8Array({ length: 3, 0: 7, 1: 8, 2: 9 });
		ta[0] + ta[1] + ta[2];
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("valid array-like Uint8Array failed: %v", err)
	}
	if !res.IsInt32() || res.AsInt32() != 24 {
		t.Fatalf("got %v, want 24", res)
	}
}

func TestPhase2_SEC05_ApplyAndSpreadArgCap(t *testing.T) {
	// Use a 4 MiB arena so a 70,000-element spread array (~560 KiB) materializes
	// and reaches OpCallSpread/OpNewSpread/OpSuperCallSpread to exercise maxApplyArgs.
	v := newTightSecurityVM(t, 4*1024*1024)
	cases := []struct {
		name string
		src  string
	}{
		{"applySparseArray", `(function(){}).apply(null, new Array(4e9))`},
		{"applyDenseOverCap", `(function(){}).apply(null, new Array(70000))`},
		{"callSpreadOverCap", `(function(){})(...new Array(70000))`},
		{"newSpreadOverCap", `function C(){}; new C(...new Array(70000))`},
		{"superSpreadOverCap", `class B{}; class D extends B { constructor(){ super(...new Array(70000)); } }; new D()`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Eval(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			var re *vm.RuntimeError
			if !errors.As(err, &re) || re.Name != "RangeError" {
				t.Fatalf("%s: expected RangeError, got %v", tc.name, err)
			}
		})
	}
}

func TestPhase2_SEC06_ToStringNoAllocSparseAndCyclic(t *testing.T) {
	v := newTightSecurityVM(t, 512*1024)

	// 1. Sparse 4e9 array must not OOM or hang.
	val, err := v.Eval(`new Array(4e9)`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("eval sparse array: %v", err)
	}
	s := v.ToString(val)
	if len(s) > 256*1024 {
		t.Fatalf("sparse array ToString exceeded bound: %d", len(s))
	}

	// 2. Cyclic array must terminate cleanly (matching ES262 empty string for cycle).
	val, err = v.Eval(`const a = [1]; a.push(a); a.push(2); a`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("eval cyclic array: %v", err)
	}
	if got := v.ToString(val); got != "1,,2" {
		t.Fatalf("cyclic array ToString = %q, want %q", got, "1,,2")
	}

	// 3. Cyclic Error (e.name = e; e.message = e) must terminate without stack overflow.
	val, err = v.Eval(`const e = new Error("x"); e.name = e; e.message = e; e`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("eval cyclic error: %v", err)
	}
	_ = v.ToString(val)

	// 4. Throwing a cyclic Error also goes through buildRuntimeError -> toStringNoAlloc.
	_, err = v.Eval(`const e = new Error("x"); e.name = e; e.message = e; throw e;`, compiler.CompileOptions{Mode: compiler.ModeScript})
	var re *vm.RuntimeError
	if !errors.As(err, &re) {
		t.Fatalf("expected RuntimeError on thrown cyclic Error, got %v", err)
	}
}

func TestPhase2_SEC08_ReplaceAllOOMAndUTF16Accuracy(t *testing.T) {
	v := newTightSecurityVM(t, 512*1024)

	oomCases := []struct {
		name string
		src  string
	}{
		{"nonEmptySearch", `"a".repeat(2000).replaceAll("a", "x".repeat(1000))`},
		{"emptySearch", `"a".repeat(1000).replaceAll("", "x".repeat(1000))`},
		{"callbackReplacer", `"a".repeat(2000).replaceAll("a", () => "x".repeat(1000))`},
	}
	for _, tc := range oomCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Eval(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(err, libcm.ErrOutOfMemory) {
				t.Fatalf("%s: expected ErrOutOfMemory, got %v", tc.name, err)
			}
		})
	}

	// Verify incremental UTF-16 position tracking on surrogate pairs (😀 = 2 UTF-16 units).
	res, err := v.Eval(`
		const idx = [];
		const out = "😀a😀a".replaceAll("a", (m, off) => { idx.push(off); return "X"; });
		out + "|" + idx.join(",");
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("UTF-16 replaceAll failed: %v", err)
	}
	if got := v.ToString(res); got != "😀X😀X|2,5" {
		t.Fatalf("got %q, want %q", got, "😀X😀X|2,5")
	}
}

func TestPhase2_SEC09_RegExpReplaceSubstitutionOOM(t *testing.T) {
	v := newTightSecurityVM(t, 512*1024)

	oomCases := []struct {
		name string
		src  string
	}{
		{"postMatchExpansion", `"a".repeat(2000).replace(/a/g, "$'$'$'$'")`},
		{"preMatchExpansion", `"a".repeat(2000).replace(/a/g, "$` + "`" + `$` + "`" + `$` + "`" + `$` + "`" + `")`},
		{"singleMatchHugeRepl", `"a".repeat(5000).replace(/a/, "$'".repeat(200))`},
	}
	for _, tc := range oomCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Eval(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(err, libcm.ErrOutOfMemory) {
				t.Fatalf("%s: expected ErrOutOfMemory, got %v", tc.name, err)
			}
		})
	}

	// Verify valid substitution with ASCII and non-ASCII still produces exact output.
	res, err := v.Eval(`"😀ab😀ab".replace(/a/g, "[$` + "`" + `|$']")`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("valid RegExp replace failed: %v", err)
	}
	if got := v.ToString(res); got != "😀[😀|b😀ab]b😀[😀ab😀|b]b" {
		t.Fatalf("got %q", got)
	}
}

func TestPhase2_SEC24_ObjectKeysSparseArray(t *testing.T) {
	v := newTightSecurityVM(t, 512*1024)

	val, err := v.Eval(`
		const a = new Array(4e9);
		a[2] = "two";
		a[0] = "zero";
		a[1000000] = "sparse";
		a.extra = "prop";
		a;
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("eval sparse array: %v", err)
	}
	keys := v.ObjectKeys(val)
	want := []string{"0", "2", "1000000", "extra"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("ObjectKeys = %v, want %v", keys, want)
	}
	ownKeys := v.ObjectOwnKeys(val)
	wantOwn := []string{"0", "2", "1000000", "length", "extra"}
	if !reflect.DeepEqual(ownKeys, wantOwn) {
		t.Fatalf("ObjectOwnKeys = %v, want %v", ownKeys, wantOwn)
	}
}

func TestPhase2_SEC16_SEC25_PromiseAliasingAndBounds(t *testing.T) {
	// 1. SEC-16: Surviving promise from Eval #1 must NOT alias new promise in Eval #2.
	v := newTightSecurityVM(t, 512*1024)
	if _, err := v.Eval(`globalThis.p1 = Promise.resolve("eval-1-secret");`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval 1: %v", err)
	}
	res, err := v.Eval(`
		globalThis.p2 = Promise.resolve("eval-2-val");
		const v1 = await globalThis.p1;
		const v2 = await globalThis.p2;
		return v1 + "|" + v2;
	`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("Eval 2: %v", err)
	}
	if got := v.ToString(res); got != "eval-1-secret|eval-2-val" {
		t.Fatalf("cross-Eval Promise aliasing detected: got %q, want %q", got, "eval-1-secret|eval-2-val")
	}

	// 2. SEC-16: Leaked resolve function from Eval #1 cannot settle Eval #2's pending promise.
	v2 := newTightSecurityVM(t, 512*1024)
	if _, err := v2.Eval(`
		new Promise(r => { globalThis.oldRes = r; r("done"); });
	`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval 1 leaked resolve: %v", err)
	}
	res2, err := v2.Eval(`
		let settled = "none";
		let res2;
		const p = new Promise(r => { res2 = r; });
		p.then(x => { settled = x; });
		globalThis.oldRes("hijacked");
		res2("legit");
		await p;
		return settled;
	`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("Eval 2 leaked resolve: %v", err)
	}
	if got := v2.ToString(res2); got != "legit" {
		t.Fatalf("leaked resolve hijacked new promise: got %q, want %q", got, "legit")
	}

	// 3. SEC-25: Unreachable settled promises with large payloads must be GC-reclaimed without OOM.
	v3 := newTightSecurityVM(t, 512*1024)
	res3, err := v3.Eval(`
		for (let i = 0; i < 1500; i++) {
			Promise.resolve(new Uint8Array(2048));
		}
		"ok";
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("dead settled promises should be reclaimed without OOM, got %v", err)
	}
	if got := v3.ToString(res3); got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}

	// 4. SEC-25: Retaining more live promises than bounded cap fails with ErrOutOfMemory.
	v4 := newTightSecurityVM(t, 256*1024)
	_, err = v4.Eval(`
		const keep = [];
		for (let i = 0; i < 5000; i++) {
			keep.push(Promise.resolve(i));
		}
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory on retained live promises, got %v", err)
	}
}

func TestPhase2_SEC26_ArrayJoinAndToLocaleStringOOM(t *testing.T) {
	v := newTightSecurityVM(t, 512*1024)
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"joinLargeElems", `Array(400).fill("x".repeat(4000)).join(",")`},
		{"joinLargeSep", `Array(400).fill("a").join("x".repeat(4000))`},
		{"toLocaleStringLargeElems", `Array(400).fill("x".repeat(4000)).toLocaleString()`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Eval(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(err, libcm.ErrOutOfMemory) {
				t.Fatalf("%s: expected ErrOutOfMemory, got %v", tc.name, err)
			}
		})
	}
}

func TestPhase2_SEC41_TypedArrayJoinAndToLocaleStringOOM(t *testing.T) {
	v := newTightSecurityVM(t, 512*1024)
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"typedArrayJoinSep", `new Uint8Array(4000).join("x".repeat(300))`},
		{"typedArrayToLocaleString", `
			const orig = Number.prototype.toLocaleString;
			Number.prototype.toLocaleString = () => "x".repeat(2000);
			try { new Uint8Array(400).toLocaleString(); } finally { Number.prototype.toLocaleString = orig; }
		`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Eval(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(err, libcm.ErrOutOfMemory) {
				t.Fatalf("%s: expected ErrOutOfMemory, got %v", tc.name, err)
			}
		})
	}
}

func TestPhase2_SEC42_URLSearchParamsStreamingBound(t *testing.T) {
	// 256 KiB arena; "a&".repeat(15000) is 30 KiB (within repeat cap) but expands
	// to 15,000 key/value pairs (~480 KiB > 256 KiB), triggering streaming OOM.
	v := newTightSecurityVM(t, 256*1024)
	_, err := v.Eval(`new URLSearchParams("a&".repeat(15000))`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory on oversized URLSearchParams query, got %v", err)
	}

	// Normal URLSearchParams parsing works identically.
	res, err := v.Eval(`
		const p = new URLSearchParams("?foo=bar+baz&empty=&k=1&k=2");
		[p.get("foo"), p.get("empty"), p.getAll("k").join(",")].join("|");
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("valid URLSearchParams failed: %v", err)
	}
	if got := v.ToString(res); got != "bar baz||1,2" || !strings.Contains(got, "bar baz") {
		t.Fatalf("got %q, want %q", got, "bar baz||1,2")
	}
}
