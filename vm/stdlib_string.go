package vm

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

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
	uA := vm.pinVal(&arg)
	defer uA()
	if symMatch := vm.getWellKnown(wkSymMatch); symMatch != arena.NullOffset {
		matcher, err := vm.getPropertyAtom(arg, symMatch)
		if err != nil {
			return false, err
		}
		if !matcher.IsUndefined() {
			return vm.isTruthy(matcher), nil
		}
	}
	return vm.arena.CellKindOf(arg.RefOffset()) == arena.KindObject &&
		(vm.arena.CellFlagsOf(arg.RefOffset())&objFlagRegExp) != 0, nil
}

func (vm *VM) callSymbolMethodIfPresent(target value.Value, symWK uint32, symName string, callArgs ...value.Value) (value.Value, bool, error) {
	if !target.IsObject() {
		return value.Undefined(), false, nil
	}
	symOff := vm.getWellKnown(symWK)
	if symOff == arena.NullOffset {
		return value.Undefined(), false, nil
	}
	uT := vm.pinVal(&target)
	defer uT()
	savedPins := len(vm.pinnedVals)
	for i := range callArgs {
		vm.pinnedVals = append(vm.pinnedVals, &callArgs[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
	method, err := vm.getPropertyAtom(target, symOff)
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
		var sb strings.Builder
		sb.WriteString(s)
		for i := range args {
			part, err := vm.toStringVal(args[i])
			if err != nil {
				return value.Undefined(), err
			}
			sb.WriteString(part)
		}
		off, err := vm.allocString(sb.String())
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
			startB, ok1 := utf16ToByteOffset(s, int(start))
			endB, ok2 := utf16ToByteOffset(s, int(end))
			if ok1 && ok2 && endB > startB {
				out = s[startB:endB]
			} else {
				u16 := utf16.Encode([]rune(s))
				out = string(utf16.Decode(u16[int(start):int(end)]))
			}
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
			startB, ok1 := utf16ToByteOffset(s, start)
			endB, ok2 := utf16ToByteOffset(s, end)
			if ok1 && ok2 && endB > startB {
				out = s[startB:endB]
			} else {
				u16 := utf16.Encode([]rune(s))
				out = string(utf16.Decode(u16[start:end]))
			}
		}
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "split", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.split called on null or undefined")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var sepArg, limArg value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			sepArg = args[0]
		}
		if len(args) > 1 {
			limArg = args[1]
		}
		uSep := vm.pinVal(&sepArg)
		defer uSep()
		uLim := vm.pinVal(&limArg)
		defer uLim()
		if res, handled, err := vm.callSymbolMethodIfPresent(sepArg, wkSymSplit, "Symbol.split", thisVal, limArg); handled {
			return res, err
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		limit := -1
		if !limArg.IsUndefined() {
			lf, err := vm.toNumberVal(limArg)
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
			uA := vm.pinOff(&arrOff)
			sOff, err := vm.allocString(s)
			if err != nil {
				uA()
				return value.Undefined(), err
			}
			_, err = vm.arrayPush(arrOff, value.StringRef(sOff))
			uA()
			if err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(arrOff), nil
		}

		var parts []string
		if sep == "" {
			for _, r := range s {
				if limit >= 0 && len(parts) >= limit {
					break
				}
				parts = append(parts, string(r))
			}
		} else {
			parts = strings.Split(s, sep)
			if limit >= 0 && len(parts) > limit {
				parts = parts[:limit]
			}
		}

		arrOff, err := vm.allocArray(uint32(len(parts)))
		if err != nil {
			return value.Undefined(), err
		}
		uA := vm.pinOff(&arrOff)
		defer uA()
		for _, p := range parts {
			sOff, err := vm.allocString(p)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(arrOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(sp, "trim", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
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
		byteOff, ok := utf16ToByteOffset(s, pos)
		if !ok {
			return value.Bool(false), nil
		}
		return value.Bool(strings.HasPrefix(s[byteOff:], search)), nil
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
		endB, ok := utf16ToByteOffset(s, end)
		if !ok {
			return value.Bool(false), nil
		}
		return value.Bool(strings.HasSuffix(s[:endB], search)), nil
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
		byteOff, ok := utf16ToByteOffset(s, pos)
		if !ok {
			return value.Bool(search == ""), nil
		}
		return value.Bool(strings.Contains(s[byteOff:], search)), nil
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
		pos := 0
		runes := []rune(s)
		if len(args) > 1 && !args[1].IsUndefined() {
			posF, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(posF, -1) || posF <= 0 {
				pos = 0
			} else if math.IsInf(posF, 1) || posF >= float64(len(runes)) {
				pos = len(runes)
			} else {
				pos = int(posF)
			}
		}
		if pos >= len(runes) {
			if search == "" {
				return value.Int32(int32(len(runes))), nil
			}
			return value.Int32(-1), nil
		}
		sub := string(runes[pos:])
		bIdx := strings.Index(sub, search)
		if bIdx < 0 {
			return value.Int32(-1), nil
		}
		return value.Int32(int32(pos + utf8.RuneCountInString(sub[:bIdx]))), nil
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
		endPos := pos + utf16Len(search)
		if endPos > sLen {
			endPos = sLen
		}
		endByte, ok := utf16ToByteOffset(s, endPos)
		if !ok {
			endByte = len(s)
		}
		bIdx := strings.LastIndex(s[:endByte], search)
		if bIdx < 0 {
			return value.Int32(-1), nil
		}
		return value.Int32(int32(byteOffsetToUTF16(s, bIdx))), nil
	}); err != nil {
		return err
	}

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

	if err := vm.setMethodLen(sp, "match", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.match called on null or undefined")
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
		count := 0
		if len(args) > 0 && !args[0].IsUndefined() {
			f, err := vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, 0) || f < 0 {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid repeat count")
			}
			if f > 0 {
				if f > float64(maxRepeatBytes) {
					return value.Undefined(), vm.throwNewError("RangeError", "String.prototype.repeat exceeds 64 KiB cap")
				}
				count = int(f)
			}
		}
		if count == 0 || len(s) == 0 {
			off, err := vm.allocString("")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		if len(s) > maxRepeatBytes || count > maxRepeatBytes/len(s) {
			return value.Undefined(), vm.throwNewError("RangeError", "String.prototype.repeat exceeds 64 KiB cap")
		}
		off, err := vm.allocString(strings.Repeat(s, count))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "charAt", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		u16 := utf16.Encode([]rune(s))
		if posF < 0 || posF >= float64(len(u16)) || math.IsInf(posF, 0) {
			off, err := vm.internString("")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		idx := int(posF)
		off, err := vm.allocString(string(utf16.Decode(u16[idx : idx+1])))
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
		u16 := utf16.Encode([]rune(s))
		if posF < 0 || posF >= float64(len(u16)) || math.IsInf(posF, 0) {
			return value.Number(math.NaN()), nil
		}
		return value.Int32(int32(u16[int(posF)])), nil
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
		u16 := utf16.Encode([]rune(s))
		n := len(u16)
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
		off, err := vm.allocString(string(utf16.Decode(u16[k : k+1])))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(sp, "codePointAt", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.codePointAt called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		pos := 0
		if len(args) > 0 && !args[0].IsUndefined() {
			f, err := vm.toNumberVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if !math.IsNaN(f) {
				if math.IsInf(f, 1) {
					return value.Undefined(), nil
				}
				if math.IsInf(f, -1) {
					return value.Undefined(), nil
				}
				pos = int(math.Trunc(f))
			}
		}
		u16 := utf16.Encode([]rune(s))
		if pos < 0 || pos >= len(u16) {
			return value.Undefined(), nil
		}
		first := u16[pos]
		if first >= 0xD800 && first <= 0xDBFF && pos+1 < len(u16) {
			second := u16[pos+1]
			if second >= 0xDC00 && second <= 0xDFFF {
				cp := utf16.DecodeRune(rune(first), rune(second))
				return value.Int32(int32(cp)), nil
			}
		}
		return value.Int32(int32(first)), nil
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
		for _, r := range s {
			if r >= 0xD800 && r <= 0xDFFF {
				return value.Bool(false), nil
			}
		}
		return value.Bool(true), nil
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
		off, err := vm.allocString(strings.ToValidUTF8(s, "\uFFFD"))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(sp, "localeCompare", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		if a < b {
			return value.Int32(-1), nil
		}
		if a > b {
			return value.Int32(1), nil
		}
		return value.Int32(0), nil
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
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.normalize called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) > 0 && !args[0].IsUndefined() {
			form, err := vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			switch form {
			case "NFC", "NFD", "NFKC", "NFKD":
			default:
				return value.Undefined(), vm.throwNewError("RangeError", "The normalization form should be one of NFC, NFD, NFKC, NFKD.")
			}
		}
		off, err := vm.allocString(s)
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
		off, err := vm.allocString(string(utf16.Decode(u16)))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "fromCodePoint", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var sb strings.Builder
		for _, a := range args {
			f, err := vm.toNumberVal(a)
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < 0 || f > 0x10FFFF {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid code point")
			}
			sb.WriteRune(rune(int32(f)))
		}
		off, err := vm.allocString(sb.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "raw", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		var sb strings.Builder
		for nextIndex := int64(0); nextIndex < literalSegments; nextIndex++ {
			segVal, err := vm.getElem(rawObj, value.NumberOrInt32(float64(nextIndex)))
			if err != nil {
				return value.Undefined(), err
			}
			segStr, err := vm.toStringVal(segVal)
			if err != nil {
				return value.Undefined(), err
			}
			sb.WriteString(segStr)
			if nextIndex+1 == literalSegments {
				break
			}
			if nextIndex < numSubs {
				subStr, err := vm.toStringVal(args[1+int(nextIndex)])
				if err != nil {
					return value.Undefined(), err
				}
				sb.WriteString(subStr)
			}
		}
		off, err := vm.allocString(sb.String())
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
	isASCII := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			isASCII = false
			break
		}
	}
	if isASCII {
		return strings.ToLower(s)
	}
	runes := []rune(s)
	var sb strings.Builder
	sb.Grow(len(s))
	for i, r := range runes {
		switch r {
		case 0x0130: // İ
			sb.WriteString("\u0069\u0307")
		case 0x03A3: // Σ
			if isFinalSigma(runes, i) {
				sb.WriteRune(0x03C2)
			} else {
				sb.WriteRune(0x03C3)
			}
		default:
			sb.WriteRune(unicode.ToLower(r))
		}
	}
	return sb.String()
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
	isASCII := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			isASCII = false
			break
		}
	}
	if isASCII {
		return strings.ToUpper(s)
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		if m, ok := specialUpperMap[r]; ok {
			sb.WriteString(m)
		} else if r >= 0x1F80 && r <= 0x1F8F {
			sb.WriteRune(0x1F08 + (r-0x1F80)%8)
			sb.WriteRune(0x0399)
		} else if r >= 0x1F90 && r <= 0x1F9F {
			sb.WriteRune(0x1F28 + (r-0x1F90)%8)
			sb.WriteRune(0x0399)
		} else if r >= 0x1FA0 && r <= 0x1FAF {
			sb.WriteRune(0x1F68 + (r-0x1FA0)%8)
			sb.WriteRune(0x0399)
		} else {
			sb.WriteRune(unicode.ToUpper(r))
		}
	}
	return sb.String()
}

func (vm *VM) stringPad(thisVal value.Value, args []value.Value, start bool) (value.Value, error) {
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
	padU16 := utf16.Encode([]rune(padStr))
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
	padOut := string(utf16.Decode(pad))
	var out string
	if start {
		out = padOut + s
	} else {
		out = s + padOut
	}
	off, err := vm.allocString(out)
	if err != nil {
		return value.Undefined(), err
	}
	return value.StringRef(off), nil
}

func (vm *VM) stringReplace(thisVal value.Value, args []value.Value, all bool) (value.Value, error) {
	name := "replace"
	if all {
		name = "replaceAll"
	}
	if thisVal.IsNull() || thisVal.IsUndefined() {
		return value.Undefined(), vm.throwNewError("TypeError", "String.prototype."+name+" called on null or undefined")
	}
	uThis := vm.pinVal(&thisVal)
	defer uThis()
	var searchVal, replVal value.Value = value.Undefined(), value.Undefined()
	if len(args) > 0 {
		searchVal = args[0]
	}
	if len(args) > 1 {
		replVal = args[1]
	}
	uSearch := vm.pinVal(&searchVal)
	defer uSearch()
	uRepl := vm.pinVal(&replVal)
	defer uRepl()

	if !searchVal.IsUndefined() && !searchVal.IsNull() {
		if all {
			isRE, err := vm.isRegExpVal(searchVal)
			if err != nil {
				return value.Undefined(), err
			}
			if isRE {
				flagsVal, err := vm.getProp(searchVal, "flags")
				if err != nil {
					return value.Undefined(), err
				}
				if flagsVal.IsUndefined() || flagsVal.IsNull() {
					return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.replaceAll called with a non-global RegExp argument")
				}
				flagsStr, err := vm.toStringVal(flagsVal)
				if err != nil {
					return value.Undefined(), err
				}
				if !strings.Contains(flagsStr, "g") {
					return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.replaceAll called with a non-global RegExp argument")
				}
			}
		}
		if res, handled, err := vm.callSymbolMethodIfPresent(searchVal, wkSymReplace, "Symbol.replace", thisVal, replVal); handled {
			return res, err
		}
	}

	s, err := vm.toStringVal(thisVal)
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
	if !isFnRepl {
		if !all {
			idx := strings.Index(s, searchStr)
			if idx < 0 {
				off, err := vm.allocString(s)
				if err != nil {
					return value.Undefined(), err
				}
				return value.StringRef(off), nil
			}
			posU16 := byteOffsetToUTF16(s, idx)
			sub, err := vm.getSubstitutionUTF16(searchStr, s, posU16, nil, nil, value.Undefined(), replStr)
			if err != nil {
				return value.Undefined(), err
			}
			off, err := vm.allocString(s[:idx] + sub + s[idx+len(searchStr):])
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		if searchStr == "" {
			var sb strings.Builder
			pos := 0
			for _, r := range s {
				sub, err := vm.getSubstitutionUTF16("", s, byteOffsetToUTF16(s, pos), nil, nil, value.Undefined(), replStr)
				if err != nil {
					return value.Undefined(), err
				}
				sb.WriteString(sub)
				sb.WriteRune(r)
				pos += utf8.RuneLen(r)
			}
			sub, err := vm.getSubstitutionUTF16("", s, utf16Len(s), nil, nil, value.Undefined(), replStr)
			if err != nil {
				return value.Undefined(), err
			}
			sb.WriteString(sub)
			off, err := vm.allocString(sb.String())
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		var sb strings.Builder
		pos := 0
		for {
			idx := strings.Index(s[pos:], searchStr)
			if idx < 0 {
				sb.WriteString(s[pos:])
				break
			}
			absIdx := pos + idx
			sb.WriteString(s[pos:absIdx])
			sub, err := vm.getSubstitutionUTF16(searchStr, s, byteOffsetToUTF16(s, absIdx), nil, nil, value.Undefined(), replStr)
			if err != nil {
				return value.Undefined(), err
			}
			sb.WriteString(sub)
			pos = absIdx + len(searchStr)
		}
		off, err := vm.allocString(sb.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}

	// String search with callback replacer.
	var sb strings.Builder
	pos := 0
	for {
		idx := strings.Index(s[pos:], searchStr)
		if idx < 0 {
			sb.WriteString(s[pos:])
			break
		}
		absIdx := pos + idx
		sb.WriteString(s[pos:absIdx])
		mOff, err := vm.allocString(searchStr)
		if err != nil {
			return value.Undefined(), err
		}
		sOff, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		res, err := vm.callValue(replVal, value.Undefined(), []value.Value{
			value.StringRef(mOff),
			value.Int32(int32(byteOffsetToUTF16(s, absIdx))),
			value.StringRef(sOff),
		})
		if err != nil {
			return value.Undefined(), err
		}
		resStr, err := vm.toStringVal(res)
		if err != nil {
			return value.Undefined(), err
		}
		sb.WriteString(resStr)
		if searchStr == "" {
			if absIdx >= len(s) {
				break
			}
			_, w := utf8.DecodeRuneInString(s[absIdx:])
			sb.WriteString(s[absIdx : absIdx+w])
			pos = absIdx + w
		} else {
			pos = absIdx + len(searchStr)
		}
		if !all {
			sb.WriteString(s[pos:])
			break
		}
	}
	off, err := vm.allocString(sb.String())
	if err != nil {
		return value.Undefined(), err
	}
	return value.StringRef(off), nil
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
