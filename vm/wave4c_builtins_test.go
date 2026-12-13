package vm_test

import (
	"encoding/json"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalWave4C(t *testing.T, src string) map[string]any {
	t.Helper()
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 5_000_000
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	gotAny, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON error: %v", err)
	}
	got, ok := gotAny.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %#v", gotAny)
	}
	return got
}

func TestWave4C_ArrayMutatorStrictLengthAndProtoSetter(t *testing.T) {
	got := evalWave4C(t, `(() => {
		let pushFrozenThrew = false;
		let pushSetterCalls = 0;
		const a1 = [];
		Object.defineProperty(Array.prototype, "0", {
			configurable: true,
			set(_v) {
				Object.freeze(a1);
				pushSetterCalls++;
			}
		});
		try {
			a1.push(1);
		} catch (e) {
			pushFrozenThrew = e instanceof TypeError;
		}
		delete Array.prototype[0];
		const a1Ok = pushFrozenThrew && pushSetterCalls === 1 && !a1.hasOwnProperty(0) && a1.length === 0;

		let unshiftNonWritableThrew = false;
		let unshiftSetterCalls = 0;
		const a2 = [];
		Object.defineProperty(Array.prototype, "0", {
			configurable: true,
			set(_v) {
				Object.defineProperty(a2, "length", { writable: false });
				unshiftSetterCalls++;
			}
		});
		try {
			a2.unshift(1);
		} catch (e) {
			unshiftNonWritableThrew = e instanceof TypeError;
		}
		delete Array.prototype[0];
		const a2Ok = unshiftNonWritableThrew && unshiftSetterCalls === 1 && !a2.hasOwnProperty(0) && a2.length === 0;

		const pushBoolLen = Array.prototype.push.call(true, 1, 2);
		const popBoolVal = Array.prototype.pop.call(true);
		const shiftBoolVal = Array.prototype.shift.call(true);
		const unshiftBoolLen = Array.prototype.unshift.call(true, 1);
		const spliceBoolArr = Array.prototype.splice.call(true, 0);

		return {
			a1Ok,
			a2Ok,
			pushBoolOk: pushBoolLen === 2,
			popBoolOk: popBoolVal === undefined,
			shiftBoolOk: shiftBoolVal === undefined,
			unshiftBoolOk: unshiftBoolLen === 1,
			spliceBoolOk: Array.isArray(spliceBoolArr) && spliceBoolArr.length === 0,
		};
	})()`)
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave4C_TypeofUndeclaredAndTDZ(t *testing.T) {
	got := evalWave4C(t, `(() => {
		const undefGlobal = typeof __wave4c_never_declared__ === "undefined";
		const parenGlobal = typeof (__wave4c_never_declared__) === "undefined";
		let tdzThrew = false;
		try {
			(() => {
				const x = typeof y;
				let y = 1;
				return x;
			})();
		} catch (e) {
			tdzThrew = e instanceof ReferenceError;
		}
		return { undefGlobal, parenGlobal, tdzThrew };
	})()`)
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave4C_BigIntToPrimitiveAbruptPropagation(t *testing.T) {
	got := evalWave4C(t, `(() => {
		class CustomErr extends Error {}

		let ctorValueOfPropagated = false;
		try {
			BigInt({ valueOf() { throw new CustomErr("vo"); } });
		} catch (e) {
			ctorValueOfPropagated = e instanceof CustomErr && e.message === "vo";
		}

		let ctorToPrimPropagated = false;
		try {
			BigInt({ [Symbol.toPrimitive]() { throw new CustomErr("tp"); } });
		} catch (e) {
			ctorToPrimPropagated = e instanceof CustomErr && e.message === "tp";
		}

		let asIntNBitsPropagated = false;
		try {
			BigInt.asIntN({ valueOf() { throw new CustomErr("bits"); } }, 1n);
		} catch (e) {
			asIntNBitsPropagated = e instanceof CustomErr && e.message === "bits";
		}

		let asUintNBigIntPropagated = false;
		try {
			BigInt.asUintN(8, { valueOf() { throw new CustomErr("bi"); } });
		} catch (e) {
			asUintNBigIntPropagated = e instanceof CustomErr && e.message === "bi";
		}

		let asIntNBitsBigIntTypeErr = false;
		try {
			BigInt.asIntN(8n, 1n);
		} catch (e) {
			asIntNBitsBigIntTypeErr = e instanceof TypeError;
		}

		let radixBigIntTypeErr = false;
		try {
			(10n).toString(10n);
		} catch (e) {
			radixBigIntTypeErr = e instanceof TypeError;
		}

		const coercionsOk = BigInt({ valueOf() { return 42n; } }) === 42n &&
			BigInt.asUintN(8, { valueOf() { return "257"; } }) === 1n &&
			BigInt.asIntN(8, { valueOf() { return 255n; } }) === -1n;

		return {
			ctorValueOfPropagated,
			ctorToPrimPropagated,
			asIntNBitsPropagated,
			asUintNBigIntPropagated,
			asIntNBitsBigIntTypeErr,
			radixBigIntTypeErr,
			coercionsOk,
		};
	})()`)
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave4C_ConcatSparseAndIteratorNextOnce(t *testing.T) {
	got := evalWave4C(t, `(() => {
		// TypedArray with huge fake length must not OOF in Array.prototype.concat
		const ta = new Uint8Array([7]);
		Object.defineProperty(ta, "length", { value: 1000000 });
		ta[Symbol.isConcatSpreadable] = true;
		const res = [].concat(ta);
		const concatOk = res.length === 1000000 && res[0] === 7 && !(999999 in res);

		// Iterator helpers must read .next only once (avoiding infinite loop on getter .next)
		let nextGets = 0;
		const makeIter = () => ({
			get next() {
				nextGets++;
				let n = 3;
				return function() {
					return n > 0 ? { done: false, value: n-- } : { done: true, value: undefined };
				};
			}
		});
		const arr1 = Iterator.prototype.toArray.call(makeIter());
		const toArrayOk = nextGets === 1 && arr1.length === 3 && arr1[0] === 3 && arr1[2] === 1;

		nextGets = 0;
		const arr2 = Iterator.prototype.drop.call(makeIter(), 1).map(x => x * 10).toArray();
		const lazyOk = nextGets === 1 && arr2.length === 2 && arr2[0] === 20 && arr2[1] === 10;

		return { concatOk, toArrayOk, lazyOk };
	})()`)
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave4C_PromiseCombinatorsSpecCompliance(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 5_000_000
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	src := `
		// 1. Non-constructor receiver throws synchronously TypeError
		let nonCtorThrew = false;
		try {
			Promise.all.call({}, []);
		} catch (e) {
			nonCtorThrew = e instanceof TypeError;
		}

		// 2. Infinite iterator + throwing Promise.resolve closes iterator and rejects (no OOF)
		let returnCalls = 0;
		const infIter = {
			[Symbol.iterator]() {
				return {
					next() { return { value: 1, done: false }; },
					return() { returnCalls++; return { done: true }; }
				};
			}
		};
		const origResolve = Promise.resolve;
		Promise.resolve = function() { throw new Error("resolve-boom"); };
		let resolveErrMsg = "";
		const p1 = Promise.all(infIter).catch(e => { resolveErrMsg = e.message; });
		Promise.resolve = origResolve;
		await p1;
		const infCloseOk = returnCalls === 1 && resolveErrMsg === "resolve-boom";

		// 3. Abrupt iter.next() rejects WITHOUT calling iterator.return()
		let stepErrReturnCalls = 0;
		const badStepIter = {
			[Symbol.iterator]() {
				return {
					next() { throw new Error("step-boom"); },
					return() { stepErrReturnCalls++; return { done: true }; }
				};
			}
		};
		let stepErrMsg = "";
		await Promise.all(badStepIter).catch(e => { stepErrMsg = e.message; });
		const stepNoCloseOk = stepErrReturnCalls === 0 && stepErrMsg === "step-boom";

		// 4. Custom Promise subclass + resolve element function metadata
		let elemFnLen = -1;
		let elemFnName = "bad";
		class SubPromise extends Promise {}
		const fake = {
			then(onFul, onRej) {
				elemFnLen = onFul.length;
				elemFnName = onFul.name;
				onFul(99);
			}
		};
		SubPromise.resolve = () => fake;
		const subRes = await SubPromise.all([1]);
		const subOk = subRes.length === 1 && subRes[0] === 99 && elemFnLen === 1 && elemFnName === "";

		return JSON.stringify({ nonCtorThrew, infCloseOk, returnCalls, resolveErrMsg, stepNoCloseOk, subOk });
	`
	st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync error: %v", err)
	}
	if st != vm.StatusDone {
		t.Fatalf("RunAsync status = %s, want Done", st)
	}
	if !res.IsString() {
		t.Fatalf("expected string result, got %v", res)
	}
	raw := v.Arena().ReadString(res.RefOffset())
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("Unmarshal(%q): %v", raw, err)
	}
	for _, k := range []string{"nonCtorThrew", "infCloseOk", "stepNoCloseOk", "subOk"} {
		if got[k] != true {
			t.Fatalf("%s = %#v (raw=%s), want true", k, got[k], raw)
		}
	}
}
