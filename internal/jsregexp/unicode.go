package jsregexp

import (
	"strings"
	"unicode"
)

// Generated non-Unicode fold groups are sorted by canonical code point.
type foldGroup struct {
	canon      uint32
	start, end int
}

func nonUnicodeFoldMembersFor(canon uint32) []uint32 {
	lo, hi := 0, len(nonUnicodeFoldGroups)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if nonUnicodeFoldGroups[mid].canon < canon {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == len(nonUnicodeFoldGroups) || nonUnicodeFoldGroups[lo].canon != canon {
		return nil
	}
	g := nonUnicodeFoldGroups[lo]
	return nonUnicodeFoldMembers[g.start:g.end]
}

func canonicalizeUnicodeSlow(ch uint32) uint32 {
	if ch > 0x10FFFF || (ch >= 0xD800 && ch <= 0xDFFF) {
		return ch
	}
	cur := rune(ch)
	next := unicode.SimpleFold(cur)
	if next == cur {
		return ch
	}
	for next > cur {
		cur = next
		next = unicode.SimpleFold(cur)
	}
	return uint32(next)
}

func canonicalizeNonUnicode(ch uint32) uint32 {
	if ch < 128 {
		if ch >= 'a' && ch <= 'z' {
			return ch - 'a' + 'A'
		}
		return ch
	}
	if ch > 0xFFFF {
		return ch
	}
	u := uint32(unicode.ToUpper(rune(ch)))
	if u < 128 || u > 0xFFFF {
		return ch
	}
	return u
}

// Canonicalize implements ES262 §22.2.2.8.2 Canonicalize(rer, ch).
func Canonicalize(ch uint32, unicodeMode bool) uint32 {
	if !unicodeMode {
		return canonicalizeNonUnicode(ch)
	}
	if ch < 128 {
		return asciiFoldTable[ch]
	}
	return canonicalizeUnicodeSlow(ch)
}

// AnyFoldMatches calls pred for each character in ch's canonical equivalence
// class under the given unicodeMode, returning true if any call returns true.
func AnyFoldMatches(ch uint32, unicodeMode bool, pred func(uint32) bool) bool {
	if !unicodeMode {
		if ch < 128 {
			if pred(ch) {
				return true
			}
			lower := ch | 0x20
			if lower >= 'a' && lower <= 'z' {
				return pred(ch ^ 0x20)
			}
			return false
		}
		canon := canonicalizeNonUnicode(ch)
		if members := nonUnicodeFoldMembersFor(canon); members != nil {
			for _, m := range members {
				if pred(m) {
					return true
				}
			}
			return false
		}
		return pred(ch)
	}

	if ch > 0x10FFFF || (ch >= 0xD800 && ch <= 0xDFFF) {
		return pred(ch)
	}
	cur := rune(ch)
	for {
		if pred(uint32(cur)) {
			return true
		}
		next := unicode.SimpleFold(cur)
		if next == rune(ch) {
			return false
		}
		cur = next
	}
}

// IsLineTerminator reports whether cp is an ECMAScript LineTerminator
// (\n, \r, \u2028, \u2029).
func IsLineTerminator(cp uint32) bool {
	return cp == '\n' || cp == '\r' || cp == 0x2028 || cp == 0x2029
}

// IsWhiteSpaceOrLineTerm implements ES262 \s (WhiteSpace | LineTerminator).
func IsWhiteSpaceOrLineTerm(cp uint32) bool {
	if cp <= 0x20 {
		return cp == ' ' || cp == '\t' || cp == '\n' || cp == '\v' || cp == '\f' || cp == '\r'
	}
	if cp == 0x00A0 || cp == 0xFEFF || cp == 0x2028 || cp == 0x2029 {
		return true
	}
	if cp > 0x10FFFF {
		return false
	}
	return unicode.Is(unicode.Zs, rune(cp))
}

// IsWordChar implements ES262 WordCharacters(rer) (\w / \b).
func IsWordChar(cp uint32, ignoreCase, unicodeMode bool) bool {
	if (cp >= 'a' && cp <= 'z') || (cp >= 'A' && cp <= 'Z') || (cp >= '0' && cp <= '9') || cp == '_' {
		return true
	}
	if ignoreCase && unicodeMode {
		return cp == 0x017F || cp == 0x212A
	}
	return false
}

// IsRegExpIDStart reports whether cp is valid at the start of an ES262 GroupName.
func IsRegExpIDStart(cp uint32) bool {
	if (cp >= 'a' && cp <= 'z') || (cp >= 'A' && cp <= 'Z') || cp == '$' || cp == '_' {
		return true
	}
	if cp < 128 || cp > 0x10FFFF {
		return false
	}
	r := rune(cp)
	return unicode.IsOneOf([]*unicode.RangeTable{unicode.L, unicode.Nl, unicode.Other_ID_Start}, r) &&
		!unicode.IsOneOf([]*unicode.RangeTable{unicode.Pattern_Syntax, unicode.Pattern_White_Space}, r)
}

// IsRegExpIDPart reports whether cp is valid after the first char of an ES262 GroupName.
func IsRegExpIDPart(cp uint32) bool {
	if IsRegExpIDStart(cp) || (cp >= '0' && cp <= '9') || cp == 0x200C || cp == 0x200D {
		return true
	}
	if cp < 128 || cp > 0x10FFFF {
		return false
	}
	r := rune(cp)
	return unicode.IsOneOf([]*unicode.RangeTable{unicode.Mn, unicode.Mc, unicode.Nd, unicode.Pc, unicode.Other_ID_Continue}, r) &&
		!unicode.IsOneOf([]*unicode.RangeTable{unicode.Pattern_Syntax, unicode.Pattern_White_Space}, r)
}

// UnicodePropMatcher tests whether a code point belongs to a Unicode property.
type UnicodePropMatcher struct {
	Name     string
	Invert   bool
	ranges   []ucdRange
	base     []ucdRange
	extended bool
}

// Matches tests cp against the property WITHOUT applying outer class negation or
// ignoreCase folding (callers apply AnyFoldMatches when ignoreCase is active).
func (m UnicodePropMatcher) Matches(cp uint32) bool {
	if cp > 0x10FFFF {
		return false
	}
	res := ucdContains(m.ranges, cp)
	if m.extended && !ucdContains(ucdOverrides, cp) {
		res = ucdContains(m.base, cp)
	}
	if m.Invert {
		return !res
	}
	return res
}

// ucdRange tables are generated from the Unicode 17.0.0 UCD.
type ucdRange struct{ lo, hi uint32 }

func ucdContains(rs []ucdRange, cp uint32) bool {
	lo, hi := 0, len(rs)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if cp < rs[mid].lo {
			hi = mid
		} else if cp > rs[mid].hi {
			lo = mid + 1
		} else {
			return true
		}
	}
	return false
}

