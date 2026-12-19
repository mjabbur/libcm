package vm_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func gcZealStrict() bool {
	return os.Getenv("LIBCM_GC_ZEAL_STRICT") != ""
}

func runUnderGCZeal(t *testing.T, zeal uint32, src string, want string) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic under GCZeal(%d): %v", zeal, r)
		}
	}()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	v.SetGCZeal(zeal)
	val, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "gc_zeal.js"})
	if err != nil {
		t.Fatalf("Eval under GCZeal(%d) failed: %v", zeal, err)
	}
	if v.Arena().GCCount() == 0 {
		t.Fatalf("expected GCZeal(%d) to trigger at least one GC cycle", zeal)
	}
	if got := v.ToString(val); got != want {
		t.Fatalf("GCZeal(%d): got %q, want %q", zeal, got, want)
	}
}

func runAsyncUnderGCZeal(t *testing.T, zeal uint32, src string, want string) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic under GCZeal(%d): %v", zeal, r)
		}
	}()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	v.SetGCZeal(zeal)
	st, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "gc_zeal_async.js"})
	if err != nil || st != vm.StatusDone {
		t.Fatalf("RunAsync under GCZeal(%d) failed: st=%v err=%v", zeal, st, err)
	}
	if v.Arena().GCCount() == 0 {
		t.Fatalf("expected GCZeal(%d) to trigger at least one GC cycle", zeal)
	}
	if got := v.ToString(val); got != want {
		t.Fatalf("GCZeal(%d): got %q, want %q", zeal, got, want)
	}
}

