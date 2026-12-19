package vm

import (
	"errors"
	"math"
	"testing"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func TestRunLoopOpt_CallFrameCacheLinePacking(t *testing.T) {
	var cf callFrame
	if sz := unsafe.Sizeof(cf); sz > 112 {
		t.Fatalf("callFrame size = %d, want <= 112", sz)
	}
	hotEnds := []struct {
		name string
		end  uintptr
	}{
		{"proto", unsafe.Offsetof(cf.proto) + unsafe.Sizeof(cf.proto)},
		{"locals", unsafe.Offsetof(cf.locals) + unsafe.Sizeof(cf.locals)},
		{"pc", unsafe.Offsetof(cf.pc) + unsafe.Sizeof(cf.pc)},
		{"baseSP", unsafe.Offsetof(cf.baseSP) + unsafe.Sizeof(cf.baseSP)},
		{"closureOff", unsafe.Offsetof(cf.closureOff) + unsafe.Sizeof(cf.closureOff)},
		{"constsOff", unsafe.Offsetof(cf.constsOff) + unsafe.Sizeof(cf.constsOff)},
		{"uvOff", unsafe.Offsetof(cf.uvOff) + unsafe.Sizeof(cf.uvOff)},
		{"protoBaseID", unsafe.Offsetof(cf.protoBaseID) + unsafe.Sizeof(cf.protoBaseID)},
	}
	for _, f := range hotEnds {
		if f.end > 64 {
			t.Fatalf("hot callFrame field %s ends at byte %d > 64", f.name, f.end)
		}
	}
}

func TestRunLoopOpt_RuntimeFusionExactFuelAndEdgeCases(t *testing.T) {
	// Step every single fuel limit 1..exactFuel on a loop that triggers both
	// OpMulLocalInt32+OpAdd and OpShrLocalInt32+OpSub runtime fusion across
	// multiple 0x3F safepoint boundaries.
	src := `(() => {
		let sum = 0;
		for (let i = 0; i < 20; i++) {
			sum = (sum + i * 3) - (i >> 1);
		}
		return sum;
	})()`
	fullCfg := libcm.DefaultConfig()
	fullVM, err := New(fullCfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	fullRes, err := fullVM.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("full Eval: %v", err)
	}
	if !fullRes.IsInt32() || fullRes.AsInt32() != 480 {
		t.Fatalf("fullRes = %v, want 480", fullRes)
	}
	exactFuel := fullVM.FuelUsed()
	if exactFuel < 100 {
		t.Fatalf("unexpectedly small exactFuel = %d", exactFuel)
	}

	// Verify exact fuel cutoff at every single integer limit below exactFuel.
	for limit := uint64(1); limit < exactFuel; limit++ {
		cfg := libcm.DefaultConfig()
		cfg.FuelLimit = limit
		v, err := New(cfg)
		if err != nil {
			t.Fatalf("New(limit=%d): %v", limit, err)
		}
		if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrOutOfFuel) {
			t.Fatalf("limit=%d (exact=%d): expected ErrOutOfFuel, got %v", limit, exactFuel, err)
		}
		if v.FuelUsed() <= limit {
			t.Fatalf("limit=%d: expected FuelUsed (%d) > limit", limit, v.FuelUsed())
		}
	}

	// Exactly exactFuel must succeed with identical result and fuel.
	exactCfg := libcm.DefaultConfig()
	exactCfg.FuelLimit = exactFuel
	vExact, err := New(exactCfg)
	if err != nil {
		t.Fatalf("New(exact): %v", err)
	}
	resExact, err := vExact.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("exact Eval: %v", err)
	}
	if resExact != fullRes || vExact.FuelUsed() != exactFuel {
		t.Fatalf("exact mismatch: res=%v (want %v), fuel=%d (want %d)", resExact, fullRes, vExact.FuelUsed(), exactFuel)
	}

	// Edge cases: -0 preservation, int32 overflow/underflow, non-int32 stack top.
	edgeSrc := `(() => {
		let zero = 0;
		let negZeroMul = (-0) + (zero * -3);
		let negZeroCheck = Object.is(negZeroMul, -0);
		let big = 1000000000;
		let mulOv = (1 + big * 3) === 3000000001;
		let nearMax = 2147483640;
		let k = 5;
		let addOv = (nearMax + k * 3) === 2147483655;
		let nearMin = -2147483640;
		let m = 20;
		let subOv = (nearMin - (m >> 1)) === -2147483650;
		let strTop = ("x" + k * 3) === "x15";
		let fltTop = (1.5 + k * 3) === 16.5 && (1.5 - (m >> 1)) === -8.5;
		return negZeroCheck && mulOv && addOv && subOv && strTop && fltTop;
	})()`
	vEdge, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New(edge): %v", err)
	}
	edgeRes, err := vEdge.Eval(edgeSrc, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("edge Eval: %v", err)
	}
	if !edgeRes.IsBool() || !edgeRes.AsBool() {
		t.Fatalf("edgeRes = %v, want true", edgeRes)
	}
}

