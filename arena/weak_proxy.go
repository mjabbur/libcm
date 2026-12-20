package arena

import (
	"math"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
)

// WeakDataSlotName is the internal property linking a weak builtin to its data.
const WeakDataSlotName = "\x00wdata"

// Cell layouts for weak reference structures and Proxy cells.
const (
	// KindWeakMap: [header 8B][count u32][cap u32][(key Value, val Value) * cap]
	wmCountOff    uint32 = 8
	wmCapOff      uint32 = 12
	wmDataOff     uint32 = 16
	wmEntrySize   uint32 = 16 // key (8B) + val (8B)
	wmBaseSize    uint32 = 16
	maxWeakMapCap uint32 = (math.MaxUint32 - wmBaseSize - 7) / wmEntrySize

	// KindWeakSet: [header 8B][count u32][cap u32][key Value * cap]
	wsCountOff    uint32 = 8
	wsCapOff      uint32 = 12
	wsDataOff     uint32 = 16
	wsEntrySize   uint32 = 8
	wsBaseSize    uint32 = 16
	maxWeakSetCap uint32 = (math.MaxUint32 - wsBaseSize - 7) / wsEntrySize

	// KindWeakRef: [header 8B][target Value]
	wrTargetOff uint32 = 8
	wrCellSize  uint32 = 16

	// KindFinalizationRegistry:
	//   [header 8B][cleanupCallback Value (8B)][count u32][cap u32][(target Value, heldValue Value, token Value) * cap]
	frCallbackOff uint32 = 8
	frCountOff    uint32 = 16
	frCapOff      uint32 = 20
	frDataOff     uint32 = 24
	frEntrySize   uint32 = 24 // target (8B) + heldValue (8B) + token (8B)
	frBaseSize    uint32 = 24
	maxFinRegCap  uint32 = (math.MaxUint32 - frBaseSize - 7) / frEntrySize

	// KindProxy: [header 8B][targetOff u32][handlerOff u32]
	// NullOffset for both indicates a revoked proxy.
	proxyTargetOff  uint32 = 8
	proxyHandlerOff uint32 = 12
	proxyCellSize   uint32 = 16
)

// ---- WeakMap ----

// AllocWeakMap allocates a KindWeakMap cell with the given entry capacity.
func (a *Arena) AllocWeakMap(capacity uint32) (uint32, error) {
	if capacity < 4 {
		capacity = 4
	}
	if capacity > maxWeakMapCap {
		return NullOffset, libcm.ErrOutOfMemory
	}
	off, err := a.allocRaw(KindWeakMap, wmBaseSize+capacity*wmEntrySize)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+wmCountOff, 0)
	a.putU32(off+wmCapOff, capacity)
	return off, nil
}

// WeakMapLen returns the number of active entries in a KindWeakMap cell.
func (a *Arena) WeakMapLen(off uint32) uint32 {
	return a.getU32(off + wmCountOff)
}

// WeakMapCap returns the entry capacity of a KindWeakMap cell.
func (a *Arena) WeakMapCap(off uint32) uint32 {
	return a.getU32(off + wmCapOff)
}

// WeakMapGet looks up key in a KindWeakMap cell.
func (a *Arena) WeakMapGet(off uint32, key value.Value) (value.Value, bool) {
	n := a.getU32(off + wmCountOff)
	base := off + wmDataOff
	for i := uint32(0); i < n; i++ {
		eOff := base + i*wmEntrySize
		if a.getVal(eOff) == key {
			return a.getVal(eOff + 8), true
		}
	}
	return value.Undefined(), false
}

// WeakMapSet updates key if present, or appends (key, val) if capacity allows.
// Returns (true, nil) if stored, or (false, nil) if the cell is full and needs growth.
func (a *Arena) WeakMapSet(off uint32, key, val value.Value) bool {
	n := a.getU32(off + wmCountOff)
	capVal := a.getU32(off + wmCapOff)
	base := off + wmDataOff
	for i := uint32(0); i < n; i++ {
		eOff := base + i*wmEntrySize
		if a.getVal(eOff) == key {
			a.putVal(eOff+8, val)
			return true
		}
	}
	if n >= capVal {
		return false
	}
	eOff := base + n*wmEntrySize
	a.putVal(eOff, key)
	a.putVal(eOff+8, val)
	a.putU32(off+wmCountOff, n+1)
	return true
}

