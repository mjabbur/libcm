package vm_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestPhase2BResourceSymbols(t *testing.T) {
	res, _ := evalScript(t, `
        const a = Symbol.dispose, b = Symbol.asyncDispose;
        const da = Object.getOwnPropertyDescriptor(Symbol, "dispose");
        const db = Object.getOwnPropertyDescriptor(Symbol, "asyncDispose");
        typeof a === "symbol" && typeof b === "symbol" && a !== b &&
        a.description === "Symbol.dispose" && b.description === "Symbol.asyncDispose" &&
        da.value === a && db.value === b &&
        !da.writable && !da.enumerable && !da.configurable &&
        !db.writable && !db.enumerable && !db.configurable;
    `)
	if !res.IsBool() || !res.AsBool() {
		t.Fatalf("resource symbol properties: got %v", res)
	}
}

func phase2BVM(t *testing.T, cfg libcm.Config) *vm.VM {
	t.Helper()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func phase2BRun(t *testing.T, v *vm.VM, mode compiler.CompileMode, src string) string {
	t.Helper()
	st, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: mode})
	if err != nil || st != vm.StatusDone {
		t.Fatalf("RunAsync = %s, %v; want done", st, err)
	}
	return v.ToString(val)
}

func TestPhase2BSuppressedError(t *testing.T) {
	res, v := evalScript(t, `
		const cause = {}, prior = {};
		const e = new SuppressedError(cause, prior, { toString() { return "message"; } });
		if (!(e instanceof Error) || e.name !== "SuppressedError" || e.message !== "message")
			throw new Error("constructor/prototype");
		for (const key of ["error", "suppressed", "message"]) {
			const d = Object.getOwnPropertyDescriptor(e, key);
			if (!d || d.enumerable || !d.configurable || !d.writable) throw new Error(key);
		}
		if (e.error !== cause || e.suppressed !== prior || Object.hasOwn(SuppressedError(), "message"))
			throw new Error("constructor arguments");
		const log = [];
		function resource(label, err) { return { [Symbol.dispose]() { log.push(label); throw err; } }; }
		try {
			using a = resource("a", cause), b = resource("b", undefined);
			throw prior;
		} catch (e) {
			if (!(e instanceof SuppressedError) || e.error !== cause ||
				!(e.suppressed instanceof SuppressedError) || e.suppressed.error !== undefined ||
				e.suppressed.suppressed !== prior) throw new Error("wrong suppression chain");
		}
		log.join(",");
	`)
	// Check the order separately from the structure of the error chain.
	if got, want := v.ToString(res), "b,a"; got != want {
		t.Fatalf("trace = %q, want %q", got, want)
	}
}

func TestPhase2BDisposableStack(t *testing.T) {
	res, v := evalScript(t, `
		const log = [], stack = new DisposableStack();
		const proto = DisposableStack.prototype;
		const disposed = Object.getOwnPropertyDescriptor(proto, "disposed").get;
		function expectError(Ctor, call) {
			try { call(); } catch (e) { if (e instanceof Ctor) return; throw e; }
			throw new Error("expected " + Ctor.name);
		}
		const r = {
			get [Symbol.dispose]() {
				log.push("get");
				return function() {
					if (this !== r) throw new Error("lost receiver");
					log.push("use");
				};
			}
		};
		if (stack.use(null) !== null || stack.use(undefined) !== undefined || stack.use(r) !== r)
			throw new Error("use return value");
		if (stack.adopt(42, x => log.push(x)) !== 42) throw new Error("adopt return value");
		stack.defer(() => {
			if (!moved.disposed) throw new Error("not disposed before invoking callback");
			moved.dispose();
			expectError(ReferenceError, () => moved.defer(() => {}));
			log.push("defer");
		});
		const moved = stack.move();
		if (!stack.disposed || moved.disposed || proto[Symbol.dispose] !== proto.dispose)
			throw new Error("move or alias");
		expectError(ReferenceError, () => stack.move());
		expectError(ReferenceError, () => stack.use(null));
		for (const method of [proto.dispose, proto.use, proto.adopt, proto.defer, proto.move, disposed]) {
			expectError(TypeError, () => method.call(Object.create(proto)));
			expectError(TypeError, () => method.call(new AsyncDisposableStack()));
		}
		expectError(TypeError, () => moved.use({ [Symbol.dispose]: 1 }));
		expectError(TypeError, () => moved.adopt(0, null));
		stack.dispose();
		moved[Symbol.dispose]();
		moved.dispose();
		log.join(",");
	`)
	if got, want := v.ToString(res), "get,defer,42,use"; got != want {
		t.Fatalf("trace = %q, want %q", got, want)
	}
}

