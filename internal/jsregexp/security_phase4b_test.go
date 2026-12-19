package jsregexp

import (
	"errors"
	"strings"
	"testing"
)

func TestPhase4B_SEC30_CapsLoopsResetMeteredAndFast(t *testing.T) {
	// Pattern with many capture groups failing on every position of input.
	var sb strings.Builder
	for i := 0; i < 150; i++ {
		sb.WriteString("(a)?")
	}
	sb.WriteString("Z")
	prog, err := Compile(sb.String(), "")
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	u16, _ := DecodeWTF8ToUTF16(strings.Repeat("b", 500) + "Z")

	// Verify correctness (matches at the end with all optional captures unmatched).
	caps, ok, err := prog.FindIndex(u16, 0, false, nil)
	if err != nil || !ok || caps[0] != 500 || caps[1] != 501 {
		t.Fatalf("unexpected match result: ok=%v caps=%v err=%v", ok, caps[:4], err)
	}
	for g := 1; g <= prog.NumCaptures; g++ {
		if caps[2*g] != -1 || caps[2*g+1] != -1 {
			t.Fatalf("stale capture %d: [%d, %d]", g, caps[2*g], caps[2*g+1])
		}
	}

	// Verify fuel exhaustion triggers cleanly on a tight budget for a pattern that
	// enters a loop clearing many capture groups per iteration.
	var sb2 strings.Builder
	sb2.WriteString("(?:")
	for i := 0; i < 120; i++ {
		sb2.WriteString("(a)?")
	}
	sb2.WriteString("b)+Z")
	prog2, err := Compile(sb2.String(), "")
	if err != nil {
		t.Fatalf("Compile loop: %v", err)
	}
	u16Loop, _ := DecodeWTF8ToUTF16(strings.Repeat("b", 200))
	var used uint64
	_, _, err = prog2.FindIndex(u16Loop, 0, false, func(cost uint64) error {
		used += cost
		if used > 500 {
			return ErrOutOfFuel
		}
		return nil
	})
	if !errors.Is(err, ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on capture-clearing loop, got err=%v used=%d", err, used)
	}
}

func TestPhase4B_SEC44_DeterministicGreedyLoopsAndBacktrackLimit(t *testing.T) {
	// 1. Deterministic non-capturing sequence repeat must run in O(1) backtrack stack.
	progSeq, err := Compile(`(?:,x)*`, "")
	if err != nil {
		t.Fatalf("Compile seq: %v", err)
	}
	longInput := strings.Repeat(",x", 25_000)
	u16, _ := DecodeWTF8ToUTF16(longInput)
	caps, ok, err := progSeq.FindIndex(u16, 0, false, nil)
	if err != nil || !ok || caps[0] != 0 || caps[1] != len(u16) {
		t.Fatalf("(?:,x)* on 25000 reps failed: ok=%v caps=%v err=%v", ok, caps, err)
	}

	// 2. Backtracking after greedy seq repeat must step back accurately.
	progBT, err := Compile(`^(?:,x)*,x,x$`, "")
	if err != nil {
		t.Fatalf("Compile seq backtrack: %v", err)
	}
	caps, ok, err = progBT.FindIndex(u16, 0, false, nil)
	if err != nil || !ok || caps[0] != 0 || caps[1] != len(u16) {
		t.Fatalf("^(?:,x)*,x,x$ failed: ok=%v caps=%v err=%v", ok, caps, err)
	}

	// 3. Unicode-mode astral sequence repeat + backtrack.
	progUni, err := Compile(`^(?:😀x)*😀x$`, "u")
	if err != nil {
		t.Fatalf("Compile unicode seq: %v", err)
	}
	uniInput := strings.Repeat("😀x", 2000)
	u16Uni, _ := DecodeWTF8ToUTF16(uniInput)
	caps, ok, err = progUni.FindIndex(u16Uni, 0, false, nil)
	if err != nil || !ok || caps[0] != 0 || caps[1] != len(u16Uni) {
		t.Fatalf("unicode seq backtrack failed: ok=%v caps=%v err=%v", ok, caps, err)
	}

	// 4. Lazy sequence repeat must also work in O(1) backtrack stack.
	progLazy, err := Compile(`^(?:,x)*?,x,x$`, "")
	if err != nil {
		t.Fatalf("Compile lazy seq: %v", err)
	}
	smallU16, _ := DecodeWTF8ToUTF16(strings.Repeat(",x", 500))
	caps, ok, err = progLazy.FindIndex(smallU16, 0, false, nil)
	if err != nil || !ok || caps[0] != 0 || caps[1] != len(smallU16) {
		t.Fatalf("lazy seq repeat failed: ok=%v caps=%v err=%v", ok, caps, err)
	}

	// 5. Capturing loop exceeding maxBacktrackFrames must return ErrBacktrackLimit
	// (distinct from ErrOutOfFuel and never silent non-match).
	progCap, err := Compile(`(,x)*`, "")
	if err != nil {
		t.Fatalf("Compile cap loop: %v", err)
	}
	_, ok, err = progCap.FindIndex(u16, 0, false, nil)
	if !errors.Is(err, ErrBacktrackLimit) || errors.Is(err, ErrOutOfFuel) || ok {
		t.Fatalf("expected ErrBacktrackLimit (not ErrOutOfFuel), got ok=%v err=%v", ok, err)
	}
}

func TestPhase4B_SEC47_FindIndexFuelFlush(t *testing.T) {
	cases := []struct {
		name     string
		pattern  string
		flags    string
		input    string
		startPos int
		sticky   bool
	}{
		{"short_match", `a`, "", "a", 0, false},
		{"short_nomatch", `z`, "", "a", 0, false},
		{"anchored_early_exit", `^a`, "", "ba", 1, false},
		{"class_short_match", `\w`, "", "x", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := Compile(tc.pattern, tc.flags)
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			u16, _ := DecodeWTF8ToUTF16(tc.input)
			var ticks uint64
			_, _, err = prog.FindIndex(u16, tc.startPos, tc.sticky, func(n uint64) error {
				ticks += n
				return nil
			})
			if err != nil {
				t.Fatalf("FindIndex unexpected err: %v", err)
			}
			if ticks == 0 {
				t.Fatalf("FindIndex leaked uncharged fuel (ticks=0)")
			}

			// Tight budget of 0 must fail on the flushed remainder.
			_, _, err = prog.FindIndex(u16, tc.startPos, tc.sticky, func(n uint64) error {
				return ErrOutOfFuel
			})
			if !errors.Is(err, ErrOutOfFuel) {
				t.Fatalf("expected ErrOutOfFuel when fuel callback denies flush, got %v", err)
			}
		})
	}
}
