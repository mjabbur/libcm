package arena

import (
	"encoding/binary"
	"math/bits"

	"github.com/mjabbur/libcm/value"
)

const (
	gcPageShift        = 7          // 128-byte pages for forwarding lookup
	gcFlatFwdMaxSpan   = 256 * 1024 // use O(1) flat forwarding table up to 256 KiB span
	minDynamicHeadroom = 256 * 1024 // 256 KiB minimum dynamic headroom when limit permits
	minSmallHeadroom   = 4096       // 4 KiB floor for tiny arenas
)

func computeNextThreshold(top, baseEnd, limit uint32) uint32 {
	if top >= limit {
		return limit
	}
	liveDynamic := uint32(0)
	if top > baseEnd {
		liveDynamic = top - baseEnd
	}
	remaining := limit - top
	headroom := uint32(minDynamicHeadroom)
	if quarterRem := remaining / 4; headroom > quarterRem {
		headroom = quarterRem
		if headroom < minSmallHeadroom {
			headroom = minSmallHeadroom
		}
	}
	grow := liveDynamic
	if grow < headroom {
		grow = headroom
	}
	if grow > remaining {
		return limit
	}
	return top + grow
}

func (a *Arena) markCell(off, compactStart uint32, work []uint32, live int) ([]uint32, int) {
	if off >= compactStart && off < a.top && (a.buf[off+1]&gcMarkBit) == 0 {
		a.buf[off+1] |= gcMarkBit
		live++
		if a.buf[off] != byte(KindString) {
			work = append(work, off)
		}
	}
	return work, live
}

func (a *Arena) isLiveRefAt(off, compactStart uint32) bool {
	if off == NullOffset {
		return false
	}
	if off < compactStart {
		return true
	}
	return off < a.top && (a.buf[off+1]&gcMarkBit) != 0
}

func remapOffset(pageIdx []uint32, fwd []fwdEntry, compactStart, top, oldOff uint32) uint32 {
	if oldOff < compactStart || oldOff >= top {
		return oldOff
	}
	p := (oldOff - compactStart) >> gcPageShift
	lo := pageIdx[p]
	hi := pageIdx[p+1]
	for ; lo < hi; lo++ {
		e := fwd[lo]
		if e.oldOff == oldOff {
			return e.newOff
		}
		if e.oldOff > oldOff {
			return NullOffset
		}
	}
	return NullOffset
}

func remapValFast(pageIdx []uint32, fwd []fwdEntry, fwdMap []uint32, compactStart, top uint32, v value.Value) value.Value {
	if !v.IsRef() {
		return v
	}
	oldOff := v.RefOffset()
	if oldOff < compactStart || oldOff >= top {
		return v
	}
	var newOff uint32
	if len(fwdMap) > 0 {
		newOff = fwdMap[(oldOff-compactStart)>>3]
	} else {
		newOff = remapOffset(pageIdx, fwd, compactStart, top, oldOff)
	}
	if newOff == oldOff {
		return v
	}
	return v.WithRefOffset(newOff)
}

// Collect runs a 4-pass in-place sliding mark-compact garbage collection over
// the dynamic region [baseEnd, top):
//   - Pass 1 (Mark): iterative worklist mark starting from KindRoots, any
//     outgoing references in the sealed base image [rootsCellSize, baseEnd),
//     and extraRoots.
//   - Pass 2 (Forward): single linear scan over [baseEnd, top) computing each
//     live cell's compacted destination offset.
//   - Pass 3 (Update): rewrite every uint32 cell handle and traced Value ref
//     in KindRoots, [rootsCellSize, baseEnd), live cells in [baseEnd, top),
//     and caller-held roots via updateExtra(remap).
//   - Pass 4 (Slide): slide live cells downward in place, clear mark bits,
//     zero the reclaimed tail, and update top/gcThreshold.
//
// If pending finalizers would exceed the memory budget, Collect returns OOM
// without changing the heap, the pending queue, or any caller-held roots.
func (a *Arena) remapCollectedOffset(oldOff uint32) uint32 {
	if oldOff < a.gcRemapCompactStart || oldOff >= a.gcRemapTop {
		return oldOff
	}
	if a.gcRemapUseMap {
		return a.gcFwdMap[(oldOff-a.gcRemapCompactStart)>>3]
	}
	return remapOffset(a.gcPageIdx, a.gcFwd, a.gcRemapCompactStart, a.gcRemapTop, oldOff)
}