func TestPhase2BAsyncDisposableStack(t *testing.T) {
	v := phase2BVM(t, libcm.DefaultConfig())
	got := phase2BRun(t, v, compiler.ModeAsyncFunction, `
		const log = [], stack = new AsyncDisposableStack();
		const proto = AsyncDisposableStack.prototype;
		function expectError(Ctor, call) {
			try { call(); } catch (e) { if (e instanceof Ctor) return; throw e; }
			throw new Error("expected " + Ctor.name);
		}
		if (stack.use(null) !== null || stack.use(undefined) !== undefined ||
			proto[Symbol.asyncDispose] !== proto.disposeAsync) throw new Error("use / alias");
		stack.defer(() => log.push("defer"));
		const r = {
			get [Symbol.asyncDispose]() { log.push("get async"); return null; },
			get [Symbol.dispose]() {
				log.push("get sync");
				return function() {
					if (this !== r) throw new Error("lost receiver");
					log.push("fallback");
					return { get then() { throw new Error("sync result was assimilated"); } };
				};
			}
		};
		if (stack.use(r) !== r) throw new Error("use changed identity");
		expectError(TypeError, () => stack.use({ [Symbol.asyncDispose]: 0, [Symbol.dispose]() {} }));
		const arg = {};
		if (stack.adopt(arg, async x => {
			if (x !== arg || !moved.disposed) throw new Error("adopt argument or disposed state");
			log.push("begin");
			await moved.disposeAsync(); // Re-entry must not wait for the in-flight disposal.
			log.push("end");
		}) !== arg) throw new Error("adopt changed identity");
		const moved = stack.move();
		if (!stack.disposed || moved.disposed) throw new Error("move failed");
		expectError(ReferenceError, () => stack.move());
		expectError(ReferenceError, () => stack.use(null));
		for (const method of [proto.use, proto.adopt, proto.defer, proto.move,
			Object.getOwnPropertyDescriptor(proto, "disposed").get]) {
			expectError(TypeError, () => method.call(new DisposableStack()));
		}
		let brandRejected = false;
		try { await proto.disposeAsync.call(Object.create(proto)); }
		catch (e) { brandRejected = e instanceof TypeError; }
		if (!brandRejected) throw new Error("expected rejected promise for bad receiver");
		await stack.disposeAsync();
		const done = moved[Symbol.asyncDispose]();
		log.push("caller");
		Promise.resolve().then(() => log.push("tick"));
		await done;
		await moved.disposeAsync();
		return log.join(",");
	`)
	if want := "get async,get sync,begin,caller,end,tick,fallback,defer"; got != want {
		t.Fatalf("trace = %q, want %q", got, want)
	}
}

func TestPhase2BUsingControlFlow(t *testing.T) {
	res, v := evalScript(t, `
		const log = [];
		const r = id => ({ id, [Symbol.dispose]() { log.push(this.id); } });
		const x = "outer";
		{
			try { x; } catch (e) { log.push(e.name); }
			using x = r("block");
			try { x = null; } catch (e) { log.push(e.name); }
		}
		log.push(x);
		switch (1) {
			case 1: { using x = r("case"); log.push("body"); }
			default: { using x = r("default"); }
		}
		class C { static { using x = r("static"); log.push("class"); } }
		let i = 0;
		for (using x = r("classic"); i < 2; ++i) { log.push(i); continue; }
		function* iter() { try { yield r("item1"); yield r("item2"); } finally { log.push("close"); } }
		const names = [];
		for (using x of iter()) { names.push(() => x.id); if (names.length === 2) break; }
		log.push(names[0](), names[1]());
		function* gen(id) {
			try { using x = r(id); yield 1; } finally { log.push("finally"); }
		}
		const a = gen("return"), b = gen("throw"), reason = {};
		if (a.next().value !== 1 || b.next().value !== 1) throw new Error("yield failed");
		const ret = a.return(7);
		if (!ret.done || ret.value !== 7) throw new Error("lost return");
		try { b.throw(reason); throw new Error("lost throw"); }
		catch (e) { if (e !== reason) throw e; }
		log.join(",");
	`)
	const want = "ReferenceError,TypeError,block,outer,body,case,default,class,static,0,1,classic,item1,item2,close,item1,item2,return,finally,throw,finally"
	if got := v.ToString(res); got != want {
		t.Fatalf("trace = %q, want %q", got, want)
	}
}

