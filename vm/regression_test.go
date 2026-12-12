package vm_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestRegression_P0_DeterministicJSONParse(t *testing.T) {
	// Include many keys so Go map randomization would certainly scramble order
	// if json.Unmarshal into map[string]any were used.
	src := `
		const raw = '{"z":1,"a":2,"m":3,"b":4,"y":5,"c":6,"nested":{"k3":true,"k1":null,"k2":[10,20,{"q":"x","p":"y"}]}}';
		const obj = JSON.parse(raw);
		JSON.stringify({
			keys: Object.keys(obj),
			nestedKeys: Object.keys(obj.nested),
			deepKeys: Object.keys(obj.nested.k2[2]),
			roundtrip: JSON.stringify(obj),
		});
	`
	var firstOut any
	var firstUsed uint32
	for run := 0; run < 20; run++ {
		v, err := vm.New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("run %d: vm.New: %v", run, err)
		}
		got, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("run %d: EvalJSON: %v", run, err)
		}
		used := v.Arena().UsedBytes()
		if run == 0 {
			firstOut = got
			firstUsed = used
		} else {
			if !reflect.DeepEqual(got, firstOut) {
				t.Fatalf("run %d: nondeterministic JSON.parse output:\n got: %v\nwant: %v", run, got, firstOut)
			}
			if used != firstUsed {
				t.Fatalf("run %d: nondeterministic arena UsedBytes: got %d, want %d", run, used, firstUsed)
			}
		}
	}
	want := `{"keys":["z","a","m","b","y","c","nested"],"nestedKeys":["k3","k1","k2"],"deepKeys":["q","p"],"roundtrip":"{\"z\":1,\"a\":2,\"m\":3,\"b\":4,\"y\":5,\"c\":6,\"nested\":{\"k3\":true,\"k1\":null,\"k2\":[10,20,{\"q\":\"x\",\"p\":\"y\"}]}}"}`
	if firstOut != want {
		t.Fatalf("unexpected JSON.parse result:\n got: %v\nwant: %v", firstOut, want)
	}

	// Verify MaxJSONDepth and syntax errors still work.
	cfg := libcm.DefaultConfig()
	cfg.MaxJSONDepth = 4
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	gotErr, err := v.EvalJSON(`(() => { try { JSON.parse("[[[[[1]]]]]"); return "ok"; } catch (e) { return e.name; } })()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("depth check failed: %v", err)
	}
	if gotErr != "RangeError" {
		t.Fatalf("expected RangeError on deep JSON, got %v", gotErr)
	}
	gotSyn, err := v.EvalJSON(`(() => { try { JSON.parse('{"a":1} trailing'); return "ok"; } catch (e) { return e.name; } })()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("syntax check failed: %v", err)
	}
	if gotSyn != "SyntaxError" {
		t.Fatalf("expected SyntaxError on trailing JSON tokens, got %v", gotSyn)
	}
}

func TestRegression_P0_AbruptCompletionsAndFinally(t *testing.T) {
	// 1. continue crossing finally
	got := evalJSONHelper(t, `
		let result = [];
		for (let i = 0; i < 3; i++) {
			try {
				if (i === 1) continue;
				result.push(i);
			} finally {
				result.push("F");
			}
		}
		result;
	`)
	want := []any{float64(0), "F", "F", float64(2), "F"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("continue crossing finally: got %#v, want %#v", got, want)
	}

	// 2. break crossing nested finally (inner then outer finalizer execute)
	got = evalJSONHelper(t, `
		let log = [];
		for (let i = 0; i < 3; i++) {
			try {
				try {
					if (i === 1) break;
					log.push(i);
				} finally {
					log.push("inner");
				}
			} finally {
				log.push("outer");
			}
		}
		log;
	`)
	want = []any{float64(0), "inner", "outer", "inner", "outer"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("break crossing nested finally: got %#v, want %#v", got, want)
	}

	// 3. return 1 through nested normal finally followed by return 2 -> 2
	got = evalJSONHelper(t, `
		function f() {
			try {
				return 1;
			} finally {
				try {
					// normal completion
				} finally {
					// inner finalizer must NOT consume outer return 1
				}
				return 2;
			}
		}
		f();
	`)
	if got != float64(2) {
		t.Fatalf("return through nested normal finally: got %#v, want 2", got)
	}

	// 4. return 1 overridden by finally { return 2; } -> 2
	got = evalJSONHelper(t, `
		function g() {
			try {
				return 1;
			} finally {
				return 2;
			}
		}
		g();
	`)
	if got != float64(2) {
		t.Fatalf("return overridden by finally: got %#v, want 2", got)
	}

	// 5. break from inside catch still runs finally, and break inside finally overrides pending return
	got = evalJSONHelper(t, `
		function h() {
			let log = [];
			for (let i = 0; i < 2; i++) {
				try {
					throw "err";
				} catch (e) {
					log.push("catch");
					break;
				} finally {
					log.push("fin");
				}
			}
			for (let j = 0; j < 2; j++) {
				try {
					return "should-not-return";
				} finally {
					log.push("override");
					break;
				}
			}
			return log;
		}
		h();
	`)
	want = []any{"catch", "fin", "override"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("catch-break & finally-break: got %#v, want %#v", got, want)
	}
}

