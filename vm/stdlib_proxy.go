package vm

import (
	"errors"
	"fmt"
	"math"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) allocProxy(targetOff, handlerOff uint32) (uint32, error) {
	if err := vm.chargeFuel(2); err != nil {
		return arena.NullOffset, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()
	off, err := vm.arena.AllocProxy(targetOff, handlerOff)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		vm.collectGC()
		off, err = vm.arena.AllocProxy(targetOff, handlerOff)
	}
	return off, err
}

func (vm *VM) isProxy(v value.Value) bool {
	return v.IsObject() && vm.arena.CellKindOf(v.RefOffset()) == arena.KindProxy
}

func (vm *VM) isConstructor(v value.Value) bool {
	if !v.IsObject() {
		return false
	}
	off := v.RefOffset()
	switch vm.arena.CellKindOf(off) {
	case arena.KindClosure:
		tmplOff, _, _ := vm.arena.ClosureHandles(off)
		proto := vm.protos[vm.arena.CellFlagsOf(tmplOff)]
		return !proto.IsArrow && !proto.IsAsync && !proto.IsGenerator && !proto.IsMethod
	case arena.KindObject:
		if (vm.arena.CellFlagsOf(off) & objFlagNativeFn) == 0 {
			return false
		}
		if target, hasBound := vm.arena.ObjectGet(off, vm.atoms.slotBoundTarget); hasBound {
			return vm.isConstructor(target)
		}
		nidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotNativeID)
		if !ok || !nidVal.IsInt32() {
			return false
		}
		nid := int(nidVal.AsInt32())
		return nid >= 0 && nid < len(vm.natives) && vm.natives[nid].isCtor
	case arena.KindProxy:
		return (vm.arena.CellFlagsOf(off) & proxyFlagConstructor) != 0
	default:
		return false
	}
}

func (vm *VM) enterProxyOp() (func(), error) {
	if err := vm.chargeFuel(1); err != nil {
		return nil, err
	}
	if vm.nestingDepth >= int(vm.cfg.MaxCallDepth) {
		return nil, vm.throwNewError("RangeError", "Maximum call stack size exceeded")
	}
	vm.nestingDepth++
	return func() { vm.nestingDepth-- }, nil
}

func (vm *VM) proxyParts(proxyOff uint32, opName string) (uint32, uint32, error) {
	targetOff, handlerOff := vm.arena.ProxyHandles(proxyOff)
	if targetOff == arena.NullOffset || handlerOff == arena.NullOffset {
		return arena.NullOffset, arena.NullOffset, vm.throwNewError("TypeError", fmt.Sprintf("Cannot perform '%s' on a proxy that has been revoked", opName))
	}
	return targetOff, handlerOff, nil
}

func (vm *VM) proxyGetTrap(handlerOff uint32, trapName string) (value.Value, bool, error) {
	uH := vm.pinOff(&handlerOff)
	defer uH()
	trap, err := vm.getProp(value.ObjectRef(handlerOff), trapName)
	if err != nil {
		return value.Undefined(), false, err
	}
	if trap.IsUndefined() || trap.IsNull() {
		return value.Undefined(), false, nil
	}
	if !vm.isCallable(trap) {
		return value.Undefined(), false, vm.throwNewError("TypeError", fmt.Sprintf("'%s' on proxy: trap is not a function", trapName))
	}
	return trap, true, nil
}

func (vm *VM) createProxy(target, handler value.Value) (uint32, error) {
	if !target.IsObject() || !handler.IsObject() {
		return arena.NullOffset, vm.throwNewError("TypeError", "Cannot create proxy with a non-object as target or handler")
	}
	tOff := target.RefOffset()
	hOff := handler.RefOffset()
	if vm.arena.CellKindOf(tOff) == arena.KindProxy {
		tt, th := vm.arena.ProxyHandles(tOff)
		if tt == arena.NullOffset || th == arena.NullOffset {
			return arena.NullOffset, vm.throwNewError("TypeError", "Cannot create proxy with a revoked proxy as target or handler")
		}
	}
	if vm.arena.CellKindOf(hOff) == arena.KindProxy {
		ht, hh := vm.arena.ProxyHandles(hOff)
		if ht == arena.NullOffset || hh == arena.NullOffset {
			return arena.NullOffset, vm.throwNewError("TypeError", "Cannot create proxy with a revoked proxy as target or handler")
		}
	}
	var flags uint16
	if vm.isCallable(target) {
		flags |= proxyFlagCallable
	}
	if vm.isConstructor(target) {
		flags |= proxyFlagConstructor
	}
	pOff, err := vm.allocProxy(tOff, hOff)
	if err != nil {
		return arena.NullOffset, err
	}
	vm.arena.SetCellFlags(pOff, flags)
	return pOff, nil
}