// WeakMapDelete removes key from a KindWeakMap cell, returning true if found.
func (a *Arena) WeakMapDelete(off uint32, key value.Value) bool {
	n := a.getU32(off + wmCountOff)
	base := off + wmDataOff
	for i := uint32(0); i < n; i++ {
		eOff := base + i*wmEntrySize
		if a.getVal(eOff) == key {
			last := n - 1
			if i != last {
				lastOff := base + last*wmEntrySize
				a.putVal(eOff, a.getVal(lastOff))
				a.putVal(eOff+8, a.getVal(lastOff+8))
			}
			lastOff := base + last*wmEntrySize
			clear(a.buf[lastOff : lastOff+wmEntrySize])
			a.putU32(off+wmCountOff, last)
			return true
		}
	}
	return false
}

// WeakMapGrow allocates a larger KindWeakMap cell and copies all entries from oldOff.
func (a *Arena) WeakMapGrow(oldOff uint32) (uint32, error) {
	oldCap := a.getU32(oldOff + wmCapOff)
	newCap := oldCap * 2
	if newCap < 4 {
		newCap = 4
	}
	if newCap < oldCap || newCap > maxWeakMapCap {
		return NullOffset, libcm.ErrOutOfMemory
	}
	newOff, err := a.AllocWeakMap(newCap)
	if err != nil {
		return NullOffset, err
	}
	n := a.getU32(oldOff + wmCountOff)
	copy(a.buf[newOff+wmDataOff:newOff+wmDataOff+n*wmEntrySize], a.buf[oldOff+wmDataOff:oldOff+wmDataOff+n*wmEntrySize])
	a.putU32(newOff+wmCountOff, n)
	return newOff, nil
}

// ---- WeakSet ----

// AllocWeakSet allocates a KindWeakSet cell with the given entry capacity.
func (a *Arena) AllocWeakSet(capacity uint32) (uint32, error) {
	if capacity < 4 {
		capacity = 4
	}
	if capacity > maxWeakSetCap {
		return NullOffset, libcm.ErrOutOfMemory
	}
	off, err := a.allocRaw(KindWeakSet, wsBaseSize+capacity*wsEntrySize)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+wsCountOff, 0)
	a.putU32(off+wsCapOff, capacity)
	return off, nil
}

// WeakSetLen returns the number of active entries in a KindWeakSet cell.
func (a *Arena) WeakSetLen(off uint32) uint32 {
	return a.getU32(off + wsCountOff)
}

// WeakSetHas reports whether key is present in a KindWeakSet cell.
func (a *Arena) WeakSetHas(off uint32, key value.Value) bool {
	n := a.getU32(off + wsCountOff)
	base := off + wsDataOff
	for i := uint32(0); i < n; i++ {
		if a.getVal(base+i*wsEntrySize) == key {
			return true
		}
	}
	return false
}

// WeakSetAdd inserts key into a KindWeakSet cell if not present.
// Returns true if inserted/already present, or false if the cell is full and needs growth.
func (a *Arena) WeakSetAdd(off uint32, key value.Value) bool {
	n := a.getU32(off + wsCountOff)
	capVal := a.getU32(off + wsCapOff)
	base := off + wsDataOff
	for i := uint32(0); i < n; i++ {
		if a.getVal(base+i*wsEntrySize) == key {
			return true
		}
	}
	if n >= capVal {
		return false
	}
	a.putVal(base+n*wsEntrySize, key)
	a.putU32(off+wsCountOff, n+1)
	return true
}

// WeakSetDelete removes key from a KindWeakSet cell, returning true if found.
func (a *Arena) WeakSetDelete(off uint32, key value.Value) bool {
	n := a.getU32(off + wsCountOff)
	base := off + wsDataOff
	for i := uint32(0); i < n; i++ {
		eOff := base + i*wsEntrySize
		if a.getVal(eOff) == key {
			last := n - 1
			if i != last {
				a.putVal(eOff, a.getVal(base+last*wsEntrySize))
			}
			lastOff := base + last*wsEntrySize
			clear(a.buf[lastOff : lastOff+wsEntrySize])
			a.putU32(off+wsCountOff, last)
			return true
		}
	}
	return false
}

// WeakSetGrow allocates a larger KindWeakSet cell and copies all entries from oldOff.
func (a *Arena) WeakSetGrow(oldOff uint32) (uint32, error) {
	oldCap := a.getU32(oldOff + wsCapOff)
	newCap := oldCap * 2
	if newCap < 4 {
		newCap = 4
	}
	if newCap < oldCap || newCap > maxWeakSetCap {
		return NullOffset, libcm.ErrOutOfMemory
	}
	newOff, err := a.AllocWeakSet(newCap)
	if err != nil {
		return NullOffset, err
	}
	n := a.getU32(oldOff + wsCountOff)
	copy(a.buf[newOff+wsDataOff:newOff+wsDataOff+n*wsEntrySize], a.buf[oldOff+wsDataOff:oldOff+wsDataOff+n*wsEntrySize])
	a.putU32(newOff+wsCountOff, n)
	return newOff, nil
}

