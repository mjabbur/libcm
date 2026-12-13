package vm

import (
	"math"
	"sort"
	"strings"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) isArrayValue(v value.Value) (bool, error) {
	if !v.IsObject() {
		return false, nil
	}
	cur := v.RefOffset()
	for vm.arena.CellKindOf(cur) == arena.KindProxy {
		targetOff, _, err := vm.proxyParts(cur, "Array.isArray")
		if err != nil {
			return false, err
		}
		cur = targetOff
	}
	return vm.arena.CellKindOf(cur) == arena.KindArray, nil
}

// arraySpeciesCreate implements ES262 ArraySpeciesCreate(originalArray, length).
// Returns (resultObj, isPlainArray, err).
func (vm *VM) arraySpeciesCreate(orig value.Value, length uint32) (value.Value, bool, error) {
	uOrig := vm.pinVal(&orig)
	defer uOrig()

	isArr, err := vm.isArrayValue(orig)
	if err != nil {
		return value.Undefined(), false, err
	}
	if !isArr {
		arrOff, err := vm.allocArray(length)
		if err != nil {
			return value.Undefined(), false, err
		}
		return value.ObjectRef(arrOff), true, nil
	}

	cVal, err := vm.getPropertyAtom(orig, vm.atoms.constructor)
	if err != nil {
		return value.Undefined(), false, err
	}
	uC := vm.pinVal(&cVal)
	defer uC()

	if cVal.IsObject() {
		symSpecies := vm.getWellKnown(wkSymSpecies)
		if symSpecies != arena.NullOffset {
			cVal, err = vm.getPropertyAtom(cVal, symSpecies)
			if err != nil {
				return value.Undefined(), false, err
			}
			if cVal.IsNull() {
				cVal = value.Undefined()
			}
		}
	}

	if cVal.IsUndefined() {
		arrOff, err := vm.allocArray(length)
		if err != nil {
			return value.Undefined(), false, err
		}
		return value.ObjectRef(arrOff), true, nil
	}
	if !vm.isConstructor(cVal) {
		return value.Undefined(), false, vm.throwNewError("TypeError", "Species is not a constructor")
	}
	if cVal.IsObject() && cVal.RefOffset() == vm.getWellKnown(wkArrayCtor) {
		arrOff, err := vm.allocArray(length)
		if err != nil {
			return value.Undefined(), false, err
		}
		return value.ObjectRef(arrOff), true, nil
	}
	res, err := vm.constructValue(cVal, cVal, []value.Value{value.NumberOrInt32(float64(length))})
	if err != nil {
		return value.Undefined(), false, err
	}
	return res, false, nil
}

