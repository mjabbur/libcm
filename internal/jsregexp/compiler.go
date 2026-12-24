package jsregexp

import (
	"fmt"
	"math"
	"math/bits"
	"sort"

	"github.com/mjabbur/libcm"
)

type opcode uint8

const (
	opMatch opcode = iota
	opFail
	opJump
	opSplit
	opChar
	opDot
	opClass
	opStringSet
	opAnchor
	opSaveStart
	opSaveEnd
	opBackref
	opLoopInit
	opLoopStepGreedy
	opLoopStepLazy
	opLoopEnterBody
	opLoopEnd
	opRepeatAtomGreedy
	opRepeatAtomLazy
	opRepeatSeqGreedy
	opRepeatSeqLazy
	opLookaheadStart
	opLookaheadEnd
)

type inst struct {
	reverse  bool
	op       opcode
	mods     Modifiers
	cp       uint32
	indices  []int // named backreference candidates
	arg      int   // target PC, group index, class index, or loop ID
	arg2     int   // second target PC, lastCap, or afterPC
	minQ     uint64
	maxQ     int64
	minWidth uint64
}

type compiledClass struct {
	invert      bool
	ignoreCase  bool
	unicode     bool
	ranges      []CodeRange
	builtins    []BuiltinClassKind
	props       []UnicodePropMatcher
	asciiBitmap [2]uint64
}

func newCompiledClass(n *ClassNode, unicodeMode bool) compiledClass {
	cc := compiledClass{
		invert:     n.Invert,
		ignoreCase: n.Mods.IgnoreCase,
		unicode:    unicodeMode,
		builtins:   append([]BuiltinClassKind(nil), n.Builtins...),
		props:      append([]UnicodePropMatcher(nil), n.Props...),
	}
	if len(n.Ranges) > 0 {
		ranges := append([]CodeRange(nil), n.Ranges...)
		sort.Slice(ranges, func(i, j int) bool {
			if ranges[i].Lo != ranges[j].Lo {
				return ranges[i].Lo < ranges[j].Lo
			}
			return ranges[i].Hi < ranges[j].Hi
		})
		merged := make([]CodeRange, 0, len(ranges))
		for _, r := range ranges {
			if len(merged) == 0 || r.Lo > merged[len(merged)-1].Hi+1 {
				merged = append(merged, r)
			} else if r.Hi > merged[len(merged)-1].Hi {
				merged[len(merged)-1].Hi = r.Hi
			}
		}
		cc.ranges = merged
	}
	for c := uint32(0); c < 128; c++ {
		if cc.matchesSlow(c) {
			cc.asciiBitmap[c>>6] |= 1 << (c & 63)
		}
	}
	return cc
}

func (cc *compiledClass) matches(cp uint32) bool {
	if cp < 128 {
		return (cc.asciiBitmap[cp>>6] & (1 << (cp & 63))) != 0
	}
	return cc.matchesSlow(cp)
}

func (cc *compiledClass) matchesSlow(cp uint32) bool {
	matched := false
	for _, b := range cc.builtins {
		if matchBuiltinClass(b, cp, cc.ignoreCase, cc.unicode) {
			matched = true
			break
		}
	}
	if !matched && (len(cc.ranges) > 0 || len(cc.props) > 0) {
		if cc.ignoreCase {
			matched = AnyFoldMatches(cp, cc.unicode, cc.matchRangesOrProps)
		} else {
			matched = cc.matchRangesOrProps(cp)
		}
	}
	if cc.invert {
		return !matched
	}
	return matched
}

func (cc *compiledClass) matchRangesOrProps(cp uint32) bool {
	if len(cc.ranges) > 0 {
		if len(cc.ranges) <= 8 {
			for _, r := range cc.ranges {
				if cp >= r.Lo && cp <= r.Hi {
					return true
				}
			}
		} else {
			lo, hi := 0, len(cc.ranges)-1
			for lo <= hi {
				mid := (lo + hi) >> 1
				r := cc.ranges[mid]
				if cp < r.Lo {
					hi = mid - 1
				} else if cp > r.Hi {
					lo = mid + 1
				} else {
					return true
				}
			}
		}
	}
	for _, pr := range cc.props {
		if pr.Matches(cp) {
			return true
		}
	}
	return false
}

func matchBuiltinClass(b BuiltinClassKind, cp uint32, ignoreCase, unicodeMode bool) bool {
	switch b {
	case ClassDigit:
		return cp >= '0' && cp <= '9'
	case ClassNonDigit:
		return !(cp >= '0' && cp <= '9')
	case ClassSpace:
		return IsWhiteSpaceOrLineTerm(cp)
	case ClassNonSpace:
		return !IsWhiteSpaceOrLineTerm(cp)
	case ClassWord:
		return IsWordChar(cp, ignoreCase, unicodeMode)
	case ClassNonWord:
		return !IsWordChar(cp, ignoreCase, unicodeMode)
	}
	return false
}

