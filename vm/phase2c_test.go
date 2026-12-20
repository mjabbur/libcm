package vm_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestPhase2CFinalizationRegistryAPI(t *testing.T) {
	for _, zeal := range []uint32{0, 1} {
		t.Run(fmt.Sprint(zeal), func(t *testing.T) {
			v := newA3VM(t, libcm.DefaultConfig())
			v.SetGCZeal(zeal)
			got := evalA3String(t, v, `(() => {
				const FR = FinalizationRegistry;
				const typeError = (f) => {
					try { f(); } catch (e) { if (e instanceof TypeError) return; throw e; }
					throw new Error("expected TypeError");
				};
				let reads = 0;
				const proto = Object.create(FR.prototype);
				const newTarget = new Proxy(function () {}, {
					get(t, k) { if (k === "prototype") { reads++; gc(); return proto; } return t[k]; }
				});
				typeError(() => FR(() => {}));
				typeError(() => Reflect.construct(FR, [{}], newTarget));
				if (reads !== 0) throw new Error("callback must be validated before prototype access");
				const fr = Reflect.construct(FR, [() => {}], newTarget);
				if (reads !== 1 || Object.getPrototypeOf(fr) !== proto) throw new Error("newTarget prototype");
				function Other() {}
				Other.prototype = 7;
				if (Object.getPrototypeOf(Reflect.construct(FR, [() => {}], Other)) !== FR.prototype) {
					throw new Error("default prototype");
				}
				const rev = Proxy.revocable(Other, { get() { rev.revoke(); gc(); return 7; } });
				typeError(() => Reflect.construct(FR, [() => {}], rev.proxy));
				class Sub extends FR { constructor(cb) { super(cb); this.ready = true; } }
				const sub = new Sub(() => {});
				if (!sub.ready || !(sub instanceof Sub) || Object.getPrototypeOf(sub) !== Sub.prototype) {
					throw new Error("subclass prototype");
				}
				const d = Object.getOwnPropertyDescriptor(FR.prototype, Symbol.toStringTag);
				if (FR.name !== "FinalizationRegistry" || FR.length !== 1 ||
					fr.register.name !== "register" || fr.register.length !== 2 ||
					fr.unregister.name !== "unregister" || fr.unregister.length !== 1 ||
					d.value !== "FinalizationRegistry" || d.writable || d.enumerable || !d.configurable ||
					Object.prototype.toString.call(sub) !== "[object FinalizationRegistry]") {
					throw new Error("builtin metadata");
				}
				typeError(() => WeakRef.prototype.deref.call(fr));
				typeError(() => FR.prototype.register.call(Object.create(fr), {}, 1));
				typeError(() => FR.prototype.unregister.call(new Proxy(fr, {}), {}));
				const tok = Symbol("token"), target = Symbol("target"), registered = Symbol.for("registered");
				typeError(() => fr.register(target, target));
				typeError(() => fr.register(registered, 1));
				typeError(() => fr.register(target, 1, registered));
				typeError(() => fr.unregister(registered));
				typeError(() => fr.unregister());
				if (sub.register(target, 1, tok) !== undefined || sub.register({}, 2, tok) !== undefined ||
					!sub.unregister(tok) || sub.unregister(tok) || fr.unregister(tok)) throw new Error("token matching");
				return "ok";
			})()`)
			if got != "ok" {
				t.Fatalf("got %q, want ok", got)
			}
		})
	}
}