// createDataPropOrThrow implements ES262 CreateDataPropertyOrThrow for integer index keys.
func (vm *VM) createDataPropOrThrow(obj value.Value, isPlainArr bool, idx uint32, val value.Value) error {
	if isPlainArr && obj.IsObject() && vm.arena.CellKindOf(obj.RefOffset()) == arena.KindArray &&
		vm.arena.ArrayPropTable(obj.RefOffset()) == arena.NullOffset &&
		(vm.arena.CellFlagsOf(obj.RefOffset())&(objFlagFrozen|arrFlagNonExtensible|arrFlagLengthNonWritable)) == 0 {
		return vm.arraySet(obj.RefOffset(), idx, val)
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	uVal := vm.pinVal(&val)
	defer uVal()
	descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	uD := vm.pinOff(&descOff)
	defer uD()
	if err := vm.objectSetName(descOff, "value", val); err != nil {
		return err
	}
	if err := vm.objectSetName(descOff, "writable", value.Bool(true)); err != nil {
		return err
	}
	if err := vm.objectSetName(descOff, "enumerable", value.Bool(true)); err != nil {
		return err
	}
	if err := vm.objectSetName(descOff, "configurable", value.Bool(true)); err != nil {
		return err
	}
	return vm.definePropertyFromDesc(obj, value.NumberOrInt32(float64(idx)), value.ObjectRef(descOff))
}

func (vm *VM) requireArray(v value.Value, method string) (uint32, error) {
	if !v.IsObject() || vm.arena.CellKindOf(v.RefOffset()) != arena.KindArray {
		return arena.NullOffset, vm.throwNewError("TypeError", "Array.prototype."+method+" called on non-array")
	}
	return v.RefOffset(), nil
}

// arrayLikeLen validates a generic array-like receiver per ES ToObject/ToLength.
// Caller must keep thisVal pinned across the call.
func (vm *VM) arrayLikeLen(thisVal *value.Value, method string) (uint32, bool, error) {
	if thisVal.IsNull() || thisVal.IsUndefined() {
		return 0, false, vm.throwNewError("TypeError", "Array.prototype."+method+" called on null or undefined")
	}
	if thisVal.IsObject() && vm.arena.CellKindOf(thisVal.RefOffset()) == arena.KindArray {
		return vm.arena.ArrayLen(thisVal.RefOffset()), true, nil
	}
	lenVal, err := vm.getPropertyAtom(*thisVal, vm.atoms.length)
	if err != nil {
		return 0, false, err
	}
	lf, err := vm.toNumberVal(lenVal)
	if err != nil {
		return 0, false, err
	}
	if math.IsNaN(lf) || lf <= 0 {
		return 0, false, nil
	}
	if math.IsInf(lf, 1) || lf >= float64(math.MaxUint32) {
		return math.MaxUint32, false, nil
	}
	return uint32(math.Trunc(lf)), false, nil
}

func (vm *VM) checkArrayAllocLimit(n, elemBytes uint64) error {
	if elemBytes == 0 {
		elemBytes = 8
	}
	if n > uint64(vm.cfg.MemoryLimitBytes)/elemBytes {
		return libcm.ErrOutOfMemory
	}
	if n > 0 {
		return vm.chargeFuel(n)
	}
	return nil
}

func (vm *VM) arrayElemGet(arrVal value.Value, idx uint32) (value.Value, error) {
	off := arrVal.RefOffset()
	if vm.arena.ArrayPropTable(off) == arena.NullOffset {
		if v, has := vm.arena.ArrayHasDenseElem(off, idx); has {
			return v, nil
		}
	}
	return vm.getElem(arrVal, value.NumberOrInt32(float64(idx)))
}

func (vm *VM) arrayLikeHas(thisVal *value.Value, isArr bool, idx uint32) (bool, error) {
	if isArr {
		off := thisVal.RefOffset()
		if vm.arena.ArrayPropTable(off) == arena.NullOffset {
			if _, has := vm.arena.ArrayHasDenseElem(off, idx); has {
				return true, nil
			}
		}
		return vm.opIn(value.NumberOrInt32(float64(idx)), *thisVal)
	}
	if thisVal.IsString() {
		return int(idx) < utf16Len(vm.arena.ReadString(thisVal.RefOffset())), nil
	}
	if !thisVal.IsObject() {
		return false, nil
	}
	off := thisVal.RefOffset()
	if (vm.arena.CellFlagsOf(off) & objFlagTypedArray) != 0 {
		return idx < uint32(vm.typedArrayLen(off)), nil
	}
	return vm.opIn(value.NumberOrInt32(float64(idx)), *thisVal)
}

func (vm *VM) arrayLikeGet(thisVal *value.Value, isArr bool, idx uint32) (value.Value, error) {
	if isArr {
		return vm.arrayElemGet(*thisVal, idx)
	}
	return vm.getElem(*thisVal, value.NumberOrInt32(float64(idx)))
}

func (vm *VM) prepareArrayIter(thisVal *value.Value, args []value.Value, method string) (uint32, bool, value.Value, value.Value, error) {
	var cb, cbThis value.Value
	hasCb := len(args) > 0
	if hasCb {
		cb = args[0]
	}
	if len(args) > 1 {
		cbThis = args[1]
	} else {
		cbThis = value.Undefined()
	}
	uCb := vm.pinVal(&cb)
	defer uCb()
	uCt := vm.pinVal(&cbThis)
	defer uCt()

	n, isArr, err := vm.arrayLikeLen(thisVal, method)
	if err != nil {
		return 0, false, value.Undefined(), value.Undefined(), err
	}
	if !hasCb || !vm.isCallable(cb) {
		return 0, false, value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", method+" requires a callback")
	}
	return n, isArr, cb, cbThis, nil
}

func (vm *VM) forEachArrayLike(thisVal *value.Value, isArr bool, n uint32, skipHoles bool, fn func(idx uint32, el value.Value) (bool, error)) error {
	for i := uint32(0); i < n; i++ {
		if err := vm.chargeFuel(1); err != nil {
			return err
		}
		if skipHoles {
			ok, err := vm.arrayLikeHas(thisVal, isArr, i)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
		}
		el, err := vm.arrayLikeGet(thisVal, isArr, i)
		if err != nil {
			return err
		}
		uEl := vm.pinVal(&el)
		cont, err := fn(i, el)
		uEl()
		if err != nil {
			return err
		}
		if !cont {
			return nil
		}
	}
	return nil
}

func (vm *VM) arrayReduce(thisVal value.Value, args []value.Value, right bool) (value.Value, error) {
	method := "reduce"
	if right {
		method = "reduceRight"
	}
	var cb value.Value
	hasCb := len(args) > 0
	if hasCb {
		cb = args[0]
	}
	var acc value.Value
	hasInit := len(args) > 1
	if hasInit {
		acc = args[1]
	}
	uT := vm.pinVal(&thisVal)
	defer uT()
	uCb := vm.pinVal(&cb)
	defer uCb()
	uAcc := vm.pinVal(&acc)
	defer uAcc()

	n, isArr, err := vm.arrayLikeLen(&thisVal, method)
	if err != nil {
		return value.Undefined(), err
	}
	if !hasCb || !vm.isCallable(cb) {
		return value.Undefined(), vm.throwNewError("TypeError", method+" requires a callback")
	}

	idx := int64(0)
	step := int64(1)
	end := int64(n)
	if right {
		idx = int64(n) - 1
		step = -1
		end = -1
	}

	if !hasInit {
		foundInit := false
		for ; idx != end; idx += step {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			ok, err := vm.arrayLikeHas(&thisVal, isArr, uint32(idx))
			if err != nil {
				return value.Undefined(), err
			}
			if !ok {
				continue
			}
			acc, err = vm.arrayLikeGet(&thisVal, isArr, uint32(idx))
			if err != nil {
				return value.Undefined(), err
			}
			idx += step
			foundInit = true
			break
		}
		if !foundInit {
			return value.Undefined(), vm.throwNewError("TypeError", "Reduce of empty array with no initial value")
		}
	}

	for ; idx != end; idx += step {
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		ok, err := vm.arrayLikeHas(&thisVal, isArr, uint32(idx))
		if err != nil {
			return value.Undefined(), err
		}
		if !ok {
			continue
		}
		el, err := vm.arrayLikeGet(&thisVal, isArr, uint32(idx))
		if err != nil {
			return value.Undefined(), err
		}
		next, err := vm.callValue(cb, value.Undefined(), []value.Value{acc, el, value.NumberOrInt32(float64(idx)), thisVal})
		if err != nil {
			return value.Undefined(), err
		}
		acc = next
	}
	return acc, nil
}

func clampIndex(idx, length int) int {
	if idx < 0 {
		idx = length + idx
		if idx < 0 {
			return 0
		}
		return idx
	}
	if idx > length {
		return length
	}
	return idx
}

func (vm *VM) initArrayStdlib() error {
	ap := vm.arena.GetRoot(arena.RootArrayProto)
	uAP := vm.pinOff(&ap)
	defer uAP()

	if err := vm.setMethodLen(ap, "push", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireArray(thisVal, "push"); err != nil {
			return value.Undefined(), err
		}
		if (vm.arena.CellFlagsOf(thisVal.RefOffset()) & objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot add elements to frozen array")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		for _, a := range args {
			if _, err := vm.arrayPush(thisVal.RefOffset(), a); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Int32(int32(vm.arena.ArrayLen(thisVal.RefOffset()))), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "pop", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireArray(thisVal, "pop")
		if err != nil {
			return value.Undefined(), err
		}
		if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot pop from frozen array")
		}
		n := vm.arena.ArrayLen(off)
		if n == 0 {
			return value.Undefined(), nil
		}
		last := vm.arena.ArrayGet(off, n-1)
		vm.arena.SetArrayLen(off, n-1)
		return last, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "shift", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireArray(thisVal, "shift")
		if err != nil {
			return value.Undefined(), err
		}
		if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot shift frozen array")
		}
		n := vm.arena.ArrayLen(off)
		if n == 0 {
			return value.Undefined(), nil
		}
		first := vm.arena.ArrayGet(off, 0)
		for i := uint32(1); i < n; i++ {
			if err := vm.arraySet(off, i-1, vm.arena.ArrayGet(off, i)); err != nil {
				return value.Undefined(), err
			}
		}
		vm.arena.SetArrayLen(off, n-1)
		return first, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "unshift", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireArray(thisVal, "unshift"); err != nil {
			return value.Undefined(), err
		}
		if (vm.arena.CellFlagsOf(thisVal.RefOffset()) & objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot unshift frozen array")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		k := uint32(len(args))
		n := vm.arena.ArrayLen(thisVal.RefOffset())
		if k > 0 {
			// Shift existing elements right by k.
			for i := int(n) - 1; i >= 0; i-- {
				v := vm.arena.ArrayGet(thisVal.RefOffset(), uint32(i))
				if err := vm.arraySet(thisVal.RefOffset(), uint32(i)+k, v); err != nil {
					return value.Undefined(), err
				}
			}
			for i, a := range args {
				if err := vm.arraySet(thisVal.RefOffset(), uint32(i), a); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return value.Int32(int32(vm.arena.ArrayLen(thisVal.RefOffset()))), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "slice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "slice")
		if err != nil {
			return value.Undefined(), err
		}
		start := int64(0)
		end := int64(n)
		if len(args) > 0 && !args[0].IsUndefined() {
			start = clampSliceIdx(vm.toNumber(args[0]), int64(n))
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			end = clampSliceIdx(vm.toNumber(args[1]), int64(n))
		}
		var count uint32
		if end > start {
			count = uint32(end - start)
		}
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, count)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		k := uint32(0)
		for i := start; i < end; i++ {
			has, err := vm.arrayLikeHas(&thisVal, isArr, uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if has {
				v, err := vm.arrayLikeGet(&thisVal, isArr, uint32(i))
				if err != nil {
					return value.Undefined(), err
				}
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, k, v); err != nil {
					return value.Undefined(), err
				}
			}
			k++
		}
		if isPlainArr {
			if vm.arena.ArrayLen(resVal.RefOffset()) < count {
				vm.arena.SetArrayLen(resVal.RefOffset(), count)
			}
		} else {
			if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(count))); err != nil {
				return value.Undefined(), err
			}
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "splice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireArray(thisVal, "splice"); err != nil {
			return value.Undefined(), err
		}
		if (vm.arena.CellFlagsOf(thisVal.RefOffset()) & objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot splice frozen array")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n := int(vm.arena.ArrayLen(thisVal.RefOffset()))
		start := 0
		if len(args) > 0 {
			start = clampIndex(int(vm.toInt32(args[0])), n)
		}
		delCount := n - start
		if len(args) > 1 {
			dc := int(vm.toInt32(args[1]))
			if dc < 0 {
				dc = 0
			}
			if dc > n-start {
				dc = n - start
			}
			delCount = dc
		}
		var insert []value.Value
		if len(args) > 2 {
			insert = args[2:]
		}
		removedVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, uint32(delCount))
		if err != nil {
			return value.Undefined(), err
		}
		uRem := vm.pinVal(&removedVal)
		defer uRem()
		for i := 0; i < delCount; i++ {
			v := vm.arena.ArrayGet(thisVal.RefOffset(), uint32(start+i))
			if !v.IsHole() {
				if err := vm.createDataPropOrThrow(removedVal, isPlainArr, uint32(i), v); err != nil {
					return value.Undefined(), err
				}
			}
		}
		if isPlainArr {
			if vm.arena.ArrayLen(removedVal.RefOffset()) < uint32(delCount) {
				vm.arena.SetArrayLen(removedVal.RefOffset(), uint32(delCount))
			}
		} else {
			if err := vm.setPropertyAtom(removedVal, vm.atoms.length, value.NumberOrInt32(float64(delCount))); err != nil {
				return value.Undefined(), err
			}
		}
		// Rebuild tail elements cleanly.
		tailCount := n - (start + delCount)
		if err := vm.checkArrayAllocLimit(uint64(tailCount), 8); err != nil {
			return value.Undefined(), err
		}
		tail := make([]value.Value, tailCount)
		for i := 0; i < tailCount; i++ {
			tail[i] = vm.arena.ArrayGet(thisVal.RefOffset(), uint32(start+delCount+i))
		}
		for i := range tail {
			uTail := vm.pinVal(&tail[i])
			defer uTail()
		}
		newLen := start + len(insert) + tailCount
		for i, ins := range insert {
			if err := vm.arraySet(thisVal.RefOffset(), uint32(start+i), ins); err != nil {
				return value.Undefined(), err
			}
		}
		for i, tv := range tail {
			if err := vm.arraySet(thisVal.RefOffset(), uint32(start+len(insert)+i), tv); err != nil {
				return value.Undefined(), err
			}
		}
		vm.arena.SetArrayLen(thisVal.RefOffset(), uint32(newLen))
		return removedVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "concat", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Array.prototype.concat called on null or undefined")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, 0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		var outIdx uint32

		appendConcatItem := func(item value.Value) error {
			uItem := vm.pinVal(&item)
			defer uItem()
			spreadable, err := vm.isConcatSpreadable(item)
			if err != nil {
				return err
			}
			if !spreadable {
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, item); err != nil {
					return err
				}
				outIdx++
				return nil
			}
			if item.IsObject() && vm.arena.CellKindOf(item.RefOffset()) == arena.KindArray {
				an := vm.arena.ArrayLen(item.RefOffset())
				for i := uint32(0); i < an; i++ {
					has, err := vm.arrayLikeHas(&item, true, i)
					if err != nil {
						return err
					}
					if has {
						el, err := vm.arrayLikeGet(&item, true, i)
						if err != nil {
							return err
						}
						if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, el); err != nil {
							return err
						}
					}
					outIdx++
				}
				return nil
			}
			lenVal, err := vm.getPropertyAtom(item, vm.atoms.length)
			if err != nil {
				return err
			}
			lf, err := vm.toNumberVal(lenVal)
			if err != nil {
				return err
			}
			if math.IsNaN(lf) || lf <= 0 {
				return nil
			}
			const maxConcatLen = 1 << 24
			if math.IsInf(lf, 1) || lf > float64(maxConcatLen) {
				return vm.throwNewError("RangeError", "Invalid array length")
			}
			n := uint32(math.Trunc(lf))
			for i := uint32(0); i < n; i++ {
				has, err := vm.opIn(value.NumberOrInt32(float64(i)), item)
				if err != nil {
					return err
				}
				if has {
					el, err := vm.getElem(item, value.NumberOrInt32(float64(i)))
					if err != nil {
						return err
					}
					if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, el); err != nil {
						return err
					}
				}
				outIdx++
			}
			return nil
		}

		if err := appendConcatItem(thisVal); err != nil {
			return value.Undefined(), err
		}
		for i := range args {
			if err := appendConcatItem(args[i]); err != nil {
				return value.Undefined(), err
			}
		}
		if isPlainArr {
			if vm.arena.ArrayLen(resVal.RefOffset()) < outIdx {
				vm.arena.SetArrayLen(resVal.RefOffset(), outIdx)
			}
		} else {
			if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(outIdx))); err != nil {
				return value.Undefined(), err
			}
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "join", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "join")
		if err != nil {
			return value.Undefined(), err
		}
		sep := ","
		if len(args) > 0 && !args[0].IsUndefined() {
			sep, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if err := vm.checkArrayAllocLimit(uint64(n), 16); err != nil {
			return value.Undefined(), err
		}
		parts := make([]string, n)
		for i := uint32(0); i < n; i++ {
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsUndefined() || el.IsNull() || el.IsHole() {
				parts[i] = ""
			} else {
				s, err := vm.toStringVal(el)
				if err != nil {
					return value.Undefined(), err
				}
				parts[i] = s
			}
		}
		sOff, err := vm.allocString(strings.Join(parts, sep))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toLocaleString", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "toLocaleString")
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.checkArrayAllocLimit(uint64(n), 16); err != nil {
			return value.Undefined(), err
		}
		parts := make([]string, n)
		for i := uint32(0); i < n; i++ {
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsUndefined() || el.IsNull() {
				parts[i] = ""
				continue
			}
			uEl := vm.pinVal(&el)
			m, err := vm.getProp(el, "toLocaleString")
			if err != nil {
				uEl()
				return value.Undefined(), err
			}
			if !vm.isCallable(m) {
				uEl()
				return value.Undefined(), vm.throwNewError("TypeError", "toLocaleString is not a function")
			}
			res, err := vm.callValue(m, el, nil)
			uEl()
			if err != nil {
				return value.Undefined(), err
			}
			s, err := vm.toStringVal(res)
			if err != nil {
				return value.Undefined(), err
			}
			parts[i] = s
		}
		sOff, err := vm.allocString(strings.Join(parts, ","))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toString", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		joinAtom, err := vm.internString("join")
		if err != nil {
			return value.Undefined(), err
		}
		joinFn, err := vm.getPropertyAtom(thisVal, joinAtom)
		if err != nil {
			return value.Undefined(), err
		}
		if vm.isCallable(joinFn) {
			return vm.callValue(joinFn, thisVal, nil)
		}
		objToStrAtom, err := vm.internString("toString")
		if err != nil {
			return value.Undefined(), err
		}
		if objToStr, ok := vm.arena.ObjectGet(vm.arena.GetRoot(arena.RootObjectProto), objToStrAtom); ok && vm.isCallable(objToStr) {
			return vm.callValue(objToStr, thisVal, nil)
		}
		sOff, err := vm.allocString(vm.toStringNoAlloc(thisVal))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "indexOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireArray(thisVal, "indexOf")
		if err != nil {
			return value.Undefined(), err
		}
		n := int(vm.arena.ArrayLen(off))
		var search value.Value = value.Undefined()
		if len(args) > 0 {
			search = args[0]
		}
		from := 0
		if len(args) > 1 {
			from = clampIndex(int(vm.toInt32(args[1])), n)
		}
		for i := from; i < n; i++ {
			if vm.strictEqual(vm.arena.ArrayGet(off, uint32(i)), search) {
				return value.Int32(int32(i)), nil
			}
		}
		return value.Int32(-1), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "lastIndexOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireArray(thisVal, "lastIndexOf")
		if err != nil {
			return value.Undefined(), err
		}
		n := int(vm.arena.ArrayLen(off))
		if n == 0 {
			return value.Int32(-1), nil
		}
		var search value.Value = value.Undefined()
		if len(args) > 0 {
			search = args[0]
		}
		from := n - 1
		if len(args) > 1 {
			fi := int(vm.toInt32(args[1]))
			if fi < 0 {
				from = n + fi
			} else if fi < n {
				from = fi
			}
		}
		for i := from; i >= 0; i-- {
			if vm.strictEqual(vm.arena.ArrayGet(off, uint32(i)), search) {
				return value.Int32(int32(i)), nil
			}
		}
		return value.Int32(-1), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "includes", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireArray(thisVal, "includes")
		if err != nil {
			return value.Undefined(), err
		}
		n := int(vm.arena.ArrayLen(off))
		var search value.Value = value.Undefined()
		if len(args) > 0 {
			search = args[0]
		}
		from := 0
		if len(args) > 1 {
			from = clampIndex(int(vm.toInt32(args[1])), n)
		}
		for i := from; i < n; i++ {
			if vm.sameValueZero(vm.arena.ArrayGet(off, uint32(i)), search) {
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "at", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireArray(thisVal, "at")
		if err != nil {
			return value.Undefined(), err
		}
		n := int(vm.arena.ArrayLen(off))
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
		return vm.arrayElemGet(thisVal, uint32(idx))
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "reverse", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireArray(thisVal, "reverse")
		if err != nil {
			return value.Undefined(), err
		}
		if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot reverse frozen array")
		}
		n := vm.arena.ArrayLen(off)
		for i, j := uint32(0), n-1; n > 1 && i < j; i, j = i+1, j-1 {
			a := vm.arena.ArrayGet(off, i)
			b := vm.arena.ArrayGet(off, j)
			_ = vm.arraySet(off, i, b)
			_ = vm.arraySet(off, j, a)
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "forEach", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "forEach")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i uint32, el value.Value) (bool, error) {
			_, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			return err == nil, err
		}); err != nil {
			return value.Undefined(), err
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "map", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "map")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i uint32, el value.Value) (bool, error) {
			mapped, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			return true, vm.createDataPropOrThrow(resVal, isPlainArr, i, mapped)
		}); err != nil {
			return value.Undefined(), err
		}
		if isPlainArr && vm.arena.ArrayLen(resVal.RefOffset()) < n {
			vm.arena.SetArrayLen(resVal.RefOffset(), n)
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "filter", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "filter")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, 0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		var outIdx uint32
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i uint32, el value.Value) (bool, error) {
			keep, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if vm.isTruthy(keep) {
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, el); err != nil {
					return false, err
				}
				outIdx++
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "reduce", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayReduce(thisVal, args, false)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "reduceRight", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayReduce(thisVal, args, true)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "find", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "find")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		found := value.Undefined()
		uF := vm.pinVal(&found)
		defer uF()
		if err := vm.forEachArrayLike(&thisVal, isArr, n, false, func(i uint32, el value.Value) (bool, error) {
			ok, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if vm.isTruthy(ok) {
				found = el
				return false, nil
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return found, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "findIndex", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "findIndex")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		foundIdx := value.Int32(-1)
		if err := vm.forEachArrayLike(&thisVal, isArr, n, false, func(i uint32, el value.Value) (bool, error) {
			ok, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if vm.isTruthy(ok) {
				foundIdx = value.NumberOrInt32(float64(i))
				return false, nil
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return foundIdx, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "some", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "some")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		matched := false
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i uint32, el value.Value) (bool, error) {
			ok, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if vm.isTruthy(ok) {
				matched = true
				return false, nil
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return value.Bool(matched), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "every", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "every")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		all := true
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i uint32, el value.Value) (bool, error) {
			ok, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if !vm.isTruthy(ok) {
				all = false
				return false, nil
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return value.Bool(all), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "sort", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireArray(thisVal, "sort"); err != nil {
			return value.Undefined(), err
		}
		if (vm.arena.CellFlagsOf(thisVal.RefOffset()) & objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot sort frozen array")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		var cmp value.Value
		hasCmp := len(args) > 0 && !args[0].IsUndefined()
		if hasCmp {
			cmp = args[0]
			uC := vm.pinVal(&cmp)
			defer uC()
		}
		n := int(vm.arena.ArrayLen(thisVal.RefOffset()))
		if n <= 1 {
			return thisVal, nil
		}
		if err := vm.checkArrayAllocLimit(uint64(n), 8); err != nil {
			return value.Undefined(), err
		}
		items := make([]value.Value, n)
		for i := 0; i < n; i++ {
			items[i] = vm.arena.ArrayGet(thisVal.RefOffset(), uint32(i))
		}
		savedPins := len(vm.pinnedVals)
		for i := range items {
			vm.pinnedVals = append(vm.pinnedVals, &items[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

		var sortErr error
		sort.SliceStable(items, func(i, j int) bool {
			if sortErr != nil {
				return false
			}
			a, b := items[i], items[j]
			if a.IsUndefined() && b.IsUndefined() {
				return false
			}
			if a.IsUndefined() {
				return false
			}
			if b.IsUndefined() {
				return true
			}
			if hasCmp {
				r, err := vm.callValue(cmp, value.Undefined(), []value.Value{a, b})
				if err != nil {
					sortErr = err
					return false
				}
				f := vm.toNumber(r)
				if math.IsNaN(f) {
					return false
				}
				return f < 0
			}
			return vm.toStringNoAlloc(a) < vm.toStringNoAlloc(b)
		})
		if sortErr != nil {
			return value.Undefined(), sortErr
		}
		for i, it := range items {
			if err := vm.arraySet(thisVal.RefOffset(), uint32(i), it); err != nil {
				return value.Undefined(), err
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "flat", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireArray(thisVal, "flat"); err != nil {
			return value.Undefined(), err
		}
		depth := 1
		if len(args) > 0 && !args[0].IsUndefined() {
			f := vm.toNumber(args[0])
			if math.IsInf(f, 1) {
				depth = 1000
			} else if math.IsNaN(f) || f <= 0 {
				depth = 0
			} else {
				depth = int(f)
			}
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, 0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		var outIdx uint32
		if err := vm.flattenInto(&resVal, isPlainArr, &outIdx, thisVal, depth); err != nil {
			return value.Undefined(), err
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "flatMap", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireArray(thisVal, "flatMap"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "flatMap requires a callback")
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
		n := vm.arena.ArrayLen(thisVal.RefOffset())
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, 0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		var outIdx uint32
		for i := uint32(0); i < n; i++ {
			el := vm.arena.ArrayGet(thisVal.RefOffset(), i)
			if el.IsHole() {
				continue
			}
			mapped, err := vm.callValue(cb, cbThis, []value.Value{el, value.Int32(int32(i)), thisVal})
			if err != nil {
				return value.Undefined(), err
			}
			uM := vm.pinVal(&mapped)
			isArrMapped, err := vm.isArrayValue(mapped)
			if err != nil {
				uM()
				return value.Undefined(), err
			}
			if isArrMapped {
				if vm.arena.CellKindOf(mapped.RefOffset()) == arena.KindArray {
					mn := vm.arena.ArrayLen(mapped.RefOffset())
					for j := uint32(0); j < mn; j++ {
						elem := vm.arena.ArrayGet(mapped.RefOffset(), j)
						if elem.IsHole() {
							continue
						}
						if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, elem); err != nil {
							uM()
							return value.Undefined(), err
						}
						outIdx++
					}
				} else {
					mn, _, err := vm.arrayLikeLen(&mapped, "flatMap")
					if err != nil {
						uM()
						return value.Undefined(), err
					}
					for j := uint32(0); j < mn; j++ {
						has, err := vm.arrayLikeHas(&mapped, false, j)
						if err != nil {
							uM()
							return value.Undefined(), err
						}
						if !has {
							continue
						}
						elem, err := vm.arrayLikeGet(&mapped, false, j)
						if err != nil {
							uM()
							return value.Undefined(), err
						}
						if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, elem); err != nil {
							uM()
							return value.Undefined(), err
						}
						outIdx++
					}
				}
			} else {
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, mapped); err != nil {
					uM()
					return value.Undefined(), err
				}
				outIdx++
			}
			uM()
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "keys", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.newIteratorObject(iterKindArrayKeys, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ap, "values", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		kind := iterKindArrayLike
		if thisVal.IsObject() && vm.arena.CellKindOf(thisVal.RefOffset()) == arena.KindArray {
			kind = iterKindArray
		}
		return vm.newIteratorObject(kind, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ap, "entries", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.newIteratorObject(iterKindArrayEntries, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "fill", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "fill")
		if err != nil {
			return value.Undefined(), err
		}
		if thisVal.IsObject() && (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot assign to read only property of frozen object")
		}
		var fillVal value.Value = value.Undefined()
		if len(args) > 0 {
			fillVal = args[0]
		}
		uFill := vm.pinVal(&fillVal)
		defer uFill()
		start := int64(0)
		end := int64(n)
		if len(args) > 1 && !args[1].IsUndefined() {
			start = clampSliceIdx(vm.toNumber(args[1]), int64(n))
		}
		if len(args) > 2 && !args[2].IsUndefined() {
			end = clampSliceIdx(vm.toNumber(args[2]), int64(n))
		}
		for k := start; k < end; k++ {
			if isArr {
				if err := vm.arraySet(thisVal.RefOffset(), uint32(k), fillVal); err != nil {
					return value.Undefined(), err
				}
			} else {
				if err := vm.setElem(thisVal, value.NumberOrInt32(float64(k)), fillVal); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "copyWithin", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "copyWithin")
		if err != nil {
			return value.Undefined(), err
		}
		if thisVal.IsObject() && (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot assign to read only property of frozen object")
		}
		var targetF, startF float64
		if len(args) > 0 && !args[0].IsUndefined() {
			targetF = vm.toNumber(args[0])
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			startF = vm.toNumber(args[1])
		}
		to := clampSliceIdx(targetF, int64(n))
		from := clampSliceIdx(startF, int64(n))
		final := int64(n)
		if len(args) > 2 && !args[2].IsUndefined() {
			final = clampSliceIdx(vm.toNumber(args[2]), int64(n))
		}
		count := final - from
		if int64(n)-to < count {
			count = int64(n) - to
		}
		if count > 0 {
			if err := vm.checkArrayAllocLimit(uint64(count), 9); err != nil {
				return value.Undefined(), err
			}
			tmp := make([]value.Value, count)
			has := make([]bool, count)
			for i := int64(0); i < count; i++ {
				ok, err := vm.arrayLikeHas(&thisVal, isArr, uint32(from+i))
				if err != nil {
					return value.Undefined(), err
				}
				has[i] = ok
				if ok {
					el, err := vm.arrayLikeGet(&thisVal, isArr, uint32(from+i))
					if err != nil {
						return value.Undefined(), err
					}
					tmp[i] = el
				}
			}
			savedPins := len(vm.pinnedVals)
			for i := range tmp {
				vm.pinnedVals = append(vm.pinnedVals, &tmp[i])
			}
			defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
			for i := int64(0); i < count; i++ {
				if isArr {
					v := tmp[i]
					if !has[i] {
						v = value.Hole()
					}
					if err := vm.arraySet(thisVal.RefOffset(), uint32(to+i), v); err != nil {
						return value.Undefined(), err
					}
				} else if has[i] {
					if err := vm.setElem(thisVal, value.NumberOrInt32(float64(to+i)), tmp[i]); err != nil {
						return value.Undefined(), err
					}
				} else {
					if _, err := vm.deleteElem(thisVal, value.NumberOrInt32(float64(to+i))); err != nil {
						return value.Undefined(), err
					}
				}
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	arrayFindLastHelper := func(vm *VM, thisVal value.Value, args []value.Value, method string, returnIdx bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, method)
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		for i := int64(n) - 1; i >= 0; i-- {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			el, err := vm.arrayLikeGet(&thisVal, isArr, uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			uEl := vm.pinVal(&el)
			res, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			uEl()
			if err != nil {
				return value.Undefined(), err
			}
			if vm.isTruthy(res) {
				if returnIdx {
					return value.NumberOrInt32(float64(i)), nil
				}
				return el, nil
			}
		}
		if returnIdx {
			return value.Int32(-1), nil
		}
		return value.Undefined(), nil
	}

	if err := vm.setMethodLen(ap, "findLast", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return arrayFindLastHelper(vm, thisVal, args, "findLast", false)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ap, "findLastIndex", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return arrayFindLastHelper(vm, thisVal, args, "findLastIndex", true)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toReversed", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "toReversed")
		if err != nil {
			return value.Undefined(), err
		}
		resOff, err := vm.allocArray(n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		for i := uint32(0); i < n; i++ {
			el, err := vm.arrayLikeGet(&thisVal, isArr, n-1-i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			if err := vm.arraySet(resOff, i, el); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toSorted", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		var cmp value.Value
		hasCmp := len(args) > 0 && !args[0].IsUndefined()
		if hasCmp {
			if !vm.isCallable(args[0]) {
				return value.Undefined(), vm.throwNewError("TypeError", "The comparison function must be either a function or undefined")
			}
			cmp = args[0]
		}
		uCmp := vm.pinVal(&cmp)
		defer uCmp()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "toSorted")
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.checkArrayAllocLimit(uint64(n), 8); err != nil {
			return value.Undefined(), err
		}
		items := make([]value.Value, n)
		for i := uint32(0); i < n; i++ {
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			items[i] = el
		}
		savedPins := len(vm.pinnedVals)
		for i := range items {
			vm.pinnedVals = append(vm.pinnedVals, &items[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

		var sortErr error
		sort.SliceStable(items, func(i, j int) bool {
			if sortErr != nil {
				return false
			}
			a, b := items[i], items[j]
			if a.IsUndefined() && b.IsUndefined() {
				return false
			}
			if a.IsUndefined() {
				return false
			}
			if b.IsUndefined() {
				return true
			}
			if hasCmp {
				r, err := vm.callValue(cmp, value.Undefined(), []value.Value{a, b})
				if err != nil {
					sortErr = err
					return false
				}
				f := vm.toNumber(r)
				if math.IsNaN(f) {
					return false
				}
				return f < 0
			}
			return vm.toStringNoAlloc(a) < vm.toStringNoAlloc(b)
		})
		if sortErr != nil {
			return value.Undefined(), sortErr
		}
		resOff, err := vm.allocArray(n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		for i, it := range items {
			if err := vm.arraySet(resOff, uint32(i), it); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toSpliced", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "toSpliced")
		if err != nil {
			return value.Undefined(), err
		}
		var actualStart int64
		if len(args) > 0 && !args[0].IsUndefined() {
			actualStart = clampSliceIdx(vm.toNumber(args[0]), int64(n))
		}
		var actualSkip int64
		if len(args) == 1 {
			actualSkip = int64(n) - actualStart
		} else if len(args) >= 2 {
			dcF := vm.toNumber(args[1])
			if !math.IsNaN(dcF) && dcF > 0 {
				if math.IsInf(dcF, 1) || dcF > float64(int64(n)-actualStart) {
					actualSkip = int64(n) - actualStart
				} else {
					actualSkip = int64(math.Trunc(dcF))
				}
			}
		}
		var insert []value.Value
		if len(args) > 2 {
			insert = args[2:]
		}
		newLen := int64(n) + int64(len(insert)) - actualSkip
		resOff, err := vm.allocArray(uint32(newLen))
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		var k uint32
		for i := int64(0); i < actualStart; i++ {
			el, err := vm.arrayLikeGet(&thisVal, isArr, uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			if err := vm.arraySet(resOff, k, el); err != nil {
				return value.Undefined(), err
			}
			k++
		}
		for _, ins := range insert {
			if err := vm.arraySet(resOff, k, ins); err != nil {
				return value.Undefined(), err
			}
			k++
		}
		for i := actualStart + actualSkip; i < int64(n); i++ {
			el, err := vm.arrayLikeGet(&thisVal, isArr, uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			if err := vm.arraySet(resOff, k, el); err != nil {
				return value.Undefined(), err
			}
			k++
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "with", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "with")
		if err != nil {
			return value.Undefined(), err
		}
		var idxF float64
		if len(args) > 0 && !args[0].IsUndefined() {
			idxF = vm.toNumber(args[0])
		}
		var idx int64
		if math.IsInf(idxF, 1) {
			idx = int64(n)
		} else if math.IsInf(idxF, -1) {
			idx = -1
		} else if !math.IsNaN(idxF) {
			idx = int64(math.Trunc(idxF))
		}
		if idx < 0 {
			idx += int64(n)
		}
		if idx < 0 || idx >= int64(n) {
			return value.Undefined(), vm.throwNewError("RangeError", "Invalid index")
		}
		var val value.Value = value.Undefined()
		if len(args) > 1 {
			val = args[1]
		}
		uV := vm.pinVal(&val)
		defer uV()
		resOff, err := vm.allocArray(n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		for i := uint32(0); i < n; i++ {
			if int64(i) == idx {
				if err := vm.arraySet(resOff, i, val); err != nil {
					return value.Undefined(), err
				}
			} else {
				el, err := vm.arrayLikeGet(&thisVal, isArr, i)
				if err != nil {
					return value.Undefined(), err
				}
				if el.IsHole() {
					el = value.Undefined()
				}
				if err := vm.arraySet(resOff, i, el); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}
	ctorOff, err := vm.registerNativeCtor("Array", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 1 && args[0].IsNumber() {
			f := args[0].AsFloat64()
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f || f >= math.MaxUint32 {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid array length")
			}
			n := uint32(f)
			arrOff, err := vm.allocArray(n)
			if err != nil {
				return value.Undefined(), err
			}
			if n > 0 {
				if err := vm.arraySet(arrOff, n-1, value.Hole()); err != nil {
					return value.Undefined(), err
				}
			}
			return value.ObjectRef(arrOff), nil
		}
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		arrOff, err := vm.allocArray(uint32(len(args)))
		if err != nil {
			return value.Undefined(), err
		}
		uArr := vm.pinOff(&arrOff)
		defer uArr()
		for _, a := range args {
			if _, err := vm.arrayPush(arrOff, a); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(arrOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkArrayCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.arena.GetRoot(arena.RootArrayProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.arena.GetRoot(arena.RootArrayProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "isArray", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Bool(false), nil
		}
		isArr, err := vm.isArrayValue(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(isArr), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "of", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n := uint32(len(args))
		var resVal value.Value
		isPlainArr := true
		if vm.isConstructor(thisVal) && (!thisVal.IsObject() || thisVal.RefOffset() != vm.getWellKnown(wkArrayCtor)) {
			var err error
			resVal, err = vm.constructValue(thisVal, thisVal, []value.Value{value.NumberOrInt32(float64(n))})
			if err != nil {
				return value.Undefined(), err
			}
			isPlainArr = false
		} else {
			arrOff, err := vm.allocArray(n)
			if err != nil {
				return value.Undefined(), err
			}
			resVal = value.ObjectRef(arrOff)
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		for i, a := range args {
			if err := vm.createDataPropOrThrow(resVal, isPlainArr, uint32(i), a); err != nil {
				return value.Undefined(), err
			}
		}
		if !isPlainArr {
			if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(n))); err != nil {
				return value.Undefined(), err
			}
		}
		return resVal, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "from", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		var mapFn value.Value
		hasMap := len(args) > 1 && !args[1].IsUndefined()
		if hasMap {
			mapFn = args[1]
			if !vm.isCallable(mapFn) {
				return value.Undefined(), vm.throwNewError("TypeError", "Array.from: mapfn is not callable")
			}
		}
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		src := args[0]
		thisArg := value.Undefined()
		if len(args) > 2 {
			thisArg = args[2]
		}
		uS := vm.pinVal(&src)
		defer uS()
		uM := vm.pinVal(&mapFn)
		defer uM()
		uArg := vm.pinVal(&thisArg)
		defer uArg()

		allocTarget := func(withLen bool, length uint32) (value.Value, bool, error) {
			if vm.isConstructor(thisVal) && (!thisVal.IsObject() || thisVal.RefOffset() != vm.getWellKnown(wkArrayCtor)) {
				var ctorArgs []value.Value
				if withLen {
					ctorArgs = []value.Value{value.NumberOrInt32(float64(length))}
				}
				v, err := vm.constructValue(thisVal, thisVal, ctorArgs)
				return v, false, err
			}
			arrOff, err := vm.allocArray(length)
			if err != nil {
				return value.Undefined(), false, err
			}
			return value.ObjectRef(arrOff), true, nil
		}

		// Check [Symbol.iterator] per ES262 §23.1.2.1.
		hasIter := false
		if symIter := vm.getWellKnown(wkSymIterator); symIter != arena.NullOffset {
			iterMethod, err := vm.getPropertyAtom(src, symIter)
			if err != nil {
				return value.Undefined(), err
			}
			if !iterMethod.IsUndefined() && !iterMethod.IsNull() {
				hasIter = true
			}
		}

		if hasIter {
			resVal, isPlainArr, err := allocTarget(false, 0)
			if err != nil {
				return value.Undefined(), err
			}
			uR := vm.pinVal(&resVal)
			defer uR()
			it, err := vm.createIterator(src)
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&it)
			defer uIt()
			idx := uint32(0)
			for {
				v, done, err := vm.iterNext(it)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				if hasMap {
					v, err = vm.callValue(mapFn, thisArg, []value.Value{v, value.NumberOrInt32(float64(idx))})
					if err != nil {
						return value.Undefined(), err
					}
				}
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, idx, v); err != nil {
					return value.Undefined(), err
				}
				idx++
			}
			if !isPlainArr {
				if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(idx))); err != nil {
					return value.Undefined(), err
				}
			}
			return resVal, nil
		}

		// Array-like `{ length: N }` fallback.
		n, isArr, err := vm.arrayLikeLen(&src, "from")
		if err != nil {
			return value.Undefined(), err
		}
		resVal, isPlainArr, err := allocTarget(true, n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		for i := uint32(0); i < n; i++ {
			v, err := vm.arrayLikeGet(&src, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if v.IsHole() {
				v = value.Undefined()
			}
			if hasMap {
				v, err = vm.callValue(mapFn, thisArg, []value.Value{v, value.NumberOrInt32(float64(i))})
				if err != nil {
					return value.Undefined(), err
				}
			}
			if err := vm.createDataPropOrThrow(resVal, isPlainArr, i, v); err != nil {
				return value.Undefined(), err
			}
		}
		if isPlainArr {
			if vm.arena.ArrayLen(resVal.RefOffset()) < n {
				vm.arena.SetArrayLen(resVal.RefOffset(), n)
			}
		} else {
			if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(n))); err != nil {
				return value.Undefined(), err
			}
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ctorOff, "fromAsync", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayFromAsync(args)
	}); err != nil {
		return err
	}

	// Register shared array-like values iterator used by `arguments[Symbol.iterator]`.
	argsIterFn, err := vm.registerNative("values", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.newIteratorObject(iterKindArrayLike, thisVal, 0, value.Undefined())
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkArgumentsIterFn, argsIterFn)

	return vm.defineGlobal("Array", value.ObjectRef(ctorOff))
}

func (vm *VM) isConcatSpreadable(v value.Value) (bool, error) {
	if !v.IsObject() {
		return false, nil
	}
	uV := vm.pinVal(&v)
	defer uV()
	sym := vm.getWellKnown(wkSymIsConcatSpreadable)
	if sym != arena.NullOffset {
		spreadable, err := vm.getPropertyAtom(v, sym)
		if err != nil {
			return false, err
		}
		if !spreadable.IsUndefined() {
			return vm.isTruthy(spreadable), nil
		}
	}
	return vm.isArrayValue(v)
}

func (vm *VM) flattenInto(resVal *value.Value, isPlainArr bool, outIdx *uint32, src value.Value, depth int) error {
	uS := vm.pinVal(&src)
	defer uS()
	n := vm.arena.ArrayLen(src.RefOffset())
	for i := uint32(0); i < n; i++ {
		el := vm.arena.ArrayGet(src.RefOffset(), i)
		if el.IsHole() {
			continue
		}
		if depth > 0 {
			isArrEl, err := vm.isArrayValue(el)
			if err != nil {
				return err
			}
			if isArrEl && vm.arena.CellKindOf(el.RefOffset()) == arena.KindArray {
				if err := vm.flattenInto(resVal, isPlainArr, outIdx, el, depth-1); err != nil {
					return err
				}
				continue
			}
		}
		if err := vm.createDataPropOrThrow(*resVal, isPlainArr, *outIdx, el); err != nil {
			return err
		}
		*outIdx++
	}
	return nil
}
