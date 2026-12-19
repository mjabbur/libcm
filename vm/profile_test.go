package vm

import (
	"os/exec"
	"testing"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func TestProfiledLoopGeneratorUpToDate(t *testing.T) {
	cmd := exec.Command("go", "run", "gen_profiled_loop.go", "-check")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ops_profiled_gen.go out of date (run `go generate ./vm`): %v\n%s", err, string(out))
	}
}

func TestProfileModesAndOpcodeParity(t *testing.T) {
	src := `
		function compute(n) {
			let acc = 0;
			for (let i = 0; i < n; i++) {
				// Exercises MulLocalInt32 + Add and ShrLocalInt32 + Sub fused paths.
				acc = acc + i * 3;
				acc = acc - (i >> 1);
			}
			const arr = [1, 2, 3, 4];
			const mapped = arr.map(x => x * 2);
			return acc + mapped.reduce((a, b) => a + b, 0);
		}
		compute(200);
	`
	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	base, err := BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	// 1. ProfileOff baseline.
	vOff, err := NewFromBase(base, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase off: %v", err)
	}
	if err := vOff.StartCompiled(unit); err != nil {
		t.Fatalf("StartCompiled off: %v", err)
	}
	stOff, valOff, err := vOff.Step()
	if err != nil || stOff != StatusDone {
		t.Fatalf("Step off: status=%v err=%v", stOff, err)
	}
	snapOff := vOff.ProfileSnapshot(20, 15)
	if snapOff.Steps == 0 || snapOff.Steps != vOff.StepCount() {
		t.Fatalf("expected non-zero Steps matching StepCount: snap=%d vm=%d", snapOff.Steps, vOff.StepCount())
	}
	if snapOff.FuelUsed == 0 || snapOff.ArenaUsedBytes == 0 || snapOff.ArenaPeakBytes < snapOff.ArenaUsedBytes {
		t.Fatalf("unexpected basic counters in ProfileOff: %+v", snapOff)
	}
	if snapOff.HostCallCount != 0 || snapOff.HostCallNS != 0 || len(snapOff.OpcodeCounts) != 0 || len(snapOff.HostCalls) != 0 {
		t.Fatalf("ProfileOff should not populate profiling histograms/host timings: %+v", snapOff)
	}

	// 2. ProfileSummary.
	vSum, err := NewFromBase(base, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase summary: %v", err)
	}
	vSum.SetProfileMode(ProfileSummary)
	if err := vSum.StartCompiled(unit); err != nil {
		t.Fatalf("StartCompiled summary: %v", err)
	}
	stSum, valSum, err := vSum.Step()
	if err != nil || stSum != StatusDone {
		t.Fatalf("Step summary: status=%v err=%v", stSum, err)
	}
	if vSum.ToString(valSum) != vOff.ToString(valOff) {
		t.Fatalf("result mismatch summary=%q off=%q", vSum.ToString(valSum), vOff.ToString(valOff))
	}
	snapSum := vSum.ProfileSnapshot(20, 15)
	if snapSum.HostCallCount < 2 {
		t.Fatalf("expected >= 2 stdlib host calls (map + reduce), got %d", snapSum.HostCallCount)
	}
	if len(snapSum.OpcodeCounts) != 0 || len(snapSum.HostCalls) != 0 {
		t.Fatalf("ProfileSummary should not populate detailed histograms: %+v", snapSum)
	}

	// 3. ProfileDetailed.
	vDet, err := NewFromBase(base, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase detailed: %v", err)
	}
	vDet.SetProfileMode(ProfileDetailed)
	if err := vDet.StartCompiled(unit); err != nil {
		t.Fatalf("StartCompiled detailed: %v", err)
	}
	stDet, valDet, err := vDet.Step()
	if err != nil || stDet != StatusDone {
		t.Fatalf("Step detailed: status=%v err=%v", stDet, err)
	}
	if vDet.ToString(valDet) != vOff.ToString(valOff) {
		t.Fatalf("result mismatch detailed=%q off=%q", vDet.ToString(valDet), vOff.ToString(valOff))
	}
	if vDet.StepCount() != vOff.StepCount() || vDet.FuelUsed() != vOff.FuelUsed() {
		t.Fatalf("semantic drift: detailed(steps=%d,fuel=%d) != off(steps=%d,fuel=%d)",
			vDet.StepCount(), vDet.FuelUsed(), vOff.StepCount(), vOff.FuelUsed())
	}

	snapDet := vDet.ProfileSnapshot(5, 3)
	if len(snapDet.OpcodeCounts) != 5 {
		t.Fatalf("expected top-5 opcodes, got %d", len(snapDet.OpcodeCounts))
	}
	for i := 1; i < len(snapDet.OpcodeCounts); i++ {
		if snapDet.OpcodeCounts[i].Count > snapDet.OpcodeCounts[i-1].Count {
			t.Fatalf("opcodes not sorted desc: %+v", snapDet.OpcodeCounts)
		}
	}
	if len(snapDet.HostCalls) == 0 || len(snapDet.HostCalls) > 3 {
		t.Fatalf("expected 1..3 host call stats, got %+v", snapDet.HostCalls)
	}

	// Verify total opcode count across all opcodes is close to StepCount (every executed op counted).
	snapAll := vDet.ProfileSnapshot(0, 0)
	var sumOps uint64
	for _, oc := range snapAll.OpcodeCounts {
		sumOps += oc.Count
	}
	if sumOps == 0 || sumOps > snapAll.Steps {
		t.Fatalf("unexpected opcode sum=%d vs steps=%d", sumOps, snapAll.Steps)
	}
	// Implicit returns account for at most a few frames; total opcodes must match within frame count.
	if snapAll.Steps-sumOps > 16 {
		t.Fatalf("opcode sum %d too far below StepCount %d", sumOps, snapAll.Steps)
	}
}