func (a *Arena) Collect(extraRoots []uint32, updateExtra func(remap func(uint32) uint32)) error {
	compactStart := a.baseEnd
	if compactStart < rootsCellSize {
		compactStart = rootsCellSize
	}
	top := a.top
	if top <= compactStart {
		a.gcCount++
		if a.gcZeal != 0 {
			a.gcZealSkip = 1
		}
		a.gcThreshold = computeNextThreshold(top, compactStart, a.heapLimit())
		a.gcPending = top >= a.gcThreshold
		return nil
	}

	// ---- Pass 1: Iterative Mark ----
	work := a.gcWork[:0]
	liveCells := 0
	a.gcWeakMaps = a.gcWeakMaps[:0]
	a.gcWeakSets = a.gcWeakSets[:0]
	a.gcWeakRefs = a.gcWeakRefs[:0]
	a.gcFinRegs = a.gcFinRegs[:0]

	// Seed from KindRoots at offset 0.
	work, liveCells = a.traceCellMark(RootsOffset, compactStart, work, liveCells)

	// Seed from any mutated base-image cells in [rootsCellSize, compactStart)
	// that point into [compactStart, top).
	if a.baseCardFirstCell == nil {
		for cur := rootsCellSize; cur < compactStart; {
			sz := a.CellSizeOf(cur)
			if sz < CellHeaderSize {
				break
			}
			work, liveCells = a.traceCellMark(cur, compactStart, work, liveCells)
			cur += sz
		}
	} else {
		var lastEnd uint32
		for wi, word := range a.dirtyBase {
			for word != 0 {
				bit := uint32(bits.TrailingZeros64(word))
				word &= word - 1
				card := (uint32(wi) << 6) | bit
				if int(card) >= len(a.baseCardFirstCell) {
					break
				}
				cur := a.baseCardFirstCell[card]
				if cur < rootsCellSize {
					cur = rootsCellSize
				}
				if cur < lastEnd {
					cur = lastEnd
				}
				// uint64 arithmetic: (card+1)<<baseCardShift wraps uint32 for the
				// last card of a near-4GiB base image, which would skip the card.
				cardEnd := compactStart
				if end64 := (uint64(card) + 1) << baseCardShift; end64 < uint64(compactStart) {
					cardEnd = uint32(end64)
				}
				for cur < cardEnd {
					sz := a.CellSizeOf(cur)
					if sz < CellHeaderSize {
						cur = compactStart
						break
					}
					work, liveCells = a.traceCellMark(cur, compactStart, work, liveCells)
					cur += sz
				}
				if cur > lastEnd {
					lastEnd = cur
				}
			}
		}
	}

	// Seed from any already-queued finalizers not yet drained.
	queue := a.pendingFinalizers()
	for i := range queue {
		entry := &queue[i]
		work, liveCells = a.markCell(entry.registryOff, compactStart, work, liveCells)
		cb := entry.Callback
		if cb.IsRef() {
			work, liveCells = a.markCell(cb.RefOffset(), compactStart, work, liveCells)
		}
		hv := entry.HeldValue
		if hv.IsRef() {
			work, liveCells = a.markCell(hv.RefOffset(), compactStart, work, liveCells)
		}
	}

	// Seed from caller-supplied extraRoots.
	for _, off := range extraRoots {
		work, liveCells = a.markCell(off, compactStart, work, liveCells)
	}

	// Drain worklist iteratively (zero recursion).
	for len(work) > 0 {
		last := len(work) - 1
		off := work[last]
		work = work[:last]
		work, liveCells = a.traceCellMark(off, compactStart, work, liveCells)
	}

	// Ephemeron fixed-point loop for WeakMap:
	// If a live WeakMap contains a key that is live, mark its associated value
	// and drain the worklist (which may mark further keys or WeakMaps).
	for len(a.gcWeakMaps) > 0 {
		changed := false
		for i := 0; i < len(a.gcWeakMaps); i++ {
			wmOff := a.gcWeakMaps[i]
			n := a.getU32(wmOff + wmCountOff)
			base := wmOff + wmDataOff
			for j := uint32(0); j < n; j++ {
				eOff := base + j*wmEntrySize
				k := a.getVal(eOff)
				if !k.IsRef() || !a.isLiveRefAt(k.RefOffset(), compactStart) {
					continue
				}
				v := a.getVal(eOff + 8)
				if v.IsRef() && !a.isLiveRefAt(v.RefOffset(), compactStart) {
					work, liveCells = a.markCell(v.RefOffset(), compactStart, work, liveCells)
					changed = true
				}
			}
		}
		if !changed {
			break
		}
		for len(work) > 0 {
			last := len(work) - 1
			off := work[last]
			work = work[:last]
			work, liveCells = a.traceCellMark(off, compactStart, work, liveCells)
		}
	}
	a.gcWork = work[:0]

	// ---- Pass 2: Compute Forwarding Offsets ----
	if cap(a.gcFwd) < liveCells {
		a.gcFwd = make([]fwdEntry, 0, liveCells)
	}
	buf := a.buf[:top]
	fwd := a.gcFwd[:cap(a.gcFwd)]
	var n int
	dst := compactStart
	for cur := compactStart; uint64(cur)+8 <= uint64(top); {
		hdr := LEU64(buf[cur:])
		sz := uint32(hdr >> 32)
		if sz < CellHeaderSize {
			break
		}
		if (hdr & (uint64(gcMarkBit) << 8)) != 0 {
			if n < len(fwd) {
				fwd[n] = fwdEntry{oldOff: cur, newOff: dst, size: sz}
			} else {
				fwd = append(fwd, fwdEntry{oldOff: cur, newOff: dst, size: sz})
			}
			n++
			dst += sz
		}
		cur += sz
	}
	fwd = fwd[:n]

	// Count newly pending callbacks while weak references are still intact.
	// On budget failure the only heap writes to undo are the mark bits.
	var pending int
	for _, frOff := range a.gcFinRegs {
		n := a.getU32(frOff + frCountOff)
		base := frOff + frDataOff
		for i := uint32(0); i < n; i++ {
			target := a.getVal(base + i*frEntrySize)
			if target.IsRef() && !a.isLiveRefAt(target.RefOffset(), compactStart) {
				pending++
			}
		}
	}
	if err := a.reserveFinalizers(pending, dst); err != nil {
		for _, entry := range fwd {
			buf[entry.oldOff+1] &^= gcMarkBit
		}
		a.gcFwd = fwd[:0]
		a.clearGCScratch()
		return err
	}

	// ---- Post-Mark Weak Reference Processing ----
	// Drop dead entries from WeakMaps, WeakSets, clear dead WeakRefs, and enqueue
	// FinalizationRegistry callbacks for collected targets.
	for _, wmOff := range a.gcWeakMaps {
		n := a.getU32(wmOff + wmCountOff)
		base := wmOff + wmDataOff
		var writeIdx uint32
		for i := uint32(0); i < n; i++ {
			eOff := base + i*wmEntrySize
			k := a.getVal(eOff)
			if k.IsRef() && a.isLiveRefAt(k.RefOffset(), compactStart) {
				if writeIdx != i {
					dstOff := base + writeIdx*wmEntrySize
					a.putVal(dstOff, k)
					a.putVal(dstOff+8, a.getVal(eOff+8))
				}
				writeIdx++
			}
		}
		if writeIdx < n {
			clear(a.buf[base+writeIdx*wmEntrySize : base+n*wmEntrySize])
			a.putU32(wmOff+wmCountOff, writeIdx)
		}
	}
	for _, wsOff := range a.gcWeakSets {
		n := a.getU32(wsOff + wsCountOff)
		base := wsOff + wsDataOff
		var writeIdx uint32
		for i := uint32(0); i < n; i++ {
			eOff := base + i*wsEntrySize
			k := a.getVal(eOff)
			if k.IsRef() && a.isLiveRefAt(k.RefOffset(), compactStart) {
				if writeIdx != i {
					a.putVal(base+writeIdx*wsEntrySize, k)
				}
				writeIdx++
			}
		}
		if writeIdx < n {
			clear(a.buf[base+writeIdx*wsEntrySize : base+n*wsEntrySize])
			a.putU32(wsOff+wsCountOff, writeIdx)
		}
	}
	for _, wrOff := range a.gcWeakRefs {
		t := a.getVal(wrOff + wrTargetOff)
		if t.IsRef() && !a.isLiveRefAt(t.RefOffset(), compactStart) {
			a.putVal(wrOff+wrTargetOff, value.Undefined())
		}
	}
	for _, frOff := range a.gcFinRegs {
		cb := a.getVal(frOff + frCallbackOff)
		n := a.getU32(frOff + frCountOff)
		base := frOff + frDataOff
		var writeIdx uint32
		for i := uint32(0); i < n; i++ {
			eOff := base + i*frEntrySize
			tok := a.getVal(eOff + 16)
			if tok.IsRef() && !a.isLiveRefAt(tok.RefOffset(), compactStart) {
				tok = value.Undefined()
				a.putVal(eOff+16, tok)
			}
			t := a.getVal(eOff)
			if t.IsRef() && !a.isLiveRefAt(t.RefOffset(), compactStart) {
				// Keep a cancellable registration until cleanup begins.
				a.gcFinalizers = append(a.gcFinalizers, pendingFinalizer{
					FinalizerEntry: FinalizerEntry{Callback: cb, HeldValue: a.getVal(eOff + 8)},
					registryOff:    frOff,
					token:          tok,
				})
				continue
			}
			if writeIdx != i {
				dstOff := base + writeIdx*frEntrySize
				copy(a.buf[dstOff:dstOff+frEntrySize], a.buf[eOff:eOff+frEntrySize])
				if dstOff < compactStart {
					a.markBaseDirty(dstOff)
					a.markBaseDirty(dstOff + frEntrySize - 1)
				}
			}
			writeIdx++
		}
		if writeIdx < n {
			clear(a.buf[base+writeIdx*frEntrySize : base+n*frEntrySize])
			a.putU32(frOff+frCountOff, writeIdx)
		}
	}
	a.gcWeakMaps = a.gcWeakMaps[:0]
	a.gcWeakSets = a.gcWeakSets[:0]
	a.gcWeakRefs = a.gcWeakRefs[:0]
	a.gcFinRegs = a.gcFinRegs[:0]

	var zealPad uint32
	if a.gcZeal != 0 && len(fwd) > 0 && fwd[0].newOff == fwd[0].oldOff {
		const padBytes uint32 = 16
		if padBytes <= a.heapLimit()-dst {
			zealPad = padBytes
			for i := range fwd {
				fwd[i].newOff += zealPad
			}
			dst += zealPad
		}
	}
	a.gcFwd = fwd

	// Fast path: if every cell in [compactStart, top) survived without moving,
	// clear mark bits and skip pointer rewriting and sliding.
	if zealPad == 0 && dst == top {
		for i := range fwd {
			buf[fwd[i].oldOff+1] &^= gcMarkBit
		}
		a.gcFwd = fwd[:0]
		a.gcCount++
		if a.gcZeal != 0 {
			a.gcZealSkip = 1
		}
		a.gcThreshold = computeNextThreshold(top, compactStart, a.heapLimit())
		a.gcPending = top >= a.gcThreshold
		return nil
	}

	// ---- Pass 3: Update Pointers ----
	span := top - compactStart
	var fwdMap []uint32
	var pageIdx []uint32
	if span <= gcFlatFwdMaxSpan && len(fwd) >= 128 {
		slots := int(span >> 3)
		if cap(a.gcFwdMap) < slots {
			a.gcFwdMap = make([]uint32, slots)
		} else {
			clear(a.gcFwdMap[:slots])
		}
		fwdMap = a.gcFwdMap[:slots]
		for i := range fwd {
			e := fwd[i]
			fwdMap[(e.oldOff-compactStart)>>3] = e.newOff
		}
	} else {
		// Build a 128B-page-indexed forwarding directory over [compactStart, top).
		numPages := uint32((uint64(span) + (1 << gcPageShift) - 1) >> gcPageShift)
		neededIdx := int(numPages) + 1
		if cap(a.gcPageIdx) < neededIdx {
			a.gcPageIdx = make([]uint32, neededIdx)
		}
		pageIdx = a.gcPageIdx[:neededIdx]
		var curPage uint32
		for i := range fwd {
			p := (fwd[i].oldOff - compactStart) >> gcPageShift
			for curPage <= p {
				pageIdx[curPage] = uint32(i)
				curPage++
			}
		}
		for curPage <= numPages {
			pageIdx[curPage] = uint32(len(fwd))
			curPage++
		}
	}

	// Rewrite KindRoots at offset 0.
	a.updateCellRemap(RootsOffset, pageIdx, fwd, fwdMap, compactStart, top, true)

	// Rewrite any outgoing pointers in mutated base-image cells [rootsCellSize, compactStart).
	if a.baseCardFirstCell == nil {
		for cur := rootsCellSize; cur < compactStart; {
			sz := a.CellSizeOf(cur)
			if sz < CellHeaderSize {
				break
			}
			a.updateCellRemap(cur, pageIdx, fwd, fwdMap, compactStart, top, true)
			cur += sz
		}
	} else {
		var lastEnd uint32
		for wi, word := range a.dirtyBase {
			for word != 0 {
				bit := uint32(bits.TrailingZeros64(word))
				word &= word - 1
				card := (uint32(wi) << 6) | bit
				if int(card) >= len(a.baseCardFirstCell) {
					break
				}
				cur := a.baseCardFirstCell[card]
				if cur < rootsCellSize {
					cur = rootsCellSize
				}
				if cur < lastEnd {
					cur = lastEnd
				}
				// uint64 arithmetic: (card+1)<<baseCardShift wraps uint32 for the
				// last card of a near-4GiB base image, which would skip the card.
				cardEnd := compactStart
				if end64 := (uint64(card) + 1) << baseCardShift; end64 < uint64(compactStart) {
					cardEnd = uint32(end64)
				}
				for cur < cardEnd {
					sz := a.CellSizeOf(cur)
					if sz < CellHeaderSize {
						cur = compactStart
						break
					}
					a.updateCellRemap(cur, pageIdx, fwd, fwdMap, compactStart, top, true)
					cur += sz
				}
				if cur > lastEnd {
					lastEnd = cur
				}
			}
		}
	}

	// Rewrite all live cells in [compactStart, top).
	if len(fwdMap) > 0 {
		bufTop := buf[:top]
		for i := range fwd {
			oldOff := fwd[i].oldOff
			if bufTop[oldOff] != byte(KindString) {
				updateCellFlatDynamic(bufTop, oldOff, fwdMap, compactStart, top)
			}
		}
	} else {
		for i := range fwd {
			oldOff := fwd[i].oldOff
			if buf[oldOff] != byte(KindString) {
				a.updateCellRemap(oldOff, pageIdx, fwd, nil, compactStart, top, false)
			}
		}
	}

	// Rewrite pending FinalizationRegistry entries.
	queue = a.pendingFinalizers()
	for i := range queue {
		entry := &queue[i]
		entry.registryOff = remapValFast(pageIdx, fwd, fwdMap, compactStart, top, value.InternalRef(entry.registryOff)).RefOffset()
		entry.Callback = remapValFast(pageIdx, fwd, fwdMap, compactStart, top, entry.Callback)
		entry.HeldValue = remapValFast(pageIdx, fwd, fwdMap, compactStart, top, entry.HeldValue)
		if entry.token.IsRef() && !a.isLiveRefAt(entry.token.RefOffset(), compactStart) {
			entry.token = value.Undefined()
		} else {
			entry.token = remapValFast(pageIdx, fwd, fwdMap, compactStart, top, entry.token)
		}
	}

	// Rewrite caller-held roots.
	if updateExtra != nil {
		if a.gcRemapFn == nil {
			a.gcRemapFn = a.remapCollectedOffset
		}
		a.gcFwd = fwd
		a.gcFwdMap = fwdMap
		a.gcPageIdx = pageIdx
		a.gcRemapCompactStart = compactStart
		a.gcRemapTop = top
		a.gcRemapUseMap = len(fwdMap) > 0
		updateExtra(a.gcRemapFn)
		a.gcRemapUseMap = false
	}

	// ---- Pass 4: Slide Live Cells In Place ----
	if zealPad == 0 {
		// fwd is strictly sorted by increasing oldOff, and newOff <= oldOff for every
		// entry. Contiguous live runs share identical (oldOff - newOff) and slide in one copy.
		for i := 0; i < len(fwd); {
			e0 := fwd[i]
			runOld := e0.oldOff
			runNew := e0.newOff
			runEnd := runOld + e0.size
			j := i + 1
			for j < len(fwd) && fwd[j].oldOff == runEnd {
				runEnd += fwd[j].size
				j++
			}
			if runNew != runOld {
				runSize := runEnd - runOld
				if runSize == 16 {
					copy(buf[runNew:runNew+16], buf[runOld:runOld+16])
				} else if runSize == 24 {
					copy(buf[runNew:runNew+24], buf[runOld:runOld+24])
				} else {
					copy(buf[runNew:runNew+runSize], buf[runOld:runOld+runSize])
				}
			}
			for k := i; k < j; k++ {
				buf[fwd[k].newOff+1] &^= gcMarkBit
			}
			i = j
		}
		// Zero reclaimed tail so future bump allocations start clean.
		clear(buf[dst:top])
	} else {
		a.slideZealPad(fwd, compactStart, top, dst, zealPad)
	}
	if a.top > a.peakTop {
		a.peakTop = a.top
	}
	a.top = dst
	a.gcFwd = fwd[:0]
	a.gcCount++
	if a.gcZeal != 0 {
		a.gcZealSkip = 1
	}
	a.gcThreshold = computeNextThreshold(dst, compactStart, a.heapLimit())
	a.gcPending = dst >= a.gcThreshold
	return nil
}

