package jsregexp

import (
	"slices"
	"sort"
	"sync"
	"unicode"
)

// classSet is a normalized set of Unicode code points and strings. Single-code-
// point strings are represented as ranges, not in strings. Empty strings are
// permitted in strings. Set operations do not mutate their operands.
type classSet struct {
	ranges  []CodeRange
	strings [][]rune
	shared  *sharedStringProperty
}

func normalizeClassSet(ranges []CodeRange, stringsIn [][]rune) classSet {
	r := append([]CodeRange(nil), ranges...)
	var ss [][]rune
	for _, s := range stringsIn {
		if len(s) == 1 {
			r = append(r, CodeRange{uint32(s[0]), uint32(s[0])})
		} else {
			ss = append(ss, slices.Clone(s))
		}
	}
	sort.Slice(r, func(i, j int) bool {
		if r[i].Lo == r[j].Lo {
			return r[i].Hi < r[j].Hi
		}
		return r[i].Lo < r[j].Lo
	})
	out := r[:0]
	for _, x := range r {
		if len(out) == 0 || uint64(x.Lo) > uint64(out[len(out)-1].Hi)+1 {
			out = append(out, x)
		} else if x.Hi > out[len(out)-1].Hi {
			out[len(out)-1].Hi = x.Hi
		}
	}
	slices.SortFunc(ss, slices.Compare[[]rune])
	ss = slices.CompactFunc(ss, slices.Equal[[]rune])
	return classSet{ranges: out, strings: ss}
}

func (a classSet) union(b classSet) classSet {
	r := append(slices.Clone(a.ranges), b.ranges...)
	s := append(slices.Clone(a.strings), b.strings...)
	return normalizeClassSet(r, s)
}

func (a classSet) intersect(b classSet) classSet {
	var ranges []CodeRange
	for i, j := 0, 0; i < len(a.ranges) && j < len(b.ranges); {
		x, y := a.ranges[i], b.ranges[j]
		lo, hi := max(x.Lo, y.Lo), min(x.Hi, y.Hi)
		if lo <= hi {
			ranges = append(ranges, CodeRange{lo, hi})
		}
		if x.Hi < y.Hi {
			i++
		} else {
			j++
		}
	}
	var stringsOut [][]rune
	for i, j := 0, 0; i < len(a.strings) && j < len(b.strings); {
		switch c := slices.Compare(a.strings[i], b.strings[j]); {
		case c < 0:
			i++
		case c > 0:
			j++
		default:
			stringsOut = append(stringsOut, a.strings[i])
			i++
			j++
		}
	}
	return normalizeClassSet(ranges, stringsOut)
}

func (a classSet) subtract(b classSet) classSet {
	var ranges []CodeRange
	j := 0
	for _, x := range a.ranges {
		lo := uint64(x.Lo)
		hi := uint64(x.Hi)
		for j < len(b.ranges) && uint64(b.ranges[j].Hi) < lo {
			j++
		}
		for k := j; k < len(b.ranges) && uint64(b.ranges[k].Lo) <= hi; k++ {
			y := b.ranges[k]
			if uint64(y.Lo) > lo {
				ranges = append(ranges, CodeRange{uint32(lo), y.Lo - 1})
			}
			if uint64(y.Hi)+1 > lo {
				lo = uint64(y.Hi) + 1
			}
			if lo > hi {
				break
			}
		}
		if lo <= hi {
			ranges = append(ranges, CodeRange{uint32(lo), uint32(hi)})
		}
	}
	var stringsOut [][]rune
	j = 0
	for _, s := range a.strings {
		for j < len(b.strings) && slices.Compare(b.strings[j], s) < 0 {
			j++
		}
		if j == len(b.strings) || !slices.Equal(s, b.strings[j]) {
			stringsOut = append(stringsOut, s)
		}
	}
	return normalizeClassSet(ranges, stringsOut)
}

