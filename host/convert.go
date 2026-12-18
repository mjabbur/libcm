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
	st := convState{
		limits: normalizeLimits(limits),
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
			ptr = reflect.ValueOf(&x[0]).Pointer()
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
		unpin := v.PinVal(&arr)
		for _, elem := range x {
			ev, err := goToValueRec(v, elem, depth+1, st)
			if err != nil {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			if err := v.ArrayPush(arr, ev); err != nil {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
		}
		unpin()
		if ptr != 0 {
			st.popPtr(ptr)
		}
		return arr, nil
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
		unpin := v.PinVal(&arr)
		for _, s := range x {
			if len(s) > st.limits.MaxStringBytes {
				unpin()
				return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
			}
			if err := st.chargeNode(len(s) + 2); err != nil {
				unpin()
				return value.Undefined(), err
			}
			ev, err := v.NewString(s)
			if err != nil {
				unpin()
				return value.Undefined(), err
			}
			if err := v.ArrayPush(arr, ev); err != nil {
				unpin()
				return value.Undefined(), err
			}
		}
		unpin()
		return arr, nil
	case OrderedObject:
		if err := st.chargeNode(2); err != nil {
			return value.Undefined(), err
		}
		var ptr uintptr
		if len(x) > 0 {
			ptr = reflect.ValueOf(&x[0]).Pointer()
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
		obj, err := v.NewObject()
		if err != nil {
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return value.Undefined(), err
		}
		unpin := v.PinVal(&obj)
		for _, kv := range x {
			if len(kv.Key) > st.limits.MaxStringBytes {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
			}
			if err := st.chargeNode(len(kv.Key) + 3); err != nil {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			ev, err := goToValueRec(v, kv.Value, depth+1, st)
			if err != nil {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			if err := v.ObjectSet(obj, kv.Key, ev); err != nil {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
		}
		unpin()
		if ptr != 0 {
			st.popPtr(ptr)
		}
		return obj, nil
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
		obj, err := v.NewObject()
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
			unpin := v.PinVal(&obj)
			for k, mv := range x {
				if len(k) > st.limits.MaxStringBytes {
					unpin()
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
				}
				if err := st.chargeNode(len(k) + 3); err != nil {
					unpin()
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), err
				}
				ev, err := goToValueRec(v, mv, depth+1, st)
				if err != nil {
					unpin()
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), err
				}
				if err := v.ObjectSet(obj, k, ev); err != nil {
					unpin()
					if ptr != 0 {
						st.popPtr(ptr)
					}
					return value.Undefined(), err
				}
			}
			unpin()
			if ptr != 0 {
				st.popPtr(ptr)
			}
			return obj, nil
		}
		var stackKeys [16]string
		var keys []string
		if n <= len(stackKeys) {
			keys = stackKeys[:0]
			for k := range x {
				keys = append(keys, k)
			}
			for i := 1; i < len(keys); i++ {
				cur := keys[i]
				j := i - 1
				for j >= 0 && keys[j] > cur {
					keys[j+1] = keys[j]
					j--
				}
				keys[j+1] = cur
			}
		} else {
			keys = make([]string, 0, n)
			for k := range x {
				keys = append(keys, k)
			}
			slices.Sort(keys)
		}
		unpin := v.PinVal(&obj)
		for _, k := range keys {
			if len(k) > st.limits.MaxStringBytes {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
			}
			if err := st.chargeNode(len(k) + 3); err != nil {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			ev, err := goToValueRec(v, x[k], depth+1, st)
			if err != nil {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
			if err := v.ObjectSet(obj, k, ev); err != nil {
				unpin()
				if ptr != 0 {
					st.popPtr(ptr)
				}
				return value.Undefined(), err
			}
		}
		unpin()
		if ptr != 0 {
			st.popPtr(ptr)
		}
		return obj, nil
	default:
		return value.Undefined(), fmt.Errorf("%w: unsupported Go type %T", ErrType, src)
	}
}

// ValueToGo converts an arena Value into a JSON-compatible Go value
// (nil, bool, float64, string, []any, map[string]any), enforcing ConvertLimits
// and rejecting cyclic references fail-closed with ErrType.
func ValueToGo(v *vm.VM, val value.Value, limits ConvertLimits) (any, error) {
	st := convState{
		limits: normalizeLimits(limits),
	}
	return valueToGoRec(v, val, 0, &st, false)
}

// ValueToOrderedGo converts an arena Value into a Go value using OrderedObject
// instead of map[string]any to preserve JS property insertion order.
func ValueToOrderedGo(v *vm.VM, val value.Value, limits ConvertLimits) (any, error) {
	st := convState{
		limits: normalizeLimits(limits),
	}
	return valueToGoRec(v, val, 0, &st, true)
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
		f := val.AsFloat64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, nil
		}
		return f, nil
	}
	if val.IsString() {
		s := v.Arena().ReadString(val.RefOffset())
		if len(s) > st.limits.MaxStringBytes {
			return nil, fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
		}
		if err := st.chargeNode(len(s) + 2); err != nil {
			return nil, err
		}
		return s, nil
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
		n := a.ArrayLen(off)
		remainNodes := st.limits.MaxNodes - st.nodes
		if remainNodes < 0 || uint64(n) > uint64(remainNodes) {
			st.popOff(off)
			return nil, fmt.Errorf("%w: array length %d exceeds MaxNodes (%d)", ErrLimitExceeded, n, st.limits.MaxNodes)
		}
		out := make([]any, n)
		for i := uint32(0); i < n; i++ {
			ev, err := valueToGoRec(v, a.ArrayGet(off, i), depth+1, st, ordered)
			if err != nil {
				st.popOff(off)
				return nil, err
			}
			out[i] = ev
		}
		st.popOff(off)
		return out, nil
	}

	if k == arena.KindObject {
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
		if err := st.chargeNode(2); err != nil {
			st.popOff(off)
			return nil, err
		}
		if ordered {
			keys := a.ObjectKeys(off)
			out := make(OrderedObject, 0, len(keys))
			for _, kOff := range keys {
				if b, ok := a.StringFirstByte(kOff); ok && b == 0 {
					continue
				}
				propVal, _ := a.ObjectGet(off, kOff)
				if propVal.IsUndefined() || v.IsCallable(propVal) {
					continue
				}
				ks := a.ReadString(kOff)
				if len(ks) > st.limits.MaxStringBytes {
					st.popOff(off)
					return nil, fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
				}
				if err := st.chargeNode(len(ks) + 3); err != nil {
					st.popOff(off)
					return nil, err
				}
				gv, err := valueToGoRec(v, propVal, depth+1, st, true)
				if err != nil {
					st.popOff(off)
					return nil, err
				}
				out = append(out, KV{Key: ks, Value: gv})
			}
			st.popOff(off)
			return out, nil
		}
		out := make(map[string]any, 8)
		var iterErr error
		a.ObjectForEachStringKey(off, func(kOff uint32) {
			if iterErr != nil {
				return
			}
			if b, ok := a.StringFirstByte(kOff); ok && b == 0 {
				return
			}
			propVal, _ := a.ObjectGet(off, kOff)
			if propVal.IsUndefined() || v.IsCallable(propVal) {
				return
			}
			ks := a.ReadString(kOff)
			if len(ks) > st.limits.MaxStringBytes {
				iterErr = fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
				return
			}
			if err := st.chargeNode(len(ks) + 3); err != nil {
				iterErr = err
				return
			}
			gv, err := valueToGoRec(v, propVal, depth+1, st, false)
			if err != nil {
				iterErr = err
				return
			}
			out[ks] = gv
		})
		st.popOff(off)
		if iterErr != nil {
			return nil, iterErr
		}
		return out, nil
	}

	st.popOff(off)
	return nil, fmt.Errorf("%w: unexpected arena cell kind %d", libcm.ErrRuntime, k)
}
