package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func runWave5AScript(t *testing.T, src string) (string, uint64) {
	t.Helper()
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 2_000_000
	cfg.MemoryLimitBytes = 4 * 1024 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	return v.ToString(res), v.FuelUsed()
}

func TestWave5A_ArrayBufferSliceSpecies(t *testing.T) {
	got, _ := runWave5AScript(t, `
		function catchName(fn) {
			try { fn(); return "ok"; } catch (e) { return e.name; }
		}

		// 1. Custom species returning larger ArrayBuffer keeps larger byteLength and copies slice bytes.
		const ab1 = new ArrayBuffer(8);
		new Uint8Array(ab1).set([1, 2, 3, 4, 5, 6, 7, 8]);
		let gotArg = -1;
		ab1.constructor = {
			[Symbol.species]: function(len) {
				gotArg = len;
				return new ArrayBuffer(len + 4);
			}
		};
		const s1 = ab1.slice(2, 6);
		const s1Bytes = Array.from(new Uint8Array(s1));

		// 2. Species returning smaller ArrayBuffer throws TypeError.
		const ab2 = new ArrayBuffer(8);
		ab2.constructor = { [Symbol.species]: function() { return new ArrayBuffer(2); } };
		const errSmall = catchName(() => ab2.slice(0, 6));

		// 3. Species returning same ArrayBuffer throws TypeError.
		const ab3 = new ArrayBuffer(8);
		ab3.constructor = { [Symbol.species]: function() { return ab3; } };
		const errSame = catchName(() => ab3.slice(0, 4));

		// 4. Species returning non-ArrayBuffer throws TypeError.
		const ab4 = new ArrayBuffer(8);
		ab4.constructor = { [Symbol.species]: function() { return {}; } };
		const errNonAB = catchName(() => ab4.slice(0, 4));

		// 5. Species returning detached ArrayBuffer throws TypeError.
		const ab5 = new ArrayBuffer(8);
		ab5.constructor = {
			[Symbol.species]: function(len) {
				const b = new ArrayBuffer(len);
				b.transfer();
				return b;
			}
		};
		const errDetachedRes = catchName(() => ab5.slice(0, 4));

		// 6. constructor is null / non-object, or species is non-constructor throws TypeError.
		const ab6 = new ArrayBuffer(8);
		ab6.constructor = null;
		const errNullCtor = catchName(() => ab6.slice(0, 4));

		const ab7 = new ArrayBuffer(8);
		ab7.constructor = { [Symbol.species]: true };
		const errBoolSpecies = catchName(() => ab7.slice(0, 4));

		const ab8 = new ArrayBuffer(8);
		ab8.constructor = { [Symbol.species]: {} };
		const errObjSpecies = catchName(() => ab8.slice(0, 4));

		// 7. Species null or undefined falls back to default ArrayBuffer.
		const ab9 = new ArrayBuffer(4);
		new Uint8Array(ab9).set([9, 8, 7, 6]);
		ab9.constructor = { [Symbol.species]: null };
		const s9 = Array.from(new Uint8Array(ab9.slice(1, 3)));

		// 8. Source detached during species constructor throws TypeError.
		const ab10 = new ArrayBuffer(8);
		ab10.constructor = {
			[Symbol.species]: function(len) {
				ab10.transfer();
				return new ArrayBuffer(len);
			}
		};
		const errSrcDetached = catchName(() => ab10.slice(0, 4));

		JSON.stringify({
			gotArg,
			s1Len: s1.byteLength,
			s1Bytes,
			errSmall,
			errSame,
			errNonAB,
			errDetachedRes,
			errNullCtor,
			errBoolSpecies,
			errObjSpecies,
			s9,
			errSrcDetached,
		});
	`)
	want := `{"gotArg":4,"s1Len":8,"s1Bytes":[3,4,5,6,0,0,0,0],"errSmall":"TypeError","errSame":"TypeError","errNonAB":"TypeError","errDetachedRes":"TypeError","errNullCtor":"TypeError","errBoolSpecies":"TypeError","errObjSpecies":"TypeError","s9":[8,7],"errSrcDetached":"TypeError"}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestWave5A_TypedArraySpeciesValidation(t *testing.T) {
	got, _ := runWave5AScript(t, `
		function catchName(fn) {
			try { fn(); return "ok"; } catch (e) { return e.name; }
		}

		// 1. subarray invokes SpeciesConstructor with (buffer, byteOffset, length) and works even if source buffer detached when custom ctor returns valid TA.
		const ta1 = new Int32Array([10, 20, 30, 40]);
		let subArgs = null;
		ta1.constructor = {
			[Symbol.species]: function(buf, off, len) {
				subArgs = [buf === ta1.buffer, off, len];
				return new Int32Array([99, 100]);
			}
		};
		const subRes = Array.from(ta1.subarray(1, 3));

		// 2. subarray observes ToIntegerOrInfinity(end) even on detached buffer.
		const taDet = new Uint8Array(4);
		taDet.buffer.transfer();
		let endObserved = false;
		const errDetSub = catchName(() => taDet.subarray(0, { valueOf() { endObserved = true; return 2; } }));

		// 3. slice with same-buffer overlapping species copies byte-by-byte forward.
		const taOverlap = new Uint8Array([10, 20, 30, 40, 50, 60]);
		taOverlap.constructor = {
			[Symbol.species]: function() {
				return new Uint8Array(taOverlap.buffer, 2);
			}
		};
		const overlapRes = Array.from(taOverlap.slice(1, 4));

		// 4. slice detaching source in species throws TypeError.
		const taSliceDet = new Uint8Array([1, 2, 3, 4]);
		taSliceDet.constructor = {
			[Symbol.species]: function(len) {
				taSliceDet.buffer.transfer();
				return new Uint8Array(len);
			}
		};
		const errSliceDet = catchName(() => taSliceDet.slice(0, 2));

		// 5. map & filter reject non-TypedArray, detached, and too-short species results.
		const taMF = new Uint8Array([1, 2, 3]);
		taMF.constructor = { [Symbol.species]: function() { return []; } };
		const errMapNonTA = catchName(() => taMF.map(x => x));
		const errFilterNonTA = catchName(() => taMF.filter(() => true));

		taMF.constructor = {
			[Symbol.species]: function(n) {
				const r = new Uint8Array(n);
				r.buffer.transfer();
				return r;
			}
		};
		const errMapDet = catchName(() => taMF.map(x => x));

		taMF.constructor = { [Symbol.species]: function() { return new Uint8Array(1); } };
		const errFilterShort = catchName(() => taMF.filter(() => true));

		// 6. BigInt64Array filter with custom species preserves values safely.
		const bi = new BigInt64Array([40n, 41n, 42n]);
		bi.constructor = { [Symbol.species]: function(n) { return new BigInt64Array(n); } };
		const biRes = Array.from(bi.filter(() => true)).map(x => x.toString());

		JSON.stringify({
			subArgs,
			subRes,
			endObserved,
			errDetSub,
			overlapRes,
			errSliceDet,
			errMapNonTA,
			errFilterNonTA,
			errMapDet,
			errFilterShort,
			biRes,
		});
	`)
	want := `{"subArgs":[true,4,2],"subRes":[99,100],"endObserved":true,"errDetSub":"TypeError","overlapRes":[20,20,20,60],"errSliceDet":"TypeError","errMapNonTA":"TypeError","errFilterNonTA":"TypeError","errMapDet":"TypeError","errFilterShort":"TypeError","biRes":["40","41","42"]}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestWave5A_TypedArrayCoercionAndAbruptCompletion(t *testing.T) {
	got, _ := runWave5AScript(t, `
		function catchName(fn) {
			try { fn(); return "ok"; } catch (e) { return e.name + ":" + e.message; }
		}
		const boom = { valueOf() { throw new RangeError("boom"); } };
		const sym = Symbol("x");
		const ta = new Int32Array([10, 20, 30, 40]);

		const atVal = ta.at({ valueOf() { return 2; } });
		const atSym = catchName(() => ta.at(sym));
		const atBig = catchName(() => ta.at(1n));
		const atBoom = catchName(() => ta.at(boom));

		const cwSym = catchName(() => ta.copyWithin(0, sym));
		const cwBig = catchName(() => ta.copyWithin(0, 1, 2n));
		const cwBoom = catchName(() => ta.copyWithin(0, 1, boom));

		const fillSym = catchName(() => ta.fill(1, sym));
		const fillBoom = catchName(() => ta.fill(1, 0, boom));

		const sliceSym = catchName(() => ta.slice(0, sym));
		const sliceBoom = catchName(() => ta.slice(boom));

		const idxSym = catchName(() => ta.indexOf(20, sym));
		const idxObj = ta.indexOf(20, { valueOf() { return 2; } });
		const lastSym = catchName(() => ta.lastIndexOf(20, sym));
		const lastObj = ta.lastIndexOf(20, { valueOf() { return 1; } });
		const incSym = catchName(() => ta.includes(20, sym));
		const incObj = ta.includes(20, { valueOf() { return 2; } });

		// Detach during fromIndex coercion:
		const d1 = new Int32Array([0, 1, 2]);
		const idxDet = d1.indexOf(0, { valueOf() { d1.buffer.transfer(); return 0; } });
		const d2 = new Int32Array([0, 1, 2]);
		const incDetUndef = d2.includes(undefined, { valueOf() { d2.buffer.transfer(); return 0; } });
		const d3 = new Int32Array([0, 1, 2]);
		const incDetZero = d3.includes(0, { valueOf() { d3.buffer.transfer(); return 0; } });
		const d4 = new Int32Array([0, 1, 2]);
		const fillDet = catchName(() => d4.fill(5, 0, { valueOf() { d4.buffer.transfer(); return 0; } }));
		const d5 = new Int32Array([0, 1, 2]);
		const cwDet = catchName(() => d5.copyWithin(0, 1, { valueOf() { d5.buffer.transfer(); return 3; } }));

		JSON.stringify({
			atVal,
			atSym: atSym.startsWith("TypeError:"),
			atBig: atBig.startsWith("TypeError:"),
			atBoom,
			cwSym: cwSym.startsWith("TypeError:"),
			cwBig: cwBig.startsWith("TypeError:"),
			cwBoom,
			fillSym: fillSym.startsWith("TypeError:"),
			fillBoom,
			sliceSym: sliceSym.startsWith("TypeError:"),
			sliceBoom,
			idxSym: idxSym.startsWith("TypeError:"),
			idxObj,
			lastSym: lastSym.startsWith("TypeError:"),
			lastObj,
			incSym: incSym.startsWith("TypeError:"),
			incObj,
			idxDet,
			incDetUndef,
			incDetZero,
			fillDet: fillDet.startsWith("TypeError:"),
			cwDet: cwDet.startsWith("TypeError:"),
		});
	`)
	want := `{"atVal":30,"atSym":true,"atBig":true,"atBoom":"RangeError:boom","cwSym":true,"cwBig":true,"cwBoom":"RangeError:boom","fillSym":true,"fillBoom":"RangeError:boom","sliceSym":true,"sliceBoom":"RangeError:boom","idxSym":true,"idxObj":-1,"lastSym":true,"lastObj":1,"incSym":true,"incObj":false,"idxDet":-1,"incDetUndef":true,"incDetZero":false,"fillDet":true,"cwDet":true}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestWave5A_ArrayConcatLargeTypedArrayAndSparse(t *testing.T) {
	got, fuel := runWave5AScript(t, `
		const ta = new Uint8Array(4000);
		for (let i = 0; i < 4000; i++) ta[i] = i & 0xff;
		ta[Symbol.isConcatSpreadable] = true;
		const c1 = [].concat(ta);

		// Fake large length on small TypedArray (sparse tail)
		const sparseTA = new Uint32Array(1);
		sparseTA[0] = 42;
		Object.defineProperty(sparseTA, "length", { value: 100000 });
		sparseTA[Symbol.isConcatSpreadable] = true;
		const c2 = [].concat(sparseTA);

		// Sparse array-like
		const sparseLike = { 0: "a", 50000: "b", length: 100000, [Symbol.isConcatSpreadable]: true };
		const c3 = [].concat(sparseLike);

		// Primitive receiver boxing
		const boolBoxed = Array.prototype.concat.call(true)[0] instanceof Boolean;

		JSON.stringify({
			c1Len: c1.length,
			c1Sample: [c1[0], c1[255], c1[3999]],
			c2Len: c2.length,
			c2First: c2[0],
			c2Has1: 1 in c2,
			c3Len: c3.length,
			c3Ends: [c3[0], c3[50000], 1 in c3],
			boolBoxed,
		});
	`)
	want := `{"c1Len":4000,"c1Sample":[0,255,159],"c2Len":100000,"c2First":42,"c2Has1":false,"c3Len":100000,"c3Ends":["a","b",false],"boolBoxed":true}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if fuel > 200_000 {
		t.Fatalf("excessive fuel used for large TypedArray/sparse concat: %d", fuel)
	}
}
