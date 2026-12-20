package vm

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) initWebStdlib() error {
	if err := vm.initURLSearchParamsStdlib(); err != nil {
		return err
	}
	if err := vm.initURLStdlib(); err != nil {
		return err
	}
	return vm.initStructuredCloneStdlib()
}

// ---- URLSearchParams ----

func (vm *VM) isURLSearchParams(v value.Value) bool {
	return v.IsObject() &&
		vm.arena.CellKindOf(v.RefOffset()) == arena.KindObject &&
		(vm.arena.CellFlagsOf(v.RefOffset())&objFlagURLParams) != 0
}

func (vm *VM) isURL(v value.Value) bool {
	return v.IsObject() &&
		vm.arena.CellKindOf(v.RefOffset()) == arena.KindObject &&
		(vm.arena.CellFlagsOf(v.RefOffset())&objFlagURL) != 0
}

func (vm *VM) urlParamsArray(pOff uint32) uint32 {
	pv, ok := vm.objectGetName(pOff, slotURLParams)
	if !ok || !vm.isValueArrayRef(pv) {
		return arena.NullOffset
	}
	return pv.RefOffset()
}

func (vm *VM) urlParamsPairs(pOff uint32) ([]string, error) {
	vaOff := vm.urlParamsArray(pOff)
	if vaOff == arena.NullOffset {
		return nil, nil
	}
	n := vm.arena.ValueArrayLen(vaOff)
	// Budget the copied names/values and room for callers' filtered slices.
	bytes := uint64(n)*32 + 32
	limit := uint64(vm.memoryBudget())
	if bytes > limit {
		return nil, libcm.ErrOutOfMemory
	}
	if err := vm.chargeFuel(1 + uint64(n)/16); err != nil {
		return nil, err
	}
	for i := uint32(0); i < n; i++ {
		v := vm.arena.ValueArrayGet(vaOff, i)
		if v.IsString() {
			bytes += uint64(len(vm.arena.StringBytes(v.RefOffset())))
		}
		if bytes > limit {
			return nil, libcm.ErrOutOfMemory
		}
	}
	if err := vm.chargeFuel(1 + bytes/32); err != nil {
		return nil, err
	}
	out := make([]string, n)
	for i := uint32(0); i < n; i++ {
		if i&31 == 0 {
			if err := vm.chargeFuel(0); err != nil {
				return nil, err
			}
		}
		v := vm.arena.ValueArrayGet(vaOff, i)
		if v.IsString() {
			out[i] = vm.arena.ReadString(v.RefOffset())
		}
	}
	return out, nil
}

// net/url may copy input, unescape fields and build escaped/normalized paths.
func (vm *VM) urlStringArg(v value.Value) (string, error) {
	if v.IsBigInt() {
		return vm.bigIntToString(v, 10)
	}
	if v.IsString() {
		b := vm.arena.StringBytes(v.RefOffset())
		if err := vm.chargeFuel(1 + uint64(len(b))/32); err != nil {
			return "", err
		}
		return string(b), nil
	}
	return vm.toStringNoAlloc(v), nil
}

func (vm *VM) chargeURLText(n uint64) error {
	if n > uint64(vm.memoryBudget())/8 {
		return libcm.ErrOutOfMemory
	}
	return vm.chargeFuel(1 + n/32)
}

func (vm *VM) setURLParamsPairs(pOff uint32, pairs []string) error {
	uP := vm.pinOff(&pOff)
	defer uP()

	vaOff, err := vm.allocValueArray(uint32(len(pairs)))
	if err != nil {
		return err
	}
	uVA := vm.pinOff(&vaOff)
	defer uVA()

	for i, s := range pairs {
		sOff, err := vm.allocString(s)
		if err != nil {
			return err
		}
		vm.arena.ValueArraySet(vaOff, uint32(i), value.StringRef(sOff))
	}
	if err := vm.objectSetName(pOff, slotURLParams, value.InternalRef(vaOff)); err != nil {
		return err
	}

	// If bound to a URL object, sync its href query string.
	if ownerVal, ok := vm.objectGetName(pOff, slotURLParamsOwner); ok && vm.isURL(ownerVal) {
		uOwner := vm.pinVal(&ownerVal)
		defer uOwner()
		if hv, ok := vm.objectGetName(ownerVal.RefOffset(), slotURLHref); ok && hv.IsString() {
			if u, err := vm.urlParsed(ownerVal); err == nil {
				u.RawQuery, err = vm.encodeURLSearchParams(pairs)
				if err != nil {
					return err
				}
				return vm.urlSave(ownerVal, u)
			} else if isFatalVMError(err) {
				return err
			}
		}
	}
	return nil
}

