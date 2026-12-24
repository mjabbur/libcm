package jsregexp

import (
	"bytes"
	"unsafe"

	"github.com/mjabbur/libcm"
)

type backtrackKind uint8

const (
	btBranch backtrackKind = iota
	btRepeatGreedy
	btRepeatLazy
	btRepeatSeqGreedy
	btRepeatSeqLazy
)

type backtrackFrame struct {
	kind    backtrackKind
	pc      int
	afterPC int
	pos     int
	minPos  int
	seqLen  int
	count   uint64
	maxQ    int64
	undoLen int
}

type undoKind uint8

const (
	undoCap undoKind = iota
	undoLoop
)

type undoEntry struct {
	kind     undoKind
	idx      int
	oldVal   int
	oldIter  uint64
	oldStart int
}

type loopState struct {
	iter     uint64
	startPos int
}

type lookaheadFrame struct {
	lookbehind   bool
	negative     bool
	savedPos     int
	savedUndoLen int
	savedBackLen int
	afterPC      int
}

type fuelMeter struct {
	lookbehindDepth int
	lookbehindSteps uint64
	consume         func(uint64) error
	pending         uint64
	charged         bool
	total           uint64
}

func (m *fuelMeter) charge(n uint64) error {
	if m.lookbehindDepth > 0 {
		return m.chargeLookbehind(n)
	}
	m.pending += n
	if m.consume == nil {
		// Without a caller fuel callback, bound cumulative match work so
		// adversarial patterns cannot backtrack exponentially; the stack and
		// undo caps only bound current depth, not total work performed.
		m.total += n
		if m.total > maxTotalMatchSteps {
			return ErrBacktrackLimit
		}
	}
	if m.pending >= 16 {
		return m.flush()
	}
	return nil
}

//go:noinline
func (m *fuelMeter) chargeLookbehind(n uint64) error {
	if n > maxLookbehindSteps-m.lookbehindSteps {
		return ErrBacktrackLimit
	}
	m.lookbehindSteps += n
	if m.consume == nil {
		return nil
	}
	m.pending += n
	if m.pending >= 16 {
		return m.flush()
	}
	return nil
}

//go:noinline
func (m *fuelMeter) flush() error {
	if m.consume == nil {
		m.pending = 0
		return nil
	}
	ticks := m.pending >> 4
	m.pending &= 15
	m.charged = true
	for ; ticks > 0; ticks-- {
		if err := m.consume(1); err != nil {
			return err
		}
	}
	return nil
}

const maxMatchScratchRetainBytes = 64 * 1024

// MatchScratch holds reusable per-caller buffers for Program.FindIndexInto so
// steady-state RegExp execution performs zero heap allocations.
// Callers MUST NOT share a MatchScratch concurrently or across reentrant calls.
type MatchScratch struct {
	Caps          []int
	Loops         []loopState
	BT            []backtrackFrame
	Undo          []undoEntry
	LA            []lookaheadFrame
	U16           []uint16
	limit         uint64
	externalBytes uint64
}

func scratchBytes[T any](buf []T) uint64 {
	var elem T
	return uint64(cap(buf)) * uint64(unsafe.Sizeof(elem))
}

func (s *MatchScratch) bytes() uint64 {
	return scratchBytes(s.Caps) + scratchBytes(s.Loops) + scratchBytes(s.BT) +
		scratchBytes(s.Undo) + scratchBytes(s.LA) + scratchBytes(s.U16) + s.externalBytes
}

func growScratch[T any](s *MatchScratch, buf *[]T, need int) error {
	if need <= cap(*buf) {
		return nil
	}
	var elem T
	width := uint64(unsafe.Sizeof(elem))
	// Include the old backing array while copying into the new one.
	used := s.bytes()
	if used > s.limit || uint64(need) > (s.limit-used)/width {
		return libcm.ErrOutOfMemory
	}
	capacity := min(uint64(max(need, 2*cap(*buf), 8)), (s.limit-used)/width)
	grown := make([]T, len(*buf), int(capacity))
	copy(grown, *buf)
	*buf = grown
	return nil
}

// Reset clears active lengths and releases backing arrays exceeding 64 KiB.
func (s *MatchScratch) Reset() {
	if s == nil {
		return
	}
	if cap(s.Caps)*int(unsafe.Sizeof(int(0))) > maxMatchScratchRetainBytes {
		s.Caps = nil
	} else {
		s.Caps = s.Caps[:0]
	}
	if cap(s.Loops)*int(unsafe.Sizeof(loopState{})) > maxMatchScratchRetainBytes {
		s.Loops = nil
	} else {
		s.Loops = s.Loops[:0]
	}
	if cap(s.BT)*int(unsafe.Sizeof(backtrackFrame{})) > maxMatchScratchRetainBytes {
		s.BT = nil
	} else {
		s.BT = s.BT[:0]
	}
	if cap(s.Undo)*int(unsafe.Sizeof(undoEntry{})) > maxMatchScratchRetainBytes {
		s.Undo = nil
	} else {
		s.Undo = s.Undo[:0]
	}
	if cap(s.LA)*int(unsafe.Sizeof(lookaheadFrame{})) > maxMatchScratchRetainBytes {
		s.LA = nil
	} else {
		s.LA = s.LA[:0]
	}
	if cap(s.U16)*int(unsafe.Sizeof(uint16(0))) > maxMatchScratchRetainBytes {
		s.U16 = nil
	} else {
		s.U16 = s.U16[:0]
	}
}

// FindIndexInto searches u16 starting at startPos (in UTF-16 code units) using
// caller-owned scratch buffers. On match, the returned caps slice aliases
// scratch.Caps[:2*(NumCaptures+1)] and is valid only until the next call using
// scratch or scratch.Reset(). An optional byte limit includes the UTF-16 input
// and all match backing arrays.
func (p *Program) FindIndexInto(
	u16 []uint16,
	startPos int,
	sticky bool,
	scratch *MatchScratch,
	consumeFuel func(uint64) error,
	maxScratchBytes ...int,
) (caps []int, matched bool, err error) {
	if startPos < 0 {
		startPos = 0
	}
	// ES262 RegExpBuiltinExec: under /u, a UTF-16 startPos pointing at the trail
	// surrogate of a surrogate pair aligns to the lead surrogate (code-point boundary).
	if p.ParsedFlags.FullUnicode() && startPos > 0 && startPos < len(u16) && IsLeadSurrogate(u16[startPos-1]) && IsTrailSurrogate(u16[startPos]) {
		startPos--
	}
	if startPos > len(u16) || (p.mustStartZero && startPos > 0) {
		if consumeFuel != nil {
			if fErr := consumeFuel(1); fErr != nil {
				return nil, false, fErr
			}
		}
		return nil, false, nil
	}
	if scratch == nil {
		var local MatchScratch
		scratch = &local
	}

	// The default is for non-VM callers; the VM supplies its heap budget.
	scratch.limit = 32 << 20
	if len(maxScratchBytes) != 0 {
		scratch.limit = uint64(max(0, maxScratchBytes[0]))
	}
	scratch.externalBytes = scratchBytes(u16)
	// When the input aliases the scratch UTF-16 buffer its backing array is
	// already accounted in scratch.bytes(); only then avoid double-counting.
	// Require the scratch slice to cover the input's entire capacity, not just
	// share a first element, so partial aliases stay conservatively charged.
	if unsafe.SliceData(u16) != nil && unsafe.SliceData(u16) == unsafe.SliceData(scratch.U16) &&
		cap(scratch.U16) >= cap(u16) {
		scratch.externalBytes = 0
	}
	if scratch.bytes() > scratch.limit {
		scratch.Caps, scratch.Loops, scratch.BT, scratch.Undo, scratch.LA = nil, nil, nil, nil, nil
		if scratch.bytes() > scratch.limit {
			return nil, false, libcm.ErrOutOfMemory
		}
	}

	fm := fuelMeter{consume: consumeFuel}
	caps, matched, err = p.findVMInto(u16, startPos, sticky, scratch, &fm)
	if fm.consume != nil && (fm.pending > 0 || !fm.charged) {
		if err == nil || err == ErrBacktrackLimit {
			fm.pending = 0
			fm.charged = true
			if fErr := fm.consume(1); fErr != nil {
				return nil, false, fErr
			}
		}
	}
	return caps, matched, err
}

// FindIndexASCIIInto searches pure-ASCII bytes (every byte < 0x80) starting at
// startPos using caller-owned scratch buffers, skipping UTF-16 decoding when
// the program is eligible for the direct ASCII execution paths.
func (p *Program) FindIndexASCIIInto(
	ascii []byte,
	startPos int,
	sticky bool,
	scratch *MatchScratch,
	consumeFuel func(uint64) error,
	maxScratchBytes ...int,
) (caps []int, matched bool, err error) {
	if startPos < 0 {
		startPos = 0
	}
	if startPos > len(ascii) || (p.mustStartZero && startPos > 0) {
		if consumeFuel != nil {
			if fErr := consumeFuel(1); fErr != nil {
				return nil, false, fErr
			}
		}
		return nil, false, nil
	}
	if scratch == nil {
		var local MatchScratch
		scratch = &local
	}

	canDirectPureLit := p.hasPureLiteral && !p.ParsedFlags.FullUnicode() && !p.pureLiteralMods.IgnoreCase && p.pureLiteralASCII
	canDirectSimple := p.simpleGreedyRun && !p.ParsedFlags.FullUnicode() && !p.simpleGreedyAtom.mods.IgnoreCase
	if !canDirectPureLit && !canDirectSimple && !p.canFastASCII {
		scratch.limit = 32 << 20
		if len(maxScratchBytes) != 0 {
			scratch.limit = uint64(max(0, maxScratchBytes[0]))
		}
		scratch.externalBytes = 0
		if err := growScratch(scratch, &scratch.U16, len(ascii)); err != nil {
			return nil, false, err
		}
		u16 := scratch.U16[:len(ascii)]
		for i, b := range ascii {
			u16[i] = uint16(b)
		}
		scratch.U16 = u16
		return p.FindIndexInto(u16, startPos, sticky, scratch, consumeFuel, maxScratchBytes...)
	}

	scratch.limit = 32 << 20
	if len(maxScratchBytes) != 0 {
		scratch.limit = uint64(max(0, maxScratchBytes[0]))
	}
	scratch.externalBytes = uint64(len(ascii))
	if scratch.bytes() > scratch.limit {
		scratch.Caps, scratch.Loops, scratch.BT, scratch.Undo, scratch.LA = nil, nil, nil, nil, nil
		if scratch.bytes() > scratch.limit {
			return nil, false, libcm.ErrOutOfMemory
		}
	}

	fm := fuelMeter{consume: consumeFuel}
	if canDirectPureLit {
		s, e, ok, fErr := p.findPureLiteralASCII(ascii, startPos, sticky, &fm)
		err = fErr
		if err == nil && ok {
			if cap(scratch.Caps) < 2 {
				err = growScratch(scratch, &scratch.Caps, 2)
			}
			if err == nil {
				scratch.Caps = scratch.Caps[:2]
				scratch.Caps[0] = s
				scratch.Caps[1] = e
				caps = scratch.Caps
				matched = true
			}
		}
	} else if canDirectSimple {
		s, e, ok, fErr := p.findSimpleGreedyRunASCII(ascii, startPos, sticky, &fm)
		err = fErr
		if err == nil && ok {
			if cap(scratch.Caps) < 2 {
				err = growScratch(scratch, &scratch.Caps, 2)
			}
			if err == nil {
				scratch.Caps = scratch.Caps[:2]
				scratch.Caps[0] = s
				scratch.Caps[1] = e
				caps = scratch.Caps
				matched = true
			}
		}
	} else {
		caps, matched, err = p.findVMASCIIInto(ascii, startPos, sticky, scratch, &fm)
	}

	if fm.consume != nil && (fm.pending > 0 || !fm.charged) {
		if err == nil || err == ErrBacktrackLimit {
			fm.pending = 0
			fm.charged = true
			if fErr := fm.consume(1); fErr != nil {
				return nil, false, fErr
			}
		}
	}
	return caps, matched, err
}

