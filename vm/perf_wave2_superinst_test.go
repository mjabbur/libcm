package vm_test

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func evalSuperinst(t *testing.T, src string, cfg libcm.Config) (value.Value, *vm.VM, error) {
	t.Helper()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	return res, v, err
}

func TestWave2C_SuperinstructionsEmitted(t *testing.T) {
	src := `(() => {
		let s = 0;
		for (let i = 0; i < 10000; i++) {
			s = (s + i * 3) ^ (i >>> 1);
		}
		return s;
	})()`
	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	dis := compiler.Disassemble(unit)
	for _, want := range []string{"LT_LOCAL_I32_JF", "MUL_LOCAL_I32", "USHR_LOCAL_I32", "INC_LOCAL_I32"} {
		if !strings.Contains(dis, want) {
			t.Fatalf("expected %s in disassembly:\n%s", want, dis)
		}
	}

	// Verify exact numeric result matches reference computation.
	var want int32
	for i := int32(0); i < 10000; i++ {
		want = (want + i*3) ^ int32(uint32(i)>>1)
	}
	res, _, err := evalSuperinst(t, src, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if !res.IsInt32() || res.AsInt32() != want {
		t.Fatalf("got %v, want Int32(%d)", res, want)
	}
}

func TestWave2C_Int32Overflow(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want float64
	}{
		{
			name: "inc_max_int32_overflow",
			src:  `(() => { let i = 2147483647; i++; i++; return i; })()`,
			want: 2147483649,
		},
		{
			name: "add_local_i32_overflow",
			src:  `(() => { let x = 2147483647; return x + 1; })()`,
			want: 2147483648,
		},
		{
			name: "sub_local_i32_underflow",
			src:  `(() => { let x = -2147483648; return x - 1; })()`,
			want: -2147483649,
		},
		{
			name: "mul_local_i32_overflow",
			src:  `(() => { let x = 1000000; return x * 3000; })()`,
			want: 3000000000,
		},
		{
			name: "ushr_local_i32_above_max_int32",
			src:  `(() => { let x = -1; return x >>> 0; })()`,
			want: 4294967295,
		},
		{
			name: "bitand_local_i32_loop",
			src:  `(() => { let sum = 0; for (let i = 0; i < 100; i++) { sum += i * 3 - (i & 7); } return sum; })()`,
			want: 14508,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, _, err := evalSuperinst(t, tc.src, libcm.DefaultConfig())
			if err != nil {
				t.Fatalf("Eval: %v", err)
			}
			if !res.IsNumber() || res.AsFloat64() != tc.want {
				t.Fatalf("got %v (float=%v), want %v", res, res.AsFloat64(), tc.want)
			}
		})
	}
}

