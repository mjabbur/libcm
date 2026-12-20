package snapshot

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/vm"
)

func TestV3SparseDirectoriesAndRestoreByteLimit(t *testing.T) {
	state := &vm.SnapshotState{
		PromiseSlots:   vm.MaxSnapshotPromiseEntries,
		SuspendedSlots: vm.MaxSnapshotSuspendedEntries,
		Promises:       []vm.PromiseSnapshot{{Present: true, ID: vm.MaxSnapshotPromiseEntries - 1}},
		Suspended:      []vm.SuspendedFrameSnapshot{{Present: true, ID: vm.MaxSnapshotSuspendedEntries - 1}},
	}
	data, err := EncodeState(state)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if cap(d.State.Promises) > 4 || cap(d.State.Suspended) > 4 || d.State.PromiseSlotCount() != state.PromiseSlots || d.State.SuspendedSlotCount() != state.SuspendedSlots {
		t.Fatal("absent slots allocated or lost their V3 indices")
	}
	again, err := EncodeState(d.State)
	if err != nil || !bytes.Equal(data, again) {
		t.Fatalf("V3 round trip changed sparse directory bytes: %v", err)
	}
	if _, err := Restore(data, "", RestoreOptions{MaxSnapshotBytes: len(data) - 1}); !errors.Is(err, libcm.ErrSnapshotCorrupt) || !strings.Contains(err.Error(), "MaxSnapshotBytes") {
		t.Fatalf("size cap: %v", err)
	}
}
