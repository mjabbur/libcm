package vm

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}

func TestSecurityPhase1_SEC01_ConfigAndProtoTree(t *testing.T) {
	cfg := libcm.DefaultConfig()
	if cfg.MaxSourceBytes != libcm.DefaultMaxSourceBytes {
		t.Fatalf("DefaultConfig().MaxSourceBytes = %d, want %d", cfg.MaxSourceBytes, libcm.DefaultMaxSourceBytes)
	}
	// Zero MaxSourceBytes must remain valid for backward compatibility with callers constructing Config{...}.
	cfgZero := libcm.Config{
		MemoryLimitBytes: 1 << 20,
		FuelLimit:        100_000,
		MaxCallDepth:     64,
		MaxJSONDepth:     32,
		MaxOutputBytes:   64 << 10,
	}
	if err := cfgZero.Validate(); err != nil {
		t.Fatalf("Config with MaxSourceBytes=0 should validate, got %v", err)
	}
	if cfgZero.EffectiveMaxSourceBytes() != libcm.DefaultMaxSourceBytes {
		t.Fatalf("EffectiveMaxSourceBytes() = %d, want %d", cfgZero.EffectiveMaxSourceBytes(), libcm.DefaultMaxSourceBytes)
	}
	cfgNeg := cfg
	cfgNeg.MaxSourceBytes = -1
	if err := cfgNeg.Validate(); err == nil {
		t.Fatalf("Config with MaxSourceBytes=-1 should fail Validate()")
	}

	// Enforce Config.MaxSourceBytes in VM.Eval.
	smallCfg := libcm.DefaultConfig()
	smallCfg.MaxSourceBytes = 128
	v, err := New(smallCfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := v.Eval(strings.Repeat(" ", 200)+"1;", compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("VM.Eval exceeding MaxSourceBytes: expected ErrSyntax, got %v", err)
	}

	// 200k parens through VM.Eval returns clean ErrSyntax without stack overflow.
	v2, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	parens := strings.Repeat("(", 200000) + "1" + strings.Repeat(")", 200000)
	if _, err := v2.Eval(parens, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("VM.Eval 200k parens: expected ErrSyntax, got %v", err)
	}

	// Direct registerProtoTree depth cap.
	root := &compiler.FuncProto{Name: "<root>"}
	cur := root
	for i := 0; i <= maxProtoTreeDepth+5; i++ {
		child := &compiler.FuncProto{Name: "c"}
		cur.ChildFuncs = append(cur.ChildFuncs, child)
		cur = child
	}
	if _, err := v2.registerProtoTree(root); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("registerProtoTree deep tree: expected ErrSyntax, got %v", err)
	}
}

func TestSecurityPhase1_SEC02_AddNameRefStraddleNoPanic(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var sb strings.Builder
	sb.WriteString("let l = 0;\n")
	for i := 0; i < 65535; i++ {
		sb.WriteString("l;")
	}
	sb.WriteString("l = 2;")
	if _, err := v.Eval(sb.String(), compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for 65536 addNameRef straddle, got %v", err)
	}
}

func TestSecurityPhase1_SEC03_BigIntShiftOverflowNoPanic(t *testing.T) {
	oomCases := []string{
		`1n << 9223372036854775807n`,
		`1n >> -9223372036854775807n`,
		`1n >> -9223372036854775808n`,
		`(-1n) << 9223372036854775807n`,
		`(-1n) >> -9223372036854775807n`,
	}
	for _, src := range oomCases {
		v, err := New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if !errors.Is(err, libcm.ErrOutOfMemory) {
			t.Fatalf("%s: expected ErrOutOfMemory, got %v", src, err)
		}
	}

	// Negative right-shift boundary & normal shifts still work accurately.
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := v.EvalJSON(`({
		negShlPos: (1n << -9223372036854775808n) === 0n,
		negShlNeg: ((-1n) << -9223372036854775808n) === -1n,
		okShl: (1n << 16n) === 65536n,
		okShr: (65536n >> 16n) === 1n,
		okShrNeg: (1n >> -16n) === 65536n
	})`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("normal BigInt shifts failed: %v", err)
	}
	got := mustJSON(t, res)
	if !strings.Contains(got, `"negShlPos":true`) ||
		!strings.Contains(got, `"negShlNeg":true`) ||
		!strings.Contains(got, `"okShl":true`) ||
		!strings.Contains(got, `"okShr":true`) ||
		!strings.Contains(got, `"okShrNeg":true`) {
		t.Fatalf("unexpected BigInt shift results: %s", got)
	}
}

