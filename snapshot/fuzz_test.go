package snapshot_test

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

const (
	fuzzNormalScript = `
		const items = [1, 2, 3];
		const base = items.reduce((a, b) => a + b, 0);
		return base + (await hostPause("normal"));
	`
	fuzzSuspendedScript = `
		function* seq(n) {
			const x = yield n + 1;
			return x * 3;
		}
		const g = seq(5);
		const first = g.next();
		let acc = first.value;
		try {
			acc = acc + (await hostPause("p1"));
		} catch (e) {
			acc = -1;
		}
		return acc + g.next(acc).value;
	`
)

func buildFuzzSeed(t testing.TB, script string, mode compiler.CompileMode, bindHost bool) []byte {
	t.Helper()
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 512 * 1024
	cfg.FuelLimit = 100_000
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if bindHost {
		if err := v.RegisterAsyncHostFunc("hostPause"); err != nil {
			t.Fatalf("RegisterAsyncHostFunc: %v", err)
		}
	}
	st, _, err := v.RunAsync(script, compiler.CompileOptions{Mode: mode})
	if err != nil || (st != vm.StatusIdle && st != vm.StatusDone) {
		t.Fatalf("RunAsync: st=%v err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return blob
}

func rechecksumSnapshot(raw []byte) []byte {
	if len(raw) < 48 {
		return raw
	}
	cp := append([]byte(nil), raw...)
	bodyEnd := len(cp) - 32
	binary.LittleEndian.PutUint32(cp[12:16], uint32(bodyEnd-16))
	sum := sha256.Sum256(cp[:bodyEnd])
	copy(cp[bodyEnd:], sum[:])
	return cp
}

func FuzzSnapshotRestore(f *testing.F) {
	normalSeed := buildFuzzSeed(f, fuzzNormalScript, compiler.ModeAsyncFunction, true)
	suspSeed := buildFuzzSeed(f, fuzzSuspendedScript, compiler.ModeAsyncFunction, true)

	f.Add(normalSeed)
	f.Add(suspSeed)
	f.Add([]byte{})
	f.Add([]byte("LCMSNAP\x01"))
	if len(suspSeed) > 96 {
		f.Add(suspSeed[:len(suspSeed)/2])
		// Valid checksum with mutated arena payload to exercise deep validators.
		mut1 := append([]byte(nil), suspSeed...)
		mut1[len(mut1)/3] ^= 0xFF
		f.Add(rechecksumSnapshot(mut1))

		mut2 := append([]byte(nil), suspSeed...)
		mut2[len(mut2)-64] ^= 0x55
		f.Add(rechecksumSnapshot(mut2))
	}

	boundedCfg := libcm.DefaultConfig()
	boundedCfg.MemoryLimitBytes = 512 * 1024
	boundedCfg.FuelLimit = 100_000
	boundedCfg.DisablePanicRecovery = true

	bindPause := func(v *vm.VM) error {
		return v.RegisterAsyncHostFunc("hostPause")
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		checkRestore := func(blob []byte, script string, bind func(*vm.VM) error) {
			v, err := snapshot.Restore(blob, script, snapshot.RestoreOptions{
				Config:   boundedCfg,
				BindHost: bind,
			})
			if err != nil {
				if errors.Is(err, libcm.ErrInternalPanic) {
					t.Fatalf("FuzzSnapshotRestore caught masked internal panic: %v", err)
				}
				if !errors.Is(err, libcm.ErrSnapshotCorrupt) &&
					!errors.Is(err, libcm.ErrSnapshotVersion) &&
					!errors.Is(err, libcm.ErrSnapshotMismatch) &&
					!errors.Is(err, libcm.ErrOutOfMemory) {
					t.Fatalf("unexpected Restore error: %v", err)
				}
				return
			}
			if v.Arena().LimitBytes() > boundedCfg.MemoryLimitBytes {
				t.Fatalf("restored Arena.LimitBytes %d > %d", v.Arena().LimitBytes(), boundedCfg.MemoryLimitBytes)
			}
			if v.FuelLimit() > boundedCfg.FuelLimit {
				t.Fatalf("restored FuelLimit %d > %d", v.FuelLimit(), boundedCfg.FuelLimit)
			}
			if v.FuelUsed() > v.FuelLimit() {
				t.Fatalf("restored FuelUsed %d > FuelLimit %d", v.FuelUsed(), v.FuelLimit())
			}
			v.CollectGC()
			for _, call := range v.PendingHostCalls() {
				_ = v.ResolveHostCall(call.ID, value.Int32(1))
			}
			_, _, stepErr := v.Step()
			if errors.Is(stepErr, libcm.ErrInternalPanic) {
				t.Fatalf("FuzzSnapshotRestore Step caught masked internal panic: %v", stepErr)
			}
		}

		checkRestore(data, fuzzSuspendedScript, bindPause)
		checkRestore(data, fuzzNormalScript, bindPause)

		// Also re-checksum mutated blobs so fuzzing punches through the unkeyed SHA-256
		// directly into arena and VM structural validators.
		if len(data) >= 48 && string(data[:8]) == "LCMSNAP\x01" {
			rechk := rechecksumSnapshot(data)
			checkRestore(rechk, fuzzSuspendedScript, bindPause)
			checkRestore(rechk, fuzzNormalScript, bindPause)
		}
	})
}
