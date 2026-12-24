package libops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func (r *Runtime) bindPureHelpers(v *vm.VM, libObj value.Value) error {
	methods := []struct {
		name string
		fn   vm.HostFunc
	}{
		{"truncate", r.opTruncate},
		{"headTail", r.opHeadTail},
		{"numberLines", r.opNumberLines},
		{"__groupByKey", r.opGroupByKey},
		{"pick", r.opPick},
		{"__dedupeKey", r.opDedupeKey},
		{"compact", r.opCompact},
		{"text", r.opText},
	}
	poLib := v.PushPinOff(libObj.RefOffset())
	defer v.PopPinOff(poLib)
	for _, m := range methods {
		if err := setHostMethod(v, value.ObjectRef(v.GetPinOff(poLib)), m.name, m.fn); err != nil {
			return err
		}
	}
	return nil
}

// lib.truncate(text, opts?)
// opts may be a number (maxChars) or { maxChars?, maxBytes?, suffix?, ellipsis? }.
func (r *Runtime) opTruncate(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 || args[0].IsUndefined() || args[0].IsNull() {
		return v.NewString("")
	}
	text := v.ToString(args[0])
	if err := v.ChargeFuel(1 + uint64(len(text))/32); err != nil {
		return value.Undefined(), err
	}
	maxChars := 4000
	maxBytes := r.cfg.MaxOutputBytes
	suffix := "..."

	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
		if args[1].IsNumber() {
			n := int(args[1].AsFloat64())
			if n < 0 {
				n = 0
			}
			maxChars = n
		} else if args[1].IsObject() {
			opts, err := r.toGo(v, args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if m, ok := opts.(map[string]any); ok {
				if n, ok := optInt(m, "maxChars"); ok && n >= 0 {
					maxChars = n
				}
				if n, ok := optInt(m, "maxBytes"); ok && n >= 0 && n < maxBytes {
					maxBytes = n
				}
				if s, ok := optString(m, "suffix"); ok {
					suffix = s
				} else if s, ok := optString(m, "ellipsis"); ok {
					suffix = s
				}
			}
		}
	}

	out := truncateText(text, maxChars, maxBytes, suffix)
	return v.NewString(r.clampOutput(out))
}

func truncateText(text string, maxChars, maxBytes int, suffix string) string {
	if len(text) <= maxChars && len(text) <= maxBytes {
		return text
	}
	if maxChars <= 0 || maxBytes <= 0 {
		return ""
	}
	if len(text) <= maxBytes && withinRuneLimit(text, maxChars) {
		return text
	}
	limitRunes := maxChars
	if suffixRunes := utf8.RuneCountInString(suffix); suffixRunes < maxChars {
		limitRunes = maxChars - suffixRunes
	} else {
		suffix = ""
	}
	return sliceRunesBounded(text, limitRunes, maxBytes, suffix)
}

func withinRuneLimit(text string, maxChars int) bool {
	count := 0
	for range text {
		count++
		if count > maxChars {
			return false
		}
	}
	return true
}

func sliceRunesBounded(text string, limitRunes, maxBytes int, suffix string) string {
	var sb strings.Builder
	usedRunes := 0
	for _, ru := range text {
		if usedRunes >= limitRunes || sb.Len()+utf8.RuneLen(ru)+len(suffix) > maxBytes {
			break
		}
		sb.WriteRune(ru)
		usedRunes++
	}
	if sb.Len()+len(suffix) <= maxBytes {
		sb.WriteString(suffix)
	}
	return sb.String()
}

// lib.headTail(text, opts?)
// opts: { head?: number (default 20), tail?: number (default 10), separator?: string }
func (r *Runtime) opHeadTail(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 || args[0].IsUndefined() || args[0].IsNull() {
		return v.NewString("")
	}
	text, err := boundedText(v, args[0], maxTextBytes)
	if err != nil {
		return value.Undefined(), err
	}
	head := 20
	tail := 10
	customSep := ""
	hasCustomSep := false

	if len(args) >= 2 && args[1].IsObject() {
		opts, err := r.toGo(v, args[1])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
			if n, ok := optInt(m, "head"); ok && n >= 0 {
				head = n
			}
			if n, ok := optInt(m, "tail"); ok && n >= 0 {
				tail = n
			}
			if s, ok := optString(m, "separator"); ok {
				customSep = s
				hasCustomSep = true
			}
		}
	}

	lines, err := meteredSplitLines(v, text)
	if err != nil {
		return value.Undefined(), err
	}
	if head > len(lines) {
		head = len(lines)
	}
	if tail > len(lines) {
		tail = len(lines)
	}
	if head >= len(lines)-tail {
		return v.NewString(r.clampOutput(text))
	}
	omitted := len(lines) - head - tail
	sep := fmt.Sprintf("... (%d lines omitted) ...", omitted)
	if hasCustomSep {
		sep = customSep
	}
	parts := make([]string, 0, head+tail+1)
	if head > 0 {
		parts = append(parts, lines[:head]...)
	}
	parts = append(parts, sep)
	if tail > 0 {
		parts = append(parts, lines[len(lines)-tail:]...)
	}
	return v.NewString(r.clampOutput(strings.Join(parts, "\n")))
}