func TestSecurityPhase1_SEC12_InternalSlotProtection(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := v.EvalJSON(`(() => {
		// 1. class extends overwriting \x00gid on a live Generator
		function* gen() { yield 42; yield 99; }
		const g = gen();
		class Base { constructor(target) { return target; } }
		class EvilGen extends Base {
			["\x00gid"] = 999999;
			get ["\x00gid"]() { return 123; }
		}
		new EvilGen(g);
		const step1 = g.next().value;
		const step2 = g.next().value;

		// 2. class extends overwriting \x00vlen / \x00vbuf on a live Uint8Array
		const u8 = new Uint8Array([10, 20, 30, 40]);
		class EvilTA extends Base {
			["\x00vlen"] = 999999;
			["\x00voff"] = 12345;
		}
		new EvilTA(u8);
		const taLen = u8.length;
		const taByteOff = u8.byteOffset;

		// 3. __defineGetter__ cannot overwrite internal slot
		u8.__defineGetter__("\x00vlen", () => 888888);
		const taLenAfterGetter = u8.length;

		// 4. Object.fromEntries / Object.groupBy / object literal method / proxy spread cannot forge \x00gid
		const forged1 = Object.fromEntries([["\x00gid", 0]]);
		const forged2 = Object.groupBy([1], () => "\x00gid");
		const forged3 = { ["\x00gid"]() {} };
		const p = new Proxy({}, {
			ownKeys() { return ["\x00gid"]; },
			getOwnPropertyDescriptor() { return { enumerable: true, configurable: true, value: 0 }; },
			get() { return 0; }
		});
		const forged4 = { ...p };
		let forgedRejected = 0;
		for (const f of [forged1, forged2, forged3, forged4]) {
			try {
				Object.getPrototypeOf(g).next.call(f);
			} catch (e) {
				if (e instanceof TypeError) forgedRejected++;
			}
		}

		// 5. Legitimate private fields and private accessors still work!
		class WithPriv {
			#val = 10;
			get #doubled() { return this.#val * 2; }
			set #doubled(v) { this.#val = v / 2; }
			test() {
				this.#doubled = 84;
				return this.#doubled;
			}
		}
		const privOk = new WithPriv().test() === 84;

		return { step1, step2, taLen, taByteOff, taLenAfterGetter, forgedRejected, privOk };
	})()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("SEC-12 test failed: %v", err)
	}
	want := `{"forgedRejected":4,"privOk":true,"step1":42,"step2":99,"taByteOff":0,"taLen":4,"taLenAfterGetter":4}`
	if got := mustJSON(t, res); got != want {
		t.Fatalf("SEC-12 got %s, want %s", got, want)
	}
}

func TestSecurityPhase1_SEC13_TextEncoderEncodeIntoImmutable(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := v.EvalJSON(`(() => {
		const ab = new ArrayBuffer(8);
		const view = new Uint8Array(ab);
		view[0] = 65; view[1] = 66;
		const imm = ab.transferToImmutable();
		const immView = new Uint8Array(imm);
		const enc = new TextEncoder();
		let threwTypeError = false;
		try {
			enc.encodeInto("XYZ", immView);
		} catch (e) {
			threwTypeError = e instanceof TypeError;
		}
		// Mutable buffer still works normally.
		const mut = new Uint8Array(8);
		const stats = enc.encodeInto("Hi", mut);
		return {
			threwTypeError,
			unchanged0: immView[0],
			unchanged1: immView[1],
			mutWritten: stats.written,
			mutByte0: mut[0],
			mutByte1: mut[1],
		};
	})()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("SEC-13 test failed: %v", err)
	}
	want := `{"mutByte0":72,"mutByte1":105,"mutWritten":2,"threwTypeError":true,"unchanged0":65,"unchanged1":66}`
	if got := mustJSON(t, res); got != want {
		t.Fatalf("SEC-13 got %s, want %s", got, want)
	}
}

