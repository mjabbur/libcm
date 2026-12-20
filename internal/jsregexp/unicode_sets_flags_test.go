package jsregexp

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
)

func TestUnicodeSetsFlagParsing(t *testing.T) {
	f, err := ParseFlags("yvsmigd")
	if err != nil {
		t.Fatal(err)
	}
	if !f.UnicodeSets || f.Unicode || !f.FullUnicode() || f.Canonical != "dgimsvy" {
		t.Fatalf("flags = %+v", f)
	}
	f, err = ParseFlags("u")
	if err != nil || !f.Unicode || f.UnicodeSets {
		t.Fatalf("u flags = %+v, %v", f, err)
	}
	for _, flags := range []string{"uv", "vu", "vv"} {
		if _, err := ParseFlags(flags); !errors.Is(err, libcm.ErrSyntax) {
			t.Errorf("ParseFlags(%q): got %v, want syntax error", flags, err)
		}
	}
}

// Exercise the shared Unicode grammar directly while the /v class grammar is
// still gated in Parse. Both u and v must decode and validate these atoms as
// full-Unicode patterns.
func TestUnicodeSetsSharedUnicodeGrammar(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		wantCP  uint32
		syntax  bool
	}{
		{"😀", 0x1f600, false},
		{`\u{1F600}`, 0x1f600, false},
		{`\uD83D\uDE00`, 0x1f600, false},
		{`\a`, 0, true},
		{`\8`, 0, true},
		{`{`, 0, true},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			u16, _ := DecodeWTF8ToUTF16(tc.pattern)
			p := &parser{u16: u16, flags: Flags{UnicodeSets: true}}
			n, err := p.parseDisjunction(0, Modifiers{})
			if tc.syntax {
				if !errors.Is(err, libcm.ErrSyntax) {
					t.Fatalf("got %v, want syntax error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.pos != len(u16) {
				t.Fatalf("consumed %d of %d units", p.pos, len(u16))
			}
			// The parsed tree can contain sequence/disjunction wrappers.
			for {
				switch x := n.(type) {
				case *DisjunctionNode:
					if len(x.Alts) != 1 {
						t.Fatalf("unexpected tree %#v", n)
					}
					n = x.Alts[0]
				case *SeqNode:
					if len(x.Items) != 1 {
						t.Fatalf("unexpected tree %#v", n)
					}
					n = x.Items[0]
				case *LiteralNode:
					if x.CP != tc.wantCP {
						t.Fatalf("got U+%X, want U+%X", x.CP, tc.wantCP)
					}
					return
				default:
					t.Fatalf("unexpected tree %#v", n)
				}
			}
		})
	}
}

func TestUnicodeSetsSharedGrammarEndToEnd(t *testing.T) {
	for _, tc := range []struct{ pattern, flags, input, want string }{
		{`a+`, "v", "baaa", "aaa"},
		{`\u{1F600}`, "v", "x😀", "😀"},
		{`(?<=😀)a`, "v", "😀a", "a"},
		{`k`, "iv", "K", "K"},
		{`\w+`, "iv", "K", "K"},
	} {
		t.Run(tc.pattern+"/"+tc.flags, func(t *testing.T) {
			got, ok := execPattern(t, tc.pattern, tc.flags, tc.input, 0)
			if !ok || got[0] != tc.want {
				t.Fatalf("got %v, %v; want %q", got, ok, tc.want)
			}
		})
	}
	for _, pattern := range []string{`\a`, `\8`, `{`} {
		if _, err := Compile(pattern, "v"); !errors.Is(err, libcm.ErrSyntax) {
			t.Errorf("Compile(%q, v): got %v, want syntax error", pattern, err)
		}
	}
}
