package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestWave2D_ArrayIndexDescriptorsAndAccessors(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	src := `(() => {
		// 1. Accessor property on existing and new Array indices
		let backed = 10;
		const a = [1, 2];
		Object.defineProperty(a, "0", {
			get() { return backed; },
			set(v) { backed = v * 2; },
			enumerable: true,
			configurable: true,
		});
		const g0 = a[0];
		a[0] = 21;
		const g1 = a[0];
		const joined = a.join(",");

		// 2. Non-writable, non-enumerable, non-configurable index
		Object.defineProperty(a, "3", {
			value: 99,
			writable: false,
			enumerable: false,
			configurable: false,
		});
		const lenAfterDef = a.length;
		const desc3 = Object.getOwnPropertyDescriptor(a, "3");
		let writeROThrew = false;
		try { a[3] = 100; } catch (e) { writeROThrew = e instanceof TypeError; }
		let delNCThrew = false;
		try { delete a[3]; } catch (e) { delNCThrew = e instanceof TypeError; }

		// 3. Shrinking length stops at non-configurable index
		a.push(101);
		let shrinkThrew = false;
		try { a.length = 1; } catch (e) { shrinkThrew = e instanceof TypeError; }
		const lenAfterShrink = a.length;

		// 4. Non-writable length blocks adding elements past length
		const b = [1, 2];
		Object.defineProperty(b, "length", { writable: false });
		const lenDesc = Object.getOwnPropertyDescriptor(b, "length");
		let pushROLenThrew = false;
		try { b[2] = 3; } catch (e) { pushROLenThrew = e instanceof TypeError; }

		// 5. Enumeration respects holes and non-enumerable descriptors
		const keys = Object.keys(a).join(",");
		const names = Object.getOwnPropertyNames(a).join(",");
		const holeHas = Object.prototype.hasOwnProperty.call(a, "2");
		const idx3Has = Object.prototype.hasOwnProperty.call(a, "3");

		// 6. Non-extensible array rejects defining index at or past length
		const ne = Object.preventExtensions([1, 2]);
		const refDefFalse = Reflect.defineProperty(ne, 2, { get() { return 0; } }) === false;
		const neLenUnchanged = ne.length === 2;

		return {
			g0, g1, joined, lenAfterDef,
			desc3Ok: desc3.value === 99 && desc3.writable === false && desc3.enumerable === false && desc3.configurable === false,
			writeROThrew, delNCThrew, shrinkThrew, lenAfterShrink,
			lenDescOk: lenDesc.value === 2 && lenDesc.writable === false && lenDesc.enumerable === false && lenDesc.configurable === false,
			pushROLenThrew, keys, names, holeHas, idx3Has, refDefFalse, neLenUnchanged,
		};
	})()`

	gotAny, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	got := gotAny.(map[string]any)
	if got["g0"] != float64(10) || got["g1"] != float64(42) || got["joined"] != "42,2" {
		t.Fatalf("accessor mismatch: g0=%v g1=%v joined=%v", got["g0"], got["g1"], got["joined"])
	}
	if got["lenAfterDef"] != float64(4) || got["lenAfterShrink"] != float64(4) {
		t.Fatalf("length mismatch: lenAfterDef=%v lenAfterShrink=%v", got["lenAfterDef"], got["lenAfterShrink"])
	}
	if got["keys"] != "0,1" || got["names"] != "0,1,3,length" {
		t.Fatalf("enumeration mismatch: keys=%v names=%v", got["keys"], got["names"])
	}
	if got["holeHas"] != false || got["idx3Has"] != true {
		t.Fatalf("hasOwnProperty mismatch: holeHas=%v idx3Has=%v", got["holeHas"], got["idx3Has"])
	}
	for _, k := range []string{"desc3Ok", "writeROThrew", "delNCThrew", "shrinkThrew", "lenDescOk", "pushROLenThrew", "refDefFalse", "neLenUnchanged"} {
		if got[k] != true {
			t.Fatalf("%s = %#v, want true", k, got[k])
		}
	}
}

