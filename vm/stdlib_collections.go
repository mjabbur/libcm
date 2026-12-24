package vm

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/internal/jsregexp"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) isRegExpObj(off uint32) bool {
	return vm.arena.CellKindOf(off) == arena.KindObject && vm.arena.CellFlagsOf(off)&objFlagRegExp != 0
}

func (vm *VM) initCollectionsStdlib() error {
	if err := vm.initErrorStdlib(); err != nil {
		return err
	}
	if err := vm.initMapStdlib(); err != nil {
		return err
	}
	if err := vm.initSetStdlib(); err != nil {
		return err
	}
	if err := vm.initRegExpStdlib(); err != nil {
		return err
	}
	if err := vm.initDateStdlib(); err != nil {
		return err
	}
	if err := vm.initURIStdlib(); err != nil {
		return err
	}
	return vm.initConsoleStdlib()
}

// ---- Error Hierarchy ----

func (vm *VM) initErrorStdlib() error {
	ep := vm.arena.GetRoot(arena.RootErrorProto)
	uEP := vm.pinOff(&ep)
	defer uEP()
	_ = vm.setMethod(ep, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Error.prototype.toString called on non-object")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		nameVal, err := vm.getPropertyAtom(thisVal, vm.atoms.name)
		if err != nil {
			return value.Undefined(), err
		}
		name := "Error"
		if !nameVal.IsUndefined() {
			name, err = vm.toStringVal(nameVal)
			if err != nil {
				return value.Undefined(), err
			}
		}
		msgVal, err := vm.getPropertyAtom(thisVal, vm.atoms.message)
		if err != nil {
			return value.Undefined(), err
		}
		msg := ""
		if !msgVal.IsUndefined() {
			msg, err = vm.toStringVal(msgVal)
			if err != nil {
				return value.Undefined(), err
			}
		}
		out := msg
		if name != "" && msg != "" {
			out = name + ": " + msg
		} else if msg == "" {
			out = name
		}
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})

	stackGetOff, err := vm.registerNativeLen("get stack", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Error.prototype.stack getter called on non-object")
		}
		off := thisVal.RefOffset()
		if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagError) == 0 {
			return value.Undefined(), nil
		}
		if sv, ok := vm.objectGetName(off, slotErrorStack); ok {
			return sv, nil
		}
		return value.StringRef(vm.atoms.empty), nil
	})
	if err != nil {
		return err
	}
	uSG := vm.pinOff(&stackGetOff)
	stackSetOff, err := vm.registerNativeLen("set stack", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Error.prototype.stack setter called on non-object")
		}
		if len(args) == 0 || !args[0].IsString() {
			return value.Undefined(), vm.throwNewError("TypeError", "Error.prototype.stack setter requires a string value")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		uV := vm.pinVal(&args[0])
		defer uV()
		stackAtom, err := vm.internString("stack")
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.setterThatIgnoresPrototypeProperties(thisVal, vm.arena.GetRoot(arena.RootErrorProto), stackAtom, args[0], "stack"); err != nil {
			return value.Undefined(), err
		}
		return value.Undefined(), nil
	})
	if err != nil {
		uSG()
		return err
	}
	uSS := vm.pinOff(&stackSetOff)
	stackAccOff, err := vm.allocAccessor(stackGetOff, stackSetOff)
	uSS()
	uSG()
	if err != nil {
		return err
	}
	stackAtom, err := vm.internString("stack")
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(ep, stackAtom, value.InternalRef(stackAccOff), arena.PropFlagAccessor|arena.PropFlagConfigurable); err != nil {
		return err
	}

	registerErrCtor := func(name string, proto uint32, wkCtor uint32, isSub bool) error {
		uP := vm.pinOff(&proto)
		defer uP()
		nameOff, err := vm.internString(name)
		if err != nil {
			return err
		}
		uName := vm.pinOff(&nameOff)
		if err := vm.objectDefineProp(proto, vm.atoms.name, value.StringRef(nameOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			uName()
			return err
		}
		uName()
		msgAtom, err := vm.internString("message")
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(proto, msgAtom, value.StringRef(vm.atoms.empty), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}

		ctorOff, err := vm.registerNativeCtor(name, 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			msg := ""
			hasMsg := false
			if len(args) > 0 && !args[0].IsUndefined() {
				var err error
				msg, err = vm.toStringVal(args[0])
				if err != nil {
					return value.Undefined(), err
				}
				hasMsg = true
			}
			opts := value.Undefined()
			if len(args) > 1 {
				opts = args[1]
			}
			return vm.newErrorObjectOpts(name, msg, hasMsg, opts)
		})
		if err != nil {
			return err
		}
		vm.setWellKnown(wkCtor, ctorOff)
		u := vm.pinOff(&ctorOff)
		defer u()
		if isSub {
			if errCtor := vm.getWellKnown(wkErrorCtor); errCtor != arena.NullOffset {
				vm.arena.SetObjectProto(ctorOff, errCtor)
			}
		}
		if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(proto), arena.PropFlagLive); err != nil {
			return err
		}
		if err := vm.objectDefineProp(proto, vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
		g := vm.arena.GetRoot(arena.RootGlobalObject)
		return vm.objectDefineProp(g, nameOff, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable)
	}

	if err := registerErrCtor("Error", vm.arena.GetRoot(arena.RootErrorProto), wkErrorCtor, false); err != nil {
		return err
	}
	if err := vm.setMethodLen(vm.getWellKnown(wkErrorCtor), "isError", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(false), nil
		}
		off := args[0].RefOffset()
		return value.Bool(vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagError) != 0), nil
	}); err != nil {
		return err
	}
	if err := registerErrCtor("TypeError", vm.getWellKnown(wkTypeErrorProto), wkTypeErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("RangeError", vm.getWellKnown(wkRangeErrorProto), wkRangeErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("SyntaxError", vm.getWellKnown(wkSyntaxErrorProto), wkSyntaxErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("ReferenceError", vm.getWellKnown(wkReferenceErrorProto), wkReferenceErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("URIError", vm.getWellKnown(wkURIErrorProto), wkURIErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("EvalError", vm.getWellKnown(wkEvalErrorProto), wkEvalErrorCtor, true); err != nil {
		return err
	}

	// AggregateError(errors, message?, options?)
	aggProto := vm.getWellKnown(wkAggregateErrorProto)
	uAggProto := vm.pinOff(&aggProto)
	nameOff, err := vm.internString("AggregateError")
	if err != nil {
		uAggProto()
		return err
	}
	uAggName := vm.pinOff(&nameOff)
	if err := vm.objectDefineProp(aggProto, vm.atoms.name, value.StringRef(nameOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		uAggName()
		uAggProto()
		return err
	}
	msgAtom, err := vm.internString("message")
	if err != nil {
		uAggName()
		uAggProto()
		return err
	}
	if err := vm.objectDefineProp(aggProto, msgAtom, value.StringRef(vm.atoms.empty), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		uAggName()
		uAggProto()
		return err
	}
	uAggProto()

	aggCtor, err := vm.registerNativeCtor("AggregateError", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var iterArg value.Value = value.Undefined()
		if len(args) > 0 {
			iterArg = args[0]
		}
		uIterArg := vm.pinVal(&iterArg)
		defer uIterArg()

		// ES262 20.5.7.1.1: Evaluate message and options before iterating errors.
		msg := ""
		hasMsg := false
		if len(args) > 1 && !args[1].IsUndefined() {
			var err error
			msg, err = vm.toStringVal(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			hasMsg = true
		}
		opts := value.Undefined()
		if len(args) > 2 {
			opts = args[2]
		}
		uOpts := vm.pinVal(&opts)
		defer uOpts()

		// Pre-create the error object (installing message + cause from options) before IterableToList.
		emptyArr, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		uEmpty := vm.pinOff(&emptyArr)
		errObj, err := vm.newAggregateErrorObjectOpts(emptyArr, msg, hasMsg, opts)
		uEmpty()
		if err != nil {
			return value.Undefined(), err
		}
		uErrObj := vm.pinVal(&errObj)
		defer uErrObj()

		itVal, err := vm.createIterator(iterArg)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&itVal)
		arrOff, err := vm.allocArray(4)
		if err != nil {
			uIt()
			return value.Undefined(), err
		}
		uArr := vm.pinOff(&arrOff)
		var idx uint32
		for {
			v, done, err := vm.iterNext(itVal)
			if err != nil {
				uArr()
				uIt()
				return value.Undefined(), err
			}
			if done {
				break
			}
			if err := vm.arraySet(arrOff, idx, v); err != nil {
				uArr()
				uIt()
				return value.Undefined(), err
			}
			idx++
		}
		uIt()

		errorsAtom, err := vm.internString("errors")
		if err != nil {
			uArr()
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(errObj.RefOffset(), errorsAtom, value.ObjectRef(arrOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			uArr()
			return value.Undefined(), err
		}
		uArr()
		return errObj, nil
	})
	if err != nil {
		uAggName()
		return err
	}
	vm.setWellKnown(wkAggregateErrorCtor, aggCtor)
	uAgg := vm.pinOff(&aggCtor)
	defer uAgg()
	defer uAggName()
	if errCtor := vm.getWellKnown(wkErrorCtor); errCtor != arena.NullOffset {
		vm.arena.SetObjectProto(aggCtor, errCtor)
	}
	if err := vm.objectDefineProp(aggCtor, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkAggregateErrorProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkAggregateErrorProto), vm.atoms.constructor, value.ObjectRef(aggCtor), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	if err := vm.objectDefineProp(g, nameOff, value.ObjectRef(aggCtor), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	return vm.initSuppressedError()
}

// ---- Ephemeral GC-Aware Map/Set Open-Addressed Hash Index ----

const (
	collIndexMinEntries = 8
	collIndexMaxBytes   = 1 << 20 // 1 MiB hard cap
	collSlabPoolMaxLen  = 256
	collBucketTombstone = uint64(0xFFFFFFFF)
	collBucketHashMask  = uint64(0xFFFFFFFF00000000)
)

type collHashIdx struct {
	// power-of-2 len; each packed uint64 stores:
	//   high 32 bits: full hashSameValueZero(key)
	//   low  32 bits: 0 = empty, 0xFFFFFFFF (-1) = tombstone, pos+1 = backing slot index pos
	buckets   []uint64
	vaOff     uint32 // backing KindValueArray offset
	stride    uint32 // 2 for Map, 1 for Set
	used      uint32 // live + tombstone entries in buckets
	liveCount int32  // active non-hole entries (for O(1) .size)
}

func (vm *VM) collIndexByteLimit() int {
	limit := collIndexMaxBytes
	memLimit := int(vm.cfg.MemoryLimitBytes)
	if memLimit <= 0 && vm.arena != nil {
		memLimit = int(vm.arena.LimitBytes())
	}
	if mem := memLimit / 4; mem > 0 && mem < limit {
		limit = mem
	}
	if limit < 4096 {
		limit = 4096
	}
	return limit
}

func (vm *VM) allocCollBuckets(size int) []uint64 {
	needBytes := size * 8
	limit := vm.collIndexByteLimit()
	if vm.collIndexBytes+needBytes > limit {
		return nil
	}
	// Try to reuse a slab of exact or close capacity from the pool, ensuring
	// the retained capacity (not just requested length) fits within the budget.
	bestIdx := -1
	bestCap := 0
	for i, slab := range vm.collSlabPool {
		c := cap(slab)
		if c >= size && c <= size*2 && vm.collIndexBytes+c*8 <= limit && (bestIdx < 0 || c < bestCap) {
			bestIdx = i
			bestCap = c
		}
	}
	if bestIdx >= 0 {
		slab := vm.collSlabPool[bestIdx]
		last := len(vm.collSlabPool) - 1
		vm.collSlabPool[bestIdx] = vm.collSlabPool[last]
		vm.collSlabPool[last] = nil
		vm.collSlabPool = vm.collSlabPool[:last]
		vm.collPoolBytes -= cap(slab) * 8
		b := slab[:size]
		clear(b)
		vm.collIndexBytes += cap(b) * 8
		return b
	}
	b := make([]uint64, size)
	vm.collIndexBytes += cap(b) * 8
	return b
}

func (vm *VM) releaseCollBuckets(b []uint64) {
	if b == nil {
		return
	}
	bBytes := cap(b) * 8
	vm.collIndexBytes -= bBytes
	if vm.collIndexBytes < 0 {
		vm.collIndexBytes = 0
	}
	limit := vm.collIndexByteLimit()
	if len(vm.collSlabPool) < collSlabPoolMaxLen && bBytes <= limit && vm.collPoolBytes+bBytes <= limit {
		vm.collSlabPool = append(vm.collSlabPool, b[:0])
		vm.collPoolBytes += bBytes
	}
}

func (vm *VM) allocCollIdxMeta() *collHashIdx {
	if n := len(vm.collIdxFree); n > 0 {
		idx := vm.collIdxFree[n-1]
		vm.collIdxFree[n-1] = nil
		vm.collIdxFree = vm.collIdxFree[:n-1]
		return idx
	}
	return &collHashIdx{}
}

func (vm *VM) releaseCollIdxMeta(idx *collHashIdx) {
	if idx == nil {
		return
	}
	vm.releaseCollBuckets(idx.buckets)
	*idx = collHashIdx{}
	if len(vm.collIdxFree) < collSlabPoolMaxLen {
		vm.collIdxFree = append(vm.collIdxFree, idx)
	}
}

func (vm *VM) clearCollIndex() {
	if vm.hot != nil {
		clear(vm.hot.collHot[:])
	}
	if len(vm.collIndex) == 0 {
		return
	}
	for k, idx := range vm.collIndex {
		vm.releaseCollIdxMeta(idx)
		delete(vm.collIndex, k)
	}
	vm.collIndexBytes = 0
}

func (vm *VM) lookupCollHot(objOff, vaOff, stride uint32) *collHashIdx {
	hot := vm.hot
	if hot == nil {
		return nil
	}
	ep := vm.gcEpoch
	for i := range hot.collHot {
		e := &hot.collHot[i]
		if e.gcEpoch == ep && e.objOff == objOff && e.vaOff == vaOff && e.stride == stride {
			return e.idx
		}
	}
	return nil
}

func (vm *VM) getCollSlotVA(objOff, slotKey uint32) (uint32, bool) {
	ev, onlySlot := vm.arena.ObjectOnlyInternalSlot(objOff, slotKey)
	if !onlySlot {
		var ok bool
		ev, ok = vm.arena.ObjectGet(objOff, slotKey)
		if !ok {
			return arena.NullOffset, false
		}
	}
	if !vm.isValueArrayRef(ev) {
		return arena.NullOffset, false
	}
	return ev.RefOffset(), true
}

func (vm *VM) putCollHot(objOff, vaOff, stride uint32, idx *collHashIdx) {
	hot := vm.hot
	if hot == nil {
		return
	}
	ep := vm.gcEpoch
	for i := range hot.collHot {
		e := &hot.collHot[i]
		if e.gcEpoch == ep && e.objOff == objOff && e.stride == stride {
			e.vaOff = vaOff
			e.idx = idx
			return
		}
	}
	slot := hot.collHotNext & uint8(len(hot.collHot)-1)
	hot.collHotNext++
	hot.collHot[slot] = collHotEntry{
		gcEpoch: ep,
		objOff:  objOff,
		vaOff:   vaOff,
		stride:  stride,
		idx:     idx,
	}
}

func (vm *VM) invalidateCollHot(objOff uint32) {
	hot := vm.hot
	if hot == nil {
		return
	}
	for i := range hot.collHot {
		if hot.collHot[i].objOff == objOff {
			hot.collHot[i] = collHotEntry{}
		}
	}
}

func (vm *VM) trimCollSlabPool() {
	limit := vm.collIndexByteLimit()
	for len(vm.collSlabPool) > 0 && vm.collPoolBytes > limit {
		last := len(vm.collSlabPool) - 1
		vm.collPoolBytes -= cap(vm.collSlabPool[last]) * 8
		vm.collSlabPool[last] = nil
		vm.collSlabPool = vm.collSlabPool[:last]
	}
	if vm.collPoolBytes < 0 {
		vm.collPoolBytes = 0
	}
}

func (vm *VM) invalidateCollIndex(objOff uint32) {
	vm.invalidateCollHot(objOff)
	if vm.collIndex == nil {
		return
	}
	if idx, ok := vm.collIndex[objOff]; ok {
		vm.releaseCollIdxMeta(idx)
		delete(vm.collIndex, objOff)
	}
}

func (vm *VM) hashSameValueZero(v value.Value) uint32 {
	if v.IsString() {
		return vm.arena.StringHash(v.RefOffset())
	}
	if v.IsInt32() || v.IsFloat() {
		f := v.AsFloat64()
		var bits uint64
		if f == 0 {
			bits = 0 // -0 and +0 hash identically
		} else if math.IsNaN(f) {
			bits = value.CanonicalNaN
		} else {
			bits = math.Float64bits(f)
		}
		h := bits ^ (bits >> 33)
		h *= 0xff51afd7ed558ccd
		h ^= h >> 33
		return uint32(h)
	}
	if v.IsSymbol() {
		return vm.arena.SymbolHash(v.RefOffset()) ^ 0x9e3779b9
	}
	if v.IsBool() {
		if v.AsBool() {
			return 0x7f4a7c15
		}
		return 0x517cc1b7
	}
	if v.IsNull() {
		return 0x243f6a88
	}
	if v.IsUndefined() {
		return 0x85a308d3
	}
	if v.IsBigInt() {
		off := v.RefOffset()
		var h uint32 = 2166136261
		if vm.arena.BigIntSign(off) {
			h = (h ^ 1) * 16777619
		}
		mag := vm.arena.BigIntBytes(off)
		h = (h ^ uint32(len(mag))) * 16777619
		for _, b := range mag {
			h = (h ^ uint32(b)) * 16777619
		}
		return h
	}
	// Object/HostRef/InternalRef: safe because collIndex is cleared on every bumpGCEpoch().
	return v.RefOffset() * 2654435761
}

func nextPow2AtLeast(n, minVal int) int {
	capVal := minVal
	for capVal < n {
		capVal <<= 1
	}
	return capVal
}

func (vm *VM) collectionKeyBytes(v value.Value) int {
	if v.IsString() {
		return int(vm.arena.StringLen(v.RefOffset()))
	}
	if v.IsBigInt() {
		return len(vm.arena.BigIntBytes(v.RefOffset()))
	}
	return 0
}

func (vm *VM) collectionLookupCost(n uint32, key value.Value) uint64 {
	cost := 1 + uint64(n)/8
	if key.IsString() {
		if kb := uint64(vm.arena.StringLen(key.RefOffset())) / 32; kb != 0 {
			cost += (1 + uint64(n)) * kb
		}
	} else if key.IsBigInt() {
		if kb := uint64(len(vm.arena.BigIntBytes(key.RefOffset()))) / 32; kb != 0 {
			cost += (1 + uint64(n)) * kb
		}
	}
	return cost
}

// Fuel must not depend on whether moving GC discarded the optional hash index.
// Prepay a linear work allowance for probes, cache build/rehash, and equality
// against large keys. Cache construction abandons the index if it exceeds its
// share of the allowance; the authoritative backing array remains unchanged.
func (vm *VM) chargeCollectionLookup(n uint32, key value.Value) error {
	return vm.chargeFuel(vm.collectionLookupCost(n, key))
}

func (vm *VM) fillCollBuckets(buckets []uint64, va, n, stride uint32) (int32, bool, error) {
	remaining := int64(n)*8 + 64
	mask := uint32(len(buckets) - 1)
	var live int32
	for i := uint32(0); i < n; i += stride {
		if i&31 == 0 {
			if err := vm.chargeFuel(0); err != nil {
				return 0, false, err
			}
		}
		key := vm.arena.ValueArrayGet(va, i)
		if key.IsHole() {
			continue
		}
		remaining -= 1 + int64(vm.collectionKeyBytes(key))/8
		if remaining < 0 {
			return 0, false, nil
		}
		h := vm.hashSameValueZero(key)
		b := h & mask
		for probe := 0; buckets[b] != 0; probe++ {
			remaining--
			if remaining < 0 {
				return 0, false, nil
			}
			if probe&31 == 31 {
				if err := vm.chargeFuel(0); err != nil {
					return 0, false, err
				}
			}
			b = (b + 1) & mask
		}
		buckets[b] = uint64(h)<<32 | uint64(i+1)
		live++
	}
	return live, true, nil
}

func (vm *VM) getOrBuildCollIndex(objOff, va, n, stride uint32) (*collHashIdx, error) {
	if vm.fuelUsed == vm.fuelLimit {
		return nil, nil // The authoritative scan charges before doing any work.
	}
	if vm.collIndex != nil {
		if idx := vm.collIndex[objOff]; idx != nil {
			if idx.vaOff == va && idx.stride == stride {
				vm.putCollHot(objOff, va, stride, idx)
				return idx, nil
			}
			vm.invalidateCollIndex(objOff)
		}
	}
	if n < collIndexMinEntries*stride {
		return nil, nil
	}
	var live int32
	for i := uint32(0); i < n; i += stride {
		if !vm.arena.ValueArrayGet(va, i).IsHole() {
			live++
		}
	}
	bSize := nextPow2AtLeast(int(live)*2+1, 16)
	buckets := vm.allocCollBuckets(bSize)
	if buckets == nil {
		return nil, nil
	}
	if _, built, err := vm.fillCollBuckets(buckets, va, n, stride); err != nil || !built {
		vm.releaseCollBuckets(buckets)
		return nil, err
	}
	idx := vm.allocCollIdxMeta()
	idx.buckets = buckets
	idx.vaOff = va
	idx.stride = stride
	idx.used = uint32(live)
	idx.liveCount = live
	if vm.collIndex == nil {
		vm.collIndex = make(map[uint32]*collHashIdx, 4)
	}
	vm.collIndex[objOff] = idx
	vm.putCollHot(objOff, va, stride, idx)
	return idx, nil
}

func (vm *VM) collIndexFind(objOff uint32, index **collHashIdx, va uint32, key value.Value) (pos uint32, bucket uint32, firstTomb int32, keyHash uint32, found bool, err error) {
	buckets := (*index).buckets
	mask := uint32(len(buckets) - 1)
	keyHash = vm.hashSameValueZero(key)
	hHi := uint64(keyHash) << 32
	b := keyHash & mask
	firstTomb = -1
	// The hash index is optional. Never spend more than this share of the
	// prepaid work on a cluster (including tombstones), even if it has no
	// empty bucket. The caller will use the metered scan on abandonment.
	for probe := 0; probe < min(64, len(buckets)); probe++ {
		if probe&31 == 31 {
			if err = vm.chargeFuel(0); err != nil {
				return
			}
		}
		entry := buckets[b]
		if entry == 0 {
			return 0, b, firstTomb, keyHash, false, nil
		}
		slot := int32(entry)
		if slot < 0 {
			if firstTomb < 0 {
				firstTomb = int32(b)
			}
		} else if (entry & collBucketHashMask) == hHi {
			p := uint32(slot - 1)
			k := vm.arena.ValueArrayGet(va, p)
			if !k.IsHole() && vm.sameValueZero(k, key) {
				return p, b, firstTomb, keyHash, true, nil
			}
		}
		b = (b + 1) & mask
	}
	vm.invalidateCollIndex(objOff)
	*index = nil
	return
}

func (vm *VM) collIndexRehash(objOff uint32, idx *collHashIdx, va, n uint32) error {
	newSize := nextPow2AtLeast(int(idx.liveCount)*2+1, 16)
	oldBuckets := idx.buckets
	// Temporarily release old buckets accounting so rehash within budget can succeed.
	oldBytes := cap(oldBuckets) * 8
	vm.collIndexBytes -= oldBytes
	if vm.collIndexBytes < 0 {
		vm.collIndexBytes = 0
	}
	newBuckets := vm.allocCollBuckets(newSize)
	if newBuckets == nil {
		// Budget exceeded: return oldBuckets to pool and drop index for this collection.
		vm.collIndexBytes += oldBytes
		vm.invalidateCollIndex(objOff)
		return nil
	}
	live, built, err := vm.fillCollBuckets(newBuckets, va, n, idx.stride)
	if err != nil || !built {
		vm.releaseCollBuckets(newBuckets)
		vm.collIndexBytes += oldBytes
		vm.invalidateCollIndex(objOff)
		return err
	}
	// Pool oldBuckets if room remains.
	limit := vm.collIndexByteLimit()
	if len(vm.collSlabPool) < collSlabPoolMaxLen && oldBytes <= limit && vm.collPoolBytes+oldBytes <= limit {
		vm.collSlabPool = append(vm.collSlabPool, oldBuckets[:0])
		vm.collPoolBytes += oldBytes
	}
	idx.buckets = newBuckets
	idx.vaOff = va
	idx.used = uint32(live)
	idx.liveCount = live
	return nil
}

func (vm *VM) collIndexPutNew(objOff uint32, idx *collHashIdx, va, n uint32, keyHash uint32, pos uint32, emptyBucket uint32, firstTomb int32) error {
	if (idx.used+1)*4 > uint32(len(idx.buckets))*3 {
		// Rehash directly from the updated ValueArray (which already includes pos at n-stride).
		return vm.collIndexRehash(objOff, idx, va, n)
	}
	packed := (uint64(keyHash) << 32) | uint64(pos+1)
	if firstTomb >= 0 {
		idx.buckets[firstTomb] = packed
	} else {
		idx.buckets[emptyBucket] = packed
		idx.used++
	}
	idx.liveCount++
	return nil
}

// ---- Map ----

func (vm *VM) requireMap(v value.Value, method string) (uint32, error) {
	if !v.IsObject() || vm.arena.CellKindOf(v.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(v.RefOffset())&objFlagMap) == 0 {
		return arena.NullOffset, vm.throwNewError("TypeError", "Map.prototype."+method+" called on non-Map")
	}
	return v.RefOffset(), nil
}

func (vm *VM) isValueArrayRef(v value.Value) bool {
	return v.IsInternal() && vm.arena.CellKindOf(v.RefOffset()) == arena.KindValueArray
}

func (vm *VM) mapSize(mapOff uint32) (int32, error) {
	ev, ok := vm.arena.ObjectGet(mapOff, vm.atoms.slotMapEntries)
	if !ok || !vm.isValueArrayRef(ev) {
		return 0, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	if n == 0 {
		return 0, nil
	}
	if vm.collIndex != nil {
		if idx := vm.collIndex[mapOff]; idx != nil && idx.vaOff == va && idx.stride == 2 {
			if err := vm.chargeFuel(uint64(n+63) / 64); err != nil {
				return 0, err
			}
			return idx.liveCount, nil
		}
	}
	var count int32
	for i := uint32(0); i < n; i += 2 {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return 0, err
			}
		}
		if !vm.arena.ValueArrayGet(va, i).IsHole() {
			count++
		}
	}
	return count, nil
}

func (vm *VM) mapGetEntry(mapOff uint32, key value.Value) (value.Value, bool, error) {
	va, ok := vm.getCollSlotVA(mapOff, vm.atoms.slotMapEntries)
	if !ok {
		return value.Undefined(), false, nil
	}
	return vm.mapGetEntryVA(mapOff, va, key)
}

func (vm *VM) mapGetEntryVA(mapOff, va uint32, key value.Value) (value.Value, bool, error) {
	n := vm.arena.ValueArrayLen(va)
	lookupCost := vm.collectionLookupCost(n, key)
	if n == 0 {
		if err := vm.chargeFuel(lookupCost); err != nil {
			return value.Undefined(), false, err
		}
		return value.Undefined(), false, nil
	}
	if n >= collIndexMinEntries*2 {
		idx := vm.lookupCollHot(mapOff, va, 2)
		if idx != nil && vm.fuelUsed <= vm.fuelLimit && lookupCost < vm.fuelLimit-vm.fuelUsed && !vm.promiseOOM && !vm.interrupted.Load() {
			pos, _, _, _, found, err := vm.collIndexFind(mapOff, &idx, va, key)
			if err != nil {
				return value.Undefined(), false, err
			}
			if idx != nil {
				var probeCost uint64
				if found {
					probeCost = 1 + uint64(pos)/64
				} else {
					probeCost = uint64(n+63) / 64
				}
				totalCost := lookupCost + probeCost
				if totalCost > vm.fuelLimit-vm.fuelUsed {
					return value.Undefined(), false, vm.chargeFuel(totalCost)
				}
				vm.fuelUsed += totalCost
				if found {
					return vm.arena.ValueArrayGet(va, pos+1), true, nil
				}
				return value.Undefined(), false, nil
			}
			if err := vm.chargeFuel(lookupCost); err != nil {
				return value.Undefined(), false, err
			}
		} else {
			if err := vm.chargeFuel(lookupCost); err != nil {
				return value.Undefined(), false, err
			}
			if vm.fuelUsed == vm.fuelLimit {
				idx = nil
			} else if idx == nil {
				var err error
				idx, err = vm.getOrBuildCollIndex(mapOff, va, n, 2)
				if err != nil {
					return value.Undefined(), false, err
				}
			}
			if idx != nil {
				pos, _, _, _, found, err := vm.collIndexFind(mapOff, &idx, va, key)
				if err != nil {
					return value.Undefined(), false, err
				}
				if idx != nil {
					if found {
						if err := vm.chargeFuel(1 + uint64(pos)/64); err != nil {
							return value.Undefined(), false, err
						}
						return vm.arena.ValueArrayGet(va, pos+1), true, nil
					}
					if err := vm.chargeFuel(uint64(n+63) / 64); err != nil {
						return value.Undefined(), false, err
					}
					return value.Undefined(), false, nil
				}
			}
		}
	} else {
		if err := vm.chargeFuel(lookupCost); err != nil {
			return value.Undefined(), false, err
		}
	}
	for i := uint32(0); i < n; i += 2 {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), false, err
			}
		}
		k := vm.arena.ValueArrayGet(va, i)
		if !k.IsHole() && vm.sameValueZero(k, key) {
			return vm.arena.ValueArrayGet(va, i+1), true, nil
		}
	}
	return value.Undefined(), false, nil
}

func (vm *VM) mapDeleteEntry(mapOff uint32, key value.Value) (bool, error) {
	ev, ok := vm.arena.ObjectGet(mapOff, vm.atoms.slotMapEntries)
	if !ok || !vm.isValueArrayRef(ev) {
		return false, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	if err := vm.chargeCollectionLookup(n, key); err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	if n >= collIndexMinEntries*2 {
		idx, err := vm.getOrBuildCollIndex(mapOff, va, n, 2)
		if err != nil {
			return false, err
		}
		if idx != nil {
			pos, b, _, _, found, err := vm.collIndexFind(mapOff, &idx, va, key)
			if err != nil {
				return false, err
			}
			if idx != nil {
				if found {
					if err := vm.chargeFuel(1 + uint64(pos)/64); err != nil {
						return false, err
					}
					vm.arena.ValueArraySet(va, pos, value.Hole())
					vm.arena.ValueArraySet(va, pos+1, value.Hole())
					idx.buckets[b] = collBucketTombstone
					idx.liveCount--
					return true, nil
				}
				if err := vm.chargeFuel(uint64(n+63) / 64); err != nil {
					return false, err
				}
				return false, nil
			}
		}
	}
	for i := uint32(0); i < n; i += 2 {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return false, err
			}
		}
		k := vm.arena.ValueArrayGet(va, i)
		if !k.IsHole() && vm.sameValueZero(k, key) {
			vm.arena.ValueArraySet(va, i, value.Hole())
			vm.arena.ValueArraySet(va, i+1, value.Hole())
			return true, nil
		}
	}
	return false, nil
}

func (vm *VM) mapSetEntry(mapVal *value.Value, key, val value.Value) error {
	updated, err := vm.mapSetEntryVal(*mapVal, key, val)
	*mapVal = updated
	return err
}

func (vm *VM) mapSetEntryVal(mapVal, key, val value.Value) (value.Value, error) {
	va, ok := vm.getCollSlotVA(mapVal.RefOffset(), vm.atoms.slotMapEntries)
	if !ok {
		return vm.mapSetEntryValVA(mapVal, arena.NullOffset, key, val)
	}
	return vm.mapSetEntryValVA(mapVal, va, key, val)
}

func (vm *VM) mapSetEntryValVA(mapVal value.Value, va uint32, key, val value.Value) (value.Value, error) {
	key = vm.normalizeSetKey(key)
	mapOff := mapVal.RefOffset()
	if va == arena.NullOffset {
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, mapVal, key, val)
		newVA, err := vm.allocValueArrayCap(2, 8)
		mapVal = vm.pinVals[pv]
		key = vm.pinVals[pv+1]
		val = vm.pinVals[pv+2]
		if err != nil {
			vm.pinVals = vm.pinVals[:pv]
			return mapVal, err
		}
		vm.arena.ValueArraySet(newVA, 0, key)
		vm.arena.ValueArraySet(newVA, 1, val)
		err = vm.objectSet(mapVal.RefOffset(), vm.atoms.slotMapEntries, value.InternalRef(newVA))
		mapVal = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		return mapVal, err
	}
	n := vm.arena.ValueArrayLen(va)
	lookupCost := vm.collectionLookupCost(n, key)

	var idx *collHashIdx
	var emptyBucket uint32
	var firstTomb int32 = -1
	var keyHash uint32
	if n >= collIndexMinEntries*2 {
		idx = vm.lookupCollHot(mapOff, va, 2)
		if idx != nil && vm.fuelUsed <= vm.fuelLimit && lookupCost < vm.fuelLimit-vm.fuelUsed && !vm.promiseOOM && !vm.interrupted.Load() {
			pos, b, ft, kh, found, err := vm.collIndexFind(mapOff, &idx, va, key)
			if err != nil {
				return mapVal, err
			}
			if idx != nil {
				var probeCost uint64
				if found {
					probeCost = 1 + uint64(pos)/64
				} else {
					probeCost = uint64(n+63) / 64
				}
				totalCost := lookupCost + probeCost
				if totalCost > vm.fuelLimit-vm.fuelUsed {
					return mapVal, vm.chargeFuel(totalCost)
				}
				vm.fuelUsed += totalCost
				if found {
					vm.arena.ValueArraySet(va, pos+1, val)
					return mapVal, nil
				}
				emptyBucket = b
				firstTomb = ft
				keyHash = kh
			} else {
				if err := vm.chargeFuel(lookupCost); err != nil {
					return mapVal, err
				}
			}
		} else {
			if err := vm.chargeFuel(lookupCost); err != nil {
				return mapVal, err
			}
			if vm.fuelUsed == vm.fuelLimit {
				idx = nil
			} else if idx == nil {
				var err error
				idx, err = vm.getOrBuildCollIndex(mapOff, va, n, 2)
				if err != nil {
					return mapVal, err
				}
			}
			if idx != nil {
				pos, b, ft, kh, found, err := vm.collIndexFind(mapOff, &idx, va, key)
				if err != nil {
					return mapVal, err
				}
				if idx != nil {
					if found {
						if err := vm.chargeFuel(1 + uint64(pos)/64); err != nil {
							return mapVal, err
						}
						vm.arena.ValueArraySet(va, pos+1, val)
						return mapVal, nil
					}
					if err := vm.chargeFuel(uint64(n+63) / 64); err != nil {
						return mapVal, err
					}
					emptyBucket = b
					firstTomb = ft
					keyHash = kh
				}
			}
		}
	} else {
		if err := vm.chargeFuel(lookupCost); err != nil {
			return mapVal, err
		}
	}
	if idx == nil {
		for i := uint32(0); i < n; i += 2 {
			if (i & 63) == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return mapVal, err
				}
			}
			k := vm.arena.ValueArrayGet(va, i)
			if !k.IsHole() && vm.sameValueZero(k, key) {
				vm.arena.ValueArraySet(va, i+1, val)
				return mapVal, nil
			}
		}
	}

	capVal := vm.arena.ValueArrayCap(va)
	if n+2 > capVal {
		newCap := capVal * 2
		if newCap < 8 {
			newCap = 8
		}
		if err := vm.chargeFuel(1 + uint64(n)/64); err != nil {
			return mapVal, err
		}
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, mapVal, key, val)
		newVA, err := vm.allocValueArrayCap(n+2, newCap)
		mapVal = vm.pinVals[pv]
		key = vm.pinVals[pv+1]
		val = vm.pinVals[pv+2]
		if err != nil {
			vm.pinVals = vm.pinVals[:pv]
			return mapVal, err
		}
		mapOff = mapVal.RefOffset()
		ev, _ := vm.arena.ObjectGet(mapOff, vm.atoms.slotMapEntries)
		oldVA := ev.RefOffset()
		for i := uint32(0); i < n; i++ {
			vm.arena.ValueArraySet(newVA, i, vm.arena.ValueArrayGet(oldVA, i))
		}
		vm.arena.ValueArraySet(newVA, n, key)
		vm.arena.ValueArraySet(newVA, n+1, val)
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, newVA)
		err = vm.objectSet(mapOff, vm.atoms.slotMapEntries, value.InternalRef(newVA))
		newVA = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		mapVal = vm.pinVals[pv]
		key = vm.pinVals[pv+1]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			return mapVal, err
		}
		mapOff = mapVal.RefOffset()
		if vm.collIndex != nil {
			if curIdx := vm.collIndex[mapOff]; curIdx != nil {
				if curIdx == idx {
					curIdx.vaOff = newVA
					vm.putCollHot(mapOff, newVA, 2, curIdx)
					if err := vm.collIndexPutNew(mapOff, curIdx, newVA, n+2, keyHash, n, emptyBucket, firstTomb); err != nil {
						return mapVal, err
					}
					return mapVal, nil
				}
				vm.invalidateCollIndex(mapOff)
			}
		}
		vm.putCollHot(mapOff, newVA, 2, nil)
		return mapVal, nil
	}
	vm.arena.SetValueArrayLen(va, n+2)
	vm.arena.ValueArraySet(va, n, key)
	vm.arena.ValueArraySet(va, n+1, val)
	if idx != nil {
		if err := vm.collIndexPutNew(mapOff, idx, va, n+2, keyHash, n, emptyBucket, firstTomb); err != nil {
			return mapVal, err
		}
	}
	return mapVal, nil
}