type stringTrieEdge struct {
	cp    uint32
	child int32
}

type stringTrieNode struct {
	edgeStart int32
	edgeEnd   int32
	terminal  bool
}

type compiledStringSet struct {
	single     compiledClass
	hasSingle  bool
	hasEmpty   bool
	ignoreCase bool
	nodes      []stringTrieNode
	edges      []stringTrieEdge
}

func newCompiledStringSet(n *StringSetNode, reverse bool) compiledStringSet {
	if n.shared != nil {
		i := 0
		if reverse {
			i = 1
		}
		return n.shared.tries[i]()
	}
	ss := compiledStringSet{
		ignoreCase: n.IgnoreCase,
	}
	if len(n.Ranges) > 0 {
		ss.hasSingle = true
		ss.single = newCompiledClass(&ClassNode{Ranges: n.Ranges}, true)
	}
	hasMulti := false
	for _, s := range n.Strings {
		if len(s) == 0 {
			ss.hasEmpty = true
		} else if len(s) >= 2 {
			hasMulti = true
		}
	}
	if !hasMulti {
		return ss
	}

	type buildNode struct {
		edges    []stringTrieEdge
		terminal bool
	}
	buildNodes := make([]buildNode, 1, 16)
	edgeMap := make(map[uint64]int32, len(n.Strings)*2)

	for _, s := range n.Strings {
		if len(s) < 2 {
			continue
		}
		cur := int32(0)
		if !reverse {
			for i := 0; i < len(s); i++ {
				cp := uint32(s[i])
				key := (uint64(uint32(cur)) << 32) | uint64(cp)
				child, ok := edgeMap[key]
				if !ok {
					child = int32(len(buildNodes))
					buildNodes = append(buildNodes, buildNode{})
					buildNodes[cur].edges = append(buildNodes[cur].edges, stringTrieEdge{cp: cp, child: child})
					edgeMap[key] = child
				}
				cur = child
			}
		} else {
			for i := len(s) - 1; i >= 0; i-- {
				cp := uint32(s[i])
				key := (uint64(uint32(cur)) << 32) | uint64(cp)
				child, ok := edgeMap[key]
				if !ok {
					child = int32(len(buildNodes))
					buildNodes = append(buildNodes, buildNode{})
					buildNodes[cur].edges = append(buildNodes[cur].edges, stringTrieEdge{cp: cp, child: child})
					edgeMap[key] = child
				}
				cur = child
			}
		}
		buildNodes[cur].terminal = true
	}

	totalEdges := 0
	for i := range buildNodes {
		totalEdges += len(buildNodes[i].edges)
	}
	ss.nodes = make([]stringTrieNode, len(buildNodes))
	ss.edges = make([]stringTrieEdge, 0, totalEdges)
	for i := range buildNodes {
		es := buildNodes[i].edges
		if len(es) > 1 {
			sort.Slice(es, func(a, b int) bool { return es[a].cp < es[b].cp })
		}
		start := int32(len(ss.edges))
		ss.edges = append(ss.edges, es...)
		ss.nodes[i] = stringTrieNode{
			edgeStart: start,
			edgeEnd:   int32(len(ss.edges)),
			terminal:  buildNodes[i].terminal,
		}
	}
	return ss
}

func (ss *compiledStringSet) lookupEdge(nodeIdx int32, cp uint32) (int32, bool) {
	node := ss.nodes[nodeIdx]
	edges := ss.edges[node.edgeStart:node.edgeEnd]
	if len(edges) <= 8 {
		for _, e := range edges {
			if e.cp == cp {
				return e.child, true
			}
			if e.cp > cp {
				return 0, false
			}
		}
		return 0, false
	}
	lo, hi := 0, len(edges)-1
	for lo <= hi {
		mid := int(uint(lo+hi) >> 1)
		e := edges[mid]
		if cp < e.cp {
			hi = mid - 1
		} else if cp > e.cp {
			lo = mid + 1
		} else {
			return e.child, true
		}
	}
	return 0, false
}

type startCharFilter struct {
	ascii         [2]uint64
	matchNonASCII bool
	enabled       bool
}