func (vm *VM) parseURLSearchParamsString(raw string) ([]string, error) {
	if strings.HasPrefix(raw, "?") {
		raw = raw[1:]
	}
	if raw == "" {
		return nil, nil
	}
	if err := vm.chargeURLText(uint64(len(raw))); err != nil {
		return nil, err
	}
	maxBytes := int(vm.memoryBudget())
	var pairs []string
	estBytes := 0
	rem := raw
	for len(rem) > 0 {
		var part string
		if sep := strings.IndexByte(rem, '&'); sep >= 0 {
			part = rem[:sep]
			rem = rem[sep+1:]
		} else {
			part = rem
			rem = ""
		}
		if part == "" {
			continue
		}
		if err := vm.chargeFuel(1 + uint64(len(part))/32); err != nil {
			return nil, err
		}
		var k, v string
		if idx := strings.IndexByte(part, '='); idx >= 0 {
			k, v = part[:idx], part[idx+1:]
		} else {
			k, v = part, ""
		}
		if dk, err := url.QueryUnescape(k); err == nil {
			k = dk
		}
		if dv, err := url.QueryUnescape(v); err == nil {
			v = dv
		}
		estBytes += 32 + len(k) + len(v)
		if estBytes > maxBytes {
			return nil, libcm.ErrOutOfMemory
		}
		pairs = append(pairs, k, v)
	}
	return pairs, nil
}

func (vm *VM) encodeURLSearchParams(pairs []string) (string, error) {
	if err := vm.chargeFuel(1 + uint64(len(pairs))/32); err != nil {
		return "", err
	}
	bytes := uint64(len(pairs))
	for _, s := range pairs {
		bytes += 3 * uint64(len(s))
	}
	if bytes > uint64(vm.memoryBudget())/2 {
		return "", libcm.ErrOutOfMemory
	}
	if err := vm.chargeFuel(1 + bytes/32); err != nil {
		return "", err
	}
	var sb strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		if i > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(url.QueryEscape(pairs[i]))
		sb.WriteByte('=')
		sb.WriteString(url.QueryEscape(pairs[i+1]))
	}
	return sb.String(), nil
}

