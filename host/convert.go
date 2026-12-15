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
	"sort"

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
	visitingPtrs map[uintptr]bool
	visitingOffs map[uint32]bool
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

// GoToValue converts a Go value into an arena Value with deterministic key ordering
// (map[string]any keys are sorted lexicographically; OrderedObject preserves slice order),
// strict depth/node/byte/string limits, and fail-closed cycle detection.
func GoToValue(v *vm.VM, src any, limits ConvertLimits) (value.Value, error) {
	st := &convState{
		limits:       normalizeLimits(limits),
		visitingPtrs: make(map[uintptr]bool),
	}
	return goToValueRec(v, src, 0, st)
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
		if len(x) > 0 {
			ptr := reflect.ValueOf(x).Pointer()
			if ptr != 0 {
				if st.visitingPtrs[ptr] {
					return value.Undefined(), fmt.Errorf("%w: cyclic slice reference", ErrType)
				}
				st.visitingPtrs[ptr] = true
				defer delete(st.visitingPtrs, ptr)
			}
		}
		arr, err := v.NewArray(uint32(len(x)))
		if err != nil {
			return value.Undefined(), err
		}
		unpin := v.PinVal(&arr)
		defer unpin()
		for _, elem := range x {
			ev, err := goToValueRec(v, elem, depth+1, st)
			if err != nil {
				return value.Undefined(), err
			}
			if err := v.ArrayPush(arr, ev); err != nil {
				return value.Undefined(), err
			}
		}
		return arr, nil
	case []string:
		if err := st.chargeNode(2); err != nil {
			return value.Undefined(), err
		}
		arr, err := v.NewArray(uint32(len(x)))
		if err != nil {
			return value.Undefined(), err
		}
		unpin := v.PinVal(&arr)
		defer unpin()
		for _, s := range x {
			ev, err := goToValueRec(v, s, depth+1, st)
			if err != nil {
				return value.Undefined(), err
			}
			if err := v.ArrayPush(arr, ev); err != nil {
				return value.Undefined(), err
			}
		}
		return arr, nil
	case OrderedObject:
		if err := st.chargeNode(2); err != nil {
			return value.Undefined(), err
		}
		if len(x) > 0 {
			ptr := reflect.ValueOf(x).Pointer()
			if ptr != 0 {
				if st.visitingPtrs[ptr] {
					return value.Undefined(), fmt.Errorf("%w: cyclic OrderedObject reference", ErrType)
				}
				st.visitingPtrs[ptr] = true
				defer delete(st.visitingPtrs, ptr)
			}
		}
		obj, err := v.NewObject()
		if err != nil {
			return value.Undefined(), err
		}
		unpin := v.PinVal(&obj)
		defer unpin()
		for _, kv := range x {
			if len(kv.Key) > st.limits.MaxStringBytes {
				return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
			}
			if err := st.chargeNode(len(kv.Key) + 3); err != nil {
				return value.Undefined(), err
			}
			ev, err := goToValueRec(v, kv.Value, depth+1, st)
			if err != nil {
				return value.Undefined(), err
			}
			if err := v.ObjectSet(obj, kv.Key, ev); err != nil {
				return value.Undefined(), err
			}
		}
		return obj, nil
	case map[string]any:
		if err := st.chargeNode(2); err != nil {
			return value.Undefined(), err
		}
		if x != nil {
			ptr := reflect.ValueOf(x).Pointer()
			if ptr != 0 {
				if st.visitingPtrs[ptr] {
					return value.Undefined(), fmt.Errorf("%w: cyclic map reference", ErrType)
				}
				st.visitingPtrs[ptr] = true
				defer delete(st.visitingPtrs, ptr)
			}
		}
		obj, err := v.NewObject()
		if err != nil {
			return value.Undefined(), err
		}
		unpin := v.PinVal(&obj)
		defer unpin()
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(k) > st.limits.MaxStringBytes {
				return value.Undefined(), fmt.Errorf("%w: MaxStringBytes (%d) exceeded", ErrLimitExceeded, st.limits.MaxStringBytes)
			}
			if err := st.chargeNode(len(k) + 3); err != nil {
				return value.Undefined(), err
			}
			ev, err := goToValueRec(v, x[k], depth+1, st)
			if err != nil {
				return value.Undefined(), err
			}
			if err := v.ObjectSet(obj, k, ev); err != nil {
				return value.Undefined(), err
			}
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
	st := &convState{
		limits:       normalizeLimits(limits),
		visitingOffs: make(map[uint32]bool),
	}
	return valueToGoRec(v, val, 0, st, false)
}

// ValueToOrderedGo converts an arena Value into a Go value using OrderedObject
// instead of map[string]any to preserve JS property insertion order.
func ValueToOrderedGo(v *vm.VM, val value.Value, limits ConvertLimits) (any, error) {
	st := &convState{
		limits:       normalizeLimits(limits),
		visitingOffs: make(map[uint32]bool),
	}
	return valueToGoRec(v, val, 0, st, true)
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

	if st.visitingOffs[off] {
		return nil, fmt.Errorf("%w: circular reference in arena value", ErrType)
	}
	st.visitingOffs[off] = true
	defer delete(st.visitingOffs, off)

	if k == arena.KindArray {
		if err := st.chargeNode(2); err != nil {
			return nil, err
		}
		n := a.ArrayLen(off)
		remainNodes := st.limits.MaxNodes - st.nodes
		if remainNodes < 0 || uint64(n) > uint64(remainNodes) {
			return nil, fmt.Errorf("%w: array length %d exceeds MaxNodes (%d)", ErrLimitExceeded, n, st.limits.MaxNodes)
		}
		out := make([]any, n)
		for i := uint32(0); i < n; i++ {
			ev, err := valueToGoRec(v, a.ArrayGet(off, i), depth+1, st, ordered)
			if err != nil {
				return nil, err
			}
			out[i] = ev
		}
		return out, nil
	}

	if k == arena.KindObject {
		if iso, isDate, err := v.DateToISO(val); isDate {
			if err != nil {
				return nil, err
			}
			if err := st.chargeNode(len(iso) + 2); err != nil {
				return nil, err
			}
			return iso, nil
		}
		if err := st.chargeNode(2); err != nil {
			return nil, err
		}
		keys := a.ObjectKeys(off)
		if ordered {
			out := make(OrderedObject, 0, len(keys))
			for _, kOff := range keys {
				ks := a.ReadString(kOff)
				if vm.IsInternalKey(ks) {
					continue
				}
				propVal, _ := a.ObjectGet(off, kOff)
				if propVal.IsUndefined() || v.IsCallable(propVal) {
					continue
				}
				if err := st.chargeNode(len(ks) + 3); err != nil {
					return nil, err
				}
				gv, err := valueToGoRec(v, propVal, depth+1, st, ordered)
				if err != nil {
					return nil, err
				}
				out = append(out, KV{Key: ks, Value: gv})
			}
			return out, nil
		}
		out := make(map[string]any, len(keys))
		for _, kOff := range keys {
			ks := a.ReadString(kOff)
			if vm.IsInternalKey(ks) {
				continue
			}
			propVal, _ := a.ObjectGet(off, kOff)
			if propVal.IsUndefined() || v.IsCallable(propVal) {
				continue
			}
			if err := st.chargeNode(len(ks) + 3); err != nil {
				return nil, err
			}
			gv, err := valueToGoRec(v, propVal, depth+1, st, ordered)
			if err != nil {
				return nil, err
			}
			out[ks] = gv
		}
		return out, nil
	}

	return nil, fmt.Errorf("%w: unexpected arena cell kind %d", libcm.ErrRuntime, k)
}
