package vm

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func newPerfWave3VM(t *testing.T, zeal uint32) *VM {
	t.Helper()
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	v.SetGCZeal(zeal)
	return v
}

func TestPerfWave3GlobalAccessorsAndProxy(t *testing.T) {
	const setup = `
		let stored = {label: 'initial'};
		Object.defineProperty(globalThis, 'proxyWave', {configurable: true, value: undefined});
		Object.defineProperty(globalThis, 'ownWave', {
			get() { forceWaveGC(); return stored; },
			set(v) { forceWaveGC(); stored = v; },
		});
	`
	const src = `
		if (ownWave.label !== 'initial') throw new Error('own getter');
		for (var ownWave of [{label: 'updated'}]) {}
		if (ownWave.label !== 'updated') throw new Error('own setter');

		// Force a collection during the inherited HasProperty check, before the
		// VM reuses the name atom and reads the assignment value from the stack.
		delete globalThis.proxyWave;
		let hasCalls = 0, getCalls = 0;
		const target = { proxyWave: {label: 'inherited'} };
		Object.setPrototypeOf(globalThis, new Proxy(target, {
			has(t, key) { hasCalls++; forceWaveGC(); return Reflect.has(t, key); },
			get(t, key, r) { getCalls++; forceWaveGC(); return Reflect.get(t, key, r); },
		}));
		if (proxyWave.label !== 'inherited') throw new Error('proxy getter');
		for (var proxyWave of [{label: 'assigned'}]) {}
		if (proxyWave.label !== 'assigned' || getCalls !== 1 || hasCalls < 2)
			throw new Error('proxy binding');

		let tdz = 0;
		try { waveLexical; } catch (e) { if (e instanceof ReferenceError) tdz++; }
		try { waveLexical = forceWaveGC(); } catch (e) { if (e instanceof ReferenceError) tdz++; }
		let waveLexical = 42;
		tdz * 100 + waveLexical;
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	unit, err := compiler.Compile(src, opts)
	if err != nil {
		t.Fatal(err)
	}
	disasm := compiler.Disassemble(unit)
	for _, op := range []string{"GET_GLOBAL ", "SET_GLOBAL "} {
		if !strings.Contains(disasm, op) {
			t.Fatalf("expected %s in compiled test", op)
		}
	}
	for _, zeal := range []uint32{1, 7} {
		t.Run(strconv.Itoa(int(zeal)), func(t *testing.T) {
			v := newPerfWave3VM(t, zeal)
			if err := v.RegisterHostFunc("forceWaveGC", func(vm *VM, _ []value.Value) (value.Value, error) {
				return value.Undefined(), vm.collectGC()
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := v.Eval(setup, opts); err != nil {
				t.Fatalf("setup: %v", err)
			}
			got, err := v.Eval(src, opts)
			if err != nil || got != value.Int32(242) {
				t.Fatalf("Eval = %v, %v; want 242", got, err)
			}
			if len(v.pinVals) != 0 || len(v.pinOffs) != 0 {
				t.Fatal("global access leaked pins")
			}
		})
	}
}

func TestPerfWave3BuiltinMethodIC(t *testing.T) {
	const src = `
		const m = new Map([[1, 11]]), s = new Set([1]), a = [3];
		function mapGet(o) { return o.get(1); }
		function getMethod(o) { return o.get; }
		function setHas(o) { return o.has(1); }
		function arrayMap(o) { return o.map(x => x + 1)[0]; }
		function strTrim(o) { return o.trim(); }
		function check(b, msg) { if (!b) throw new Error(msg); }
		const original = Map.prototype.get;
		for (let i = 0; i < 5; i++) {
			check(mapGet(m) === 11 && getMethod(m) === original && setHas(s) &&
				arrayMap(a) === 4 && strTrim(' x ') === 'x', 'warm');
		}
		Map.prototype.get = function() { return 22; };
		check(mapGet(m) === 22 && getMethod(m) === Map.prototype.get, 'overwrite');
		m.get = () => 33;
		check(mapGet(m) === 33, 'own shadow');
		let gets = 0;
		Object.defineProperty(m, 'get', {configurable: true, get() {
			check(this === m, 'own receiver'); gets++; return () => 44;
		}});
		check(mapGet(m) === 44 && gets === 1, 'own getter');
		delete m.get;
		check(mapGet(m) === 22, 'remove shadow');
		delete Map.prototype.get;
		Object.prototype.get = () => 55;
		check(mapGet(m) === 55, 'object prototype fallback');
		Object.defineProperty(Object.prototype, 'get', {configurable: true, get() {
			check(this === m, 'prototype receiver'); return () => 66;
		}});
		check(mapGet(m) === 66, 'mutate object prototype');
		delete Object.prototype.get;
		Object.defineProperty(Map.prototype, 'get', {configurable: true, get() {
			check(this === m, 'map prototype receiver'); return () => 77;
		}});
		check(mapGet(m) === 77, 'prototype getter');
		Object.setPrototypeOf(m, {get() { return 88; }});
		check(mapGet(m) === 88, 'replace receiver prototype');
		Set.prototype.has = () => false;
		check(!setHas(s), 'set method overwrite');
		Array.prototype.map = () => [99];
		check(arrayMap(a) === 99, 'array method overwrite');
		a.map = () => [101];
		check(arrayMap(a) === 101, 'array own shadow');
		String.prototype.trim = () => 'changed';
		check(strTrim(' x ') === 'changed', 'string method overwrite');
		1;
	`
	for _, zeal := range []uint32{0, 1, 7} {
		t.Run(strconv.Itoa(int(zeal)), func(t *testing.T) {
			v := newPerfWave3VM(t, zeal)
			got, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil || got != value.Int32(1) {
				t.Fatalf("Eval = %v, %v; want 1", got, err)
			}
		})
	}
}

func TestPerfWave3ObjectPrototypeInvalidatesMethodIC(t *testing.T) {
	v := newPerfWave3VM(t, 0)
	proto := v.arena.GetRoot(arena.RootArrayProto)
	atom, ok := v.arena.FindInternedString("map")
	if !ok {
		t.Fatal("map atom is missing")
	}
	method, ok := v.builtinMethod(proto, atom)
	if !ok {
		t.Fatal("failed to cache Array.prototype.map")
	}
	epoch := v.arena.PrototypeEpoch()
	if err := v.objectSet(v.arena.GetRoot(arena.RootObjectProto), atom, value.Int32(42)); err != nil {
		t.Fatal(err)
	}
	if v.arena.PrototypeEpoch() == epoch {
		t.Fatal("Object.prototype mutation did not invalidate the method IC")
	}
	if got, ok := v.builtinMethod(proto, atom); !ok || got != method {
		t.Fatal("Array.prototype.map no longer shadows Object.prototype.map")
	}
}

func TestPerfWave3AsyncPoolAndMonotonicPromiseIDs(t *testing.T) {
	const src = `
		async function f(x) {
			const saved = {x};
			await Promise.resolve(0);
			await Promise.resolve(1);
			if (x < 0) throw saved;
			return saved.x + 1;
		}
		let sum = 0;
		for (let i = 0; i < 3; i++) sum += await f(i);
		try { await f(-5); } catch (e) { sum -= e.x; }
		const n = await pauseWave();
		for (let i = 0; i < 3; i++) sum += await f(n + i);
		await pauseWave();
		return sum;
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeAsyncFunction}
	for _, zeal := range []uint32{1, 7} {
		t.Run(strconv.Itoa(int(zeal)), func(t *testing.T) {
			fresh := func() *VM {
				v := newPerfWave3VM(t, zeal)
				if err := v.RegisterAsyncHostFunc("pauseWave"); err != nil {
					t.Fatal(err)
				}
				return v
			}
			v := fresh()
			if st, _, err := v.RunAsync(src, opts); err != nil || st != StatusIdle {
				t.Fatalf("RunAsync = %v, %v; want idle", st, err)
			}
			assertPool := func(v *VM) *SuspendedFrame {
				t.Helper()
				if v.freeAsyncFrameCount != 1 || v.freeAsyncFrames[0] == nil {
					t.Fatalf("wanted one pooled frame for sequential calls, got %d", v.freeAsyncFrameCount)
				}
				sf := v.freeAsyncFrames[0]
				if !reflect.DeepEqual(*sf, SuspendedFrame{}) {
					t.Fatalf("pooled frame still holds execution state: %+v", sf)
				}
				for _, live := range v.suspended {
					if live == sf {
						t.Fatal("pooled frame is still visible in the suspended table")
					}
				}
				return sf
			}
			pooled := assertPool(v)
			// Create an unreferenced, settled promise above the pending host PID.
			// GC can reuse its storage, but its ID must stay spent after restore.
			retired, _, err := v.newPromise()
			if err != nil {
				t.Fatal(err)
			}
			v.fulfillPromise(retired, value.Int32(9))
			if err := v.collectGC(); err != nil {
				t.Fatal(err)
			}
			if v.promiseAt(retired) != nil {
				t.Fatal("settled unreachable promise still live")
			}
			state, err := v.ExportIdleState()
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Promises) != int(retired)+1 || state.Promises[retired].Present {
				t.Fatal("snapshot lost the retired PID high-water mark")
			}
			bad := *state
			bad.Promises = slices.Clone(state.Promises)
			bad.Promises[bad.TopPromiseID].ID = retired
			if err := fresh().RestoreIdleState(&bad, src, &opts); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
				t.Fatalf("restore accepted a mismatched promise ID: %v", err)
			}

			restored := fresh()
			if err := restored.RestoreIdleState(state, src, &opts); err != nil {
				t.Fatal(err)
			}
			if restored.freeAsyncFrameCount != 0 {
				t.Fatal("restore imported another VM's pool")
			}

			for _, run := range []*VM{v, restored} {
				pid, _, err := run.newPromise()
				if err != nil || pid <= retired {
					t.Fatalf("allocated PID %d after retired PID %d: %v", pid, retired, err)
				}
				if err := run.resolvePromise(retired, value.Int32(99)); err != nil || run.promiseAt(pid).state != promisePending {
					t.Fatal("resolving retired PID affected a newer promise")
				}
				run.fulfillPromise(pid, value.Undefined())
				if err := run.ResolveHostCall(run.pendingHostCalls[0].ID, value.Int32(6)); err != nil {
					t.Fatal(err)
				}
				if st, _, err := run.Step(); err != nil || st != StatusIdle {
					t.Fatalf("after first resume: %v, %v; want idle", st, err)
				}
				if got := assertPool(run); (got == pooled) != (run == v) {
					t.Fatal("async frame not reused by its owning VM, or shared with another VM")
				}
				if err := run.ResolveHostCall(run.pendingHostCalls[0].ID, value.Undefined()); err != nil {
					t.Fatal(err)
				}
				if st, got, err := run.Step(); err != nil || st != StatusDone || got != value.Int32(35) {
					t.Fatalf("after second resume: %v, %v, %v; want done, 35", st, got, err)
				}
			}
		})
	}
}