func TestGCZealTrickyPaths(t *testing.T) {
	type zealCase struct {
		name      string
		async     bool
		knownBug  string // non-empty => skipped unless LIBCM_GC_ZEAL_STRICT=1
		src       string
		want      string
	}

	cases := []zealCase{
		{
			name: "JSONStringifyParseReplacerReviver",
			src: `
				const srcObj = {
					a: 1,
					b: [2, 3, { c: "hello" }],
					toJSON() { return { a: this.a + 10, b: this.b, tag: "ok" }; }
				};
				const s = JSON.stringify(srcObj, (k, v) => typeof v === "number" ? v * 2 : v, 2);
				const parsed = JSON.parse(s, (k, v) => k === "c" ? v.toUpperCase() : v);
				JSON.stringify([parsed.a, parsed.b[0], parsed.b[2].c, parsed.tag]);
			`,
			want: `[22,4,"HELLO","ok"]`,
		},
		{
			name: "ArrayCallbacks",
			src: `
				const xs = [1, 2, 3, 4, 5];
				const mapped = xs.map((x, i) => ({ v: x * 2, k: "k" + i }));
				const filtered = mapped.filter(o => o.v > 4);
				const reduced = filtered.reduce((acc, o) => acc + o.k + ":" + o.v + ";", "");
				const flat = [1, 2, 3].flatMap(x => [x, x * 10]);
				const sorted = ["delta", "alpha", "charlie", "bravo"].sort((a, b) => a < b ? -1 : (a > b ? 1 : 0));
				JSON.stringify([reduced, flat, sorted]);
			`,
			want: `["k2:6;k3:8;k4:10;",[1,10,2,20,3,30],["alpha","bravo","charlie","delta"]]`,
		},
		{
			name: "RegExpReplacerCallbacks",
			src: `
				const r1 = "a1-b2-c3".replace(/([a-z])(\d)/g, (m, ch, num, off) => ch.toUpperCase() + ":" + num + "@" + off);
				const r2 = "foo bar baz".replaceAll(/\b([a-z]+)/g, (m, w) => "[" + w + "]");
				const r3 = "k1=v1;k2=v2".replace(/(?<k>[a-z0-9]+)=(?<v>[a-z0-9]+)/g, (...a) => {
					const g = a[a.length - 1];
					return g.k + "->" + g.v;
				});
				const sp = "x1y2z".split(/(\d)/);
				JSON.stringify([r1, r2, r3, sp]);
			`,
			want: `["A:1@0-B:2@3-C:3@6","[foo] [bar] [baz]","k1->v1;k2->v2",["x","1","y","2","z"]]`,
		},
		{
			name: "ProxyTrapsBasic",
			src: `
				const log = [];
				const target = { x: 1, y: 2 };
				const p = new Proxy(target, {
					get(t, k, r) { log.push("get:" + String(k)); return Reflect.get(t, k, r); },
					set(t, k, v, r) { log.push("set:" + String(k)); return Reflect.set(t, k, v, r); },
					has(t, k) { log.push("has:" + String(k)); return Reflect.has(t, k); },
					deleteProperty(t, k) { log.push("del:" + String(k)); return Reflect.deleteProperty(t, k); },
					ownKeys(t) { log.push("keys"); return Reflect.ownKeys(t); },
					getOwnPropertyDescriptor(t, k) { log.push("gopd:" + String(k)); return Reflect.getOwnPropertyDescriptor(t, k); },
					defineProperty(t, k, d) { log.push("def:" + String(k)); return Reflect.defineProperty(t, k, d); },
					getPrototypeOf(t) { log.push("gpo"); return Reflect.getPrototypeOf(t); },
				});
				const v1 = p.x;
				p.z = 3;
				const h = "y" in p;
				delete p.y;
				Object.defineProperty(p, "w", { value: 4, enumerable: true, configurable: true });
				const ks = Object.keys(p);
				const pr = Object.getPrototypeOf(p) === Object.prototype;
				JSON.stringify([v1, h, ks, pr, log.length > 5]);
			`,
			want: `[1,true,["x","z","w"],true,true]`,
		},
		{
			name: "ProxyForInTrap",
			src: `
				const target = { a: 1, b: 2, c: 3 };
				const p = new Proxy(target, {
					ownKeys(t) { const tmp = { z: "alloc" + 1 }; return Reflect.ownKeys(t); },
					getOwnPropertyDescriptor(t, k) { return Reflect.getOwnPropertyDescriptor(t, k); },
				});
				const out = [];
				for (const k in p) out.push(k);
				out.join(",");
			`,
			want: `a,b,c`,
		},
		{
			name: "ObjectDefinePropertyDynamicDesc",
			src: `
				const o = {};
				const desc = {
					get value() { const junk = [1, 2, 3].map(x => "s" + x); return junk.join("-"); },
					get writable() { return true; },
					get enumerable() { return true; },
					get configurable() { return true; },
				};
				Object.defineProperty(o, "k", desc);
				o.k;
			`,
			want: `s1-s2-s3`,
		},
		{
			name: "ObjectLookupGetter",
			src: `
				const base = {};
				Object.defineProperty(base, "prop", { get() { return 42; }, configurable: true });
				const child = Object.create(base);
				const g = child.__lookupGetter__({ toString() { const a = [1,2,3].join(","); return "prop"; } });
				String(typeof g === "function" && g() === 42);
			`,
			want: `true`,
		},
		{
			name: "ObjectIsPrototypeOf",
			src: `
				const p = { tag: "proto" };
				const c = Object.create(p);
				const gp = new Proxy(c, {
					getPrototypeOf(t) { const junk = { s: "alloc" + 1 }; return Reflect.getPrototypeOf(t); }
				});
				String(p.isPrototypeOf(gp));
			`,
			want: `true`,
		},
		{
			name: "ObjectGetOwnPropertyDescriptors",
			src: `
				const o = { a: 1, b: "two" };
				const ds = Object.getOwnPropertyDescriptors(o);
				JSON.stringify([ds.a.value, ds.b.value]);
			`,
			want: `[1,"two"]`,
		},
		{
			name:  "PromiseChainsAndCombinators",
			async: true,
			src: `
				const p1 = Promise.resolve(10).then(x => x + 5).then(x => "v" + x);
				const p2 = Promise.reject("boom").catch(e => e + "!");
				const all = await Promise.all([p1, p2]);
				const settled = await Promise.allSettled([Promise.resolve(1), Promise.reject(2)]);
				const raced = await Promise.race([Promise.resolve("win")]);
				const any = await Promise.any([Promise.reject("no"), Promise.resolve("yes")]);
				return JSON.stringify([all, settled.map(s => s.status), raced, any]);
			`,
			want: `[["v15","boom!"],["fulfilled","rejected"],"win","yes"]`,
		},
		{
			name:  "PromiseWithResolvers",
			async: true,
			src: `
				const { promise, resolve } = Promise.withResolvers();
				resolve("resolved-ok");
				return await promise;
			`,
			want: `resolved-ok`,
		},
		{
			name: "MapSetInsert",
			src: `
				const m = new Map();
				m.set("a", 1);
				m.set("b", 2);
				const s = new Set(["x", "y"]);
				s.add("z");
				JSON.stringify([m.get("a"), m.get("b"), s.size, s.has("z")]);
			`,
			want: `[1,2,3,true]`,
		},
		{
			name: "TypedArrayArrayFrom",
			src: `
				const ta = new Uint8Array([10, 20, 30, 40]);
				JSON.stringify(Array.from(ta));
			`,
			want: `[10,20,30,40]`,
		},
	}

	for _, zeal := range []uint32{1, 3} {
		for _, tc := range cases {
			tc := tc
			zeal := zeal
			t.Run(fmt.Sprintf("%s/zeal=%d", tc.name, zeal), func(t *testing.T) {
				if tc.knownBug != "" && !gcZealStrict() {
					t.Skipf("known moving-GC bug (set LIBCM_GC_ZEAL_STRICT=1 to run): %s", tc.knownBug)
				}
				if tc.async {
					runAsyncUnderGCZeal(t, zeal, tc.src, tc.want)
				} else {
					runUnderGCZeal(t, zeal, tc.src, tc.want)
				}
			})
		}
	}
}
