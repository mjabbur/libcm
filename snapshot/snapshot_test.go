package snapshot_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/libops"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func testConfig() libcm.Config {
	return libcm.DefaultConfig()
}

func bindStepHost(v *vm.VM) error {
	if err := v.RegisterAsyncHostFunc("step"); err != nil {
		return err
	}
	return v.RegisterHostFunc("syncTag", func(v *vm.VM, args []value.Value) (value.Value, error) {
		if len(args) == 0 {
			return v.NewString("tag:")
		}
		goVal, err := v.ValueToGo(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		return v.NewString(fmt.Sprintf("tag:%v", goVal))
	})
}

// runContinuous executes src continuously without snapshots and resolves every "step" call
// via resolver(arg0).
func runContinuous(t *testing.T, src string, resolver func(v *vm.VM, call vm.PendingHostCall) (value.Value, bool, error)) any {
	t.Helper()
	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	for st == vm.StatusIdle {
		calls := v.PendingHostCalls()
		if len(calls) == 0 {
			t.Fatalf("StatusIdle with zero pending calls")
		}
		for _, c := range calls {
			res, isReject, rerr := resolver(v, c)
			if rerr != nil {
				t.Fatalf("resolver(%s): %v", c.Name, rerr)
			}
			if isReject {
				if err := v.RejectHostCall(c.ID, res); err != nil {
					t.Fatalf("RejectHostCall: %v", err)
				}
			} else {
				if err := v.ResolveHostCall(c.ID, res); err != nil {
					t.Fatalf("ResolveHostCall: %v", err)
				}
			}
		}
		st, val, err = v.Step()
		if err != nil {
			t.Fatalf("Step: %v", err)
		}
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %s", st)
	}
	goVal, err := v.ValueToGo(val)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	return goVal
}

func defaultStepResolver(v *vm.VM, call vm.PendingHostCall) (value.Value, bool, error) {
	arg0 := ""
	if len(call.Args) > 0 {
		g, err := v.ValueToGo(call.Args[0])
		if err != nil {
			return value.Undefined(), false, err
		}
		arg0 = fmt.Sprintf("%v", g)
	}
	s, err := v.NewString("res:" + arg0)
	return s, false, err
}

func TestSnapshot_SequentialAsyncWorkflowRoundTrip(t *testing.T) {
	src := `
		const m = new Map();
		const s = new Set(["init"]);
		let counter = 10;
		const add = function(delta) { return this.base + counter + delta; };
		const boundAdd = add.bind({ base: 100 }, 5);

		const a = await step("a");
		m.set("first", a);
		s.add(a);
		counter += 7;

		let caught = "";
		let finRan = false;
		let b = "";
		try {
			b = await step("b");
			m.set("second", b);
			s.add(b);
		} catch (e) {
			caught = String(e);
		} finally {
			finRan = true;
		}

		const c = await step("c");
		const tagged = syncTag(c);
		return JSON.stringify({
			a, b, c, tagged,
			sum: boundAdd(),
			mapEntries: Array.from(m.entries()),
			setVals: Array.from(s.values()),
			caught,
			finRan,
		});
	`

	want := runContinuous(t, src, defaultStepResolver)

	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}

	pauses := 0
	for st == vm.StatusIdle {
		pauses++
		blob, err := snapshot.Encode(v)
		if err != nil {
			t.Fatalf("pause %d: Encode: %v", pauses, err)
		}
		// Restore into a brand-new VM at every idle point.
		v, err = snapshot.Restore(blob, src, snapshot.RestoreOptions{
			Config:   testConfig(),
			BindHost: bindStepHost,
		})
		if err != nil {
			t.Fatalf("pause %d: Restore: %v", pauses, err)
		}
		if v.Status() != vm.StatusIdle {
			t.Fatalf("pause %d: expected StatusIdle after restore, got %s", pauses, v.Status())
		}

		calls := v.PendingHostCalls()
		if len(calls) != 1 {
			t.Fatalf("pause %d: expected 1 pending call, got %d", pauses, len(calls))
		}
		res, _, err := defaultStepResolver(v, calls[0])
		if err != nil {
			t.Fatalf("resolver: %v", err)
		}
		if err := v.ResolveHostCall(calls[0].ID, res); err != nil {
			t.Fatalf("ResolveHostCall: %v", err)
		}
		st, val, err = v.Step()
		if err != nil {
			t.Fatalf("pause %d: Step: %v", pauses, err)
		}
	}
	if pauses != 3 {
		t.Fatalf("expected 3 idle pauses, got %d", pauses)
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %s", st)
	}
	got, err := v.ValueToGo(val)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored result mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestSnapshot_ConcurrentCombinatorsStaggeredRestore(t *testing.T) {
	src := `
		const allRes = await Promise.all([step("x"), step("y")]);
		const raceRes = await Promise.race([step("r1"), step("r2")]);
		const settledRes = await Promise.allSettled([step("s1"), step("s2")]);
		return JSON.stringify({ allRes, raceRes, settledRes });
	`

	// Continuous baseline: resolve first call, step, resolve second call, step (for each combinator).
	runStaggered := func(withSnapshots bool) any {
		v, err := vm.New(testConfig())
		if err != nil {
			t.Fatalf("vm.New: %v", err)
		}
		if err := bindStepHost(v); err != nil {
			t.Fatalf("bindStepHost: %v", err)
		}
		st, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
		if err != nil {
			t.Fatalf("RunAsync: %v", err)
		}

		snaps := 0
		for st == vm.StatusIdle {
			if withSnapshots {
				blob, err := snapshot.Encode(v)
				if err != nil {
					t.Fatalf("Encode #%d: %v", snaps, err)
				}
				v, err = snapshot.Restore(blob, src, snapshot.RestoreOptions{
					Config:   testConfig(),
					BindHost: bindStepHost,
				})
				if err != nil {
					t.Fatalf("Restore #%d: %v", snaps, err)
				}
				snaps++
			}
			calls := v.PendingHostCalls()
			if len(calls) == 0 {
				t.Fatalf("no pending calls at StatusIdle")
			}
			// Resolve ONLY the first pending call per turn to test partial combinator persistence!
			c := calls[0]
			arg0, _ := v.ValueToGo(c.Args[0])
			if arg0 == "s2" {
				reason, err := v.NewString("boom-s2")
				if err != nil {
					t.Fatalf("NewString: %v", err)
				}
				if err := v.RejectHostCall(c.ID, reason); err != nil {
					t.Fatalf("RejectHostCall: %v", err)
				}
			} else {
				res, _, err := defaultStepResolver(v, c)
				if err != nil {
					t.Fatalf("resolver: %v", err)
				}
				if err := v.ResolveHostCall(c.ID, res); err != nil {
					t.Fatalf("ResolveHostCall: %v", err)
				}
			}
			st, val, err = v.Step()
			if err != nil {
				t.Fatalf("Step: %v", err)
			}
		}
		if withSnapshots && snaps < 5 {
			t.Fatalf("expected >= 5 staggered snapshots across combinators, got %d", snaps)
		}
		if st != vm.StatusDone {
			t.Fatalf("expected StatusDone, got %s", st)
		}
		out, err := v.ValueToGo(val)
		if err != nil {
			t.Fatalf("ValueToGo: %v", err)
		}
		return out
	}

	want := runStaggered(false)
	got := runStaggered(true)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("combinator snapshot mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestSnapshot_GeneratorCoroutineAcrossAwait(t *testing.T) {
	src := `
		function* inner(prefix) {
			const a = yield prefix + ":1";
			const b = yield prefix + ":2:" + a;
			return b + ":done";
		}
		function* outer() {
			const r1 = yield* inner("sub");
			const r2 = yield "final:" + r1;
			return r2;
		}

		const gen = outer();
		let acc = [];
		let cur = gen.next();
		while (!cur.done) {
			const reply = await step(cur.value);
			acc.push(cur.value + "=>" + reply);
			cur = gen.next(reply);
		}
		return JSON.stringify({ acc, ret: cur.value });
	`

	want := runContinuous(t, src, defaultStepResolver)

	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}

	pauses := 0
	for st == vm.StatusIdle {
		pauses++
		blob, err := snapshot.Encode(v)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		v, err = snapshot.Restore(blob, src, snapshot.RestoreOptions{
			Config:   testConfig(),
			BindHost: bindStepHost,
		})
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		calls := v.PendingHostCalls()
		res, _, err := defaultStepResolver(v, calls[0])
		if err != nil {
			t.Fatalf("resolver: %v", err)
		}
		if err := v.ResolveHostCall(calls[0].ID, res); err != nil {
			t.Fatalf("ResolveHostCall: %v", err)
		}
		st, val, err = v.Step()
		if err != nil {
			t.Fatalf("Step: %v", err)
		}
	}
	if pauses != 3 {
		t.Fatalf("expected 3 generator pauses, got %d", pauses)
	}
	got, err := v.ValueToGo(val)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("generator snapshot mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestSnapshot_RejectionAcrossRestore(t *testing.T) {
	src := `
		let log = [];
		try {
			log.push("before");
			await step("will-fail");
			log.push("unreachable");
		} catch (e) {
			log.push("caught:" + e);
		} finally {
			log.push("finally");
		}
		return JSON.stringify(log);
	`

	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	if st != vm.StatusIdle {
		t.Fatalf("expected StatusIdle, got %s", st)
	}

	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	v2, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		Config:   testConfig(),
		BindHost: bindStepHost,
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	calls := v2.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	reason, err := v2.NewString("network-timeout")
	if err != nil {
		t.Fatalf("NewString: %v", err)
	}
	if err := v2.RejectHostCall(calls[0].ID, reason); err != nil {
		t.Fatalf("RejectHostCall: %v", err)
	}
	st, val, err := v2.Step()
	if err != nil {
		t.Fatalf("Step: %v", err)
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %s", st)
	}
	got, err := v2.ValueToGo(val)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	want := `["before","caught:network-timeout","finally"]`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSnapshot_GCStressAfterRestore(t *testing.T) {
	src := `
		const junk = [];
		for (let i = 0; i < 150; i++) {
			junk.push({ k: "k" + i, v: [i, i * 2] });
		}
		const keep = { label: "survivor", count: junk.length };
		const a = await step("gc1");
		const b = await step("gc2");
		return JSON.stringify({ keep, a, b, first: junk[0].k, last: junk[149].k });
	`

	want := runContinuous(t, src, defaultStepResolver)

	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}

	for st == vm.StatusIdle {
		blob, err := snapshot.Encode(v)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		v, err = snapshot.Restore(blob, src, snapshot.RestoreOptions{
			Config:   testConfig(),
			BindHost: bindStepHost,
		})
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		// Immediately force a mark-compact GC cycle on the freshly restored VM before resolving!
		v.CollectGC()

		calls := v.PendingHostCalls()
		res, _, err := defaultStepResolver(v, calls[0])
		if err != nil {
			t.Fatalf("resolver: %v", err)
		}
		if err := v.ResolveHostCall(calls[0].ID, res); err != nil {
			t.Fatalf("ResolveHostCall: %v", err)
		}
		// Force another GC while microtasks are queued.
		v.CollectGC()

		st, val, err = v.Step()
		if err != nil {
			t.Fatalf("Step: %v", err)
		}
	}
	got, err := v.ValueToGo(val)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("GC-after-restore mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestSnapshot_HostRebindingDifferentOrder(t *testing.T) {
	src := `
		const a = await step("order");
		return syncTag(a);
	`
	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	// Register host functions in REVERSE order + an extra unused host function.
	v2, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		Config: testConfig(),
		BindHost: func(v *vm.VM) error {
			if err := v.RegisterHostFunc("extraUnused", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
				return value.Int32(99), nil
			}); err != nil {
				return err
			}
			if err := v.RegisterHostFunc("syncTag", func(v *vm.VM, args []value.Value) (value.Value, error) {
				g, _ := v.ValueToGo(args[0])
				return v.NewString(fmt.Sprintf("rebound:%v", g))
			}); err != nil {
				return err
			}
			return v.RegisterAsyncHostFunc("step")
		},
	})
	if err != nil {
		t.Fatalf("Restore with reordered host funcs: %v", err)
	}
	calls := v2.PendingHostCalls()
	res, err := v2.NewString("ok")
	if err != nil {
		t.Fatalf("NewString: %v", err)
	}
	if err := v2.ResolveHostCall(calls[0].ID, res); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, val, err := v2.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step: st=%s err=%v", st, err)
	}
	got, _ := v2.ValueToGo(val)
	if got != "rebound:ok" {
		t.Fatalf("got %q, want %q", got, "rebound:ok")
	}
}

