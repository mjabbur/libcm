package vm_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestHookAPI_StartCompiled_FreshAndResetFromBase(t *testing.T) {
	unit, err := compiler.Compile(`
		var count = (typeof count === "number" ? count : 0) + 1;
		({ count, label: "ok" });
	`, compiler.CompileOptions{Filename: "hook.js"})
	if err != nil {
		t.Fatalf("compiler.Compile: %v", err)
	}

	// 1. Fresh VMs concurrently reusing the same *compiler.CompiledUnit under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := vm.New(libcm.DefaultConfig())
			if err != nil {
				errs <- err
				return
			}
			if err := v.StartCompiled(unit); err != nil {
				errs <- err
				return
			}
			st, val, err := v.Step()
			if err != nil || st != vm.StatusDone {
				errs <- errors.New("unexpected step result")
				return
			}
			c, ok := v.ObjectGet(val, "count")
			if !ok || !c.IsInt32() || c.AsInt32() != 1 {
				errs <- errors.New("expected count == 1")
				return
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	// 2. ResetFromBase VM reuse.
	cfg := libcm.DefaultConfig()
	baseImg, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(baseImg, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	for round := 0; round < 3; round++ {
		if err := v.ResetFromBase(baseImg, cfg); err != nil {
			t.Fatalf("round %d ResetFromBase: %v", round, err)
		}
		if err := v.StartCompiled(unit); err != nil {
			t.Fatalf("round %d StartCompiled: %v", round, err)
		}
		st, val, err := v.Step()
		if err != nil || st != vm.StatusDone {
			t.Fatalf("round %d Step: st=%v err=%v", round, st, err)
		}
		c, ok := v.ObjectGet(val, "count")
		if !ok || !c.IsInt32() || c.AsInt32() != 1 {
			t.Fatalf("round %d expected count=1, got %v (ok=%v)", round, c, ok)
		}
	}

	// 3. Nil unit returns error.
	if err := v.StartCompiled(nil); err == nil {
		t.Fatal("expected error for nil unit")
	}
}

func TestHookAPI_StartCall_SyncAsyncAndHostAsync(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("fetchRemote"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}

	_, err = v.Eval(`
		globalThis.syncHook = function syncHook(a, b) {
			return this.prefix + ":" + (a + b);
		};
		globalThis.boundHook = globalThis.syncHook.bind({ prefix: "bound" }, 10);
		globalThis.asyncHook = async function asyncHook(x) {
			const r = await fetchRemote(x);
			return r * 2;
		};
		globalThis.promiseHook = function promiseHook(x) {
			return fetchRemote(x).then(r => r + 5);
		};
	`, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval setup: %v", err)
	}

	// Sync function via StartCall + Step.
	syncFn, ok := v.GetGlobal("syncHook")
	if !ok {
		t.Fatal("missing syncHook")
	}
	poSync := v.PushPinOff(syncFn.RefOffset())
	thisObj, err := v.NewObject()
	if err != nil {
		v.PopPinOff(poSync)
		t.Fatalf("NewObject: %v", err)
	}
	poThis := v.PushPinOff(thisObj.RefOffset())
	prefStr, err := v.NewString("pre")
	if err != nil {
		v.PopPinOff(poThis)
		v.PopPinOff(poSync)
		t.Fatalf("NewString: %v", err)
	}
	if err := v.ObjectSet(value.ObjectRef(v.GetPinOff(poThis)), "prefix", prefStr); err != nil {
		v.PopPinOff(poThis)
		v.PopPinOff(poSync)
		t.Fatalf("ObjectSet: %v", err)
	}
	thisObj = value.ObjectRef(v.PopPinOff(poThis))
	syncFn = value.ObjectRef(v.PopPinOff(poSync))
	if err := v.StartCall(syncFn, thisObj, value.Int32(20), value.Int32(22)); err != nil {
		t.Fatalf("StartCall(syncHook): %v", err)
	}
	st, val, err := v.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step(syncHook): st=%v err=%v", st, err)
	}
	if got := v.ToString(val); got != "pre:42" {
		t.Fatalf("syncHook got %q, want %q", got, "pre:42")
	}

	// Bound function via StartCall + Step.
	boundFn, ok := v.GetGlobal("boundHook")
	if !ok {
		t.Fatal("missing boundHook")
	}
	if err := v.StartCall(boundFn, value.Undefined(), value.Int32(7)); err != nil {
		t.Fatalf("StartCall(boundHook): %v", err)
	}
	st, val, err = v.Step()
	if err != nil || st != vm.StatusDone || v.ToString(val) != "bound:17" {
		t.Fatalf("boundHook: st=%v val=%q err=%v", st, v.ToString(val), err)
	}

	// Async function awaiting RegisterAsyncHostFunc.
	asyncFn, ok := v.GetGlobal("asyncHook")
	if !ok {
		t.Fatal("missing asyncHook")
	}
	if err := v.StartCall(asyncFn, value.Undefined(), value.Int32(21)); err != nil {
		t.Fatalf("StartCall(asyncHook): %v", err)
	}
	st, _, err = v.Step()
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("Step 1 (asyncHook): st=%v err=%v, want Idle", st, err)
	}
	calls := v.PendingHostCalls()
	if len(calls) != 1 || calls[0].Name != "fetchRemote" {
		t.Fatalf("unexpected pending calls: %+v", calls)
	}
	if err := v.ResolveHostCall(calls[0].ID, value.Int32(21)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, val, err = v.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step 2 (asyncHook): st=%v err=%v", st, err)
	}
	if !val.IsInt32() || val.AsInt32() != 42 {
		t.Fatalf("asyncHook result = %v, want 42", val)
	}

	// Sync function returning a Promise backed by RegisterAsyncHostFunc.
	promFn, ok := v.GetGlobal("promiseHook")
	if !ok {
		t.Fatal("missing promiseHook")
	}
	if err := v.StartCall(promFn, value.Undefined(), value.Int32(10)); err != nil {
		t.Fatalf("StartCall(promiseHook): %v", err)
	}
	st, _, err = v.Step()
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("Step 1 (promiseHook): st=%v err=%v, want Idle", st, err)
	}
	calls = v.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	if err := v.ResolveHostCall(calls[0].ID, value.Int32(30)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, val, err = v.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step 2 (promiseHook): st=%v err=%v", st, err)
	}
	pState, pRes, isP := v.PromiseInfo(val)
	if !isP || pState != vm.PromiseFulfilled || !pRes.IsInt32() || pRes.AsInt32() != 35 {
		t.Fatalf("promiseHook PromiseInfo: state=%v res=%v ok=%v, want Fulfilled/35", pState, pRes, isP)
	}

	// Non-callable returns TypeError RuntimeError.
	if err := v.StartCall(value.Int32(123), value.Undefined()); !errors.Is(err, libcm.ErrRuntime) {
		t.Fatalf("expected ErrRuntime for non-callable, got %v", err)
	}
}