func (vm *VM) initMapStdlib() error {
	mp := vm.getWellKnown(wkMapProto)
	uMP := vm.pinOff(&mp)
	defer uMP()
	if err := vm.setGetter(mp, "size", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "size")
		if err != nil {
			return value.Undefined(), err
		}
		sz, err := vm.mapSize(off)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Int32(sz), nil
	}); err != nil {
		return err
	}
	vm.collectionIDs.mapGet = int32(vm.nativeCount())
	if err := vm.setMethodLen(mp, "get", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "get")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		v, _, err := vm.mapGetEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		return v, nil
	}); err != nil {
		return err
	}
	vm.collectionIDs.mapSet = int32(vm.nativeCount())
	if err := vm.setMethodLen(mp, "set", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "set"); err != nil {
			return value.Undefined(), err
		}
		var key, val value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		if len(args) > 1 {
			val = args[1]
		}
		return vm.mapSetEntryVal(thisVal, key, val)
	}); err != nil {
		return err
	}
	vm.collectionIDs.mapHas = int32(vm.nativeCount())
	if err := vm.setMethodLen(mp, "has", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "has")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		_, ok, err := vm.mapGetEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}
	vm.collectionIDs.mapDelete = int32(vm.nativeCount())
	if err := vm.setMethodLen(mp, "delete", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "delete")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		deleted, err := vm.mapDeleteEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(deleted), nil
	}); err != nil {
		return err
	}
	_ = vm.setMethod(mp, "clear", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "clear")
		if err != nil {
			return value.Undefined(), err
		}
		vm.invalidateCollIndex(off)
		if ev, ok := vm.arena.ObjectGet(off, vm.atoms.slotMapEntries); ok && vm.isValueArrayRef(ev) {
			vm.arena.SetValueArrayLen(ev.RefOffset(), 0)
		}
		return value.Undefined(), nil
	})
	_ = vm.setMethod(mp, "keys", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "keys"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindMapKeys, thisVal, 0, value.Undefined())
	})
	_ = vm.setMethod(mp, "values", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "values"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindMapValues, thisVal, 0, value.Undefined())
	})
	_ = vm.setMethod(mp, "entries", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "entries"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindMapEntries, thisVal, 0, value.Undefined())
	})
	vm.mapIterNativeID = int32(vm.nativeCount() - 1)
	_ = vm.setMethodLen(mp, "getOrInsert", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "getOrInsert")
		if err != nil {
			return value.Undefined(), err
		}
		var key, val value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		if len(args) > 1 {
			val = args[1]
		}
		key = vm.normalizeSetKey(key)
		existing, ok, err := vm.mapGetEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		if ok {
			return existing, nil
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		uK := vm.pinVal(&key)
		defer uK()
		uV := vm.pinVal(&val)
		defer uV()
		if err := vm.mapSetEntry(&thisVal, key, val); err != nil {
			return value.Undefined(), err
		}
		return val, nil
	})
	_ = vm.setMethodLen(mp, "getOrInsertComputed", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "getOrInsertComputed")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) < 2 || !vm.isCallable(args[1]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Map.prototype.getOrInsertComputed requires a callable callbackfn")
		}
		key := vm.normalizeSetKey(args[0])
		existing, ok, err := vm.mapGetEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		if ok {
			return existing, nil
		}
		cb := args[1]
		uT := vm.pinVal(&thisVal)
		defer uT()
		uK := vm.pinVal(&key)
		defer uK()
		uCb := vm.pinVal(&cb)
		defer uCb()
		val, err := vm.callValue(cb, value.Undefined(), []value.Value{key})
		if err != nil {
			return value.Undefined(), err
		}
		uV := vm.pinVal(&val)
		defer uV()
		if err := vm.mapSetEntry(&thisVal, key, val); err != nil {
			return value.Undefined(), err
		}
		return val, nil
	})
	_ = vm.setMethodLen(mp, "forEach", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "forEach"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Map.prototype.forEach requires a callback")
		}
		cb := args[0]
		cbThis := value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		for idx := uint32(0); ; idx += 2 {
			if (idx & 63) == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
			}
			ev, ok := vm.objectGetName(thisVal.RefOffset(), slotMapEntries)
			if !ok || !vm.isValueArrayRef(ev) {
				break
			}
			va := ev.RefOffset()
			if idx >= vm.arena.ValueArrayLen(va) {
				break
			}
			k := vm.arena.ValueArrayGet(va, idx)
			if k.IsHole() {
				continue
			}
			v := vm.arena.ValueArrayGet(va, idx+1)
			if _, err := vm.callValue(cb, cbThis, []value.Value{v, k, thisVal}); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Undefined(), nil
	})

	ctorOff, err := vm.registerNativeCtor("Map", 0, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor Map requires 'new'")
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkMapProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(objOff, objFlagMap)
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.ObjectRef(objOff), nil
		}
		mapVal := value.ObjectRef(objOff)
		uM := vm.pinVal(&mapVal)
		defer uM()
		if true {
			adder, err := vm.getProp(mapVal, "set")
			if err != nil {
				return value.Undefined(), err
			}
			if !vm.isCallable(adder) {
				return value.Undefined(), vm.throwNewError("TypeError", "Map.prototype.set is not a function")
			}
			uAdder := vm.pinVal(&adder)
			defer uAdder()
			it, err := vm.createIterator(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&it)
			defer uIt()
			closeOnErr := func(origErr error) (value.Value, error) {
				if isFatalVMError(origErr) {
					return value.Undefined(), origErr
				}
				var sig jsThrowSignal
				if errors.As(origErr, &sig) {
					v := sig.val
					uSig := vm.pinVal(&v)
					vm.iterCloseBestEffort(it)
					uSig()
					return value.Undefined(), jsThrowSignal{val: v}
				}
				vm.iterCloseBestEffort(it)
				return value.Undefined(), origErr
			}
			for {
				entry, done, err := vm.iterNext(it)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				if !entry.IsObject() {
					return closeOnErr(vm.throwNewError("TypeError", "Iterator value is not an entry object"))
				}
				uE := vm.pinVal(&entry)
				k, err := vm.getElem(entry, value.Int32(0))
				if err != nil {
					uE()
					return closeOnErr(err)
				}
				uK := vm.pinVal(&k)
				v, err := vm.getElem(entry, value.Int32(1))
				if err != nil {
					uK()
					uE()
					return closeOnErr(err)
				}
				uV := vm.pinVal(&v)
				_, err = vm.callValue(adder, mapVal, []value.Value{k, v})
				uV()
				uK()
				uE()
				if err != nil {
					return closeOnErr(err)
				}
			}
		}
		return mapVal, nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkMapCtor, ctorOff)
	uC := vm.pinOff(&ctorOff)
	defer uC()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkMapProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkMapProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "groupBy", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Map.groupBy called on null or undefined")
		}
		if len(args) < 2 || !vm.isCallable(args[1]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Map.groupBy requires a callback function")
		}
		cb := args[1]
		uCb := vm.pinVal(&cb)
		defer uCb()
		it, err := vm.createIterator(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&it)
		defer uIt()
		mapOff, err := vm.allocObject(vm.getWellKnown(wkMapProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(mapOff, objFlagMap)
		mapVal := value.ObjectRef(mapOff)
		uMap := vm.pinVal(&mapVal)
		defer uMap()

		var idx int32
		for {
			item, done, err := vm.iterNext(it)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			uItem := vm.pinVal(&item)
			key, err := vm.callValue(cb, value.Undefined(), []value.Value{item, value.Int32(idx)})
			if err != nil {
				uItem()
				return value.Undefined(), err
			}
			if key.IsNumber() && key.AsFloat64() == 0 {
				key = value.Int32(0) // normalize -0 to +0 per AddValueToKeyedGroup
			}
			uKey := vm.pinVal(&key)
			existing, ok, err := vm.mapGetEntry(mapVal.RefOffset(), key)
			if err != nil {
				uKey()
				uItem()
				return value.Undefined(), err
			}
			var groupArr uint32
			if ok && existing.IsObject() {
				groupArr = existing.RefOffset()
			} else {
				groupArr, err = vm.allocArray(4)
				if err != nil {
					uKey()
					uItem()
					return value.Undefined(), err
				}
				uGA := vm.pinOff(&groupArr)
				if err := vm.mapSetEntry(&mapVal, key, value.ObjectRef(groupArr)); err != nil {
					uGA()
					uKey()
					uItem()
					return value.Undefined(), err
				}
				uGA()
			}
			_, err = vm.arrayPush(groupArr, item)
			uKey()
			uItem()
			if err != nil {
				return value.Undefined(), err
			}
			idx++
		}
		return mapVal, nil
	}); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.internString("Map")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(vm.getWellKnown(wkMapProto), tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}
	return vm.defineGlobal("Map", value.ObjectRef(ctorOff))
}

// ---- Set ----

func (vm *VM) requireSet(v value.Value, method string) (uint32, error) {
	if !v.IsObject() || vm.arena.CellKindOf(v.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(v.RefOffset())&objFlagSet) == 0 {
		return arena.NullOffset, vm.throwNewError("TypeError", "Set.prototype."+method+" called on non-Set")
	}
	return v.RefOffset(), nil
}

func (vm *VM) setSize(setOff uint32) (int32, error) {
	ev, ok := vm.arena.ObjectGet(setOff, vm.atoms.slotSetEntries)
	if !ok || !vm.isValueArrayRef(ev) {
		return 0, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	if n == 0 {
		return 0, nil
	}
	if vm.collIndex != nil {
		if idx := vm.collIndex[setOff]; idx != nil && idx.vaOff == va && idx.stride == 1 {
			if err := vm.chargeFuel(uint64(n+63) / 64); err != nil {
				return 0, err
			}
			return idx.liveCount, nil
		}
	}
	var count int32
	for i := uint32(0); i < n; i++ {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return 0, err
			}
		}
		if !vm.arena.ValueArrayGet(va, i).IsHole() {
			count++
		}
	}
	return count, nil
}

func (vm *VM) normalizeSetKey(val value.Value) value.Value {
	if val.IsFloat() && val.AsFloat64() == 0 {
		return value.Int32(0)
	}
	return val
}

func (vm *VM) newEmptySet() (value.Value, error) {
	objOff, err := vm.allocObject(vm.getWellKnown(wkSetProto))
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagSet)
	return value.ObjectRef(objOff), nil
}

func (vm *VM) setHasValue(setOff uint32, val value.Value) (bool, error) {
	va, ok := vm.getCollSlotVA(setOff, vm.atoms.slotSetEntries)
	if !ok {
		return false, nil
	}
	return vm.setHasValueVA(setOff, va, val)
}

func (vm *VM) setHasValueVA(setOff, va uint32, val value.Value) (bool, error) {
	n := vm.arena.ValueArrayLen(va)
	lookupCost := vm.collectionLookupCost(n, val)
	if n == 0 {
		if err := vm.chargeFuel(lookupCost); err != nil {
			return false, err
		}
		return false, nil
	}
	if n >= collIndexMinEntries {
		idx := vm.lookupCollHot(setOff, va, 1)
		if idx != nil && vm.fuelUsed <= vm.fuelLimit && lookupCost < vm.fuelLimit-vm.fuelUsed && !vm.promiseOOM && !vm.interrupted.Load() {
			pos, _, _, _, found, err := vm.collIndexFind(setOff, &idx, va, val)
			if err != nil {
				return false, err
			}
			if idx != nil {
				var probeCost uint64
				if found {
					probeCost = 1 + uint64(pos)/64
				} else {
					probeCost = uint64(n+63) / 64
				}
				totalCost := lookupCost + probeCost
				if totalCost > vm.fuelLimit-vm.fuelUsed {
					return false, vm.chargeFuel(totalCost)
				}
				vm.fuelUsed += totalCost
				return found, nil
			}
			if err := vm.chargeFuel(lookupCost); err != nil {
				return false, err
			}
		} else {
			if err := vm.chargeFuel(lookupCost); err != nil {
				return false, err
			}
			if vm.fuelUsed == vm.fuelLimit {
				idx = nil
			} else if idx == nil {
				var err error
				idx, err = vm.getOrBuildCollIndex(setOff, va, n, 1)
				if err != nil {
					return false, err
				}
			}
			if idx != nil {
				pos, _, _, _, found, err := vm.collIndexFind(setOff, &idx, va, val)
				if err != nil {
					return false, err
				}
				if idx != nil {
					if found {
						if err := vm.chargeFuel(1 + uint64(pos)/64); err != nil {
							return false, err
						}
						return true, nil
					}
					if err := vm.chargeFuel(uint64(n+63) / 64); err != nil {
						return false, err
					}
					return false, nil
				}
			}
		}
	} else {
		if err := vm.chargeFuel(lookupCost); err != nil {
			return false, err
		}
	}
	for i := uint32(0); i < n; i++ {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return false, err
			}
		}
		existing := vm.arena.ValueArrayGet(va, i)
		if !existing.IsHole() && vm.sameValueZero(existing, val) {
			return true, nil
		}
	}
	return false, nil
}

func (vm *VM) setRemoveValue(setOff uint32, val value.Value) (bool, error) {
	ev, ok := vm.arena.ObjectGet(setOff, vm.atoms.slotSetEntries)
	if !ok || !vm.isValueArrayRef(ev) {
		return false, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	if err := vm.chargeCollectionLookup(n, val); err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	if n >= collIndexMinEntries {
		idx, err := vm.getOrBuildCollIndex(setOff, va, n, 1)
		if err != nil {
			return false, err
		}
		if idx != nil {
			pos, b, _, _, found, err := vm.collIndexFind(setOff, &idx, va, val)
			if err != nil {
				return false, err
			}
			if idx != nil {
				if found {
					if err := vm.chargeFuel(1 + uint64(pos)/64); err != nil {
						return false, err
					}
					vm.arena.ValueArraySet(va, pos, value.Hole())
					idx.buckets[b] = collBucketTombstone
					idx.liveCount--
					return true, nil
				}
				if err := vm.chargeFuel(uint64(n+63) / 64); err != nil {
					return false, err
				}
				return false, nil
			}
		}
	}
	for i := uint32(0); i < n; i++ {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return false, err
			}
		}
		existing := vm.arena.ValueArrayGet(va, i)
		if !existing.IsHole() && vm.sameValueZero(existing, val) {
			vm.arena.ValueArraySet(va, i, value.Hole())
			return true, nil
		}
	}
	return false, nil
}

func (vm *VM) copySetEntriesTo(srcOff uint32, dst *value.Value) error {
	uSrc := vm.pinOff(&srcOff)
	defer uSrc()
	ev, ok := vm.objectGetName(srcOff, slotSetEntries)
	if !ok || !vm.isValueArrayRef(ev) {
		return nil
	}
	n := vm.arena.ValueArrayLen(ev.RefOffset())
	for i := uint32(0); i < n; i++ {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return err
			}
		}
		ev, ok = vm.objectGetName(srcOff, slotSetEntries)
		if !ok || !vm.isValueArrayRef(ev) || i >= vm.arena.ValueArrayLen(ev.RefOffset()) {
			break
		}
		v := vm.arena.ValueArrayGet(ev.RefOffset(), i)
		if v.IsHole() {
			continue
		}
		if err := vm.setAddEntry(dst, v); err != nil {
			return err
		}
	}
	return nil
}

type setRecord struct {
	obj  value.Value
	size float64
	has  value.Value
	keys value.Value
}

