package jsregexp

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mjabbur/libcm"
)

// Without a caller fuel callback, cumulative match work must still be bounded:
// (a+)+$ on a non-matching input enumerates exponentially many partitions while
// the stack-depth and undo caps only bound current depth, staying O(n).
func TestWave4NilFuelCumulativeWorkCap(t *testing.T) {
	prog, err := Compile(`(a+)+$`, "")
	if err != nil {
		t.Fatal(err)
	}
	u16, _ := DecodeWTF8ToUTF16(strings.Repeat("a", 30) + "b")
	start := time.Now()
	_, matched, err := prog.FindIndex(u16, 0, false, nil)
	if !errors.Is(err, ErrBacktrackLimit) {
		t.Fatalf("err = %v, matched = %v; want ErrBacktrackLimit", err, matched)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("match took %v; cumulative work cap not effective", d)
	}
}

// An input that merely shares its first element with the scratch UTF-16 buffer
// must still be charged against the scratch budget; only full coverage of the
// input's backing array by the scratch slice may suppress the charge.
func TestWave4ScratchAliasRequiresFullCoverage(t *testing.T) {
	prog, err := Compile(``, "")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 1024)
	sc := &MatchScratch{U16: buf[:1:1]} // same backing array, tiny capacity
	_, _, err = prog.FindIndexInto(buf, 0, false, sc, nil, 64)
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("err = %v, want ErrOutOfMemory for undercharged aliased input", err)
	}
}
