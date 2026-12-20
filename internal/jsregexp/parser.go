package jsregexp

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/mjabbur/libcm"
)

// ParseFlags validates ECMAScript RegExp flags and returns canonicalized Flags.
func ParseFlags(flags string) (Flags, error) {
	var f Flags
	var seen [128]bool
	for i := 0; i < len(flags); i++ {
		c := flags[i]
		if c >= 128 {
			return Flags{}, fmt.Errorf("%w: invalid regular expression flag %q", libcm.ErrSyntax, c)
		}
		if seen[c] {
			return Flags{}, fmt.Errorf("%w: duplicate regular expression flag %q", libcm.ErrSyntax, c)
		}
		seen[c] = true
		switch c {
		case 'd':
			f.HasIndices = true
		case 'g':
			f.Global = true
		case 'i':
			f.IgnoreCase = true
		case 'm':
			f.Multiline = true
		case 's':
			f.DotAll = true
		case 'u':
			f.Unicode = true
		case 'v':
			f.UnicodeSets = true
		case 'y':
			f.Sticky = true
		default:
			return Flags{}, fmt.Errorf("%w: invalid regular expression flag %q", libcm.ErrSyntax, c)
		}
	}
	if f.Unicode && f.UnicodeSets {
		return Flags{}, fmt.Errorf("%w: regular expression flags u and v are mutually exclusive", libcm.ErrSyntax)
	}
	const order = "dgimsuvy"
	var sb strings.Builder
	for i := 0; i < len(order); i++ {
		if seen[order[i]] {
			sb.WriteByte(order[i])
		}
	}
	f.Canonical = sb.String()
	return f, nil
}

// Validate checks that pattern and flags form a valid, supported ECMAScript RegExp.
func Validate(pattern, flags string) error {
	_, err := Compile(pattern, flags)
	return err
}

// Parse parses an ECMAScript RegExp pattern and flags into an AST.
func Parse(pattern, flags string) (*Pattern, error) {
	return parse(pattern, flags, &compileWork{})
}

// MaxPatternBytes applies equally to literals and dynamically constructed regexps.
const MaxPatternBytes = 64 * 1024

const maxCompileWork = 2 << 20

var errCompileWork = fmt.Errorf("%w: RegExp compile work limit exceeded", libcm.ErrSyntax)

type compileWork struct {
	used uint64
	fuel fuelMeter
}

func (w *compileWork) charge(n uint64) error {
	if n > maxCompileWork-w.used {
		return errCompileWork
	}
	w.used += n
	return w.fuel.charge(n)
}

func parse(pattern, flags string, work *compileWork) (*Pattern, error) {
	if len(pattern) > MaxPatternBytes {
		return nil, fmt.Errorf("%w: RegExp pattern exceeds maximum length", libcm.ErrSyntax)
	}
	f, err := ParseFlags(flags)
	if err != nil {
		return nil, err
	}
	if err := work.charge(16 + 8*uint64(len(pattern))); err != nil {
		return nil, err
	}
	u16, _ := DecodeWTF8ToUTF16(pattern)
	numCaps, namedPre, hasNamed := prescanCaptures(u16, f.UnicodeSets)
	p := &parser{
		work:           work,
		u16:            u16,
		flags:          f,
		numCaptures:    numCaps,
		namedPre:       namedPre,
		hasNamedGroups: hasNamed,
	}
	mods := Modifiers{
		IgnoreCase: f.IgnoreCase,
		Multiline:  f.Multiline,
		DotAll:     f.DotAll,
	}
	root, err := p.parseDisjunction(0, mods)
	if err != nil {
		return nil, err
	}
	if p.pos != len(p.u16) {
		return nil, fmt.Errorf("%w: unexpected ')' in RegExp", libcm.ErrSyntax)
	}
	var groupNames []string
	var groupIndex map[string]int
	groupIndices := p.namedPre
	if _, err := validateCaptureNames(root); err != nil {
		return nil, err
	}
	if len(p.groupIndex) > 0 {
		groupNames = make([]string, p.nextCapture)
		for name, indices := range groupIndices {
			for _, idx := range indices {
				if idx >= 1 && idx <= len(groupNames) {
					groupNames[idx-1] = name
				}
			}
		}
		groupIndex = p.groupIndex
	}
	return &Pattern{
		Flags:        f,
		NumCaptures:  p.nextCapture,
		GroupNames:   groupNames,
		GroupIndex:   groupIndex,
		GroupIndices: groupIndices,
		Root:         root,
	}, nil
}

func prescanCaptures(u16 []uint16, unicodeSets bool) (count int, named map[string][]int, hasNamed bool) {
	classDepth := 0
	for i := 0; i < len(u16); i++ {
		c := u16[i]
		if c == '\\' {
			i++
			continue
		}
		if classDepth > 0 {
			if c == ']' {
				classDepth--
			} else if unicodeSets && c == '[' {
				classDepth++
			}
			continue
		}
		if c == '[' {
			classDepth = 1
			continue
		}
		if c == '(' {
			if i+1 < len(u16) && u16[i+1] == '?' {
				if i+2 < len(u16) && u16[i+2] == '<' && (i+3 >= len(u16) || (u16[i+3] != '=' && u16[i+3] != '!')) {
					count++
					hasNamed = true
					if name, _, ok := parseGroupNameAt(u16, i+3); ok {
						if named == nil {
							named = make(map[string][]int)
						}
						named[name] = append(named[name], count)
					}
				}
				continue
			}
			count++
		}
	}
	return count, named, hasNamed
}

func parseGroupNameAt(u16 []uint16, start int) (string, int, bool) {
	if start >= len(u16) {
		return "", 0, false
	}
	var sb strings.Builder
	i := start
	first := true
	for i < len(u16) {
		c := u16[i]
		if c == '>' {
			if first {
				return "", 0, false
			}
			return sb.String(), i + 1, true
		}
		var cp uint32
		if c == '\\' {
			if i+1 >= len(u16) || u16[i+1] != 'u' {
				return "", 0, false
			}
			if i+2 < len(u16) && u16[i+2] == '{' {
				end := i + 3
				for end < len(u16) && u16[end] != '}' {
					// The capture prescan can encounter many malformed names.
					// Stop at the first non-hex character instead of scanning
					// the remainder of the pattern once per capture.
					if _, ok := parseHexU16(u16[end : end+1]); !ok {
						return "", 0, false
					}
					end++
				}
				if end >= len(u16) || end == i+3 {
					return "", 0, false
				}
				v, ok := parseHexU16(u16[i+3 : end])
				if !ok || v > 0x10FFFF {
					return "", 0, false
				}
				cp = v
				i = end + 1
			} else if i+5 < len(u16) {
				h1, ok := parseHexU16(u16[i+2 : i+6])
				if !ok {
					return "", 0, false
				}
				i += 6
				if h1 >= 0xD800 && h1 <= 0xDBFF && i+5 < len(u16) && u16[i] == '\\' && u16[i+1] == 'u' {
					if h2, ok2 := parseHexU16(u16[i+2 : i+6]); ok2 && h2 >= 0xDC00 && h2 <= 0xDFFF {
						cp = 0x10000 + ((h1 - 0xD800) << 10) + (h2 - 0xDC00)
						i += 6
					} else {
						return "", 0, false
					}
				} else {
					cp = h1
				}
			} else {
				return "", 0, false
			}
		} else {
			cpx, w := DecodeCodePointAt(u16, i, true)
			cp = cpx
			i += w
		}
		if first {
			if !IsRegExpIDStart(cp) {
				return "", 0, false
			}
			first = false
		} else if !IsRegExpIDPart(cp) {
			return "", 0, false
		}
		sb.WriteRune(rune(cp))
	}
	return "", 0, false
}