func TestSnapshot_Determinism(t *testing.T) {
	src := `
		const m = new Map([["a", 1], ["b", 2]]);
		const x = await Promise.all([step("p1"), step("p2")]);
		return JSON.stringify([x, m.size]);
	`
	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}

	b1, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode 1: %v", err)
	}
	b2, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode 2: %v", err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("Encode is non-deterministic: len1=%d len2=%d", len(b1), len(b2))
	}
}

func TestSnapshot_FailClosedNegatives(t *testing.T) {
	src := `const r = await step("x"); return r;`

	// 1. Encode when VM is StatusReady -> ErrNotIdle.
	vReady, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if _, err := snapshot.Encode(vReady); !errors.Is(err, libcm.ErrNotIdle) {
		t.Fatalf("Encode(StatusReady): got %v, want ErrNotIdle", err)
	}

	// 2. Encode when VM is StatusDone -> ErrNotIdle.
	vDone, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if _, err := vDone.Eval("1 + 2", compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if _, err := snapshot.Encode(vDone); !errors.Is(err, libcm.ErrNotIdle) {
		t.Fatalf("Encode(StatusDone): got %v, want ErrNotIdle", err)
	}

	// Produce a valid snapshot for subsequent negative tests.
	vIdle, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(vIdle); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, _, err := vIdle.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	validBlob, err := snapshot.Encode(vIdle)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	// 3. Restore with modified scriptSource -> ErrSnapshotMismatch.
	if _, err := snapshot.Restore(validBlob, src+" // modified", snapshot.RestoreOptions{
		Config:   testConfig(),
		BindHost: bindStepHost,
	}); !errors.Is(err, libcm.ErrSnapshotMismatch) {
		t.Fatalf("Restore(modified script): got %v, want ErrSnapshotMismatch", err)
	}

	// 4. Restore with missing host function -> ErrSnapshotMismatch.
	if _, err := snapshot.Restore(validBlob, src, snapshot.RestoreOptions{
		Config: testConfig(),
		BindHost: func(v *vm.VM) error {
			// Omit "step"
			return v.RegisterHostFunc("syncTag", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
				return value.Undefined(), nil
			})
		},
	}); !errors.Is(err, libcm.ErrSnapshotMismatch) {
		t.Fatalf("Restore(missing host func): got %v, want ErrSnapshotMismatch", err)
	}

	// 5. Restore with sync/async kind mismatch -> ErrSnapshotMismatch.
	if _, err := snapshot.Restore(validBlob, src, snapshot.RestoreOptions{
		Config: testConfig(),
		BindHost: func(v *vm.VM) error {
			// Register "step" as sync instead of async
			if err := v.RegisterHostFunc("step", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
				return value.Undefined(), nil
			}); err != nil {
				return err
			}
			return v.RegisterHostFunc("syncTag", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
				return value.Undefined(), nil
			})
		},
	}); !errors.Is(err, libcm.ErrSnapshotMismatch) {
		t.Fatalf("Restore(kind mismatch): got %v, want ErrSnapshotMismatch", err)
	}

	// 6. Corrupted byte in payload -> ErrSnapshotCorrupt.
	corrupt := append([]byte(nil), validBlob...)
	corrupt[len(corrupt)/2] ^= 0xFF
	if _, err := snapshot.Decode(corrupt); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("Decode(flipped byte): got %v, want ErrSnapshotCorrupt", err)
	}

	// 7. Truncated payloads at multiple cut points -> ErrSnapshotCorrupt (zero panics).
	for _, cut := range []int{0, 4, 8, 15, 16, 32, 47, len(validBlob) / 2, len(validBlob) - 1} {
		if _, err := snapshot.Decode(validBlob[:cut]); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
			t.Fatalf("Decode(truncated %d): got %v, want ErrSnapshotCorrupt", cut, err)
		}
	}

	// 8. Bad magic -> ErrSnapshotCorrupt.
	badMagic := append([]byte(nil), validBlob...)
	badMagic[0] = 'X'
	if _, err := snapshot.Decode(badMagic); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("Decode(bad magic): got %v, want ErrSnapshotCorrupt", err)
	}

	// 9. Future version -> ErrSnapshotVersion.
	futureVer := append([]byte(nil), validBlob...)
	binary.LittleEndian.PutUint32(futureVer[8:12], snapshot.FormatVersion+1)
	if _, err := snapshot.Decode(futureVer); !errors.Is(err, libcm.ErrSnapshotVersion) {
		t.Fatalf("Decode(future version): got %v, want ErrSnapshotVersion", err)
	}

	// 10. Crafted malicious slice length (0xFFFFFFFF) with valid SHA-256 checksum -> ErrSnapshotCorrupt (no OOM/panic).
	crafted := make([]byte, 16+256+32)
	copy(crafted[0:8], "LCMSNAP\x01")
	binary.LittleEndian.PutUint32(crafted[8:12], snapshot.FormatVersion)
	binary.LittleEndian.PutUint32(crafted[12:16], 256)
	// Fill payload with 0xFF so first slice count (HostFuncs count) is 0xFFFFFFFF.
	for i := 16; i < 16+256; i++ {
		crafted[i] = 0xFF
	}
	// Make Exited bool valid (0) so it reaches HostFuncs count.
	// Offset in payload: 32(hash)+1(mode)+4(proto)+4(stdlib)+8(fuel)+8(limit)+4(step)+4(nextID)+4(topPID)+8(lastRes) = 77
	crafted[16+77] = 0
	sum := sha256.Sum256(crafted[:16+256])
	copy(crafted[16+256:], sum[:])
	if _, err := snapshot.Decode(crafted); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("Decode(crafted huge count): got %v, want ErrSnapshotCorrupt", err)
	}
}