//go:noinline
func (a *Arena) slideZealPad(fwd []fwdEntry, compactStart, top, dst, zealPad uint32) {
	buf := a.buf
	// GCZeal padded compaction: ensure backing buffer covers dst (<= a.heapLimit()).
	if dst > uint32(len(buf)) {
		newLen := uint32(len(buf)) * 2
		if limit := a.heapLimit(); newLen < uint32(len(buf)) || newLen > limit {
			newLen = limit
		}
		if newLen < dst {
			newLen = dst
		}
		next := make([]byte, newLen)
		copy(next[:top], buf[:top])
		a.buf = next
		buf = next
	}
	// delta = newOff - oldOff is monotonically non-increasing: slide cells
	// moving upward (newOff > oldOff) in reverse order, then remaining cells
	// (newOff <= oldOff) in forward order.
	upEnd := 0
	for upEnd < len(fwd) && fwd[upEnd].newOff > fwd[upEnd].oldOff {
		upEnd++
	}
	for k := upEnd - 1; k >= 0; k-- {
		e := fwd[k]
		copy(buf[e.newOff:e.newOff+e.size], buf[e.oldOff:e.oldOff+e.size])
		buf[e.newOff+1] &^= gcMarkBit
	}
	for k := upEnd; k < len(fwd); k++ {
		e := fwd[k]
		if e.newOff != e.oldOff {
			copy(buf[e.newOff:e.newOff+e.size], buf[e.oldOff:e.oldOff+e.size])
		}
		buf[e.newOff+1] &^= gcMarkBit
	}
	// Write a valid unmarked KindFree padding cell at [compactStart, compactStart+zealPad).
	clear(buf[compactStart : compactStart+zealPad])
	a.writeHeader(compactStart, KindFree, 0, zealPad)
	if dst < top {
		clear(buf[dst:top])
	}
}