// Program is a compiled, immutable, goroutine-safe ECMAScript RegExp bytecode program.
type Program struct {
	NumCaptures      int
	GroupNames       []string // 0-indexed over capture groups 1..NumCaptures ("" if unnamed); nil if no named groups
	GroupIndices     map[string][]int
	GroupIndex       map[string]int // group name -> 1-based capture index; nil if no named groups
	Flags            string
	ParsedFlags      Flags
	Instructions     []inst
	CanFastLinear    bool
	classes          []compiledClass
	stringSets       []compiledStringSet
	numLoops         int
	mustStartZero    bool
	hasReverse       bool
	canFastASCII     bool
	pureLiteral      []uint32
	pureLiteralBytes []byte
	pureLiteralMods  Modifiers
	hasPureLiteral   bool
	pureLiteralASCII bool
	asciiPrefix      []byte
	startByte        byte
	hasStartByte     bool
	startFilter      startCharFilter
	simpleGreedyRun  bool
	simpleGreedyMin  uint64
	simpleGreedyMax  int64
	simpleGreedyAtom inst
}

// ApproxBytes estimates the Go-heap memory footprint of this compiled Program
// for bounded regex cache eviction.
func (p *Program) ApproxBytes() int {
	if p == nil {
		return 0
	}
	n := 256 + len(p.Flags) + len(p.Instructions)*80 + len(p.pureLiteral)*4 + cap(p.pureLiteralBytes) + cap(p.asciiPrefix)
	for i := range p.classes {
		cc := &p.classes[i]
		n += 96 + len(cc.ranges)*8 + len(cc.builtins)*4 + len(cc.props)*24
	}
	for i := range p.stringSets {
		ss := &p.stringSets[i]
		n += 160 + cap(ss.single.ranges)*8 + cap(ss.single.builtins)*4 + cap(ss.single.props)*24 + cap(ss.nodes)*12 + cap(ss.edges)*8
	}
	for _, name := range p.GroupNames {
		n += 16 + len(name)
	}
	n += len(p.GroupIndex) * 48
	for name, indices := range p.GroupIndices {
		n += 64 + len(name) + cap(indices)*8
	}
	return n
}

// Compile parses and compiles an ECMAScript RegExp pattern and flags into a Program.
func Compile(pattern, flags string) (*Program, error) {
	return CompileWithFuel(pattern, flags, nil)
}

// CompileWithFuel charges for parser and compiler work before doing it.
func CompileWithFuel(pattern, flags string, consume func(uint64) error) (*Program, error) {
	w := compileWork{fuel: fuelMeter{consume: consume}}
	prog, err := compile(pattern, flags, &w)
	if consume != nil && w.fuel.pending != 0 {
		if fErr := consume(1); fErr != nil {
			return nil, fErr
		}
	}
	return prog, err
}

func compile(pattern, flags string, w *compileWork) (*Program, error) {
	pat, err := parse(pattern, flags, w)
	if err != nil {
		return nil, err
	}
	c := &compiler{
		unicode: pat.Flags.FullUnicode(),
		work:    w,
	}
	c.emit(inst{op: opSaveStart, arg: 0})
	if err := c.compileNode(pat.Root, 0); err != nil {
		return nil, err
	}
	c.emit(inst{op: opSaveEnd, arg: 0})
	c.emit(inst{op: opMatch})
	if len(c.insts) > maxCompiledInsts {
		return nil, fmt.Errorf("%w: RegExp bytecode size exceeds limit", libcm.ErrSyntax)
	}

	prog := &Program{
		NumCaptures:   pat.NumCaptures,
		GroupNames:    pat.GroupNames,
		GroupIndex:    pat.GroupIndex,
		GroupIndices:  pat.GroupIndices,
		Flags:         pat.Flags.Canonical,
		ParsedFlags:   pat.Flags,
		Instructions:  c.insts,
		CanFastLinear: isFastLinear(pat.Root),
		classes:       c.classes,
		stringSets:    c.stringSets,
		numLoops:      c.numLoops,
		mustStartZero: startsWithZeroAnchor(pat.Root),
	}
	if lit, mods, ok := extractPureLiteral(pat.Root); ok && pat.NumCaptures == 0 {
		prog.pureLiteral = lit
		prog.pureLiteralMods = mods
		prog.hasPureLiteral = true
		prog.CanFastLinear = true
		ascii := true
		for _, cp := range lit {
			if cp >= 128 {
				ascii = false
				break
			}
		}
		prog.pureLiteralASCII = ascii
		if ascii && !mods.IgnoreCase {
			b := make([]byte, len(lit))
			for i, cp := range lit {
				b[i] = byte(cp)
			}
			prog.pureLiteralBytes = b
		}
	}
	hasReverse := false
	canFastASCII := !prog.ParsedFlags.FullUnicode()
	for i := range prog.Instructions {
		in := &prog.Instructions[i]
		if in.reverse {
			hasReverse = true
			canFastASCII = false
		}
		if in.mods.IgnoreCase {
			canFastASCII = false
		}
		switch in.op {
		case opStringSet, opBackref, opLookaheadStart, opLookaheadEnd, opRepeatSeqGreedy, opRepeatSeqLazy:
			canFastASCII = false
		}
	}
	prog.hasReverse = hasReverse
	prog.canFastASCII = canFastASCII
	prog.startFilter = computeStartFilter(prog)
	if canFastASCII {
		prog.asciiPrefix = computeASCIIPrefix(prog)
		if len(prog.asciiPrefix) == 1 {
			prog.startByte = prog.asciiPrefix[0]
			prog.hasStartByte = true
			prog.asciiPrefix = nil
		} else if len(prog.asciiPrefix) == 0 && prog.startFilter.enabled && !prog.startFilter.matchNonASCII {
			c0 := bits.OnesCount64(prog.startFilter.ascii[0])
			c1 := bits.OnesCount64(prog.startFilter.ascii[1])
			if c0+c1 == 1 {
				if c0 == 1 {
					prog.startByte = byte(bits.TrailingZeros64(prog.startFilter.ascii[0]))
				} else {
					prog.startByte = byte(64 + bits.TrailingZeros64(prog.startFilter.ascii[1]))
				}
				prog.hasStartByte = true
			}
		}
	}
	if prog.NumCaptures == 0 && len(prog.Instructions) == 5 &&
		prog.Instructions[0].op == opSaveStart && prog.Instructions[0].arg == 0 &&
		prog.Instructions[1].op == opRepeatAtomGreedy && prog.Instructions[1].minQ >= 1 &&
		(prog.Instructions[2].op == opChar || prog.Instructions[2].op == opClass || prog.Instructions[2].op == opDot) &&
		prog.Instructions[3].op == opSaveEnd && prog.Instructions[3].arg == 0 &&
		prog.Instructions[4].op == opMatch {
		prog.simpleGreedyRun = true
		prog.simpleGreedyMin = prog.Instructions[1].minQ
		prog.simpleGreedyMax = prog.Instructions[1].maxQ
		prog.simpleGreedyAtom = prog.Instructions[2]
	}
	return prog, nil
}

