// Package host implements the Go <-> libcm arena value bridge, deterministic
// bounded conversion, and agent-codemode script ergonomics (text, image,
// console, exit, store/load, tools namespace, and ALL_TOOLS metadata).
package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sync"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

var (
	// ErrType is returned when conversion encounters an unsupported type or cyclic reference.
	ErrType = errors.New("libcm/host: type error")

	// ErrLimitExceeded is returned when conversion exceeds MaxDepth, MaxNodes, MaxBytes, or MaxStringBytes.
	ErrLimitExceeded = errors.New("libcm/host: conversion limit exceeded")
)

// KV represents a single key-value entry in an OrderedObject.
type KV struct {
	Key   string
	Value any
}

// OrderedObject preserves deterministic property insertion order when converting
// between Go and the VM arena.
type OrderedObject []KV

// ConvertLimits bounds Go <-> Arena value conversion against adversarial or runaway payloads.
type ConvertLimits struct {
	MaxDepth       int
	MaxNodes       int
	MaxBytes       int
	MaxStringBytes int
}

// DefaultConvertLimits returns conservative defaults for agent tool payloads.
func DefaultConvertLimits() ConvertLimits {
	return ConvertLimits{
		MaxDepth:       64,
		MaxNodes:       100_000,
		MaxBytes:       4 * 1024 * 1024, // 4 MiB
		MaxStringBytes: 1 * 1024 * 1024, // 1 MiB
	}
}

func normalizeLimits(l ConvertLimits) ConvertLimits {
	def := DefaultConvertLimits()
	if l.MaxDepth <= 0 {
		l.MaxDepth = def.MaxDepth
	}
	if l.MaxNodes <= 0 {
		l.MaxNodes = def.MaxNodes
	}
	if l.MaxBytes <= 0 {
		l.MaxBytes = def.MaxBytes
	}
	if l.MaxStringBytes <= 0 {
		l.MaxStringBytes = def.MaxStringBytes
	}
	return l
}

type keyCacheEntry struct {
	off   uint32
	s     string
	boxed any
}

type atomCacheEntry struct {
	key   string
	off   uint32
	gcGen uint64
}

type hostStrCacheEntry struct {
	hash  uint32
	s     string
	boxed any
}

var (
	boxedSmallInts   [256]any
	boxedEmptyString any = ""
	strInternPool        = sync.Pool{
		New: func() any {
			return new([256][2]hostStrCacheEntry)
		},
	}
)

func init() {
	for i := range boxedSmallInts {
		boxedSmallInts[i] = float64(i)
	}
}

type convState struct {
	limits       ConvertLimits
	nodes        int
	bytes        int
	ptrLen       int
	ptrStack     [16]uintptr
	visitingPtrs map[uintptr]bool
	offLen       int
	offStack     [16]uint32
	visitingOffs map[uint32]bool
	keyCache     *[128]keyCacheEntry
	strPool      *[256][2]hostStrCacheEntry
	atomCache    *[64]atomCacheEntry
}

func (s *convState) readKeyString(a *arena.Arena, off uint32) string {
	slot := &s.keyCache[((off*0x9e3779b1)>>25)&127]
	if off != 0 && slot.off == off {
		return slot.s
	}
	b := a.StringBytes(off)
	if len(b) == 0 {
		slot.off = off
		slot.s = ""
		slot.boxed = boxedEmptyString
		return ""
	}
	if s.strPool != nil && len(b) <= 64 {
		h := a.StringHash(off)
		bucket := &s.strPool[h&255]
		if bucket[0].hash == h && string(b) == bucket[0].s {
			slot.off = off
			slot.s = bucket[0].s
			slot.boxed = bucket[0].boxed
			return bucket[0].s
		}
		if bucket[1].hash == h && string(b) == bucket[1].s {
			slot.off = off
			slot.s = bucket[1].s
			slot.boxed = bucket[1].boxed
			return bucket[1].s
		}
		str := string(b)
		bucket[1] = bucket[0]
		bucket[0] = hostStrCacheEntry{hash: h, s: str}
		slot.off = off
		slot.s = str
		slot.boxed = nil
		return str
	}
	str := string(b)
	slot.off = off
	slot.s = str
	slot.boxed = nil
	return str
}

