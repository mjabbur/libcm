package vm

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func TestWave3A_LiteralPresize_NestedAndConditionalAndFuelDeterminism(t *testing.T) {
	const src = `(() => {
		let sum = 0;
		for (let i = 0; i < 30; i++) {
			const obj = {
				id: i,
				name: "n" + i,
				inner: {
					a: i + 1,
					b: i + 2,
					c: i + 3,
					d: i + 4,
					deep: { p: 1, q: 2, r: 3, s: 4 }
				},
				kind: "item",
				active: (i & 1) === 0,
				weight: (i % 5) + 1,
				tag: "v1"
			};
			if ((i & 3) === 0) {
				obj.extra = i * 2;
			}
			sum += obj.id + obj.inner.a + obj.inner.d + obj.inner.deep.s + obj.weight + (obj.extra || 0);
		}
		return sum;
	})()`

	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	// Warm compile/register cache first, then compare cold predictor vs warm predictor execution fuel.
	v1, err := New(cfg)
	if err != nil {
		t.Fatalf("New v1: %v", err)
	}
	if _, err := v1.Eval(src, opts); err != nil {
		t.Fatalf("Eval warmup: %v", err)
	}

	// Cold predictor + cold propIC run (with registered unit already cached).
	v1.bumpGCEpoch()
	v1.resetHotPredictors()
	v1.ResetFuel(cfg.FuelLimit)
	v1.stepCount = 0
	res1, err := v1.Eval(src, opts)
	if err != nil {
		t.Fatalf("Eval v1 cold: %v", err)
	}
	fuelCold := v1.FuelUsed()
	stepsCold := v1.stepCount

	// Verify predictor learned >= 4 properties for the nested literals (unless GC zeal=1
	// forces a GC on every single allocation, resetting openLit mid-literal).
	if defaultGCZeal != 1 {
		learned := 0
		for _, p := range v1.hot.litPredict {
			if p.count >= 4 {
				learned++
			}
		}
		if learned < 3 {
			t.Fatalf("expected at least 3 learned literal sites (outer, inner, deep), got %d", learned)
		}
	}

	// Warm predictor + warm propIC run on same VM: fuel and steps must be 100% identical!
	v1.ResetFuel(cfg.FuelLimit)
	v1.stepCount = 0
	res2, err := v1.Eval(src, opts)
	if err != nil {
		t.Fatalf("Eval v1 warm: %v", err)
	}
	if res2 != res1 {
		t.Fatalf("warm result %v != cold result %v", res2, res1)
	}
	if v1.FuelUsed() != fuelCold {
		t.Fatalf("fuel determinism mismatch: warm=%d cold=%d", v1.FuelUsed(), fuelCold)
	}
	if v1.stepCount != stepsCold {
		t.Fatalf("stepCount determinism mismatch: warm=%d cold=%d", v1.stepCount, stepsCold)
	}

	// ResetFromBase isolation: must clear litPredict & openLit and produce identical result.
	img, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v2, err := NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	resBase1, err := v2.Eval(src, opts)
	if err != nil {
		t.Fatalf("Eval v2: %v", err)
	}
	if resBase1 != res1 {
		t.Fatalf("base run mismatch: res=%v (want %v)", resBase1, res1)
	}
	if err := v2.ResetFromBase(img, cfg); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	for i, p := range v2.hot.litPredict {
		if p.count != 0 || p.protoKey != 0 || p.pc != 0 {
			t.Fatalf("litPredict[%d] not cleared by ResetFromBase: %+v", i, p)
		}
	}
	if v2.hot.openLitTop != 0 {
		t.Fatalf("openLitTop=%d not cleared by ResetFromBase", v2.hot.openLitTop)
	}
	// Run a completely different script after ResetFromBase.
	otherRes, err := v2.Eval(`(() => { const o = { x: 1, y: 2 }; return o.x + o.y; })()`, opts)
	if err != nil || !otherRes.IsInt32() || otherRes.AsInt32() != 3 {
		t.Fatalf("post-reset Eval = (%v, %v), want 3", otherRes, err)
	}
}