func BenchmarkSnapshot_Encode(b *testing.B) {
	src := `
		const items = [];
		for (let i = 0; i < 64; i++) items.push({ id: i, name: "item-" + i });
		const res = await step("bench");
		return JSON.stringify({ n: items.length, res });
	`
	v, err := vm.New(testConfig())
	if err != nil {
		b.Fatal(err)
	}
	if err := bindStepHost(v); err != nil {
		b.Fatal(err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		b.Fatalf("RunAsync: st=%s err=%v", st, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	var totalBytes int
	for i := 0; i < b.N; i++ {
		blob, err := snapshot.Encode(v)
		if err != nil {
			b.Fatal(err)
		}
		totalBytes = len(blob)
	}
	b.ReportMetric(float64(totalBytes), "snap_bytes")
}

func BenchmarkSnapshot_Restore(b *testing.B) {
	src := `
		const items = [];
		for (let i = 0; i < 64; i++) items.push({ id: i, name: "item-" + i });
		const res = await step("bench");
		return JSON.stringify({ n: items.length, res });
	`
	v, err := vm.New(testConfig())
	if err != nil {
		b.Fatal(err)
	}
	if err := bindStepHost(v); err != nil {
		b.Fatal(err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		b.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		b.Fatal(err)
	}

	// Sanity check JSON parse once outside benchmark loop.
	var _ json.RawMessage

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v2, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
			Config:   testConfig(),
			BindHost: bindStepHost,
		})
		if err != nil {
			b.Fatal(err)
		}
		if v2.Status() != vm.StatusIdle {
			b.Fatalf("expected StatusIdle")
		}
	}
}

func TestSnapshot_WithLibopsBind(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data-"+name), 0644); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
	}

	bindAll := func(v *vm.VM) error {
		if _, err := libops.Bind(v, libops.DefaultConfig(dir)); err != nil {
			return err
		}
		return bindStepHost(v)
	}

	src := `
		const files = lib.glob("*.txt");
		const mapped = await lib.batch(files, async (f) => {
			const res = await step(f);
			return { file: f, res: res, empty: "" };
		}, { concurrency: 2 });
		const reduced = lib.compact({ files: files, mapped: mapped, blank: null });
		return JSON.stringify(reduced);
	`

	// Continuous baseline with libops.Bind.
	vBase, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindAll(vBase); err != nil {
		t.Fatalf("bindAll: %v", err)
	}
	st, val, err := vBase.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync baseline: %v", err)
	}
	for st == vm.StatusIdle {
		for vBase.HasPendingHostCalls() {
			c := vBase.PendingHostCalls()[0]
			res, _, rerr := defaultStepResolver(vBase, c)
			if rerr != nil {
				t.Fatalf("resolver: %v", rerr)
			}
			if err := vBase.ResolveHostCall(c.ID, res); err != nil {
				t.Fatalf("ResolveHostCall: %v", err)
			}
		}
		st, val, err = vBase.Step()
		if err != nil {
			t.Fatalf("Step baseline: %v", err)
		}
	}
	if st != vm.StatusDone {
		t.Fatalf("baseline status=%s, want StatusDone", st)
	}
	want, err := vBase.ValueToGo(val)
	if err != nil {
		t.Fatalf("ValueToGo baseline: %v", err)
	}

	// Snapshot + restore at every StatusIdle pause.
	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindAll(v); err != nil {
		t.Fatalf("bindAll: %v", err)
	}
	st, val, err = v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	if st != vm.StatusIdle {
		t.Fatalf("expected StatusIdle, got %s", st)
	}

	pauses := 0
	for st == vm.StatusIdle {
		pauses++
		blob, err := snapshot.Encode(v)
		if err != nil {
			t.Fatalf("pause %d: Encode: %v", pauses, err)
		}
		// Missing libops.Bind on restore must fail closed with ErrSnapshotMismatch.
		if pauses == 1 {
			if _, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
				Config:   testConfig(),
				BindHost: bindStepHost,
			}); !errors.Is(err, libcm.ErrSnapshotMismatch) {
				t.Fatalf("Restore without libops.Bind: got %v, want ErrSnapshotMismatch", err)
			}
		}

		v, err = snapshot.Restore(blob, src, snapshot.RestoreOptions{
			Config:   testConfig(),
			BindHost: bindAll,
		})
		if err != nil {
			t.Fatalf("pause %d: Restore: %v", pauses, err)
		}
		calls := v.PendingHostCalls()
		if len(calls) == 0 {
			t.Fatalf("pause %d: expected >= 1 pending call", pauses)
		}
		res, _, err := defaultStepResolver(v, calls[0])
		if err != nil {
			t.Fatalf("resolver: %v", err)
		}
		if err := v.ResolveHostCall(calls[0].ID, res); err != nil {
			t.Fatalf("ResolveHostCall: %v", err)
		}
		st, val, err = v.Step()
		if err != nil {
			t.Fatalf("pause %d: Step: %v", pauses, err)
		}
	}
	if pauses < 2 {
		t.Fatalf("expected >= 2 idle pauses across lib.batch, got %d", pauses)
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %s", st)
	}
	got, err := v.ValueToGo(val)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("libops.Bind snapshot mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func mutateAndResignSnapshot(t *testing.T, validBlob []byte, mutate func(st *vm.SnapshotState)) []byte {
	t.Helper()
	enc, err := snapshot.Decode(validBlob)
	if err != nil {
		t.Fatalf("Decode for mutation: %v", err)
	}
	mutate(enc.State)
	out, err := snapshot.EncodeState(enc.State)
	if err != nil {
		t.Fatalf("EncodeState after mutation: %v", err)
	}
	return out
}