// lib.numberLines(text, opts?)
// opts may be a number (start line) or { start?, startLine?, sep?, separator?, pad? }.
func (r *Runtime) opNumberLines(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 || args[0].IsUndefined() || args[0].IsNull() {
		return v.NewString("")
	}
	text, err := boundedText(v, args[0], maxTextBytes)
	if err != nil {
		return value.Undefined(), err
	}
	start := 1
	sep := ": "
	pad := false

	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
		if args[1].IsNumber() {
			start = int(args[1].AsFloat64())
		} else if args[1].IsObject() {
			opts, err := r.toGo(v, args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if m, ok := opts.(map[string]any); ok {
				if n, ok := optInt(m, "start"); ok {
					start = n
				} else if n, ok := optInt(m, "startLine"); ok {
					start = n
				}
				if s, ok := optString(m, "sep"); ok {
					sep = s
				} else if s, ok := optString(m, "separator"); ok {
					sep = s
				}
				if b, ok := optBool(m, "pad"); ok {
					pad = b
				}
			}
		}
	}

	lines, err := meteredSplitLines(v, text)
	if err != nil {
		return value.Undefined(), err
	}
	out := formatNumberedLinesLimit(lines, start, sep, pad, r.cfg.MaxOutputBytes+4)
	return v.NewString(r.clampOutput(out))
}

func formatNumberedLines(lines []string, start int, sep string, pad bool) string {
	return formatNumberedLinesLimit(lines, start, sep, pad, 0)
}

func formatNumberedLinesLimit(lines []string, start int, sep string, pad bool, limit int) string {
	if len(lines) == 0 {
		return ""
	}
	width := 0
	if pad {
		lastNum := start + len(lines) - 1
		width = len(strconv.Itoa(lastNum))
	}
	var sb strings.Builder
	for i, line := range lines {
		if i > 0 {
			sb.WriteByte('\n')
		}
		numStr := strconv.Itoa(start + i)
		if pad && len(numStr) < width {
			sb.WriteString(strings.Repeat(" ", width-len(numStr)))
		}
		sb.WriteString(numStr)
		if limit > 0 {
			remaining := max(0, limit-sb.Len())
			if len(sep) > remaining {
				sb.WriteString(sep[:remaining])
				break
			}
			remaining -= len(sep)
			if len(line) > remaining {
				sb.WriteString(sep)
				sb.WriteString(line[:remaining])
				break
			}
		}
		sb.WriteString(sep)
		sb.WriteString(line)
		if limit > 0 && sb.Len() >= limit {
			break
		}
	}
	return sb.String()
}

// lib.__groupByKey(items, keyPath) — pure-Go @leaf backing lib.groupBy for string keys.
func (r *Runtime) opGroupByKey(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 2 {
		return value.Undefined(), v.ThrowTypeError("lib.groupBy(items, keyOrFn) requires 2 arguments")
	}
	if fastOut, handled, ferr := r.tryGroupByKeyFast(v, args[0], args[1]); handled {
		return fastOut, ferr
	}
	rawItems, err := r.toGo(v, args[0])
	if err != nil {
		return value.Undefined(), err
	}
	items, ok := rawItems.([]any)
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.groupBy: items must be an array")
	}
	keyPath := v.ToString(args[1])
	pathSegs := strings.Split(keyPath, ".")

	groupIdx := make(map[string]int)
	var groups host.OrderedObject
	for _, item := range items {
		kv, found := lookupPath(item, pathSegs)
		gk := "undefined"
		if found {
			gk = scalarKeyString(kv)
		}
		idx, exists := groupIdx[gk]
		if !exists {
			idx = len(groups)
			groupIdx[gk] = idx
			groups = append(groups, host.KV{Key: gk, Value: []any{item}})
		} else {
			groups[idx].Value = append(groups[idx].Value.([]any), item)
		}
	}
	if groups == nil {
		groups = host.OrderedObject{}
	}
	return r.toValue(v, groups)
}