func TestWave3A_LiteralPresize_ThrowingInitUnderTightMemory(t *testing.T) {
	// First run builds a 32-key literal so predictor learns count=32 (cap=64 -> 1048B propTable).
	// Second run under tight memory throws during the 1st property value evaluation.
	// Pre-sizing headroom guard must avoid premature OOM before the JS throw fires.
	const src = `function make(shouldThrow) {
		return {
			k01: shouldThrow ? (() => { throw new Error("boom"); })() : 1,
			k02: 2, k03: 3, k04: 4, k05: 5, k06: 6, k07: 7, k08: 8,
			k09: 9, k10: 10, k11: 11, k12: 12, k13: 13, k14: 14, k15: 15, k16: 16,
			k17: 17, k18: 18, k19: 19, k20: 20, k21: 21, k22: 22, k23: 23, k24: 24,
			k25: 25, k26: 26, k27: 27, k28: 28, k29: 29, k30: 30, k31: 31, k32: 32
		};
	}
	make(false).k32;`

	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 20_000_000
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	res, err := v.Eval(src, opts)
	if err != nil || !res.IsInt32() || res.AsInt32() != 32 {
		t.Fatalf("warmup Eval = (%v, %v), want 32", res, err)
	}

	// Tighten arena limit to just above current usage + small headroom (< 1048 + 1024)
	// so pre-sizing backs off to allocObject while the JS throw still executes cleanly.
	v.collectGC()
	tightLimit := v.arena.UsedBytes() + 1800
	if err := v.arena.SetLimit(tightLimit); err != nil {
		t.Fatalf("SetLimit(%d): %v", tightLimit, err)
	}
	res2, err := v.Eval(`(() => { try { make(true); return "no-throw"; } catch (e) { return e.message; } })()`, opts)
	if err != nil {
		t.Fatalf("expected JS throw caught cleanly without premature OOM, got err: %v", err)
	}
	if !res2.IsString() || v.arena.StringBytes(res2.RefOffset()) == nil || string(v.arena.StringBytes(res2.RefOffset())) != "boom" {
		t.Fatalf("expected 'boom', got %v", res2)
	}
}

