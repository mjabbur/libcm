package vm_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestJSONWave1C_ParseValidationAndFastPaths(t *testing.T) {
	src := `(() => {
		// 1. Escapes, surrogate pairs, lone surrogates, unescaped UTF-8
		const s = JSON.parse('"hello \\"world\\" \\\\ \\/ \\b\\f\\n\\r\\t \\u0041 \\uD83D\\uDE00 \\uD800 café 😀"');
		if (s !== 'hello "world" \\ / \b\f\n\r\t A 😀 \uD800 café 😀' ||
			s.charCodeAt(29) !== 0xD800 ||
			!JSON.stringify(s).includes('\\ud800')) {
			throw new Error("string mismatch: " + JSON.stringify(s));
		}

		// 2. Integer fast path, -0 preservation, float64 fallback, overflow
		const negZero = JSON.parse("-0");
		if (!Object.is(negZero, -0)) throw new Error("-0 not preserved");
		if (JSON.parse("0") !== 0 || Object.is(JSON.parse("0"), -0)) throw new Error("0 mismatch");
		if (JSON.parse("2147483647") !== 2147483647) throw new Error("int32 max");
		if (JSON.parse("-2147483648") !== -2147483648) throw new Error("int32 min");
		if (JSON.parse("2147483648") !== 2147483648) throw new Error("int32 overflow");
		if (JSON.parse("-2147483649") !== -2147483649) throw new Error("int32 underflow");
		if (JSON.parse("1e500") !== Infinity) throw new Error("1e500");
		if (JSON.parse("-1e500") !== -Infinity) throw new Error("-1e500");
		if (JSON.parse("1.25e2") !== 125) throw new Error("1.25e2");

		// 3. __proto__ as own data property (must not mutate Object.prototype or obj prototype)
		const protoObj = JSON.parse('{"__proto__":{"polluted":true},"x":1}');
		if (!Object.prototype.hasOwnProperty.call(protoObj, "__proto__")) throw new Error("__proto__ not own");
		if (Object.getPrototypeOf(protoObj) !== Object.prototype) throw new Error("prototype mutated");
		if (protoObj.__proto__.polluted !== true) throw new Error("__proto__ value mismatch");
		if (({}).polluted !== undefined) throw new Error("Object.prototype polluted");

		// 4. Reviver traversal
		const revived = JSON.parse('{"a":1,"b":[2,3],"c":{"d":4}}', function(k, v) {
			if (k === "a") return undefined;
			if (typeof v === "number") return v * 10;
			return v;
		});
		if (JSON.stringify(revived) !== '{"b":[20,30],"c":{"d":40}}') {
			throw new Error("reviver mismatch: " + JSON.stringify(revived));
		}

		// 5. Strict RFC 8259 invalid inputs -> SyntaxError
		const invalid = [
			"",
			"   ",
			"01",
			"-01",
			"00",
			"+1",
			"1.",
			".5",
			"1e",
			"1e+",
			"1e-",
			"-",
			'"unterminated',
			'"ctrl\nchar"',
			'"ctrl\tchar"',
			'"bad\\escape"',
			'"bad\\u123"',
			'"bad\\uZZZZ"',
			"\v1",
			"\f1",
			"\u00a01",
			"[1,]",
			'{"a":1,}',
			"{a:1}",
			"1 2",
			"tru",
			"fals",
			"nul",
		];
		for (const raw of invalid) {
			let threw = false;
			try {
				JSON.parse(raw);
			} catch (e) {
				threw = e && e.name === "SyntaxError";
			}
			if (!threw) throw new Error("expected SyntaxError for: " + JSON.stringify(raw));
		}
		return "ok";
	})()`

	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	got, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	if got != "ok" {
		t.Fatalf("got %v, want ok", got)
	}
}

func TestJSONWave1C_StringifyFeaturesAndBounds(t *testing.T) {
	src := `(() => {
		// 1. Escaping (<>& must NOT be escaped, control chars MUST be escaped)
		const esc = JSON.stringify({ k: '<tag attr="1">&\b\f\n\r\t\x00\x1f\\café😀' });
		if (esc !== '{"k":"<tag attr=\\"1\\">&\\b\\f\\n\\r\\t\\u0000\\u001f\\\\café😀"}') {
			throw new Error("esc mismatch: " + esc);
		}

		// 2. Getters (PropFlagAccessor), data props, omitted props
		let getterCalls = 0;
		const withGetter = {
			a: 1,
			skip: undefined,
			fn: () => {},
			get b() { getterCalls++; return this.a + 10; },
			c: "ok",
		};
		if (JSON.stringify(withGetter) !== '{"a":1,"b":11,"c":"ok"}' || getterCalls !== 1) {
			throw new Error("getter mismatch");
		}

		// 3. toJSON + replacer + space
		const withToJSON = {
			x: 5,
			toJSON(key) { return { key, val: this.x * 2 }; },
		};
		const formatted = JSON.stringify({ item: withToJSON }, ["item", "val"], 2);
		if (formatted !== '{\n  "item": {\n    "val": 10\n  }\n}') {
			throw new Error("formatted mismatch: " + formatted);
		}

		// 4. Function replacer with wrapper receiver & omitted property
		const replOut = JSON.stringify({ a: 1, b: 2 }, function(k, v) {
			if (k === "a") return undefined;
			if (k === "") return v;
			return v + 1;
		});
		if (replOut !== '{"b":3}') {
			throw new Error("replOut mismatch: " + replOut);
		}

		// 5. Proxy object and array
		const pObj = new Proxy({ a: 1, hidden: 2, c: 3 }, {
			ownKeys() { return ["a", "c"]; },
		});
		if (JSON.stringify(pObj) !== '{"a":1,"c":3}') {
			throw new Error("proxy obj mismatch: " + JSON.stringify(pObj));
		}
		const pArr = new Proxy([10, 20], {});
		if (JSON.stringify(pArr) !== '[10,20]') {
			throw new Error("proxy arr mismatch: " + JSON.stringify(pArr));
		}

		// 6. Circular structure -> TypeError
		const cyc = {};
		cyc.self = cyc;
		let cycErr = "";
		try { JSON.stringify(cyc); } catch (e) { cycErr = e.name; }
		if (cycErr !== "TypeError") throw new Error("expected TypeError for cycle, got " + cycErr);

		return "ok";
	})()`

	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	got, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	if got != "ok" {
		t.Fatalf("got %v, want ok", got)
	}

	// 7. MaxOutputBytes enforcement in JSON.stringify
	cfg := libcm.DefaultConfig()
	cfg.MaxOutputBytes = 32
	v2, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	gotMax, err := v2.EvalJSON(`(() => { try { JSON.stringify("012345678901234567890123456789012345"); return "ok"; } catch (e) { return e.name; } })()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON MaxOutputBytes: %v", err)
	}
	if gotMax != "RangeError" {
		t.Fatalf("expected RangeError for MaxOutputBytes, got %#v", gotMax)
	}

	// 8. Fuel exhaustion in JSON.parse
	cfgFuel := libcm.DefaultConfig()
	cfgFuel.FuelLimit = 50
	v3, err := vm.New(cfgFuel)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v3.Eval(`JSON.parse('{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9,"j":10}')`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel, got %v", err)
	}
}
