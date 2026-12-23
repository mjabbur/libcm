package jsregexp

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
)

func toU16(s string) []uint16 {
	out := make([]uint16, len(s))
	for i := 0; i < len(s); i++ {
		out[i] = uint16(s[i])
	}
	return out
}

func TestStage3_REV07_ASCIIFuelParityWithUTF16(t *testing.T) {
	cases := []struct {
		name     string
		pattern  string
		flags    string
		input    string
		startPos int
		sticky   bool
	}{
		// Pure literal (sticky + non-sticky, early mismatch, partial prefix mismatch, full match, no match, empty)
		{"lit_sticky_mismatch0", "abcdef", "y", "zbcdef", 0, true},
		{"lit_sticky_mismatch3", "abcdef", "y", "abcxef", 0, true},
		{"lit_sticky_match", "abcdef", "y", "abcdef", 0, true},
		{"lit_sticky_long_mismatch", strings.Repeat("a", 40) + "b", "y", strings.Repeat("a", 20) + "x" + strings.Repeat("a", 20), 0, true},
		{"lit_partial_prefix", "aaaab", "", strings.Repeat("a", 30) + "b", 0, false},
		{"lit_partial_prefix_nomatch", "aaaab", "", strings.Repeat("a", 30) + "c", 0, false},
		{"lit_nomatch_long", "xyz", "", strings.Repeat("a", 300), 0, false},
		{"lit_match_late", "needle", "", strings.Repeat("a", 120) + "neex" + strings.Repeat("b", 50) + "needle!", 0, false},
		{"lit_empty", "", "", "abc", 1, false},
		{"lit_oob", "abcd", "", "ab", 0, false},

		// Simple greedy class (end of string, exact maxQ boundary, mismatch, short runs below minQ, sticky)
		{"class_end_of_str", `\s+`, "", "abc   ", 0, false},
		{"class_mismatch_mid", `\s+`, "", "abc   def", 0, false},
		{"class_exact_maxq", `[a-z]{2,4}`, "", "abcdef", 0, false},
		{"class_exact_maxq_end", `[a-z]{2,4}`, "", "abcd", 0, false},
		{"class_short_run_retry", `[a-z]{3,5}`, "", "12ab34abcde56", 0, false},
		{"class_long_run_256", `\s+`, "", strings.Repeat(" ", 256), 0, false},
		{"class_long_run_256_mismatch", `\s+`, "", strings.Repeat(" ", 256) + "x", 0, false},
		{"class_sticky_fail", `\d+`, "y", "abc123", 0, true},
		{"class_sticky_exact", `\d{1,3}`, "y", "12345", 0, true},

		// Simple greedy char (ASCII + non-ASCII cp >= 128)
		{"char_end_of_str", `a+`, "", "bbbaaa", 0, false},
		{"char_maxq_boundary", `a{2,4}`, "", "bbbaaaaaa", 0, false},
		{"char_short_run_retry", `a{3,}`, "", "xaa_a_aaaa", 0, false},
		{"char_nomatch", `z+`, "", strings.Repeat("a", 80), 0, false},
		{"char_nonascii_nonsticky", "\u0100+", "", strings.Repeat("a", 40), 0, false},
		{"char_nonascii_sticky", "\u0100+", "y", strings.Repeat("a", 40), 0, true},

		// Simple greedy dot (dotAll false & true)
		{"dot_end_of_str", `.+`, "", "hello", 0, false},
		{"dot_newline_stop", `.+`, "", "\n\rhello\nworld", 0, false},
		{"dot_maxq_exact", `.{1,5}`, "", "abcdefgh", 0, false},
		{"dotall_end_of_str", `.+`, "s", "a\nb\rc", 0, false},
		{"dotall_maxq_exact", `.{2,4}`, "s", "a\nb\rc\nd", 0, false},
		{"dot_sticky_newline", `.+`, "y", "\nabc", 0, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := Compile(tc.pattern, tc.flags)
			if err != nil {
				t.Fatalf("Compile(%q, %q): %v", tc.pattern, tc.flags, err)
			}
			ascii := []byte(tc.input)
			u16 := toU16(tc.input)

			runOne := func(useASCII bool, limit uint64) (caps []int, matched bool, used uint64, outOfFuel bool) {
				var sc MatchScratch
				consume := func(cost uint64) error {
					if used+cost > limit {
						used += cost
						return libcm.ErrOutOfFuel
					}
					used += cost
					return nil
				}
				var rerr error
				if useASCII {
					caps, matched, rerr = prog.FindIndexASCIIInto(ascii, tc.startPos, tc.sticky, &sc, consume)
				} else {
					caps, matched, rerr = prog.FindIndexInto(u16, tc.startPos, tc.sticky, &sc, consume)
				}
				if rerr != nil {
					if !errors.Is(rerr, libcm.ErrOutOfFuel) {
						t.Fatalf("unexpected error (ascii=%v, limit=%d): %v", useASCII, limit, rerr)
					}
					return nil, false, used, true
				}
				cp := append([]int(nil), caps...)
				return cp, matched, used, false
			}

			wantCaps, wantMatched, totalFuel, oof := runOne(false, 1_000_000)
			if oof {
				t.Fatalf("reference ran out of fuel")
			}
			gotCaps, gotMatched, gotFuel, gotOOF := runOne(true, 1_000_000)
			if gotOOF || gotMatched != wantMatched || gotFuel != totalFuel || len(gotCaps) != len(wantCaps) {
				t.Fatalf("unbounded mismatch: got (matched=%v caps=%v fuel=%d oof=%v), want (matched=%v caps=%v fuel=%d)",
					gotMatched, gotCaps, gotFuel, gotOOF, wantMatched, wantCaps, totalFuel)
			}
			for i := range wantCaps {
				if gotCaps[i] != wantCaps[i] {
					t.Fatalf("caps[%d]=%d, want %d", i, gotCaps[i], wantCaps[i])
				}
			}

			// Differential check across every single fuel limit 1..totalFuel.
			for limit := uint64(1); limit <= totalFuel; limit++ {
				gc, gm, gu, goof := runOne(true, limit)
				wc, wm, wu, woof := runOne(false, limit)
				if goof != woof || gm != wm || gu != wu || len(gc) != len(wc) {
					t.Fatalf("limit=%d: ascii=(matched=%v fuel=%d oof=%v caps=%v) vs u16=(matched=%v fuel=%d oof=%v caps=%v)",
						limit, gm, gu, goof, gc, wm, wu, woof, wc)
				}
			}
		})
	}
}

