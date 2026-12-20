package vm

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

var tierScript = compiler.CompileOptions{Mode: compiler.ModeScript}

func tierVM(t *testing.T, budget uint32) *VM {
	t.Helper()
	cfg := libcm.DefaultConfig()
	if budget != 0 {
		cfg.MemoryLimitBytes = budget
	}
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func tierEval(t *testing.T, v *VM, src string, want string) {
	t.Helper()
	got, err := v.Eval(src, tierScript)
	if err != nil || v.ToString(got) != want {
		t.Fatalf("got %v (%v), want %q", v.ToString(got), err, want)
	}
}

func TestTierVM01LocalsBudget(t *testing.T) {
	v := tierVM(t, 256<<10)
	proto := &compiler.FuncProto{LocalCount: 5000, ArgumentsSlot: -1}
	init := func() (callFrame, error) {
		return v.initFrameLocals(proto, 0, arena.NullOffset, arena.NullOffset, value.Undefined(), nil, false, value.Undefined())
	}
	before := v.fuelUsed
	frame, err := init()
	if err != nil || v.fuelUsed-before != 1+uint64(proto.LocalCount)/16 {
		t.Fatalf("locals init: fuel=%d err=%v", v.fuelUsed-before, err)
	}
	v.frames = append(v.frames, frame)
	if _, err := init(); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("recursive locals exceeded budget: %v", err)
	}
	sf := &SuspendedFrame{}
	before = v.fuelUsed
	if err := v.captureFrame(0, sf); err != nil || v.fuelUsed-before != 1+uint64(proto.LocalCount)/16 {
		t.Fatalf("capture: fuel=%d err=%v", v.fuelUsed-before, err)
	}
	if _, err := init(); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("suspended + active locals exceeded budget: %v", err)
	}
	v.clearSuspendedState(sf)
	if _, err := init(); err != nil {
		t.Fatalf("released locals not reusable: %v", err)
	}
	v.localsBuf = make([]value.Value, 0, v.localsLimit()*2)
	if err := v.SetLimit(256 << 10); err != nil || v.localsBuf != nil {
		t.Fatalf("SetLimit retained oversized locals: cap=%d err=%v", cap(v.localsBuf), err)
	}
}

func TestTierVM02TypedArrayCopies(t *testing.T) {
	v := tierVM(t, 0)
	tierEval(t, v, `(() => {
		const buf = new ArrayBuffer(8);
		const src = new Uint8Array(buf, 0, 4);
		src.set([5, 6, 7, 8]);
		const dst = new Uint16Array(buf);
		dst.set(src);
		return [dst.join(','), new Float64Array(dst).join(','),
			new BigUint64Array(new BigInt64Array([-1n]))[0],
			new Uint8Array({length:2, get 0(){this[1] = 9; return 3}}).join(',')].join(';');
	})()`, "5,6,7,8;5,6,7,8;18446744073709551615;3,9")
	tierEval(t, v, `(() => {
		let step = 0;
		const x = new Uint8Array({*[Symbol.iterator]() {
			yield {valueOf() {return step;}};
			step = 12;
			yield 8;
		}});
		return x.join(',');
	})()`, "12,8")
	tierEval(t, v, `(() => {
		const a = [{n: 9}, {n: 1}, {n: 5}];
		a.sort((x, y) => ({result: x.n - y.n}).result);
		return a[0].n + ':' + a[1].n + ':' + a[2].n;
	})()`, "1:5:9")
	for _, src := range []string{
		`new Uint16Array({length: 100000000})`,
		`(() => {const b = new ArrayBuffer(128); new Uint16Array(b).set(new Uint8Array(b, 0, 64));})()`,
		`[4, 2, 1, 3].sort((a, b) => a - b)`,
	} {
		// Simulate the scratch already held by an outer reentrant operation.
		v.heapScratch = uint64(v.memoryBudget()) - 32
		if _, err := v.Eval(src, tierScript); !errors.Is(err, libcm.ErrOutOfMemory) {
			t.Fatalf("%s: got %v, want OOM", src, err)
		}
		v.heapScratch = 0
	}
}

func TestTierVM03OwnKeysPreflight(t *testing.T) {
	for _, src := range []string{
		`Reflect.ownKeys(new Uint8Array(4000))`,
		`Reflect.ownKeys(new Array(4000).fill(0))`,
		`Object.keys(new Array(4000).fill(0))`,
	} {
		v := tierVM(t, 256<<10)
		if _, err := v.Eval(src, tierScript); !errors.Is(err, libcm.ErrOutOfMemory) {
			t.Fatalf("%s: got %v, want OOM", src, err)
		}
	}
	v := tierVM(t, 0)
	tierEval(t, v, `(() => {
		const s = Symbol('s'), a = [, 1, , 3];
		a.z = 9; a[s] = 8;
		const keys = Reflect.ownKeys(a);
		const ta = new Uint8Array(2); ta[s] = 1; ta.x = 2;
		const tk = Reflect.ownKeys(ta);
		return keys.slice(0, -1).join(',') + ':' + (keys[4] === s) + ';' +
			tk.slice(0, -1).join(',') + ':' + (tk[3] === s);
	})()`, "1,3,length,z:true;0,1,x:true")
}