func (r *Runtime) tryGroupByKeyFast(v *vm.VM, arrVal, keyArg value.Value) (value.Value, bool, error) {
	if r.cfg.Limits != host.DefaultConvertLimits() {
		return value.Undefined(), false, nil
	}
	a := v.Arena()
	if !arrVal.IsObject() || a.CellKindOf(arrVal.RefOffset()) != arena.KindArray || v.IsCallable(arrVal) {
		return value.Undefined(), false, nil
	}
	tOff := arrVal.RefOffset()
	tLen := a.ArrayLen(tOff)
	if tLen > 64 {
		return value.Undefined(), false, nil
	}
	var keyPath string
	if keyArg.IsString() {
		keyPath = a.ReadString(keyArg.RefOffset())
	} else {
		keyPath = v.ToString(keyArg)
	}
	if strings.ContainsRune(keyPath, '.') {
		return value.Undefined(), false, nil
	}

	// Pre-check that every item is a plain non-Date object with <= 16 primitive own string properties.
	var stackKVs [16]arena.PropKV
	for i := uint32(0); i < tLen; i++ {
		el := a.ArrayGet(tOff, i)
		if !el.IsObject() || a.CellKindOf(el.RefOffset()) != arena.KindObject || a.CellFlagsOf(el.RefOffset()) != 0 || v.IsCallable(el) {
			return value.Undefined(), false, nil
		}
		kvs := a.AppendObjectStringKVs(el.RefOffset(), stackKVs[:0], true)
		if len(kvs) > 16 {
			return value.Undefined(), false, nil
		}
		for _, kv := range kvs {
			if kv.Val.IsObject() || kv.Val.IsSymbol() {
				return value.Undefined(), false, nil
			}
		}
	}

	poSrc := v.PushPinOff(tOff)
	outObj, err := v.NewObjectWithCap(8)
	if err != nil {
		v.PopPinOff(poSrc)
		return value.Undefined(), true, err
	}
	poOut := v.PushPinOff(outObj.RefOffset())

	type groupEntry struct {
		key    string
		arrOff uint32
	}
	var stackGroups [8]groupEntry
	groups := stackGroups[:0]
	gcGroups := v.Arena().GCCount()
	refreshGroups := func() {
		outCur := value.ObjectRef(v.GetPinOff(poOut))
		for g := range groups {
			// Both the arrays and their key atoms can move. Resolve by
			// name rather than using the previous epoch's key offset.
			gv, _ := v.ObjectGet(outCur, groups[g].key)
			groups[g].arrOff = gv.RefOffset()
		}
		gcGroups = v.Arena().GCCount()
	}

	for i := uint32(0); i < tLen; i++ {
		if v.Arena().GCCount() != gcGroups {
			refreshGroups()
		}
		el := v.Arena().ArrayGet(v.GetPinOff(poSrc), i)
		poEl := v.PushPinOff(el.RefOffset())

		// Compute group key string.
		gk := "undefined"
		if kv, ok := v.ObjectGet(el, keyPath); ok && !kv.IsUndefined() && !kv.IsHole() && !kv.IsTDZ() {
			if kv.IsNull() {
				gk = "null"
			} else if kv.IsBool() {
				if kv.AsBool() {
					gk = "true"
				} else {
					gk = "false"
				}
			} else if kv.IsString() {
				gk = v.Arena().ReadString(kv.RefOffset())
			} else if kv.IsInt32() {
				gk = strconv.FormatInt(int64(kv.AsInt32()), 10)
			} else if kv.IsNumber() {
				f := kv.AsFloat64()
				if math.IsNaN(f) || math.IsInf(f, 0) {
					gk = "null"
				} else {
					gk = strconv.FormatFloat(f, 'f', -1, 64)
				}
			} else {
				gk = "null"
			}
		}

		// Find or create group array owned by poOut (so GC preserves it).
		grpIdx := -1
		for g := range groups {
			if groups[g].key == gk {
				grpIdx = g
				break
			}
		}
		if grpIdx < 0 {
			gArr, err := v.NewArray(0)
			if err != nil {
				v.PopPinOff(poEl)
				v.PopPinOff(poOut)
				v.PopPinOff(poSrc)
				return value.Undefined(), true, err
			}
			if err := v.ObjectSetPinned(poOut, gk, gArr); err != nil {
				v.PopPinOff(poEl)
				v.PopPinOff(poOut)
				v.PopPinOff(poSrc)
				return value.Undefined(), true, err
			}
			grpIdx = len(groups)
			groups = append(groups, groupEntry{key: gk, arrOff: gArr.RefOffset()})
			if v.Arena().GCCount() != gcGroups {
				refreshGroups()
			}
		}

		// Clone element object directly inside the arena (lex-sorted keys to match ValueToGo->GoToValue).
		curA := v.Arena()
		curElOff := v.GetPinOff(poEl)
		kvs := curA.AppendObjectStringKVs(curElOff, stackKVs[:0], true)
		cloned, err := v.NewObjectWithCap(uint32(len(kvs)))
		if err != nil {
			v.PopPinOff(poEl)
			v.PopPinOff(poOut)
			v.PopPinOff(poSrc)
			return value.Undefined(), true, err
		}
		poClone := v.PushPinOff(cloned.RefOffset())

		// Refresh kvs after NewObjectWithCap in case GC ran, and sort lexicographically.
		curA = v.Arena()
		kvs = curA.AppendObjectStringKVs(v.GetPinOff(poEl), stackKVs[:0], true)
		for aIdx := 1; aIdx < len(kvs); aIdx++ {
			cur := kvs[aIdx]
			curB := curA.StringBytes(cur.KeyOff)
			j := aIdx - 1
			for j >= 0 && bytes.Compare(curA.StringBytes(kvs[j].KeyOff), curB) > 0 {
				kvs[j+1] = kvs[j]
				j--
			}
			kvs[j+1] = cur
		}
		for idx := range kvs {
			gcSnap := v.Arena().GCCount()
			e := kvs[idx]
			if e.Val.IsUndefined() {
				continue
			}
			pv := e.Val
			if pv.IsHole() || pv.IsTDZ() {
				pv = value.Null()
			} else if pv.IsNumber() && !pv.IsInt32() {
				f := pv.AsFloat64()
				if math.IsNaN(f) || math.IsInf(f, 0) {
					pv = value.Null()
				}
			}
			if err := v.ObjectSetPinnedKeyOff(poClone, e.KeyOff, pv); err != nil {
				v.PopPinOff(poClone)
				v.PopPinOff(poEl)
				v.PopPinOff(poOut)
				v.PopPinOff(poSrc)
				return value.Undefined(), true, err
			}
			if v.Arena().GCCount() != gcSnap {
				curA = v.Arena()
				kvs = curA.AppendObjectStringKVs(v.GetPinOff(poEl), stackKVs[:0], true)
				for aIdx := 1; aIdx < len(kvs); aIdx++ {
					cur := kvs[aIdx]
					curB := curA.StringBytes(cur.KeyOff)
					j := aIdx - 1
					for j >= 0 && bytes.Compare(curA.StringBytes(kvs[j].KeyOff), curB) > 0 {
						kvs[j+1] = kvs[j]
						j--
					}
					kvs[j+1] = cur
				}
			}
		}
		clonedVal := value.ObjectRef(v.PopPinOff(poClone))
		v.PopPinOff(poEl)
		if v.Arena().GCCount() != gcGroups {
			refreshGroups()
		}
		poGrp := v.PushPinOff(groups[grpIdx].arrOff)
		if err := v.ArrayPushPinned(poGrp, clonedVal); err != nil {
			v.PopPinOff(poGrp)
			v.PopPinOff(poOut)
			v.PopPinOff(poSrc)
			return value.Undefined(), true, err
		}
		groups[grpIdx].arrOff = v.PopPinOff(poGrp)
	}

	res := value.ObjectRef(v.PopPinOff(poOut))
	v.PopPinOff(poSrc)
	return res, true, nil
}