func (vm *VM) keyAtomToValue(keyAtom uint32) value.Value {
	if vm.arena.CellKindOf(keyAtom) == arena.KindSymbol {
		return value.SymbolRef(keyAtom)
	}
	return value.StringRef(keyAtom)
}

func (vm *VM) valueSliceToArray(vals []value.Value) (uint32, error) {
	savedPins := len(vm.pinnedVals)
	for i := range vals {
		vm.pinnedVals = append(vm.pinnedVals, &vals[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

	arrOff, err := vm.allocArray(uint32(len(vals)))
	if err != nil {
		return arena.NullOffset, err
	}
	uArr := vm.pinOff(&arrOff)
	defer uArr()
	for i := range vals {
		if _, err := vm.arrayPush(arrOff, vals[i]); err != nil {
			return arena.NullOffset, err
		}
	}
	return arrOff, nil
}

func (vm *VM) createListFromArrayLike(arrLike value.Value) ([]value.Value, error) {
	if !arrLike.IsObject() {
		return nil, vm.throwNewError("TypeError", "CreateListFromArrayLike called on non-object")
	}
	uArr := vm.pinVal(&arrLike)
	defer uArr()
	lenVal, err := vm.getProp(arrLike, "length")
	if err != nil {
		return nil, err
	}
	n := vm.toLength(lenVal)
	if n > 65536 {
		return nil, vm.throwNewError("RangeError", "Argument list too large")
	}
	out := make([]value.Value, n)
	savedPins := len(vm.pinnedVals)
	for i := range out {
		vm.pinnedVals = append(vm.pinnedVals, &out[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
	for i := uint32(0); i < n; i++ {
		v, err := vm.getElem(arrLike, value.Int32(int32(i)))
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func (vm *VM) toLength(v value.Value) uint32 {
	f := vm.toNumber(v)
	if math.IsNaN(f) || f <= 0 {
		return 0
	}
	if math.IsInf(f, 1) || f > float64(math.MaxUint32) {
		return math.MaxUint32
	}
	return uint32(math.Trunc(f))
}

// ---- 13 Proxy Trap Implementations ----

func (vm *VM) proxyGet(proxyOff uint32, keyVal, receiver value.Value) (value.Value, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return value.Undefined(), err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()
	uK := vm.pinVal(&keyVal)
	defer uK()
	uR := vm.pinVal(&receiver)
	defer uR()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "get")
	if err != nil {
		return value.Undefined(), err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "get")
	if err != nil {
		return value.Undefined(), err
	}
	if !ok {
		return vm.getPropertyWithReceiver(value.ObjectRef(targetOff), keyVal, receiver)
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	return vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		keyVal,
		receiver,
	})
}

func (vm *VM) proxySet(proxyOff uint32, keyVal, val, receiver value.Value) (bool, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return false, err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()
	uK := vm.pinVal(&keyVal)
	defer uK()
	uV := vm.pinVal(&val)
	defer uV()
	uR := vm.pinVal(&receiver)
	defer uR()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "set")
	if err != nil {
		return false, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "set")
	if err != nil {
		return false, err
	}
	if !ok {
		return vm.setPropertyWithReceiver(value.ObjectRef(targetOff), keyVal, val, receiver)
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		keyVal,
		val,
		receiver,
	})
	if err != nil {
		return false, err
	}
	return vm.isTruthy(res), nil
}

func (vm *VM) proxyHas(proxyOff uint32, keyVal value.Value) (bool, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return false, err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()
	uK := vm.pinVal(&keyVal)
	defer uK()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "has")
	if err != nil {
		return false, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "has")
	if err != nil {
		return false, err
	}
	if !ok {
		return vm.opIn(keyVal, value.ObjectRef(targetOff))
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		keyVal,
	})
	if err != nil {
		return false, err
	}
	return vm.isTruthy(res), nil
}

func (vm *VM) proxyDeleteProperty(proxyOff uint32, keyVal value.Value) (bool, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return false, err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()
	uK := vm.pinVal(&keyVal)
	defer uK()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "deleteProperty")
	if err != nil {
		return false, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "deleteProperty")
	if err != nil {
		return false, err
	}
	if !ok {
		return vm.deletePropertyBool(value.ObjectRef(targetOff), keyVal)
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		keyVal,
	})
	if err != nil {
		return false, err
	}
	return vm.isTruthy(res), nil
}