func TestRegression_P1_VarHoistingAndRedeclaration(t *testing.T) {
	// Read var before declaration -> undefined (not ReferenceError)
	got := evalJSONHelper(t, `
		function f() {
			const before = x;
			var x = 42;
			return [before === undefined, x];
		}
		f();
	`)
	want := []any{true, float64(42)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("var hoisting: got %#v, want %#v", got, want)
	}

	// Repeated bare var declaration preserves existing value (and captured closure box)
	got = evalJSONHelper(t, `
		function g() {
			var x = 42;
			const read = () => x;
			var x;
			var y = 1;
			var y = 2;
			return [x, read(), y];
		}
		g();
	`)
	want = []any{float64(42), float64(42), float64(2)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("var redeclaration: got %#v, want %#v", got, want)
	}
}

func TestRegression_P1_NonterminalSwitchDefault(t *testing.T) {
	// Middle default before later matching case
	got := evalJSONHelper(t, `
		function run(v) {
			let result = "";
			switch (v) {
				case 1:
					result = "one";
					break;
				default:
					result = "default";
					break;
				case 2:
					result = "two";
					break;
			}
			return result;
		}
		[run(1), run(2), run(99)];
	`)
	want := []any{"one", "two", "default"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("nonterminal switch default (middle): got %#v, want %#v", got, want)
	}

	// Leading default before all cases
	got = evalJSONHelper(t, `
		function run2(v) {
			let r = "";
			switch (v) {
				default:
					r = "def";
					break;
				case 10:
					r = "ten";
					break;
			}
			return r;
		}
		[run2(10), run2(0)];
	`)
	want = []any{"ten", "def"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("nonterminal switch default (leading): got %#v, want %#v", got, want)
	}
}

func TestRegression_P1_PostfixUpdateAt2Pow53(t *testing.T) {
	got := evalJSONHelper(t, `
		const obj = { x: 9007199254740992 };
		const oldProp = obj.x++;
		const arr = [9007199254740992];
		const oldElem = arr[0]++;
		[oldProp, obj.x, oldElem, arr[0]];
	`)
	p := float64(9007199254740992)
	want := []any{p, p, p, p}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("postfix update at 2^53: got %#v, want %#v", got, want)
	}
}

func TestRegression_P1_NullishLogicalMixing(t *testing.T) {
	invalid := []string{
		`a ?? b || c;`,
		`a && b ?? c;`,
		`a ?? b && c;`,
		`a || b && c ?? d;`,
	}
	for _, src := range invalid {
		_, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for %q, got %v", src, err)
		}
	}

	got := evalJSONHelper(t, `
		const a = null, b = 0, c = 5;
		[(a ?? b) || c, (c && (a ?? 7)), (a ?? (b && c))];
	`)
	want := []any{float64(5), float64(7), float64(0)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parenthesized nullish/logical: got %#v, want %#v", got, want)
	}
}

func TestRegression_P1_ClosureBeforeRepeatedBlockDecl(t *testing.T) {
	got := evalJSONHelper(t, `
		const readers = [];
		for (let i = 0; i < 2; i++) {
			readers.push(() => x);
			let x = i;
		}
		[readers[0](), readers[1]()];
	`)
	want := []any{float64(0), float64(1)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("closure before repeated block decl: got %#v, want %#v", got, want)
	}
}

