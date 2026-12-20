package jsregexp

import (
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
}

func (m *fuelMeter) charge(n uint64) error {
	if m.lookbehindDepth > 0 {
		if n > maxLookbehindSteps-m.lookbehindSteps {
			return ErrBacktrackLimit
		}
		m.lookbehindSteps += n
	}
	if m.consume == nil {
		return nil
	}
	m.pending += n
	if m.pending >= 16 {
		ticks := m.pending >> 4
		m.pending &= 15
		m.charged = true
		return m.consume(ticks)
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
	if len(u16) != 0 && len(scratch.U16) != 0 && &u16[0] == &scratch.U16[0] {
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
	if err := growScratch(scratch, &scratch.Caps, numSlots); err != nil {
		return nil, false, err
	}
	scratch.Caps = scratch.Caps[:numSlots]
	caps := scratch.Caps
	if err := growScratch(scratch, &scratch.Loops, p.numLoops); err != nil {
		return nil, false, err
	}
	scratch.Loops = scratch.Loops[:p.numLoops]
	loops := scratch.Loops
	clear(loops)
	for i := range caps {
		caps[i] = -1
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

		matched, err := st.runAt(tryStart)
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
	caps        []int
	loops       []loopState
	scratch     *MatchScratch
	fuel        *fuelMeter
	pc          int
	pos         int
	unicodeMode bool
}

func (st *runState) pushCapUndo(slot, oldVal int) error {
	if len(st.scratch.Undo) >= maxCaptureUndoEntries {
		return ErrBacktrackLimit
	}
	if err := growScratch(st.scratch, &st.scratch.Undo, len(st.scratch.Undo)+1); err != nil {
		return err
	}
	st.scratch.Undo = append(st.scratch.Undo, undoEntry{
		kind:   undoCap,
		idx:    slot,
		oldVal: oldVal,
	})
	return nil
}

func (st *runState) pushLoopUndo(id int, ls loopState) error {
	if len(st.scratch.Undo) >= maxCaptureUndoEntries {
		return ErrBacktrackLimit
	}
	if err := growScratch(st.scratch, &st.scratch.Undo, len(st.scratch.Undo)+1); err != nil {
		return err
	}
	st.scratch.Undo = append(st.scratch.Undo, undoEntry{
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
	if len(st.scratch.BT) >= maxBacktrackFrames {
		return ErrBacktrackLimit
	}
	if err := growScratch(st.scratch, &st.scratch.BT, len(st.scratch.BT)+1); err != nil {
		return err
	}
	st.scratch.BT = append(st.scratch.BT, frame)
	return nil
}

func (st *runState) matchAtomAt(in inst, at int) (width int, ok bool) {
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
	return st.p.matchAtomSlow(in, st.u16, at, st.unicodeMode)
}

func (st *runState) matchSeqAt(firstPC, seqLen, at int) (width int, ok bool) {
	p := at
	for i := 0; i < seqLen; i++ {
		w, matched := st.matchAtomAt(st.insts[firstPC+i], p)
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
			atom := st.insts[f.pc+1]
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
		in := insts[st.pc]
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
			atom := insts[st.pc+1]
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
			atom := insts[st.pc+1]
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
