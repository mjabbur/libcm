package jsregexp

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
)

func execPattern(t *testing.T, pattern, flags, input string, startPos int) ([]string, bool) {
	t.Helper()
	prog, err := Compile(pattern, flags)
	if err != nil {
		t.Fatalf("Compile(%q, %q) unexpected error: %v", pattern, flags, err)
	}
	u16, _ := DecodeWTF8ToUTF16(input)
	caps, ok, err := prog.FindIndex(u16, startPos, prog.ParsedFlags.Sticky, nil)
	if err != nil {
		t.Fatalf("FindIndex(%q, %q) unexpected error: %v", pattern, flags, err)
	}
	if !ok {
		return nil, false
	}
	out := make([]string, prog.NumCaptures+1)
	for i := 0; i <= prog.NumCaptures; i++ {
		s, e := caps[2*i], caps[2*i+1]
		if s < 0 {
			out[i] = "<undef>"
		} else {
			out[i] = EncodeUTF16ToWTF8(u16[s:e])
		}
	}
	return out, true
}

func TestWTF8UTF16RoundTrip(t *testing.T) {
	loneHi := string([]byte{0xED, 0xA0, 0x80})
	loneLo := string([]byte{0xED, 0xB0, 0x80})
	cases := []struct {
		name      string
		in        string
		wantU16   []uint16
		wantASCII bool
	}{
		{"empty", "", nil, true},
		{"ascii", "abc123", []uint16{'a', 'b', 'c', '1', '2', '3'}, true},
		{"bmp", "a\u00e9\u20ac", []uint16{'a', 0x00E9, 0x20AC}, false},
		{"astral", "\U0001F600", []uint16{0xD83D, 0xDE00}, false},
		{"lone_hi", loneHi, []uint16{0xD800}, false},
		{"lone_lo", loneLo, []uint16{0xDC00}, false},
		{"mixed", "x" + loneHi + "y\U0001D306" + loneLo, []uint16{'x', 0xD800, 'y', 0xD834, 0xDF06, 0xDC00}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u16, ascii := DecodeWTF8ToUTF16(tc.in)
			if ascii != tc.wantASCII {
				t.Fatalf("ascii = %v, want %v", ascii, tc.wantASCII)
			}
			if len(u16) != len(tc.wantU16) {
				t.Fatalf("u16 len = %d (%v), want %d (%v)", len(u16), u16, len(tc.wantU16), tc.wantU16)
			}
			for i := range u16 {
				if u16[i] != tc.wantU16[i] {
					t.Fatalf("u16[%d] = %#x, want %#x", i, u16[i], tc.wantU16[i])
				}
			}
			rt := EncodeUTF16ToWTF8(u16)
			if rt != tc.in {
				t.Fatalf("roundtrip mismatch: got %x, want %x", []byte(rt), []byte(tc.in))
			}
		})
	}
}

func TestCanonicalizeAndClasses(t *testing.T) {
	if Canonicalize('k', false) == Canonicalize(0x212A, false) {
		t.Fatal("non-unicode mode must NOT fold 'k' with \\u212A")
	}
	if Canonicalize('s', false) == Canonicalize(0x017F, false) {
		t.Fatal("non-unicode mode must NOT fold 's' with \\u017F")
	}
	if Canonicalize('k', true) != Canonicalize(0x212A, true) {
		t.Fatal("unicode mode must fold 'k' with \\u212A")
	}
	if Canonicalize('s', true) != Canonicalize(0x017F, true) {
		t.Fatal("unicode mode must fold 's' with \\u017F")
	}
	if Canonicalize(0x10400, true) != Canonicalize(0x10428, true) {
		t.Fatal("unicode mode must fold Deseret astral pair")
	}

	// Whitespace: \v, \u00A0, \uFEFF, \u2028, \u2029; NOT \u0085 (NEL).
	for _, cp := range []uint32{'\t', '\v', '\f', ' ', 0x00A0, 0xFEFF, 0x2003, '\n', '\r', 0x2028, 0x2029} {
		if !IsWhiteSpaceOrLineTerm(cp) {
			t.Fatalf("expected %#x to match \\s", cp)
		}
	}
	if IsWhiteSpaceOrLineTerm(0x0085) {
		t.Fatal("0x0085 (NEL) must not match ES262 \\s")
	}

	// \P{Lowercase_Letter} with /iu matches 'a' because 'A' is not Ll and folds to 'a'.
	if _, ok := execPattern(t, `\P{Lowercase_Letter}`, "iu", "a", 0); !ok {
		t.Fatal(`\P{Lowercase_Letter}/iu must match "a"`)
	}
	if _, ok := execPattern(t, `\P{Lowercase_Letter}`, "u", "a", 0); ok {
		t.Fatal(`\P{Lowercase_Letter}/u must NOT match "a"`)
	}
	if _, ok := execPattern(t, `[^\P{Lowercase_Letter}]`, "iu", "a", 0); ok {
		t.Fatal(`[^\P{Lowercase_Letter}]/iu must NOT match "a"`)
	}
	if _, ok := execPattern(t, `\w`, "iu", "\u017F", 0); !ok {
		t.Fatal(`\w/iu must match \u017F`)
	}
	if _, ok := execPattern(t, `\w`, "i", "\u017F", 0); ok {
		t.Fatal(`\w/i (non-u) must NOT match \u017F`)
	}
	if _, ok := execPattern(t, `\b\u017F\b`, "iu", "\u017F", 0); !ok {
		t.Fatal(`\b\u017F\b/iu must match \u017F`)
	}
}

