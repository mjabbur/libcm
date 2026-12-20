package vm

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"

	"github.com/mjabbur/libcm/compiler"
)

func TestUsingScopeAndAbruptCompletion(t *testing.T) {
	v := newTightSoundnessVM(t, 96*1024)
	const src = `
		const log = [];
		const r = label => ({ label, [Symbol.dispose]() { forceGC(); log.push(this.label); } });
		class C { static { using x = r("static"); log.push("class"); } }
		try { throw 0; } catch { using x = r("catch"); }
		function f() { using a = r("a"), b = r("b"); return 6; }
		log.push(f());
		try { using a = r("init"), b = { get [Symbol.dispose]() { throw "lookup"; } }; }
		catch (e) { log.push(e); }
		try { using a = r("throw-init"), b = (() => { throw "initializer"; })(); }
		catch (e) { log.push(e); }
		outer: for (let i = 0; i < 2; ++i) {
			switch (i) {
				case 0: { using a = r("case"); continue outer; }
				default: { using a = r("default"); break; }
			}
			log.push("after-switch");
		}
		for (using a = r("loop");;) { log.push("body"); break; }
		try { { x; using x = null; } } catch (e) { log.push(e.name); }
		try { { using x = null; x = 1; } } catch (e) { log.push(e.name); }
		log.join(",") === "class,static,catch,b,a,6,init,lookup,throw-init,initializer,case,default,after-switch,body,loop,ReferenceError,TypeError";
	`
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || !res.IsBool() || !res.AsBool() {
		t.Fatalf("Eval = %v, %v; want true", res, err)
	}
}

func TestUsingGeneratorAndIteratorClose(t *testing.T) {
	v := newTightSoundnessVM(t, 96*1024)
	const src = `
		const log = [];
		function r(n) { return { n, [Symbol.dispose]() { forceGC(); log.push(this.n); if (this.n === 3) throw "dispose"; } }; }
		function* iterate() { try { yield r(1); yield r(2); yield r(3); } finally { log.push("close"); } }
		const bindings = [];
		for (using x of iterate()) { bindings.push(() => x.n); if (x.n === 1) continue; break; }
		try { for (using x of [r(3)]) { throw "body"; } }
		catch (e) { log.push(e instanceof SuppressedError, e.error, e.suppressed); }
		function* scoped() { using x = r(3); yield 0; }
		const g = scoped(); g.next(); forceGC();
		try { g.throw("generator throw"); } catch (e) { log.push(e.error, e.suppressed); }
		function* returning() { using x = r(4); yield 0; }
		const g2 = returning(); g2.next(); forceGC();
		const ret = g2.return(42);
		ret.done && ret.value === 42 && bindings[0]() === 1 && bindings[1]() === 2 &&
			log.join(",") === "1,2,close,3,true,dispose,body,3,dispose,generator throw,4";
	`
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || !res.IsBool() || !res.AsBool() {
		t.Fatalf("Eval = %v, %v; want true", res, err)
	}
}

func TestAwaitUsingAsyncGeneratorAndIteratorClose(t *testing.T) {
	v := newTightSoundnessVM(t, 128*1024)
	const src = `
		const log = [];
		function r(n) { return { n, async [Symbol.asyncDispose]() {
			log.push("start" + this.n); await 0; forceGC(); log.push("end" + this.n);
			if (this.n === 3) throw {name: "dispose"};
		} }; }
		async function* iterate() { try { yield r(1); yield r(2); yield r(3); } finally { await 0; log.push("close"); } }
		for await (await using x of iterate()) { if (x.n === 1) continue; break; }
		async function* returning() { await using x = r(4); yield 0; }
		const g = returning(); await g.next(); forceGC();
		const ret = await g.return(42);
		async function* throwing() { await using x = r(3); yield 0; }
		const h = throwing(); await h.next(); forceGC();
		try { await h.throw({name: "generator throw"}); }
		catch (e) { log.push(e instanceof SuppressedError, e.error.name, e.suppressed.name); }
		const throwingIter = {
			[Symbol.asyncIterator]() { return this; },
			next() { return {done: false, value: r(3)}; },
			async return() { log.push("failed close"); throw "close"; }
		};
		try { for await (await using x of throwingIter) { throw {name: "body"}; } }
		catch (e) { log.push(e.error.name, e.suppressed.name); }
		return ret.done && ret.value === 42 &&
			log.join(",") === "start1,end1,start2,end2,close,start4,end4,start3,end3,true,dispose,generator throw,start3,end3,failed close,dispose,body";
	`
	st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != StatusDone || !res.IsBool() || !res.AsBool() {
		t.Fatalf("RunAsync = %s, %v, %v; want StatusDone, true", st, res, err)
	}
}

func TestUsingReplacesOnlyCompletionsThatExitTheirFinally(t *testing.T) {
	v := newTightSoundnessVM(t, 96*1024)
	const src = `
		const bad = { [Symbol.dispose]() { throw "dispose"; } };
		function keepReturn() {
			outer: for (let i = 0; i < 1; ++i) {
				try { return 1; } finally {
					try { using x = bad; break outer; }
					catch (e) { if (e !== "dispose") throw e; }
				}
			}
			return 2;
		}
		function replaceReturn() {
			for (let i = 0; i < 2; ++i) {
				try {
					try { if (i === 0) return 1; }
					finally { using x = i === 0 ? bad : null; }
				} catch (e) { if (e !== "dispose") throw e; }
			}
			return 2;
		}
		function replaceReturnOnClose() {
			for (let i = 0; i < 2; ++i) {
				function* iter() { try { yield null; } finally { if (i === 0) throw "close"; } }
				try { for (using x of iter()) { if (i === 0) return 1; } }
				catch (e) { if (e !== "close") throw e; }
			}
			return 2;
		}
		[keepReturn(), replaceReturn(), replaceReturnOnClose()].join(",");
	`
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || res != "1,2,2" {
		t.Fatalf("EvalJSON = %v, %v; want 1,2,2", res, err)
	}
}

func TestAwaitUsingLoopForms(t *testing.T) {
	v := newTightSoundnessVM(t, 96*1024)
	const src = `
		const log = [];
		function r(n) { return { n, [Symbol.dispose]() { log.push(this.n); } }; }
		function* g() { try { yield r(1); yield r(2); } finally { log.push("closed"); } }
		for (await using x of g()) { if (x.n === 1) continue; break; }
		for await (using x of [r(3)]) { log.push("for-await"); }
		const ret = await (async () => {
			for (await using x = r(4), y = r(5);;) { log.push("classic"); return x.n + y.n; }
		})();
		return ret === 9 && log.join(",") === "1,2,closed,for-await,3,classic,5,4";
	`
	st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != StatusDone || !res.IsBool() || !res.AsBool() {
		t.Fatalf("RunAsync = %s, %v, %v; want StatusDone, true", st, res, err)
	}
}

func TestUsingDisposalRespectsFuel(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"sync", `try { using x = { [Symbol.dispose]() { for (;;) {} } }; } catch { return 1; }`},
		{"async", `try { await using x = { async [Symbol.asyncDispose]() { await 0; for (;;) {} } }; } catch { return 1; }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := libcm.DefaultConfig()
			cfg.FuelLimit = 10000
			v, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			st, _, err := v.RunAsync(tc.src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
			if st != StatusOutOfFuel || !errors.Is(err, libcm.ErrOutOfFuel) {
				t.Fatalf("RunAsync = %s, %v; want StatusOutOfFuel, ErrOutOfFuel", st, err)
			}
		})
	}
}