func (vm *VM) proxyApply(proxyOff uint32, thisArg value.Value, args []value.Value) (value.Value, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return value.Undefined(), err
	}
	defer leave()

	if (vm.arena.CellFlagsOf(proxyOff) & proxyFlagCallable) == 0 {
		return value.Undefined(), vm.throwNewError("TypeError", "proxy is not a function")
	}

	uP := vm.pinOff(&proxyOff)
	defer uP()
	uThis := vm.pinVal(&thisArg)
	defer uThis()
	savedPins := len(vm.pinnedVals)
	for i := range args {
		vm.pinnedVals = append(vm.pinnedVals, &args[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "apply")
	if err != nil {
		return value.Undefined(), err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "apply")
	if err != nil {
		return value.Undefined(), err
	}
	if !ok {
		return vm.callValue(value.ObjectRef(targetOff), thisArg, args)
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	argsArr, err := vm.valueSliceToArray(args)
	if err != nil {
		return value.Undefined(), err
	}
	uArr := vm.pinOff(&argsArr)
	defer uArr()
	return vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		thisArg,
		value.ObjectRef(argsArr),
	})
}

func (vm *VM) proxyConstruct(proxyOff uint32, args []value.Value, newTarget value.Value) (value.Value, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return value.Undefined(), err
	}
	defer leave()

	if (vm.arena.CellFlagsOf(proxyOff) & proxyFlagConstructor) == 0 {
		return value.Undefined(), vm.throwNewError("TypeError", "proxy is not a constructor")
	}

	uP := vm.pinOff(&proxyOff)
	defer uP()
	uNT := vm.pinVal(&newTarget)
	defer uNT()
	savedPins := len(vm.pinnedVals)
	for i := range args {
		vm.pinnedVals = append(vm.pinnedVals, &args[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "construct")
	if err != nil {
		return value.Undefined(), err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "construct")
	if err != nil {
		return value.Undefined(), err
	}
	if !ok {
		return vm.constructValue(value.ObjectRef(targetOff), newTarget, args)
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	argsArr, err := vm.valueSliceToArray(args)
	if err != nil {
		return value.Undefined(), err
	}
	uArr := vm.pinOff(&argsArr)
	defer uArr()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		value.ObjectRef(argsArr),
		newTarget,
	})
	if err != nil {
		return value.Undefined(), err
	}
	if !res.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "'construct' on proxy: trap returned non-object")
	}
	return res, nil
}

func (vm *VM) proxyOwnKeys(proxyOff uint32) ([]value.Value, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return nil, err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "ownKeys")
	if err != nil {
		return nil, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "ownKeys")
	if err != nil {
		return nil, err
	}
	if !ok {
		return vm.ownKeysList(value.ObjectRef(targetOff))
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
	})
	if err != nil {
		return nil, err
	}
	uRes := vm.pinVal(&res)
	defer uRes()
	list, err := vm.createListFromArrayLike(res)
	if err != nil {
		return nil, err
	}
	seenStr := make(map[string]struct{}, len(list))
	seenSym := make(map[uint32]struct{}, len(list))
	for _, k := range list {
		if k.IsString() {
			s := vm.arena.ReadString(k.RefOffset())
			if _, dup := seenStr[s]; dup {
				return nil, vm.throwNewError("TypeError", "'ownKeys' on proxy: trap returned duplicate entries")
			}
			seenStr[s] = struct{}{}
		} else if k.IsSymbol() {
			symID := vm.arena.SymbolID(k.RefOffset())
			if _, dup := seenSym[symID]; dup {
				return nil, vm.throwNewError("TypeError", "'ownKeys' on proxy: trap returned duplicate entries")
			}
			seenSym[symID] = struct{}{}
		} else {
			return nil, vm.throwNewError("TypeError", "CreateListFromArrayLike: element is not a String or Symbol")
		}
	}
	return list, nil
}

