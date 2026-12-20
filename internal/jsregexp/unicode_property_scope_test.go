package jsregexp

import (
	"errors"
	"testing"
	"unicode"

	"github.com/mjabbur/libcm"
)

func TestUnicodePropertyRejectsNonECMAScriptProperties(t *testing.T) {
	for _, name := range []string{"Other_Alphabetic", "Other_Lowercase", "Other_ID_Start", "Prepended_Concatenation_Mark"} {
		for _, pattern := range []string{`\p{` + name + `}`, `[\P{` + name + `}]`} {
			if _, err := Compile(pattern, "u"); !errors.Is(err, libcm.ErrSyntax) {
				t.Errorf("Compile(%q, u) error = %v, want syntax error", pattern, err)
			}
		}
	}
	for _, name := range []string{"AHex", "ASCII_Hex_Digit", "Bidi_C", "White_Space", "space"} {
		if _, err := Compile(`\p{`+name+`}`, "u"); err != nil {
			t.Errorf("Compile property %q: %v", name, err)
		}
	}
}

func TestUnicode17PropertyTables(t *testing.T) {
	// Case folding still uses Go's Unicode implementation; keep that version in
	// sync with the generated property data.
	if unicode.Version != "17.0.0" {
		t.Fatalf("Go Unicode version = %q, want 17.0.0", unicode.Version)
	}
	for _, group := range []struct {
		prefix  string
		aliases []ucdAlias
	}{{"gc=", ucdAliasesGC[:]}, {"sc=", ucdAliasesSC[:]}, {"scx=", ucdAliasesSC[:]}, {"", ucdAliasesBIN[:]}} {
		for _, entry := range group.aliases {
			alias := entry.alias
			if _, ok := LookupUnicodeProperty(group.prefix+alias, false); !ok {
				t.Errorf("missing property alias %q", group.prefix+alias)
			}
		}
	}
	for _, tc := range []struct {
		property string
		cp       uint32
		want     bool
	}{
		{"sc=Hira", 0x30fc, false}, {"scx=Hira", 0x30fc, true},
		{"sc=Zyyy", 0x30fc, true}, {"scx=Zyyy", 0x30fc, false},
		{"sc=Zzzz", 0x378, true}, {"scx=Unknown", 0x378, true},
		{"sc=Unknown", 'A', false}, {"gc=Cn", 0x378, true},
		{"ID_Start", 0x37a, true}, {"XID_Start", 0x37a, false},
		{"Emoji", 0x1f600, true}, {"ExtPict", 0x1f600, true},
		{"EPres", 0x1f600, true}, {"EMod", 0x1f3fb, true},
		{"EBase", 0x1f44b, true}, {"CWKCF", 0xad, true},
		{"Bidi_M", '(', true}, {"ASCII", 0x80, false},
		{"gc=Lu", 'A', true}, {"Uppercase_Letter", 'a', false},
	} {
		m, ok := LookupUnicodeProperty(tc.property, false)
		if !ok {
			t.Errorf("unknown property %q", tc.property)
			continue
		}
		if got := m.Matches(tc.cp); got != tc.want {
			t.Errorf("%s U+%04X = %v, want %v", tc.property, tc.cp, got, tc.want)
		}
	}
	for _, expr := range []string{"", "Latin", "gc=Any", "ASCII=Yes", "gc= Lu", "lowercase", "sc=latin", "Basic_Emoji", "RGI_Emoji", "sc=", "gc=Lu=Ll"} {
		if _, ok := LookupUnicodeProperty(expr, false); ok {
			t.Errorf("accepted invalid property %q", expr)
		}
	}

}

func TestUnicodePropertyIgnoreCaseAndFuel(t *testing.T) {
	for _, tc := range []struct {
		pattern, input string
		want           bool
	}{
		{`^\p{Lowercase_Letter}$`, "A", true},
		{`^\P{Lowercase_Letter}$`, "a", true},
		{`^[\P{Lowercase_Letter}]$`, "a", true},
		{`^[^\p{Lowercase_Letter}]$`, "a", false},
		{`^\p{ASCII}$`, "K", true},
	} {
		_, got := execPattern(t, tc.pattern, "iu", tc.input, 0)
		if got != tc.want {
			t.Errorf("%s /iu on %q = %v, want %v", tc.pattern, tc.input, got, tc.want)
		}
	}
	for _, pat := range []string{`[\p{ASCII}-x]`, `[x-\p{ASCII}]`} {
		if _, err := Compile(pat, "u"); !errors.Is(err, libcm.ErrSyntax) {
			t.Errorf("%q: got %v", pat, err)
		}
	}
	if _, ok := execPattern(t, `\p{ASCII}`, "", "p{ASCII}", 0); !ok {
		t.Error("non-Unicode identity escape failed")
	}
	prog, err := Compile(`^\p{ASCII}+$`, "u")
	if err != nil {
		t.Fatal(err)
	}
	input, _ := DecodeWTF8ToUTF16("abc")
	var charged uint64
	_, _, err = prog.FindIndex(input, 0, false, func(n uint64) error { charged += n; return nil })
	if err != nil || charged == 0 {
		t.Errorf("fuel = %d, error = %v", charged, err)
	}
}

func TestUnicodePropertyLookupAndMatchAllocations(t *testing.T) {
	for _, expr := range []string{"ASCII", "gc=Lowercase_Letter", "scx=Hira", "sc=Zzzz"} {
		allocs := testing.AllocsPerRun(1000, func() {
			m, ok := LookupUnicodeProperty(expr, false)
			if !ok {
				panic("missing property")
			}
			_ = m.Matches(0x30fc)
		})
		if allocs != 0 {
			t.Errorf("%s: %v allocations per lookup and match", expr, allocs)
		}
	}
}