func (vm *VM) getSetRecord(obj value.Value) (setRecord, error) {
	if !obj.IsObject() {
		return setRecord{}, vm.throwNewError("TypeError", "Set operation argument must be an object")
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	rawSize, err := vm.getProp(obj, "size")
	if err != nil {
		return setRecord{}, err
	}
	numSize, err := vm.toNumberVal(rawSize)
	if err != nil {
		return setRecord{}, err
	}
	if math.IsNaN(numSize) {
		return setRecord{}, vm.throwNewError("TypeError", "Set-like size is NaN")
	}
	intSize := numSize
	if !math.IsInf(numSize, 0) {
		if numSize == 0 {
			intSize = 0
		} else {
			intSize = math.Trunc(numSize)
		}
	}
	if intSize < 0 {
		return setRecord{}, vm.throwNewError("RangeError", "Set-like size must be non-negative")
	}
	hasFn, err := vm.getProp(obj, "has")
	if err != nil {
		return setRecord{}, err
	}
	if !vm.isCallable(hasFn) {
		return setRecord{}, vm.throwNewError("TypeError", "Set-like object must have a callable 'has' method")
	}
	uHas := vm.pinVal(&hasFn)
	defer uHas()
	keysFn, err := vm.getProp(obj, "keys")
	if err != nil {
		return setRecord{}, err
	}
	if !vm.isCallable(keysFn) {
		return setRecord{}, vm.throwNewError("TypeError", "Set-like object must have a callable 'keys' method")
	}
	return setRecord{obj: obj, size: intSize, has: hasFn, keys: keysFn}, nil
}

func (vm *VM) getSetIteratorFromMethod(obj, method value.Value) (value.Value, value.Value, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	uMethod := vm.pinVal(&method)
	defer uMethod()
	iterVal, err := vm.callValue(method, obj, nil)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	if !iterVal.IsObject() {
		return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Iterator is not an object")
	}
	uIter := vm.pinVal(&iterVal)
	defer uIter()
	nextFn, err := vm.getProp(iterVal, "next")
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	return iterVal, nextFn, nil
}

func (vm *VM) iteratorCloseNormal(iterVal value.Value) error {
	if !iterVal.IsObject() {
		return nil
	}
	uIt := vm.pinVal(&iterVal)
	defer uIt()
	retFn, err := vm.getProp(iterVal, "return")
	if err != nil {
		return err
	}
	if retFn.IsUndefined() || retFn.IsNull() {
		return nil
	}
	if !vm.isCallable(retFn) {
		return vm.throwNewError("TypeError", "Iterator .return is not a function")
	}
	res, err := vm.callValue(retFn, iterVal, nil)
	if err != nil {
		return err
	}
	if !res.IsObject() {
		return vm.throwNewError("TypeError", "Iterator .return() did not return an object")
	}
	return nil
}

func (vm *VM) setAddEntry(setVal *value.Value, val value.Value) error {
	updated, err := vm.setAddEntryVal(*setVal, val)
	*setVal = updated
	return err
}

func (vm *VM) setAddEntryVal(setVal, val value.Value) (value.Value, error) {
	va, ok := vm.getCollSlotVA(setVal.RefOffset(), vm.atoms.slotSetEntries)
	if !ok {
		return vm.setAddEntryValVA(setVal, arena.NullOffset, val)
	}
	return vm.setAddEntryValVA(setVal, va, val)
}

func (vm *VM) setAddEntryValVA(setVal value.Value, va uint32, val value.Value) (value.Value, error) {
	val = vm.normalizeSetKey(val)
	setOff := setVal.RefOffset()
	if va == arena.NullOffset {
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, setVal, val)
		newVA, err := vm.allocValueArrayCap(1, 8)
		setVal = vm.pinVals[pv]
		val = vm.pinVals[pv+1]
		if err != nil {
			vm.pinVals = vm.pinVals[:pv]
			return setVal, err
		}
		vm.arena.ValueArraySet(newVA, 0, val)
		err = vm.objectSet(setVal.RefOffset(), vm.atoms.slotSetEntries, value.InternalRef(newVA))
		setVal = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		return setVal, err
	}
	n := vm.arena.ValueArrayLen(va)
	lookupCost := vm.collectionLookupCost(n, val)

	var idx *collHashIdx
	var emptyBucket uint32
	var firstTomb int32 = -1
	var valHash uint32
	if n >= collIndexMinEntries {
		idx = vm.lookupCollHot(setOff, va, 1)
		if idx != nil && vm.fuelUsed <= vm.fuelLimit && lookupCost < vm.fuelLimit-vm.fuelUsed && !vm.promiseOOM && !vm.interrupted.Load() {
			pos, b, ft, vh, found, err := vm.collIndexFind(setOff, &idx, va, val)
			if err != nil {
				return setVal, err
			}
			if idx != nil {
				var probeCost uint64
				if found {
					probeCost = 1 + uint64(pos)/64
				} else {
					probeCost = uint64(n+63) / 64
				}
				totalCost := lookupCost + probeCost
				if totalCost > vm.fuelLimit-vm.fuelUsed {
					return setVal, vm.chargeFuel(totalCost)
				}
				vm.fuelUsed += totalCost
				if found {
					return setVal, nil
				}
				emptyBucket = b
				firstTomb = ft
				valHash = vh
			} else {
				if err := vm.chargeFuel(lookupCost); err != nil {
					return setVal, err
				}
			}
		} else {
			if err := vm.chargeFuel(lookupCost); err != nil {
				return setVal, err
			}
			if vm.fuelUsed == vm.fuelLimit {
				idx = nil
			} else if idx == nil {
				var err error
				idx, err = vm.getOrBuildCollIndex(setOff, va, n, 1)
				if err != nil {
					return setVal, err
				}
			}
			if idx != nil {
				pos, b, ft, vh, found, err := vm.collIndexFind(setOff, &idx, va, val)
				if err != nil {
					return setVal, err
				}
				if idx != nil {
					if found {
						if err := vm.chargeFuel(1 + uint64(pos)/64); err != nil {
							return setVal, err
						}
						return setVal, nil
					}
					if err := vm.chargeFuel(uint64(n+63) / 64); err != nil {
						return setVal, err
					}
					emptyBucket = b
					firstTomb = ft
					valHash = vh
				}
			}
		}
	} else {
		if err := vm.chargeFuel(lookupCost); err != nil {
			return setVal, err
		}
	}
	if idx == nil {
		for i := uint32(0); i < n; i++ {
			if (i & 63) == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return setVal, err
				}
			}
			existing := vm.arena.ValueArrayGet(va, i)
			if !existing.IsHole() && vm.sameValueZero(existing, val) {
				return setVal, nil
			}
		}
	}

	capVal := vm.arena.ValueArrayCap(va)
	if n+1 > capVal {
		newCap := capVal * 2
		if newCap < 8 {
			newCap = 8
		}
		if err := vm.chargeFuel(1 + uint64(n)/64); err != nil {
			return setVal, err
		}
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, setVal, val)
		newVA, err := vm.allocValueArrayCap(n+1, newCap)
		setVal = vm.pinVals[pv]
		val = vm.pinVals[pv+1]
		if err != nil {
			vm.pinVals = vm.pinVals[:pv]
			return setVal, err
		}
		setOff = setVal.RefOffset()
		ev, _ := vm.arena.ObjectGet(setOff, vm.atoms.slotSetEntries)
		oldVA := ev.RefOffset()
		for i := uint32(0); i < n; i++ {
			vm.arena.ValueArraySet(newVA, i, vm.arena.ValueArrayGet(oldVA, i))
		}
		vm.arena.ValueArraySet(newVA, n, val)
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, newVA)
		err = vm.objectSet(setOff, vm.atoms.slotSetEntries, value.InternalRef(newVA))
		newVA = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		setVal = vm.pinVals[pv]
		val = vm.pinVals[pv+1]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			return setVal, err
		}
		setOff = setVal.RefOffset()
		if vm.collIndex != nil {
			if curIdx := vm.collIndex[setOff]; curIdx != nil {
				if curIdx == idx {
					curIdx.vaOff = newVA
					vm.putCollHot(setOff, newVA, 1, curIdx)
					if err := vm.collIndexPutNew(setOff, curIdx, newVA, n+1, valHash, n, emptyBucket, firstTomb); err != nil {
						return setVal, err
					}
					return setVal, nil
				}
				vm.invalidateCollIndex(setOff)
			}
		}
		vm.putCollHot(setOff, newVA, 1, nil)
		return setVal, nil
	}
	vm.arena.SetValueArrayLen(va, n+1)
	vm.arena.ValueArraySet(va, n, val)
	if idx != nil {
		if err := vm.collIndexPutNew(setOff, idx, va, n+1, valHash, n, emptyBucket, firstTomb); err != nil {
			return setVal, err
		}
	}
	return setVal, nil
}

func (vm *VM) forEachSetLive(thisSet *value.Value, fn func(v value.Value) (bool, error)) error {
	for idx := uint32(0); ; idx++ {
		if (idx & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return err
			}
		}
		ev, ok := vm.objectGetName(thisSet.RefOffset(), slotSetEntries)
		if !ok || !vm.isValueArrayRef(ev) {
			return nil
		}
		va := ev.RefOffset()
		if idx >= vm.arena.ValueArrayLen(va) {
			return nil
		}
		v := vm.arena.ValueArrayGet(va, idx)
		if v.IsHole() {
			continue
		}
		stop, err := fn(v)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
}

func (vm *VM) initSetStdlib() error {
	sp := vm.getWellKnown(wkSetProto)
	uSP := vm.pinOff(&sp)
	defer uSP()
	if err := vm.setGetter(sp, "size", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireSet(thisVal, "size")
		if err != nil {
			return value.Undefined(), err
		}
		sz, err := vm.setSize(off)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Int32(sz), nil
	}); err != nil {
		return err
	}
	vm.collectionIDs.setAdd = int32(vm.nativeCount())
	if err := vm.setMethodLen(sp, "add", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "add"); err != nil {
			return value.Undefined(), err
		}
		var val value.Value = value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		return vm.setAddEntryVal(thisVal, val)
	}); err != nil {
		return err
	}
	vm.collectionIDs.setHas = int32(vm.nativeCount())
	if err := vm.setMethodLen(sp, "has", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireSet(thisVal, "has")
		if err != nil {
			return value.Undefined(), err
		}
		var val value.Value = value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		has, err := vm.setHasValue(off, val)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(has), nil
	}); err != nil {
		return err
	}
	vm.collectionIDs.setDelete = int32(vm.nativeCount())
	if err := vm.setMethodLen(sp, "delete", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireSet(thisVal, "delete")
		if err != nil {
			return value.Undefined(), err
		}
		var val value.Value = value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		removed, err := vm.setRemoveValue(off, val)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(removed), nil
	}); err != nil {
		return err
	}
	vm.collectionIDs.ready = true
	_ = vm.setMethod(sp, "clear", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireSet(thisVal, "clear")
		if err != nil {
			return value.Undefined(), err
		}
		vm.invalidateCollIndex(off)
		if ev, ok := vm.arena.ObjectGet(off, vm.atoms.slotSetEntries); ok && vm.isValueArrayRef(ev) {
			vm.arena.SetValueArrayLen(ev.RefOffset(), 0)
		}
		return value.Undefined(), nil
	})
	_ = vm.setMethod(sp, "values", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "values"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindSetValues, thisVal, 0, value.Undefined())
	})
	vm.setIterNativeID = int32(vm.nativeCount() - 1)
	if valsFn, ok := vm.objectGetName(sp, "values"); ok {
		keysAtom, err := vm.internString("keys")
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(sp, keysAtom, valsFn, arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}
	_ = vm.setMethod(sp, "entries", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "entries"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindSetEntries, thisVal, 0, value.Undefined())
	})
	_ = vm.setMethodLen(sp, "forEach", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "forEach"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Set.prototype.forEach requires a callback")
		}
		cb := args[0]
		cbThis := value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		for idx := uint32(0); ; idx++ {
			ev, ok := vm.objectGetName(thisVal.RefOffset(), slotSetEntries)
			if !ok || !vm.isValueArrayRef(ev) {
				break
			}
			va := ev.RefOffset()
			if idx >= vm.arena.ValueArrayLen(va) {
				break
			}
			if idx&31 == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
			}
			v := vm.arena.ValueArrayGet(va, idx)
			if v.IsHole() {
				continue
			}
			if _, err := vm.callValue(cb, cbThis, []value.Value{v, v, thisVal}); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Undefined(), nil
	})

	getArg0 := func(args []value.Value) value.Value {
		if len(args) > 0 {
			return args[0]
		}
		return value.Undefined()
	}

	_ = vm.setMethodLen(sp, "union", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "union"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&keysIter)
		defer uIt()
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		resSet, err := vm.newEmptySet()
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resSet)
		defer uRes()
		if err := vm.copySetEntriesTo(thisVal.RefOffset(), &resSet); err != nil {
			return value.Undefined(), err
		}
		for {
			nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			if err := vm.setAddEntry(&resSet, nextVal); err != nil {
				return value.Undefined(), err
			}
		}
		return resSet, nil
	})

	_ = vm.setMethodLen(sp, "intersection", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "intersection"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecHas := vm.pinVal(&rec.has)
		defer uRecHas()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		resSet, err := vm.newEmptySet()
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resSet)
		defer uRes()
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
		if thisSize <= rec.size {
			if err := vm.forEachSetLive(&thisVal, func(e value.Value) (bool, error) {
				uE := vm.pinVal(&e)
				inOther, err := vm.callValue(rec.has, rec.obj, []value.Value{e})
				uE()
				if err != nil {
					return false, err
				}
				if vm.isTruthy(inOther) {
					if err := vm.setAddEntry(&resSet, e); err != nil {
						return false, err
					}
				}
				return false, nil
			}); err != nil {
				return value.Undefined(), err
			}
		} else {
			keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&keysIter)
			defer uIt()
			uNext := vm.pinVal(&nextFn)
			defer uNext()
			for {
				nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				nextVal = vm.normalizeSetKey(nextVal)
				has, err := vm.setHasValue(thisVal.RefOffset(), nextVal)
				if err != nil {
					return value.Undefined(), err
				}
				if has {
					if err := vm.setAddEntry(&resSet, nextVal); err != nil {
						return value.Undefined(), err
					}
				}
			}
		}
		return resSet, nil
	})

	_ = vm.setMethodLen(sp, "difference", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "difference"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecHas := vm.pinVal(&rec.has)
		defer uRecHas()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		resSet, err := vm.newEmptySet()
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resSet)
		defer uRes()
		if err := vm.copySetEntriesTo(thisVal.RefOffset(), &resSet); err != nil {
			return value.Undefined(), err
		}
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
		if thisSize <= rec.size {
			if err := vm.forEachSetLive(&resSet, func(e value.Value) (bool, error) {
				uE := vm.pinVal(&e)
				inOther, err := vm.callValue(rec.has, rec.obj, []value.Value{e})
				uE()
				if err != nil {
					return false, err
				}
				if vm.isTruthy(inOther) {
					if _, err := vm.setRemoveValue(resSet.RefOffset(), e); err != nil {
						return false, err
					}
				}
				return false, nil
			}); err != nil {
				return value.Undefined(), err
			}
		} else {
			keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&keysIter)
			defer uIt()
			uNext := vm.pinVal(&nextFn)
			defer uNext()
			for {
				nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				if _, err := vm.setRemoveValue(resSet.RefOffset(), vm.normalizeSetKey(nextVal)); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return resSet, nil
	})

	_ = vm.setMethodLen(sp, "symmetricDifference", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "symmetricDifference"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&keysIter)
		defer uIt()
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		resSet, err := vm.newEmptySet()
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resSet)
		defer uRes()
		if err := vm.copySetEntriesTo(thisVal.RefOffset(), &resSet); err != nil {
			return value.Undefined(), err
		}
		for {
			nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			nextVal = vm.normalizeSetKey(nextVal)
			inResult, err := vm.setHasValue(resSet.RefOffset(), nextVal)
			if err != nil {
				return value.Undefined(), err
			}
			inThis, err := vm.setHasValue(thisVal.RefOffset(), nextVal)
			if err != nil {
				return value.Undefined(), err
			}
			if inThis {
				if inResult {
					if _, err := vm.setRemoveValue(resSet.RefOffset(), nextVal); err != nil {
						return value.Undefined(), err
					}
				}
			} else if !inResult {
				if err := vm.setAddEntry(&resSet, nextVal); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return resSet, nil
	})

	_ = vm.setMethodLen(sp, "isSubsetOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "isSubsetOf"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecHas := vm.pinVal(&rec.has)
		defer uRecHas()
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
		if thisSize > rec.size {
			return value.Bool(false), nil
		}
		isSub := true
		if err := vm.forEachSetLive(&thisVal, func(e value.Value) (bool, error) {
			inOther, err := vm.callValue(rec.has, rec.obj, []value.Value{e})
			if err != nil {
				return false, err
			}
			if !vm.isTruthy(inOther) {
				isSub = false
				return true, nil
			}
			return false, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return value.Bool(isSub), nil
	})

	_ = vm.setMethodLen(sp, "isSupersetOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "isSupersetOf"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
		if thisSize < rec.size {
			return value.Bool(false), nil
		}
		keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&keysIter)
		defer uIt()
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		for {
			nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			has, err := vm.setHasValue(thisVal.RefOffset(), vm.normalizeSetKey(nextVal))
			if err != nil {
				return value.Undefined(), err
			}
			if !has {
				if closeErr := vm.iteratorCloseNormal(keysIter); closeErr != nil {
					return value.Undefined(), closeErr
				}
				return value.Bool(false), nil
			}
		}
		return value.Bool(true), nil
	})

	_ = vm.setMethodLen(sp, "isDisjointFrom", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "isDisjointFrom"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecHas := vm.pinVal(&rec.has)
		defer uRecHas()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
		if thisSize <= rec.size {
			disjoint := true
			if err := vm.forEachSetLive(&thisVal, func(e value.Value) (bool, error) {
				inOther, err := vm.callValue(rec.has, rec.obj, []value.Value{e})
				if err != nil {
					return false, err
				}
				if vm.isTruthy(inOther) {
					disjoint = false
					return true, nil
				}
				return false, nil
			}); err != nil {
				return value.Undefined(), err
			}
			return value.Bool(disjoint), nil
		}
		keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&keysIter)
		defer uIt()
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		for {
			nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			has, err := vm.setHasValue(thisVal.RefOffset(), vm.normalizeSetKey(nextVal))
			if err != nil {
				return value.Undefined(), err
			}
			if has {
				if closeErr := vm.iteratorCloseNormal(keysIter); closeErr != nil {
					return value.Undefined(), closeErr
				}
				return value.Bool(false), nil
			}
		}
		return value.Bool(true), nil
	})

	ctorOff, err := vm.registerNativeCtor("Set", 0, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor Set requires 'new'")
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkSetProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(objOff, objFlagSet)
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.ObjectRef(objOff), nil
		}
		setVal := value.ObjectRef(objOff)
		uS := vm.pinVal(&setVal)
		defer uS()
		if true {
			adder, err := vm.getProp(setVal, "add")
			if err != nil {
				return value.Undefined(), err
			}
			if !vm.isCallable(adder) {
				return value.Undefined(), vm.throwNewError("TypeError", "Set.prototype.add is not a function")
			}
			uAdder := vm.pinVal(&adder)
			defer uAdder()
			it, err := vm.createIterator(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&it)
			defer uIt()
			closeOnErr := func(origErr error) (value.Value, error) {
				if isFatalVMError(origErr) {
					return value.Undefined(), origErr
				}
				var sig jsThrowSignal
				if errors.As(origErr, &sig) {
					v := sig.val
					uSig := vm.pinVal(&v)
					vm.iterCloseBestEffort(it)
					uSig()
					return value.Undefined(), jsThrowSignal{val: v}
				}
				vm.iterCloseBestEffort(it)
				return value.Undefined(), origErr
			}
			for {
				el, done, err := vm.iterNext(it)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				uEl := vm.pinVal(&el)
				_, err = vm.callValue(adder, setVal, []value.Value{el})
				uEl()
				if err != nil {
					return closeOnErr(err)
				}
			}
		}
		return setVal, nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkSetCtor, ctorOff)
	uC := vm.pinOff(&ctorOff)
	defer uC()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkSetProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkSetProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.internString("Set")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(vm.getWellKnown(wkSetProto), tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}
	return vm.defineGlobal("Set", value.ObjectRef(ctorOff))
}

// ---- RegExp (Pure-Go jsregexp, bounded cache, fuel-metered) ----

func unsafeBytesString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

func (vm *VM) acquireRegExpScratch() (*jsregexp.MatchScratch, int) {
	rs := vm.reScratch
	if rs == nil {
		rs = &vmRegExpScratch{chargeFuel: vm.chargeFuel}
		vm.reScratch = rs
	}
	if !rs.inUse[0] {
		rs.inUse[0] = true
		return &rs.scratch[0], 0
	}
	if !rs.inUse[1] {
		rs.inUse[1] = true
		return &rs.scratch[1], 1
	}
	return &jsregexp.MatchScratch{}, -1
}

func (vm *VM) releaseRegExpScratchWithCache(idx int, relCache bool) {
	rs := vm.reScratch
	if rs != nil {
		if relCache {
			rs.u16CacheInUse = false
		}
		if idx >= 0 && idx < len(rs.scratch) {
			rs.scratch[idx].Reset()
			rs.inUse[idx] = false
		}
	}
}

// decodeRegExpUTF16 decodes inputSlice (sourced from arena string strOff when
// hasStrOff is true) into UTF-16 code units, serving from the 1-slot
// epoch-keyed cache on vm.reScratch when eligible and non-reentrant.
// Callers MUST NOT mutate the returned slice and must pass releaseCache to
// releaseRegExpScratchWithCache.
func (vm *VM) decodeRegExpUTF16(strOff uint32, hasStrOff bool, inputSlice string, sc *jsregexp.MatchScratch) (u16 []uint16, releaseCache bool) {
	rs := vm.reScratch
	if hasStrOff && rs != nil && len(inputSlice) <= maxRegExpU16CacheLen {
		byteLen := uint32(len(inputSlice))
		if rs.u16CacheEpoch == vm.gcEpoch && rs.u16CacheOff == strOff && rs.u16CacheLen == byteLen {
			if !rs.u16CacheInUse {
				rs.u16CacheInUse = true
				return rs.u16CacheBuf, true
			}
			return rs.u16CacheBuf, false
		}
		if !rs.u16CacheInUse {
			buf, _ := jsregexp.DecodeWTF8ToUTF16Into(inputSlice, rs.u16CacheBuf[:0])
			rs.u16CacheBuf = buf
			rs.u16CacheOff = strOff
			rs.u16CacheLen = byteLen
			rs.u16CacheEpoch = vm.gcEpoch
			rs.u16CacheInUse = true
			return buf, true
		}
	}
	buf, _ := jsregexp.DecodeWTF8ToUTF16Into(inputSlice, sc.U16[:0])
	sc.U16 = buf
	return buf, false
}

func (vm *VM) findHotAtom(atomPtr, epochPtr *uint32, name string) (uint32, bool) {
	if vm.hot != nil && *epochPtr == vm.gcEpoch && *atomPtr != arena.NullOffset {
		return *atomPtr, true
	}
	atom, ok := vm.arena.FindInternedString(name)
	if ok && vm.hot != nil {
		*atomPtr = atom
		*epochPtr = vm.gcEpoch
	}
	return atom, ok
}

func (vm *VM) internHotAtom(atomPtr, epochPtr *uint32, name string) (uint32, error) {
	if vm.hot != nil && *epochPtr == vm.gcEpoch && *atomPtr != arena.NullOffset {
		return *atomPtr, nil
	}
	if atom, ok := vm.arena.FindInternedString(name); ok {
		if vm.hot != nil {
			*atomPtr = atom
			*epochPtr = vm.gcEpoch
		}
		return atom, nil
	}
	atom, err := vm.internString(name)
	if err != nil {
		return arena.NullOffset, err
	}
	if vm.hot != nil {
		*atomPtr = atom
		*epochPtr = vm.gcEpoch
	}
	return atom, nil
}

func (vm *VM) isNativeWithID(objOff uint32, wantID int32) bool {
	if wantID < 0 || objOff == arena.NullOffset || vm.arena.CellKindOf(objOff) != arena.KindObject || (vm.arena.CellFlagsOf(objOff)&objFlagNativeFn) == 0 {
		return false
	}
	nidVal, ok := vm.arena.ObjectGet(objOff, vm.atoms.slotNativeID)
	return ok && nidVal.IsInt32() && nidVal.AsInt32() == wantID
}

func (vm *VM) isAccessorGetterWithID(accOff uint32, wantID int32) bool {
	if wantID < 0 || accOff == arena.NullOffset || vm.arena.CellKindOf(accOff) != arena.KindAccessor {
		return false
	}
	getterOff, _ := vm.arena.AccessorHandles(accOff)
	return vm.isNativeWithID(getterOff, wantID)
}

func toLengthFromNumber(v value.Value) int64 {
	if v.IsInt32() {
		n := int64(v.AsInt32())
		if n <= 0 {
			return 0
		}
		return n
	}
	lf := v.AsFloat64()
	if math.IsNaN(lf) || lf <= 0 {
		return 0
	}
	if math.IsInf(lf, 1) || lf >= float64(maxSafeInt) {
		return maxSafeInt
	}
	return int64(math.Trunc(lf))
}

func (vm *VM) ensureRegExpProtoCache() (reProto uint32, execOK, flagsOK, replaceOK, matchOK bool) {
	hot := vm.hot
	if hot == nil {
		return arena.NullOffset, false, false, false, false
	}
	gcEpoch := vm.gcEpoch
	protoEpoch := vm.arena.PrototypeEpoch()
	if hot.reProtoGCEpoch == gcEpoch && hot.reProtoEpoch == protoEpoch && hot.methodProtoGC == gcEpoch {
		return hot.methodProtos[7], hot.reProtoExecOK, hot.reProtoFlagsOK, hot.reProtoReplaceOK, hot.reProtoMatchOK
	}
	return vm.fillRegExpProtoCache(gcEpoch)
}

func (vm *VM) regExpProtoHasNativeSymbol(rp uint32, wkSym uint32, nativeID int32) bool {
	if nativeID < 0 {
		return false
	}
	sym := vm.getWellKnown(wkSym)
	if sym == arena.NullOffset {
		return false
	}
	v, fl, ok := vm.arena.ObjectGetEntry(rp, sym)
	return ok && (fl&arena.PropFlagAccessor) == 0 && v.IsObject() && vm.isNativeWithID(v.RefOffset(), nativeID)
}

//go:noinline
func (vm *VM) fillRegExpProtoCache(gcEpoch uint32) (uint32, bool, bool, bool, bool) {
	hot := vm.hot
	if !vm.ensureMethodProtosWatched(gcEpoch) {
		return arena.NullOffset, false, false, false, false
	}
	rp := hot.methodProtos[7]
	execOK := false
	flagsOK := false
	replaceOK := false
	matchOK := false
	if rp != arena.NullOffset && vm.reExecNativeID >= 0 {
		if execAtom, ok := vm.findHotAtom(&hot.execAtom, &hot.execEpoch, "exec"); ok {
			if ev, ef, hasExec := vm.arena.ObjectGetEntry(rp, execAtom); hasExec && (ef&arena.PropFlagAccessor) == 0 && ev.IsObject() && vm.isNativeWithID(ev.RefOffset(), vm.reExecNativeID) {
				execOK = true
			}
		}
		if execOK && vm.reFlagsGetNativeID >= 0 {
			if fv, ff, hasFlags := vm.arena.ObjectGetEntry(rp, vm.atoms.flags); hasFlags && (ff&arena.PropFlagAccessor) != 0 && fv.IsInternal() && vm.isAccessorGetterWithID(fv.RefOffset(), vm.reFlagsGetNativeID) {
				hasIndicesAtom, ok0 := vm.findHotAtom(&hot.hasIndicesAtom, &hot.hasIndicesEpoch, "hasIndices")
				dotAllAtom, ok4 := vm.findHotAtom(&hot.dotAllAtom, &hot.dotAllEpoch, "dotAll")
				unicodeAtom, ok5 := vm.findHotAtom(&hot.unicodeAtom, &hot.unicodeEpoch, "unicode")
				unicodeSetsAtom, ok6 := vm.findHotAtom(&hot.unicodeSetsAtom, &hot.unicodeSetsEpoch, "unicodeSets")
				if ok0 && ok4 && ok5 && ok6 {
					flagAtoms := [8]uint32{
						hasIndicesAtom,
						vm.atoms.global,
						vm.atoms.ignoreCase,
						vm.atoms.multiline,
						dotAllAtom,
						unicodeAtom,
						unicodeSetsAtom,
						vm.atoms.sticky,
					}
					allOK := true
					for i, atom := range flagAtoms {
						gv, gf, ok := vm.arena.ObjectGetEntry(rp, atom)
						if !ok || (gf&arena.PropFlagAccessor) == 0 || !gv.IsInternal() || !vm.isAccessorGetterWithID(gv.RefOffset(), vm.reFlagGetNativeIDs[i]) {
							allOK = false
							break
						}
					}
					flagsOK = allOK
				}
			}
		}
		if flagsOK {
			replaceOK = vm.regExpProtoHasNativeSymbol(rp, wkSymReplace, vm.reSymReplaceNativeID)
			matchOK = vm.regExpProtoHasNativeSymbol(rp, wkSymMatch, vm.reSymMatchNativeID)
		}
	}
	hot.reProtoExecOK = execOK
	hot.reProtoFlagsOK = flagsOK
	hot.reProtoReplaceOK = replaceOK
	hot.reProtoMatchOK = matchOK
	hot.reProtoGCEpoch = gcEpoch
	hot.reProtoEpoch = vm.arena.PrototypeEpoch()
	return rp, execOK, flagsOK, replaceOK, matchOK
}

