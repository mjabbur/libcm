package jsregexp

import (
	"errors"
	"reflect"
	"strings"
	"sync"

	"github.com/mjabbur/libcm"
	"testing"
)

func TestLookbehindExecution(t *testing.T) {
	tests := []struct {
		pat, flags, input string
		want              []string
		ok                bool
	}{
		{`(?<=ab)c`, "", "abc", []string{"c"}, true},
		{`(?<!ab)c`, "", "abc", nil, false},
		{`(?<!ab)c`, "", "axc", []string{"c"}, true},
		{`(?<=([ab]+)([bc]+))$`, "", "abc", []string{"", "a", "bc"}, true},
		{`(?<=(a)\1)b`, "", "ab", []string{"b", "a"}, true},
		{`(?<=\1(a))b`, "", "aab", []string{"b", "a"}, true},
		{`(?<=a(?=b)b)c`, "", "abc", []string{"c"}, true},
		{`(?<=(?<=a)b)c`, "", "abc", []string{"c"}, true},
		{`(?<=😀)x`, "u", "😀x", []string{"x"}, true},
		{`(?<=A)x`, "i", "ax", []string{"x"}, true},
		{`(?<=^a)b`, "", "ab", []string{"b"}, true},
		{`(?<=(a|aa))b`, "", "aab", []string{"b", "a"}, true},
		{`(?<=\k<x>(?<x>a))b`, "", "aab", []string{"b", "a"}, true},
		{`(?=(?<=a)b)b`, "", "ab", []string{"b"}, true},
		{`(?<=(a+?)a)b`, "", "aaab", []string{"b", "a"}, true},
		{`(?<=(a)|(ab))c`, "", "abc", []string{"c", "<undef>", "ab"}, true},
		{`(?<!(a)c)b`, "", "aaab", []string{"b", "<undef>"}, true},
		{`(?<=(?=(a))a)b`, "", "ab", []string{"b", "a"}, true},
		{`(?<=((a)+))b`, "", "aab", []string{"b", "aa", "a"}, true},
		{`(?<=a\b)c`, "", "ac", nil, false},
		{`(?<=a\s\b)c`, "", "a c", []string{"c"}, true},
		{`(?<=\1(😀))x`, "u", "😀😀x", []string{"x", "😀"}, true},
		{`(?<=\1(\u{10400}))x`, "iu", "𐐨𐐀x", []string{"x", "𐐀"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.pat+tt.flags, func(t *testing.T) {
			got, ok := execPattern(t, tt.pat, tt.flags, tt.input, 0)
			if ok != tt.ok || (ok && !reflect.DeepEqual(got, tt.want)) {
				t.Fatalf("got %q %v want %q %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}
func TestLookbehindFuel(t *testing.T) {
	p, err := Compile(`(?<=c(a+)+)b`, "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := DecodeWTF8ToUTF16(strings.Repeat("a", 30) + "b")
	var budget uint64 = 100
	_, _, err = p.FindIndex(u, 30, true, func(n uint64) error {
		if n >= budget {
			return ErrOutOfFuel
		}
		budget -= n
		return nil
	})
	if !errors.Is(err, ErrOutOfFuel) {
		t.Fatalf("expected fuel limit, got %v", err)
	}
	_, _, err = p.FindIndex(u, 30, true, nil)
	if !errors.Is(err, ErrBacktrackLimit) {
		t.Fatalf("expected backtrack limit, got %v", err)
	}
}

func TestLookbehindQuantifierEarlyError(t *testing.T) {
	for _, flags := range []string{"", "u"} {
		for _, pattern := range []string{`(?<=a)+`, `(?<!a)?`, `(?<=a){2}`} {
			if _, err := Compile(pattern, flags); !errors.Is(err, libcm.ErrSyntax) {
				t.Errorf("Compile(%q, %q): got %v", pattern, flags, err)
			}
		}
	}
}

func TestLookbehindConcurrentProgram(t *testing.T) {
	p, err := Compile(`(?<=([ab]+)([bc]+))$`, "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := DecodeWTF8ToUTF16("abc")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				caps, ok, err := p.FindIndex(u, 0, false, nil)
				if err != nil || !ok || !reflect.DeepEqual(caps, []int{3, 3, 0, 1, 1, 3}) {
					t.Errorf("caps %v ok %v err %v", caps, ok, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestLookbehindBoundsNestedLookahead(t *testing.T) {
	p, err := Compile(`(?<=(?=(a+)+c))`, "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := DecodeWTF8ToUTF16(strings.Repeat("a", 30) + "b")
	_, _, err = p.FindIndex(u, 0, true, nil)
	if !errors.Is(err, ErrBacktrackLimit) {
		t.Fatalf("expected bounded nested lookahead, got %v", err)
	}
}

func TestLookbehindUnicodeMidSurrogateStartPos(t *testing.T) {
	// "x😀a" -> UTF-16: [0]='x', [1]=0xD83D, [2]=0xDE00, [3]='a'
	u, _ := DecodeWTF8ToUTF16("x\U0001F600a")

	// Under /uy with startPos=2 (trail surrogate), ES262 aligns startPos to 1 (lead surrogate):
	// (?<=\uD83D) must NOT match the half-surrogate pair.
	pHalf, err := Compile(`(?<=\uD83D)`, "uy")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := pHalf.FindIndex(u, 2, true, nil); err != nil || ok {
		t.Fatalf("expected no match for half-surrogate lookbehind, got ok=%v err=%v", ok, err)
	}

	// (?<=x) aligns to index 1 and matches "" at [1, 1].
	pPrev, err := Compile(`(?<=x)`, "uy")
	if err != nil {
		t.Fatal(err)
	}
	caps, ok, err := pPrev.FindIndex(u, 2, true, nil)
	if err != nil || !ok || !reflect.DeepEqual(caps, []int{1, 1}) {
		t.Fatalf("expected [1 1], got caps=%v ok=%v err=%v", caps, ok, err)
	}

	// (?<=x)\u{1F600} aligns to index 1 and matches [1, 3].
	pFull, err := Compile(`(?<=x)\u{1F600}`, "uy")
	if err != nil {
		t.Fatal(err)
	}
	caps, ok, err = pFull.FindIndex(u, 2, true, nil)
	if err != nil || !ok || !reflect.DeepEqual(caps, []int{1, 3}) {
		t.Fatalf("expected [1 3], got caps=%v ok=%v err=%v", caps, ok, err)
	}
}