func (s *convState) readStringVal(a *arena.Arena, off uint32) (string, any, error) {
	if uint64(a.StringLen(off)) > uint64(s.limits.MaxStringBytes) {
		return "", nil, fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, s.limits.MaxStringBytes)
	}
	slot := &s.keyCache[((off*0x9e3779b1)>>25)&127]
	if off != 0 && slot.off == off {
		if slot.boxed == nil {
			slot.boxed = slot.s
		}
		return slot.s, slot.boxed, nil
	}
	b := a.StringBytes(off)
	if len(b) == 0 {
		slot.off = off
		slot.s = ""
		slot.boxed = boxedEmptyString
		return "", boxedEmptyString, nil
	}
	if s.strPool != nil && len(b) <= 64 {
		h := a.StringHash(off)
		bucket := &s.strPool[h&255]
		if bucket[0].hash == h && string(b) == bucket[0].s {
			if bucket[0].boxed == nil {
				bucket[0].boxed = bucket[0].s
			}
			slot.off = off
			slot.s = bucket[0].s
			slot.boxed = bucket[0].boxed
			return bucket[0].s, bucket[0].boxed, nil
		}
		if bucket[1].hash == h && string(b) == bucket[1].s {
			if bucket[1].boxed == nil {
				bucket[1].boxed = bucket[1].s
			}
			slot.off = off
			slot.s = bucket[1].s
			slot.boxed = bucket[1].boxed
			return bucket[1].s, bucket[1].boxed, nil
		}
		str := string(b)
		boxed := any(str)
		bucket[1] = bucket[0]
		bucket[0] = hostStrCacheEntry{hash: h, s: str, boxed: boxed}
		slot.off = off
		slot.s = str
		slot.boxed = boxed
		return str, boxed, nil
	}
	str := string(b)
	boxed := any(str)
	slot.off = off
	slot.s = str
	slot.boxed = boxed
	return str, boxed, nil
}

func (s *convState) setPropCached(v *vm.VM, po int, key string, val value.Value, fresh bool) error {
	var h uint32
	if len(key) > 0 {
		h = uint32(key[0]) ^ uint32(len(key))*31 ^ uint32(key[len(key)-1])*131
	}
	slot := &s.atomCache[h&63]
	gcNow := v.Arena().GCCount()
	if slot.off != 0 && slot.gcGen == gcNow && slot.key == key {
		if fresh {
			return v.ObjectSetPinnedFreshWithAtom(po, slot.off, len(key), val)
		}
		return v.ObjectSetPinnedWithAtom(po, slot.off, len(key), val)
	}
	var atom uint32
	var err error
	if fresh {
		atom, err = v.ObjectSetPinnedFreshAtom(po, key, val)
	} else {
		atom, err = v.ObjectSetPinnedAtom(po, key, val)
	}
	if err != nil {
		return err
	}
	if v.Arena().GCCount() == gcNow {
		slot.key = key
		slot.off = atom
		slot.gcGen = gcNow
	}
	return nil
}

func (s *convState) pushPtr(ptr uintptr) bool {
	for i := 0; i < s.ptrLen; i++ {
		if s.ptrStack[i] == ptr {
			return false
		}
	}
	if s.ptrLen < len(s.ptrStack) {
		s.ptrStack[s.ptrLen] = ptr
		s.ptrLen++
		return true
	}
	if s.visitingPtrs == nil {
		s.visitingPtrs = make(map[uintptr]bool, 8)
	} else if s.visitingPtrs[ptr] {
		return false
	}
	s.visitingPtrs[ptr] = true
	return true
}

