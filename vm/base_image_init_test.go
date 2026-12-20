package vm

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func TestBuildBaseImageWithInit_ClosuresFrozenProtosAndHostSlots(t *testing.T) {
	var addSlot, secretSlot HostSlotID
	img, err := BuildBaseImageWithInit(libcm.DefaultConfig(), func(v *VM) error {
		var addVal, secretVal value.Value
		var err error
		addSlot, addVal, err = v.NewHostSlot("host.add")
		if err != nil {
			return err
		}
		uAdd := v.PinVal(&addVal)
		defer uAdd()
		secretSlot, secretVal, err = v.NewHostSlot("host.secret")
		if err != nil {
			return err
		}
		uSecret := v.PinVal(&secretVal)
		defer uSecret()
		if err := v.SetGlobal("__hostAdd", addVal); err != nil {
			return err
		}
		if err := v.SetGlobal("__hostSecret", secretVal); err != nil {
			return err
		}
		// Install JS prelude closures + freeze Object.prototype and Array.prototype.
		_, err = v.Eval(`
			const _add = __hostAdd;
			const _secret = __hostSecret;
			delete globalThis.__hostAdd;
			delete globalThis.__hostSecret;
			globalThis.api = Object.freeze({
				compute(x) { return _add(x, 10) + _secret(); },
				double(x) { return x * 2; }
			});
			Object.freeze(Object.prototype);
			Object.freeze(Array.prototype);
		`, compiler.CompileOptions{Mode: compiler.ModeScript})
		return err
	})
	if err != nil {
		t.Fatalf("BuildBaseImageWithInit: %v", err)
	}

	v, err := NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	// 1. Pre-baked JS closure works without touching slots.
	val, err := v.Eval(`api.double(21)`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || val.AsInt32() != 42 {
		t.Fatalf("api.double(21): val=%v err=%v", val, err)
	}

	// 2. Frozen prototypes survive NewFromBase (hasNonExtensible preserved!).
	frozenCheck, err := v.Eval(`
		"use strict";
		let threw = false;
		try { Object.prototype.polluted = 1; } catch (e) { threw = e instanceof TypeError; }
		Object.isFrozen(Object.prototype) && Object.isFrozen(Array.prototype) && threw;
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || !frozenCheck.AsBool() {
		t.Fatalf("expected frozen prototypes on NewFromBase: val=%v err=%v", frozenCheck, err)
	}

	// 3. Calling an unbound slot fails closed with ErrUnboundHostSlot and bypasses try/catch.
	_, err = v.Eval(`
		try { api.compute(5); } catch (e) { "swallowed"; }
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, ErrUnboundHostSlot) {
		t.Fatalf("expected ErrUnboundHostSlot (uncatchable), got %v", err)
	}

	// 4. Bind slots and run with detailed profiling (checks slot name attribution).
	v.SetProfileMode(ProfileDetailed)
	if err := v.BindHostSlot(addSlot, func(v *VM, args []value.Value) (value.Value, error) {
		return value.Int32(args[0].AsInt32() + args[1].AsInt32()), nil
	}); err != nil {
		t.Fatalf("BindHostSlot addSlot: %v", err)
	}
	if err := v.BindHostSlot(secretSlot, func(v *VM, args []value.Value) (value.Value, error) {
		return value.Int32(100), nil
	}); err != nil {
		t.Fatalf("BindHostSlot secretSlot: %v", err)
	}
	res, err := v.Eval(`api.compute(5)`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || res.AsInt32() != 115 {
		t.Fatalf("api.compute(5): val=%v err=%v", res, err)
	}
	snap := v.ProfileSnapshot(10, 10)
	foundAdd, foundSecret := false, false
	for _, hc := range snap.HostCalls {
		if hc.Name == "host.add" && hc.Calls == 1 {
			foundAdd = true
		}
		if hc.Name == "host.secret" && hc.Calls == 1 {
			foundSecret = true
		}
	}
	if !foundAdd || !foundSecret {
		t.Fatalf("expected profiler attribution for host.add and host.secret, got %+v", snap.HostCalls)
	}

	// 5. ResetFromBase clears slots (fail-closed) while preserving closures and frozen protos!
	if err := v.ResetFromBase(img, libcm.DefaultConfig()); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	_, err = v.Eval(`api.compute(5)`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, ErrUnboundHostSlot) {
		t.Fatalf("expected ErrUnboundHostSlot after ResetFromBase, got %v", err)
	}
	// Re-verify frozen prototype still enforced after ResetFromBase.
	frozenAfterReset, err := v.Eval(`
		"use strict";
		let threw = false;
		try { Array.prototype.evil = 1; } catch (e) { threw = e instanceof TypeError; }
		threw && api.double(7) === 14;
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || !frozenAfterReset.AsBool() {
		t.Fatalf("expected frozen protos + closures after ResetFromBase: val=%v err=%v", frozenAfterReset, err)
	}
}

func TestHostSlots_AsyncSlotAndResetFailClosed(t *testing.T) {
	var fetchSlot HostSlotID
	img, err := BuildBaseImageWithInit(libcm.DefaultConfig(), func(v *VM) error {
		var fnVal value.Value
		var err error
		fetchSlot, fnVal, err = v.NewAsyncHostSlot("asyncFetch")
		if err != nil {
			return err
		}
		return v.SetGlobal("asyncFetch", fnVal)
	})
	if err != nil {
		t.Fatalf("BuildBaseImageWithInit: %v", err)
	}

	v, err := NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	// Unbound async slot fails closed.
	_, _, err = v.RunAsync(`return await asyncFetch("k1");`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if !errors.Is(err, ErrUnboundHostSlot) {
		t.Fatalf("expected ErrUnboundHostSlot on unbound async slot, got %v", err)
	}

	// Bind default async PendingHostCall handler (fn == nil).
	if err := v.ResetFromBase(img, libcm.DefaultConfig()); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	if err := v.BindAsyncHostSlot(fetchSlot, nil); err != nil {
		t.Fatalf("BindAsyncHostSlot: %v", err)
	}
	st, _, err := v.RunAsync(`const r = await asyncFetch("k1"); return "got:" + r;`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != StatusIdle {
		t.Fatalf("expected StatusIdle, got status=%v err=%v", st, err)
	}
	calls := v.PendingHostCalls()
	if len(calls) != 1 || calls[0].Name != "asyncFetch" {
		t.Fatalf("unexpected pending calls: %+v", calls)
	}
	sVal, err := v.NewString("payload")
	if err != nil {
		t.Fatalf("NewString: %v", err)
	}
	if err := v.ResolveHostCall(calls[0].ID, sVal); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, res, err := v.Step()
	if err != nil || st != StatusDone || v.ToString(res) != "got:payload" {
		t.Fatalf("Step after resolve: status=%v res=%q err=%v", st, v.ToString(res), err)
	}

	// Reset clears async slot back to unbound.
	if err := v.ResetFromBase(img, libcm.DefaultConfig()); err != nil {
		t.Fatalf("ResetFromBase 2: %v", err)
	}
	_, _, err = v.RunAsync(`return await asyncFetch("k2");`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if !errors.Is(err, ErrUnboundHostSlot) {
		t.Fatalf("expected ErrUnboundHostSlot after reset, got %v", err)
	}
}

func TestBuildBaseImageWithInit_RejectsNonSealableState(t *testing.T) {
	_, err := BuildBaseImageWithInit(libcm.DefaultConfig(), func(v *VM) error {
		if err := v.RegisterAsyncHostFunc("hang"); err != nil {
			return err
		}
		st, _, err := v.RunAsync(`return await hang();`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
		if err != nil {
			return err
		}
		if st != StatusIdle {
			return fmt.Errorf("expected idle, got %v", st)
		}
		return nil
	})
	if err == nil {
		t.Fatal("expected BuildBaseImageWithInit to reject StatusIdle / pending host calls")
	}
}

func TestHostSlots_ConcurrentPooledIsolationRace(t *testing.T) {
	var idSlot HostSlotID
	img, err := BuildBaseImageWithInit(libcm.DefaultConfig(), func(v *VM) error {
		var fnVal value.Value
		var err error
		idSlot, fnVal, err = v.NewHostSlot("getTenant")
		if err != nil {
			return err
		}
		if err := v.SetGlobal("__tenant", fnVal); err != nil {
			return err
		}
		_, err = v.Eval(`
			const _t = __tenant;
			delete globalThis.__tenant;
			globalThis.whoAmI = (iter) => _t() + ":" + iter;
		`, compiler.CompileOptions{Mode: compiler.ModeScript})
		return err
	})
	if err != nil {
		t.Fatalf("BuildBaseImageWithInit: %v", err)
	}

	unit, err := compiler.Compile(`whoAmI(globalThis.__iter)`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	const workers = 8
	const iters = 40
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			cfg := libcm.DefaultConfig()
			v, err := NewFromBase(img, cfg)
			if err != nil {
				errCh <- err
				return
			}
			for i := 0; i < iters; i++ {
				if i > 0 {
					if err := v.ResetFromBase(img, cfg); err != nil {
						errCh <- err
						return
					}
				}
				tenant := fmt.Sprintf("w%d-r%d", workerID, i)
				if err := v.BindHostSlot(idSlot, func(v *VM, _ []value.Value) (value.Value, error) {
					return v.NewString(tenant)
				}); err != nil {
					errCh <- err
					return
				}
				if err := v.SetGlobal("__iter", value.Int32(int32(i))); err != nil {
					errCh <- err
					return
				}
				if err := v.StartCompiled(unit); err != nil {
					errCh <- err
					return
				}
				st, res, err := v.Step()
				if err != nil || st != StatusDone {
					errCh <- fmt.Errorf("worker %d iter %d: status=%v err=%v", workerID, i, st, err)
					return
				}
				want := fmt.Sprintf("%s:%d", tenant, i)
				if got := v.ToString(res); got != want {
					errCh <- fmt.Errorf("cross-run leak: got %q want %q", got, want)
					return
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

func TestBuildBaseImageWithInit_SnapshotCompatibility(t *testing.T) {
	var slot HostSlotID
	img, err := BuildBaseImageWithInit(libcm.DefaultConfig(), func(v *VM) error {
		var fnVal value.Value
		var err error
		slot, fnVal, err = v.NewAsyncHostSlot("pauseStep")
		if err != nil {
			return err
		}
		if err := v.SetGlobal("__pause", fnVal); err != nil {
			return err
		}
		_, err = v.Eval(`globalThis.wrap = (x) => __pause(x);`, compiler.CompileOptions{Mode: compiler.ModeScript})
		return err
	})
	if err != nil {
		t.Fatalf("BuildBaseImageWithInit: %v", err)
	}

	const script = `const v = await wrap("hello"); return "done:" + v;`
	v1, err := NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase v1: %v", err)
	}
	if err := v1.BindAsyncHostSlot(slot, nil); err != nil {
		t.Fatalf("BindAsyncHostSlot: %v", err)
	}
	st, _, err := v1.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != StatusIdle {
		t.Fatalf("RunAsync: status=%v err=%v", st, err)
	}
	snap, err := v1.ExportIdleState()
	if err != nil {
		t.Fatalf("ExportIdleState: %v", err)
	}

	// Restore onto a VM created from the same custom BaseImage.
	v2, err := RestoreFromBase(img, libcm.DefaultConfig(), snap, script, nil)
	if err != nil {
		t.Fatalf("RestoreFromBase: %v", err)
	}
	if err := v2.BindAsyncHostSlot(slot, nil); err != nil {
		t.Fatalf("BindAsyncHostSlot v2: %v", err)
	}
	calls := v2.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	resStr, _ := v2.NewString("world")
	if err := v2.ResolveHostCall(calls[0].ID, resStr); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, res, err := v2.Step()
	if err != nil || st != StatusDone || v2.ToString(res) != "done:world" {
		t.Fatalf("Step restored: status=%v res=%q err=%v", st, v2.ToString(res), err)
	}

	// Restoring onto a standard BaseImage (without the custom prelude/slot) must fail with ErrSnapshotMismatch.
	stdImg, err := BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage std: %v", err)
	}
	if _, err := RestoreFromBase(stdImg, libcm.DefaultConfig(), snap, script, nil); !errors.Is(err, libcm.ErrSnapshotMismatch) {
		t.Fatalf("expected ErrSnapshotMismatch on mismatched BaseImage, got %v", err)
	}
}