// ---- WeakRef ----

// AllocWeakRef allocates a KindWeakRef cell holding a weak reference to target.
func (a *Arena) AllocWeakRef(target value.Value) (uint32, error) {
	off, err := a.allocRaw(KindWeakRef, wrCellSize)
	if err != nil {
		return NullOffset, err
	}
	a.putVal(off+wrTargetOff, target)
	return off, nil
}

// WeakRefTarget returns the current target of a KindWeakRef cell (Undefined if collected).
func (a *Arena) WeakRefTarget(off uint32) value.Value {
	return a.getVal(off + wrTargetOff)
}

// ---- FinalizationRegistry ----

// AllocFinalizationRegistry allocates a KindFinalizationRegistry cell.
func (a *Arena) AllocFinalizationRegistry(callback value.Value, capacity uint32) (uint32, error) {
	if capacity < 4 {
		capacity = 4
	}
	if capacity > maxFinRegCap {
		return NullOffset, libcm.ErrOutOfMemory
	}
	off, err := a.allocRaw(KindFinalizationRegistry, frBaseSize+capacity*frEntrySize)
	if err != nil {
		return NullOffset, err
	}
	a.putVal(off+frCallbackOff, callback)
	a.putU32(off+frCountOff, 0)
	a.putU32(off+frCapOff, capacity)
	return off, nil
}

// FinRegCallback returns the cleanup callback of a KindFinalizationRegistry cell.
func (a *Arena) FinRegCallback(off uint32) value.Value {
	return a.getVal(off + frCallbackOff)
}

// FinRegRegister appends a (target, heldValue, token) registration.
// Returns true if stored, or false if the cell is full and needs growth.
func (a *Arena) FinRegRegister(off uint32, target, heldValue, token value.Value) bool {
	n := a.getU32(off + frCountOff)
	capVal := a.getU32(off + frCapOff)
	if n >= capVal {
		return false
	}
	eOff := off + frDataOff + n*frEntrySize
	a.putVal(eOff, target)
	a.putVal(eOff+8, heldValue)
	a.putVal(eOff+16, token)
	a.putU32(off+frCountOff, n+1)
	return true
}

// FinRegUnregisterScanLen reports how many registrations FinRegUnregister will
// examine. The pending queue is shared, so entries for other registries count too.
func (a *Arena) FinRegUnregisterScanLen(off uint32) uint64 {
	return uint64(a.getU32(off+frCountOff)) + uint64(len(a.pendingFinalizers()))
}

// FinRegUnregister removes all registrations matching token, returning true if any were removed.
func (a *Arena) FinRegUnregister(off uint32, token value.Value) bool {
	n := a.getU32(off + frCountOff)
	base := off + frDataOff
	var writeIdx uint32
	removed := false
	for i := uint32(0); i < n; i++ {
		eOff := base + i*frEntrySize
		if a.getVal(eOff+16) == token {
			removed = true
			continue
		}
		if writeIdx != i {
			dstOff := base + writeIdx*frEntrySize
			copy(a.buf[dstOff:dstOff+frEntrySize], a.buf[eOff:eOff+frEntrySize])
			if dstOff < a.baseEnd {
				a.markBaseDirty(dstOff)
				a.markBaseDirty(dstOff + frEntrySize - 1)
			}
		}
		writeIdx++
	}
	if removed {
		clear(a.buf[base+writeIdx*frEntrySize : base+n*frEntrySize])
		a.putU32(off+frCountOff, writeIdx)
	}
	queue := a.pendingFinalizers()
	queued := queue[:0]
	for _, entry := range queue {
		if entry.registryOff == off && entry.token == token {
			removed = true
			continue
		}
		queued = append(queued, entry)
	}
	clear(queue[len(queued):])
	a.gcFinalizers = a.gcFinalizers[:a.gcFinalizerHead+len(queued)]
	a.releaseEmptyFinalizerQueue()
	return removed
}