func TestRunLoopOpt_MaxUint64FuelOverflowSafe(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = math.MaxUint64
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	src := `(() => { let s = 0; for (let i = 0; i < 100; i++) s = (s + i * 3) - (i >> 1); return s; })()`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	// Warm unit cache so the second Eval enters runLoopImpl directly without pre-exec allocations.
	if _, err := v.Eval(src, opts); err != nil {
		t.Fatalf("warmup Eval: %v", err)
	}
	// Start right below MaxUint64 so both dispatch (+1) and superinstructions (+2..+7)
	// would wrap uint64 if not overflow-guarded.
	v.fuelUsed = math.MaxUint64 - 10
	_, err = v.Eval(src, opts)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel near MaxUint64 in runLoopImpl, got %v", err)
	}
	if v.FuelUsed() != math.MaxUint64 {
		t.Fatalf("expected FuelUsed saturated at MaxUint64, got %d", v.FuelUsed())
	}
	// Also verify chargeFuel itself does not wrap uint64.
	v.fuelUsed = math.MaxUint64 - 2
	if err := v.ChargeFuel(5); !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel from ChargeFuel near MaxUint64, got %v", err)
	}
	if v.FuelUsed() != math.MaxUint64 {
		t.Fatalf("expected FuelUsed saturated at MaxUint64 after ChargeFuel, got %d", v.FuelUsed())
	}
}

func TestRunLoopOpt_ValidateFrameCodeAndFastInvoke(t *testing.T) {
	// Truncated OpPushInt32 (needs 5 bytes, only 2 present) must be rejected with ErrSnapshotCorrupt.
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := v.validateFrameCode(0, []byte{byte(compiler.OpPushInt32), 0x01}); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("expected ErrSnapshotCorrupt for truncated bytecode, got %v", err)
	}
	if err := v.validateFrameCode(0, []byte{byte(compiler.OpPushUndef), byte(compiler.OpReturn)}); err != nil {
		t.Fatalf("unexpected error for valid bytecode: %v", err)
	}
	if len(v.codeValidated) == 0 || !v.codeValidated[0] {
		t.Fatalf("expected codeValidated[0] == true after valid check")
	}

	// Verify FastInvoke derived flag on compiled closure kinds.
	unit, err := compiler.Compile(`
		const fastArrow = () => 42;
		const withLocal = (x) => x + 1;
		const withRest = (...a) => a.length;
		function withArgs() { return arguments.length; }
		async function asyncFn() { return 1; }
		function* genFn() { yield 1; }
		class C { constructor() {} }
		fastArrow() + withLocal(1) + withRest(1, 2) + withArgs(1) + genFn().next().value + (new C() ? 1 : 0);
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	var foundFast, foundSlow int
	var walk func(p *compiler.FuncProto)
	walk = func(p *compiler.FuncProto) {
		wantFast := !p.IsClassCtor && !p.IsAsync && !p.IsGenerator &&
			p.LocalCount == 0 && !p.HasRestParam && p.ArgumentsSlot < 0 && !p.HasCapturedLocal
		if p.FastInvoke != wantFast {
			t.Fatalf("proto %q FastInvoke=%v, want %v", p.Name, p.FastInvoke, wantFast)
		}
		if p.FastInvoke {
			foundFast++
		} else {
			foundSlow++
		}
		for _, c := range p.ChildFuncs {
			walk(c)
		}
	}
	walk(unit.Main)
	if foundFast == 0 || foundSlow == 0 {
		t.Fatalf("expected both fast (%d) and slow (%d) protos", foundFast, foundSlow)
	}
}