// lib.pick(objOrArr, keys)
func (r *Runtime) opPick(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 2 {
		return value.Undefined(), v.ThrowTypeError("lib.pick(objOrArr, keys) requires 2 arguments")
	}
	if args[0].IsNull() || args[0].IsUndefined() {
		return args[0], nil
	}
	if fastOut, handled, ferr := r.tryPickFast(v, args[0], args[1]); handled {
		return fastOut, ferr
	}
	rawTarget, err := r.toGo(v, args[0])
	if err != nil {
		return value.Undefined(), err
	}
	rawKeys, err := r.toGo(v, args[1])
	if err != nil {
		return value.Undefined(), err
	}
	keysAny, ok := rawKeys.([]any)
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.pick: keys must be an array of strings")
	}
	keys := make([]string, len(keysAny))
	for i, k := range keysAny {
		if s, ok := k.(string); ok {
			keys[i] = s
		} else {
			keys[i] = fmt.Sprint(k)
		}
	}

	switch target := rawTarget.(type) {
	case map[string]any:
		return r.toValue(v, pickMap(target, keys))
	case []any:
		out := make([]any, len(target))
		for i, elem := range target {
			if m, ok := elem.(map[string]any); ok {
				out[i] = pickMap(m, keys)
			} else {
				out[i] = elem
			}
		}
		return r.toValue(v, out)
	default:
		return value.Undefined(), v.ThrowTypeError("lib.pick: target must be an object or array of objects")
	}
}

