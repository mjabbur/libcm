package arena

import (
	"github.com/mjabbur/libcm/value"
)

const gcPageShift = 9 // 512-byte pages for forwarding directory lookup

func computeNextThreshold(top, baseEnd, limit uint32) uint32 {
	// Trigger next GC after allocating at least max(4096, liveDynamicBytes) bytes.
	liveDynamic := uint32(0)
	if top > baseEnd {
		liveDynamic = top - baseEnd
	}
	grow := liveDynamic
	if grow < 4096 {
		grow = 4096
	}
	th := top + grow
	if th < top || th > limit {
		return limit
	}
	return th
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
func (a *Arena) Collect(extraRoots []uint32, updateExtra func(remap func(uint32) uint32)) {
	compactStart := a.baseEnd
	if compactStart < rootsCellSize {
		compactStart = rootsCellSize
	}
	if a.top <= compactStart {
		a.gcCount++
		a.gcThreshold = computeNextThreshold(a.top, compactStart, a.limit)
		a.gcPending = a.top >= a.gcThreshold
		return
	}

	// ---- Pass 1: Iterative Mark ----
	work := a.gcWork[:0]
	markOff := func(off uint32) {
		if off < compactStart || off >= a.top {
			return
		}
		if a.isMarked(off) {
			return
		}
		a.setMarked(off)
		work = append(work, off)
	}
	markVal := func(v value.Value) {
		if v.IsRef() {
			markOff(v.RefOffset())
		}
	}

	// Seed from KindRoots at offset 0.
	a.traceCell(RootsOffset, markOff, markVal)

	// Seed from any mutated base-image cells in [rootsCellSize, compactStart)
	// that point into [compactStart, top).
	for cur := rootsCellSize; cur < compactStart; {
		sz := a.CellSizeOf(cur)
		if sz < CellHeaderSize {
			break
		}
		a.traceCell(cur, markOff, markVal)
		cur += sz
	}

	// Seed from caller-supplied extraRoots.
	for _, off := range extraRoots {
		markOff(off)
	}

	// Drain worklist iteratively (zero recursion).
	for len(work) > 0 {
		last := len(work) - 1
		off := work[last]
		work = work[:last]
		a.traceCell(off, markOff, markVal)
	}
	a.gcWork = work[:0]

	// ---- Pass 2: Compute Forwarding Offsets ----
	fwd := a.gcFwd[:0]
	dst := compactStart
	for cur := compactStart; cur < a.top; {
		sz := a.CellSizeOf(cur)
		if sz < CellHeaderSize {
			break
		}
		if a.isMarked(cur) {
			fwd = append(fwd, fwdEntry{oldOff: cur, newOff: dst, size: sz})
			dst += sz
		}
		cur += sz
	}
	a.gcFwd = fwd

	// Fast path: if every cell in [compactStart, top) survived without moving,
	// clear mark bits and skip pointer rewriting and sliding.
	if dst == a.top {
		for i := range fwd {
			a.clearMarked(fwd[i].oldOff)
		}
		a.gcFwd = fwd[:0]
		a.gcCount++
		a.gcThreshold = computeNextThreshold(a.top, compactStart, a.limit)
		a.gcPending = a.top >= a.gcThreshold
		return
	}

	// ---- Pass 3: Update Pointers ----
	// Build a page-indexed forwarding directory over [compactStart, top) so
	// every remap searches only the <=32 live cells in its 512-byte page.
	span := a.top - compactStart
	numPages := (span + (1 << gcPageShift) - 1) >> gcPageShift
	neededIdx := int(numPages) + 1
	if cap(a.gcPageIdx) < neededIdx {
		a.gcPageIdx = make([]uint32, neededIdx)
	}
	pageIdx := a.gcPageIdx[:neededIdx]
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

	remap := func(oldOff uint32) uint32 {
		if oldOff < compactStart || oldOff >= a.top {
			return oldOff
		}
		p := (oldOff - compactStart) >> gcPageShift
		lo := pageIdx[p]
		hi := pageIdx[p+1]
		for lo < hi {
			mid := lo + (hi-lo)>>1
			if fwd[mid].oldOff < oldOff {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < uint32(len(fwd)) && fwd[lo].oldOff == oldOff {
			return fwd[lo].newOff
		}
		return NullOffset
	}
	remapVal := func(v value.Value) value.Value {
		if !v.IsRef() {
			return v
		}
		oldOff := v.RefOffset()
		newOff := remap(oldOff)
		if newOff == oldOff {
			return v
		}
		return v.WithRefOffset(newOff)
	}

	// Rewrite KindRoots at offset 0.
	a.updateCell(RootsOffset, remap, remapVal)

	// Rewrite any outgoing pointers in [rootsCellSize, compactStart).
	for cur := rootsCellSize; cur < compactStart; {
		sz := a.CellSizeOf(cur)
		if sz < CellHeaderSize {
			break
		}
		a.updateCell(cur, remap, remapVal)
		cur += sz
	}

	// Rewrite all live cells in [compactStart, top).
	for i := range fwd {
		a.updateCell(fwd[i].oldOff, remap, remapVal)
	}

	// Rewrite caller-held roots.
	if updateExtra != nil {
		updateExtra(remap)
	}

	// ---- Pass 4: Slide Live Cells Downward In Place ----
	// fwd is strictly sorted by increasing oldOff, and newOff <= oldOff for every
	// entry, so forward copy never clobbers unread live bytes.
	for i := range fwd {
		e := fwd[i]
		if e.newOff != e.oldOff {
			copy(a.buf[e.newOff:e.newOff+e.size], a.buf[e.oldOff:e.oldOff+e.size])
		}
		a.clearMarked(e.newOff)
	}

	// Zero reclaimed tail so future bump allocations start clean.
	clear(a.buf[dst:a.top])
	a.top = dst
	a.gcFwd = fwd[:0]
	a.gcCount++
	a.gcThreshold = computeNextThreshold(a.top, compactStart, a.limit)
	a.gcPending = a.top >= a.gcThreshold
}

func (a *Arena) traceCell(off uint32, markOff func(uint32), markVal func(value.Value)) {
	switch a.CellKindOf(off) {
	case KindRoots:
		for i := uint32(0); i < numRootSlots; i++ {
			markOff(a.getU32(rootsSlotsOff + i*4))
		}
	case KindValueArray:
		n := a.getU32(off + vaLenOff)
		base := off + vaDataOff
		for i := uint32(0); i < n; i++ {
			markVal(a.getVal(base + i*8))
		}
	case KindPropTable:
		capVal := a.getU32(off + ptCapOff)
		base := off + ptEntriesOff
		for i := uint32(0); i < capVal; i++ {
			eOff := base + i*ptEntrySize
			k := a.getU32(eOff + ptEntryKeyOff)
			if k == NullOffset {
				continue
			}
			markOff(k)
			markVal(a.getVal(eOff + ptEntryValOff))
		}
	case KindObject:
		markOff(a.getU32(off + objProtoOff))
		markOff(a.getU32(off + objPropTableOff))
	case KindArray:
		markOff(a.getU32(off + arrProtoOff))
		markOff(a.getU32(off + arrElemsOff))
	case KindBoxCell:
		markVal(a.getVal(off + boxValOff))
	case KindFuncTemplate:
		markOff(a.getU32(off + ftNameOff))
		markOff(a.getU32(off + ftBytecodeOff))
		markOff(a.getU32(off + ftConstsOff))
		markOff(a.getU32(off + ftLinesOff))
	case KindClosure:
		markOff(a.getU32(off + clTemplateOff))
		markOff(a.getU32(off + clUpvaluesOff))
		markOff(a.getU32(off + clProtoOff))
		markOff(a.getU32(off + clPropTableOff))
	case KindFrameSlice:
		n := a.getU32(off + fsCountOff)
		base := off + fsDataOff
		for i := uint32(0); i < n; i++ {
			markVal(a.getVal(base + i*8))
		}
	case KindHostCall:
		markOff(a.getU32(off + hcNameOff))
		markOff(a.getU32(off + hcArgsOff))
		markOff(a.getU32(off + hcPromiseOff))
	case KindSymbol:
		markOff(a.getU32(off + symDescOff))
	case KindAccessor:
		markOff(a.getU32(off + accGetterOff))
		markOff(a.getU32(off + accSetterOff))
	case KindFree, KindString, KindByteArray, KindBigInt:
		// Leaf cells: no outgoing references.
	}
}

func (a *Arena) updateCell(off uint32, remap func(uint32) uint32, remapVal func(value.Value) value.Value) {
	switch a.CellKindOf(off) {
	case KindRoots:
		for i := uint32(0); i < numRootSlots; i++ {
			slotOff := rootsSlotsOff + i*4
			a.putU32(slotOff, remap(a.getU32(slotOff)))
		}
	case KindValueArray:
		n := a.getU32(off + vaLenOff)
		base := off + vaDataOff
		for i := uint32(0); i < n; i++ {
			slotOff := base + i*8
			a.putVal(slotOff, remapVal(a.getVal(slotOff)))
		}
	case KindPropTable:
		capVal := a.getU32(off + ptCapOff)
		base := off + ptEntriesOff
		for i := uint32(0); i < capVal; i++ {
			eOff := base + i*ptEntrySize
			k := a.getU32(eOff + ptEntryKeyOff)
			if k == NullOffset {
				continue
			}
			a.putU32(eOff+ptEntryKeyOff, remap(k))
			a.putVal(eOff+ptEntryValOff, remapVal(a.getVal(eOff+ptEntryValOff)))
		}
	case KindObject:
		a.putU32(off+objProtoOff, remap(a.getU32(off+objProtoOff)))
		a.putU32(off+objPropTableOff, remap(a.getU32(off+objPropTableOff)))
	case KindArray:
		a.putU32(off+arrProtoOff, remap(a.getU32(off+arrProtoOff)))
		a.putU32(off+arrElemsOff, remap(a.getU32(off+arrElemsOff)))
	case KindBoxCell:
		a.putVal(off+boxValOff, remapVal(a.getVal(off+boxValOff)))
	case KindFuncTemplate:
		a.putU32(off+ftNameOff, remap(a.getU32(off+ftNameOff)))
		a.putU32(off+ftBytecodeOff, remap(a.getU32(off+ftBytecodeOff)))
		a.putU32(off+ftConstsOff, remap(a.getU32(off+ftConstsOff)))
		a.putU32(off+ftLinesOff, remap(a.getU32(off+ftLinesOff)))
	case KindClosure:
		a.putU32(off+clTemplateOff, remap(a.getU32(off+clTemplateOff)))
		a.putU32(off+clUpvaluesOff, remap(a.getU32(off+clUpvaluesOff)))
		a.putU32(off+clProtoOff, remap(a.getU32(off+clProtoOff)))
		a.putU32(off+clPropTableOff, remap(a.getU32(off+clPropTableOff)))
	case KindFrameSlice:
		n := a.getU32(off + fsCountOff)
		base := off + fsDataOff
		for i := uint32(0); i < n; i++ {
			slotOff := base + i*8
			a.putVal(slotOff, remapVal(a.getVal(slotOff)))
		}
	case KindHostCall:
		a.putU32(off+hcNameOff, remap(a.getU32(off+hcNameOff)))
		a.putU32(off+hcArgsOff, remap(a.getU32(off+hcArgsOff)))
		a.putU32(off+hcPromiseOff, remap(a.getU32(off+hcPromiseOff)))
	case KindSymbol:
		a.putU32(off+symDescOff, remap(a.getU32(off+symDescOff)))
	case KindAccessor:
		a.putU32(off+accGetterOff, remap(a.getU32(off+accGetterOff)))
		a.putU32(off+accSetterOff, remap(a.getU32(off+accSetterOff)))
	case KindFree, KindString, KindByteArray, KindBigInt:
		// Leaf cells: no outgoing references.
	}
}