func TestWave3A_TryDefineLiteralData_BitIdenticalAndDuplicateKeys(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 20_000_000
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	// Duplicate keys + descriptor/order check across cold & warm iterations.
	const src = `(() => {
		let out = "";
		for (let i = 0; i < 6; i++) {
			const o = { a: 1, b: 2, c: 3, d: 4, a: 10 + i, e: 5 };
			const keys = Object.keys(o).join(",");
			const desc = Object.getOwnPropertyDescriptor(o, "a");
			if (!desc.writable || !desc.enumerable || !desc.configurable) {
				throw new Error("bad desc");
			}
			out = keys + ":" + o.a + ":" + o.e;
		}
		return out;
	})()`
	res, err := v.Eval(src, opts)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if got := string(v.arena.StringBytes(res.RefOffset())); got != "a,b,c,d,e:15:5" {
		t.Fatalf("got %q, want %q", got, "a,b,c,d,e:15:5")
	}

	// Direct arena parity check: TryDefineLiteralData vs ObjectDefinePropIfConfigurable.
	a1, err := arena.New(1 << 20)
	if err != nil {
		t.Fatalf("arena.New a1: %v", err)
	}
	a2, err := arena.New(1 << 20)
	if err != nil {
		t.Fatalf("arena.New a2: %v", err)
	}
	keys := []string{"id", "name", "kind", "region", "active", "count", "weight", "tag"}
	o1, _ := a1.AllocObjectWithPropCap(arena.NullOffset, arena.PropTableCapForCount(uint32(len(keys))))
	o2, _ := a2.AllocObjectWithPropCap(arena.NullOffset, arena.PropTableCapForCount(uint32(len(keys))))
	for i, k := range keys {
		k1, _ := a1.InternString(k)
		k2, _ := a2.InternString(k)
		val := value.Int32(int32(i + 100))
		if !a1.TryDefineLiteralData(o1, k1, val) {
			t.Fatalf("TryDefineLiteralData failed for key %q", k)
		}
		ok, err := a2.ObjectDefinePropIfConfigurable(o2, k2, val, arena.PropFlagDefault)
		if err != nil || !ok {
			t.Fatalf("ObjectDefinePropIfConfigurable failed for key %q: ok=%v err=%v", k, ok, err)
		}
	}
	for i, k := range keys {
		k1, _ := a1.InternString(k)
		k2, _ := a2.InternString(k)
		v1, fl1, s1, ok1 := a1.ObjectGetEntryWithSlot(o1, k1)
		v2, fl2, s2, ok2 := a2.ObjectGetEntryWithSlot(o2, k2)
		if !ok1 || !ok2 || v1 != v2 || fl1 != fl2 || s1 != s2 || v1.AsInt32() != int32(i+100) {
			t.Fatalf("parity mismatch for %q: (%v,%d,%d,%v) vs (%v,%d,%d,%v)", k, v1, fl1, s1, ok1, v2, fl2, s2, ok2)
		}
	}
	// Duplicate key must return false without mutating.
	kDup, _ := a1.InternString("id")
	if a1.TryDefineLiteralData(o1, kDup, value.Int32(999)) {
		t.Fatalf("TryDefineLiteralData must return false on duplicate key")
	}
	if got, _ := a1.ObjectGet(o1, kDup); got.AsInt32() != 100 {
		t.Fatalf("TryDefineLiteralData mutated duplicate key: got %v, want 100", got)
	}
}

func TestWave3A_OpDefineProp_InsufficientFuel(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 10_000
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	// Warm up script once to learn predictor, then re-run with tiny fuel to hit ErrOutOfFuel cleanly.
	const src = `(() => { let o; for (let i = 0; i < 10; i++) { o = { a: 1, b: 2, c: 3, d: 4, e: 5 }; } return o.e; })()`
	if _, err := v.Eval(src, opts); err != nil {
		t.Fatalf("warmup: %v", err)
	}
	v.ResetFuel(40)
	_, err = v.Eval(src, opts)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel, got %v", err)
	}
}