func TestPhase2CFinalizationRegistryMovingGC(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	v.SetGCZeal(1)
	got := evalA3String(t, v, `(() => {
		const delivered = [];
		const fr = Object.freeze(new FinalizationRegistry(h => { gc(); delivered.push(h.id); }));
		const token = Symbol("cancel"), live = [];
		function temporary() {
			fr.register(Symbol(), {id: "cancelled"}, token);
			fr.register({}, {id: "deliver"}, Symbol("weak token"));
		}
		temporary();
		gc();
		if (delivered.length) throw new Error("cleanup ran during GC");
		// Grow the registry several times before cancelling already-queued work.
		for (let i = 0; i < 20; i++) {
			const target = {i};
			live.push(target);
			fr.register(target, {id: i}, target);
		}
		gc();
		if (!fr.unregister(token) || fr.unregister(token)) throw new Error("queued token matching");
		for (let i = 1; i < live.length; i++) {
			if (!fr.unregister(live[i])) throw new Error("lost live registration " + i);
		}
		flushFinalizers();
		if (delivered.join(",") !== "deliver") throw new Error("wrong cleanup: " + delivered);
		live.length = 0;
		gc();
		flushFinalizers();
		gc();
		flushFinalizers();
		return delivered.join(",");
	})()`)
	if got != "deliver,0" || v.Arena().GCCount() < 20 {
		t.Fatalf("cleanup = %q, GC cycles = %d; want deliver,0 and moving-GC stress", got, v.Arena().GCCount())
	}
}

func TestPhase2CFinalizationRegistryPendingBudget(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 << 10
	cfg.FuelLimit = 1_000_000
	var firstFuel uint64
	var firstCount int
	for run := 0; run < 2; run++ {
		v := newA3VM(t, cfg)
		_, err := v.Eval(`
			const registry = new FinalizationRegistry(() => { throw new Error("unexpected cleanup"); });
			for (;;) registry.register({}, 0);
		`, compiler.CompileOptions{})
		if !errors.Is(err, libcm.ErrOutOfMemory) {
			t.Fatalf("run %d: got %v, want ErrOutOfMemory", run, err)
		}
		a := v.Arena()
		if a.GCCount() < 2 || v.FuelUsed() >= cfg.FuelLimit {
			t.Fatalf("run %d: GC cycles = %d, fuel used = %d", run, a.GCCount(), v.FuelUsed())
		}
		queueBytes := a.LimitBytes() - a.UsedBytes() - a.RemainingBytes()
		count := 0
		for a.HasFinalizers() {
			if entry := a.PopFinalizer(); entry.HeldValue != value.Int32(0) {
				t.Fatalf("unexpected held value: %v", entry.HeldValue)
			}
			count++
		}
		// Each entry holds at least three eight-byte Values, plus the registry
		// offset and any padding. The queue must have used the actual budget.
		if count < 100 || uint64(count)*24 > uint64(queueBytes) {
			t.Fatalf("run %d: %d pending entries charged %d bytes", run, count, queueBytes)
		}
		if a.RemainingBytes() != a.LimitBytes()-a.UsedBytes() {
			t.Fatal("empty queue still consumes arena budget")
		}
		if _, err := arena.RestoreSnapshot(a.ExportSnapshot()); err != nil {
			t.Fatalf("invalid heap after resource exhaustion and draining: %v", err)
		}
		if run == 0 {
			firstFuel, firstCount = v.FuelUsed(), count
		} else if v.FuelUsed() != firstFuel || count != firstCount {
			t.Fatalf("non-deterministic exhaustion: fuel/queue = %d/%d, previously %d/%d", v.FuelUsed(), count, firstFuel, firstCount)
		}
	}
}

func TestPhase2CFinalizationRegistryUnregisterScanFuel(t *testing.T) {
	for _, tc := range []struct {
		name          string
		live, pending int
	}{
		{"empty", 0, 0}, {"live", 256, 0}, {"pending", 0, 256}, {"both", 256, 256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newA3VM(t, libcm.DefaultConfig())
			const remainingFuel = 1400
			if err := v.RegisterHostFunc("limitUnregisterFuel", func(v *vm.VM, _ []value.Value) (value.Value, error) {
				if got := v.Arena().HasFinalizers(); got != (tc.pending != 0) {
					t.Fatalf("pending finalizers = %v, want %v", got, tc.pending != 0)
				}
				return value.Undefined(), v.ChargeFuel(v.FuelLimit() - v.FuelUsed() - remainingFuel)
			}); err != nil {
				t.Fatal(err)
			}
			_, err := v.Eval(fmt.Sprintf(`(() => {
				const fr = new FinalizationRegistry(() => {}), live = {}, missing = {};
				const pending = new FinalizationRegistry(() => {});
				for (let i = 0; i < %d; i++) fr.register(live, 0, live);
				function registerTemporary() {
					const target = {};
					for (let i = 0; i < %d; i++) pending.register(target, 0);
				}
				registerTemporary();
				gc();
				limitUnregisterFuel();
				for (let i = 0; i < 20; i++) {
					if (fr.unregister(missing)) throw new Error("unexpected token match");
				}
			})()`, tc.live, tc.pending), compiler.CompileOptions{})
			if tc.live+tc.pending == 0 {
				if err != nil {
					t.Fatalf("empty scans should fit within the fuel budget: %v", err)
				}
			} else if !errors.Is(err, libcm.ErrOutOfFuel) {
				t.Fatalf("got %v, want ErrOutOfFuel", err)
			}
		})
	}
}

