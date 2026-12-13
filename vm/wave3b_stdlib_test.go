package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalWave3BStr(t *testing.T, src string) string {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	gotAny, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	s, ok := gotAny.(string)
	if !ok {
		t.Fatalf("expected string result, got %T (%#v)", gotAny, gotAny)
	}
	return s
}

func TestWave3BArraySortConformance(t *testing.T) {
	t.Run("precise-getter-pops-elements", func(t *testing.T) {
		got := evalWave3BStr(t, `
			const a = [0, 2, 3];
			let pops = 0;
			Object.defineProperty(a, 0, {
				configurable: true,
				enumerable: true,
				get() {
					if (pops === 0) {
						pops++;
						this.pop();
					}
					return 5;
				},
				set(v) {
					Object.defineProperty(this, 0, {
						value: v,
						writable: true,
						enumerable: true,
						configurable: true,
					});
				}
			});
			a.sort((x, y) => x - y);
			JSON.stringify([a.length, a[0], a[1], 2 in a]);
		`)
		if got != "[2,2,5,false]" {
			t.Fatalf("got %q, want %q", got, "[2,2,5,false]")
		}
	})

	t.Run("holes-vs-undefined-and-generic", func(t *testing.T) {
		got := evalWave3BStr(t, `
			const a = [3, undefined, , 1];
			a.sort();
			const resA = [a.length, a[0], a[1], a[2], 2 in a, 3 in a];

			const obj = { length: 3, 0: 30, 2: 10 };
			Array.prototype.sort.call(obj, (x, y) => x - y);
			const resObj = [obj.length, obj[0], obj[1], 2 in obj];
			JSON.stringify([resA, resObj]);
		`)
		if got != "[[4,1,3,null,true,false],[3,10,30,false]]" {
			t.Fatalf("got %q, want %q", got, "[[4,1,3,null,true,false],[3,10,30,false]]")
		}
	})

	t.Run("comparefn-validation-and-abrupt", func(t *testing.T) {
		got := evalWave3BStr(t, `
			const errs = [];
			try { [].sort(123); } catch (e) { errs.push(e.name); }
			try { [1].sort(null); } catch (e) { errs.push(e.name); }
			try { Array.prototype.sort.call(null); } catch (e) { errs.push(e.name); }
			try { [1, 2].sort(() => Symbol("s")); } catch (e) { errs.push(e.name); }
			try { [Symbol("a"), Symbol("b")].sort(); } catch (e) { errs.push(e.name); }
			try {
				[2, 1].sort(() => ({ valueOf() { throw new RangeError("cmp"); } }));
			} catch (e) { errs.push(e.name + ":" + e.message); }
			const ok = Object.freeze([]).sort();
			errs.push(Array.isArray(ok));
			JSON.stringify(errs);
		`)
		if got != `["TypeError","TypeError","TypeError","TypeError","TypeError","RangeError:cmp",true]` {
			t.Fatalf("got %q", got)
		}
	})
}

