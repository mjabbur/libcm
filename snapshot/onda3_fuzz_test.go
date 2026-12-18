package snapshot_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

var (
	onda3SnapBaseOnce sync.Once
	onda3SnapBaseImg  *vm.BaseImage
	onda3SnapBaseErr  error
)

func getOnda3SnapBaseImage() (*vm.BaseImage, error) {
	onda3SnapBaseOnce.Do(func() {
		cfg := libcm.DefaultConfig()
		cfg.FuelLimit = 50_000_000
		onda3SnapBaseImg, onda3SnapBaseErr = vm.BuildBaseImage(cfg)
	})
	return onda3SnapBaseImg, onda3SnapBaseErr
}

// TestOnda3_ArrayProtoIndexDirtySurvivesSnapshot verifies that polluting Array.prototype
// at an array index before suspending preserves sparse-array JSON.stringify semantics
// across snapshot Encode -> Restore -> Resume.
func TestOnda3_ArrayProtoIndexDirtySurvivesSnapshot(t *testing.T) {
	script := `
		Array.prototype[0] = "from-proto";
		const tag = await step("pause");
		return JSON.stringify([, tag]);
	`
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatalf("bindStepHost: %v", err)
	}
	st, _, err := v.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%v err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	restored, err := snapshot.Restore(blob, script, snapshot.RestoreOptions{
		BindHost: bindStepHost,
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored.CollectGC()
	calls := restored.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("pending calls = %d, want 1", len(calls))
	}
	sVal, err := restored.NewString("ok")
	if err != nil {
		t.Fatalf("NewString: %v", err)
	}
	if err := restored.ResolveHostCall(calls[0].ID, sVal); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, val, err := restored.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step: st=%v err=%v", st, err)
	}
	if got := restored.ToString(val); got != `["from-proto","ok"]` {
		t.Fatalf("got %q, want %q", got, `["from-proto","ok"]`)
	}
}

const fuzzCoroutineScript = `
	function churn(tag, n) {
		let acc = { tag };
		for (let i = 0; i < n; i++) {
			acc = { prev: acc.tag, i, s: tag + "-" + i };
		}
		return acc.s;
	}
	function* syncGen(seed) {
		const a = yield { seed, c: churn("sg", 6) };
		const b = yield a + 10;
		return b + 1;
	}
	async function* asyncGen(seed) {
		const x = await step("ag1:" + seed);
		yield { x, s: churn("ag", 6) };
		const y = await step("ag2:" + seed);
		return { y, done: true };
	}
	async function worker(id) {
		const g = syncGen(id);
		const first = g.next();
		const r1 = await step("w1:" + id + ":" + first.value.c);
		const second = g.next(id + 5);
		const r2 = await step("w2:" + id + ":" + second.value);
		return { r1, r2, gDone: g.next(100).value };
	}
	const ag = asyncGen(7);
	const [wA, wB, ag1] = await Promise.all([worker(1), worker(2), ag.next()]);
	const ag2 = await ag.next();
	return JSON.stringify({ wA, wB, ag1, ag2 });
`

func FuzzCoroutineSnapshotRoundTrip(f *testing.F) {
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8}, uint8(0))
	f.Add([]byte{0xFF, 0x00, 0x7F, 0x11, 0x22}, uint8(1))
	f.Add([]byte{}, uint8(2))

	f.Fuzz(func(t *testing.T, data []byte, memMode uint8) {
		img, err := getOnda3SnapBaseImage()
		if err != nil {
			t.Fatalf("BuildBaseImage: %v", err)
		}
		cfg := libcm.DefaultConfig()
		if memMode%2 == 0 {
			cfg.MemoryLimitBytes = 320 * 1024
		} else {
			cfg.MemoryLimitBytes = 512 * 1024
		}
		cfg.FuelLimit = 500_000

		v, err := vm.NewFromBase(img, cfg)
		if err != nil {
			t.Fatalf("NewFromBase: %v", err)
		}
		if err := bindStepHost(v); err != nil {
			t.Fatalf("bindStepHost: %v", err)
		}

		st, val, err := v.RunAsync(fuzzCoroutineScript, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
		if err != nil {
			if errors.Is(err, libcm.ErrOutOfMemory) || errors.Is(err, libcm.ErrOutOfFuel) {
				return
			}
			t.Fatalf("RunAsync: %v", err)
		}

		for hop := 0; st == vm.StatusIdle && hop < 12; hop++ {
			// Force GC before encoding.
			v.CollectGC()

			blob, err := snapshot.Encode(v)
			if err != nil {
				t.Fatalf("hop %d Encode: %v", hop, err)
			}
			enc, err := snapshot.Decode(blob)
			if err != nil {
				t.Fatalf("hop %d Decode: %v", hop, err)
			}
			if enc == nil || enc.State == nil {
				t.Fatalf("hop %d Decode returned nil state", hop)
			}

			restored, err := snapshot.Restore(blob, fuzzCoroutineScript, snapshot.RestoreOptions{
				Config:    cfg,
				BaseImage: img,
				BindHost:  bindStepHost,
			})
			if err != nil {
				if errors.Is(err, libcm.ErrOutOfMemory) {
					return
				}
				t.Fatalf("hop %d Restore: %v", hop, err)
			}
			// Force GC immediately after Restore (before resolving any host calls).
			restored.CollectGC()

			calls := restored.PendingHostCalls()
			if len(calls) == 0 {
				t.Fatalf("hop %d StatusIdle with 0 pending host calls", hop)
			}
			for idx, c := range calls {
				var b byte
				if len(data) > 0 {
					b = data[(hop+idx)%len(data)]
				}
				var resVal value.Value
				if b%3 == 0 {
					resVal = value.Int32(int32(b))
				} else {
					resVal, err = restored.NewString(fmt.Sprintf("ok-%d-%d", hop, b))
					if err != nil {
						if errors.Is(err, libcm.ErrOutOfMemory) || errors.Is(err, libcm.ErrOutOfFuel) {
							return
						}
						t.Fatalf("hop %d NewString: %v", hop, err)
					}
				}
				if err := restored.ResolveHostCall(c.ID, resVal); err != nil {
					t.Fatalf("hop %d ResolveHostCall: %v", hop, err)
				}
				// Force GC between host call resolutions while microtasks are queued!
				if (b & 1) == 1 {
					restored.CollectGC()
				}
			}

			st, val, err = restored.Step()
			if err != nil {
				if errors.Is(err, libcm.ErrOutOfMemory) || errors.Is(err, libcm.ErrOutOfFuel) {
					return
				}
				t.Fatalf("hop %d Step: %v", hop, err)
			}
			v = restored
		}

		if st != vm.StatusDone {
			t.Fatalf("ended with status %s, want StatusDone", st)
		}
		if !val.IsString() {
			t.Fatalf("final value = %v, want string", val)
		}
	})
}