func TestWave2D_ToObjectTopLevelThisAndAggregateError(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	src := `
		const topIsGlobal = (this === globalThis);
		const aggDesc = Object.getOwnPropertyDescriptor(this, "AggregateError");
		const aggDescOk = !!aggDesc && aggDesc.writable === true && aggDesc.enumerable === false && aggDesc.configurable === true;

		// ToPropertyKey before ToObject in hasOwnProperty & propertyIsEnumerable
		let hasOwnOrder = "";
		try {
			Object.prototype.hasOwnProperty.call(undefined, { toString() { hasOwnOrder = "key"; throw new RangeError("boom"); } });
		} catch (e) {
			hasOwnOrder += ":" + e.name;
		}
		let propEnumOrder = "";
		try {
			Object.prototype.propertyIsEnumerable.call(null, { toString() { propEnumOrder = "key"; throw new RangeError("boom"); } });
		} catch (e) {
			propEnumOrder += ":" + e.name;
		}

		// Object.hasOwn and Object.getOwnPropertyDescriptor with omitted key default to "undefined"
		const oUndef = { undefined: 7 };
		const hasOwnOmitted = Object.hasOwn(oUndef);
		const descOmitted = Object.getOwnPropertyDescriptor(oUndef).value === 7;

		// AggregateError evaluates message and options before iterating errors
		const seq = [];
		const iter = {
			[Symbol.iterator]() {
				seq.push("iter");
				return { next() { return { done: true, value: undefined }; } };
			}
		};
		const msg = { toString() { seq.push("msg"); return "m"; } };
		const opts = { get cause() { seq.push("cause"); return "c"; } };
		new AggregateError(iter, msg, opts);

		({ topIsGlobal, aggDescOk, hasOwnOrder, propEnumOrder, hasOwnOmitted, descOmitted, seq: seq.join(",") });
	`

	gotAny, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	got := gotAny.(map[string]any)
	for _, k := range []string{"topIsGlobal", "aggDescOk", "hasOwnOmitted", "descOmitted"} {
		if got[k] != true {
			t.Fatalf("%s = %#v, want true", k, got[k])
		}
	}
	if got["hasOwnOrder"] != "key:RangeError" || got["propEnumOrder"] != "key:RangeError" {
		t.Fatalf("ordering mismatch: hasOwn=%v propEnum=%v", got["hasOwnOrder"], got["propEnumOrder"])
	}
	if got["seq"] != "msg,cause,iter" {
		t.Fatalf("AggregateError arg order = %v, want msg,cause,iter", got["seq"])
	}
}

func TestWave2D_BuiltinNonConstructorsAndLazyMeta(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	src := `(() => {
		function isCtor(f) {
			if (typeof f !== "function") throw new Error("non-function");
			try { Reflect.construct(function() {}, [], f); return true; } catch (e) { return false; }
		}
		const nonCtors = [
			Array.prototype.toLocaleString,
			Date.UTC,
			Date.prototype.getUTCFullYear,
			Math.acosh,
			Math.imul,
			Math.hypot,
			String.fromCodePoint,
			String.prototype.codePointAt,
			Number.prototype.toExponential,
			Number.prototype.toPrecision,
			BigInt.prototype.toLocaleString,
			DataView.prototype.getBigInt64,
			Object.getPrototypeOf((function* () {}).prototype).return,
		];
		for (const fn of nonCtors) {
			if (isCtor(fn)) throw new Error("should not be constructor: " + fn.name);
			let threw = false;
			try { new fn(); } catch (e) { threw = e instanceof TypeError; }
			if (!threw) throw new Error("new did not throw TypeError: " + fn.name);
		}
		// Lazy native function .name/.length descriptors and deletion
		const dName = Object.getOwnPropertyDescriptor(Math.acosh, "name");
		const dLen = Object.getOwnPropertyDescriptor(Math.imul, "length");
		const metaOk = dName.value === "acosh" && dName.configurable === true && dName.writable === false &&
			dLen.value === 2 && dLen.configurable === true && dLen.writable === false;
		const imulRes = Math.imul(2, 3);
		const cpRes = String.fromCodePoint(0x1F600).codePointAt(0);
		return { count: nonCtors.length, metaOk, imulRes, cpRes };
	})()`

	gotAny, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	got := gotAny.(map[string]any)
	if got["metaOk"] != true || got["imulRes"] != float64(6) || got["cpRes"] != float64(0x1F600) {
		t.Fatalf("unexpected result: %#v", got)
	}
}