func (a *Arena) traceCellMark(off, compactStart uint32, work []uint32, live int) ([]uint32, int) {
	buf := a.buf
	top := a.top
	switch CellKind(buf[off]) {
	case KindRoots:
		for i := uint32(0); i < numRootSlots; i++ {
			ref := binary.LittleEndian.Uint32(buf[rootsSlotsOff+i*4 : rootsSlotsOff+i*4+4])
			if ref >= compactStart && ref < top && (buf[ref+1]&gcMarkBit) == 0 {
				buf[ref+1] |= gcMarkBit
				live++
				work = append(work, ref)
			}
		}
	case KindValueArray:
		n := binary.LittleEndian.Uint32(buf[off+vaLenOff : off+vaLenOff+4])
		base := off + vaDataOff
		for i := uint32(0); i < n; i++ {
			v := value.Value(binary.LittleEndian.Uint64(buf[base+i*8 : base+i*8+8]))
			if v.IsRef() {
				ref := v.RefOffset()
				if ref >= compactStart && ref < top && (buf[ref+1]&gcMarkBit) == 0 {
					buf[ref+1] |= gcMarkBit
					live++
					if buf[ref] != byte(KindString) {
						work = append(work, ref)
					}
				}
			}
		}
	case KindPropTable:
		capVal := binary.LittleEndian.Uint32(buf[off+ptCapOff : off+ptCapOff+4])
		base := off + ptEntriesOff
		for i := uint32(0); i < capVal; i++ {
			eOff := base + i*ptEntrySize
			k := binary.LittleEndian.Uint32(buf[eOff+ptEntryKeyOff : eOff+ptEntryKeyOff+4])
			if k == NullOffset {
				continue
			}
			if k >= compactStart && k < top && (buf[k+1]&gcMarkBit) == 0 {
				buf[k+1] |= gcMarkBit
				live++
				if buf[k] != byte(KindString) {
					work = append(work, k)
				}
			}
			v := value.Value(binary.LittleEndian.Uint64(buf[eOff+ptEntryValOff : eOff+ptEntryValOff+8]))
			if v.IsRef() {
				ref := v.RefOffset()
				if ref >= compactStart && ref < top && (buf[ref+1]&gcMarkBit) == 0 {
					buf[ref+1] |= gcMarkBit
					live++
					if buf[ref] != byte(KindString) {
						work = append(work, ref)
					}
				}
			}
		}
	case KindObject:
		p := binary.LittleEndian.Uint32(buf[off+objProtoOff : off+objProtoOff+4])
		if p >= compactStart && p < top && (buf[p+1]&gcMarkBit) == 0 {
			buf[p+1] |= gcMarkBit
			live++
			if buf[p] != byte(KindString) {
				work = append(work, p)
			}
		}
		pt := binary.LittleEndian.Uint32(buf[off+objPropTableOff : off+objPropTableOff+4])
		if pt >= compactStart && pt < top && (buf[pt+1]&gcMarkBit) == 0 {
			buf[pt+1] |= gcMarkBit
			live++
			if CellKind(buf[pt]) == KindPropTable {
				capVal := binary.LittleEndian.Uint32(buf[pt+ptCapOff : pt+ptCapOff+4])
				base := pt + ptEntriesOff
				for i := uint32(0); i < capVal; i++ {
					eOff := base + i*ptEntrySize
					k := binary.LittleEndian.Uint32(buf[eOff+ptEntryKeyOff : eOff+ptEntryKeyOff+4])
					if k == NullOffset {
						continue
					}
					if k >= compactStart && k < top && (buf[k+1]&gcMarkBit) == 0 {
						buf[k+1] |= gcMarkBit
						live++
						if buf[k] != byte(KindString) {
							work = append(work, k)
						}
					}
					v := value.Value(binary.LittleEndian.Uint64(buf[eOff+ptEntryValOff : eOff+ptEntryValOff+8]))
					if v.IsRef() {
						ref := v.RefOffset()
						if ref >= compactStart && ref < top && (buf[ref+1]&gcMarkBit) == 0 {
							buf[ref+1] |= gcMarkBit
							live++
							if buf[ref] != byte(KindString) {
								work = append(work, ref)
							}
						}
					}
				}
			} else {
				work = append(work, pt)
			}
		}
	case KindArray:
		p := binary.LittleEndian.Uint32(buf[off+arrProtoOff : off+arrProtoOff+4])
		if p >= compactStart && p < top && (buf[p+1]&gcMarkBit) == 0 {
			buf[p+1] |= gcMarkBit
			live++
			work = append(work, p)
		}
		el := binary.LittleEndian.Uint32(buf[off+arrElemsOff : off+arrElemsOff+4])
		if el >= compactStart && el < top && (buf[el+1]&gcMarkBit) == 0 {
			buf[el+1] |= gcMarkBit
			live++
			work = append(work, el)
		}
		pt := binary.LittleEndian.Uint32(buf[off+arrPropTableOff : off+arrPropTableOff+4])
		if pt >= compactStart && pt < top && (buf[pt+1]&gcMarkBit) == 0 {
			buf[pt+1] |= gcMarkBit
			live++
			work = append(work, pt)
		}
	case KindBoxCell:
		v := value.Value(binary.LittleEndian.Uint64(buf[off+boxValOff : off+boxValOff+8]))
		if v.IsRef() {
			work, live = a.markCell(v.RefOffset(), compactStart, work, live)
		}
	case KindFuncTemplate:
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+ftNameOff:off+ftNameOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+ftBytecodeOff:off+ftBytecodeOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+ftConstsOff:off+ftConstsOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+ftLinesOff:off+ftLinesOff+4]), compactStart, work, live)
	case KindClosure:
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+clTemplateOff:off+clTemplateOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+clUpvaluesOff:off+clUpvaluesOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+clProtoOff:off+clProtoOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+clPropTableOff:off+clPropTableOff+4]), compactStart, work, live)
	case KindFrameSlice:
		n := binary.LittleEndian.Uint32(buf[off+fsCountOff : off+fsCountOff+4])
		base := off + fsDataOff
		for i := uint32(0); i < n; i++ {
			v := value.Value(binary.LittleEndian.Uint64(buf[base+i*8 : base+i*8+8]))
			if v.IsRef() {
				work, live = a.markCell(v.RefOffset(), compactStart, work, live)
			}
		}
	case KindHostCall:
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+hcNameOff:off+hcNameOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+hcArgsOff:off+hcArgsOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+hcPromiseOff:off+hcPromiseOff+4]), compactStart, work, live)
	case KindSymbol:
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+symDescOff:off+symDescOff+4]), compactStart, work, live)
	case KindAccessor:
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+accGetterOff:off+accGetterOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+accSetterOff:off+accSetterOff+4]), compactStart, work, live)
	case KindWeakMap:
		a.gcWeakMaps = append(a.gcWeakMaps, off)
	case KindWeakSet:
		a.gcWeakSets = append(a.gcWeakSets, off)
	case KindWeakRef:
		a.gcWeakRefs = append(a.gcWeakRefs, off)
	case KindFinalizationRegistry:
		a.gcFinRegs = append(a.gcFinRegs, off)
		cb := value.Value(binary.LittleEndian.Uint64(buf[off+frCallbackOff : off+frCallbackOff+8]))
		if cb.IsRef() {
			work, live = a.markCell(cb.RefOffset(), compactStart, work, live)
		}
		n := binary.LittleEndian.Uint32(buf[off+frCountOff : off+frCountOff+4])
		base := off + frDataOff
		for i := uint32(0); i < n; i++ {
			// heldValue is strongly referenced; target and token are weak.
			hv := value.Value(binary.LittleEndian.Uint64(buf[base+i*frEntrySize+8 : base+i*frEntrySize+16]))
			if hv.IsRef() {
				work, live = a.markCell(hv.RefOffset(), compactStart, work, live)
			}
		}
	case KindProxy:
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+proxyTargetOff:off+proxyTargetOff+4]), compactStart, work, live)
		work, live = a.markCell(binary.LittleEndian.Uint32(buf[off+proxyHandlerOff:off+proxyHandlerOff+4]), compactStart, work, live)
	case KindFree, KindString, KindByteArray, KindBigInt:
		// Leaf cells: no outgoing references.
	}
	return work, live
}