// computeASCIIPrefix extracts the longest unconditional leading sequence of
// case-sensitive ASCII opChar instructions (skipping zero-width capture saves).
// Only called when prog.canFastASCII is true (!FullUnicode, no IgnoreCase, no reverse).
func computeASCIIPrefix(prog *Program) []byte {
	const maxPrefix = 64
	var buf [maxPrefix]byte
	n := 0
	for i := range prog.Instructions {
		in := &prog.Instructions[i]
		switch in.op {
		case opSaveStart, opSaveEnd:
			continue
		case opChar:
			if in.cp >= 128 || in.mods.IgnoreCase || in.reverse {
				goto done
			}
			if n < maxPrefix {
				buf[n] = byte(in.cp)
				n++
			} else {
				goto done
			}
		default:
			goto done
		}
	}
done:
	if n == 0 {
		return nil
	}
	out := make([]byte, n)
	copy(out, buf[:n])
	return out
}

// computeStartFilter derives a conservative first-code-unit filter from the
// compiled bytecode's first mandatory consuming atom (skipping leading
// opSaveStart only). Returns a disabled filter for any nullable, anchored,
// alternating, lookaround, or backreference start.
func computeStartFilter(prog *Program) startCharFilter {
	insts := prog.Instructions
	pc := 0
	for pc < len(insts) && insts[pc].op == opSaveStart {
		pc++
	}
	if pc >= len(insts) {
		return startCharFilter{}
	}
	var atom inst
	switch insts[pc].op {
	case opChar, opClass, opDot, opStringSet:
		atom = insts[pc]
	case opRepeatAtomGreedy:
		if insts[pc].minQ < 1 || pc+1 >= len(insts) {
			return startCharFilter{}
		}
		atom = insts[pc+1]
		if atom.op != opChar && atom.op != opClass && atom.op != opDot {
			return startCharFilter{}
		}
	default:
		return startCharFilter{}
	}

	unicodeMode := prog.ParsedFlags.FullUnicode()
	var f startCharFilter
	switch atom.op {
	case opChar:
		if !atom.mods.IgnoreCase {
			if atom.cp < 128 {
				f.ascii[atom.cp>>6] |= 1 << (atom.cp & 63)
				f.matchNonASCII = false
			} else {
				f.matchNonASCII = true
			}
		} else {
			want := Canonicalize(atom.cp, unicodeMode)
			for c := uint32(0); c < 128; c++ {
				if Canonicalize(c, unicodeMode) == want {
					f.ascii[c>>6] |= 1 << (c & 63)
				}
			}
			// Under /ui, non-ASCII code points (e.g. U+212A, U+017F) can fold to ASCII.
			if unicodeMode || atom.cp >= 128 {
				f.matchNonASCII = true
			}
		}
		f.enabled = true
	case opDot:
		if atom.mods.DotAll {
			return startCharFilter{}
		}
		f.ascii = [2]uint64{^uint64(0), ^uint64(0)}
		f.ascii['\n'>>6] &^= 1 << ('\n' & 63)
		f.ascii['\r'>>6] &^= 1 << ('\r' & 63)
		f.matchNonASCII = true
		f.enabled = true
	case opClass:
		cc := &prog.classes[atom.arg]
		f.ascii = cc.asciiBitmap
		matchNonASCII := cc.invert || (unicodeMode && cc.ignoreCase) || len(cc.props) > 0
		if !matchNonASCII {
			for _, b := range cc.builtins {
				switch b {
				case ClassDigit:
					// ASCII '0'..'9' only.
				case ClassWord:
					// Non-ASCII \w matches only exist under /ui (handled above).
				default:
					matchNonASCII = true
				}
				if matchNonASCII {
					break
				}
			}
		}
		if !matchNonASCII {
			for _, r := range cc.ranges {
				if r.Hi >= 128 {
					matchNonASCII = true
					break
				}
			}
		}
		f.matchNonASCII = matchNonASCII
		if f.ascii[0] == ^uint64(0) && f.ascii[1] == ^uint64(0) && f.matchNonASCII {
			return startCharFilter{}
		}
		f.enabled = true
	case opStringSet:
		if atom.reverse {
			return startCharFilter{}
		}
		return computeStringSetStartFilter(&prog.stringSets[atom.arg])
	}
	return f
}