func (vm *VM) proxyGetOwnPropertyDescriptor(proxyOff uint32, keyVal value.Value) (value.Value, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return value.Undefined(), err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()
	uK := vm.pinVal(&keyVal)
	defer uK()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "getOwnPropertyDescriptor")
	if err != nil {
		return value.Undefined(), err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "getOwnPropertyDescriptor")
	if err != nil {
		return value.Undefined(), err
	}
	if !ok {
		return vm.getOwnPropertyDescriptorObj(value.ObjectRef(targetOff), keyVal)
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		keyVal,
	})
	if err != nil {
		return value.Undefined(), err
	}
	if !res.IsUndefined() && !res.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "'getOwnPropertyDescriptor' on proxy: trap returned neither object nor undefined")
	}
	return res, nil
}

func (vm *VM) proxyDefineProperty(proxyOff uint32, keyVal, desc value.Value) (bool, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return false, err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()
	uK := vm.pinVal(&keyVal)
	defer uK()
	uD := vm.pinVal(&desc)
	defer uD()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "defineProperty")
	if err != nil {
		return false, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "defineProperty")
	if err != nil {
		return false, err
	}
	if !ok {
		return vm.definePropertyBool(value.ObjectRef(targetOff), keyVal, desc)
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		keyVal,
		desc,
	})
	if err != nil {
		return false, err
	}
	return vm.isTruthy(res), nil
}

func (vm *VM) proxyGetPrototypeOf(proxyOff uint32) (value.Value, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return value.Undefined(), err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "getPrototypeOf")
	if err != nil {
		return value.Undefined(), err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "getPrototypeOf")
	if err != nil {
		return value.Undefined(), err
	}
	if !ok {
		return vm.getPrototypeOfVal(value.ObjectRef(targetOff))
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
	})
	if err != nil {
		return value.Undefined(), err
	}
	if !res.IsNull() && !res.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "'getPrototypeOf' on proxy: trap returned neither object nor null")
	}
	return res, nil
}

func (vm *VM) proxySetPrototypeOf(proxyOff uint32, proto value.Value) (bool, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return false, err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()
	uPr := vm.pinVal(&proto)
	defer uPr()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "setPrototypeOf")
	if err != nil {
		return false, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "setPrototypeOf")
	if err != nil {
		return false, err
	}
	if !ok {
		return vm.setPrototypeOfBool(value.ObjectRef(targetOff), proto)
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		proto,
	})
	if err != nil {
		return false, err
	}
	return vm.isTruthy(res), nil
}

func (vm *VM) proxyIsExtensible(proxyOff uint32) (bool, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return false, err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "isExtensible")
	if err != nil {
		return false, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "isExtensible")
	if err != nil {
		return false, err
	}
	if !ok {
		return vm.isExtensibleVal(value.ObjectRef(targetOff))
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
	})
	if err != nil {
		return false, err
	}
	b := vm.isTruthy(res)
	targetExt, err := vm.isExtensibleVal(value.ObjectRef(targetOff))
	if err != nil {
		return false, err
	}
	if b != targetExt {
		return false, vm.throwNewError("TypeError", "'isExtensible' on proxy: trap result does not reflect extensibility of proxy target")
	}
	return b, nil
}

func (vm *VM) proxyPreventExtensions(proxyOff uint32) (bool, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return false, err
	}
	defer leave()

	uP := vm.pinOff(&proxyOff)
	defer uP()

	targetOff, handlerOff, err := vm.proxyParts(proxyOff, "preventExtensions")
	if err != nil {
		return false, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "preventExtensions")
	if err != nil {
		return false, err
	}
	if !ok {
		return vm.preventExtensionsVal(value.ObjectRef(targetOff))
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	res, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
	})
	if err != nil {
		return false, err
	}
	b := vm.isTruthy(res)
	if b {
		targetExt, err := vm.isExtensibleVal(value.ObjectRef(targetOff))
		if err != nil {
			return false, err
		}
		if targetExt {
			return false, vm.throwNewError("TypeError", "'preventExtensions' on proxy: trap returned truish but the proxy target is extensible")
		}
	}
	return b, nil
}

