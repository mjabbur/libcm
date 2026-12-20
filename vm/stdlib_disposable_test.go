package vm

import (
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

func TestDisposableStackCompaction(t *testing.T) {
	v := newTightSoundnessVM(t, 48*1024)
	const src = `
		const original = new DisposableStack();
		original.adopt({ label: "first" }, item => {
			forceGC();
			throw item;
		});
		const resource = {
			label: "second",
			get [Symbol.dispose]() {
				forceGC();
				return function () {
					forceGC();
					if (!moved.disposed || this.label !== "second") throw new Error("bad state or receiver");
					moved.dispose();
					try { moved.use(null); } catch (e) {
						if (!(e instanceof ReferenceError)) throw e;
						throw this;
					}
					throw new Error("use succeeded after disposal");
				};
			}
		};
		if (original.use(resource) !== resource) throw new Error("bad use result");
		const moved = original.move();
		forceGC();
		original.dispose();
		let checked = false;
		try { moved.dispose(); } catch (e) {
			checked = e instanceof SuppressedError && e.error.label === "first" &&
				e.suppressed === resource && e.message === "An error was suppressed during disposal";
		}
		if (!checked) throw new Error("bad suppression chain");
		const constructed = new SuppressedError(resource, moved, {
			toString() { forceGC(); return "converted"; }
		});
		constructed.error === resource && constructed.suppressed === moved && constructed.message === "converted";
	`
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || !res.IsBool() || !res.AsBool() {
		t.Fatalf("Eval = %v, %v; want true", res, err)
	}
}

func TestAsyncDisposableStackCompaction(t *testing.T) {
	v := newTightSoundnessVM(t, 48*1024)
	const src = `
		const stack = new AsyncDisposableStack();
		const order = [];
		stack.defer(() => { forceGC(); order.push("last"); throw { label: "last" }; });
		stack.use({
			label: "sync",
			get [Symbol.asyncDispose]() { forceGC(); return null; },
			get [Symbol.dispose]() {
				forceGC();
				return function () {
					forceGC();
					order.push(this.label);
					return { get then() { throw new Error("assimilated sync result"); } };
				};
			}
		});
		let reject;
		const pending = new Promise((_, r) => { reject = r; });
		stack.adopt({ label: "first" }, resource => {
			forceGC();
			if (!stack.disposed) throw new Error("not marked disposed");
			stack.disposeAsync();
			order.push(resource.label);
			return pending;
		});
		const done = stack.disposeAsync();
		await Promise.resolve();
		forceGC(); // Remaining entries are reachable only through a pending reaction.
		reject({ label: "first" });
		forceGC(); // The resumption may now be reachable only through the microtask queue.
		try { await done; } catch (e) {
			return e instanceof SuppressedError && e.error.label === "last" &&
				e.suppressed.label === "first" && order.join(",") === "first,sync,last";
		}
		return false;
	`
	st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != StatusDone || !res.IsBool() || !res.AsBool() {
		t.Fatalf("RunAsync = %s, %v, %v; want StatusDone, true", st, res, err)
	}
}