func (p *Program) findPureLiteralASCII(ascii []byte, startPos int, sticky bool, fm *fuelMeter) (s, e int, ok bool, err error) {
	lit := p.pureLiteralBytes
	litLen := len(lit)
	if litLen == 0 {
		if err := fm.charge(1); err != nil {
			return 0, 0, false, err
		}
		return startPos, startPos, true, nil
	}
	if startPos+litLen > len(ascii) {
		return 0, 0, false, nil
	}
	first := lit[0]
	if sticky {
		if err := fm.charge(1); err != nil {
			return 0, 0, false, err
		}
		if ascii[startPos] != first {
			return 0, 0, false, nil
		}
		for i := 1; i < litLen; i++ {
			if err := fm.charge(1); err != nil {
				return 0, 0, false, err
			}
			if ascii[startPos+i] != lit[i] {
				return 0, 0, false, nil
			}
		}
		return startPos, startPos + litLen, true, nil
	}
	pos := startPos
	limit := len(ascii) - litLen
	for pos <= limit {
		idx := bytes.IndexByte(ascii[pos:limit+1], first)
		if idx < 0 {
			if err := fm.charge(uint64(limit + 1 - pos)); err != nil {
				return 0, 0, false, err
			}
			return 0, 0, false, nil
		}
		if err := fm.charge(uint64(idx + 1)); err != nil {
			return 0, 0, false, err
		}
		hit := pos + idx
		matched := true
		for i := 1; i < litLen; i++ {
			if err := fm.charge(1); err != nil {
				return 0, 0, false, err
			}
			if ascii[hit+i] != lit[i] {
				matched = false
				break
			}
		}
		if matched {
			return hit, hit + litLen, true, nil
		}
		pos = hit + 1
	}
	return 0, 0, false, nil
}

func (p *Program) findSimpleGreedyRunASCII(ascii []byte, startPos int, sticky bool, fm *fuelMeter) (int, int, bool, error) {
	atom := p.simpleGreedyAtom
	minQ := p.simpleGreedyMin
	maxQ := p.simpleGreedyMax
	n := len(ascii)
	pos := startPos

	switch atom.op {
	case opClass:
		cc := &p.classes[atom.arg]
		bm0, bm1 := cc.asciiBitmap[0], cc.asciiBitmap[1]
		for pos < n {
			if !sticky {
				scanStart := pos
				for pos < n {
					c := ascii[pos]
					var bit uint64
					if c < 64 {
						bit = bm0 & (1 << c)
					} else {
						bit = bm1 & (1 << (c - 64))
					}
					if bit != 0 {
						break
					}
					pos++
					if (pos-scanStart)&255 == 0 {
						if err := fm.charge(256); err != nil {
							return 0, 0, false, err
						}
					}
				}
				if rem := uint64((pos - scanStart) & 255); rem > 0 {
					if err := fm.charge(rem); err != nil {
						return 0, 0, false, err
					}
				}
				if pos >= n {
					return 0, 0, false, nil
				}
			}
			if uint64(n-pos) < minQ {
				return 0, 0, false, nil
			}
			limitPos := n
			if maxQ >= 0 && uint64(limitPos-pos) > uint64(maxQ) {
				limitPos = pos + int(maxQ)
			}
			cur := pos
			for cur < limitPos {
				c := ascii[cur]
				var bit uint64
				if c < 64 {
					bit = bm0 & (1 << c)
				} else {
					bit = bm1 & (1 << (c - 64))
				}
				if bit == 0 {
					break
				}
				cur++
				if (cur-pos)&255 == 0 {
					if err := fm.charge(256); err != nil {
						return 0, 0, false, err
					}
				}
			}
			count := uint64(cur - pos)
			rem := count & 255
			if cur < limitPos {
				rem++
			}
			if rem > 0 {
				if err := fm.charge(rem); err != nil {
					return 0, 0, false, err
				}
			}
			if count >= minQ {
				return pos, cur, true, nil
			}
			if sticky || cur >= n {
				return 0, 0, false, nil
			}
			if count > 0 {
				pos = cur + 1
			} else {
				pos++
			}
		}
		return 0, 0, false, nil

	case opChar:
		if atom.cp >= 128 {
			if !sticky {
				if pos < n {
					if err := fm.charge(uint64(n - pos)); err != nil {
						return 0, 0, false, err
					}
				}
			} else if pos < n && uint64(n-pos) >= minQ {
				if err := fm.charge(1); err != nil {
					return 0, 0, false, err
				}
			}
			return 0, 0, false, nil
		}
		want := byte(atom.cp)
		for pos < n {
			if !sticky {
				idx := bytes.IndexByte(ascii[pos:], want)
				if idx < 0 {
					if err := fm.charge(uint64(n - pos)); err != nil {
						return 0, 0, false, err
					}
					return 0, 0, false, nil
				}
				if idx > 0 {
					if err := fm.charge(uint64(idx)); err != nil {
						return 0, 0, false, err
					}
				}
				pos += idx
			}
			if uint64(n-pos) < minQ {
				return 0, 0, false, nil
			}
			limitPos := n
			if maxQ >= 0 && uint64(limitPos-pos) > uint64(maxQ) {
				limitPos = pos + int(maxQ)
			}
			cur := pos
			for cur < limitPos && ascii[cur] == want {
				cur++
				if (cur-pos)&255 == 0 {
					if err := fm.charge(256); err != nil {
						return 0, 0, false, err
					}
				}
			}
			count := uint64(cur - pos)
			rem := count & 255
			if cur < limitPos {
				rem++
			}
			if rem > 0 {
				if err := fm.charge(rem); err != nil {
					return 0, 0, false, err
				}
			}
			if count >= minQ {
				return pos, cur, true, nil
			}
			if sticky || cur >= n {
				return 0, 0, false, nil
			}
			pos = cur + 1
		}
		return 0, 0, false, nil

	case opDot:
		dotAll := atom.mods.DotAll
		for pos < n {
			if !sticky && !dotAll {
				scanStart := pos
				for pos < n && (ascii[pos] == '\n' || ascii[pos] == '\r') {
					pos++
					if (pos-scanStart)&255 == 0 {
						if err := fm.charge(256); err != nil {
							return 0, 0, false, err
						}
					}
				}
				if rem := uint64((pos - scanStart) & 255); rem > 0 {
					if err := fm.charge(rem); err != nil {
						return 0, 0, false, err
					}
				}
				if pos >= n {
					return 0, 0, false, nil
				}
			}
			if uint64(n-pos) < minQ {
				return 0, 0, false, nil
			}
			limitPos := n
			if maxQ >= 0 && uint64(limitPos-pos) > uint64(maxQ) {
				limitPos = pos + int(maxQ)
			}
			cur := pos
			if dotAll {
				cur = limitPos
				if count := uint64(cur - pos); count > 0 {
					if err := fm.charge(count); err != nil {
						return 0, 0, false, err
					}
				}
			} else {
				for cur < limitPos && ascii[cur] != '\n' && ascii[cur] != '\r' {
					cur++
					if (cur-pos)&255 == 0 {
						if err := fm.charge(256); err != nil {
							return 0, 0, false, err
						}
					}
				}
				rem := uint64((cur - pos) & 255)
				if cur < limitPos {
					rem++
				}
				if rem > 0 {
					if err := fm.charge(rem); err != nil {
						return 0, 0, false, err
					}
				}
			}
			count := uint64(cur - pos)
			if count >= minQ {
				return pos, cur, true, nil
			}
			if sticky || cur >= n {
				return 0, 0, false, nil
			}
			pos = cur + 1
		}
		return 0, 0, false, nil
	}
	return 0, 0, false, nil
}

// ReplaceAllSimpleGreedyASCII performs a single-pass global non-sticky replacement
// on pure-ASCII input/replacement bytes when the program is a simple greedy run
// (e.g. /\s+/g) without /u or /i. Preserves the exact per-search and
// per-replacement fuel ledger of the reference replace loop.
// Returns ok=false if the program is not eligible.
func (p *Program) ReplaceAllSimpleGreedyASCII(
	ascii, repl, dst []byte,
	maxOut int,
	consumeFuel func(uint64) error,
) (out []byte, matched bool, ok bool, err error) {
	if !p.simpleGreedyRun || p.ParsedFlags.FullUnicode() || p.simpleGreedyAtom.mods.IgnoreCase {
		return dst, false, false, nil
	}
	atom := p.simpleGreedyAtom
	if atom.op != opClass && atom.op != opChar {
		return dst, false, false, nil
	}
	minQ := p.simpleGreedyMin
	maxQ := p.simpleGreedyMax
	n := len(ascii)
	pos := 0
	nextSrc := 0

	for {
		if consumeFuel != nil {
			if err = consumeFuel(1); err != nil {
				return dst, false, true, err
			}
		}
		fm := fuelMeter{consume: consumeFuel}
		if pos >= n {
			if fm.consume != nil {
				if err = fm.consume(1); err != nil {
					return dst, false, true, err
				}
			}
			break
		}

		mStart, mEnd := 0, 0
		found := false
		switch atom.op {
		case opClass:
			cc := &p.classes[atom.arg]
			bm0, bm1 := cc.asciiBitmap[0], cc.asciiBitmap[1]
			for pos < n {
				scanStart := pos
				for pos < n {
					c := ascii[pos]
					var bit uint64
					if c < 64 {
						bit = bm0 & (1 << c)
					} else {
						bit = bm1 & (1 << (c - 64))
					}
					if bit != 0 {
						break
					}
					pos++
					if (pos-scanStart)&255 == 0 {
						if err = fm.charge(256); err != nil {
							return dst, false, true, err
						}
					}
				}
				if rem := uint64((pos - scanStart) & 255); rem > 0 {
					if err = fm.charge(rem); err != nil {
						return dst, false, true, err
					}
				}
				if pos >= n || uint64(n-pos) < minQ {
					break
				}
				limitPos := n
				if maxQ >= 0 && uint64(limitPos-pos) > uint64(maxQ) {
					limitPos = pos + int(maxQ)
				}
				cur := pos
				for cur < limitPos {
					c := ascii[cur]
					var bit uint64
					if c < 64 {
						bit = bm0 & (1 << c)
					} else {
						bit = bm1 & (1 << (c - 64))
					}
					if bit == 0 {
						break
					}
					cur++
					if (cur-pos)&255 == 0 {
						if err = fm.charge(256); err != nil {
							return dst, false, true, err
						}
					}
				}
				count := uint64(cur - pos)
				rem := count & 255
				if cur < limitPos {
					rem++
				}
				if rem > 0 {
					if err = fm.charge(rem); err != nil {
						return dst, false, true, err
					}
				}
				if count >= minQ {
					mStart, mEnd, found = pos, cur, true
					break
				}
				if cur >= n {
					break
				}
				if count > 0 {
					pos = cur + 1
				} else {
					pos++
				}
			}

		case opChar:
			if atom.cp >= 128 {
				if err = fm.charge(uint64(n - pos)); err != nil {
					return dst, false, true, err
				}
			} else {
				want := byte(atom.cp)
				for pos < n {
					idx := bytes.IndexByte(ascii[pos:], want)
					if idx < 0 {
						if err = fm.charge(uint64(n - pos)); err != nil {
							return dst, false, true, err
						}
						break
					}
					if idx > 0 {
						if err = fm.charge(uint64(idx)); err != nil {
							return dst, false, true, err
						}
					}
					pos += idx
					if uint64(n-pos) < minQ {
						break
					}
					limitPos := n
					if maxQ >= 0 && uint64(limitPos-pos) > uint64(maxQ) {
						limitPos = pos + int(maxQ)
					}
					cur := pos
					for cur < limitPos && ascii[cur] == want {
						cur++
						if (cur-pos)&255 == 0 {
							if err = fm.charge(256); err != nil {
								return dst, false, true, err
							}
						}
					}
					count := uint64(cur - pos)
					rem := count & 255
					if cur < limitPos {
						rem++
					}
					if rem > 0 {
						if err = fm.charge(rem); err != nil {
							return dst, false, true, err
						}
					}
					if count >= minQ {
						mStart, mEnd, found = pos, cur, true
						break
					}
					if cur >= n {
						break
					}
					pos = cur + 1
				}
			}
		}

		if fm.consume != nil && (fm.pending > 0 || !fm.charged) {
			fm.pending = 0
			fm.charged = true
			if err = fm.consume(1); err != nil {
				return dst, false, true, err
			}
		}
		if !found {
			break
		}
		spanLen := mStart - nextSrc
		if spanLen > maxOut-len(dst) || len(repl) > maxOut-len(dst)-spanLen {
			return dst, false, true, libcm.ErrOutOfMemory
		}
		if consumeFuel != nil {
			if err = consumeFuel(1 + uint64(spanLen+len(repl))/32); err != nil {
				return dst, false, true, err
			}
		}
		dst = append(dst, ascii[nextSrc:mStart]...)
		dst = append(dst, repl...)
		matched = true
		nextSrc = mEnd
		pos = mEnd
	}

	if matched && nextSrc < n {
		tailLen := n - nextSrc
		if tailLen > maxOut-len(dst) {
			return dst, false, true, libcm.ErrOutOfMemory
		}
		if consumeFuel != nil {
			if err = consumeFuel(1 + uint64(tailLen)/32); err != nil {
				return dst, false, true, err
			}
		}
		dst = append(dst, ascii[nextSrc:]...)
	}
	return dst, matched, true, nil
}

func isASCIIWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func (p *Program) scanASCIIStart(ascii []byte, tryStart int, sticky bool, fm *fuelMeter) (int, bool, error) {
	n := len(ascii)
	if len(p.asciiPrefix) >= 2 {
		return scanASCIIPrefix(ascii, p.asciiPrefix, tryStart, sticky, fm)
	}
	if p.hasStartByte {
		return scanASCIIByte(ascii, p.startByte, tryStart, sticky, fm)
	}
	if !p.startFilter.enabled {
		return tryStart, true, nil
	}
	sf0, sf1 := p.startFilter.ascii[0], p.startFilter.ascii[1]
	if sticky {
		if tryStart >= n {
			return tryStart, false, nil
		}
		c := ascii[tryStart]
		var bit uint64
		if c < 64 {
			bit = sf0 & (1 << c)
		} else {
			bit = sf1 & (1 << (c - 64))
		}
		if bit == 0 {
			if err := fm.charge(1); err != nil {
				return tryStart, false, err
			}
			return tryStart, false, nil
		}
		return tryStart, true, nil
	}
	scanStart := tryStart
	for tryStart < n {
		c := ascii[tryStart]
		var bit uint64
		if c < 64 {
			bit = sf0 & (1 << c)
		} else {
			bit = sf1 & (1 << (c - 64))
		}
		if bit != 0 {
			break
		}
		tryStart++
		if (tryStart-scanStart)&255 == 0 {
			if err := fm.charge(256); err != nil {
				return tryStart, false, err
			}
		}
	}
	if rem := uint64((tryStart - scanStart) & 255); rem > 0 {
		if err := fm.charge(rem); err != nil {
			return tryStart, false, err
		}
	}
	return tryStart, tryStart < n, nil
}

func scanASCIIPrefix(ascii, pref []byte, tryStart int, sticky bool, fm *fuelMeter) (int, bool, error) {
	n := len(ascii)
	prefLen := len(pref)
	if sticky {
		if n-tryStart < prefLen || !bytes.Equal(ascii[tryStart:tryStart+prefLen], pref) {
			if err := fm.charge(1); err != nil {
				return tryStart, false, err
			}
			return tryStart, false, nil
		}
		return tryStart, true, nil
	}
	if n-tryStart < prefLen {
		if rem := n - tryStart; rem > 0 {
			if err := fm.charge(uint64(rem)); err != nil {
				return tryStart, false, err
			}
		}
		return tryStart, false, nil
	}
	for tryStart+prefLen <= n {
		end := n
		if end-tryStart > 4096 {
			end = tryStart + 4096
			if end-tryStart < prefLen {
				end = tryStart + prefLen
			}
		}
		idx := bytes.Index(ascii[tryStart:end], pref)
		if idx >= 0 {
			if idx > 0 {
				if err := fm.charge(uint64(idx)); err != nil {
					return tryStart, false, err
				}
			}
			return tryStart + idx, true, nil
		}
		if end == n {
			if err := fm.charge(uint64(end - tryStart)); err != nil {
				return tryStart, false, err
			}
			return n, false, nil
		}
		step := end - tryStart - prefLen + 1
		if err := fm.charge(uint64(step)); err != nil {
			return tryStart, false, err
		}
		tryStart += step
	}
	return tryStart, false, nil
}

func scanASCIIByte(ascii []byte, sb byte, tryStart int, sticky bool, fm *fuelMeter) (int, bool, error) {
	n := len(ascii)
	if sticky {
		if tryStart >= n || ascii[tryStart] != sb {
			if err := fm.charge(1); err != nil {
				return tryStart, false, err
			}
			return tryStart, false, nil
		}
		return tryStart, true, nil
	}
	for tryStart < n {
		end := n
		if end-tryStart > 4096 {
			end = tryStart + 4096
		}
		idx := bytes.IndexByte(ascii[tryStart:end], sb)
		if idx >= 0 {
			if idx > 0 {
				if err := fm.charge(uint64(idx)); err != nil {
					return tryStart, false, err
				}
			}
			return tryStart + idx, true, nil
		}
		if err := fm.charge(uint64(end - tryStart)); err != nil {
			return tryStart, false, err
		}
		tryStart = end
	}
	return tryStart, false, nil
}

func (p *Program) findVMASCIIInto(ascii []byte, startPos int, sticky bool, scratch *MatchScratch, fm *fuelMeter) ([]int, bool, error) {
	n := len(ascii)
	tryStart := startPos
	// Fast pre-scan before allocating/clearing caps & loops so trailing /g
	// calls and non-matching lines exit immediately on SIMD prefix/byte/bitmap
	// miss. scanASCIIStart handles prefix, start-byte, and start-filter
	// programs, so filter-only programs benefit from the early exit too.
	hasFastPreScan := len(p.asciiPrefix) >= 2 || p.hasStartByte || p.startFilter.enabled
	if hasFastPreScan {
		var found bool
		var err error
		tryStart, found, err = p.scanASCIIStart(ascii, tryStart, sticky, fm)
		if err != nil || !found {
			return nil, false, err
		}
	}

	numSlots := 2 * (p.NumCaptures + 1)
	if err := fm.charge(1 + uint64(numSlots+p.numLoops)); err != nil {
		return nil, false, err
	}
	if cap(scratch.Caps) < numSlots {
		if err := growScratch(scratch, &scratch.Caps, numSlots); err != nil {
			return nil, false, err
		}
	}
	scratch.Caps = scratch.Caps[:numSlots]
	caps := scratch.Caps
	if p.numLoops > 0 && cap(scratch.Loops) < p.numLoops {
		if err := growScratch(scratch, &scratch.Loops, p.numLoops); err != nil {
			return nil, false, err
		}
	}
	scratch.Loops = scratch.Loops[:p.numLoops]
	loops := scratch.Loops
	if p.numLoops > 0 {
		clear(loops)
	}
	for i := range caps {
		caps[i] = -1
	}
	if cap(scratch.BT) == 0 && scratch.bytes()+16*uint64(unsafe.Sizeof(backtrackFrame{})) <= scratch.limit {
		_ = growScratch(scratch, &scratch.BT, 16)
	}
	if cap(scratch.Undo) == 0 && scratch.bytes()+16*uint64(unsafe.Sizeof(undoEntry{})) <= scratch.limit {
		_ = growScratch(scratch, &scratch.Undo, 16)
	}

	st := runState{
		p:       p,
		insts:   p.Instructions,
		ascii:   ascii,
		caps:    caps,
		loops:   loops,
		scratch: scratch,
		fuel:    fm,
	}

	firstIter := true
	for {
		if !firstIter || !hasFastPreScan {
			var found bool
			var err error
			tryStart, found, err = p.scanASCIIStart(ascii, tryStart, sticky, fm)
			if err != nil {
				return nil, false, err
			}
			if !found {
				break
			}
		}
		firstIter = false

		if err := fm.charge(1); err != nil {
			return nil, false, err
		}
		scratch.BT = scratch.BT[:0]
		scratch.Undo = scratch.Undo[:0]
		scratch.LA = scratch.LA[:0]

		matched, err := st.runAtASCIIForward(tryStart)
		if err != nil {
			return nil, false, err
		}
		if matched {
			return caps, true, nil
		}
		undo := scratch.Undo
		for i := len(undo) - 1; i >= 0; i-- {
			e := undo[i]
			if e.kind == undoCap {
				caps[e.idx] = e.oldVal
			} else {
				loops[e.idx] = loopState{iter: e.oldIter, startPos: e.oldStart}
			}
		}
		if sticky || p.mustStartZero || tryStart >= n {
			break
		}
		tryStart++
	}
	return nil, false, nil
}

// FindIndex searches u16 starting at startPos (in UTF-16 code units).
// If sticky is true, only matches anchored at startPos are considered.
// Returns caps of length 2*(NumCaptures+1) with -1 for unmatched captures.
func (p *Program) FindIndex(u16 []uint16, startPos int, sticky bool, consumeFuel func(uint64) error) (caps []int, matched bool, err error) {
	var scratch MatchScratch
	res, matched, err := p.FindIndexInto(u16, startPos, sticky, &scratch, consumeFuel)
	if err != nil || !matched {
		return nil, false, err
	}
	out := make([]int, len(res))
	copy(out, res)
	return out, true, nil
}

func (p *Program) matchAtomSlow(in inst, u16 []uint16, at int, unicodeMode bool) (width int, ok bool) {
	if unicodeMode && at > 0 && IsTrailSurrogate(u16[at]) && IsLeadSurrogate(u16[at-1]) {
		return 0, false
	}
	cp, w := DecodeCodePointAt(u16, at, unicodeMode)
	switch in.op {
	case opChar:
		if in.mods.IgnoreCase {
			if Canonicalize(cp, unicodeMode) != Canonicalize(in.cp, unicodeMode) {
				return 0, false
			}
		} else if cp != in.cp {
			return 0, false
		}
		return w, true
	case opDot:
		if !in.mods.DotAll && IsLineTerminator(cp) {
			return 0, false
		}
		return w, true
	case opClass:
		if !p.classes[in.arg].matches(cp) {
			return 0, false
		}
		return w, true
	}
	return 0, false
}