func (s *convState) popPtr(ptr uintptr) {
	if s.ptrLen > 0 && s.visitingPtrs == nil {
		s.ptrLen--
		return
	}
	if s.visitingPtrs != nil && s.visitingPtrs[ptr] {
		delete(s.visitingPtrs, ptr)
		return
	}
	if s.ptrLen > 0 {
		s.ptrLen--
	}
}

func (s *convState) pushOff(off uint32) bool {
	for i := 0; i < s.offLen; i++ {
		if s.offStack[i] == off {
			return false
		}
	}
	if s.offLen < len(s.offStack) {
		s.offStack[s.offLen] = off
		s.offLen++
		return true
	}
	if s.visitingOffs == nil {
		s.visitingOffs = make(map[uint32]bool, 8)
	} else if s.visitingOffs[off] {
		return false
	}
	s.visitingOffs[off] = true
	return true
}

func (s *convState) popOff(off uint32) {
	if s.offLen > 0 && s.visitingOffs == nil {
		s.offLen--
		return
	}
	if s.visitingOffs != nil && s.visitingOffs[off] {
		delete(s.visitingOffs, off)
		return
	}
	if s.offLen > 0 {
		s.offLen--
	}
}

func (s *convState) chargeNode(byteCost int) error {
	s.nodes++
	if s.nodes > s.limits.MaxNodes {
		return fmt.Errorf("%w: MaxNodes (%d) exceeded", ErrLimitExceeded, s.limits.MaxNodes)
	}
	s.bytes += byteCost
	if s.bytes > s.limits.MaxBytes {
		return fmt.Errorf("%w: MaxBytes (%d) exceeded", ErrLimitExceeded, s.limits.MaxBytes)
	}
	return nil
}

func (s *convState) checkRemainingNodes(minNodes int) error {
	if minNodes > s.limits.MaxNodes-s.nodes {
		return fmt.Errorf("%w: MaxNodes (%d) exceeded", ErrLimitExceeded, s.limits.MaxNodes)
	}
	return nil
}

// GoToValue converts a Go value into an arena Value with deterministic key ordering
// (map[string]any keys are sorted lexicographically; OrderedObject preserves slice order),
// strict depth/node/byte/string limits, and fail-closed cycle detection.
func GoToValue(v *vm.VM, src any, limits ConvertLimits) (value.Value, error) {
	var ac [64]atomCacheEntry
	st := convState{
		limits:    normalizeLimits(limits),
		atomCache: &ac,
	}
	return goToValueRec(v, src, 0, &st)
}

