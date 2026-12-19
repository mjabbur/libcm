package arena

import (
	"testing"

	"github.com/mjabbur/libcm/value"
)

func TestArenaPeakBytesLifecycle(t *testing.T) {
	a, err := New(256 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got, want := a.PeakBytes(), a.UsedBytes(); got != want {
		t.Fatalf("initial PeakBytes=%d want %d", got, want)
	}

	// Allocate live root object + garbage strings so top rises, then collect GC.
	objOff, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	a.SetRoot(RootGlobalObject, objOff)

	for i := 0; i < 64; i++ {
		if _, err := a.AllocString("temporary-garbage-payload-for-peak-tracking-0123456789abcdef"); err != nil {
			t.Fatalf("AllocString %d: %v", i, err)
		}
	}
	preGCTop := a.UsedBytes()
	if got := a.PeakBytes(); got != preGCTop {
		t.Fatalf("pre-GC PeakBytes=%d want %d", got, preGCTop)
	}

	a.Collect(nil, nil)
	postGCTop := a.UsedBytes()
	if postGCTop >= preGCTop {
		t.Fatalf("expected GC to shrink arena: pre=%d post=%d", preGCTop, postGCTop)
	}
	if got := a.PeakBytes(); got != preGCTop {
		t.Fatalf("post-GC PeakBytes=%d want pre-GC high-water %d", got, preGCTop)
	}

	// Allocate even more garbage to surpass the prior peak.
	for i := 0; i < 128; i++ {
		if _, err := a.AllocString("second-wave-larger-garbage-payload-0123456789abcdef0123456789abcdef"); err != nil {
			t.Fatalf("AllocString wave 2 %d: %v", i, err)
		}
	}
	wave2Top := a.UsedBytes()
	if wave2Top <= preGCTop {
		t.Fatalf("expected wave 2 top %d > wave 1 peak %d", wave2Top, preGCTop)
	}
	a.Collect(nil, nil)
	if got := a.PeakBytes(); got != wave2Top {
		t.Fatalf("post-wave2 PeakBytes=%d want %d", got, wave2Top)
	}

	// SealBaseImage resets peak to sealed top.
	a.SealBaseImage()
	sealedTop := a.UsedBytes()
	if got := a.PeakBytes(); got != sealedTop {
		t.Fatalf("post-SealBaseImage PeakBytes=%d want %d", got, sealedTop)
	}

	// Clone starts with peak == top; ResetFromBase resets peak back to base top.
	cloned := a.Clone()
	if got := cloned.PeakBytes(); got != sealedTop {
		t.Fatalf("cloned PeakBytes=%d want %d", got, sealedTop)
	}
	for i := 0; i < 32; i++ {
		sOff, err := cloned.AllocString("clone-alloc-payload-0123456789abcdef")
		if err != nil {
			t.Fatalf("clone AllocString: %v", err)
		}
		_ = value.StringRef(sOff)
	}
	clonePeak := cloned.UsedBytes()
	cloned.Collect(nil, nil)
	if got := cloned.PeakBytes(); got != clonePeak {
		t.Fatalf("cloned post-GC PeakBytes=%d want %d", got, clonePeak)
	}

	if err := cloned.ResetFromBase(a, a.LimitBytes()); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	if got := cloned.PeakBytes(); got != sealedTop {
		t.Fatalf("post-ResetFromBase PeakBytes=%d want %d", got, sealedTop)
	}

	// RestoreSnapshot resets peak to snapshot top.
	snap := cloned.ExportSnapshot()
	restored, err := RestoreSnapshot(snap)
	if err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}
	if got := restored.PeakBytes(); got != snap.Top {
		t.Fatalf("restored PeakBytes=%d want %d", got, snap.Top)
	}
}
