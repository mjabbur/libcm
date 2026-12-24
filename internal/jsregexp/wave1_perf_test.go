package jsregexp

import (
	"slices"
	"strings"
	"testing"
)

func TestWave1StartFilterClassification(t *testing.T) {
	enabled := []struct {
		pattern string
		flags   string
	}{
		{`a`, ``},
		{`[a-z]+`, `g`},
		{`\s+`, `g`},
		{`\d+`, `g`},
		{`(\d{4})-(\d{2})`, ``},
		{`.+`, ``},
		{`k`, `ui`},
		{`[a-z]`, `ui`},
	}
	for _, tc := range enabled {
		p, err := Compile(tc.pattern, tc.flags)
		if err != nil {
			t.Fatalf("Compile(%q, %q): %v", tc.pattern, tc.flags, err)
		}
		if !p.startFilter.enabled {
			t.Errorf("expected startFilter.enabled for /%s/%s", tc.pattern, tc.flags)
		}
	}

	disabled := []struct {
		pattern string
		flags   string
	}{
		{``, ``},
		{`a|b`, ``},
		{`a*`, ``},
		{`a?`, ``},
		{`(?=a)a`, ``},
		{`^a`, ``},
		{`^a`, `m`},
		{`\ba`, ``},
		{`.+`, `s`},
		{`[\s\S]+`, ``},
	}
	for _, tc := range disabled {
		p, err := Compile(tc.pattern, tc.flags)
		if err != nil {
			t.Fatalf("Compile(%q, %q): %v", tc.pattern, tc.flags, err)
		}
		if p.startFilter.enabled {
			t.Errorf("expected startFilter.enabled == false for /%s/%s", tc.pattern, tc.flags)
		}
	}
}

func TestWave1SimpleGreedyRunClassification(t *testing.T) {
	yes := []struct {
		pattern string
		flags   string
	}{
		{`\s+`, `g`},
		{`\d+`, `g`},
		{`[a-z]+`, ``},
		{`a{2,5}`, ``},
		{`[^\s]+`, `u`},
		{`(?:\w)+`, `gi`},
		{`.+`, `s`},
	}
	for _, tc := range yes {
		p, err := Compile(tc.pattern, tc.flags)
		if err != nil {
			t.Fatalf("Compile(%q, %q): %v", tc.pattern, tc.flags, err)
		}
		if !p.simpleGreedyRun {
			t.Errorf("expected simpleGreedyRun == true for /%s/%s", tc.pattern, tc.flags)
		}
	}

	no := []struct {
		pattern string
		flags   string
	}{
		{`(\s+)`, `g`},
		{`\s*`, `g`},
		{`\s+?`, `g`},
		{`\s+x`, `g`},
		{`^\s+`, `g`},
		{`foo`, `g`},
	}
	for _, tc := range no {
		p, err := Compile(tc.pattern, tc.flags)
		if err != nil {
			t.Fatalf("Compile(%q, %q): %v", tc.pattern, tc.flags, err)
		}
		if p.simpleGreedyRun {
			t.Errorf("expected simpleGreedyRun == false for /%s/%s", tc.pattern, tc.flags)
		}
	}
}

func TestWave1UnicodeIgnoreCaseKelvinAndLongS(t *testing.T) {
	cases := []struct {
		pattern string
		flags   string
		input   string
		wantOK  bool
		wantS   int
		wantE   int
	}{
		// U+212A KELVIN SIGN folds to 'k'/'K' under /ui
		{`k`, `ui`, "abc\u212Adef", true, 3, 4},
		{`k+`, `ui`, "abc\u212AkKdef", true, 3, 6},
		{`[k]+`, `ui`, "abc\u212Akdef", true, 3, 5},
		{`\w+`, `ui`, "---\u212A\u017F---", true, 3, 5},
		{`k`, `i`, "abc\u212Adef", false, 0, 0},
		// U+017F LATIN SMALL LETTER LONG S folds to 's'/'S' under /ui
		{`s`, `ui`, "xyz\u017F123", true, 3, 4},
		{`s+`, `ui`, "xyz\u017FsS123", true, 3, 6},
		{`[a-z]+`, `ui`, "123\u017F\u212A456", true, 3, 5},
		{`s`, `i`, "xyz\u017F123", false, 0, 0},
		// Non-ASCII literal with ASCII fold under /ui
		{"\u212A+", `ui`, "123kK\u212A456", true, 3, 6},
	}

	for _, tc := range cases {
		p, err := Compile(tc.pattern, tc.flags)
		if err != nil {
			t.Fatalf("Compile(%q, %q): %v", tc.pattern, tc.flags, err)
		}
		u16, _ := DecodeWTF8ToUTF16(tc.input)
		var sc MatchScratch
		caps, ok, err := p.FindIndexInto(u16, 0, false, &sc, nil)
		if err != nil {
			t.Fatalf("/%s/%s on %q: err=%v", tc.pattern, tc.flags, tc.input, err)
		}
		if ok != tc.wantOK || (ok && (caps[0] != tc.wantS || caps[1] != tc.wantE)) {
			t.Fatalf("/%s/%s on %q: got ok=%v caps=%v, want ok=%v [%d,%d]",
				tc.pattern, tc.flags, tc.input, ok, caps, tc.wantOK, tc.wantS, tc.wantE)
		}
	}
}