// ---- Unified MOP Helpers (used by Reflect, Object, and Proxy fallthrough) ----

func (vm *VM) getPropertyWithReceiver(obj, key, receiver value.Value) (value.Value, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	uKey := vm.pinVal(&key)
	defer uKey()
	uRec := vm.pinVal(&receiver)
	defer uRec()

	keyAtom, err := vm.propKeyAtom(key)
	if err != nil {
		return value.Undefined(), err
	}
	uKa := vm.pinOff(&keyAtom)
	defer uKa()
	return vm.getPropertyAtomWithReceiver(obj, keyAtom, receiver)
}

func (vm *VM) setPropertyWithReceiver(obj, key, val, receiver value.Value) (bool, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	uKey := vm.pinVal(&key)
	defer uKey()
	uVal := vm.pinVal(&val)
	defer uVal()
	uRec := vm.pinVal(&receiver)
	defer uRec()

	if !obj.IsObject() {
		return false, nil
	}
	keyAtom, err := vm.propKeyAtom(key)
	if err != nil {
		return false, err
	}
	uKa := vm.pinOff(&keyAtom)
	defer uKa()

	if vm.arena.CellKindOf(obj.RefOffset()) == arena.KindProxy {
		return vm.proxySet(obj.RefOffset(), vm.keyAtomToValue(keyAtom), val, receiver)
	}
	return vm.setPropertyAtomBool(obj, keyAtom, val, receiver)
}

func (vm *VM) deletePropertyBool(obj, key value.Value) (bool, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	uKey := vm.pinVal(&key)
	defer uKey()

	keyAtom, err := vm.propKeyAtom(key)
	if err != nil {
		return false, err
	}
	uKa := vm.pinOff(&keyAtom)
	defer uKa()

	if !obj.IsObject() {
		return true, nil
	}
	off := obj.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindProxy {
		return vm.proxyDeleteProperty(off, vm.keyAtomToValue(keyAtom))
	}
	if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
		return false, nil
	}
	if vm.isInternalKeyAtom(keyAtom) {
		return true, nil
	}
	switch vm.arena.CellKindOf(off) {
	case arena.KindObject, arena.KindClosure:
		if (vm.arena.CellKindOf(off) == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) && (keyAtom == vm.atoms.length || keyAtom == vm.atoms.name) {
			uK := vm.pinOff(&keyAtom)
			var err error
			off, err = vm.ensureClosureMeta(off)
			uK()
			if err != nil {
				return false, err
			}
		}
		if _, fl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
			if (fl & arena.PropFlagConfigurable) == 0 {
				return false, nil
			}
			vm.arena.ObjectDelete(off, keyAtom)
		}
		return true, nil
	case arena.KindArray:
		if keyAtom == vm.atoms.length {
			return false, nil
		}
		if vm.arena.ArrayPropTable(off) != arena.NullOffset {
			if _, fl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
				if (fl & arena.PropFlagConfigurable) == 0 {
					return false, nil
				}
				vm.arena.ObjectDelete(off, keyAtom)
			}
		}
		if vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if idx, ok := parseArrayIndex(vm.arena.ReadString(keyAtom)); ok && idx < vm.arena.ArrayLen(off) {
				vm.arena.ArrayClearDenseElem(off, idx)
			}
		}
		return true, nil
	}
	return true, nil
}