func computeStringSetStartFilter(ss *compiledStringSet) startCharFilter {
	if ss.hasEmpty {
		return startCharFilter{}
	}
	var f startCharFilter
	matchNonASCII := ss.ignoreCase
	if ss.hasSingle {
		f.ascii = ss.single.asciiBitmap
		if !matchNonASCII {
			for _, r := range ss.single.ranges {
				if r.Hi >= 128 {
					matchNonASCII = true
					break
				}
			}
		}
	}
	if len(ss.nodes) > 0 {
		root := ss.nodes[0]
		for _, e := range ss.edges[root.edgeStart:root.edgeEnd] {
			if e.cp >= 128 {
				matchNonASCII = true
				continue
			}
			f.ascii[e.cp>>6] |= 1 << (e.cp & 63)
			if !ss.ignoreCase {
				continue
			}
			for c := uint32(0); c < 128; c++ {
				if asciiFoldTable[c] == e.cp {
					f.ascii[c>>6] |= 1 << (c & 63)
				}
			}
		}
	}
	f.matchNonASCII = matchNonASCII
	if f.ascii[0] == ^uint64(0) && f.ascii[1] == ^uint64(0) && f.matchNonASCII {
		return startCharFilter{}
	}
	f.enabled = true
	return f
}

type stringSetKey struct {
	shared  *sharedStringProperty
	reverse bool
}

type compiler struct {
	sharedSets map[stringSetKey]int
	work       *compileWork
	reverse    bool
	unicode    bool
	insts      []inst
	classes    []compiledClass
	stringSets []compiledStringSet
	numLoops   int
}

func (c *compiler) emit(in inst) int {
	idx := len(c.insts)
	in.reverse = c.reverse
	c.insts = append(c.insts, in)
	return idx
}

