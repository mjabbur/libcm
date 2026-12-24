package vm

import (
	"bytes"
	"math"
	"strings"
	"unicode"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) requireString(v value.Value, method string) (string, error) {
	if v.IsNull() || v.IsUndefined() {
		return "", vm.throwNewError("TypeError", "String.prototype."+method+" called on null or undefined")
	}
	return vm.toStringVal(v)
}

func (vm *VM) isRegExpVal(arg value.Value) (bool, error) {
	if !arg.IsObject() {
		return false, nil
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, arg)
	if symMatch := vm.getWellKnown(wkSymMatch); symMatch != arena.NullOffset {
		matcher, err := vm.getPropertyAtom(arg, symMatch)
		arg = vm.pinVals[pv]
		if err != nil {
			vm.pinVals = vm.pinVals[:pv]
			return false, err
		}
		if !matcher.IsUndefined() {
			vm.pinVals = vm.pinVals[:pv]
			return vm.isTruthy(matcher), nil
		}
	}
	vm.pinVals = vm.pinVals[:pv]
	return vm.arena.CellKindOf(arg.RefOffset()) == arena.KindObject &&
		(vm.arena.CellFlagsOf(arg.RefOffset())&objFlagRegExp) != 0, nil
}

func (vm *VM) callSymbolMethod2IfPresent(target value.Value, symWK uint32, symName string, arg0, arg1 value.Value) (value.Value, bool, error) {
	if !target.IsObject() {
		return value.Undefined(), false, nil
	}
	symOff := vm.getWellKnown(symWK)
	if symOff == arena.NullOffset {
		return value.Undefined(), false, nil
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, target, arg0, arg1)
	method, err := vm.getPropertyAtom(target, symOff)
	target = vm.pinVals[pv]
	arg0 = vm.pinVals[pv+1]
	arg1 = vm.pinVals[pv+2]
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		return value.Undefined(), true, err
	}
	if method.IsUndefined() || method.IsNull() {
		return value.Undefined(), false, nil
	}
	if !vm.isCallable(method) {
		return value.Undefined(), true, vm.throwNewError("TypeError", symName+" is not a function")
	}
	if vm.nativeArgTop+2 <= len(vm.nativeArgBuf) {
		base := vm.nativeArgTop
		vm.nativeArgBuf[base] = arg0
		vm.nativeArgBuf[base+1] = arg1
		vm.nativeArgTop = base + 2
		res, err := vm.callValue(method, target, vm.nativeArgBuf[base:base+2])
		vm.nativeArgTop = base
		return res, true, err
	}
	var callArgs [2]value.Value
	callArgs[0] = arg0
	callArgs[1] = arg1
	res, err := vm.callValue(method, target, callArgs[:])
	return res, true, err
}

func (vm *VM) callSymbolMethodIfPresent(target value.Value, symWK uint32, symName string, callArgs ...value.Value) (value.Value, bool, error) {
	if !target.IsObject() {
		return value.Undefined(), false, nil
	}
	symOff := vm.getWellKnown(symWK)
	if symOff == arena.NullOffset {
		return value.Undefined(), false, nil
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, target)
	vm.pinVals = append(vm.pinVals, callArgs...)
	method, err := vm.getPropertyAtom(target, symOff)
	target = vm.pinVals[pv]
	copy(callArgs, vm.pinVals[pv+1:pv+1+len(callArgs)])
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		return value.Undefined(), true, err
	}
	if method.IsUndefined() || method.IsNull() {
		return value.Undefined(), false, nil
	}
	if !vm.isCallable(method) {
		return value.Undefined(), true, vm.throwNewError("TypeError", symName+" is not a function")
	}
	res, err := vm.callValue(method, target, callArgs)
	return res, true, err
}