func TestTierVM04PromiseWorkBudgets(t *testing.T) {
	for _, method := range []string{"race", "all", "any", "allSettled"} {
		for _, item := range []string{`new Promise(() => {})`, `Promise.resolve(42)`} {
			v := tierVM(t, 256<<10)
			// Reusing one input isolates pending reactions from settled-input
			// microtasks without requiring many JS promise objects.
			src := fmt.Sprintf(`(() => {const p = %s; return Promise.%s(new Array(3000).fill(p));})()`, item, method)
			if _, err := v.Eval(src, tierScript); !errors.Is(err, libcm.ErrOutOfMemory) || !v.promiseOOM {
				t.Fatalf("%s, %s: got %v (promise OOM=%v)", method, item, err, v.promiseOOM)
			}
		}
	}
}

func TestTierVM04SettledRaceStillConsumesIterator(t *testing.T) {
	v := tierVM(t, 0)
	if err := v.RegisterHostFunc("checkpoint", func(v *VM, _ []value.Value) (value.Value, error) {
		return value.Undefined(), v.drainMicrotasks()
	}); err != nil {
		t.Fatal(err)
	}
	tierEval(t, v, `(() => {
		const a = Promise.resolve(1), b = new Promise(() => {}), c = Promise.resolve(3);
		let steps = 0, calls = 0;
		c.then = function(resolve) { calls++; resolve(4); };
		Promise.race({ *[Symbol.iterator]() {
			steps++; yield a;
			checkpoint();
			steps++; yield b;
			steps++; yield c;
			steps++;
		}});
		return steps + ':' + calls;
	})()`, "4:1")
	for _, pr := range v.promises {
		if pr.state == promisePending && pr.hasFirstReaction {
			t.Fatal("settled race attached a reaction to a pending input")
		}
	}
}

func TestTierVM10BoundedUnitCache(t *testing.T) {
	v := tierVM(t, 0)
	for i := 0; i < maxCachedUnits+4; i++ {
		src := fmt.Sprintf("%d", i)
		tierEval(t, v, src, src)
	}
	if len(v.unitCache) != maxCachedUnits || len(v.unitCacheOrder) != maxCachedUnits {
		t.Fatalf("cache length=%d, order=%d", len(v.unitCache), len(v.unitCacheOrder))
	}
	if _, ok := v.unitCache[unitCacheKey{mode: tierScript.Mode, src: "0"}]; ok {
		t.Fatal("oldest entry survived FIFO eviction")
	}
	v = tierVM(t, 512<<10)
	for i := 0; i < 5; i++ {
		tierEval(t, v, fmt.Sprintf("%d /* %s */", i, strings.Repeat("x", 22000)), fmt.Sprint(i))
	}
	if n := len(v.unitCache); n < 1 || n >= 5 || v.unitCacheBytes > v.unitCacheLimit() {
		t.Fatalf("byte FIFO: entries=%d bytes=%d limit=%d", n, v.unitCacheBytes, v.unitCacheLimit())
	}
	if _, err := v.Eval(`new Uint8Array({length: 100000000})`, tierScript); !errors.Is(err, libcm.ErrOutOfMemory) || len(v.unitCache) != 0 {
		t.Fatalf("OOM did not evict cache: err=%v entries=%d", err, len(v.unitCache))
	}
}

func TestTierVM11ResetRetention(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewFromBase(img, cfg)
	if err != nil {
		t.Fatal(err)
	}
	v.addPromiseRecord(v.allocPromiseRecord())
	v.microtasks = make([]microtask, 1, 8)
	v.microtasks[0].referrer = "stale reference"
	v.pinnedVals = append(v.pinnedVals, new(value.Value))
	v.pinnedVals = v.pinnedVals[:0] // stale pointer outside len, inside cap
	v.localsBuf = make([]value.Value, 100)
	if err := v.ResetFromBase(img, cfg); err != nil {
		t.Fatal(err)
	}
	if cap(v.promises) == 0 || v.freePromiseRecordCount != 32 || cap(v.microtasks) != 8 || v.microtasks[:1][0].referrer != "" || v.pinnedVals[:1][0] != nil || cap(v.localsBuf) != 100 {
		t.Fatal("warm reset discarded reusable buffers or retained references")
	}
	v.promises = make([]*promiseRecord, 0, 513)
	for v.freePromiseRecordCount < 513 {
		v.recyclePromiseRecord(new(promiseRecord))
	}
	v.microtasks = make([]microtask, 0, 513)
	v.pinnedVals = make([]*value.Value, 0, 257)
	v.gcRootsBuf = make([]uint32, 0, 513)
	v.localsBuf = make([]value.Value, 0, 1025)
	v.gcRemapValPtrs = make(map[*value.Value]struct{})
	for i := 0; i < 257; i++ {
		v.gcRemapValPtrs[new(value.Value)] = struct{}{}
	}
	v.suspended = make([]*SuspendedFrame, 0, 129)
	v.arrayBatch = arrayCallbackBatch{kind: batchReduce, pv: 1024}
	if err := v.ResetFromBase(img, cfg); err != nil {
		t.Fatal(err)
	}
	if v.promises != nil || v.freePromiseRecords != nil || v.microtasks != nil || v.pinnedVals != nil ||
		v.gcRootsBuf != nil || v.gcRemapValPtrs != nil || v.localsBuf != nil || v.suspended != nil || v.arrayBatch != (arrayCallbackBatch{}) {
		t.Fatal("reset retained oversized scratch or an aborted array batch")
	}
	tierEval(t, v, `[1, 2].map(x => x + 1).join(',')`, "2,3")
}

