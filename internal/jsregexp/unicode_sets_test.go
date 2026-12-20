package jsregexp

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
)

func TestUnicodeSetsSyntaxAndGrammar(t *testing.T) {
	valid := []struct {
		pattern string
		flags   string
	}{
		{`[]`, "v"},
		{`[^]`, "v"},
		{`[[]]`, "v"},
		{`[^[]]`, "v"},
		{`[[^]]`, "v"},
		{`[a-z]`, "v"},
		{`[a-z0-9]`, "v"},
		{`[\--\-]`, "v"},
		{`[!-\-]`, "v"},
		{`[\--a]`, "v"},
		{`[\---a]`, "v"},
		{`[\---\-]`, "v"},
		{`[a--\-]`, "v"},
		{`[a&&\&]`, "v"},
		{`[\&&&a]`, "v"},
		{`[&]`, "v"},
		{`[a&b]`, "v"},
		{`[&a&]`, "v"},
		{`[^^]`, "v"},
		{`[\^^]`, "v"},
		{`[[a-z]--[aeiou]]`, "v"},
		{`[[a-z]--a--e--i]`, "v"},
		{`[\p{ASCII}&&\p{Decimal_Number}]`, "v"},
		{`[\p{ASCII}&&\p{Letter}&&[a-f]]`, "v"},
		{`[\q{}]`, "v"},
		{`[\q{|}]`, "v"},
		{`[\q{a|ab|abc|}]`, "v"},
		{`[\q{\b|\!|!\!|\!!}]`, "v"},
		{`[^\q{a|b}]`, "v"},
		{`[^\q{\u{1F600}}]`, "v"},
		{`[^\q{\uD83D\uDE00}]`, "v"},
		{`[^[[a]&&\p{RGI_Emoji}]]`, "v"},
		{`[^[[a]--\p{RGI_Emoji}]]`, "v"},
		{`[^[\q{a}--\q{ab}]]`, "v"},
		{`[^[\q{ab|a}&&\q{a|c}]]`, "v"},
		{`[\(\)\[\]\{\}\/\-\\\|\&\!\#\%\,\:\;\<\=\>\@` + "\\`" + `\~]`, "v"},
		{`\p{Basic_Emoji}`, "v"},
		{`\p{Emoji_Keycap_Sequence}`, "v"},
		{`\p{RGI_Emoji_Modifier_Sequence}`, "v"},
		{`\p{RGI_Emoji_Flag_Sequence}`, "v"},
		{`\p{RGI_Emoji_Tag_Sequence}`, "v"},
		{`\p{RGI_Emoji_ZWJ_Sequence}`, "v"},
		{`\p{RGI_Emoji}`, "v"},
		{`[a[b]](c)\1`, "v"},
	}
	for _, tc := range valid {
		if _, err := Compile(tc.pattern, tc.flags); err != nil {
			t.Errorf("Compile(%q, %q) unexpected error: %v", tc.pattern, tc.flags, err)
		}
	}

	invalid := []struct {
		pattern string
		flags   string
	}{
		// Mixing set operators / ranges
		{`[a-z&&b]`, "v"},
		{`[a&&b-z]`, "v"},
		{`[a-z--b]`, "v"},
		{`[a--b-z]`, "v"},
		{`[ab&&c]`, "v"},
		{`[a&&bc]`, "v"},
		{`[ab--c]`, "v"},
		{`[a--bc]`, "v"},
		{`[a&&b--c]`, "v"},
		{`[a--b&&c]`, "v"},
		{`[a&&&b]`, "v"},
		{`[a---b]`, "v"},
		{`[a&&]`, "v"},
		{`[&&a]`, "v"},
		{`[a--]`, "v"},
		{`[--a]`, "v"},
		{`[a-]`, "v"},
		{`[-a]`, "v"},
		{`[z-a]`, "v"},
		{`[a-z-0]`, "v"},
		// Ranges only allowed between ClassSetCharacter
		{`[[a]-z]`, "v"},
		{`[a-[z]]`, "v"},
		{`[\q{a}-z]`, "v"},
		{`[a-\q{z}]`, "v"},
		{`[\d-z]`, "v"},
		{`[a-\d]`, "v"},
		{`[\p{ASCII}-z]`, "v"},
		// Unescaped ClassSetSyntaxCharacter
		{`[(]`, "v"},
		{`[)]`, "v"},
		{`[[]`, "v"},
		{`[{]`, "v"},
		{`[}]`, "v"},
		{`[/]`, "v"},
		{`[-]`, "v"},
		{`[|]`, "v"},
		// All 19 ClassSetReservedDoublePunctuator
		{`[&&]`, "v"},
		{`[!!]`, "v"},
		{`[##]`, "v"},
		{`[$$]`, "v"},
		{`[%%]`, "v"},
		{`[**]`, "v"},
		{`[++]`, "v"},
		{`[,,]`, "v"},
		{`[..]`, "v"},
		{`[::]`, "v"},
		{`[;;]`, "v"},
		{`[<<]`, "v"},
		{`[==]`, "v"},
		{`[>>]`, "v"},
		{`[??]`, "v"},
		{`[@@]`, "v"},
		{`[^^^]`, "v"},
		{`[a^^b]`, "v"},
		{"[``]", "v"},
		{`[~~]`, "v"},
		{`[\q{!!}]`, "v"},
		{`[\q{&&}]`, "v"},
		{`[\q{[a]}]`, "v"},
		{`[\q{\d}]`, "v"},
		{`[\q{\q{a}}]`, "v"},
		{`[\q]`, "v"},
		{`[\q{a]`, "v"},
		// Invalid escapes in /v class or outside
		{`[\_]`, "v"},
		{`[\']`, "v"},
		{`[\"]`, "v"},
		{`[\B]`, "v"},
		{`[\01]`, "v"},
		{`[\c0]`, "v"},
		{`\&`, "v"},
		{`\-`, "v"},
		{`\q{a}`, "v"},
		// Static MayContainStrings errors in [^...]
		{`[^\q{}]`, "v"},
		{`[^\q{a|}]`, "v"},
		{`[^\q{a|bc}]`, "v"},
		{`[^\p{RGI_Emoji}]`, "v"},
		{`[[^\p{Basic_Emoji}]]`, "v"},
		{`[^[\p{RGI_Emoji}--\p{RGI_Emoji}]]`, "v"},
		{`[^[\q{ab}--\q{ab}]]`, "v"},
		{`[^[\p{Basic_Emoji}&&\p{Emoji_Keycap_Sequence}]]`, "v"},
		{`[^[\q{ab|a}&&\q{ac|a}]]`, "v"},
		// String properties disallowed under /u and in \P{...}
		{`\p{Basic_Emoji}`, "u"},
		{`\p{RGI_Emoji}`, "u"},
		{`[\p{RGI_Emoji}]`, "u"},
		{`\P{Basic_Emoji}`, "v"},
		{`\P{RGI_Emoji}`, "v"},
		{`[\P{RGI_Emoji}]`, "v"},
		{`\P{Emoji_Keycap_Sequence}`, "v"},
		// Nesting depth exceeded
		{strings.Repeat("[", maxPatternDepth+5) + "a" + strings.Repeat("]", maxPatternDepth+5), "v"},
	}
	for _, tc := range invalid {
		if _, err := Compile(tc.pattern, tc.flags); !errors.Is(err, libcm.ErrSyntax) {
			t.Errorf("Compile(%q, %q): got %v, want ErrSyntax", tc.pattern, tc.flags, err)
		}
	}
}