// complement rejects sets containing strings; a caller must also enforce the
// grammar's static MayContainStrings early error before evaluating operators.
func (a classSet) complement() (classSet, bool) {
	if len(a.strings) != 0 {
		return classSet{}, false
	}
	return (classSet{ranges: []CodeRange{{0, 0x10ffff}}}).subtract(a), true
}

var (
	foldableCPsOnce sync.Once
	foldableCPs     []uint32
)

func getFoldableCPs() []uint32 {
	foldableCPsOnce.Do(func() {
		cps := make([]uint32, 0, 3072)
		for cp := uint32(0); cp <= 0x10ffff; cp++ {
			if cp >= 0xd800 && cp <= 0xdfff {
				continue
			}
			if unicode.SimpleFold(rune(cp)) != rune(cp) {
				cps = append(cps, cp)
			}
		}
		foldableCPs = cps
	})
	return foldableCPs
}

// simpleFoldClosure closes code point ranges under Unicode simple folding and
// canonicalizes every code point in each string. Call on individual operands
// before applying set operations, not after complement or subtraction.
func (a classSet) simpleFoldClosure() classSet {
	ranges := slices.Clone(a.ranges)
	var foldList []uint32
	for _, span := range a.ranges {
		if span.Hi-span.Lo <= 64 {
			for cp := span.Lo; cp <= span.Hi; cp++ {
				// Surrogates are not Unicode scalar values and fold to themselves.
				if cp >= 0xd800 && cp <= 0xdfff {
					continue
				}
				for f := unicode.SimpleFold(rune(cp)); f != rune(cp); f = unicode.SimpleFold(f) {
					ranges = append(ranges, CodeRange{uint32(f), uint32(f)})
				}
			}
			continue
		}
		if foldList == nil {
			foldList = getFoldableCPs()
		}
		idx, _ := slices.BinarySearch(foldList, span.Lo)
		for ; idx < len(foldList) && foldList[idx] <= span.Hi; idx++ {
			cp := foldList[idx]
			for f := unicode.SimpleFold(rune(cp)); f != rune(cp); f = unicode.SimpleFold(f) {
				ranges = append(ranges, CodeRange{uint32(f), uint32(f)})
			}
		}
	}
	stringsOut := make([][]rune, len(a.strings))
	for i, s := range a.strings {
		stringsOut[i] = make([]rune, len(s))
		for j, r := range s {
			stringsOut[i][j] = rune(Canonicalize(uint32(r), true))
		}
	}
	return normalizeClassSet(ranges, stringsOut)
}

// Entries contain immutable tables. Only set algebra creates new backing arrays.
type sharedStringProperty struct {
	set    classSet
	work   uint64
	folded bool
	tries  [2]func() compiledStringSet
}

var stringPropSets = sync.OnceValue(func() map[string][2]*sharedStringProperty {
	m := make(map[string][2]*sharedStringProperty, len(ucdStringProperties))
	for name, prop := range ucdStringProperties {
		rs := make([]CodeRange, len(prop.ranges))
		for i, r := range prop.ranges {
			rs[i] = CodeRange{Lo: uint32(r[0]), Hi: uint32(r[1])}
		}
		plain := normalizeClassSet(rs, prop.strings)
		var variants [2]*sharedStringProperty
		for i, set := range [2]classSet{plain, plain.simpleFoldClosure()} {
			shared := &sharedStringProperty{set: set, work: set.workSize(), folded: i == 1}
			for dir := range shared.tries {
				shared.tries[dir] = sync.OnceValue(func() compiledStringSet {
					return newCompiledStringSet(&StringSetNode{Ranges: set.ranges, Strings: set.strings, IgnoreCase: shared.folded}, dir == 1)
				})
			}
			variants[i] = shared
		}
		m[name] = variants
	}
	return m
})

func unicodeStringPropertyClassSet(name string, folded bool) (classSet, bool) {
	if _, ok := ucdStringProperties[name]; !ok {
		return classSet{}, false
	}
	variants := stringPropSets()[name]
	shared := variants[0]
	if folded {
		shared = variants[1]
	}
	set := shared.set
	set.shared = shared
	return set, true
}