// lookupRegExpHot returns the cached reProgHotEntry for reOff if present in the
// current GC epoch (and non-nil prog).
func (vm *VM) lookupRegExpHot(reOff uint32) *reProgHotEntry {
	rs := vm.reScratch
	if rs == nil {
		return nil
	}
	gcEpoch := vm.gcEpoch
	for i := range rs.reProgHot {
		e := &rs.reProgHot[i]
		if e.reOff == reOff && e.gcEpoch == gcEpoch && e.prog != nil {
			return e
		}
	}
	return nil
}

func (vm *VM) storeRegExpHot(reOff, liSlot uint32, patFuel uint32, prog *jsregexp.Program) {
	rs := vm.reScratch
	if rs == nil {
		rs = &vmRegExpScratch{chargeFuel: vm.chargeFuel}
		vm.reScratch = rs
	}
	idx := rs.reProgHotNext & 7
	rs.reProgHotNext++
	rs.reProgHot[idx] = reProgHotEntry{
		prog:    prog,
		reOff:   reOff,
		gcEpoch: vm.gcEpoch,
		liSlot:  liSlot,
		patFuel: patFuel,
	}
}

func (vm *VM) evictRegExpHotProg(prog *jsregexp.Program) {
	if prog == nil || vm.reScratch == nil {
		return
	}
	for i := range vm.reScratch.reProgHot {
		if vm.reScratch.reProgHot[i].prog == prog {
			vm.reScratch.reProgHot[i] = reProgHotEntry{}
		}
	}
}

// hasRegExpStandard3Props reports whether reOff has only the 3 canonical own
// properties (slotRegexSource, slotRegexFlags, lastIndex) so no user method
// (test, exec, flags, [Symbol.replace], etc.) can be shadowed on the instance.
func (vm *VM) hasRegExpStandard3Props(reOff uint32) bool {
	if vm.arena.ObjectCount(reOff) != 3 {
		return false
	}
	if e := vm.lookupRegExpHot(reOff); e != nil && e.liSlot != math.MaxUint32 {
		if _, ok := vm.arena.ObjectGetOwnSlot(reOff, e.liSlot, vm.atoms.lastIndex); ok {
			return true
		}
	}
	return vm.arena.ObjectHas(reOff, vm.atoms.lastIndex) &&
		vm.arena.ObjectHas(reOff, vm.atoms.slotRegexSource) &&
		vm.arena.ObjectHas(reOff, vm.atoms.slotRegexFlags)
}

func (vm *VM) isUnmodifiedRegExp(reOff uint32, checkFlags bool) (value.Value, bool) {
	if reOff == arena.NullOffset || vm.arena.CellKindOf(reOff) != arena.KindObject || (vm.arena.CellFlagsOf(reOff)&objFlagRegExp) == 0 {
		return value.Undefined(), false
	}
	rp, execOK, flagsOK, _, _ := vm.ensureRegExpProtoCache()
	if !execOK || (checkFlags && !flagsOK) || vm.arena.ObjectProto(reOff) != rp {
		return value.Undefined(), false
	}
	// Ultra-fast path: cached standard 3-prop RegExp with writable numeric lastIndex.
	if vm.arena.ObjectCount(reOff) == 3 {
		if e := vm.lookupRegExpHot(reOff); e != nil && e.liSlot != math.MaxUint32 {
			if liVal, ok := vm.arena.ObjectGetOwnSlotWritable(reOff, e.liSlot, vm.atoms.lastIndex); ok && (liVal.IsInt32() || liVal.IsFloat()) {
				return liVal, true
			}
		}
	}
	liVal, liFlags, hasLI := vm.arena.ObjectGetEntry(reOff, vm.atoms.lastIndex)
	if !hasLI || (liFlags&(arena.PropFlagWritable|arena.PropFlagAccessor)) != arena.PropFlagWritable || (!liVal.IsInt32() && !liVal.IsFloat()) {
		return value.Undefined(), false
	}
	// Check own properties on reOff.
	fastOwnClean := vm.arena.ObjectCount(reOff) == 3 &&
		vm.arena.ObjectHas(reOff, vm.atoms.slotRegexSource) &&
		vm.arena.ObjectHas(reOff, vm.atoms.slotRegexFlags)
	if fastOwnClean {
		return liVal, true
	}
	execAtom, hasExecAtom := vm.findHotAtom(&vm.hot.execAtom, &vm.hot.execEpoch, "exec")
	if !hasExecAtom || vm.arena.ObjectHas(reOff, execAtom) {
		return value.Undefined(), false
	}
	if !checkFlags {
		return liVal, true
	}
	if vm.arena.ObjectHas(reOff, vm.atoms.flags) {
		return value.Undefined(), false
	}
	hasIndicesAtom, ok0 := vm.findHotAtom(&vm.hot.hasIndicesAtom, &vm.hot.hasIndicesEpoch, "hasIndices")
	dotAllAtom, ok4 := vm.findHotAtom(&vm.hot.dotAllAtom, &vm.hot.dotAllEpoch, "dotAll")
	unicodeAtom, ok5 := vm.findHotAtom(&vm.hot.unicodeAtom, &vm.hot.unicodeEpoch, "unicode")
	unicodeSetsAtom, ok6 := vm.findHotAtom(&vm.hot.unicodeSetsAtom, &vm.hot.unicodeSetsEpoch, "unicodeSets")
	if !ok0 || !ok4 || !ok5 || !ok6 {
		return value.Undefined(), false
	}
	flagAtoms := [8]uint32{
		hasIndicesAtom,
		vm.atoms.global,
		vm.atoms.ignoreCase,
		vm.atoms.multiline,
		dotAllAtom,
		unicodeAtom,
		unicodeSetsAtom,
		vm.atoms.sticky,
	}
	for _, atom := range flagAtoms {
		if vm.arena.ObjectHas(reOff, atom) {
			return value.Undefined(), false
		}
	}
	return liVal, true
}

func (vm *VM) isUnmodifiedRegExpForStringReplace(reOff uint32) (value.Value, bool) {
	if reOff == arena.NullOffset || vm.arena.CellKindOf(reOff) != arena.KindObject || (vm.arena.CellFlagsOf(reOff)&objFlagRegExp) == 0 {
		return value.Undefined(), false
	}
	rp, _, _, replaceOK, _ := vm.ensureRegExpProtoCache()
	if !replaceOK || vm.arena.ObjectProto(reOff) != rp {
		return value.Undefined(), false
	}
	if vm.arena.ObjectCount(reOff) == 3 {
		if e := vm.lookupRegExpHot(reOff); e != nil && e.liSlot != math.MaxUint32 {
			if liVal, ok := vm.arena.ObjectGetOwnSlotWritable(reOff, e.liSlot, vm.atoms.lastIndex); ok && (liVal.IsInt32() || liVal.IsFloat()) {
				return liVal, true
			}
		}
	}
	liVal, ok := vm.isUnmodifiedRegExp(reOff, true)
	if !ok {
		return value.Undefined(), false
	}
	if vm.hasRegExpStandard3Props(reOff) {
		return liVal, true
	}
	symReplace := vm.getWellKnown(wkSymReplace)
	if symReplace == arena.NullOffset || vm.arena.ObjectHas(reOff, symReplace) {
		return value.Undefined(), false
	}
	return liVal, true
}

func (vm *VM) isUnmodifiedRegExpForStringMatch(reOff uint32) (value.Value, bool) {
	if reOff == arena.NullOffset || vm.arena.CellKindOf(reOff) != arena.KindObject || (vm.arena.CellFlagsOf(reOff)&objFlagRegExp) == 0 {
		return value.Undefined(), false
	}
	rp, _, _, _, matchOK := vm.ensureRegExpProtoCache()
	if !matchOK || vm.arena.ObjectProto(reOff) != rp {
		return value.Undefined(), false
	}
	if vm.arena.ObjectCount(reOff) == 3 {
		if e := vm.lookupRegExpHot(reOff); e != nil && e.liSlot != math.MaxUint32 {
			if liVal, ok := vm.arena.ObjectGetOwnSlotWritable(reOff, e.liSlot, vm.atoms.lastIndex); ok && (liVal.IsInt32() || liVal.IsFloat()) {
				return liVal, true
			}
		}
	}
	liVal, ok := vm.isUnmodifiedRegExp(reOff, true)
	if !ok {
		return value.Undefined(), false
	}
	if vm.hasRegExpStandard3Props(reOff) {
		return liVal, true
	}
	symMatch := vm.getWellKnown(wkSymMatch)
	if symMatch == arena.NullOffset || vm.arena.ObjectHas(reOff, symMatch) {
		return value.Undefined(), false
	}
	return liVal, true
}

func (vm *VM) regExpSymbolMatchUnmodified(thisVal, sVal, _ value.Value) (value.Value, error) {
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, thisVal, sVal)

	reOff := thisVal.RefOffset()
	prog, liSlot, hasLISlot, err := vm.getCompiledRegExpProgHot(reOff)
	if err != nil {
		vm.pinVals = vm.pinVals[:pv]
		return value.Undefined(), err
	}
	thisVal = vm.pinVals[pv]
	sVal = vm.pinVals[pv+1]
	reOff = thisVal.RefOffset()

	if !prog.ParsedFlags.Global {
		vm.pinVals = vm.pinVals[:pv]
		return vm.regExpBuiltinExecVal(thisVal, sVal, "")
	}

	sticky := prog.ParsedFlags.Sticky
	fullUnicode := prog.ParsedFlags.FullUnicode()
	if hasLISlot && vm.arena.ObjectSetOwnSlotWritable(reOff, liSlot, vm.atoms.lastIndex, value.Int32(0)) {
		// fast updated lastIndex = 0
	} else {
		vm.arena.ObjectUpdateWritable(reOff, vm.atoms.lastIndex, value.Int32(0))
	}

	srcOff := sVal.RefOffset()
	srcBytes := vm.arena.StringBytes(srcOff)
	srcUnsafe := unsafeBytesString(srcBytes)
	if err := vm.chargeFuel(1 + uint64(len(srcBytes))/32); err != nil {
		vm.pinVals = vm.pinVals[:pv]
		return value.Undefined(), err
	}
	if len(srcUnsafe) > int(vm.memoryBudget())/2 {
		vm.pinVals = vm.pinVals[:pv]
		return value.Undefined(), libcm.ErrOutOfMemory
	}

	sc, scIdx := vm.acquireRegExpScratch()
	_, isASCII := vm.arena.StringASCIILen(srcOff)
	var u16 []uint16
	var relCache bool
	var srcLenU16 int
	if isASCII {
		srcLenU16 = len(srcBytes)
	} else {
		u16, relCache = vm.decodeRegExpUTF16(srcOff, true, srcUnsafe, sc)
		srcLenU16 = len(u16)
	}

	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, arena.NullOffset)

	rs := vm.reScratch
	memBudget := int(vm.memoryBudget())
	curPos := 0
	var arrLen uint32

	for {
		if err := vm.chargeFuel(1); err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			vm.releaseRegExpScratchWithCache(scIdx, relCache)
			vm.pinVals = vm.pinVals[:pv]
			return value.Undefined(), err
		}
		if curPos > srcLenU16 {
			break
		}
		var caps []int
		var matched bool
		if isASCII {
			srcBytes = vm.arena.StringBytes(vm.pinVals[pv+1].RefOffset())
			caps, matched, err = prog.FindIndexASCIIInto(srcBytes, curPos, sticky, sc, rs.chargeFuel, memBudget)
		} else {
			caps, matched, err = prog.FindIndexInto(u16, curPos, sticky, sc, rs.chargeFuel, memBudget)
		}
		if err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			vm.releaseRegExpScratchWithCache(scIdx, relCache)
			vm.pinVals = vm.pinVals[:pv]
			if err == jsregexp.ErrOutOfFuel || err == libcm.ErrOutOfFuel || errors.Is(err, jsregexp.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfFuel) {
				return value.Undefined(), libcm.ErrOutOfFuel
			}
			if err == jsregexp.ErrBacktrackLimit || errors.Is(err, jsregexp.ErrBacktrackLimit) {
				return value.Undefined(), vm.throwNewError("RangeError", "Regular expression backtrack limit exceeded")
			}
			return value.Undefined(), err
		}
		if !matched {
			break
		}
		mStart, mEnd := caps[0], caps[1]
		if vm.pinOffs[po] == arena.NullOffset {
			arrOff, err := vm.allocArrayWithCapHint(0, 4)
			if err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseRegExpScratchWithCache(scIdx, relCache)
				vm.pinVals = vm.pinVals[:pv]
				return value.Undefined(), err
			}
			vm.pinOffs[po] = arrOff
		}
		var mVal value.Value
		curSVal := vm.pinVals[pv+1]
		if mStart == 0 && mEnd == srcLenU16 {
			mVal = curSVal
		} else if isASCII {
			mOff, err := vm.allocSubStringFromCell(curSVal.RefOffset(), uint32(mStart), uint32(mEnd))
			if err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseRegExpScratchWithCache(scIdx, relCache)
				vm.pinVals = vm.pinVals[:pv]
				return value.Undefined(), err
			}
			mVal = value.StringRef(mOff)
		} else {
			sCur := vm.arena.ReadString(curSVal.RefOffset())
			mOff, err := vm.allocString(sliceWTF8ByUTF16Fast(sCur, srcLenU16, mStart, mEnd))
			if err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseRegExpScratchWithCache(scIdx, relCache)
				vm.pinVals = vm.pinVals[:pv]
				return value.Undefined(), err
			}
			mVal = value.StringRef(mOff)
		}
		if err := vm.chargeFuel(1); err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			vm.releaseRegExpScratchWithCache(scIdx, relCache)
			vm.pinVals = vm.pinVals[:pv]
			return value.Undefined(), err
		}
		if !vm.arena.TryAppendDense(vm.pinOffs[po], arrLen, mVal) {
			vm.fuelUsed--
			if _, err := vm.arrayPush(vm.pinOffs[po], mVal); err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseRegExpScratchWithCache(scIdx, relCache)
				vm.pinVals = vm.pinVals[:pv]
				return value.Undefined(), err
			}
		}
		arrLen++
		if mEnd == mStart {
			if mEnd >= srcLenU16 || isASCII {
				curPos = mEnd + 1
			} else {
				curPos = jsregexp.AdvanceStringIndex(u16, mEnd, fullUnicode)
			}
		} else {
			curPos = mEnd
		}
	}
	arrOff := vm.pinOffs[po]
	vm.pinOffs = vm.pinOffs[:po]
	vm.releaseRegExpScratchWithCache(scIdx, relCache)
	vm.pinVals = vm.pinVals[:pv]
	if arrOff == arena.NullOffset {
		return value.Null(), nil
	}
	return value.ObjectRef(arrOff), nil
}

func (vm *VM) regExpSymbolReplaceUnmodified(thisVal, sVal, replArg value.Value, replStr string, liVal value.Value) (value.Value, error) {
	reOff := thisVal.RefOffset()
	prog, liSlot, hasLISlot, err := vm.getCompiledRegExpProgHot(reOff)
	if err != nil {
		return value.Undefined(), err
	}
	global := prog.ParsedFlags.Global
	sticky := prog.ParsedFlags.Sticky
	fullUnicode := prog.ParsedFlags.FullUnicode()
	useLastIndex := global || sticky

	srcOff := sVal.RefOffset()
	srcBytes := vm.arena.StringBytes(srcOff)
	srcUnsafe := unsafeBytesString(srcBytes)
	var replUnsafe string
	if replArg.IsString() {
		replUnsafe = unsafeBytesString(vm.arena.StringBytes(replArg.RefOffset()))
	} else {
		replUnsafe = replStr
	}
	if err := vm.chargeFuel(1 + uint64(len(srcBytes))/32); err != nil {
		return value.Undefined(), err
	}

	if len(srcUnsafe) > int(vm.memoryBudget())/2 {
		return value.Undefined(), libcm.ErrOutOfMemory
	}
	sc, scIdx := vm.acquireRegExpScratch()
	_, isASCII := vm.arena.StringASCIILen(srcOff)
	var u16 []uint16
	var relCache bool
	var srcLenU16 int
	if isASCII {
		srcLenU16 = len(srcBytes)
		defer vm.releaseRegExpScratchWithCache(scIdx, false)
	} else {
		u16, relCache = vm.decodeRegExpUTF16(srcOff, true, srcUnsafe, sc)
		defer vm.releaseRegExpScratchWithCache(scIdx, relCache)
		srcLenU16 = len(u16)
	}
	if err := vm.chargeFuel(1 + uint64(len(replUnsafe))/32); err != nil {
		return value.Undefined(), err
	}
	replIsASCII := isASCIIWTF8(replUnsafe)

	setLastIndex := func(v value.Value) {
		if hasLISlot && vm.arena.ObjectSetOwnSlotWritable(reOff, liSlot, vm.atoms.lastIndex, v) {
			return
		}
		vm.arena.ObjectUpdateWritable(reOff, vm.atoms.lastIndex, v)
	}

	curPos := 0
	if global {
		setLastIndex(value.Int32(0))
	} else if sticky {
		li := toLengthFromNumber(liVal)
		if li > int64(srcLenU16) {
			setLastIndex(value.Int32(0))
			return sVal, nil
		}
		curPos = int(li)
	}

	maxBytes := vm.maxGoAllocBytes()
	rs := vm.reScratch
	buf := rs.replaceBuf[:0]
	rs.replaceBuf = nil
	memBudget := int(vm.memoryBudget())

	if global && !sticky && isASCII && replIsASCII {
		var replBytes []byte
		if replArg.IsString() {
			replBytes = vm.arena.StringBytes(replArg.RefOffset())
		} else {
			replBytes = []byte(replStr)
		}
		outBuf, matched, ok, rErr := prog.ReplaceAllSimpleGreedyASCII(srcBytes, replBytes, buf, maxBytes, rs.chargeFuel)
		if ok {
			buf = outBuf
			if rErr != nil {
				if cap(buf) <= 64*1024 {
					rs.replaceBuf = buf[:0]
				}
				if rErr == jsregexp.ErrOutOfFuel || rErr == libcm.ErrOutOfFuel || errors.Is(rErr, jsregexp.ErrOutOfFuel) || errors.Is(rErr, libcm.ErrOutOfFuel) {
					return value.Undefined(), libcm.ErrOutOfFuel
				}
				if rErr == jsregexp.ErrBacktrackLimit || errors.Is(rErr, jsregexp.ErrBacktrackLimit) {
					return value.Undefined(), vm.throwNewError("RangeError", "Regular expression backtrack limit exceeded")
				}
				return value.Undefined(), rErr
			}
			if !matched {
				if cap(buf) <= 64*1024 {
					rs.replaceBuf = buf[:0]
				}
				return sVal, nil
			}
			outOff, err := vm.AllocStringBytes(buf)
			if cap(buf) <= 64*1024 {
				rs.replaceBuf = buf[:0]
			}
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(outOff), nil
		}
	}

	nextSrcPos := 0
	matchedAny := false
	for {
		if err := vm.chargeFuel(1); err != nil {
			if cap(buf) <= 64*1024 {
				rs.replaceBuf = buf[:0]
			}
			return value.Undefined(), err
		}
		if curPos > srcLenU16 {
			if !global && sticky {
				setLastIndex(value.Int32(0))
			}
			break
		}
		var caps []int
		var matched bool
		if isASCII {
			caps, matched, err = prog.FindIndexASCIIInto(srcBytes, curPos, sticky, sc, rs.chargeFuel, memBudget)
		} else {
			caps, matched, err = prog.FindIndexInto(u16, curPos, sticky, sc, rs.chargeFuel, memBudget)
		}
		if err != nil {
			if cap(buf) <= 64*1024 {
				rs.replaceBuf = buf[:0]
			}
			if err == jsregexp.ErrOutOfFuel || err == libcm.ErrOutOfFuel || errors.Is(err, jsregexp.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfFuel) {
				return value.Undefined(), libcm.ErrOutOfFuel
			}
			if err == jsregexp.ErrBacktrackLimit || errors.Is(err, jsregexp.ErrBacktrackLimit) {
				return value.Undefined(), vm.throwNewError("RangeError", "Regular expression backtrack limit exceeded")
			}
			return value.Undefined(), err
		}
		if !matched {
			if !global && sticky {
				setLastIndex(value.Int32(0))
			}
			break
		}
		matchedAny = true
		mStart, mEnd := caps[0], caps[1]
		if mStart >= nextSrcPos {
			if mStart-nextSrcPos > maxBytes-len(buf) {
				if cap(buf) <= 64*1024 {
					rs.replaceBuf = buf[:0]
				}
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if isASCII {
				spanLen := mStart - nextSrcPos
				if spanLen > maxBytes-len(buf) || len(replUnsafe) > maxBytes-len(buf)-spanLen {
					if cap(buf) <= 64*1024 {
						rs.replaceBuf = buf[:0]
					}
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(spanLen+len(replUnsafe))/32); err != nil {
					if cap(buf) <= 64*1024 {
						rs.replaceBuf = buf[:0]
					}
					return value.Undefined(), err
				}
				if replIsASCII {
					buf = append(buf, srcBytes[nextSrcPos:mStart]...)
					buf = append(buf, replUnsafe...)
				} else {
					buf = append(buf, srcBytes[nextSrcPos:mStart]...)
					buf = appendWTF8(buf, replUnsafe)
				}
			} else {
				if mStart > nextSrcPos {
					if err := vm.chargeFuel(1 + uint64(mStart)/64); err != nil {
						if cap(buf) <= 64*1024 {
							rs.replaceBuf = buf[:0]
						}
						return value.Undefined(), err
					}
				}
				span := sliceWTF8ByUTF16Fast(srcUnsafe, srcLenU16, nextSrcPos, mStart)
				if len(span) > maxBytes-len(buf) || len(replUnsafe) > maxBytes-len(buf)-len(span) {
					if cap(buf) <= 64*1024 {
						rs.replaceBuf = buf[:0]
					}
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(span)+len(replUnsafe))/32); err != nil {
					if cap(buf) <= 64*1024 {
						rs.replaceBuf = buf[:0]
					}
					return value.Undefined(), err
				}
				buf = appendWTF8(buf, span)
				buf = appendWTF8(buf, replUnsafe)
			}
			nextSrcPos = mEnd
		}
		if !global {
			if useLastIndex {
				setLastIndex(value.NumberOrInt32(float64(mEnd)))
			}
			break
		}
		if mEnd == mStart {
			if mEnd >= srcLenU16 {
				curPos = mEnd + 1
			} else if isASCII {
				curPos = mEnd + 1
			} else {
				curPos = jsregexp.AdvanceStringIndex(u16, mEnd, fullUnicode)
			}
		} else {
			curPos = mEnd
		}
	}
	if !matchedAny {
		if cap(buf) <= 64*1024 {
			rs.replaceBuf = buf[:0]
		}
		return sVal, nil
	}
	if nextSrcPos < srcLenU16 {
		if srcLenU16-nextSrcPos > maxBytes-len(buf) {
			if cap(buf) <= 64*1024 {
				rs.replaceBuf = buf[:0]
			}
			return value.Undefined(), libcm.ErrOutOfMemory
		}
		if isASCII {
			tail := srcBytes[nextSrcPos:]
			if err := vm.chargeFuel(1 + uint64(len(tail))/32); err != nil {
				if cap(buf) <= 64*1024 {
					rs.replaceBuf = buf[:0]
				}
				return value.Undefined(), err
			}
			buf = append(buf, tail...)
		} else {
			tail := sliceWTF8ByUTF16Fast(srcUnsafe, srcLenU16, nextSrcPos, srcLenU16)
			if len(tail) > maxBytes-len(buf) {
				if cap(buf) <= 64*1024 {
					rs.replaceBuf = buf[:0]
				}
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(1 + uint64(len(tail))/32); err != nil {
				if cap(buf) <= 64*1024 {
					rs.replaceBuf = buf[:0]
				}
				return value.Undefined(), err
			}
			buf = appendWTF8(buf, tail)
		}
	}
	outOff, err := vm.AllocStringBytes(buf)
	if cap(buf) <= 64*1024 {
		rs.replaceBuf = buf[:0]
	}
	if err != nil {
		return value.Undefined(), err
	}
	return value.StringRef(outOff), nil
}

func (vm *VM) regexCacheByteLimit() int {
	limit := maxRegexCacheBytes
	if mem := vm.maxGoAllocBytes() / 4; mem > 0 && mem < limit {
		limit = mem
	}
	if limit < maxRegexPatternBytes+2048 {
		limit = maxRegexPatternBytes + 2048
	}
	return limit
}

func (vm *VM) compileJSRegExp(pattern, flags string) (*jsregexp.Program, error) {
	if len(pattern) > maxRegexPatternBytes || len(flags) > 8 {
		return nil, vm.throwNewError("SyntaxError", "Regular expression pattern exceeds maximum length")
	}
	if err := vm.chargeFuel(1 + uint64(len(pattern))/64); err != nil {
		return nil, err
	}
	cacheKey := regexCacheKey{flags: flags, pattern: pattern}
	if entry, ok := vm.regexCache[cacheKey]; ok {
		return vm.regexCacheResult(entry)
	}
	return vm.compileJSRegExpMiss(pattern, flags)
}

func (vm *VM) regexCacheResult(entry regexCacheEntry) (*jsregexp.Program, error) {
	if entry.errMsg != "" {
		return nil, vm.throwNewError("SyntaxError", entry.errMsg)
	}
	return entry.prog, nil
}

func (vm *VM) compileJSRegExpMiss(pattern, flags string) (*jsregexp.Program, error) {
	prog, err := jsregexp.CompileWithFuel(pattern, flags, vm.chargeFuel)
	entry := regexCacheEntry{prog: prog}
	if err != nil {
		if !errors.Is(err, libcm.ErrSyntax) {
			return nil, err // Do not cache transient fuel/interrupt failures.
		}
		entry.errMsg = err.Error()
	}
	cacheKey := regexCacheKey{flags: flags, pattern: pattern}
	keyBytes := 128 + len(flags) + len(pattern)
	byteLimit := vm.regexCacheByteLimit()
	if keyBytes+prog.ApproxBytes() > byteLimit && prog != nil {
		entry.prog = nil
		entry.errMsg = "Regular expression compiled program exceeds maximum size"
	}
	// Even the largest legal key must fit in the bounded negative cache.
	if len(entry.errMsg) > 1024 {
		entry.errMsg = "Invalid regular expression"
	}
	entryBytes := keyBytes + len(entry.errMsg) + entry.prog.ApproxBytes()
	entry.bytes = entryBytes
	if entryBytes <= byteLimit {
		for len(vm.regexOrder) > 0 && (len(vm.regexOrder) >= maxRegexCacheEntries || vm.regexCacheBytes+entryBytes > byteLimit) {
			evict := vm.regexOrder[0]
			vm.regexOrder = vm.regexOrder[1:]
			if old, ok := vm.regexCache[evict]; ok {
				vm.regexCacheBytes -= old.bytes
				delete(vm.regexCache, evict)
				vm.evictRegExpHotProg(old.prog)
			}
		}
		if vm.regexCacheBytes < 0 {
			vm.regexCacheBytes = 0
		}
		if vm.regexCache == nil {
			vm.regexCache = make(map[regexCacheKey]regexCacheEntry)
		}
		vm.regexCache[cacheKey] = entry
		vm.regexCacheBytes += entryBytes
		vm.regexOrder = append(vm.regexOrder, cacheKey)
	}
	return vm.regexCacheResult(entry)
}

func appendWTF8(buf []byte, s string) []byte {
	if len(s) == 0 {
		return buf
	}
	if len(s) >= 3 && s[0] == 0xED && s[1] >= 0xB0 && s[1] <= 0xBF && s[2] >= 0x80 && s[2] <= 0xBF {
		if hi, ok := bufEndsWithHighSurrogateWTF8(buf); ok {
			lo := uint32(0xD000 | (uint32(s[1]&0x3F) << 6) | uint32(s[2]&0x3F))
			astral := rune(0x10000 + ((hi - 0xD800) << 10) + (lo - 0xDC00))
			buf = utf8.AppendRune(buf[:len(buf)-3], astral)
			return append(buf, s[3:]...)
		}
	}
	return append(buf, s...)
}

func canonicalRegExpFlags(flags string) string {
	const order = "dgimsuvy"
	var sb strings.Builder
	for i := 0; i < len(order); i++ {
		if strings.IndexByte(flags, order[i]) >= 0 {
			sb.WriteByte(order[i])
		}
	}
	return sb.String()
}

func escapeRegExpPattern(pat string) string {
	if pat == "" {
		return "(?:)"
	}
	var sb strings.Builder
	sb.Grow(len(pat))
	escaped := false
	for pos := 0; pos < len(pat); {
		r, sz := decodeWTF8Unit(pat, pos)
		if r == '\\' {
			sb.WriteByte('\\')
			escaped = !escaped
			pos += sz
			continue
		}
		if r == '/' && !escaped {
			sb.WriteString(`\/`)
		} else if r == '\n' {
			sb.WriteString(`\n`)
		} else if r == '\r' {
			sb.WriteString(`\r`)
		} else if r == '\u2028' {
			sb.WriteString(`\u2028`)
		} else if r == '\u2029' {
			sb.WriteString(`\u2029`)
		} else {
			sb.WriteString(pat[pos : pos+sz])
		}
		escaped = false
		pos += sz
	}
	return sb.String()
}

func (vm *VM) newRegExpObjectFromArena(patOff, flagOff uint32) (value.Value, error) {
	patBytes := vm.arena.StringBytes(patOff)
	flgBytes := vm.arena.StringBytes(flagOff)
	if len(patBytes) > maxRegexPatternBytes || len(flgBytes) > 8 {
		return value.Undefined(), vm.throwNewError("SyntaxError", "Regular expression pattern exceeds maximum length")
	}
	if err := vm.chargeFuel(1 + uint64(len(patBytes))/64); err != nil {
		return value.Undefined(), err
	}
	lookupKey := regexCacheKey{
		flags:   unsafeBytesString(flgBytes),
		pattern: unsafeBytesString(patBytes),
	}
	var prog *jsregexp.Program
	var err error
	if entry, ok := vm.regexCache[lookupKey]; ok {
		prog, err = vm.regexCacheResult(entry)
	} else {
		prog, err = vm.compileJSRegExpMiss(string(patBytes), string(flgBytes))
	}
	if err != nil {
		return value.Undefined(), err
	}
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, patOff, flagOff, arena.NullOffset)
	defer vm.popPinOffs(po)

	reProto := vm.getWellKnown(wkRegExpProto)
	objOff, err := vm.allocObjectWithPropCap(reProto, 4)
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagRegExp)
	vm.pinOffs[po+2] = objOff

	patLen := vm.arena.StringLen(vm.pinOffs[po])
	if err := vm.chargeFuel(1 + uint64(patLen)/32 + 1 + uint64(len(slotRegexSource))/32); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSet(vm.pinOffs[po+2], vm.atoms.slotRegexSource, value.StringRef(vm.pinOffs[po])); err != nil {
		return value.Undefined(), err
	}

	var canonicalFlagOff uint32
	if unsafeBytesString(vm.arena.StringBytes(vm.pinOffs[po+1])) == prog.Flags {
		canonicalFlagOff = vm.pinOffs[po+1]
		if err := vm.chargeFuel(1 + uint64(len(prog.Flags))/32); err != nil {
			return value.Undefined(), err
		}
	} else {
		canonicalFlagOff, err = vm.allocString(prog.Flags)
		if err != nil {
			return value.Undefined(), err
		}
	}
	if err := vm.chargeFuel(1 + uint64(len(slotRegexFlags))/32); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSet(vm.pinOffs[po+2], vm.atoms.slotRegexFlags, value.StringRef(canonicalFlagOff)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(vm.pinOffs[po+2], vm.atoms.lastIndex, value.Int32(0), arena.PropFlagWritable); err != nil {
		return value.Undefined(), err
	}
	objOff = vm.pinOffs[po+2]
	_, _, liSlot, hasLI := vm.arena.ObjectGetEntryWithSlot(objOff, vm.atoms.lastIndex)
	if !hasLI {
		liSlot = math.MaxUint32
	}
	vm.storeRegExpHot(objOff, liSlot, 1+patLen/64, prog)
	return value.ObjectRef(objOff), nil
}

