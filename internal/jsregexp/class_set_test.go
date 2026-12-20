package jsregexp

import (
	"reflect"
	"testing"
)

func TestClassSetOperations(t *testing.T) {
	a := normalizeClassSet([]CodeRange{{'a', 'f'}, {'h', 'z'}}, [][]rune{[]rune("ab"), {}, []rune("x"), []rune("ab")})
	b := normalizeClassSet([]CodeRange{{'d', 'j'}, {0x10ffff, 0x10ffff}}, [][]rune{[]rune("ab"), []rune("zz")})
	for _, tc := range []struct {
		name    string
		got     classSet
		ranges  []CodeRange
		strings []string
	}{
		{"union", a.union(b), []CodeRange{{'a', 'z'}, {0x10ffff, 0x10ffff}}, []string{"", "ab", "zz"}},
		{"intersect", a.intersect(b), []CodeRange{{'d', 'f'}, {'h', 'j'}}, []string{"ab"}},
		{"subtract", a.subtract(b), []CodeRange{{'a', 'c'}, {'k', 'z'}}, []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ss []string
			for _, s := range tc.got.strings {
				ss = append(ss, string(s))
			}
			if !reflect.DeepEqual(tc.got.ranges, tc.ranges) || !reflect.DeepEqual(ss, tc.strings) {
				t.Fatalf("got %#v %q", tc.got.ranges, ss)
			}
		})
	}
	if _, ok := a.complement(); ok {
		t.Fatal("complement of string set accepted")
	}
	c, ok := b.subtract(b).complement()
	if !ok || !reflect.DeepEqual(c.ranges, []CodeRange{{0, 0x10ffff}}) {
		t.Fatalf("empty complement: %#v", c)
	}
	c, ok = normalizeClassSet([]CodeRange{{0, 0}, {0x10ffff, 0x10ffff}}, nil).complement()
	if !ok || !reflect.DeepEqual(c.ranges, []CodeRange{{1, 0x10fffe}}) {
		t.Fatalf("boundary complement: %#v", c)
	}
}

func TestClassSetAlgebraExhaustiveSmallDomain(t *testing.T) {
	// Exercise every pair of subsets, including disjoint and touching ranges.
	makeSet := func(bits int) classSet {
		var rs []CodeRange
		for i := 0; i < 8; i++ {
			if bits&(1<<i) != 0 {
				rs = append(rs, CodeRange{uint32(i), uint32(i)})
			}
		}
		return normalizeClassSet(rs, nil)
	}
	contains := func(s classSet, cp uint32) bool {
		for _, r := range s.ranges {
			if r.Lo <= cp && cp <= r.Hi {
				return true
			}
		}
		return false
	}
	for a := 0; a < 256; a++ {
		for b := 0; b < 256; b++ {
			x, y := makeSet(a), makeSet(b)
			u, i, d := x.union(y), x.intersect(y), x.subtract(y)
			for cp := uint32(0); cp < 8; cp++ {
				if contains(u, cp) != ((a|b)&(1<<cp) != 0) || contains(i, cp) != ((a&b)&(1<<cp) != 0) || contains(d, cp) != ((a&^b)&(1<<cp) != 0) {
					t.Fatalf("a=%08b b=%08b cp=%d", a, b, cp)
				}
			}
		}
	}
}

func TestClassSetSimpleFoldBeforeOperations(t *testing.T) {
	lower := normalizeClassSet([]CodeRange{{'a', 'z'}}, [][]rune{[]rune("ab")}).simpleFoldClosure()
	if got := lower.intersect(normalizeClassSet([]CodeRange{{'A', 'Z'}, {0x212a, 0x212a}}, [][]rune{[]rune("AB")}).simpleFoldClosure()); len(got.ranges) < 2 || len(got.strings) != 1 {
		t.Fatalf("folded intersection = %#v", got)
	}
	letters := normalizeClassSet([]CodeRange{{'a', 'z'}}, nil).simpleFoldClosure()
	complement, ok := letters.complement()
	if !ok {
		t.Fatal("unexpected string")
	}
	for _, r := range complement.ranges {
		for _, cp := range []uint32{'a', 'A', 0x212a} {
			if r.Lo <= cp && cp <= r.Hi {
				t.Fatalf("complement includes folded character %x", cp)
			}
		}
	}
	if len(lower.strings) != 1 || !reflect.DeepEqual(lower.strings[0], []rune{rune(Canonicalize('a', true)), rune(Canonicalize('b', true))}) {
		t.Fatalf("folded string = %q", lower.strings)
	}
}