func TestPhase2BAwaitUsingControlFlow(t *testing.T) {
	v := phase2BVM(t, libcm.DefaultConfig())
	got := phase2BRun(t, v, compiler.ModeAsyncFunction, `
		const log = [];
		const r = n => ({ async [Symbol.asyncDispose]() { log.push("begin" + n); await 0; log.push("end" + n); } });
		async function* iter() {
			try { yield r(1); yield r(2); } finally { log.push("close"); }
		}
		for await (await using x of iter()) { if (log.length === 0) continue; break; }
		async function* holding(n) { await using x = r(n); yield n; }
		const a = holding(3), b = holding(4), reason = {};
		await a.next(); await b.next();
		const ret = await a.return(5);
		if (!ret.done || ret.value !== 5) throw new Error("lost return");
		try { await b.throw(reason); throw new Error("lost throw"); }
		catch (e) { if (e !== reason) throw e; }
		Promise.resolve().then(() => log.push("tick1")).then(() => log.push("tick2"));
		const aNull = (async () => {
			{ await using x = null, y = undefined; log.push("null-body"); }
			log.push("null-done");
		})();
		log.push("null-caller");
		await aNull;
		return log.join(",");
	`)
	if want := "begin1,end1,begin2,end2,close,begin3,end3,begin4,end4,null-body,null-caller,tick1,null-done,tick2"; got != want {
		t.Fatalf("trace = %q, want %q", got, want)
	}
}

func TestPhase2BTopLevelModuleDisposal(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) {
		if spec != "./resource.mjs" {
			return "", "", fmt.Errorf("unexpected import %q from %q", spec, ref)
		}
		return "resource.mjs", `
			export const log = [];
			using a = { [Symbol.dispose]() { log.push("sync"); } };
			await using b = { async [Symbol.asyncDispose]() { log.push("async-start"); await 0; log.push("async-end"); } };
			log.push("body");
		`, nil
	}
	v := phase2BVM(t, cfg)
	_, err := v.Eval(`import {log} from "./resource.mjs"; globalThis.trace = log.join(",");`,
		compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "main.mjs"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := phase2BRun(t, v, compiler.ModeScript, `globalThis.trace;`), "body,async-start,async-end,sync"; got != want {
		t.Fatalf("importer trace = %q, want %q", got, want)
	}
}

func TestPhase2BMovingGCDisposal(t *testing.T) {
	for _, tc := range []struct {
		name, use string
	}{
		{"using", `{ using a = resource(1), b = resource(2); }`},
		{"await using", `{ await using a = resource(1, true), b = resource(2); }`},
		{"DisposableStack", `const s = new DisposableStack(); s.use(resource(1)); s.use(resource(2)); s.move().dispose();`},
		{"AsyncDisposableStack", `const s = new AsyncDisposableStack(); s.use(resource(1, true)); s.use(resource(2)); await s.move().disposeAsync();`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := libcm.DefaultConfig()
			cfg.MemoryLimitBytes = 96 * 1024
			v := phase2BVM(t, cfg)
			if err := v.RegisterHostFunc("gcCount", func(v *vm.VM, _ []value.Value) (value.Value, error) {
				return value.Int32(int32(v.Arena().GCCount())), nil
			}); err != nil {
				t.Fatal(err)
			}
			v.SetGCZeal(7)
			const preamble = `
				const log = [];
				function churn() {
					const before = gcCount();
					for (let i = 0; i < 48; ++i) {
						const junk = { n: i, items: [i, i + 1, { text: "garbage" + i }] };
						if (junk.items[1] !== i + 1) throw new Error("corrupt allocation");
					}
					if (gcCount() <= before) throw new Error("no collection inside getter/callback");
				}
				function resource(id, useAsync = false) {
					return {
						id, payload: { text: "live" + id },
						get [Symbol.asyncDispose]() {
							churn();
							if (!useAsync) return null; // Exercise lookup of the sync method after moving GC.
							return async function() { await 0; churn(); log.push(this.payload.text); };
						},
						get [Symbol.dispose]() {
							churn();
							if (this.id !== id) throw new Error("stale getter receiver");
							return function() { churn(); log.push(this.payload.text); };
						}
					};
				}
			`
			if got, want := phase2BRun(t, v, compiler.ModeAsyncFunction, preamble+tc.use+`return log.join(",");`), "live2,live1"; got != want {
				t.Fatalf("trace = %q, want %q", got, want)
			}
		})
	}
}

