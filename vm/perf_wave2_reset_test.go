package vm_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestPerfWave2D_ResetFromBase_FullIsolation(t *testing.T) {
	baseCfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(baseCfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	dirtyCfg := libcm.DefaultConfig()
	dirtyCfg.ModuleResolver = func(specifier, referrer string) (string, string, error) {
		if specifier == "./mod.js" {
			return "mod.js", `export let counter = 41; export function inc() { counter++; return counter; }`, nil
		}
		return "", "", fmt.Errorf("missing module %q", specifier)
	}

	var unhandledCalled int
	v, err := vm.NewFromBase(
		img,
		dirtyCfg,
		vm.WithNowFn(func() time.Time { return time.Unix(1700000000, 0).UTC() }),
		vm.WithUnhandledRejectionHandler(func(_ *vm.VM, _ value.Value) {
			unhandledCalled++
		}),
	)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	if err := v.RegisterHostFunc("leakedSync", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
		return value.Int32(99), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("leakedAsync"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}

	// Run 1: Mutate globals, prototypes (including Array.prototype[0]), symbols,
	// regex cache, ES modules, rejected promises, and pause with a pending async host call.
	dirtySrc := `
		import { inc } from "./mod.js";
		globalThis.leakedGlobal = { secret: "tenant-1", val: inc() };
		Object.prototype.leakedObjProp = "dirty-obj";
		Array.prototype.leakedArrProp = "dirty-arr";
		Array.prototype[0] = "dirty-index-0";
		Promise.prototype.leakedPromiseProp = "dirty-promise";
		Error.prototype.leakedErrorProp = "dirty-error";
		Symbol.for("tenant-1-secret");
		/tenant_regex_[0-9]+/gi.test("tenant_regex_42");
		Promise.reject(new Error("unhandled-in-run-1"));
		const p = leakedAsync("arg-from-run-1");
		globalThis.leakedPending = p;
		if (Date.now() === 0) {
			throw new Error("expected custom nowFn in run 1");
		}
		if (leakedSync() !== 99) {
			throw new Error("expected leakedSync in run 1");
		}
		await p;
	`
	st, _, err := v.RunAsync(dirtySrc, compiler.CompileOptions{Mode: compiler.ModeModule})
	if err != nil {
		t.Fatalf("RunAsync dirty: %v", err)
	}
	if st != vm.StatusIdle {
		t.Fatalf("expected StatusIdle after dirty RunAsync, got %s", st)
	}
	if v.PendingHostCallCount() != 1 {
		t.Fatalf("expected 1 pending host call before reset, got %d", v.PendingHostCallCount())
	}
	if unhandledCalled != 1 {
		t.Fatalf("expected unhandled rejection handler called once in run 1, got %d", unhandledCalled)
	}
	v.CollectGC()

	// Reset with pristine DefaultConfig() (ModuleResolver == nil).
	cleanCfg := libcm.DefaultConfig()
	if err := v.ResetFromBase(img, cleanCfg); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}

	if v.Status() != vm.StatusReady {
		t.Fatalf("expected StatusReady after reset, got %s", v.Status())
	}
	if v.FuelUsed() != 0 {
		t.Fatalf("expected FuelUsed == 0 after reset, got %d", v.FuelUsed())
	}
	if v.PendingHostCallCount() != 0 || v.HasPendingHostCalls() {
		t.Fatalf("expected zero pending host calls after reset, got %d", v.PendingHostCallCount())
	}
	if v.PendingMicrotaskCount() != 0 {
		t.Fatalf("expected zero pending microtasks after reset, got %d", v.PendingMicrotaskCount())
	}
	if len(v.SuspendedFrames()) != 0 {
		t.Fatalf("expected zero suspended frames after reset, got %d", len(v.SuspendedFrames()))
	}

	// Run 2: Verify every mutated surface is completely pristine.
	verifySrc := `
		const denseSparse = [];
		denseSparse.length = 2;
		const checks = {
			globalMissing: typeof globalThis.leakedGlobal === "undefined" && !("leakedGlobal" in globalThis),
			hostSyncMissing: typeof globalThis.leakedSync === "undefined",
			hostAsyncMissing: typeof globalThis.leakedAsync === "undefined",
			objProtoClean: !("leakedObjProp" in ({})),
			arrProtoClean: !("leakedArrProp" in ([])) && !(0 in denseSparse) && denseSparse[0] === undefined,
			promiseProtoClean: !("leakedPromiseProp" in Promise.resolve(1)),
			errorProtoClean: !("leakedErrorProp" in new Error("ok")),
			symbolForClean: Symbol.keyFor(Symbol.for("fresh")) === "fresh",
			dateNowReset: Date.now() === 0,
		};
		checks;
	`
	res, err := v.EvalJSON(verifySrc, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON verifySrc: %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T (%v)", res, res)
	}
	for k, val := range m {
		if b, isBool := val.(bool); !isBool || !b {
			t.Fatalf("isolation check %q failed: got %v", k, val)
		}
	}

	// eval, indirect eval, Function, AsyncFunction, and with(...) must remain fail-closed.
	for _, blocked := range []string{
		`eval("1 + 1")`,
		`(0, eval)("1 + 1")`,
		`Function("return 1")()`,
		`new Function("return 1")()`,
		`(async function(){}).constructor("return 1")()`,
		`with ({a: 1}) { a; }`,
	} {
		if _, err := v.Eval(blocked, compiler.CompileOptions{Mode: compiler.ModeScript}); err == nil {
			t.Fatalf("expected %q to fail closed", blocked)
		}
	}

	// ES modules must remain fail-closed when DefaultConfig().ModuleResolver == nil.
	if _, err := v.Eval(`import { inc } from "./mod.js"; inc();`, compiler.CompileOptions{Mode: compiler.ModeModule}); err == nil {
		t.Fatalf("expected module import to fail closed after ResetFromBase with nil ModuleResolver")
	}
}

func TestPerfWave2D_ResetFromBase_DeterministicFuelAndLimits(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	workload := `
		const items = [];
		for (let i = 0; i < 40; i++) {
			items.push({ id: i, text: "item-" + i, ok: (i % 3) === 0 });
		}
		const encoded = JSON.stringify(items);
		const decoded = JSON.parse(encoded);
		decoded.filter(x => x.ok).reduce((acc, x) => acc + x.id, 0);
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	refVM, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase ref: %v", err)
	}
	refVal, err := refVM.EvalJSON(workload, opts)
	if err != nil {
		t.Fatalf("ref EvalJSON: %v", err)
	}
	refFuel := refVM.FuelUsed()
	refBytes := refVM.Arena().UsedBytes()

	reusedVM, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase reused: %v", err)
	}

	// Dirty run 1: exhaust fuel.
	lowFuelCfg := cfg
	lowFuelCfg.FuelLimit = 50
	if err := reusedVM.ResetFromBase(img, lowFuelCfg); err != nil {
		t.Fatalf("ResetFromBase lowFuel: %v", err)
	}
	if _, err := reusedVM.Eval(workload, opts); !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel, got %v", err)
	}

	// Dirty run 2: grow arena up to 1 MiB, then trigger OOM.
	smallMemCfg := cfg
	smallMemCfg.MemoryLimitBytes = img.ArenaBytes() + 16*1024
	if err := reusedVM.ResetFromBase(img, smallMemCfg); err != nil {
		t.Fatalf("ResetFromBase smallMem: %v", err)
	}
	if _, err := reusedVM.Eval(`const a = []; for (let i = 0; i < 5000; i++) a.push({i, s: "payload-" + i});`, opts); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory, got %v", err)
	}

	// Invalid reset (limit smaller than base image) must return ErrOutOfMemory and not panic.
	badCfg := cfg
	badCfg.MemoryLimitBytes = arena.MinMemoryLimit
	if err := reusedVM.ResetFromBase(img, badCfg); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory for undersized limit, got %v", err)
	}

	// Reset back to original cfg and verify exact fuel, arena bytes, and result.
	if err := reusedVM.ResetFromBase(img, cfg); err != nil {
		t.Fatalf("ResetFromBase restore cfg: %v", err)
	}
	gotVal, err := reusedVM.EvalJSON(workload, opts)
	if err != nil {
		t.Fatalf("reused EvalJSON: %v", err)
	}
	if gotVal != refVal {
		t.Fatalf("result mismatch: got %v, want %v", gotVal, refVal)
	}
	if reusedVM.FuelUsed() != refFuel {
		t.Fatalf("fuel mismatch: got %d, want %d", reusedVM.FuelUsed(), refFuel)
	}
	if reusedVM.Arena().UsedBytes() != refBytes {
		t.Fatalf("arena UsedBytes mismatch: got %d, want %d", reusedVM.Arena().UsedBytes(), refBytes)
	}
}

func TestPerfWave2D_ResetFromBase_SnapshotRoundTrip(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	// Pollute VM first.
	if _, err := v.Eval(`globalThis.dirty = [1, 2, 3]; Promise.resolve(1);`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("dirty Eval: %v", err)
	}

	if err := v.ResetFromBase(img, cfg); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("fetchVal"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}

	asyncSrc := `
		const x = await fetchVal("k1");
		return x + 10;
	`
	asyncOpts := compiler.CompileOptions{Mode: compiler.ModeAsyncFunction}
	st, _, err := v.RunAsync(asyncSrc, asyncOpts)
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}

	snap, err := v.ExportIdleState()
	if err != nil {
		t.Fatalf("ExportIdleState: %v", err)
	}

	// Restore into another VM that was also reset via ResetFromBase.
	restored, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase restored: %v", err)
	}
	if _, err := restored.Eval(`globalThis.junk = "should-be-wiped";`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("junk Eval: %v", err)
	}
	if err := restored.ResetFromBase(img, cfg); err != nil {
		t.Fatalf("ResetFromBase restored: %v", err)
	}
	if err := restored.RegisterAsyncHostFunc("fetchVal"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc restored: %v", err)
	}
	if err := restored.RestoreIdleState(snap, asyncSrc, &asyncOpts); err != nil {
		t.Fatalf("RestoreIdleState: %v", err)
	}

	calls := restored.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending host call, got %d", len(calls))
	}
	if err := restored.ResolveHostCall(calls[0].ID, value.Int32(32)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, res, err := restored.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step after restore: st=%s err=%v", st, err)
	}
	goRes, err := restored.ValueToGo(res)
	if err != nil || goRes != float64(42) {
		t.Fatalf("restored result: got %v (%v), want 42", goRes, err)
	}
}

func TestPerfWave2D_ResetFromBase_ZeroAllocs(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	// Warm up backing buffers once.
	if _, err := v.EvalJSON("1 + 2", compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("warmup EvalJSON: %v", err)
	}
	if err := v.ResetFromBase(img, cfg); err != nil {
		t.Fatalf("warmup ResetFromBase: %v", err)
	}

	allocs := testing.AllocsPerRun(100, func() {
		if err := v.ResetFromBase(img, cfg); err != nil {
			t.Fatalf("ResetFromBase: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op in steady-state ResetFromBase, got %.2f", allocs)
	}
}

func TestPerfWave2D_ResetFromBase_ConcurrentRace(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	const workers = 8
	const iters = 40
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			v, err := vm.NewFromBase(img, cfg)
			if err != nil {
				errCh <- fmt.Errorf("worker %d NewFromBase: %w", workerID, err)
				return
			}
			for i := 0; i < iters; i++ {
				if err := v.ResetFromBase(img, cfg); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d ResetFromBase: %w", workerID, i, err)
					return
				}
				src := fmt.Sprintf(`
					if (typeof globalThis.marker !== "undefined") throw new Error("leaked marker");
					globalThis.marker = %d;
					const arr = [];
					for (let k = 0; k < 20; k++) arr.push({ k, s: "w%d-" + k });
					arr.reduce((a, b) => a + b.k, 0) + %d;
				`, i, workerID, workerID)
				res, err := v.EvalJSON(src, opts)
				if err != nil {
					errCh <- fmt.Errorf("worker %d iter %d EvalJSON: %w", workerID, i, err)
					return
				}
				want := float64(190 + workerID)
				if res != want {
					errCh <- fmt.Errorf("worker %d iter %d result=%v want=%v", workerID, i, res, want)
					return
				}
				if i%5 == 0 {
					v.CollectGC()
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestPerfWave2D_ArenaResetFrom_EdgeCases(t *testing.T) {
	src, err := arena.New(128 * 1024)
	if err != nil {
		t.Fatalf("arena.New src: %v", err)
	}
	sOff, err := src.InternString("base-atom")
	if err != nil {
		t.Fatalf("InternString: %v", err)
	}
	objOff, err := src.AllocObject(arena.NullOffset)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	src.SetRoot(arena.RootGlobalObject, objOff)
	src.SealBaseImage()

	dst, err := arena.New(256 * 1024)
	if err != nil {
		t.Fatalf("arena.New dst: %v", err)
	}
	if err := dst.ResetFrom(src); err != nil {
		t.Fatalf("ResetFrom: %v", err)
	}
	// Mutate base cell to point to dynamic cell so dirtyBase is marked.
	dynOff, err := dst.AllocString("dynamic-val")
	if err != nil {
		t.Fatalf("AllocString: %v", err)
	}
	if err := dst.ObjectSet(objOff, sOff, value.StringRef(dynOff)); err != nil {
		t.Fatalf("ObjectSet: %v", err)
	}

	// Shrink limit, then grow limit back, ensuring tail stays clean and no panics occur.
	if err := dst.ResetFromBase(src, 64*1024); err != nil {
		t.Fatalf("ResetFromBase shrink: %v", err)
	}
	if err := dst.ResetFromBase(src, 256*1024); err != nil {
		t.Fatalf("ResetFromBase grow: %v", err)
	}
	if _, ok := dst.ObjectGet(objOff, sOff); ok {
		t.Fatalf("expected ObjectGet to not see dynamic property after ResetFromBase")
	}
	if err := dst.ResetFrom(nil); err == nil {
		t.Fatalf("expected error on nil src")
	}
	var nilArena *arena.Arena
	if err := nilArena.ResetFrom(src); err == nil {
		t.Fatalf("expected error on nil dst")
	}
}