func (vm *VM) newRegExpObject(pattern, flags string) (value.Value, error) {
	prog, err := vm.compileJSRegExp(pattern, flags)
	if err != nil {
		return value.Undefined(), err
	}
	flags = prog.Flags
	objOff, err := vm.allocObjectWithPropCap(vm.getWellKnown(wkRegExpProto), 4)
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagRegExp)
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, objOff)
	defer vm.popPinOffs(po)
	srcOff, err := vm.allocString(pattern)
	if err != nil {
		return value.Undefined(), err
	}
	// These atoms are already interned and rooted by the VM. Retain the
	// internString fuel charge even though we can skip the intern lookup.
	if err := vm.chargeFuel(1 + uint64(len(slotRegexSource))/32); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSet(vm.pinOffs[po], vm.atoms.slotRegexSource, value.StringRef(srcOff)); err != nil {
		return value.Undefined(), err
	}
	flgOff, err := vm.allocString(flags)
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.chargeFuel(1 + uint64(len(slotRegexFlags))/32); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSet(vm.pinOffs[po], vm.atoms.slotRegexFlags, value.StringRef(flgOff)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(vm.pinOffs[po], vm.atoms.lastIndex, value.Int32(0), arena.PropFlagWritable); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(vm.pinOffs[po]), nil
}

func (vm *VM) getCompiledRegExpProgHot(reOff uint32) (*jsregexp.Program, uint32, bool, error) {
	if e := vm.lookupRegExpHot(reOff); e != nil {
		if err := vm.chargeFuel(uint64(e.patFuel)); err != nil {
			return nil, 0, false, err
		}
		return e.prog, e.liSlot, e.liSlot != math.MaxUint32, nil
	}
	prog, err := vm.getCompiledRegExpProg(reOff)
	if err != nil {
		return nil, 0, false, err
	}
	liSlot := uint32(math.MaxUint32)
	hasSlot := false
	srcV, hasSrc := vm.arena.ObjectGet(reOff, vm.atoms.slotRegexSource)
	_, hasFlg := vm.arena.ObjectGet(reOff, vm.atoms.slotRegexFlags)
	if hasSrc && hasFlg && srcV.IsString() {
		if _, liFlags, slot, hasLI := vm.arena.ObjectGetEntryWithSlot(reOff, vm.atoms.lastIndex); hasLI && (liFlags&arena.PropFlagAccessor) == 0 {
			liSlot = slot
			hasSlot = true
		}
		vm.storeRegExpHot(reOff, liSlot, 1+vm.arena.StringLen(srcV.RefOffset())/64, prog)
	}
	return prog, liSlot, hasSlot, nil
}

func (vm *VM) getCompiledRegExpProg(reOff uint32) (*jsregexp.Program, error) {
	srcV, _ := vm.arena.ObjectGet(reOff, vm.atoms.slotRegexSource)
	flgV, _ := vm.arena.ObjectGet(reOff, vm.atoms.slotRegexFlags)
	if srcV.IsString() && flgV.IsString() {
		patBytes := vm.arena.StringBytes(srcV.RefOffset())
		flgBytes := vm.arena.StringBytes(flgV.RefOffset())
		if len(patBytes) > maxRegexPatternBytes || len(flgBytes) > 8 {
			return nil, vm.throwNewError("SyntaxError", "Regular expression pattern exceeds maximum length")
		}
		if err := vm.chargeFuel(1 + uint64(len(patBytes))/64); err != nil {
			return nil, err
		}
		// Zero-alloc read-only map lookup; never retained across allocation/GC.
		lookupKey := regexCacheKey{
			flags:   unsafeBytesString(flgBytes),
			pattern: unsafeBytesString(patBytes),
		}
		if entry, ok := vm.regexCache[lookupKey]; ok {
			return vm.regexCacheResult(entry)
		}
		// Copy to Go strings on miss before inserting into cache.
		return vm.compileJSRegExpMiss(string(patBytes), string(flgBytes))
	}
	pat := vm.toStringNoAlloc(srcV)
	flags := vm.toStringNoAlloc(flgV)
	return vm.compileJSRegExp(pat, flags)
}

func (vm *VM) buildMatchArray(prog *jsregexp.Program, inputVal value.Value, inputStr string, inputLenU16 int, caps []int) (value.Value, error) {
	groups := len(caps) / 2
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, inputVal, value.Undefined()) // pv: inputVal, pv+1: groupsVal/val scratch
	defer func() { vm.pinVals = vm.pinVals[:pv] }()

	arrOff, err := vm.allocDenseArray(uint32(groups))
	inputVal = vm.pinVals[pv]
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.chargeFuel(uint64(groups)); err != nil {
		return value.Undefined(), err
	}
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, arrOff, arena.NullOffset, arena.NullOffset) // po: arrOff, po+1: auxOff (grpOff/atom), po+2: nameAtom
	defer func() { vm.pinOffs = vm.pinOffs[:po] }()

	haveInputStr := !inputVal.IsString()
	inputIsASCII := false
	if inputVal.IsString() {
		inputIsASCII = int(vm.arena.StringLen(inputVal.RefOffset())) == inputLenU16
	}
	for i := 0; i < groups; i++ {
		s, e := caps[2*i], caps[2*i+1]
		if s < 0 {
			// Slot is already pre-initialized to value.Undefined().
			continue
		}
		var elemVal value.Value
		if inputVal.IsString() && s == 0 && e == inputLenU16 {
			elemVal = inputVal
		} else if inputVal.IsString() && inputIsASCII {
			gOff, err := vm.allocSubStringFromCell(inputVal.RefOffset(), uint32(s), uint32(e))
			arrOff = vm.pinOffs[po]
			inputVal = vm.pinVals[pv]
			if err != nil {
				return value.Undefined(), err
			}
			elemVal = value.StringRef(gOff)
		} else {
			if !haveInputStr {
				inputStr = vm.arena.ReadString(inputVal.RefOffset())
				haveInputStr = true
			}
			gOff, err := vm.allocString(sliceWTF8ByUTF16Fast(inputStr, inputLenU16, s, e))
			arrOff = vm.pinOffs[po]
			inputVal = vm.pinVals[pv]
			if err != nil {
				return value.Undefined(), err
			}
			elemVal = value.StringRef(gOff)
		}
		vm.arena.ArraySetDense(arrOff, uint32(i), elemVal)
	}

	// Intern "index", "input", "groups" while pinning previously interned atoms
	// in pinOffs[po+1..po+2] so moving GC (GCZeal) never leaves stale atom offsets.
	internMatchAtoms := func() (uint32, uint32, uint32, error) {
		var ia, ina, ga uint32
		var ierr error
		if vm.hot != nil {
			ia, ierr = vm.internHotAtom(&vm.hot.indexAtom, &vm.hot.indexEpoch, "index")
		} else {
			ia, ierr = vm.internString("index")
		}
		if ierr != nil {
			return arena.NullOffset, arena.NullOffset, arena.NullOffset, ierr
		}
		vm.pinOffs[po+1] = ia
		if vm.hot != nil {
			ina, ierr = vm.internHotAtom(&vm.hot.inputAtom, &vm.hot.inputEpoch, "input")
		} else {
			ina, ierr = vm.internString("input")
		}
		if ierr != nil {
			vm.pinOffs[po+1] = arena.NullOffset
			return arena.NullOffset, arena.NullOffset, arena.NullOffset, ierr
		}
		vm.pinOffs[po+2] = ina
		if vm.hot != nil {
			ga, ierr = vm.internHotAtom(&vm.hot.groupsAtom, &vm.hot.groupsEpoch, "groups")
		} else {
			ga, ierr = vm.internString("groups")
		}
		ia = vm.pinOffs[po+1]
		ina = vm.pinOffs[po+2]
		vm.pinOffs[po+1] = arena.NullOffset
		vm.pinOffs[po+2] = arena.NullOffset
		if ierr != nil {
			return arena.NullOffset, arena.NullOffset, arena.NullOffset, ierr
		}
		return ia, ina, ga, nil
	}

	if !inputVal.IsString() {
		inOff, err := vm.allocString(inputStr)
		arrOff = vm.pinOffs[po]
		if err != nil {
			return value.Undefined(), err
		}
		inputVal = value.StringRef(inOff)
		vm.pinVals[pv] = inputVal
	}

	groupsVal := value.Undefined()
	if prog != nil && len(prog.GroupIndex) > 0 {
		grpOff, err := vm.allocObject(arena.NullOffset)
		arrOff = vm.pinOffs[po]
		if err != nil {
			return value.Undefined(), err
		}
		vm.pinOffs[po+1] = grpOff
		for i, name := range prog.GroupNames {
			if name == "" || prog.GroupIndex[name] != i+1 {
				continue
			}
			capIdx := i + 1
			for _, idx := range prog.GroupIndices[name] {
				if idx < groups && caps[2*idx] >= 0 {
					capIdx = idx
					break
				}
			}
			if capIdx >= groups {
				continue
			}
			val := vm.arena.ArrayGet(arrOff, uint32(capIdx))
			vm.pinVals[pv+1] = val
			nameAtom, err := vm.internString(name)
			arrOff = vm.pinOffs[po]
			grpOff = vm.pinOffs[po+1]
			val = vm.pinVals[pv+1]
			if err != nil {
				return value.Undefined(), err
			}
			vm.pinOffs[po+2] = nameAtom
			err = vm.objectDefineProp(grpOff, nameAtom, val, arena.PropFlagDefault)
			arrOff = vm.pinOffs[po]
			grpOff = vm.pinOffs[po+1]
			vm.pinOffs[po+2] = arena.NullOffset
			vm.pinVals[pv+1] = value.Undefined()
			if err != nil {
				return value.Undefined(), err
			}
		}
		groupsVal = value.ObjectRef(grpOff)
		vm.pinOffs[po+1] = arena.NullOffset
		vm.pinVals[pv+1] = groupsVal
	}

	idxAtom, inAtom, grpAtom, err := internMatchAtoms()
	arrOff = vm.pinOffs[po]
	inputVal = vm.pinVals[pv]
	groupsVal = vm.pinVals[pv+1]
	if err != nil {
		return value.Undefined(), err
	}

	idxVal := value.NumberOrInt32(float64(caps[0]))
	var ok bool
	arrOff, ok, err = vm.setArrayThreeProps(arrOff, idxAtom, idxVal, inAtom, inputVal, grpAtom, groupsVal)
	vm.pinOffs[po] = arrOff
	if err != nil {
		return value.Undefined(), err
	}
	if !ok {
		vm.pinVals[pv+1] = groupsVal
		if err := vm.objectDefineProp(arrOff, idxAtom, idxVal, arena.PropFlagDefault); err != nil {
			return value.Undefined(), err
		}
		arrOff = vm.pinOffs[po]
		inputVal = vm.pinVals[pv]
		if vm.hot != nil {
			inAtom, err = vm.internHotAtom(&vm.hot.inputAtom, &vm.hot.inputEpoch, "input")
		} else {
			inAtom, err = vm.internString("input")
		}
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(vm.pinOffs[po], inAtom, vm.pinVals[pv], arena.PropFlagDefault); err != nil {
			return value.Undefined(), err
		}
		if vm.hot != nil {
			grpAtom, err = vm.internHotAtom(&vm.hot.groupsAtom, &vm.hot.groupsEpoch, "groups")
		} else {
			grpAtom, err = vm.internString("groups")
		}
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(vm.pinOffs[po], grpAtom, vm.pinVals[pv+1], arena.PropFlagDefault); err != nil {
			return value.Undefined(), err
		}
		arrOff = vm.pinOffs[po]
	}
	if prog != nil && prog.ParsedFlags.HasIndices {
		if err := vm.addMatchIndices(vm.pinOffs[po], prog, caps); err != nil {
			return value.Undefined(), err
		}
		arrOff = vm.pinOffs[po]
	}
	return value.ObjectRef(arrOff), nil
}

// addMatchIndices constructs MakeIndicesArray. Every arena object remains rooted
// across allocations, including arrayPush, string interning and property creation.
func (vm *VM) addMatchIndices(match uint32, prog *jsregexp.Program, caps []int) error {
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, match, arena.NullOffset, arena.NullOffset, arena.NullOffset, arena.NullOffset)
	defer func() { vm.pinOffs = vm.pinOffs[:po] }()
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, value.Undefined())
	defer func() { vm.pinVals = vm.pinVals[:pv] }()
	indices, err := vm.allocArray(uint32(len(caps) / 2))
	if err != nil {
		return err
	}
	vm.pinOffs[po+1] = indices
	for i := 0; i+1 < len(caps); i += 2 {
		v := value.Undefined()
		if caps[i] >= 0 {
			pair, err := vm.allocArray(2)
			if err != nil {
				return err
			}
			vm.pinOffs[po+2] = pair
			if _, err = vm.arrayPush(vm.pinOffs[po+2], value.NumberOrInt32(float64(caps[i]))); err != nil {
				return err
			}
			if _, err = vm.arrayPush(vm.pinOffs[po+2], value.NumberOrInt32(float64(caps[i+1]))); err != nil {
				return err
			}
			v = value.ObjectRef(vm.pinOffs[po+2])
		}
		if _, err = vm.arrayPush(vm.pinOffs[po+1], v); err != nil {
			return err
		}
		vm.pinOffs[po+2] = arena.NullOffset
	}
	if len(prog.GroupIndex) > 0 {
		grp, err := vm.allocObject(arena.NullOffset)
		if err != nil {
			return err
		}
		vm.pinOffs[po+3] = grp
		// Select a participating capture for each name, falling back to undefined.
		selected := make(map[string]int, len(prog.GroupIndex))
		for i, name := range prog.GroupNames {
			if name == "" || 2*(i+1)+1 >= len(caps) {
				continue
			}
			prev, ok := selected[name]
			if !ok || (caps[2*(i+1)] >= 0 && caps[2*prev] < 0) {
				selected[name] = i + 1
			}
		}
		seen := make(map[string]bool, len(selected))
		for _, name := range prog.GroupNames {
			idx, ok := selected[name]
			if !ok || seen[name] {
				continue
			}
			seen[name] = true
			vm.pinVals[pv] = vm.arena.ArrayGet(vm.pinOffs[po+1], uint32(idx))
			atom, err := vm.internString(name)
			if err != nil {
				return err
			}
			vm.pinOffs[po+4] = atom
			if err = vm.objectDefineProp(vm.pinOffs[po+3], vm.pinOffs[po+4], vm.pinVals[pv], arena.PropFlagDefault); err != nil {
				return err
			}
		}
		vm.pinVals[pv] = value.ObjectRef(vm.pinOffs[po+3])
	} else {
		vm.pinVals[pv] = value.Undefined()
	}
	atom, err := vm.internString("groups")
	if err != nil {
		return err
	}
	vm.pinOffs[po+4] = atom
	if err = vm.objectDefineProp(vm.pinOffs[po+1], vm.pinOffs[po+4], vm.pinVals[pv], arena.PropFlagDefault); err != nil {
		return err
	}
	atom, err = vm.internString("indices")
	if err != nil {
		return err
	}
	vm.pinOffs[po+4] = atom
	return vm.objectDefineProp(vm.pinOffs[po], vm.pinOffs[po+4], value.ObjectRef(vm.pinOffs[po+1]), arena.PropFlagDefault)
}

func (vm *VM) regExpBuiltinExec(thisVal value.Value, input string) (value.Value, error) {
	return vm.regExpBuiltinExecVal(thisVal, value.Undefined(), input)
}