func TestFlagsAndEarlyErrors(t *testing.T) {
	syntaxCases := []struct {
		pattern string
		flags   string
	}{
		{"a", "v"},
		{"a", "gg"},
		{"a", "z"},
		{`(?<=a)+`, ""},
		{`.(?<!.)?`, ""},
		{`(?=a)+`, "u"},
		{`(?i-i:a)`, ""},
		{`(?ii:a)`, ""},
		{`(?ms-i)`, ""},
		{`(?a:b)`, ""},
		{`(?-:a)`, ""},
		{`a{5,2}`, ""},
		{`a{5,2}`, "u"},
		{`\a`, "u"},
		{`\c`, "u"},
		{`\1`, "u"},
		{`(a)\2`, "u"},
		{`\00`, "u"},
		{`[a-\d]`, "u"},
		{`[\d-a]`, "u"},
		{`[z-a]`, ""},
		{`{`, "u"},
		{`}`, "u"},
		{`]`, "u"},
		{`\k<x>`, "u"},
		{`(?<w>a)\k<missing>`, ""},
		{`(?<w>a)(?<w>b)`, ""},
		{`(?<>a)`, ""},
		{`(?<1a>a)`, ""},
		{`(?<w>a)\k`, ""},
		{`\p{}`, "u"},
		{`\p{NoSuchProperty}`, "u"},
		{strings.Repeat("(", maxPatternDepth+1) + "a" + strings.Repeat(")", maxPatternDepth+1), ""},
	}
	for _, tc := range syntaxCases {
		_, err := Compile(tc.pattern, tc.flags)
		if !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("Compile(%q, %q) expected ErrSyntax, got %v", tc.pattern, tc.flags, err)
		}
	}

	unsupportedCases := []string{
		`(?<=a)b`,
		`(?<!a)b`,
	}
	for _, pat := range unsupportedCases {
		_, err := Compile(pat, "")
		if !errors.Is(err, libcm.ErrUnsupportedSyntax) {
			t.Fatalf("Compile(%q) expected ErrUnsupportedSyntax, got %v", pat, err)
		}
	}
}