func TestPhase2CFinalizationRegistrySnapshotV3(t *testing.T) {
	const src = `
		let target = {};
		const kept = Symbol("kept"), token = Symbol("token"), registered = Symbol.for("registered");
		const delivered = [];
		const fr = new FinalizationRegistry(x => delivered.push(x.id));
		fr.register(target, {id: 42});
		fr.register(kept, "never", token);
		await pause(registered);
		if (!fr.unregister(token) || fr.unregister(token)) throw new Error("restored token");
		target = null;
		gc();
		flushFinalizers();
		return delivered.join(",");
	`
	cfg := libcm.DefaultConfig()
	bind := func(v *vm.VM) error {
		if err := v.RegisterHostFunc("gc", func(v *vm.VM, _ []value.Value) (value.Value, error) {
			v.CollectGC()
			return value.Undefined(), nil
		}); err != nil {
			return err
		}
		if err := v.RegisterHostFunc("flushFinalizers", func(v *vm.VM, _ []value.Value) (value.Value, error) {
			return value.Undefined(), v.DrainFinalizers()
		}); err != nil {
			return err
		}
		return v.RegisterAsyncHostFunc("pause")
	}
	fresh := func(t *testing.T) *vm.VM {
		t.Helper()
		v, err := vm.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := bind(v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := fresh(t)
	v.SetGCZeal(1)
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: status=%v err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := snapshot.Decode(blob)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Version != 3 {
		t.Fatalf("snapshot version %d, want 3", decoded.Version)
	}
	restored, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{Config: cfg, BindHost: bind})
	if err != nil {
		t.Fatal(err)
	}
	restored.SetGCZeal(1)
	if err := restored.ResolveHostCall(restored.PendingHostCalls()[0].ID, value.Undefined()); err != nil {
		t.Fatal(err)
	}
	st, res, err := restored.Step()
	if err != nil || st != vm.StatusDone || restored.ToString(res) != "42" {
		t.Fatalf("restored: status=%v result=%q err=%v", st, restored.ToString(res), err)
	}

	// Independently corrupt v3 arena payloads, bypassing only the wire checksum
	// by restoring the decoded state instead of mutating the encoded blob.
	a := v.Arena()
	var reg, slot uint32
	weakKey, _ := a.FindInternedString(arena.WeakDataSlotName)
	live := decoded.State.Arena.LiveBytes
	for off := uint32(0); off < uint32(len(live)); off += a.CellSizeOf(off) {
		if a.CellKindOf(off) == arena.KindFinalizationRegistry {
			reg = off
		}
		if a.CellKindOf(off) == arena.KindObject {
			if data, ok := a.ObjectGet(off, weakKey); ok && a.CellKindOf(data.RefOffset()) == arena.KindFinalizationRegistry {
				// KindObject.propTable at +12; 16-byte entries start at +24.
				_, _, index, _ := a.ObjectGetEntryWithSlot(off, weakKey)
				table := binary.LittleEndian.Uint32(live[off+12:])
				slot = table + 24 + index*16 + 8
			}
		}
	}
	if reg == 0 || slot == 0 || value.Value(binary.LittleEndian.Uint64(live[slot:])) != value.InternalRef(reg) {
		t.Fatal("unable to locate registry and its weak data slot")
	}
	const callback, count, capacity, entry = 8, 16, 20, 24
	const holdings, tokenOff, entrySize = 8, 16, 24
	target := value.Value(binary.LittleEndian.Uint64(live[reg+entry:]))
	registered := v.PendingHostCalls()[0].Args[0]
	wrongKey, _ := a.FindInternedString("register")
	for _, tc := range []struct {
		name string
		off  uint32
		val  uint64
		u32  bool
	}{
		{"count exceeds capacity", reg + count, 5, true},
		{"capacity disagrees with size", reg + capacity, 3, true},
		{"undefined callback", reg + callback, uint64(value.Undefined()), false},
		{"non-callable callback", reg + callback, uint64(target), false},
		{"registered target", reg + entry, uint64(registered), false},
		{"same target and holdings", reg + entry + holdings, uint64(target), false},
		{"internal holdings", reg + entry + holdings, uint64(value.InternalRef(reg)), false},
		{"registered token", reg + entry + tokenOff, uint64(registered), false},
		{"unused entry", reg + entry + 2*entrySize, uint64(target), false},
		{"wrong slot tag", slot, uint64(value.Undefined()), false},
		{"wrong slot cell kind", slot, uint64(value.InternalRef(a.GetRoot(arena.RootAtomTable))), false},
		{"misplaced registry slot", slot - 8, uint64(wrongKey), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := *decoded.State
			bad.Arena.LiveBytes = append([]byte(nil), live...)
			if tc.u32 {
				binary.LittleEndian.PutUint32(bad.Arena.LiveBytes[tc.off:], uint32(tc.val))
			} else {
				binary.LittleEndian.PutUint64(bad.Arena.LiveBytes[tc.off:], tc.val)
			}
			if err := fresh(t).RestoreIdleState(&bad, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
				t.Fatalf("got %v, want ErrSnapshotCorrupt", err)
			}
		})
	}
}

