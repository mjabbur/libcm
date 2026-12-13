package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func runWave6AScript(t *testing.T, src string) string {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	return v.ToString(res)
}

func TestWave6A_ImmutableArrayBufferAPIsAndGuards(t *testing.T) {
	got := runWave6AScript(t, `
		const ab = new ArrayBuffer(4);
		const u8 = new Uint8Array(ab);
		u8.set([10, 20, 30, 40]);

		// Descriptor checks for ArrayBuffer.prototype.immutable
		const immDesc = Object.getOwnPropertyDescriptor(ArrayBuffer.prototype, "immutable");
		if (typeof immDesc.get !== "function" || immDesc.set !== undefined || immDesc.enumerable !== false || immDesc.configurable !== true) {
			throw new Error("bad immutable prop desc");
		}
		if (ab.immutable !== false) throw new Error("mutable buffer should report immutable=false");

		let nonABErr = "";
		try { immDesc.get.call({}); } catch (e) { nonABErr = e.name; }
		if (nonABErr !== "TypeError") throw new Error("expected TypeError on non-AB receiver, got " + nonABErr);

		// sliceToImmutable does not detach source and ignores Symbol.species
		const sliced = ab.sliceToImmutable(1, 3);
		if (ab.detached !== false || ab.immutable !== false) throw new Error("sliceToImmutable mutated source");
		if (sliced.immutable !== true || sliced.resizable !== false || sliced.byteLength !== 2) {
			throw new Error("bad sliceToImmutable result");
		}
		const slicedView = new Uint8Array(sliced);
		if (slicedView[0] !== 20 || slicedView[1] !== 30) throw new Error("bad sliceToImmutable bytes");

		// transferToImmutable detaches source and returns fixed-length immutable buffer
		const rab = new ArrayBuffer(4, { maxByteLength: 8 });
		new Uint8Array(rab).set([1, 2, 3, 4]);
		const imm = rab.transferToImmutable(6);
		if (rab.detached !== true) throw new Error("source not detached");
		if (imm.immutable !== true || imm.resizable !== false || imm.byteLength !== 6 || imm.maxByteLength !== 6) {
			throw new Error("bad transferToImmutable result");
		}
		const immView = new Uint8Array(imm);
		if (immView[0] !== 1 || immView[3] !== 4 || immView[4] !== 0 || immView[5] !== 0) {
			throw new Error("bad transferToImmutable bytes");
		}

		// Guards on immutable buffer: resize, transfer, transferToFixedLength, transferToImmutable
		const mustThrowTypeError = (fn, label) => {
			let name = "";
			try { fn(); } catch (e) { name = e.name; }
			if (name !== "TypeError") throw new Error(label + ": expected TypeError, got " + name);
		};
		mustThrowTypeError(() => imm.resize(2), "resize");
		mustThrowTypeError(() => imm.transfer(), "transfer");
		mustThrowTypeError(() => imm.transferToFixedLength(), "transferToFixedLength");
		mustThrowTypeError(() => imm.transferToImmutable(), "transferToImmutable");
		mustThrowTypeError(() => rab.transferToImmutable(), "transferToImmutable detached");

		// ArrayBuffer.prototype.slice rejects species returning immutable buffer
		const sp = new ArrayBuffer(4);
		sp.constructor = { [Symbol.species]: () => sp.sliceToImmutable() };
		mustThrowTypeError(() => sp.slice(), "slice species immutable");

		// DataView.prototype.set* throws TypeError before coercing arguments
		const dv = new DataView(imm);
		if (dv.getUint8(1) !== 2) throw new Error("DataView read on immutable failed");
		let coerced = false;
		const spy = { valueOf() { coerced = true; return 0; } };
		mustThrowTypeError(() => dv.setUint8(spy, spy), "DataView.setUint8");
		if (coerced) throw new Error("DataView.setUint8 coerced args before immutability check");

		// TypedArray writes and mutating methods throw TypeError
		mustThrowTypeError(() => { immView[0] = 99; }, "TA element set");
		mustThrowTypeError(() => { immView["-0"] = 99; }, "TA -0 set");
		if (Reflect.set(immView, "0", 99) !== false) throw new Error("Reflect.set should return false");
		const d0 = Object.getOwnPropertyDescriptor(immView, "0");
		if (d0.value !== 1 || d0.writable !== false || d0.configurable !== false || d0.enumerable !== true) {
			throw new Error("bad immutable TA own property descriptor");
		}
		if (Reflect.defineProperty(immView, "0", { value: 1, writable: false, configurable: false, enumerable: true }) !== true) {
			throw new Error("same-value defineProperty on immutable TA should succeed");
		}
		if (Reflect.defineProperty(immView, "0", { value: 2 }) !== false) {
			throw new Error("changing-value defineProperty on immutable TA should return false");
		}
		mustThrowTypeError(() => immView.set([9]), "TA.set");
		mustThrowTypeError(() => immView.fill(9), "TA.fill");
		mustThrowTypeError(() => immView.copyWithin(0, 1), "TA.copyWithin");
		mustThrowTypeError(() => immView.reverse(), "TA.reverse");
		mustThrowTypeError(() => immView.sort(), "TA.sort");

		// Non-mutating reads still work
		if (immView.toReversed()[0] !== 0 || immView.toReversed()[5] !== 1) {
			throw new Error("toReversed on immutable TA failed");
		}
		"ok";
	`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave6A_DetachImmutableBufferThrowsTypeError(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	ab, err := v.Eval(`(new ArrayBuffer(8)).transferToImmutable()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if err := v.DetachArrayBuffer(ab); err == nil {
		t.Fatalf("DetachArrayBuffer on immutable ArrayBuffer must fail with TypeError")
	}
}

func TestWave6A_DataViewCustomProtoDetachAndResizeOrdering(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	detachFn, err := v.NewHostFunc("detach", func(v *vm.VM, args []value.Value) (value.Value, error) {
		if len(args) > 0 {
			if err := v.DetachArrayBuffer(args[0]); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Undefined(), nil
	})
	if err != nil {
		t.Fatalf("NewHostFunc: %v", err)
	}
	if err := v.SetGlobal("detach", detachFn); err != nil {
		t.Fatalf("SetGlobal: %v", err)
	}

	res, err := v.Eval(`
		// 1. Custom newTarget.prototype detaches buffer: byteOffset.valueOf runs first, then TypeError.
		const buf1 = new ArrayBuffer(8);
		let offsetCalled = false;
		const byteOffset = { valueOf() { offsetCalled = true; return 0; } };
		const nt1 = function() {}.bind(null);
		Object.defineProperty(nt1, "prototype", {
			get() {
				detach(buf1);
				return DataView.prototype;
			}
		});
		let err1 = "";
		try { Reflect.construct(DataView, [buf1, byteOffset], nt1); } catch (e) { err1 = e.name; }
		if (err1 !== "TypeError" || !offsetCalled) {
			throw new Error("detach ordering failed: err=" + err1 + " offsetCalled=" + offsetCalled);
		}

		// 2. Custom newTarget.prototype shrinks resizable buffer below offset+length -> RangeError.
		const buf2 = new ArrayBuffer(4, { maxByteLength: 4 });
		const nt2 = function() {}.bind(null);
		Object.defineProperty(nt2, "prototype", {
			get() {
				buf2.resize(2);
				return DataView.prototype;
			}
		});
		let err2 = "";
		try { Reflect.construct(DataView, [buf2, 1, 2], nt2); } catch (e) { err2 = e.name; }
		if (err2 !== "RangeError") {
			throw new Error("resize ordering failed: err=" + err2);
		}
		"ok";
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if v.ToString(res) != "ok" {
		t.Fatalf("got %q, want ok", v.ToString(res))
	}
}

func TestWave6A_ImmutableArrayBufferSnapshotRoundTrip(t *testing.T) {
	// Verify BaseImage compatibility AND idle snapshot round-trip.
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("step"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}
	src := `
		globalThis.immBuf = (new Uint8Array([7, 8, 9, 10])).buffer.transferToImmutable();
		await step();
		const view = new Uint8Array(globalThis.immBuf);
		let errName = "";
		try { view[0] = 42; } catch (e) { errName = e.name; }
		return [globalThis.immBuf.immutable, view[0], view[3], errName].join(",");
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeAsyncFunction}
	status, _, err := v.RunAsync(src, opts)
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	if status != vm.StatusIdle {
		t.Fatalf("expected StatusIdle, got %v", status)
	}
	state, err := v.ExportIdleState()
	if err != nil {
		t.Fatalf("ExportIdleState: %v", err)
	}
	v2, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase v2: %v", err)
	}
	if err := v2.RegisterAsyncHostFunc("step"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc v2: %v", err)
	}
	if err := v2.RestoreIdleState(state, src, &opts); err != nil {
		t.Fatalf("RestoreIdleState: %v", err)
	}
	calls := v2.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	if err := v2.ResolveHostCall(calls[0].ID, value.Undefined()); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	status2, res, err := v2.Step()
	if err != nil {
		t.Fatalf("Step: %v", err)
	}
	if status2 != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %v", status2)
	}
	if got := v2.ToString(res); got != "true,7,10,TypeError" {
		t.Fatalf("got %q, want true,7,10,TypeError", got)
	}
}

func TestWave6A_MapAndSetIteratorCloseNoOOF(t *testing.T) {
	got := runWave6AScript(t, `
		let mapClosed = 0;
		const mapIter = {
			[Symbol.iterator]() {
				return {
					next() { return { value: [1, 2], done: false }; },
					return() { mapClosed++; throw new TypeError("ignored"); }
				};
			}
		};
		const origMapSet = Map.prototype.set;
		Map.prototype.set = function() { throw new RangeError("boom-map"); };
		let mapErr = "";
		try { new Map(mapIter); } catch (e) { mapErr = e.name + ":" + e.message; }
		Map.prototype.set = origMapSet;

		let setClosed = 0;
		const setIter = {
			[Symbol.iterator]() {
				return {
					next() { return { value: 1, done: false }; },
					return() { setClosed++; return { done: true }; }
				};
			}
		};
		const origSetAdd = Set.prototype.add;
		Set.prototype.add = function() { throw new RangeError("boom-set"); };
		let setErr = "";
		try { new Set(setIter); } catch (e) { setErr = e.name + ":" + e.message; }
		Set.prototype.add = origSetAdd;

		[mapErr, mapClosed, setErr, setClosed].join("|");
	`)
	if got != "RangeError:boom-map|1|RangeError:boom-set|1" {
		t.Fatalf("got %q", got)
	}
}