func TestWave3BArrayGenericAndPrimitives(t *testing.T) {
	got := evalWave3BStr(t, `
		const out = [];
		// indexOf / lastIndexOf / includes / at on strings, numbers, array-likes
		out.push(Array.prototype.indexOf.call("hello", "l"));
		out.push(Array.prototype.lastIndexOf.call("hello", "l"));
		out.push(Array.prototype.includes.call("hello", "e"));
		out.push(Array.prototype.at.call("hello", -1));
		out.push(Array.prototype.indexOf.call(42, 1));
		out.push(Array.prototype.lastIndexOf.call(true, 1));
		out.push(Array.prototype.includes.call(false, undefined));
		out.push(Array.prototype.at.call(123, 0) === undefined);

		const obj = { length: 3, 0: "a", 2: "c" };
		out.push(Array.prototype.indexOf.call(obj, undefined)); // skips hole at 1
		out.push(Array.prototype.includes.call(obj, undefined)); // sees hole as undefined
		Array.prototype.reverse.call(obj);
		out.push(obj[0], 1 in obj, obj[2]);

		// push / pop / shift / unshift / splice on array-likes
		const al = { length: 2, 0: "x", 1: "y" };
		out.push(Array.prototype.push.call(al, "z"));
		out.push(Array.prototype.pop.call(al));
		out.push(Array.prototype.shift.call(al));
		out.push(Array.prototype.unshift.call(al, "a", "b"));
		const sp = Array.prototype.splice.call(al, 1, 1, "B");
		out.push(sp[0], al.length, al[0], al[1], al[2]);

		// null/undefined throw TypeError
		const nullErrs = [];
		for (const m of ["indexOf", "lastIndexOf", "includes", "at", "reverse", "push", "pop", "shift", "unshift", "splice", "flat", "flatMap"]) {
			try { Array.prototype[m].call(null); } catch (e) { nullErrs.push(e.name); }
		}
		out.push(nullErrs.every(n => n === "TypeError") && nullErrs.length === 12);
		JSON.stringify(out);
	`)
	want := `[2,3,true,"o",-1,-1,false,true,-1,true,"c",false,"a",3,"z","x",3,"b",3,"a","B","y",true]`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWave3BAbruptCompletionsAndCopyWithin(t *testing.T) {
	got := evalWave3BStr(t, `
		const boom = { valueOf() { throw new RangeError("boom"); } };
		const errs = [];
		try { [1, 2].copyWithin(boom, 0); } catch (e) { errs.push("cw0:" + e.name); }
		try { [1, 2].copyWithin(0, boom); } catch (e) { errs.push("cw1:" + e.name); }
		try { [1, 2].copyWithin(0, 0, boom); } catch (e) { errs.push("cw2:" + e.name); }
		try { [1, 2].fill(0, boom); } catch (e) { errs.push("fill1:" + e.name); }
		try { [1, 2].fill(0, 0, boom); } catch (e) { errs.push("fill2:" + e.name); }
		try { [1, 2].slice(boom); } catch (e) { errs.push("slice0:" + e.name); }
		try { [1, 2].slice(0, boom); } catch (e) { errs.push("slice1:" + e.name); }
		try { [1, 2].splice(boom); } catch (e) { errs.push("splice0:" + e.name); }
		try { [1, 2].indexOf(1, boom); } catch (e) { errs.push("io:" + e.name); }
		try { [1, 2].lastIndexOf(1, boom); } catch (e) { errs.push("lio:" + e.name); }
		try { [1, 2].includes(1, boom); } catch (e) { errs.push("inc:" + e.name); }
		try { [1, 2].at(boom); } catch (e) { errs.push("at:" + e.name); }
		try { [1, 2].toSpliced(boom); } catch (e) { errs.push("ts0:" + e.name); }
		try { [1, 2].with(boom, 9); } catch (e) { errs.push("with:" + e.name); }
		try { [1, 2].flat(boom); } catch (e) { errs.push("flat:" + e.name); }

		// Empty array must NOT evaluate fromIndex in indexOf/lastIndexOf/includes
		let evaluated = false;
		const spy = { valueOf() { evaluated = true; return 0; } };
		[].indexOf(1, spy);
		[].lastIndexOf(1, spy);
		[].includes(1, spy);

		// Frozen array fill/copyWithin with 0 iterations must succeed
		Object.freeze([1, 2]).fill(9, 2, 2);
		Object.freeze([1, 2]).copyWithin(0, 2, 2);

		// copyWithin overlapping backwards
		const cw = [1, 2, 3, 4, 5];
		cw.copyWithin(2, 0, 3);

		JSON.stringify([errs.length, evaluated, cw]);
	`)
	want := `[15,false,[1,2,1,2,3]]`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWave3BChangeByCopyLimits(t *testing.T) {
	got := evalWave3BStr(t, `
		const res = [];
		// toSpliced deleting all elements from huge array-like -> valid result
		const s1 = Array.prototype.toSpliced.call({ length: 4294967296 }, 0, 4294967296, "ok");
		res.push(s1.length, s1[0]);

		// toSpliced resulting in > 2^32 - 1 -> RangeError
		try { Array.prototype.toSpliced.call({ length: 4294967296 }, 0, 0); } catch (e) { res.push(e.name); }

		// toSpliced resulting in > 2^53 - 1 -> TypeError
		try { Array.prototype.toSpliced.call({ length: Number.MAX_SAFE_INTEGER }, 0, 0, 1); } catch (e) { res.push(e.name); }

		// toReversed / toSorted / with on > 2^32 - 1 -> RangeError
		try { Array.prototype.toReversed.call({ length: 4294967296 }); } catch (e) { res.push(e.name); }
		try { Array.prototype.toSorted.call({ length: 4294967296 }); } catch (e) { res.push(e.name); }
		try { Array.prototype.with.call({ length: 4294967296 }, 0, 1); } catch (e) { res.push(e.name); }
		try { [1, 2].with(Infinity, 1); } catch (e) { res.push(e.name); }
		try { [1, 2].with(-Infinity, 1); } catch (e) { res.push(e.name); }

		JSON.stringify(res);
	`)
	want := `[1,"ok","RangeError","TypeError","RangeError","RangeError","RangeError","RangeError","RangeError"]`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWave3BSparseHugeLengthNoOOF(t *testing.T) {
	got := evalWave3BStr(t, `
		const huge = { length: 4294967295, 0: 10, 1000000: 20 };
		const visited = [];
		Array.prototype.forEach.call(huge, (v, i) => {
			visited.push(i + ":" + v);
			if (i === 0) huge[500] = 15; // dynamic mutation during sparse skip!
		});

		const filtered = Array.prototype.filter.call(huge, v => v >= 15);
		const allPos = Array.prototype.every.call(huge, v => v > 0);
		const has20 = Array.prototype.some.call(huge, v => v === 20);
		const sumL = Array.prototype.reduce.call(huge, (a, b) => a + b, 0);
		const sumR = Array.prototype.reduceRight.call(huge, (a, b) => a + b);
		const io = Array.prototype.indexOf.call(huge, 20);
		const lio = Array.prototype.lastIndexOf.call(huge, 15);
		const inc = Array.prototype.includes.call(huge, 20);

		// map on 2^32 - 1 array-like
		const mapped = Array.prototype.map.call({ length: 4294967295, 0: 3, 4294967294: 7 }, x => x * 2);

		// Infinity length in forEach/every/some/filter/reduce/indexOf -> no OOF!
		const inf = { length: Infinity, 0: "a", 5000000: "b" };
		const infFilt = Array.prototype.filter.call(inf, () => true);
		const infEvery = Array.prototype.every.call({ length: Infinity }, () => false);
		let mapInfErr = "";
		try { Array.prototype.map.call(inf, x => x); } catch (e) { mapInfErr = e.name; }

		// Sparse sort on huge array-like
		const spSort = { length: 4294967295, 1000000: "b", 500000: "a" };
		Array.prototype.sort.call(spSort);

		JSON.stringify([
			visited, filtered, allPos, has20, sumL, sumR, io, lio, inc,
			mapped.length, mapped[0], mapped[4294967294],
			infFilt, infEvery, mapInfErr,
			spSort[0], spSort[1], 500000 in spSort, 1000000 in spSort,
		]);
	`)
	want := `[["0:10","500:15","1000000:20"],[15,20],true,true,45,45,1000000,500,true,4294967295,6,14,["a","b"],true,"RangeError","a","b",false,false]`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
