package snapshot

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/vm"
)

func TestSecPerfRemediationDecodeDirectoryCounts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state func() *vm.SnapshotState
	}{
		{"absentPromises", func() *vm.SnapshotState {
			return &vm.SnapshotState{Promises: make([]vm.PromiseSnapshot, vm.MaxSnapshotPromiseEntries+1)}
		}},
		{"presentPromises", func() *vm.SnapshotState {
			entries := make([]vm.PromiseSnapshot, vm.MaxSnapshotPromiseEntries+1)
			for i := range entries {
				entries[i].Present = true
			}
			return &vm.SnapshotState{Promises: entries}
		}},
		{"absentFrames", func() *vm.SnapshotState {
			return &vm.SnapshotState{Suspended: make([]vm.SuspendedFrameSnapshot, vm.MaxSnapshotSuspendedEntries+1)}
		}},
		{"presentFrames", func() *vm.SnapshotState {
			entries := make([]vm.SuspendedFrameSnapshot, vm.MaxSnapshotSuspendedEntries+1)
			for i := range entries {
				entries[i].Present = true
			}
			return &vm.SnapshotState{Suspended: entries}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, err := EncodeState(tc.state())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Decode(blob); !errors.Is(err, libcm.ErrSnapshotCorrupt) || !strings.Contains(err.Error(), "directory count") {
				t.Fatalf("expected the pre-allocation directory count check, got %v", err)
			}
		})
	}
}

func TestSecPerfRemediationDecodeTruncatedDirectoryRecords(t *testing.T) {
	empty, err := EncodeState(&vm.SnapshotState{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		state      vm.SnapshotState
		tailCounts int
	}{
		{"promise", vm.SnapshotState{Promises: []vm.PromiseSnapshot{{Present: true}}}, 2},
		{"frame", vm.SnapshotState{Suspended: []vm.SuspendedFrameSnapshot{{Present: true}}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, err := EncodeState(&tc.state)
			if err != nil {
				t.Fatal(err)
			}
			// Keep the presence flag, drop the rest of the record and the
			// later sections, then rebuild the regular envelope.
			end := len(empty) - checksumSize - 4*tc.tailCounts + 1
			binary.LittleEndian.PutUint32(blob[12:16], uint32(end-headerSize))
			sum := sha256.Sum256(blob[:end])
			blob = append(blob[:end], sum[:]...)
			if _, err := Decode(blob); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
				t.Fatalf("truncated %s: %v", tc.name, err)
			}
		})
	}
}

func TestSecPerfRemediationV3HostCallCounter(t *testing.T) {
	st := &vm.SnapshotState{NextHostCallID: 24, PendingCalls: []vm.PendingHostCallSnapshot{{ID: 23}}}
	data, err := EncodeState(st)
	if err != nil {
		t.Fatal(err)
	}
	const counterOffset = headerSize + 32 + 32 + 1 + 4 + 4 + 8 + 8 + 4
	if got := binary.LittleEndian.Uint32(data[counterOffset:]); got != 23 {
		t.Fatalf("V3 wire counter is the last issued ID: got %d", got)
	}
	decoded, err := Decode(data)
	if err != nil || decoded.State.NextHostCallID != st.NextHostCallID {
		t.Fatalf("counter round trip: %v, %v", decoded, err)
	}
}