func (vm *VM) ownKeysList(obj value.Value) ([]value.Value, error) {
	uO := vm.pinVal(&obj)
	defer uO()
	if !obj.IsObject() {
		return nil, nil
	}
	off := obj.RefOffset()
	switch vm.arena.CellKindOf(off) {
	case arena.KindProxy:
		return vm.proxyOwnKeys(off)
	case arena.KindArray:
		names := vm.arrayOwnStringKeys(off, false, true)
		var symKeys []uint32
		if vm.arena.ArrayPropTable(off) != arena.NullOffset {
			symKeys = vm.arena.ObjectSymbolKeys(off)
		}
		out := make([]value.Value, 0, len(names)+len(symKeys))
		savedPins := len(vm.pinnedVals)
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		for _, ks := range names {
			sOff, err := vm.internString(ks)
			if err != nil {
				return nil, err
			}
			out = append(out, value.StringRef(sOff))
			vm.pinnedVals = append(vm.pinnedVals, &out[len(out)-1])
		}
		for _, sk := range symKeys {
			if (vm.arena.CellFlagsOf(sk) & arena.SymFlagPrivate) == 0 {
				out = append(out, value.SymbolRef(sk))
				vm.pinnedVals = append(vm.pinnedVals, &out[len(out)-1])
			}
		}
		return out, nil
	case arena.KindObject, arena.KindClosure:
		if vm.arena.CellKindOf(off) == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
			var err error
			off, err = vm.ensureClosureMeta(off)
			if err != nil {
				return nil, err
			}
		}
		names := vm.objectStringKeys(off, false)
		symKeys := vm.arena.ObjectSymbolKeys(off)
		out := make([]value.Value, 0, len(names)+len(symKeys))
		savedPins := len(vm.pinnedVals)
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		for _, ks := range names {
			sOff, err := vm.internString(ks)
			if err != nil {
				return nil, err
			}
			out = append(out, value.StringRef(sOff))
			vm.pinnedVals = append(vm.pinnedVals, &out[len(out)-1])
		}
		for _, sk := range symKeys {
			if (vm.arena.CellFlagsOf(sk) & arena.SymFlagPrivate) == 0 {
				out = append(out, value.SymbolRef(sk))
				vm.pinnedVals = append(vm.pinnedVals, &out[len(out)-1])
			}
		}
		return out, nil
	}
	return nil, nil
}

func (vm *VM) definePropertyBool(obj, key, desc value.Value) (bool, error) {
	if !obj.IsObject() {
		return false, vm.throwNewError("TypeError", "defineProperty called on non-object")
	}
	if !desc.IsObject() {
		return false, vm.throwNewError("TypeError", "Property description must be an object")
	}
	if vm.arena.CellKindOf(obj.RefOffset()) == arena.KindProxy {
		uO := vm.pinVal(&obj)
		defer uO()
		uK := vm.pinVal(&key)
		defer uK()
		uD := vm.pinVal(&desc)
		defer uD()
		keyAtom, err := vm.propKeyAtom(key)
		if err != nil {
			return false, err
		}
		return vm.proxyDefineProperty(obj.RefOffset(), vm.keyAtomToValue(keyAtom), desc)
	}
	return vm.definePropertyFromDescCore(obj, key, desc, false)
}

func (vm *VM) getPrototypeOfVal(v value.Value) (value.Value, error) {
	if v.IsString() {
		return value.ObjectRef(vm.arena.GetRoot(arena.RootStringProto)), nil
	}
	if v.IsNumber() {
		return value.ObjectRef(vm.getWellKnown(wkNumberProto)), nil
	}
	if v.IsBool() {
		return value.ObjectRef(vm.getWellKnown(wkBooleanProto)), nil
	}
	if v.IsSymbol() {
		return value.ObjectRef(vm.getWellKnown(wkSymbolProto)), nil
	}
	if v.IsBigInt() {
		return value.ObjectRef(vm.getWellKnown(wkBigIntProto)), nil
	}
	if v.IsObject() {
		off := v.RefOffset()
		if vm.arena.CellKindOf(off) == arena.KindProxy {
			return vm.proxyGetPrototypeOf(off)
		}
		p := vm.protoOf(off)
		if p == arena.NullOffset {
			return value.Null(), nil
		}
		return value.ObjectRef(p), nil
	}
	return value.Null(), nil
}

func (vm *VM) setPrototypeOfBool(obj, proto value.Value) (bool, error) {
	if !proto.IsNull() && !proto.IsObject() {
		return false, vm.throwNewError("TypeError", "Object prototype may only be an Object or null")
	}
	if !obj.IsObject() {
		return false, nil
	}
	off := obj.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindProxy {
		return vm.proxySetPrototypeOf(off, proto)
	}
	var newProto uint32 = arena.NullOffset
	if proto.IsObject() {
		newProto = proto.RefOffset()
	}
	curProto := vm.protoOf(off)
	if curProto == newProto {
		return true, nil
	}
	ext, err := vm.isExtensibleVal(obj)
	if err != nil {
		return false, err
	}
	if !ext {
		return false, nil
	}
	if newProto != arena.NullOffset {
		// Cycle check.
		for cur := newProto; cur != arena.NullOffset; {
			if cur == off {
				return false, nil
			}
			if vm.arena.CellKindOf(cur) == arena.KindProxy {
				break
			}
			cur = vm.protoOf(cur)
		}
	}
	switch vm.arena.CellKindOf(off) {
	case arena.KindObject:
		vm.arena.SetObjectProto(off, newProto)
	case arena.KindArray:
		vm.arena.SetArrayProto(off, newProto)
	case arena.KindClosure:
		vm.arena.SetClosureProto(off, newProto)
	}
	return true, nil
}