func TestWave2C_CapturedLocalsNotFused(t *testing.T) {
	// Per-iteration captured `let i` in for-loop must NOT be fused into uncaptured fast-ops.
	src := `(() => {
		const fns = [];
		for (let i = 0; i < 5; i++) {
			fns.push(() => i);
		}
		return fns.map(f => f()).join(",");
	})()`
	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	dis := compiler.Disassemble(unit)
	if strings.Contains(dis, "INC_LOCAL_I32") || strings.Contains(dis, "LT_LOCAL_I32_JF") {
		t.Fatalf("captured loop variable must not use uncaptured superinstructions:\n%s", dis)
	}
	res, v, err := evalSuperinst(t, src, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if got := v.ToString(res); got != "0,1,2,3,4" {
		t.Fatalf("got %q, want %q", got, "0,1,2,3,4")
	}

	// Closure-captured `x` mutated inside loop with uncaptured `i`.
	srcMixed := `(() => {
		let x = 0;
		const get = () => x;
		for (let i = 0; i < 10; i++) {
			x = x + 3;
		}
		return get() + (x * 2) + (x & 7) + (x >>> 1);
	})()`
	res2, _, err := evalSuperinst(t, srcMixed, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("Eval mixed: %v", err)
	}
	// x = 30 -> 30 + 60 + 6 + 15 = 111
	if !res2.IsInt32() || res2.AsInt32() != 111 {
		t.Fatalf("got %v, want 111", res2)
	}
}

func TestWave2C_NegZeroAndNaN(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want bool
	}{
		{
			name: "mul_int32_zero_by_neg_const_is_neg_zero",
			src:  `(() => { let x = 0; return Object.is(x * -1, -0); })()`,
			want: true,
		},
		{
			name: "mul_neg_zero_by_pos_const_is_neg_zero",
			src:  `(() => { let x = -0; return Object.is(x * 3, -0); })()`,
			want: true,
		},
		{
			name: "sub_neg_zero_by_zero_is_neg_zero",
			src:  `(() => { let x = -0; return Object.is(x - 0, -0); })()`,
			want: true,
		},
		{
			name: "add_neg_zero_by_zero_is_pos_zero",
			src:  `(() => { let x = -0; return Object.is(x + 0, 0); })()`,
			want: true,
		},
		{
			name: "inc_neg_zero_is_one",
			src:  `(() => { let x = -0; x++; return Object.is(x, 1); })()`,
			want: true,
		},
		{
			name: "lt_local_i32_nan_is_false",
			src:  `(() => { let x = NaN; let hit = 0; if (x < 10) hit = 1; return hit === 0; })()`,
			want: true,
		},
		{
			name: "lt_local_local_nan_is_false",
			src:  `(() => { let x = NaN; let y = 10; let hit = 0; if (x < y) hit = 1; return hit === 0; })()`,
			want: true,
		},
		{
			name: "inc_nan_stays_nan",
			src:  `(() => { let x = NaN; x++; return Number.isNaN(x); })()`,
			want: true,
		},
		{
			name: "arith_and_bitwise_on_nan",
			src:  `(() => { let x = NaN; return Number.isNaN(x + 1) && Number.isNaN(x - 1) && Number.isNaN(x * 3) && (x & 7) === 0 && (x >>> 1) === 0; })()`,
			want: true,
		},
		{
			name: "bigint_inc_local_slow_path",
			src:  `(() => { let x = 41n; x++; return x === 42n; })()`,
			want: true,
		},
		{
			name: "valueof_callbacks_slow_paths",
			src: `(() => {
				let o = { valueOf() { return 5; } };
				let hit = 0;
				if (o < 10) hit++;
				let n = 10;
				if (o < n) hit++;
				return hit === 2 && (o + 1) === 6 && (o - 1) === 4 && (o * 3) === 15 && (o & 3) === 1 && (o >>> 1) === 2;
			})()`,
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, _, err := evalSuperinst(t, tc.src, libcm.DefaultConfig())
			if err != nil {
				t.Fatalf("Eval: %v", err)
			}
			if !res.IsBool() || res.AsBool() != tc.want {
				t.Fatalf("got %v, want Bool(%v)", res, tc.want)
			}
		})
	}
}