func TestWave1DifferentialFastPathsVsBaselineVM(t *testing.T) {
	patterns := []struct {
		pattern string
		flags   string
	}{
		{`\[WARN\]`, ``},
		{`\[WARN\]`, `y`},
		{`a`, ``},
		{`hello`, `i`},
		{`hello`, `ui`},
		{`\s+`, `g`},
		{`\s+`, `gy`},
		{`\d+`, `g`},
		{`\d{2,4}`, `g`},
		{`\d{3,}`, `g`},
		{`[a-z]+`, `g`},
		{`[a-z]+`, `ui`},
		{`[^\s]+`, `u`},
		{`.+`, ``},
		{`.+`, `s`},
		{`k+`, `ui`},
		{`s+`, `ui`},
		{`([a-z]+)=(\d+)`, `g`},
		{`([a-z]+)=(\d+)`, `gy`},
		{`^(\w+)$`, `m`},
		{`[a-z]+(?:-[0-9]+)?`, `g`},
		{`(\w)\1`, `i`},
		{`\u{1F600}+`, `u`},
	}

	inputs := []string{
		"",
		"   ",
		"abc",
		"  2026-12-19 [WARN] svc=worker-3 lat=42ms  ",
		"12a12345b99",
		"foo\nbar\r\nbaz\u2028qux",
		"---k\u212As\u017F---",
		"x\xf0\x9f\x98\x80\xf0\x9f\x98\x80y",
		"foo=12 bar=345",
		"aA bB",
	}

	for _, pt := range patterns {
		fastProg, err := Compile(pt.pattern, pt.flags)
		if err != nil {
			t.Fatalf("Compile(%q, %q): %v", pt.pattern, pt.flags, err)
		}
		// Clone with all fast paths disabled to exercise general runAt as reference oracle.
		refProg := *fastProg
		refProg.hasPureLiteral = false
		refProg.pureLiteralASCII = false
		refProg.simpleGreedyRun = false
		refProg.startFilter = startCharFilter{}

		var scFast, scRef MatchScratch
		for _, in := range inputs {
			u16, _ := DecodeWTF8ToUTF16(in)
			for _, sticky := range []bool{false, true} {
				for start := 0; start <= len(u16); start++ {
					gotCaps, gotOK, gotErr := fastProg.FindIndexInto(u16, start, sticky, &scFast, nil)
					wantCaps, wantOK, wantErr := refProg.FindIndexInto(u16, start, sticky, &scRef, nil)
					if gotErr != wantErr || gotOK != wantOK || !slices.Equal(gotCaps, wantCaps) {
						t.Fatalf("mismatch /%s/%s input=%q start=%d sticky=%v: fast=(%v,%v,%v) ref=(%v,%v,%v)",
							pt.pattern, pt.flags, in, start, sticky, gotCaps, gotOK, gotErr, wantCaps, wantOK, wantErr)
					}
				}
			}
		}
	}
}

func TestWave1LowFuelExhaustionOnFastPaths(t *testing.T) {
	longInput := strings.Repeat("x", 1024)
	u16, _ := DecodeWTF8ToUTF16(longInput)

	cases := []struct {
		name    string
		pattern string
		flags   string
	}{
		{"pureLiteralASCII", `needle`, ``},
		{"simpleGreedyRun_skip", `\d+`, `g`},
		{"simpleGreedyRun_match", `x+`, `g`},
		{"startFilter_skip", `([0-9]+)=([a-z]+)`, ``},
	}

	for _, tc := range cases {
		p, err := Compile(tc.pattern, tc.flags)
		if err != nil {
			t.Fatalf("Compile(%q): %v", tc.pattern, err)
		}
		var used uint64
		const limit uint64 = 10
		consume := func(cost uint64) error {
			used += cost
			if used > limit {
				return ErrOutOfFuel
			}
			return nil
		}
		var sc MatchScratch
		_, _, err = p.FindIndexInto(u16, 0, false, &sc, consume)
		if err != ErrOutOfFuel {
			t.Fatalf("%s: expected ErrOutOfFuel with low fuel limit=%d, got err=%v (used=%d)", tc.name, limit, err, used)
		}
	}
}