func TestSemanticsBackrefsLookaheadsModifiers(t *testing.T) {
	// Backreferences & capture reset (ES262 S15.10.2.5_A1_T4).
	caps, ok := execPattern(t, `(z)((a+)?(b+)?(c))*`, "", "zaacbbbcac", 0)
	if !ok || caps[0] != "zaacbbbcac" || caps[1] != "z" || caps[2] != "ac" || caps[3] != "a" || caps[4] != "<undef>" || caps[5] != "c" {
		t.Fatalf("capture reset mismatch: %v ok=%v", caps, ok)
	}

	// Case-insensitive backreferences (non-u and /iu astral).
	if caps, ok := execPattern(t, `([a-z]+)-\1`, "i", "AbC-aBc", 0); !ok || caps[0] != "AbC-aBc" {
		t.Fatalf("backref /i mismatch: %v ok=%v", caps, ok)
	}
	if caps, ok := execPattern(t, `(\u{10400})\1`, "iu", "\U00010400\U00010428", 0); !ok || caps[0] != "\U00010400\U00010428" {
		t.Fatalf("astral backref /iu mismatch: %v ok=%v", caps, ok)
	}

	// Lookaheads (positive, negative, quantified non-/u, nested captures).
	if caps, ok := execPattern(t, `foo(?=bar)`, "", "foobar", 0); !ok || caps[0] != "foo" {
		t.Fatalf("pos lookahead mismatch: %v ok=%v", caps, ok)
	}
	if _, ok := execPattern(t, `foo(?!bar)`, "", "foobar", 0); ok {
		t.Fatal("neg lookahead should not match foobar")
	}
	if caps, ok := execPattern(t, `(?=(a+))a*\1`, "", "aa", 0); !ok || caps[0] != "aa" || caps[1] != "aa" {
		t.Fatalf("lookahead capture mismatch: %v ok=%v", caps, ok)
	}
	if _, ok := execPattern(t, `(?=(a+))a+\1`, "", "aa", 0); ok {
		t.Fatal("lookahead must not backtrack once matched: (?=(a+))a+\\1 on 'aa' must fail")
	}
	if caps, ok := execPattern(t, `(?!(a)b).(a)?`, "", "ac", 0); !ok || caps[0] != "a" || caps[1] != "<undef>" || caps[2] != "<undef>" {
		t.Fatalf("failed neg lookahead must discard captures: %v ok=%v", caps, ok)
	}
	if caps, ok := execPattern(t, `(?=a)+`, "", "a", 0); !ok || caps[0] != "" {
		t.Fatalf("quantified lookahead non-u mismatch: %v ok=%v", caps, ok)
	}

	// Empty-match guard (§22.2.2.5.1).
	if caps, ok := execPattern(t, `(a?)*`, "", "a", 0); !ok || caps[0] != "a" || caps[1] != "a" {
		t.Fatalf("empty-match guard (a?)* mismatch: %v ok=%v", caps, ok)
	}
	if caps, ok := execPattern(t, `(a*?)+`, "", "aa", 0); !ok || caps[0] != "aa" || caps[1] != "a" {
		t.Fatalf("empty-match guard (a*?)+ mismatch: %v ok=%v", caps, ok)
	}

	// Inline modifiers.
	if _, ok := execPattern(t, `(?i:a)b`, "", "Ab", 0); !ok {
		t.Fatal("inline (?i:a)b should match Ab")
	}
	if _, ok := execPattern(t, `(?i:a)b`, "", "AB", 0); ok {
		t.Fatal("inline (?i:a)b should not match AB")
	}
	if _, ok := execPattern(t, `(?-s:.)`, "s", "\n", 0); ok {
		t.Fatal("inline (?-s:.)/s should not match \\n")
	}
	if _, ok := execPattern(t, `(?s:.)`, "", "\n", 0); !ok {
		t.Fatal("inline (?s:.) should match \\n")
	}

	// Surrogate pairs under /u vs non-/u, dot matching, and AdvanceStringIndex.
	if _, ok := execPattern(t, `\udf06`, "u", "\U0001D306", 0); ok {
		t.Fatal(`/\udf06/u must not match inside surrogate pair`)
	}
	if _, ok := execPattern(t, `\ud834`, "u", EncodeUTF16ToWTF8([]uint16{0xD834}), 0); !ok {
		t.Fatal(`/\ud834/u must match lone lead surrogate`)
	}
	if caps, ok := execPattern(t, `^.$`, "u", "\U0001F600", 0); !ok || caps[0] != "\U0001F600" {
		t.Fatalf("dot /u surrogate pair mismatch: %v ok=%v", caps, ok)
	}
	if _, ok := execPattern(t, `^.$`, "", "\U0001F600", 0); ok {
		t.Fatal("non-/u ^.$ must not match 2-unit surrogate pair")
	}

	// Annex B \k<name> and \c fallback outside /u.
	if caps, ok := execPattern(t, `\k<foo>`, "", "k<foo>", 0); !ok || caps[0] != "k<foo>" {
		t.Fatalf("Annex B \\k<foo> mismatch: %v ok=%v", caps, ok)
	}
	if caps, ok := execPattern(t, `\c+`, "", `\ccc`, 0); !ok || caps[0] != `\ccc` {
		t.Fatalf("Annex B \\c+ mismatch: %v ok=%v", caps, ok)
	}

	// Large quantifier O(1) fast-fail (2^53 - 1).
	if _, ok := execPattern(t, `a{9007199254740991}`, "", "aaa", 0); ok {
		t.Fatal("huge quantifier should fast-fail on short input")
	}

	// Deep nesting >= 200 (S15.10.2.8_A3_T15).
	deepPat := strings.Repeat("(", 200) + "hello" + strings.Repeat(")", 200)
	if caps, ok := execPattern(t, deepPat, "", "hello", 0); !ok || len(caps) != 201 || caps[200] != "hello" {
		t.Fatalf("200-deep paren nesting failed: ok=%v len=%d", ok, len(caps))
	}

	// Named capturing groups and \k<name> backreferences.
	prog, err := Compile(`(?<y>\d{4})-(?<m>\d{2})-(?<d>\d{2})`, "")
	if err != nil {
		t.Fatalf("named group compile failed: %v", err)
	}
	if prog.NumCaptures != 3 || len(prog.GroupNames) != 3 || prog.GroupNames[0] != "y" || prog.GroupNames[1] != "m" || prog.GroupNames[2] != "d" {
		t.Fatalf("unexpected GroupNames: %v", prog.GroupNames)
	}
	if prog.GroupIndex["m"] != 2 {
		t.Fatalf("unexpected GroupIndex: %v", prog.GroupIndex)
	}
	if caps, ok := execPattern(t, `(?<w>[a-z]+)-\k<w>`, "i", "AbC-aBc", 0); !ok || caps[0] != "AbC-aBc" || caps[1] != "AbC" {
		t.Fatalf("named backref mismatch: %v ok=%v", caps, ok)
	}
	if caps, ok := execPattern(t, `(?:\k<a>(?<a>x))`, "", "x", 0); !ok || caps[0] != "x" || caps[1] != "x" {
		t.Fatalf("forward named backref mismatch: %v ok=%v", caps, ok)
	}

	// Short 1-char \S+ match flushes pending regex fuel (1 tick; SEC-47).
	progNS, err := Compile(`\S+`, "g")
	if err != nil {
		t.Fatal(err)
	}
	var buf [16]uint16
	u16, _ := DecodeWTF8ToUTF16Into("x", buf[:0])
	var ticks uint64
	idxCaps, ok, err := progNS.FindIndex(u16, 0, false, func(n uint64) error {
		ticks += n
		return nil
	})
	if err != nil || !ok || idxCaps[0] != 0 || idxCaps[1] != 1 || ticks != 1 {
		t.Fatalf("short \\S+ match unexpected: ok=%v caps=%v ticks=%d err=%v", ok, idxCaps, ticks, err)
	}

	// Sticky anchor at startPos > 0.
	if _, ok := execPattern(t, `^a`, "y", "ba", 1); ok {
		t.Fatal("^a/y at index 1 must fail")
	}
	if _, ok := execPattern(t, `^a`, "my", "\na", 1); !ok {
		t.Fatal("^a/my at index 1 after \\n must match")
	}
}