type parser struct {
	work           *compileWork
	u16            []uint16
	pos            int
	flags          Flags
	numCaptures    int
	nextCapture    int
	namedPre       map[string][]int
	hasNamedGroups bool
	groupIndex     map[string]int
}

func (p *parser) parseDisjunction(depth int, mods Modifiers) (Node, error) {
	if depth > maxPatternDepth {
		return nil, fmt.Errorf("%w: RegExp nesting depth exceeds %d", libcm.ErrSyntax, maxPatternDepth)
	}
	var alts []Node
	for {
		seq, err := p.parseAlternative(depth, mods)
		if err != nil {
			return nil, err
		}
		alts = append(alts, seq)
		if p.pos < len(p.u16) && p.u16[p.pos] == '|' {
			p.pos++
			continue
		}
		break
	}
	if len(alts) == 1 {
		return alts[0], nil
	}
	return &DisjunctionNode{Alts: alts}, nil
}

func (p *parser) parseAlternative(depth int, mods Modifiers) (Node, error) {
	var items []Node
	for p.pos < len(p.u16) {
		c := p.u16[p.pos]
		if c == '|' || c == ')' {
			break
		}
		atom, quantifiable, isAssertion, err := p.parseAtom(depth, mods)
		if err != nil {
			return nil, err
		}
		if p.pos < len(p.u16) {
			minQ, maxQ, greedy, hasQ, err := p.tryParseQuantifier()
			if err != nil {
				return nil, err
			}
			if hasQ {
				if !quantifiable || (isAssertion && p.flags.FullUnicode()) {
					return nil, fmt.Errorf("%w: quantifier on non-quantifiable RegExp atom", libcm.ErrSyntax)
				}
				atom = &QuantifierNode{
					Body:   atom,
					Min:    minQ,
					Max:    maxQ,
					Greedy: greedy,
				}
			}
		}
		items = append(items, atom)
	}
	if len(items) == 0 {
		return &EmptyNode{}, nil
	}
	if len(items) == 1 {
		return items[0], nil
	}
	return &SeqNode{Items: items}, nil
}

func (p *parser) parseAtom(depth int, mods Modifiers) (node Node, quantifiable bool, isAssertion bool, err error) {
	c := p.u16[p.pos]
	switch c {
	case '^':
		p.pos++
		return &AnchorNode{Kind: AnchorStart, Mods: mods}, false, true, nil
	case '$':
		p.pos++
		return &AnchorNode{Kind: AnchorEnd, Mods: mods}, false, true, nil
	case '.':
		p.pos++
		return &DotNode{Mods: mods}, true, false, nil
	case '*', '+', '?':
		return nil, false, false, fmt.Errorf("%w: nothing to repeat in RegExp", libcm.ErrSyntax)
	case '{':
		save := p.pos
		_, _, _, ok, qErr := p.tryParseQuantifier()
		if qErr != nil {
			return nil, false, false, qErr
		}
		if ok {
			return nil, false, false, fmt.Errorf("%w: nothing to repeat in RegExp", libcm.ErrSyntax)
		}
		p.pos = save
		if p.flags.FullUnicode() {
			return nil, false, false, fmt.Errorf("%w: lone '{' in unicode RegExp", libcm.ErrSyntax)
		}
		p.pos++
		return &LiteralNode{CP: '{', Mods: mods}, true, false, nil
	case '}', ']':
		if p.flags.FullUnicode() {
			return nil, false, false, fmt.Errorf("%w: lone syntax character %q in unicode RegExp", libcm.ErrSyntax, rune(c))
		}
		p.pos++
		return &LiteralNode{CP: uint32(c), Mods: mods}, true, false, nil
	case '[':
		cls, err := p.parseClass(depth, mods)
		if err != nil {
			return nil, false, false, err
		}
		return cls, true, false, nil
	case '(':
		return p.parseGroup(depth, mods)
	case '\\':
		return p.parseOutsideEscape(mods)
	default:
		cp, width := DecodeCodePointAt(p.u16, p.pos, p.flags.FullUnicode())
		p.pos += width
		return &LiteralNode{CP: cp, Mods: mods}, true, false, nil
	}
}

func (p *parser) parseGroup(depth int, mods Modifiers) (Node, bool, bool, error) {
	p.pos++ // skip '('
	if p.pos >= len(p.u16) {
		return nil, false, false, fmt.Errorf("%w: unterminated group in RegExp", libcm.ErrSyntax)
	}
	if p.u16[p.pos] == '?' {
		p.pos++
		if p.pos >= len(p.u16) {
			return nil, false, false, fmt.Errorf("%w: unterminated group in RegExp", libcm.ErrSyntax)
		}
		c2 := p.u16[p.pos]
		switch c2 {
		case ':':
			p.pos++
			body, err := p.parseDisjunction(depth+1, mods)
			if err != nil {
				return nil, false, false, err
			}
			if p.pos >= len(p.u16) || p.u16[p.pos] != ')' {
				return nil, false, false, fmt.Errorf("%w: unterminated group in RegExp", libcm.ErrSyntax)
			}
			p.pos++
			return &GroupNode{CaptureIndex: 0, Body: body}, true, false, nil

		case '=', '!':
			neg := c2 == '!'
			p.pos++
			body, err := p.parseDisjunction(depth+1, mods)
			if err != nil {
				return nil, false, false, err
			}
			if p.pos >= len(p.u16) || p.u16[p.pos] != ')' {
				return nil, false, false, fmt.Errorf("%w: unterminated lookahead in RegExp", libcm.ErrSyntax)
			}
			p.pos++
			return &LookaheadNode{Negative: neg, Body: body}, true, true, nil

		case '<':
			if p.pos+1 < len(p.u16) && (p.u16[p.pos+1] == '=' || p.u16[p.pos+1] == '!') {
				neg := p.u16[p.pos+1] == '!'
				p.pos += 2
				body, err := p.parseDisjunction(depth+1, mods)
				if err != nil {
					return nil, false, false, err
				}
				if p.pos >= len(p.u16) || p.u16[p.pos] != ')' {
					return nil, false, false, fmt.Errorf("%w: unterminated lookbehind in RegExp", libcm.ErrSyntax)
				}
				p.pos++
				return &LookbehindNode{Negative: neg, Body: body}, false, true, nil
			}
			// Named capturing group (?<name>...)
			p.pos++
			name, endPos, ok := parseGroupNameAt(p.u16, p.pos)
			if !ok {
				return nil, false, false, fmt.Errorf("%w: invalid named capturing group in RegExp", libcm.ErrSyntax)
			}
			p.pos = endPos
			if p.groupIndex == nil {
				p.groupIndex = make(map[string]int)
			}

			p.nextCapture++
			capIdx := p.nextCapture
			if _, exists := p.groupIndex[name]; !exists {
				p.groupIndex[name] = capIdx
			}
			body, err := p.parseDisjunction(depth+1, mods)
			if err != nil {
				return nil, false, false, err
			}
			if p.pos >= len(p.u16) || p.u16[p.pos] != ')' {
				return nil, false, false, fmt.Errorf("%w: unterminated named capturing group in RegExp", libcm.ErrSyntax)
			}
			p.pos++
			return &GroupNode{CaptureIndex: capIdx, Name: name, Body: body}, true, false, nil

		case 'i', 'm', 's', '-':
			childMods, err := p.parseInlineModifiers(mods)
			if err != nil {
				return nil, false, false, err
			}
			body, err := p.parseDisjunction(depth+1, childMods)
			if err != nil {
				return nil, false, false, err
			}
			if p.pos >= len(p.u16) || p.u16[p.pos] != ')' {
				return nil, false, false, fmt.Errorf("%w: unterminated modifier group in RegExp", libcm.ErrSyntax)
			}
			p.pos++
			return &GroupNode{CaptureIndex: 0, Body: body}, true, false, nil

		default:
			return nil, false, false, fmt.Errorf("%w: invalid group '(?%c' in RegExp", libcm.ErrSyntax, rune(c2))
		}
	}

	p.nextCapture++
	capIdx := p.nextCapture
	body, err := p.parseDisjunction(depth+1, mods)
	if err != nil {
		return nil, false, false, err
	}
	if p.pos >= len(p.u16) || p.u16[p.pos] != ')' {
		return nil, false, false, fmt.Errorf("%w: unterminated capturing group in RegExp", libcm.ErrSyntax)
	}
	p.pos++
	return &GroupNode{CaptureIndex: capIdx, Body: body}, true, false, nil
}