func TestRegression_P1_RegExpUTF16LastIndexAndSticky(t *testing.T) {
	// Surrogate pair emoji '😀' is 2 UTF-16 code units (4 UTF-8 bytes),
	// 'é' is 1 UTF-16 code unit (2 UTF-8 bytes).
	got := evalJSONHelper(t, `
		const s = "😀éa😀b";
		const re = /[a-z]/g;
		const m1 = re.exec(s);
		const li1 = re.lastIndex;
		const m2 = re.exec(s);
		const li2 = re.lastIndex;
		const m3 = re.exec(s);
		const li3 = re.lastIndex;
		[m1[0], li1, m2[0], li2, m3, li3];
	`)
	// "😀" (0..2), "é" (2..3), "a" (3..4) -> li1=4; "😀" (4..6), "b" (6..7) -> li2=7; null -> li3=0
	want := []any{"a", float64(4), "b", float64(7), nil, float64(0)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RegExp UTF-16 lastIndex: got %#v, want %#v", got, want)
	}

	// Sticky flag 'y' must only match at exact lastIndex, not skip ahead.
	got = evalJSONHelper(t, `
		const re = /foo/y;
		const isSticky = re.sticky;
		const t1 = re.test("barfoo"); // false: not at index 0
		re.lastIndex = 3;
		const t2 = re.test("barfoo"); // true: starts at index 3
		const liAfter = re.lastIndex; // 6
		const e1 = re.exec("barfoo"); // null (at index 6)
		const liReset = re.lastIndex; // 0
		[isSticky, t1, t2, liAfter, e1, liReset];
	`)
	want = []any{true, false, true, float64(6), nil, float64(0)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RegExp sticky flag: got %#v, want %#v", got, want)
	}
}

func TestRegression_P1_CompileTimeStableProtoID(t *testing.T) {
	src := `
		function a() {
			function b() { return 1; }
			return b();
		}
		function c() { return 2; }
		a() + c();
	`
	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if unit.Main.ProtoID != 0 {
		t.Fatalf("Main.ProtoID = %d, want 0", unit.Main.ProtoID)
	}
	if len(unit.Main.ChildFuncs) != 2 {
		t.Fatalf("expected 2 top-level children, got %d", len(unit.Main.ChildFuncs))
	}
	if unit.Main.ChildFuncs[0].ProtoID != 1 {
		t.Fatalf("a.ProtoID = %d, want 1", unit.Main.ChildFuncs[0].ProtoID)
	}
	if unit.Main.ChildFuncs[0].ChildFuncs[0].ProtoID != 2 {
		t.Fatalf("b.ProtoID = %d, want 2", unit.Main.ChildFuncs[0].ChildFuncs[0].ProtoID)
	}
	if unit.Main.ChildFuncs[1].ProtoID != 3 {
		t.Fatalf("c.ProtoID = %d, want 3", unit.Main.ChildFuncs[1].ProtoID)
	}
}

func TestRegression_P0_PinArgsInOpNewAndBindUnderGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 96 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
		function Box(a, b, c) {
			this.sum = a.val + ":" + b.val + ":" + c.val;
		}
		function combine(x, y, z) {
			return this.tag + ":" + x.v + ":" + y.v + ":" + z.v;
		}
		const out = [];
		for (let i = 0; i < 250; i++) {
			// Allocate transient garbage to force frequent mark-compact GC during OpNew & bind.
			let trash = { pad: "junk-" + i, arr: [i, i + 1, i + 2] };
			const b1 = new Box({ val: "a" + i }, { val: "b" + i }, { val: "c" + i });
			const BoundCtor = Box.bind(null, { val: "p" + i }, { val: "q" + i });
			const b2 = new BoundCtor({ val: "r" + i });
			const boundFn = combine.bind({ tag: "t" + i }, { v: "x" + i }, { v: "y" + i });
			const c1 = boundFn({ v: "z" + i });
			if (i === 249) {
				out.push(b1.sum, b2.sum, c1);
			}
		}
		out;
	`
	got, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	if v.Arena().GCCount() == 0 {
		t.Fatalf("expected GC cycles during tight-arena OpNew/bind stress, got GCCount=0")
	}
	want := []any{"a249:b249:c249", "p249:q249:r249", "t249:x249:y249:z249"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OpNew/bind under GC: got %#v, want %#v", got, want)
	}
}

func TestRegression_P0_PromiseCombinatorsUnderGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 128 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
		let lastAll = null;
		let lastSettled = null;
		for (let i = 0; i < 40; i++) {
			let junk = { k: "garbage-" + i, arr: [i, i + 1, i + 2, i + 3] };
			const resAll = await Promise.all([
				Promise.resolve({ id: "a" + i }),
				Promise.resolve({ id: "b" + i }),
				Promise.resolve({ id: "c" + i }),
			]);
			const resSettled = await Promise.allSettled([
				Promise.resolve({ ok: i }),
				Promise.reject({ err: i }),
				Promise.resolve({ ok2: i + 1 }),
			]);
			if (i === 39) {
				lastAll = resAll.map(x => x.id).join(",");
				lastSettled = resSettled.map(x => x.status).join(",");
			}
		}
		return [lastAll, lastSettled];
	`
	got, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	if v.Arena().GCCount() == 0 {
		t.Fatalf("expected GC cycles during Promise.all/allSettled stress, got GCCount=0")
	}
	want := []any{"a39,b39,c39", "fulfilled,rejected,fulfilled"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Promise combinators under GC: got %#v, want %#v", got, want)
	}
}