func (p *Program) findPureLiteralRange(u16 []uint16, startPos int, sticky bool, fm *fuelMeter) (s, e int, ok bool, err error) {
	lit := p.pureLiteral
	if len(lit) == 0 {
		if err := fm.charge(1); err != nil {
			return 0, 0, false, err
		}
		return startPos, startPos, true, nil
	}
	if startPos+len(lit) > len(u16) {
		return 0, 0, false, nil
	}
	unicodeMode := p.ParsedFlags.FullUnicode()
	ignoreCase := p.pureLiteralMods.IgnoreCase

	if !unicodeMode && !ignoreCase && p.pureLiteralASCII {
		first := uint16(lit[0])
		litLen := len(lit)
		limit := len(u16) - litLen
		if sticky {
			if err := fm.charge(1); err != nil {
				return 0, 0, false, err
			}
			if u16[startPos] != first {
				return 0, 0, false, nil
			}
			for i := 1; i < litLen; i++ {
				if err := fm.charge(1); err != nil {
					return 0, 0, false, err
				}
				if u16[startPos+i] != uint16(lit[i]) {
					return 0, 0, false, nil
				}
			}
			return startPos, startPos + litLen, true, nil
		}
		for pos := startPos; pos <= limit; pos++ {
			if err := fm.charge(1); err != nil {
				return 0, 0, false, err
			}
			if u16[pos] != first {
				continue
			}
			matched := true
			for i := 1; i < litLen; i++ {
				if err := fm.charge(1); err != nil {
					return 0, 0, false, err
				}
				if u16[pos+i] != uint16(lit[i]) {
					matched = false
					break
				}
			}
			if matched {
				return pos, pos + litLen, true, nil
			}
		}
		return 0, 0, false, nil
	}

	pos := startPos
	for pos <= len(u16) {
		if err := fm.charge(1); err != nil {
			return 0, 0, false, err
		}
		// Under /u, cannot start inside a surrogate pair.
		if !unicodeMode || !(pos > 0 && pos < len(u16) && IsTrailSurrogate(u16[pos]) && IsLeadSurrogate(u16[pos-1])) {
			pi := pos
			matched := true
			for i := 0; i < len(lit); i++ {
				if pi >= len(u16) {
					matched = false
					break
				}
				if i > 0 {
					if err := fm.charge(1); err != nil {
						return 0, 0, false, err
					}
				}
				cp, w := DecodeCodePointAt(u16, pi, unicodeMode)
				want := lit[i]
				if ignoreCase {
					if Canonicalize(cp, unicodeMode) != Canonicalize(want, unicodeMode) {
						matched = false
						break
					}
				} else if cp != want {
					matched = false
					break
				}
				pi += w
			}
			if matched {
				return pos, pi, true, nil
			}
		}
		if sticky {
			return 0, 0, false, nil
		}
		pos = AdvanceStringIndex(u16, pos, unicodeMode)
	}
	return 0, 0, false, nil
}

func (p *Program) findSimpleGreedyRun(u16 []uint16, startPos int, sticky bool, fm *fuelMeter) (int, int, bool, error) {
	atom := p.simpleGreedyAtom
	minQ := p.simpleGreedyMin
	maxQ := p.simpleGreedyMax
	unicodeMode := p.ParsedFlags.FullUnicode()
	fastASCII := !unicodeMode && !atom.mods.IgnoreCase
	var cc *compiledClass
	if atom.op == opClass {
		cc = &p.classes[atom.arg]
	}

	pos := startPos
	for pos < len(u16) {
		if !sticky && p.startFilter.enabled {
			for pos < len(u16) {
				c := u16[pos]
				if c < 128 {
					if (p.startFilter.ascii[c>>6] & (1 << (c & 63))) != 0 {
						break
					}
					if err := fm.charge(1); err != nil {
						return 0, 0, false, err
					}
					pos++
				} else if !p.startFilter.matchNonASCII {
					if err := fm.charge(1); err != nil {
						return 0, 0, false, err
					}
					pos = AdvanceStringIndex(u16, pos, unicodeMode)
				} else {
					break
				}
			}
			if pos >= len(u16) {
				return 0, 0, false, nil
			}
		}

		if uint64(len(u16)-pos) < minQ {
			return 0, 0, false, nil
		}

		var count uint64
		cur := pos
		for cur < len(u16) && (maxQ < 0 || int64(count) < maxQ) {
			if err := fm.charge(1); err != nil {
				return 0, 0, false, err
			}
			c := u16[cur]
			if c < 128 && (atom.op == opClass || fastASCII) {
				var ok bool
				switch atom.op {
				case opClass:
					ok = (cc.asciiBitmap[c>>6] & (1 << (c & 63))) != 0
				case opChar:
					ok = uint32(c) == atom.cp
				case opDot:
					ok = atom.mods.DotAll || (c != '\n' && c != '\r')
				}
				if !ok {
					break
				}
				cur++
				count++
				continue
			}
			w, ok := p.matchAtomSlow(atom, u16, cur, unicodeMode)
			if !ok {
				break
			}
			cur += w
			count++
		}
		if count >= minQ {
			return pos, cur, true, nil
		}
		if sticky {
			return 0, 0, false, nil
		}
		if cur >= len(u16) {
			return 0, 0, false, nil
		}
		if count > 0 {
			pos = AdvanceStringIndex(u16, cur, unicodeMode)
		} else {
			pos = AdvanceStringIndex(u16, pos, unicodeMode)
		}
	}
	return 0, 0, false, nil
}

func (p *Program) findVMInto(u16 []uint16, startPos int, sticky bool, scratch *MatchScratch, fm *fuelMeter) ([]int, bool, error) {
	if p.hasPureLiteral {
		s, e, ok, err := p.findPureLiteralRange(u16, startPos, sticky, fm)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return nil, false, nil
		}
		if err := growScratch(scratch, &scratch.Caps, 2); err != nil {
			return nil, false, err
		}
		scratch.Caps = scratch.Caps[:2]
		scratch.Caps[0] = s
		scratch.Caps[1] = e
		return scratch.Caps, true, nil
	}

	if p.simpleGreedyRun {
		s, e, ok, err := p.findSimpleGreedyRun(u16, startPos, sticky, fm)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return nil, false, nil
		}
		if err := growScratch(scratch, &scratch.Caps, 2); err != nil {
			return nil, false, err
		}
		scratch.Caps = scratch.Caps[:2]
		scratch.Caps[0] = s
		scratch.Caps[1] = e
		return scratch.Caps, true, nil
	}

	numSlots := 2 * (p.NumCaptures + 1)
	if err := fm.charge(1 + uint64(numSlots+p.numLoops)); err != nil {
		return nil, false, err
	}
	if cap(scratch.Caps) < numSlots {
		if err := growScratch(scratch, &scratch.Caps, numSlots); err != nil {
			return nil, false, err
		}
	}
	scratch.Caps = scratch.Caps[:numSlots]
	caps := scratch.Caps
	if p.numLoops > 0 && cap(scratch.Loops) < p.numLoops {
		if err := growScratch(scratch, &scratch.Loops, p.numLoops); err != nil {
			return nil, false, err
		}
	}
	scratch.Loops = scratch.Loops[:p.numLoops]
	loops := scratch.Loops
	if p.numLoops > 0 {
		clear(loops)
	}
	for i := range caps {
		caps[i] = -1
	}
	if cap(scratch.BT) == 0 && scratch.bytes()+16*uint64(unsafe.Sizeof(backtrackFrame{})) <= scratch.limit {
		_ = growScratch(scratch, &scratch.BT, 16)
	}
	if cap(scratch.Undo) == 0 && scratch.bytes()+16*uint64(unsafe.Sizeof(undoEntry{})) <= scratch.limit {
		_ = growScratch(scratch, &scratch.Undo, 16)
	}

	unicodeMode := p.ParsedFlags.FullUnicode()

	st := runState{
		p:           p,
		insts:       p.Instructions,
		u16:         u16,
		caps:        caps,
		loops:       loops,
		scratch:     scratch,
		fuel:        fm,
		unicodeMode: unicodeMode,
	}

	tryStart := startPos
	for {
		if p.startFilter.enabled {
			if !sticky {
				for tryStart < len(u16) {
					c := u16[tryStart]
					if c < 128 {
						if (p.startFilter.ascii[c>>6] & (1 << (c & 63))) != 0 {
							break
						}
						if err := fm.charge(1); err != nil {
							return nil, false, err
						}
						tryStart++
					} else if !p.startFilter.matchNonASCII {
						if err := fm.charge(1); err != nil {
							return nil, false, err
						}
						tryStart = AdvanceStringIndex(u16, tryStart, unicodeMode)
					} else {
						break
					}
				}
				if tryStart >= len(u16) {
					break
				}
			} else {
				if tryStart >= len(u16) {
					break
				}
				c := u16[tryStart]
				if c < 128 {
					if (p.startFilter.ascii[c>>6] & (1 << (c & 63))) == 0 {
						if err := fm.charge(1); err != nil {
							return nil, false, err
						}
						break
					}
				} else if !p.startFilter.matchNonASCII {
					if err := fm.charge(1); err != nil {
						return nil, false, err
					}
					break
				}
			}
		}

		if err := fm.charge(1); err != nil {
			return nil, false, err
		}
		scratch.BT = scratch.BT[:0]
		scratch.Undo = scratch.Undo[:0]
		scratch.LA = scratch.LA[:0]

		var matched bool
		var err error
		if !p.hasReverse {
			matched, err = st.runAtForward(tryStart)
		} else {
			matched, err = st.runAt(tryStart)
		}
		if err != nil {
			return nil, false, err
		}
		if matched {
			return caps, true, nil
		}
		// Defensive cleanup in case any undo entry remained on non-match.
		undo := scratch.Undo
		for i := len(undo) - 1; i >= 0; i-- {
			e := undo[i]
			if e.kind == undoCap {
				caps[e.idx] = e.oldVal
			} else {
				loops[e.idx] = loopState{iter: e.oldIter, startPos: e.oldStart}
			}
		}
		if sticky || p.mustStartZero || tryStart >= len(u16) {
			break
		}
		tryStart = AdvanceStringIndex(u16, tryStart, unicodeMode)
	}

	return nil, false, nil
}

type runState struct {
	p           *Program
	insts       []inst
	u16         []uint16
	ascii       []byte
	caps        []int
	loops       []loopState
	scratch     *MatchScratch
	fuel        *fuelMeter
	pc          int
	pos         int
	unicodeMode bool
}

func (st *runState) pushCapUndo(slot, oldVal int) error {
	sc := st.scratch
	if len(sc.Undo) >= maxCaptureUndoEntries {
		return ErrBacktrackLimit
	}
	if len(sc.Undo) == cap(sc.Undo) {
		if err := growScratch(sc, &sc.Undo, len(sc.Undo)+1); err != nil {
			return err
		}
	}
	sc.Undo = append(sc.Undo, undoEntry{
		kind:   undoCap,
		idx:    slot,
		oldVal: oldVal,
	})
	return nil
}

func (st *runState) pushLoopUndo(id int, ls loopState) error {
	sc := st.scratch
	if len(sc.Undo) >= maxCaptureUndoEntries {
		return ErrBacktrackLimit
	}
	if len(sc.Undo) == cap(sc.Undo) {
		if err := growScratch(sc, &sc.Undo, len(sc.Undo)+1); err != nil {
			return err
		}
	}
	sc.Undo = append(sc.Undo, undoEntry{
		kind:     undoLoop,
		idx:      id,
		oldIter:  ls.iter,
		oldStart: ls.startPos,
	})
	return nil
}

func (st *runState) rollbackUndo(targetLen int) {
	u := st.scratch.Undo
	for i := len(u) - 1; i >= targetLen; i-- {
		e := u[i]
		if e.kind == undoCap {
			st.caps[e.idx] = e.oldVal
		} else {
			st.loops[e.idx] = loopState{iter: e.oldIter, startPos: e.oldStart}
		}
	}
	st.scratch.Undo = u[:targetLen]
}

func (st *runState) pushBranch(frame backtrackFrame) error {
	if err := st.fuel.charge(1); err != nil {
		return err
	}
	sc := st.scratch
	if len(sc.BT) >= maxBacktrackFrames {
		return ErrBacktrackLimit
	}
	if len(sc.BT) == cap(sc.BT) {
		if err := growScratch(sc, &sc.BT, len(sc.BT)+1); err != nil {
			return err
		}
	}
	sc.BT = append(sc.BT, frame)
	return nil
}

func (st *runState) matchAtomAt(in *inst, at int) (width int, ok bool) {
	if uint(at) >= uint(len(st.u16)) {
		return 0, false
	}
	c := st.u16[at]
	if !st.unicodeMode && !in.mods.IgnoreCase && c < 0x80 {
		switch in.op {
		case opChar:
			if uint32(c) == in.cp {
				return 1, true
			}
			return 0, false
		case opClass:
			cc := &st.p.classes[in.arg]
			if (cc.asciiBitmap[c>>6] & (1 << (c & 63))) != 0 {
				return 1, true
			}
			return 0, false
		case opDot:
			if in.mods.DotAll || (c != '\n' && c != '\r') {
				return 1, true
			}
			return 0, false
		}
		return 0, false
	}
	return st.p.matchAtomSlow(*in, st.u16, at, st.unicodeMode)
}