func (p *parser) parseInlineModifiers(parent Modifiers) (Modifiers, error) {
	var addMask, remMask uint8
	seenDash := false
	foundColon := false
	for p.pos < len(p.u16) {
		c := p.u16[p.pos]
		if c == ':' {
			foundColon = true
			p.pos++
			break
		}
		if c == '-' {
			if seenDash {
				return Modifiers{}, fmt.Errorf("%w: duplicate '-' in RegExp modifiers", libcm.ErrSyntax)
			}
			seenDash = true
			p.pos++
			continue
		}
		var bit uint8
		switch c {
		case 'i':
			bit = 1
		case 'm':
			bit = 2
		case 's':
			bit = 4
		default:
			return Modifiers{}, fmt.Errorf("%w: invalid RegExp modifier %q", libcm.ErrSyntax, rune(c))
		}
		if !seenDash {
			if (addMask & bit) != 0 {
				return Modifiers{}, fmt.Errorf("%w: duplicate RegExp modifier %q", libcm.ErrSyntax, rune(c))
			}
			addMask |= bit
		} else {
			if (remMask & bit) != 0 {
				return Modifiers{}, fmt.Errorf("%w: duplicate RegExp modifier %q", libcm.ErrSyntax, rune(c))
			}
			remMask |= bit
		}
		p.pos++
	}
	if !foundColon {
		return Modifiers{}, fmt.Errorf("%w: missing ':' in RegExp modifiers", libcm.ErrSyntax)
	}
	if addMask == 0 && remMask == 0 {
		return Modifiers{}, fmt.Errorf("%w: empty RegExp modifiers", libcm.ErrSyntax)
	}
	if (addMask & remMask) != 0 {
		return Modifiers{}, fmt.Errorf("%w: conflicting RegExp modifiers", libcm.ErrSyntax)
	}
	out := parent
	if (addMask & 1) != 0 {
		out.IgnoreCase = true
	} else if (remMask & 1) != 0 {
		out.IgnoreCase = false
	}
	if (addMask & 2) != 0 {
		out.Multiline = true
	} else if (remMask & 2) != 0 {
		out.Multiline = false
	}
	if (addMask & 4) != 0 {
		out.DotAll = true
	} else if (remMask & 4) != 0 {
		out.DotAll = false
	}
	return out, nil
}

func (p *parser) tryParseQuantifier() (minQ uint64, maxQ int64, greedy bool, ok bool, err error) {
	if p.pos >= len(p.u16) {
		return 0, 0, true, false, nil
	}
	switch p.u16[p.pos] {
	case '*':
		p.pos++
		minQ, maxQ = 0, -1
		ok = true
	case '+':
		p.pos++
		minQ, maxQ = 1, -1
		ok = true
	case '?':
		p.pos++
		minQ, maxQ = 0, 1
		ok = true
	case '{':
		save := p.pos
		j := p.pos + 1
		if j >= len(p.u16) || p.u16[j] < '0' || p.u16[j] > '9' {
			if p.flags.FullUnicode() {
				return 0, 0, false, false, fmt.Errorf("%w: invalid quantifier '{' in unicode RegExp", libcm.ErrSyntax)
			}
			p.pos = save
			return 0, 0, true, false, nil
		}
		minStart := j
		for j < len(p.u16) && p.u16[j] >= '0' && p.u16[j] <= '9' {
			j++
		}
		if j >= len(p.u16) {
			if p.flags.FullUnicode() {
				return 0, 0, false, false, fmt.Errorf("%w: unterminated quantifier '{' in unicode RegExp", libcm.ErrSyntax)
			}
			p.pos = save
			return 0, 0, true, false, nil
		}
		minStr := u16ASCII(p.u16[minStart:j])
		if p.u16[j] == '}' {
			minV := parseSatUint64(minStr)
			var maxV int64
			if minV > math.MaxInt64 {
				maxV = math.MaxInt64
			} else {
				maxV = int64(minV)
			}
			p.pos = j + 1
			minQ, maxQ = minV, maxV
			ok = true
		} else if p.u16[j] == ',' {
			j++
			if j >= len(p.u16) {
				if p.flags.FullUnicode() {
					return 0, 0, false, false, fmt.Errorf("%w: unterminated quantifier '{' in unicode RegExp", libcm.ErrSyntax)
				}
				p.pos = save
				return 0, 0, true, false, nil
			}
			if p.u16[j] == '}' {
				minQ = parseSatUint64(minStr)
				maxQ = -1
				p.pos = j + 1
				ok = true
			} else {
				maxStart := j
				for j < len(p.u16) && p.u16[j] >= '0' && p.u16[j] <= '9' {
					j++
				}
				if j >= len(p.u16) || p.u16[j] != '}' || j == maxStart {
					if p.flags.FullUnicode() {
						return 0, 0, false, false, fmt.Errorf("%w: invalid quantifier '{' in unicode RegExp", libcm.ErrSyntax)
					}
					p.pos = save
					return 0, 0, true, false, nil
				}
				maxStr := u16ASCII(p.u16[maxStart:j])
				if decimalGreater(minStr, maxStr) {
					return 0, 0, false, false, fmt.Errorf("%w: quantifier range out of order in RegExp", libcm.ErrSyntax)
				}
				minQ = parseSatUint64(minStr)
				maxU := parseSatUint64(maxStr)
				if maxU > math.MaxInt64 {
					maxQ = math.MaxInt64
				} else {
					maxQ = int64(maxU)
				}
				p.pos = j + 1
				ok = true
			}
		} else {
			if p.flags.FullUnicode() {
				return 0, 0, false, false, fmt.Errorf("%w: invalid quantifier '{' in unicode RegExp", libcm.ErrSyntax)
			}
			p.pos = save
			return 0, 0, true, false, nil
		}
	default:
		return 0, 0, true, false, nil
	}

	greedy = true
	if p.pos < len(p.u16) && p.u16[p.pos] == '?' {
		greedy = false
		p.pos++
	}
	return minQ, maxQ, greedy, true, nil
}

func u16ASCII(s []uint16) string {
	b := make([]byte, len(s))
	for i, u := range s {
		b[i] = byte(u)
	}
	return string(b)
}

func decimalGreater(a, b string) bool {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	return a > b
}

