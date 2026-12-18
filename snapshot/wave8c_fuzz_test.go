package snapshot_test

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/vm"
)

const fuzzSnapshotScript = `
	function* gen(x) {
		const y = yield x + 1;
		return y * 2;
	}
	async function* agen() {
		const a = await step("ag");
		yield a;
	}
	const g = gen(10);
	const first = g.next();
	const ag = agen();
	const [r1, r2] = await Promise.all([step(first.value), ag.next()]);
	return JSON.stringify({ r1, r2 });
`

func buildSeedSnapshot(t testing.TB) []byte {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, _, err := v.RunAsync(fuzzSnapshotScript, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%v err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return blob
}

func FuzzSnapshotDecodeAndRestore(f *testing.F) {
	seed := buildSeedSnapshot(f)
	f.Add(seed)
	if len(seed) > 64 {
		f.Add(seed[:len(seed)/2])
		f.Add(seed[:16])
		flipped := append([]byte(nil), seed...)
		flipped[len(flipped)/2] ^= 0x5A
		f.Add(flipped)
	}
	f.Add([]byte{})
	f.Add([]byte("LCMSNAP\x01"))
	badVer := append([]byte(nil), seed...)
	binary.LittleEndian.PutUint32(badVer[8:12], snapshot.FormatVersion+1)
	f.Add(badVer)

	// Crafted header with valid SHA-256 checksum and oversized slice count.
	crafted := make([]byte, 16+256+32)
	copy(crafted[0:8], "LCMSNAP\x01")
	binary.LittleEndian.PutUint32(crafted[8:12], snapshot.FormatVersion)
	binary.LittleEndian.PutUint32(crafted[12:16], 256)
	for i := 16; i < 16+256; i++ {
		crafted[i] = 0xFF
	}
	crafted[16+77] = 0
	sum := sha256.Sum256(crafted[:16+256])
	copy(crafted[16+256:], sum[:])
	f.Add(crafted)

	f.Fuzz(func(t *testing.T, data []byte) {
		// 1. Decode must never panic on arbitrary/corrupt/truncated inputs.
		enc, err := snapshot.Decode(data)
		if err != nil {
			if !errors.Is(err, libcm.ErrSnapshotCorrupt) && !errors.Is(err, libcm.ErrSnapshotVersion) {
				t.Fatalf("unexpected Decode error class: %v", err)
			}
		} else if enc == nil || enc.State == nil {
			t.Fatalf("Decode returned nil EncodedSnapshot/State without error")
		}

		// 2. Restore with default config must never panic and must fail closed on corrupt inputs.
		v, err := snapshot.Restore(data, fuzzSnapshotScript, snapshot.RestoreOptions{
			BindHost: bindStepHost,
		})
		if err != nil {
			if !errors.Is(err, libcm.ErrSnapshotCorrupt) &&
				!errors.Is(err, libcm.ErrSnapshotVersion) &&
				!errors.Is(err, libcm.ErrSnapshotMismatch) &&
				!errors.Is(err, libcm.ErrOutOfMemory) {
				t.Fatalf("unexpected Restore error class: %v", err)
			}
			return
		}
		if v.Status() != vm.StatusIdle {
			t.Fatalf("Restored VM status = %s, want StatusIdle", v.Status())
		}
		v.CollectGC()

		// 3. Also exercise tight MemoryLimitBytes restore path (falls back from BaseImage when < ArenaBytes).
		tightCfg := libcm.DefaultConfig()
		tightCfg.MemoryLimitBytes = 64 * 1024
		_, err = snapshot.Restore(data, fuzzSnapshotScript, snapshot.RestoreOptions{
			Config:   tightCfg,
			BindHost: bindStepHost,
		})
		if err != nil &&
			!errors.Is(err, libcm.ErrSnapshotCorrupt) &&
			!errors.Is(err, libcm.ErrSnapshotVersion) &&
			!errors.Is(err, libcm.ErrSnapshotMismatch) &&
			!errors.Is(err, libcm.ErrOutOfMemory) {
			t.Fatalf("unexpected tight-limit Restore error class: %v", err)
		}
	})
}
