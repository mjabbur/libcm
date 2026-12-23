package vm

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func TestLiteralPlanFuel(t *testing.T) {
	// Detailed profiling executes the same bytecode without literal fusion.
	// Exercise a poll boundary and both the cold and cached string additions.
	const src = `(() => {
		let obj;
		for (let i = 0; i < 4; i++) {
			obj = { x: i, s: "prefix-" + (i & 1), fixed: "ok", odd: i % 2 !== 0,
				long_property_name_over_thirty_two_bytes: i * 3, n: (i % 5) + 1,
				value: i + 2, even: (i & 1) === 0 };
		}
		return obj.s + obj.n;
	})()`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	run := func(mode ProfileMode, limit uint64) (uint64, uint64, bool) {
		v := newPerfWave3VM(t, 0)
		v.SetProfileMode(mode)
		v.ResetFuel(limit)
		got, err := v.Eval(src, opts)
		if err != nil && !errors.Is(err, libcm.ErrOutOfFuel) {
			t.Fatalf("mode %d, limit %d: %v", mode, limit, err)
		}
		if err == nil {
			if v.ToString(got) != "prefix-14" {
				t.Fatalf("wrong result: %s", v.ToString(got))
			}
			built := false
			for i := range v.hot.litPlans {
				built = built || v.hot.litPlans[i].endPC != 0
			}
			if built != (mode == ProfileOff) {
				t.Fatalf("mode %d, built plan = %v", mode, built)
			}
		}
		return v.FuelUsed(), v.StepCount(), err == nil
	}
	total, _, ok := run(ProfileDetailed, 10000)
	if !ok {
		t.Fatal("reference run ran out of fuel")
	}
	for limit := uint64(1); limit <= total; limit++ {
		used, steps, done := run(ProfileOff, limit)
		wantUsed, wantSteps, wantDone := run(ProfileDetailed, limit)
		if used != wantUsed || steps != wantSteps || done != wantDone {
			t.Fatalf("limit %d: fuel/steps/done = %d/%d/%t, want %d/%d/%t", limit, used, steps, done, wantUsed, wantSteps, wantDone)
		}
	}
}

func TestLiteralPlanBailoutAndGC(t *testing.T) {
	v := newPerfWave3VM(t, 0)
	const src = `(() => {
		function row(x) { return { first: "a", raw: x, product: x * 2, mod: x % 4, label: "id-" + x }; }
		row(1); row(1); row(1);
		let calls = 0;
		const a = row({ valueOf() { calls++; return 3; } });
		const b = row(-4), c = row(2147483647), d = row(1);
		return [Object.keys(a).join(':'), a.product, a.label, calls, 1/b.mod, c.product, d.label].join(',');
	})()`
	const want = "first:raw:product:mod:label,6,id-3,3,-Infinity,4294967294,id-1"
	wave2Eval(t, v, src, want)
	if err := v.collectGC(); err != nil {
		t.Fatal(err)
	}
	wave2Eval(t, v, src, want)
	v.SetGCZeal(7)
	wave2Eval(t, v, src, want)
}
