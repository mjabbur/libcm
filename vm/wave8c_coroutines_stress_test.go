package vm_test

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func bindWave8CCoroutineHost(v *vm.VM) error {
	if err := v.RegisterAsyncHostFunc("step"); err != nil {
		return err
	}
	return v.RegisterHostFunc("tag", func(v *vm.VM, args []value.Value) (value.Value, error) {
		if len(args) == 0 {
			return v.NewString("tag:")
		}
		g, err := v.ValueToGo(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		return v.NewString(fmt.Sprintf("tag:%v", g))
	})
}

func resolveWave8CCall(v *vm.VM, c vm.PendingHostCall) error {
	arg0 := ""
	if len(c.Args) > 0 {
		g, err := v.ValueToGo(c.Args[0])
		if err != nil {
			return err
		}
		arg0 = fmt.Sprintf("%v", g)
	}
	if arg0 == "fail-me" {
		reason, err := v.NewString("rejected:" + arg0)
		if err != nil {
			return err
		}
		return v.RejectHostCall(c.ID, reason)
	}
	res, err := v.NewString("ok:" + arg0)
	if err != nil {
		return err
	}
	return v.ResolveHostCall(c.ID, res)
}

const wave8CCoroutineStressScript = `
	const microLog = [];
	function churn(tag, n) {
		let acc = 0;
		for (let i = 0; i < n; i++) {
			const tmp = { k: tag + ":" + i, arr: [i, i + 1, i + 2] };
			acc += tmp.arr[1];
		}
		return acc;
	}

	function* innerSync(prefix) {
		let sum = 0;
		try {
			const a = yield prefix + ":a";
			sum += churn(a, 12);
			const b = yield prefix + ":b:" + a;
			sum += churn(b, 12);
			return prefix + ":" + a + "+" + b + ":" + sum;
		} finally {
			microLog.push("inner-finally:" + prefix);
		}
	}

	function* outerSync(tagName) {
		const sub = yield* innerSync(tagName);
		const last = yield "tail:" + sub;
		return last + "|" + sub;
	}

	async function* asyncSub(label) {
		const v1 = await step("asub1:" + label);
		churn("ag-sub", 15);
		yield label + ":" + v1;
		const v2 = await Promise.resolve("p:" + v1);
		yield label + ":" + v2;
		return "done:" + label;
	}

	async function* asyncStream(label) {
		yield* ["s0:" + label];
		yield* asyncSub(label);
		const v3 = await step("astream:" + label);
		try {
			yield "s-last:" + tag(v3);
		} finally {
			microLog.push("async-finally:" + label);
		}
	}

	const gen = outerSync("g1");
	const syncOut = [];
	let gCur = gen.next();
	while (!gCur.done) {
		Promise.resolve(gCur.value).then((v) => microLog.push("mt:" + v));
		const reply = await step("sync:" + gCur.value);
		churn("sync-loop", 16);
		syncOut.push(gCur.value + "=>" + reply);
		gCur = gen.next(reply);
	}

	let caught = "";
	try {
		await step("fail-me");
	} catch (e) {
		caught = String(e);
	}

	const streamOut = [];
	for await (const item of asyncStream("A")) {
		streamOut.push(item);
		await Promise.resolve().then(() => {
			churn("for-await-mt", 10);
		});
	}

	const [pAll, pRace] = await Promise.all([
		Promise.all([step("comb1"), step("comb2")]),
		Promise.race([step("race1"), Promise.resolve("fast-race")]),
	]);

	return JSON.stringify({
		syncOut,
		syncRet: gCur.value,
		caught,
		streamOut,
		pAll,
		pRace,
		microCount: microLog.length,
		microHead: microLog.slice(0, 4),
	});
`

func runWave8CWorkflow(t *testing.T, cfg libcm.Config, baseImg *vm.BaseImage, withSnapshots bool, forceGC bool) (any, uint64, int) {
	t.Helper()
	var (
		v   *vm.VM
		err error
	)
	if baseImg != nil {
		v, err = vm.NewFromBase(baseImg, cfg)
	} else {
		v, err = vm.New(cfg)
	}
	if err != nil {
		t.Fatalf("create VM: %v", err)
	}
	if err := bindWave8CCoroutineHost(v); err != nil {
		t.Fatalf("bindWave8CCoroutineHost: %v", err)
	}

	st, val, err := v.RunAsync(wave8CCoroutineStressScript, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}

	pauses := 0
	totalGC := v.Arena().GCCount()
	for st == vm.StatusIdle {
		pauses++
		if forceGC {
			before := v.Arena().GCCount()
			v.CollectGC()
			if after := v.Arena().GCCount(); after > before {
				totalGC += after - before
			}
		}

		if withSnapshots {
			blob, err := snapshot.Encode(v)
			if err != nil {
				t.Fatalf("pause %d Encode: %v", pauses, err)
			}
			v, err = snapshot.Restore(blob, wave8CCoroutineStressScript, snapshot.RestoreOptions{
				Config:    cfg,
				BaseImage: baseImg,
				BindHost:  bindWave8CCoroutineHost,
			})
			if err != nil {
				t.Fatalf("pause %d Restore: %v", pauses, err)
			}
			if forceGC {
				before := v.Arena().GCCount()
				v.CollectGC()
				if after := v.Arena().GCCount(); after > before {
					totalGC += after - before
				}
			}
		}

		calls := v.PendingHostCalls()
		if len(calls) == 0 {
			t.Fatalf("pause %d: StatusIdle with 0 pending host calls", pauses)
		}
		// Resolve only the first call per turn so partial combinators & interleaved frames persist across snapshots.
		if err := resolveWave8CCall(v, calls[0]); err != nil {
			t.Fatalf("pause %d resolve call %q: %v", pauses, calls[0].Name, err)
		}
		if forceGC {
			before := v.Arena().GCCount()
			v.CollectGC()
			if after := v.Arena().GCCount(); after > before {
				totalGC += after - before
			}
		}

		beforeStepGC := v.Arena().GCCount()
		st, val, err = v.Step()
		if err != nil {
			t.Fatalf("pause %d Step: %v", pauses, err)
		}
		if afterStepGC := v.Arena().GCCount(); afterStepGC > beforeStepGC {
			totalGC += afterStepGC - beforeStepGC
		}
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %s", st)
	}
	out, err := v.ValueToGo(val)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	return out, totalGC, pauses
}

func TestWave8C_CoroutinesGCAndSnapshotStress(t *testing.T) {
	// Generous continuous baseline without snapshots.
	baseCfg := libcm.DefaultConfig()
	baseCfg.FuelLimit = 50_000_000
	want, _, wantPauses := runWave8CWorkflow(t, baseCfg, nil, false, false)

	// Tight MemoryLimitBytes forcing frequent GC compaction + snapshot Encode/Restore at every idle point.
	tightCfg := libcm.DefaultConfig()
	tightCfg.MemoryLimitBytes = 192 * 1024
	tightCfg.FuelLimit = 50_000_000

	got, gcCount, pauses := runWave8CWorkflow(t, tightCfg, nil, true, true)
	if pauses != wantPauses || pauses < 8 {
		t.Fatalf("unexpected pause count: got %d want %d", pauses, wantPauses)
	}
	if gcCount < uint64(pauses) {
		t.Fatalf("expected frequent GC cycles under tight memory + CollectGC, got %d across %d pauses", gcCount, pauses)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("coroutine GC+snapshot stress mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestWave8C_CoroutinesParallelRaceStress(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	cfg.FuelLimit = 50_000_000

	baseImg, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	want, _, _ := runWave8CWorkflow(t, cfg, baseImg, false, false)

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			got, gcCount, pauses := runWave8CWorkflow(t, cfg, baseImg, true, true)
			if pauses < 8 || gcCount == 0 {
				errs <- fmt.Errorf("worker %d: unexpected pauses=%d gcCount=%d", id, pauses, gcCount)
				return
			}
			if !reflect.DeepEqual(got, want) {
				errs <- fmt.Errorf("worker %d mismatch:\ngot:  %#v\nwant: %#v", id, got, want)
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