func parseSatUint64(s string) uint64 {
	s = strings.TrimLeft(s, "0")
	if s == "" {
		return 0
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return math.MaxUint64
	}
	return v
}

func (p *parser) parseOutsideEscape(mods Modifiers) (Node, bool, bool, error) {
	p.pos++ // skip '\'
	if p.pos >= len(p.u16) {
		return nil, false, false, fmt.Errorf("%w: trailing backslash in RegExp", libcm.ErrSyntax)
	}
	next := p.u16[p.pos]
	switch next {
	case 'b':
		p.pos++
		return &AnchorNode{Kind: AnchorWordBoundary, Mods: mods}, false, true, nil
	case 'B':
		p.pos++
		return &AnchorNode{Kind: AnchorNonWordBoundary, Mods: mods}, false, true, nil
	case 'd':
		p.pos++
		return &ClassNode{Builtins: []BuiltinClassKind{ClassDigit}, Mods: mods}, true, false, nil
	case 'D':
		p.pos++
		return &ClassNode{Builtins: []BuiltinClassKind{ClassNonDigit}, Mods: mods}, true, false, nil
	case 's':
		p.pos++
		return &ClassNode{Builtins: []BuiltinClassKind{ClassSpace}, Mods: mods}, true, false, nil
	case 'S':
		p.pos++
		return &ClassNode{Builtins: []BuiltinClassKind{ClassNonSpace}, Mods: mods}, true, false, nil
	case 'w':
		p.pos++
		return &ClassNode{Builtins: []BuiltinClassKind{ClassWord}, Mods: mods}, true, false, nil
	case 'W':
		p.pos++
		return &ClassNode{Builtins: []BuiltinClassKind{ClassNonWord}, Mods: mods}, true, false, nil
	case 'p', 'P':
		if p.flags.UnicodeSets {
			node, err := p.parseUnicodeSetsPropertyEscape(next == 'P', mods)
			if err != nil {
				return nil, false, false, err
			}
			return node, true, false, nil
		}
		if p.flags.FullUnicode() {
			prop, err := p.parseUnicodePropertyEscape(next == 'P')
			if err != nil {
				return nil, false, false, err
			}
			return &ClassNode{Props: []UnicodePropMatcher{prop}, Mods: mods}, true, false, nil
		}
		p.pos++
		return &LiteralNode{CP: uint32(next), Mods: mods}, true, false, nil
	case 'k':
		if p.hasNamedGroups {
			if p.pos+1 >= len(p.u16) || p.u16[p.pos+1] != '<' {
				return nil, false, false, fmt.Errorf("%w: invalid named backreference '\\k' in RegExp", libcm.ErrSyntax)
			}
			name, endPos, ok := parseGroupNameAt(p.u16, p.pos+2)
			if !ok {
				return nil, false, false, fmt.Errorf("%w: invalid named backreference '\\k' in RegExp", libcm.ErrSyntax)
			}
			idx, exists := p.namedPre[name]
			if !exists {
				return nil, false, false, fmt.Errorf("%w: unknown named capture %q in RegExp", libcm.ErrSyntax, name)
			}
			p.pos = endPos
			return &BackrefNode{Index: idx[0], Indices: idx, Mods: mods}, true, false, nil
		}
		if p.flags.FullUnicode() {
			return nil, false, false, fmt.Errorf("%w: invalid escape '\\k' in unicode RegExp", libcm.ErrSyntax)
		}
		p.pos++
		return &LiteralNode{CP: 'k', Mods: mods}, true, false, nil
	}

	if next >= '1' && next <= '9' {
		j := p.pos
		val := 0
		overflow := false
		for j < len(p.u16) && p.u16[j] >= '0' && p.u16[j] <= '9' {
			if !overflow {
				val = val*10 + int(p.u16[j]-'0')
				if val > p.numCaptures {
					overflow = true
				}
			}
			j++
		}
		if !overflow && val <= p.numCaptures {
			p.pos = j
			return &BackrefNode{Index: val, Mods: mods}, true, false, nil
		}
		if p.flags.FullUnicode() {
			return nil, false, false, fmt.Errorf("%w: invalid decimal escape in unicode RegExp", libcm.ErrSyntax)
		}
		// Annex B legacy octal / identity fallback.
		cp := p.parseLegacyOctalOrDigit()
		return &LiteralNode{CP: cp, Mods: mods}, true, false, nil
	}

	if next == 'c' {
		if p.pos+1 < len(p.u16) {
			c := p.u16[p.pos+1]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				p.pos += 2
				return &LiteralNode{CP: uint32(c & 0x1F), Mods: mods}, true, false, nil
			}
		}
		if p.flags.FullUnicode() {
			return nil, false, false, fmt.Errorf("%w: invalid control escape in unicode RegExp", libcm.ErrSyntax)
		}
		// Annex B fallback: '\c' matches literal '\\' followed by 'c' (leave 'c' at p.pos).
		return &LiteralNode{CP: '\\', Mods: mods}, true, false, nil
	}

	cp, err := p.parseCharEscapeBody(false)
	if err != nil {
		return nil, false, false, err
	}
	return &LiteralNode{CP: cp, Mods: mods}, true, false, nil
}

func (p *parser) parseLegacyOctalOrDigit() uint32 {
	d0 := p.u16[p.pos]
	p.pos++
	if d0 == '8' || d0 == '9' {
		return uint32(d0)
	}
	val := uint32(d0 - '0')
	// At most 2 more octal digits, keeping total <= 0377 (255).
	for k := 0; k < 2 && p.pos < len(p.u16); k++ {
		d := p.u16[p.pos]
		if d < '0' || d > '7' {
			break
		}
		cand := val*8 + uint32(d-'0')
		if cand > 255 {
			break
		}
		val = cand
		p.pos++
	}
	return val
}

func (p *parser) parseCharEscapeBody(inClass bool) (uint32, error) {
	c := p.u16[p.pos]
	switch c {
	case 't':
		p.pos++
		return '\t', nil
	case 'n':
		p.pos++
		return '\n', nil
	case 'v':
		p.pos++
		return '\v', nil
	case 'f':
		p.pos++
		return '\f', nil
	case 'r':
		p.pos++
		return '\r', nil
	case '0':
		if p.pos+1 < len(p.u16) && p.u16[p.pos+1] >= '0' && p.u16[p.pos+1] <= '9' {
			if p.flags.FullUnicode() {
				return 0, fmt.Errorf("%w: invalid escape '\\0' followed by digit in unicode RegExp", libcm.ErrSyntax)
			}
			return p.parseLegacyOctalOrDigit(), nil
		}
		p.pos++
		return 0, nil
	case 'x':
		if p.pos+2 < len(p.u16) {
			if v, ok := parseHexU16(p.u16[p.pos+1 : p.pos+3]); ok {
				p.pos += 3
				return v, nil
			}
		}
		if p.flags.FullUnicode() {
			return 0, fmt.Errorf("%w: invalid hex escape in unicode RegExp", libcm.ErrSyntax)
		}
		p.pos++
		return 'x', nil
	case 'u':
		if p.flags.FullUnicode() && p.pos+1 < len(p.u16) && p.u16[p.pos+1] == '{' {
			end := p.pos + 2
			for end < len(p.u16) && p.u16[end] != '}' {
				end++
			}
			if end >= len(p.u16) || end == p.pos+2 {
				return 0, fmt.Errorf("%w: invalid braced unicode escape in RegExp", libcm.ErrSyntax)
			}
			v, ok := parseHexU16(p.u16[p.pos+2 : end])
			if !ok || v > 0x10FFFF {
				return 0, fmt.Errorf("%w: unicode escape out of range in RegExp", libcm.ErrSyntax)
			}
			p.pos = end + 1
			return v, nil
		}
		if p.pos+4 < len(p.u16) {
			if h1, ok := parseHexU16(p.u16[p.pos+1 : p.pos+5]); ok {
				p.pos += 5
				if p.flags.FullUnicode() && h1 >= 0xD800 && h1 <= 0xDBFF &&
					p.pos+5 < len(p.u16) && p.u16[p.pos] == '\\' && p.u16[p.pos+1] == 'u' {
					if h2, ok2 := parseHexU16(p.u16[p.pos+2 : p.pos+6]); ok2 && h2 >= 0xDC00 && h2 <= 0xDFFF {
						p.pos += 6
						return 0x10000 + ((h1 - 0xD800) << 10) + (h2 - 0xDC00), nil
					}
				}
				return h1, nil
			}
		}
		if p.flags.FullUnicode() {
			return 0, fmt.Errorf("%w: invalid unicode escape in RegExp", libcm.ErrSyntax)
		}
		p.pos++
		return 'u', nil
	default:
		if p.flags.FullUnicode() && !isUnicodeIdentityEscape(c, inClass) {
			return 0, fmt.Errorf("%w: invalid escape '\\%c' in unicode RegExp", libcm.ErrSyntax, rune(c))
		}
		cp, w := DecodeCodePointAt(p.u16, p.pos, p.flags.FullUnicode())
		p.pos += w
		return cp, nil
	}
}

