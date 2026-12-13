package vm

import (
	"math"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) requireString(v value.Value, method string) (string, error) {
	if v.IsNull() || v.IsUndefined() {
		return "", vm.throwNewError("TypeError", "String.prototype."+method+" called on null or undefined")
	}
	if prim, ok := vm.unboxPrimitive(v); ok && prim.IsString() {
		return vm.arena.ReadString(prim.RefOffset()), nil
	}
	return vm.toStringNoAlloc(v), nil
}

func (vm *VM) initStringStdlib() error {
	sp := vm.arena.GetRoot(arena.RootStringProto)
	uSP := vm.pinOff(&sp)
	defer uSP()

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

	if err := vm.setMethodLen(sp, "slice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "slice")
		if err != nil {
			return value.Undefined(), err
		}
		runes := []rune(s)
		n := len(runes)
		start := 0
		end := n
		if len(args) > 0 && !args[0].IsUndefined() {
			start = clampIndex(int(vm.toInt32(args[0])), n)
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			end = clampIndex(int(vm.toInt32(args[1])), n)
		}
		var out string
		if end > start {
			out = string(runes[start:end])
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
		s, err := vm.requireString(thisVal, "substring")
		if err != nil {
			return value.Undefined(), err
		}
		runes := []rune(s)
		n := len(runes)
		clampSub := func(v value.Value, def int) int {
			if v.IsUndefined() {
				return def
			}
			f := vm.toNumber(v)
			if math.IsNaN(f) || f < 0 {
				return 0
			}
			if f > float64(n) {
				return n
			}
			return int(f)
		}
		start := 0
		end := n
		if len(args) > 0 {
			start = clampSub(args[0], 0)
		}
		if len(args) > 1 {
			end = clampSub(args[1], n)
		}
		if start > end {
			start, end = end, start
		}
		off, err := vm.allocString(string(runes[start:end]))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "split", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "split")
		if err != nil {
			return value.Undefined(), err
		}
		limit := -1
		if len(args) > 1 && !args[1].IsUndefined() {
			limit = int(vm.toUint32(args[1]))
		}
		if limit == 0 {
			arrOff, err := vm.allocArray(0)
			if err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(arrOff), nil
		}
		if len(args) == 0 || args[0].IsUndefined() {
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
		if args[0].IsObject() && vm.arena.CellKindOf(args[0].RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(args[0].RefOffset())&objFlagRegExp) != 0 {
			re, _, err := vm.getCompiledRegExp(args[0].RefOffset())
			if err != nil {
				return value.Undefined(), err
			}
			parts = re.Split(s, limit)
		} else {
			sep := vm.toStringNoAlloc(args[0])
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
		off, err := vm.allocString(strings.TrimSpace(s))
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
		off, err := vm.allocString(strings.TrimLeft(s, " \t\n\r\v\f\u00a0\ufeff"))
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
		off, err := vm.allocString(strings.TrimRight(s, " \t\n\r\v\f\u00a0\ufeff"))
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
		off, err := vm.allocString(strings.ToLower(s))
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
		off, err := vm.allocString(strings.ToUpper(s))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "startsWith", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "startsWith")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			search = vm.toStringNoAlloc(args[0])
		}
		pos := 0
		if len(args) > 1 && !args[1].IsUndefined() {
			pos = int(vm.toInt32(args[1]))
			if pos < 0 {
				pos = 0
			}
		}
		runes := []rune(s)
		if pos > len(runes) {
			return value.Bool(search == ""), nil
		}
		return value.Bool(strings.HasPrefix(string(runes[pos:]), search)), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "endsWith", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "endsWith")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			search = vm.toStringNoAlloc(args[0])
		}
		runes := []rune(s)
		end := len(runes)
		if len(args) > 1 && !args[1].IsUndefined() {
			e := int(vm.toInt32(args[1]))
			if e < 0 {
				e = 0
			}
			if e < end {
				end = e
			}
		}
		return value.Bool(strings.HasSuffix(string(runes[:end]), search)), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "includes", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "includes")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			search = vm.toStringNoAlloc(args[0])
		}
		pos := 0
		if len(args) > 1 && !args[1].IsUndefined() {
			pos = int(vm.toInt32(args[1]))
			if pos < 0 {
				pos = 0
			}
		}
		runes := []rune(s)
		if pos > len(runes) {
			return value.Bool(search == ""), nil
		}
		return value.Bool(strings.Contains(string(runes[pos:]), search)), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "indexOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "indexOf")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			search = vm.toStringNoAlloc(args[0])
		}
		pos := 0
		if len(args) > 1 && !args[1].IsUndefined() {
			pos = int(vm.toInt32(args[1]))
			if pos < 0 {
				pos = 0
			}
		}
		runes := []rune(s)
		if pos > len(runes) {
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
		s, err := vm.requireString(thisVal, "lastIndexOf")
		if err != nil {
			return value.Undefined(), err
		}
		search := "undefined"
		if len(args) > 0 {
			search = vm.toStringNoAlloc(args[0])
		}
		runes := []rune(s)
		pos := len(runes)
		if len(args) > 1 && !args[1].IsUndefined() {
			f := vm.toNumber(args[1])
			if !math.IsNaN(f) {
				p := int(f)
				if p < 0 {
					p = 0
				}
				if p < pos {
					pos = p
				}
			}
		}
		searchRunes := []rune(search)
		maxStart := pos
		if maxStart > len(runes)-len(searchRunes) {
			maxStart = len(runes) - len(searchRunes)
		}
		for i := maxStart; i >= 0; i-- {
			if string(runes[i:i+len(searchRunes)]) == search {
				return value.Int32(int32(i)), nil
			}
		}
		return value.Int32(-1), nil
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
		s, err := vm.requireString(thisVal, "match")
		if err != nil {
			return value.Undefined(), err
		}
		var reObj value.Value
		if len(args) > 0 && args[0].IsObject() && vm.arena.CellKindOf(args[0].RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(args[0].RefOffset())&objFlagRegExp) != 0 {
			reObj = args[0]
		} else {
			pat := ""
			if len(args) > 0 && !args[0].IsUndefined() {
				pat = vm.toStringNoAlloc(args[0])
			}
			reObj, err = vm.newRegExpObject(pat, "")
			if err != nil {
				return value.Undefined(), err
			}
		}
		uRe := vm.pinVal(&reObj)
		defer uRe()
		re, flags, err := vm.getCompiledRegExp(reObj.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		if strings.Contains(flags, "g") {
			all := re.FindAllString(s, -1)
			if len(all) == 0 {
				return value.Null(), nil
			}
			arrOff, err := vm.allocArray(uint32(len(all)))
			if err != nil {
				return value.Undefined(), err
			}
			uA := vm.pinOff(&arrOff)
			defer uA()
			for _, m := range all {
				sOff, err := vm.allocString(m)
				if err != nil {
					return value.Undefined(), err
				}
				if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
					return value.Undefined(), err
				}
			}
			return value.ObjectRef(arrOff), nil
		}
		return vm.execRegExpOnce(re, s, 0)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "matchAll", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "matchAll")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !args[0].IsObject() || vm.arena.CellKindOf(args[0].RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(args[0].RefOffset())&objFlagRegExp) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.matchAll called with a non-RegExp argument")
		}
		re, flags, err := vm.getCompiledRegExp(args[0].RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		if !strings.Contains(flags, "g") {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.matchAll called with a non-global RegExp argument")
		}
		matches := re.FindAllStringSubmatchIndex(s, -1)
		arrOff, err := vm.allocArray(uint32(len(matches)))
		if err != nil {
			return value.Undefined(), err
		}
		uA := vm.pinOff(&arrOff)
		defer uA()
		for _, loc := range matches {
			mVal, err := vm.buildMatchArray(s, loc)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, mVal); err != nil {
				return value.Undefined(), err
			}
		}
		return vm.newIteratorObject(iterKindMatchAll, value.ObjectRef(arrOff), 0, value.Undefined())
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
		s, err := vm.requireString(thisVal, "repeat")
		if err != nil {
			return value.Undefined(), err
		}
		count := 0
		if len(args) > 0 && !args[0].IsUndefined() {
			f := vm.toNumber(args[0])
			if math.IsInf(f, 0) || f < 0 {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid repeat count")
			}
			if !math.IsNaN(f) {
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
		s, err := vm.requireString(thisVal, "charCodeAt")
		if err != nil {
			return value.Undefined(), err
		}
		idx := 0
		if len(args) > 0 {
			idx = int(vm.toInt32(args[0]))
		}
		u16 := utf16.Encode([]rune(s))
		if idx < 0 || idx >= len(u16) {
			return value.Number(math.NaN()), nil
		}
		return value.Int32(int32(u16[idx])), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "codePointAt", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "codePointAt")
		if err != nil {
			return value.Undefined(), err
		}
		idx := 0
		if len(args) > 0 {
			idx = int(vm.toInt32(args[0]))
		}
		if idx < 0 {
			return value.Undefined(), nil
		}
		pos := 0
		for _, r := range s {
			if pos == idx {
				return value.Int32(int32(r)), nil
			}
			if r > 0xFFFF {
				pos += 2
			} else {
				pos++
			}
			if pos > idx {
				return value.Undefined(), nil
			}
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(sp, "at", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		s, err := vm.requireString(thisVal, "at")
		if err != nil {
			return value.Undefined(), err
		}
		runes := []rune(s)
		n := len(runes)
		idx := 0
		if len(args) > 0 {
			idx = int(vm.toInt32(args[0]))
		}
		if idx < 0 {
			idx += n
		}
		if idx < 0 || idx >= n {
			return value.Undefined(), nil
		}
		off, err := vm.allocString(string(runes[idx]))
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
		off, err := vm.allocString(strings.ToLower(s))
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
		off, err := vm.allocString(strings.ToUpper(s))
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
		u16 := make([]uint16, len(args))
		for i, a := range args {
			u16[i] = uint16(vm.toUint32(a))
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

func (vm *VM) stringPad(thisVal value.Value, args []value.Value, start bool) (value.Value, error) {
	name := "padEnd"
	if start {
		name = "padStart"
	}
	s, err := vm.requireString(thisVal, name)
	if err != nil {
		return value.Undefined(), err
	}
	targetLen := 0
	if len(args) > 0 && !args[0].IsUndefined() {
		targetLen = int(vm.toInt32(args[0]))
	}
	curLen := utf8.RuneCountInString(s)
	if targetLen <= curLen {
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}
	padStr := " "
	if len(args) > 1 && !args[1].IsUndefined() {
		padStr = vm.toStringNoAlloc(args[1])
	}
	padRunes := []rune(padStr)
	if len(padRunes) == 0 {
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}
	needed := targetLen - curLen
	if needed > maxRepeatBytes {
		return value.Undefined(), vm.throwNewError("RangeError", "String padding exceeds cap")
	}
	pad := make([]rune, needed)
	for i := 0; i < needed; i++ {
		pad[i] = padRunes[i%len(padRunes)]
	}
	var out string
	if start {
		out = string(pad) + s
	} else {
		out = s + string(pad)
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
	s, err := vm.requireString(thisVal, name)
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
	searchVal := args[0]
	var replVal value.Value = value.Undefined()
	if len(args) > 1 {
		replVal = args[1]
	}
	isFnRepl := replVal.IsObject() && (vm.arena.CellKindOf(replVal.RefOffset()) == arena.KindClosure ||
		(vm.arena.CellKindOf(replVal.RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(replVal.RefOffset())&objFlagNativeFn) != 0))
	uRepl := vm.pinVal(&replVal)
	defer uRepl()

	if searchVal.IsObject() && vm.arena.CellKindOf(searchVal.RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(searchVal.RefOffset())&objFlagRegExp) != 0 {
		re, flags, err := vm.getCompiledRegExp(searchVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		isGlobal := strings.Contains(flags, "g")
		if all && !isGlobal {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype.replaceAll called with a non-global RegExp argument")
		}
		limit := 1
		if isGlobal || all {
			limit = -1
		}
		locs := re.FindAllStringSubmatchIndex(s, limit)
		if len(locs) == 0 {
			off, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		var sb strings.Builder
		lastEnd := 0
		replStr := ""
		if !isFnRepl {
			replStr = vm.toStringNoAlloc(replVal)
		}
		for _, loc := range locs {
			sb.WriteString(s[lastEnd:loc[0]])
			if isFnRepl {
				cbArgs := make([]value.Value, 0, len(loc)/2+2)
				for g := 0; g < len(loc); g += 2 {
					if loc[g] < 0 {
						cbArgs = append(cbArgs, value.Undefined())
					} else {
						gOff, err := vm.allocString(s[loc[g]:loc[g+1]])
						if err != nil {
							return value.Undefined(), err
						}
						cbArgs = append(cbArgs, value.StringRef(gOff))
					}
				}
				cbArgs = append(cbArgs, value.Int32(int32(loc[0])))
				res, err := vm.callValue(replVal, value.Undefined(), cbArgs)
				if err != nil {
					return value.Undefined(), err
				}
				sb.WriteString(vm.toStringNoAlloc(res))
			} else {
				sb.WriteString(expandJSReplacement(replStr, s, loc))
			}
			lastEnd = loc[1]
		}
		sb.WriteString(s[lastEnd:])
		off, err := vm.allocString(sb.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}

	// String search.
	searchStr := vm.toStringNoAlloc(searchVal)
	replStr := ""
	if !isFnRepl {
		replStr = vm.toStringNoAlloc(replVal)
	}
	if !isFnRepl {
		var out string
		if all {
			out = strings.ReplaceAll(s, searchStr, replStr)
		} else {
			out = strings.Replace(s, searchStr, replStr, 1)
		}
		off, err := vm.allocString(out)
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
		res, err := vm.callValue(replVal, value.Undefined(), []value.Value{value.StringRef(mOff), value.Int32(int32(absIdx))})
		if err != nil {
			return value.Undefined(), err
		}
		sb.WriteString(vm.toStringNoAlloc(res))
		pos = absIdx + len(searchStr)
		if !all || len(searchStr) == 0 {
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

func expandJSReplacement(repl, input string, loc []int) string {
	if !strings.Contains(repl, "$") {
		return repl
	}
	var sb strings.Builder
	for i := 0; i < len(repl); i++ {
		if repl[i] != '$' || i+1 >= len(repl) {
			sb.WriteByte(repl[i])
			continue
		}
		next := repl[i+1]
		switch {
		case next == '$':
			sb.WriteByte('$')
			i++
		case next == '&':
			sb.WriteString(input[loc[0]:loc[1]])
			i++
		case next == '`':
			sb.WriteString(input[:loc[0]])
			i++
		case next == '\'':
			sb.WriteString(input[loc[1]:])
			i++
		case next >= '1' && next <= '9':
			g := int(next - '0')
			if g*2+1 < len(loc) {
				if loc[g*2] >= 0 {
					sb.WriteString(input[loc[g*2]:loc[g*2+1]])
				}
				i++
			} else {
				sb.WriteByte('$')
			}
		default:
			sb.WriteByte('$')
		}
	}
	return sb.String()
}