func TestPerfWave3StringNumberConcat(t *testing.T) {
	v := newPerfWave3VM(t, 7)
	const src = `
		function left(n) { return 'x' + n; }
		function right(n) { return n + 'x'; }
		[left(-47), right(-47), left(-2147483648), right(-2147483648),
		 left(-0), right(-0), left(2.5), right(2147483648)].join(',');
	`
	got, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	if want := "x-47,-47x,x-2147483648,-2147483648x,x0,0x,x2.5,2147483648x"; !got.IsString() || v.arena.ReadString(got.RefOffset()) != want {
		t.Fatalf("unexpected concatenations: %v", v.toStringNoAlloc(got))
	}
}

func TestPerfWave3StringInt32ConcatArenaBoundary(t *testing.T) {
	for _, strFirst := range []bool{true, false} {
		for _, over := range []int{0, 1} {
			t.Run(strconv.FormatBool(strFirst)+"/over="+strconv.Itoa(over), func(t *testing.T) {
				cfg := libcm.DefaultConfig()
				cfg.MemoryLimitBytes = 256 * 1024
				v, err := New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				v.SetGCZeal(0)
				if err := v.collectGC(); err != nil {
					t.Fatal(err)
				}
				// At the limit, the source and result each occupy half of a
				// bounded workspace (the result has 8 extra digits).
				const header = 2 * arena.CellHeaderSize
				const digits = 8
				fill := (v.arena.RemainingBytes() - 2*header - digits) / 16 * 8
				if v.arena.RemainingBytes()-(2*(fill+header)+digits) == 8 {
					pad, err := v.arena.AllocString("x")
					if err != nil {
						t.Fatal(err)
					}
					// Keep the padding string live so the retry cannot reclaim it.
					v.pinVals = append(v.pinVals, value.StringRef(pad))
					fill -= 8
				}
				srcOff, err := v.arena.AllocString(strings.Repeat("a", int(fill)))
				if err != nil {
					t.Fatal(err)
				}
				n := int32(12345678)
				if over != 0 {
					n = 123456789
				}
				got, err := v.concatStringInt32(srcOff, n, strFirst)
				if over != 0 {
					if !errors.Is(err, libcm.ErrOutOfMemory) {
						t.Fatalf("oversized concatenation error = %v; want OOM", err)
					}
					return
				}
				if err != nil || v.arena.RemainingBytes() != 0 || !got.IsString() || v.arena.StringLen(got.RefOffset()) != fill+digits {
					t.Fatalf("at-limit concatenation = %v, %v, %d bytes remaining", got, err, v.arena.RemainingBytes())
				}
			})
		}
	}
}
