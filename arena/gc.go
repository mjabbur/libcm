package arena

import (
	"math/bits"

	"github.com/mjabbur/libcm/value"
)

const (
	gcPageShift        = 9          // 512-byte pages for forwarding directory lookup
	minDynamicHeadroom = 128 * 1024 // 128 KiB minimum dynamic headroom when limit permits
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

func (a *Arena) forEachDirtyBaseCell(compactStart uint32, fn func(off uint32)) {
	if a.baseCardFirstCell == nil {
		for cur := rootsCellSize; cur < compactStart; {
			sz := a.CellSizeOf(cur)
			if sz < CellHeaderSize {
				break
			}
			fn(cur)
			cur += sz
		}
		return
	}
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
			cardEnd := (card + 1) << baseCardShift
			if cardEnd > compactStart {
				cardEnd = compactStart
			}
			for cur < cardEnd {
				sz := a.CellSizeOf(cur)
				if sz < CellHeaderSize {
					return
				}
				fn(cur)
				cur += sz
			}
			if cur > lastEnd {
				lastEnd = cur
			}
		}
	}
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
	a.gcWeakMaps = a.gcWeakMaps[:0]
	a.gcWeakSets = a.gcWeakSets[:0]
	a.gcWeakRefs = a.gcWeakRefs[:0]
	a.gcFinRegs = a.gcFinRegs[:0]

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
	isLiveRef := func(off uint32) bool {
		if off == NullOffset {
			return false
		}
		if off < compactStart {
			return true
		}
		return off < a.top && a.isMarked(off)
	}

	// Seed from KindRoots at offset 0.
	a.traceCell(RootsOffset, markOff, markVal)

	// Seed from any mutated base-image cells in [rootsCellSize, compactStart)
	// that point into [compactStart, top).
	a.forEachDirtyBaseCell(compactStart, func(cur uint32) {
		a.traceCell(cur, markOff, markVal)
	})

	// Seed from any already-queued finalizers not yet drained.
	for i := range a.gcFinalizers {
		markVal(a.gcFinalizers[i].Callback)
		markVal(a.gcFinalizers[i].HeldValue)
	}

	// Seed from caller-supplied extraRoots.
	for _, off := range extraRoots {
		markOff(off)
	}

	drainWork := func() {
		for len(work) > 0 {
			last := len(work) - 1
			off := work[last]
			work = work[:last]
			a.traceCell(off, markOff, markVal)
		}
	}

	// Drain worklist iteratively (zero recursion).
	drainWork()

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
				if !k.IsRef() || !isLiveRef(k.RefOffset()) {
					continue
				}
				v := a.getVal(eOff + 8)
				if v.IsRef() && !isLiveRef(v.RefOffset()) {
					markVal(v)
					changed = true
				}
			}
		}
		if !changed {
			break
		}
		drainWork()
	}
	a.gcWork = work[:0]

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
			if k.IsRef() && isLiveRef(k.RefOffset()) {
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
			if k.IsRef() && isLiveRef(k.RefOffset()) {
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
		if t.IsRef() && !isLiveRef(t.RefOffset()) {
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
			t := a.getVal(eOff)
			if t.IsRef() && !isLiveRef(t.RefOffset()) {
				// Target was collected: enqueue (callback, heldValue) and drop entry.
				hv := a.getVal(eOff + 8)
				a.gcFinalizers = append(a.gcFinalizers, FinalizerEntry{
					Callback:  cb,
					HeldValue: hv,
				})
				continue
			}
			// Target survived; clear unregisterToken if it was collected.
			tok := a.getVal(eOff + 16)
			if tok.IsRef() && !isLiveRef(tok.RefOffset()) {
				tok = value.Undefined()
				a.putVal(eOff+16, tok)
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

	// Rewrite any outgoing pointers in mutated base-image cells [rootsCellSize, compactStart).
	a.forEachDirtyBaseCell(compactStart, func(cur uint32) {
		a.updateCell(cur, remap, remapVal)
	})

	// Rewrite all live cells in [compactStart, top).
	for i := range fwd {
		a.updateCell(fwd[i].oldOff, remap, remapVal)
	}

	// Rewrite pending FinalizationRegistry entries.
	for i := range a.gcFinalizers {
		a.gcFinalizers[i].Callback = remapVal(a.gcFinalizers[i].Callback)
		a.gcFinalizers[i].HeldValue = remapVal(a.gcFinalizers[i].HeldValue)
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
		markOff(a.getU32(off + arrPropTableOff))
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
	case KindWeakMap:
		a.gcWeakMaps = append(a.gcWeakMaps, off)
	case KindWeakSet:
		a.gcWeakSets = append(a.gcWeakSets, off)
	case KindWeakRef:
		a.gcWeakRefs = append(a.gcWeakRefs, off)
	case KindFinalizationRegistry:
		a.gcFinRegs = append(a.gcFinRegs, off)
		markVal(a.getVal(off + frCallbackOff))
		n := a.getU32(off + frCountOff)
		base := off + frDataOff
		for i := uint32(0); i < n; i++ {
			// heldValue is strongly referenced; target and token are weak.
			markVal(a.getVal(base + i*frEntrySize + 8))
		}
	case KindProxy:
		markOff(a.getU32(off + proxyTargetOff))
		markOff(a.getU32(off + proxyHandlerOff))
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
		a.putU32(off+arrPropTableOff, remap(a.getU32(off+arrPropTableOff)))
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
	case KindWeakMap:
		n := a.getU32(off + wmCountOff)
		base := off + wmDataOff
		for i := uint32(0); i < n; i++ {
			eOff := base + i*wmEntrySize
			a.putVal(eOff, remapVal(a.getVal(eOff)))
			a.putVal(eOff+8, remapVal(a.getVal(eOff+8)))
		}
	case KindWeakSet:
		n := a.getU32(off + wsCountOff)
		base := off + wsDataOff
		for i := uint32(0); i < n; i++ {
			eOff := base + i*wsEntrySize
			a.putVal(eOff, remapVal(a.getVal(eOff)))
		}
	case KindWeakRef:
		a.putVal(off+wrTargetOff, remapVal(a.getVal(off+wrTargetOff)))
	case KindFinalizationRegistry:
		a.putVal(off+frCallbackOff, remapVal(a.getVal(off+frCallbackOff)))
		n := a.getU32(off + frCountOff)
		base := off + frDataOff
		for i := uint32(0); i < n; i++ {
			eOff := base + i*frEntrySize
			a.putVal(eOff, remapVal(a.getVal(eOff)))
			a.putVal(eOff+8, remapVal(a.getVal(eOff+8)))
			a.putVal(eOff+16, remapVal(a.getVal(eOff+16)))
		}
	case KindProxy:
		a.putU32(off+proxyTargetOff, remap(a.getU32(off+proxyTargetOff)))
		a.putU32(off+proxyHandlerOff, remap(a.getU32(off+proxyHandlerOff)))
	case KindFree, KindString, KindByteArray, KindBigInt:
		// Leaf cells: no outgoing references.
	}
}
