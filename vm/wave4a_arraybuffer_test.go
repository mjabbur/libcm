package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func runWave4AScript(t *testing.T, src string) string {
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

func TestWave4A_ResizableArrayBufferConstructorAndOptions(t *testing.T) {
	got := runWave4AScript(t, `
		const fixed = new ArrayBuffer(4);
		const rab = new ArrayBuffer(4, { maxByteLength: 16 });
		const nullOpt = new ArrayBuffer(4, null);
		const undefMax = new ArrayBuffer(4, { maxByteLength: undefined });

		let errGt = "";
		try { new ArrayBuffer(8, { maxByteLength: 4 }); } catch (e) { errGt = e.name; }

		let errNeg = "";
		try { new ArrayBuffer(0, { maxByteLength: -1 }); } catch (e) { errNeg = e.name; }

		let errExcess = "";
		try { new ArrayBuffer(0, { maxByteLength: 9007199254740992 }); } catch (e) { errExcess = e.name; }

		let errPoison = "";
		try {
			new ArrayBuffer(0, { get maxByteLength() { throw new Error("boom"); } });
		} catch (e) { errPoison = e.message; }

		JSON.stringify({
			fixed: [fixed.byteLength, fixed.maxByteLength, fixed.resizable, fixed.detached],
			rab: [rab.byteLength, rab.maxByteLength, rab.resizable, rab.detached],
			nullOpt: nullOpt.resizable,
			undefMax: undefMax.resizable,
			errGt, errNeg, errExcess, errPoison,
		});
	`)
	want := `{"fixed":[4,4,false,false],"rab":[4,16,true,false],"nullOpt":false,"undefMax":false,"errGt":"RangeError","errNeg":"RangeError","errExcess":"RangeError","errPoison":"boom"}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestWave4A_ArrayBufferResizeTransferDescriptors(t *testing.T) {
	got := runWave4AScript(t, `
		const rab = new ArrayBuffer(4, { maxByteLength: 12 });
		const u8 = new Uint8Array(rab);
		u8[0] = 10; u8[1] = 20; u8[2] = 30; u8[3] = 40;

		rab.resize(8);
		const afterGrow = Array.from(new Uint8Array(rab));
		rab.resize(2);
		const afterShrink = Array.from(new Uint8Array(rab));

		let resizeOOB = "";
		try { rab.resize(13); } catch (e) { resizeOOB = e.name; }

		let resizeFixed = "";
		try { new ArrayBuffer(4).resize(4); } catch (e) { resizeFixed = e.name; }

		const moved = rab.transfer(6);
		const movedInfo = [moved.byteLength, moved.maxByteLength, moved.resizable, moved.detached, Array.from(new Uint8Array(moved))];
		const detachedInfo = [rab.byteLength, rab.maxByteLength, rab.resizable, rab.detached];

		let resizeDetached = "";
		try { rab.resize(2); } catch (e) { resizeDetached = e.name; }
		let transferDetached = "";
		try { rab.transfer(); } catch (e) { transferDetached = e.name; }
		let transferExcess = "";
		try { moved.transfer(13); } catch (e) { transferExcess = e.name; }

		const fixedMoved = moved.transferToFixedLength(4);
		const fixedMovedInfo = [fixedMoved.byteLength, fixedMoved.maxByteLength, fixedMoved.resizable, fixedMoved.detached, Array.from(new Uint8Array(fixedMoved))];

		const dRes = Object.getOwnPropertyDescriptor(ArrayBuffer.prototype, "resizable");
		const dMax = Object.getOwnPropertyDescriptor(ArrayBuffer.prototype, "maxByteLength");
		const dDet = Object.getOwnPropertyDescriptor(ArrayBuffer.prototype, "detached");

		JSON.stringify({
			afterGrow, afterShrink, resizeOOB, resizeFixed,
			movedInfo, detachedInfo, resizeDetached, transferDetached, transferExcess,
			fixedMovedInfo,
			descs: [
				dRes.get.name, dRes.get.length,
				dMax.get.name, dMax.get.length,
				dDet.get.name, dDet.get.length,
				ArrayBuffer.prototype.resize.name, ArrayBuffer.prototype.resize.length,
				ArrayBuffer.prototype.transfer.name, ArrayBuffer.prototype.transfer.length,
				ArrayBuffer.prototype.transferToFixedLength.name, ArrayBuffer.prototype.transferToFixedLength.length,
			],
		});
	`)
	want := `{"afterGrow":[10,20,30,40,0,0,0,0],"afterShrink":[10,20],"resizeOOB":"RangeError","resizeFixed":"TypeError","movedInfo":[6,12,true,false,[10,20,0,0,0,0]],"detachedInfo":[0,0,true,true],"resizeDetached":"TypeError","transferDetached":"TypeError","transferExcess":"RangeError","fixedMovedInfo":[4,4,false,false,[10,20,0,0]],"descs":["get resizable",0,"get maxByteLength",0,"get detached",0,"resize",1,"transfer",0,"transferToFixedLength",0]}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestWave4A_TypedArrayAndDataViewDetachedAndResized(t *testing.T) {
	got := runWave4AScript(t, `
		const rab = new ArrayBuffer(8, { maxByteLength: 16 });
		const taAuto = new Int32Array(rab);
		const taAutoOff = new Int32Array(rab, 4);
		const taFixed = new Int32Array(rab, 0, 2);
		const dvAuto = new DataView(rab, 4);
		const dvFixed = new DataView(rab, 0, 8);
		taAuto[0] = 111;
		taAuto[1] = 222;

		rab.resize(12);
		taAuto[2] = 333;
		const grown = [taAuto.length, taAutoOff.length, taAutoOff[1], dvAuto.byteLength, dvAuto.getInt32(4, true)];

		rab.resize(2);
		let taFixedSliceErr = "";
		try { taFixed.slice(); } catch (e) { taFixedSliceErr = e.name; }
		let dvAutoGetErr = "";
		try { dvAuto.getInt8(0); } catch (e) { dvAutoGetErr = e.name; }
		const shrunk = [
			taAuto.length, taAutoOff.length, taAutoOff.byteOffset,
			taFixed.length, taFixed.byteLength, taFixed[0] === undefined,
			dvAuto.byteLength, dvAuto.byteOffset,
			dvFixed.byteLength, dvFixed.byteOffset,
			taFixedSliceErr, dvAutoGetErr,
		];

		rab.resize(8);
		const restored = [taFixed.length, taFixed[0], dvFixed.byteLength];

		const moved = rab.transfer();
		let taDetachedErr = "";
		try { taAuto.map(x => x); } catch (e) { taDetachedErr = e.name; }
		let dvDetachedGetErr = "";
		try { dvFixed.getUint8(0); } catch (e) { dvDetachedGetErr = e.name; }
		let dvDetachedCtorErr = "";
		try { new DataView(rab); } catch (e) { dvDetachedCtorErr = e.name; }
		let taDetachedCtorErr = "";
		try { new Uint8Array(rab); } catch (e) { taDetachedCtorErr = e.name; }
		const detached = [
			taAuto.length, taAuto.byteLength, taAuto.byteOffset, taAuto[0] === undefined,
			dvFixed.byteLength, dvFixed.byteOffset,
			taDetachedErr, dvDetachedGetErr, dvDetachedCtorErr, taDetachedCtorErr,
			moved.byteLength,
		];

		JSON.stringify({ grown, shrunk, restored, detached });
	`)
	want := `{"grown":[3,2,333,8,333],"shrunk":[0,0,0,0,0,true,0,0,0,0,"TypeError","TypeError"],"restored":[2,111,8],"detached":[0,0,0,true,0,0,"TypeError","TypeError","TypeError","TypeError",8]}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestWave4A_HostDetachArrayBuffer(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("detach", func(v *vm.VM, args []value.Value) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), v.DetachArrayBuffer(value.Undefined())
		}
		return value.Undefined(), v.DetachArrayBuffer(args[0])
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}
	res, err := v.Eval(`
		const ab = new ArrayBuffer(4);
		const ta = new Uint8Array(ab);
		ta[0] = 7;
		detach(ab);
		let badErr = "";
		try { detach({}); } catch (e) { badErr = e.name; }
		JSON.stringify([ab.detached, ab.byteLength, ta.length, ta[0] === undefined, badErr]);
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	want := `[true,0,0,true,"TypeError"]`
	if got := v.ToString(res); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestResizableTypedArrayIntegrityAndArrayIterators(t *testing.T) {
	got := runWave4AScript(t, `
		const rab = new ArrayBuffer(4, { maxByteLength: 8 });
		const zero = new Uint8Array(rab, 0, 0);
		let errors = [];
		for (const operation of [Object.freeze, Object.seal, Object.preventExtensions]) {
		  try { operation(zero); errors.push('no error'); } catch (e) { errors.push(e.name); }
		}
		const reflect = Reflect.preventExtensions(zero);
		const extensible = Object.isExtensible(zero);
		const fixed = Object.freeze(new Uint8Array(0));
		const view = new Uint8Array(rab, 0, 4);
		const iterators = ['keys', 'values', 'entries'].map(n => Array.prototype[n].call(view));
		rab.resize(2);
		const invalid = iterators.map(it => {
		  try { it.next(); return 'no error'; } catch (e) { return e.name; }
		});
		rab.resize(4);
		const resumed = iterators.map(it => it.next().done);
		const tracking = new Uint8Array(rab);
		Object.defineProperty(tracking, 'length', {value: 0});
		const length = Array.prototype.values.call(tracking).next().done;
		JSON.stringify({errors, reflect, extensible, fixed: Object.isFrozen(fixed), invalid, resumed, length});
	`)
	want := `{"errors":["TypeError","TypeError","TypeError"],"reflect":false,"extensible":true,"fixed":true,"invalid":["TypeError","TypeError","TypeError"],"resumed":[false,false,false],"length":false}`
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

func TestResizableTypedArrayToLocaleStringShrink(t *testing.T) {
	got := runWave4AScript(t, `
		function run(tracking) {
		  const rab = new ArrayBuffer(4, {maxByteLength: 8});
		  const a = tracking ? new Uint8Array(rab) : new Uint8Array(rab, 0, 4);
		  const orig = Number.prototype.toLocaleString;
		  let calls = 0;
		  Number.prototype.toLocaleString = function () {
		    if (++calls === 2) rab.resize(2);
		    return orig.call(this);
		  };
		  try { return [a.toLocaleString(), calls]; }
		  finally { Number.prototype.toLocaleString = orig; }
		}
		JSON.stringify([run(false), run(true)]);
	`)
	if got != `[["0,0,,",2],["0,0,,",2]]` {
		t.Fatalf("got %s", got)
	}
}

func TestTypedArrayWithCoercionAndResize(t *testing.T) {
	got := runWave4AScript(t, `
 let log = []; let a = new Int8Array([1,2,3]);
 let i = {valueOf(){log.push("index"); return 0}};
 let v = {valueOf(){log.push("value"); return 9}};
 let b = a.with(i, v);
 let err = ""; try { a.with({valueOf(){throw new Error("index error")}}, v); } catch(e) { err = e.message; }
 let rab = new ArrayBuffer(3,{maxByteLength:3}); let c = new Uint8Array(rab); c[0]=1;c[1]=2;c[2]=3;
 let d = c.with({valueOf(){rab.resize(1);return 0}},9);
 let grow = new ArrayBuffer(0,{maxByteLength:1}); let e = new Uint8Array(grow);
 let f = e.with(0,{valueOf(){grow.resize(1);return 5}});
 JSON.stringify([log,Array.from(b),err,Array.from(d),f.length]);`)
	want := `[["index","value"],[9,2,3],"index error",[9,0,0],0]`
	if got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}
