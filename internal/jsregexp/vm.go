package jsregexp

import (
	"errors"
	"unsafe"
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
	negative     bool
	savedPos     int
	savedUndoLen int
	savedBackLen int
	afterPC      int
}

const maxMatchScratchRetainBytes = 64 * 1024

// MatchScratch holds reusable per-caller buffers for Program.FindIndexInto so
// steady-state RegExp execution performs zero heap allocations.
// Callers MUST NOT share a MatchScratch concurrently or across reentrant calls.
type MatchScratch struct {
	Caps  []int
	Loops []loopState
	BT    []backtrackFrame
	Undo  []undoEntry
	LA    []lookaheadFrame
	U16   []uint16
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
// scratch or scratch.Reset().
func (p *Program) FindIndexInto(
	u16 []uint16,
	startPos int,
	sticky bool,
	scratch *MatchScratch,
	consumeFuel func(uint64) error,
) (caps []int, matched bool, err error) {
	if startPos < 0 {
		startPos = 0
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

	var fuelPending uint64
	var charged bool
	charge := func(n uint64) error {
		if consumeFuel == nil {
			return nil
		}
		fuelPending += n
		if fuelPending >= 16 {
			ticks := fuelPending >> 4
			fuelPending &= 15
			charged = true
			return consumeFuel(ticks)
		}
		return nil
	}

	caps, matched, err = p.findVMInto(u16, startPos, sticky, scratch, charge)
	if consumeFuel != nil && (fuelPending > 0 || !charged) {
		if err == nil || errors.Is(err, ErrBacktrackLimit) {
			fuelPending = 0
			charged = true
			if fErr := consumeFuel(1); fErr != nil {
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

func (p *Program) findPureLiteralRange(u16 []uint16, startPos int, sticky bool, charge func(uint64) error) (s, e int, ok bool, err error) {
	lit := p.pureLiteral
	if len(lit) == 0 {
		if err := charge(1); err != nil {
			return 0, 0, false, err
		}
		return startPos, startPos, true, nil
	}
	if startPos+len(lit) > len(u16) {
		return 0, 0, false, nil
	}
	unicodeMode := p.ParsedFlags.Unicode
	ignoreCase := p.pureLiteralMods.IgnoreCase

	pos := startPos
	for pos <= len(u16) {
		if err := charge(1); err != nil {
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
					if err := charge(1); err != nil {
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

func (p *Program) findVMInto(u16 []uint16, startPos int, sticky bool, scratch *MatchScratch, charge func(uint64) error) ([]int, bool, error) {
	if p.hasPureLiteral {
		s, e, ok, err := p.findPureLiteralRange(u16, startPos, sticky, charge)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return nil, false, nil
		}
		if cap(scratch.Caps) < 2 {
			scratch.Caps = make([]int, 2, 16)
		} else {
			scratch.Caps = scratch.Caps[:2]
		}
		scratch.Caps[0] = s
		scratch.Caps[1] = e
		return scratch.Caps, true, nil
	}

	numSlots := 2 * (p.NumCaptures + 1)
	if cap(scratch.Caps) < numSlots {
		initCap := numSlots
		if initCap < 16 {
			initCap = 16
		}
		scratch.Caps = make([]int, numSlots, initCap)
	} else {
		scratch.Caps = scratch.Caps[:numSlots]
	}
	caps := scratch.Caps

	var loops []loopState
	if p.numLoops > 0 {
		if cap(scratch.Loops) < p.numLoops {
			initCap := p.numLoops
			if initCap < 8 {
				initCap = 8
			}
			scratch.Loops = make([]loopState, p.numLoops, initCap)
		} else {
			scratch.Loops = scratch.Loops[:p.numLoops]
			clear(scratch.Loops)
		}
		loops = scratch.Loops
	}

	if err := charge(1 + uint64(len(caps)+len(loops))); err != nil {
		return nil, false, err
	}
	for i := range caps {
		caps[i] = -1
	}

	if cap(scratch.BT) < 32 {
		scratch.BT = make([]backtrackFrame, 0, 32)
	}
	if cap(scratch.Undo) < 32 {
		scratch.Undo = make([]undoEntry, 0, 32)
	}
	if cap(scratch.LA) < 8 {
		scratch.LA = make([]lookaheadFrame, 0, 8)
	}
	unicodeMode := p.ParsedFlags.Unicode

	tryStart := startPos
	for {
		if err := charge(1); err != nil {
			return nil, false, err
		}
		scratch.BT = scratch.BT[:0]
		scratch.Undo = scratch.Undo[:0]
		scratch.LA = scratch.LA[:0]

		matched, err := p.runAt(u16, tryStart, caps, loops, &scratch.BT, &scratch.Undo, &scratch.LA, charge)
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

func (p *Program) runAt(
	u16 []uint16,
	startPos int,
	caps []int,
	loops []loopState,
	backtrack *[]backtrackFrame,
	undo *[]undoEntry,
	laStack *[]lookaheadFrame,
	charge func(uint64) error,
) (bool, error) {
	pc := 0
	pos := startPos
	unicodeMode := p.ParsedFlags.Unicode
	insts := p.Instructions

	pushCapUndo := func(slot, oldVal int) error {
		if len(*undo) >= maxCaptureUndoEntries {
			return ErrBacktrackLimit
		}
		*undo = append(*undo, undoEntry{
			kind:   undoCap,
			idx:    slot,
			oldVal: oldVal,
		})
		return nil
	}

	pushLoopUndo := func(id int, st loopState) error {
		if len(*undo) >= maxCaptureUndoEntries {
			return ErrBacktrackLimit
		}
		*undo = append(*undo, undoEntry{
			kind:     undoLoop,
			idx:      id,
			oldIter:  st.iter,
			oldStart: st.startPos,
		})
		return nil
	}

	rollbackUndo := func(targetLen int) {
		u := *undo
		for i := len(u) - 1; i >= targetLen; i-- {
			e := u[i]
			if e.kind == undoCap {
				caps[e.idx] = e.oldVal
			} else {
				loops[e.idx] = loopState{iter: e.oldIter, startPos: e.oldStart}
			}
		}
		*undo = u[:targetLen]
	}

	pushBranch := func(frame backtrackFrame) error {
		if len(*backtrack) >= maxBacktrackFrames {
			return ErrBacktrackLimit
		}
		*backtrack = append(*backtrack, frame)
		return nil
	}

	matchAtomAt := func(in inst, at int) (width int, ok bool) {
		if at < 0 || at >= len(u16) {
			return 0, false
		}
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

	matchSeqAt := func(firstPC, seqLen, at int) (width int, ok bool) {
		p := at
		for i := 0; i < seqLen; i++ {
			w, matched := matchAtomAt(insts[firstPC+i], p)
			if !matched {
				return 0, false
			}
			p += w
		}
		return p - at, true
	}

	stepBackSeq := func(at, seqLen int) int {
		if !unicodeMode {
			return at - seqLen
		}
		p := at
		for i := 0; i < seqLen && p > 0; i++ {
			_, prevW := DecodeCodePointBefore(u16, p, true)
			p -= prevW
		}
		return p
	}

	doBacktrack := func() (cont bool, err error) {
		for {
			// Check if we hit the boundary of an active lookahead assertion.
			if len(*laStack) > 0 {
				top := (*laStack)[len(*laStack)-1]
				if len(*backtrack) == top.savedBackLen {
					*laStack = (*laStack)[:len(*laStack)-1]
					rollbackUndo(top.savedUndoLen)
					if top.negative {
						// Negative lookahead inner failed -> assertion succeeded!
						pos = top.savedPos
						pc = top.afterPC
						return true, nil
					}
					// Positive lookahead inner failed -> assertion failed; keep unwinding outer.
					continue
				}
			}
			if len(*backtrack) == 0 {
				rollbackUndo(0)
				return false, nil
			}
			bt := *backtrack
			f := bt[len(bt)-1]
			*backtrack = bt[:len(bt)-1]
			rollbackUndo(f.undoLen)

			switch f.kind {
			case btBranch:
				pc = f.pc
				pos = f.pos
				return true, nil

			case btRepeatGreedy:
				// f.pos is the next position to try at f.pc (afterPC).
				if f.pos > f.minPos {
					var prevW int
					if unicodeMode {
						_, prevW = DecodeCodePointBefore(u16, f.pos, true)
					} else {
						prevW = 1
					}
					nextTry := f.pos - prevW
					if nextTry >= f.minPos {
						if err := pushBranch(backtrackFrame{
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
				pc = f.pc
				pos = f.pos
				return true, nil

			case btRepeatLazy:
				if err := charge(1); err != nil {
					return false, err
				}
				atom := insts[f.pc+1]
				w, ok := matchAtomAt(atom, f.pos)
				if !ok {
					continue
				}
				newPos := f.pos + w
				newCount := f.count + 1
				if f.maxQ < 0 || int64(newCount) < f.maxQ {
					if err := pushBranch(backtrackFrame{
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
				pc = f.afterPC
				pos = newPos
				return true, nil

			case btRepeatSeqGreedy:
				if f.pos > f.minPos {
					nextTry := stepBackSeq(f.pos, f.seqLen)
					if nextTry >= f.minPos {
						if err := pushBranch(backtrackFrame{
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
				pc = f.pc
				pos = f.pos
				return true, nil

			case btRepeatSeqLazy:
				if err := charge(uint64(f.seqLen)); err != nil {
					return false, err
				}
				w, ok := matchSeqAt(f.pc+1, f.seqLen, f.pos)
				if !ok {
					continue
				}
				newPos := f.pos + w
				newCount := f.count + 1
				if f.maxQ < 0 || int64(newCount) < f.maxQ {
					if err := pushBranch(backtrackFrame{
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
				pc = f.afterPC
				pos = newPos
				return true, nil
			}
		}
	}

	for {
		if err := charge(1); err != nil {
			return false, err
		}
		in := insts[pc]
		switch in.op {
		case opMatch:
			return true, nil

		case opFail:
			ok, err := doBacktrack()
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}

		case opJump:
			pc = in.arg

		case opSplit:
			if err := pushBranch(backtrackFrame{
				kind:    btBranch,
				pc:      in.arg2,
				pos:     pos,
				undoLen: len(*undo),
			}); err != nil {
				return false, err
			}
			pc = in.arg

		case opChar, opDot, opClass:
			w, ok := matchAtomAt(in, pos)
			if !ok {
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			pos += w
			pc++

		case opAnchor:
			ok := false
			switch AnchorKind(in.arg) {
			case AnchorStart:
				if pos == 0 {
					ok = true
				} else if in.mods.Multiline && IsLineTerminator(uint32(u16[pos-1])) {
					ok = true
				}
			case AnchorEnd:
				if pos == len(u16) {
					ok = true
				} else if in.mods.Multiline && IsLineTerminator(uint32(u16[pos])) {
					ok = true
				}
			case AnchorWordBoundary, AnchorNonWordBoundary:
				prevWord := false
				if pos > 0 {
					cp, _ := DecodeCodePointBefore(u16, pos, unicodeMode)
					prevWord = IsWordChar(cp, in.mods.IgnoreCase, unicodeMode)
				}
				currWord := false
				if pos < len(u16) {
					cp, _ := DecodeCodePointAt(u16, pos, unicodeMode)
					currWord = IsWordChar(cp, in.mods.IgnoreCase, unicodeMode)
				}
				if AnchorKind(in.arg) == AnchorWordBoundary {
					ok = prevWord != currWord
				} else {
					ok = prevWord == currWord
				}
			}
			if !ok {
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			pc++

		case opSaveStart:
			slot := 2 * in.arg
			if err := pushCapUndo(slot, caps[slot]); err != nil {
				return false, err
			}
			caps[slot] = pos
			pc++

		case opSaveEnd:
			slot := 2*in.arg + 1
			if err := pushCapUndo(slot, caps[slot]); err != nil {
				return false, err
			}
			caps[slot] = pos
			pc++

		case opBackref:
			g := in.arg
			s, e := caps[2*g], caps[2*g+1]
			if s < 0 || e < 0 {
				pc++
				continue
			}
			ci := s
			pi := pos
			matched := true
			for ci < e {
				if err := charge(1); err != nil {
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
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			pos = pi
			pc++

		case opLoopInit:
			if in.minWidth > 0 && in.minQ > 0 {
				rem := uint64(len(u16) - pos)
				if in.minQ > rem || (in.minWidth > 1 && in.minQ > rem/in.minWidth) {
					cont, err := doBacktrack()
					if err != nil {
						return false, err
					}
					if !cont {
						return false, nil
					}
					continue
				}
			}
			if err := pushLoopUndo(in.arg, loops[in.arg]); err != nil {
				return false, err
			}
			loops[in.arg] = loopState{iter: 0, startPos: 0}
			pc++

		case opLoopStepGreedy:
			st := &loops[in.arg]
			if in.maxQ >= 0 && st.iter >= uint64(in.maxQ) {
				pc = in.arg2
				continue
			}
			if st.iter >= in.minQ {
				if err := pushBranch(backtrackFrame{
					kind:    btBranch,
					pc:      in.arg2,
					pos:     pos,
					undoLen: len(*undo),
				}); err != nil {
					return false, err
				}
			}
			if err := pushLoopUndo(in.arg, *st); err != nil {
				return false, err
			}
			firstCap := int(in.cp)
			lastCap := int(int32(in.minWidth))
			if firstCap > 0 && lastCap >= firstCap {
				if err := charge(uint64(lastCap - firstCap + 1)); err != nil {
					return false, err
				}
				for g := firstCap; g <= lastCap; g++ {
					sIdx := 2 * g
					if caps[sIdx] != -1 {
						if err := pushCapUndo(sIdx, caps[sIdx]); err != nil {
							return false, err
						}
						caps[sIdx] = -1
					}
					if caps[sIdx+1] != -1 {
						if err := pushCapUndo(sIdx+1, caps[sIdx+1]); err != nil {
							return false, err
						}
						caps[sIdx+1] = -1
					}
				}
			}
			st.startPos = pos
			pc++

		case opLoopStepLazy:
			st := &loops[in.arg]
			if in.maxQ >= 0 && st.iter >= uint64(in.maxQ) {
				pc = in.arg2
				continue
			}
			if st.iter < in.minQ {
				pc++
				continue
			}
			if err := pushBranch(backtrackFrame{
				kind:    btBranch,
				pc:      pc + 1,
				pos:     pos,
				undoLen: len(*undo),
			}); err != nil {
				return false, err
			}
			pc = in.arg2

		case opLoopEnterBody:
			st := &loops[in.arg]
			if err := pushLoopUndo(in.arg, *st); err != nil {
				return false, err
			}
			firstCap := int(in.cp)
			lastCap := int(int32(in.minWidth))
			if firstCap > 0 && lastCap >= firstCap {
				if err := charge(uint64(lastCap - firstCap + 1)); err != nil {
					return false, err
				}
				for g := firstCap; g <= lastCap; g++ {
					sIdx := 2 * g
					if caps[sIdx] != -1 {
						if err := pushCapUndo(sIdx, caps[sIdx]); err != nil {
							return false, err
						}
						caps[sIdx] = -1
					}
					if caps[sIdx+1] != -1 {
						if err := pushCapUndo(sIdx+1, caps[sIdx+1]); err != nil {
							return false, err
						}
						caps[sIdx+1] = -1
					}
				}
			}
			st.startPos = pos
			pc++

		case opLoopEnd:
			st := &loops[in.arg]
			if st.iter >= in.minQ && pos == st.startPos {
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if err := pushLoopUndo(in.arg, *st); err != nil {
				return false, err
			}
			st.iter++
			pc = in.arg2

		case opRepeatAtomGreedy:
			atom := insts[pc+1]
			rem := uint64(len(u16) - pos)
			if in.minQ > rem {
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := pos
			minPos := pos
			for in.maxQ < 0 || int64(count) < in.maxQ {
				if err := charge(1); err != nil {
					return false, err
				}
				w, ok := matchAtomAt(atom, curPos)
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
				cont, err := doBacktrack()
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
					if err := pushBranch(backtrackFrame{
						kind:    btRepeatGreedy,
						pc:      pc + 2,
						minPos:  minPos,
						pos:     nextTry,
						undoLen: len(*undo),
					}); err != nil {
						return false, err
					}
				}
			}
			pos = curPos
			pc += 2

		case opRepeatAtomLazy:
			atom := insts[pc+1]
			rem := uint64(len(u16) - pos)
			if in.minQ > rem {
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := pos
			for count < in.minQ {
				if err := charge(1); err != nil {
					return false, err
				}
				w, ok := matchAtomAt(atom, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
			}
			if count < in.minQ {
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if in.maxQ < 0 || int64(count) < in.maxQ {
				if err := pushBranch(backtrackFrame{
					kind:    btRepeatLazy,
					pc:      pc,
					afterPC: pc + 2,
					pos:     curPos,
					count:   count,
					maxQ:    in.maxQ,
					undoLen: len(*undo),
				}); err != nil {
					return false, err
				}
			}
			pos = curPos
			pc += 2

		case opRepeatSeqGreedy:
			seqLen := in.arg
			rem := uint64(len(u16) - pos)
			if in.minQ > 0 && in.minQ > rem/uint64(seqLen) {
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := pos
			minPos := pos
			for in.maxQ < 0 || int64(count) < in.maxQ {
				if err := charge(uint64(seqLen)); err != nil {
					return false, err
				}
				w, ok := matchSeqAt(pc+1, seqLen, curPos)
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
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if curPos > minPos {
				nextTry := stepBackSeq(curPos, seqLen)
				if nextTry >= minPos {
					if err := pushBranch(backtrackFrame{
						kind:    btRepeatSeqGreedy,
						pc:      pc + 1 + seqLen,
						minPos:  minPos,
						pos:     nextTry,
						seqLen:  seqLen,
						undoLen: len(*undo),
					}); err != nil {
						return false, err
					}
				}
			}
			pos = curPos
			pc += 1 + seqLen

		case opRepeatSeqLazy:
			seqLen := in.arg
			rem := uint64(len(u16) - pos)
			if in.minQ > 0 && in.minQ > rem/uint64(seqLen) {
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			var count uint64
			curPos := pos
			for count < in.minQ {
				if err := charge(uint64(seqLen)); err != nil {
					return false, err
				}
				w, ok := matchSeqAt(pc+1, seqLen, curPos)
				if !ok {
					break
				}
				curPos += w
				count++
			}
			if count < in.minQ {
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			if in.maxQ < 0 || int64(count) < in.maxQ {
				if err := pushBranch(backtrackFrame{
					kind:    btRepeatSeqLazy,
					pc:      pc,
					afterPC: pc + 1 + seqLen,
					pos:     curPos,
					seqLen:  seqLen,
					count:   count,
					maxQ:    in.maxQ,
					undoLen: len(*undo),
				}); err != nil {
					return false, err
				}
			}
			pos = curPos
			pc += 1 + seqLen

		case opLookaheadStart:
			if len(*laStack) >= maxBacktrackFrames {
				return false, ErrBacktrackLimit
			}
			*laStack = append(*laStack, lookaheadFrame{
				negative:     in.arg != 0,
				savedPos:     pos,
				savedUndoLen: len(*undo),
				savedBackLen: len(*backtrack),
				afterPC:      in.arg2,
			})
			pc++

		case opLookaheadEnd:
			la := (*laStack)[len(*laStack)-1]
			*laStack = (*laStack)[:len(*laStack)-1]
			*backtrack = (*backtrack)[:la.savedBackLen]
			if la.negative {
				rollbackUndo(la.savedUndoLen)
				cont, err := doBacktrack()
				if err != nil {
					return false, err
				}
				if !cont {
					return false, nil
				}
				continue
			}
			pos = la.savedPos
			pc = la.afterPC

		default:
			return false, ErrOutOfFuel
		}
	}
}
