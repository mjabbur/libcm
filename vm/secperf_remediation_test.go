package vm

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

var remediationAsyncOpts = compiler.CompileOptions{Mode: compiler.ModeAsyncFunction}

func remediationVM(t *testing.T, cfg libcm.Config) *VM {
	t.Helper()
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func remediationGCVM(t *testing.T) *VM {
	t.Helper()
	v := remediationVM(t, libcm.DefaultConfig())
	v.SetGCZeal(7)
	if err := v.RegisterHostFunc("compact", func(vm *VM, _ []value.Value) (value.Value, error) {
		return value.Undefined(), vm.collectGC()
	}); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSecPerfRemediationProxySet(t *testing.T) {
	for _, tc := range []struct{ name, setup, receiver, key string }{
		{"direct", "", "proxy", "remediationDirect"},
		{"objectProto", "", "Object.create(proxy)", "remediationInherited"},
		{"primitiveProto", "Object.setPrototypeOf(Number.prototype, proxy);", "37", "remediationPrimitive"},
		{"arrayIndexProto", "", "Object.setPrototypeOf([], proxy)", "317"},
		{"arrayNamedProto", "", "Object.setPrototypeOf([], proxy)", "remediationArray"},
	} {
		for _, zeal := range []uint32{0, 7} {
			t.Run(tc.name+"/zeal="+strconv.Itoa(int(zeal)), func(t *testing.T) {
				v := remediationVM(t, libcm.DefaultConfig())
				v.SetGCZeal(zeal)
				moved := false
				if err := v.RegisterHostFunc("compact", func(vm *VM, args []value.Value) (value.Value, error) {
					probe := args[0]
					before := probe.RefOffset()
					defer vm.pinVal(&probe)()
					err := vm.collectGC()
					moved = before != probe.RefOffset()
					return value.Undefined(), err
				}); err != nil {
					t.Fatal(err)
				}
				if zeal == 0 {
					// With allocation-triggered GC off, leave a hole before
					// all script allocations so the trap must move the key.
					if _, err := v.allocString(strings.Repeat("dead", 512)); err != nil {
						t.Fatal(err)
					}
				}
				lhs := "receiver[key('!" + tc.key + "')]"
				if tc.name == "primitiveProto" {
					lhs = "receiver." + tc.key // named primitive assignment walks the prototype chain
				}
				src := `"use strict";
					let traps = 0;
					const proxy = new Proxy({}, { set(t, k) { traps++; compact(k); return false; } });
					` + tc.setup + `
					const receiver = ` + tc.receiver + `;
					function key(s) { return s.slice(1); }
					try { ` + lhs + ` = 1; }
					catch (e) { return traps === 1 && e instanceof TypeError && e.message.includes(key('!` + tc.key + `')); }
					return false;`
				got, err := v.Eval(src, remediationAsyncOpts)
				if err != nil || got != value.Bool(true) || (zeal == 0 && !moved) {
					t.Fatalf("proxy false-return assignment: got %v, %v (key moved: %t)", v.toStringNoAlloc(got), err, moved)
				}
			})
		}
	}
}

func TestSecPerfRemediationComputedMethod(t *testing.T) {
	v := remediationGCVM(t)
	const src = `
		function receiver(prefix) { return prefix.concat('llo'); }
		function convert() { const tmp = Array(20).fill('slice'); compact(); return tmp[0]; }
		const a = receiver('he')[{toString: convert}](1);
		const b = receiver('ye')[{[Symbol.toPrimitive]: convert}](1);
		return a === 'ello' && b === 'ello';`
	opts := remediationAsyncOpts
	unit, err := compiler.Compile(src, opts)
	if err != nil || !strings.Contains(compiler.Disassemble(unit), "GET_ELEM_METHOD") {
		t.Fatalf("expected fused computed-method instruction: %v", err)
	}
	if got, err := v.Eval(src, opts); err != nil || got != value.Bool(true) {
		t.Fatalf("computed methods: got %v, %v", got, err)
	}
}

func TestSecPerfRemediationPrototypeIC(t *testing.T) {
	v := remediationGCVM(t)
	const src = `
		const map = new Map([[1, 11]]), proto = Map.prototype;
		function read() { return map.get(1); }
		function check(want) { if (read() !== want) throw new Error('stale method cache: ' + want); }
		check(11); check(11); compact(); check(11);
		proto.get = () => 22; check(22); compact(); check(22);
		Object.defineProperty(proto, 'get', {configurable: true, value: () => 33}); check(33);
		let gets = 0;
		Object.defineProperty(proto, 'get', {configurable: true, get() {
			if (this !== map) throw new Error('wrong receiver');
			gets++; compact(); return () => 44;
		}});
		check(44); check(44);
		Object.setPrototypeOf(proto, new Proxy({}, {get(t, k, r) {
			if (k !== 'get' || r !== map) throw new Error('wrong proxy lookup');
			compact(); return () => 55;
		}}));
		delete proto.get;
		check(55); check(55);
		return gets;`
	if got, err := v.Eval(src, remediationAsyncOpts); err != nil || got != value.Int32(2) {
		t.Fatalf("prototype invalidation: got %v, %v", got, err)
	}
}

func TestSecPerfRemediationRegExpLastIndex(t *testing.T) {
	v := remediationGCVM(t)
	const src = `
		const first = new RegExp('a', 'g'), second = new RegExp('a', 'g');
		first.lastIndex = 2;
		compact();
		const a = first.exec('aba');
		const b = second.exec('aba');
		compact();
		const ok = a.index === 2 && b.index === 0 && first.lastIndex === 3 && second.lastIndex === 1;
		first.exec('aba');
		return ok && first.lastIndex === 0 && second.lastIndex === 1;`
	if got, err := v.Eval(src, remediationAsyncOpts); err != nil || got != value.Bool(true) {
		t.Fatalf("RegExp lastIndex isolation: got %v, %v", got, err)
	}
}

func remediationIdle(t *testing.T, v *VM, src string) *SnapshotState {
	t.Helper()
	if err := v.RegisterAsyncHostFunc("hold"); err != nil {
		t.Fatal(err)
	}
	if st, _, err := v.RunAsync(src, remediationAsyncOpts); err != nil || st != StatusIdle {
		t.Fatalf("RunAsync = %v, %v", st, err)
	}
	state, err := v.ExportIdleState()
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func remediationRestoreTarget(t *testing.T, cfg libcm.Config) *VM {
	t.Helper()
	v := remediationVM(t, cfg)
	if err := v.RegisterAsyncHostFunc("hold"); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSecPerfRemediationSuspendedBurst(t *testing.T) {
	v := remediationVM(t, libcm.DefaultConfig())
	const src = `
		async function short() { await 0; }
		for (let i = 0; i < 512; i++) short();
		return await hold();`
	state := remediationIdle(t, v, src)
	if len(v.suspended) != 1 || cap(v.suspended) > 64 || len(state.Suspended) != 1 {
		t.Fatalf("post-burst suspended directory: len=%d cap=%d exported=%d", len(v.suspended), cap(v.suspended), len(state.Suspended))
	}
	if v.nextPromiseID < 1024 {
		t.Fatalf("PID high-water mark regressed: %d", v.nextPromiseID)
	}
}

func TestSecPerfRemediationSuspendedSlotReuse(t *testing.T) {
	v := remediationVM(t, libcm.DefaultConfig())
	const src = `
		async function relay(n) {
			await 0;
			if (n > 0) relay(n - 1);
			else await hold();
		}
		relay(512);
		return await hold();`
	remediationIdle(t, v, src)
	// Each relay begins its successor before freeing its own directory
	// slot. Tail trimming alone cannot keep this pattern bounded.
	if len(v.suspended) > 3 || cap(v.suspended) > 8 {
		t.Fatalf("relayed suspended directory: len=%d cap=%d", len(v.suspended), cap(v.suspended))
	}
}

func TestSecPerfRemediationRestorePromisePool(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewFromBase(img, cfg)
	if err != nil {
		t.Fatal(err)
	}
	const src = `return await hold();`
	state := remediationIdle(t, v, src)
	for i := 0; i < 384; i++ {
		state.Promises = append(state.Promises, PromiseSnapshot{
			Present: true, ID: int32(len(state.Promises)), ObjOff: arena.NullOffset,
			State: uint8(promiseFulfilled), Result: value.Undefined(),
		})
	}
	for i := 0; i < 8; i++ {
		if err := v.ResetFromBase(img, cfg); err != nil {
			t.Fatal(err)
		}
		if err := v.RegisterAsyncHostFunc("hold"); err != nil {
			t.Fatal(err)
		}
		if err := v.RestoreIdleState(state, src, nil); err != nil {
			t.Fatal(err)
		}
		if v.freePromiseRecords != nil || v.freePromiseRecordCount != 0 {
			t.Fatalf("restore %d retained free promise records from a previous generation", i)
		}
	}
}

func TestSecPerfRemediationTopRejection(t *testing.T) {
	v := remediationVM(t, libcm.DefaultConfig())
	reports := 0
	v.onUnhandledRejection = func(_ *VM, _ value.Value) { reports++ }
	var prev int32 = -1
	for i := 0; i < 32; i++ {
		if _, err := v.Eval(`throw new Error('top-level rejection');`, remediationAsyncOpts); err == nil || !strings.Contains(err.Error(), "top-level rejection") {
			t.Fatalf("Eval did not deliver the rejection: %v", err)
		}
		if err := v.collectGC(); err != nil {
			t.Fatal(err)
		}
		if v.topPromiseID <= prev || v.promiseAt(prev) != nil || len(v.promises) != 1 || reports != 0 {
			t.Fatalf("eval %d: PID %d after %d, %d retained records, %d unhandled reports", i, v.topPromiseID, prev, len(v.promises), reports)
		}
		prev = v.topPromiseID
	}
}

func TestSecPerfRemediationExportDirectoryLimits(t *testing.T) {
	v := remediationVM(t, libcm.DefaultConfig())
	remediationIdle(t, v, `return await hold();`)
	v.suspended = append(v.suspended, make([]*SuspendedFrame, MaxSnapshotSuspendedEntries)...)
	if _, err := v.ExportIdleState(); err != nil || len(v.suspended) != 1 || cap(v.suspended) > 64 {
		t.Fatalf("export did not trim trailing holes: len=%d cap=%d err=%v", len(v.suspended), cap(v.suspended), err)
	}
	v.suspended = append(v.suspended, make([]*SuspendedFrame, MaxSnapshotSuspendedEntries)...)
	v.suspended[MaxSnapshotSuspendedEntries] = &SuspendedFrame{}
	if _, err := v.ExportIdleState(); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("suspended export limit: %v", err)
	}
	v.suspended = v.suspended[:1]
	v.nextPromiseID = MaxSnapshotPromiseEntries + 1
	if _, err := v.ExportIdleState(); !errors.Is(err, libcm.ErrOutOfMemory) || v.nextPromiseID != MaxSnapshotPromiseEntries+1 {
		t.Fatalf("promise export limit: next PID %d, err=%v", v.nextPromiseID, err)
	}
}

func TestSecPerfRemediationRestorePromiseLimit(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 << 10
	v := remediationVM(t, cfg)
	const src = `return await hold();`
	state := remediationIdle(t, v, src)
	limit := v.maxLivePromises()
	addSettled := func() {
		state.Promises = append(state.Promises, PromiseSnapshot{
			Present: true, ID: int32(len(state.Promises)), ObjOff: arena.NullOffset,
			State: uint8(promiseFulfilled), Result: value.Undefined(),
		})
	}
	for len(state.Promises) < limit {
		addSettled()
	}
	state.Promises = append(state.Promises, PromiseSnapshot{}) // sparse PID high-water mark
	v = remediationRestoreTarget(t, cfg)
	if err := v.RestoreIdleState(state, src, nil); err != nil || len(v.promises) != limit || v.nextPromiseID != int32(limit+1) {
		t.Fatalf("restore at limit: live=%d next=%d err=%v", len(v.promises), v.nextPromiseID, err)
	}
	// Restore requires the pre-script proto registry. Use a fresh target
	// with a live host call and verify that failure leaves it untouched.
	v = remediationRestoreTarget(t, cfg)
	if _, err := v.queueAsyncHostCall("hold", nil); err != nil {
		t.Fatal(err)
	}
	first, next, hostID := v.promises[0], v.nextPromiseID, v.pendingHostCalls[0].ID
	checkUnchanged := func() {
		t.Helper()
		if len(v.promises) != 1 || v.promises[0] != first || v.nextPromiseID != next || len(v.pendingHostCalls) != 1 || v.pendingHostCalls[0].ID != hostID || v.Status() != StatusReady {
			t.Fatal("failed restore mutated live state")
		}
	}
	addSettled()
	if err := v.RestoreIdleState(state, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) || !strings.Contains(err.Error(), "live promise count") {
		t.Fatalf("restore above limit: %v", err)
	}
	checkUnchanged()
	state.Promises = state.Promises[:limit+1]
	state.Promises[state.TopPromiseID].ObjOff = arena.NullOffset
	if err := v.RestoreIdleState(state, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) || !strings.Contains(err.Error(), "lacks a backing object") {
		t.Fatalf("objectless pending promise restore: %v", err)
	}
	checkUnchanged()
}

func TestSecPerfRemediationRestoreHostCallsAndStack(t *testing.T) {
	const src = `hold(); return 40 + await hold();`
	for _, tc := range []struct {
		name, diagnostic string
		mutate           func(*SnapshotState)
	}{
		{"duplicateID", "duplicate pending host-call ID", func(s *SnapshotState) { s.PendingCalls[1].ID = s.PendingCalls[0].ID }},
		{"duplicatePromise", "duplicate pending host-call promise", func(s *SnapshotState) { s.PendingCalls[1].PromiseID = s.PendingCalls[0].PromiseID }},
		{"staleNextID", "not below next host-call ID", func(s *SnapshotState) { s.NextHostCallID = s.PendingCalls[1].ID }},
		{"settledPromise", "is settled", func(s *SnapshotState) { s.Promises[s.PendingCalls[0].PromiseID].State = uint8(promiseFulfilled) }},
		{"shortStack", "invalid operand stack depth", func(s *SnapshotState) { s.Suspended[0].OperandStack = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := remediationVM(t, libcm.DefaultConfig())
			state := remediationIdle(t, v, src)
			if len(state.Suspended[0].OperandStack) != 1 {
				t.Fatal("test requires one saved operand")
			}
			if err := remediationRestoreTarget(t, v.cfg).RestoreIdleState(state, src, nil); err != nil {
				t.Fatalf("restore untampered snapshot: %v", err)
			}
			v = remediationRestoreTarget(t, v.cfg)
			tc.mutate(state)
			if err := v.RestoreIdleState(state, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("restore: got %v, want %q", err, tc.diagnostic)
			}
		})
	}
}

func TestSecPerfRemediationHostCallIDExhaustion(t *testing.T) {
	v := remediationVM(t, libcm.DefaultConfig())
	v.nextHostCallID = math.MaxUint32 - 1
	if _, err := v.queueAsyncHostCall("hold", nil); err != nil || v.pendingHostCalls[0].ID != math.MaxUint32-1 {
		t.Fatalf("last usable host ID: %v", err)
	}
	if _, err := v.queueAsyncHostCall("hold", nil); !errors.Is(err, libcm.ErrOutOfMemory) || v.nextHostCallID != math.MaxUint32 || len(v.promises) != 1 {
		t.Fatalf("host ID exhaustion: next %d, promises %d, err=%v", v.nextHostCallID, len(v.promises), err)
	}
}

func TestSecPerfRemediationRestoreYieldStack(t *testing.T) {
	v := remediationVM(t, libcm.DefaultConfig())
	const src = `
		function* gen() {
			let total = 0;
			for (const n of [10, 20]) {
				try {
					switch (n) { case 10: total += n + (yield 1); continue; default: break; }
				} catch (_) { total = -1000; } finally { total++; }
			}
			return total;
		}
		const it = gen();
		it.next();
		return it.next(await hold()).value;`
	state := remediationIdle(t, v, src)
	restored := remediationRestoreTarget(t, v.cfg)
	if err := restored.RestoreIdleState(state, src, nil); err != nil {
		t.Fatalf("restore with for-of/switch/try finally: %v", err)
	}
	if err := restored.ResolveHostCall(state.PendingCalls[0].ID, value.Int32(5)); err != nil {
		t.Fatal(err)
	}
	if status, got, err := restored.Step(); status != StatusDone || got != value.Int32(17) || err != nil {
		t.Fatalf("resume generator: status=%v got=%v err=%v", status, got, err)
	}
	for i := range state.Suspended {
		if state.Suspended[i].Kind != uint8(SuspendGenerator) {
			continue
		}
		if len(state.Suspended[i].OperandStack) < 1 {
			t.Fatal("generator did not save any operands")
		}
		state.Suspended[i].OperandStack = nil
		if err := remediationRestoreTarget(t, v.cfg).RestoreIdleState(state, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) || !strings.Contains(err.Error(), "invalid operand stack depth") {
			t.Fatalf("restore with missing yield operands: %v", err)
		}
		return
	}
	t.Fatal("missing suspended generator")
}