func TestSecurityPhase1_SEC19_BindChainIterative(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := v.EvalJSON(`(() => {
		// 1. 5000-deep .bind() chain must throw catchable RangeError (no Go stack overflow).
		let f = function() { return 1; };
		for (let i = 0; i < 5000; i++) {
			f = f.bind(null);
			Object.defineProperty(f, "name", { value: "" });
		}
		let callErr = "";
		try { f(); } catch (e) { callErr = e.name; }

		let newErr = "";
		try { new f(); } catch (e) { newErr = e.name; }

		let mapErr = "";
		try { [1].map(f); } catch (e) { mapErr = e.name; }

		let instErr = "";
		try { ({}) instanceof f; } catch (e) { instErr = e.name; }

		let reflectErr = "";
		try { Reflect.construct(f, []); } catch (e) { reflectErr = e.name; }

		let superErr = "";
		try {
			f.prototype = {};
			class Sub extends f { constructor() { super(); } }
			new Sub();
		} catch (e) { superErr = e.name; }

		// 2. Legitimate multi-hop .bind() preserves exact this, arg order, and new.target.
		function collect(a, b, c, d) {
			return [this ? this.tag : null, a, b, c, d].join(":");
		}
		const b1 = collect.bind({ tag: "t1" }, "a1");
		const b2 = b1.bind({ tag: "t2" }, "a2");
		const b3 = b2.bind({ tag: "t3" }, "a3");
		const boundCall = b3("a4");

		function Ctor(a, b, c) {
			this.vals = [a, b, c].join(",");
			this.isCtor = new.target === Ctor;
		}
		const c1 = Ctor.bind(null, 1);
		const c2 = c1.bind(null, 2);
		const inst = new c2(3);

		return {
			callErr,
			newErr,
			mapErr,
			instErr,
			reflectErr,
			superErr,
			boundCall,
			ctorVals: inst.vals,
			ctorNT: inst.isCtor,
		};
	})()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("SEC-19 test failed: %v", err)
	}
	want := `{"boundCall":"t1:a1:a2:a3:a4","callErr":"RangeError","ctorNT":true,"ctorVals":"1,2,3","instErr":"RangeError","mapErr":"RangeError","newErr":"RangeError","reflectErr":"RangeError","superErr":"RangeError"}`
	if got := mustJSON(t, res); got != want {
		t.Fatalf("SEC-19 got %s, want %s", got, want)
	}
}

func TestSecurityPhase1_SEC20_YieldStarChainBounded(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := v.EvalJSON(`(() => {
		function* leaf() { yield 777; }
		function* wrap(inner) { yield* inner; }

		// 1. 1000-deep yield* chain must throw catchable RangeError (no Go stack overflow).
		let g = leaf();
		for (let i = 0; i < 1000; i++) {
			g = wrap(g);
		}
		let deepErr = "";
		try {
			g.next();
		} catch (e) {
			deepErr = e.name;
		}

		// 2. Legitimate 20-deep yield* chain still works normally.
		let okG = leaf();
		for (let i = 0; i < 20; i++) {
			okG = wrap(okG);
		}
		const okVal = okG.next().value;
		const okDone = okG.next().done;

		return { deepErr, okVal, okDone };
	})()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("SEC-20 test failed: %v", err)
	}
	want := `{"deepErr":"RangeError","okDone":true,"okVal":777}`
	if got := mustJSON(t, res); got != want {
		t.Fatalf("SEC-20 got %s, want %s", got, want)
	}
	if v.nestingDepth != 0 {
		t.Fatalf("nestingDepth leaked after deep yield*: got %d, want 0", v.nestingDepth)
	}
}