func isUnicodeIdentityEscape(c uint16, inClass bool) bool {
	switch c {
	case '^', '$', '\\', '.', '*', '+', '?', '(', ')', '[', ']', '{', '}', '|', '/':
		return true
	case '-':
		return inClass
	}
	return false
}

func parseHexU16(s []uint16) (uint32, bool) {
	if len(s) == 0 {
		return 0, false
	}
	var v uint32
	for _, u := range s {
		var d uint32
		switch {
		case u >= '0' && u <= '9':
			d = uint32(u - '0')
		case u >= 'a' && u <= 'f':
			d = uint32(u-'a') + 10
		case u >= 'A' && u <= 'F':
			d = uint32(u-'A') + 10
		default:
			return 0, false
		}
		if v > 0x10FFFF {
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}

func (p *parser) parseUnicodePropertyExpr() (string, error) {
	// p.pos currently at 'p' or 'P'
	if p.pos+1 >= len(p.u16) || p.u16[p.pos+1] != '{' {
		return "", fmt.Errorf("%w: invalid unicode property escape in RegExp", libcm.ErrSyntax)
	}
	end := p.pos + 2
	var buf strings.Builder
	for end < len(p.u16) && p.u16[end] != '}' {
		u := p.u16[end]
		if u > 0x7F {
			return "", fmt.Errorf("%w: invalid unicode property name in RegExp", libcm.ErrSyntax)
		}
		buf.WriteByte(byte(u))
		end++
	}
	if end >= len(p.u16) || end == p.pos+2 {
		return "", fmt.Errorf("%w: invalid unicode property escape in RegExp", libcm.ErrSyntax)
	}
	p.pos = end + 1
	return buf.String(), nil
}

func (p *parser) parseUnicodePropertyEscape(invert bool) (UnicodePropMatcher, error) {
	expr, err := p.parseUnicodePropertyExpr()
	if err != nil {
		return UnicodePropMatcher{}, err
	}
	m, ok := LookupUnicodeProperty(expr, invert)
	if !ok {
		return UnicodePropMatcher{}, fmt.Errorf("%w: unknown unicode property %q in RegExp", libcm.ErrSyntax, expr)
	}
	return m, nil
}

func (p *parser) parseUnicodeSetsPropertyEscape(invert bool, mods Modifiers) (Node, error) {
	expr, err := p.parseUnicodePropertyExpr()
	if err != nil {
		return nil, err
	}
	if cs, ok := unicodeStringPropertyClassSet(expr, mods.IgnoreCase); ok {
		if invert {
			return nil, fmt.Errorf("%w: negated Unicode property of strings %q in RegExp", libcm.ErrSyntax, expr)
		}
		return classSetToNode(cs, mods), nil
	}
	m, ok := LookupUnicodeProperty(expr, false)
	if !ok {
		return nil, fmt.Errorf("%w: unknown unicode property %q in RegExp", libcm.ErrSyntax, expr)
	}
	// Under /iv, outer Invert applies CharacterComplement AFTER AnyFoldMatches
	// folds the positive property m (matching ES2024 §22.2.2.9).
	return &ClassNode{Invert: invert, Props: []UnicodePropMatcher{m}, Mods: mods}, nil
}

func classSetToNode(cs classSet, mods Modifiers) Node {
	if cs.shared != nil {
		return &StringSetNode{shared: cs.shared, IgnoreCase: mods.IgnoreCase}
	}
	if len(cs.strings) == 0 {
		// Ranges are already closed under simple case folding when mods.IgnoreCase
		// was active, so matching checks ranges directly without re-folding.
		return &ClassNode{
			Ranges: cs.ranges,
			Mods:   Modifiers{Multiline: mods.Multiline, DotAll: mods.DotAll},
		}
	}
	return &StringSetNode{
		Ranges:     cs.ranges,
		Strings:    cs.strings,
		IgnoreCase: mods.IgnoreCase,
	}
}

type classItem struct {
	isSingle bool
	cp       uint32
	hasBuilt bool
	builtin  BuiltinClassKind
	hasProp  bool
	prop     UnicodePropMatcher
	extraCPs []uint32 // used for Annex B \c non-letter fallback inside [...]
}

func (p *parser) parseClass(depth int, mods Modifiers) (Node, error) {
	if p.flags.UnicodeSets {
		cs, _, err := p.parseUnicodeSetClass(depth, mods)
		if err != nil {
			return nil, err
		}
		return classSetToNode(cs, mods), nil
	}
	p.pos++ // skip '['
	cls := &ClassNode{Mods: mods}
	if p.pos < len(p.u16) && p.u16[p.pos] == '^' {
		cls.Invert = true
		p.pos++
	}

	var pending *classItem
	flushPending := func() {
		if pending == nil {
			return
		}
		if pending.isSingle {
			cls.Ranges = append(cls.Ranges, CodeRange{Lo: pending.cp, Hi: pending.cp})
		} else if pending.hasBuilt {
			cls.Builtins = append(cls.Builtins, pending.builtin)
		} else if pending.hasProp {
			cls.Props = append(cls.Props, pending.prop)
		}
		for _, ec := range pending.extraCPs {
			cls.Ranges = append(cls.Ranges, CodeRange{Lo: ec, Hi: ec})
		}
		pending = nil
	}

	for p.pos < len(p.u16) {
		c := p.u16[p.pos]
		if c == ']' {
			flushPending()
			p.pos++
			return cls, nil
		}
		if c == '-' && pending != nil && p.pos+1 < len(p.u16) && p.u16[p.pos+1] != ']' {
			p.pos++ // consume range '-'
			right, err := p.parseClassAtom()
			if err != nil {
				return nil, err
			}
			if !pending.isSingle || !right.isSingle {
				if p.flags.FullUnicode() {
					return nil, fmt.Errorf("%w: invalid character class range in unicode RegExp", libcm.ErrSyntax)
				}
				flushPending()
				cls.Ranges = append(cls.Ranges, CodeRange{Lo: '-', Hi: '-'})
				pending = &right
				flushPending()
				continue
			}
			if pending.cp > right.cp {
				return nil, fmt.Errorf("%w: character class range out of order in RegExp", libcm.ErrSyntax)
			}
			cls.Ranges = append(cls.Ranges, CodeRange{Lo: pending.cp, Hi: right.cp})
			pending = nil
			continue
		}

		flushPending()
		item, err := p.parseClassAtom()
		if err != nil {
			return nil, err
		}
		if len(item.extraCPs) > 0 {
			// Annex B '\c' non-letter emits literal '\\' and 'c' (or control char).
			cls.Ranges = append(cls.Ranges, CodeRange{Lo: item.cp, Hi: item.cp})
			for i, ec := range item.extraCPs {
				if i == len(item.extraCPs)-1 {
					pending = &classItem{isSingle: true, cp: ec}
				} else {
					cls.Ranges = append(cls.Ranges, CodeRange{Lo: ec, Hi: ec})
				}
			}
		} else {
			pending = &item
		}
	}

	return nil, fmt.Errorf("%w: unterminated character class in RegExp", libcm.ErrSyntax)
}

func (p *parser) parseClassAtom() (classItem, error) {
	c := p.u16[p.pos]
	if c != '\\' {
		cp, w := DecodeCodePointAt(p.u16, p.pos, p.flags.FullUnicode())
		p.pos += w
		return classItem{isSingle: true, cp: cp}, nil
	}

	p.pos++ // skip '\'
	if p.pos >= len(p.u16) {
		return classItem{}, fmt.Errorf("%w: trailing backslash in character class", libcm.ErrSyntax)
	}
	next := p.u16[p.pos]
	switch next {
	case 'b':
		p.pos++
		return classItem{isSingle: true, cp: 0x08}, nil
	case 'B':
		if p.flags.FullUnicode() {
			return classItem{}, fmt.Errorf("%w: invalid escape '\\B' in unicode RegExp class", libcm.ErrSyntax)
		}
		p.pos++
		return classItem{isSingle: true, cp: 'B'}, nil
	case 'd':
		p.pos++
		return classItem{hasBuilt: true, builtin: ClassDigit}, nil
	case 'D':
		p.pos++
		return classItem{hasBuilt: true, builtin: ClassNonDigit}, nil
	case 's':
		p.pos++
		return classItem{hasBuilt: true, builtin: ClassSpace}, nil
	case 'S':
		p.pos++
		return classItem{hasBuilt: true, builtin: ClassNonSpace}, nil
	case 'w':
		p.pos++
		return classItem{hasBuilt: true, builtin: ClassWord}, nil
	case 'W':
		p.pos++
		return classItem{hasBuilt: true, builtin: ClassNonWord}, nil
	case 'p', 'P':
		if p.flags.FullUnicode() {
			prop, err := p.parseUnicodePropertyEscape(next == 'P')
			if err != nil {
				return classItem{}, err
			}
			return classItem{hasProp: true, prop: prop}, nil
		}
		p.pos++
		return classItem{isSingle: true, cp: uint32(next)}, nil
	case 'k':
		if p.flags.FullUnicode() {
			return classItem{}, fmt.Errorf("%w: invalid escape '\\k' in unicode RegExp class", libcm.ErrSyntax)
		}
		p.pos++
		return classItem{isSingle: true, cp: 'k'}, nil
	case 'c':
		if p.pos+1 < len(p.u16) {
			ch := p.u16[p.pos+1]
			if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') {
				p.pos += 2
				return classItem{isSingle: true, cp: uint32(ch & 0x1F)}, nil
			}
			if !p.flags.FullUnicode() && ((ch >= '0' && ch <= '9') || ch == '_') {
				p.pos += 2
				return classItem{isSingle: true, cp: uint32(ch & 0x1F)}, nil
			}
		}
		if p.flags.FullUnicode() {
			return classItem{}, fmt.Errorf("%w: invalid control escape in unicode RegExp class", libcm.ErrSyntax)
		}
		p.pos++ // consume 'c'
		return classItem{cp: '\\', extraCPs: []uint32{'c'}}, nil
	}

	if next >= '1' && next <= '9' {
		if p.flags.FullUnicode() {
			return classItem{}, fmt.Errorf("%w: invalid decimal escape in unicode RegExp class", libcm.ErrSyntax)
		}
		cp := p.parseLegacyOctalOrDigit()
		return classItem{isSingle: true, cp: cp}, nil
	}

	cp, err := p.parseCharEscapeBody(true)
	if err != nil {
		return classItem{}, err
	}
	return classItem{isSingle: true, cp: cp}, nil
}

type classSetOperand struct {
	isChar            bool
	cp                uint32
	set               classSet
	mayContainStrings bool
}

const (
	csFlagSyntax uint8 = 1 << iota
	csFlagDoublePunct
	csFlagReservedPunct
)

var classSetCharMask = [128]uint8{
	'(':  csFlagSyntax,
	')':  csFlagSyntax,
	'[':  csFlagSyntax,
	']':  csFlagSyntax,
	'{':  csFlagSyntax,
	'}':  csFlagSyntax,
	'/':  csFlagSyntax,
	'-':  csFlagSyntax | csFlagReservedPunct,
	'\\': csFlagSyntax,
	'|':  csFlagSyntax,
	'&':  csFlagDoublePunct | csFlagReservedPunct,
	'!':  csFlagDoublePunct | csFlagReservedPunct,
	'#':  csFlagDoublePunct | csFlagReservedPunct,
	'$':  csFlagDoublePunct,
	'%':  csFlagDoublePunct | csFlagReservedPunct,
	'*':  csFlagDoublePunct,
	'+':  csFlagDoublePunct,
	',':  csFlagDoublePunct | csFlagReservedPunct,
	'.':  csFlagDoublePunct,
	':':  csFlagDoublePunct | csFlagReservedPunct,
	';':  csFlagDoublePunct | csFlagReservedPunct,
	'<':  csFlagDoublePunct | csFlagReservedPunct,
	'=':  csFlagDoublePunct | csFlagReservedPunct,
	'>':  csFlagDoublePunct | csFlagReservedPunct,
	'?':  csFlagDoublePunct,
	'@':  csFlagDoublePunct | csFlagReservedPunct,
	'^':  csFlagDoublePunct,
	'`':  csFlagDoublePunct | csFlagReservedPunct,
	'~':  csFlagDoublePunct | csFlagReservedPunct,
}

func hasClassSetMask(c uint16, flag uint8) bool {
	return c < 128 && (classSetCharMask[c]&flag) != 0
}

func (p *parser) parseUnicodeSetClass(depth int, mods Modifiers) (classSet, bool, error) {
	if depth > maxPatternDepth {
		return classSet{}, false, fmt.Errorf("%w: RegExp nesting depth exceeds %d", libcm.ErrSyntax, maxPatternDepth)
	}
	p.pos++ // skip '['
	invert := false
	if p.pos < len(p.u16) && p.u16[p.pos] == '^' {
		invert = true
		p.pos++
	}
	cs, mayContainStrings, err := p.parseClassSetExpression(depth, mods)
	if err != nil {
		return classSet{}, false, err
	}
	if p.pos >= len(p.u16) || p.u16[p.pos] != ']' {
		return classSet{}, false, fmt.Errorf("%w: unterminated character class in RegExp", libcm.ErrSyntax)
	}
	p.pos++ // skip ']'
	if invert {
		if mayContainStrings {
			return classSet{}, false, fmt.Errorf("%w: negated character class may contain strings in RegExp", libcm.ErrSyntax)
		}
		if err := p.work.charge(cs.workSize()); err != nil {
			return classSet{}, false, err
		}
		comp, ok := cs.complement()
		if !ok {
			return classSet{}, false, fmt.Errorf("%w: negated character class contains strings in RegExp", libcm.ErrSyntax)
		}
		return comp, false, nil
	}
	return cs, mayContainStrings, nil
}

func (p *parser) parseClassSetExpression(depth int, mods Modifiers) (classSet, bool, error) {
	if p.pos >= len(p.u16) {
		return classSet{}, false, fmt.Errorf("%w: unterminated character class in RegExp", libcm.ErrSyntax)
	}
	if p.u16[p.pos] == ']' {
		return classSet{}, false, nil
	}

	first, err := p.parseClassSetOperand(depth, mods)
	if err != nil {
		return classSet{}, false, err
	}
	if p.pos >= len(p.u16) {
		return classSet{}, false, fmt.Errorf("%w: unterminated character class in RegExp", libcm.ErrSyntax)
	}
	if p.u16[p.pos] == ']' {
		return first.set, first.mayContainStrings, nil
	}

	// ClassIntersection: ClassSetOperand && [lookahead != &] ClassSetOperand ...
	if p.pos+1 < len(p.u16) && p.u16[p.pos] == '&' && p.u16[p.pos+1] == '&' {
		acc := first.set
		mayStr := first.mayContainStrings
		for {
			if p.pos >= len(p.u16) {
				return classSet{}, false, fmt.Errorf("%w: unterminated character class in RegExp", libcm.ErrSyntax)
			}
			if p.u16[p.pos] == ']' {
				return acc, mayStr, nil
			}
			if p.pos+1 >= len(p.u16) || p.u16[p.pos] != '&' || p.u16[p.pos+1] != '&' {
				return classSet{}, false, fmt.Errorf("%w: unexpected token in character class intersection", libcm.ErrSyntax)
			}
			if p.pos+2 < len(p.u16) && p.u16[p.pos+2] == '&' {
				return classSet{}, false, fmt.Errorf("%w: invalid '&&&' in character class intersection", libcm.ErrSyntax)
			}
			p.pos += 2
			rhs, err := p.parseClassSetOperand(depth, mods)
			if err != nil {
				return classSet{}, false, err
			}
			if err := p.work.charge(acc.workSize() + rhs.set.workSize()); err != nil {
				return classSet{}, false, err
			}
			acc = acc.intersect(rhs.set)
			mayStr = mayStr && rhs.mayContainStrings
		}
	}

	// ClassSubtraction: ClassSetOperand -- ClassSetOperand ...
	if p.pos+1 < len(p.u16) && p.u16[p.pos] == '-' && p.u16[p.pos+1] == '-' {
		acc := first.set
		mayStr := first.mayContainStrings
		for {
			if p.pos >= len(p.u16) {
				return classSet{}, false, fmt.Errorf("%w: unterminated character class in RegExp", libcm.ErrSyntax)
			}
			if p.u16[p.pos] == ']' {
				return acc, mayStr, nil
			}
			if p.pos+1 >= len(p.u16) || p.u16[p.pos] != '-' || p.u16[p.pos+1] != '-' {
				return classSet{}, false, fmt.Errorf("%w: unexpected token in character class subtraction", libcm.ErrSyntax)
			}
			p.pos += 2
			rhs, err := p.parseClassSetOperand(depth, mods)
			if err != nil {
				return classSet{}, false, err
			}
			if err := p.work.charge(acc.workSize() + rhs.set.workSize()); err != nil {
				return classSet{}, false, err
			}
			acc = acc.subtract(rhs.set)
			// ES2024 §22.2.1.1: MayContainStrings(A -- B) is MayContainStrings(A).
		}
	}

	// ClassUnion: (ClassSetRange | ClassSetOperand)+
	var ranges []CodeRange
	var strs [][]rune
	mayStr := first.mayContainStrings
	firstSet := first.set
	if first.isChar && p.pos < len(p.u16) && p.u16[p.pos] == '-' {
		p.pos++ // consume range '-'
		hi, err := p.parseClassSetCharacter()
		if err != nil {
			return classSet{}, false, err
		}
		if first.cp > hi {
			return classSet{}, false, fmt.Errorf("%w: character class range out of order in RegExp", libcm.ErrSyntax)
		}
		firstSet = normalizeClassSet([]CodeRange{{Lo: first.cp, Hi: hi}}, nil)
		if mods.IgnoreCase {
			if err := p.work.charge(firstSet.foldWork()); err != nil {
				return classSet{}, false, err
			}
			firstSet = firstSet.simpleFoldClosure()
		}
		mayStr = false
	}
	if err := p.work.charge(2 * firstSet.workSize()); err != nil {
		return classSet{}, false, err
	}
	ranges = append(ranges, firstSet.ranges...)
	strs = append(strs, firstSet.strings...)

	for {
		if p.pos >= len(p.u16) {
			return classSet{}, false, fmt.Errorf("%w: unterminated character class in RegExp", libcm.ErrSyntax)
		}
		if p.u16[p.pos] == ']' {
			return normalizeClassSet(ranges, strs), mayStr, nil
		}
		item, err := p.parseClassSetOperand(depth, mods)
		if err != nil {
			return classSet{}, false, err
		}
		itemSet := item.set
		itemMayStr := item.mayContainStrings
		if item.isChar && p.pos < len(p.u16) && p.u16[p.pos] == '-' {
			p.pos++ // consume range '-'
			hi, err := p.parseClassSetCharacter()
			if err != nil {
				return classSet{}, false, err
			}
			if item.cp > hi {
				return classSet{}, false, fmt.Errorf("%w: character class range out of order in RegExp", libcm.ErrSyntax)
			}
			itemSet = normalizeClassSet([]CodeRange{{Lo: item.cp, Hi: hi}}, nil)
			if mods.IgnoreCase {
				if err := p.work.charge(itemSet.foldWork()); err != nil {
					return classSet{}, false, err
				}
				itemSet = itemSet.simpleFoldClosure()
			}
			itemMayStr = false
		}
		if err := p.work.charge(2 * itemSet.workSize()); err != nil {
			return classSet{}, false, err
		}
		ranges = append(ranges, itemSet.ranges...)
		strs = append(strs, itemSet.strings...)
		mayStr = mayStr || itemMayStr
	}
}

func (p *parser) parseClassSetOperand(depth int, mods Modifiers) (classSetOperand, error) {
	if p.pos >= len(p.u16) {
		return classSetOperand{}, fmt.Errorf("%w: unterminated character class in RegExp", libcm.ErrSyntax)
	}
	c := p.u16[p.pos]
	if c == '[' {
		cs, mayStr, err := p.parseUnicodeSetClass(depth+1, mods)
		if err != nil {
			return classSetOperand{}, err
		}
		return classSetOperand{set: cs, mayContainStrings: mayStr}, nil
	}
	if c == '\\' {
		if p.pos+1 >= len(p.u16) {
			return classSetOperand{}, fmt.Errorf("%w: trailing backslash in character class", libcm.ErrSyntax)
		}
		next := p.u16[p.pos+1]
		switch next {
		case 'd':
			p.pos += 2
			return classSetOperand{set: builtinClassSet(ClassDigit, mods.IgnoreCase)}, nil
		case 'D':
			p.pos += 2
			return classSetOperand{set: builtinClassSet(ClassNonDigit, mods.IgnoreCase)}, nil
		case 's':
			p.pos += 2
			return classSetOperand{set: builtinClassSet(ClassSpace, mods.IgnoreCase)}, nil
		case 'S':
			p.pos += 2
			return classSetOperand{set: builtinClassSet(ClassNonSpace, mods.IgnoreCase)}, nil
		case 'w':
			p.pos += 2
			return classSetOperand{set: builtinClassSet(ClassWord, mods.IgnoreCase)}, nil
		case 'W':
			p.pos += 2
			return classSetOperand{set: builtinClassSet(ClassNonWord, mods.IgnoreCase)}, nil
		case 'p', 'P':
			invert := next == 'P'
			p.pos++ // advance to 'p'/'P' for parseUnicodePropertyExpr
			expr, err := p.parseUnicodePropertyExpr()
			if err != nil {
				return classSetOperand{}, err
			}
			if cs, ok := unicodeStringPropertyClassSet(expr, mods.IgnoreCase); ok {
				if invert {
					return classSetOperand{}, fmt.Errorf("%w: negated Unicode property of strings %q in RegExp", libcm.ErrSyntax, expr)
				}
				return classSetOperand{set: cs, mayContainStrings: true}, nil
			}
			m, ok := LookupUnicodeProperty(expr, false)
			if !ok {
				return classSetOperand{}, fmt.Errorf("%w: unknown unicode property %q in RegExp", libcm.ErrSyntax, expr)
			}
			if err := p.work.charge(uint64(4 * (len(m.ranges) + len(m.base)))); err != nil {
				return classSetOperand{}, err
			}
			cs := m.toClassSet()
			if mods.IgnoreCase {
				if err := p.work.charge(cs.foldWork()); err != nil {
					return classSetOperand{}, err
				}
				cs = cs.simpleFoldClosure()
			}
			if invert {
				cs, _ = cs.complement()
			}
			return classSetOperand{set: cs}, nil
		case 'q':
			return p.parseClassStringDisjunction(mods)
		}
	}

	cp, err := p.parseClassSetCharacter()
	if err != nil {
		return classSetOperand{}, err
	}
	cs := classSet{ranges: []CodeRange{{Lo: cp, Hi: cp}}}
	if mods.IgnoreCase {
		cs = cs.simpleFoldClosure()
	}
	return classSetOperand{isChar: true, cp: cp, set: cs}, nil
}

func (p *parser) parseClassStringDisjunction(mods Modifiers) (classSetOperand, error) {
	// p.pos is at '\', p.u16[p.pos+1] == 'q'
	p.pos += 2
	if p.pos >= len(p.u16) || p.u16[p.pos] != '{' {
		return classSetOperand{}, fmt.Errorf("%w: invalid \\q string disjunction in RegExp", libcm.ErrSyntax)
	}
	p.pos++ // skip '{'

	var ranges []CodeRange
	var strs [][]rune
	mayStr := false
	for {
		var cur []rune
		for p.pos < len(p.u16) && p.u16[p.pos] != '|' && p.u16[p.pos] != '}' {
			cp, err := p.parseClassSetCharacter()
			if err != nil {
				return classSetOperand{}, err
			}
			cur = append(cur, rune(cp))
		}
		if len(cur) != 1 {
			mayStr = true
		}
		if len(cur) == 1 {
			ranges = append(ranges, CodeRange{Lo: uint32(cur[0]), Hi: uint32(cur[0])})
		} else {
			strs = append(strs, cur)
		}
		if p.pos >= len(p.u16) {
			return classSetOperand{}, fmt.Errorf("%w: unterminated \\q{...} in RegExp", libcm.ErrSyntax)
		}
		if p.u16[p.pos] == '|' {
			p.pos++
			continue
		}
		p.pos++ // skip '}'
		break
	}
	cs := normalizeClassSet(ranges, strs)
	if mods.IgnoreCase {
		cs = cs.simpleFoldClosure()
	}
	return classSetOperand{set: cs, mayContainStrings: mayStr}, nil
}

func (p *parser) parseClassSetCharacter() (uint32, error) {
	if p.pos >= len(p.u16) {
		return 0, fmt.Errorf("%w: unterminated character class in RegExp", libcm.ErrSyntax)
	}
	c := p.u16[p.pos]
	if c == '\\' {
		p.pos++ // skip '\'
		if p.pos >= len(p.u16) {
			return 0, fmt.Errorf("%w: trailing backslash in character class", libcm.ErrSyntax)
		}
		next := p.u16[p.pos]
		switch {
		case next == 'b':
			p.pos++
			return 0x08, nil
		case next == 'c':
			if p.pos+1 < len(p.u16) {
				ch := p.u16[p.pos+1]
				if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') {
					p.pos += 2
					return uint32(ch & 0x1F), nil
				}
			}
			return 0, fmt.Errorf("%w: invalid control escape in unicodeSets RegExp class", libcm.ErrSyntax)
		case hasClassSetMask(next, csFlagReservedPunct):
			p.pos++
			return uint32(next), nil
		default:
			return p.parseCharEscapeBody(false)
		}
	}
	if hasClassSetMask(c, csFlagSyntax) {
		return 0, fmt.Errorf("%w: unescaped syntax character %q in unicodeSets RegExp class", libcm.ErrSyntax, rune(c))
	}
	if hasClassSetMask(c, csFlagDoublePunct) && p.pos+1 < len(p.u16) && p.u16[p.pos+1] == c {
		return 0, fmt.Errorf("%w: reserved double punctuator %q in unicodeSets RegExp class", libcm.ErrSyntax, string([]rune{rune(c), rune(c)}))
	}
	cp, w := DecodeCodePointAt(p.u16, p.pos, true)
	p.pos += w
	return cp, nil
}