func (a classSet) workSize() uint64 {
	if a.shared != nil {
		return a.shared.work
	}
	n := uint64(len(a.ranges))
	for _, str := range a.strings {
		n += 1 + uint64(len(str))
	}
	return n
}

func (a classSet) foldWork() uint64 {
	n := a.workSize()
	for _, r := range a.ranges {
		n += min(3000, uint64(r.Hi-r.Lo)+1)
	}
	return n
}

var (
	builtinSetsOnce sync.Once
	csDigit         classSet
	csNonDigit      classSet
	csSpace         classSet
	csNonSpace      classSet
	csWord          classSet
	csNonWord       classSet
	csWordFold      classSet
	csNonWordFold   classSet
)

func initBuiltinClassSets() {
	builtinSetsOnce.Do(func() {
		csDigit = normalizeClassSet([]CodeRange{{'0', '9'}}, nil)
		csNonDigit, _ = csDigit.complement()

		spaceRanges := []CodeRange{
			{0x09, 0x0D},
			{0x20, 0x20},
			{0xA0, 0xA0},
			{0x2028, 0x2029},
			{0xFEFF, 0xFEFF},
		}
		for _, r16 := range unicode.Zs.R16 {
			if r16.Stride == 1 {
				spaceRanges = append(spaceRanges, CodeRange{uint32(r16.Lo), uint32(r16.Hi)})
			} else {
				for cp := uint32(r16.Lo); cp <= uint32(r16.Hi); cp += uint32(r16.Stride) {
					spaceRanges = append(spaceRanges, CodeRange{cp, cp})
				}
			}
		}
		for _, r32 := range unicode.Zs.R32 {
			if r32.Stride == 1 {
				spaceRanges = append(spaceRanges, CodeRange{r32.Lo, r32.Hi})
			} else {
				for cp := r32.Lo; cp <= r32.Hi; cp += r32.Stride {
					spaceRanges = append(spaceRanges, CodeRange{cp, cp})
				}
			}
		}
		csSpace = normalizeClassSet(spaceRanges, nil)
		csNonSpace, _ = csSpace.complement()

		csWord = normalizeClassSet([]CodeRange{
			{'0', '9'},
			{'A', 'Z'},
			{'_', '_'},
			{'a', 'z'},
		}, nil)
		csNonWord, _ = csWord.complement()

		csWordFold = normalizeClassSet([]CodeRange{
			{'0', '9'},
			{'A', 'Z'},
			{'_', '_'},
			{'a', 'z'},
			{0x017F, 0x017F},
			{0x212A, 0x212A},
		}, nil)
		csNonWordFold, _ = csWordFold.complement()
	})
}

func builtinClassSet(kind BuiltinClassKind, ignoreCase bool) classSet {
	initBuiltinClassSets()
	switch kind {
	case ClassDigit:
		return csDigit
	case ClassNonDigit:
		return csNonDigit
	case ClassSpace:
		return csSpace
	case ClassNonSpace:
		return csNonSpace
	case ClassWord:
		if ignoreCase {
			return csWordFold
		}
		return csWord
	case ClassNonWord:
		if ignoreCase {
			return csNonWordFold
		}
		return csNonWord
	}
	return classSet{}
}

func ucdRangesToClassSet(rs []ucdRange) classSet {
	out := make([]CodeRange, len(rs))
	for i, r := range rs {
		out[i] = CodeRange{Lo: r.lo, Hi: r.hi}
	}
	return normalizeClassSet(out, nil)
}

func (m UnicodePropMatcher) toClassSet() classSet {
	var cs classSet
	if m.extended {
		overrides := ucdRangesToClassSet(ucdOverrides)
		base := ucdRangesToClassSet(m.base)
		ext := ucdRangesToClassSet(m.ranges)
		cs = base.subtract(overrides).union(ext.intersect(overrides))
	} else {
		cs = ucdRangesToClassSet(m.ranges)
	}
	if m.Invert {
		cs, _ = cs.complement()
	}
	return cs
}