// FinRegGrow allocates a larger KindFinalizationRegistry cell and copies all entries from oldOff.
func (a *Arena) FinRegGrow(oldOff uint32) (uint32, error) {
	oldCap := a.getU32(oldOff + frCapOff)
	newCap := oldCap * 2
	if newCap < 4 {
		newCap = 4
	}
	if newCap < oldCap || newCap > maxFinRegCap {
		return NullOffset, libcm.ErrOutOfMemory
	}
	cb := a.getVal(oldOff + frCallbackOff)
	newOff, err := a.AllocFinalizationRegistry(cb, newCap)
	if err != nil {
		return NullOffset, err
	}
	n := a.getU32(oldOff + frCountOff)
	copy(a.buf[newOff+frDataOff:newOff+frDataOff+n*frEntrySize], a.buf[oldOff+frDataOff:oldOff+frDataOff+n*frEntrySize])
	a.putU32(newOff+frCountOff, n)
	return newOff, nil
}

// FinRegMoveFinalizers retargets queued cleanup after growth replaces a cell.
func (a *Arena) FinRegMoveFinalizers(oldOff, newOff uint32) {
	queue := a.pendingFinalizers()
	for i := range queue {
		entry := &queue[i]
		if entry.registryOff == oldOff {
			entry.registryOff = newOff
		}
	}
}

func (a *Arena) pendingFinalizers() []pendingFinalizer {
	return a.gcFinalizers[a.gcFinalizerHead:]
}

func (a *Arena) copyFinalizers(entries []pendingFinalizer) {
	a.gcFinalizers = nil
	a.gcFinalizerHead = 0
	if len(entries) != 0 {
		a.gcFinalizers = make([]pendingFinalizer, len(entries))
		copy(a.gcFinalizers, entries)
	}
}

// reserveFinalizers makes room for a batch before the collector changes any
// weak references. Budget against the post-compaction heap size so garbage
// being collected can pay for the queue. Account capacity, not just length.
func (a *Arena) reserveFinalizers(extra int, liveBytes uint32) error {
	if extra <= cap(a.gcFinalizers)-len(a.gcFinalizers) {
		return nil
	}
	entries := a.pendingFinalizers()
	needed := len(entries) + extra
	maxCap := int((a.limit - liveBytes) / pendingFinalizerBytes)
	if needed > maxCap {
		return libcm.ErrOutOfMemory
	}
	if needed > cap(a.gcFinalizers) {
		capacity := min(maxCap, max(needed, cap(a.gcFinalizers)*2))
		queue := make([]pendingFinalizer, len(entries), capacity)
		copy(queue, entries)
		a.gcFinalizers = queue
	} else {
		copy(a.gcFinalizers, entries)
		clear(a.gcFinalizers[len(entries):])
		a.gcFinalizers = a.gcFinalizers[:len(entries)]
	}
	a.gcFinalizerHead = 0
	return nil
}

// HasFinalizers reports whether any cleanup callbacks are pending.
func (a *Arena) HasFinalizers() bool { return a.gcFinalizerHead < len(a.gcFinalizers) }

func (a *Arena) releaseEmptyFinalizerQueue() {
	if a.gcFinalizers != nil && !a.HasFinalizers() {
		a.gcFinalizers = nil
		a.gcFinalizerHead = 0
		a.gcThreshold = computeNextThreshold(a.top, a.baseEnd, a.limit)
		a.gcPending = a.top >= a.gcThreshold
	}
}

// PopFinalizer takes the next pending cleanup callback. The caller must first
// check HasFinalizers and root the returned values before a subsequent GC.
func (a *Arena) PopFinalizer() FinalizerEntry {
	i := a.gcFinalizerHead
	entry := a.gcFinalizers[i].FinalizerEntry
	a.gcFinalizers[i] = pendingFinalizer{}
	a.gcFinalizerHead++
	a.releaseEmptyFinalizerQueue()
	return entry
}

// ---- Proxy ----

// AllocProxy allocates a KindProxy cell with the given target and handler object offsets.
func (a *Arena) AllocProxy(targetOff, handlerOff uint32) (uint32, error) {
	off, err := a.allocRaw(KindProxy, proxyCellSize)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+proxyTargetOff, targetOff)
	a.putU32(off+proxyHandlerOff, handlerOff)
	return off, nil
}

// ProxyHandles returns the (targetOff, handlerOff) of a KindProxy cell.
// Both are NullOffset if the proxy has been revoked.
func (a *Arena) ProxyHandles(off uint32) (uint32, uint32) {
	return a.getU32(off + proxyTargetOff), a.getU32(off + proxyHandlerOff)
}

// RevokeProxy clears targetOff and handlerOff to NullOffset on a KindProxy cell.
func (a *Arena) RevokeProxy(off uint32) {
	a.putU32(off+proxyTargetOff, NullOffset)
	a.putU32(off+proxyHandlerOff, NullOffset)
}