func goToValueRec(v *vm.VM, src any, depth int, st *convState) (value.Value, error) {
	if depth > st.limits.MaxDepth {
		return value.Undefined(), fmt.Errorf("%w: MaxDepth (%d) exceeded", ErrLimitExceeded, st.limits.MaxDepth)
	}

	switch x := src.(type) {
	case nil:
		if err := st.chargeNode(4); err != nil {
			return value.Undefined(), err
		}
		return value.Null(), nil
	case bool:
		if err := st.chargeNode(5); err != nil {
			return value.Undefined(), err
		}
		return value.Bool(x), nil
	case int:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case int8:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case int16:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case int32:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.Int32(x), nil
	case int64:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case uint:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case uint8:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case uint16:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case uint32:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case uint64:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case float32:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(x)), nil
	case float64:
		if err := st.chargeNode(8); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(x), nil
	case json.Number:
		if err := st.chargeNode(len(x) + 8); err != nil {
			return value.Undefined(), err
		}
		f, err := x.Float64()
		if err != nil {
			return value.Undefined(), fmt.Errorf("%w: invalid json.Number %q", ErrType, string(x))
		}
		return value.NumberOrInt32(f), nil
	case string:
		if len(x) > st.limits.MaxStringBytes {
			return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
		}
		if err := st.chargeNode(len(x) + 2); err != nil {
			return value.Undefined(), err
		}
		return v.NewString(x)
	case []any:
		if err := st.chargeNode(2); err != nil {
			return value.Undefined(), err
		}
		var ptr uintptr
		if len(x) > 0 {
			ptr = uintptr(unsafe.Pointer(unsafe.SliceData(x)))
			if ptr != 0 && !st.pushPtr(ptr) {
				return value.Undefined(), fmt.Errorf("%w: cyclic slice reference", ErrType)
			}
			if depth+1 > st.limits.MaxDepth {
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), fmt.Errorf("%w: MaxDepth (%d) exceeded", ErrLimitExceeded, st.limits.MaxDepth)
			}
			if err := st.checkRemainingNodes(len(x)); err != nil {
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			if uint64(len(x)) > math.MaxUint32 {
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), fmt.Errorf("%w: array length %d exceeds uint32", ErrLimitExceeded, len(x))
			}
		}
		arr, err := v.NewArray(uint32(len(x)))
		if err != nil {
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return value.Undefined(), err
		}
		if len(x) == 0 {
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return arr, nil
		}
		po := v.PushPinOff(arr.RefOffset())
		for _, elem := range x {
			ev, err := goToValueRec(v, elem, depth+1, st)
			if err != nil {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			if err := v.ArrayPushPinned(po, ev); err != nil {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
		}
		arrOff := v.PopPinOff(po)
		if ptr != 0 {
			st.popPtr(ptr)
		}
		return value.ObjectRef(arrOff), nil
	case []string:
		if err := st.chargeNode(2); err != nil {
			return value.Undefined(), err
		}
		if len(x) == 0 {
			return v.NewArray(0)
		}
		if depth+1 > st.limits.MaxDepth {
			return value.Undefined(), fmt.Errorf("%w: MaxDepth (%d) exceeded", ErrLimitExceeded, st.limits.MaxDepth)
		}
		if err := st.checkRemainingNodes(len(x)); err != nil {
			return value.Undefined(), err
		}
		if uint64(len(x)) > math.MaxUint32 {
			return value.Undefined(), fmt.Errorf("%w: array length %d exceeds uint32", ErrLimitExceeded, len(x))
		}
		arr, err := v.NewArray(uint32(len(x)))
		if err != nil {
			return value.Undefined(), err
		}
		po := v.PushPinOff(arr.RefOffset())
		for _, s := range x {
			if len(s) > st.limits.MaxStringBytes {
				v.PopPinOff(po)
				return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
			}
			if err := st.chargeNode(len(s) + 2); err != nil {
				v.PopPinOff(po)
				return value.Undefined(), err
			}
			ev, err := v.NewString(s)
			if err != nil {
				v.PopPinOff(po)
				return value.Undefined(), err
			}
			if err := v.ArrayPushPinned(po, ev); err != nil {
				v.PopPinOff(po)
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(v.PopPinOff(po)), nil
	case OrderedObject:
		if err := st.chargeNode(2); err != nil {
			return value.Undefined(), err
		}
		var ptr uintptr
		if len(x) > 0 {
			ptr = uintptr(unsafe.Pointer(unsafe.SliceData(x)))
			if ptr != 0 && !st.pushPtr(ptr) {
				return value.Undefined(), fmt.Errorf("%w: cyclic OrderedObject reference", ErrType)
			}
			if depth+1 > st.limits.MaxDepth {
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), fmt.Errorf("%w: MaxDepth (%d) exceeded", ErrLimitExceeded, st.limits.MaxDepth)
			}
			if err := st.checkRemainingNodes(len(x)); err != nil {
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
		}
		obj, err := v.NewObjectWithCap(uint32(len(x)))
		if err != nil {
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return value.Undefined(), err
		}
		if len(x) == 0 {
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return obj, nil
		}
		po := v.PushPinOff(obj.RefOffset())
		for _, kv := range x {
			if len(kv.Key) > st.limits.MaxStringBytes {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
			}
			if err := st.chargeNode(len(kv.Key) + 3); err != nil {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			ev, err := goToValueRec(v, kv.Value, depth+1, st)
			if err != nil {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			if err := st.setPropCached(v, po, kv.Key, ev, false); err != nil {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
		}
		objOff := v.PopPinOff(po)
		if ptr != 0 {
			st.popPtr(ptr)
		}
		return value.ObjectRef(objOff), nil
	case map[string]any:
		if err := st.chargeNode(2); err != nil {
			return value.Undefined(), err
		}
		var ptr uintptr
		if x != nil {
			ptr = reflect.ValueOf(x).Pointer()
			if ptr != 0 && !st.pushPtr(ptr) {
				return value.Undefined(), fmt.Errorf("%w: cyclic map reference", ErrType)
			}
		}
		n := len(x)
		if n > 0 {
			if depth+1 > st.limits.MaxDepth {
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), fmt.Errorf("%w: MaxDepth (%d) exceeded", ErrLimitExceeded, st.limits.MaxDepth)
			}
			if err := st.checkRemainingNodes(n); err != nil {
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
		}
		obj, err := v.NewObjectWithCap(uint32(n))
		if err != nil {
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return value.Undefined(), err
		}
		if n == 0 {
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return obj, nil
		}
		if n == 1 {
			po := v.PushPinOff(obj.RefOffset())
			for k, mv := range x {
				if len(k) > st.limits.MaxStringBytes {
					v.PopPinOff(po)
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
				}
				if err := st.chargeNode(len(k) + 3); err != nil {
					v.PopPinOff(po)
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), err
				}
				ev, err := goToValueRec(v, mv, depth+1, st)
				if err != nil {
					v.PopPinOff(po)
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), err
				}
				if err := st.setPropCached(v, po, k, ev, true); err != nil {
					v.PopPinOff(po)
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), err
				}
			}
			objOff := v.PopPinOff(po)
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return value.ObjectRef(objOff), nil
		}
		if n <= 16 {
			var stackKVs [16]KV
			kvs := stackKVs[:0]
			for k, mv := range x {
				kvs = append(kvs, KV{Key: k, Value: mv})
			}
			for i := 1; i < len(kvs); i++ {
				cur := kvs[i]
				j := i - 1
				for j >= 0 && kvs[j].Key > cur.Key {
					kvs[j+1] = kvs[j]
					j--
				}
				kvs[j+1] = cur
			}
			po := v.PushPinOff(obj.RefOffset())
			for _, kv := range kvs {
				if len(kv.Key) > st.limits.MaxStringBytes {
					v.PopPinOff(po)
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
				}
				if err := st.chargeNode(len(kv.Key) + 3); err != nil {
					v.PopPinOff(po)
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), err
				}
				ev, err := goToValueRec(v, kv.Value, depth+1, st)
				if err != nil {
					v.PopPinOff(po)
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), err
				}
				if err := st.setPropCached(v, po, kv.Key, ev, true); err != nil {
					v.PopPinOff(po)
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), err
				}
			}
			objOff := v.PopPinOff(po)
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return value.ObjectRef(objOff), nil
		}
		keys := make([]string, 0, n)
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		po := v.PushPinOff(obj.RefOffset())
		for _, k := range keys {
			if len(k) > st.limits.MaxStringBytes {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
			}
			if err := st.chargeNode(len(k) + 3); err != nil {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			ev, err := goToValueRec(v, x[k], depth+1, st)
			if err != nil {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			if err := st.setPropCached(v, po, k, ev, true); err != nil {
				v.PopPinOff(po)
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
		}
		objOff := v.PopPinOff(po)
		if ptr != 0 {
			st.popPtr(ptr)
		}
		return value.ObjectRef(objOff), nil
	default:
		return value.Undefined(), fmt.Errorf("%w: unsupported Go type %T", ErrType, src)
	}
}

// ValueToGo converts an arena Value into a JSON-compatible Go value
// (nil, bool, float64, string, []any, map[string]any), enforcing ConvertLimits
// and rejecting cyclic references fail-closed with ErrType.
func ValueToGo(v *vm.VM, val value.Value, limits ConvertLimits) (any, error) {
	var kc [128]keyCacheEntry
	sp := strInternPool.Get().(*[256][2]hostStrCacheEntry)
	st := convState{
		limits:   normalizeLimits(limits),
		keyCache: &kc,
		strPool:  sp,
	}
	res, err := valueToGoRec(v, val, 0, &st, false)
	strInternPool.Put(sp)
	return res, err
}

// ValueToOrderedGo converts an arena Value into a Go value using OrderedObject
// instead of map[string]any to preserve JS property insertion order.
func ValueToOrderedGo(v *vm.VM, val value.Value, limits ConvertLimits) (any, error) {
	var kc [128]keyCacheEntry
	sp := strInternPool.Get().(*[256][2]hostStrCacheEntry)
	st := convState{
		limits:   normalizeLimits(limits),
		keyCache: &kc,
		strPool:  sp,
	}
	res, err := valueToGoRec(v, val, 0, &st, true)
	strInternPool.Put(sp)
	return res, err
}

func valueToGoRec(v *vm.VM, val value.Value, depth int, st *convState, ordered bool) (any, error) {
	if depth > st.limits.MaxDepth {
		return nil, fmt.Errorf("%w: MaxDepth (%d) exceeded", ErrLimitExceeded, st.limits.MaxDepth)
	}
	if val.IsUndefined() || val.IsNull() || val.IsHole() || val.IsTDZ() {
		if err := st.chargeNode(4); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if val.IsBool() {
		if err := st.chargeNode(5); err != nil {
			return nil, err
		}
		return val.AsBool(), nil
	}
	if val.IsNumber() {
		if err := st.chargeNode(8); err != nil {
			return nil, err
		}
		if val.IsInt32() {
			iv := val.AsInt32()
			if iv >= 0 && iv < int32(len(boxedSmallInts)) {
				return boxedSmallInts[iv], nil
			}
			return float64(iv), nil
		}
		f := val.AsFloat64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, nil
		}
		return f, nil
	}
	if val.IsString() {
		str, boxed, err := st.readStringVal(v.Arena(), val.RefOffset())
		if err != nil {
			return nil, err
		}
		if err := st.chargeNode(len(str) + 2); err != nil {
			return nil, err
		}
		return boxed, nil
	}
	if !val.IsObject() {
		return nil, nil
	}
	if v.IsCallable(val) {
		return nil, nil
	}

	off := val.RefOffset()
	a := v.Arena()
	k := a.CellKindOf(off)

	if !st.pushOff(off) {
		return nil, fmt.Errorf("%w: circular reference in arena value", ErrType)
	}

	if k == arena.KindArray {
		if err := st.chargeNode(2); err != nil {
			st.popOff(off)
			return nil, err
		}
		elems, denseLen, n := a.ArrayValuesInfo(off)
		if n > 0 && depth+1 > st.limits.MaxDepth {
			st.popOff(off)
			return nil, fmt.Errorf("%w: MaxDepth (%d) exceeded", ErrLimitExceeded, st.limits.MaxDepth)
		}
		remainNodes := st.limits.MaxNodes - st.nodes
		if remainNodes < 0 || uint64(n) > uint64(remainNodes) {
			st.popOff(off)
			return nil, fmt.Errorf("%w: array length %d exceeds MaxNodes (%d)", ErrLimitExceeded, n, st.limits.MaxNodes)
		}
		out := make([]any, n)
		if denseLen > 0 && depth+1 <= st.limits.MaxDepth {
			childDepth := depth + 1
			for i := uint32(0); i < denseLen; i++ {
				evVal := a.ValueArrayGet(elems, i)
				if evVal.IsInt32() {
					if err := st.chargeNode(8); err != nil {
						st.popOff(off)
						return nil, err
					}
					iv := evVal.AsInt32()
					if iv >= 0 && iv < int32(len(boxedSmallInts)) {
						out[i] = boxedSmallInts[iv]
					} else {
						out[i] = float64(iv)
					}
					continue
				}
				if evVal.IsString() {
					str, boxed, err := st.readStringVal(a, evVal.RefOffset())
					if err != nil {
						st.popOff(off)
						return nil, err
					}
					if err := st.chargeNode(len(str) + 2); err != nil {
						st.popOff(off)
						return nil, err
					}
					out[i] = boxed
					continue
				}
				if evVal.IsNumber() {
					if err := st.chargeNode(8); err != nil {
						st.popOff(off)
						return nil, err
					}
					f := evVal.AsFloat64()
					if !math.IsNaN(f) && !math.IsInf(f, 0) {
						out[i] = f
					}
					continue
				}
				if evVal.IsBool() {
					if err := st.chargeNode(5); err != nil {
						st.popOff(off)
						return nil, err
					}
					out[i] = evVal.AsBool()
					continue
				}
				if evVal.IsHole() || evVal.IsUndefined() || evVal.IsNull() || evVal.IsTDZ() {
					if err := st.chargeNode(4); err != nil {
						st.popOff(off)
						return nil, err
					}
					continue
				}
				ev, err := valueToGoRec(v, evVal, childDepth, st, ordered)
				if err != nil {
					st.popOff(off)
					return nil, err
				}
				out[i] = ev
			}
		} else {
			for i := uint32(0); i < denseLen; i++ {
				evVal := a.ValueArrayGet(elems, i)
				if evVal.IsHole() {
					evVal = value.Undefined()
				}
				ev, err := valueToGoRec(v, evVal, depth+1, st, ordered)
				if err != nil {
					st.popOff(off)
					return nil, err
				}
				out[i] = ev
			}
		}
		// Sparse indexed elements live in the array's property table rather
		// than the dense elements array; convert them so ValueToGo neither
		// drops data nor misses reference cycles through sparse slots.
		if a.HasArrayIndexStringKey(off) {
			var sparse []arena.PropEntry
			sparse = a.AppendObjectStringEntries(off, sparse, false, true)
			for _, e := range sparse {
				idx, ok := a.StringParseArrayIndex(e.KeyOff)
				if !ok || idx < denseLen || idx >= n {
					continue
				}
				if err := st.chargeNode(4); err != nil {
					st.popOff(off)
					return nil, err
				}
				ev, err := valueToGoRec(v, e.Val, depth+1, st, ordered)
				if err != nil {
					st.popOff(off)
					return nil, err
				}
				out[idx] = ev
			}
		}
		for i := denseLen; i < n; i++ {
			if out[i] != nil {
				continue
			}
			if err := st.chargeNode(4); err != nil {
				st.popOff(off)
				return nil, err
			}
		}
		st.popOff(off)
		return out, nil
	}

	if k == arena.KindObject {
		return objectToGo(v, a, val, off, depth, st, ordered)
	}

	st.popOff(off)
	return nil, fmt.Errorf("%w: unexpected arena cell kind %d", libcm.ErrRuntime, k)
}

func objectToGo(v *vm.VM, a *arena.Arena, val value.Value, off uint32, depth int, st *convState, ordered bool) (any, error) {
	if a.CellFlagsOf(off) != 0 {
		if iso, isDate, err := v.DateToISO(val); isDate {
			st.popOff(off)
			if err != nil {
				return nil, err
			}
			if err := st.chargeNode(len(iso) + 2); err != nil {
				return nil, err
			}
			return iso, nil
		}
	}
	if err := st.chargeNode(2); err != nil {
		st.popOff(off)
		return nil, err
	}
	if uint64(a.ObjectCount(off)) > uint64(st.limits.MaxNodes-st.nodes) {
		st.popOff(off)
		return nil, fmt.Errorf("%w: object property count exceeds MaxNodes (%d)", ErrLimitExceeded, st.limits.MaxNodes)
	}

	if ordered {
		var stackEntries [16]arena.PropEntry
		entries := a.AppendObjectStringEntries(off, stackEntries[:0], false, true)
		if len(entries) <= 16 {
			for i := 1; i < len(entries); i++ {
				cur := entries[i]
				j := i - 1
				for j >= 0 && entries[j].Order > cur.Order {
					entries[j+1] = entries[j]
					j--
				}
				entries[j+1] = cur
			}
		} else {
			slices.SortFunc(entries, func(a, b arena.PropEntry) int {
				if a.Order < b.Order {
					return -1
				}
				if a.Order > b.Order {
					return 1
				}
				return 0
			})
		}
		out := make(OrderedObject, 0, len(entries))
		for _, e := range entries {
			if e.Val.IsUndefined() || (e.Val.IsObject() && v.IsCallable(e.Val)) {
				continue
			}
			if uint64(a.StringLen(e.KeyOff)) > uint64(st.limits.MaxStringBytes) {
				st.popOff(off)
				return nil, fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
			}
			ks := st.readKeyString(a, e.KeyOff)
			if err := st.chargeNode(len(ks) + 3); err != nil {
				st.popOff(off)
				return nil, err
			}
			gv, err := valueToGoRec(v, e.Val, depth+1, st, true)
			if err != nil {
				st.popOff(off)
				return nil, err
			}
			out = append(out, KV{Key: ks, Value: gv})
		}
		st.popOff(off)
		return out, nil
	}
	var stackKVs [16]arena.PropKV
	kvs := a.AppendObjectStringKVs(off, stackKVs[:0], true)
	out := make(map[string]any, len(kvs))
	childDepth := depth + 1
	childInDepth := childDepth <= st.limits.MaxDepth
	for _, e := range kvs {
		evVal := e.Val
		if evVal.IsUndefined() || (evVal.IsObject() && v.IsCallable(evVal)) {
			continue
		}
		if uint64(a.StringLen(e.KeyOff)) > uint64(st.limits.MaxStringBytes) {
			st.popOff(off)
			return nil, fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
		}
		ks := st.readKeyString(a, e.KeyOff)
		if err := st.chargeNode(len(ks) + 3); err != nil {
			st.popOff(off)
			return nil, err
		}
		if childInDepth {
			if evVal.IsInt32() {
				if err := st.chargeNode(8); err != nil {
					st.popOff(off)
					return nil, err
				}
				iv := evVal.AsInt32()
				if iv >= 0 && iv < int32(len(boxedSmallInts)) {
					out[ks] = boxedSmallInts[iv]
				} else {
					out[ks] = float64(iv)
				}
				continue
			}
			if evVal.IsString() {
				str, boxed, err := st.readStringVal(a, evVal.RefOffset())
				if err != nil {
					st.popOff(off)
					return nil, err
				}
				if err := st.chargeNode(len(str) + 2); err != nil {
					st.popOff(off)
					return nil, err
				}
				out[ks] = boxed
				continue
			}
			if evVal.IsNumber() {
				if err := st.chargeNode(8); err != nil {
					st.popOff(off)
					return nil, err
				}
				f := evVal.AsFloat64()
				if math.IsNaN(f) || math.IsInf(f, 0) {
					out[ks] = nil
				} else {
					out[ks] = f
				}
				continue
			}
			if evVal.IsBool() {
				if err := st.chargeNode(5); err != nil {
					st.popOff(off)
					return nil, err
				}
				out[ks] = evVal.AsBool()
				continue
			}
			if evVal.IsNull() || evVal.IsHole() || evVal.IsTDZ() {
				if err := st.chargeNode(4); err != nil {
					st.popOff(off)
					return nil, err
				}
				out[ks] = nil
				continue
			}
		}
		gv, err := valueToGoRec(v, evVal, childDepth, st, false)
		if err != nil {
			st.popOff(off)
			return nil, err
		}
		out[ks] = gv
	}
	st.popOff(off)
	return out, nil
}