func TestAdversarialReDoSFuelCutoff(t *testing.T) {
	evil := []struct {
		pattern string
		input   string
	}{
		{`(a+)+$`, strings.Repeat("a", 30) + "b"},
		{`(a|a?)+$`, strings.Repeat("a", 30) + "b"},
		{`(a|aa)+$`, strings.Repeat("a", 30) + "b"},
		{`([a-zA-Z]+)*$`, strings.Repeat("a", 30) + "!"},
		{`((a+)\1)+$`, strings.Repeat("a", 28) + "b"},
	}
	for _, tc := range evil {
		prog, err := Compile(tc.pattern, "")
		if err != nil {
			t.Fatalf("Compile(%q): %v", tc.pattern, err)
		}
		u16, _ := DecodeWTF8ToUTF16(tc.input)
		var used uint64
		const budget = 10_000
		_, ok, err := prog.FindIndex(u16, 0, false, func(cost uint64) error {
			used += cost
			if used > budget {
				return ErrOutOfFuel
			}
			return nil
		})
		if !errors.Is(err, ErrOutOfFuel) {
			t.Fatalf("%q: expected ErrOutOfFuel, got matched=%v err=%v (used=%d)", tc.pattern, ok, err, used)
		}
	}
}

func TestLongLinearRepeatNoOOM(t *testing.T) {
	prog, err := Compile(`^[a-z]+$`, "")
	if err != nil {
		t.Fatal(err)
	}
	u16, _ := DecodeWTF8ToUTF16(strings.Repeat("a", 50_000))
	caps, ok, err := prog.FindIndex(u16, 0, false, nil)
	if err != nil || !ok || caps[0] != 0 || caps[1] != 50_000 {
		t.Fatalf("long linear repeat failed: caps=%v ok=%v err=%v", caps, ok, err)
	}
}

func TestProgramConcurrentExecution(t *testing.T) {
	prog, err := Compile(`^([a-z]+)-(?=\d)\1$`, "i")
	if err != nil {
		t.Fatal(err)
	}
	u16, _ := DecodeWTF8ToUTF16("Foo-123")
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_, ok, err := prog.FindIndex(u16, 0, false, nil)
				if err != nil || ok {
					t.Errorf("unexpected result: ok=%v err=%v", ok, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}