func TestUnicodeSetsMatchingAndCaseFolding(t *testing.T) {
	tests := []struct {
		pattern string
		flags   string
		input   string
		wantOK  bool
		want    string
	}{
		// Set operations
		{`^[[a-z]--[aeiou]]$`, "v", "b", true, "b"},
		{`^[[a-z]--[aeiou]]$`, "v", "e", false, ""},
		{`^[\p{ASCII}&&\p{Decimal_Number}]$`, "v", "7", true, "7"},
		{`^[\p{ASCII}&&\p{Decimal_Number}]$`, "v", "a", false, ""},
		{`^[a--b--a]$`, "v", "a", false, ""},
		{`^[[abc]--[b]--[c]]$`, "v", "a", true, "a"},
		{`^[^[a-z]--[a-y]]$`, "v", "z", false, ""},
		{`^[^[a-z]--[a-y]]$`, "v", "a", true, "a"},
		{`^[]$`, "v", "a", false, ""},
		{`^[^]$`, "v", "😀", true, "😀"},
		{`[a[b]](c)\1`, "v", "bcc", true, "bcc"},

		// ES2024 /iv simple case folding BEFORE complement/subtraction/intersection
		{`[^a]`, "iv", "a", false, ""},
		{`[^a]`, "iv", "A", false, ""},
		{`[^a]`, "iv", "b", true, "b"},
		{`\P{Lowercase}`, "iv", "a", false, ""},
		{`\P{Lowercase}`, "iv", "A", false, ""},
		{`\P{Lowercase}`, "iv", "\u017f", false, ""},
		{`\P{Lowercase}`, "iv", "\u212a", false, ""},
		{`\P{Lowercase}`, "iv", "1", true, "1"},
		{`[\P{Lowercase}]`, "iv", "a", false, ""},
		{`[\P{Lowercase}]`, "iv", "A", false, ""},
		{`[\P{Lowercase}]`, "iv", "\u212a", false, ""},
		{`[\P{Lowercase}]`, "iv", "1", true, "1"},
		{`^[\p{ASCII_Hex_Digit}--[a-f]]$`, "iv", "A", false, ""},
		{`^[\p{ASCII_Hex_Digit}--[a-f]]$`, "iv", "f", false, ""},
		{`^[\p{ASCII_Hex_Digit}--[a-f]]$`, "iv", "9", true, "9"},
		{`[\q{ab}--\q{AB}]`, "iv", "ab", false, ""},
		{`[\q{aB}]`, "iv", "Ab", true, "Ab"},
		{`[\q{aB}]`, "iv", "AB", true, "AB"},
		{`[\q{s}]`, "iv", "\u017f", true, "\u017f"},
		{`[\q{k}--[K]]`, "iv", "\u212a", false, ""},
		// Inline modifiers with /v
		{`(?i:[^a])`, "v", "A", false, ""},
		{`(?-i:[^a])`, "iv", "A", true, "A"},
		{`(?i:\P{Lowercase})`, "v", "A", false, ""},
		{`(?-i:\P{Lowercase})`, "iv", "A", true, "A"},

		// \q{...} longest-first matching and backtracking
		{`[\q{a|ab|abc}]`, "v", "abc", true, "abc"},
		{`[\q{a|ab|abc}]c`, "v", "abc", true, "abc"},
		{`[\q{a|ab|abc}]bc`, "v", "abc", true, "abc"},
		{`^[\q{a|ab|}]b$`, "v", "ab", true, "ab"},
		{`^[\q{a|ab|}]b$`, "v", "b", true, "b"},
		{`[\q{}]`, "v", "", true, ""},
		{`[\q{a|}]+`, "v", "aa", true, "aa"},
		{`[\q{}]+`, "v", "x", true, ""},
		{`^[\q{\b}]$`, "v", "\b", true, "\b"},

		// All 7 Unicode properties of strings
		{`^\p{Basic_Emoji}$`, "v", "😀", true, "😀"},
		{`^\p{Basic_Emoji}$`, "v", "⌚", true, "⌚"},
		{`^\p{Emoji_Keycap_Sequence}$`, "v", "1\uFE0F\u20E3", true, "1\uFE0F\u20E3"},
		{`^\p{RGI_Emoji_Modifier_Sequence}$`, "v", "👍🏽", true, "👍🏽"},
		{`^\p{RGI_Emoji_Flag_Sequence}$`, "v", "🇧🇷", true, "🇧🇷"},
		{`^\p{RGI_Emoji_Tag_Sequence}$`, "v", "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F", true, "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F"},
		{`^\p{RGI_Emoji_ZWJ_Sequence}$`, "v", "👨‍👩‍👧", true, "👨‍👩‍👧"},
		{`^\p{RGI_Emoji}$`, "v", "👨‍👩‍👧", true, "👨‍👩‍👧"},
		{`^[\p{RGI_Emoji}--\p{Basic_Emoji}]$`, "v", "😀", false, ""},
		{`^[\p{RGI_Emoji}--\p{Basic_Emoji}]$`, "v", "🇧🇷", true, "🇧🇷"},
		{`^[\p{RGI_Emoji}&&\p{RGI_Emoji_Flag_Sequence}]$`, "v", "🇧🇷", true, "🇧🇷"},
		{`^[\p{RGI_Emoji}&&\p{RGI_Emoji_Flag_Sequence}]$`, "v", "😀", false, ""},

		// Lookbehind with string sets (longest-first, backtracking, case folding, emoji, negative)
		{`(?<=[\q{ab|b}])c`, "v", "abc", true, "c"},
		{`(?<=a[\q{ab|b}])c`, "v", "abc", true, "c"},
		{`(?<=[\q{aB|B}])c`, "iv", "ABc", true, "c"},
		{`(?<=\p{RGI_Emoji_Flag_Sequence})x`, "v", "🇧🇷x", true, "x"},
		{`(?<![\q{ab|cd}])x`, "v", "abx", false, ""},
		{`(?<![\q{ab|cd}])x`, "v", "efx", true, "x"},
	}

	for _, tc := range tests {
		t.Run(tc.pattern+"/"+tc.flags+"/"+tc.input, func(t *testing.T) {
			got, ok := execPattern(t, tc.pattern, tc.flags, tc.input, 0)
			if ok != tc.wantOK {
				t.Fatalf("matched = %v (%v), want %v", ok, got, tc.wantOK)
			}
			if ok && got[0] != tc.want {
				t.Fatalf("match = %q, want %q", got[0], tc.want)
			}
		})
	}
}