func (c *compiler) compileNode(n Node, depth int) error {
	if err := c.work.charge(4 + uint64(depth)/4); err != nil {
		return err
	}
	if depth > maxPatternDepth*4 {
		return fmt.Errorf("%w: RegExp compile depth exceeded", libcm.ErrSyntax)
	}
	if len(c.insts) > maxCompiledInsts {
		return fmt.Errorf("%w: RegExp bytecode size exceeds limit", libcm.ErrSyntax)
	}
	switch v := n.(type) {
	case *EmptyNode:
		return nil
	case *LiteralNode:
		c.emit(inst{op: opChar, cp: v.CP, mods: v.Mods})
		return nil
	case *DotNode:
		c.emit(inst{op: opDot, mods: v.Mods})
		return nil
	case *AnchorNode:
		c.emit(inst{op: opAnchor, arg: int(v.Kind), mods: v.Mods})
		return nil
	case *ClassNode:
		clsIdx := len(c.classes)
		c.classes = append(c.classes, newCompiledClass(v, c.unicode))
		c.emit(inst{op: opClass, arg: clsIdx, mods: v.Mods})
		return nil
	case *StringSetNode:
		if v.shared == nil {
			if err := c.work.charge(4 * (classSet{ranges: v.Ranges, strings: v.Strings}).workSize()); err != nil {
				return err
			}
		} else {
			key := stringSetKey{v.shared, c.reverse}
			if idx, ok := c.sharedSets[key]; ok {
				c.emit(inst{op: opStringSet, arg: idx})
				return nil
			}
			if c.sharedSets == nil {
				c.sharedSets = make(map[stringSetKey]int)
			}
			c.sharedSets[key] = len(c.stringSets)
		}
		ssIdx := len(c.stringSets)
		c.stringSets = append(c.stringSets, newCompiledStringSet(v, c.reverse))
		c.emit(inst{op: opStringSet, arg: ssIdx})
		return nil
	case *BackrefNode:
		c.emit(inst{op: opBackref, arg: v.Index, indices: v.Indices, mods: v.Mods})
		return nil
	case *SeqNode:
		for i := range v.Items {
			j := i
			if c.reverse {
				j = len(v.Items) - 1 - i
			}
			if err := c.compileNode(v.Items[j], depth+1); err != nil {
				return err
			}
		}
		return nil
	case *DisjunctionNode:
		// Chain opSplit(alt[i], nextAlt) ... opJump(end)
		if len(v.Alts) == 0 {
			return nil
		}
		if len(v.Alts) == 1 {
			return c.compileNode(v.Alts[0], depth+1)
		}
		jumpsToEnd := make([]int, 0, len(v.Alts)-1)
		for i := 0; i < len(v.Alts)-1; i++ {
			splitPC := c.emit(inst{op: opSplit})
			c.insts[splitPC].arg = len(c.insts)
			if err := c.compileNode(v.Alts[i], depth+1); err != nil {
				return err
			}
			jmpPC := c.emit(inst{op: opJump})
			jumpsToEnd = append(jumpsToEnd, jmpPC)
			c.insts[splitPC].arg2 = len(c.insts)
		}
		if err := c.compileNode(v.Alts[len(v.Alts)-1], depth+1); err != nil {
			return err
		}
		endPC := len(c.insts)
		for _, j := range jumpsToEnd {
			c.insts[j].arg = endPC
		}
		return nil
	case *GroupNode:
		if v.CaptureIndex > 0 {
			startOp, endOp := opSaveStart, opSaveEnd
			if c.reverse {
				startOp, endOp = endOp, startOp
			}
			c.emit(inst{op: startOp, arg: v.CaptureIndex})
			if err := c.compileNode(v.Body, depth+1); err != nil {
				return err
			}
			c.emit(inst{op: endOp, arg: v.CaptureIndex})
			return nil
		}
		return c.compileNode(v.Body, depth+1)
	case *LookaheadNode:
		return c.compileAssertion(v.Body, v.Negative, false, depth)
	case *LookbehindNode:
		return c.compileAssertion(v.Body, v.Negative, true, depth)
	case *QuantifierNode:
		return c.compileQuantifier(v, depth+1)
	default:
		return fmt.Errorf("%w: unknown RegExp AST node", libcm.ErrSyntax)
	}
}

// Assertion bit 0 denotes negation; bit 1 marks a backwards lookbehind.
func (c *compiler) compileAssertion(body Node, negative, reverse bool, depth int) error {
	pc := c.emit(inst{op: opLookaheadStart})
	if negative {
		c.insts[pc].arg = 1
	}
	if reverse {
		c.insts[pc].arg |= 2
	}
	previous := c.reverse
	c.reverse = reverse
	err := c.compileNode(body, depth+1)
	c.reverse = previous
	if err != nil {
		return err
	}
	c.emit(inst{op: opLookaheadEnd})
	c.insts[pc].arg2 = len(c.insts)
	return nil
}