func (st *runState) matchSeqAt(firstPC, seqLen, at int) (width int, ok bool) {
	p := at
	for i := 0; i < seqLen; i++ {
		w, matched := st.matchAtomAt(&st.insts[firstPC+i], p)
		if !matched {
			return 0, false
		}
		p += w
	}
	return p - at, true
}

func (st *runState) stepBackSeq(at, seqLen int) int {
	if !st.unicodeMode {
		return at - seqLen
	}
	p := at
	for i := 0; i < seqLen && p > 0; i++ {
		_, prevW := DecodeCodePointBefore(st.u16, p, true)
		p -= prevW
	}
	return p
}

func (st *runState) doBacktrack() (cont bool, err error) {
	sc := st.scratch
	for {
		// Check if we hit the boundary of an active lookahead assertion.
		if len(sc.LA) > 0 {
			top := sc.LA[len(sc.LA)-1]
			if len(sc.BT) == top.savedBackLen {
				sc.LA = sc.LA[:len(sc.LA)-1]
				if top.lookbehind {
					st.fuel.lookbehindDepth--
				}
				st.rollbackUndo(top.savedUndoLen)
				if top.negative {
					// Negative lookahead inner failed -> assertion succeeded!
					st.pos = top.savedPos
					st.pc = top.afterPC
					return true, nil
				}
				// Positive lookahead inner failed -> assertion failed; keep unwinding outer.
				continue
			}
		}
		if len(sc.BT) == 0 {
			st.rollbackUndo(0)
			return false, nil
		}
		f := sc.BT[len(sc.BT)-1]
		sc.BT = sc.BT[:len(sc.BT)-1]
		st.rollbackUndo(f.undoLen)

		switch f.kind {
		case btBranch:
			st.pc = f.pc
			st.pos = f.pos
			return true, nil

		case btRepeatGreedy:
			// f.pos is the next position to try at f.pc (afterPC).
			if f.pos > f.minPos {
				var prevW int
				if st.unicodeMode {
					_, prevW = DecodeCodePointBefore(st.u16, f.pos, true)
				} else {
					prevW = 1
				}
				nextTry := f.pos - prevW
				if nextTry >= f.minPos {
					if err := st.pushBranch(backtrackFrame{
						kind:    btRepeatGreedy,
						pc:      f.pc,
						minPos:  f.minPos,
						pos:     nextTry,
						undoLen: f.undoLen,
					}); err != nil {
						return false, err
					}
				}
			}
			st.pc = f.pc
			st.pos = f.pos
			return true, nil

		case btRepeatLazy:
			if err := st.fuel.charge(1); err != nil {
				return false, err
			}
			atom := &st.insts[f.pc+1]
			w, ok := st.matchAtomAt(atom, f.pos)
			if !ok {
				continue
			}
			newPos := f.pos + w
			newCount := f.count + 1
			if f.maxQ < 0 || int64(newCount) < f.maxQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btRepeatLazy,
					pc:      f.pc,
					afterPC: f.afterPC,
					pos:     newPos,
					count:   newCount,
					maxQ:    f.maxQ,
					undoLen: f.undoLen,
				}); err != nil {
					return false, err
				}
			}
			st.pc = f.afterPC
			st.pos = newPos
			return true, nil

		case btRepeatSeqGreedy:
			if f.pos > f.minPos {
				nextTry := st.stepBackSeq(f.pos, f.seqLen)
				if nextTry >= f.minPos {
					if err := st.pushBranch(backtrackFrame{
						kind:    btRepeatSeqGreedy,
						pc:      f.pc,
						minPos:  f.minPos,
						pos:     nextTry,
						seqLen:  f.seqLen,
						undoLen: f.undoLen,
					}); err != nil {
						return false, err
					}
				}
			}
			st.pc = f.pc
			st.pos = f.pos
			return true, nil

		case btRepeatSeqLazy:
			if err := st.fuel.charge(uint64(f.seqLen)); err != nil {
				return false, err
			}
			w, ok := st.matchSeqAt(f.pc+1, f.seqLen, f.pos)
			if !ok {
				continue
			}
			newPos := f.pos + w
			newCount := f.count + 1
			if f.maxQ < 0 || int64(newCount) < f.maxQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btRepeatSeqLazy,
					pc:      f.pc,
					afterPC: f.afterPC,
					pos:     newPos,
					seqLen:  f.seqLen,
					count:   newCount,
					maxQ:    f.maxQ,
					undoLen: f.undoLen,
				}); err != nil {
					return false, err
				}
			}
			st.pc = f.afterPC
			st.pos = newPos
			return true, nil
		}
	}
}

func (st *runState) execStringSet(ss *compiledStringSet, reverse bool) (bool, error) {
	u16 := st.u16
	best := -1
	if ss.hasEmpty {
		best = st.pos
	}
	// Matches are found shortest first. Keep the longest in a local and
	// push the shorter matches directly onto the budgeted backtrack stack.
	recordMatch := func(pos int) error {
		if best >= 0 {
			if err := st.pushBranch(backtrackFrame{
				kind: btBranch, pc: st.pc + 1, pos: best, undoLen: len(st.scratch.Undo),
			}); err != nil {
				return err
			}
		}
		best = pos
		return nil
	}
	var cp uint32
	var w int
	canRead := false
	if reverse {
		if st.pos > 0 && !(st.pos < len(u16) && IsLeadSurrogate(u16[st.pos-1]) && IsTrailSurrogate(u16[st.pos])) {
			cp, w = DecodeCodePointBefore(u16, st.pos, true)
			canRead = true
		}
	} else if st.pos < len(u16) && !(st.pos > 0 && IsTrailSurrogate(u16[st.pos]) && IsLeadSurrogate(u16[st.pos-1])) {
		cp, w = DecodeCodePointAt(u16, st.pos, true)
		canRead = true
	}

	if canRead {
		if ss.hasSingle && ss.single.matches(cp) {
			pos := st.pos + w
			if reverse {
				pos = st.pos - w
			}
			if err := recordMatch(pos); err != nil {
				return false, err
			}
		}
		if len(ss.nodes) > 0 {
			nodeIdx := int32(0)
			curPos := st.pos
			for {
				if err := st.fuel.charge(1); err != nil {
					return false, err
				}
				key := cp
				if ss.ignoreCase {
					key = Canonicalize(cp, true)
				}
				child, ok := ss.lookupEdge(nodeIdx, key)
				if !ok {
					break
				}
				nodeIdx = child
				if reverse {
					curPos -= w
				} else {
					curPos += w
				}
				node := ss.nodes[nodeIdx]
				if node.terminal {
					if err := recordMatch(curPos); err != nil {
						return false, err
					}
				}
				if node.edgeStart == node.edgeEnd {
					break
				}
				if reverse {
					if curPos <= 0 {
						break
					}
					cp, w = DecodeCodePointBefore(u16, curPos, true)
				} else {
					if curPos >= len(u16) {
						break
					}
					cp, w = DecodeCodePointAt(u16, curPos, true)
				}
			}
		}
	}

	if best < 0 {
		return st.doBacktrack()
	}
	st.pos = best
	st.pc++
	return true, nil
}