func (r *Runtime) tryPickFast(v *vm.VM, targetVal, keysVal value.Value) (value.Value, bool, error) {
	if r.cfg.Limits != host.DefaultConvertLimits() {
		return value.Undefined(), false, nil
	}
	a := v.Arena()
	if !targetVal.IsObject() || a.CellKindOf(targetVal.RefOffset()) != arena.KindArray || v.IsCallable(targetVal) {
		return value.Undefined(), false, nil
	}
	if !keysVal.IsObject() || a.CellKindOf(keysVal.RefOffset()) != arena.KindArray || v.IsCallable(keysVal) {
		return value.Undefined(), false, nil
	}
	kLen := a.ArrayLen(keysVal.RefOffset())
	if kLen > 16 {
		return value.Undefined(), false, nil
	}
	var stackKeys [16]string
	keys := stackKeys[:0]
	for i := uint32(0); i < kLen; i++ {
		kv := a.ArrayGet(keysVal.RefOffset(), i)
		if !kv.IsString() {
			return value.Undefined(), false, nil
		}
		keys = append(keys, a.ReadString(kv.RefOffset()))
	}

	tOff := targetVal.RefOffset()
	tLen := a.ArrayLen(tOff)
	if tLen > 64 {
		return value.Undefined(), false, nil
	}
	// Pre-check that every element is a plain non-Date object whose picked fields are primitives.
	for i := uint32(0); i < tLen; i++ {
		el := a.ArrayGet(tOff, i)
		if !el.IsObject() || a.CellKindOf(el.RefOffset()) != arena.KindObject || a.CellFlagsOf(el.RefOffset()) != 0 || v.IsCallable(el) {
			return value.Undefined(), false, nil
		}
		for _, k := range keys {
			if pv, ok := v.ObjectGet(el, k); ok && pv.IsObject() {
				return value.Undefined(), false, nil
			}
		}
	}

	poSrc := v.PushPinOff(tOff)
	outArr, err := v.NewArray(tLen)
	if err != nil {
		v.PopPinOff(poSrc)
		return value.Undefined(), true, err
	}
	poDst := v.PushPinOff(outArr.RefOffset())
	for i := uint32(0); i < tLen; i++ {
		el := a.ArrayGet(v.GetPinOff(poSrc), i)
		poEl := v.PushPinOff(el.RefOffset())
		obj, err := v.NewObjectWithCap(uint32(len(keys)))
		if err != nil {
			v.PopPinOff(poEl)
			v.PopPinOff(poDst)
			v.PopPinOff(poSrc)
			return value.Undefined(), true, err
		}
		poOut := v.PushPinOff(obj.RefOffset())
		for _, k := range keys {
			elCur := value.ObjectRef(v.GetPinOff(poEl))
			if pv, ok := v.ObjectGet(elCur, k); ok && !pv.IsUndefined() {
				if pv.IsNumber() {
					f := pv.AsFloat64()
					if math.IsNaN(f) || math.IsInf(f, 0) {
						pv = value.Null()
					}
				} else if pv.IsHole() || pv.IsTDZ() || pv.IsSymbol() {
					pv = value.Null()
				}
				if err := v.ObjectSetPinned(poOut, k, pv); err != nil {
					v.PopPinOff(poOut)
					v.PopPinOff(poEl)
					v.PopPinOff(poDst)
					v.PopPinOff(poSrc)
					return value.Undefined(), true, err
				}
			}
		}
		objOut := value.ObjectRef(v.PopPinOff(poOut))
		v.PopPinOff(poEl)
		if err := v.ArrayPushPinned(poDst, objOut); err != nil {
			v.PopPinOff(poDst)
			v.PopPinOff(poSrc)
			return value.Undefined(), true, err
		}
	}
	res := value.ObjectRef(v.PopPinOff(poDst))
	v.PopPinOff(poSrc)
	return res, true, nil
}

func pickMap(m map[string]any, keys []string) host.OrderedObject {
	out := make(host.OrderedObject, 0, len(keys))
	for _, k := range keys {
		if val, exists := m[k]; exists {
			out = append(out, host.KV{Key: k, Value: val})
		}
	}
	return out
}

// lib.__dedupeKey(items, keyPath?) — pure-Go @leaf backing lib.dedupe for value or string-key modes.
func (r *Runtime) opDedupeKey(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.dedupe(items, keyOrFn?) requires at least 1 argument")
	}
	rawItems, err := r.toGo(v, args[0])
	if err != nil {
		return value.Undefined(), err
	}
	items, ok := rawItems.([]any)
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.dedupe: items must be an array")
	}

	var pathSegs []string
	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
		kp := v.ToString(args[1])
		if kp != "" {
			pathSegs = strings.Split(kp, ".")
		}
	}

	seen := make(map[string]struct{}, len(items))
	out := make([]any, 0, len(items))
	for _, item := range items {
		var keyVal any = item
		if len(pathSegs) > 0 {
			if kv, found := lookupPath(item, pathSegs); found {
				keyVal = kv
			} else {
				keyVal = nil
			}
		}
		canon, err := json.Marshal(keyVal)
		if err != nil {
			canon = []byte(fmt.Sprint(keyVal))
		}
		ks := string(canon)
		if _, dup := seen[ks]; dup {
			continue
		}
		seen[ks] = struct{}{}
		out = append(out, item)
	}
	return r.toValue(v, out)
}

// lib.compact(val) — recursively removes null, undefined, "", [], and {} while preserving 0 and false.
func (r *Runtime) opCompact(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 || args[0].IsUndefined() || args[0].IsNull() {
		return value.Null(), nil
	}
	if fastOut, handled, ferr := r.tryCompactFast(v, args[0]); handled {
		return fastOut, ferr
	}
	raw, err := host.ValueToOrderedGo(v, args[0], r.cfg.Limits)
	if err != nil {
		return value.Undefined(), v.ThrowTypeError(err.Error())
	}
	if err := v.ChargeFuel(estimateGoValueFuel(raw)); err != nil {
		return value.Undefined(), err
	}
	compacted, ok := compactValue(raw)
	if !ok {
		switch raw.(type) {
		case []any:
			return r.toValue(v, []any{})
		case host.OrderedObject, map[string]any:
			return r.toValue(v, host.OrderedObject{})
		default:
			return value.Null(), nil
		}
	}
	return r.toValue(v, compacted)
}

