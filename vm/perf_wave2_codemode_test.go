package vm

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func wave2Eval(t *testing.T, v *VM, src, want string) {
	t.Helper()
	got, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || v.ToString(got) != want {
		t.Fatalf("got %s, %v; want %s", v.ToString(got), err, want)
	}
}

func TestCodemodeWave2LiteralTemplate(t *testing.T) {
	v := newPerfWave3VM(t, 0) // Learn the template before forcing mid-literal GC.
	if err := v.RegisterHostFunc("compactLiteral", func(vm *VM, _ []value.Value) (value.Value, error) {
		return value.Int32(22), vm.collectGC()
	}); err != nil {
		t.Fatal(err)
	}
	wave2Eval(t, v, `
		function makeLiteral(mode) {
			return { a: { label: 'first' }, b: mode === 0 ? 22 : mode === 1 ? compactLiteral() : failLiteral(), c: 3, d: 4 };
		}
		function failLiteral() { throw 71; }
		for (let i = 0; i < 4; i++) makeLiteral(0);
		Object.keys(makeLiteral(0)).join(',');`, "a,b,c,d")
	var tpl literalTemplate
	for _, candidate := range v.hot.litTemplates {
		if candidate.epoch == v.gcEpoch && candidate.count == 4 {
			tpl = candidate
			break
		}
	}
	if tpl.count != 4 {
		t.Fatal("literal did not learn a template")
	}

	// Exercise a mismatched runtime key directly, without using an ineligible
	// computed literal. A bailout may not install any of the unvisited keys.
	alt, err := v.internString("different")
	if err != nil {
		t.Fatal(err)
	}
	off, err := v.allocLiteralObject(tpl.protoKey, tpl.pc, &compiler.FuncProto{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := v.tryLiteralSlot(off, tpl.keys[0], value.Int32(11), 7, 100); !ok {
		t.Fatal("first template entry did not hit")
	}
	if _, ok := v.tryLiteralSlot(off, alt, value.Int32(99), 7, 100); ok {
		t.Fatal("mismatched template entry hit")
	}
	if _, ok := v.tryDefineLiteralProp(value.ObjectRef(off), value.StringRef(alt), value.Int32(99), 7, 100); !ok {
		t.Fatal("generic insertion after mismatch failed")
	}
	if got, ok := v.arena.ObjectGet(off, tpl.keys[0]); !ok || got != value.Int32(11) {
		t.Fatal("template prefix is not discoverable by the normal probe")
	}
	for _, key := range tpl.keys[1:tpl.count] {
		if _, ok := v.arena.ObjectGet(off, key); ok {
			t.Fatal("unvisited template property is visible")
		}
	}

	wave2Eval(t, v, `
		let caughtLiteral = 0;
		try { makeLiteral(2); } catch (e) { caughtLiteral = e; }
		caughtLiteral + makeLiteral(0).b;`, "93")
	v.SetGCZeal(defaultGCZeal)
	wave2Eval(t, v, `
		const afterCompact = makeLiteral(1);
		afterCompact.a.label + ':' + afterCompact.b + ':' + Object.keys(afterCompact).join(',');`, "first:22:a,b,c,d")
	if tpl.epoch == v.gcEpoch {
		t.Fatal("mid-literal GC did not invalidate the learned epoch")
	}
	wave2Eval(t, v, `
		let log = 0;
		function otherLiteral(which) {
			return { a: 1, a: 2, [which ? 'z' : 'y']: 3, __proto__: { marker: 8 },
				get x() { return log; }, set x(v) { log = v; } };
		}
		const litFirst = otherLiteral(true), litSecond = otherLiteral(false);
		litSecond.x = 7;
		[litFirst.z, litSecond.a, litSecond.y, litSecond.z, litSecond.marker, litSecond.x, Object.keys(litSecond).join(':')].join(',');`, "3,2,3,,8,7,a:y:x")
}

func TestCodemodeWave2ArrayBatch(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	var active arrayBatchKind
	if err := v.RegisterHostFunc("batchCheck", func(vm *VM, args []value.Value) (value.Value, error) {
		if vm.arrayBatch.kind != 0 {
			active |= 1 << vm.arrayBatch.kind
		}
		if len(args) != 0 && args[0] == value.Bool(true) {
			return value.Undefined(), vm.collectGC()
		}
		return value.Undefined(), nil
	}); err != nil {
		t.Fatal(err)
	}
	wave2Eval(t, v, `
		let trace = '';
		const input = [1, 2, 3, 4];
		const mapped = input.map(function(x, i, a) {
			batchCheck(i === 0);
			if (i === 0) {
				delete a[1];
				Object.defineProperty(Array.prototype, '2', { configurable: true, value: 30, writable: true });
				delete a[2];
				a.push(5);
			}
			trace += i;
			return this.factor * x;
		}, { factor: 2 });
		delete Array.prototype[2];
		const keep = ['a', 'b', 'c', 'd'].filter((x, i, a) => {
			batchCheck(i === 1);
			if (i === 0) a[1] = 'B';
			if (i === 1) a.length = 3;
			return i !== 2;
		});
		const sum = [, 7, 8, 9].reduce((acc, x) => { batchCheck(false); return acc + x; });
		const withInit = [1, 2, 3].reduce((acc, x) => { batchCheck(false); return acc + x; }, 10);
		[1, 2, 3].forEach(function(x, i, a) {
			batchCheck(false);
			if (i === 0) { delete a[1]; a[3] = 4; }
			trace += x * this.factor;
		}, { factor: 3 });
		const species = [3, 4];
		species.constructor = { [Symbol.species]: function(n) { this.size = n; } };
		const custom = species.map(x => x + 1);
		let caught = 0;
		try { [1, 2, 3].map((x) => { if (x === 2) throw 17; return x; }); } catch (e) { caught = e; }
		const tails = [() => 10, () => 20, () => 30].map(f => f());
		[trace, mapped.length, 1 in mapped, mapped.join(':'), keep.join(''), sum, withInit, custom.size, custom[1], caught, tails.join(':')].join(',');`,
		"02339,4,false,2::60:8,aB,24,16,2,5,17,10:20:30")
	if want := arrayBatchKind(1<<batchMap | 1<<batchFilter | 1<<batchReduce | 1<<batchForEach); active != want {
		t.Fatalf("observed batches %08b, want %08b", active, want)
	}
	if v.arrayBatch.kind != 0 || len(v.pinVals) != 0 || len(v.pinOffs) != 0 {
		t.Fatal("callback error or bailout leaked batch state or roots")
	}
}

func TestCodemodeWave2BatchInterrupt(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	if err := v.RegisterHostFunc("interruptBatch", func(vm *VM, _ []value.Value) (value.Value, error) {
		calls++
		vm.Interrupt(nil)
		return value.Undefined(), nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err = v.Eval(`[1, 2, 3].forEach(() => { interruptBatch(); });`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, libcm.ErrInterrupted) || calls != 1 || v.arrayBatch.kind != 0 {
		t.Fatalf("err=%v, calls=%d, batch=%d; want interruption after one callback", err, calls, v.arrayBatch.kind)
	}
}

func TestCodemodeWave2CollectionDispatch(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := v.RegisterHostFunc("collectionGC", func(vm *VM, _ []value.Value) (value.Value, error) {
		return value.Undefined(), vm.collectGC()
	}); err != nil {
		t.Fatal(err)
	}
	wave2Eval(t, v, `
		const m = new Map(), s = new Set();
		const first = m.set(-0, 'zero') === m && s.add(-0) === s;
		const normalized = 1 / m.keys().next().value === Infinity && 1 / s.keys().next().value === Infinity;
		const found = m.has(+0) && s.has(+0) && m.get(+0) === 'zero';
		const removed = m.delete(+0) && s.delete(+0);
		m.set(undefined, 'missing'); s.add();
		const missing = m.get() === 'missing' && s.has();
		let all = true;
		for (let i = 0; i < 80; i++) {
			const key = { id: i };
			const mBack = m.set(key, { key: key }), sBack = s.add(key);
			all = all && mBack === m && sBack === s && m.get(key).key === key && s.has(key);
		}
		collectionGC();
		const original = Map.prototype.get;
		function lookup(o) { const v = o.get(-0); return v; }
		m.set(-0, 9);
		const warmed = lookup(m);
		Map.prototype.get = () => 21;
		const override = lookup(m);
		Object.defineProperty(m, 'get', { configurable: true, get() { collectionGC(); return () => 31; } });
		const shadow = lookup(m);
		delete m.get;
		Map.prototype.get = original;
		class Derived extends Map { get() { return 41; } }
		const subclass = lookup(new Derived());
		const proxy = lookup(new Proxy(m, { get() { collectionGC(); return () => 51; } }));
		let badRecv = false;
		try { lookup(new Proxy(m, {})); } catch (e) { badRecv = e instanceof TypeError; }
		[first, normalized, found, removed, missing, all, warmed, override, shadow, lookup(m), subclass, proxy, badRecv].join(',');`,
		"true,true,true,true,true,true,9,21,31,9,41,51,true")
	var learned bool
	for _, entry := range v.hot.methodIC {
		if entry.gcEpoch == v.gcEpoch && entry.nid == v.collectionIDs.mapGet && entry.proto != arena.NullOffset {
			learned = true
		}
	}
	// Under zeal a later allocation can invalidate the just-filled IC.
	if defaultGCZeal == 0 && !learned {
		t.Fatal("Map.get was not recognized by the method IC")
	}
}

func TestCodemodeWave2FuelParity(t *testing.T) {
	const src = `(() => {
		const m = new Map(), s = new Set();
		const c = [0, 1, 2, 3, 4].filter(x => x % 2 === 0).map(x => x + 2);
		c.forEach(x => { m.set(x, x); s.add(x); });
		return c.reduce((a, x) => a + (s.has(x) ? m.get(x) : 0), 0);
	})()`
	type stats struct{ fuel, steps uint64 }
	run := func(fast bool, limit uint64) (stats, error) {
		t.Helper()
		v := newPerfWave3VM(t, 0)
		if !fast {
			v.collectionIDs.ready = false
			// Disable batching without changing the bytecode interpreter.
			v.arrayBatch.kind, v.arrayBatch.depth = batchForEach, -1
		}
		opts := compiler.CompileOptions{Mode: compiler.ModeScript}
		if _, err := v.Eval(src, opts); err != nil {
			t.Fatal(err)
		}
		v.ResetFuel(limit)
		v.stepCount = 0
		got, err := v.Eval(src, opts)
		if err == nil && got != value.Int32(12) {
			t.Fatalf("got %v, want 12", got)
		}
		return stats{v.FuelUsed(), v.stepCount}, err
	}
	want, err := run(false, 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := run(true, 1_000_000); err != nil || got != want {
		t.Fatalf("full run: %v, %v; want %v", got, err, want)
	}
	for _, limit := range []uint64{want.fuel / 2, want.fuel - 1, want.fuel} {
		want, wantErr := run(false, limit)
		if got, err := run(true, limit); !errors.Is(err, wantErr) || got != want {
			t.Fatalf("fuel limit %d: %v, %v; want %v, %v", limit, got, err, want, wantErr)
		}
	}
}