// validateCaptureNames checks syntactic exclusivity: alternatives may share a
// name, but names contributed by concatenated terms or enclosing groups may not.
func validateCaptureNames(n Node) (map[string]struct{}, error) {
	merge := func(dst, src map[string]struct{}, exclusive bool) (map[string]struct{}, error) {
		if len(dst) < len(src) {
			dst, src = src, dst
		}
		if dst == nil && len(src) > 0 {
			dst = make(map[string]struct{})
		}
		for name := range src {
			if _, ok := dst[name]; ok && !exclusive {
				return nil, fmt.Errorf("%w: duplicate capture group name %q in RegExp", libcm.ErrSyntax, name)
			}
			dst[name] = struct{}{}
		}
		return dst, nil
	}
	switch v := n.(type) {
	case *SeqNode:
		var names map[string]struct{}
		for _, child := range v.Items {
			sub, err := validateCaptureNames(child)
			if err != nil {
				return nil, err
			}
			names, err = merge(names, sub, false)
			if err != nil {
				return nil, err
			}
		}
		return names, nil
	case *DisjunctionNode:
		var names map[string]struct{}
		for _, child := range v.Alts {
			sub, err := validateCaptureNames(child)
			if err != nil {
				return nil, err
			}
			names, err = merge(names, sub, true)
			if err != nil {
				return nil, err
			}
		}
		return names, nil
	case *GroupNode:
		names, err := validateCaptureNames(v.Body)
		if err != nil {
			return nil, err
		}
		if v.Name != "" {
			return merge(names, map[string]struct{}{v.Name: {}}, false)
		}
		return names, nil
	case *LookaheadNode:
		return validateCaptureNames(v.Body)
	case *LookbehindNode:
		return validateCaptureNames(v.Body)
	case *QuantifierNode:
		return validateCaptureNames(v.Body)
	default:
		return nil, nil
	}
}