func findFirstCellOfKind(live []byte, top uint32, target arena.CellKind) (uint32, uint32, bool) {
	var off uint32
	for off < top {
		if top-off < arena.CellHeaderSize {
			return 0, 0, false
		}
		k := arena.CellKind(live[off])
		sz := binary.LittleEndian.Uint32(live[off+4 : off+8])
		if sz < arena.CellHeaderSize || sz > top-off {
			return 0, 0, false
		}
		if k == target {
			return off, sz, true
		}
		off += sz
	}
	return 0, 0, false
}

func TestSnapshot_CraftedCorruptValidation(t *testing.T) {
	src := `
		const obj = { a: 1, b: "two" };
		let localVar = 42;
		try {
			const res = await Promise.all([step("p1"), step("p2")]);
			return JSON.stringify({ obj, localVar, res });
		} catch (e) {
			return "err:" + e;
		}
	`

	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	validBlob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	assertCorrupt := func(name string, mutated []byte) {
		t.Helper()
		_, rerr := snapshot.Restore(mutated, src, snapshot.RestoreOptions{
			Config:   testConfig(),
			BindHost: bindStepHost,
		})
		if !errors.Is(rerr, libcm.ErrSnapshotCorrupt) {
			t.Fatalf("%s: got %v, want ErrSnapshotCorrupt", name, rerr)
		}
	}

	// 1. OOB vaLenOff (KindValueArray len > cap).
	assertCorrupt("oob-vaLen", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		off, _, ok := findFirstCellOfKind(s.Arena.LiveBytes, s.Arena.Top, arena.KindValueArray)
		if !ok {
			t.Fatal("missing KindValueArray")
		}
		binary.LittleEndian.PutUint32(s.Arena.LiveBytes[off+8:off+12], 0x7FFFFFFF)
	}))

	// 2. KindPropTable cap = 0.
	assertCorrupt("proptable-cap0", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		off, _, ok := findFirstCellOfKind(s.Arena.LiveBytes, s.Arena.Top, arena.KindPropTable)
		if !ok {
			t.Fatal("missing KindPropTable")
		}
		binary.LittleEndian.PutUint32(s.Arena.LiveBytes[off+8:off+12], 0)  // count = 0
		binary.LittleEndian.PutUint32(s.Arena.LiveBytes[off+12:off+16], 0) // cap = 0
	}))

	// 3. Mid-cell BaseEnd.
	assertCorrupt("midcell-baseEnd", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		// Find any cell with size > 8 after offset 0 and point BaseEnd to off+8.
		var off uint32
		for off < s.Arena.Top {
			sz := binary.LittleEndian.Uint32(s.Arena.LiveBytes[off+4 : off+8])
			if off > 0 && sz > 8 {
				s.Arena.BaseEnd = off + 8
				return
			}
			off += sz
		}
		t.Fatal("no cell > 8 bytes found")
	}))

	// 4. Invalid KindRoots root slot (pointing mid-cell).
	assertCorrupt("invalid-roots-slot", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		// Root slot 0 is at offset 16 inside KindRoots.
		binary.LittleEndian.PutUint32(s.Arena.LiveBytes[16:20], 64+8)
	}))

	// 5. Invalid KindFuncTemplate protoID in arena.
	assertCorrupt("oob-functemplate-protoid", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		off, _, ok := findFirstCellOfKind(s.Arena.LiveBytes, s.Arena.Top, arena.KindFuncTemplate)
		if !ok {
			t.Fatal("missing KindFuncTemplate")
		}
		binary.LittleEndian.PutUint16(s.Arena.LiveBytes[off+2:off+4], 9999)
	}))

	// 6. CombinatorRef = -1 on reactAll.
	assertCorrupt("reactAll-combref-neg1", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		for i := range s.Promises {
			for j := range s.Promises[i].Reactions {
				if s.Promises[i].Reactions[j].CombinatorRef >= 0 {
					s.Promises[i].Reactions[j].CombinatorRef = -1
					return
				}
			}
		}
		t.Fatal("no combinator reaction found")
	}))

	// 7. SuspendRunning state at StatusIdle.
	assertCorrupt("suspend-running", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		for i := range s.Suspended {
			if s.Suspended[i].Present {
				s.Suspended[i].State = uint8(vm.SuspendRunning)
				return
			}
		}
		t.Fatal("no suspended frame found")
	}))

	// 8. Short Locals slice on active SuspendedFrame.
	assertCorrupt("short-locals", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		for i := range s.Suspended {
			if s.Suspended[i].Present && len(s.Suspended[i].Locals) > 0 {
				s.Suspended[i].Locals = nil
				return
			}
		}
		t.Fatal("no suspended frame with locals found")
	}))

	// 9. OOB TryStack.SP on SuspendedFrame.
	assertCorrupt("oob-trystack-sp", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		for i := range s.Suspended {
			if s.Suspended[i].Present && len(s.Suspended[i].TryStack) > 0 {
				s.Suspended[i].TryStack[0].SP = int32(len(s.Suspended[i].OperandStack) + 10)
				return
			}
		}
		t.Fatal("no suspended frame with tryStack found")
	}))

	// 10. OOB Value ref offset (LastResult, Promise.Result, PendingCalls.Args).
	assertCorrupt("oob-lastresult-ref", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		s.LastResult = value.ObjectRef(0xFFFFFF00)
	}))
	assertCorrupt("oob-promise-result-ref", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		for i := range s.Promises {
			if s.Promises[i].Present {
				s.Promises[i].Result = value.StringRef(0xFFFFFF00)
				return
			}
		}
	}))
	assertCorrupt("oob-pendingcall-arg-ref", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		s.PendingCalls[0].Args[0] = value.ObjectRef(0xFFFFFF00)
	}))

	// 11. P2 enum & target checks: invalid ScriptMode, HostFunc Kind, Combinator TargetPID.
	assertCorrupt("invalid-script-mode", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		s.ScriptMode = 99
	}))
	assertCorrupt("invalid-hostfunc-kind", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		s.HostFuncs[0].Kind = vm.NativeStdlib
	}))
	assertCorrupt("nonpresent-combinator-target", mutateAndResignSnapshot(t, validBlob, func(s *vm.SnapshotState) {
		s.Combinators[0].TargetPID = int32(len(s.Promises))
	}))
}