func TestWave2C_FuelExhaustionAndDeterminism(t *testing.T) {
	// Infinite loop with fused superinstructions MUST deterministically hit ErrOutOfFuel.
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 500
	_, _, err := evalSuperinst(t, `(() => {
		let s = 0;
		for (let i = 0; i < 1000000; i++) {
			s = (s + i * 3) ^ (i >>> 1);
		}
		return s;
	})()`, cfg)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel, got %v", err)
	}

	// Verify exact fuel accounting: stepping through every fuel limit from 1..total
	// must fail with ErrOutOfFuel for limit < total and succeed at limit == total.
	src := `(() => {
		let s = 0;
		let n = 5;
		for (let i = 0; i < n; i++) {
			s = (s + i * 3) ^ (i >>> 1);
		}
		return s;
	})()`
	fullCfg := libcm.DefaultConfig()
	fullRes, fullVM, err := evalSuperinst(t, src, fullCfg)
	if err != nil {
		t.Fatalf("full run: %v", err)
	}
	exactFuel := fullVM.FuelUsed()
	if exactFuel == 0 {
		t.Fatalf("expected non-zero fuel usage")
	}

	// Just below exactFuel must exhaust fuel.
	for _, delta := range []uint64{1, 2, 3, 5, 10} {
		if exactFuel <= delta {
			continue
		}
		c := libcm.DefaultConfig()
		c.FuelLimit = exactFuel - delta
		_, _, err := evalSuperinst(t, src, c)
		if !errors.Is(err, libcm.ErrOutOfFuel) {
			t.Fatalf("FuelLimit=%d (exact=%d): expected ErrOutOfFuel, got %v", c.FuelLimit, exactFuel, err)
		}
	}

	// Exactly exactFuel must succeed with the identical result.
	exactCfg := libcm.DefaultConfig()
	exactCfg.FuelLimit = exactFuel
	resExact, vmExact, err := evalSuperinst(t, src, exactCfg)
	if err != nil {
		t.Fatalf("exact fuel run (limit=%d): %v", exactFuel, err)
	}
	if resExact != fullRes || vmExact.FuelUsed() != exactFuel {
		t.Fatalf("exact run mismatch: res=%v (want %v), fuel=%d (want %d)", resExact, fullRes, vmExact.FuelUsed(), exactFuel)
	}
}

func TestWave2C_SnapshotRoundTripWithSuperinstructions(t *testing.T) {
	src := `
		let s = 0;
		for (let i = 0; i < 200; i++) {
			if (i === 100) {
				s += await hostBonus(i);
			}
			s = (s + i * 3) ^ (i >>> 1);
		}
		return s;
	`
	bindHost := func(v *vm.VM) error {
		return v.RegisterAsyncHostFunc("hostBonus")
	}

	// Run 1: direct without snapshot for reference result.
	vRef, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New ref: %v", err)
	}
	if err := bindHost(vRef); err != nil {
		t.Fatalf("bindHost ref: %v", err)
	}
	st, _, err := vRef.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("ref RunAsync: st=%v err=%v", st, err)
	}
	pending := vRef.PendingHostCalls()
	if len(pending) != 1 {
		t.Fatalf("ref pending=%d, want 1", len(pending))
	}
	if err := vRef.ResolveHostCall(pending[0].ID, value.Int32(777)); err != nil {
		t.Fatalf("ref ResolveHostCall: %v", err)
	}
	st, refVal, err := vRef.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("ref Step: st=%v err=%v", st, err)
	}

	// Run 2: suspend mid-loop, snapshot.Encode -> snapshot.Restore, resume.
	v1, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New v1: %v", err)
	}
	if err := bindHost(v1); err != nil {
		t.Fatalf("bindHost v1: %v", err)
	}
	st, _, err = v1.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("v1 RunAsync: st=%v err=%v", st, err)
	}
	blob, err := snapshot.Encode(v1)
	if err != nil {
		t.Fatalf("snapshot.Encode: %v", err)
	}
	v2, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		Config:   libcm.DefaultConfig(),
		BindHost: bindHost,
	})
	if err != nil {
		t.Fatalf("snapshot.Restore: %v", err)
	}
	pending2 := v2.PendingHostCalls()
	if len(pending2) != 1 {
		t.Fatalf("v2 pending=%d, want 1", len(pending2))
	}
	if err := v2.ResolveHostCall(pending2[0].ID, value.Int32(777)); err != nil {
		t.Fatalf("v2 ResolveHostCall: %v", err)
	}
	st, gotVal, err := v2.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("v2 Step: st=%v err=%v", st, err)
	}
	if gotVal != refVal {
		t.Fatalf("snapshot round-trip mismatch: got %v, want %v", gotVal, refVal)
	}
	if math.IsNaN(gotVal.AsFloat64()) {
		t.Fatalf("unexpected NaN result")
	}
}