func TestStage3_REV06_ReplaceAllSimpleGreedyASCIIFuelParity(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		input   string
		repl    string
	}{
		{"spaces_many_short", `\s+`, "  a   b\tc  d  ", "_"},
		{"spaces_no_match", `\s+`, "abcdefghij", "_"},
		{"spaces_empty", `\s+`, "", "_"},
		{"spaces_match_at_end", `\s+`, "abc   ", "!"},
		{"spaces_match_at_start_and_end", `\s+`, "   abc   ", ""},
		{"char_runs", `a+`, "baabaaabaaaab", "XY"},
		{"char_maxq_runs", `a{2,3}`, "a_aa_aaa_aaaa_aaaaa", "-"},
		{"char_nonascii_nomatch", "\u0100+", strings.Repeat("x", 50), "Y"},
		{"long_spans", `\s+`, strings.Repeat("x", 70) + "   " + strings.Repeat("y", 70) + "  " + strings.Repeat("z", 70), "REP"},
	}

	// Reference replace loop matching vm/stdlib_collections.go:3340-3495 (excluding final AllocStringBytes).
	runRef := func(prog *Program, ascii, repl []byte, limit uint64) (string, bool, uint64, bool) {
		u16 := toU16(string(ascii))
		var sc MatchScratch
		var used uint64
		consume := func(cost uint64) error {
			if used+cost > limit {
				used += cost
				return libcm.ErrOutOfFuel
			}
			used += cost
			return nil
		}
		var buf []byte
		curPos := 0
		nextSrcPos := 0
		matchedAny := false
		for {
			if err := consume(1); err != nil {
				return "", false, used, true
			}
			if curPos > len(ascii) {
				break
			}
			caps, matched, err := prog.FindIndexInto(u16, curPos, false, &sc, consume)
			if err != nil {
				if errors.Is(err, libcm.ErrOutOfFuel) {
					return "", false, used, true
				}
				t.Fatalf("ref FindIndexInto err: %v", err)
			}
			if !matched {
				break
			}
			mStart, mEnd := caps[0], caps[1]
			spanLen := mStart - nextSrcPos
			if err := consume(1 + uint64(spanLen+len(repl))/32); err != nil {
				return "", false, used, true
			}
			buf = append(buf, ascii[nextSrcPos:mStart]...)
			buf = append(buf, repl...)
			matchedAny = true
			nextSrcPos = mEnd
			curPos = mEnd
		}
		if !matchedAny {
			return string(ascii), false, used, false
		}
		if nextSrcPos < len(ascii) {
			tail := ascii[nextSrcPos:]
			if err := consume(1 + uint64(len(tail))/32); err != nil {
				return "", false, used, true
			}
			buf = append(buf, tail...)
		}
		return string(buf), true, used, false
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := Compile(tc.pattern, "g")
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			ascii := []byte(tc.input)
			repl := []byte(tc.repl)

			wantOut, wantMatched, totalFuel, oof := runRef(prog, ascii, repl, 1_000_000)
			if oof {
				t.Fatalf("ref ran out of fuel")
			}

			runFast := func(limit uint64) (string, bool, uint64, bool) {
				var used uint64
				consume := func(cost uint64) error {
					if used+cost > limit {
						used += cost
						return libcm.ErrOutOfFuel
					}
					used += cost
					return nil
				}
				out, matched, ok, rerr := prog.ReplaceAllSimpleGreedyASCII(ascii, repl, nil, 1<<20, consume)
				if !ok {
					t.Fatalf("expected ReplaceAllSimpleGreedyASCII ok=true for %q", tc.pattern)
				}
				if rerr != nil {
					if errors.Is(rerr, libcm.ErrOutOfFuel) {
						return "", false, used, true
					}
					t.Fatalf("fast err: %v", rerr)
				}
				if !matched {
					return string(ascii), false, used, false
				}
				return string(out), true, used, false
			}

			gotOut, gotMatched, gotFuel, gotOOF := runFast(1_000_000)
			if gotOOF || gotMatched != wantMatched || gotOut != wantOut || gotFuel != totalFuel {
				t.Fatalf("unbounded mismatch: got (out=%q matched=%v fuel=%d oof=%v), want (out=%q matched=%v fuel=%d)",
					gotOut, gotMatched, gotFuel, gotOOF, wantOut, wantMatched, totalFuel)
			}

			for limit := uint64(1); limit <= totalFuel; limit++ {
				go2, gm2, gu2, goof2 := runFast(limit)
				wo2, wm2, wu2, woof2 := runRef(prog, ascii, repl, limit)
				if goof2 != woof2 || gm2 != wm2 || gu2 != wu2 || go2 != wo2 {
					t.Fatalf("limit=%d: fast=(out=%q matched=%v fuel=%d oof=%v) vs ref=(out=%q matched=%v fuel=%d oof=%v)",
						limit, go2, gm2, gu2, goof2, wo2, wm2, wu2, woof2)
				}
			}
		})
	}
}

func TestStage3_REV12_ApproxBytesIncludesPureLiteralBytes(t *testing.T) {
	pShort, err := Compile("a", "")
	if err != nil {
		t.Fatalf("Compile short: %v", err)
	}
	pLong, err := Compile(strings.Repeat("a", 2048), "")
	if err != nil {
		t.Fatalf("Compile long: %v", err)
	}
	if len(pLong.pureLiteralBytes) != 2048 {
		t.Fatalf("expected pureLiteralBytes len=2048, got %d", len(pLong.pureLiteralBytes))
	}
	// Verify ApproxBytes grew by at least the pureLiteral + pureLiteralBytes sizes.
	diff := pLong.ApproxBytes() - pShort.ApproxBytes()
	minExpected := (2048 - 1) * (4 + 1) // 4 bytes/rune + 1 byte/pureLiteralByte
	if diff < minExpected {
		t.Fatalf("ApproxBytes diff=%d < minExpected=%d (pureLiteralBytes not accounted)", diff, minExpected)
	}
}