func (vm *VM) isExtensibleVal(obj value.Value) (bool, error) {
	if !obj.IsObject() {
		return false, nil
	}
	off := obj.RefOffset()
	ck := vm.arena.CellKindOf(off)
	if ck == arena.KindProxy {
		return vm.proxyIsExtensible(off)
	}
	if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
		return false, nil
	}
	if ck == arena.KindArray {
		return (vm.arena.CellFlagsOf(off) & arrFlagNonExtensible) == 0, nil
	}
	uO := vm.pinOff(&off)
	defer uO()
	slotAtom, err := vm.internString(slotNonExtensible)
	if err != nil {
		return false, err
	}
	_, nonExt := vm.arena.ObjectGet(off, slotAtom)
	return !nonExt, nil
}

func (vm *VM) preventExtensionsVal(obj value.Value) (bool, error) {
	if !obj.IsObject() {
		return true, nil
	}
	off := obj.RefOffset()
	ck := vm.arena.CellKindOf(off)
	if ck == arena.KindProxy {
		return vm.proxyPreventExtensions(off)
	}
	if ck == arena.KindArray {
		vm.arena.SetCellFlags(off, vm.arena.CellFlagsOf(off)|arrFlagNonExtensible)
		return true, nil
	}
	uO := vm.pinOff(&off)
	defer uO()
	if ck == arena.KindClosure || (ck == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) {
		var err error
		off, err = vm.ensureClosureMeta(off)
		if err != nil {
			return false, err
		}
	}
	if err := vm.objectSetName(off, slotNonExtensible, value.Bool(true)); err != nil {
		return false, err
	}
	return true, nil
}

// ---- Stdlib Initialization: Proxy & Reflect ----