func TestWave3A_PropIC_SafetyEdgeCases(t *testing.T) {
	const src = `(() => {
		"use strict";
		function readX(o) { return o.x; }
		function writeX(o, v) { o.x = v; return o.x; }

		// 1. Warm monomorphic IC on ordinary objects.
		const a = { x: 10, y: 20, z: 30, w: 40 };
		let sum = 0;
		for (let i = 0; i < 10; i++) {
			sum += readX(a);
			writeX(a, i);
		}
		if (readX(a) !== 9) throw new Error("warm write failed");

		// 2. Polymorphic shapes & capacities at same PCs.
		const b = { k1: 1, k2: 2, k3: 3, k4: 4, k5: 5, k6: 6, k7: 7, x: 77 };
		const c = { x: 88 };
		if (readX(b) !== 77 || readX(c) !== 88) throw new Error("poly read failed");
		writeX(b, 177);
		writeX(c, 188);
		if (b.x !== 177 || c.x !== 188) throw new Error("poly write failed");

		// 3. Delete + backward shift + prototype lookup via Object.setPrototypeOf.
		const delObj = { k0: 0, k1: 1, k2: 2, k3: 3, k4: 4, k5: 5, x: 42, k6: 6 };
		if (readX(delObj) !== 42) throw new Error("pre-delete read failed");
		delete delObj.k0;
		delete delObj.k1;
		delete delObj.x;
		if (readX(delObj) !== undefined) throw new Error("post-delete read must be undefined");
		Object.setPrototypeOf(delObj, { x: 555 });
		if (readX(delObj) !== 555) throw new Error("setPrototypeOf read failed");

		// 4. Re-insert as accessor at same PCs (getter & setter must run!).
		let accBacking = 100;
		let gets = 0, sets = 0;
		const accObj = { x: 1, y: 2, z: 3, w: 4 };
		if (readX(accObj) !== 1) throw new Error("pre-acc read failed");
		writeX(accObj, 2);
		Object.defineProperty(accObj, "x", {
			get() { gets++; return accBacking; },
			set(v) { sets++; accBacking = v * 10; },
			configurable: true,
			enumerable: true
		});
		if (readX(accObj) !== 100 || gets !== 1) throw new Error("accessor get missed");
		writeX(accObj, 7);
		if (accBacking !== 70 || sets !== 1) throw new Error("accessor set missed");

		// 5. Non-writable property at same OpSetProp PC (strict mode must throw TypeError).
		const nw = { x: 5, y: 6 };
		writeX(nw, 6);
		Object.defineProperty(nw, "x", { writable: false });
		let nwThrew = false;
		try { writeX(nw, 99); } catch (e) { nwThrew = e instanceof TypeError; }
		if (!nwThrew || nw.x !== 6) throw new Error("non-writable write should throw");

		// 6. Object.freeze at same OpSetProp PC.
		const frz = { x: 11, y: 12 };
		writeX(frz, 12);
		Object.freeze(frz);
		let frzThrew = false;
		try { writeX(frz, 22); } catch (e) { frzThrew = e instanceof TypeError; }
		if (!frzThrew || frz.x !== 12) throw new Error("frozen write should throw");

		// 7. Proxy at same OpGetProp & OpSetProp PCs.
		let pGets = 0, pSets = 0;
		const p = new Proxy({ x: 33 }, {
			get(t, k) { pGets++; return t[k] + 1; },
			set(t, k, v) { pSets++; t[k] = v + 1; return true; }
		});
		if (readX(p) !== 34 || pGets !== 1) throw new Error("proxy get missed");
		writeX(p, 50);
		if (pSets !== 1 || p.x !== 52) throw new Error("proxy set missed");

		return "ok";
	})()`

	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if got := string(v.arena.StringBytes(res.RefOffset())); got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave3A_PropIC_BaseImageWriteBarrierAndGC(t *testing.T) {
	// Mutating a property on an object living in the sealed base image (< baseEnd)
	// via OpSetProp IC hit MUST dirty the card table so newly-assigned dynamic
	// references survive GC!
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	img, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	if v.arena.BaseEnd() == 0 {
		t.Fatalf("expected non-zero BaseEnd for BaseImage VM")
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	// Math is a base-image KindObject (< baseEnd). Set a custom writable property on Math,
	// warm up the OpSetProp IC on Math.holder, assign a freshly allocated dynamic object,
	// trigger GC, and verify the dynamic object survived intact.
	const setupSrc = `
		Math.holder = { v: 0 };
		function setHolder(val) { Math.holder = val; }
		function getHolder() { return Math.holder; }
		for (let i = 0; i < 8; i++) {
			setHolder({ v: i, s: "dyn-" + i });
		}
		setHolder({ v: 999, s: "survivor" });
		getHolder().v;
	`
	res, err := v.Eval(setupSrc, opts)
	if err != nil || !res.IsInt32() || res.AsInt32() != 999 {
		t.Fatalf("setup Eval = (%v, %v), want 999", res, err)
	}

	// Force multiple GCs and allocate garbage to overwrite dead dynamic space.
	v.collectGC()
	v.collectGC()
	res2, err := v.Eval(`(() => {
		const trash = [];
		for (let i = 0; i < 200; i++) trash.push({ a: i, b: i + 1, c: i + 2, d: i + 3 });
		return Math.holder.s + ":" + Math.holder.v;
	})()`, opts)
	if err != nil {
		t.Fatalf("post-GC Eval: %v", err)
	}
	if got := string(v.arena.StringBytes(res2.RefOffset())); got != "survivor:999" {
		t.Fatalf("base-image card barrier failed: got %q, want survivor:999", got)
	}
}

func TestWave3A_PropIC_SnapshotSaveRestoreMidLoop(t *testing.T) {
	const src = `
		let total = 0;
		for (let i = 0; i < 6; i++) {
			const o = { a: i, b: i * 2, c: i * 3, d: i * 4, e: i * 5 };
			o.a = o.a + o.b;
			if (i === 3) {
				const extra = await ping(o.a);
				o.a = o.a + extra;
			}
			total += o.a + o.e;
		}
		return total;
	`
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	opts := compiler.CompileOptions{Mode: compiler.ModeAsyncFunction}

	v1, err := New(cfg)
	if err != nil {
		t.Fatalf("New v1: %v", err)
	}
	if err := v1.RegisterAsyncHostFunc("ping"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}
	if err := v1.Start(src, opts); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st1, _, err := v1.Step()
	if err != nil {
		t.Fatalf("Step 1: %v", err)
	}
	if st1 != StatusIdle {
		t.Fatalf("status=%v, want StatusIdle", st1)
	}
	calls := v1.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("pending calls=%d, want 1", len(calls))
	}
	callID := calls[0].ID

	snap, err := v1.ExportIdleState()
	if err != nil {
		t.Fatalf("ExportIdleState: %v", err)
	}

	v2, err := New(cfg)
	if err != nil {
		t.Fatalf("New v2: %v", err)
	}
	if err := v2.RegisterAsyncHostFunc("ping"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc v2: %v", err)
	}
	if err := v2.RestoreIdleState(snap, src, &opts); err != nil {
		t.Fatalf("RestoreIdleState: %v", err)
	}
	if err := v2.ResolveHostCall(callID, value.Int32(100)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st2, res, err := v2.Step()
	if err != nil {
		t.Fatalf("Step 2: %v", err)
	}
	if st2 != StatusDone {
		t.Fatalf("status=%v, want StatusDone", st2)
	}
	// sum_{i=0..5} (3*i + 5*i) + 100 = 8*15 + 100 = 220
	if !res.IsInt32() || res.AsInt32() != 220 {
		t.Fatalf("restored result = %v, want 220", res)
	}
}

func TestWave3A_ConcurrentSharedCompiledUnit_RaceSafe(t *testing.T) {
	const src = `(() => {
		let acc = 0;
		for (let i = 0; i < 40; i++) {
			const obj = { id: i, a: i + 1, b: i + 2, c: i + 3, d: i + 4, e: i + 5 };
			obj.a += obj.b;
			obj.c = obj.d + obj.e;
			acc += obj.id + obj.a + obj.c;
		}
		return acc;
	})()`

	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	img, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			v, err := NewFromBase(img, cfg)
			if err != nil {
				errs <- fmt.Errorf("worker %d NewFromBase: %w", id, err)
				return
			}
			for iter := 0; iter < 5; iter++ {
				if err := v.ResetFromBase(img, cfg); err != nil {
					errs <- fmt.Errorf("worker %d ResetFromBase: %w", id, err)
					return
				}
				if err := v.StartCompiled(unit); err != nil {
					errs <- fmt.Errorf("worker %d StartCompiled: %w", id, err)
					return
				}
				st, res, err := v.Step()
				if err != nil || st != StatusDone {
					errs <- fmt.Errorf("worker %d Step: st=%v err=%w", id, st, err)
					return
				}
				if !res.IsInt32() || res.AsInt32() != 4380 {
					errs <- fmt.Errorf("worker %d iter %d: got %v, want 4380", id, iter, res)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
