package vm_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalA2Script(t *testing.T, src string) string {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if !res.IsString() {
		t.Fatalf("expected string result, got tag=%d val=%v", res.Tag(), res)
	}
	return v.Arena().ReadString(res.RefOffset())
}

func evalA2Async(t *testing.T, src string) string {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	status, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync failed: %v", err)
	}
	if status != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %v", status)
	}
	if !res.IsString() {
		t.Fatalf("expected string result, got tag=%d val=%v", res.Tag(), res)
	}
	return v.Arena().ReadString(res.RefOffset())
}

func TestPhaseA2ArrayBufferTypedArrayDataViewTextCodec(t *testing.T) {
	got := evalA2Script(t, `(() => {
		const ab = new ArrayBuffer(16);
		if (ab.byteLength !== 16) throw new Error("ab.byteLength");
		if (ArrayBuffer.isView(ab) !== false) throw new Error("isView(ab)");
		if (ArrayBuffer.isView([1,2]) !== false) throw new Error("isView(arr)");

		const u8 = new Uint8Array(ab);
		if (ArrayBuffer.isView(u8) !== true) throw new Error("isView(u8)");
		if (u8.length !== 16 || u8.byteLength !== 16 || u8.byteOffset !== 0 || u8.buffer !== ab) {
			throw new Error("u8 props");
		}
		u8.set([10, 20, 30, 40], 2);
		const sub = u8.subarray(2, 6);
		sub[0] = 99;
		if (u8[2] !== 99) throw new Error("subarray must share buffer");

		const sl = u8.slice(2, 6);
		sl[0] = 1;
		if (u8[2] !== 99) throw new Error("slice must copy buffer");

		const abSlice = ab.slice(2, 6);
		const abSliceU8 = new Uint8Array(abSlice);
		if (abSliceU8.join(",") !== "99,20,30,40") throw new Error("ab.slice: " + abSliceU8.join(","));

		// Clamped & signed & float typed arrays
		const clamped = new Uint8ClampedArray([-5, 0, 2.5, 3.5, 300]);
		if (clamped.join(",") !== "0,0,2,4,255") throw new Error("clamped: " + clamped.join(","));

		const i8 = new Int8Array([-128, 127, 255]);
		if (i8.join(",") !== "-128,127,-1") throw new Error("i8: " + i8.join(","));

		const i16 = new Int16Array([-1000, 1000]);
		const u16 = new Uint16Array([0, 65535]);
		const i32 = new Int32Array([-100000, 100000]);
		const u32 = new Uint32Array([0, 4294967295]);
		const f32 = new Float32Array([1.5, -2.25]);
		const f64 = new Float64Array([Math.PI, -0.5]);
		if (i16[0] !== -1000 || u16[1] !== 65535 || i32[0] !== -100000 || u32[1] !== 4294967295) {
			throw new Error("int typed arrays");
		}
		if (f32[0] !== 1.5 || f64[0] !== Math.PI) throw new Error("float typed arrays");

		// Methods: fill, map, filter, forEach, reduce, spread, for..of
		const a = new Uint8Array(4).fill(3, 1, 3);
		if (a.join(",") !== "0,3,3,0") throw new Error("fill: " + a.join(","));
		const doubled = a.map(x => x * 2);
		const nonZero = doubled.filter(x => x > 0);
		let forEachSum = 0;
		nonZero.forEach(x => { forEachSum += x; });
		const red = nonZero.reduce((acc, x) => acc + x, 10);
		const spread = [...nonZero];
		let forOfSum = 0;
		for (const x of nonZero) forOfSum += x;
		if (forEachSum !== 12 || red !== 22 || spread.join(",") !== "6,6" || forOfSum !== 12) {
			throw new Error("ta methods");
		}

		// DataView big-endian and little-endian
		const dvBuf = new ArrayBuffer(16);
		const dv = new DataView(dvBuf, 2, 12);
		if (ArrayBuffer.isView(dv) !== true || dv.byteOffset !== 2 || dv.byteLength !== 12) {
			throw new Error("dv props");
		}
		dv.setUint8(0, 0xAB);
		dv.setInt16(1, -1234, false);
		dv.setUint16(3, 0x1234, true);
		dv.setInt32(5, -0x01020304, false);
		dv.setFloat32(0, 3.25, true);
		if (dv.getFloat32(0, true) !== 3.25) throw new Error("dv f32");
		dv.setFloat64(4, 123456.789, false);
		if (dv.getFloat64(4, false) !== 123456.789) throw new Error("dv f64");
		dv.setUint16(0, 0x0102, false);
		if (dv.getUint8(0) !== 0x01 || dv.getUint8(1) !== 0x02) throw new Error("dv endianness");
		dv.setUint32(0, 0x01020304, true);
		if (dv.getUint32(0, true) !== 0x01020304 || dv.getUint8(0) !== 0x04) throw new Error("dv u32 le");

		let dvOOB = false;
		try { dv.getUint32(10); } catch (e) { dvOOB = e instanceof RangeError; }
		if (!dvOOB) throw new Error("dv OOB should throw RangeError");

		// TextEncoder & TextDecoder
		const enc = new TextEncoder();
		const dec = new TextDecoder();
		const text = "Olá, 🚀 libcm!";
		const encoded = enc.encode(text);
		const decoded = dec.decode(encoded);
		if (decoded !== text) throw new Error("codec roundtrip: " + decoded);
		const decodedBuf = dec.decode(encoded.buffer);
		if (decodedBuf !== text) throw new Error("codec decode ArrayBuffer");

		const dest = new Uint8Array(6);
		const ei = enc.encodeInto("abc🚀z", dest);
		// "abc" = 3 bytes, "🚀" = 4 bytes (doesn't fit in 6), so read=3, written=3
		if (ei.read !== 3 || ei.written !== 3) throw new Error("encodeInto: " + JSON.stringify(ei));

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestPhaseA2BigInt(t *testing.T) {
	got := evalA2Script(t, `(() => {
		const a = 123n;
		const h = 0x1fn;
		const b = 0b101n;
		const o = 0o77n;
		const u = 1_000_000n;
		if (typeof a !== "bigint") throw new Error("typeof");
		if (h !== 31n || b !== 5n || o !== 63n || u !== 1000000n) throw new Error("literals");

		// Arithmetic & huge >64-bit math
		const big = 2n ** 128n;
		if (big.toString() !== "340282366920938463463374607431768211456") throw new Error("2**128");
		if ((big + 1n - 1n) !== big) throw new Error("add/sub");
		if ((100n * 3n) !== 300n || (10n / 3n) !== 3n || (-10n / 3n) !== -3n) throw new Error("mul/div");
		if ((10n % 3n) !== 1n || (-10n % 3n) !== -1n) throw new Error("mod");
		if ((-a) !== -123n || (~5n) !== -6n) throw new Error("unary");
		if ((0xf0n & 0x3cn) !== 0x30n || (0xf0n | 0x0fn) !== 0xffn || (0xffn ^ 0x0fn) !== 0xf0n) throw new Error("bitwise");
		if ((1n << 64n) !== 18446744073709551616n || (18446744073709551616n >> 64n) !== 1n) throw new Error("shifts");

		// Comparisons & loose/strict equality
		if (!(1n < 2n && 2n <= 2n && 3n > 2n && 3n >= 3n)) throw new Error("cmp bigint");
		if (!(1n < 1.5 && 2n > 1.5 && 1n == 1 && 1n !== 1 && 1n != 2)) throw new Error("cmp number");
		if (!(0n == false && 1n == true && 42n == "42")) throw new Error("loose eq");
		if (Boolean(0n) !== false || Boolean(1n) !== true) throw new Error("truthiness");

		// BigInt() conversion & toString(radix)
		if (BigInt("0xff") !== 255n || BigInt(-42) !== -42n || BigInt(true) !== 1n) throw new Error("BigInt()");
		if ((255n).toString(16) !== "ff" || (10n).toString(2) !== "1010") throw new Error("toString radix");

		// Strict ECMAScript TypeErrors on mixing BigInt & Number
		const mustThrowTypeError = (fn, label) => {
			let ok = false;
			try { fn(); } catch (e) { ok = e instanceof TypeError; }
			if (!ok) throw new Error("expected TypeError for " + label);
		};
		mustThrowTypeError(() => 1n + 1, "1n + 1");
		mustThrowTypeError(() => 1n - 1, "1n - 1");
		mustThrowTypeError(() => 1n * 2, "1n * 2");
		mustThrowTypeError(() => 1n / 2, "1n / 2");
		mustThrowTypeError(() => 1n | 1, "1n | 1");
		mustThrowTypeError(() => +1n, "+1n");
		mustThrowTypeError(() => 1n >>> 1n, ">>>");
		mustThrowTypeError(() => JSON.stringify(1n), "JSON.stringify(1n)");
		mustThrowTypeError(() => new BigInt(1), "new BigInt");

		// RangeError on division by zero & negative exponent
		let divZero = false;
		try { const _ = 1n / 0n; } catch (e) { divZero = e instanceof RangeError; }
		let negExp = false;
		try { const _ = 2n ** -1n; } catch (e) { negExp = e instanceof RangeError; }
		if (!divZero || !negExp) throw new Error("expected RangeError");

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestPhaseA2AsyncGeneratorForAwaitPromiseAny(t *testing.T) {
	got := evalA2Async(t, `
		async function* counter(n: number) {
			for (let i = 1; i <= n; i++) {
				const v = await Promise.resolve(i * 10);
				yield v;
			}
			return "done";
		}

		// 1. for await..of over async generator
		const items = [];
		for await (const x of counter(3)) {
			items.push(x);
		}
		if (items.join(",") !== "10,20,30") throw new Error("for await async gen: " + items.join(","));

		// 2. for await..of over sync iterable of Promises
		const syncItems = [];
		for await (const x of [1, Promise.resolve(2), 3]) {
			syncItems.push(x);
		}
		if (syncItems.join(",") !== "1,2,3") throw new Error("for await sync: " + syncItems.join(","));

		// 3. async generator expression + .next(sent) + .return() + .throw()
		const genExpr = async function*() {
			try {
				const a = yield 1;
				const b = yield a + 10;
				return b;
			} catch (e) {
				yield "caught:" + e;
			}
		};
		const g1 = genExpr();
		const r1 = await g1.next();
		const r2 = await g1.next(5);
		const r3 = await g1.return(99);
		const r4 = await g1.next();
		if (r1.value !== 1 || r1.done !== false || r2.value !== 15 || r3.value !== 99 || r3.done !== true || r4.done !== true) {
			throw new Error("gen next/return mismatch");
		}

		const g2 = genExpr();
		await g2.next();
		const rt = await g2.throw("boom");
		if (rt.value !== "caught:boom" || rt.done !== false) throw new Error("gen throw: " + JSON.stringify(rt));

		// 4. Concurrent queued .next() calls (FIFO)
		const g3 = counter(3);
		const [q1, q2, q3, q4] = await Promise.all([g3.next(), g3.next(), g3.next(), g3.next()]);
		if (q1.value !== 10 || q2.value !== 20 || q3.value !== 30 || q4.value !== "done" || q4.done !== true) {
			throw new Error("FIFO queue mismatch");
		}

		// 5. Class async *method()
		class Stream {
			async *values() {
				yield await Promise.resolve("a");
				yield await Promise.resolve("b");
			}
		}
		const clsOut = [];
		for await (const v of new Stream().values()) clsOut.push(v);
		if (clsOut.join(",") !== "a,b") throw new Error("class async gen: " + clsOut.join(","));

		// 6. AggregateError & Promise.any
		const ae = new AggregateError(["e1", "e2"], "multi");
		if (!(ae instanceof Error) || !(ae instanceof AggregateError) || ae.name !== "AggregateError" || ae.message !== "multi" || ae.errors.join(",") !== "e1,e2") {
			throw new Error("AggregateError props");
		}

		const firstOk = await Promise.any([Promise.reject("no"), Promise.resolve("yes"), Promise.resolve("later")]);
		if (firstOk !== "yes") throw new Error("Promise.any fulfilled: " + firstOk);

		let allRejErr = null;
		try {
			await Promise.any([Promise.reject("r1"), Promise.reject("r2")]);
		} catch (e) {
			allRejErr = e;
		}
		if (!(allRejErr instanceof AggregateError) || allRejErr.errors.join(",") !== "r1,r2") {
			throw new Error("Promise.any all rejected");
		}

		let emptyRej = null;
		try {
			await Promise.any([]);
		} catch (e) {
			emptyRej = e;
		}
		if (!(emptyRej instanceof AggregateError) || emptyRej.errors.length !== 0) {
			throw new Error("Promise.any empty");
		}

		return "ok";
	`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestPhaseA2URLAndStructuredClone(t *testing.T) {
	got := evalA2Script(t, `(() => {
		const u = new URL("/api/v1/items?a=1&b=2&a=3#top", "https://Example.COM:8443");
		if (u.protocol !== "https:") throw new Error("protocol: " + u.protocol);
		if (u.hostname !== "example.com") throw new Error("hostname: " + u.hostname);
		if (u.port !== "8443") throw new Error("port: " + u.port);
		if (u.host !== "example.com:8443") throw new Error("host: " + u.host);
		if (u.origin !== "https://example.com:8443") throw new Error("origin: " + u.origin);
		if (u.pathname !== "/api/v1/items") throw new Error("pathname: " + u.pathname);
		if (u.search !== "?a=1&b=2&a=3") throw new Error("search: " + u.search);
		if (u.hash !== "#top") throw new Error("hash: " + u.hash);
		if (u.toString() !== u.href || u.toJSON() !== u.href) throw new Error("toString/toJSON");

		// searchParams operations & live sync
		const sp = u.searchParams;
		if (sp.get("a") !== "1" || sp.getAll("a").join(",") !== "1,3" || !sp.has("b") || sp.has("z")) {
			throw new Error("sp get/getAll/has");
		}
		sp.set("a", "9");
		sp.append("c", "hello world");
		sp.delete("b");
		if (sp.get("a") !== "9" || sp.getAll("a").length !== 1 || sp.has("b")) throw new Error("sp mutations");
		if (u.search !== "?a=9&c=hello+world") throw new Error("url live sync: " + u.search);

		const keys = [...sp.keys()].join(",");
		const vals = [...sp.values()].join(",");
		const ents = [...sp].map(([k, v]) => k + "=" + v).join(";");
		if (keys !== "a,c" || vals !== "9,hello world" || ents !== "a=9;c=hello world") {
			throw new Error("sp iterators: " + ents);
		}

		const sp2 = new URLSearchParams({ x: "1", y: "2" });
		if (sp2.get("x") !== "1" || sp2.get("y") !== "2") throw new Error("sp from object");

		let badUrl = false;
		try { new URL("not-a-url"); } catch (e) { badUrl = e instanceof TypeError; }
		if (!badUrl) throw new Error("invalid URL should throw TypeError");

		// structuredClone: deep copy, types, cycles, shared buffers, rejections
		const buf = new ArrayBuffer(4);
		const ta1 = new Uint8Array(buf);
		ta1.set([1, 2, 3, 4]);
		const orig = {
			num: 42,
			bi: 999999999999999999999999n,
			arr: [1, { k: "v" }],
			date: new Date(1700000000000),
			re: /abc/gi,
			map: new Map([["a", 1]]),
			set: new Set([10, 20]),
			ta: ta1,
			ta2: new Uint8Array(buf, 1, 2),
		};
		orig.self = orig;

		const cl = structuredClone(orig);
		if (cl === orig || cl.self !== cl) throw new Error("cycle preservation");
		if (cl.bi !== 999999999999999999999999n) throw new Error("clone bigint");
		if (cl.date.getTime() !== 1700000000000 || cl.date === orig.date) throw new Error("clone date");
		if (cl.re.source !== "abc" || cl.re.flags !== "gi" || cl.re === orig.re) throw new Error("clone regexp");
		if (cl.map.get("a") !== 1 || cl.map === orig.map) throw new Error("clone map");
		if (!cl.set.has(20) || cl.set === orig.set) throw new Error("clone set");
		if (cl.ta.join(",") !== "1,2,3,4" || cl.ta.buffer === orig.ta.buffer) throw new Error("clone typedarray");
		if (cl.ta2.buffer !== cl.ta.buffer) throw new Error("shared buffer inside clone");
		cl.ta[1] = 99;
		if (orig.ta[1] !== 2 || cl.ta2[0] !== 99) throw new Error("clone buffer independence + internal sharing");

		let fnCloneErr = false;
		try { structuredClone(() => {}); } catch (e) { fnCloneErr = e instanceof TypeError; }
		let symCloneErr = false;
		try { structuredClone(Symbol("x")); } catch (e) { symCloneErr = e instanceof TypeError; }
		if (!fnCloneErr || !symCloneErr) throw new Error("structuredClone must reject fn/symbol");

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestPhaseA2MemoryLimitEnforcement(t *testing.T) {
	// Huge ArrayBuffer must hit ErrOutOfMemory
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024 // 256 KiB
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v.Eval(`new ArrayBuffer(512 * 1024)`, compiler.CompileOptions{})
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory for huge ArrayBuffer, got %v", err)
	}

	// Huge BigInt shift / exponentiation must hit ErrOutOfMemory
	v2, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v2.Eval(`1n << 10000000n`, compiler.CompileOptions{})
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory for huge BigInt shift, got %v", err)
	}

	v3, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v3.Eval(`2n ** 10000000n`, compiler.CompileOptions{})
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory for huge BigInt exp, got %v", err)
	}
}

func TestPhaseA2GCStressAndBaseImageClone(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 512 * 1024 // tight 512 KiB heap to force frequent GC compactions
	base, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	v, err := vm.NewFromBase(base, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	res, err := v.Eval(`(() => {
		let total = 0n;
		const enc = new TextEncoder();
		const dec = new TextDecoder();
		for (let i = 0; i < 60; i++) {
			const buf = new Uint8Array(256);
			buf.fill(i & 0xff);
			const cloned = structuredClone({ buf, n: BigInt(i) * 1000000000000000000n });
			total += cloned.n + BigInt(cloned.buf[10]);
			const u = new URL("https://example.com/item?i=" + i);
			const s = dec.decode(enc.encode(u.searchParams.get("i")));
			if (s !== String(i)) throw new Error("mismatch at " + i);
		}
		return total.toString();
	})()`, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("GC stress Eval failed: %v", err)
	}
	if !res.IsString() {
		t.Fatalf("expected string, got %v", res)
	}
	// sum(i=0..59) = 1770; 1770 * 1e18 + 1770 = 1770000000000000001770
	want := "1770000000000000001770"
	got := v.Arena().ReadString(res.RefOffset())
	if got != want {
		t.Fatalf("GC stress result = %q, want %q", got, want)
	}
	if v.Arena().GCCount() == 0 {
		t.Logf("note: GC count was 0 (heap used=%d)", v.Arena().UsedBytes())
	}
}