func (vm *VM) initProxyReflectStdlib() error {
	// Proxy constructor
	proxyCtor, err := vm.registerNativeCtor("Proxy", 2, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor Proxy requires 'new'")
		}
		if len(args) < 2 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot create proxy with a non-object as target or handler")
		}
		pOff, err := vm.createProxy(args[0], args[1])
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(pOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkProxyCtor, proxyCtor)
	uProxyCtor := vm.pinOff(&proxyCtor)
	defer uProxyCtor()

	if err := vm.setMethodLen(proxyCtor, "revocable", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) < 2 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot create proxy with a non-object as target or handler")
		}
		pOff, err := vm.createProxy(args[0], args[1])
		if err != nil {
			return value.Undefined(), err
		}
		uP := vm.pinOff(&pOff)
		defer uP()

		revokeFnOff, err := vm.newNativeObject("revoke", vm.revokeProxyNativeID)
		if err != nil {
			return value.Undefined(), err
		}
		uRev := vm.pinOff(&revokeFnOff)
		defer uRev()
		if err := vm.objectSetName(revokeFnOff, slotRevokeProxy, value.ObjectRef(pOff)); err != nil {
			return value.Undefined(), err
		}

		resOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinOff(&resOff)
		defer uRes()
		if err := vm.objectSetName(resOff, "proxy", value.ObjectRef(pOff)); err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectSetName(resOff, "revoke", value.ObjectRef(revokeFnOff)); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.defineGlobal("Proxy", value.ObjectRef(proxyCtor)); err != nil {
		return err
	}

	// Reflect object (non-constructible, frozen in initStdlib)
	reflectObj, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.setWellKnown(wkReflectObj, reflectObj)
	uRef := vm.pinOff(&reflectObj)
	defer uRef()

	symTag := vm.getWellKnown(wkSymToStringTag)
	if symTag != arena.NullOffset {
		tagOff, err := vm.allocString("Reflect")
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(reflectObj, symTag, value.StringRef(tagOff), arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	requireObj := func(vm *VM, args []value.Value, method string) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Reflect."+method+" called on non-object")
		}
		return args[0], nil
	}

	if err := vm.setMethodLen(reflectObj, "get", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "get")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 1 {
			key = args[1]
		}
		receiver := target
		if len(args) > 2 {
			receiver = args[2]
		}
		return vm.getPropertyWithReceiver(target, key, receiver)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "set", 3, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "set")
		if err != nil {
			return value.Undefined(), err
		}
		var key, val value.Value = value.Undefined(), value.Undefined()
		if len(args) > 1 {
			key = args[1]
		}
		if len(args) > 2 {
			val = args[2]
		}
		receiver := target
		if len(args) > 3 {
			receiver = args[3]
		}
		ok, err := vm.setPropertyWithReceiver(target, key, val, receiver)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "has", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "has")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 1 {
			key = args[1]
		}
		ok, err := vm.opIn(key, target)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "deleteProperty", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "deleteProperty")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 1 {
			key = args[1]
		}
		ok, err := vm.deletePropertyBool(target, key)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "apply", 3, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Reflect.apply: target is not a function")
		}
		target := args[0]
		var thisArg value.Value = value.Undefined()
		if len(args) > 1 {
			thisArg = args[1]
		}
		var argsList value.Value = value.Undefined()
		if len(args) > 2 {
			argsList = args[2]
		}
		uT := vm.pinVal(&target)
		defer uT()
		uThis := vm.pinVal(&thisArg)
		defer uThis()
		uAL := vm.pinVal(&argsList)
		defer uAL()
		argSlice, err := vm.createListFromArrayLike(argsList)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.callValue(target, thisArg, argSlice)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "construct", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !vm.isConstructor(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Reflect.construct: target is not a constructor")
		}
		target := args[0]
		var argsList value.Value = value.Undefined()
		if len(args) > 1 {
			argsList = args[1]
		}
		newTarget := target
		if len(args) > 2 {
			if !vm.isConstructor(args[2]) {
				return value.Undefined(), vm.throwNewError("TypeError", "Reflect.construct: newTarget is not a constructor")
			}
			newTarget = args[2]
		}
		uT := vm.pinVal(&target)
		defer uT()
		uNT := vm.pinVal(&newTarget)
		defer uNT()
		uAL := vm.pinVal(&argsList)
		defer uAL()
		argSlice, err := vm.createListFromArrayLike(argsList)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.constructValue(target, newTarget, argSlice)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "ownKeys", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "ownKeys")
		if err != nil {
			return value.Undefined(), err
		}
		keys, err := vm.ownKeysList(target)
		if err != nil {
			return value.Undefined(), err
		}
		arrOff, err := vm.valueSliceToArray(keys)
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(arrOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "getOwnPropertyDescriptor", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "getOwnPropertyDescriptor")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 1 {
			key = args[1]
		}
		return vm.getOwnPropertyDescriptorObj(target, key)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "defineProperty", 3, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "defineProperty")
		if err != nil {
			return value.Undefined(), err
		}
		var key, desc value.Value = value.Undefined(), value.Undefined()
		if len(args) > 1 {
			key = args[1]
		}
		if len(args) > 2 {
			desc = args[2]
		}
		ok, err := vm.definePropertyBool(target, key, desc)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "getPrototypeOf", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "getPrototypeOf")
		if err != nil {
			return value.Undefined(), err
		}
		return vm.getPrototypeOfVal(target)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "setPrototypeOf", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "setPrototypeOf")
		if err != nil {
			return value.Undefined(), err
		}
		var proto value.Value = value.Undefined()
		if len(args) > 1 {
			proto = args[1]
		}
		ok, err := vm.setPrototypeOfBool(target, proto)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "isExtensible", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "isExtensible")
		if err != nil {
			return value.Undefined(), err
		}
		ok, err := vm.isExtensibleVal(target)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(reflectObj, "preventExtensions", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		target, err := requireObj(vm, args, "preventExtensions")
		if err != nil {
			return value.Undefined(), err
		}
		ok, err := vm.preventExtensionsVal(target)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}

	return vm.defineGlobal("Reflect", value.ObjectRef(reflectObj))
}