func (vm *VM) newURLSearchParams(pairs []string, ownerURL value.Value) (uint32, error) {
	uOwner := vm.pinVal(&ownerURL)
	defer uOwner()

	objOff, err := vm.allocObject(vm.getWellKnown(wkURLSearchParamsProto))
	if err != nil {
		return arena.NullOffset, err
	}
	vm.arena.SetCellFlags(objOff, objFlagURLParams)
	uObj := vm.pinOff(&objOff)
	defer uObj()

	if !ownerURL.IsUndefined() {
		if err := vm.objectSetName(objOff, slotURLParamsOwner, ownerURL); err != nil {
			return arena.NullOffset, err
		}
	}
	// Populate pairs without re-triggering owner href rewrite during construction.
	vaOff, err := vm.allocValueArray(uint32(len(pairs)))
	if err != nil {
		return arena.NullOffset, err
	}
	uVA := vm.pinOff(&vaOff)
	defer uVA()
	for i, s := range pairs {
		sOff, err := vm.allocString(s)
		if err != nil {
			return arena.NullOffset, err
		}
		vm.arena.ValueArraySet(vaOff, uint32(i), value.StringRef(sOff))
	}
	if err := vm.objectSetName(objOff, slotURLParams, value.InternalRef(vaOff)); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) initURLSearchParamsStdlib() error {
	p := vm.getWellKnown(wkURLSearchParamsProto)
	uP := vm.pinOff(&p)
	defer uP()

	if err := vm.setGetter(p, "size", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get URLSearchParams.prototype.size called on incompatible receiver")
		}
		va := vm.urlParamsArray(thisVal.RefOffset())
		if va == arena.NullOffset {
			return value.Int32(0), nil
		}
		return value.Int32(int32(vm.arena.ValueArrayLen(va) / 2)), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(p, "get", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.get called on incompatible receiver")
		}
		if len(args) == 0 {
			return value.Null(), nil
		}
		name, err := vm.urlStringArg(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		pairs, err := vm.urlParamsPairs(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		for i := 0; i+1 < len(pairs); i += 2 {
			if pairs[i] == name {
				sOff, err := vm.allocString(pairs[i+1])
				if err != nil {
					return value.Undefined(), err
				}
				return value.StringRef(sOff), nil
			}
		}
		return value.Null(), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(p, "getAll", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.getAll called on incompatible receiver")
		}
		name := ""
		if len(args) > 0 {
			var err error
			name, err = vm.urlStringArg(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		pairs, err := vm.urlParamsPairs(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		arrOff, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		uArr := vm.pinOff(&arrOff)
		defer uArr()
		var idx uint32
		for i := 0; i+1 < len(pairs); i += 2 {
			if pairs[i] == name {
				sOff, err := vm.allocString(pairs[i+1])
				if err != nil {
					return value.Undefined(), err
				}
				if err := vm.arraySet(arrOff, idx, value.StringRef(sOff)); err != nil {
					return value.Undefined(), err
				}
				idx++
			}
		}
		return value.ObjectRef(arrOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(p, "has", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.has called on incompatible receiver")
		}
		if len(args) == 0 {
			return value.Bool(false), nil
		}
		name, err := vm.urlStringArg(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		hasValFilter := len(args) > 1 && !args[1].IsUndefined()
		valFilter := ""
		if hasValFilter {
			var err error
			valFilter, err = vm.urlStringArg(args[1])
			if err != nil {
				return value.Undefined(), err
			}
		}
		pairs, err := vm.urlParamsPairs(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		for i := 0; i+1 < len(pairs); i += 2 {
			if pairs[i] == name && (!hasValFilter || pairs[i+1] == valFilter) {
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(p, "set", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.set called on incompatible receiver")
		}
		if len(args) < 2 {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.set requires 2 arguments")
		}
		name, err := vm.urlStringArg(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		val, err := vm.urlStringArg(args[1])
		if err != nil {
			return value.Undefined(), err
		}
		pairs, err := vm.urlParamsPairs(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		out := make([]string, 0, len(pairs)+2)
		replaced := false
		for i := 0; i+1 < len(pairs); i += 2 {
			if pairs[i] == name {
				if !replaced {
					out = append(out, name, val)
					replaced = true
				}
			} else {
				out = append(out, pairs[i], pairs[i+1])
			}
		}
		if !replaced {
			out = append(out, name, val)
		}
		return value.Undefined(), vm.setURLParamsPairs(thisVal.RefOffset(), out)
	}); err != nil {
		return err
	}

	if err := vm.setMethod(p, "append", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.append called on incompatible receiver")
		}
		if len(args) < 2 {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.append requires 2 arguments")
		}
		name, err := vm.urlStringArg(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		val, err := vm.urlStringArg(args[1])
		if err != nil {
			return value.Undefined(), err
		}
		pairs, err := vm.urlParamsPairs(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		pairs = append(pairs, name, val)
		return value.Undefined(), vm.setURLParamsPairs(thisVal.RefOffset(), pairs)
	}); err != nil {
		return err
	}

	if err := vm.setMethod(p, "delete", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.delete called on incompatible receiver")
		}
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		name, err := vm.urlStringArg(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		hasValFilter := len(args) > 1 && !args[1].IsUndefined()
		valFilter := ""
		if hasValFilter {
			var err error
			valFilter, err = vm.urlStringArg(args[1])
			if err != nil {
				return value.Undefined(), err
			}
		}
		pairs, err := vm.urlParamsPairs(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		out := make([]string, 0, len(pairs))
		for i := 0; i+1 < len(pairs); i += 2 {
			if pairs[i] == name && (!hasValFilter || pairs[i+1] == valFilter) {
				continue
			}
			out = append(out, pairs[i], pairs[i+1])
		}
		return value.Undefined(), vm.setURLParamsPairs(thisVal.RefOffset(), out)
	}); err != nil {
		return err
	}

	if err := vm.setMethod(p, "keys", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.keys called on incompatible receiver")
		}
		return vm.newIteratorObject(iterKindURLParamsKeys, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}
	if err := vm.setMethod(p, "values", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.values called on incompatible receiver")
		}
		return vm.newIteratorObject(iterKindURLParamsValues, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}
	entriesFn := func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.entries called on incompatible receiver")
		}
		return vm.newIteratorObject(iterKindURLParamsEntries, thisVal, 0, value.Undefined())
	}
	if err := vm.setMethod(p, "entries", entriesFn); err != nil {
		return err
	}
	iterSym := vm.getWellKnown(wkSymIterator)
	if iterSym != arena.NullOffset {
		fnOff, err := vm.registerNative("entries", entriesFn)
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(p, iterSym, value.ObjectRef(fnOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if err := vm.setMethod(p, "forEach", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.forEach called on incompatible receiver")
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "callback is not a function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()
		var cbThis value.Value = value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uCbThis := vm.pinVal(&cbThis)
		defer uCbThis()

		pairs, err := vm.urlParamsPairs(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		for i := 0; i+1 < len(pairs); i += 2 {
			vOff, err := vm.allocString(pairs[i+1])
			if err != nil {
				return value.Undefined(), err
			}
			uV := vm.pinOff(&vOff)
			kOff, err := vm.allocString(pairs[i])
			uV()
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.callValue(cb, cbThis, []value.Value{value.StringRef(vOff), value.StringRef(kOff), thisVal}); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(p, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isURLSearchParams(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams.prototype.toString called on incompatible receiver")
		}
		pairs, err := vm.urlParamsPairs(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		s, err := vm.encodeURLSearchParams(pairs)
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	ctorOff, err := vm.registerNativeCtor("URLSearchParams", 0, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor URLSearchParams requires 'new'")
		}
		var pairs []string
		if len(args) > 0 && !args[0].IsUndefined() {
			init := args[0]
			uInit := vm.pinVal(&init)
			defer uInit()
			if init.IsString() {
				var err error
				pairs, err = vm.parseURLSearchParamsString(vm.arena.ReadString(init.RefOffset()))
				if err != nil {
					return value.Undefined(), err
				}
			} else if vm.isURLSearchParams(init) {
				var err error
				pairs, err = vm.urlParamsPairs(init.RefOffset())
				if err != nil {
					return value.Undefined(), err
				}
			} else if init.IsObject() && vm.arena.CellKindOf(init.RefOffset()) == arena.KindArray {
				n := vm.arena.ArrayLen(init.RefOffset())
				if err := vm.checkArrayAllocLimit(uint64(n), 32); err != nil {
					return value.Undefined(), err
				}
				maxBytes := vm.maxGoAllocBytes()
				estBytes := 0
				for i := uint32(0); i < n; i++ {
					entry := vm.arena.ArrayGet(init.RefOffset(), i)
					if !entry.IsObject() || vm.arena.CellKindOf(entry.RefOffset()) != arena.KindArray || vm.arena.ArrayLen(entry.RefOffset()) != 2 {
						return value.Undefined(), vm.throwNewError("TypeError", "URLSearchParams tuple must have exactly 2 elements")
					}
					k, err := vm.urlStringArg(vm.arena.ArrayGet(entry.RefOffset(), 0))
					if err != nil {
						return value.Undefined(), err
					}
					v, err := vm.urlStringArg(vm.arena.ArrayGet(entry.RefOffset(), 1))
					if err != nil {
						return value.Undefined(), err
					}
					estBytes += 32 + len(k) + len(v)
					if estBytes > maxBytes {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					pairs = append(pairs, k, v)
				}
			} else if init.IsObject() {
				keyAtoms := vm.arena.ObjectKeysEnumerable(init.RefOffset())
				keyBytes := uint64(len(keyAtoms)) * 32
				if keyBytes > uint64(vm.memoryBudget()) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(keyAtoms))/16); err != nil {
					return value.Undefined(), err
				}
				keyNames := make([]string, 0, len(keyAtoms))
				for _, kAtom := range keyAtoms {
					if vm.isInternalKeyAtom(kAtom) || vm.arena.CellKindOf(kAtom) == arena.KindSymbol {
						continue
					}
					rawKey := vm.arena.StringBytes(kAtom)
					keyBytes += uint64(len(rawKey))
					if keyBytes > uint64(vm.memoryBudget()) {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					if err := vm.chargeFuel(1 + uint64(len(rawKey))/32); err != nil {
						return value.Undefined(), err
					}
					keyNames = append(keyNames, string(rawKey))
				}
				maxBytes := vm.maxGoAllocBytes()
				estBytes := 0
				for _, key := range keyNames {
					if err := vm.chargeFuel(1); err != nil {
						return value.Undefined(), err
					}
					v, err := vm.getProp(init, key)
					if err != nil {
						return value.Undefined(), err
					}
					vs, err := vm.urlStringArg(v)
					if err != nil {
						return value.Undefined(), err
					}
					estBytes += 32 + len(key) + len(vs)
					if estBytes > maxBytes {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					pairs = append(pairs, key, vs)
				}
			} else {
				raw, err := vm.urlStringArg(init)
				if err != nil {
					return value.Undefined(), err
				}
				pairs, err = vm.parseURLSearchParamsString(raw)
				if err != nil {
					return value.Undefined(), err
				}
			}
		}
		objOff, err := vm.newURLSearchParams(pairs, value.Undefined())
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkURLSearchParamsCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()
	if err := vm.objectSetName(ctorOff, "prototype", value.ObjectRef(vm.getWellKnown(wkURLSearchParamsProto))); err != nil {
		return err
	}
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	return vm.objectSetName(g, "URLSearchParams", value.ObjectRef(ctorOff))
}

// ---- URL ----

func (vm *VM) parseWhatwgURL(input, base string, hasBase bool) (*url.URL, error) {
	if err := vm.chargeURLText(uint64(len(input)) + uint64(len(base))); err != nil {
		return nil, err
	}
	u, err := url.Parse(input)
	if err != nil {
		return nil, err
	}
	if hasBase {
		bu, err := url.Parse(base)
		if err != nil || bu.Scheme == "" {
			return nil, fmt.Errorf("invalid base URL")
		}
		u = bu.ResolveReference(u)
	}
	if u.Scheme == "" {
		return nil, fmt.Errorf("missing scheme")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	// Normalize empty path to "/" for special schemes (http/https/ws/wss/ftp).
	if isSpecialScheme(u.Scheme) && u.Path == "" && u.Host != "" {
		u.Path = "/"
	}
	return u, nil
}

func isSpecialScheme(s string) bool {
	switch s {
	case "http", "https", "ws", "wss", "ftp", "file":
		return true
	}
	return false
}

func defaultPortForScheme(scheme string) string {
	switch scheme {
	case "http", "ws":
		return "80"
	case "https", "wss":
		return "443"
	case "ftp":
		return "21"
	}
	return ""
}

func formatURLHost(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port != "" && port == defaultPortForScheme(u.Scheme) {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		return host + ":" + port
	}
	return host
}

func formatURLHref(u *url.URL) string {
	cp := *u
	if cp.Host != "" {
		cp.Host = formatURLHost(&cp)
	}
	if isSpecialScheme(cp.Scheme) && cp.Path == "" && cp.Host != "" {
		cp.Path = "/"
	}
	return cp.String()
}

func (vm *VM) urlParsed(thisVal value.Value) (*url.URL, error) {
	if !vm.isURL(thisVal) {
		return nil, vm.throwNewError("TypeError", "URL method called on incompatible receiver")
	}
	hv, ok := vm.objectGetName(thisVal.RefOffset(), slotURLHref)
	if !ok || !hv.IsString() {
		return nil, vm.throwNewError("TypeError", "Invalid URL receiver")
	}
	raw := vm.arena.StringBytes(hv.RefOffset())
	if err := vm.chargeURLText(uint64(len(raw))); err != nil {
		return nil, err
	}
	u, err := url.Parse(string(raw))
	if err != nil {
		return nil, vm.throwNewError("TypeError", "Invalid URL")
	}
	return u, nil
}

func (vm *VM) urlSave(thisVal value.Value, u *url.URL) error {
	bytes := uint64(len(u.Host) + len(u.Path) + len(u.RawPath) + len(u.RawQuery) + len(u.Fragment) + len(u.RawFragment) + len(u.Opaque) + len(u.Scheme))
	if err := vm.chargeURLText(bytes); err != nil {
		return err
	}
	uThis := vm.pinVal(&thisVal)
	defer uThis()
	sOff, err := vm.allocString(formatURLHref(u))
	if err != nil {
		return err
	}
	return vm.objectSetName(thisVal.RefOffset(), slotURLHref, value.StringRef(sOff))
}

func (vm *VM) initURLStdlib() error {
	up := vm.getWellKnown(wkURLProto)
	uUP := vm.pinOff(&up)
	defer uUP()

	strGetter := func(name string, extract func(*url.URL) string) error {
		return vm.setGetter(up, name, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			u, err := vm.urlParsed(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(extract(u))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		})
	}

	if err := vm.setGetterSetter(up, "href",
		func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			u, err := vm.urlParsed(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(formatURLHref(u))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		},
		func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !vm.isURL(thisVal) {
				return value.Undefined(), vm.throwNewError("TypeError", "set URL.prototype.href called on incompatible receiver")
			}
			s := ""
			var err error
			if len(args) > 0 {
				s, err = vm.urlStringArg(args[0])
				if err != nil {
					return value.Undefined(), err
				}
			}
			u, err := vm.parseWhatwgURL(s, "", false)
			if err != nil {
				if isFatalVMError(err) {
					return value.Undefined(), err
				}
				return value.Undefined(), vm.throwNewError("TypeError", "Invalid URL")
			}
			return value.Undefined(), vm.urlSave(thisVal, u)
		},
	); err != nil {
		return err
	}

	if err := strGetter("origin", func(u *url.URL) string {
		if u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "ws" || u.Scheme == "wss" || u.Scheme == "ftp" {
			return u.Scheme + "://" + formatURLHost(u)
		}
		return "null"
	}); err != nil {
		return err
	}
	if err := strGetter("protocol", func(u *url.URL) string { return u.Scheme + ":" }); err != nil {
		return err
	}
	if err := strGetter("hostname", func(u *url.URL) string {
		h := strings.ToLower(u.Hostname())
		if strings.Contains(h, ":") {
			return "[" + h + "]"
		}
		return h
	}); err != nil {
		return err
	}
	if err := strGetter("host", func(u *url.URL) string { return formatURLHost(u) }); err != nil {
		return err
	}
	if err := strGetter("port", func(u *url.URL) string {
		p := u.Port()
		if p == defaultPortForScheme(u.Scheme) {
			return ""
		}
		return p
	}); err != nil {
		return err
	}
	if err := vm.setGetterSetter(up, "pathname",
		func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			u, err := vm.urlParsed(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			p := u.EscapedPath()
			if p == "" && isSpecialScheme(u.Scheme) {
				p = "/"
			}
			sOff, err := vm.allocString(p)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		},
		func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			u, err := vm.urlParsed(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			if len(args) > 0 {
				p, err := vm.urlStringArg(args[0])
				if err != nil {
					return value.Undefined(), err
				}
				if !strings.HasPrefix(p, "/") && isSpecialScheme(u.Scheme) {
					p = "/" + p
				}
				u.Path = p
				u.RawPath = ""
			}
			return value.Undefined(), vm.urlSave(thisVal, u)
		},
	); err != nil {
		return err
	}

	if err := vm.setGetterSetter(up, "search",
		func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			u, err := vm.urlParsed(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			q := ""
			if u.RawQuery != "" {
				q = "?" + u.RawQuery
			}
			sOff, err := vm.allocString(q)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		},
		func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			u, err := vm.urlParsed(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			if len(args) > 0 {
				s, err := vm.urlStringArg(args[0])
				if err != nil {
					return value.Undefined(), err
				}
				s = strings.TrimPrefix(s, "?")
				u.RawQuery = s
			}
			return value.Undefined(), vm.urlSave(thisVal, u)
		},
	); err != nil {
		return err
	}

	if err := vm.setGetterSetter(up, "hash",
		func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			u, err := vm.urlParsed(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			h := ""
			if u.Fragment != "" {
				h = "#" + u.Fragment
			}
			sOff, err := vm.allocString(h)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		},
		func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			u, err := vm.urlParsed(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			if len(args) > 0 {
				s, err := vm.urlStringArg(args[0])
				if err != nil {
					return value.Undefined(), err
				}
				s = strings.TrimPrefix(s, "#")
				u.Fragment = s
			}
			return value.Undefined(), vm.urlSave(thisVal, u)
		},
	); err != nil {
		return err
	}

	if err := vm.setGetter(up, "searchParams", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		u, err := vm.urlParsed(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		pairs, err := vm.parseURLSearchParamsString(u.RawQuery)
		if err != nil {
			return value.Undefined(), err
		}
		pOff, err := vm.newURLSearchParams(pairs, thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(pOff), nil
	}); err != nil {
		return err
	}

	toHrefFn := func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		u, err := vm.urlParsed(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		sOff, err := vm.allocString(formatURLHref(u))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}
	if err := vm.setMethod(up, "toString", toHrefFn); err != nil {
		return err
	}
	if err := vm.setMethod(up, "toJSON", toHrefFn); err != nil {
		return err
	}

	ctorOff, err := vm.registerNativeCtor("URL", 1, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor URL requires 'new'")
		}
		if len(args) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Invalid URL")
		}
		input, err := vm.urlStringArg(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		hasBase := len(args) > 1 && !args[1].IsUndefined()
		base := ""
		if hasBase {
			base, err = vm.urlStringArg(args[1])
			if err != nil {
				return value.Undefined(), err
			}
		}
		u, err := vm.parseWhatwgURL(input, base, hasBase)
		if err != nil {
			if isFatalVMError(err) {
				return value.Undefined(), err
			}
			return value.Undefined(), vm.throwNewError("TypeError", "Invalid URL")
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkURLProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(objOff, objFlagURL)
		uObj := vm.pinOff(&objOff)
		defer uObj()

		sOff, err := vm.allocString(formatURLHref(u))
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectSetName(objOff, slotURLHref, value.StringRef(sOff)); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkURLCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()
	if err := vm.objectSetName(ctorOff, "prototype", value.ObjectRef(vm.getWellKnown(wkURLProto))); err != nil {
		return err
	}
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	return vm.objectSetName(g, "URL", value.ObjectRef(ctorOff))
}

// ---- structuredClone ----

func (vm *VM) initStructuredCloneStdlib() error {
	fnOff, err := vm.registerNative("structuredClone", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		val := args[0]
		uVal := vm.pinVal(&val)
		defer uVal()

		// Store seen [orig, clone] pairs in a GC-rooted KindValueArray so compaction
		// automatically updates every reference in the seen map!
		seenOff, err := vm.allocValueArray(8)
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetValueArrayLen(seenOff, 0)
		uSeen := vm.pinOff(&seenOff)
		defer uSeen()

		return vm.structuredCloneVal(val, &seenOff, 0)
	})
	if err != nil {
		return err
	}
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	return vm.objectSetName(g, "structuredClone", value.ObjectRef(fnOff))
}

func (vm *VM) seenLookup(seenOff uint32, orig value.Value) (value.Value, bool, error) {
	n := vm.arena.ValueArrayLen(seenOff)
	if err := vm.chargeFuel(1 + uint64(n/2)/16); err != nil {
		return value.Undefined(), false, err
	}
	for i := uint32(0); i+1 < n; i += 2 {
		if vm.arena.ValueArrayGet(seenOff, i) == orig {
			return vm.arena.ValueArrayGet(seenOff, i+1), true, nil
		}
	}
	return value.Undefined(), false, nil
}

func (vm *VM) seenRecord(seenOff *uint32, orig, clone value.Value) error {
	uOrig := vm.pinVal(&orig)
	defer uOrig()
	uClone := vm.pinVal(&clone)
	defer uClone()

	n := vm.arena.ValueArrayLen(*seenOff)
	if n+2 > vm.arena.ValueArrayCap(*seenOff) {
		newCap := vm.arena.ValueArrayCap(*seenOff) * 2
		if newCap < 8 {
			newCap = 8
		}
		newVA, err := vm.allocValueArray(newCap)
		if err != nil {
			return err
		}
		for i := uint32(0); i < n; i++ {
			vm.arena.ValueArraySet(newVA, i, vm.arena.ValueArrayGet(*seenOff, i))
		}
		vm.arena.SetValueArrayLen(newVA, n)
		*seenOff = newVA
	}
	vm.arena.SetValueArrayLen(*seenOff, n+2)
	vm.arena.ValueArraySet(*seenOff, n, orig)
	vm.arena.ValueArraySet(*seenOff, n+1, clone)
	return nil
}

func (vm *VM) structuredCloneVal(val value.Value, seenOff *uint32, depth int) (value.Value, error) {
	if err := vm.chargeFuel(1); err != nil {
		return value.Undefined(), err
	}
	if depth > 256 {
		return value.Undefined(), vm.throwNewError("RangeError", "Maximum structuredClone depth exceeded")
	}
	if val.IsUndefined() || val.IsNull() || val.IsBool() || val.IsNumber() || val.IsString() || val.IsBigInt() {
		return val, nil
	}
	if val.IsSymbol() {
		return value.Undefined(), vm.throwNewError("TypeError", "DataCloneError: Symbol could not be cloned")
	}
	if !val.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "DataCloneError: Value could not be cloned")
	}

	cached, ok, err := vm.seenLookup(*seenOff, val)
	if err != nil {
		return value.Undefined(), err
	}
	if ok {
		return cached, nil
	}

	uVal := vm.pinVal(&val)
	defer uVal()

	off := val.RefOffset()
	kind := vm.arena.CellKindOf(off)
	if kind == arena.KindClosure {
		return value.Undefined(), vm.throwNewError("TypeError", "DataCloneError: Function could not be cloned")
	}

	if kind == arena.KindArray {
		n := vm.arena.ArrayLen(off)
		cloneOff, err := vm.allocArray(n)
		if err != nil {
			return value.Undefined(), err
		}
		cloneVal := value.ObjectRef(cloneOff)
		uClone := vm.pinVal(&cloneVal)
		defer uClone()
		if err := vm.seenRecord(seenOff, val, cloneVal); err != nil {
			return value.Undefined(), err
		}
		for i := uint32(0); i < n; i++ {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			el, has := vm.arena.ArrayHasDenseElem(val.RefOffset(), i)
			if !has {
				continue
			}
			cEl, err := vm.structuredCloneVal(el, seenOff, depth+1)
			if err != nil {
				return value.Undefined(), err
			}
			if err := vm.arraySet(cloneVal.RefOffset(), i, cEl); err != nil {
				return value.Undefined(), err
			}
		}
		vm.arena.SetArrayLen(cloneVal.RefOffset(), n)
		return cloneVal, nil
	}

	if kind != arena.KindObject {
		return value.Undefined(), vm.throwNewError("TypeError", "DataCloneError: Value could not be cloned")
	}

	fl := vm.arena.CellFlagsOf(off)
	if fl&objFlagNativeFn != 0 {
		return value.Undefined(), vm.throwNewError("TypeError", "DataCloneError: Function could not be cloned")
	}
	if fl&objFlagPromise != 0 || fl&objFlagGenerator != 0 || fl&objFlagAsyncGen != 0 {
		return value.Undefined(), vm.throwNewError("TypeError", "DataCloneError: Object could not be cloned")
	}

	// Date
	if fl&objFlagDate != 0 {
		msVal, _ := vm.objectGetName(off, slotDateMs)
		cloneOff, err := vm.allocObject(vm.getWellKnown(wkDateProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(cloneOff, objFlagDate)
		cloneVal := value.ObjectRef(cloneOff)
		uClone := vm.pinVal(&cloneVal)
		defer uClone()
		if err := vm.objectSetName(cloneVal.RefOffset(), slotDateMs, msVal); err != nil {
			return value.Undefined(), err
		}
		if err := vm.seenRecord(seenOff, val, cloneVal); err != nil {
			return value.Undefined(), err
		}
		return cloneVal, nil
	}

	// RegExp
	if fl&objFlagRegExp != 0 {
		src, _ := vm.objectGetName(off, slotRegexSource)
		flg, _ := vm.objectGetName(off, slotRegexFlags)
		reVal, err := vm.newRegExpObject(vm.toStringNoAlloc(src), vm.toStringNoAlloc(flg))
		if err != nil {
			return value.Undefined(), err
		}
		uClone := vm.pinVal(&reVal)
		defer uClone()
		if err := vm.seenRecord(seenOff, val, reVal); err != nil {
			return value.Undefined(), err
		}
		return reVal, nil
	}

	// ArrayBuffer
	if fl&objFlagArrayBuffer != 0 {
		raw := vm.arena.ReadByteArray(vm.arrayBufferDataOff(off))
		newBuf, err := vm.newArrayBufferFromBytes(raw)
		if err != nil {
			return value.Undefined(), err
		}
		cloneVal := value.ObjectRef(newBuf)
		uClone := vm.pinVal(&cloneVal)
		defer uClone()
		if err := vm.seenRecord(seenOff, val, cloneVal); err != nil {
			return value.Undefined(), err
		}
		return cloneVal, nil
	}

	// TypedArray
	if fl&objFlagTypedArray != 0 {
		taKind, bufOff, byteOff, elemLen := vm.typedArrayInfo(off)
		clonedBufVal, err := vm.structuredCloneVal(value.ObjectRef(bufOff), seenOff, depth+1)
		if err != nil {
			return value.Undefined(), err
		}
		taOff, err := vm.newTypedArrayView(taKind, clonedBufVal.RefOffset(), byteOff, elemLen)
		if err != nil {
			return value.Undefined(), err
		}
		cloneVal := value.ObjectRef(taOff)
		uClone := vm.pinVal(&cloneVal)
		defer uClone()
		if err := vm.seenRecord(seenOff, val, cloneVal); err != nil {
			return value.Undefined(), err
		}
		return cloneVal, nil
	}

	// DataView
	if fl&objFlagDataView != 0 {
		bufOff, byteOff, byteLen := vm.dataViewInfo(off)
		clonedBufVal, err := vm.structuredCloneVal(value.ObjectRef(bufOff), seenOff, depth+1)
		if err != nil {
			return value.Undefined(), err
		}
		dvOff, err := vm.newDataView(clonedBufVal.RefOffset(), byteOff, byteLen)
		if err != nil {
			return value.Undefined(), err
		}
		cloneVal := value.ObjectRef(dvOff)
		uClone := vm.pinVal(&cloneVal)
		defer uClone()
		if err := vm.seenRecord(seenOff, val, cloneVal); err != nil {
			return value.Undefined(), err
		}
		return cloneVal, nil
	}

	// Map
	if fl&objFlagMap != 0 {
		cloneOff, err := vm.allocObject(vm.getWellKnown(wkMapProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(cloneOff, objFlagMap)
		cloneVal := value.ObjectRef(cloneOff)
		uClone := vm.pinVal(&cloneVal)
		defer uClone()
		vaOff, err := vm.allocValueArray(8)
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetValueArrayLen(vaOff, 0)
		if err := vm.objectSetName(cloneVal.RefOffset(), slotMapEntries, value.InternalRef(vaOff)); err != nil {
			return value.Undefined(), err
		}
		if err := vm.seenRecord(seenOff, val, cloneVal); err != nil {
			return value.Undefined(), err
		}
		ev, ok := vm.objectGetName(val.RefOffset(), slotMapEntries)
		if ok && vm.isValueArrayRef(ev) {
			n := vm.arena.ValueArrayLen(ev.RefOffset())
			for i := uint32(0); i+1 < n; i += 2 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				evNow, _ := vm.objectGetName(val.RefOffset(), slotMapEntries)
				k := vm.arena.ValueArrayGet(evNow.RefOffset(), i)
				if k.IsHole() {
					continue
				}
				v := vm.arena.ValueArrayGet(evNow.RefOffset(), i+1)
				uV := vm.pinVal(&v)
				ck, err := vm.structuredCloneVal(k, seenOff, depth+1)
				uV()
				if err != nil {
					return value.Undefined(), err
				}
				uCK := vm.pinVal(&ck)
				cv, err := vm.structuredCloneVal(v, seenOff, depth+1)
				uCK()
				if err != nil {
					return value.Undefined(), err
				}
				if err := vm.mapSetEntry(&cloneVal, ck, cv); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return cloneVal, nil
	}

	// Set
	if fl&objFlagSet != 0 {
		cloneOff, err := vm.allocObject(vm.getWellKnown(wkSetProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(cloneOff, objFlagSet)
		cloneVal := value.ObjectRef(cloneOff)
		uClone := vm.pinVal(&cloneVal)
		defer uClone()
		vaOff, err := vm.allocValueArray(8)
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetValueArrayLen(vaOff, 0)
		if err := vm.objectSetName(cloneVal.RefOffset(), slotSetEntries, value.InternalRef(vaOff)); err != nil {
			return value.Undefined(), err
		}
		if err := vm.seenRecord(seenOff, val, cloneVal); err != nil {
			return value.Undefined(), err
		}
		ev, ok := vm.objectGetName(val.RefOffset(), slotSetEntries)
		if ok && vm.isValueArrayRef(ev) {
			n := vm.arena.ValueArrayLen(ev.RefOffset())
			for i := uint32(0); i < n; i++ {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				evNow, _ := vm.objectGetName(val.RefOffset(), slotSetEntries)
				el := vm.arena.ValueArrayGet(evNow.RefOffset(), i)
				if el.IsHole() {
					continue
				}
				cel, err := vm.structuredCloneVal(el, seenOff, depth+1)
				if err != nil {
					return value.Undefined(), err
				}
				if err := vm.setAddEntry(&cloneVal, cel); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return cloneVal, nil
	}

	// Plain Object (own enumerable string properties)
	cloneOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	cloneVal := value.ObjectRef(cloneOff)
	uClone := vm.pinVal(&cloneVal)
	defer uClone()
	if err := vm.seenRecord(seenOff, val, cloneVal); err != nil {
		return value.Undefined(), err
	}

	rawKeys := vm.arena.ObjectKeysEnumerable(val.RefOffset())
	keyNames := make([]string, 0, len(rawKeys))
	for _, kAtom := range rawKeys {
		if vm.isInternalKeyAtom(kAtom) || vm.arena.CellKindOf(kAtom) == arena.KindSymbol {
			continue
		}
		if _, pFl, ok := vm.arena.ObjectGetEntry(val.RefOffset(), kAtom); ok && (pFl&arena.PropFlagEnumerable) == 0 {
			continue
		}
		keyNames = append(keyNames, vm.arena.ReadString(kAtom))
	}
	for _, kn := range keyNames {
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		kAtom, err := vm.internString(kn)
		if err != nil {
			return value.Undefined(), err
		}
		pv, err := vm.getPropertyAtom(val, kAtom)
		if err != nil {
			return value.Undefined(), err
		}
		cpv, err := vm.structuredCloneVal(pv, seenOff, depth+1)
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectSetName(cloneVal.RefOffset(), kn, cpv); err != nil {
			return value.Undefined(), err
		}
	}
	return cloneVal, nil
}
