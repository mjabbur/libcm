package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func runOnda3Script(t *testing.T, src string) string {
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
	return v.ToString(res)
}

func TestOnda3_IteratorZipAndZipKeyed(t *testing.T) {
	got := runOnda3Script(t, `
		const short = Array.from(Iterator.zip([[1, 2], ["a", "b", "c"]]));
		const long = Array.from(Iterator.zip([[1], ["a", "b"]], { mode: "longest", padding: [99, "z"] }));
		const keyed = Array.from(Iterator.zipKeyed({ x: [1, 2], y: ["a"] }, { mode: "longest", padding: { y: "p" } }));
		let strictErr = "";
		try {
			Array.from(Iterator.zip([[1], [1, 2]], { mode: "strict" }));
		} catch (e) {
			strictErr = e.name;
		}
		let closed = false;
		const closable = {
			next() { return { value: 1, done: false }; },
			return() { closed = true; return { done: true }; }
		};
		const z = Iterator.zip([[10], closable]);
		z.next();
		z.next(); // shortest closes remaining open iterator
		JSON.stringify({
			short,
			long,
			keyedProtoNull: Object.getPrototypeOf(keyed[0]) === null,
			keyed0: [keyed[0].x, keyed[0].y],
			keyed1: [keyed[1].x, keyed[1].y],
			strictErr,
			closed
		});
	`)
	want := `{"short":[[1,"a"],[2,"b"]],"long":[[1,"a"],[99,"b"]],"keyedProtoNull":true,"keyed0":[1,"a"],"keyed1":[2,"p"],"strictErr":"TypeError","closed":true}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestOnda3_Uint8ArrayBase64Hex(t *testing.T) {
	got := runOnda3Script(t, `
		const a = Uint8Array.fromBase64("SGVsbG8=");
		const b = Uint8Array.fromBase64("SGVsbG8", { alphabet: "base64url", lastChunkHandling: "loose" });
		const hex = Uint8Array.fromHex("deadBEEF");
		const target = new Uint8Array(4);
		const rwB64 = target.setFromBase64("AQID");
		const targetHex = new Uint8Array(3);
		const rwHex = targetHex.setFromHex("0a1b");
		let badStrict = "";
		try {
			Uint8Array.fromBase64("SGVsbG8", { lastChunkHandling: "strict" });
		} catch (e) {
			badStrict = e.name;
		}
		JSON.stringify({
			b64: a.toBase64(),
			b64NoPad: b.toBase64({ omitPadding: true }),
			hex: hex.toHex(),
			rwB64,
			target: Array.from(target),
			rwHex,
			targetHex: Array.from(targetHex),
			badStrict
		});
	`)
	want := `{"b64":"SGVsbG8=","b64NoPad":"SGVsbG8","hex":"deadbeef","rwB64":{"read":4,"written":3},"target":[1,2,3,0],"rwHex":{"read":4,"written":2},"targetHex":[10,27,0],"badStrict":"SyntaxError"}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestOnda3_ObjectProtoLookupDescriptorsAndThrowTypeError(t *testing.T) {
	got := runOnda3Script(t, `
		const p = {};
		const c = {};
		c.__proto__ = p;
		let cycleErr = "";
		try { p.__proto__ = c; } catch (e) { cycleErr = e.name; }
		let immErr = "";
		try { Object.setPrototypeOf(Object.prototype, {}); } catch (e) { immErr = e.name; }

		const base = {};
		Object.defineProperty(base, "g", { get() { return 7; } });
		const child = Object.create(base);
		const foundGetter = Object.prototype.__lookupGetter__.call(child, "g")();

		const descs = Object.getOwnPropertyDescriptors({ a: 1 });
		async function af() {}
		function* gf() {}
		async function* agf() {}
		const pAF = new Proxy(af, {});
		const pGF = new Proxy(gf, {});
		const pAGF = new Proxy(agf, {});

		const tte = (function() { "use strict"; return Object.getOwnPropertyDescriptor(arguments, "callee").get; })();
		const tteFrozen = Object.isFrozen(tte);
		const tteExt = Object.isExtensible(tte);
		const tteLen = tte.length;
		const tteName = tte.name;

		JSON.stringify({
			protoOk: Object.getPrototypeOf(c) === p,
			cycleErr,
			immErr,
			foundGetter,
			descA: descs.a.value,
			tags: [
				Object.prototype.toString.call(pAF),
				Object.prototype.toString.call(pGF),
				Object.prototype.toString.call(pAGF)
			],
			tteFrozen,
			tteExt,
			tteLen,
			tteName
		});
	`)
	want := `{"protoOk":true,"cycleErr":"TypeError","immErr":"TypeError","foundGetter":7,"descA":1,"tags":["[object AsyncFunction]","[object GeneratorFunction]","[object AsyncGeneratorFunction]"],"tteFrozen":true,"tteExt":false,"tteLen":0,"tteName":""}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestOnda3_ProxyEdgeCasesAndOrdinarySet(t *testing.T) {
	got := runOnda3Script(t, `
		const rev = Proxy.revocable({}, {});
		const revKeys = Object.getOwnPropertyNames(rev.revoke);

		let recvSeen = null;
		const accTarget = {};
		Object.defineProperty(accTarget, "x", { set(v) { recvSeen = this; } });
		const pNull = new Proxy(accTarget, { set: null });
		pNull.x = 42;

		const log = [];
		const multiP = new Proxy({ foo: 1 }, {
			getOwnPropertyDescriptor(t, k) { log.push("gopd:" + String(k)); return Reflect.getOwnPropertyDescriptor(t, k); },
			defineProperty(t, k, d) { log.push("def:" + String(k)); return Reflect.defineProperty(t, k, d); }
		});
		Reflect.set(multiP, "bar", 2);

		let accErr = "";
		const nonConfAcc = {};
		Object.defineProperty(nonConfAcc, "a", { configurable: false, set: undefined });
		const pAcc = new Proxy(nonConfAcc, { set() { return true; } });
		try { pAcc.a = 1; } catch (e) { accErr = e.name; }

		JSON.stringify({
			revKeys,
			recvOk: recvSeen === pNull,
			log,
			accErr
		});
	`)
	want := `{"revKeys":["length","name"],"recvOk":true,"log":["gopd:bar","def:bar"],"accErr":"TypeError"}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestOnda3_NumberFormattingAndTypedArrayInternals(t *testing.T) {
	got := runOnda3Script(t, `
		const f1 = (1.255).toFixed(2);
		const fNeg0 = (-0).toFixed(2);
		const fBig = (1e21).toFixed(2);
		const e1 = (1234.5).toExponential(2);
		const p1 = (0.00012345).toPrecision(3);
		let bigIntErr = "";
		try { Number.prototype.toFixed.call(1n, 0); } catch (e) { bigIntErr = e.name; }

		const ta = new Int32Array([10, 20]);
		const taKeys = Reflect.ownKeys(ta);
		const hasNeg0 = Reflect.has(ta, "-0");
		const hasOOB = Reflect.has(ta, "5");
		const has0 = Reflect.has(ta, "0");
		const del0 = Reflect.deleteProperty(ta, "0");
		const delOOB = Reflect.deleteProperty(ta, "5");
		const immTA = new Uint8Array(new ArrayBuffer(2).transferToImmutable());
		const immDefSame = Reflect.defineProperty(immTA, "0", { value: 0, writable: false, enumerable: true, configurable: false });
		const immDefDiff = Reflect.defineProperty(immTA, "0", { value: 1 });

		JSON.stringify({
			f1, fNeg0, fBig, e1, p1, bigIntErr,
			taStr: ta.toString(),
			taKeys, hasNeg0, hasOOB, has0, del0, delOOB,
			immDefSame, immDefDiff
		});
	`)
	want := `{"f1":"1.25","fNeg0":"0.00","fBig":"1e+21","e1":"1.23e+3","p1":"0.000123","bigIntErr":"TypeError","taStr":"10,20","taKeys":["0","1"],"hasNeg0":false,"hasOOB":false,"has0":true,"del0":false,"delOOB":true,"immDefSame":true,"immDefDiff":false}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestOnda3_StringBooleanDateURIRegressions(t *testing.T) {
	got := runOnda3Script(t, `
		const boolProto = Boolean.prototype.valueOf();
		const strProtoTag = Object.prototype.toString.call(String.prototype);
		const padRes = "abc".padEnd({ valueOf() { return {}; }, toString() { return 7; } }, "xy");
		const upper = "\u00DF\uFB03".toLocaleUpperCase();
		const lower = "A\u03A3 A\u180E\u03A3 A\u03A3B".toLocaleLowerCase();
		let splitErr = "";
		try { "foo".split({ toString() { throw new RangeError("boom"); } }, 0); } catch (e) { splitErr = e.name; }
		const decodedFFFD = decodeURI("%EF%BF%BD") === "\uFFFD";
		const negYearUTC = (new Date("-000001-07-01T00:00Z")).toUTCString().includes("-0001");
		const utcFP = Date.UTC(1970, 0, 1, 80063993375, 29, 1, -288230376151711740);
		const parseZero = Date.parse((new Date(0)).toUTCString());

		JSON.stringify({
			boolProto, strProtoTag, padRes, upper, lower, splitErr, decodedFFFD, negYearUTC, utcFP, parseZero
		});
	`)
	want := "{\"boolProto\":false,\"strProtoTag\":\"[object String]\",\"padRes\":\"abcxyxy\",\"upper\":\"SSFFI\",\"lower\":\"aς a\u180eς aσb\",\"splitErr\":\"RangeError\",\"decodedFFFD\":true,\"negYearUTC\":true,\"utcFP\":29312,\"parseZero\":0}"
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestOnda3_ArrayFromLargeFastPathUnderTightGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 2_000_000
	cfg.MemoryLimitBytes = 320 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(`
		// Create garbage first so arena is near MemoryLimitBytes, forcing GC mid-loop
		// when Array.from grows arrays beyond initCap = 4096.
		for (let k = 0; k < 20; k++) {
			new Array(500).fill("gc" + k);
		}
		const n = 5000;
		const u8 = new Uint8Array(n);
		for (let i = 0; i < n; i++) u8[i] = i & 0xff;
		const fromU8 = Array.from(u8);
		let u8Ok = fromU8.length === n;
		for (let i = 0; i < n && u8Ok; i++) {
			if (fromU8[i] !== (i & 0xff)) u8Ok = false;
		}

		const dense = [];
		for (let i = 0; i < n; i++) dense.push((i * 3) & 0xffff);
		const fromDense = Array.from(dense);
		let denseOk = fromDense.length === n;
		for (let i = 0; i < n && denseOk; i++) {
			if (fromDense[i] !== ((i * 3) & 0xffff)) denseOk = false;
		}
		u8Ok + ":" + denseOk;
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if got := v.ToString(res); got != "true:true" {
		t.Fatalf("got %s, want true:true", got)
	}
}