func (st *runState) runAt(startPos int) (bool, error) {
	st.pc = 0
	st.pos = startPos
	insts := st.insts
	u16 := st.u16
	caps := st.caps
	loops := st.loops
	sc := st.scratch
	unicodeMode := st.unicodeMode

	for {
		if err := st.fuel.charge(1); err != nil {
			return false, err
		}
		in := &insts[st.pc]
		switch in.op {
		case opMatch:
			return true, nil

		case opFail:
			ok, err := st.doBacktrack()
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}

		case opJump:
			st.pc = in.arg

		case opSplit:
			if err := st.pushBranch(backtrackFrame{
				kind:    btBranch,
				pc:      in.arg2,
				pos:     st.pos,
				undoLen: len(sc.Undo),
			}); err != nil {
				return false, err
			}
			st.pc = in.arg

		case opChar, opDot, opClass:
			var w int
			var ok bool
			if in.reverse {
				if st.pos > 0 {
					cp, width := DecodeCodePointBefore(u16, st.pos, unicodeMode)
					w = width
					switch in.op {
					case opChar:
						ok = cp == in.cp
						if in.mods.IgnoreCase {
							ok = Canonicalize(cp, unicodeMode) == Canonicalize(in.cp, unicodeMode)
						}
					case opDot:
						ok = in.mods.DotAll || !IsLineTerminator(cp)
					case opClass:
						ok = st.p.classes[in.arg].matches(cp)
					}
				}
			} else {
				w, ok = st.matchAtomAt(in, st.pos)
			}
			if !ok {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if in.reverse {
				st.pos -= w
			} else {
				st.pos += w
			}
			st.pc++

		case opStringSet:
			cont, err := st.execStringSet(&st.p.stringSets[in.arg], in.reverse)
			if err != nil {
				return false, err
			}
			if !cont {
				return false, nil
			}

		case opAnchor:
			ok := false
			switch AnchorKind(in.arg) {
			case AnchorStart:
				if st.pos == 0 {
					ok = true
				} else if in.mods.Multiline && IsLineTerminator(uint32(u16[st.pos-1])) {
					ok = true
				}
			case AnchorEnd:
				if st.pos == len(u16) {
					ok = true
				} else if in.mods.Multiline && IsLineTerminator(uint32(u16[st.pos])) {
					ok = true
				}
			case AnchorWordBoundary, AnchorNonWordBoundary:
				prevWord := false
				if st.pos > 0 {
					cp, _ := DecodeCodePointBefore(u16, st.pos, unicodeMode)
					prevWord = IsWordChar(cp, in.mods.IgnoreCase, unicodeMode)
				}
				currWord := false
				if st.pos < len(u16) {
					cp, _ := DecodeCodePointAt(u16, st.pos, unicodeMode)
					currWord = IsWordChar(cp, in.mods.IgnoreCase, unicodeMode)
				}
				if AnchorKind(in.arg) == AnchorWordBoundary {
					ok = prevWord != currWord
				} else {
					ok = prevWord == currWord
				}
			}
			if !ok {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pc++

		case opSaveStart:
			slot := 2 * in.arg
			if err := st.pushCapUndo(slot, caps[slot]); err != nil {
				return false, err
			}
			caps[slot] = st.pos
			st.pc++

		case opSaveEnd:
			slot := 2*in.arg + 1
			if err := st.pushCapUndo(slot, caps[slot]); err != nil {
				return false, err
			}
			caps[slot] = st.pos
			st.pc++

		case opBackref:
			g := in.arg
			if len(in.indices) > 0 {
				for _, candidate := range in.indices {
					if err := st.fuel.charge(1); err != nil {
						return false, err
					}
					if caps[2*candidate] >= 0 && caps[2*candidate+1] >= 0 {
						g = candidate
						break
					}
				}
			}
			s, e := caps[2*g], caps[2*g+1]
			if s < 0 || e < 0 {
				st.pc++
				continue
			}
			ci := s
			pi := st.pos
			matched := true
			if in.reverse {
				ci = e
				for ci > s {
					if err := st.fuel.charge(1); err != nil {
						return false, err
					}
					if pi <= 0 {
						matched = false
						break
					}
					c1, w1 := DecodeCodePointBefore(u16[s:e], ci-s, unicodeMode)
					c2, w2 := DecodeCodePointBefore(u16, pi, unicodeMode)
					if in.mods.IgnoreCase {
						c1 = Canonicalize(c1, unicodeMode)
						c2 = Canonicalize(c2, unicodeMode)
					}
					if c1 != c2 {
						matched = false
						break
					}
					ci -= w1
					pi -= w2
				}
			}
			for !in.reverse && ci < e {
				if err := st.fuel.charge(1); err != nil {
					return false, err
				}
				if pi >= len(u16) {
					matched = false
					break
				}
				if unicodeMode && pi > 0 && IsTrailSurrogate(u16[pi]) && IsLeadSurrogate(u16[pi-1]) {
					matched = false
					break
				}
				c1, w1 := DecodeCodePointAt(u16[:e], ci, unicodeMode)
				c2, w2 := DecodeCodePointAt(u16, pi, unicodeMode)
				if in.mods.IgnoreCase {
					if Canonicalize(c1, unicodeMode) != Canonicalize(c2, unicodeMode) {
						matched = false
						break
					}
				} else if c1 != c2 {
					matched = false
					break
				}
				ci += w1
				pi += w2
			}
			if !matched {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pos = pi
			st.pc++

		case opLoopInit:
			if in.minWidth > 0 && in.minQ > 0 {
				rem := uint64(len(u16) - st.pos)
				if in.reverse {
					rem = uint64(st.pos)
				}
				if in.minQ > rem || (in.minWidth > 1 && in.minQ > rem/in.minWidth) {
					cont, err := st.doBacktrack()
					if err != nil {
						return false, err
					}
					if !cont {
						return false, nil
					}
					continue
				}
			}
			if err := st.pushLoopUndo(in.arg, loops[in.arg]); err != nil {
				return false, err
			}
			loops[in.arg] = loopState{iter: 0, startPos: 0}
			st.pc++

		case opLoopStepGreedy:
			ls := &loops[in.arg]
			if in.maxQ >= 0 && ls.iter >= uint64(in.maxQ) {
				st.pc = in.arg2
				continue
			}
			if ls.iter >= in.minQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btBranch,
					pc:      in.arg2,
					pos:     st.pos,
					undoLen: len(sc.Undo),
				}); err != nil {
					return false, err
				}
			}
			if err := st.pushLoopUndo(in.arg, *ls); err != nil {
				return false, err
			}
			firstCap := int(in.cp)
			lastCap := int(int32(in.minWidth))
			if firstCap > 0 && lastCap >= firstCap {
				if err := st.fuel.charge(uint64(lastCap - firstCap + 1)); err != nil {
					return false, err
				}
				for g := firstCap; g <= lastCap; g++ {
					sIdx := 2 * g
					if caps[sIdx] != -1 {
						if err := st.pushCapUndo(sIdx, caps[sIdx]); err != nil {
							return false, err
						}
						caps[sIdx] = -1
					}
					if caps[sIdx+1] != -1 {
						if err := st.pushCapUndo(sIdx+1, caps[sIdx+1]); err != nil {
							return false, err
						}
						caps[sIdx+1] = -1
					}
				}
			}
			ls.startPos = st.pos
			st.pc++

		case opLoopStepLazy:
			ls := &loops[in.arg]
			if in.maxQ >= 0 && ls.iter >= uint64(in.maxQ) {
				st.pc = in.arg2
				continue
			}
			if ls.iter < in.minQ {
				st.pc++
				continue
			}
			if err := st.pushBranch(backtrackFrame{
				kind:    btBranch,
				pc:      st.pc + 1,
				pos:     st.pos,
				undoLen: len(sc.Undo),
			}); err != nil {
				return false, err
			}
			st.pc = in.arg2

		case opLoopEnterBody:
			ls := &loops[in.arg]
			if err := st.pushLoopUndo(in.arg, *ls); err != nil {
				return false, err
			}
			firstCap := int(in.cp)
			lastCap := int(int32(in.minWidth))
			if firstCap > 0 && lastCap >= firstCap {
				if err := st.fuel.charge(uint64(lastCap - firstCap + 1)); err != nil {
					return false, err
				}
				for g := firstCap; g <= lastCap; g++ {
					sIdx := 2 * g
					if caps[sIdx] != -1 {
						if err := st.pushCapUndo(sIdx, caps[sIdx]); err != nil {
							return false, err
						}
						caps[sIdx] = -1
					}
					if caps[sIdx+1] != -1 {
						if err := st.pushCapUndo(sIdx+1, caps[sIdx+1]); err != nil {
							return false, err
						}
						caps[sIdx+1] = -1
					}
				}
			}
			ls.startPos = st.pos
			st.pc++

		case opLoopEnd:
			ls := &loops[in.arg]
			if ls.iter >= in.minQ && st.pos == ls.startPos {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if err := st.pushLoopUndo(in.arg, *ls); err != nil {
				return false, err
			}
			ls.iter++
			st.pc = in.arg2

		case opRepeatAtomGreedy:
			atom := &insts[st.pc+1]
			rem := uint64(len(u16) - st.pos)
			if in.minQ > rem {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := st.pos
			minPos := st.pos
			for in.maxQ < 0 || int64(count) < in.maxQ {
				if err := st.fuel.charge(1); err != nil {
					return false, err
				}
				w, ok := st.matchAtomAt(atom, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
				if count == in.minQ {
					minPos = curPos
				}
			}
			if count < in.minQ {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if curPos > minPos {
				var prevW int
				if unicodeMode {
					_, prevW = DecodeCodePointBefore(u16, curPos, true)
				} else {
					prevW = 1
				}
				nextTry := curPos - prevW
				if nextTry >= minPos {
					if err := st.pushBranch(backtrackFrame{
						kind:    btRepeatGreedy,
						pc:      st.pc + 2,
						minPos:  minPos,
						pos:     nextTry,
						undoLen: len(sc.Undo),
					}); err != nil {
						return false, err
					}
				}
			}
			st.pos = curPos
			st.pc += 2

		case opRepeatAtomLazy:
			atom := &insts[st.pc+1]
			rem := uint64(len(u16) - st.pos)
			if in.minQ > rem {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := st.pos
			for count < in.minQ {
				if err := st.fuel.charge(1); err != nil {
					return false, err
				}
				w, ok := st.matchAtomAt(atom, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
			}
			if count < in.minQ {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if in.maxQ < 0 || int64(count) < in.maxQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btRepeatLazy,
					pc:      st.pc,
					afterPC: st.pc + 2,
					pos:     curPos,
					count:   count,
					maxQ:    in.maxQ,
					undoLen: len(sc.Undo),
				}); err != nil {
					return false, err
				}
			}
			st.pos = curPos
			st.pc += 2

		case opRepeatSeqGreedy:
			seqLen := in.arg
			rem := uint64(len(u16) - st.pos)
			if in.minQ > 0 && in.minQ > rem/uint64(seqLen) {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := st.pos
			minPos := st.pos
			for in.maxQ < 0 || int64(count) < in.maxQ {
				if err := st.fuel.charge(uint64(seqLen)); err != nil {
					return false, err
				}
				w, ok := st.matchSeqAt(st.pc+1, seqLen, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
				if count == in.minQ {
					minPos = curPos
				}
			}
			if count < in.minQ {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if curPos > minPos {
				nextTry := st.stepBackSeq(curPos, seqLen)
				if nextTry >= minPos {
					if err := st.pushBranch(backtrackFrame{
						kind:    btRepeatSeqGreedy,
						pc:      st.pc + 1 + seqLen,
						minPos:  minPos,
						pos:     nextTry,
						seqLen:  seqLen,
						undoLen: len(sc.Undo),
					}); err != nil {
						return false, err
					}
				}
			}
			st.pos = curPos
			st.pc += 1 + seqLen

		case opRepeatSeqLazy:
			seqLen := in.arg
			rem := uint64(len(u16) - st.pos)
			if in.minQ > 0 && in.minQ > rem/uint64(seqLen) {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := st.pos
			for count < in.minQ {
				if err := st.fuel.charge(uint64(seqLen)); err != nil {
					return false, err
				}
				w, ok := st.matchSeqAt(st.pc+1, seqLen, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
			}
			if count < in.minQ {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if in.maxQ < 0 || int64(count) < in.maxQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btRepeatSeqLazy,
					pc:      st.pc,
					afterPC: st.pc + 1 + seqLen,
					pos:     curPos,
					seqLen:  seqLen,
					count:   count,
					maxQ:    in.maxQ,
					undoLen: len(sc.Undo),
				}); err != nil {
					return false, err
				}
			}
			st.pos = curPos
			st.pc += 1 + seqLen

		case opLookaheadStart:
			if err := st.fuel.charge(1); err != nil {
				return false, err
			}
			if len(sc.LA) >= maxBacktrackFrames {
				return false, ErrBacktrackLimit
			}
			if in.arg&2 != 0 {
				st.fuel.lookbehindDepth++
			}
			if err := growScratch(sc, &sc.LA, len(sc.LA)+1); err != nil {
				return false, err
			}
			sc.LA = append(sc.LA, lookaheadFrame{
				lookbehind:   in.arg&2 != 0,
				negative:     in.arg&1 != 0,
				savedPos:     st.pos,
				savedUndoLen: len(sc.Undo),
				savedBackLen: len(sc.BT),
				afterPC:      in.arg2,
			})
			st.pc++

		case opLookaheadEnd:
			la := sc.LA[len(sc.LA)-1]
			sc.LA = sc.LA[:len(sc.LA)-1]
			if la.lookbehind {
				st.fuel.lookbehindDepth--
			}
			sc.BT = sc.BT[:la.savedBackLen]
			if la.negative {
				st.rollbackUndo(la.savedUndoLen)
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pos = la.savedPos
			st.pc = la.afterPC

		default:
			return false, ErrOutOfFuel
		}
	}
}

func (st *runState) doBacktrackASCII() (cont bool, err error) {
	sc := st.scratch
	ascii := st.ascii
	classes := st.p.classes
	for {
		if len(sc.BT) == 0 {
			st.rollbackUndo(0)
			return false, nil
		}
		f := sc.BT[len(sc.BT)-1]
		sc.BT = sc.BT[:len(sc.BT)-1]
		st.rollbackUndo(f.undoLen)

		switch f.kind {
		case btBranch:
			st.pc = f.pc
			st.pos = f.pos
			return true, nil

		case btRepeatGreedy:
			if f.pos > f.minPos {
				nextTry := f.pos - 1
				if nextTry >= f.minPos {
					if err := st.pushBranch(backtrackFrame{
						kind:    btRepeatGreedy,
						pc:      f.pc,
						minPos:  f.minPos,
						pos:     nextTry,
						undoLen: f.undoLen,
					}); err != nil {
						return false, err
					}
				}
			}
			st.pc = f.pc
			st.pos = f.pos
			return true, nil

		case btRepeatLazy:
			if err := st.fuel.charge(1); err != nil {
				return false, err
			}
			if uint(f.pos) >= uint(len(ascii)) {
				continue
			}
			atom := st.insts[f.pc+1]
			c := ascii[f.pos]
			var ok bool
			switch atom.op {
			case opChar:
				ok = uint32(c) == atom.cp
			case opClass:
				cc := &classes[atom.arg]
				ok = (cc.asciiBitmap[c>>6] & (1 << (c & 63))) != 0
			case opDot:
				ok = atom.mods.DotAll || (c != '\n' && c != '\r')
			}
			if !ok {
				continue
			}
			newPos := f.pos + 1
			newCount := f.count + 1
			if f.maxQ < 0 || int64(newCount) < f.maxQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btRepeatLazy,
					pc:      f.pc,
					afterPC: f.afterPC,
					pos:     newPos,
					count:   newCount,
					maxQ:    f.maxQ,
					undoLen: f.undoLen,
				}); err != nil {
					return false, err
				}
			}
			st.pc = f.afterPC
			st.pos = newPos
			return true, nil
		}
	}
}

func (st *runState) runAtASCIIForward(startPos int) (bool, error) {
	st.pc = 0
	st.pos = startPos
	insts := st.insts
	ascii := st.ascii
	n := len(ascii)
	classes := st.p.classes
	caps := st.caps
	loops := st.loops
	sc := st.scratch
	fm := st.fuel

	for {
		if err := fm.charge(1); err != nil {
			return false, err
		}
		in := &insts[st.pc]
		switch in.op {
		case opMatch:
			return true, nil

		case opFail:
			ok, err := st.doBacktrackASCII()
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}

		case opJump:
			st.pc = in.arg

		case opSplit:
			if err := st.pushBranch(backtrackFrame{
				kind:    btBranch,
				pc:      in.arg2,
				pos:     st.pos,
				undoLen: len(sc.Undo),
			}); err != nil {
				return false, err
			}
			st.pc = in.arg

		case opChar:
			if st.pos >= n || uint32(ascii[st.pos]) != in.cp {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pos++
			st.pc++

		case opClass:
			if st.pos >= n {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			c := ascii[st.pos]
			cc := &classes[in.arg]
			if (cc.asciiBitmap[c>>6] & (1 << (c & 63))) == 0 {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pos++
			st.pc++

		case opDot:
			if st.pos >= n || (!in.mods.DotAll && (ascii[st.pos] == '\n' || ascii[st.pos] == '\r')) {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pos++
			st.pc++

		case opAnchor:
			ok := false
			switch AnchorKind(in.arg) {
			case AnchorStart:
				if st.pos == 0 {
					ok = true
				} else if in.mods.Multiline && (ascii[st.pos-1] == '\n' || ascii[st.pos-1] == '\r') {
					ok = true
				}
			case AnchorEnd:
				if st.pos == n {
					ok = true
				} else if in.mods.Multiline && (ascii[st.pos] == '\n' || ascii[st.pos] == '\r') {
					ok = true
				}
			case AnchorWordBoundary, AnchorNonWordBoundary:
				prevWord := st.pos > 0 && isASCIIWordByte(ascii[st.pos-1])
				currWord := st.pos < n && isASCIIWordByte(ascii[st.pos])
				if AnchorKind(in.arg) == AnchorWordBoundary {
					ok = prevWord != currWord
				} else {
					ok = prevWord == currWord
				}
			}
			if !ok {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pc++

		case opSaveStart:
			slot := 2 * in.arg
			if len(sc.Undo) < cap(sc.Undo) && len(sc.Undo) < maxCaptureUndoEntries {
				sc.Undo = append(sc.Undo, undoEntry{kind: undoCap, idx: slot, oldVal: caps[slot]})
			} else if err := st.pushCapUndo(slot, caps[slot]); err != nil {
				return false, err
			}
			caps[slot] = st.pos
			st.pc++

		case opSaveEnd:
			slot := 2*in.arg + 1
			if len(sc.Undo) < cap(sc.Undo) && len(sc.Undo) < maxCaptureUndoEntries {
				sc.Undo = append(sc.Undo, undoEntry{kind: undoCap, idx: slot, oldVal: caps[slot]})
			} else if err := st.pushCapUndo(slot, caps[slot]); err != nil {
				return false, err
			}
			caps[slot] = st.pos
			st.pc++

		case opRepeatAtomGreedy:
			atom := &insts[st.pc+1]
			rem := uint64(n - st.pos)
			if in.minQ > rem {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			limitPos := n
			if in.maxQ >= 0 && uint64(limitPos-st.pos) > uint64(in.maxQ) {
				limitPos = st.pos + int(in.maxQ)
			}
			startCur := st.pos
			curPos := startCur
			switch atom.op {
			case opClass:
				cc := &classes[atom.arg]
				bm0, bm1 := cc.asciiBitmap[0], cc.asciiBitmap[1]
				for curPos < limitPos {
					c := ascii[curPos]
					var bit uint64
					if c < 64 {
						bit = bm0 & (1 << c)
					} else {
						bit = bm1 & (1 << (c - 64))
					}
					if bit == 0 {
						break
					}
					curPos++
					if (curPos-startCur)&255 == 0 {
						if err := fm.charge(256); err != nil {
							return false, err
						}
					}
				}
			case opChar:
				if atom.cp < 128 {
					want := byte(atom.cp)
					for curPos < limitPos && ascii[curPos] == want {
						curPos++
						if (curPos-startCur)&255 == 0 {
							if err := fm.charge(256); err != nil {
								return false, err
							}
						}
					}
				}
			case opDot:
				if atom.mods.DotAll {
					curPos = limitPos
					if uint64(curPos-startCur) >= 256 {
						if err := fm.charge(uint64(curPos - startCur)); err != nil {
							return false, err
						}
						startCur = curPos
					}
				} else {
					for curPos < limitPos && ascii[curPos] != '\n' && ascii[curPos] != '\r' {
						curPos++
						if (curPos-startCur)&255 == 0 {
							if err := fm.charge(256); err != nil {
								return false, err
							}
						}
					}
				}
			}
			count := uint64(curPos - st.pos)
			remFuel := (uint64(curPos-startCur) & 255)
			if curPos < limitPos {
				remFuel++
			}
			if remFuel > 0 {
				if err := fm.charge(remFuel); err != nil {
					return false, err
				}
			}
			if count < in.minQ {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			minPos := st.pos + int(in.minQ)
			if curPos > minPos {
				nextTry := curPos - 1
				if len(sc.BT) < cap(sc.BT) && len(sc.BT) < maxBacktrackFrames {
					if err := fm.charge(1); err != nil {
						return false, err
					}
					sc.BT = append(sc.BT, backtrackFrame{
						kind:    btRepeatGreedy,
						pc:      st.pc + 2,
						minPos:  minPos,
						pos:     nextTry,
						undoLen: len(sc.Undo),
					})
				} else if err := st.pushBranch(backtrackFrame{
					kind:    btRepeatGreedy,
					pc:      st.pc + 2,
					minPos:  minPos,
					pos:     nextTry,
					undoLen: len(sc.Undo),
				}); err != nil {
					return false, err
				}
			}
			st.pos = curPos
			st.pc += 2

		case opRepeatAtomLazy:
			atom := &insts[st.pc+1]
			rem := uint64(n - st.pos)
			if in.minQ > rem {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := st.pos
			for count < in.minQ {
				if err := fm.charge(1); err != nil {
					return false, err
				}
				c := ascii[curPos]
				var ok bool
				switch atom.op {
				case opChar:
					ok = uint32(c) == atom.cp
				case opClass:
					cc := &classes[atom.arg]
					ok = (cc.asciiBitmap[c>>6] & (1 << (c & 63))) != 0
				case opDot:
					ok = atom.mods.DotAll || (c != '\n' && c != '\r')
				}
				if !ok {
					break
				}
				curPos++
				count++
			}
			if count < in.minQ {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if in.maxQ < 0 || int64(count) < in.maxQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btRepeatLazy,
					pc:      st.pc,
					afterPC: st.pc + 2,
					pos:     curPos,
					count:   count,
					maxQ:    in.maxQ,
					undoLen: len(sc.Undo),
				}); err != nil {
					return false, err
				}
			}
			st.pos = curPos
			st.pc += 2

		case opLoopInit:
			if in.minWidth > 0 && in.minQ > 0 {
				rem := uint64(n - st.pos)
				if in.minQ > rem || (in.minWidth > 1 && in.minQ > rem/in.minWidth) {
					cont, err := st.doBacktrackASCII()
					if err != nil {
						return false, err
					}
					if !cont {
						return false, nil
					}
					continue
				}
			}
			if err := st.pushLoopUndo(in.arg, loops[in.arg]); err != nil {
				return false, err
			}
			loops[in.arg] = loopState{iter: 0, startPos: 0}
			st.pc++

		case opLoopStepGreedy:
			ls := &loops[in.arg]
			if in.maxQ >= 0 && ls.iter >= uint64(in.maxQ) {
				st.pc = in.arg2
				continue
			}
			if ls.iter >= in.minQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btBranch,
					pc:      in.arg2,
					pos:     st.pos,
					undoLen: len(sc.Undo),
				}); err != nil {
					return false, err
				}
			}
			if err := st.pushLoopUndo(in.arg, *ls); err != nil {
				return false, err
			}
			firstCap := int(in.cp)
			lastCap := int(int32(in.minWidth))
			if firstCap > 0 && lastCap >= firstCap {
				if err := fm.charge(uint64(lastCap - firstCap + 1)); err != nil {
					return false, err
				}
				for g := firstCap; g <= lastCap; g++ {
					sIdx := 2 * g
					if caps[sIdx] != -1 {
						if err := st.pushCapUndo(sIdx, caps[sIdx]); err != nil {
							return false, err
						}
						caps[sIdx] = -1
					}
					if caps[sIdx+1] != -1 {
						if err := st.pushCapUndo(sIdx+1, caps[sIdx+1]); err != nil {
							return false, err
						}
						caps[sIdx+1] = -1
					}
				}
			}
			ls.startPos = st.pos
			st.pc++

		case opLoopStepLazy:
			ls := &loops[in.arg]
			if in.maxQ >= 0 && ls.iter >= uint64(in.maxQ) {
				st.pc = in.arg2
				continue
			}
			if ls.iter < in.minQ {
				st.pc++
				continue
			}
			if err := st.pushBranch(backtrackFrame{
				kind:    btBranch,
				pc:      st.pc + 1,
				pos:     st.pos,
				undoLen: len(sc.Undo),
			}); err != nil {
				return false, err
			}
			st.pc = in.arg2

		case opLoopEnterBody:
			ls := &loops[in.arg]
			if err := st.pushLoopUndo(in.arg, *ls); err != nil {
				return false, err
			}
			firstCap := int(in.cp)
			lastCap := int(int32(in.minWidth))
			if firstCap > 0 && lastCap >= firstCap {
				if err := fm.charge(uint64(lastCap - firstCap + 1)); err != nil {
					return false, err
				}
				for g := firstCap; g <= lastCap; g++ {
					sIdx := 2 * g
					if caps[sIdx] != -1 {
						if err := st.pushCapUndo(sIdx, caps[sIdx]); err != nil {
							return false, err
						}
						caps[sIdx] = -1
					}
					if caps[sIdx+1] != -1 {
						if err := st.pushCapUndo(sIdx+1, caps[sIdx+1]); err != nil {
							return false, err
						}
						caps[sIdx+1] = -1
					}
				}
			}
			ls.startPos = st.pos
			st.pc++

		case opLoopEnd:
			ls := &loops[in.arg]
			if ls.iter >= in.minQ && st.pos == ls.startPos {
				cont, err := st.doBacktrackASCII()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if err := st.pushLoopUndo(in.arg, *ls); err != nil {
				return false, err
			}
			ls.iter++
			st.pc = in.arg2

		default:
			return false, ErrOutOfFuel
		}
	}
}

// runAtForward is the forward-only UTF-16 execution loop used when !p.hasReverse,
// eliminating per-instruction reverse checks on all non-lookbehind patterns.
func (st *runState) runAtForward(startPos int) (bool, error) {
	st.pc = 0
	st.pos = startPos
	insts := st.insts
	u16 := st.u16
	caps := st.caps
	loops := st.loops
	sc := st.scratch
	unicodeMode := st.unicodeMode
	fm := st.fuel

	for {
		if err := fm.charge(1); err != nil {
			return false, err
		}
		in := &insts[st.pc]
		switch in.op {
		case opMatch:
			return true, nil

		case opFail:
			ok, err := st.doBacktrack()
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}

		case opJump:
			st.pc = in.arg

		case opSplit:
			if err := st.pushBranch(backtrackFrame{
				kind:    btBranch,
				pc:      in.arg2,
				pos:     st.pos,
				undoLen: len(sc.Undo),
			}); err != nil {
				return false, err
			}
			st.pc = in.arg

		case opChar, opDot, opClass:
			w, ok := st.matchAtomAt(in, st.pos)
			if !ok {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pos += w
			st.pc++

		case opStringSet:
			cont, err := st.execStringSet(&st.p.stringSets[in.arg], false)
			if err != nil {
				return false, err
			}
			if !cont {
				return false, nil
			}

		case opAnchor:
			ok := false
			switch AnchorKind(in.arg) {
			case AnchorStart:
				if st.pos == 0 {
					ok = true
				} else if in.mods.Multiline && IsLineTerminator(uint32(u16[st.pos-1])) {
					ok = true
				}
			case AnchorEnd:
				if st.pos == len(u16) {
					ok = true
				} else if in.mods.Multiline && IsLineTerminator(uint32(u16[st.pos])) {
					ok = true
				}
			case AnchorWordBoundary, AnchorNonWordBoundary:
				prevWord := false
				if st.pos > 0 {
					cp, _ := DecodeCodePointBefore(u16, st.pos, unicodeMode)
					prevWord = IsWordChar(cp, in.mods.IgnoreCase, unicodeMode)
				}
				currWord := false
				if st.pos < len(u16) {
					cp, _ := DecodeCodePointAt(u16, st.pos, unicodeMode)
					currWord = IsWordChar(cp, in.mods.IgnoreCase, unicodeMode)
				}
				if AnchorKind(in.arg) == AnchorWordBoundary {
					ok = prevWord != currWord
				} else {
					ok = prevWord == currWord
				}
			}
			if !ok {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pc++

		case opSaveStart:
			slot := 2 * in.arg
			if len(sc.Undo) < cap(sc.Undo) && len(sc.Undo) < maxCaptureUndoEntries {
				sc.Undo = append(sc.Undo, undoEntry{kind: undoCap, idx: slot, oldVal: caps[slot]})
			} else if err := st.pushCapUndo(slot, caps[slot]); err != nil {
				return false, err
			}
			caps[slot] = st.pos
			st.pc++

		case opSaveEnd:
			slot := 2*in.arg + 1
			if len(sc.Undo) < cap(sc.Undo) && len(sc.Undo) < maxCaptureUndoEntries {
				sc.Undo = append(sc.Undo, undoEntry{kind: undoCap, idx: slot, oldVal: caps[slot]})
			} else if err := st.pushCapUndo(slot, caps[slot]); err != nil {
				return false, err
			}
			caps[slot] = st.pos
			st.pc++

		case opBackref:
			g := in.arg
			if len(in.indices) > 0 {
				for _, candidate := range in.indices {
					if err := fm.charge(1); err != nil {
						return false, err
					}
					if caps[2*candidate] >= 0 && caps[2*candidate+1] >= 0 {
						g = candidate
						break
					}
				}
			}
			s, e := caps[2*g], caps[2*g+1]
			if s < 0 || e < 0 {
				st.pc++
				continue
			}
			ci := s
			pi := st.pos
			matched := true
			for ci < e {
				if err := fm.charge(1); err != nil {
					return false, err
				}
				if pi >= len(u16) {
					matched = false
					break
				}
				if unicodeMode && pi > 0 && IsTrailSurrogate(u16[pi]) && IsLeadSurrogate(u16[pi-1]) {
					matched = false
					break
				}
				c1, w1 := DecodeCodePointAt(u16[:e], ci, unicodeMode)
				c2, w2 := DecodeCodePointAt(u16, pi, unicodeMode)
				if in.mods.IgnoreCase {
					if Canonicalize(c1, unicodeMode) != Canonicalize(c2, unicodeMode) {
						matched = false
						break
					}
				} else if c1 != c2 {
					matched = false
					break
				}
				ci += w1
				pi += w2
			}
			if !matched {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pos = pi
			st.pc++

		case opLoopInit:
			if in.minWidth > 0 && in.minQ > 0 {
				rem := uint64(len(u16) - st.pos)
				if in.minQ > rem || (in.minWidth > 1 && in.minQ > rem/in.minWidth) {
					cont, err := st.doBacktrack()
					if err != nil {
						return false, err
					}
					if !cont {
						return false, nil
					}
					continue
				}
			}
			if err := st.pushLoopUndo(in.arg, loops[in.arg]); err != nil {
				return false, err
			}
			loops[in.arg] = loopState{iter: 0, startPos: 0}
			st.pc++

		case opLoopStepGreedy:
			ls := &loops[in.arg]
			if in.maxQ >= 0 && ls.iter >= uint64(in.maxQ) {
				st.pc = in.arg2
				continue
			}
			if ls.iter >= in.minQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btBranch,
					pc:      in.arg2,
					pos:     st.pos,
					undoLen: len(sc.Undo),
				}); err != nil {
					return false, err
				}
			}
			if err := st.pushLoopUndo(in.arg, *ls); err != nil {
				return false, err
			}
			firstCap := int(in.cp)
			lastCap := int(int32(in.minWidth))
			if firstCap > 0 && lastCap >= firstCap {
				if err := fm.charge(uint64(lastCap - firstCap + 1)); err != nil {
					return false, err
				}
				for g := firstCap; g <= lastCap; g++ {
					sIdx := 2 * g
					if caps[sIdx] != -1 {
						if err := st.pushCapUndo(sIdx, caps[sIdx]); err != nil {
							return false, err
						}
						caps[sIdx] = -1
					}
					if caps[sIdx+1] != -1 {
						if err := st.pushCapUndo(sIdx+1, caps[sIdx+1]); err != nil {
							return false, err
						}
						caps[sIdx+1] = -1
					}
				}
			}
			ls.startPos = st.pos
			st.pc++

		case opLoopStepLazy:
			ls := &loops[in.arg]
			if in.maxQ >= 0 && ls.iter >= uint64(in.maxQ) {
				st.pc = in.arg2
				continue
			}
			if ls.iter < in.minQ {
				st.pc++
				continue
			}
			if err := st.pushBranch(backtrackFrame{
				kind:    btBranch,
				pc:      st.pc + 1,
				pos:     st.pos,
				undoLen: len(sc.Undo),
			}); err != nil {
				return false, err
			}
			st.pc = in.arg2

		case opLoopEnterBody:
			ls := &loops[in.arg]
			if err := st.pushLoopUndo(in.arg, *ls); err != nil {
				return false, err
			}
			firstCap := int(in.cp)
			lastCap := int(int32(in.minWidth))
			if firstCap > 0 && lastCap >= firstCap {
				if err := fm.charge(uint64(lastCap - firstCap + 1)); err != nil {
					return false, err
				}
				for g := firstCap; g <= lastCap; g++ {
					sIdx := 2 * g
					if caps[sIdx] != -1 {
						if err := st.pushCapUndo(sIdx, caps[sIdx]); err != nil {
							return false, err
						}
						caps[sIdx] = -1
					}
					if caps[sIdx+1] != -1 {
						if err := st.pushCapUndo(sIdx+1, caps[sIdx+1]); err != nil {
							return false, err
						}
						caps[sIdx+1] = -1
					}
				}
			}
			ls.startPos = st.pos
			st.pc++

		case opLoopEnd:
			ls := &loops[in.arg]
			if ls.iter >= in.minQ && st.pos == ls.startPos {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if err := st.pushLoopUndo(in.arg, *ls); err != nil {
				return false, err
			}
			ls.iter++
			st.pc = in.arg2

		case opRepeatAtomGreedy:
			atom := &insts[st.pc+1]
			rem := uint64(len(u16) - st.pos)
			if in.minQ > rem {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := st.pos
			minPos := st.pos
			for in.maxQ < 0 || int64(count) < in.maxQ {
				if err := fm.charge(1); err != nil {
					return false, err
				}
				w, ok := st.matchAtomAt(atom, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
				if count == in.minQ {
					minPos = curPos
				}
			}
			if count < in.minQ {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if curPos > minPos {
				var prevW int
				if unicodeMode {
					_, prevW = DecodeCodePointBefore(u16, curPos, true)
				} else {
					prevW = 1
				}
				nextTry := curPos - prevW
				if nextTry >= minPos {
					if err := st.pushBranch(backtrackFrame{
						kind:    btRepeatGreedy,
						pc:      st.pc + 2,
						minPos:  minPos,
						pos:     nextTry,
						undoLen: len(sc.Undo),
					}); err != nil {
						return false, err
					}
				}
			}
			st.pos = curPos
			st.pc += 2

		case opRepeatAtomLazy:
			atom := &insts[st.pc+1]
			rem := uint64(len(u16) - st.pos)
			if in.minQ > rem {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := st.pos
			for count < in.minQ {
				if err := fm.charge(1); err != nil {
					return false, err
				}
				w, ok := st.matchAtomAt(atom, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
			}
			if count < in.minQ {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if in.maxQ < 0 || int64(count) < in.maxQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btRepeatLazy,
					pc:      st.pc,
					afterPC: st.pc + 2,
					pos:     curPos,
					count:   count,
					maxQ:    in.maxQ,
					undoLen: len(sc.Undo),
				}); err != nil {
					return false, err
				}
			}
			st.pos = curPos
			st.pc += 2

		case opRepeatSeqGreedy:
			seqLen := in.arg
			rem := uint64(len(u16) - st.pos)
			if in.minQ > 0 && in.minQ > rem/uint64(seqLen) {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := st.pos
			minPos := st.pos
			for in.maxQ < 0 || int64(count) < in.maxQ {
				if err := fm.charge(uint64(seqLen)); err != nil {
					return false, err
				}
				w, ok := st.matchSeqAt(st.pc+1, seqLen, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
				if count == in.minQ {
					minPos = curPos
				}
			}
			if count < in.minQ {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if curPos > minPos {
				nextTry := st.stepBackSeq(curPos, seqLen)
				if nextTry >= minPos {
					if err := st.pushBranch(backtrackFrame{
						kind:    btRepeatSeqGreedy,
						pc:      st.pc + 1 + seqLen,
						minPos:  minPos,
						pos:     nextTry,
						seqLen:  seqLen,
						undoLen: len(sc.Undo),
					}); err != nil {
						return false, err
					}
				}
			}
			st.pos = curPos
			st.pc += 1 + seqLen

		case opRepeatSeqLazy:
			seqLen := in.arg
			rem := uint64(len(u16) - st.pos)
			if in.minQ > 0 && in.minQ > rem/uint64(seqLen) {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := st.pos
			for count < in.minQ {
				if err := fm.charge(uint64(seqLen)); err != nil {
					return false, err
				}
				w, ok := st.matchSeqAt(st.pc+1, seqLen, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
			}
			if count < in.minQ {
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if in.maxQ < 0 || int64(count) < in.maxQ {
				if err := st.pushBranch(backtrackFrame{
					kind:    btRepeatSeqLazy,
					pc:      st.pc,
					afterPC: st.pc + 1 + seqLen,
					pos:     curPos,
					seqLen:  seqLen,
					count:   count,
					maxQ:    in.maxQ,
					undoLen: len(sc.Undo),
				}); err != nil {
					return false, err
				}
			}
			st.pos = curPos
			st.pc += 1 + seqLen

		case opLookaheadStart:
			if err := fm.charge(1); err != nil {
				return false, err
			}
			if len(sc.LA) >= maxBacktrackFrames {
				return false, ErrBacktrackLimit
			}
			if len(sc.LA) == cap(sc.LA) {
				if err := growScratch(sc, &sc.LA, len(sc.LA)+1); err != nil {
					return false, err
				}
			}
			sc.LA = append(sc.LA, lookaheadFrame{
				lookbehind:   false,
				negative:     in.arg&1 != 0,
				savedPos:     st.pos,
				savedUndoLen: len(sc.Undo),
				savedBackLen: len(sc.BT),
				afterPC:      in.arg2,
			})
			st.pc++

		case opLookaheadEnd:
			la := sc.LA[len(sc.LA)-1]
			sc.LA = sc.LA[:len(sc.LA)-1]
			sc.BT = sc.BT[:la.savedBackLen]
			if la.negative {
				st.rollbackUndo(la.savedUndoLen)
				cont, err := st.doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			st.pos = la.savedPos
			st.pc = la.afterPC

		default:
			return false, ErrOutOfFuel
		}
	}
}
