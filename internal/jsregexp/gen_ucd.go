//go:build ignore

// Generate Unicode property tables with: go run gen_ucd.go
// Input: the Unicode 17.0.0 UCD staged in ../../.ucd-17.0.0.
package main

import (
	"bufio"
	"fmt"
	"go/format"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

type rng struct{ lo, hi int }

var sets = map[string][]rng{}
var aliases = map[string]map[string]string{"gc": {}, "sc": {}, "bin": {}}

const max = 0x10ffff

var allowed = strings.Fields(`ASCII ASCII_Hex_Digit Alphabetic Any Assigned Bidi_Control Bidi_Mirrored Case_Ignorable Cased Changes_When_Casefolded Changes_When_Casemapped Changes_When_Lowercased Changes_When_NFKC_Casefolded Changes_When_Titlecased Changes_When_Uppercased Dash Default_Ignorable_Code_Point Deprecated Diacritic Emoji Emoji_Component Emoji_Modifier Emoji_Modifier_Base Emoji_Presentation Extended_Pictographic Extender Grapheme_Base Grapheme_Extend Hex_Digit IDS_Binary_Operator IDS_Trinary_Operator ID_Continue ID_Start Ideographic Join_Control Logical_Order_Exception Lowercase Math Noncharacter_Code_Point Pattern_Syntax Pattern_White_Space Quotation_Mark Radical Regional_Indicator Sentence_Terminal Soft_Dotted Terminal_Punctuation Unified_Ideograph Uppercase Variation_Selector White_Space XID_Continue XID_Start`)

func lines(file string, fn func([]string)) {
	f, e := os.Open("../../.ucd-17.0.0/" + file)
	if e != nil {
		panic(e)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(strings.SplitN(s.Text(), "#", 2)[0])
		if line == "" {
			continue
		}
		fields := strings.Split(line, ";")
		for i := range fields {
			fields[i] = strings.TrimSpace(fields[i])
		}
		fn(fields)
	}
	if e := s.Err(); e != nil {
		panic(e)
	}
}
func num(s string) int {
	n, e := strconv.ParseInt(s, 16, 32)
	if e != nil {
		panic(e)
	}
	return int(n)
}
func span(s string) rng {
	p := strings.Split(s, "..")
	a := num(p[0])
	if len(p) > 1 {
		return rng{a, num(p[1])}
	}
	return rng{a, a}
}
func add(key string, r rng) { sets[key] = append(sets[key], r) }
func merge(a []rng) []rng {
	sort.Slice(a, func(i, j int) bool { return a[i].lo < a[j].lo })
	var out []rng
	for _, r := range a {
		if len(out) > 0 && r.lo <= out[len(out)-1].hi+1 {
			if r.hi > out[len(out)-1].hi {
				out[len(out)-1].hi = r.hi
			}
		} else {
			out = append(out, r)
		}
	}
	return out
}
func complement(a []rng) []rng {
	a = merge(a)
	var out []rng
	n := 0
	for _, r := range a {
		if n < r.lo {
			out = append(out, rng{n, r.lo - 1})
		}
		n = r.hi + 1
	}
	if n <= max {
		out = append(out, rng{n, max})
	}
	return out
}
func main() {
	if unicode.Version != "17.0.0" {
		panic("generator requires Go Unicode 17.0.0")
	}
	for _, n := range allowed {
		aliases["bin"][n] = n
	}
	lines("PropertyAliases.txt", func(f []string) {
		if len(f) < 2 {
			return
		}
		name := f[1]
		if _, ok := aliases["bin"][name]; ok {
			for _, a := range f {
				if a != "" {
					aliases["bin"][a] = name
				}
			}
		}
	})
	lines("PropertyValueAliases.txt", func(f []string) {
		if len(f) < 3 {
			return
		}
		kind := f[0]
		if kind != "gc" && kind != "sc" {
			return
		}
		name := f[1]
		if kind == "sc" {
			name = f[2]
		}
		for _, a := range f[1:] {
			if a != "" {
				aliases[kind][a] = name
			}
		}
	})
	for _, file := range []string{"DerivedCoreProperties.txt", "DerivedNormalizationProps.txt", "PropList.txt", "emoji-data.txt"} {
		lines(file, func(f []string) {
			if len(f) < 2 {
				return
			}
			if _, ok := aliases["bin"][f[1]]; ok {
				add("bin:"+f[1], span(f[0]))
			}
		})
	}
	add("bin:ASCII", rng{0, 127})
	add("bin:Any", rng{0, max})
	var first int
	lines("UnicodeData.txt", func(f []string) {
		if len(f) < 10 {
			panic("bad UnicodeData")
		}
		cp := num(f[0])
		if strings.HasSuffix(f[1], ", First>") {
			first = cp
			return
		}
		r := rng{cp, cp}
		if strings.HasSuffix(f[1], ", Last>") {
			r.lo = first
		}
		cat := f[2]
		add("gc:"+cat, r)
		add("assigned", r)
		if f[9] == "Y" {
			add("bin:Bidi_Mirrored", r)
		}
	})
	sets["gc:Cn"] = complement(sets["assigned"])
	sets["bin:Assigned"] = merge(sets["assigned"])
	delete(sets, "assigned")
	for _, g := range []string{"L", "M", "N", "P", "S", "Z", "C", "LC"} {
		for k, v := range sets {
			if !strings.HasPrefix(k, "gc:") {
				continue
			}
			cat := strings.TrimPrefix(k, "gc:")
			if len(cat) != 2 {
				continue
			}
			if (g == "LC" && (cat == "Lu" || cat == "Ll" || cat == "Lt")) || (g != "LC" && strings.HasPrefix(cat, g)) {
				sets["gc:"+g] = append(sets["gc:"+g], v...)
			}
		}
	}
	lines("Scripts.txt", func(f []string) { add("sc:"+f[1], span(f[0])); add("knownscripts", span(f[0])) })
	sets["sc:Unknown"] = complement(sets["knownscripts"])
	delete(sets, "knownscripts")
	// Some valid script values have no code points with that Script value.
	// They still need an empty table so their aliases remain valid syntax.
	for _, name := range aliases["sc"] {
		key := "sc:" + name
		if _, ok := sets[key]; !ok {
			sets[key] = nil
		}
	}
	lines("ScriptExtensions.txt", func(f []string) {
		r := span(f[0])
		add("scx-overrides", r)
		for _, s := range strings.Fields(f[1]) {
			name, ok := aliases["sc"][s]
			if !ok {
				panic(s)
			}
			add("scx:"+name, r)
		}
	})
	// UTS #51 sequence files list either a singleton/range or a sequence.
	// Keep single code points separate from strings for ClassSet operations.
	type stringProperty struct {
		ranges  []rng
		strings map[string]struct{}
	}
	propertyNames := []string{"Basic_Emoji", "Emoji_Keycap_Sequence", "RGI_Emoji_Modifier_Sequence", "RGI_Emoji_Flag_Sequence", "RGI_Emoji_Tag_Sequence", "RGI_Emoji_ZWJ_Sequence", "RGI_Emoji"}
	props := make(map[string]*stringProperty)
	for _, name := range propertyNames {
		props[name] = &stringProperty{strings: make(map[string]struct{})}
	}
	for _, file := range []string{"emoji-sequences.txt", "emoji-zwj-sequences.txt"} {
		lines(file, func(f []string) {
			if len(f) < 2 {
				panic("invalid emoji sequence")
			}
			p, ok := props[f[1]]
			if !ok || f[1] == "RGI_Emoji" {
				panic("unexpected emoji property: " + f[1])
			}
			parts := strings.Fields(f[0])
			if len(parts) == 1 {
				r := span(parts[0])
				p.ranges = append(p.ranges, r)
				props["RGI_Emoji"].ranges = append(props["RGI_Emoji"].ranges, r)
			} else {
				var runes []rune
				for _, part := range parts {
					runes = append(runes, rune(num(part)))
				}
				p.strings[string(runes)] = struct{}{}
				props["RGI_Emoji"].strings[string(runes)] = struct{}{}
			}
		})
	}
	var b strings.Builder
	b.WriteString("// Code generated from Unicode 17.0.0 UCD by gen_ucd.go; DO NOT EDIT.\npackage jsregexp\n\n")
	// Strings use rune slices so consumers need no runtime UTF-8 decoding.
	b.WriteString("var ucdStringProperties = map[string]struct{ ranges [][2]rune; strings [][]rune }{\n")
	for _, name := range propertyNames {
		p := props[name]
		fmt.Fprintf(&b, "%q: {ranges: [][2]rune{", name)
		for _, r := range merge(p.ranges) {
			fmt.Fprintf(&b, "{0x%X,0x%X},", r.lo, r.hi)
		}
		b.WriteString("}, strings: [][]rune{\n")
		var seqs []string
		for seq := range p.strings {
			seqs = append(seqs, seq)
		}
		sort.Strings(seqs)
		for _, seq := range seqs {
			b.WriteString("{")
			for _, r := range seq {
				fmt.Fprintf(&b, "0x%X,", r)
			}
			b.WriteString("},\n")
		}
		b.WriteString("}},\n")
	}
	b.WriteString("}\n")
	keys := make([]string, 0, len(sets))
	for k := range sets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString("var ucdRanges = [...]ucdNamedRanges{\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "{%q, []ucdRange{", k)
		for _, r := range merge(sets[k]) {
			fmt.Fprintf(&b, "{0x%X,0x%X},", r.lo, r.hi)
		}
		b.WriteString("}},\n")
	}
	b.WriteString("}\n")
	for _, kind := range []string{"gc", "sc", "bin"} {
		fmt.Fprintf(&b, "var ucdAliases%s = [...]ucdAlias{\n", strings.ToUpper(kind))
		keys = keys[:0]
		for k := range aliases[kind] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "{%q,%q},\n", k, aliases[kind][k])
		}
		b.WriteString("}\n")
	}
	// Build the legacy non-Unicode fold equivalence groups at generation time,
	// using the same Unicode version as the property data.
	groups := map[rune][]rune{}
	for c := rune(0x80); c <= 0xffff; c++ {
		u := unicode.ToUpper(c)
		if u < 128 || u > 0xffff {
			u = c
		}
		groups[u] = append(groups[u], c)
	}
	foldKeys := make([]int, 0, len(groups))
	for k, members := range groups {
		if len(members) > 1 {
			foldKeys = append(foldKeys, int(k))
		}
	}
	sort.Ints(foldKeys)
	b.WriteString("var nonUnicodeFoldGroups = [...]foldGroup{\n")
	offset := 0
	for _, k := range foldKeys {
		members := groups[rune(k)]
		fmt.Fprintf(&b, "{0x%X,%d,%d},\n", k, offset, offset+len(members))
		offset += len(members)
	}
	b.WriteString("}\nvar nonUnicodeFoldMembers = [...]uint32{\n")
	for _, k := range foldKeys {
		for _, m := range groups[rune(k)] {
			fmt.Fprintf(&b, "0x%X,", m)
		}
	}
	b.WriteString("}\nvar asciiFoldTable = [128]uint32{\n")
	for c := rune(0); c < 128; c++ {
		cur := c
		next := unicode.SimpleFold(cur)
		if next != cur {
			for next > cur {
				cur = next
				next = unicode.SimpleFold(cur)
			}
		}
		fmt.Fprintf(&b, "0x%X,", next)
	}
	b.WriteString("}\n")
	out, e := format.Source([]byte(b.String()))
	if e != nil {
		panic(e)
	}
	if e = os.WriteFile("unicode_ucd_gen.go", out, 0644); e != nil {
		panic(e)
	}
}