func TestPhase2BFuelDuringLargeDisposal(t *testing.T) {
	for _, tc := range []struct{ name, stack, dispose string }{
		{"sync", "DisposableStack", "stack.dispose();"},
		{"async", "AsyncDisposableStack", "await stack.disposeAsync();"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const count = 512
			src := fmt.Sprintf(`
				const stack = new %s();
				for (let i = 0; i < %d; ++i) stack.defer(onDispose);
				setupComplete();
				try { %s } catch { return false; }
				return true;
			`, tc.stack, count, tc.dispose)
			var start uint64
			var disposed int
			run := func(limit uint64) (vm.Status, value.Value, error) {
				start, disposed = 0, 0
				cfg := libcm.DefaultConfig()
				cfg.FuelLimit = limit
				v := phase2BVM(t, cfg)
				if err := v.RegisterHostFunc("onDispose", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
					disposed++
					return value.Undefined(), nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := v.RegisterHostFunc("setupComplete", func(v *vm.VM, _ []value.Value) (value.Value, error) {
					start = v.FuelUsed()
					return value.Undefined(), nil
				}); err != nil {
					t.Fatal(err)
				}
				return v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
			}
			if st, res, err := run(libcm.DefaultConfig().FuelLimit); err != nil || st != vm.StatusDone || res != value.Bool(true) || disposed != count || start == 0 {
				t.Fatalf("control: status=%v result=%v err=%v callbacks=%d setup fuel=%d", st, res, err, disposed, start)
			}
			// Each record must charge fuel even when its callback executes no JS bytecode.
			if st, _, err := run(start + count/2); st != vm.StatusOutOfFuel || !errors.Is(err, libcm.ErrOutOfFuel) || start == 0 || disposed == 0 || disposed >= count {
				t.Fatalf("limited: status=%v err=%v callbacks=%d setup fuel=%d; want OOF partway through disposal", st, err, disposed, start)
			}
		})
	}
}

func TestPhase2BLowMemoryDisposalRejection(t *testing.T) {
	const src = `
		try {
			await using x = { async [Symbol.asyncDispose]() {
				await 0;
				disposalStarted();
				return new ArrayBuffer(160 * 1024);
			} };
		} catch { return "caught"; }
		return "disposed";
	`
	for _, limit := range []uint32{512 * 1024, 96 * 1024} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			cfg := libcm.DefaultConfig()
			cfg.MemoryLimitBytes = limit
			v := phase2BVM(t, cfg)
			started := false
			if err := v.RegisterHostFunc("disposalStarted", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
				started = true
				return value.Undefined(), nil
			}); err != nil {
				t.Fatal(err)
			}
			st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
			if !started {
				t.Fatalf("did not reach the disposer: %v, %v", st, err)
			}
			if limit < 160*1024 {
				if st != vm.StatusOutOfMemory || !errors.Is(err, libcm.ErrOutOfMemory) {
					t.Fatalf("status=%v err=%v; want uncatchable OOM during disposal", st, err)
				}
			} else if err != nil || st != vm.StatusDone || v.ToString(res) != "disposed" {
				t.Fatalf("control: status=%v result=%v err=%v", st, res, err)
			}
		})
	}
}

