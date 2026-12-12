package vm_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func newTightVM(t *testing.T, headroom uint32) *vm.VM {
	t.Helper()
	baseCfg := libcm.DefaultConfig()
	v0, err := vm.New(baseCfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	used := v0.Arena().UsedBytes()
	if err := v0.Arena().SetLimit((used + headroom) &^ 7); err != nil {
		t.Fatalf("SetLimit: %v", err)
	}
	return v0
}

func TestAudit_P0_AsyncGenRunningDelegatedIterGC(t *testing.T) {
	// P0 #1: Anonymous async generator running across await + GC compaction must keep
	// sf.DelegatedIter (genObj + slotAsyncGenQueue) rooted and remapped while SuspendRunning.
	v := newTightVM(t, 28*1024)
	if err := v.RegisterAsyncHostFunc("waitHost"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}

	const src = `
		async function* gen() {
			// Allocate garbage before/after await to trigger safepoint GC compaction while SuspendRunning.
			for (let i = 0; i < 120; i++) {
				let tmp = { idx: i, s: "pad-" + i };
			}
			const x = await waitHost(10);
			for (let i = 0; i < 120; i++) {
				let tmp = [i, "more-" + i];
			}
			yield x + 1;
			return x + 2;
		}
		const r1 = await (async function*() {
			const p = waitHost(5);
			// Stress GC while anonymous async generator is SuspendRunning before/at await.
			for (let i = 0; i < 120; i++) {
				let g = { k: i, v: "alloc-" + i };
			}
			const v = await p;
			return v + 100;
		})().next();

		const it = gen();
		const a = it.next();
		const b = it.next(); // queued in slotAsyncGenQueue while a is running/awaiting
		const ra = await a;
		const rb = await b;
		return JSON.stringify({ r1: r1.value, a: ra.value, b: rb.value, bDone: rb.done });
	`
	st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	for st == vm.StatusIdle {
		calls := v.PendingHostCalls()
		for _, c := range calls {
			if err := v.ResolveHostCall(c.ID, c.Args[0]); err != nil {
				t.Fatalf("ResolveHostCall: %v", err)
			}
		}
		st, res, err = v.Step()
		if err != nil {
			t.Fatalf("Step: %v", err)
		}
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %v", st)
	}
	if !res.IsString() {
		t.Fatalf("expected string result, got tag=%v", res.Tag())
	}
	got := v.Arena().ReadString(res.RefOffset())
	want := `{"r1":105,"a":11,"b":12,"bDone":true}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestAudit_P0_PromiseCombinatorFirstItemGC(t *testing.T) {
	// P0 #2: Promise.all / Promise.allSettled / Promise.any when i==0 triggers GC inside
	// promiseResolveValue must not leave comb.resultsArrOff stale.
	v := newTightVM(t, 24*1024)
	const src = `
		let out = [];
		for (let round = 0; round < 30; round++) {
			// Fill heap with dead objects so promiseResolveValue on item 0 triggers GC.
			let junk = [];
			for (let j = 0; j < 40; j++) junk.push({ r: round, j: j, s: "garbage-" + j });
			junk = null;
			const a = await Promise.all([1 + round, 2 + round, 3 + round]);
			const b = await Promise.allSettled([round, Promise.reject("e" + round)]);
			const c = await Promise.any([Promise.reject("x"), 99 + round]);
			out.push(a[0] + a[1] + a[2] + (b[1].status === "rejected" ? 1 : 0) + c);
		}
		return out[out.length - 1];
	`
	st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %v", st)
	}
	// round = 29: (30+31+32) + 1 + (99+29) = 93 + 1 + 128 = 222
	if !res.IsInt32() || res.AsInt32() != 222 {
		t.Fatalf("expected 222, got %v", res)
	}
}

func TestAudit_P0_NewTargetAcrossInitFrameGC(t *testing.T) {
	// P0 #3: new Derived(...rest) with captured locals + tight arena forcing GC inside initFrame
	// must keep frame.newTarget pinned and remapped.
	v := newTightVM(t, 24*1024)
	const src = `(() => {
		class Base {
			baseMethod() { return 10; }
		}
		class Derived extends Base {
			constructor(a, b, ...rest) {
				let captured = a + b + rest.length;
				const fn = () => captured;
				super();
				this.sum = fn();
			}
			derivedMethod() { return this.sum; }
		}
		let last = null;
		for (let i = 0; i < 200; i++) {
			// Churn heap before constructing Derived with rest args + captured local BoxCell.
			let pad = { i, s: "pad-" + i };
			last = new Derived(i, 1, 2, 3, 4);
		}
		return (last instanceof Derived) + ":" + (last instanceof Base) + ":" + last.baseMethod() + ":" + last.derivedMethod();
	})()`
	res, err := v.Eval(src, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if !res.IsString() {
		t.Fatalf("expected string, got %v", res)
	}
	got := v.Arena().ReadString(res.RefOffset())
	want := "true:true:10:203"
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestAudit_P0_URLParamsOwnerAndGetterGC(t *testing.T) {
	// P0 #4 & #5: setURLParamsPairs pins ownerVal across allocString, and URLSearchParams
	// object constructor copies keys before invoking getters that trigger GC.
	v := newTightVM(t, 24*1024)
	const src = `(() => {
		const u = new URL("https://example.com/path?a=1");
		for (let i = 0; i < 120; i++) {
			u.searchParams.set("k", "val-" + i + "-padding-string-to-trigger-gc");
		}

		const srcObj = {
			get first() {
				let arr = [];
				for (let i = 0; i < 80; i++) arr.push({ i, s: "gc-churn-" + i });
				return "v1";
			},
			get second() {
				let arr = [];
				for (let i = 0; i < 80; i++) arr.push({ i, s: "gc-churn-2-" + i });
				return "v2";
			},
			third: "v3",
		};
		const sp = new URLSearchParams(srcObj);
		return u.href + "|" + sp.toString();
	})()`
	res, err := v.Eval(src, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if !res.IsString() {
		t.Fatalf("expected string, got %v", res)
	}
	got := v.Arena().ReadString(res.RefOffset())
	want := "https://example.com/path?a=1&k=val-119-padding-string-to-trigger-gc|first=v1&second=v2&third=v3"
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestAudit_P1_TypedArraySetAndDataViewOverflow(t *testing.T) {
	// P1 #7 & #8: Large finite offsets/lengths must throw RangeError without overflow/panic.
	got := evalA2Script(t, `(() => {
		const ta = new Uint8Array(8);
		let r1 = "", r2 = "", r3 = "", r4 = "";
		try { ta.set([1, 2], 1e19); } catch (e) { r1 = e.name; }
		try { ta.set(new Uint8Array(2), 1e19); } catch (e) { r2 = e.name; }
		const ab = new ArrayBuffer(8);
		try { new DataView(ab, 0, 1e25); } catch (e) { r3 = e.name; }
		try { new DataView(ab, 1e25, 1); } catch (e) { r4 = e.name; }
		return [r1, r2, r3, r4].join(",");
	})()`)
	if got != "RangeError,RangeError,RangeError,RangeError" {
		t.Fatalf("got %q, want all RangeError", got)
	}
}

func TestAudit_P2_BigIntAsUintNIntNAndFuel(t *testing.T) {
	// P2 #10: NaN -> 0n, large bits fast path vs RangeError, arena-clamped bits, fuel charging.
	got := evalA2Script(t, `(() => {
		const a = BigInt.asUintN(NaN, 10n);
		const b = BigInt.asIntN(NaN, -10n);
		const c = BigInt.asUintN(1e12, 42n);
		const d = BigInt.asIntN(1e12, -42n);
		let r1 = "", r2 = "";
		try { BigInt.asUintN(1e20, 1n); } catch (e) { r1 = e.name; }
		try { BigInt.asIntN(-1, 1n); } catch (e) { r2 = e.name; }
		return [a.toString(), b.toString(), c.toString(), d.toString(), r1, r2].join(",");
	})()`)
	if got != "0,0,42,-42,RangeError,RangeError" {
		t.Fatalf("got %q, want 0,0,42,-42,RangeError,RangeError", got)
	}

	// BigInt.asUintN(1e12, -1n) exceeds arena-clamped maxBigIntBits -> ErrOutOfMemory.
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v.Eval(`BigInt.asUintN(1e12, -1n)`, compiler.CompileOptions{})
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory, got %v", err)
	}

	// Huge BigInt allocation charges proportional fuel.
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 200
	vFuel, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = vFuel.Eval(`1n << 200000n`, compiler.CompileOptions{})
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on huge BigInt shift, got %v", err)
	}
}

func TestAudit_P2_StructuredCloneFuel(t *testing.T) {
	// P2 #11: structuredClone charges fuel in sparse array / seenLookup traversal loops.
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 500
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v.Eval(`
		const sparse = [];
		sparse[100000] = 1;
		structuredClone(sparse);
	`, compiler.CompileOptions{})
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on sparse structuredClone, got %v", err)
	}
	// Suppress unused import lint if value isn't referenced directly.
	_ = value.Undefined()
}
