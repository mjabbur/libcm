package vm

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

// JS-facing snapshot slots must reject internal sentinels and non-canonical
// immediate encodings: they used to be accepted because every non-reference
// value passed validation unconditionally.
func TestWave4RestoreRejectsNonJSLastResult(t *testing.T) {
	cfg := libcm.DefaultConfig()
	const src = `await hold(); return 1;`
	v := remediationVM(t, cfg)
	state := remediationIdle(t, v, src)
	if err := remediationRestoreTarget(t, cfg).RestoreIdleState(state, src, nil); err != nil {
		t.Fatalf("baseline restore: %v", err)
	}
	for _, tc := range []struct {
		name string
		val  value.Value
	}{
		{"hole", value.Hole()},
		{"tdz", value.TDZ()},
		{"nonCanonicalUndefined", value.Value(0xFFF8000100000005)},
		{"nonCanonicalBool", value.Value(0xFFF8000300000007)},
		{"unknownTag7", value.Value(0xFFF8000700000000)},
	} {
		bad := *state
		bad.LastResult = tc.val
		if err := remediationRestoreTarget(t, cfg).RestoreIdleState(&bad, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
			t.Fatalf("%s: expected ErrSnapshotCorrupt, got %v", tc.name, err)
		}
	}
}

// Spread and object-rest over arrays fetch element values across internString,
// which can collect and compact the arena under GC zeal; element values must be
// reloaded after interning or stale offsets are written into the destination.
func TestWave4SpreadAndRestArrayGCZeal(t *testing.T) {
	v := remediationGCVM(t)
	val, err := v.Eval(`
		const arr = [];
		for (let i = 0; i < 64; i++) arr.push("value-" + i);
		const o = { ...arr };
		o["0"] + "|" + o["63"];
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	if !val.IsString() {
		t.Fatalf("spread result = %v, want string", val)
	}
	if got := v.arena.ReadString(val.RefOffset()); got != "value-0|value-63" {
		t.Fatalf("spread result = %q, want %q", got, "value-0|value-63")
	}

	val, err = v.Eval(`
		const arr = [];
		for (let i = 0; i < 64; i++) arr.push("value-" + i);
		const { ...rest } = arr;
		rest["0"] + "|" + rest["63"];
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	if !val.IsString() {
		t.Fatalf("rest result = %v, want string", val)
	}
	if got := v.arena.ReadString(val.RefOffset()); got != "value-0|value-63" {
		t.Fatalf("rest result = %q, want %q", got, "value-0|value-63")
	}
}