func TestTierVM12DeleteClosurePrototypeMovingGC(t *testing.T) {
	v := tierVM(t, 0)
	v.SetGCZeal(7)
	tierEval(t, v, `(() => {
		for (let i = 0; i < 32; i++) {
			const garbage = {i};
			const fn = function C() {};
			if (Reflect.deleteProperty(fn, 'prototype') || fn.prototype.constructor !== fn) return false;
		}
		return true;
	})()`, "true")
	if v.arena.GCCount() == 0 {
		t.Fatal("did not exercise moving GC")
	}
}

func TestTierVM13BatchThrowAndReentrantCall(t *testing.T) {
	v := tierVM(t, 0)
	seen := 0
	if err := v.RegisterHostFunc("reenter", func(v *VM, args []value.Value) (value.Value, error) {
		if v.arrayBatch.kind != 0 {
			seen++
		}
		_, err := v.Call(args[0], value.Undefined())
		if err == nil {
			t.Error("nested throw was not delivered")
		}
		return value.Int32(10), nil
	}); err != nil {
		t.Fatal(err)
	}
	tierEval(t, v, `(() => {
		try { [1, 2].map(x => { if (x === 2) throw 7; return x }); }
		catch (e) { if (e !== 7) return 'bad throw'; }
		return [1, 2, 3].map(x => x + reenter(() => { try { throw 9; } finally {} })).join(',');
	})()`, "11,12,13")
	if seen == 0 || v.arrayBatch != (arrayCallbackBatch{}) || v.abortedArrayBatch.kind != 0 || v.nestingDepth != 0 || len(v.stack) != 0 || len(v.tryStack) != 0 {
		t.Fatalf("reentrant throw left state behind (active batches observed: %d)", seen)
	}
}

func TestTierVM13ReentrantPanic(t *testing.T) {
	if libcm.EnvPanicRecoveryDisabled() {
		t.Skip("intentional host panic requires recovery")
	}
	v := tierVM(t, 0)
	seen := 0
	if err := v.RegisterHostFunc("bomb", func(*VM, []value.Value) (value.Value, error) { panic("test panic") }); err != nil {
		t.Fatal(err)
	}
	if err := v.RegisterHostFunc("catchPanic", func(v *VM, args []value.Value) (value.Value, error) {
		depth, sp, tries, nesting := len(v.frames), len(v.stack), len(v.tryStack), v.nestingDepth
		if v.arrayBatch.kind != 0 {
			seen++
		}
		_, err := v.Call(args[0], value.Undefined())
		if !errors.Is(err, libcm.ErrInternalPanic) {
			return value.Undefined(), fmt.Errorf("nested panic not delivered: %v", err)
		}
		if len(v.frames) != depth || len(v.stack) != sp || len(v.tryStack) != tries || v.nestingDepth != nesting || v.arrayBatch.kind != 0 {
			t.Error("nested panic did not restore the caller's boundary")
		}
		return value.Int32(10), nil
	}); err != nil {
		t.Fatal(err)
	}
	tierEval(t, v, `(() => {
		const inner = () => { try { return 1 + bomb(); } finally {} };
		return [1, 2, 3].map(x => x + catchPanic(inner)).join(',');
	})()`, "11,12,13")
	if seen == 0 || v.arrayBatch != (arrayCallbackBatch{}) || v.abortedArrayBatch.kind != 0 || v.nestingDepth != 0 {
		t.Fatal("panic test did not enter or clean up an active batch")
	}
	if _, err := v.Eval(`[1, 2].map(x => 1 + bomb())`, tierScript); !errors.Is(err, libcm.ErrInternalPanic) || v.arrayBatch.kind != 0 {
		t.Fatalf("outer panic leaked state: %v", err)
	}
}

func TestTierVMF9RegExpBrand(t *testing.T) {
	v := tierVM(t, 0)
	tierEval(t, v, `(() => {
		const a = [53]; Object.defineProperty(a, 'length', {writable: false});
		const p = RegExp.prototype;
		let count = 0;
		for (const f of [p.exec, Object.getOwnPropertyDescriptor(p, 'source').get,
			Object.getOwnPropertyDescriptor(p, 'global').get, p[Symbol.match]]) {
			try { f.call(a, '53'); } catch (e) { if (e instanceof TypeError) count++; }
		}
		return count + ':' + RegExp(a).source + ':' + /hi/.exec('hi')[0];
	})()`, "4:53:hi")
}
