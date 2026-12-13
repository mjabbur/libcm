package vm

import (
	"math"
	"sort"
	"strings"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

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

func (vm *VM) arrayLikeHas(thisVal *value.Value, isArr bool, idx uint32) (bool, error) {
	if isArr {
		return idx < vm.arena.ArrayLen(thisVal.RefOffset()), nil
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
		return vm.arena.ArrayGet(thisVal.RefOffset(), idx), nil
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

	if err := vm.setMethod(ap, "push", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "unshift", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "slice", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireArray(thisVal, "slice"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		n := int(vm.arena.ArrayLen(thisVal.RefOffset()))
		start := 0
		end := n
		if len(args) > 0 && !args[0].IsUndefined() {
			start = clampIndex(int(vm.toInt32(args[0])), n)
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			end = clampIndex(int(vm.toInt32(args[1])), n)
		}
		count := 0
		if end > start {
			count = end - start
		}
		resOff, err := vm.allocArray(uint32(count))
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		for i := start; i < end; i++ {
			v := vm.arena.ArrayGet(thisVal.RefOffset(), uint32(i))
			if _, err := vm.arrayPush(resOff, v); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "splice", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		removedOff, err := vm.allocArray(uint32(delCount))
		if err != nil {
			return value.Undefined(), err
		}
		uRem := vm.pinOff(&removedOff)
		defer uRem()
		for i := 0; i < delCount; i++ {
			v := vm.arena.ArrayGet(thisVal.RefOffset(), uint32(start+i))
			if _, err := vm.arrayPush(removedOff, v); err != nil {
				return value.Undefined(), err
			}
		}
		// Rebuild tail elements cleanly.
		tailCount := n - (start + delCount)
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
		return value.ObjectRef(removedOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "concat", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Array.prototype.concat called on null or undefined")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		resOff, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()

		appendConcatItem := func(item value.Value) error {
			uItem := vm.pinVal(&item)
			defer uItem()
			spreadable, err := vm.isConcatSpreadable(item)
			if err != nil {
				return err
			}
			if !spreadable {
				_, err := vm.arrayPush(resOff, item)
				return err
			}
			if item.IsObject() && vm.arena.CellKindOf(item.RefOffset()) == arena.KindArray {
				an := vm.arena.ArrayLen(item.RefOffset())
				for i := uint32(0); i < an; i++ {
					if _, err := vm.arrayPush(resOff, vm.arena.ArrayGet(item.RefOffset(), i)); err != nil {
						return err
					}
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
				el, err := vm.getElem(item, value.Int32(int32(i)))
				if err != nil {
					return err
				}
				if _, err := vm.arrayPush(resOff, el); err != nil {
					return err
				}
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
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "join", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireArray(thisVal, "join")
		if err != nil {
			return value.Undefined(), err
		}
		sep := ","
		if len(args) > 0 && !args[0].IsUndefined() {
			sep = vm.toStringNoAlloc(args[0])
		}
		n := vm.arena.ArrayLen(off)
		parts := make([]string, n)
		for i := uint32(0); i < n; i++ {
			el := vm.arena.ArrayGet(off, i)
			if el.IsUndefined() || el.IsNull() {
				parts[i] = ""
			} else {
				parts[i] = vm.toStringNoAlloc(el)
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

	if err := vm.setMethod(ap, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		sOff, err := vm.allocString(vm.toStringNoAlloc(thisVal))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "indexOf", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "lastIndexOf", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "includes", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "at", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		return vm.arena.ArrayGet(off, uint32(idx)), nil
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

	if err := vm.setMethod(ap, "forEach", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "map", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		initCap := n
		if initCap > 1024 {
			initCap = 1024
		}
		resOff, err := vm.allocArray(initCap)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i uint32, el value.Value) (bool, error) {
			mapped, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			return true, vm.arraySet(resOff, i, mapped)
		}); err != nil {
			return value.Undefined(), err
		}
		if vm.arena.ArrayLen(resOff) < n {
			vm.arena.SetArrayLen(resOff, n)
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "filter", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		resOff, err := vm.allocArray(0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i uint32, el value.Value) (bool, error) {
			keep, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if vm.isTruthy(keep) {
				if _, err := vm.arrayPush(resOff, el); err != nil {
					return false, err
				}
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "reduce", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayReduce(thisVal, args, false)
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "reduceRight", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayReduce(thisVal, args, true)
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "find", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "findIndex", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "some", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "every", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	if err := vm.setMethod(ap, "sort", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		resOff, err := vm.allocArray(0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		if err := vm.flattenInto(&resOff, thisVal, depth); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "flatMap", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		resOff, err := vm.allocArray(n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		for i := uint32(0); i < n; i++ {
			el := vm.arena.ArrayGet(thisVal.RefOffset(), i)
			mapped, err := vm.callValue(cb, cbThis, []value.Value{el, value.Int32(int32(i)), thisVal})
			if err != nil {
				return value.Undefined(), err
			}
			if mapped.IsObject() && vm.arena.CellKindOf(mapped.RefOffset()) == arena.KindArray {
				uM := vm.pinVal(&mapped)
				mn := vm.arena.ArrayLen(mapped.RefOffset())
				for j := uint32(0); j < mn; j++ {
					if _, err := vm.arrayPush(resOff, vm.arena.ArrayGet(mapped.RefOffset(), j)); err != nil {
						uM()
						return value.Undefined(), err
					}
				}
				uM()
			} else {
				if _, err := vm.arrayPush(resOff, mapped); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	// Array constructor + static methods.
	ctorOff, err := vm.registerNative("Array", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	if err := vm.objectSetName(ctorOff, "prototype", value.ObjectRef(vm.arena.GetRoot(arena.RootArrayProto))); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "isArray", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(false), nil
		}
		cur := args[0].RefOffset()
		for vm.arena.CellKindOf(cur) == arena.KindProxy {
			targetOff, _, err := vm.proxyParts(cur, "Array.isArray")
			if err != nil {
				return value.Undefined(), err
			}
			cur = targetOff
		}
		return value.Bool(vm.arena.CellKindOf(cur) == arena.KindArray), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "of", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "from", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		src := args[0]
		var mapFn value.Value
		hasMap := len(args) > 1 && !args[1].IsUndefined()
		if hasMap {
			mapFn = args[1]
		}
		uS := vm.pinVal(&src)
		defer uS()
		uM := vm.pinVal(&mapFn)
		defer uM()
		resOff, err := vm.allocArray(0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()

		// Iterable fast path.
		if it, err := vm.createIterator(src); err == nil {
			uIt := vm.pinVal(&it)
			idx := int32(0)
			for {
				v, done, err := vm.iterNext(it)
				if err != nil {
					uIt()
					return value.Undefined(), err
				}
				if done {
					break
				}
				if hasMap {
					v, err = vm.callValue(mapFn, value.Undefined(), []value.Value{v, value.Int32(idx)})
					if err != nil {
						uIt()
						return value.Undefined(), err
					}
				}
				if _, err := vm.arrayPush(resOff, v); err != nil {
					uIt()
					return value.Undefined(), err
				}
				idx++
			}
			uIt()
			return value.ObjectRef(resOff), nil
		}
		// Array-like `{ length: N }` fallback.
		if src.IsObject() {
			if lv, ok := vm.objectGetName(src.RefOffset(), "length"); ok {
				n := int(vm.toInt32(lv))
				for i := 0; i < n; i++ {
					v, err := vm.getElem(src, value.Int32(int32(i)))
					if err != nil {
						return value.Undefined(), err
					}
					if hasMap {
						v, err = vm.callValue(mapFn, value.Undefined(), []value.Value{v, value.Int32(int32(i))})
						if err != nil {
							return value.Undefined(), err
						}
					}
					if _, err := vm.arrayPush(resOff, v); err != nil {
						return value.Undefined(), err
					}
				}
			}
		}
		return value.ObjectRef(resOff), nil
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

	g := vm.arena.GetRoot(arena.RootGlobalObject)
	return vm.objectSetName(g, "Array", value.ObjectRef(ctorOff))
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
	return vm.arena.CellKindOf(v.RefOffset()) == arena.KindArray, nil
}

func (vm *VM) flattenInto(resOff *uint32, src value.Value, depth int) error {
	uS := vm.pinVal(&src)
	defer uS()
	n := vm.arena.ArrayLen(src.RefOffset())
	for i := uint32(0); i < n; i++ {
		el := vm.arena.ArrayGet(src.RefOffset(), i)
		if depth > 0 && el.IsObject() && vm.arena.CellKindOf(el.RefOffset()) == arena.KindArray {
			if err := vm.flattenInto(resOff, el, depth-1); err != nil {
				return err
			}
		} else {
			if _, err := vm.arrayPush(*resOff, el); err != nil {
				return err
			}
		}
	}
	return nil
}