func (r *Runtime) tryCompactFast(v *vm.VM, arg value.Value) (value.Value, bool, error) {
	if r.cfg.Limits != host.DefaultConvertLimits() {
		return value.Undefined(), false, nil
	}
	var stack [32]uint32
	nodes := 0
	if !compactCanFast(v, arg, 0, &nodes, stack[:0]) {
		return value.Undefined(), false, nil
	}
	res, keep, err := compactBuildValue(v, arg)
	if err != nil {
		return value.Undefined(), true, err
	}
	if !keep {
		if arg.IsObject() && !v.IsCallable(arg) {
			k := v.Arena().CellKindOf(arg.RefOffset())
			if k == arena.KindArray {
				arr, aerr := v.NewArray(0)
				return arr, true, aerr
			}
			if k == arena.KindObject {
				obj, oerr := v.NewObjectWithCap(0)
				return obj, true, oerr
			}
		}
		return value.Null(), true, nil
	}
	return res, true, nil
}

func compactCanFast(v *vm.VM, val value.Value, depth int, nodes *int, stack []uint32) bool {
	if depth > 32 {
		return false
	}
	*nodes++
	if *nodes > 2048 {
		return false
	}
	if !val.IsObject() {
		return !val.IsSymbol()
	}
	if v.IsCallable(val) {
		return true
	}
	off := val.RefOffset()
	for _, prev := range stack {
		if prev == off {
			return false
		}
	}
	a := v.Arena()
	k := a.CellKindOf(off)
	if k == arena.KindArray {
		elems, denseLen, totalLen := a.ArrayValuesInfo(off)
		if totalLen > 256 {
			return false
		}
		nextStack := append(stack, off)
		for i := uint32(0); i < denseLen; i++ {
			ev := a.ValueArrayGet(elems, i)
			if ev.IsHole() {
				continue
			}
			if !compactCanFast(v, ev, depth+1, nodes, nextStack) {
				return false
			}
		}
		return true
	}
	if k == arena.KindObject {
		if a.CellFlagsOf(off) != 0 {
			return false
		}
		var stackEntries [16]arena.PropEntry
		entries := a.AppendObjectStringEntries(off, stackEntries[:0], false, true)
		if len(entries) > 64 {
			return false
		}
		nextStack := append(stack, off)
		for _, e := range entries {
			if e.Val.IsUndefined() || (e.Val.IsObject() && v.IsCallable(e.Val)) {
				continue
			}
			if !compactCanFast(v, e.Val, depth+1, nodes, nextStack) {
				return false
			}
		}
		return true
	}
	return false
}

func sortPropEntriesByOrder(entries []arena.PropEntry) {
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
		return
	}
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

func compactBuildValue(v *vm.VM, val value.Value) (value.Value, bool, error) {
	if !val.IsObject() {
		if val.IsUndefined() || val.IsNull() || val.IsHole() || val.IsTDZ() {
			return value.Undefined(), false, nil
		}
		if val.IsBool() {
			return val, true, nil
		}
		if val.IsNumber() {
			if val.IsInt32() {
				return val, true, nil
			}
			f := val.AsFloat64()
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return value.Undefined(), false, nil
			}
			return value.NumberOrInt32(f), true, nil
		}
		if val.IsString() {
			if v.Arena().StringLen(val.RefOffset()) == 0 {
				return value.Undefined(), false, nil
			}
			return val, true, nil
		}
		return value.Undefined(), false, nil
	}
	if v.IsCallable(val) {
		return value.Undefined(), false, nil
	}

	off := val.RefOffset()
	a := v.Arena()
	k := a.CellKindOf(off)
	if k == arena.KindArray {
		poSrc := v.PushPinOff(off)
		outArr, err := v.NewArray(0)
		if err != nil {
			v.PopPinOff(poSrc)
			return value.Undefined(), false, err
		}
		poDst := v.PushPinOff(outArr.RefOffset())
		totalLen := v.Arena().ArrayLen(v.GetPinOff(poSrc))
		for i := uint32(0); i < totalLen; i++ {
			el := v.Arena().ArrayGet(v.GetPinOff(poSrc), i)
			cv, keep, err := compactBuildValue(v, el)
			if err != nil {
				v.PopPinOff(poDst)
				v.PopPinOff(poSrc)
				return value.Undefined(), false, err
			}
			if !keep {
				continue
			}
			if err := v.ArrayPushPinned(poDst, cv); err != nil {
				v.PopPinOff(poDst)
				v.PopPinOff(poSrc)
				return value.Undefined(), false, err
			}
		}
		dstOff := v.PopPinOff(poDst)
		v.PopPinOff(poSrc)
		if v.Arena().ArrayLen(dstOff) == 0 {
			return value.Undefined(), false, nil
		}
		return value.ObjectRef(dstOff), true, nil
	}

	poSrc := v.PushPinOff(off)
	var stackEntries [16]arena.PropEntry
	entries := a.AppendObjectStringEntries(off, stackEntries[:0], false, true)
	sortPropEntriesByOrder(entries)
	outObj, err := v.NewObjectWithCap(uint32(len(entries)))
	if err != nil {
		v.PopPinOff(poSrc)
		return value.Undefined(), false, err
	}
	poDst := v.PushPinOff(outObj.RefOffset())
	gcStart := v.Arena().GCCount()
	entries = v.Arena().AppendObjectStringEntries(v.GetPinOff(poSrc), stackEntries[:0], false, true)
	sortPropEntriesByOrder(entries)

	kept := 0
	for i := range entries {
		if v.Arena().GCCount() != gcStart {
			gcStart = v.Arena().GCCount()
			entries = v.Arena().AppendObjectStringEntries(v.GetPinOff(poSrc), stackEntries[:0], false, true)
			sortPropEntriesByOrder(entries)
		}
		e := entries[i]
		if e.Val.IsUndefined() || (e.Val.IsObject() && v.IsCallable(e.Val)) {
			continue
		}
		poKey := v.PushPinOff(e.KeyOff)
		cv, keep, err := compactBuildValue(v, e.Val)
		keyOff := v.PopPinOff(poKey)
		if err != nil {
			v.PopPinOff(poDst)
			v.PopPinOff(poSrc)
			return value.Undefined(), false, err
		}
		if !keep {
			continue
		}
		if err := v.ObjectSetPinnedKeyOff(poDst, keyOff, cv); err != nil {
			v.PopPinOff(poDst)
			v.PopPinOff(poSrc)
			return value.Undefined(), false, err
		}
		kept++
	}
	dstOff := v.PopPinOff(poDst)
	v.PopPinOff(poSrc)
	if kept == 0 {
		return value.Undefined(), false, nil
	}
	return value.ObjectRef(dstOff), true, nil
}

