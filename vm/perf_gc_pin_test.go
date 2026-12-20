package vm

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

// TestGCPinTorture_ToPrimitive forces GC compaction inside both Symbol.toPrimitive
// and OrdinaryToPrimitive (valueOf/toString) under a tight MemoryLimit so any
// unpinned or un-remapped receiver/method/value handle fails immediately.
func TestGCPinTorture_ToPrimitive(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	// Expose a host trigger that forces immediate arena compaction from JS.
	if err := v.RegisterHostFunc("forceGC", func(vm *VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	src := `
		function churn(n) {
			let s = "";
			for (let i = 0; i < n; i++) {
				const tmp = { a: i, b: "junk-" + i };
				s = tmp.b;
			}
			forceGC();
			return s;
		}

		// 1. Symbol.toPrimitive triggering GC before returning primitive.
		let symSum = 0;
		for (let i = 0; i < 40; i++) {
			const payload = { tag: "p" + i, n: i + 1 };
			const obj = {
				payload,
				[Symbol.toPrimitive](hint) {
					churn(30);
					if (hint === "string") return this.payload.tag;
					return this.payload.n;
				},
			};
			symSum += (+obj);
			if (String(obj) !== "p" + i) {
				throw new Error("bad Symbol.toPrimitive string at " + i);
			}
		}

		// 2. OrdinaryToPrimitive: valueOf returns an object (forcing fallback to toString),
		// with GC triggered inside both valueOf and toString.
		let ordOk = 0;
		for (let i = 0; i < 40; i++) {
			const box = { label: "v" + i };
			const obj = {
				box,
				valueOf() {
					churn(25);
					return { stillAnObject: true };
				},
				toString() {
					churn(25);
					return this.box.label;
				},
			};
			if (("" + obj) !== "v" + i) {
				throw new Error("bad OrdinaryToPrimitive at " + i);
			}
			ordOk++;
		}

		symSum * 1000 + ordOk;
	`
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	// sum(1..40) = 820 -> 820*1000 + 40 = 820040
	if !res.IsInt32() || res.AsInt32() != 820040 {
		t.Fatalf("got %v, want 820040", res)
	}
	if len(v.pinVals) != 0 || len(v.pinOffs) != 0 || len(v.localsBuf) != 0 {
		t.Fatalf("leaked VM buffers: pinVals=%d pinOffs=%d localsBuf=%d", len(v.pinVals), len(v.pinOffs), len(v.localsBuf))
	}
}

func TestGCPinTorture_StringInt32ConcatRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		strFirst bool
		keepFill bool
	}{
		{"string-first", true, false},
		{"int32-first", false, false},
		{"arena-cap", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := libcm.DefaultConfig()
			cfg.MemoryLimitBytes = 256 * 1024
			v, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			v.SetGCZeal(0) // Force an actual arena-cap failure, not a zeal failure.
			text := strings.Repeat("abc", 101)
			// Fill before allocating the source so collection must move it.
			fill, err := v.arena.AllocString(strings.Repeat("x", int(v.arena.RemainingBytes())-len(text)-64))
			if err != nil {
				t.Fatal(err)
			}
			if tc.keepFill {
				v.stack = append(v.stack, value.StringRef(fill))
			}
			off, err := v.arena.AllocString(text)
			if err != nil {
				t.Fatal(err)
			}
			left, right := value.StringRef(off), value.Int32(math.MinInt32)
			want := text + "-2147483648"
			if !tc.strFirst {
				left, right = right, left
				want = "-2147483648" + text
			}
			if v.arena.RemainingBytes() >= uint32(len(want)) {
				t.Fatal("test setup did not fill the arena")
			}
			fuel, epoch := v.fuelUsed, v.gcEpoch
			wantFuel := 1 + uint64(len(want))/32
			v.fuelLimit = fuel + wantFuel
			result, err := v.opAddSlow(left, right)
			if tc.keepFill {
				if !errors.Is(err, libcm.ErrOutOfMemory) {
					t.Fatalf("got %v, want ErrOutOfMemory", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if got := v.arena.ReadString(result.RefOffset()); got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			}
			if v.gcEpoch != epoch+1 || v.fuelUsed-fuel != wantFuel || len(v.pinOffs) != 0 {
				t.Fatalf("gc cycles=%d, fuel=%d (want %d), pins=%d", v.gcEpoch-epoch, v.fuelUsed-fuel, wantFuel, len(v.pinOffs))
			}
		})
	}
}

// TestGCPinTorture_ObjectDefinePropAndArrayPush exercises the ErrOutOfMemory ->
// collectGC -> remap -> retry slow paths in objectDefineProp, objectSet,
// allocObject, allocClosure, and arrayPush under a tight MemoryLimit.
func TestGCPinTorture_ObjectDefinePropAndArrayPush(t *testing.T) {
	cfg := libcm.DefaultConfig()
	// Tight arena that forces frequent OOM-triggered GC compactions inside
	// objectDefineProp and arrayPush while live handles are in flight.
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
		// Stress objectDefineProp & Object.defineProperty under tight memory.
		let propCheck = 0;
		for (let round = 0; round < 35; round++) {
			// Allocate garbage to bring arena near full before defineProperty.
			for (let g = 0; g < 40; g++) {
				const trash = { x: g, y: "garbage-" + round + "-" + g };
				void trash.y;
			}
			const target = {};
			for (let k = 0; k < 25; k++) {
				const valObj = { id: round * 100 + k, s: "val-" + k };
				Object.defineProperty(target, "k_" + k, {
					value: valObj,
					writable: true,
					enumerable: true,
					configurable: true,
				});
			}
			if (target.k_0.id !== round * 100 || target.k_24.id !== round * 100 + 24) {
				throw new Error("objectDefineProp corruption at round " + round);
			}
			propCheck += target.k_24.id - target.k_0.id;
		}

		// Stress arrayPush growth & element pinning under tight memory.
		let arrCheck = 0;
		for (let round = 0; round < 35; round++) {
			for (let g = 0; g < 30; g++) {
				const trash = [g, "arr-trash-" + round + "-" + g];
				void trash.length;
			}
			const arr = [];
			for (let i = 0; i < 60; i++) {
				arr.push({ n: i, tag: "item-" + i });
			}
			if (arr.length !== 60 || arr[0].n !== 0 || arr[59].n !== 59 || arr[59].tag !== "item-59") {
				throw new Error("arrayPush corruption at round " + round);
			}
			arrCheck += arr[59].n;
		}

		// Stress initFrame localsBuf growth + closures + rest + arguments + generator suspend under GC.
		function rec(depth, a, b, ...rest) {
			const localObj = { d: depth, sum: a + b + rest.length };
			if (depth <= 0) {
				return () => localObj.sum;
			}
			const fn = rec(depth - 1, a + 1, b, depth);
			return () => fn() + localObj.d;
		}
		function withArgs(x) {
			return arguments.length + x;
		}
		function* gen(n) {
			let acc = { total: 0 };
			for (let i = 1; i <= n; i++) {
				const tmp = { v: i, pad: "g-" + i };
				acc.total += tmp.v;
				yield acc.total;
			}
			return acc.total;
		}

		let genSum = 0;
		for (const x of gen(15)) {
			genSum += x;
		}
		const recVal = rec(40, 1, 2, 3, 4)();
		const argsVal = withArgs(10, 20, 30);

		propCheck + arrCheck + genSum + recVal + argsVal;
	`
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	// propCheck = 35 * 24 = 840
	// arrCheck  = 35 * 59 = 2065
	// genSum    = sum_{i=1..15} (i*(i+1)/2) = 680
	// rec(40, 1, 2, 3, 4)():
	//   base (depth=0): a=41, b=2, rest=[1] -> sum=44
	//   plus sum(1..40) = 820 -> recVal = 864
	// argsVal   = 3 + 10 = 13
	// total     = 840 + 2065 + 680 + 864 + 13 = 4462
	if !res.IsInt32() || res.AsInt32() != 4462 {
		t.Fatalf("got %v, want 4462", res)
	}
	if len(v.pinVals) != 0 || len(v.pinOffs) != 0 || len(v.localsBuf) != 0 {
		t.Fatalf("leaked VM buffers: pinVals=%d pinOffs=%d localsBuf=%d", len(v.pinVals), len(v.pinOffs), len(v.localsBuf))
	}
}