func (vm *VM) regExpBuiltinExecVal(thisVal, inputVal value.Value, input string) (value.Value, error) {
	if !thisVal.IsObject() || !vm.isRegExpObj(thisVal.RefOffset()) {
		return value.Undefined(), vm.throwNewError("TypeError", "RegExpBuiltinExec called on non-RegExp")
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, thisVal, inputVal)
	defer func() { vm.pinVals = vm.pinVals[:pv] }()

	reOff := thisVal.RefOffset()
	prog, liSlot, hasLISlot, err := vm.getCompiledRegExpProgHot(reOff)
	thisVal = vm.pinVals[pv]
	inputVal = vm.pinVals[pv+1]
	if err != nil {
		return value.Undefined(), err
	}
	reOff = thisVal.RefOffset()
	var liVal value.Value
	gotLI := false
	if hasLISlot {
		liVal, gotLI = vm.arena.ObjectGetOwnSlot(reOff, liSlot, vm.atoms.lastIndex)
	}
	if !gotLI {
		if v, fl, ok := vm.arena.ObjectGetEntry(reOff, vm.atoms.lastIndex); ok && (fl&arena.PropFlagAccessor) == 0 {
			liVal = v
			gotLI = true
		}
	}
	if !gotLI {
		liVal, err = vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
		thisVal = vm.pinVals[pv]
		inputVal = vm.pinVals[pv+1]
		if err != nil {
			return value.Undefined(), err
		}
		reOff = thisVal.RefOffset()
	}
	var lastIndex int64
	if liVal.IsInt32() || liVal.IsFloat() {
		lastIndex = toLengthFromNumber(liVal)
	} else {
		lastIndex, err = vm.toLengthVal(liVal)
		thisVal = vm.pinVals[pv]
		inputVal = vm.pinVals[pv+1]
		if err != nil {
			return value.Undefined(), err
		}
		reOff = thisVal.RefOffset()
	}
	isGlobal := prog.ParsedFlags.Global
	isSticky := prog.ParsedFlags.Sticky
	useLastIndex := isGlobal || isSticky
	if !useLastIndex {
		lastIndex = 0
	}
	var inputSlice string
	var inputBytes []byte
	isASCII := false
	if inputVal.IsString() {
		inOff := inputVal.RefOffset()
		inputBytes = vm.arena.StringBytes(inOff)
		inputSlice = unsafeBytesString(inputBytes)
		_, isASCII = vm.arena.StringASCIILen(inOff)
	} else {
		inputSlice = input
	}
	if err := vm.chargeFuel(1 + uint64(len(inputSlice))/32); err != nil {
		return value.Undefined(), err
	}
	if len(inputSlice) > int(vm.memoryBudget())/2 {
		return value.Undefined(), libcm.ErrOutOfMemory
	}
	sc, scIdx := vm.acquireRegExpScratch()
	var u16 []uint16
	var relCache bool
	var inputLenU16 int
	if isASCII {
		inputLenU16 = len(inputBytes)
		defer vm.releaseRegExpScratchWithCache(scIdx, false)
	} else {
		var inOff uint32
		if inputVal.IsString() {
			inOff = inputVal.RefOffset()
		}
		u16, relCache = vm.decodeRegExpUTF16(inOff, inputVal.IsString(), inputSlice, sc)
		defer vm.releaseRegExpScratchWithCache(scIdx, relCache)
		inputLenU16 = len(u16)
	}
	setLastIndex := func(v value.Value) error {
		if hasLISlot && vm.arena.ObjectSetOwnSlotWritable(thisVal.RefOffset(), liSlot, vm.atoms.lastIndex, v) {
			return nil
		}
		if vm.arena.ObjectUpdateWritable(thisVal.RefOffset(), vm.atoms.lastIndex, v) {
			return nil
		}
		if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, v); err != nil {
			return err
		}
		thisVal = vm.pinVals[pv]
		inputVal = vm.pinVals[pv+1]
		return nil
	}
	if lastIndex > int64(inputLenU16) {
		if useLastIndex {
			if err := setLastIndex(value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Null(), nil
	}
	var caps []int
	var matched bool
	if isASCII {
		caps, matched, err = prog.FindIndexASCIIInto(inputBytes, int(lastIndex), isSticky, sc, vm.reScratch.chargeFuel, int(vm.memoryBudget()))
	} else {
		caps, matched, err = prog.FindIndexInto(u16, int(lastIndex), isSticky, sc, vm.reScratch.chargeFuel, int(vm.memoryBudget()))
	}
	if err != nil {
		if err == jsregexp.ErrOutOfFuel || err == libcm.ErrOutOfFuel || errors.Is(err, jsregexp.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfFuel) {
			return value.Undefined(), libcm.ErrOutOfFuel
		}
		if err == jsregexp.ErrBacktrackLimit || errors.Is(err, jsregexp.ErrBacktrackLimit) {
			return value.Undefined(), vm.throwNewError("RangeError", "Regular expression backtrack limit exceeded")
		}
		return value.Undefined(), err
	}
	if !matched {
		if useLastIndex {
			if err := setLastIndex(value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Null(), nil
	}
	if useLastIndex {
		if err := setLastIndex(value.NumberOrInt32(float64(caps[1]))); err != nil {
			return value.Undefined(), err
		}
	}
	return vm.buildMatchArray(prog, inputVal, input, inputLenU16, caps)
}

func (vm *VM) execRegExpTestUnmodified(reOff uint32, inVal value.Value, input string) (value.Value, bool, error) {
	liVal, ok := vm.isUnmodifiedRegExp(reOff, false)
	if !ok {
		return value.Undefined(), false, nil
	}
	prog, liSlot, hasLISlot, err := vm.getCompiledRegExpProgHot(reOff)
	if err != nil {
		return value.Undefined(), true, err
	}
	isGlobal := prog.ParsedFlags.Global
	isSticky := prog.ParsedFlags.Sticky
	useLastIndex := isGlobal || isSticky
	var lastIndex int64
	if useLastIndex {
		lastIndex = toLengthFromNumber(liVal)
	}
	var inputSlice string
	var inputBytes []byte
	isASCII := false
	if inVal.IsString() {
		inOff := inVal.RefOffset()
		inputBytes = vm.arena.StringBytes(inOff)
		inputSlice = unsafeBytesString(inputBytes)
		_, isASCII = vm.arena.StringASCIILen(inOff)
	} else {
		inputSlice = input
	}
	if err := vm.chargeFuel(1 + uint64(len(inputSlice))/32); err != nil {
		return value.Undefined(), true, err
	}
	if len(inputSlice) > int(vm.memoryBudget())/2 {
		return value.Undefined(), true, libcm.ErrOutOfMemory
	}
	sc, scIdx := vm.acquireRegExpScratch()
	var u16 []uint16
	var relCache bool
	var inputLenU16 int
	if isASCII {
		inputLenU16 = len(inputBytes)
		defer vm.releaseRegExpScratchWithCache(scIdx, false)
	} else {
		var inOff uint32
		if inVal.IsString() {
			inOff = inVal.RefOffset()
		}
		u16, relCache = vm.decodeRegExpUTF16(inOff, inVal.IsString(), inputSlice, sc)
		defer vm.releaseRegExpScratchWithCache(scIdx, relCache)
		inputLenU16 = len(u16)
	}
	setLI := func(v value.Value) {
		if hasLISlot && vm.arena.ObjectSetOwnSlotWritable(reOff, liSlot, vm.atoms.lastIndex, v) {
			return
		}
		vm.arena.ObjectUpdateWritable(reOff, vm.atoms.lastIndex, v)
	}
	if lastIndex > int64(inputLenU16) {
		if useLastIndex {
			setLI(value.Int32(0))
		}
		return value.Bool(false), true, nil
	}
	var caps []int
	var matched bool
	if isASCII {
		caps, matched, err = prog.FindIndexASCIIInto(inputBytes, int(lastIndex), isSticky, sc, vm.reScratch.chargeFuel, int(vm.memoryBudget()))
	} else {
		caps, matched, err = prog.FindIndexInto(u16, int(lastIndex), isSticky, sc, vm.reScratch.chargeFuel, int(vm.memoryBudget()))
	}
	if err != nil {
		if err == jsregexp.ErrOutOfFuel || err == libcm.ErrOutOfFuel || errors.Is(err, jsregexp.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfFuel) {
			return value.Undefined(), true, libcm.ErrOutOfFuel
		}
		if err == jsregexp.ErrBacktrackLimit || errors.Is(err, jsregexp.ErrBacktrackLimit) {
			return value.Undefined(), true, vm.throwNewError("RangeError", "Regular expression backtrack limit exceeded")
		}
		return value.Undefined(), true, err
	}
	if !matched {
		if useLastIndex {
			setLI(value.Int32(0))
		}
		return value.Bool(false), true, nil
	}
	if useLastIndex {
		setLI(value.NumberOrInt32(float64(caps[1])))
	}
	return value.Bool(true), true, nil
}

func (vm *VM) regExpExecVal(rx, inputVal value.Value) (value.Value, error) {
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, rx, inputVal)
	defer func() { vm.pinVals = vm.pinVals[:pv] }()

	var execAtom uint32
	var err error
	if vm.hot != nil {
		execAtom, err = vm.internHotAtom(&vm.hot.execAtom, &vm.hot.execEpoch, "exec")
	} else {
		execAtom, err = vm.internString("exec")
	}
	rx = vm.pinVals[pv]
	inputVal = vm.pinVals[pv+1]
	if err != nil {
		return value.Undefined(), err
	}
	execFn, err := vm.getPropertyAtom(rx, execAtom)
	rx = vm.pinVals[pv]
	inputVal = vm.pinVals[pv+1]
	if err != nil {
		return value.Undefined(), err
	}
	if vm.isCallable(execFn) {
		var argBuf [1]value.Value
		argBuf[0] = inputVal
		res, err := vm.callValue(execFn, rx, argBuf[:])
		if err != nil {
			return value.Undefined(), err
		}
		if !res.IsNull() && !res.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp exec method must return an object or null")
		}
		return res, nil
	}
	if !rx.IsObject() || vm.arena.CellKindOf(rx.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(rx.RefOffset())&objFlagRegExp) == 0 {
		return value.Undefined(), vm.throwNewError("TypeError", "RegExpExec called on non-RegExp without callable exec")
	}
	return vm.regExpBuiltinExecVal(rx, inputVal, "")
}

func (vm *VM) getSubstitutionUTF16(matched, str string, posU16 int, captures []string, hasCaptures []bool, namedCaptures value.Value, repl string) (string, error) {
	return vm.getSubstitutionUTF16Bounded(matched, str, utf16Len(str), posU16, captures, hasCaptures, namedCaptures, repl, vm.maxGoAllocBytes())
}

func sliceWTF8ByUTF16Fast(s string, sLenU16, startU16, endU16 int) string {
	if len(s) == sLenU16 {
		if startU16 < 0 {
			startU16 = 0
		}
		if endU16 > len(s) {
			endU16 = len(s)
		}
		if startU16 >= endU16 {
			return ""
		}
		return s[startU16:endU16]
	}
	return SliceWTF8ByUTF16(s, startU16, endU16)
}

func (vm *VM) getSubstitutionUTF16Bounded(matched, str string, strLenU16, posU16 int, captures []string, hasCaptures []bool, namedCaptures value.Value, repl string, maxBytes int) (string, error) {
	uNamed := vm.pinVal(&namedCaptures)
	defer uNamed()
	if maxBytes < 0 {
		maxBytes = 0
	}
	// Charge the replacement scan even for templates that emit no bytes.
	if err := vm.chargeFuel(1 + uint64(len(repl))/32); err != nil {
		return "", err
	}
	var out []byte
	noNamedEnd := false
	nCaps := len(captures)
	matchedLenU16 := -1
	appendChunk := func(chunk string) error {
		if len(chunk) > maxBytes-len(out) {
			return libcm.ErrOutOfMemory
		}
		if err := vm.chargeFuel(1 + uint64(len(chunk))/32); err != nil {
			return err
		}
		out = appendWTF8(out, chunk)
		return nil
	}
	appendByte := func(c byte) error {
		if 1 > maxBytes-len(out) {
			return libcm.ErrOutOfMemory
		}
		out = append(out, c)
		return nil
	}
	for i := 0; i < len(repl); i++ {
		if repl[i] != '$' || i+1 >= len(repl) {
			j := strings.IndexByte(repl[i+1:], '$')
			if j < 0 {
				if err := appendChunk(repl[i:]); err != nil {
					return "", err
				}
				break
			}
			if err := appendChunk(repl[i : i+1+j]); err != nil {
				return "", err
			}
			i += j
			continue
		}
		next := repl[i+1]
		switch {
		case next == '$':
			if err := appendByte('$'); err != nil {
				return "", err
			}
			i++
		case next == '&':
			if err := appendChunk(matched); err != nil {
				return "", err
			}
			i++
		case next == '`':
			if posU16 > maxBytes-len(out) {
				return "", libcm.ErrOutOfMemory
			}
			if len(str) != strLenU16 && posU16 > 0 {
				if err := vm.chargeFuel(1 + uint64(posU16)/64); err != nil {
					return "", err
				}
			}
			if err := appendChunk(sliceWTF8ByUTF16Fast(str, strLenU16, 0, posU16)); err != nil {
				return "", err
			}
			i++
		case next == '\'':
			if matchedLenU16 < 0 {
				if err := vm.chargeFuel(1 + uint64(len(matched))/32); err != nil {
					return "", err
				}
				matchedLenU16 = utf16Len(matched)
			}
			tailU16 := posU16 + matchedLenU16
			if tailU16 < strLenU16 {
				if strLenU16-tailU16 > maxBytes-len(out) {
					return "", libcm.ErrOutOfMemory
				}
				if len(str) != strLenU16 {
					if err := vm.chargeFuel(1 + uint64(strLenU16)/64); err != nil {
						return "", err
					}
				}
				if err := appendChunk(sliceWTF8ByUTF16Fast(str, strLenU16, tailU16, strLenU16)); err != nil {
					return "", err
				}
			}
			i++
		case next >= '0' && next <= '9':
			if i+2 < len(repl) && repl[i+2] >= '0' && repl[i+2] <= '9' {
				nn := int(next-'0')*10 + int(repl[i+2]-'0')
				if nn >= 1 && nn <= nCaps {
					if hasCaptures[nn-1] {
						if err := appendChunk(captures[nn-1]); err != nil {
							return "", err
						}
					}
					i += 2
					continue
				}
			}
			n := int(next - '0')
			if n >= 1 && n <= nCaps {
				if hasCaptures[n-1] {
					if err := appendChunk(captures[n-1]); err != nil {
						return "", err
					}
				}
				i++
			} else {
				if err := appendByte('$'); err != nil {
					return "", err
				}
			}
		case next == '<':
			if !namedCaptures.IsObject() || noNamedEnd {
				if err := appendChunk("$<"); err != nil {
					return "", err
				}
				i++
				continue
			}
			end := strings.IndexByte(repl[i+2:], '>')
			if end < 0 {
				// After an unsuccessful search no later $< can have a closing >.
				noNamedEnd = true
				if err := appendChunk("$<"); err != nil {
					return "", err
				}
				i++
				continue
			}
			gName := repl[i+2 : i+2+end]
			gVal, err := vm.getProp(namedCaptures, gName)
			if err != nil {
				return "", err
			}
			if !gVal.IsUndefined() {
				gs, err := vm.toStringVal(gVal)
				if err != nil {
					return "", err
				}
				if err := appendChunk(gs); err != nil {
					return "", err
				}
			}
			i += 2 + end
		default:
			if err := appendByte('$'); err != nil {
				return "", err
			}
		}
	}
	return string(out), nil
}

func (vm *VM) initRegExpStdlib() error {
	rp := vm.getWellKnown(wkRegExpProto)
	uRP := vm.pinOff(&rp)
	defer uRP()

	if err := vm.setGetter(rp, "source", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype.source called on non-object")
		}
		if thisVal.RefOffset() == vm.getWellKnown(wkRegExpProto) {
			sOff, err := vm.allocString("(?:)")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		}
		if !vm.isRegExpObj(thisVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype.source called on incompatible receiver")
		}
		sv, _ := vm.objectGetName(thisVal.RefOffset(), slotRegexSource)
		esc := escapeRegExpPattern(vm.toStringNoAlloc(sv))
		sOff, err := vm.allocString(esc)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setGetter(rp, "flags", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype.flags called on non-object")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		flagProps := [8]struct {
			name string
			ch   byte
		}{
			{"hasIndices", 'd'},
			{"global", 'g'},
			{"ignoreCase", 'i'},
			{"multiline", 'm'},
			{"dotAll", 's'},
			{"unicode", 'u'},
			{"unicodeSets", 'v'},
			{"sticky", 'y'},
		}
		var sb strings.Builder
		for _, fp := range flagProps {
			v, err := vm.getProp(thisVal, fp.name)
			if err != nil {
				return value.Undefined(), err
			}
			if vm.isTruthy(v) {
				sb.WriteByte(fp.ch)
			}
		}
		sOff, err := vm.allocString(sb.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}
	vm.reFlagsGetNativeID = int32(vm.nativeCount() - 1)

	regExpFlagGetters := []struct {
		name string
		ch   byte
	}{
		{"hasIndices", 'd'},
		{"global", 'g'},
		{"ignoreCase", 'i'},
		{"multiline", 'm'},
		{"dotAll", 's'},
		{"unicode", 'u'},
		{"unicodeSets", 'v'},
		{"sticky", 'y'},
	}
	for i, fg := range regExpFlagGetters {
		fg := fg
		if err := vm.setGetter(rp, fg.name, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype."+fg.name+" called on non-object")
			}
			if thisVal.RefOffset() == vm.getWellKnown(wkRegExpProto) {
				return value.Undefined(), nil
			}
			if !vm.isRegExpObj(thisVal.RefOffset()) {
				return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype."+fg.name+" called on incompatible receiver")
			}
			fv, _ := vm.arena.ObjectGet(thisVal.RefOffset(), vm.atoms.slotRegexFlags)
			if fv.IsString() {
				return value.Bool(bytes.IndexByte(vm.arena.StringBytes(fv.RefOffset()), fg.ch) >= 0), nil
			}
			return value.Bool(strings.IndexByte(vm.toStringNoAlloc(fv), fg.ch) >= 0), nil
		}); err != nil {
			return err
		}
		vm.reFlagGetNativeIDs[i] = int32(vm.nativeCount() - 1)
	}

	_ = vm.setMethod(rp, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype.toString requires that 'this' be an Object")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		srcVal, err := vm.getPropertyAtom(thisVal, vm.atoms.source)
		if err != nil {
			return value.Undefined(), err
		}
		src, err := vm.toStringVal(srcVal)
		if err != nil {
			return value.Undefined(), err
		}
		flgVal, err := vm.getPropertyAtom(thisVal, vm.atoms.flags)
		if err != nil {
			return value.Undefined(), err
		}
		flg, err := vm.toStringVal(flgVal)
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString("/" + src + "/" + flg)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})
	vm.collectionIDs.reTest = int32(vm.nativeCount())
	_ = vm.setMethodLen(rp, "test", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype.test called on non-object")
		}
		var inVal value.Value = value.Undefined()
		var input string
		if len(args) > 0 && args[0].IsString() {
			inVal = args[0]
		} else {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, thisVal)
			if len(args) > 0 {
				var err error
				input, err = vm.toStringVal(args[0])
				thisVal = vm.pinVals[pv]
				if err != nil {
					vm.pinVals = vm.pinVals[:pv]
					return value.Undefined(), err
				}
			} else {
				input = "undefined"
			}
			vm.pinVals = vm.pinVals[:pv]
		}

		// Strictly-guarded unmodified RegExp fast path: skips buildMatchArray and callValue.
		if res, ok, err := vm.execRegExpTestUnmodified(thisVal.RefOffset(), inVal, input); ok || err != nil {
			return res, err
		}

		// Full spec-compliant fallback path.
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, thisVal, inVal)
		defer func() { vm.pinVals = vm.pinVals[:pv] }()
		if !inVal.IsString() {
			inOff, err := vm.allocString(input)
			thisVal = vm.pinVals[pv]
			if err != nil {
				return value.Undefined(), err
			}
			inVal = value.StringRef(inOff)
			vm.pinVals[pv+1] = inVal
		}
		var execAtom uint32
		var err error
		if vm.hot != nil {
			execAtom, err = vm.internHotAtom(&vm.hot.execAtom, &vm.hot.execEpoch, "exec")
		} else {
			execAtom, err = vm.internString("exec")
		}
		thisVal = vm.pinVals[pv]
		inVal = vm.pinVals[pv+1]
		if err != nil {
			return value.Undefined(), err
		}
		execFn, err := vm.getPropertyAtom(thisVal, execAtom)
		thisVal = vm.pinVals[pv]
		inVal = vm.pinVals[pv+1]
		if err != nil {
			return value.Undefined(), err
		}
		if vm.isCallable(execFn) {
			var argBuf [1]value.Value
			argBuf[0] = inVal
			res, err := vm.callValue(execFn, thisVal, argBuf[:])
			if err != nil {
				return value.Undefined(), err
			}
			if !res.IsNull() && !res.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp exec method must return an object or null")
			}
			return value.Bool(!res.IsNull()), nil
		}
		res, err := vm.regExpBuiltinExecVal(thisVal, inVal, input)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(!res.IsNull()), nil
	})

	_ = vm.setMethodLen(rp, "exec", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || !vm.isRegExpObj(thisVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype.exec called on non-RegExp")
		}
		if len(args) > 0 && args[0].IsString() {
			return vm.regExpBuiltinExecVal(thisVal, args[0], "")
		}
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, thisVal)
		input := "undefined"
		if len(args) > 0 {
			var err error
			input, err = vm.toStringVal(args[0])
			thisVal = vm.pinVals[pv]
			if err != nil {
				vm.pinVals = vm.pinVals[:pv]
				return value.Undefined(), err
			}
		}
		vm.pinVals = vm.pinVals[:pv]
		return vm.regExpBuiltinExecVal(thisVal, value.Undefined(), input)
	})
	vm.reExecNativeID = int32(vm.nativeCount() - 1)

	if symMatch := vm.getWellKnown(wkSymMatch); symMatch != arena.NullOffset {
		uSym := vm.pinOff(&symMatch)
		matchFn, err := vm.registerNativeLen("[Symbol.match]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.match] called on non-object")
			}
			if len(args) > 0 && args[0].IsString() {
				if liVal, ok := vm.isUnmodifiedRegExp(thisVal.RefOffset(), true); ok {
					return vm.regExpSymbolMatchUnmodified(thisVal, args[0], liVal)
				}
			}
			uT := vm.pinVal(&thisVal)
			defer uT()
			var argVal value.Value = value.Undefined()
			if len(args) > 0 {
				argVal = args[0]
			}
			s, err := vm.toStringVal(argVal)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			sVal := value.StringRef(sOff)
			uS := vm.pinVal(&sVal)
			defer uS()
			flagsVal, err := vm.getProp(thisVal, "flags")
			if err != nil {
				return value.Undefined(), err
			}
			flagsStr, err := vm.toStringVal(flagsVal)
			if err != nil {
				return value.Undefined(), err
			}
			if strings.IndexByte(flagsStr, 'g') < 0 {
				return vm.regExpExecVal(thisVal, sVal)
			}
			fullUnicode := strings.IndexByte(flagsStr, 'u') >= 0 || strings.IndexByte(flagsStr, 'v') >= 0
			if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
			arrOff, err := vm.allocArray(0)
			if err != nil {
				return value.Undefined(), err
			}
			uA := vm.pinOff(&arrOff)
			defer uA()
			var u16 []uint16
			haveU16 := false
			for {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				res, err := vm.regExpExecVal(thisVal, sVal)
				if err != nil {
					return value.Undefined(), err
				}
				if res.IsNull() {
					if vm.arena.ArrayLen(arrOff) == 0 {
						return value.Null(), nil
					}
					return value.ObjectRef(arrOff), nil
				}
				uRes := vm.pinVal(&res)
				m0, err := vm.getElem(res, value.Int32(0))
				uRes()
				if err != nil {
					return value.Undefined(), err
				}
				mStr, err := vm.toStringVal(m0)
				if err != nil {
					return value.Undefined(), err
				}
				mOff, err := vm.allocString(mStr)
				if err != nil {
					return value.Undefined(), err
				}
				if _, err := vm.arrayPush(arrOff, value.StringRef(mOff)); err != nil {
					return value.Undefined(), err
				}
				if mStr == "" {
					liVal, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
					if err != nil {
						return value.Undefined(), err
					}
					thisIdx, err := vm.toLengthVal(liVal)
					if err != nil {
						return value.Undefined(), err
					}
					if !haveU16 {
						u16, _ = jsregexp.DecodeWTF8ToUTF16(vm.arena.ReadString(sVal.RefOffset()))
						haveU16 = true
					}
					var nextIdx int64
					if thisIdx >= int64(len(u16)) {
						nextIdx = thisIdx + 1
					} else {
						nextIdx = int64(jsregexp.AdvanceStringIndex(u16, int(thisIdx), fullUnicode))
					}
					if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.NumberOrInt32(float64(nextIdx))); err != nil {
						return value.Undefined(), err
					}
				}
			}
		})
		uSym()
		if err != nil {
			return err
		}
		vm.reSymMatchNativeID = int32(vm.nativeCount() - 1)
		if err := vm.objectDefineProp(rp, symMatch, value.ObjectRef(matchFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if symMatchAll := vm.getWellKnown(wkSymMatchAll); symMatchAll != arena.NullOffset {
		uSym := vm.pinOff(&symMatchAll)
		matchAllFn, err := vm.registerNativeLen("[Symbol.matchAll]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.matchAll] called on non-object")
			}
			uT := vm.pinVal(&thisVal)
			defer uT()
			var argVal value.Value = value.Undefined()
			if len(args) > 0 {
				argVal = args[0]
			}
			s, err := vm.toStringVal(argVal)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			sVal := value.StringRef(sOff)
			uS := vm.pinVal(&sVal)
			defer uS()

			ctor, _, err := vm.speciesConstructor(thisVal, value.ObjectRef(vm.getWellKnown(wkRegExpCtor)))
			if err != nil {
				return value.Undefined(), err
			}
			uC := vm.pinVal(&ctor)
			defer uC()

			flagsVal, err := vm.getProp(thisVal, "flags")
			if err != nil {
				return value.Undefined(), err
			}
			flagsStr, err := vm.toStringVal(flagsVal)
			if err != nil {
				return value.Undefined(), err
			}
			flagsOff, err := vm.allocString(flagsStr)
			if err != nil {
				return value.Undefined(), err
			}
			flagsArg := value.StringRef(flagsOff)
			uF := vm.pinVal(&flagsArg)
			defer uF()

			matcher, err := vm.constructValue(ctor, ctor, []value.Value{thisVal, flagsArg})
			if err != nil {
				return value.Undefined(), err
			}
			uM := vm.pinVal(&matcher)
			defer uM()

			liVal, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
			if err != nil {
				return value.Undefined(), err
			}
			lastIndex, err := vm.toLengthVal(liVal)
			if err != nil {
				return value.Undefined(), err
			}
			if err := vm.setPropertyAtom(matcher, vm.atoms.lastIndex, value.NumberOrInt32(float64(lastIndex))); err != nil {
				return value.Undefined(), err
			}

			global := strings.Contains(flagsStr, "g")
			fullUnicode := strings.Contains(flagsStr, "u") || strings.Contains(flagsStr, "v")
			stateArr, err := vm.allocArray(3)
			if err != nil {
				return value.Undefined(), err
			}
			uSA := vm.pinOff(&stateArr)
			defer uSA()
			_ = vm.arraySet(stateArr, 0, sVal)
			_ = vm.arraySet(stateArr, 1, value.Bool(global))
			_ = vm.arraySet(stateArr, 2, value.Bool(fullUnicode))
			return vm.newIteratorObject(iterKindRegExpMatchAll, matcher, 0, value.ObjectRef(stateArr))
		})
		uSym()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(rp, symMatchAll, value.ObjectRef(matchAllFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if symSearch := vm.getWellKnown(wkSymSearch); symSearch != arena.NullOffset {
		uSym := vm.pinOff(&symSearch)
		searchFn, err := vm.registerNativeLen("[Symbol.search]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.search] called on non-object")
			}
			uT := vm.pinVal(&thisVal)
			defer uT()
			var argVal value.Value = value.Undefined()
			if len(args) > 0 {
				argVal = args[0]
			}
			s, err := vm.toStringVal(argVal)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			sVal := value.StringRef(sOff)
			uS := vm.pinVal(&sVal)
			defer uS()

			prevLI, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
			if err != nil {
				return value.Undefined(), err
			}
			uPrev := vm.pinVal(&prevLI)
			defer uPrev()
			if !vm.sameValue(prevLI, value.Int32(0)) {
				if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
					return value.Undefined(), err
				}
			}

			res, err := vm.regExpExecVal(thisVal, sVal)
			if err != nil {
				return value.Undefined(), err
			}
			uRes := vm.pinVal(&res)
			defer uRes()

			curLI, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
			if err != nil {
				return value.Undefined(), err
			}
			if !vm.sameValue(curLI, prevLI) {
				if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, prevLI); err != nil {
					return value.Undefined(), err
				}
			}
			if res.IsNull() {
				return value.Int32(-1), nil
			}
			idxAtom, err := vm.internString("index")
			if err != nil {
				return value.Undefined(), err
			}
			return vm.getPropertyAtom(res, idxAtom)
		})
		uSym()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(rp, symSearch, value.ObjectRef(searchFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if symReplace := vm.getWellKnown(wkSymReplace); symReplace != arena.NullOffset {
		uSym := vm.pinOff(&symReplace)
		replaceFn, err := vm.registerNativeLen("[Symbol.replace]", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.replace] called on non-object")
			}
			var strArg, replArg value.Value = value.Undefined(), value.Undefined()
			if len(args) > 0 {
				strArg = args[0]
			}
			if len(args) > 1 {
				replArg = args[1]
			}
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, thisVal, replArg, value.Undefined(), value.Undefined(), value.Undefined()) // pv:this, pv+1:replArg, pv+2:sVal, pv+3:res, pv+4:namedCaps
			defer func() { vm.pinVals = vm.pinVals[:pv] }()

			var sVal value.Value
			if strArg.IsString() {
				sVal = strArg
				vm.pinVals[pv+2] = sVal
			} else {
				s, err := vm.toStringVal(strArg)
				thisVal = vm.pinVals[pv]
				replArg = vm.pinVals[pv+1]
				if err != nil {
					return value.Undefined(), err
				}
				sOff, err := vm.allocString(s)
				thisVal = vm.pinVals[pv]
				replArg = vm.pinVals[pv+1]
				if err != nil {
					return value.Undefined(), err
				}
				sVal = value.StringRef(sOff)
				vm.pinVals[pv+2] = sVal
			}

			functionalReplace := vm.isCallable(replArg)
			var replStr string
			var replHasDollar bool
			if !functionalReplace {
				if replArg.IsString() {
					replHasDollar = bytes.IndexByte(vm.arena.StringBytes(replArg.RefOffset()), '$') >= 0
				} else {
					var err error
					replStr, err = vm.toStringVal(replArg)
					thisVal = vm.pinVals[pv]
					replArg = vm.pinVals[pv+1]
					sVal = vm.pinVals[pv+2]
					if err != nil {
						return value.Undefined(), err
					}
					replHasDollar = strings.IndexByte(replStr, '$') >= 0
				}
			}

			// Strictly-guarded unmodified RegExp fast path (non-functional, no '$' substitution).
			if !functionalReplace && !replHasDollar {
				if liVal, ok := vm.isUnmodifiedRegExp(thisVal.RefOffset(), true); ok {
					return vm.regExpSymbolReplaceUnmodified(thisVal, sVal, replArg, replStr, liVal)
				}
			}

			// Full spec-compliant fallback path.
			if !functionalReplace && replArg.IsString() {
				replStr = vm.arena.ReadString(replArg.RefOffset())
			}

			flagsVal, err := vm.getPropertyAtom(thisVal, vm.atoms.flags)
			thisVal = vm.pinVals[pv]
			replArg = vm.pinVals[pv+1]
			sVal = vm.pinVals[pv+2]
			if err != nil {
				return value.Undefined(), err
			}
			flagsStr, err := vm.toStringVal(flagsVal)
			thisVal = vm.pinVals[pv]
			replArg = vm.pinVals[pv+1]
			sVal = vm.pinVals[pv+2]
			if err != nil {
				return value.Undefined(), err
			}
			global := strings.IndexByte(flagsStr, 'g') >= 0
			fullUnicode := false
			if global {
				fullUnicode = strings.IndexByte(flagsStr, 'u') >= 0 || strings.IndexByte(flagsStr, 'v') >= 0
				if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
					return value.Undefined(), err
				}
				thisVal = vm.pinVals[pv]
				replArg = vm.pinVals[pv+1]
				sVal = vm.pinVals[pv+2]
			}

			resArrOff, err := vm.allocArray(0)
			thisVal = vm.pinVals[pv]
			replArg = vm.pinVals[pv+1]
			sVal = vm.pinVals[pv+2]
			if err != nil {
				return value.Undefined(), err
			}
			po := len(vm.pinOffs)
			vm.pinOffs = append(vm.pinOffs, resArrOff, arena.NullOffset, arena.NullOffset, arena.NullOffset) // po:resArrOff, po+1:idxAtom, po+2:grpAtom, po+3:capArrOff
			defer func() { vm.pinOffs = vm.pinOffs[:po] }()

			var u16 []uint16
			haveU16 := false
			for {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				res, err := vm.regExpExecVal(thisVal, sVal)
				thisVal = vm.pinVals[pv]
				replArg = vm.pinVals[pv+1]
				sVal = vm.pinVals[pv+2]
				resArrOff = vm.pinOffs[po]
				if err != nil {
					return value.Undefined(), err
				}
				if res.IsNull() {
					break
				}
				vm.pinVals[pv+3] = res
				_, err = vm.arrayPush(resArrOff, res)
				thisVal = vm.pinVals[pv]
				replArg = vm.pinVals[pv+1]
				sVal = vm.pinVals[pv+2]
				res = vm.pinVals[pv+3]
				resArrOff = vm.pinOffs[po]
				if err != nil {
					return value.Undefined(), err
				}
				if !global {
					break
				}
				m0, err := vm.getElem(res, value.Int32(0))
				thisVal = vm.pinVals[pv]
				replArg = vm.pinVals[pv+1]
				sVal = vm.pinVals[pv+2]
				resArrOff = vm.pinOffs[po]
				vm.pinVals[pv+3] = value.Undefined()
				if err != nil {
					return value.Undefined(), err
				}
				mStr, err := vm.toStringVal(m0)
				thisVal = vm.pinVals[pv]
				replArg = vm.pinVals[pv+1]
				sVal = vm.pinVals[pv+2]
				resArrOff = vm.pinOffs[po]
				if err != nil {
					return value.Undefined(), err
				}
				if mStr == "" {
					liVal, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
					thisVal = vm.pinVals[pv]
					replArg = vm.pinVals[pv+1]
					sVal = vm.pinVals[pv+2]
					resArrOff = vm.pinOffs[po]
					if err != nil {
						return value.Undefined(), err
					}
					thisIdx, err := vm.toLengthVal(liVal)
					thisVal = vm.pinVals[pv]
					replArg = vm.pinVals[pv+1]
					sVal = vm.pinVals[pv+2]
					resArrOff = vm.pinOffs[po]
					if err != nil {
						return value.Undefined(), err
					}
					if !haveU16 {
						u16, _ = jsregexp.DecodeWTF8ToUTF16(vm.arena.ReadString(sVal.RefOffset()))
						haveU16 = true
					}
					var nextIdx int64
					if thisIdx >= int64(len(u16)) {
						nextIdx = thisIdx + 1
					} else {
						nextIdx = int64(jsregexp.AdvanceStringIndex(u16, int(thisIdx), fullUnicode))
					}
					if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.NumberOrInt32(float64(nextIdx))); err != nil {
						return value.Undefined(), err
					}
					thisVal = vm.pinVals[pv]
					replArg = vm.pinVals[pv+1]
					sVal = vm.pinVals[pv+2]
					resArrOff = vm.pinOffs[po]
				}
			}
			vm.pinVals[pv+3] = value.Undefined()

			srcStr := vm.arena.ReadString(sVal.RefOffset())
			srcLenU16 := utf16Len(srcStr)
			nextSrcPos := 0
			var out []byte
			var idxAtom, grpAtom uint32
			if vm.hot != nil {
				idxAtom, err = vm.internHotAtom(&vm.hot.indexAtom, &vm.hot.indexEpoch, "index")
			} else {
				idxAtom, err = vm.internString("index")
			}
			if err != nil {
				return value.Undefined(), err
			}
			vm.pinOffs[po+1] = idxAtom
			if vm.hot != nil {
				grpAtom, err = vm.internHotAtom(&vm.hot.groupsAtom, &vm.hot.groupsEpoch, "groups")
			} else {
				grpAtom, err = vm.internString("groups")
			}
			if err != nil {
				return value.Undefined(), err
			}
			vm.pinOffs[po+2] = grpAtom
			replArg = vm.pinVals[pv+1]
			sVal = vm.pinVals[pv+2]
			resArrOff = vm.pinOffs[po]
			idxAtom = vm.pinOffs[po+1]

			nResults := vm.arena.ArrayLen(resArrOff)
			for ri := uint32(0); ri < nResults; ri++ {
				res := vm.arena.ArrayGet(resArrOff, ri)
				vm.pinVals[pv+3] = res

				lenVal, err := vm.getPropertyAtom(res, vm.atoms.length)
				res = vm.pinVals[pv+3]
				if err != nil {
					return value.Undefined(), err
				}
				resLen, err := vm.toLengthVal(lenVal)
				res = vm.pinVals[pv+3]
				if err != nil {
					return value.Undefined(), err
				}
				nCaptures := resLen - 1
				if nCaptures < 0 {
					nCaptures = 0
				}
				// Do not silently omit captures: that changes observable property
				// accesses and replacer arguments. Fail explicitly before allocating
				// the capture array when the implementation limit is exceeded.
				if nCaptures > 10000 {
					return value.Undefined(), vm.throwNewError("RangeError", "RegExp replacement capture limit exceeded")
				}

				m0, err := vm.getElem(res, value.Int32(0))
				res = vm.pinVals[pv+3]
				if err != nil {
					return value.Undefined(), err
				}
				matched, err := vm.toStringVal(m0)
				res = vm.pinVals[pv+3]
				idxAtom = vm.pinOffs[po+1]
				if err != nil {
					return value.Undefined(), err
				}
				matchLenU16 := utf16Len(matched)

				posVal, err := vm.getPropertyAtom(res, idxAtom)
				res = vm.pinVals[pv+3]
				if err != nil {
					return value.Undefined(), err
				}
				posF, err := vm.toIntegerOrInfinity(posVal)
				res = vm.pinVals[pv+3]
				if err != nil {
					return value.Undefined(), err
				}
				pos := 0
				if posF > float64(srcLenU16) {
					pos = srcLenU16
				} else if posF > 0 {
					pos = int(posF)
				}

				capArrOff, err := vm.allocArray(uint32(nCaptures))
				res = vm.pinVals[pv+3]
				if err != nil {
					return value.Undefined(), err
				}
				vm.pinOffs[po+3] = capArrOff
				for ci := int64(1); ci <= nCaptures; ci++ {
					cv, err := vm.getElem(res, value.NumberOrInt32(float64(ci)))
					res = vm.pinVals[pv+3]
					capArrOff = vm.pinOffs[po+3]
					if err != nil {
						return value.Undefined(), err
					}
					if !cv.IsUndefined() {
						vm.pinVals[pv+4] = cv
						cs, err := vm.toStringVal(cv)
						res = vm.pinVals[pv+3]
						capArrOff = vm.pinOffs[po+3]
						vm.pinVals[pv+4] = value.Undefined()
						if err != nil {
							return value.Undefined(), err
						}
						csOff, err := vm.allocString(cs)
						res = vm.pinVals[pv+3]
						capArrOff = vm.pinOffs[po+3]
						if err != nil {
							return value.Undefined(), err
						}
						cv = value.StringRef(csOff)
					}
					if _, err := vm.arrayPush(capArrOff, cv); err != nil {
						return value.Undefined(), err
					}
					res = vm.pinVals[pv+3]
					capArrOff = vm.pinOffs[po+3]
				}

				grpAtom = vm.pinOffs[po+2]
				namedCaps, err := vm.getPropertyAtom(res, grpAtom)
				replArg = vm.pinVals[pv+1]
				sVal = vm.pinVals[pv+2]
				res = vm.pinVals[pv+3]
				capArrOff = vm.pinOffs[po+3]
				if err != nil {
					return value.Undefined(), err
				}
				vm.pinVals[pv+4] = namedCaps

				var replacement string
				if functionalReplace {
					mOff, err := vm.allocString(matched)
					replArg = vm.pinVals[pv+1]
					sVal = vm.pinVals[pv+2]
					namedCaps = vm.pinVals[pv+4]
					capArrOff = vm.pinOffs[po+3]
					if err != nil {
						return value.Undefined(), err
					}
					cbArgs := make([]value.Value, 0, int(nCaptures)+4)
					cbArgs = append(cbArgs, value.StringRef(mOff))
					for ci := uint32(0); ci < uint32(nCaptures); ci++ {
						cbArgs = append(cbArgs, vm.arena.ArrayGet(capArrOff, ci))
					}
					cbArgs = append(cbArgs, value.Int32(int32(pos)), sVal)
					if !namedCaps.IsUndefined() {
						cbArgs = append(cbArgs, namedCaps)
					}
					retVal, err := vm.callValue(replArg, value.Undefined(), cbArgs)
					if err != nil {
						return value.Undefined(), err
					}
					replacement, err = vm.toStringVal(retVal)
					if err != nil {
						return value.Undefined(), err
					}
				} else {
					if !namedCaps.IsUndefined() {
						namedCaps, err = vm.toObject(namedCaps)
						if err != nil {
							return value.Undefined(), err
						}
						vm.pinVals[pv+4] = namedCaps
						capArrOff = vm.pinOffs[po+3]
					}
					caps := make([]string, nCaptures)
					hasCaps := make([]bool, nCaptures)
					for ci := uint32(0); ci < uint32(nCaptures); ci++ {
						cv := vm.arena.ArrayGet(capArrOff, ci)
						if !cv.IsUndefined() {
							caps[ci] = vm.arena.ReadString(cv.RefOffset())
							hasCaps[ci] = true
						}
					}
					subMax := vm.maxGoAllocBytes()
					if pos >= nextSrcPos {
						subMax -= len(out)
					}
					replacement, err = vm.getSubstitutionUTF16Bounded(matched, srcStr, srcLenU16, pos, caps, hasCaps, namedCaps, replStr, subMax)
					if err != nil {
						return value.Undefined(), err
					}
				}
				vm.pinVals[pv+4] = value.Undefined()
				vm.pinVals[pv+3] = value.Undefined()
				vm.pinOffs[po+3] = arena.NullOffset
				replArg = vm.pinVals[pv+1]
				sVal = vm.pinVals[pv+2]
				resArrOff = vm.pinOffs[po]
				idxAtom = vm.pinOffs[po+1]
				grpAtom = vm.pinOffs[po+2]

				if pos >= nextSrcPos {
					maxBytes := vm.maxGoAllocBytes()
					if pos-nextSrcPos > maxBytes-len(out) {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					if len(srcStr) != srcLenU16 && pos > nextSrcPos {
						if err := vm.chargeFuel(1 + uint64(pos)/64); err != nil {
							return value.Undefined(), err
						}
					}
					prefix := sliceWTF8ByUTF16Fast(srcStr, srcLenU16, nextSrcPos, pos)
					if len(prefix) > maxBytes-len(out) {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					out = appendWTF8(out, prefix)
					if len(replacement) > maxBytes-len(out) {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					if err := vm.chargeFuel(1 + uint64(len(prefix)+len(replacement))/32); err != nil {
						return value.Undefined(), err
					}
					out = appendWTF8(out, replacement)
					nextSrcPos = pos + matchLenU16
				}
			}
			if nextSrcPos < srcLenU16 {
				maxBytes := vm.maxGoAllocBytes()
				if srcLenU16-nextSrcPos > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				tail := sliceWTF8ByUTF16Fast(srcStr, srcLenU16, nextSrcPos, srcLenU16)
				if len(tail) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(tail))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, tail)
			}
			outOff, err := vm.allocString(string(out))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(outOff), nil
		})
		uSym()
		if err != nil {
			return err
		}
		vm.reSymReplaceNativeID = int32(vm.nativeCount() - 1)
		if err := vm.objectDefineProp(rp, symReplace, value.ObjectRef(replaceFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if symSplit := vm.getWellKnown(wkSymSplit); symSplit != arena.NullOffset {
		uSym := vm.pinOff(&symSplit)
		splitFn, err := vm.registerNativeLen("[Symbol.split]", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.split] called on non-object")
			}
			uT := vm.pinVal(&thisVal)
			defer uT()
			var strArg value.Value = value.Undefined()
			if len(args) > 0 {
				strArg = args[0]
			}
			s, err := vm.toStringVal(strArg)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			sVal := value.StringRef(sOff)
			uS := vm.pinVal(&sVal)
			defer uS()

			ctor, _, err := vm.speciesConstructor(thisVal, value.ObjectRef(vm.getWellKnown(wkRegExpCtor)))
			if err != nil {
				return value.Undefined(), err
			}
			uCtor := vm.pinVal(&ctor)
			defer uCtor()

			flagsVal, err := vm.getProp(thisVal, "flags")
			if err != nil {
				return value.Undefined(), err
			}
			flagsStr, err := vm.toStringVal(flagsVal)
			if err != nil {
				return value.Undefined(), err
			}
			unicodeMatching := strings.Contains(flagsStr, "u") || strings.Contains(flagsStr, "v")
			newFlags := flagsStr
			if !strings.Contains(newFlags, "y") {
				newFlags += "y"
			}
			nfOff, err := vm.allocString(newFlags)
			if err != nil {
				return value.Undefined(), err
			}
			nfVal := value.StringRef(nfOff)
			uNF := vm.pinVal(&nfVal)
			defer uNF()

			splitter, err := vm.constructValue(ctor, ctor, []value.Value{thisVal, nfVal})
			if err != nil {
				return value.Undefined(), err
			}
			uSp := vm.pinVal(&splitter)
			defer uSp()

			arrOff, err := vm.allocArray(0)
			if err != nil {
				return value.Undefined(), err
			}
			uArr := vm.pinOff(&arrOff)
			defer uArr()

			lim := uint32(0xFFFFFFFF)
			if len(args) > 1 && !args[1].IsUndefined() {
				lf, err := vm.toNumberVal(args[1])
				if err != nil {
					return value.Undefined(), err
				}
				if math.IsNaN(lf) || math.IsInf(lf, 0) || lf == 0 {
					lim = 0
				} else {
					lim = uint32(int64(math.Trunc(lf)))
				}
			}
			if lim == 0 {
				return value.ObjectRef(arrOff), nil
			}

			srcStr := vm.arena.ReadString(sVal.RefOffset())
			u16, _ := jsregexp.DecodeWTF8ToUTF16(srcStr)
			sizeU16 := int64(len(u16))
			if sizeU16 == 0 {
				z, err := vm.regExpExecVal(splitter, sVal)
				if err != nil {
					return value.Undefined(), err
				}
				if !z.IsNull() {
					return value.ObjectRef(arrOff), nil
				}
				if _, err := vm.arrayPush(arrOff, sVal); err != nil {
					return value.Undefined(), err
				}
				return value.ObjectRef(arrOff), nil
			}

			var arrLen uint32
			p := int64(0)
			q := int64(0)
			for q < sizeU16 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				if err := vm.setPropertyAtom(splitter, vm.atoms.lastIndex, value.NumberOrInt32(float64(q))); err != nil {
					return value.Undefined(), err
				}
				z, err := vm.regExpExecVal(splitter, sVal)
				if err != nil {
					return value.Undefined(), err
				}
				if z.IsNull() {
					q = int64(jsregexp.AdvanceStringIndex(u16, int(q), unicodeMatching))
					continue
				}
				uZ := vm.pinVal(&z)
				liVal, err := vm.getPropertyAtom(splitter, vm.atoms.lastIndex)
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				e, err := vm.toLengthVal(liVal)
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				if e > sizeU16 {
					e = sizeU16
				}
				if e == p {
					uZ()
					q = int64(jsregexp.AdvanceStringIndex(u16, int(q), unicodeMatching))
					continue
				}
				curSrc := vm.arena.ReadString(sVal.RefOffset())
				subOff, err := vm.allocString(SliceWTF8ByUTF16(curSrc, int(p), int(q)))
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				if _, err := vm.arrayPush(arrOff, value.StringRef(subOff)); err != nil {
					uZ()
					return value.Undefined(), err
				}
				arrLen++
				if arrLen == lim {
					uZ()
					return value.ObjectRef(arrOff), nil
				}
				p = e

				lenVal, err := vm.getPropertyAtom(z, vm.atoms.length)
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				zLen, err := vm.toLengthVal(lenVal)
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				numCaps := zLen - 1
				if numCaps < 0 {
					numCaps = 0
				}
				for i := int64(1); i <= numCaps; i++ {
					capVal, err := vm.getElem(z, value.NumberOrInt32(float64(i)))
					if err != nil {
						uZ()
						return value.Undefined(), err
					}
					uCap := vm.pinVal(&capVal)
					_, err = vm.arrayPush(arrOff, capVal)
					uCap()
					if err != nil {
						uZ()
						return value.Undefined(), err
					}
					arrLen++
					if arrLen == lim {
						uZ()
						return value.ObjectRef(arrOff), nil
					}
				}
				uZ()
				q = p
			}

			curSrc := vm.arena.ReadString(sVal.RefOffset())
			tailOff, err := vm.allocString(SliceWTF8ByUTF16(curSrc, int(p), int(sizeU16)))
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(tailOff)); err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(arrOff), nil
		})
		uSym()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(rp, symSplit, value.ObjectRef(splitFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	ctorOff, err := vm.registerNativeCtor("RegExp", 2, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		pat := ""
		flags := ""
		flagsUndefined := len(args) < 2 || args[1].IsUndefined()
		if len(args) > 0 && !args[0].IsUndefined() {
			uA0 := vm.pinVal(&args[0])
			var uA1 func()
			if len(args) > 1 {
				uA1 = vm.pinVal(&args[1])
			}
			isRE, err := vm.isRegExpVal(args[0])
			if err != nil {
				if uA1 != nil {
					uA1()
				}
				uA0()
				return value.Undefined(), err
			}
			if isRE && !isNew && flagsUndefined {
				ctorProp, err := vm.getPropertyAtom(args[0], vm.atoms.constructor)
				if err != nil {
					if uA1 != nil {
						uA1()
					}
					uA0()
					return value.Undefined(), err
				}
				if ctorProp.IsObject() && ctorProp.RefOffset() == vm.getWellKnown(wkRegExpCtor) {
					ret := args[0]
					if uA1 != nil {
						uA1()
					}
					uA0()
					return ret, nil
				}
			}
			if args[0].IsObject() && vm.isRegExpObj(args[0].RefOffset()) {
				sv, _ := vm.objectGetName(args[0].RefOffset(), slotRegexSource)
				fv, _ := vm.objectGetName(args[0].RefOffset(), slotRegexFlags)
				pat = vm.toStringNoAlloc(sv)
				flags = vm.toStringNoAlloc(fv)
			} else if isRE {
				sv, err := vm.getPropertyAtom(args[0], vm.atoms.source)
				if err != nil {
					if uA1 != nil {
						uA1()
					}
					uA0()
					return value.Undefined(), err
				}
				if !sv.IsUndefined() {
					pat, err = vm.toStringVal(sv)
					if err != nil {
						if uA1 != nil {
							uA1()
						}
						uA0()
						return value.Undefined(), err
					}
				}
				if flagsUndefined {
					fv, err := vm.getPropertyAtom(args[0], vm.atoms.flags)
					if err != nil {
						if uA1 != nil {
							uA1()
						}
						uA0()
						return value.Undefined(), err
					}
					if !fv.IsUndefined() {
						flags, err = vm.toStringVal(fv)
						if err != nil {
							if uA1 != nil {
								uA1()
							}
							uA0()
							return value.Undefined(), err
						}
					}
				}
			} else {
				var err error
				pat, err = vm.toStringVal(args[0])
				if err != nil {
					if uA1 != nil {
						uA1()
					}
					uA0()
					return value.Undefined(), err
				}
			}
			if uA1 != nil {
				uA1()
			}
			uA0()
		}
		if !flagsUndefined {
			var err error
			flags, err = vm.toStringVal(args[1])
			if err != nil {
				return value.Undefined(), err
			}
		}
		return vm.newRegExpObject(pat, flags)
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkRegExpCtor, ctorOff)
	uC := vm.pinOff(&ctorOff)
	defer uC()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkRegExpProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkRegExpProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "escape", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsString() {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.escape requires a string argument")
		}
		s := vm.arena.ReadString(args[0].RefOffset())
		var sb strings.Builder
		sb.Grow(len(s))
		const hexDigits = "0123456789abcdef"
		writeHex2 := func(b byte) {
			sb.WriteString(`\x`)
			sb.WriteByte(hexDigits[b>>4])
			sb.WriteByte(hexDigits[b&0x0f])
		}
		writeUnicode4 := func(u uint16) {
			sb.WriteString(`\u`)
			sb.WriteByte(hexDigits[(u>>12)&0x0f])
			sb.WriteByte(hexDigits[(u>>8)&0x0f])
			sb.WriteByte(hexDigits[(u>>4)&0x0f])
			sb.WriteByte(hexDigits[u&0x0f])
		}
		for pos := 0; pos < len(s); {
			r, sz := decodeWTF8Unit(s, pos)
			isFirst := pos == 0
			pos += sz
			if isFirst && ((r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')) {
				writeHex2(byte(r))
				continue
			}
			switch r {
			case '^', '$', '\\', '.', '*', '+', '?', '(', ')', '[', ']', '{', '}', '|', '/':
				sb.WriteByte('\\')
				sb.WriteByte(byte(r))
			case '\t':
				sb.WriteString(`\t`)
			case '\n':
				sb.WriteString(`\n`)
			case '\v':
				sb.WriteString(`\v`)
			case '\f':
				sb.WriteString(`\f`)
			case '\r':
				sb.WriteString(`\r`)
			case ',', '-', '=', '<', '>', '#', '&', '!', '%', ':', ';', '@', '~', '\'', '`', '"', 0x0020, 0x00A0:
				writeHex2(byte(r))
			case 0xFEFF, 0x2028, 0x2029:
				writeUnicode4(uint16(r))
			default:
				if (r >= 0xD800 && r <= 0xDFFF) || unicode.Is(unicode.Zs, r) {
					if r <= 0xFF {
						writeHex2(byte(r))
					} else if r <= 0xFFFF {
						writeUnicode4(uint16(r))
					} else {
						r1, r2 := utf16.EncodeRune(r)
						writeUnicode4(uint16(r1))
						writeUnicode4(uint16(r2))
					}
				} else {
					sb.WriteRune(r)
				}
			}
		}
		sOff, err := vm.allocString(sb.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}
	return vm.defineGlobal("RegExp", value.ObjectRef(ctorOff))
}

// ---- Date (Host-Seeded Deterministic Clock) ----

func makeUTCDateMsRaw(y, m, d, h, min, sec, ms float64) float64 {
	ym := y + math.Floor(m/12)
	mn := int(m - math.Floor(m/12)*12)
	if mn < 0 {
		mn += 12
	}
	dayFromYear := func(yr float64) float64 {
		return 365*(yr-1970) + math.Floor((yr-1969)/4) - math.Floor((yr-1901)/100) + math.Floor((yr-1601)/400)
	}
	var monthDays = [12]float64{0, 31, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334}
	day := dayFromYear(ym) + monthDays[mn]
	if mn >= 2 && dayFromYear(ym+1)-dayFromYear(ym) == 366 {
		day++
	}
	day += d - 1
	makeTime := ((h*3600000 + min*60000) + sec*1000) + ms
	return day*86400000 + makeTime
}

func formatJSYear(y int) string {
	if y < 0 {
		return fmt.Sprintf("-%04d", -y)
	}
	return fmt.Sprintf("%04d", y)
}

func formatToDateString(ms float64) string {
	if math.IsNaN(ms) || math.IsInf(ms, 0) || math.Abs(ms) > 8.64e15 {
		return "Invalid Date"
	}
	t := time.UnixMilli(int64(ms))
	return fmt.Sprintf("%s %s %02d %s %s",
		t.Format("Mon"), t.Format("Jan"), t.Day(), formatJSYear(t.Year()),
		t.Format("15:04:05 GMT-0700 (MST)"))
}

func parseJSISODate(s string, timeClip func(float64) float64) (float64, bool) {
	pos := 0
	parseDigits := func(n int) (int, bool) {
		if pos+n > len(s) {
			return 0, false
		}
		v := 0
		for i := 0; i < n; i++ {
			c := s[pos+i]
			if c < '0' || c > '9' {
				return 0, false
			}
			v = v*10 + int(c-'0')
		}
		pos += n
		return v, true
	}

	var year int
	if pos < len(s) && (s[pos] == '+' || s[pos] == '-') {
		neg := s[pos] == '-'
		pos++
		y, ok := parseDigits(6)
		if !ok {
			return 0, false
		}
		if neg && y == 0 {
			return math.NaN(), true
		}
		if neg {
			year = -y
		} else {
			year = y
		}
	} else {
		y, ok := parseDigits(4)
		if !ok {
			return 0, false
		}
		year = y
	}

	month, day := 1, 1
	if pos < len(s) && s[pos] == '-' {
		pos++
		m, ok := parseDigits(2)
		if !ok || m < 1 || m > 12 {
			return math.NaN(), true
		}
		month = m
		if pos < len(s) && s[pos] == '-' {
			pos++
			d, ok := parseDigits(2)
			if !ok || d < 1 || d > 31 {
				return math.NaN(), true
			}
			day = d
		}
	}

	hasTime := false
	hour, min, sec, ms := 0, 0, 0, 0
	if pos < len(s) && s[pos] == 'T' {
		hasTime = true
		pos++
		h, ok := parseDigits(2)
		if !ok || pos >= len(s) || s[pos] != ':' {
			return math.NaN(), true
		}
		pos++
		m, ok := parseDigits(2)
		if !ok {
			return math.NaN(), true
		}
		hour, min = h, m
		if pos < len(s) && s[pos] == ':' {
			pos++
			sc, ok := parseDigits(2)
			if !ok {
				return math.NaN(), true
			}
			sec = sc
			if pos < len(s) && s[pos] == '.' {
				pos++
				fDigits := 0
				mul := 100
				for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
					if mul > 0 {
						ms += int(s[pos]-'0') * mul
						mul /= 10
					}
					pos++
					fDigits++
				}
				if fDigits == 0 {
					return math.NaN(), true
				}
			}
		}
		if hour > 24 || min > 59 || sec > 59 || (hour == 24 && (min != 0 || sec != 0 || ms != 0)) {
			return math.NaN(), true
		}
	}

	hasZone := !hasTime
	tzOffsetMs := 0.0
	if pos < len(s) {
		switch s[pos] {
		case 'Z':
			pos++
			hasZone = true
			tzOffsetMs = 0
		case '+', '-':
			if !hasTime {
				return math.NaN(), true
			}
			sign := 1
			if s[pos] == '-' {
				sign = -1
			}
			pos++
			tzH, ok := parseDigits(2)
			if !ok || pos >= len(s) || s[pos] != ':' {
				return math.NaN(), true
			}
			pos++
			tzM, ok := parseDigits(2)
			if !ok || tzH > 23 || tzM > 59 {
				return math.NaN(), true
			}
			hasZone = true
			tzOffsetMs = float64(sign*(tzH*3600+tzM*60)) * 1000
		default:
			return 0, false
		}
	}
	if pos != len(s) {
		return 0, false
	}

	if hasZone {
		raw := makeUTCDateMsRaw(float64(year), float64(month-1), float64(day), float64(hour), float64(min), float64(sec), float64(ms)) - tzOffsetMs
		return timeClip(raw), true
	}
	if math.Abs(float64(year)) > 300000 {
		return math.NaN(), true
	}
	t := time.Date(year, time.Month(month), day, hour, min, sec, ms*1e6, time.Local)
	return timeClip(float64(t.UnixMilli())), true
}

func (vm *VM) dateToISOString(dateOff uint32) (string, error) {
	msVal, ok := vm.objectGetName(dateOff, slotDateMs)
	if !ok {
		return "", vm.throwNewError("RangeError", "Invalid time value")
	}
	f := msVal.AsFloat64()
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) > 8.64e15 {
		return "", vm.throwNewError("RangeError", "Invalid time value")
	}
	ms := int64(f)
	t := time.UnixMilli(ms).UTC()
	y := t.Year()
	var yearStr string
	if y < 0 {
		yearStr = fmt.Sprintf("-%06d", -y)
	} else if y > 9999 {
		yearStr = fmt.Sprintf("+%06d", y)
	} else {
		yearStr = fmt.Sprintf("%04d", y)
	}
	return fmt.Sprintf("%s-%02d-%02dT%02d:%02d:%02d.%03dZ",
		yearStr, t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond()/1e6), nil
}

