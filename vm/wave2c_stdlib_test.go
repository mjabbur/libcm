package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalWave2C(t *testing.T, src string) map[string]any {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	gotAny, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	m, ok := gotAny.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %T", gotAny)
	}
	return m
}

func TestWave2C_GlobalsAndBuiltinDescriptors(t *testing.T) {
	got := evalWave2C(t, `(() => {
		const globalAlias = (global === globalThis && this === globalThis);
		const globalKeys = Object.keys(globalThis);
		const globalNonEnum = !globalKeys.includes("global") && !globalKeys.includes("globalThis");
		const globalDesc = Object.getOwnPropertyDescriptor(globalThis, "global");
		const globalDescOk = !!globalDesc && globalDesc.value === globalThis &&
			globalDesc.writable === true && globalDesc.enumerable === false && globalDesc.configurable === true;

		// Global constants undefined, NaN, Infinity are non-writable, non-enumerable, non-configurable.
		const constOk = ["undefined", "NaN", "Infinity"].every(k => {
			const d = Object.getOwnPropertyDescriptor(globalThis, k);
			return !!d && d.writable === false && d.enumerable === false && d.configurable === false;
		});

		// Core built-in constructors are non-enumerable globals with non-configurable .prototype
		// and writable/configurable .prototype.constructor.
		const ctors = [
			["Array", Array],
			["Boolean", Boolean],
			["Number", Number],
			["String", String],
			["RegExp", RegExp],
			["Date", Date],
			["Error", Error],
			["Map", Map],
			["Set", Set],
			["Promise", Promise],
			["Symbol", Symbol],
			["ArrayBuffer", ArrayBuffer],
			["DataView", DataView],
			["Uint8Array", Uint8Array],
		];
		const ctorsOk = ctors.every(([name, C]) => {
			const gd = Object.getOwnPropertyDescriptor(globalThis, name);
			const pd = Object.getOwnPropertyDescriptor(C, "prototype");
			const cd = Object.getOwnPropertyDescriptor(C.prototype, "constructor");
			return !!gd && gd.value === C && gd.writable === true && gd.enumerable === false && gd.configurable === true &&
				!!pd && pd.value === C.prototype && pd.writable === false && pd.enumerable === false && pd.configurable === false &&
				!!cd && cd.value === C && cd.writable === true && cd.enumerable === false && cd.configurable === true;
		});

		// Boolean.prototype methods and strict receiver checks
		const boolProtoOk = Boolean.prototype.toString.call(true) === "true" &&
			Boolean.prototype.toString.call(false) === "false" &&
			Boolean.prototype.valueOf.call(true) === true &&
			Boolean.prototype.valueOf.call(false) === false &&
			(false).toString() === "false" &&
			(true).valueOf() === true;
		let boolBadThisThrew = false;
		try { Boolean.prototype.valueOf.call(1); } catch (e) { boolBadThisThrew = e instanceof TypeError; }

		return {
			globalAlias,
			globalNonEnum,
			globalDescOk,
			constOk,
			ctorsOk,
			boolProtoOk,
			boolBadThisThrew,
		};
	})()`)

	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave2C_SymbolSpeciesAndPropagation(t *testing.T) {
	got := evalWave2C(t, `(() => {
		const symDesc = Object.getOwnPropertyDescriptor(Symbol, "species");
		const symOk = typeof Symbol.species === "symbol" && !!symDesc &&
			symDesc.writable === false && symDesc.enumerable === false && symDesc.configurable === false;

		// [Symbol.species] getters on built-in constructors
		const speciesCtors = [Array, Object.getPrototypeOf(Uint8Array), Promise, Map, Set, RegExp, ArrayBuffer];
		const gettersOk = speciesCtors.every(C => {
			const d = Object.getOwnPropertyDescriptor(C, Symbol.species);
			if (!d || typeof d.get !== "function" || d.set !== undefined || d.enumerable !== false || d.configurable !== true) {
				return false;
			}
			const sentinel = {};
			return d.get.call(sentinel) === sentinel && d.get.length === 0 && d.get.name === "get [Symbol.species]";
		});
		const taInherited = Uint8Array[Symbol.species] === Uint8Array && Int32Array[Symbol.species] === Int32Array;

		// Array subclassing with Symbol.species
		class MyArray extends Array {}
		const a = new MyArray(1, 2, 3);
		const mapped = a.map(x => x * 2);
		const filtered = a.filter(x => x > 1);
		const sliced = a.slice(1);
		const spliced = new MyArray(10, 20, 30).splice(1, 1);
		const concatted = a.concat([4]);
		const flattened = new MyArray([1], [2]).flat();
		const flatMapped = a.flatMap(x => [x, x]);

		const subOk = mapped instanceof MyArray && mapped.join(",") === "2,4,6" &&
			filtered instanceof MyArray && filtered.join(",") === "2,3" &&
			sliced instanceof MyArray && sliced.join(",") === "2,3" &&
			spliced instanceof MyArray && spliced.join(",") === "20" &&
			concatted instanceof MyArray && concatted.join(",") === "1,2,3,4" &&
			flattened instanceof MyArray && flattened.join(",") === "1,2" &&
			flatMapped instanceof MyArray && flatMapped.join(",") === "1,1,2,2,3,3";

		// ES2023 change-array-by-copy methods always return plain Array
		const plainCopyOk = !(a.toReversed() instanceof MyArray) && a.toReversed() instanceof Array &&
			!(a.toSorted() instanceof MyArray) &&
			!(a.toSpliced(0, 1) instanceof MyArray) &&
			!(a.with(0, 9) instanceof MyArray);

		// Overriding [Symbol.species] to Array
		class OverrideArray extends Array {
			static get [Symbol.species]() { return Array; }
		}
		const ov = new OverrideArray(1, 2, 3).map(x => x + 1);
		const overrideOk = !(ov instanceof OverrideArray) && Array.isArray(ov) && ov.join(",") === "2,3,4";

		// Null/undefined species falls back to Array; non-constructor throws TypeError
		const arrFallback = [1, 2];
		arrFallback.constructor = { [Symbol.species]: null };
		const fallbackOk = arrFallback.slice(0).join(",") === "1,2";
		const arrBad = [1, 2];
		arrBad.constructor = { [Symbol.species]: 123 };
		let badSpeciesThrew = false;
		try { arrBad.map(x => x); } catch (e) { badSpeciesThrew = e instanceof TypeError; }

		// TypedArray subclassing with Symbol.species
		class MyU8 extends Uint8Array {}
		const u8 = new MyU8([1, 2, 3, 4]);
		const u8Map = u8.map(x => x + 10);
		const u8Filter = u8.filter(x => x % 2 === 0);
		const u8Slice = u8.slice(1, 3);
		const taSubOk = u8Map instanceof MyU8 && u8Map[0] === 11 &&
			u8Filter instanceof MyU8 && u8Filter.length === 2 &&
			u8Slice instanceof MyU8 && u8Slice[0] === 2 && u8Slice[1] === 3;

		return {
			symOk,
			gettersOk,
			taInherited,
			subOk,
			plainCopyOk,
			overrideOk,
			fallbackOk,
			badSpeciesThrew,
			taSubOk,
		};
	})()`)

	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave2C_ToStringTagsEveryAndArrayFrom(t *testing.T) {
	got := evalWave2C(t, `(() => {
		// Object.prototype.toString and Array.isArray for Array.prototype and Proxy([])
		const arrProtoIsArr = Array.isArray(Array.prototype) === true;
		const arrProtoTag = Object.prototype.toString.call(Array.prototype) === "[object Array]";
		const proxyArrTag = Object.prototype.toString.call(new Proxy([1, 2], {})) === "[object Array]";
		const rev = Proxy.revocable([], {});
		rev.revoke();
		let revokedToStringThrew = false;
		try { Object.prototype.toString.call(rev.proxy); } catch (e) { revokedToStringThrew = e instanceof TypeError; }

		// Built-in [Symbol.toStringTag] values
		const builtinTags = Object.prototype.toString.call(Map.prototype) === "[object Map]" &&
			Object.prototype.toString.call(Set.prototype) === "[object Set]" &&
			Object.prototype.toString.call(Promise.prototype) === "[object Promise]" &&
			Object.prototype.toString.call(Math) === "[object Math]" &&
			Object.prototype.toString.call(JSON) === "[object JSON]";

		// Array.prototype.toString delegates to join / Object.prototype.toString
		const customJoin = Array.prototype.toString.call({ join() { return "custom-join"; } }) === "custom-join";
		const fallbackObjTag = Array.prototype.toString.call({ join: 42 }) === "[object Object]";

		// Array.prototype.every & Array.from thisArg strict binding
		const ctx = { mul: 10 };
		let strictThisWasUndef = false;
		const everyUndef = [1, 2].every(function() {
			strictThisWasUndef = this === undefined;
			return true;
		});
		let boundOk = true;
		const everyBound = [1, 2].every(function(v) {
			if (this !== ctx) boundOk = false;
			return v > 0;
		}, ctx);

		const fromThisArg = Array.from([1, 2, 3], function(v, i) {
			return v * this.mul + i;
		}, ctx);
		const fromThisArgOk = fromThisArg.join(",") === "10,21,32";

		let fromBadMapThrew = false;
		try { Array.from([], 123); } catch (e) { fromBadMapThrew = e instanceof TypeError; }

		class SubArr extends Array {}
		const fromSub = SubArr.from([5, 6]);
		const ofSub = SubArr.of(7, 8);
		const fromOfSubOk = fromSub instanceof SubArr && fromSub.join(",") === "5,6" &&
			ofSub instanceof SubArr && ofSub.join(",") === "7,8";

		return {
			arrProtoIsArr,
			arrProtoTag,
			proxyArrTag,
			revokedToStringThrew,
			builtinTags,
			customJoin,
			fallbackObjTag,
			everyUndef,
			strictThisWasUndef,
			everyBound,
			boundOk,
			fromThisArgOk,
			fromBadMapThrew,
			fromOfSubOk,
		};
	})()`)

	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave2C_BuiltinArities(t *testing.T) {
	got := evalWave2C(t, `(() => {
		const expected = [
			[Array.from, 1],
			[Array.of, 0],
			[Array.isArray, 1],
			[Array.prototype.push, 1],
			[Array.prototype.pop, 0],
			[Array.prototype.shift, 0],
			[Array.prototype.unshift, 1],
			[Array.prototype.slice, 2],
			[Array.prototype.splice, 2],
			[Array.prototype.concat, 1],
			[Array.prototype.join, 1],
			[Array.prototype.indexOf, 1],
			[Array.prototype.lastIndexOf, 1],
			[Array.prototype.includes, 1],
			[Array.prototype.at, 1],
			[Array.prototype.forEach, 1],
			[Array.prototype.map, 1],
			[Array.prototype.filter, 1],
			[Array.prototype.reduce, 1],
			[Array.prototype.reduceRight, 1],
			[Array.prototype.find, 1],
			[Array.prototype.findIndex, 1],
			[Array.prototype.some, 1],
			[Array.prototype.every, 1],
			[Array.prototype.sort, 1],
			[Array.prototype.flat, 0],
			[Array.prototype.flatMap, 1],
			[Object.keys, 1],
			[Object.assign, 2],
			[Object.defineProperty, 3],
			[Object.defineProperties, 2],
			[Object.create, 2],
			[Object.is, 2],
			[Map.prototype.get, 1],
			[Map.prototype.set, 2],
			[Set.prototype.add, 1],
			[RegExp.prototype.test, 1],
			[RegExp.prototype.exec, 1],
			[Promise.prototype.then, 2],
			[Promise.prototype.catch, 1],
			[Promise.resolve, 1],
			[Promise.all, 1],
			[Math.sin, 1],
			[Math.pow, 2],
			[Math.min, 2],
			[Math.max, 2],
			[Number.isNaN, 1],
			[parseInt, 2],
			[parseFloat, 1],
			[isNaN, 1],
			[isFinite, 1],
			[JSON.parse, 2],
			[JSON.stringify, 3],
			[Symbol.for, 1],
			[Symbol.keyFor, 1],
			[Reflect.set, 3],
			[Reflect.defineProperty, 3],
			[BigInt.asUintN, 2],
			[ArrayBuffer.isView, 1],
			[ArrayBuffer.prototype.slice, 2],
			[DataView.prototype.getUint8, 1],
			[DataView.prototype.setUint8, 2],
			[String.prototype.slice, 2],
			[String.prototype.replace, 2],
			[WeakMap.prototype.set, 2],
			[FinalizationRegistry.prototype.register, 2],
		];
		for (let i = 0; i < expected.length; i++) {
			const [fn, wantLen] = expected[i];
			const d = Object.getOwnPropertyDescriptor(fn, "length");
			if (!d || d.value !== wantLen || d.writable !== false || d.enumerable !== false || d.configurable !== true) {
				throw new Error("bad length descriptor for " + fn.name + ": got " + JSON.stringify(d) + ", want " + wantLen);
			}
		}
		return { checked: expected.length, ok: true };
	})()`)

	if got["ok"] != true {
		t.Fatalf("unexpected result: %#v", got)
	}
}