func (vm *VM) initStringStdlib() error {
	sp := vm.arena.GetRoot(arena.RootStringProto)
	uSP := vm.pinOff(&sp)
	defer uSP()
	if emptyAtom, err := vm.internString(""); err != nil {
		return err
	} else if err := vm.objectSetName(sp, slotPrimitiveVal, value.StringRef(emptyAtom)); err != nil {
		return err
	}
	if err := vm.objectDefineProp(sp, vm.atoms.length, value.Int32(0), arena.PropFlagLive); err != nil {
		return err
	}

	if err := vm.setMethod(sp, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsString() {
			return thisVal, nil
		}
		if prim, ok := vm.unboxPrimitive(thisVal); ok && prim.IsString() {
			return prim, nil
		}
		return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.toString requires that 'this' be a String")
	}); err != nil {
		return err
	}
	if err := vm.setMethod(sp, "valueOf", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsString() {
			return thisVal, nil
		}
		if prim, ok := vm.unboxPrimitive(thisVal); ok && prim.IsString() {
			return prim, nil
		}
		return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.valueOf requires that 'this' be a String")
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "concat", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "concat")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 {
			off, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		out := s
		for i := range args {
			part, err := vm.toStringVal(args[i])
			if err != nil {
				return value.Undefined(), err
			}
			out = concatWTF8(out, part)
		}
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "slice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "slice")
		if err != nil {
			return value.Undefined(), err
		}
		n := int64(utf16Len(s))
		start := int64(0)
		end := n
		if len(args) > 0 && !args[0].IsUndefined() {
			f, err := vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			start = clampRelativeIndex(f, n)
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			f, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			end = clampRelativeIndex(f, n)
		}
		var out string
		if end > start {
			out = SliceWTF8ByUTF16(s, int(start), int(end))
		}
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "substring", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "substring")
		if err != nil {
			return value.Undefined(), err
		}
		n := utf16Len(s)
		clampSub := func(v value.Value, def int) (int, error) {
			if v.IsUndefined() {
				return def, nil
			}
			f, err := vm.toIntegerOrInfinity(v)
			if err != nil {
				return 0, err
			}
			if math.IsInf(f, -1) || f < 0 {
				return 0, nil
			}
			if math.IsInf(f, 1) || f > float64(n) {
				return n, nil
			}
			return int(f), nil
		}
		start := 0
		end := n
		if len(args) > 0 {
			start, err = clampSub(args[0], 0)
			if err != nil {
				return value.Undefined(), err
			}
		}
		if len(args) > 1 {
			end, err = clampSub(args[1], n)
			if err != nil {
				return value.Undefined(), err
			}
		}
		if start > end {
			start, end = end, start
		}
		var out string
		if end > start {
			out = SliceWTF8ByUTF16(s, start, end)
		}
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	vm.collectionIDs.strSplit = int32(vm.nativeCount())
	if err := vm.setMethodLen(sp, "split", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.split called on null or undefined")
		}
		var sepArg, limArg value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			sepArg = args[0]
		}
		if len(args) > 1 {
			limArg = args[1]
		}
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, thisVal, sepArg, limArg)
		defer func() { vm.pinVals = vm.pinVals[:pv] }()

		if sepArg.IsObject() {
			if res, handled, err := vm.callSymbolMethod2IfPresent(sepArg, wkSymSplit, "Symbol.split", thisVal, limArg); handled {
				return res, err
			}
			thisVal = vm.pinVals[pv]
			sepArg = vm.pinVals[pv+1]
			limArg = vm.pinVals[pv+2]
		}

		// Zero-alloc ASCII fast path when both receiver and separator are already arena strings.
		limit := -1
		haveLimit := false
		if thisVal.IsString() && sepArg.IsString() {
			if !limArg.IsUndefined() {
				lf, err := vm.toNumberVal(limArg)
				thisVal = vm.pinVals[pv]
				sepArg = vm.pinVals[pv+1]
				if err != nil {
					return value.Undefined(), err
				}
				if math.IsNaN(lf) || math.IsInf(lf, 0) || lf == 0 {
					limit = 0
				} else {
					limit = int(vm.toUint32(value.Number(lf)))
				}
			}
			haveLimit = true
			if res, ok, err := vm.stringSplitASCIIFast(thisVal, sepArg, limit); ok || err != nil {
				return res, err
			}
			thisVal = vm.pinVals[pv]
			sepArg = vm.pinVals[pv+1]
		}

		s, err := vm.toStringVal(thisVal)
		thisVal = vm.pinVals[pv]
		sepArg = vm.pinVals[pv+1]
		limArg = vm.pinVals[pv+2]
		if err != nil {
			return value.Undefined(), err
		}
		if !haveLimit && !limArg.IsUndefined() {
			lf, err := vm.toNumberVal(limArg)
			sepArg = vm.pinVals[pv+1]
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsNaN(lf) || math.IsInf(lf, 0) || lf == 0 {
				limit = 0
			} else {
				limit = int(vm.toUint32(value.Number(lf)))
			}
		}
		var sep string
		if !sepArg.IsUndefined() {
			sep, err = vm.toStringVal(sepArg)
			sepArg = vm.pinVals[pv+1]
			if err != nil {
				return value.Undefined(), err
			}
		}
		if limit == 0 {
			arrOff, err := vm.allocArray(0)
			if err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(arrOff), nil
		}
		if sepArg.IsUndefined() {
			arrOff, err := vm.allocArray(1)
			if err != nil {
				return value.Undefined(), err
			}
			po := len(vm.pinOffs)
			vm.pinOffs = append(vm.pinOffs, arrOff)
			sOff, err := vm.allocString(s)
			arrOff = vm.pinOffs[po]
			if err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				return value.Undefined(), err
			}
			_, err = vm.arrayPush(arrOff, value.StringRef(sOff))
			arrOff = vm.pinOffs[po]
			vm.pinOffs = vm.pinOffs[:po]
			if err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(arrOff), nil
		}

		arrOff, err := vm.allocArray(0)
		if err != nil {
			return value.Undefined(), err
		}
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, arrOff)
		defer func() { vm.pinOffs = vm.pinOffs[:po] }()

		pushPart := func(p string) error {
			if err := vm.chargeFuel(1 + uint64(len(p))/32); err != nil {
				return err
			}
			sOff, err := vm.allocString(p)
			arrOff = vm.pinOffs[po]
			if err != nil {
				return err
			}
			_, err = vm.arrayPush(arrOff, value.StringRef(sOff))
			arrOff = vm.pinOffs[po]
			return err
		}

		count := 0
		if sep == "" {
			if isASCIIWTF8(s) {
				n := len(s)
				if limit >= 0 && limit < n {
					n = limit
				}
				for i := 0; i < n; i++ {
					if err := pushPart(s[i : i+1]); err != nil {
						return value.Undefined(), err
					}
				}
			} else {
				pos := 0
				var pending uint16
				for {
					if limit >= 0 && count >= limit {
						break
					}
					unit, newPos, newPending, ok := nextUTF16CodeUnit(s, pos, pending)
					if !ok {
						break
					}
					pos, pending = newPos, newPending
					var part string
					if unit < 0x80 {
						part = string(byte(unit))
					} else {
						part = string(appendUTF16UnitWTF8(nil, unit))
					}
					if err := pushPart(part); err != nil {
						return value.Undefined(), err
					}
					count++
				}
			}
		} else if isASCIIWTF8(s) && isASCIIWTF8(sep) {
			pos := 0
			for {
				if limit >= 0 && count >= limit {
					break
				}
				idx := strings.Index(s[pos:], sep)
				if idx < 0 {
					if err := pushPart(s[pos:]); err != nil {
						return value.Undefined(), err
					}
					break
				}
				if err := pushPart(s[pos : pos+idx]); err != nil {
					return value.Undefined(), err
				}
				count++
				pos += idx + len(sep)
			}
		} else {
			if err := vm.chargeFuel(1 + uint64(len(s)+len(sep))/32); err != nil {
				return value.Undefined(), err
			}
			u16S := decodeWTF8ToUTF16(s)
			u16Sep := decodeWTF8ToUTF16(sep)
			cur := 0
			for {
				if limit >= 0 && count >= limit {
					break
				}
				idx, err := indexUTF16Slice(u16S, u16Sep, cur, vm.chargeFuel)
				if err != nil {
					return value.Undefined(), err
				}
				if idx < 0 {
					if err := pushPart(EncodeUTF16ToWTF8(u16S[cur:])); err != nil {
						return value.Undefined(), err
					}
					break
				}
				if err := pushPart(EncodeUTF16ToWTF8(u16S[cur:idx])); err != nil {
					return value.Undefined(), err
				}
				count++
				cur = idx + len(u16Sep)
			}
		}
		return value.ObjectRef(arrOff), nil
	}); err != nil {
		return err
	}

	vm.collectionIDs.strTrim = int32(vm.nativeCount())
	if err := vm.setMethod(sp, "trim", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsString() {
			if res, ok, err := vm.stringTrimASCIIFast(thisVal); ok || err != nil {
				return res, err
			}
		}
		s, err := vm.requireString(thisVal, "trim")
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(strings.TrimFunc(s, isJSWhitespace))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(sp, "trimStart", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "trimStart")
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(strings.TrimLeftFunc(s, isJSWhitespace))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(sp, "trimEnd", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "trimEnd")
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(strings.TrimRightFunc(s, isJSWhitespace))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(sp, "toLowerCase", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "toLowerCase")
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(jsToLowerCase(s))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(sp, "toUpperCase", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "toUpperCase")
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(jsToUpperCase(s))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "startsWith", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "startsWith")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			isRE, err := vm.isRegExpVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if isRE {
				return value.Undefined(), vm.throwNewError("TypeError", "First argument to String.prototype.startsWith must not be a regular expression")
			}
			search, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		sLen := utf16Len(s)
		pos := 0
		if len(args) > 1 && !args[1].IsUndefined() {
			pf, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(pf, 1) || pf > float64(sLen) {
				pos = sLen
			} else if !math.IsInf(pf, -1) && pf > 0 {
				pos = int(pf)
			}
		}
		searchLen := utf16Len(search)
		if searchLen+pos > sLen {
			return value.Bool(false), nil
		}
		if isASCIIWTF8(s) && isASCIIWTF8(search) {
			return value.Bool(strings.HasPrefix(s[pos:], search)), nil
		}
		return value.Bool(SliceWTF8ByUTF16(s, pos, pos+searchLen) == search), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "endsWith", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "endsWith")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			isRE, err := vm.isRegExpVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if isRE {
				return value.Undefined(), vm.throwNewError("TypeError", "First argument to String.prototype.endsWith must not be a regular expression")
			}
			search, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		sLen := utf16Len(s)
		end := sLen
		if len(args) > 1 && !args[1].IsUndefined() {
			ef, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(ef, -1) || ef <= 0 {
				end = 0
			} else if !math.IsInf(ef, 1) && ef < float64(sLen) {
				end = int(ef)
			}
		}
		searchLen := utf16Len(search)
		start := end - searchLen
		if start < 0 {
			return value.Bool(false), nil
		}
		if isASCIIWTF8(s) && isASCIIWTF8(search) {
			return value.Bool(strings.HasSuffix(s[:end], search)), nil
		}
		return value.Bool(SliceWTF8ByUTF16(s, start, end) == search), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "includes", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "includes")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			isRE, err := vm.isRegExpVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if isRE {
				return value.Undefined(), vm.throwNewError("TypeError", "First argument to String.prototype.includes must not be a regular expression")
			}
			search, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		sLen := utf16Len(s)
		pos := 0
		if len(args) > 1 && !args[1].IsUndefined() {
			pf, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(pf, 1) || pf > float64(sLen) {
				pos = sLen
			} else if !math.IsInf(pf, -1) && pf > 0 {
				pos = int(pf)
			}
		}
		if isASCIIWTF8(s) && isASCIIWTF8(search) {
			return value.Bool(strings.Contains(s[pos:], search)), nil
		}
		return value.Bool(wtf8IndexUTF16(s, search, pos) >= 0), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "indexOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() {
			vm.pinnedVals = vm.pinnedVals[:savedPins]
			uThis()
		}()
		s, err := vm.requireString(thisVal, "indexOf")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			search, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		sLen := utf16Len(s)
		pos := 0
		if len(args) > 1 && !args[1].IsUndefined() {
			posF, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(posF, -1) || posF <= 0 {
				pos = 0
			} else if math.IsInf(posF, 1) || posF >= float64(sLen) {
				pos = sLen
			} else {
				pos = int(posF)
			}
		}
		if pos >= sLen {
			if search == "" {
				return value.Int32(int32(sLen)), nil
			}
			return value.Int32(-1), nil
		}
		return value.Int32(int32(wtf8IndexUTF16(s, search, pos))), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "lastIndexOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "lastIndexOf")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			search, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		sLen := utf16Len(s)
		pos := sLen
		if len(args) > 1 && !args[1].IsUndefined() {
			f, err := vm.toNumberVal(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if !math.IsNaN(f) {
				if math.IsInf(f, -1) || f <= 0 {
					pos = 0
				} else if !math.IsInf(f, 1) && math.Trunc(f) < float64(pos) {
					pos = int(math.Trunc(f))
				}
			}
		}
		if search == "" {
			return value.Int32(int32(pos)), nil
		}
		return value.Int32(int32(wtf8LastIndexUTF16(s, search, pos))), nil
	}); err != nil {
		return err
	}

	vm.collectionIDs.strReplace = int32(vm.nativeCount())
	if err := vm.setMethodLen(sp, "replace", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.stringReplace(thisVal, args, false)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "replaceAll", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.stringReplace(thisVal, args, true)
	}); err != nil {
		return err
	}

	vm.collectionIDs.strMatch = int32(vm.nativeCount())
	if err := vm.setMethodLen(sp, "match", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.match called on null or undefined")
		}
		if thisVal.IsString() && len(args) > 0 && args[0].IsObject() {
			if liVal, ok := vm.isUnmodifiedRegExpForStringMatch(args[0].RefOffset()); ok {
				return vm.regExpSymbolMatchUnmodified(args[0], thisVal, liVal)
			}
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var rxArg value.Value = value.Undefined()
		if len(args) > 0 {
			rxArg = args[0]
		}
		uRxArg := vm.pinVal(&rxArg)
		defer uRxArg()
		if res, handled, err := vm.callSymbolMethodIfPresent(rxArg, wkSymMatch, "Symbol.match", thisVal); handled {
			return res, err
		}
		s, err := vm.toStringVal(thisVal)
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
		pat := ""
		if !rxArg.IsUndefined() {
			pat, err = vm.toStringVal(rxArg)
			if err != nil {
				return value.Undefined(), err
			}
		}
		rx, err := vm.newRegExpObject(pat, "")
		if err != nil {
			return value.Undefined(), err
		}
		uRx := vm.pinVal(&rx)
		defer uRx()
		symMatch := vm.getWellKnown(wkSymMatch)
		matcher, err := vm.getPropertyAtom(rx, symMatch)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.callValue(matcher, rx, []value.Value{sVal})
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "search", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.search called on null or undefined")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var rxArg value.Value = value.Undefined()
		if len(args) > 0 {
			rxArg = args[0]
		}
		uRxArg := vm.pinVal(&rxArg)
		defer uRxArg()
		if res, handled, err := vm.callSymbolMethodIfPresent(rxArg, wkSymSearch, "Symbol.search", thisVal); handled {
			return res, err
		}
		s, err := vm.toStringVal(thisVal)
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
		pat := ""
		if !rxArg.IsUndefined() {
			pat, err = vm.toStringVal(rxArg)
			if err != nil {
				return value.Undefined(), err
			}
		}
		rx, err := vm.newRegExpObject(pat, "")
		if err != nil {
			return value.Undefined(), err
		}
		uRx := vm.pinVal(&rx)
		defer uRx()
		symSearch := vm.getWellKnown(wkSymSearch)
		searcher, err := vm.getPropertyAtom(rx, symSearch)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.callValue(searcher, rx, []value.Value{sVal})
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "matchAll", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.matchAll called on null or undefined")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		regexp := value.Undefined()
		if len(args) > 0 {
			regexp = args[0]
		}
		uRe := vm.pinVal(&regexp)
		defer uRe()
		if !regexp.IsUndefined() && !regexp.IsNull() {
			if regexp.IsObject() {
				isRE, err := vm.isRegExpVal(regexp)
				if err != nil {
					return value.Undefined(), err
				}
				if isRE {
					flagsVal, err := vm.getProp(regexp, "flags")
					if err != nil {
						return value.Undefined(), err
					}
					if flagsVal.IsUndefined() || flagsVal.IsNull() {
						return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.matchAll called with a non-global RegExp argument")
					}
					flagsStr, err := vm.toStringVal(flagsVal)
					if err != nil {
						return value.Undefined(), err
					}
					if !strings.Contains(flagsStr, "g") {
						return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.matchAll called with a non-global RegExp argument")
					}
				}
			}
			if res, handled, err := vm.callSymbolMethodIfPresent(regexp, wkSymMatchAll, "Symbol.matchAll", thisVal); handled {
				return res, err
			}
		}
		s, err := vm.toStringVal(thisVal)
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

		pat := ""
		if !regexp.IsUndefined() {
			if regexp.IsObject() && vm.arena.CellKindOf(regexp.RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(regexp.RefOffset())&objFlagRegExp) != 0 {
				sv, _ := vm.objectGetName(regexp.RefOffset(), slotRegexSource)
				pat = vm.toStringNoAlloc(sv)
			} else {
				pat, err = vm.toStringVal(regexp)
				if err != nil {
					return value.Undefined(), err
				}
			}
		}
		rx, err := vm.newRegExpObject(pat, "g")
		if err != nil {
			return value.Undefined(), err
		}
		uRx := vm.pinVal(&rx)
		defer uRx()
		symMatchAll := vm.getWellKnown(wkSymMatchAll)
		matcher, err := vm.getPropertyAtom(rx, symMatchAll)
		if err != nil {
			return value.Undefined(), err
		}
		if !vm.isCallable(matcher) {
			return value.Undefined(), vm.throwNewError("TypeError", "Symbol.matchAll is not a function")
		}
		return vm.callValue(matcher, rx, []value.Value{sVal})
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "padStart", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.stringPad(thisVal, args, true)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "padEnd", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.stringPad(thisVal, args, false)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "repeat", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "repeat")
		if err != nil {
			return value.Undefined(), err
		}
		isZero := true
		isInf := false
		var f float64
		if len(args) > 0 && !args[0].IsUndefined() {
			f, err = vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, 0) || f < 0 {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid repeat count")
			}
			if f > 0 {
				isZero = false
			}
		}
		if isZero || len(s) == 0 {
			off, err := vm.allocString("")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		if isInf || f > float64(maxRepeatBytes) {
			return value.Undefined(), vm.throwNewError("RangeError", "String.prototype.repeat exceeds 64 KiB cap")
		}
		count := int(f)
		if len(s) > maxRepeatBytes || count > maxRepeatBytes/len(s) {
			return value.Undefined(), vm.throwNewError("RangeError", "String.prototype.repeat exceeds 64 KiB cap")
		}
		if err := vm.chargeFuel(1 + uint64(len(s)*count)/32); err != nil {
			return value.Undefined(), err
		}
		var out string
		if count == 1 {
			out = s
		} else if len(s) >= 6 && s[len(s)-3] == 0xED && s[0] == 0xED {
			mid := concatWTF8(s[len(s)-3:], s[:3])
			if len(mid) == 4 {
				var sb strings.Builder
				sb.Grow(len(s)*count - 2*(count-1))
				sb.WriteString(s[:len(s)-3])
				for i := 0; i < count-1; i++ {
					sb.WriteString(mid)
					if len(s) > 6 {
						sb.WriteString(s[3 : len(s)-3])
					}
				}
				sb.WriteString(s[len(s)-3:])
				out = sb.String()
			} else {
				out = strings.Repeat(s, count)
			}
		} else {
			out = strings.Repeat(s, count)
		}
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "charAt", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.charAt called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		var posF float64
		if len(args) > 0 && !args[0].IsUndefined() {
			posF, err = vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if posF < 0 || math.IsInf(posF, 0) || posF > float64(len(s)*2) {
			off, err := vm.internString("")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		ch, ok := utf16CharAt(s, int(posF))
		if !ok {
			off, err := vm.internString("")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		off, err := vm.allocString(ch)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "charCodeAt", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "charCodeAt")
		if err != nil {
			return value.Undefined(), err
		}
		var posF float64
		if len(args) > 0 && !args[0].IsUndefined() {
			posF, err = vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if posF < 0 || math.IsInf(posF, 0) || posF > float64(len(s)*2) {
			return value.Number(math.NaN()), nil
		}
		unit, ok := UTF16UnitAt(s, int(posF))
		if !ok {
			return value.Number(math.NaN()), nil
		}
		return value.Int32(int32(unit)), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "at", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		s, err := vm.requireString(thisVal, "at")
		if err != nil {
			return value.Undefined(), err
		}
		n := utf16Len(s)
		var posF float64
		if len(args) > 0 && !args[0].IsUndefined() {
			posF, err = vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if math.IsInf(posF, 0) {
			return value.Undefined(), nil
		}
		var k int64
		if posF >= 0 {
			if posF >= float64(n) {
				return value.Undefined(), nil
			}
			k = int64(posF)
		} else {
			if float64(n)+posF < 0 {
				return value.Undefined(), nil
			}
			k = int64(n) + int64(posF)
		}
		if k < 0 || k >= int64(n) {
			return value.Undefined(), nil
		}
		ch, ok := utf16CharAt(s, int(k))
		if !ok {
			return value.Undefined(), nil
		}
		off, err := vm.allocString(ch)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(sp, "codePointAt", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.codePointAt called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		pos := 0
		if len(args) > 0 && !args[0].IsUndefined() {
			f, err := vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, 0) || f < 0 || f > float64(len(s)*2) {
				return value.Undefined(), nil
			}
			pos = int(f)
		}
		cp, ok := codePointAtWTF8(s, pos)
		if !ok {
			return value.Undefined(), nil
		}
		return value.Int32(int32(cp)), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(sp, "isWellFormed", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.isWellFormed called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(isWellFormedWTF8(s)), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(sp, "toWellFormed", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.toWellFormed called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(toWellFormedWTF8(s))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(sp, "localeCompare", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.localeCompare called on null or undefined")
		}
		a, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		var b string
		if len(args) > 0 {
			b, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		} else {
			b = "undefined"
		}
		if err := vm.chargeFuel(1 + uint64(len(a)+len(b))/32); err != nil {
			return value.Undefined(), err
		}
		if !isASCIIWTF8(a) || !isASCIIWTF8(b) {
			maxOut := vm.maxGoAllocBytes()
			if vm.cfg.MaxOutputBytes > 0 && vm.cfg.MaxOutputBytes < maxOut {
				maxOut = vm.cfg.MaxOutputBytes
			}
			var ok bool
			a, ok, err = unicodeNormalizeWTF8WithBudget(a, "NFD", maxOut, int(vm.memoryBudget()), vm.chargeFuel)
			if err != nil {
				return value.Undefined(), err
			}
			if !ok {
				return value.Undefined(), vm.throwNewError("RangeError", "String.prototype.localeCompare normalization exceeds output limit")
			}
			b, ok, err = unicodeNormalizeWTF8WithBudget(b, "NFD", maxOut, int(vm.memoryBudget()), vm.chargeFuel)
			if err != nil {
				return value.Undefined(), err
			}
			if !ok {
				return value.Undefined(), vm.throwNewError("RangeError", "String.prototype.localeCompare normalization exceeds output limit")
			}
			if err := vm.chargeFuel(uint64(len(a)+len(b)) / 32); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Int32(int32(compareStringUTF16(a, b))), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(sp, "toLocaleLowerCase", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.toLocaleLowerCase called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(jsToLowerCase(s))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(sp, "toLocaleUpperCase", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.toLocaleUpperCase called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(jsToUpperCase(s))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(sp, "normalize", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.normalize called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		form := "NFC"
		if len(args) > 0 && !args[0].IsUndefined() {
			form, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			switch form {
			case "NFC", "NFD", "NFKC", "NFKD":
			default:
				return value.Undefined(), vm.throwNewError("RangeError", "The normalization form should be one of NFC, NFD, NFKC, NFKD.")
			}
		}
		if err := vm.chargeFuel(1 + uint64(len(s))/32); err != nil {
			return value.Undefined(), err
		}
		maxOut := vm.maxGoAllocBytes()
		if vm.cfg.MaxOutputBytes > 0 && vm.cfg.MaxOutputBytes < maxOut {
			maxOut = vm.cfg.MaxOutputBytes
		}
		normStr, ok, err := unicodeNormalizeWTF8WithBudget(s, form, maxOut, int(vm.memoryBudget()), vm.chargeFuel)
		if err != nil {
			return value.Undefined(), err
		}
		if !ok {
			return value.Undefined(), vm.throwNewError("RangeError", "String.prototype.normalize output exceeds MaxOutputBytes")
		}
		off, err := vm.allocString(normStr)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	// String constructor/function + static String.fromCharCode.
	ctorOff, err := vm.registerNativeCtor("String", 1, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		var strVal value.Value
		if len(args) == 0 {
			off, err := vm.internString("")
			if err != nil {
				return value.Undefined(), err
			}
			strVal = value.StringRef(off)
		} else if !isNew && args[0].IsSymbol() {
			off, err := vm.allocString(vm.symbolToString(args[0].RefOffset()))
			if err != nil {
				return value.Undefined(), err
			}
			strVal = value.StringRef(off)
		} else {
			s, err := vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			off, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			strVal = value.StringRef(off)
		}
		if isNew {
			return vm.toObject(strVal)
		}
		return strVal, nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkStringCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.arena.GetRoot(arena.RootStringProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.arena.GetRoot(arena.RootStringProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "fromCharCode", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		u16 := make([]uint16, len(args))
		for i := range args {
			f, err := vm.toNumberVal(args[i])
			if err != nil {
				return value.Undefined(), err
			}
			u16[i] = uint16(vm.toUint32(value.Number(f)))
		}
		off, err := vm.allocString(EncodeUTF16ToWTF8(u16))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "fromCodePoint", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		buf := make([]byte, 0, len(args)*3)
		for _, a := range args {
			f, err := vm.toNumberVal(a)
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < 0 || f > 0x10FFFF {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid code point")
			}
			buf = AppendCodePointWTF8(buf, rune(int32(f)))
		}
		off, err := vm.AllocStringBytes(buf)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "raw", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		var template value.Value = value.Undefined()
		if len(args) > 0 {
			template = args[0]
		}
		if template.IsNull() || template.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		cooked := template
		uCooked := vm.pinVal(&cooked)
		defer uCooked()
		rawAtom, err := vm.internString("raw")
		if err != nil {
			return value.Undefined(), err
		}
		uRawAtom := vm.pinOff(&rawAtom)
		rawVal, err := vm.getPropertyAtom(cooked, rawAtom)
		uRawAtom()
		if err != nil {
			return value.Undefined(), err
		}
		if rawVal.IsNull() || rawVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		rawObj := rawVal
		uRaw := vm.pinVal(&rawObj)
		defer uRaw()
		lenVal, err := vm.getPropertyAtom(rawObj, vm.atoms.length)
		if err != nil {
			return value.Undefined(), err
		}
		literalSegments, err := vm.toLengthVal(lenVal)
		if err != nil {
			return value.Undefined(), err
		}
		if literalSegments <= 0 {
			off, err := vm.internString("")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		numSubs := int64(0)
		if len(args) > 1 {
			numSubs = int64(len(args) - 1)
		}
		maxBytes := vm.maxGoAllocBytes()
		out := make([]byte, 0, 64)
		for nextIndex := int64(0); nextIndex < literalSegments; nextIndex++ {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			segVal, err := vm.getElem(rawObj, value.NumberOrInt32(float64(nextIndex)))
			if err != nil {
				return value.Undefined(), err
			}
			segStr, err := vm.toStringVal(segVal)
			if err != nil {
				return value.Undefined(), err
			}
			if len(segStr) > maxBytes-len(out) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(uint64(len(segStr)) / 32); err != nil {
				return value.Undefined(), err
			}
			out = appendWTF8(out, segStr)
			if nextIndex+1 == literalSegments {
				break
			}
			if nextIndex < numSubs {
				subStr, err := vm.toStringVal(args[1+int(nextIndex)])
				if err != nil {
					return value.Undefined(), err
				}
				if len(subStr) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(subStr))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, subStr)
			}
		}
		off, err := vm.allocString(string(out))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	return vm.defineGlobal("String", value.ObjectRef(ctorOff))
}

func isCaseIgnorable(r rune) bool {
	if r == 0x180E || r == 0x00AD || r == 0x0345 || r == '.' || r == ':' || r == '\'' || r == 0x2019 {
		return true
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}

func isCasedRune(r rune) bool {
	if r == 0x0345 {
		return false
	}
	return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) ||
		unicode.In(r, unicode.Other_Uppercase, unicode.Other_Lowercase)
}

func isFinalSigma(runes []rune, idx int) bool {
	before := false
	for j := idx - 1; j >= 0; j-- {
		if isCasedRune(runes[j]) {
			before = true
			break
		}
		if !isCaseIgnorable(runes[j]) {
			break
		}
	}
	if !before {
		return false
	}
	for j := idx + 1; j < len(runes); j++ {
		if isCasedRune(runes[j]) {
			return false
		}
		if !isCaseIgnorable(runes[j]) {
			break
		}
	}
	return true
}

func jsToLowerCase(s string) string {
	if isASCIIWTF8(s) {
		return strings.ToLower(s)
	}
	runes := make([]rune, 0, len(s))
	for pos := 0; pos < len(s); {
		r, sz := decodeWTF8Unit(s, pos)
		runes = append(runes, r)
		pos += sz
	}
	buf := make([]byte, 0, len(s))
	for i, r := range runes {
		if r >= 0xD800 && r <= 0xDFFF {
			buf = AppendCodePointWTF8(buf, r)
			continue
		}
		switch r {
		case 0x0130: // İ
			buf = append(buf, "\u0069\u0307"...)
		case 0x03A3: // Σ
			if isFinalSigma(runes, i) {
				buf = AppendCodePointWTF8(buf, 0x03C2)
			} else {
				buf = AppendCodePointWTF8(buf, 0x03C3)
			}
		default:
			buf = AppendCodePointWTF8(buf, unicode.ToLower(r))
		}
	}
	return string(buf)
}

var specialUpperMap = map[rune]string{
	0x00DF: "SS",
	0x0149: "\u02BCN",
	0x01F0: "J\u030C",
	0x0390: "\u0399\u0308\u0301",
	0x03B0: "\u03A5\u0308\u0301",
	0x0587: "\u0535\u0552",
	0x1E96: "H\u0331",
	0x1E97: "T\u0308",
	0x1E98: "W\u030A",
	0x1E99: "Y\u030A",
	0x1E9A: "A\u02BE",
	0x1F50: "\u03A5\u0313",
	0x1F52: "\u03A5\u0313\u0300",
	0x1F54: "\u03A5\u0313\u0301",
	0x1F56: "\u03A5\u0313\u0342",
	0x1FB2: "\u1FBA\u0399",
	0x1FB3: "\u0391\u0399",
	0x1FB4: "\u0386\u0399",
	0x1FB6: "\u0391\u0342",
	0x1FB7: "\u0391\u0342\u0399",
	0x1FBC: "\u0391\u0399",
	0x1FC2: "\u1FCA\u0399",
	0x1FC3: "\u0397\u0399",
	0x1FC4: "\u0389\u0399",
	0x1FC6: "\u0397\u0342",
	0x1FC7: "\u0397\u0342\u0399",
	0x1FCC: "\u0397\u0399",
	0x1FD2: "\u0399\u0308\u0300",
	0x1FD3: "\u0399\u0308\u0301",
	0x1FD6: "\u0399\u0342",
	0x1FD7: "\u0399\u0308\u0342",
	0x1FE2: "\u03A5\u0308\u0300",
	0x1FE3: "\u03A5\u0308\u0301",
	0x1FE4: "\u03A1\u0313",
	0x1FE6: "\u03A5\u0342",
	0x1FE7: "\u03A5\u0308\u0342",
	0x1FF2: "\u1FFA\u0399",
	0x1FF3: "\u03A9\u0399",
	0x1FF4: "\u038F\u0399",
	0x1FF6: "\u03A9\u0342",
	0x1FF7: "\u03A9\u0342\u0399",
	0x1FFC: "\u03A9\u0399",
	0xFB00: "FF",
	0xFB01: "FI",
	0xFB02: "FL",
	0xFB03: "FFI",
	0xFB04: "FFL",
	0xFB05: "ST",
	0xFB06: "ST",
	0xFB13: "\u0544\u0546",
	0xFB14: "\u0544\u0535",
	0xFB15: "\u0544\u053B",
	0xFB16: "\u054E\u0546",
	0xFB17: "\u0544\u053D",
}

func jsToUpperCase(s string) string {
	if isASCIIWTF8(s) {
		return strings.ToUpper(s)
	}
	buf := make([]byte, 0, len(s))
	for pos := 0; pos < len(s); {
		r, sz := decodeWTF8Unit(s, pos)
		pos += sz
		if r >= 0xD800 && r <= 0xDFFF {
			buf = AppendCodePointWTF8(buf, r)
			continue
		}
		if m, ok := specialUpperMap[r]; ok {
			buf = append(buf, m...)
		} else if r >= 0x1F80 && r <= 0x1F8F {
			buf = AppendCodePointWTF8(buf, 0x1F08+(r-0x1F80)%8)
			buf = AppendCodePointWTF8(buf, 0x0399)
		} else if r >= 0x1F90 && r <= 0x1F9F {
			buf = AppendCodePointWTF8(buf, 0x1F28+(r-0x1F90)%8)
			buf = AppendCodePointWTF8(buf, 0x0399)
		} else if r >= 0x1FA0 && r <= 0x1FAF {
			buf = AppendCodePointWTF8(buf, 0x1F68+(r-0x1FA0)%8)
			buf = AppendCodePointWTF8(buf, 0x0399)
		} else {
			buf = AppendCodePointWTF8(buf, unicode.ToUpper(r))
		}
	}
	return string(buf)
}

func (vm *VM) stringPad(thisVal value.Value, args []value.Value, start bool) (value.Value, error) {
	savedPins := len(vm.pinnedVals)
	for i := range args {
		vm.pinnedVals = append(vm.pinnedVals, &args[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
	name := "padEnd"
	if start {
		name = "padStart"
	}
	s, err := vm.requireString(thisVal, name)
	if err != nil {
		return value.Undefined(), err
	}
	var maxLen int64
	if len(args) > 0 && !args[0].IsUndefined() {
		maxLen, err = vm.toLengthVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
	}
	curLen := int64(utf16Len(s))
	if maxLen <= curLen {
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}
	padStr := " "
	if len(args) > 1 && !args[1].IsUndefined() {
		padStr, err = vm.toStringVal(args[1])
		if err != nil {
			return value.Undefined(), err
		}
	}
	padU16 := decodeWTF8ToUTF16(padStr)
	if len(padU16) == 0 {
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}
	needed64 := maxLen - curLen
	if needed64 > maxRepeatBytes {
		return value.Undefined(), vm.throwNewError("RangeError", "String padding exceeds cap")
	}
	needed := int(needed64)
	pad := make([]uint16, needed)
	for i := 0; i < needed; i++ {
		pad[i] = padU16[i%len(padU16)]
	}
	padOut := EncodeUTF16ToWTF8(pad)
	var out string
	if start {
		out = concatWTF8(padOut, s)
	} else {
		out = concatWTF8(s, padOut)
	}
	off, err := vm.allocString(out)
	if err != nil {
		return value.Undefined(), err
	}
	return value.StringRef(off), nil
}

func (vm *VM) stringTrimASCIIFast(thisVal value.Value) (value.Value, bool, error) {
	b := vm.arena.StringBytes(thisVal.RefOffset())
	start := 0
	end := len(b)
	for start < end && isASCIIJSWhitespace(b[start]) {
		start++
	}
	for end > start && isASCIIJSWhitespace(b[end-1]) {
		end--
	}
	if start == end || (b[start] < 0x80 && b[end-1] < 0x80) {
		if start == 0 && end == len(b) {
			if err := vm.chargeFuel(1 + uint64(len(b))/32); err != nil {
				return value.Undefined(), true, err
			}
			return thisVal, true, nil
		}
		off, err := vm.allocSubStringFromCell(thisVal.RefOffset(), uint32(start), uint32(end))
		if err != nil {
			return value.Undefined(), true, err
		}
		return value.StringRef(off), true, nil
	}
	return value.Undefined(), false, nil
}

func (vm *VM) stringSplitASCIIFast(thisVal, sepArg value.Value, limit int) (value.Value, bool, error) {
	if limit == 0 {
		arrOff, err := vm.allocArray(0)
		if err != nil {
			return value.Undefined(), true, err
		}
		return value.ObjectRef(arrOff), true, nil
	}
	sLen, sASCII := vm.arena.StringASCIILen(thisVal.RefOffset())
	sepLen, sepASCII := vm.arena.StringASCIILen(sepArg.RefOffset())
	if !sASCII || !sepASCII || sepLen == 0 {
		return value.Undefined(), false, nil
	}

	// Ultra-common 1-byte separator fast path (e.g., "worker-0".split("-")).
	if sepLen == 1 {
		sepByte := vm.arena.StringBytes(sepArg.RefOffset())[0]
		sBytes := vm.arena.StringBytes(thisVal.RefOffset())
		idx1 := bytes.IndexByte(sBytes, sepByte)
		if idx1 < 0 {
			// Match reference fuel order: allocArray(0) [2], pushPart [1+sLen/32],
			// allocString [1+sLen/32], arrayPush [1].
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, thisVal)
			arrOff, err := vm.allocDenseArray(1)
			thisVal = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
			if err != nil {
				return value.Undefined(), true, err
			}
			partFuel := 1 + uint64(sLen)/32
			if err := vm.chargeFuel(partFuel); err != nil {
				return value.Undefined(), true, err
			}
			if err := vm.chargeFuel(partFuel); err != nil {
				return value.Undefined(), true, err
			}
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), true, err
			}
			vm.arena.ArraySetDense(arrOff, 0, thisVal)
			return value.ObjectRef(arrOff), true, nil
		}
		if limit < 0 || limit >= 2 {
			nextStart := uint32(idx1) + 1
			if bytes.IndexByte(sBytes[nextStart:], sepByte) < 0 {
				// Exactly 2 parts: match reference fuel order:
				// allocArray(0) [2], then for each part: pushPart [1+len/32],
				// allocString [1+len/32], arrayPush [1].
				if err := vm.chargeFuel(2); err != nil {
					return value.Undefined(), true, err
				}
				if err := vm.chargeFuel(1 + uint64(idx1)/32); err != nil {
					return value.Undefined(), true, err
				}
				pv := len(vm.pinVals)
				vm.pinVals = append(vm.pinVals, thisVal, value.Undefined())
				p0, err := vm.allocSubStringFromCell(vm.pinVals[pv].RefOffset(), 0, uint32(idx1))
				if err != nil {
					vm.pinVals = vm.pinVals[:pv]
					return value.Undefined(), true, err
				}
				vm.pinVals[pv+1] = value.StringRef(p0)
				if err := vm.chargeFuel(1); err != nil {
					vm.pinVals = vm.pinVals[:pv]
					return value.Undefined(), true, err
				}
				if err := vm.chargeFuel(1 + uint64(sLen-nextStart)/32); err != nil {
					vm.pinVals = vm.pinVals[:pv]
					return value.Undefined(), true, err
				}
				p1, err := vm.allocSubStringFromCell(vm.pinVals[pv].RefOffset(), nextStart, sLen)
				if err != nil {
					vm.pinVals = vm.pinVals[:pv]
					return value.Undefined(), true, err
				}
				if err := vm.chargeFuel(1); err != nil {
					vm.pinVals = vm.pinVals[:pv]
					return value.Undefined(), true, err
				}
				p0Val := vm.pinVals[pv+1]
				vm.pinVals = vm.pinVals[:pv]
				arrOff, err := vm.allocPairArrayNoFuel(p0Val, value.StringRef(p1))
				if err != nil {
					return value.Undefined(), true, err
				}
				return value.ObjectRef(arrOff), true, nil
			}
		}
	}

	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, thisVal, sepArg)
	defer func() { vm.pinVals = vm.pinVals[:pv] }()

	arrOff, err := vm.allocArrayWithCapHint(0, 4)
	thisVal = vm.pinVals[pv]
	sepArg = vm.pinVals[pv+1]
	if err != nil {
		return value.Undefined(), true, err
	}
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, arrOff)
	defer func() { vm.pinOffs = vm.pinOffs[:po] }()

	pos := uint32(0)
	count := 0
	for {
		if limit >= 0 && count >= limit {
			break
		}
		sBytes := vm.arena.StringBytes(thisVal.RefOffset())
		sepBytes := vm.arena.StringBytes(sepArg.RefOffset())
		var idx int
		if sepLen == 1 {
			idx = bytes.IndexByte(sBytes[pos:], sepBytes[0])
		} else {
			idx = bytes.Index(sBytes[pos:], sepBytes)
		}
		var partEnd uint32
		done := false
		if idx < 0 {
			partEnd = sLen
			done = true
		} else {
			partEnd = pos + uint32(idx)
		}
		if err := vm.chargeFuel(1 + uint64(partEnd-pos)/32); err != nil {
			return value.Undefined(), true, err
		}
		partOff, err := vm.allocSubStringFromCell(thisVal.RefOffset(), pos, partEnd)
		thisVal = vm.pinVals[pv]
		sepArg = vm.pinVals[pv+1]
		arrOff = vm.pinOffs[po]
		if err != nil {
			return value.Undefined(), true, err
		}
		_, err = vm.arrayPush(arrOff, value.StringRef(partOff))
		thisVal = vm.pinVals[pv]
		sepArg = vm.pinVals[pv+1]
		arrOff = vm.pinOffs[po]
		if err != nil {
			return value.Undefined(), true, err
		}
		if done {
			break
		}
		count++
		pos = partEnd + sepLen
	}
	return value.ObjectRef(arrOff), true, nil
}

func (vm *VM) stringReplace(thisVal value.Value, args []value.Value, all bool) (value.Value, error) {
	name := "replace"
	if all {
		name = "replaceAll"
	}
	if thisVal.IsNull() || thisVal.IsUndefined() {
		return value.Undefined(), vm.throwNewError("TypeError", "String.prototype."+name+" called on null or undefined")
	}
	var searchVal, replVal value.Value = value.Undefined(), value.Undefined()
	if len(args) > 0 {
		searchVal = args[0]
	}
	if len(args) > 1 {
		replVal = args[1]
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, thisVal, searchVal, replVal)
	defer func() { vm.pinVals = vm.pinVals[:pv] }()

	if !searchVal.IsUndefined() && !searchVal.IsNull() {
		if all {
			isRE, err := vm.isRegExpVal(searchVal)
			thisVal = vm.pinVals[pv]
			searchVal = vm.pinVals[pv+1]
			replVal = vm.pinVals[pv+2]
			if err != nil {
				return value.Undefined(), err
			}
			if isRE {
				flagsVal, err := vm.getPropertyAtom(searchVal, vm.atoms.flags)
				thisVal = vm.pinVals[pv]
				searchVal = vm.pinVals[pv+1]
				replVal = vm.pinVals[pv+2]
				if err != nil {
					return value.Undefined(), err
				}
				if flagsVal.IsUndefined() || flagsVal.IsNull() {
					return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.replaceAll called with a non-global RegExp argument")
				}
				flagsStr, err := vm.toStringVal(flagsVal)
				thisVal = vm.pinVals[pv]
				searchVal = vm.pinVals[pv+1]
				replVal = vm.pinVals[pv+2]
				if err != nil {
					return value.Undefined(), err
				}
				if !strings.Contains(flagsStr, "g") {
					return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.replaceAll called with a non-global RegExp argument")
				}
			}
		}
		if searchVal.IsObject() {
			if thisVal.IsString() && replVal.IsString() &&
				bytes.IndexByte(vm.arena.StringBytes(replVal.RefOffset()), '$') < 0 {
				if liVal, ok := vm.isUnmodifiedRegExpForStringReplace(searchVal.RefOffset()); ok {
					return vm.regExpSymbolReplaceUnmodified(searchVal, thisVal, replVal, "", liVal)
				}
			}
			if res, handled, err := vm.callSymbolMethod2IfPresent(searchVal, wkSymReplace, "Symbol.replace", thisVal, replVal); handled {
				return res, err
			}
			thisVal = vm.pinVals[pv]
			searchVal = vm.pinVals[pv+1]
			replVal = vm.pinVals[pv+2]
		}
	}

	s, err := vm.toStringVal(thisVal)
	searchVal = vm.pinVals[pv+1]
	replVal = vm.pinVals[pv+2]
	if err != nil {
		return value.Undefined(), err
	}
	if len(args) == 0 {
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}
	isFnRepl := vm.isCallable(replVal)
	searchStr, err := vm.toStringVal(searchVal)
	replVal = vm.pinVals[pv+2]
	if err != nil {
		return value.Undefined(), err
	}
	replStr := ""
	if !isFnRepl {
		replStr, err = vm.toStringVal(replVal)
		if err != nil {
			return value.Undefined(), err
		}
	}
	maxBytes := vm.maxGoAllocBytes()
	if !isFnRepl {
		if !all {
			if isASCIIWTF8(s) && isASCIIWTF8(searchStr) {
				if err := vm.chargeFuel(1 + uint64(len(s))/32); err != nil {
					return value.Undefined(), err
				}
				idx := strings.Index(s, searchStr)
				if idx < 0 {
					off, err := vm.allocString(s)
					if err != nil {
						return value.Undefined(), err
					}
					return value.StringRef(off), nil
				}
				sub, err := vm.getSubstitutionUTF16Bounded(searchStr, s, len(s), idx, nil, nil, value.Undefined(), replStr, maxBytes)
				if err != nil {
					return value.Undefined(), err
				}
				prefix := s[:idx]
				suffix := s[idx+len(searchStr):]
				if len(prefix) > maxBytes || len(sub) > maxBytes-len(prefix) || len(suffix) > maxBytes-len(prefix)-len(sub) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				out := make([]byte, 0, len(prefix)+len(sub)+len(suffix))
				out = appendWTF8(out, prefix)
				out = appendWTF8(out, sub)
				out = appendWTF8(out, suffix)
				off, err := vm.allocString(string(out))
				if err != nil {
					return value.Undefined(), err
				}
				return value.StringRef(off), nil
			}
			if err := vm.chargeFuel(1 + uint64(len(s)+len(searchStr))/32); err != nil {
				return value.Undefined(), err
			}
			u16S := decodeWTF8ToUTF16(s)
			u16Search := decodeWTF8ToUTF16(searchStr)
			posU16, err := indexUTF16Slice(u16S, u16Search, 0, vm.chargeFuel)
			if err != nil {
				return value.Undefined(), err
			}
			if posU16 < 0 {
				off, err := vm.allocString(s)
				if err != nil {
					return value.Undefined(), err
				}
				return value.StringRef(off), nil
			}
			sub, err := vm.getSubstitutionUTF16Bounded(searchStr, s, len(u16S), posU16, nil, nil, value.Undefined(), replStr, maxBytes)
			if err != nil {
				return value.Undefined(), err
			}
			prefix := EncodeUTF16ToWTF8(u16S[:posU16])
			suffix := EncodeUTF16ToWTF8(u16S[posU16+len(u16Search):])
			if len(prefix) > maxBytes || len(sub) > maxBytes-len(prefix) || len(suffix) > maxBytes-len(prefix)-len(sub) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			out := make([]byte, 0, len(prefix)+len(sub)+len(suffix))
			out = appendWTF8(out, prefix)
			out = appendWTF8(out, sub)
			out = appendWTF8(out, suffix)
			off, err := vm.allocString(string(out))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		strLenU16 := utf16Len(s)
		if searchStr == "" {
			out := make([]byte, 0, min(len(s), maxBytes))
			posByte := 0
			var pending uint16
			u16Pos := 0
			for {
				unit, newPos, newPending, ok := nextUTF16CodeUnit(s, posByte, pending)
				if !ok {
					break
				}
				sub, err := vm.getSubstitutionUTF16Bounded("", s, strLenU16, u16Pos, nil, nil, value.Undefined(), replStr, maxBytes-len(out))
				if err != nil {
					return value.Undefined(), err
				}
				if len(sub) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(sub))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, sub)
				out = appendUTF16UnitWTF8(out, unit)
				if len(out) > maxBytes {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				posByte, pending = newPos, newPending
				u16Pos++
			}
			sub, err := vm.getSubstitutionUTF16Bounded("", s, strLenU16, strLenU16, nil, nil, value.Undefined(), replStr, maxBytes-len(out))
			if err != nil {
				return value.Undefined(), err
			}
			if len(sub) > maxBytes-len(out) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(1 + uint64(len(sub))/32); err != nil {
				return value.Undefined(), err
			}
			out = appendWTF8(out, sub)
			off, err := vm.allocString(string(out))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		out := make([]byte, 0, min(len(s), maxBytes))
		if isASCIIWTF8(s) && isASCIIWTF8(searchStr) {
			pos := 0
			u16Pos := 0
			searchLenU16 := len(searchStr)
			for {
				idx := strings.Index(s[pos:], searchStr)
				if idx < 0 {
					tail := s[pos:]
					if len(tail) > maxBytes-len(out) {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					if err := vm.chargeFuel(1 + uint64(len(tail))/32); err != nil {
						return value.Undefined(), err
					}
					out = appendWTF8(out, tail)
					break
				}
				absIdx := pos + idx
				gap := s[pos:absIdx]
				if len(gap) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(gap))/32); err != nil {
					return value.Undefined(), err
				}
				u16Pos += len(gap)
				out = appendWTF8(out, gap)
				sub, err := vm.getSubstitutionUTF16Bounded(searchStr, s, strLenU16, u16Pos, nil, nil, value.Undefined(), replStr, maxBytes-len(out))
				if err != nil {
					return value.Undefined(), err
				}
				if len(sub) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(sub))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, sub)
				pos = absIdx + len(searchStr)
				u16Pos += searchLenU16
			}
		} else {
			if err := vm.chargeFuel(1 + uint64(len(s)+len(searchStr))/32); err != nil {
				return value.Undefined(), err
			}
			u16S := decodeWTF8ToUTF16(s)
			u16Search := decodeWTF8ToUTF16(searchStr)
			u16Pos := 0
			for {
				idx, err := indexUTF16Slice(u16S, u16Search, u16Pos, vm.chargeFuel)
				if err != nil {
					return value.Undefined(), err
				}
				if idx < 0 {
					tail := EncodeUTF16ToWTF8(u16S[u16Pos:])
					if len(tail) > maxBytes-len(out) {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					if err := vm.chargeFuel(1 + uint64(len(tail))/32); err != nil {
						return value.Undefined(), err
					}
					out = appendWTF8(out, tail)
					break
				}
				gap := EncodeUTF16ToWTF8(u16S[u16Pos:idx])
				if len(gap) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(gap))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, gap)
				sub, err := vm.getSubstitutionUTF16Bounded(searchStr, s, len(u16S), idx, nil, nil, value.Undefined(), replStr, maxBytes-len(out))
				if err != nil {
					return value.Undefined(), err
				}
				if len(sub) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(sub))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, sub)
				u16Pos = idx + len(u16Search)
			}
		}
		off, err := vm.allocString(string(out))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}

	// String search with callback replacer.
	callRepl := func(matchStr string, posU16 int) (string, error) {
		mOff, err := vm.allocString(matchStr)
		if err != nil {
			return "", err
		}
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, mOff)
		sOff, err := vm.allocString(s)
		mOff = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			return "", err
		}
		var cbArgs [3]value.Value
		cbArgs[0] = value.StringRef(mOff)
		cbArgs[1] = value.Int32(int32(posU16))
		cbArgs[2] = value.StringRef(sOff)
		res, err := vm.callValue(vm.pinVals[pv+2], value.Undefined(), cbArgs[:])
		if err != nil {
			return "", err
		}
		pvRes := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, res)
		resStr, err := vm.toStringVal(res)
		vm.pinVals = vm.pinVals[:pvRes]
		return resStr, err
	}

	out := make([]byte, 0, min(len(s), maxBytes))
	if searchStr == "" {
		if !all {
			resStr, err := callRepl("", 0)
			if err != nil {
				return value.Undefined(), err
			}
			if len(resStr) > maxBytes-len(out) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(1 + uint64(len(resStr))/32); err != nil {
				return value.Undefined(), err
			}
			out = appendWTF8(out, resStr)
			if len(s) > maxBytes-len(out) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(uint64(len(s)) / 32); err != nil {
				return value.Undefined(), err
			}
			out = appendWTF8(out, s)
		} else {
			posByte := 0
			var pending uint16
			u16Pos := 0
			for {
				unit, newPos, newPending, ok := nextUTF16CodeUnit(s, posByte, pending)
				if !ok {
					break
				}
				resStr, err := callRepl("", u16Pos)
				if err != nil {
					return value.Undefined(), err
				}
				if len(resStr) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(resStr))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, resStr)
				out = appendUTF16UnitWTF8(out, unit)
				if len(out) > maxBytes {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				posByte, pending = newPos, newPending
				u16Pos++
			}
			resStr, err := callRepl("", u16Pos)
			if err != nil {
				return value.Undefined(), err
			}
			if len(resStr) > maxBytes-len(out) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(1 + uint64(len(resStr))/32); err != nil {
				return value.Undefined(), err
			}
			out = appendWTF8(out, resStr)
		}
	} else if isASCIIWTF8(s) && isASCIIWTF8(searchStr) {
		pos := 0
		u16Pos := 0
		searchLenU16 := len(searchStr)
		for {
			idx := strings.Index(s[pos:], searchStr)
			if idx < 0 {
				tail := s[pos:]
				if len(tail) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(tail))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, tail)
				break
			}
			absIdx := pos + idx
			gap := s[pos:absIdx]
			if len(gap) > maxBytes-len(out) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(1 + uint64(len(gap))/32); err != nil {
				return value.Undefined(), err
			}
			u16Pos += len(gap)
			out = appendWTF8(out, gap)
			resStr, err := callRepl(searchStr, u16Pos)
			if err != nil {
				return value.Undefined(), err
			}
			if len(resStr) > maxBytes-len(out) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(1 + uint64(len(resStr))/32); err != nil {
				return value.Undefined(), err
			}
			out = appendWTF8(out, resStr)
			pos = absIdx + len(searchStr)
			u16Pos += searchLenU16
			if !all {
				tail := s[pos:]
				if len(tail) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(uint64(len(tail)) / 32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, tail)
				break
			}
		}
	} else {
		if err := vm.chargeFuel(1 + uint64(len(s)+len(searchStr))/32); err != nil {
			return value.Undefined(), err
		}
		u16S := decodeWTF8ToUTF16(s)
		u16Search := decodeWTF8ToUTF16(searchStr)
		u16Pos := 0
		for {
			idx, err := indexUTF16Slice(u16S, u16Search, u16Pos, vm.chargeFuel)
			if err != nil {
				return value.Undefined(), err
			}
			if idx < 0 {
				tail := EncodeUTF16ToWTF8(u16S[u16Pos:])
				if len(tail) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(tail))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, tail)
				break
			}
			gap := EncodeUTF16ToWTF8(u16S[u16Pos:idx])
			if len(gap) > maxBytes-len(out) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(1 + uint64(len(gap))/32); err != nil {
				return value.Undefined(), err
			}
			out = appendWTF8(out, gap)
			resStr, err := callRepl(searchStr, idx)
			if err != nil {
				return value.Undefined(), err
			}
			if len(resStr) > maxBytes-len(out) {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if err := vm.chargeFuel(1 + uint64(len(resStr))/32); err != nil {
				return value.Undefined(), err
			}
			out = appendWTF8(out, resStr)
			u16Pos = idx + len(u16Search)
			if !all {
				tail := EncodeUTF16ToWTF8(u16S[u16Pos:])
				if len(tail) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(uint64(len(tail)) / 32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, tail)
				break
			}
		}
	}
	off, err := vm.allocString(string(out))
	if err != nil {
		return value.Undefined(), err
	}
	return value.StringRef(off), nil
}

func isASCIIJSWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

func isJSWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x00A0, 0x1680,
		0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007, 0x2008, 0x2009, 0x200A,
		0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return false
}