func (vm *VM) initDateStdlib() error {
	dp := vm.getWellKnown(wkDateProto)
	uDP := vm.pinOff(&dp)
	defer uDP()
	_ = vm.setMethod(dp, "valueOf", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype.valueOf called on non-Date")
		}
		msVal, ok := vm.objectGetName(thisVal.RefOffset(), slotDateMs)
		if !ok {
			return value.Number(math.NaN()), nil
		}
		return msVal, nil
	})
	_ = vm.setMethod(dp, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype.toString called on non-Date")
		}
		msVal, ok := vm.objectGetName(thisVal.RefOffset(), slotDateMs)
		s := "Invalid Date"
		if ok {
			s = formatToDateString(msVal.AsFloat64())
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})
	_ = vm.setMethod(dp, "getTime", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype.getTime called on non-Date")
		}
		msVal, ok := vm.objectGetName(thisVal.RefOffset(), slotDateMs)
		if !ok {
			return value.Number(math.NaN()), nil
		}
		return msVal, nil
	})
	_ = vm.setMethod(dp, "toISOString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype.toISOString called on non-Date")
		}
		s, err := vm.dateToISOString(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})

	getDateMs := func(vm *VM, thisVal value.Value, method string) (float64, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return 0, vm.throwNewError("TypeError", "Date.prototype."+method+" called on non-Date")
		}
		msVal, ok := vm.objectGetName(thisVal.RefOffset(), slotDateMs)
		if !ok {
			return math.NaN(), nil
		}
		return msVal.AsFloat64(), nil
	}
	timeClip := func(ms float64) float64 {
		if math.IsNaN(ms) || math.IsInf(ms, 0) || math.Abs(ms) > 8.64e15 {
			return math.NaN()
		}
		ms = math.Trunc(ms)
		if ms == 0 {
			return 0
		}
		return ms
	}
	makeDateMs := func(y, m, d, h, min, sec, ms float64, loc *time.Location) float64 {
		if math.IsNaN(y) || math.IsInf(y, 0) ||
			math.IsNaN(m) || math.IsInf(m, 0) ||
			math.IsNaN(d) || math.IsInf(d, 0) ||
			math.IsNaN(h) || math.IsInf(h, 0) ||
			math.IsNaN(min) || math.IsInf(min, 0) ||
			math.IsNaN(sec) || math.IsInf(sec, 0) ||
			math.IsNaN(ms) || math.IsInf(ms, 0) {
			return math.NaN()
		}
		y = math.Trunc(y)
		m = math.Trunc(m)
		d = math.Trunc(d)
		h = math.Trunc(h)
		min = math.Trunc(min)
		sec = math.Trunc(sec)
		ms = math.Trunc(ms)
		if loc == time.UTC {
			return timeClip(makeUTCDateMsRaw(y, m, d, h, min, sec, ms))
		}
		if math.Abs(y) > 1e8 || math.Abs(m) > 1e9 || math.Abs(d) > 1e10 ||
			math.Abs(h) > 1e12 || math.Abs(min) > 1e14 || math.Abs(sec) > 1e15 || math.Abs(ms) > 1e17 {
			return math.NaN()
		}
		t := time.Date(int(y), time.Month(int(m)+1), int(d), int(h), int(min), int(sec), 0, loc)
		return timeClip(float64(t.UnixMilli()) + ms)
	}
	setDateMs := func(vm *VM, thisVal value.Value, ms float64) (value.Value, error) {
		ms = timeClip(ms)
		if err := vm.objectSetName(thisVal.RefOffset(), slotDateMs, value.Number(ms)); err != nil {
			return value.Undefined(), err
		}
		return value.Number(ms), nil
	}
	dateGetter := func(name string, utc bool, extract func(time.Time) int) {
		_ = vm.setMethodLen(dp, name, 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			ms, err := getDateMs(vm, thisVal, name)
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsNaN(ms) || math.IsInf(ms, 0) {
				return value.Number(math.NaN()), nil
			}
			t := time.UnixMilli(int64(ms))
			if utc {
				t = t.UTC()
			}
			return value.Int32(int32(extract(t))), nil
		})
	}
	dateGetter("getFullYear", false, func(t time.Time) int { return t.Year() })
	dateGetter("getUTCFullYear", true, func(t time.Time) int { return t.Year() })
	dateGetter("getMonth", false, func(t time.Time) int { return int(t.Month()) - 1 })
	dateGetter("getUTCMonth", true, func(t time.Time) int { return int(t.Month()) - 1 })
	dateGetter("getDate", false, func(t time.Time) int { return t.Day() })
	dateGetter("getUTCDate", true, func(t time.Time) int { return t.Day() })
	dateGetter("getDay", false, func(t time.Time) int { return int(t.Weekday()) })
	dateGetter("getUTCDay", true, func(t time.Time) int { return int(t.Weekday()) })
	dateGetter("getHours", false, func(t time.Time) int { return t.Hour() })
	dateGetter("getUTCHours", true, func(t time.Time) int { return t.Hour() })
	dateGetter("getMinutes", false, func(t time.Time) int { return t.Minute() })
	dateGetter("getUTCMinutes", true, func(t time.Time) int { return t.Minute() })
	dateGetter("getSeconds", false, func(t time.Time) int { return t.Second() })
	dateGetter("getUTCSeconds", true, func(t time.Time) int { return t.Second() })
	dateGetter("getMilliseconds", false, func(t time.Time) int { return t.Nanosecond() / 1e6 })
	dateGetter("getUTCMilliseconds", true, func(t time.Time) int { return t.Nanosecond() / 1e6 })
	_ = vm.setMethodLen(dp, "getTimezoneOffset", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		ms, err := getDateMs(vm, thisVal, "getTimezoneOffset")
		if err != nil {
			return value.Undefined(), err
		}
		if math.IsNaN(ms) || math.IsInf(ms, 0) {
			return value.Number(math.NaN()), nil
		}
		_, offSec := time.UnixMilli(int64(ms)).Zone()
		return value.NumberOrInt32(float64(-offSec) / 60.0), nil
	})
	_ = vm.setMethodLen(dp, "setTime", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := getDateMs(vm, thisVal, "setTime"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		ms := math.NaN()
		if len(args) > 0 {
			var err error
			ms, err = vm.toNumberVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		return setDateMs(vm, thisVal, ms)
	})
	dateSetter := func(name string, length int32, utc bool, resetNaN bool, apply func(t time.Time, nums []float64) float64) {
		_ = vm.setMethodLen(dp, name, length, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			ms, err := getDateMs(vm, thisVal, name)
			if err != nil {
				return value.Undefined(), err
			}
			uThis := vm.pinVal(&thisVal)
			defer uThis()
			maxArgs := int(length)
			if len(args) < maxArgs {
				maxArgs = len(args)
			}
			nums := make([]float64, maxArgs)
			for i := 0; i < maxArgs; i++ {
				f, err := vm.toNumberVal(args[i])
				if err != nil {
					return value.Undefined(), err
				}
				nums[i] = f
			}
			wasInvalid := math.IsNaN(ms) || math.IsInf(ms, 0)
			if wasInvalid && !resetNaN {
				return value.Number(math.NaN()), nil
			}
			if len(nums) == 0 {
				return setDateMs(vm, thisVal, math.NaN())
			}
			for _, f := range nums {
				if math.IsNaN(f) || math.IsInf(f, 0) {
					return setDateMs(vm, thisVal, math.NaN())
				}
			}
			loc := time.Local
			if utc {
				loc = time.UTC
			}
			var t time.Time
			if wasInvalid && resetNaN {
				t = time.Date(1970, time.January, 1, 0, 0, 0, 0, loc)
			} else {
				t = time.UnixMilli(int64(ms))
				if utc {
					t = t.UTC()
				}
			}
			return setDateMs(vm, thisVal, apply(t, nums))
		})
	}
	dateSetter("setMilliseconds", 1, false, false, func(t time.Time, a []float64) float64 {
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), float64(t.Minute()), float64(t.Second()), a[0], t.Location())
	})
	dateSetter("setUTCMilliseconds", 1, true, false, func(t time.Time, a []float64) float64 {
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), float64(t.Minute()), float64(t.Second()), a[0], time.UTC)
	})
	dateSetter("setSeconds", 2, false, false, func(t time.Time, a []float64) float64 {
		ms := float64(t.Nanosecond() / 1e6)
		if len(a) > 1 {
			ms = a[1]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), float64(t.Minute()), a[0], ms, t.Location())
	})
	dateSetter("setUTCSeconds", 2, true, false, func(t time.Time, a []float64) float64 {
		ms := float64(t.Nanosecond() / 1e6)
		if len(a) > 1 {
			ms = a[1]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), float64(t.Minute()), a[0], ms, time.UTC)
	})
	dateSetter("setMinutes", 3, false, false, func(t time.Time, a []float64) float64 {
		s, ms := float64(t.Second()), float64(t.Nanosecond()/1e6)
		if len(a) > 1 {
			s = a[1]
		}
		if len(a) > 2 {
			ms = a[2]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), a[0], s, ms, t.Location())
	})
	dateSetter("setUTCMinutes", 3, true, false, func(t time.Time, a []float64) float64 {
		s, ms := float64(t.Second()), float64(t.Nanosecond()/1e6)
		if len(a) > 1 {
			s = a[1]
		}
		if len(a) > 2 {
			ms = a[2]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), a[0], s, ms, time.UTC)
	})
	dateSetter("setHours", 4, false, false, func(t time.Time, a []float64) float64 {
		m, s, ms := float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6)
		if len(a) > 1 {
			m = a[1]
		}
		if len(a) > 2 {
			s = a[2]
		}
		if len(a) > 3 {
			ms = a[3]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), a[0], m, s, ms, t.Location())
	})
	dateSetter("setUTCHours", 4, true, false, func(t time.Time, a []float64) float64 {
		m, s, ms := float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6)
		if len(a) > 1 {
			m = a[1]
		}
		if len(a) > 2 {
			s = a[2]
		}
		if len(a) > 3 {
			ms = a[3]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), a[0], m, s, ms, time.UTC)
	})
	dateSetter("setDate", 1, false, false, func(t time.Time, a []float64) float64 {
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), a[0], float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), t.Location())
	})
	dateSetter("setUTCDate", 1, true, false, func(t time.Time, a []float64) float64 {
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), a[0], float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), time.UTC)
	})
	dateSetter("setMonth", 2, false, false, func(t time.Time, a []float64) float64 {
		d := float64(t.Day())
		if len(a) > 1 {
			d = a[1]
		}
		return makeDateMs(float64(t.Year()), a[0], d, float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), t.Location())
	})
	dateSetter("setUTCMonth", 2, true, false, func(t time.Time, a []float64) float64 {
		d := float64(t.Day())
		if len(a) > 1 {
			d = a[1]
		}
		return makeDateMs(float64(t.Year()), a[0], d, float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), time.UTC)
	})
	dateSetter("setFullYear", 3, false, true, func(t time.Time, a []float64) float64 {
		m, d := float64(t.Month()-1), float64(t.Day())
		if len(a) > 1 {
			m = a[1]
		}
		if len(a) > 2 {
			d = a[2]
		}
		return makeDateMs(a[0], m, d, float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), t.Location())
	})
	dateSetter("setUTCFullYear", 3, true, true, func(t time.Time, a []float64) float64 {
		m, d := float64(t.Month()-1), float64(t.Day())
		if len(a) > 1 {
			m = a[1]
		}
		if len(a) > 2 {
			d = a[2]
		}
		return makeDateMs(a[0], m, d, float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), time.UTC)
	})
	dateFormatMethod := func(name string, format func(time.Time) string) {
		_ = vm.setMethodLen(dp, name, 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			ms, err := getDateMs(vm, thisVal, name)
			if err != nil {
				return value.Undefined(), err
			}
			s := "Invalid Date"
			if !math.IsNaN(ms) && !math.IsInf(ms, 0) {
				s = format(time.UnixMilli(int64(ms)))
			}
			off, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		})
	}
	dateFormatMethod("toDateString", func(t time.Time) string {
		return fmt.Sprintf("%s %s %02d %s", t.Format("Mon"), t.Format("Jan"), t.Day(), formatJSYear(t.Year()))
	})
	dateFormatMethod("toTimeString", func(t time.Time) string { return t.Format("15:04:05 GMT-0700 (MST)") })
	dateFormatMethod("toUTCString", func(t time.Time) string {
		u := t.UTC()
		return fmt.Sprintf("%s, %02d %s %s %02d:%02d:%02d GMT", u.Format("Mon"), u.Day(), u.Format("Jan"), formatJSYear(u.Year()), u.Hour(), u.Minute(), u.Second())
	})
	dateFormatMethod("toLocaleString", func(t time.Time) string { return t.Format(time.RFC3339) })
	dateFormatMethod("toLocaleDateString", func(t time.Time) string { return t.Format("2006-01-02") })
	dateFormatMethod("toLocaleTimeString", func(t time.Time) string { return t.Format("15:04:05") })
	_ = vm.setMethodLen(dp, "toJSON", 1, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		tv, err := vm.toPrimitive(thisVal, "number")
		if err != nil {
			return value.Undefined(), err
		}
		if tv.IsNumber() && (math.IsNaN(tv.AsFloat64()) || math.IsInf(tv.AsFloat64(), 0)) {
			return value.Null(), nil
		}
		toISO, err := vm.getProp(thisVal, "toISOString")
		if err != nil {
			return value.Undefined(), err
		}
		if !vm.isCallable(toISO) {
			return value.Undefined(), vm.throwNewError("TypeError", "toISOString is not a function")
		}
		return vm.callValue(toISO, thisVal, nil)
	})
	if primSym := vm.getWellKnown(wkSymToPrimitive); primSym != arena.NullOffset {
		uP := vm.pinOff(&primSym)
		primFn, err := vm.registerNativeLen("[Symbol.toPrimitive]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype[Symbol.toPrimitive] called on non-object")
			}
			hint := ""
			if len(args) > 0 && args[0].IsString() {
				hint = vm.arena.ReadString(args[0].RefOffset())
			}
			var methodNames [2]string
			switch hint {
			case "string", "default":
				methodNames = [2]string{"toString", "valueOf"}
			case "number":
				methodNames = [2]string{"valueOf", "toString"}
			default:
				return value.Undefined(), vm.throwNewError("TypeError", "Invalid hint")
			}
			uThis := vm.pinVal(&thisVal)
			defer uThis()
			for _, mName := range methodNames {
				m, err := vm.getProp(thisVal, mName)
				if err != nil {
					return value.Undefined(), err
				}
				if vm.isCallable(m) {
					res, err := vm.callValue(m, thisVal, nil)
					if err != nil {
						return value.Undefined(), err
					}
					if !res.IsObject() {
						return res, nil
					}
				}
			}
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert object to primitive value")
		})
		uP()
		if err != nil {
			return err
		}
		_ = vm.objectDefineProp(vm.getWellKnown(wkDateProto), primSym, value.ObjectRef(primFn), arena.PropFlagConfigurable)
	}

	parseDateString := func(s string) float64 {
		s = strings.TrimSpace(s)
		if s == "" {
			return math.NaN()
		}
		if ms, ok := parseJSISODate(s, timeClip); ok {
			return ms
		}
		// Strip optional parenthesized timezone description from toString() format.
		trimmed := s
		if idx := strings.LastIndexByte(trimmed, '('); idx > 0 && strings.HasSuffix(trimmed, ")") {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC1123,
			time.RFC1123Z,
			"Mon Jan 02 2006 15:04:05 GMT-0700",
			"Mon Jan _2 2006 15:04:05 GMT-0700",
			"Mon Jan 02 2006 15:04:05 GMT",
			"Mon, 02 Jan 2006 15:04:05 GMT-0700",
			"Mon Jan 02 2006",
			"2006-01-02 15:04:05",
		} {
			if t, err := time.Parse(layout, trimmed); err == nil {
				return timeClip(float64(t.UnixMilli()))
			}
		}
		return math.NaN()
	}
	ctorOff, err := vm.registerNativeCtor("Date", 7, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			off, err := vm.allocString(formatToDateString(float64(vm.nowFn().UnixMilli())))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		var ms float64
		switch len(args) {
		case 0:
			ms = timeClip(float64(vm.nowFn().UnixMilli()))
		case 1:
			arg := args[0]
			if arg.IsObject() && (vm.arena.CellFlagsOf(arg.RefOffset())&objFlagDate) != 0 {
				if msVal, ok := vm.objectGetName(arg.RefOffset(), slotDateMs); ok {
					ms = timeClip(msVal.AsFloat64())
				} else {
					ms = math.NaN()
				}
			} else {
				v, err := vm.toPrimitive(arg, "default")
				if err != nil {
					return value.Undefined(), err
				}
				if v.IsString() {
					date := unsafeBytesString(vm.arena.StringBytes(v.RefOffset()))
					if err := vm.chargeFuel(1 + uint64(len(date))/32); err != nil {
						return value.Undefined(), err
					}
					ms = parseDateString(date)
				} else {
					tv, err := vm.toNumberVal(v)
					if err != nil {
						return value.Undefined(), err
					}
					ms = timeClip(tv)
				}
			}
		default:
			maxArgs := len(args)
			if maxArgs > 7 {
				maxArgs = 7
			}
			vals := make([]float64, maxArgs)
			for i := 0; i < maxArgs; i++ {
				f, err := vm.toNumberVal(args[i])
				if err != nil {
					return value.Undefined(), err
				}
				vals[i] = f
			}
			y := vals[0]
			if !math.IsNaN(y) && !math.IsInf(y, 0) {
				yi := math.Trunc(y)
				if yi >= 0 && yi <= 99 {
					y = 1900 + yi
				}
			}
			m := vals[1]
			d, h, min, sec, milli := 1.0, 0.0, 0.0, 0.0, 0.0
			if len(vals) > 2 {
				d = vals[2]
			}
			if len(vals) > 3 {
				h = vals[3]
			}
			if len(vals) > 4 {
				min = vals[4]
			}
			if len(vals) > 5 {
				sec = vals[5]
			}
			if len(vals) > 6 {
				milli = vals[6]
			}
			ms = makeDateMs(y, m, d, h, min, sec, milli, time.Local)
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkDateProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(objOff, objFlagDate)
		uO := vm.pinOff(&objOff)
		defer uO()
		if err := vm.objectSetName(objOff, slotDateMs, value.Number(ms)); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkDateCtor, ctorOff)
	uC := vm.pinOff(&ctorOff)
	defer uC()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkDateProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkDateProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	_ = vm.setMethodLen(ctorOff, "now", 0, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Number(float64(vm.nowFn().UnixMilli())), nil
	})
	_ = vm.setMethodLen(ctorOff, "parse", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Number(math.NaN()), nil
		}
		s, err := vm.toStringVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.chargeFuel(1 + uint64(len(s))/32); err != nil {
			return value.Undefined(), err
		}
		return value.Number(parseDateString(s)), nil
	})
	_ = vm.setMethodLen(ctorOff, "UTC", 7, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Number(math.NaN()), nil
		}
		maxArgs := len(args)
		if maxArgs > 7 {
			maxArgs = 7
		}
		vals := make([]float64, maxArgs)
		for i := 0; i < maxArgs; i++ {
			f, err := vm.toNumberVal(args[i])
			if err != nil {
				return value.Undefined(), err
			}
			vals[i] = f
		}
		y := vals[0]
		if !math.IsNaN(y) && !math.IsInf(y, 0) {
			yi := math.Trunc(y)
			if yi >= 0 && yi <= 99 {
				y = 1900 + yi
			}
		}
		m, d, h, min, sec, milli := 0.0, 1.0, 0.0, 0.0, 0.0, 0.0
		if len(vals) > 1 {
			m = vals[1]
		}
		if len(vals) > 2 {
			d = vals[2]
		}
		if len(vals) > 3 {
			h = vals[3]
		}
		if len(vals) > 4 {
			min = vals[4]
		}
		if len(vals) > 5 {
			sec = vals[5]
		}
		if len(vals) > 6 {
			milli = vals[6]
		}
		return value.Number(makeDateMs(y, m, d, h, min, sec, milli, time.UTC)), nil
	})
	return vm.defineGlobal("Date", value.ObjectRef(ctorOff))
}

