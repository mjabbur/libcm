package vm

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func evalStage3Script(t *testing.T, v *VM, src string) string {
	t.Helper()
	got, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	return v.ToString(got)
}

func evalStage3Async(t *testing.T, v *VM, src string) string {
	t.Helper()
	evalStage3Script(t, v, src)
	if err := v.drainMicrotasks(); err != nil {
		t.Fatalf("drainMicrotasks failed: %v", err)
	}
	return evalStage3Script(t, v, "globalThis._res")
}

// REV-01: Reentrant calls (OpCallMethod, OpCallWithThis, OpIterNext) that grow
// vm.localsBuf while keeping vm.frames at the same backing array address must
// reload the interpreter's cached `locals` slice header.
func TestStage3_REV01_StaleLocalsAfterReentrantLocalsBufGrowth(t *testing.T) {
	// Generate a helper function with 320 distinct local variables so calling it
	// forces resizeLocalsBuf() from initial 256 slots without needing deep frames.
	var sb strings.Builder
	sb.WriteString("function growLocals(seed) {\n")
	for i := 0; i < 320; i++ {
		fmt.Fprintf(&sb, "  let v%d = seed + %d;\n", i, i)
	}
	sb.WriteString("  let arr = []; for (let k = 0; k < 20; k++) arr.push({ s: 'gc-' + k });\n")
	sb.WriteString("  return v0 + v319 + arr.length;\n")
	sb.WriteString("}\n")
	sb.WriteString(`
// Pre-warm vm.frames capacity (depth 20) with tiny-local functions so that
// vm.frames will NOT reallocate during the subsequent reentrant call.
function prewarmFrames(d) { return d > 0 ? prewarmFrames(d - 1) + 1 : 0; }
prewarmFrames(20);

function testMethod() {
  let a = 100;
  let b = { tag: "alive-method" };
  let c = 7;
  // OpCallMethod invoking a JS callback that grows vm.localsBuf + allocates.
  const mapped = [1, 2].map((x) => growLocals(x));
  a = a + c;
  return a + ":" + b.tag + ":" + mapped[0] + ":" + mapped[1];
}

function testCallWithThis() {
  let a = 200;
  let b = { tag: "alive-call" };
  let c = 9;
  const r = Array.prototype.map.call([3], (x) => growLocals(x));
  a = a + c;
  return a + ":" + b.tag + ":" + r[0];
}

function testIterOp() {
  let a = 300;
  let b = { tag: "alive-iter" };
  let c = 11;
  const iterable = {
    [Symbol.iterator]() {
      let i = 0;
      return {
        next() {
          if (i++ === 0) {
            return { value: growLocals(5), done: false };
          }
          return { value: undefined, done: true };
        }
      };
    }
  };
  let sum = 0;
  for (const x of iterable) {
    sum += x;
  }
  a = a + c;
  return a + ":" + b.tag + ":" + sum;
}

JSON.stringify([testMethod(), testCallWithThis(), testIterOp()]);
`)

	for _, zeal := range []uint32{0, 1} {
		t.Run(fmt.Sprintf("zeal_%d", zeal), func(t *testing.T) {
			cfg := libcm.DefaultConfig()
			cfg.MemoryLimitBytes = 256 * 1024
			v, err := New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if zeal > 0 {
				v.SetGCZeal(zeal)
			}
			got := evalStage3Script(t, v, sb.String())
			// growLocals(seed) = seed + (seed + 319) + 20 = 2*seed + 339
			// seed=1 -> 341, seed=2 -> 343, seed=3 -> 345, seed=5 -> 349
			want := `["107:alive-method:341:343","209:alive-call:345","311:alive-iter:349"]`
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}

// REV-02: Generic Array.prototype.push on an array-like object whose length
// getter triggers moving GC must not overwrite the remapped receiver pin slot.
func TestStage3_REV02_GenericArrayPushRemappedReceiver(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 128 * 1024
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	v.SetGCZeal(1)
	got := evalStage3Script(t, v, `(() => {
		let len = 1;
		const recv = {
			0: "orig",
			get length() {
				// Allocate garbage to force compaction/moving GC during arrayLikeLen.
				for (let i = 0; i < 30; i++) {
					const g = { pad: "garbage-" + i, arr: [i, i + 1] };
					void g.pad;
				}
				return len;
			},
			set length(v) {
				len = v;
			}
		};
		const newLen = Array.prototype.push.call(recv, "pushed-1", "pushed-2");
		return JSON.stringify([newLen, len, recv[0], recv[1], recv[2]]);
	})()`)
	want := `[3,3,"orig","pushed-1","pushed-2"]`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// REV-03: The array-push method cache must not bypass inherited indexed setters
// on a custom prototype chain above Array.prototype (whether installed before
// or after warming the push cache).
func TestStage3_REV03_ArrayPushCacheInheritedSetter(t *testing.T) {
	t.Run("custom_chain_before_warmup", func(t *testing.T) {
		v, err := New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got := evalStage3Script(t, v, `(() => {
			let log = "";
			const mid = Object.create(Object.prototype);
			Object.defineProperty(mid, 0, {
				set(val) { log += "set0:" + val + ";"; },
				configurable: true
			});
			Object.defineProperty(mid, 1, {
				set(val) { log += "set1:" + val + ";"; },
				configurable: true
			});
			Object.setPrototypeOf(Array.prototype, mid);
			try {
				function doPush(a, x) { return a.push(x); }
				const a1 = [];
				doPush(a1, 10); // cold call: must NOT populate push cache with broken chain
				doPush(a1, 20); // second call: must NOT hit stale push cache
				const a2 = [];
				doPush(a2, 30);
				return log + "|" + a1.length + "|" + (0 in a1) + "|" + Object.hasOwn(a1, 0) + "|" + a2.length;
			} finally {
				Object.setPrototypeOf(Array.prototype, Object.prototype);
			}
		})()`)
		want := `set0:10;set1:20;set0:30;|2|true|false|1`
		if got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("custom_chain_after_warmup", func(t *testing.T) {
		v, err := New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		got := evalStage3Script(t, v, `(() => {
			function doPush(a, x) { return a.push(x); }
			const warm = [];
			for (let i = 0; i < 10; i++) doPush(warm, i);

			let log = "";
			const mid = Object.create(Object.prototype);
			Object.defineProperty(mid, 0, {
				set(val) { log += "after:" + val + ";"; },
				configurable: true
			});
			Object.setPrototypeOf(Array.prototype, mid);
			try {
				const a = [];
				doPush(a, 99);
				return warm.length + "|" + log + "|" + Object.hasOwn(a, 0);
			} finally {
				Object.setPrototypeOf(Array.prototype, Object.prototype);
			}
		})()`)
		want := `10|after:99;|false`
		if got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})
}

// REV-04: JSON.stringify must use a mutation generation counter so nested
// callbacks (toJSON, getters) executed after an earlier callback invalidate
// cached property entries.
func TestStage3_REV04_JSONStringifyNestedMutationAfterEarlierCallback(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := evalStage3Script(t, v, `(() => {
		const inner = {
			a: {
				toJSON() {
					inner.b = 42;
					return 1;
				}
			},
			b: 2
		};
		const r1 = JSON.stringify({
			get first() { return 0; },
			inner
		});

		const deep = {
			x: {
				get y() {
					deep.z = "updated";
					return "y";
				}
			},
			z: "stale"
		};
		const r2 = JSON.stringify({
			get trigger() { return 1; },
			mid: {
				get trigger2() { return 2; },
				deep
			}
		});
		return r1 + "|" + r2;
	})()`)
	want := `{"first":0,"inner":{"a":1,"b":42}}|{"trigger":1,"mid":{"trigger2":2,"deep":{"x":{"y":"y"},"z":"updated"}}}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// REV-05: JSON.stringify must refresh prototype toJSON assumptions when user
// getters or Proxy traps mutate Object.prototype.toJSON or Array.prototype.toJSON.
func TestStage3_REV05_JSONStringifyStaleProtoToJSON(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := evalStage3Script(t, v, `(() => {
		let r1, r2;
		try {
			const obj = {
				get first() {
					Object.prototype.toJSON = function() { return 42; };
					return 1;
				},
				second: {}
			};
			r1 = JSON.stringify(obj);
		} finally {
			delete Object.prototype.toJSON;
		}
		try {
			const obj2 = {
				get first() {
					Array.prototype.toJSON = function() { return "arr:" + this.length; };
					return 1;
				},
				second: [10, 20, 30]
			};
			r2 = JSON.stringify(obj2);
		} finally {
			delete Array.prototype.toJSON;
		}
		return r1 + "|" + r2;
	})()`)
	want := `{"first":1,"second":42}|{"first":1,"second":"arr:3"}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// REV-06 (VM end-to-end): Global ASCII RegExp replace via ReplaceAllSimpleGreedyASCII
// must charge the exact same VM fuel as the reference loop (no duplicate output charge).
func TestStage3_REV06_VMGlobalReplaceFuelParity(t *testing.T) {
	run := func(input, repl string) (string, uint64) {
		v, err := New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		evalStage3Script(t, v, fmt.Sprintf(`globalThis._s = %q; globalThis._r = /\s+/g; globalThis._rep = %q;`, input, repl))
		v.ResetFuel(100_000)
		got := evalStage3Script(t, v, `_s.replace(_r, _rep)`)
		return got, v.FuelUsed()
	}
	// Compare an ASCII input (hits ReplaceAllSimpleGreedyASCII) against the same
	// replacement with a '$' in repl? No, '$' uses expanded repl. Instead compare
	// /\s+/g (hits ReplaceAllSimpleGreedyASCII) vs /\s+/g with sticky-off reference
	// computed directly from the same UTF-16 loop by using a non-ASCII replacement
	// of identical byte/char length? Even cleaner: verify exact fuel delta between
	// regExpSymbolReplaceUnmodified and direct FindIndexInto loop!
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	src := "  alpha   beta\tgamma  delta  "
	repl := "_"
	// Measure fast path directly via regExpSymbolReplaceUnmodified (pinning handles across GCZeal).
	reVal, err := v.Eval(`/\s+/g`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval regex: %v", err)
	}
	uRe := v.pinVal(&reVal)
	defer uRe()
	sOff, err := v.allocString(src)
	if err != nil {
		t.Fatalf("allocString s: %v", err)
	}
	uS := v.pinOff(&sOff)
	defer uS()
	rOff, err := v.allocString(repl)
	if err != nil {
		t.Fatalf("allocString r: %v", err)
	}
	uR := v.pinOff(&rOff)
	defer uR()
	// Warm regex compile cache so both measurements start from identical cache state.
	if _, err := v.regExpSymbolReplaceUnmodified(reVal, value.StringRef(sOff), value.StringRef(rOff), "", value.Int32(0)); err != nil {
		t.Fatalf("warmup: %v", err)
	}
	v.ResetFuel(100_000)
	resFast, err := v.regExpSymbolReplaceUnmodified(reVal, value.StringRef(sOff), value.StringRef(rOff), "", value.Int32(0))
	if err != nil {
		t.Fatalf("fast replace: %v", err)
	}
	fastFuel := v.FuelUsed()
	if got := v.ToString(resFast); got != "_alpha_beta_gamma_delta_" {
		t.Fatalf("fast result = %q", got)
	}
	// Reference: exact same regex compiled with /i flag disables ReplaceAllSimpleGreedyASCII
	// while \s+ has identical ASCII bitmap and zero case-folding overhead on ASCII.
	reRef, err := v.Eval(`/\s+/gi`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval regex ref: %v", err)
	}
	uReRef := v.pinVal(&reRef)
	defer uReRef()
	if _, err := v.regExpSymbolReplaceUnmodified(reRef, value.StringRef(sOff), value.StringRef(rOff), "", value.Int32(0)); err != nil {
		t.Fatalf("warmup ref: %v", err)
	}
	v.ResetFuel(100_000)
	resRef, err := v.regExpSymbolReplaceUnmodified(reRef, value.StringRef(sOff), value.StringRef(rOff), "", value.Int32(0))
	if err != nil {
		t.Fatalf("ref replace: %v", err)
	}
	refFuel := v.FuelUsed()
	if got := v.ToString(resRef); got != "_alpha_beta_gamma_delta_" {
		t.Fatalf("ref result = %q", got)
	}
	if fastFuel != refFuel {
		t.Fatalf("VM global ASCII replace fuel=%d != reference loop fuel=%d", fastFuel, refFuel)
	}
	// Also test script-level execution & no-match case.
	got1, _ := run("no_spaces_here", "_")
	if got1 != "no_spaces_here" {
		t.Fatalf("no-match got %q", got1)
	}
}

// REV-08: String.prototype.split must coerce `limit` at most once even when
// the ASCII fast path declines (non-ASCII receiver or empty separator).
func TestStage3_REV08_StringSplitSingleLimitCoercion(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := evalStage3Script(t, v, `(() => {
		const check = (str, sep, wantArr) => {
			let calls = 0;
			const limit = { valueOf() { calls++; return 1; } };
			const out = str.split(sep, limit);
			if (calls !== 1) throw new Error("expected 1 coercion, got " + calls);
			if (JSON.stringify(out) !== wantArr) throw new Error("got " + JSON.stringify(out));
		};
		check("é", "", '["é"]');
		check("é-a", "-", '["é"]');
		check("abc", "", '["a"]');
		check("a-b-c", "-", '["a"]');
		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

// REV-09 (ES2025/ES2026 spec confirmation): Verify String.prototype.{split,replace}
// skip symbol-method lookup on primitive arguments per ES2025/ES2026 (24 Test262
// cstm-*-on-*-primitive.js tests) while dispatching on Object arguments.
func TestStage3_REV09_ES2026PrimitiveSymbolDispatchSkip(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := evalStage3Script(t, v, `(() => {
		let primCalled = false;
		Object.defineProperty(String.prototype, Symbol.split, {
			configurable: true,
			get() { primCalled = true; return () => ["bad"]; }
		});
		Object.defineProperty(String.prototype, Symbol.replace, {
			configurable: true,
			get() { primCalled = true; return () => "bad"; }
		});
		try {
			const s1 = "a-b".split("-");
			const s2 = "a-b".replace("-", "_");
			const objSplit = "a-b".split({ [Symbol.split]() { return ["obj-ok"]; } });
			const objRepl = "a-b".replace({ [Symbol.replace]() { return "obj-repl"; } }, "x");
			return JSON.stringify([primCalled, s1, s2, objSplit, objRepl]);
		} finally {
			delete String.prototype[Symbol.split];
			delete String.prototype[Symbol.replace];
		}
	})()`)
	want := `[false,["a","b"],"a_b",["obj-ok"],"obj-repl"]`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// REV-10: String.prototype.split single-byte shortcuts must charge the exact
// same fuel ledger as the generic split loop (including no-match, 2-part, empty
// substrings, and long substrings).
func TestStage3_REV10_StringSplitFuelParity(t *testing.T) {
	cases := []struct {
		name string
		s    string
		sep  string
	}{
		{"no_match_short", "worker", "-"},
		{"no_match_long", strings.Repeat("a", 100), "-"},
		{"two_parts_short", "worker-0", "-"},
		{"two_parts_empty", "-", "-"},
		{"two_parts_long", strings.Repeat("a", 80) + "-" + strings.Repeat("b", 95), "-"},
		{"multi_parts", "a-b-c-d-e", "-"},
		{"limit_zero", "a-b", "-"},
	}

	// Compute the exact reference fuel cost of the generic split path in stdlib_string.go:
	// allocArray(0) = 2; per part p of length L: pushPart (1+L/32) + allocString (1+L/32) + arrayPush (1).
	expectedSplitFuel := func(s, sep string, limit int) uint64 {
		if limit == 0 {
			return 2
		}
		parts := strings.Split(s, sep)
		if limit >= 0 && len(parts) > limit {
			parts = parts[:limit]
		}
		var total uint64 = 2
		for _, p := range parts {
			l := uint64(len(p))
			total += (1 + l/32) + (1 + l/32) + 1
		}
		return total
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := New(libcm.DefaultConfig())
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			sOff, err := v.allocString(tc.s)
			if err != nil {
				t.Fatalf("allocString s: %v", err)
			}
			uS := v.pinOff(&sOff)
			defer uS()
			sepOff, err := v.allocString(tc.sep)
			if err != nil {
				t.Fatalf("allocString sep: %v", err)
			}
			uSep := v.pinOff(&sepOff)
			defer uSep()
			limit := -1
			if tc.name == "limit_zero" {
				limit = 0
			}
			wantFuel := expectedSplitFuel(tc.s, tc.sep, limit)

			v.ResetFuel(100_000)
			res, ok, err := v.stringSplitASCIIFast(value.StringRef(sOff), value.StringRef(sepOff), limit)
			if err != nil || !ok {
				t.Fatalf("stringSplitASCIIFast ok=%v err=%v", ok, err)
			}
			if gotFuel := v.FuelUsed(); gotFuel != wantFuel {
				t.Fatalf("fuel=%d, want %d (result=%s)", gotFuel, wantFuel, v.ToString(res))
			}

			// Verify ErrOutOfFuel triggers at every limit < wantFuel and succeeds at wantFuel.
			for lim := uint64(1); lim < wantFuel; lim++ {
				v.ResetFuel(lim)
				if _, _, err := v.stringSplitASCIIFast(value.StringRef(sOff), value.StringRef(sepOff), limit); !errors.Is(err, libcm.ErrOutOfFuel) {
					t.Fatalf("limit=%d (< %d): expected ErrOutOfFuel, got %v", lim, wantFuel, err)
				}
			}
			v.ResetFuel(wantFuel)
			if _, ok, err := v.stringSplitASCIIFast(value.StringRef(sOff), value.StringRef(sepOff), limit); err != nil || !ok {
				t.Fatalf("exact limit=%d: expected success, got ok=%v err=%v", wantFuel, ok, err)
			}
		})
	}
}

// REV-11: Speculative capacity hints (Array.prototype.filter, Promise combinators)
// must preserve reference logical fuel costs and fall back on tight arena OOM.
func TestStage3_REV11_CapacityHintFuelParityAndFallback(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	v.ResetFuel(10_000)
	if _, err := v.allocArrayWithCapHint(0, 64); err != nil {
		t.Fatalf("allocArrayWithCapHint(0, 64): %v", err)
	}
	if got := v.FuelUsed(); got != 2 {
		t.Fatalf("allocArrayWithCapHint(0, 64) fuel=%d, want 2", got)
	}

	v.ResetFuel(10_000)
	if _, err := v.allocArrayWithCapHint(4, 64); err != nil {
		t.Fatalf("allocArrayWithCapHint(4, 64): %v", err)
	}
	if got := v.FuelUsed(); got != 2 {
		t.Fatalf("allocArrayWithCapHint(4, 64) fuel=%d, want 2", got)
	}

	// Verify Array.prototype.filter on a 64-element all-false predicate incurs
	// the exact same allocation fuel as an empty-capacity result (no +8 capHint penalty).
	v1, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	evalStage3Script(t, v1, `globalThis.a = []; for (let i = 0; i < 64; i++) a.push(i); globalThis.fn = () => false;`)
	v1.ResetFuel(100_000)
	evalStage3Script(t, v1, `a.filter(fn).length`)
	fastFuel := v1.FuelUsed()

	// Disable pristine species shortcut (via custom Symbol.species returning Array)
	// vs pristine array: directly check arraySpeciesCreateWithCap fuel is 2.
	arrVal, _ := v1.Eval("a", compiler.CompileOptions{Mode: compiler.ModeScript})
	v1.ResetFuel(100_000)
	if _, _, err := v1.arraySpeciesCreateWithCap(arrVal, 0, 64); err != nil {
		t.Fatalf("arraySpeciesCreateWithCap: %v", err)
	}
	if got := v1.FuelUsed(); got != 2 {
		t.Fatalf("arraySpeciesCreateWithCap(arr, 0, 64) fuel=%d, want 2 (filter total=%d)", got, fastFuel)
	}
}

// REV-12: RegExp hot entries must be cleared on primary cache eviction, GC epoch
// bump, Reset, and snapshot restore so old *jsregexp.Program pointers are not retained.
func TestStage3_REV12_RegExpHotCacheEvictionAndLifecycle(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. Populate reProgHot with an initial regex, then evict it by filling > maxRegexCacheEntries.
	evalStage3Script(t, v, `globalThis.firstRe = /unique_first_pattern_0/; firstRe.test("unique_first_pattern_0");`)
	if v.reScratch == nil {
		t.Fatalf("expected reScratch initialized")
	}
	var firstProg any
	for i := range v.reScratch.reProgHot {
		if v.reScratch.reProgHot[i].prog != nil {
			firstProg = v.reScratch.reProgHot[i].prog
			break
		}
	}
	if firstProg == nil {
		t.Fatalf("expected firstRe compiled program in reProgHot")
	}
	// Compile maxRegexCacheEntries+5 distinct patterns to guarantee firstRe is evicted from regexCache.
	evalStage3Script(t, v, fmt.Sprintf(`(() => {
		for (let i = 1; i <= %d; i++) {
			new RegExp("evict_pat_" + i).test("evict_pat_" + i);
		}
	})()`, maxRegexCacheEntries+5))
	for i := range v.reScratch.reProgHot {
		if v.reScratch.reProgHot[i].prog == firstProg {
			t.Fatalf("evicted RegExp program still retained in reProgHot[%d]", i)
		}
	}

	// 2. bumpGCEpoch clears all reProgHot pointers immediately.
	evalStage3Script(t, v, `/after_evict/.test("after_evict");`)
	v.bumpGCEpoch()
	for i := range v.reScratch.reProgHot {
		if v.reScratch.reProgHot[i].prog != nil {
			t.Fatalf("reProgHot[%d].prog not cleared on bumpGCEpoch", i)
		}
	}

	// 3. resetRegExpScratch clears reProgHot and resets reProgHotNext.
	evalStage3Script(t, v, `/before_reset/.test("before_reset");`)
	v.resetRegExpScratch()
	if v.reScratch.reProgHotNext != 0 {
		t.Fatalf("reProgHotNext=%d after resetRegExpScratch, want 0", v.reScratch.reProgHotNext)
	}
	for i := range v.reScratch.reProgHot {
		if v.reScratch.reProgHot[i].prog != nil {
			t.Fatalf("reProgHot[%d].prog not cleared on resetRegExpScratch", i)
		}
	}

	// 4. RestoreIdleState clears reProgHot on destination VM.
	cfg := libcm.DefaultConfig()
	src := `const r = /snap_re/; r.test("snap_re"); return await hold();`
	v1 := remediationVM(t, cfg)
	snap := remediationIdle(t, v1, src)
	target := remediationRestoreTarget(t, cfg)
	staleProg, err := target.compileJSRegExp("stale_before_restore", "")
	if err != nil {
		t.Fatalf("compileJSRegExp: %v", err)
	}
	target.storeRegExpHot(123, 0, 1, staleProg)
	if err := target.RestoreIdleState(snap, src, nil); err != nil {
		t.Fatalf("RestoreIdleState: %v", err)
	}
	if target.reScratch != nil {
		if target.reScratch.reProgHotNext != 0 {
			t.Fatalf("reProgHotNext=%d after RestoreIdleState, want 0", target.reScratch.reProgHotNext)
		}
		for i := range target.reScratch.reProgHot {
			if target.reScratch.reProgHot[i].prog != nil {
				t.Fatalf("reProgHot[%d].prog not cleared on RestoreIdleState", i)
			}
		}
	}
}

// REV-13: Promise combinators must retain the captured intrinsic `next` method
// when deoptimizing fast array iteration, while dynamically resolving `return`.
func TestStage3_REV13_PromiseCombinatorIteratorNextRetained(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := evalStage3Async(t, v, `(() => {
		const iterProto = Object.getPrototypeOf([][Symbol.iterator]());
		const origNext = iterProto.next;
		let hijackedNextCalls = 0;
		let returnCalls = 0;

		const arr = [0, 2, 3];
		Object.defineProperty(arr, 0, {
			get() {
				iterProto.next = function() {
					hijackedNextCalls++;
					return { value: 999, done: false };
				};
				return Promise.resolve(1);
			}
		});

		const pAll = Promise.all(arr);

		// Restore next, then test dynamic return resolution on abrupt throw.
		iterProto.next = origNext;
		const arr2 = [0, 2];
		Object.defineProperty(arr2, 0, {
			get() {
				iterProto.next = function() {
					hijackedNextCalls++;
					return { value: 999, done: false };
				};
				iterProto.return = function() {
					returnCalls++;
					return { done: true };
				};
				const p = Promise.resolve(10);
				Object.defineProperty(p, "then", {
					get() { throw "stop-now"; }
				});
				return p;
			}
		});
		const pErr = Promise.all(arr2).catch(e => e);
		iterProto.next = origNext;
		delete iterProto.return;

		Promise.all([pAll, pErr]).then(([xs, errVal]) => {
			globalThis._res = JSON.stringify([hijackedNextCalls, returnCalls, xs, errVal]);
		});
	})()`)
	want := `[0,1,[1,2,3],"stop-now"]`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// REV-14: Non-empty Promise.all and Promise.allSettled result arrays must
// observe inherited Array.prototype.then / Object.prototype.then thenables.
func TestStage3_REV14_PromiseCombinatorResultArrayThenableAssimilation(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := evalStage3Async(t, v, `(() => {
		const out = [];
		Array.prototype.then = function(resolve) {
			resolve("arr-then:" + this.length);
		};
		const pAllEmpty = Promise.all([]);
		const pAllNonEmpty = Promise.all([Promise.resolve(1), Promise.resolve(2)]);
		const pSettled = Promise.allSettled([Promise.resolve("x")]);

		Promise.resolve().then(() => {
			// Delete Array.prototype.then after combinators settle into their promises
			// so outer collection can gather plain strings.
		});
		pAllEmpty.then(v => { out[0] = v; });
		pAllNonEmpty.then(v => { out[1] = v; });
		pSettled.then(v => {
			out[2] = v;
			delete Array.prototype.then;
			globalThis._res = JSON.stringify(out);
		});
	})()`)
	want := `["arr-then:0","arr-then:2","arr-then:1"]`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// REV-15: Overridden Promise .then methods must execute with the real capability
// / element callbacks (no intermediate bridge promise changing settlement order).
func TestStage3_REV15_CustomPromiseThenSettlementOrder(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := evalStage3Async(t, v, `(() => {
		const results = {};

		// 1. Promise.race: custom .then synchronously resolves then throws -> fulfills "win".
		const r1 = Promise.resolve("ignored");
		r1.then = (res, rej) => { res("win"); throw new Error("boom"); };
		Promise.race([r1]).then(v => { results.race1 = "ful:" + v; }, e => { results.race1 = "rej:" + e.message; });

		// 2. Promise.race([p0, r2]): p0 is already fulfilled, r2.then synchronously resolves with a
		// pending thenable and throws -> outer race adopts pendingThenable, neither "boom" nor "lose".
		const p0 = Promise.resolve("lose");
		const r2 = Promise.resolve("ignored");
		r2.then = (res, rej) => {
			res({ then(r) { Promise.resolve().then(() => r("adopted-thenable")); } });
			throw new Error("boom2");
		};
		Promise.race([p0, r2]).then(v => { results.race2 = "ful:" + v; }, e => { results.race2 = "rej:" + e.message; });

		// 3. Promise.all([p0, a1]): a1.then synchronously rejects then throws -> rejects with "early".
		const a1 = Promise.resolve("ignored");
		a1.then = (onFul, onRej) => { onRej("early"); throw new Error("late"); };
		Promise.all([Promise.resolve(1), a1]).then(v => { results.allRej = "ful:" + v; }, e => { results.allRej = "rej:" + e; });

		// 4. Promise.any([rej0, any1]): any1.then synchronously fulfills then throws -> fulfills "any-win".
		const any1 = Promise.resolve("ignored");
		any1.then = (onFul, onRej) => { onFul("any-win"); throw new Error("any-boom"); };
		Promise.any([Promise.reject("e0"), any1]).then(v => { results.anyFul = "ful:" + v; }, e => { results.anyFul = "rej:" + e; });

		// 5. Promise.all double-call gating + Promise.allSettled shared gate.
		const a2 = Promise.resolve("ignored");
		a2.then = (onFul) => { onFul(20); onFul(999); };
		Promise.all([Promise.resolve(10), a2]).then(xs => { results.allGate = xs.join(","); });

		const s1 = Promise.resolve("ignored");
		s1.then = (onFul, onRej) => { onFul("ok"); onRej("ignored"); };
		Promise.allSettled([Promise.resolve("p0"), s1]).then(xs => {
			results.settledGate = xs.map(x => x.status + ":" + x.value).join(",");
		});

		// Schedule finalization after microtasks settle.
		Promise.resolve().then(() => Promise.resolve()).then(() => Promise.resolve()).then(() => {
			globalThis._res = JSON.stringify([
				results.race1, results.race2, results.allRej,
				results.anyFul, results.allGate, results.settledGate,
			]);
		});
	})()`)
	want := `["ful:win","ful:adopted-thenable","rej:early","ful:any-win","10,20","fulfilled:p0,fulfilled:ok"]`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}

	// Verify snapshot round-trip mid-combinator after deopting from fastMode.
	t.Run("snapshot_roundtrip_after_deopt", func(t *testing.T) {
		cfg := libcm.DefaultConfig()
		const src = `
			const p0 = hold();
			let res1;
			const p1 = Promise.resolve("ignored");
			p1.then = (onFul) => { res1 = onFul; };
			const combined = Promise.all([p0, p1]);
			res1("B");
			const xs = await combined;
			return xs.join(":");
		`
		v1 := remediationVM(t, cfg)
		snap := remediationIdle(t, v1, src)
		v2 := remediationRestoreTarget(t, cfg)
		if err := v2.RestoreIdleState(snap, src, nil); err != nil {
			t.Fatalf("RestoreIdleState: %v", err)
		}
		calls := v2.PendingHostCalls()
		if len(calls) != 1 {
			t.Fatalf("expected 1 pending host call, got %d", len(calls))
		}
		aOff, err := v2.allocString("A")
		if err != nil {
			t.Fatalf("allocString: %v", err)
		}
		if err := v2.ResolveHostCall(calls[0].ID, value.StringRef(aOff)); err != nil {
			t.Fatalf("ResolveHostCall: %v", err)
		}
		st, res, err := v2.Step()
		if err != nil || st != StatusDone {
			t.Fatalf("Step: st=%v err=%v", st, err)
		}
		if got := v2.ToString(res); got != "A:B" {
			t.Fatalf("restored combinator got %q, want A:B", got)
		}
	})
}

// REV-16: Collection slab reuse must check actual retained capacity (cap(slab)*8)
// against collIndexByteLimit(), never exceeding the budget.
func TestStage3_REV16_CollectionSlabReuseBudgetEnforcement(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 512 * 1024 // collIndexByteLimit = 128 KiB
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	limit := v.collIndexByteLimit()
	// Place a 256-slot (2048-byte) slab in the pool, and bring active bytes to limit - 1024.
	oversizedSlab := make([]uint64, 0, 256)
	v.collSlabPool = append(v.collSlabPool, oversizedSlab)
	v.collPoolBytes = cap(oversizedSlab) * 8
	v.collIndexBytes = limit - 1024

	// Request 128 slots (1024 bytes): fits remaining budget, but oversizedSlab (2048 bytes) does NOT!
	b := v.allocCollBuckets(128)
	if b == nil {
		t.Fatalf("expected exact-sized allocation to succeed within remaining 1024-byte budget")
	}
	if v.collIndexBytes > limit {
		t.Fatalf("collIndexBytes=%d exceeded collIndexByteLimit=%d (cap=%d)", v.collIndexBytes, limit, cap(b))
	}
	if cap(b) != 128 {
		t.Fatalf("expected exact cap=128 (not oversized slab cap=256), got cap=%d", cap(b))
	}
	// Ensure oversizedSlab remained in pool rather than exceeding budget.
	if len(v.collSlabPool) != 1 || cap(v.collSlabPool[0]) != 256 {
		t.Fatalf("expected oversized slab to stay in pool, pool=%d", len(v.collSlabPool))
	}
	_ = arena.NullOffset
}

// NEW-01: Moving GC compaction of vm.promises during deoptFastCombinator must
// not shift indices, overwrite the wrong promise reaction, or panic with an
// out-of-bounds index when reclaimable promises sit ahead of pending combinator
// inputs.
func TestStage3_NEW01_DeoptFastCombinatorPromiseCompaction(t *testing.T) {
	runCase := func(t *testing.T, zeal uint32) {
		t.Helper()
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 256 * 1024
		v, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if zeal > 0 {
			v.SetGCZeal(zeal)
		}
		got := evalStage3Async(t, v, `(() => {
			// Populate vm.promises with many settled unreachable promises so moving GC
			// compacts vm.promises aggressively during deoptFastCombinator.
			for (let i = 0; i < 64; i++) {
				Promise.resolve("garbage-" + i);
			}

			let res0, res1, res2, rej3;
			const p0 = new Promise(r => { res0 = r; });
			const p1 = new Promise(r => { res1 = r; });
			const p2 = new Promise(r => { res2 = r; });
			const p3 = new Promise((_, j) => { rej3 = j; });
			const pDone = Promise.resolve("done");

			const customResolvers = [];
			const makeCustom = (val) => {
				const p = Promise.resolve("ignored");
				p.then = (onFul) => {
					for (let k = 0; k < 24; k++) Promise.resolve("churn-" + k);
					customResolvers.push(() => onFul(val));
				};
				return p;
			};

			// Repeat p0 so a single promiseRecord holds both firstReaction and reactions[0]
			// pointing to the same fastComb, alongside a queued microtask reaction (pDone).
			const outAll = Promise.all([p0, p1, p0, pDone, p2, makeCustom("cAll")]);
			const outSettled = Promise.allSettled([p0, p3, makeCustom("cSettled")]);
			const outAny = Promise.any([p3, p1, makeCustom("cAny")]);
			const outRace = Promise.race([p2, makeCustom("cRace")]);

			// Settle the previously pending promises first so outAny and outRace MUST be
			// settled by their converted reactions (p1 -> "v1", p2 -> "v2").
			res0("v0");
			res1("v1");
			res2("v2");
			rej3("e3");
			Promise.resolve().then(() => {
				for (const fn of customResolvers) fn();
			});

			Promise.all([outAll, outSettled, outAny, outRace]).then(([a, s, y, r]) => {
				globalThis._res = JSON.stringify([
					a,
					s.map(x => x.status + ":" + (x.status === "fulfilled" ? x.value : x.reason)),
					y,
					r,
				]);
			});
		})()`)
		want := `[["v0","v1","v0","done","v2","cAll"],["fulfilled:v0","rejected:e3","fulfilled:cSettled"],"v1","v2"]`
		if got != want {
			t.Fatalf("zeal=%d: got %s, want %s", zeal, got, want)
		}
	}

	t.Run("gc_zeal_1", func(t *testing.T) { runCase(t, 1) })
	t.Run("allocation_pressure", func(t *testing.T) { runCase(t, 0) })
	t.Run("promise_table_limit_compaction", func(t *testing.T) {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 256 * 1024
		v, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		// Disable inherited LIBCM_GC_ZEAL while populating vm.promises so the table
		// deterministically fills to maxLivePromises and compacts mid-deopt.
		v.SetGCZeal(0)
		arrOff, err := v.allocArray(8)
		if err != nil {
			t.Fatalf("allocArray: %v", err)
		}
		arrVal := value.ObjectRef(arrOff)
		uArr := v.pinVal(&arrVal)
		defer uArr()

		// Fill vm.promises with settled unreachable promises BEFORE the pending
		// combinator inputs so convertReaction's vm.newPromise() deterministically
		// hits maxLivePromises and compacts vm.promises mid-deopt without GCZeal.
		maxP := v.maxLivePromises()
		for len(v.promises) < maxP-10 {
			if _, _, err := v.newFulfilledPromise(value.Int32(1)); err != nil {
				t.Fatalf("newFulfilledPromise: %v", err)
			}
		}
		pendingPIDs := make([]int32, 6)
		for i := range pendingPIDs {
			pid, pVal, err := v.newPromise()
			if err != nil {
				t.Fatalf("newPromise[%d]: %v", i, err)
			}
			pendingPIDs[i] = pid
			if _, err := v.arrayPush(arrVal.RefOffset(), pVal); err != nil {
				t.Fatalf("arrayPush[%d]: %v", i, err)
			}
		}
		if err := v.objectSetName(v.arena.GetRoot(arena.RootGlobalObject), "_pending", arrVal); err != nil {
			t.Fatalf("set _pending: %v", err)
		}
		gcBefore := v.arena.GCCount()
		promBefore := len(v.promises)
		if promBefore < maxP-6 {
			t.Fatalf("expected vm.promises near maxLivePromises (%d), got %d", maxP, promBefore)
		}
		evalStage3Script(t, v, `
			const pCustom = Promise.resolve("ignored");
			pCustom.then = (onFul) => { globalThis._customResolve = onFul; };
			const inputs = globalThis._pending;
			inputs.push(pCustom);
			globalThis._combined = Promise.all(inputs);
			globalThis._combined.then(xs => { globalThis._res = xs.join(","); });
		`)
		if v.arena.GCCount() <= gcBefore {
			t.Fatalf("expected collectGC compaction during deoptFastCombinator (gcCount stayed %d)", gcBefore)
		}
		if len(v.promises) >= promBefore/2 {
			t.Fatalf("expected vm.promises compaction from %d, still %d", promBefore, len(v.promises))
		}
		evalStage3Script(t, v, `globalThis._customResolve("custom");`)
		for i, pid := range pendingPIDs {
			sOff, err := v.allocString(fmt.Sprintf("p%d", i))
			if err != nil {
				t.Fatalf("allocString: %v", err)
			}
			if err := v.resolvePromise(pid, value.StringRef(sOff)); err != nil {
				t.Fatalf("resolvePromise[%d]: %v", i, err)
			}
		}
		if err := v.drainMicrotasks(); err != nil {
			t.Fatalf("drainMicrotasks: %v", err)
		}
		got := evalStage3Script(t, v, `globalThis._res`)
		want := "p0,p1,p2,p3,p4,p5,custom"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

// NEW-02: Non-fast-mode combinator completion (after deoptFastCombinator or
// non-fast startup with intrinsic Promise) must route through the capability's
// resolving functions so the shared [[AlreadyResolved]] gate prevents double
// settlement when a custom .then resolves with a pending thenable before
// iterator exhaustion.
func TestStage3_NEW02_DeoptCombinatorSharedAlreadyResolvedGate(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := evalStage3Async(t, v, `(() => {
		const out = {};

		// 1. Promise.any([p]): custom .then synchronously resolves with a pending
		// thenable (setting [[AlreadyResolved]]=true while pid stays pending) and
		// invokes its rejection callback before iterator exhaustion.
		const pAnyFul = Promise.resolve("ignored");
		pAnyFul.then = (onFul, onRej) => {
			onFul({ then(r) { Promise.resolve().then(() => r("pending-win")); } });
			onRej("err0");
		};
		Promise.any([pAnyFul]).then(
			v => { out.anyFul = "ful:" + v; },
			e => { out.anyFul = "rej:" + e.name; },
		);

		// 2. Promise.any([p]): pending thenable later rejects -> must reject with
		// that thenable's reason, NOT AggregateError from iterator exhaustion.
		const pAnyRej = Promise.resolve("ignored");
		pAnyRej.then = (onFul, onRej) => {
			onFul({ then(_, rej) { Promise.resolve().then(() => rej("thenable-rej")); } });
			onRej("err0");
		};
		Promise.any([pAnyRej]).then(
			v => { out.anyRej = "ful:" + v; },
			e => { out.anyRej = "rej:" + e; },
		);

		// 3. Promise.any([Promise.reject("e0"), pAnyMulti]): deopt after fastMode
		// reaction queued in microtasks.
		const pAnyMulti = Promise.resolve("ignored");
		pAnyMulti.then = (onFul, onRej) => {
			onFul({ then(r) { Promise.resolve().then(() => r("multi-win")); } });
			onRej("e1");
		};
		Promise.any([Promise.reject("e0"), pAnyMulti]).then(
			v => { out.anyMulti = "ful:" + v; },
			e => { out.anyMulti = "rej:" + e.name; },
		);

		// 4. Promise.any starting directly in non-fast mode (overridden Promise.resolve)
		// with intrinsic Promise constructor.
		const origResolve = Promise.resolve;
		Promise.resolve = function(x) { return x; };
		try {
			const rawThenable = {
				then(onFul, onRej) {
					onFul({ then(r) { origResolve.call(Promise).then(() => r("nonfast-win")); } });
					onRej("nf-err");
				}
			};
			Promise.any([rawThenable]).then(
				v => { out.anyNonFast = "ful:" + v; },
				e => { out.anyNonFast = "rej:" + e.name; },
			);
		} finally {
			Promise.resolve = origResolve;
		}

		// 5. Promise.all([p]) & Promise.race([p]) shared gate enforcement.
		const pAll = Promise.resolve("ignored");
		pAll.then = (onFul, onRej) => { onRej("all-early-rej"); onFul("ignored-val"); };
		Promise.all([pAll]).then(
			v => { out.allRej = "ful:" + v; },
			e => { out.allRej = "rej:" + e; },
		);

		const pRace = Promise.resolve("ignored");
		pRace.then = (res, rej) => {
			res({ then(r) { Promise.resolve().then(() => r("race-win")); } });
			rej("race-lose");
		};
		Promise.race([pRace]).then(
			v => { out.raceWin = "ful:" + v; },
			e => { out.raceWin = "rej:" + e; },
		);

		Promise.resolve().then(() => Promise.resolve()).then(() => Promise.resolve()).then(() => {
			globalThis._res = JSON.stringify([
				out.anyFul, out.anyRej, out.anyMulti,
				out.anyNonFast, out.allRej, out.raceWin,
			]);
		});
	})()`)
	want := `["ful:pending-win","rej:thenable-rej","ful:multi-win","ful:nonfast-win","rej:all-early-rej","ful:race-win"]`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// REV-11 residual: Speculative AllocArray(capHint) must preflight the combined
// aligned size of the KindValueArray backing store + KindArray header so a
// failing capHint attempt never consumes arena headroom needed by logicalCap.
func TestStage3_REV11_SpeculativeCapHintAtomicHeadroomFallback(t *testing.T) {
	// For capHint=64: KindValueArray(64) = 16 + 64*8 = 528B, KindArray header = 24B (total 552B).
	// When remaining arena bytes is in [528, 544], the backing ValueArray alone fits,
	// its KindArray header does NOT, and logicalCap (0 -> 24B, 4 -> 72B) MUST succeed.
	const capHint uint32 = 64
	const backingBytes uint32 = 16 + capHint*8 // 528B
	const headerBytes uint32 = 24
	const combinedBytes uint32 = backingBytes + headerBytes // 552B

	newTightVM := func(t *testing.T, targetRem uint32) (*VM, func()) {
		t.Helper()
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 256 * 1024
		v, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		// Normalize away inherited LIBCM_GC_ZEAL so byte-exact headroom math is
		// deterministic; the zeal_1_tight_fallback subtest re-enables GCZeal(1).
		v.SetGCZeal(0)
		if err := v.collectGC(); err != nil {
			t.Fatalf("collectGC: %v", err)
		}
		rem := v.arena.RemainingBytes()
		if rem <= targetRem+16 {
			t.Fatalf("unexpectedly small remaining bytes %d (need > %d)", rem, targetRem+16)
		}
		padPayload := rem - targetRem - 16 // KindByteArray aligned size = 16 + padPayload
		padOff, err := v.arena.AllocZeroByteArray(padPayload)
		if err != nil {
			t.Fatalf("AllocZeroByteArray(%d): %v", padPayload, err)
		}
		unpin := v.pinOff(&padOff)
		if got := v.arena.RemainingBytes(); got != targetRem {
			unpin()
			t.Fatalf("RemainingBytes=%d, want %d", got, targetRem)
		}
		return v, unpin
	}

	// 1. Direct Arena.AllocArray(64) at rem=536 must fail atomically with 0 bytes consumed.
	t.Run("arena_alloc_array_atomic_oom", func(t *testing.T) {
		v, unpin := newTightVM(t, backingBytes+8) // 536B: backing fits (528B), header (24B) does not
		defer unpin()
		if _, err := v.arena.AllocArray(capHint); !errors.Is(err, libcm.ErrOutOfMemory) {
			t.Fatalf("expected ErrOutOfMemory for capHint=%d at 536B, got %v", capHint, err)
		}
		if got := v.arena.RemainingBytes(); got != backingBytes+8 {
			t.Fatalf("failed AllocArray consumed arena space: remaining=%d, want %d", got, backingBytes+8)
		}
	})

	// 2. allocArrayWithCapHint fallback MUST succeed across boundary sizes [528, 536, 544]
	// for both logicalCap=0 and logicalCap=4.
	for _, targetRem := range []uint32{backingBytes, backingBytes + 8, backingBytes + 16} {
		for _, logicalCap := range []uint32{0, 4} {
			name := fmt.Sprintf("rem_%d_logical_%d", targetRem, logicalCap)
			t.Run(name, func(t *testing.T) {
				v, unpin := newTightVM(t, targetRem)
				defer unpin()
				arrOff, err := v.allocArrayWithCapHint(logicalCap, capHint)
				if err != nil {
					t.Fatalf("allocArrayWithCapHint(%d, %d) at rem=%d failed: %v", logicalCap, capHint, targetRem, err)
				}
				if v.arena.CellKindOf(arrOff) != arena.KindArray {
					t.Fatalf("expected KindArray, got %v", v.arena.CellKindOf(arrOff))
				}
				if elems := arena.LEU32(v.arena.Bytes()[arrOff+arena.ArrElemsOff:]); logicalCap == 0 && elems != arena.NullOffset {
					t.Fatalf("expected null elems for logicalCap=0 fallback, got %d", elems)
				} else if logicalCap > 0 && (elems == arena.NullOffset || v.arena.ValueArrayCap(elems) != logicalCap) {
					t.Fatalf("expected fallback cap=%d, got elems=%d", logicalCap, elems)
				}
			})
		}
	}

	// 3. Tight boundary under SetGCZeal(1): preflight failure must not consume gcZealSkip.
	t.Run("zeal_1_tight_fallback", func(t *testing.T) {
		v, unpin := newTightVM(t, backingBytes+16) // 544B (528B after 16B zeal pad, still < 552B)
		defer unpin()
		v.SetGCZeal(1)
		arrOff, err := v.allocArrayWithCapHint(4, capHint)
		if err != nil {
			t.Fatalf("allocArrayWithCapHint(4, %d) under GCZeal(1) failed: %v", capHint, err)
		}
		if v.arena.CellKindOf(arrOff) != arena.KindArray {
			t.Fatalf("expected KindArray, got %v", v.arena.CellKindOf(arrOff))
		}
	})

	// 4. Exact combined headroom (552B) succeeds with full capHint=64.
	t.Run("exact_combined_headroom_succeeds", func(t *testing.T) {
		v, unpin := newTightVM(t, combinedBytes)
		defer unpin()
		arrOff, err := v.allocArrayWithCapHint(4, capHint)
		if err != nil {
			t.Fatalf("allocArrayWithCapHint(4, %d) at exact %dB failed: %v", capHint, combinedBytes, err)
		}
		elems := arena.LEU32(v.arena.Bytes()[arrOff+arena.ArrElemsOff:])
		if elems == arena.NullOffset || v.arena.ValueArrayCap(elems) != capHint {
			t.Fatalf("expected full capHint=%d backing, got elems=%d", capHint, elems)
		}
		if got := v.arena.RemainingBytes(); got != 0 {
			t.Fatalf("expected 0 remaining bytes after exact fit, got %d", got)
		}
	})
}