// Sorted static tables avoid maps and closures during property lookup.
type ucdAlias struct{ alias, canonical string }
type ucdNamedRanges struct {
	name   string
	ranges []ucdRange
}

func ucdAliasLookup(a []ucdAlias, key string) string {
	lo, hi := 0, len(a)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if a[mid].alias < key {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(a) && a[lo].alias == key {
		return a[lo].canonical
	}
	return ""
}
func ucdRangeLookup(key string) ([]ucdRange, bool) {
	lo, hi := 0, len(ucdRanges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if ucdRanges[mid].name < key {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(ucdRanges) && ucdRanges[lo].name == key {
		return ucdRanges[lo].ranges, true
	}
	return nil, false
}

// ucdOverrides is a slice header over generated static data.
var ucdOverrides, _ = ucdRangeLookup("scx-overrides")

// LookupUnicodeProperty resolves the exact, case-sensitive ECMAScript aliases.
func LookupUnicodeProperty(expr string, invert bool) (UnicodePropMatcher, bool) {
	var kind, name string
	if eq := strings.IndexByte(expr, '='); eq >= 0 {
		val := expr[eq+1:]
		switch expr[:eq] {
		case "gc", "General_Category":
			kind, name = "gc", ucdAliasLookup(ucdAliasesGC[:], val)
		case "sc", "Script":
			kind, name = "sc", ucdAliasLookup(ucdAliasesSC[:], val)
		case "scx", "Script_Extensions":
			kind, name = "scx", ucdAliasLookup(ucdAliasesSC[:], val)
		default:
			return UnicodePropMatcher{}, false
		}
	} else if n := ucdAliasLookup(ucdAliasesGC[:], expr); n != "" {
		kind, name = "gc", n
	} else if n := ucdAliasLookup(ucdAliasesBIN[:], expr); n != "" {
		kind, name = "bin", n
	}
	if name == "" {
		return UnicodePropMatcher{}, false
	}
	rs, ok := ucdRangeLookup(kind + ":" + name)
	m := UnicodePropMatcher{Name: expr, Invert: invert, ranges: rs}
	if kind == "scx" {
		m.base, ok = ucdRangeLookup("sc:" + name)
		m.extended = true
	}
	if !ok {
		return UnicodePropMatcher{}, false
	}
	return m, true
}