func compactValue(val any) (any, bool) {
	switch x := val.(type) {
	case nil:
		return nil, false
	case string:
		if x == "" {
			return nil, false
		}
		return x, true
	case []any:
		out := make([]any, 0, len(x))
		for _, elem := range x {
			if cv, ok := compactValue(elem); ok {
				out = append(out, cv)
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	case host.OrderedObject:
		out := make(host.OrderedObject, 0, len(x))
		for _, kv := range x {
			if cv, ok := compactValue(kv.Value); ok {
				out = append(out, host.KV{Key: kv.Key, Value: cv})
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, v := range x {
			if cv, ok := compactValue(v); ok {
				out[k] = cv
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	default:
		return x, true
	}
}

func lookupPath(item any, segs []string) (any, bool) {
	cur := item
	for _, seg := range segs {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func scalarKeyString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

const maxTextBytes = 1 << 20
const maxSplitLines = 64 << 10

func boundedText(v *vm.VM, val value.Value, maxBytes int) (string, error) {
	if val.IsString() && uint64(v.Arena().StringLen(val.RefOffset())) > uint64(maxBytes) {
		return "", v.ThrowRangeError("text input exceeds byte limit")
	}
	s := v.ToString(val)
	if len(s) > maxBytes {
		return "", v.ThrowRangeError("text input exceeds byte limit")
	}
	return s, nil
}

func meteredSplitLines(v *vm.VM, s string) ([]string, error) {
	if len(s) > maxTextBytes {
		return nil, v.ThrowRangeError("text input exceeds byte limit")
	}
	if err := v.ChargeFuel(1 + uint64(len(s))/64); err != nil {
		return nil, err
	}
	if strings.Count(s, "\n") >= maxSplitLines {
		return nil, v.ThrowRangeError("text input exceeds line limit")
	}
	return splitLines(s), nil
}

// splitLines is only used after meteredSplitLines has enforced both caps.
func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func optInt(m map[string]any, key string) (int, bool) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch n := raw.(type) {
	case float64:
		if math.IsNaN(n) {
			return 0, false
		}
		if n >= float64(math.MaxInt) {
			return math.MaxInt, true
		}
		if n <= float64(math.MinInt) {
			return math.MinInt, true
		}
		return int(n), true
	case int:
		return n, true
	default:
		return 0, false
	}
}

func optString(m map[string]any, key string) (string, bool) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return "", false
	}
	s, ok := raw.(string)
	return s, ok
}

func optBool(m map[string]any, key string) (bool, bool) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return false, false
	}
	b, ok := raw.(bool)
	return b, ok
}

// lib.text(value) formats a value as raw unescaped text.
func (r *Runtime) opText(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) == 0 {
		return r.toValue(v, "")
	}
	arg := args[0]
	if arg.IsString() {
		return r.chargeAndReturnText(v, v.Arena().ReadString(arg.RefOffset()), true)
	}
	if arg.IsUndefined() || arg.IsNull() {
		return r.toValue(v, "")
	}
	gv, err := r.toGo(v, arg)
	if err != nil {
		return value.Undefined(), err
	}
	s, chargeFuel := formatTextGoValue(v, arg, gv)
	return r.chargeAndReturnText(v, s, chargeFuel)
}

func (r *Runtime) chargeAndReturnText(v *vm.VM, s string, chargeFuel bool) (value.Value, error) {
	if chargeFuel {
		if err := v.ChargeFuel(1 + uint64(len(s))/32); err != nil {
			return value.Undefined(), err
		}
	}
	return r.toValue(v, r.clampOutput(s))
}

func formatTextGoValue(v *vm.VM, arg value.Value, gv any) (string, bool) {
	switch x := gv.(type) {
	case string:
		return x, false
	case []any:
		if blocks, ok := sliceTextBlocks(x, ""); ok {
			return formatSliceTextBlocks(blocks), true
		}
		return marshalTextFallback(v, arg, x)
	case map[string]any:
		if formatted, ok := formatObjectTextBlocks(x); ok {
			return formatted, true
		}
		return marshalTextFallback(v, arg, x)
	default:
		return v.ToString(arg), false
	}
}

func marshalTextFallback(v *vm.VM, arg value.Value, x any) (string, bool) {
	s, err := marshalIndentNoEscape(x)
	if err != nil {
		return v.ToString(arg), false
	}
	return s, true
}

type textSliceBlock struct {
	path       string
	start, end string
	text       string
}

func formatObjectTextBlocks(m map[string]any) (string, bool) {
	fallbackPath, _ := optString(m, "path")
	if fallbackPath == "" {
		fallbackPath, _ = optString(m, "file")
	}
	for _, listKey := range []string{"sections", "hits", "slices"} {
		if rawList, exists := m[listKey]; exists {
			if arr, ok := rawList.([]any); ok {
				if len(arr) == 0 {
					return "", true
				}
				if blocks, ok := sliceTextBlocks(arr, fallbackPath); ok {
					return formatSliceTextBlocks(blocks), true
				}
			}
		}
	}
	if blk, ok := extractTextBlock(m, ""); ok {
		return formatSliceTextBlocks([]textSliceBlock{blk}), true
	}
	return "", false
}

func extractTextBlock(m map[string]any, fallbackPath string) (textSliceBlock, bool) {
	var rawText any
	var okText bool
	for _, key := range []string{"text", "content", "snippet", "context"} {
		if v, ok := m[key]; ok {
			rawText = v
			okText = true
			break
		}
	}
	if !okText {
		return textSliceBlock{}, false
	}

	p, okPath := optString(m, "path")
	if !okPath || p == "" {
		p, okPath = optString(m, "file")
	}
	if (!okPath || p == "") && fallbackPath != "" {
		p = fallbackPath
		okPath = true
	}
	if !okPath || p == "" {
		if title, ok := optString(m, "title"); ok && title != "" {
			_, hasLine := m["line"]
			_, hasEnd := m["endLine"]
			_, hasLevel := m["level"]
			_, hasStart := m["start"]
			if hasLine || hasEnd || hasLevel || hasStart {
				p = title
				okPath = true
			}
		}
	}
	if !okPath || p == "" {
		return textSliceBlock{}, false
	}

	start := ""
	for _, sk := range []string{"start", "startLine", "line"} {
		if sv, ok := m[sk]; ok && sv != nil {
			start = scalarText(sv)
			break
		}
	}
	end := ""
	for _, ek := range []string{"end", "endLine"} {
		if ev, ok := m[ek]; ok && ev != nil {
			end = scalarText(ev)
			break
		}
	}

	return textSliceBlock{
		path:  p,
		start: start,
		end:   end,
		text:  scalarText(rawText),
	}, true
}

func sliceTextBlocks(gv []any, fallbackPath string) ([]textSliceBlock, bool) {
	if len(gv) == 0 {
		return nil, false
	}
	blocks := make([]textSliceBlock, 0, len(gv))
	for _, el := range gv {
		m, ok := el.(map[string]any)
		if !ok {
			return nil, false
		}
		blk, ok := extractTextBlock(m, fallbackPath)
		if !ok {
			return nil, false
		}
		blocks = append(blocks, blk)
	}
	return blocks, true
}

func scalarText(x any) string {
	switch t := x.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(b)
	}
}

func formatSliceTextBlocks(blocks []textSliceBlock) string {
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		var header string
		switch {
		case b.start != "" && b.end != "":
			header = fmt.Sprintf("--- %s:%s-%s ---", b.path, b.start, b.end)
		case b.start != "":
			header = fmt.Sprintf("--- %s:%s ---", b.path, b.start)
		default:
			header = fmt.Sprintf("--- %s ---", b.path)
		}
		parts = append(parts, header+"\n"+b.text)
	}
	return strings.Join(parts, "\n\n")
}

func marshalIndentNoEscape(x any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(x); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}