func TestProfileReentrantHostTiming(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// innerHost sleeps 4ms in Go.
	if err := v.RegisterHostFunc("innerHost", func(v *VM, args []value.Value) (value.Value, error) {
		time.Sleep(4 * time.Millisecond)
		return value.Int32(42), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc innerHost: %v", err)
	}

	// outerHost sleeps 4ms, re-enters JS callback via v.Call, then sleeps 4ms more.
	if err := v.RegisterHostFunc("outerHost", func(v *VM, args []value.Value) (value.Value, error) {
		time.Sleep(4 * time.Millisecond)
		res, err := v.Call(args[0], value.Undefined())
		if err != nil {
			return value.Undefined(), err
		}
		time.Sleep(4 * time.Millisecond)
		return res, nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc outerHost: %v", err)
	}

	// Direct native -> native call (no JS in between): should not double-count.
	if err := v.RegisterHostFunc("outerDirect", func(v *VM, args []value.Value) (value.Value, error) {
		time.Sleep(3 * time.Millisecond)
		innerFn, _ := v.GetGlobal("innerHost")
		res, err := v.Call(innerFn, value.Undefined())
		if err != nil {
			return value.Undefined(), err
		}
		time.Sleep(3 * time.Millisecond)
		return res, nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc outerDirect: %v", err)
	}

	v.SetProfileMode(ProfileDetailed)

	start := time.Now()
	val, err := v.Eval(`
		function jsWork() {
			let s = 0;
			for (let i = 0; i < 80000; i++) {
				s = (s + i) | 0;
			}
			const r = innerHost();
			return s + r;
		}
		const a = outerHost(jsWork);
		const b = outerDirect();
		a + b;
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	runNS := time.Since(start).Nanoseconds()
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if !val.IsNumber() {
		t.Fatalf("expected number result, got %v", val)
	}

	snap := v.ProfileSnapshot(20, 20)
	if snap.HostCallCount != 4 {
		t.Fatalf("expected 4 host calls (outerHost, innerHost, outerDirect, innerHost), got %d", snap.HostCallCount)
	}

	// Verify sum of per-host TotalNS equals aggregate HostCallNS (no double counting).
	var sumHostNS int64
	byName := map[string]HostCallStat{}
	for _, hc := range snap.HostCalls {
		sumHostNS += hc.TotalNS
		byName[hc.Name] = hc
	}
	if sumHostNS != snap.HostCallNS {
		t.Fatalf("sum(HostCalls.TotalNS)=%d != HostCallNS=%d", sumHostNS, snap.HostCallNS)
	}

	// HostCallNS must never exceed total wall RunNS, and PureJSNS must be positive.
	pureJSNS := runNS - snap.HostCallNS
	if pureJSNS <= 0 {
		t.Fatalf("expected positive PureJSNS (runNS=%d, hostCallNS=%d)", runNS, snap.HostCallNS)
	}
	// outerHost slept ~8ms in Go (4+4), innerHost ran twice (~8ms total), outerDirect slept ~6ms (3+3).
	if byName["outerHost"].Calls != 1 || byName["outerHost"].TotalNS < int64(6*time.Millisecond) {
		t.Fatalf("unexpected outerHost stat: %+v", byName["outerHost"])
	}
	if byName["innerHost"].Calls != 2 || byName["innerHost"].TotalNS < int64(6*time.Millisecond) {
		t.Fatalf("unexpected innerHost stat: %+v", byName["innerHost"])
	}
	if byName["outerDirect"].Calls != 1 || byName["outerDirect"].TotalNS < int64(4*time.Millisecond) {
		t.Fatalf("unexpected outerDirect stat: %+v", byName["outerDirect"])
	}
}

func TestProfileResetFromBaseZeroAllocs(t *testing.T) {
	base, err := BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := NewFromBase(base, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	// Warm up detailed profiler once so backing struct + map exist.
	v.SetProfileMode(ProfileDetailed)
	if _, err := v.Eval(`[1, 2, 3].map(x => x + 1).length`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if snap := v.ProfileSnapshot(10, 10); snap.HostCallCount == 0 || len(snap.OpcodeCounts) == 0 {
		t.Fatalf("expected detailed profile data before reset: %+v", snap)
	}

	if err := v.ResetFromBase(base, libcm.DefaultConfig()); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	snap := v.ProfileSnapshot(10, 10)
	if snap.Steps != 0 || snap.HostCallCount != 0 || snap.HostCallNS != 0 || len(snap.OpcodeCounts) != 0 || len(snap.HostCalls) != 0 {
		t.Fatalf("expected clean reset profile snapshot, got %+v", snap)
	}
	if v.prof == nil || v.prof.mode != ProfileOff {
		t.Fatalf("expected backing vmProfiler retained with ProfileOff")
	}

	// Steady-state ResetFromBase with retained profiler must perform 0 heap allocs.
	cfg := libcm.DefaultConfig()
	allocs := testing.AllocsPerRun(50, func() {
		if err := v.ResetFromBase(base, cfg); err != nil {
			t.Fatalf("ResetFromBase: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("ResetFromBase allocated %.1f allocs/op, want 0", allocs)
	}
}
