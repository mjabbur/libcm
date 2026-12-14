package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func runWave7BScript(t *testing.T, src string) string {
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

func TestWave7B_TypedArraySubarrayImmutableBuffer(t *testing.T) {
	got := runWave7BScript(t, `
		const mustThrowTypeError = (fn, label) => {
			let name = "";
			try { fn(); } catch (e) { name = e.name; }
			if (name !== "TypeError") throw new Error(label + ": expected TypeError, got " + name);
		};

		// Uint8Array subarray over immutable ArrayBuffer
		const imm = new Uint8Array([10, 20, 30, 40, 50]).buffer.transferToImmutable();
		const u8 = new Uint8Array(imm);
		const sub = u8.subarray(1, 4);
		if (sub.length !== 3 || sub[0] !== 20 || sub[1] !== 30 || sub[2] !== 40) {
			throw new Error("bad u8 subarray values");
		}
		if (sub.buffer !== imm || sub.buffer.immutable !== true) {
			throw new Error("u8 subarray should share immutable buffer");
		}
		// Write guards must remain intact on the subarray view
		mustThrowTypeError(() => { sub[0] = 99; }, "sub element write");
		mustThrowTypeError(() => { sub.set([1]); }, "sub.set");
		mustThrowTypeError(() => { sub.fill(1); }, "sub.fill");
		mustThrowTypeError(() => { sub.copyWithin(0, 1); }, "sub.copyWithin");
		mustThrowTypeError(() => { sub.reverse(); }, "sub.reverse");
		mustThrowTypeError(() => { sub.sort(); }, "sub.sort");

		// BigInt64Array subarray over immutable ArrayBuffer
		const biImm = new BigInt64Array([1n, 2n, 3n, 4n]).buffer.transferToImmutable();
		const bi = new BigInt64Array(biImm);
		const biSub = bi.subarray(2);
		if (biSub.length !== 2 || biSub[0] !== 3n || biSub[1] !== 4n || biSub.buffer !== biImm) {
			throw new Error("bad BigInt64Array subarray");
		}
		mustThrowTypeError(() => { biSub[0] = 9n; }, "biSub element write");

		// Float16Array subarray over sliceToImmutable
		const f16Imm = new Float16Array([0.5, 1.5, 2.5, 3.5]).buffer.sliceToImmutable();
		const f16 = new Float16Array(f16Imm);
		const f16Sub = f16.subarray(1, 3);
		if (f16Sub.length !== 2 || f16Sub[0] !== 1.5 || f16Sub[1] !== 2.5 || f16Sub.buffer !== f16Imm) {
			throw new Error("bad Float16Array subarray");
		}
		mustThrowTypeError(() => { f16Sub.fill(0); }, "f16Sub.fill");

		// Custom @@species returning immutable-backed TA: subarray succeeds, mutating methods reject
		class ImmSpeciesUint8 extends Uint8Array {
			static get [Symbol.species]() {
				return function(arg0, byteOff, len) {
					if (arg0 instanceof ArrayBuffer) {
						return new Uint8Array(arg0, byteOff, len);
					}
					return new Uint8Array(new ArrayBuffer(arg0).transferToImmutable());
				};
			}
		}
		const spSub = new ImmSpeciesUint8(imm).subarray(0, 2);
		if (spSub.length !== 2 || spSub[0] !== 10 || spSub[1] !== 20) {
			throw new Error("bad custom species subarray");
		}
		const mutSrc = new ImmSpeciesUint8([1, 2, 3]);
		mustThrowTypeError(() => mutSrc.slice(0, 2), "slice species immutable");
		mustThrowTypeError(() => mutSrc.map(x => x + 1), "map species immutable");
		mustThrowTypeError(() => mutSrc.filter(x => x > 1), "filter species immutable");

		// Default slice/map/filter on immutable source produces mutable result
		const sliced = u8.slice(1, 3);
		if (sliced.buffer.immutable !== false || sliced[0] !== 20 || sliced[1] !== 30) {
			throw new Error("default slice on immutable should produce mutable copy");
		}
		sliced[0] = 77;
		if (sliced[0] !== 77 || u8[1] !== 20) {
			throw new Error("mutating slice result failed");
		}
		"ok";
	`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave7B_Float16ArrayAndDataView(t *testing.T) {
	got := runWave7BScript(t, `
		if (Float16Array.BYTES_PER_ELEMENT !== 2) {
			throw new Error("bad BYTES_PER_ELEMENT");
		}
		if (Float16Array.name !== "Float16Array") {
			throw new Error("bad Float16Array.name");
		}
		const a = Float16Array.from([1.337, -0, 65504, 65520, 2 ** -24, NaN]);
		if (a[0] !== Math.f16round(1.337)) throw new Error("f16round mismatch");
		if (!Object.is(a[1], -0)) throw new Error("-0 mismatch");
		if (a[2] !== 65504 || a[3] !== Infinity) throw new Error("overflow/max mismatch");
		if (a[4] !== 2 ** -24 || !Number.isNaN(a[5])) throw new Error("subnormal/NaN mismatch");

		const dv = new DataView(new ArrayBuffer(6));
		dv.setFloat16(0, -3.5, true);
		dv.setFloat16(2, 65504, false);
		if (dv.getFloat16(0, true) !== -3.5 || dv.getFloat16(2, false) !== 65504) {
			throw new Error("DataView Float16 roundtrip mismatch");
		}
		"ok";
	`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave7B_SparseArrayHighIndicesAndConcat(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 4 * 1024 * 1024
	cfg.FuelLimit = 5_000_000
	cfg.MaxCallDepth = 256

	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	res, err := v.Eval(`
		// High sparse array indices without OOM (S15.4.5.2_A1_T1 pattern + Int32 + Reflect.set + defineProperty)
		const x = [];
		x[0] = 1;
		x[1] = 1;
		x[2147483647] = 10;
		if (x.length !== 2147483648 || x[2147483647] !== 10) throw new Error("int32 sparse failed");
		x[2147483648] = 20;
		if (x.length !== 2147483649 || x[2147483648] !== 20) throw new Error("2^31 sparse failed");
		x[4294967294] = 30;
		if (x.length !== 4294967295 || x[4294967294] !== 30) throw new Error("2^32-2 sparse failed");
		x[4294967295] = 40; // Not an array index
		if (x.length !== 4294967295 || x[4294967295] !== 40) throw new Error("2^32-1 should not extend length");

		const y = [];
		if (!Reflect.set(y, "3000000000", 7) || y.length !== 3000000001 || y[3000000000] !== 7) {
			throw new Error("Reflect.set sparse failed");
		}
		const z = [];
		Object.defineProperty(z, "3000000000", { value: 9, writable: true, enumerable: true, configurable: true });
		if (z.length !== 3000000001 || z[3000000000] !== 9) {
			throw new Error("defineProperty sparse failed");
		}
		x.length = 2;
		if (x[2147483647] !== undefined || x[2147483648] !== undefined || x[4294967294] !== undefined || x[1] !== 1) {
			throw new Error("shrink length did not clear sparse elements");
		}

		// Large TypedArray concat pattern within 5M fuel and 4MB memory
		function concatTypedArray(type, elems, modulo) {
			const items = new Array(elems);
			const taByLen = new type(elems);
			for (let i = 0; i < elems; ++i) {
				taByLen[i] = items[i] = modulo === false ? i : elems % modulo;
			}
			let ta = new type(items);
			const nonSpread = [].concat(ta, ta);
			if (nonSpread.length !== 2 || nonSpread[0] !== ta || nonSpread[1] !== ta) throw new Error("non-spread");
			ta[Symbol.isConcatSpreadable] = true;
			const spread = [].concat(ta);
			if (spread.length !== elems || spread[0] !== items[0] || spread[elems - 1] !== items[elems - 1]) {
				throw new Error("spread");
			}
			ta = new type(1);
			const defVal = ta[0];
			Object.defineProperty(ta, "length", { value: 4000 });
			ta[Symbol.isConcatSpreadable] = true;
			const fakeLen = [].concat(ta);
			if (fakeLen.length !== 4000 || fakeLen[0] !== defVal || 1 in fakeLen || 3999 in fakeLen) {
				throw new Error("fake length");
			}
		}
		const max = [256, 65536, 4294967296, false, false];
		[Uint8Array, Uint16Array, Uint32Array, Float32Array, Float64Array].forEach((ctor, i) => {
			concatTypedArray(ctor, 4000, max[i]);
		});
		"ok";
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed (fuel=%d): %v", v.FuelUsed(), err)
	}
	if v.ToString(res) != "ok" {
		t.Fatalf("got %q, want ok", v.ToString(res))
	}
}
