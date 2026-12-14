package vm

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) initJSONStdlib() error {
	jsonOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.setWellKnown(wkJSONObj, jsonOff)
	uJ := vm.pinOff(&jsonOff)
	defer uJ()

	if err := vm.setMethodLen(jsonOff, "parse", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var rawArg, reviver value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			rawArg = args[0]
		}
		if len(args) > 1 {
			reviver = args[1]
		}
		uRev := vm.pinVal(&reviver)
		defer uRev()
		raw, err := vm.toStringVal(rawArg)
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.chargeFuel(1 + uint64(len(raw))/16); err != nil {
			return value.Undefined(), err
		}
		unfiltered, err := vm.parseJSONString(raw)
		if err != nil {
			return value.Undefined(), err
		}
		if !vm.isCallable(reviver) {
			return unfiltered, nil
		}
		uUnf := vm.pinVal(&unfiltered)
		defer uUnf()
		rootOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		rootVal := value.ObjectRef(rootOff)
		uRoot := vm.pinVal(&rootVal)
		defer uRoot()
		if _, err := vm.createDataProperty(rootVal, vm.atoms.empty, unfiltered, true); err != nil {
			return value.Undefined(), err
		}
		return vm.internalizeJSONProperty(rootVal, vm.atoms.empty, reviver, 0)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(jsonOff, "stringify", 3, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		val := args[0]
		var replacer value.Value = value.Undefined()
		if len(args) > 1 {
			replacer = args[1]
		}
		indent := ""
		if len(args) > 2 && !args[2].IsUndefined() && !args[2].IsNull() {
			if args[2].IsNumber() {
				n := int(vm.toInt32(args[2]))
				if n > 10 {
					n = 10
				}
				if n > 0 {
					indent = strings.Repeat(" ", n)
				}
			} else if args[2].IsString() {
				s := vm.arena.ReadString(args[2].RefOffset())
				if len(s) > 10 {
					s = s[:10]
				}
				indent = s
			}
		}

		// Extract optional allowlist keys if replacer is an Array, or function replacer.
		var allowKeys []string
		var hasAllowList bool
		var replFn value.Value
		hasReplFn := false
		if replacer.IsObject() {
			rk := vm.arena.CellKindOf(replacer.RefOffset())
			if rk == arena.KindArray {
				hasAllowList = true
				n := vm.arena.ArrayLen(replacer.RefOffset())
				if err := vm.checkArrayAllocLimit(uint64(n), 16); err != nil {
					return value.Undefined(), err
				}
				seen := make(map[string]bool, n)
				for i := uint32(0); i < n; i++ {
					el := vm.arena.ArrayGet(replacer.RefOffset(), i)
					if el.IsString() || el.IsNumber() {
						ks := vm.toStringNoAlloc(el)
						if !seen[ks] {
							seen[ks] = true
							allowKeys = append(allowKeys, ks)
						}
					}
				}
			} else if rk == arena.KindClosure || (rk == arena.KindObject && (vm.arena.CellFlagsOf(replacer.RefOffset())&objFlagNativeFn) != 0) {
				hasReplFn = true
				replFn = replacer
			}
		}

		uVal := vm.pinVal(&val)
		defer uVal()
		uRep := vm.pinVal(&replFn)
		defer uRep()

		visiting := make(map[uint32]bool)
		out, ok, err := vm.stringifyValue(val, "", value.Undefined(), allowKeys, hasAllowList, replFn, hasReplFn, indent, 0, visiting)
		if err != nil {
			return value.Undefined(), err
		}
		if !ok {
			return value.Undefined(), nil
		}
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		if sOff, err := vm.internString("JSON"); err == nil {
			_ = vm.objectDefineProp(jsonOff, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		}
		uTag()
	}

	return vm.defineGlobal("JSON", value.ObjectRef(jsonOff))
}

func (vm *VM) stringifyValue(
	val value.Value,
	key string,
	holder value.Value,
	allowKeys []string,
	hasAllowList bool,
	replFn value.Value,
	hasReplFn bool,
	indent string,
	depth int,
	visiting map[uint32]bool,
) (string, bool, error) {
	if depth > vm.cfg.MaxJSONDepth {
		return "", false, vm.throwNewError("RangeError", "JSON.stringify maximum depth exceeded")
	}
	if err := vm.chargeFuel(1); err != nil {
		return "", false, err
	}
	uVal := vm.pinVal(&val)
	defer uVal()

	if hasReplFn {
		kOff, err := vm.allocString(key)
		if err != nil {
			return "", false, err
		}
		val, err = vm.callValue(replFn, holder, []value.Value{value.StringRef(kOff), val})
		if err != nil {
			return "", false, err
		}
	}

	if val.IsUndefined() || val.IsHole() || val.IsTDZ() {
		return "", false, nil
	}
	if val.IsNull() {
		return "null", true, nil
	}
	if val.IsBool() {
		if val.AsBool() {
			return "true", true, nil
		}
		return "false", true, nil
	}
	if val.IsNumber() {
		f := val.AsFloat64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "null", true, nil
		}
		return formatJSNumber(f), true, nil
	}
	if val.IsString() {
		b, _ := json.Marshal(vm.arena.ReadString(val.RefOffset()))
		return string(b), true, nil
	}
	if val.IsBigInt() {
		return "", false, vm.throwNewError("TypeError", "Do not know how to serialize a BigInt")
	}
	if !val.IsObject() {
		return "", false, nil
	}

	off := val.RefOffset()
	k := vm.arena.CellKindOf(off)
	if k == arena.KindClosure || (k == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) {
		return "", false, nil
	}
	if k == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagDate) != 0 {
		s, err := vm.dateToISOString(off)
		if err != nil {
			return "", false, err
		}
		b, _ := json.Marshal(s)
		return string(b), true, nil
	}

	if visiting[off] {
		return "", false, vm.throwNewError("TypeError", "Converting circular structure to JSON")
	}
	visiting[off] = true
	defer delete(visiting, off)

	if k == arena.KindArray {
		n := vm.arena.ArrayLen(off)
		if n == 0 {
			return "[]", true, nil
		}
		var sb strings.Builder
		sb.WriteByte('[')
		for i := uint32(0); i < n; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			if indent != "" {
				sb.WriteByte('\n')
				sb.WriteString(strings.Repeat(indent, depth+1))
			}
			el := vm.arena.ArrayGet(val.RefOffset(), i)
			s, ok, err := vm.stringifyValue(el, strconv.FormatUint(uint64(i), 10), val, allowKeys, hasAllowList, replFn, hasReplFn, indent, depth+1, visiting)
			if err != nil {
				return "", false, err
			}
			if !ok {
				sb.WriteString("null")
			} else {
				sb.WriteString(s)
			}
		}
		if indent != "" {
			sb.WriteByte('\n')
			sb.WriteString(strings.Repeat(indent, depth))
		}
		sb.WriteByte(']')
		return sb.String(), true, nil
	}

	// KindObject
	var keys []string
	if hasAllowList {
		keys = allowKeys
	} else {
		rawKeys := vm.arena.ObjectKeysEnumerable(off)
		keys = make([]string, 0, len(rawKeys))
		for _, ko := range rawKeys {
			ks := vm.arena.ReadString(ko)
			if !isInternalKey(ks) {
				keys = append(keys, ks)
			}
		}
	}

	var sb strings.Builder
	sb.WriteByte('{')
	written := 0
	for _, ks := range keys {
		ka, err := vm.internString(ks)
		if err != nil {
			return "", false, err
		}
		if !vm.arena.ObjectHas(val.RefOffset(), ka) {
			continue
		}
		v, err := vm.getPropertyAtom(val, ka)
		if err != nil {
			return "", false, err
		}
		s, ok, err := vm.stringifyValue(v, ks, val, allowKeys, hasAllowList, replFn, hasReplFn, indent, depth+1, visiting)
		if err != nil {
			return "", false, err
		}
		if !ok {
			continue
		}
		if written > 0 {
			sb.WriteByte(',')
		}
		if indent != "" {
			sb.WriteByte('\n')
			sb.WriteString(strings.Repeat(indent, depth+1))
		}
		kb, _ := json.Marshal(ks)
		sb.Write(kb)
		if indent != "" {
			sb.WriteString(": ")
		} else {
			sb.WriteByte(':')
		}
		sb.WriteString(s)
		written++
	}
	if written > 0 && indent != "" {
		sb.WriteByte('\n')
		sb.WriteString(strings.Repeat(indent, depth))
	}
	sb.WriteByte('}')
	return sb.String(), true, nil
}