// ---- Minimal Console Stub (no ambient I/O) ----

func (vm *VM) initConsoleStdlib() error {
	cOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.setWellKnown(wkConsoleObj, cOff)
	uC := vm.pinOff(&cOff)
	defer uC()
	noop := func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Undefined(), nil
	}
	for _, m := range []string{"log", "info", "warn", "error", "debug"} {
		if err := vm.setMethod(cOff, m, noop); err != nil {
			return err
		}
	}
	return vm.objectSetName(vm.arena.GetRoot(arena.RootGlobalObject), "console", value.ObjectRef(cOff))
}

// ---- URI Global Functions (ES262 19.2.6) ----

func isURIUnescaped(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '-' || b == '_' || b == '.' || b == '!' || b == '~' || b == '*' || b == '\'' || b == '(' || b == ')'
}

func isURIReservedOrHash(b byte) bool {
	switch b {
	case ';', '/', '?', ':', '@', '&', '=', '+', '$', ',', '#':
		return true
	}
	return false
}

func hexDigitVal(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	}
	return 0, false
}

var errMalformedURI = errors.New("URI malformed")

func encodeURIString(s string, keepReserved bool, maxBytes int) (string, error) {
	const hex = "0123456789ABCDEF"
	// Count exact output bytes before allocating a builder. Validate all
	// non-ASCII input (including rejecting lone WTF-8 surrogates).
	size := 0
	for i := 0; i < len(s); {
		b := s[i]
		if isURIUnescaped(b) || (keepReserved && isURIReservedOrHash(b)) {
			size++
			i++
		} else {
			w := 1
			if b >= 128 {
				_, w = utf8.DecodeRuneInString(s[i:])
				if w == 1 {
					return "", errMalformedURI
				}
			}
			size += 3 * w
			i += w
		}
	}
	if size == len(s) {
		return s, nil
	}
	if size > maxBytes {
		return "", libcm.ErrOutOfMemory
	}
	var sb strings.Builder
	sb.Grow(size)
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if isURIUnescaped(b) || (keepReserved && isURIReservedOrHash(b)) {
				sb.WriteByte(b)
			} else {
				sb.WriteByte('%')
				sb.WriteByte(hex[b>>4])
				sb.WriteByte(hex[b&0x0f])
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && width == 1 {
			return "", errMalformedURI
		}
		if r >= 0xD800 && r <= 0xDFFF {
			return "", errMalformedURI
		}
		for j := 0; j < width; j++ {
			c := s[i+j]
			sb.WriteByte('%')
			sb.WriteByte(hex[c>>4])
			sb.WriteByte(hex[c&0x0f])
		}
		i += width
	}
	return sb.String(), nil
}

func decodeURIString(s string, keepReserved bool) (string, bool) {
	if strings.IndexByte(s, '%') < 0 {
		return s, true
	}
	var sb strings.Builder
	sb.Grow(len(s))
	parseHexByte := func(pos int) (byte, bool) {
		if pos+2 >= len(s) || s[pos] != '%' {
			return 0, false
		}
		hi, ok1 := hexDigitVal(s[pos+1])
		lo, ok2 := hexDigitVal(s[pos+2])
		if !ok1 || !ok2 {
			return 0, false
		}
		return (hi << 4) | lo, true
	}
	for i := 0; i < len(s); {
		if s[i] != '%' {
			sb.WriteByte(s[i])
			i++
			continue
		}
		start := i
		b0, ok := parseHexByte(i)
		if !ok {
			return "", false
		}
		if (b0 & 0x80) == 0 {
			i += 3
			if keepReserved && isURIReservedOrHash(b0) {
				sb.WriteString(s[start:i])
			} else {
				sb.WriteByte(b0)
			}
			continue
		}
		var n int
		switch {
		case (b0 & 0xE0) == 0xC0:
			n = 2
		case (b0 & 0xF0) == 0xE0:
			n = 3
		case (b0 & 0xF8) == 0xF0:
			n = 4
		default:
			return "", false
		}
		var octets [4]byte
		octets[0] = b0
		for j := 1; j < n; j++ {
			b, ok := parseHexByte(start + j*3)
			if !ok || (b&0xC0) != 0x80 {
				return "", false
			}
			octets[j] = b
		}
		r, width := utf8.DecodeRune(octets[:n])
		if width != n || r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
			return "", false
		}
		sb.Write(octets[:n])
		i += n * 3
	}
	return sb.String(), true
}

func (vm *VM) initURIStdlib() error {
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	uG := vm.pinOff(&g)
	defer uG()

	regURI := func(name string, encode bool, keepReserved bool) error {
		return vm.setMethodLen(g, name, 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			in := "undefined"
			argIsStr := false
			if len(args) > 0 {
				if args[0].IsString() {
					in = vm.arena.ReadString(args[0].RefOffset())
					argIsStr = true
				} else {
					var err error
					in, err = vm.toStringVal(args[0])
					if err != nil {
						return value.Undefined(), err
					}
				}
			}
			if err := vm.chargeFuel(1 + uint64(len(in))/32); err != nil {
				return value.Undefined(), err
			}
			limit := int(vm.memoryBudget())
			if len(in) > limit {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			var out string
			if encode {
				var err error
				out, err = encodeURIString(in, keepReserved, limit)
				if err != nil && err != errMalformedURI {
					return value.Undefined(), err
				}
				if err == errMalformedURI {
					return value.Undefined(), vm.throwNewError("URIError", "URI malformed")
				}
			} else {
				var ok bool
				out, ok = decodeURIString(in, keepReserved)
				if !ok {
					return value.Undefined(), vm.throwNewError("URIError", "URI malformed")
				}
			}
			if argIsStr && out == in {
				return args[0], nil
			}
			off, err := vm.allocString(out)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		})
	}

	if err := regURI("encodeURI", true, true); err != nil {
		return err
	}
	if err := regURI("decodeURI", false, true); err != nil {
		return err
	}
	if err := regURI("encodeURIComponent", true, false); err != nil {
		return err
	}
	if err := regURI("decodeURIComponent", false, false); err != nil {
		return err
	}

	// Annex B.2.1.1 escape(string) and B.2.1.2 unescape(string)
	if err := vm.setMethodLen(g, "escape", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		in := "undefined"
		if len(args) > 0 {
			var err error
			in, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if err := vm.chargeFuel(1 + uint64(len(in))/32); err != nil {
			return value.Undefined(), err
		}
		if uint64(len(in))*8 > uint64(vm.memoryBudget()) {
			return value.Undefined(), libcm.ErrOutOfMemory
		}
		out := escapeUTF16String(in)
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	return vm.setMethodLen(g, "unescape", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		in := "undefined"
		if len(args) > 0 {
			var err error
			in, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if err := vm.chargeFuel(1 + uint64(len(in))/32); err != nil {
			return value.Undefined(), err
		}
		if uint64(len(in))*9 > uint64(vm.memoryBudget()) {
			return value.Undefined(), libcm.ErrOutOfMemory
		}
		out := unescapeUTF16String(in)
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})
}

func isEscapeSafe(c uint16) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '@' || c == '*' || c == '_' || c == '+' || c == '-' || c == '.' || c == '/'
}

func escapeUTF16String(s string) string {
	const hex = "0123456789ABCDEF"
	u16 := decodeWTF8ToUTF16(s)
	var sb strings.Builder
	sb.Grow(len(u16))
	for _, c := range u16 {
		if c < 256 {
			if isEscapeSafe(c) {
				sb.WriteByte(byte(c))
			} else {
				sb.WriteByte('%')
				sb.WriteByte(hex[(c>>4)&0xF])
				sb.WriteByte(hex[c&0xF])
			}
		} else {
			sb.WriteString("%u")
			sb.WriteByte(hex[(c>>12)&0xF])
			sb.WriteByte(hex[(c>>8)&0xF])
			sb.WriteByte(hex[(c>>4)&0xF])
			sb.WriteByte(hex[c&0xF])
		}
	}
	return sb.String()
}

func parseHexU16(u16 []uint16, pos, count int) (uint16, bool) {
	if pos+count > len(u16) {
		return 0, false
	}
	var acc uint16
	for i := 0; i < count; i++ {
		c := u16[pos+i]
		if c > 0xFF {
			return 0, false
		}
		v, ok := hexDigitVal(byte(c))
		if !ok {
			return 0, false
		}
		acc = (acc << 4) | uint16(v)
	}
	return acc, true
}

func unescapeUTF16String(s string) string {
	u16 := decodeWTF8ToUTF16(s)
	out := u16[:0]
	for k := 0; k < len(u16); k++ {
		c := u16[k]
		if c == '%' {
			if k+1 < len(u16) && u16[k+1] == 'u' {
				if val, ok := parseHexU16(u16, k+2, 4); ok {
					c = val
					k += 5
				}
			} else if val, ok := parseHexU16(u16, k+1, 2); ok {
				c = val
				k += 2
			}
		}
		out = append(out, c)
	}
	return EncodeUTF16ToWTF8(out)
}