func TestSnapshot_CallerConfigLimitsRespected(t *testing.T) {
	src := `
		const a = await step("first");
		let total = 0;
		for (let i = 0; i < 500; i++) {
			total += i;
		}
		return JSON.stringify({ a, total });
	`

	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	enc, err := snapshot.Decode(blob)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	// 1. Caller MemoryLimitBytes < state.Arena.Top must be rejected with ErrOutOfMemory.
	smallCfg := testConfig()
	smallCfg.MemoryLimitBytes = enc.State.Arena.Top - 8
	if _, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		Config:   smallCfg,
		BindHost: bindStepHost,
	}); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("Restore(MemoryLimitBytes < Top): got %v, want ErrOutOfMemory", err)
	}

	// 2. Caller MemoryLimitBytes >= state.Arena.Top (and different from snapshot limit) must be respected.
	tightCfg := testConfig()
	tightCfg.MemoryLimitBytes = (enc.State.Arena.Top + 4096) &^ 7
	vTight, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		Config:   tightCfg,
		BindHost: bindStepHost,
	})
	if err != nil {
		t.Fatalf("Restore(tight MemoryLimitBytes): %v", err)
	}
	if gotLim := vTight.Arena().LimitBytes(); gotLim != tightCfg.MemoryLimitBytes {
		t.Fatalf("restored Arena LimitBytes = %d, want %d", gotLim, tightCfg.MemoryLimitBytes)
	}

	// 3. Caller FuelLimit must be respected on resume.
	fuelCfg := testConfig()
	fuelCfg.FuelLimit = enc.State.FuelUsed + 5
	vFuel, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		Config:   fuelCfg,
		BindHost: bindStepHost,
	})
	if err != nil {
		t.Fatalf("Restore(tight FuelLimit): %v", err)
	}
	calls := vFuel.PendingHostCalls()
	res, _ := vFuel.NewString("ok")
	if err := vFuel.ResolveHostCall(calls[0].ID, res); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, _, err = vFuel.Step()
	if st != vm.StatusOutOfFuel || !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("Step with tight FuelLimit: st=%s err=%v, want StatusOutOfFuel/ErrOutOfFuel", st, err)
	}
}