func TestUnicodeSetsLookbehindCaptureLongestFirst(t *testing.T) {
	got, ok := execPattern(t, `(?<=([\q{ab|b}]))c`, "v", "abc", 0)
	if !ok || len(got) < 2 || got[0] != "c" || got[1] != "ab" {
		t.Fatalf("got %v, %v; want [c ab]", got, ok)
	}
	got, ok = execPattern(t, `(?<=a([\q{ab|b}]))c`, "v", "abc", 0)
	if !ok || len(got) < 2 || got[0] != "c" || got[1] != "b" {
		t.Fatalf("got %v, %v; want [c b]", got, ok)
	}
}

func TestUnicodeSetsCompactCompilationAndBounds(t *testing.T) {
	// \p{RGI_Emoji} must compile to a single opStringSet instruction, never blowing up bytecode size.
	prog, err := Compile(`\p{RGI_Emoji}`, "v")
	if err != nil {
		t.Fatalf("Compile RGI_Emoji: %v", err)
	}
	if len(prog.Instructions) > 8 {
		t.Fatalf("expected compact RGI_Emoji bytecode, got %d instructions", len(prog.Instructions))
	}
	if prog.ApproxBytes() <= 1024 {
		t.Fatalf("ApproxBytes(%d) should reflect compiledStringSet storage", prog.ApproxBytes())
	}

	// Fuel exhaustion on string-set matching must abort deterministically.
	p, err := Compile(`([\q{a|aa|aaa|aaaa}])+b`, "v")
	if err != nil {
		t.Fatal(err)
	}
	u16, _ := DecodeWTF8ToUTF16(strings.Repeat("a", 40))
	var fuel uint64
	errOOF := errors.New("out of fuel")
	_, _, err = p.FindIndex(u16, 0, false, func(cost uint64) error {
		fuel += cost
		if fuel > 5000 {
			return errOOF
		}
		return nil
	})
	if !errors.Is(err, errOOF) {
		t.Fatalf("expected fuel exhaustion error, got %v", err)
	}

	// Without a fuel callback, deep string-set backtracking must hit ErrBacktrackLimit.
	u16Large, _ := DecodeWTF8ToUTF16(strings.Repeat("a", 20000))
	_, _, err = p.FindIndex(u16Large, 0, false, nil)
	if !errors.Is(err, ErrBacktrackLimit) {
		t.Fatalf("expected ErrBacktrackLimit, got %v", err)
	}

	// Lookbehind string-set ReDoS without fuel callback must hit maxLookbehindSteps.
	lb, err := Compile(`(?<=b([\q{a|aa|aaa|aaaa}])+)c`, "v")
	if err != nil {
		t.Fatal(err)
	}
	u16LB, _ := DecodeWTF8ToUTF16(strings.Repeat("a", 30) + "c")
	_, _, err = lb.FindIndex(u16LB, 0, false, nil)
	if !errors.Is(err, ErrBacktrackLimit) {
		t.Fatalf("expected lookbehind ErrBacktrackLimit, got %v", err)
	}
}