func TestPhase2BSnapshotDisposalRoundTrip(t *testing.T) {
	if snapshot.FormatVersion != 3 || compiler.CompilerABIVersion != "libcm-isa-v4" {
		t.Fatal("Phase 2B must preserve the snapshot format and compiler ABI versions")
	}
	for _, tc := range []struct{ name, setup, dispose string }{
		{
			"lexical",
			`using first = { [Symbol.dispose]() { log.push("first"); throw "first error"; } };
			 await using last = { [Symbol.asyncDispose]: lastDisposer };`,
			`throw "body error";`,
		},
		{
			"moved async stack",
			`const stack = new AsyncDisposableStack();
			 stack.defer(() => { log.push("first"); throw "first error"; });
			 stack.defer(lastDisposer);
			 stack.defer(() => { throw "early error"; });
			 const moved = stack.move();`,
			`await moved.disposeAsync();`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := `
				const log = [];
				async function lastDisposer() { log.push("last"); await pause(2); }
				try {
			` + tc.setup + `
					await pause(1);
					` + tc.dispose + `
				} catch (e) {
					if (e instanceof SuppressedError) {
						const tail = e.suppressed instanceof SuppressedError ?
							e.suppressed.error + ":" + e.suppressed.suppressed : e.suppressed;
						return log.join(",") + ":" + e.error + ":" + tail;
					}
					return log.join(",") + ":" + e;
				}
			`
			cfg := libcm.DefaultConfig()
			bind := func(v *vm.VM) error { return v.RegisterAsyncHostFunc("pause") }
			for _, restore := range []bool{false, true} {
				v := phase2BVM(t, cfg)
				if err := bind(v); err != nil {
					t.Fatal(err)
				}
				st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
				for checkpoint := int32(1); checkpoint <= 2; checkpoint++ {
					if err != nil || st != vm.StatusIdle {
						t.Fatalf("restore=%v checkpoint=%d: status=%v err=%v; want idle", restore, checkpoint, st, err)
					}
					if restore {
						blob, err := snapshot.Encode(v)
						if err != nil {
							t.Fatalf("encode at checkpoint %d: %v", checkpoint, err)
						}
						v, err = snapshot.Restore(blob, src, snapshot.RestoreOptions{Config: cfg, BindHost: bind})
						if err != nil {
							t.Fatalf("restore at checkpoint %d: %v", checkpoint, err)
						}
					}
					calls := v.PendingHostCalls()
					if len(calls) != 1 || len(calls[0].Args) != 1 || calls[0].Args[0] != value.Int32(checkpoint) {
						t.Fatalf("checkpoint %d: unexpected pending calls %+v", checkpoint, calls)
					}
					if checkpoint == 1 {
						err = v.ResolveHostCall(calls[0].ID, value.Undefined())
					} else {
						err = v.RejectHostCall(calls[0].ID, value.Int32(42))
					}
					if err != nil {
						t.Fatal(err)
					}
					st, res, err = v.Step()
				}
				want := "last,first:first error:42:body error"
				if tc.name == "moved async stack" {
					want = "last,first:first error:42:early error"
				}
				if err != nil || st != vm.StatusDone || v.ToString(res) != want {
					t.Fatalf("restore=%v status=%v result=%q err=%v; want %q", restore, st, v.ToString(res), err, want)
				}
			}
		})
	}
}

func TestPhase2BSymbolDescriptionDuringInitGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	// Below the base-image cutoff, New runs stdlib initialization on this
	// arena. Install zeal before initialization, not after New returns.
	cfg.MemoryLimitBytes = 192 * 1024
	v, err := vm.New(cfg, func(v *vm.VM) { v.SetGCZeal(1) })
	if err != nil {
		t.Fatal(err)
	}
	if v.Arena().GCCount() == 0 {
		t.Fatal("expected moving GC during stdlib initialization")
	}
	v.SetGCZeal(0)
	got := phase2BRun(t, v, compiler.ModeScript, `
		const get = Object.getOwnPropertyDescriptor(Symbol.prototype, "description").get;
		Symbol("named").description === "named" && Symbol().description === undefined &&
		Symbol("").description === "" && get.call(Object(Symbol("boxed"))) === "boxed";
	`)
	if got != "true" {
		t.Fatalf("Symbol.prototype.description after init GC: got %q", got)
	}
}

func TestPhase2BAwaitUsingInClassFieldArrows(t *testing.T) {
	v := phase2BVM(t, libcm.DefaultConfig())
	got := phase2BRun(t, v, compiler.ModeAsyncFunction, `
		const log = [];
		function resource(name) {
			return { [Symbol.asyncDispose]() { log.push(name); } };
		}
		class Base { get resource() { return resource("instance"); } }
		class C extends Base {
			f = async () => { await using x = super.resource; log.push("body"); };
			static f = async () => { await using x = resource("static"); };
			static loop = async () => {
				for await (await using x of [resource("loop")]) { log.push("iteration"); }
			};
		}
		await new C().f();
		await C.f();
		await C.loop();
		return log.join(",");
	`)
	if got != "body,instance,static,iteration,loop" {
		t.Fatalf("unexpected disposal order: %q", got)
	}
	for _, src := range []string{
		`class C { f = await using x = null; }`,
		`class C { static f = () => { await using x = null; }; }`,
	} {
		v := phase2BVM(t, libcm.DefaultConfig())
		if _, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeModule}); !errors.Is(err, libcm.ErrSyntax) {
			t.Errorf("RunAsync(%q): got %v, want SyntaxError", src, err)
		}
	}
}