func (c *compiler) compileQuantifier(q *QuantifierNode, depth int) error {
	if q.Max == 0 {
		return nil
	}
	if q.Min == 1 && q.Max == 1 {
		return c.compileNode(q.Body, depth)
	}
	// Forward-only repeat optimizations cannot be used for reverse execution.
	if !c.reverse {
		// Fast O(1)-stack repeat for single deterministic non-capturing atoms (Literal, Dot, Class).
		if atomInst, ok := c.singleAtomInst(q.Body); ok {
			atomPC := c.emit(atomInst) // placeholder instruction NOT executed directly; read by repeat op?
			// Better: place opRepeatAtom* FIRST and store the atom's inst right after it, jumping over it, OR store class/cp directly on opRepeatAtom*!
			// Even cleaner: emit opRepeatAtom*, followed by atomInst (skipped over via pc += 2)!
			c.insts[atomPC] = inst{
				op:   opRepeatAtomGreedy,
				minQ: q.Min,
				maxQ: q.Max,
			}
			if !q.Greedy {
				c.insts[atomPC].op = opRepeatAtomLazy
			}
			c.emit(atomInst)
			return nil
		}
		// Fast O(1)-stack repeat for fixed-length deterministic non-capturing atom sequences
		// (e.g. /(?:,x)*/, /(?:[a-z]\d)+/), preventing unnecessary backtrack-stack exhaustion.
		if seqInsts, ok := c.atomSeqInsts(q.Body); ok {
			op := opRepeatSeqGreedy
			if !q.Greedy {
				op = opRepeatSeqLazy
			}
			c.emit(inst{
				op:   op,
				arg:  len(seqInsts),
				minQ: q.Min,
				maxQ: q.Max,
			})
			for _, ai := range seqInsts {
				c.emit(ai)
			}
			return nil
		}

	}

	loopID := c.numLoops
	c.numLoops++
	firstCap, lastCap := captureRange(q.Body)
	minW := minNodeWidth(q.Body)

	c.emit(inst{
		op:       opLoopInit,
		arg:      loopID,
		minQ:     q.Min,
		minWidth: minW,
	})
	headPC := len(c.insts)
	if q.Greedy {
		stepPC := c.emit(inst{
			op:   opLoopStepGreedy,
			arg:  loopID,
			minQ: q.Min,
			maxQ: q.Max,
		})
		// Encode capture range on opLoopStepGreedy via minWidth/cp or separate?
		// Let's pack firstCap in cp (uint32) and lastCap in minWidth (uint64) since arg2 is afterPC!
		c.insts[stepPC].cp = uint32(firstCap)
		c.insts[stepPC].minWidth = uint64(lastCap)
		if err := c.compileNode(q.Body, depth); err != nil {
			return err
		}
		c.emit(inst{
			op:   opLoopEnd,
			arg:  loopID,
			arg2: headPC,
			minQ: q.Min,
		})
		c.insts[stepPC].arg2 = len(c.insts)
	} else {
		stepPC := c.emit(inst{
			op:   opLoopStepLazy,
			arg:  loopID,
			minQ: q.Min,
			maxQ: q.Max,
		})
		c.emit(inst{
			op:       opLoopEnterBody,
			arg:      loopID,
			cp:       uint32(firstCap),
			minWidth: uint64(lastCap),
		})
		if err := c.compileNode(q.Body, depth); err != nil {
			return err
		}
		c.emit(inst{
			op:   opLoopEnd,
			arg:  loopID,
			arg2: headPC,
			minQ: q.Min,
		})
		c.insts[stepPC].arg2 = len(c.insts)
	}
	return nil
}

func (c *compiler) singleAtomInst(n Node) (inst, bool) {
	switch v := n.(type) {
	case *LiteralNode:
		return inst{op: opChar, cp: v.CP, mods: v.Mods}, true
	case *DotNode:
		return inst{op: opDot, mods: v.Mods}, true
	case *ClassNode:
		clsIdx := len(c.classes)
		c.classes = append(c.classes, newCompiledClass(v, c.unicode))
		return inst{op: opClass, arg: clsIdx, mods: v.Mods}, true
	case *GroupNode:
		if v.CaptureIndex == 0 {
			return c.singleAtomInst(v.Body)
		}
	}
	return inst{}, false
}

const maxFastRepeatSeqAtoms = 32