// parseJSONString deterministically parses a JSON string directly into arena
// cells using encoding/json.Decoder token streaming, preserving exact source
// key insertion order, MaxJSONDepth, fuel metering, and GC rooting.
func (vm *VM) parseJSONString(raw string) (value.Value, error) {
	if !json.Valid([]byte(raw)) {
		return value.Undefined(), vm.throwNewError("SyntaxError", "Unexpected token in JSON")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	val, err := vm.parseJSONValue(dec, 0)
	if err != nil {
		return value.Undefined(), err
	}
	if extra, err := dec.Token(); err != io.EOF {
		return value.Undefined(), vm.throwNewError("SyntaxError", fmt.Sprintf("Unexpected token %v in JSON", extra))
	}
	return val, nil
}

func (vm *VM) parseJSONValue(dec *json.Decoder, depth int) (value.Value, error) {
	if depth > vm.cfg.MaxJSONDepth {
		return value.Undefined(), vm.throwNewError("RangeError", "JSON maximum nesting depth exceeded")
	}
	if err := vm.chargeFuel(1); err != nil {
		return value.Undefined(), err
	}
	tok, err := dec.Token()
	if err != nil {
		return value.Undefined(), vm.throwNewError("SyntaxError", err.Error())
	}
	switch t := tok.(type) {
	case nil:
		return value.Null(), nil
	case bool:
		return value.Bool(t), nil
	case json.Number:
		f, err := strconv.ParseFloat(string(t), 64)
		if err != nil {
			return value.Undefined(), vm.throwNewError("SyntaxError", err.Error())
		}
		return value.NumberOrInt32(f), nil
	case string:
		off, err := vm.allocString(t)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	case json.Delim:
		switch t {
		case '[':
			arrOff, err := vm.allocArray(4)
			if err != nil {
				return value.Undefined(), err
			}
			uA := vm.pinOff(&arrOff)
			defer uA()
			for dec.More() {
				ev, err := vm.parseJSONValue(dec, depth+1)
				if err != nil {
					return value.Undefined(), err
				}
				if _, err := vm.arrayPush(arrOff, ev); err != nil {
					return value.Undefined(), err
				}
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim(']') {
				return value.Undefined(), vm.throwNewError("SyntaxError", "Expected ']' in JSON array")
			}
			return value.ObjectRef(arrOff), nil
		case '{':
			objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			if err != nil {
				return value.Undefined(), err
			}
			uO := vm.pinOff(&objOff)
			defer uO()
			for dec.More() {
				kTok, err := dec.Token()
				if err != nil {
					return value.Undefined(), vm.throwNewError("SyntaxError", err.Error())
				}
				key, ok := kTok.(string)
				if !ok {
					return value.Undefined(), vm.throwNewError("SyntaxError", "Expected string key in JSON object")
				}
				ev, err := vm.parseJSONValue(dec, depth+1)
				if err != nil {
					return value.Undefined(), err
				}
				if err := vm.objectSetName(objOff, key, ev); err != nil {
					return value.Undefined(), err
				}
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim('}') {
				return value.Undefined(), vm.throwNewError("SyntaxError", "Expected '}' in JSON object")
			}
			return value.ObjectRef(objOff), nil
		default:
			return value.Undefined(), vm.throwNewError("SyntaxError", fmt.Sprintf("Unexpected delimiter %q in JSON", t))
		}
	default:
		return value.Undefined(), vm.throwNewError("SyntaxError", "Unexpected token in JSON")
	}
}

// GoToValue converts a Go JSON-compatible value into an arena Value,
// enforcing Config.MaxJSONDepth.
func (vm *VM) GoToValue(v any) (value.Value, error) {
	return vm.goToValueDepth(v, 0)
}

func (vm *VM) goToValueDepth(v any, depth int) (value.Value, error) {
	if depth > vm.cfg.MaxJSONDepth {
		return value.Undefined(), vm.throwNewError("RangeError", "JSON maximum nesting depth exceeded")
	}
	switch x := v.(type) {
	case nil:
		return value.Null(), nil
	case bool:
		return value.Bool(x), nil
	case float64:
		return value.NumberOrInt32(x), nil
	case int:
		return value.NumberOrInt32(float64(x)), nil
	case int64:
		return value.NumberOrInt32(float64(x)), nil
	case string:
		off, err := vm.allocString(x)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	case []any:
		arrOff, err := vm.allocArray(uint32(len(x)))
		if err != nil {
			return value.Undefined(), err
		}
		uA := vm.pinOff(&arrOff)
		defer uA()
		for _, item := range x {
			ev, err := vm.goToValueDepth(item, depth+1)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, ev); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(arrOff), nil
	case map[string]any:
		objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		uO := vm.pinOff(&objOff)
		defer uO()
		for k, val := range x {
			ev, err := vm.goToValueDepth(val, depth+1)
			if err != nil {
				return value.Undefined(), err
			}
			if err := vm.objectSetName(objOff, k, ev); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(objOff), nil
	default:
		return value.Undefined(), nil
	}
}

// ValueToGo converts an arena Value into a JSON-normalized Go value
// (nil, bool, float64, string, []any, map[string]any), enforcing
// Config.MaxJSONDepth and Config.MaxOutputBytes.
func (vm *VM) ValueToGo(v value.Value) (any, error) {
	budget := vm.cfg.MaxOutputBytes
	visiting := make(map[uint32]bool)
	return vm.valueToGoRec(v, 0, &budget, visiting)
}

func (vm *VM) valueToGoRec(v value.Value, depth int, budget *int, visiting map[uint32]bool) (any, error) {
	if depth > vm.cfg.MaxJSONDepth {
		return nil, fmt.Errorf("libcm: MaxJSONDepth (%d) exceeded", vm.cfg.MaxJSONDepth)
	}
	if v.IsUndefined() || v.IsNull() || v.IsHole() || v.IsTDZ() {
		*budget -= 4
		if *budget < 0 {
			return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
		}
		return nil, nil
	}
	if v.IsBool() {
		*budget -= 5
		if *budget < 0 {
			return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
		}
		return v.AsBool(), nil
	}
	if v.IsNumber() {
		*budget -= 8
		if *budget < 0 {
			return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
		}
		f := v.AsFloat64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, nil
		}
		return f, nil
	}
	if v.IsString() {
		s := vm.arena.ReadString(v.RefOffset())
		*budget -= len(s) + 2
		if *budget < 0 {
			return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
		}
		return s, nil
	}
	if !v.IsObject() {
		return nil, nil
	}
	off := v.RefOffset()
	k := vm.arena.CellKindOf(off)
	if k == arena.KindClosure || (k == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) {
		return nil, nil
	}
	if visiting[off] {
		return nil, vm.throwNewError("TypeError", "Converting circular structure to JSON")
	}
	visiting[off] = true
	defer delete(visiting, off)

	if k == arena.KindArray {
		n := vm.arena.ArrayLen(off)
		if err := vm.checkArrayAllocLimit(uint64(n), 16); err != nil {
			return nil, err
		}
		out := make([]any, n)
		*budget -= 2
		for i := uint32(0); i < n; i++ {
			ev, err := vm.valueToGoRec(vm.arena.ArrayGet(off, i), depth+1, budget, visiting)
			if err != nil {
				return nil, err
			}
			out[i] = ev
		}
		return out, nil
	}

	if k == arena.KindObject {
		if (vm.arena.CellFlagsOf(off) & objFlagDate) != 0 {
			s, err := vm.dateToISOString(off)
			if err != nil {
				return nil, err
			}
			*budget -= len(s) + 2
			return s, nil
		}
		keys := vm.arena.ObjectKeys(off)
		out := make(map[string]any, len(keys))
		*budget -= 2
		for _, kOff := range keys {
			ks := vm.arena.ReadString(kOff)
			if isInternalKey(ks) {
				continue
			}
			val, _ := vm.arena.ObjectGet(off, kOff)
			if val.IsUndefined() {
				continue
			}
			if val.IsObject() {
				vk := vm.arena.CellKindOf(val.RefOffset())
				if vk == arena.KindClosure || (vk == arena.KindObject && (vm.arena.CellFlagsOf(val.RefOffset())&objFlagNativeFn) != 0) {
					continue
				}
			}
			*budget -= len(ks) + 3
			if *budget < 0 {
				return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
			}
			ev, err := vm.valueToGoRec(val, depth+1, budget, visiting)
			if err != nil {
				return nil, err
			}
			out[ks] = ev
		}
		return out, nil
	}
	return nil, nil
}

// internalizeJSONProperty implements ES262 InternalizeJSONProperty(holder, name, reviver).
func (vm *VM) internalizeJSONProperty(holder value.Value, nameAtom uint32, reviver value.Value, depth int) (value.Value, error) {
	if depth > vm.cfg.MaxJSONDepth {
		return value.Undefined(), vm.throwNewError("RangeError", "JSON maximum nesting depth exceeded")
	}
	if err := vm.chargeFuel(1); err != nil {
		return value.Undefined(), err
	}
	uHolder := vm.pinVal(&holder)
	defer uHolder()
	uName := vm.pinOff(&nameAtom)
	defer uName()
	uRev := vm.pinVal(&reviver)
	defer uRev()

	val, err := vm.getPropertyAtom(holder, nameAtom)
	if err != nil {
		return value.Undefined(), err
	}
	uVal := vm.pinVal(&val)
	defer uVal()

	if val.IsObject() {
		isArr, err := vm.isArrayValue(val)
		if err != nil {
			return value.Undefined(), err
		}
		if isArr {
			lenVal, err := vm.getPropertyAtom(val, vm.atoms.length)
			if err != nil {
				return value.Undefined(), err
			}
			arrLen, err := vm.toLengthVal(lenVal)
			if err != nil {
				return value.Undefined(), err
			}
			for i := int64(0); i < arrLen; i++ {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				propAtom, err := vm.internString(strconv.FormatInt(i, 10))
				if err != nil {
					return value.Undefined(), err
				}
				uProp := vm.pinOff(&propAtom)
				newElem, err := vm.internalizeJSONProperty(val, propAtom, reviver, depth+1)
				if err != nil {
					uProp()
					return value.Undefined(), err
				}
				uNew := vm.pinVal(&newElem)
				if newElem.IsUndefined() {
					_, err = vm.deletePropertyAtom(val, propAtom)
				} else {
					_, err = vm.createDataProperty(val, propAtom, newElem, false)
				}
				uNew()
				uProp()
				if err != nil {
					return value.Undefined(), err
				}
			}
		} else {
			keysArrVal, err := vm.objectOwnKeysArray(val)
			if err != nil {
				return value.Undefined(), err
			}
			uKeys := vm.pinVal(&keysArrVal)
			defer uKeys()
			keysOff := keysArrVal.RefOffset()
			n := vm.arena.ArrayLen(keysOff)
			for i := uint32(0); i < n; i++ {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				kVal := vm.arena.ArrayGet(keysOff, i)
				propAtom, err := vm.propKeyAtom(kVal)
				if err != nil {
					return value.Undefined(), err
				}
				uProp := vm.pinOff(&propAtom)
				newElem, err := vm.internalizeJSONProperty(val, propAtom, reviver, depth+1)
				if err != nil {
					uProp()
					return value.Undefined(), err
				}
				uNew := vm.pinVal(&newElem)
				if newElem.IsUndefined() {
					_, err = vm.deletePropertyAtom(val, propAtom)
				} else {
					_, err = vm.createDataProperty(val, propAtom, newElem, false)
				}
				uNew()
				uProp()
				if err != nil {
					return value.Undefined(), err
				}
			}
		}
	}

	return vm.callValue(reviver, holder, []value.Value{value.StringRef(nameAtom), val})
}