func TestRegression_P1_UncatchableSignalsInIterators(t *testing.T) {
	// 1. exit() inside yield* custom iterator .return() during generator.throw() must not turn into TypeError.
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("exit", func(vm *vm.VM, args []value.Value) (value.Value, error) {
		code := 0
		if len(args) > 0 && args[0].IsNumber() {
			code = int(args[0].AsFloat64())
		}
		return value.Undefined(), vm.RequestExit(code)
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}
	srcExit := `
		const inner = {
			next() { return { value: 1, done: false }; },
			return() { exit(42); }
		};
		function* gen() {
			yield* inner;
		}
		const g = gen();
		g.next();
		try {
			g.throw("boom");
		} catch (e) {
			throw new Error("should not catch exit: " + e.message);
		}
	`
	status, _, err := v.RunAsync(srcExit, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || status != vm.StatusDone {
		t.Fatalf("expected clean exit without error, got status=%v err=%v", status, err)
	}
	if !v.Exited() || v.ExitCode() != 42 {
		t.Fatalf("expected Exited=true ExitCode=42, got %v %d", v.Exited(), v.ExitCode())
	}

	// 2. ErrOutOfFuel inside yield* custom iterator .return() must propagate as StatusOutOfFuel.
	vFuel, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	vFuel.ResetFuel(500)
	srcFuel := `
		const inner = {
			next() { return { value: 1, done: false }; },
			return() { while (true) {} }
		};
		function* gen() {
			yield* inner;
		}
		const g = gen();
		g.next();
		try {
			g.throw("boom");
		} catch (e) {
			throw new Error("should not catch OOF: " + e.message);
		}
	`
	stFuel, _, errFuel := vFuel.RunAsync(srcFuel, compiler.CompileOptions{Mode: compiler.ModeScript})
	if stFuel != vm.StatusOutOfFuel || !errors.Is(errFuel, libcm.ErrOutOfFuel) {
		t.Fatalf("expected StatusOutOfFuel/ErrOutOfFuel, got status=%v err=%v", stFuel, errFuel)
	}

	// 3. ErrOutOfFuel during createIterator (.next property lookup) must propagate instead of TypeError.
	sawOOF := false
	for limit := uint64(1); limit <= 60; limit++ {
		vIter, err := vm.New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("vm.New: %v", err)
		}
		vIter.ResetFuel(limit)
		srcIter := `
			const obj = { a: 1 };
			try {
				for (const x of obj) {}
			} catch (e) {
				"caught:" + e.name;
			}
		`
		st, _, runErr := vIter.RunAsync(srcIter, compiler.CompileOptions{Mode: compiler.ModeScript})
		if st == vm.StatusOutOfFuel {
			sawOOF = true
		}
		if runErr != nil && !errors.Is(runErr, libcm.ErrOutOfFuel) {
			t.Fatalf("limit=%d expected ErrOutOfFuel, got status=%v err=%v", limit, st, runErr)
		}
	}
	if !sawOOF {
		t.Fatalf("expected at least one StatusOutOfFuel across fuel sweep")
	}
}

func TestRegression_P2_SettledPromiseObjOffRemappedOnGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 96 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("gcNow", func(vm *vm.VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	src := `
		const junk = { big: "x".repeat(500) };
		const settled = Promise.resolve("kept-value");
		// Drop junk and allocate new garbage so settled promise moves during compaction.
		let tmp = { a: "y".repeat(400) };
		gcNow();
		const res = await settled.then(v => v + "-after-gc");
		return res;
	`
	got, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	if got != "kept-value-after-gc" {
		t.Fatalf("got %#v, want kept-value-after-gc", got)
	}
}