func canCollectAtomSeq(n Node, count *int) bool {
	switch v := n.(type) {
	case *LiteralNode, *DotNode, *ClassNode:
		*count++
		return *count <= maxFastRepeatSeqAtoms
	case *GroupNode:
		if v.CaptureIndex != 0 {
			return false
		}
		return canCollectAtomSeq(v.Body, count)
	case *SeqNode:
		if len(v.Items) == 0 {
			return false
		}
		for _, el := range v.Items {
			if !canCollectAtomSeq(el, count) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (c *compiler) appendAtomSeq(n Node, out *[]inst) {
	switch v := n.(type) {
	case *LiteralNode:
		*out = append(*out, inst{op: opChar, cp: v.CP, mods: v.Mods})
	case *DotNode:
		*out = append(*out, inst{op: opDot, mods: v.Mods})
	case *ClassNode:
		clsIdx := len(c.classes)
		c.classes = append(c.classes, newCompiledClass(v, c.unicode))
		*out = append(*out, inst{op: opClass, arg: clsIdx, mods: v.Mods})
	case *GroupNode:
		c.appendAtomSeq(v.Body, out)
	case *SeqNode:
		for _, el := range v.Items {
			c.appendAtomSeq(el, out)
		}
	}
}

func (c *compiler) atomSeqInsts(n Node) ([]inst, bool) {
	count := 0
	if !canCollectAtomSeq(n, &count) || count < 2 {
		return nil, false
	}
	out := make([]inst, 0, count)
	c.appendAtomSeq(n, &out)
	return out, true
}

func captureRange(n Node) (first, last int) {
	first = 0
	last = -1
	var walk func(Node)
	walk = func(cur Node) {
		switch v := cur.(type) {
		case *GroupNode:
			if v.CaptureIndex > 0 {
				if first == 0 || v.CaptureIndex < first {
					first = v.CaptureIndex
				}
				if v.CaptureIndex > last {
					last = v.CaptureIndex
				}
			}
			walk(v.Body)
		case *SeqNode:
			for _, it := range v.Items {
				walk(it)
			}
		case *DisjunctionNode:
			for _, alt := range v.Alts {
				walk(alt)
			}
		case *LookaheadNode:
			walk(v.Body)
		case *LookbehindNode:
			walk(v.Body)
		case *QuantifierNode:
			walk(v.Body)
		}
	}
	walk(n)
	return first, last
}

func minNodeWidth(n Node) uint64 {
	switch v := n.(type) {
	case *EmptyNode, *AnchorNode, *LookaheadNode, *LookbehindNode, *BackrefNode:
		return 0
	case *LiteralNode:
		if v.CP > 0xFFFF {
			return 2
		}
		return 1
	case *DotNode, *ClassNode:
		return 1
	case *StringSetNode:
		// Normalized sets are sorted lexicographically; only the first
		// entry can be empty. Unicode properties have no empty entries.
		if len(v.Strings) != 0 && len(v.Strings[0]) == 0 {
			return 0
		}
		return 1
	case *GroupNode:
		return minNodeWidth(v.Body)
	case *SeqNode:
		var total uint64
		for _, it := range v.Items {
			w := minNodeWidth(it)
			if total > math.MaxInt64-w {
				return math.MaxInt64
			}
			total += w
		}
		return total
	case *DisjunctionNode:
		if len(v.Alts) == 0 {
			return 0
		}
		best := minNodeWidth(v.Alts[0])
		for _, alt := range v.Alts[1:] {
			if w := minNodeWidth(alt); w < best {
				best = w
			}
		}
		return best
	case *QuantifierNode:
		if v.Min == 0 {
			return 0
		}
		bw := minNodeWidth(v.Body)
		if bw == 0 {
			return 0
		}
		if v.Min > math.MaxInt64/bw {
			return math.MaxInt64
		}
		return v.Min * bw
	}
	return 0
}

func startsWithZeroAnchor(n Node) bool {
	switch v := n.(type) {
	case *AnchorNode:
		return v.Kind == AnchorStart && !v.Mods.Multiline
	case *SeqNode:
		return len(v.Items) > 0 && startsWithZeroAnchor(v.Items[0])
	case *GroupNode:
		return startsWithZeroAnchor(v.Body)
	case *DisjunctionNode:
		if len(v.Alts) == 0 {
			return false
		}
		for _, alt := range v.Alts {
			if !startsWithZeroAnchor(alt) {
				return false
			}
		}
		return true
	}
	return false
}

func isFastLinear(n Node) bool {
	switch v := n.(type) {
	case *EmptyNode, *LiteralNode, *DotNode, *AnchorNode, *ClassNode:
		return true
	case *BackrefNode, *LookaheadNode:
		return false
	case *GroupNode:
		return isFastLinear(v.Body)
	case *SeqNode:
		for _, it := range v.Items {
			if !isFastLinear(it) {
				return false
			}
		}
		return true
	case *DisjunctionNode:
		for _, alt := range v.Alts {
			if !isFastLinear(alt) {
				return false
			}
		}
		return true
	case *QuantifierNode:
		// Nested quantifiers or nullable groups with capture resets require full VM.
		if _, ok := v.Body.(*QuantifierNode); ok {
			return false
		}
		if f, _ := captureRange(v.Body); f > 0 {
			return false
		}
		return isFastLinear(v.Body)
	}
	return false
}

func extractPureLiteral(n Node) ([]uint32, Modifiers, bool) {
	switch v := n.(type) {
	case *EmptyNode:
		return nil, Modifiers{}, true
	case *LiteralNode:
		return []uint32{v.CP}, v.Mods, true
	case *SeqNode:
		if len(v.Items) == 0 {
			return nil, Modifiers{}, true
		}
		var out []uint32
		var mods Modifiers
		first := true
		for _, it := range v.Items {
			lit, m, ok := extractPureLiteral(it)
			if !ok {
				return nil, Modifiers{}, false
			}
			if len(lit) == 0 {
				continue
			}
			if first {
				mods = m
				first = false
			} else if mods.IgnoreCase != m.IgnoreCase {
				return nil, Modifiers{}, false
			}
			out = append(out, lit...)
		}
		return out, mods, true
	}
	return nil, Modifiers{}, false
}