func TestWave1FindIndexIntoZeroAllocs(t *testing.T) {
	patterns := []struct {
		name    string
		pattern string
		flags   string
		input   string
	}{
		{"pureLiteralASCII", `\[WARN\]`, ``, "2026-12-19T08:00:00Z [WARN] svc=worker-1"},
		{"simpleGreedyRun", `\s+`, `g`, "2026-12-19T08:00:00Z   [WARN]   svc=worker-1"},
		{"startFilterCaptures", `([a-z]+)=(\d+)`, ``, "   ---   lat=42ms"},
		{"fullAnchoredLine", `^(\d{4}-\d{2}-\d{2}T[\d:]+Z)\s+\[(\w+)\]\s+svc=([\w-]+)\s+lat=(\d+)ms\s+msg=(\w+)$`, ``,
			"2026-12-19T08:00:12Z [WARN] svc=worker-2 lat=48ms msg=retry_ok"},
	}

	for _, tc := range patterns {
		p, err := Compile(tc.pattern, tc.flags)
		if err != nil {
			t.Fatalf("Compile(%s): %v", tc.name, err)
		}
		u16, _ := DecodeWTF8ToUTF16(tc.input)
		var sc MatchScratch
		var fuel uint64
		consume := func(n uint64) error {
			fuel += n
			return nil
		}
		// Warm up MatchScratch slices once.
		if _, ok, err := p.FindIndexInto(u16, 0, false, &sc, consume); err != nil || !ok {
			t.Fatalf("%s warmup failed: ok=%v err=%v", tc.name, ok, err)
		}
		allocs := testing.AllocsPerRun(100, func() {
			_, ok, err := p.FindIndexInto(u16, 0, false, &sc, consume)
			if err != nil || !ok {
				t.Fatalf("%s failed: ok=%v err=%v", tc.name, ok, err)
			}
		})
		if allocs != 0 {
			t.Fatalf("%s FindIndexInto allocs = %v, want 0", tc.name, allocs)
		}
	}
}

func TestWave1ASCIIPrefixAndStartByteDifferential(t *testing.T) {
	patterns := []struct {
		pattern     string
		flags       string
		wantPrefix  string
		wantByte    byte
		wantHasByte bool
	}{
		{`\[WARN\]\s+svc=([\w-]+)\s+lat=(\d+)ms`, `g`, `[WARN]`, 0, false},
		{`(svc=)(\w+)`, `g`, `svc=`, 0, false},
		{`\[(\w+)\]`, `g`, ``, '[', true},
		{`a+b`, `g`, ``, 'a', true},
		{`[x](\d+)`, `g`, ``, 'x', true},
	}

	inputs := []string{
		"",
		"[INFO] svc=a lat=1ms",
		"2026-12-19T08:00:05Z [WARN] svc=worker-0 lat=27ms msg=retry_ok",
		strings.Repeat("x", 5000) + "[WARN] svc=w1 lat=9ms" + strings.Repeat("y", 4100) + "[WARN] svc=w2 lat=10ms",
		"aaaab [tag] svc=foo aab [x] x99",
	}

	for _, pt := range patterns {
		prog, err := Compile(pt.pattern, pt.flags)
		if err != nil {
			t.Fatalf("Compile(%q, %q): %v", pt.pattern, pt.flags, err)
		}
		if string(prog.asciiPrefix) != pt.wantPrefix {
			t.Fatalf("/%s/: asciiPrefix=%q, want %q", pt.pattern, string(prog.asciiPrefix), pt.wantPrefix)
		}
		if prog.hasStartByte != pt.wantHasByte || (pt.wantHasByte && prog.startByte != pt.wantByte) {
			t.Fatalf("/%s/: hasStartByte=%v startByte=%q, want (%v, %q)", pt.pattern, prog.hasStartByte, prog.startByte, pt.wantHasByte, pt.wantByte)
		}

		refProg := *prog
		refProg.asciiPrefix = nil
		refProg.hasStartByte = false
		refProg.startFilter = startCharFilter{}

		var scFast, scRef MatchScratch
		for _, in := range inputs {
			ascii := []byte(in)
			u16, _ := DecodeWTF8ToUTF16(in)
			for _, sticky := range []bool{false, true} {
				starts := []int{0}
				if len(ascii) > 10 {
					starts = append(starts, 1, 20, len(ascii)-5, len(ascii))
				}
				for _, start := range starts {
					if start > len(ascii) {
						continue
					}
					gotCaps, gotOK, gotErr := prog.FindIndexASCIIInto(ascii, start, sticky, &scFast, nil)
					wantCaps, wantOK, wantErr := refProg.FindIndexInto(u16, start, sticky, &scRef, nil)
					if gotErr != wantErr || gotOK != wantOK || !slices.Equal(gotCaps, wantCaps) {
						t.Fatalf("mismatch /%s/%s len=%d start=%d sticky=%v: fast=(%v,%v,%v) ref=(%v,%v,%v)",
							pt.pattern, pt.flags, len(ascii), start, sticky, gotCaps, gotOK, gotErr, wantCaps, wantOK, wantErr)
					}
				}
			}
		}

		// Low fuel limit must trigger ErrOutOfFuel on long non-matching ASCII input.
		longASCII := []byte(strings.Repeat("z", 10000))
		var used uint64
		consume := func(cost uint64) error {
			used += cost
			if used > 50 {
				return ErrOutOfFuel
			}
			return nil
		}
		var scFuel MatchScratch
		if _, _, err := prog.FindIndexASCIIInto(longASCII, 0, false, &scFuel, consume); err != ErrOutOfFuel {
			t.Fatalf("/%s/: expected ErrOutOfFuel on long ASCII input, got %v (used=%d)", pt.pattern, err, used)
		}
	}
}