func (a *Arena) updateU32Field(fieldOff uint32, pageIdx []uint32, fwd []fwdEntry, fwdMap []uint32, compactStart, top uint32, checkBase bool) {
	buf := a.buf
	oldOff := binary.LittleEndian.Uint32(buf[fieldOff : fieldOff+4])
	if oldOff >= compactStart && oldOff < top {
		var newOff uint32
		if len(fwdMap) > 0 {
			newOff = fwdMap[(oldOff-compactStart)>>3]
		} else {
			newOff = remapOffset(pageIdx, fwd, compactStart, top, oldOff)
		}
		if newOff != oldOff {
			binary.LittleEndian.PutUint32(buf[fieldOff:fieldOff+4], newOff)
			if checkBase && newOff >= a.baseEnd {
				a.markBaseDirty(fieldOff)
			}
		}
	}
}

func (a *Arena) updateValField(fieldOff uint32, pageIdx []uint32, fwd []fwdEntry, fwdMap []uint32, compactStart, top uint32, checkBase bool) {
	buf := a.buf
	v := value.Value(binary.LittleEndian.Uint64(buf[fieldOff : fieldOff+8]))
	if v.IsRef() {
		oldOff := v.RefOffset()
		if oldOff >= compactStart && oldOff < top {
			var newOff uint32
			if len(fwdMap) > 0 {
				newOff = fwdMap[(oldOff-compactStart)>>3]
			} else {
				newOff = remapOffset(pageIdx, fwd, compactStart, top, oldOff)
			}
			if newOff != oldOff {
				binary.LittleEndian.PutUint64(buf[fieldOff:fieldOff+8], uint64(v.WithRefOffset(newOff)))
				if checkBase && newOff >= a.baseEnd {
					a.markBaseDirty(fieldOff)
				}
			}
		}
	}
}