func TestPhase2CProperTailRecursion(t *testing.T) {
	for _, mode := range []vm.ProfileMode{vm.ProfileOff, vm.ProfileDetailed} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			cfg := libcm.DefaultConfig()
			cfg.FuelLimit = 5_000_000
			v := newA3VM(t, cfg)
			v.SetProfileMode(mode)
			got := evalA3String(t, v, `(() => {
				const odd = n => n === 0 ? "bad" : even(n - 1);
				function even(n) { if (n === 0) return "ok"; return odd(n - 1); }
				return odd(100001);
			})()`)
			if got != "ok" {
				t.Fatalf("got %q, want ok", got)
			}
		})
	}
}

func TestPhase2CTailCallMovingGCCaptures(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	v.SetGCZeal(1)
	got := evalA3String(t, v, `(() => {
		const saved = [];
		const receiver = {
			id: "receiver",
			get step() { gc(); return step; }
		};
		function step(n, arg, ...rest) {
			const local = {n};
			saved.push(() => [local.n, arg.id, this.id, rest[0].id].join(":"));
			if (n === 0) return saved;
			if (n % 2 === 0) {
				const next = n - 1, nextArg = {id: n}, last = rest[0];
				return receiver.step(next, nextArg, last);
			}
			return receiver.step(n - 1, {id: n}, ...rest);
		}
		const results = receiver.step(300, {id: "arg"}, {id: "rest"});
		gc();
		return [results.length, results[0](), results[1](), results[300]()].join("/");
	})()`)
	if want := "301/300:arg:receiver:rest/299:300:receiver:rest/0:1:receiver:rest"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPhase2CTailCallBoundAndProxy(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	v.SetGCZeal(1)
	got := evalA3String(t, v, `(() => {
		function step(prefix, n, arg) {
			if (n === 0) return [this.id, prefix.id, arg.id].join(":");
			return hop(n - 1, arg);
		}
		const handler = {
			id: "handler",
			get apply() {
				gc();
				return function(target, receiver, args) {
					if (this.id !== "handler") throw new Error("trap this");
					return target(...args);
				};
			}
		};
		const bound = step.bind({id: "bound"}, {id: "prefix"});
		const hop = new Proxy(new Proxy(bound, handler), {});
		return hop(300, {id: "arg"});
	})()`)
	if got != "bound:prefix:arg" {
		t.Fatalf("got %q", got)
	}
}

func TestPhase2CTailCallUnwinding(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	got := evalA3String(t, v, `(() => {
		const trace = [];
		function boom() { throw "boom"; }
		function recover(n) {
			try { return boom(); }
			catch (e) { return n ? recover(n - 1) : e; }
		}
		function catchFinally() {
			try { throw "initial"; }
			catch { return recover(300); }
			finally { trace.push("finally"); }
		}
		function override(n) {
			try { throw "overridden"; }
			finally { return n ? override(n - 1) : boom(); }
		}
		function resource() {
			using r = {[Symbol.dispose]() { trace.push("dispose"); }};
			return catchFinally();
		}
		const iter = {
			[Symbol.iterator]() { return this; },
			next() { return {value: 42, done: false}; },
			return() { trace.push("close"); return {}; }
		};
		function closeIterator() {
			for (const x of iter) return resource();
		}
		trace.push(closeIterator());
		try { override(300); } catch (e) { trace.push(e); }
		return trace.join(",");
	})()`)
	if want := "finally,dispose,close,boom,boom"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPhase2CTailCallConstructResult(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	v.SetGCZeal(1)
	got := evalA3String(t, v, `(() => {
		class Base {}
		class Derived extends Base {
			constructor() {
				function format(a, b, c) { return [a, b, c].join(":"); }
				const read = (...args) => format(this.id, args[0].id, new.target === Derived);
				super();
				this.id = "lexical";
				this.read = read;
			}
		}
		const d = new Derived();
		function C() {
			this.id = "constructed";
			this.read = d.read({id: "arg"});
			return d.read({id: "arg"});
		}
		const c = new C();
		return c.id + "/" + c.read;
	})()`)
	if want := "constructed/lexical:arg:true"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPhase2CTailCallOutOfFuel(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000
	v := newA3VM(t, cfg)
	_, err := v.Eval(`function loop() { return loop(); } loop();`, compiler.CompileOptions{})
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("got %v, want ErrOutOfFuel", err)
	}
}

func TestPhase2CTailCallSnapshotV3(t *testing.T) {
	const src = `
		const answer = {n: 42};
		function loop(n) { return n ? loop(n - 1) : answer.n; }
		await pause();
		return loop(100001);
	`
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 5_000_000
	bind := func(v *vm.VM) error { return v.RegisterAsyncHostFunc("pause") }
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := bind(v); err != nil {
		t.Fatal(err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: status=%v err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := snapshot.Decode(blob)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Version != 3 {
		t.Fatalf("snapshot version %d, want 3", decoded.Version)
	}
	restored, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{Config: cfg, BindHost: bind})
	if err != nil {
		t.Fatal(err)
	}
	restored.CollectGC()
	if err := restored.ResolveHostCall(restored.PendingHostCalls()[0].ID, value.Undefined()); err != nil {
		t.Fatal(err)
	}
	st, res, err := restored.Step()
	if err != nil || st != vm.StatusDone || !res.IsInt32() || res.AsInt32() != 42 {
		t.Fatalf("restored: status=%v result=%v err=%v", st, res, err)
	}
}

func TestPhase2CDecoratorFactoryInTailPosition(t *testing.T) {
	for _, tc := range []struct {
		name, declaration, want string
	}{
		{"return", `function f() { return @dec() class {}; }`, "factory:|class"},
		{"arrow", `const f = () => @dec() class {};`, "factory:|class"},
		{"spread return", `function f() { return @dec(...args) class {}; }`, "factory:1,2|class"},
		{"spread arrow", `const f = () => @dec(...args) class {};`, "factory:1,2|class"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := evalA3String(t, newA3VM(t, libcm.DefaultConfig()), `(() => {
				const log = [], args = [1, 2];
				function dec(...actual) {
					log.push("factory:" + actual.join(","));
					return (cls, ctx) => { log.push(ctx.kind); cls.decorated = true; };
				}
				`+tc.declaration+`
				const result = f();
				if (!result.decorated || !(new result() instanceof result)) {
					throw new Error("did not return the decorated class");
				}
				return log.join("|");
			})()`)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPhase2CDecoratorElements(t *testing.T) {
	for _, zeal := range []uint32{0, 1} {
		t.Run(fmt.Sprint(zeal), func(t *testing.T) {
			v := newA3VM(t, libcm.DefaultConfig())
			v.SetGCZeal(zeal)
			got := evalA3String(t, v, `(() => {
				const sym = Symbol('computed'), access = {}, names = [];
				const check = (x, msg) => { if (!x) throw new Error(msg); };
				const actual = (kind, isStatic, isPrivate) => (value, c) => {
					gc();
					check(c.kind === kind && c.static === isStatic && c.private === isPrivate, 'context flags');
					check(typeof c.access.has === 'function', 'has');
					check(('get' in c.access) === (kind !== 'setter'), 'get');
					check(('set' in c.access) === (kind !== 'getter' && kind !== 'method'), 'set');
					c.metadata.count = (c.metadata.count || 0) + 1;
					access[c.name] = c.access;
					if (kind === 'field') {
						check(value === undefined, 'field arg');
						return function (v) { gc(); return v + 10; };
					}
					if (kind === 'accessor') {
						names.push(value.get.name, value.set.name);
						return {
							get get() { gc(); return function () { gc(); return value.get.call(this) * 2; }; },
							set(v) { value.set.call(this, v + 1); },
							init(v) { gc(); return v + 2; }
						};
					}
					names.push(value.name);
					if (kind === 'setter') return function (v) { value.call(this, v + 2); };
					return function () { return value.call(this) + 1; };
				};
				const mark = (value, c) => {
					gc();
					check(c.kind === 'class' && c.name === 'C' && !('access' in c), 'class context');
					check(c.metadata.count === 9, 'shared metadata');
					c.addInitializer(function () { gc(); this.classReady = true; });
				};
				@mark class C {
					@actual('method', false, false) [sym]() { return this.field; }
					@actual('method', true, true) static #m() { return 2; }
					@actual('getter', false, true) get #g() { return this.field; }
					@actual('setter', true, false) static set s(v) { this.stored = v; }
					@actual('field', false, false) field = 1;
					@actual('field', true, true) static #sf = 2;
					@actual('accessor', false, true) accessor #x = 3;
					@actual('accessor', false, false) accessor ['y'] = 4;
					@actual('accessor', true, false) static accessor z = 5;
					static getSecret() { return this.#m() + this.#sf; }
					read() { return this.#x + this.#g; }
				}
				const c = new C(); gc();
				check(c[sym]() === 12 && c.read() === 22 && C.getSecret() === 15, 'method/field values');
				check(C.classReady && C[Symbol.metadata].count === 9, 'class initializer/metadata');
				check(c.y === 12 && C.z === 14, 'auto-accessor init');
				check(access['#x'].has(c) && !access['#x'].has({}) && !access['#sf'].has(c), 'private brands');
				check(access[sym].has(c) && access[sym].get(c) === c[sym], 'computed access');
				access['#x'].set(c, 6); access.y.set(c, 10); access.s.set(C, 7);
				check(access['#x'].get(c) === 14 && c.y === 22 && C.stored === 9, 'setter replacements');
				check(!Object.hasOwn(c, 'y') && Object.getOwnPropertySymbols(c).length === 0, 'backing slot is hidden');
				const d = Object.getOwnPropertyDescriptor(C.prototype, 'y');
				check(d.configurable && !d.enumerable && typeof d.set === 'function', 'accessor descriptor');
				try { d.get.call({}); throw new Error('missing brand check'); }
				catch (e) { check(e instanceof TypeError, 'receiver brand'); }
				return names.join(',');
			})()`)
			if want := "#m,set s,get z,set z,[computed],get #g,get #x,set #x,get y,set y"; got != want {
				t.Fatalf("original names: got %q, want %q", got, want)
			}
		})
	}
}

func TestPhase2CDecoratorOrderAndMetadata(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	v.SetGCZeal(1)
	got := evalA3String(t, v, `(() => {
		const log = [];
		const dec = n => {
			log.push('eval ' + n);
			return (v, c) => {
				log.push('apply ' + n);
				gc();
				c.addInitializer(function () { gc(); log.push('extra ' + n); });
				if (c.kind === 'field') return function (v) { log.push('init ' + n); return v + n; };
				if (c.kind === 'accessor') return {init(v) { log.push('init ' + n); return v; }};
			};
		};
		@dec('class') class C extends (log.push('heritage'), Object) {
			@dec('one') @dec('two') field = (log.push('field'), '');
			@dec('method') [(log.push('key'), 'm')]() {}
			@dec('static field') static x = (log.push('static field'), 0);
			@dec('static method') static f() {}
			@dec('auto') accessor x = (log.push('auto'), 0);
			static { log.push('block'); }
		}
		if (new C().field !== 'onetwo') throw new Error('initializers out of order');
		const captured = C[Symbol.metadata];
		const replace = (v, c) => {
			if (Object.getPrototypeOf(c.metadata) !== captured) throw new Error('metadata inheritance');
			c.metadata.child = 2;
			c.addInitializer(function () { this.extra = 1; });
			return class Replacement extends v {};
		};
		const D = @replace class extends C {};
		if (D.name !== 'Replacement' || D.extra !== 1 || D[Symbol.metadata].child !== 2 || captured.child !== undefined ||
			Object.getPrototypeOf(captured) !== null || typeof Symbol.metadata !== 'symbol') throw new Error('metadata/class replacement');
		return log.join('|');
	})()`)
	want := "eval class|heritage|eval one|eval two|eval method|key|eval static field|eval static method|eval auto|" +
		"apply static method|apply method|apply auto|apply static field|apply two|apply one|apply class|" +
		"extra static method|static field|init static field|extra static field|block|extra class|" +
		"extra method|field|init one|init two|extra two|extra one|auto|init auto|extra auto"
	if got != want {
		t.Fatalf("order:\n got %s\nwant %s", got, want)
	}
}

func TestPhase2CDecoratorErrorsAndContextLifetime(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	v.SetGCZeal(1)
	got := evalA3String(t, v, `(() => {
		const bad = f => { try { f(); } catch (e) { if (e instanceof TypeError) return; throw e; } throw new Error('expected TypeError'); };
		const val = v => () => v;
		bad(() => { @(123) class C {} });
		bad(() => { @val({}) class C {} });
		bad(() => { class C { @val(0) m() {} } });
		bad(() => { class C { @val(false) get x() {} } });
		bad(() => { class C { @val(null) set x(v) {} } });
		bad(() => { class C { @val({}) field; } });
		bad(() => { class C { @val(null) accessor a; } });
		bad(() => { class C { @val({get: 1}) accessor a; } });
		bad(() => { class C { @val({set: {}}) accessor a; } });
		bad(() => { class C { @val({init: false}) accessor a; } });
		bad(() => { @((_, c) => c.addInitializer(1)) class C {} });
		let late, prev;
		const first = (_, c) => { bad(() => late(() => {})); if (c === prev || c.access === prev.access) throw new Error('context reused'); };
		const second = (_, c) => { late = c.addInitializer; prev = c; };
		class C { @first @second m() {} }
		gc(); bad(() => late(() => {}));
		const sentinel = {};
		try { @((_, c) => { late = c.addInitializer; throw sentinel; }) class C {} }
		catch (e) { if (e !== sentinel) throw e; }
		bad(() => late(() => {}));
		return 'ok';
	})()`)
	if got != "ok" {
		t.Fatal(got)
	}
}

func TestPhase2CDecoratorSnapshotV3(t *testing.T) {
	const src = `
		let captured, late;
		const decorate = (accessor, c) => {
			captured = c.access;
			late = c.addInitializer;
			c.metadata.n = 7;
			c.addInitializer(function () { this.extra = 2; });
			return { init(x) { return x + 1; }, get() { return accessor.get.call(this) * 2; } };
		};
		class C { @decorate accessor #n = 2; }
		const c = new C();
		await pause();
		gc();
		if (!captured.has(c) || captured.has({}) || captured.get(c) !== 6) throw new Error('restored private access');
		try { late(() => {}); throw new Error('expected TypeError'); } catch (e) { if (!(e instanceof TypeError)) throw e; }
		captured.set(c, 10);
		const d = new C();
		return captured.get(c) + captured.get(d) + d.extra + 2*C[Symbol.metadata].n;
	`
	cfg := libcm.DefaultConfig()
	bind := func(v *vm.VM) error {
		if err := v.RegisterHostFunc("gc", func(v *vm.VM, _ []value.Value) (value.Value, error) {
			v.CollectGC()
			return value.Undefined(), nil
		}); err != nil {
			return err
		}
		return v.RegisterAsyncHostFunc("pause")
	}
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := bind(v); err != nil {
		t.Fatal(err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: status=%v err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := snapshot.Decode(blob)
	if err != nil || decoded.Version != 3 {
		t.Fatalf("expected snapshot v3, got %v", err)
	}
	restored, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{Config: cfg, BindHost: bind})
	if err != nil {
		t.Fatal(err)
	}
	restored.SetGCZeal(1)
	restored.CollectGC()
	if err := restored.ResolveHostCall(restored.PendingHostCalls()[0].ID, value.Undefined()); err != nil {
		t.Fatal(err)
	}
	st, result, err := restored.Step()
	if err != nil || st != vm.StatusDone || result != value.Int32(42) {
		t.Fatalf("restored: status=%v result=%v err=%v", st, result, err)
	}
}

func TestPhase2CUndecoratedAutoAccessors(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	v.SetGCZeal(1)
	got := evalA3String(t, v, `(() => {
		const key = Symbol('item');
		const make = () => class extends Array {
			accessor
			field = 3;
			static accessor /*
			*/ separate;
			accessor #hidden = this.field;
			accessor [key] = this.#hidden + 1;
			static accessor count = 2;
			static getCount() { return this.count; }
			hasBrand(obj) { return #hidden in obj; }
		};
		const C = make(), D = make(), x = new C(), y = new D();
		const {get, set} = Object.getOwnPropertyDescriptor(C.prototype, key);
		if (get.name !== 'get [item]' || set.name !== 'set [item]' || !x.hasBrand(x) || x.hasBrand(y) || get.call(x) !== 4) throw new Error('instance storage');
		try { get.call(y); throw new Error('expected brand TypeError'); } catch (e) { if (!(e instanceof TypeError)) throw e; }
		if (!Object.hasOwn(x, 'accessor') || !Object.hasOwn(C, 'accessor') || Object.hasOwn(C, 'separate') ||
			Object.hasOwn(x, key) || C.getCount() !== 2 || Object.hasOwn(C, Symbol.metadata)) throw new Error('element placement');
		Object.freeze(x); set.call(x, 5);
		return x[key] + ':' + y[key];
	})()`)
	if got != "5:4" {
		t.Fatalf("got %q", got)
	}
}

func TestPhase2CDecoratorModuleExports(t *testing.T) {
	files := map[string]string{"./decorated.js": `
		const mark = (cls, c) => {
			c.addInitializer(function () { gc(); this.mark = c.name; });
			return class Replacement extends cls {};
		};
		@mark export class A {}
		export @mark class B {}
		export default @mark class { static accessor x = 42; }
	`}
	v := newTestVMWithGC(t, newMapResolver(files))
	v.SetGCZeal(1)
	_, res, err := v.RunAsync(`
		import C, { A, B } from './decorated.js';
		return [A.mark, B.mark, C.mark, C.name, Object.getPrototypeOf(C).x].join(':');
	`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || v.ToString(res) != "A:B:default:Replacement:42" {
		t.Fatalf("result=%v err=%v", res, err)
	}
}