func TestHookAPI_Call_SyncThrowPromisesAndReentrant(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("invokeCallback", func(v *vm.VM, args []value.Value) (value.Value, error) {
		return v.Call(args[0], value.Undefined(), value.Int32(9))
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	_, err = v.Eval(`
		globalThis.add = function add(a, b) { return a + b; };
		globalThis.boom = function boom() { throw new TypeError("kaboom"); };
		globalThis.resolvedP = function resolvedP(x) { return new Promise(r => Promise.resolve().then(() => r(x * 3))); };
		globalThis.rejectedP = function rejectedP() { return Promise.reject(new Error("rejected-reason")); };
		globalThis.asyncResolved = async function asyncResolved(x) { return (await Promise.resolve(x)) + 1; };
		globalThis.asyncRejected = async function asyncRejected() { throw new RangeError("async-fail"); };
		globalThis.pendingSync = function pendingSync() { return new Promise(() => {}); };
		globalThis.pendingAsync = async function pendingAsync() { return await new Promise(() => {}); };
		globalThis.callViaHost = function callViaHost() { return invokeCallback(x => x * x); };
	`, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval setup: %v", err)
	}

	// Sync call.
	fn, _ := v.GetGlobal("add")
	res, err := v.Call(fn, value.Undefined(), value.Int32(15), value.Int32(27))
	if err != nil || !res.IsInt32() || res.AsInt32() != 42 {
		t.Fatalf("Call(add): res=%v err=%v", res, err)
	}

	// Throwing call.
	fn, _ = v.GetGlobal("boom")
	_, err = v.Call(fn, value.Undefined())
	if !errors.Is(err, libcm.ErrRuntime) {
		t.Fatalf("Call(boom): expected ErrRuntime, got %v", err)
	}

	// Microtask-resolved Promise unwrapped.
	fn, _ = v.GetGlobal("resolvedP")
	res, err = v.Call(fn, value.Undefined(), value.Int32(14))
	if err != nil || !res.IsInt32() || res.AsInt32() != 42 {
		t.Fatalf("Call(resolvedP): res=%v err=%v", res, err)
	}

	// Rejected Promise returns RuntimeError.
	fn, _ = v.GetGlobal("rejectedP")
	_, err = v.Call(fn, value.Undefined())
	if !errors.Is(err, libcm.ErrRuntime) {
		t.Fatalf("Call(rejectedP): expected ErrRuntime, got %v", err)
	}

	// Async function resolved via microtasks.
	fn, _ = v.GetGlobal("asyncResolved")
	res, err = v.Call(fn, value.Undefined(), value.Int32(41))
	if err != nil || !res.IsInt32() || res.AsInt32() != 42 {
		t.Fatalf("Call(asyncResolved): res=%v err=%v", res, err)
	}

	// Async function rejected.
	fn, _ = v.GetGlobal("asyncRejected")
	_, err = v.Call(fn, value.Undefined())
	if !errors.Is(err, libcm.ErrRuntime) {
		t.Fatalf("Call(asyncRejected): expected ErrRuntime, got %v", err)
	}

	// Pending Promise (sync returning Promise) returns Promise value.
	fn, _ = v.GetGlobal("pendingSync")
	res, err = v.Call(fn, value.Undefined())
	if err != nil {
		t.Fatalf("Call(pendingSync): err=%v", err)
	}
	if st, _, ok := v.PromiseInfo(res); !ok || st != vm.PromisePending {
		t.Fatalf("Call(pendingSync): expected pending Promise, got state=%v ok=%v", st, ok)
	}

	// Pending Promise (async awaiting never-settling Promise) returns Promise value.
	fn, _ = v.GetGlobal("pendingAsync")
	res, err = v.Call(fn, value.Undefined())
	if err != nil {
		t.Fatalf("Call(pendingAsync): err=%v", err)
	}
	if st, _, ok := v.PromiseInfo(res); !ok || st != vm.PromisePending {
		t.Fatalf("Call(pendingAsync): expected pending Promise, got state=%v ok=%v", st, ok)
	}

	// Re-entrant Call from inside HostFunc.
	fn, _ = v.GetGlobal("callViaHost")
	res, err = v.Call(fn, value.Undefined())
	if err != nil || !res.IsInt32() || res.AsInt32() != 81 {
		t.Fatalf("Call(callViaHost): res=%v err=%v", res, err)
	}
}

func TestHookAPI_Call_GCRootingUnderPressure(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 512 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v.Eval(`
		globalThis.echo = function echo(a, b, c) {
			let acc = "";
			for (let i = 0; i < 40; i++) {
				acc = this.tag + ":" + a + ":" + b + ":" + c;
			}
			return acc;
		};
	`, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}

	fn, _ := v.GetGlobal("echo")
	uFn := v.PinVal(&fn)
	defer uFn()

	thisObj, err := v.NewObject()
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	uThis := v.PinVal(&thisObj)
	defer uThis()

	tag, err := v.NewString("t")
	if err != nil {
		t.Fatalf("NewString: %v", err)
	}
	if err := v.ObjectSet(thisObj, "tag", tag); err != nil {
		t.Fatalf("ObjectSet: %v", err)
	}

	for i := 0; i < 10; i++ {
		s1, err := v.NewString("alpha")
		if err != nil {
			t.Fatalf("iter %d NewString: %v", i, err)
		}
		u1 := v.PinVal(&s1)
		s2, err := v.NewString("beta")
		if err != nil {
			u1()
			t.Fatalf("iter %d NewString: %v", i, err)
		}
		u2 := v.PinVal(&s2)
		s3, err := v.NewString("gamma")
		if err != nil {
			u2()
			u1()
			t.Fatalf("iter %d NewString: %v", i, err)
		}
		u3 := v.PinVal(&s3)
		res, err := v.Call(fn, thisObj, s1, s2, s3)
		u3()
		u2()
		u1()
		if err != nil {
			t.Fatalf("iter %d Call: %v", i, err)
		}
		if got := v.ToString(res); got != "t:alpha:beta:gamma" {
			t.Fatalf("iter %d got %q, want %q", i, got, "t:alpha:beta:gamma")
		}
	}
}

func TestHookAPI_Interrupt_ConcurrentAndReset(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 100_000_000 // large enough that interrupt must fire well before fuel runs out
	baseImg, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(baseImg, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	// Verify interrupt breaks out of an uncatchable try { while (true) {} } catch {} loop.
	if err := v.Start(`try { while (true) {} } catch (e) { "caught"; }`, compiler.CompileOptions{}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	done := make(chan struct{})
	go func() {
		time.Sleep(5 * time.Millisecond)
		v.Interrupt(context.DeadlineExceeded)
		close(done)
	}()

	st, _, err := v.Step()
	<-done
	if st != vm.StatusInterrupted {
		t.Fatalf("expected StatusInterrupted, got %v (err=%v)", st, err)
	}
	if !errors.Is(err, libcm.ErrInterrupted) {
		t.Fatalf("expected errors.Is(err, ErrInterrupted), got %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected errors.Is(err, context.DeadlineExceeded), got %v", err)
	}
	if v.FuelUsed() >= cfg.FuelLimit {
		t.Fatalf("interrupt did not fire before fuel limit (used=%d limit=%d)", v.FuelUsed(), cfg.FuelLimit)
	}

	// ClearInterrupt allows subsequent execution on the same VM.
	v.ClearInterrupt()
	res, err := v.Eval(`1 + 2`, compiler.CompileOptions{})
	if err != nil || !res.IsInt32() || res.AsInt32() != 3 {
		t.Fatalf("after ClearInterrupt Eval: res=%v err=%v", res, err)
	}

	// Interrupt(nil) defaults to ErrInterrupted.
	v.Interrupt(nil)
	_, err = v.Eval(`1 + 2`, compiler.CompileOptions{})
	if !errors.Is(err, libcm.ErrInterrupted) {
		t.Fatalf("Interrupt(nil): expected ErrInterrupted, got %v", err)
	}

	// ResetFromBase clears prior interrupt state.
	if err := v.ResetFromBase(baseImg, cfg); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	res, err = v.Eval(`40 + 2`, compiler.CompileOptions{})
	if err != nil || !res.IsInt32() || res.AsInt32() != 42 {
		t.Fatalf("after ResetFromBase Eval: res=%v err=%v", res, err)
	}
}

func TestHookAPI_ObjectFreezeGlobalAndPromiseHelpers(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// IsArray.
	arr, err := v.NewArray(2)
	if err != nil {
		t.Fatalf("NewArray: %v", err)
	}
	poArr := v.PushPinOff(arr.RefOffset())
	if err := v.ArrayPush(value.ObjectRef(v.GetPinOff(poArr)), value.Int32(10)); err != nil {
		v.PopPinOff(poArr)
		t.Fatalf("ArrayPush: %v", err)
	}
	if err := v.ArrayPush(value.ObjectRef(v.GetPinOff(poArr)), value.Int32(20)); err != nil {
		v.PopPinOff(poArr)
		t.Fatalf("ArrayPush: %v", err)
	}
	obj, err := v.NewObject()
	if err != nil {
		v.PopPinOff(poArr)
		t.Fatalf("NewObject: %v", err)
	}
	poObj := v.PushPinOff(obj.RefOffset())
	if !v.IsArray(value.ObjectRef(v.GetPinOff(poArr))) {
		v.PopPinOff(poObj)
		v.PopPinOff(poArr)
		t.Fatal("IsArray(arr) = false, want true")
	}
	if v.IsArray(value.ObjectRef(v.GetPinOff(poObj))) || v.IsArray(value.Int32(1)) || v.IsArray(value.Undefined()) {
		v.PopPinOff(poObj)
		v.PopPinOff(poArr)
		t.Fatal("IsArray returned true for non-array")
	}

	// ObjectDefineProp, ObjectKeys, ObjectOwnKeys, ObjectHasOwn.
	if err := v.ObjectDefineProp(value.ObjectRef(v.GetPinOff(poObj)), "visible", value.Int32(1), true, true, true); err != nil {
		v.PopPinOff(poObj)
		v.PopPinOff(poArr)
		t.Fatalf("ObjectDefineProp visible: %v", err)
	}
	if err := v.ObjectDefineProp(value.ObjectRef(v.GetPinOff(poObj)), "locked", value.Int32(99), false, false, false); err != nil {
		v.PopPinOff(poObj)
		v.PopPinOff(poArr)
		t.Fatalf("ObjectDefineProp locked: %v", err)
	}
	obj = value.ObjectRef(v.PopPinOff(poObj))
	v.PopPinOff(poArr)
	if got := v.ObjectKeys(obj); !reflect.DeepEqual(got, []string{"visible"}) {
		t.Fatalf("ObjectKeys(obj) = %v, want [visible]", got)
	}
	if got := v.ObjectOwnKeys(obj); !reflect.DeepEqual(got, []string{"visible", "locked"}) {
		t.Fatalf("ObjectOwnKeys(obj) = %v, want [visible locked]", got)
	}
	if !v.ObjectHasOwn(obj, "visible") || !v.ObjectHasOwn(obj, "locked") {
		t.Fatal("ObjectHasOwn missing defined own properties")
	}
	if v.ObjectHasOwn(obj, "toString") || v.ObjectHasOwn(obj, "missing") {
		t.Fatal("ObjectHasOwn returned true for inherited or missing property")
	}
	if !v.ObjectHasOwn(arr, "0") || !v.ObjectHasOwn(arr, "1") || !v.ObjectHasOwn(arr, "length") || v.ObjectHasOwn(arr, "2") {
		t.Fatal("ObjectHasOwn on array failed")
	}

	// Verify non-writable/non-configurable enforcement in strict and sloppy JS.
	if err := v.SetGlobal("testObj", obj); err != nil {
		t.Fatalf("SetGlobal: %v", err)
	}
	res, err := v.Eval(`
		// Non-strict mode: assignment must not mutate (throws TypeError or silently ignored),
		// and delete returns false (or throws) without removing the property.
		try { testObj.locked = 123; } catch (_) {}
		let delRes = false;
		try { delRes = delete testObj.locked; } catch (_) { delRes = false; }
		const afterSloppy = testObj.locked;

		// Strict mode: assignment and delete throw TypeError.
		let strictWriteThrew = false;
		let strictDeleteThrew = false;
		(function() {
			"use strict";
			try { testObj.locked = 456; } catch (e) { strictWriteThrew = (e instanceof TypeError); }
			try { delete testObj.locked; } catch (e) { strictDeleteThrew = (e instanceof TypeError); }
		})();

		({ delRes, afterSloppy, strictWriteThrew, strictDeleteThrew, keys: Object.keys(testObj).join(",") });
	`, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval prop enforcement: %v", err)
	}
	if dv, _ := v.ObjectGet(res, "delRes"); !dv.IsBool() || dv.AsBool() {
		t.Fatalf("sloppy delete returned %v, want false", dv)
	}
	if av, _ := v.ObjectGet(res, "afterSloppy"); !av.IsInt32() || av.AsInt32() != 99 {
		t.Fatalf("afterSloppy = %v, want 99", av)
	}
	if sw, _ := v.ObjectGet(res, "strictWriteThrew"); !sw.IsBool() || !sw.AsBool() {
		t.Fatalf("strictWriteThrew = %v, want true", sw)
	}
	if sd, _ := v.ObjectGet(res, "strictDeleteThrew"); !sd.IsBool() || !sd.AsBool() {
		t.Fatalf("strictDeleteThrew = %v, want true", sd)
	}
	if kv, _ := v.ObjectGet(res, "keys"); v.ToString(kv) != "visible" {
		t.Fatalf("Object.keys = %q, want visible", v.ToString(kv))
	}

	// DeleteGlobal.
	if !v.DeleteGlobal("testObj") {
		t.Fatal("DeleteGlobal(testObj) = false, want true")
	}
	if v.DeleteGlobal("testObj") {
		t.Fatal("second DeleteGlobal(testObj) = true, want false")
	}
	res, err = v.Eval(`typeof testObj`, compiler.CompileOptions{})
	if err != nil || v.ToString(res) != "undefined" {
		t.Fatalf("typeof testObj after DeleteGlobal = %q (err=%v), want undefined", v.ToString(res), err)
	}

	// FreezeObject.
	fObj, err := v.NewObject()
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	poF := v.PushPinOff(fObj.RefOffset())
	if err := v.ObjectSet(value.ObjectRef(v.GetPinOff(poF)), "k", value.Int32(7)); err != nil {
		v.PopPinOff(poF)
		t.Fatalf("ObjectSet: %v", err)
	}
	fObj = value.ObjectRef(v.PopPinOff(poF))
	v.FreezeObject(fObj)
	if err := v.SetGlobal("frozenObj", fObj); err != nil {
		t.Fatalf("SetGlobal: %v", err)
	}
	res, err = v.Eval(`
		let strictThrew = false;
		(function() {
			"use strict";
			try { frozenObj.k = 8; } catch (e) { strictThrew = (e instanceof TypeError); }
		})();
		try { frozenObj.k = 9; } catch (_) {}
		Object.isFrozen(frozenObj) && strictThrew && frozenObj.k === 7;
	`, compiler.CompileOptions{})
	if err != nil || !res.IsBool() || !res.AsBool() {
		t.Fatalf("FreezeObject check failed: res=%v err=%v", res, err)
	}

	// PromiseInfo.
	pRes, err := v.Eval(`({
		pending: new Promise(() => {}),
		fulfilled: Promise.resolve("yay"),
		rejected: (() => { const p = Promise.reject("nay"); p.catch(() => {}); return p; })(),
		plain: {}
	})`, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval promises: %v", err)
	}
	pPend, _ := v.ObjectGet(pRes, "pending")
	if st, r, ok := v.PromiseInfo(pPend); !ok || st != vm.PromisePending || !r.IsUndefined() {
		t.Fatalf("PromiseInfo(pending) = (%v, %v, %v)", st, r, ok)
	}
	pFul, _ := v.ObjectGet(pRes, "fulfilled")
	if st, r, ok := v.PromiseInfo(pFul); !ok || st != vm.PromiseFulfilled || v.ToString(r) != "yay" {
		t.Fatalf("PromiseInfo(fulfilled) = (%v, %q, %v)", st, v.ToString(r), ok)
	}
	pRej, _ := v.ObjectGet(pRes, "rejected")
	if st, r, ok := v.PromiseInfo(pRej); !ok || st != vm.PromiseRejected || v.ToString(r) != "nay" {
		t.Fatalf("PromiseInfo(rejected) = (%v, %q, %v)", st, v.ToString(r), ok)
	}
	pPlain, _ := v.ObjectGet(pRes, "plain")
	if _, _, ok := v.PromiseInfo(pPlain); ok {
		t.Fatal("PromiseInfo(plain) returned ok=true, want false")
	}
}

func TestHookAPI_StartCompiled_ConcurrentESM(t *testing.T) {
	src := `
		import { base } from "./dep.mjs";
		import.meta.tag = "entry-meta";
		const loadDyn = async () => {
			const dyn = await import("./dyn.mjs");
			return dyn.extra + ":" + import.meta.tag + ":" + base;
		};
		globalThis.result = await loadDyn();
	`
	unitWithFilename, err := compiler.Compile(src, compiler.CompileOptions{
		Mode:     compiler.ModeModule,
		Filename: "dir/entry.mjs",
	})
	if err != nil {
		t.Fatalf("compiler.Compile(withFilename): %v", err)
	}

	unitWithOverride, err := compiler.Compile(src, compiler.CompileOptions{
		Mode: compiler.ModeModule,
	})
	if err != nil {
		t.Fatalf("compiler.Compile(withoutFilename): %v", err)
	}
	unitWithOverride.Filename = "alt/entry.mjs"

	resolver := func(specifier, referrer string) (string, string, error) {
		switch {
		case specifier == "./dep.mjs" && referrer == "dir/entry.mjs":
			return "dir/dep.mjs", `export const base = "dep-dir";`, nil
		case specifier == "./dyn.mjs" && referrer == "dir/entry.mjs":
			return "dir/dyn.mjs", `export const extra = "dyn-dir";`, nil
		case specifier == "./dep.mjs" && referrer == "alt/entry.mjs":
			return "alt/dep.mjs", `export const base = "dep-alt";`, nil
		case specifier == "./dyn.mjs" && referrer == "alt/entry.mjs":
			return "alt/dyn.mjs", `export const extra = "dyn-alt";`, nil
		default:
			return "", "", fmt.Errorf("unexpected resolve: %q from %q", specifier, referrer)
		}
	}

	runCase := func(name string, unit *compiler.CompiledUnit, want string) {
		t.Helper()
		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cfg := libcm.DefaultConfig()
				cfg.ModuleResolver = resolver
				v, err := vm.New(cfg)
				if err != nil {
					errs <- err
					return
				}
				if err := v.StartCompiled(unit); err != nil {
					errs <- err
					return
				}
				st, _, err := v.Step()
				if err != nil || st != vm.StatusDone {
					errs <- fmt.Errorf("%s: step failed: st=%v err=%v", name, st, err)
					return
				}
				gotVal, ok := v.GetGlobal("result")
				if !ok || v.ToString(gotVal) != want {
					errs <- fmt.Errorf("%s: got %q (ok=%v), want %q", name, v.ToString(gotVal), ok, want)
					return
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}

	runCase("withFilename", unitWithFilename, "dyn-dir:entry-meta:dep-dir")
	runCase("withOverride", unitWithOverride, "dyn-alt:entry-meta:dep-alt")
	if unitWithOverride.Main.ModuleID != "" {
		t.Fatalf("shared CompiledUnit.Main.ModuleID mutated to %q, want empty", unitWithOverride.Main.ModuleID)
	}
}

func TestHookAPI_StartCall_BoundChainAndBudgets(t *testing.T) {
	t.Run("nested_bound_order_and_this", func(t *testing.T) {
		v, err := vm.New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("vm.New: %v", err)
		}
		fn, err := v.Eval(`
			function target(a, b, c, d, e) {
				return [this.tag, a, b, c, d, e].join(":");
			}
			target.bind({ tag: "inner" }, 1, 2).bind({ tag: "mid" }, 3).bind({ tag: "outer" }, 4);
		`, compiler.CompileOptions{})
		if err != nil {
			t.Fatalf("Eval: %v", err)
		}
		if err := v.StartCall(fn, value.Undefined(), value.Int32(5)); err != nil {
			t.Fatalf("StartCall: %v", err)
		}
		st, val, err := v.Step()
		if err != nil || st != vm.StatusDone {
			t.Fatalf("Step failed: st=%v err=%v", st, err)
		}
		if got := v.ToString(val); got != "inner:1:2:3:4:5" {
			t.Fatalf("got %q, want %q", got, "inner:1:2:3:4:5")
		}
	})

	t.Run("bound_depth_limit", func(t *testing.T) {
		cfg := libcm.DefaultConfig()
		cfg.MaxCallDepth = 8
		v, err := vm.New(cfg)
		if err != nil {
			t.Fatalf("vm.New: %v", err)
		}
		fn, err := v.Eval(`
			let f = () => 1;
			for (let i = 0; i < 9; i++) {
				f = f.bind(null, i);
			}
			f;
		`, compiler.CompileOptions{})
		if err != nil {
			t.Fatalf("Eval: %v", err)
		}
		err = v.StartCall(fn, value.Undefined())
		if err == nil || !strings.Contains(err.Error(), "Maximum call stack size exceeded") {
			t.Fatalf("StartCall err = %v, want Maximum call stack size exceeded", err)
		}
	})

	t.Run("bound_arg_budget", func(t *testing.T) {
		v, err := vm.New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("vm.New: %v", err)
		}
		fn, err := v.Eval(`
			const chunk = new Array(1024).fill(1);
			let f = () => 1;
			for (let i = 0; i < 65; i++) {
				f = Function.prototype.bind.apply(f, [null].concat(chunk));
			}
			f;
		`, compiler.CompileOptions{})
		if err != nil {
			t.Fatalf("Eval: %v", err)
		}
		err = v.StartCall(fn, value.Undefined())
		if err == nil || !strings.Contains(err.Error(), "Too many arguments") {
			t.Fatalf("StartCall err = %v, want Too many arguments", err)
		}
	})
}

func TestHookAPI_ObjectKeysLimited(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if keys, exceeded := v.ObjectKeysLimited(value.Int32(1), 5); keys != nil || exceeded {
		t.Fatalf("non-object = (%v, %v), want (nil, false)", keys, exceeded)
	}

	obj, err := v.NewObject()
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	poObj := v.PushPinOff(obj.RefOffset())
	if keys, exceeded := v.ObjectKeysLimited(value.ObjectRef(v.GetPinOff(poObj)), 0); len(keys) != 0 || exceeded {
		v.PopPinOff(poObj)
		t.Fatalf("empty obj limit 0 = (%v, %v), want ([], false)", keys, exceeded)
	}
	for _, k := range []string{"a", "b", "c", "d"} {
		if err := v.ObjectSet(value.ObjectRef(v.GetPinOff(poObj)), k, value.Int32(1)); err != nil {
			v.PopPinOff(poObj)
			t.Fatalf("ObjectSet(%s): %v", k, err)
		}
	}
	if err := v.ObjectDefineProp(value.ObjectRef(v.GetPinOff(poObj)), "hidden", value.Int32(9), false, false, false); err != nil {
		v.PopPinOff(poObj)
		t.Fatalf("ObjectDefineProp: %v", err)
	}
	obj = value.ObjectRef(v.PopPinOff(poObj))

	if keys, exceeded := v.ObjectKeysLimited(obj, 4); exceeded || !reflect.DeepEqual(keys, []string{"a", "b", "c", "d"}) {
		t.Fatalf("limit 4 = (%v, %v), want ([a b c d], false)", keys, exceeded)
	}
	if keys, exceeded := v.ObjectKeysLimited(obj, 2); !exceeded || len(keys) != 3 || !reflect.DeepEqual(keys, []string{"a", "b", "c"}) {
		t.Fatalf("limit 2 = (%v, %v), want ([a b c], true)", keys, exceeded)
	}
	if keys, exceeded := v.ObjectKeysLimited(obj, -1); !exceeded || len(keys) != 1 {
		t.Fatalf("limit -1 = (%v, %v), want (len 1, true)", keys, exceeded)
	}

	arr, err := v.Eval(`[10, 20, 30, 40, 50]`, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval array: %v", err)
	}
	if keys, exceeded := v.ObjectKeysLimited(arr, 5); exceeded || !reflect.DeepEqual(keys, []string{"0", "1", "2", "3", "4"}) {
		t.Fatalf("array limit 5 = (%v, %v), want ([0 1 2 3 4], false)", keys, exceeded)
	}
	if keys, exceeded := v.ObjectKeysLimited(arr, 2); !exceeded || len(keys) != 3 || !reflect.DeepEqual(keys, []string{"0", "1", "2"}) {
		t.Fatalf("array limit 2 = (%v, %v), want ([0 1 2], true)", keys, exceeded)
	}

	objWithInternal, err := v.NewObject()
	if err != nil {
		t.Fatalf("NewObject: %v", err)
	}
	poInt := v.PushPinOff(objWithInternal.RefOffset())
	for _, k := range []string{"\x00slot0", "\x00slot1", "x", "y", "z"} {
		if err := v.ObjectSet(value.ObjectRef(v.GetPinOff(poInt)), k, value.Int32(1)); err != nil {
			v.PopPinOff(poInt)
			t.Fatalf("ObjectSet(%q): %v", k, err)
		}
	}
	objWithInternal = value.ObjectRef(v.PopPinOff(poInt))
	if keys, exceeded := v.ObjectKeysLimited(objWithInternal, 1); !exceeded || !reflect.DeepEqual(keys, []string{"x", "y"}) {
		t.Fatalf("internal keys limit 1 = (%v, %v), want ([x y], true)", keys, exceeded)
	}
}