func (a *Arena) updateCellRemap(off uint32, pageIdx []uint32, fwd []fwdEntry, fwdMap []uint32, compactStart, top uint32, checkBase bool) {
	buf := a.buf
	switch CellKind(buf[off]) {
	case KindRoots:
		for i := uint32(0); i < numRootSlots; i++ {
			a.updateU32Field(rootsSlotsOff+i*4, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		}
	case KindValueArray:
		n := binary.LittleEndian.Uint32(buf[off+vaLenOff : off+vaLenOff+4])
		base := off + vaDataOff
		for i := uint32(0); i < n; i++ {
			a.updateValField(base+i*8, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		}
	case KindPropTable:
		capVal := binary.LittleEndian.Uint32(buf[off+ptCapOff : off+ptCapOff+4])
		base := off + ptEntriesOff
		for i := uint32(0); i < capVal; i++ {
			eOff := base + i*ptEntrySize
			k := binary.LittleEndian.Uint32(buf[eOff+ptEntryKeyOff : eOff+ptEntryKeyOff+4])
			if k == NullOffset {
				continue
			}
			if k >= compactStart && k < top {
				var nk uint32
				if len(fwdMap) > 0 {
					nk = fwdMap[(k-compactStart)>>3]
				} else {
					nk = remapOffset(pageIdx, fwd, compactStart, top, k)
				}
				if nk != k {
					binary.LittleEndian.PutUint32(buf[eOff+ptEntryKeyOff:eOff+ptEntryKeyOff+4], nk)
					if checkBase && nk >= a.baseEnd {
						a.markBaseDirty(eOff + ptEntryKeyOff)
					}
				}
			}
			a.updateValField(eOff+ptEntryValOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		}
	case KindObject:
		a.updateU32Field(off+objProtoOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+objPropTableOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindArray:
		a.updateU32Field(off+arrProtoOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+arrElemsOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+arrPropTableOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindBoxCell:
		a.updateValField(off+boxValOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindFuncTemplate:
		a.updateU32Field(off+ftNameOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+ftBytecodeOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+ftConstsOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+ftLinesOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindClosure:
		a.updateU32Field(off+clTemplateOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+clUpvaluesOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+clProtoOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+clPropTableOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindFrameSlice:
		n := binary.LittleEndian.Uint32(buf[off+fsCountOff : off+fsCountOff+4])
		base := off + fsDataOff
		for i := uint32(0); i < n; i++ {
			a.updateValField(base+i*8, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		}
	case KindHostCall:
		a.updateU32Field(off+hcNameOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+hcArgsOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+hcPromiseOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindSymbol:
		a.updateU32Field(off+symDescOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindAccessor:
		a.updateU32Field(off+accGetterOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+accSetterOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindWeakMap:
		n := binary.LittleEndian.Uint32(buf[off+wmCountOff : off+wmCountOff+4])
		base := off + wmDataOff
		for i := uint32(0); i < n; i++ {
			eOff := base + i*wmEntrySize
			a.updateValField(eOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
			a.updateValField(eOff+8, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		}
	case KindWeakSet:
		n := binary.LittleEndian.Uint32(buf[off+wsCountOff : off+wsCountOff+4])
		base := off + wsDataOff
		for i := uint32(0); i < n; i++ {
			a.updateValField(base+i*wsEntrySize, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		}
	case KindWeakRef:
		a.updateValField(off+wrTargetOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindFinalizationRegistry:
		a.updateValField(off+frCallbackOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		n := binary.LittleEndian.Uint32(buf[off+frCountOff : off+frCountOff+4])
		base := off + frDataOff
		for i := uint32(0); i < n; i++ {
			eOff := base + i*frEntrySize
			a.updateValField(eOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
			a.updateValField(eOff+8, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
			a.updateValField(eOff+16, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		}
	case KindProxy:
		a.updateU32Field(off+proxyTargetOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
		a.updateU32Field(off+proxyHandlerOff, pageIdx, fwd, fwdMap, compactStart, top, checkBase)
	case KindFree, KindString, KindByteArray, KindBigInt:
		// Leaf cells: no outgoing references.
	}
}

func flatRemapU32(buf []byte, fieldOff uint32, fwdMap []uint32, compactStart, top uint32) {
	oldOff := binary.LittleEndian.Uint32(buf[fieldOff : fieldOff+4])
	if oldOff >= compactStart && oldOff < top {
		newOff := fwdMap[(oldOff-compactStart)>>3]
		if newOff != oldOff {
			binary.LittleEndian.PutUint32(buf[fieldOff:fieldOff+4], newOff)
		}
	}
}

func flatRemapVal(buf []byte, fieldOff uint32, fwdMap []uint32, compactStart, top uint32) {
	v := value.Value(binary.LittleEndian.Uint64(buf[fieldOff : fieldOff+8]))
	if v.IsRef() {
		oldOff := v.RefOffset()
		if oldOff >= compactStart && oldOff < top {
			newOff := fwdMap[(oldOff-compactStart)>>3]
			if newOff != oldOff {
				binary.LittleEndian.PutUint64(buf[fieldOff:fieldOff+8], uint64(v.WithRefOffset(newOff)))
			}
		}
	}
}

func updateCellFlatDynamic(buf []byte, off uint32, fwdMap []uint32, compactStart, top uint32) {
	switch CellKind(buf[off]) {
	case KindFree, KindString, KindByteArray, KindBigInt:
		return
	case KindObject:
		flatRemapU32(buf, off+objProtoOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+objPropTableOff, fwdMap, compactStart, top)
	case KindPropTable:
		capVal := LEU32(buf[off+ptCapOff:])
		base := off + ptEntriesOff
		for i := uint32(0); i < capVal; i++ {
			eOff := base + i*ptEntrySize
			k := LEU32(buf[eOff+ptEntryKeyOff:])
			if k == NullOffset {
				continue
			}
			if k >= compactStart && k < top {
				nk := fwdMap[(k-compactStart)>>3]
				if nk != k {
					LEPutU32(buf[eOff+ptEntryKeyOff:], nk)
				}
			}
			v := value.Value(LEU64(buf[eOff+ptEntryValOff:]))
			if v.IsRef() {
				oldOff := v.RefOffset()
				if oldOff >= compactStart && oldOff < top {
					newOff := fwdMap[(oldOff-compactStart)>>3]
					if newOff != oldOff {
						LEPutU64(buf[eOff+ptEntryValOff:], uint64(v.WithRefOffset(newOff)))
					}
				}
			}
		}
	case KindValueArray:
		n := LEU32(buf[off+vaLenOff:])
		base := off + vaDataOff
		for i := uint32(0); i < n; i++ {
			slotOff := base + i*8
			v := value.Value(LEU64(buf[slotOff:]))
			if v.IsRef() {
				oldOff := v.RefOffset()
				if oldOff >= compactStart && oldOff < top {
					newOff := fwdMap[(oldOff-compactStart)>>3]
					if newOff != oldOff {
						LEPutU64(buf[slotOff:], uint64(v.WithRefOffset(newOff)))
					}
				}
			}
		}
	case KindArray:
		flatRemapU32(buf, off+arrProtoOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+arrElemsOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+arrPropTableOff, fwdMap, compactStart, top)
	case KindBoxCell:
		flatRemapVal(buf, off+boxValOff, fwdMap, compactStart, top)
	case KindFuncTemplate:
		flatRemapU32(buf, off+ftNameOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+ftBytecodeOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+ftConstsOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+ftLinesOff, fwdMap, compactStart, top)
	case KindClosure:
		flatRemapU32(buf, off+clTemplateOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+clUpvaluesOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+clProtoOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+clPropTableOff, fwdMap, compactStart, top)
	case KindFrameSlice:
		n := binary.LittleEndian.Uint32(buf[off+fsCountOff : off+fsCountOff+4])
		base := off + fsDataOff
		for i := uint32(0); i < n; i++ {
			flatRemapVal(buf, base+i*8, fwdMap, compactStart, top)
		}
	case KindHostCall:
		flatRemapU32(buf, off+hcNameOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+hcArgsOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+hcPromiseOff, fwdMap, compactStart, top)
	case KindSymbol:
		flatRemapU32(buf, off+symDescOff, fwdMap, compactStart, top)
	case KindAccessor:
		flatRemapU32(buf, off+accGetterOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+accSetterOff, fwdMap, compactStart, top)
	case KindWeakMap:
		n := binary.LittleEndian.Uint32(buf[off+wmCountOff : off+wmCountOff+4])
		base := off + wmDataOff
		for i := uint32(0); i < n; i++ {
			eOff := base + i*wmEntrySize
			flatRemapVal(buf, eOff, fwdMap, compactStart, top)
			flatRemapVal(buf, eOff+8, fwdMap, compactStart, top)
		}
	case KindWeakSet:
		n := binary.LittleEndian.Uint32(buf[off+wsCountOff : off+wsCountOff+4])
		base := off + wsDataOff
		for i := uint32(0); i < n; i++ {
			flatRemapVal(buf, base+i*wsEntrySize, fwdMap, compactStart, top)
		}
	case KindWeakRef:
		flatRemapVal(buf, off+wrTargetOff, fwdMap, compactStart, top)
	case KindFinalizationRegistry:
		flatRemapVal(buf, off+frCallbackOff, fwdMap, compactStart, top)
		n := binary.LittleEndian.Uint32(buf[off+frCountOff : off+frCountOff+4])
		base := off + frDataOff
		for i := uint32(0); i < n; i++ {
			eOff := base + i*frEntrySize
			flatRemapVal(buf, eOff, fwdMap, compactStart, top)
			flatRemapVal(buf, eOff+8, fwdMap, compactStart, top)
			flatRemapVal(buf, eOff+16, fwdMap, compactStart, top)
		}
	case KindProxy:
		flatRemapU32(buf, off+proxyTargetOff, fwdMap, compactStart, top)
		flatRemapU32(buf, off+proxyHandlerOff, fwdMap, compactStart, top)
	}
}
