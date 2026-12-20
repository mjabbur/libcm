package vm

import (
	"errors"
	"fmt"
	"math"
	"strconv"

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
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocProxy(targetOff, handlerOff)
	}
	return off, err
}

func (vm *VM) isProxy(v value.Value) bool {
	return v.IsObject() && vm.arena.CellKindOf(v.RefOffset()) == arena.KindProxy
}

func (vm *VM) isConstructor(v value.Value) bool {
	const maxBoundInspectHops = 65536
	for hops := 0; hops <= maxBoundInspectHops; hops++ {
		if !v.IsObject() {
			return false
		}
		off := v.RefOffset()
		switch vm.arena.CellKindOf(off) {
		case arena.KindClosure:
			tmplOff, _, _ := vm.arena.ClosureHandles(off)
			proto := vm.protoByID(uint32(vm.arena.CellFlagsOf(tmplOff)))
			return !proto.IsArrow && !proto.IsAsync && !proto.IsGenerator && !proto.IsMethod
		case arena.KindObject:
			if (vm.arena.CellFlagsOf(off) & objFlagNativeFn) == 0 {
				return false
			}
			if target, hasBound := vm.arena.ObjectGet(off, vm.atoms.slotBoundTarget); hasBound {
				v = target
				continue
			}
			nidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotNativeID)
			if !ok || !nidVal.IsInt32() {
				return false
			}
			nid := int(nidVal.AsInt32())
			entry, ok := vm.nativeAt(nid)
			return ok && entry.isCtor
		case arena.KindProxy:
			return (vm.arena.CellFlagsOf(off) & proxyFlagConstructor) != 0
		default:
			return false
		}
	}
	return false
}

func (vm *VM) beginProxyOp() error {
	if err := vm.chargeFuel(1); err != nil {
		return err
	}
	if vm.nestingDepth >= int(vm.cfg.MaxCallDepth) {
		return vm.throwNewError("RangeError", "Maximum call stack size exceeded")
	}
	vm.nestingDepth++
	return nil
}

func (vm *VM) enterProxyOp() (func(), error) {
	if err := vm.beginProxyOp(); err != nil {
		return nil, err
	}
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
	trapRes, err := vm.callValue(trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		keyVal,
		receiver,
	})
	if err != nil {
		return value.Undefined(), err
	}
	uTR := vm.pinVal(&trapRes)
	defer uTR()
	targetDesc, err := vm.getOwnPropertyDescriptorObj(value.ObjectRef(targetOff), keyVal)
	if err != nil {
		return value.Undefined(), err
	}
	if targetDesc.IsObject() {
		uTD := vm.pinVal(&targetDesc)
		defer uTD()
		tFields, err := vm.readPropDescFields(targetDesc)
		if err != nil {
			return value.Undefined(), err
		}
		if !tFields.conf {
			if tFields.isData() && !tFields.writ {
				if !vm.sameValue(trapRes, tFields.val) {
					return value.Undefined(), vm.throwNewError("TypeError", "'get' on proxy: property is a read-only and non-configurable data property on the proxy target but the proxy did not return its actual value")
				}
			} else if tFields.isAccessor() && tFields.get.IsUndefined() {
				if !trapRes.IsUndefined() {
					return value.Undefined(), vm.throwNewError("TypeError", "'get' on proxy: property is a non-configurable accessor property with undefined getter on the proxy target")
				}
			}
		}
	}
	return trapRes, nil
}

// setProxyPropertyAtom keeps the key live through the trap for the strict
// assignment error path. The trap can run arbitrary code and compact the arena.
func (vm *VM) setProxyPropertyAtom(off, keyAtom uint32, val, receiver value.Value) error {
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, keyAtom)
	ok, err := vm.proxySet(off, vm.keyAtomToValue(keyAtom), val, receiver)
	keyAtom = vm.pinOffs[po]
	vm.pinOffs = vm.pinOffs[:po]
	if err != nil {
		return err
	}
	if !ok {
		return vm.throwNewError("TypeError", fmt.Sprintf("'set' on proxy: trap returned falsish for property '%s'", vm.keyAtomLabel(keyAtom)))
	}
	return nil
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
		if vm.arena.CellKindOf(targetOff) == arena.KindProxy {
			return vm.proxySet(targetOff, keyVal, val, receiver)
		}
		if receiver.IsObject() && receiver.RefOffset() != targetOff {
			return vm.ordinarySetWithReceiver(targetOff, keyVal, val, receiver)
		}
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
	if !vm.isTruthy(res) {
		return false, nil
	}
	// ES262 §10.5.9 [[Set]] step 11 invariants.
	targetDesc, err := vm.getOwnPropertyDescriptorObj(value.ObjectRef(targetOff), keyVal)
	if err != nil {
		return false, err
	}
	if !targetDesc.IsUndefined() {
		uTD := vm.pinVal(&targetDesc)
		defer uTD()
		if hasAtomProp(vm, targetDesc.RefOffset(), "set") || hasAtomProp(vm, targetDesc.RefOffset(), "get") {
			confV, err := vm.getProp(targetDesc, "configurable")
			if err != nil {
				return false, err
			}
			if !vm.isTruthy(confV) {
				setV, err := vm.getProp(targetDesc, "set")
				if err != nil {
					return false, err
				}
				if setV.IsUndefined() {
					return false, vm.throwNewError("TypeError", "'set' on proxy: trap returned truish for non-configurable accessor without setter")
				}
			}
		} else {
			confV, err := vm.getProp(targetDesc, "configurable")
			if err != nil {
				return false, err
			}
			writV, err := vm.getProp(targetDesc, "writable")
			if err != nil {
				return false, err
			}
			if !vm.isTruthy(confV) && !vm.isTruthy(writV) {
				tVal, err := vm.getProp(targetDesc, "value")
				if err != nil {
					return false, err
				}
				if !vm.sameValue(tVal, val) {
					return false, vm.throwNewError("TypeError", "'set' on proxy: trap returned truish for property which exists in the proxy target as a non-configurable and non-writable data property with a different value")
				}
			}
		}
	}
	return true, nil
}

func (vm *VM) ordinaryCommitToReceiver(keyVal, val, receiver value.Value) (bool, error) {
	if !receiver.IsObject() {
		return false, nil
	}
	uK := vm.pinVal(&keyVal)
	defer uK()
	uV := vm.pinVal(&val)
	defer uV()
	uR := vm.pinVal(&receiver)
	defer uR()

	existingDesc, err := vm.getOwnPropertyDescriptorObj(receiver, keyVal)
	if err != nil {
		return false, err
	}
	if !existingDesc.IsUndefined() {
		uEx := vm.pinVal(&existingDesc)
		defer uEx()
		exGet, err := vm.getProp(existingDesc, "get")
		if err != nil {
			return false, err
		}
		uExGet := vm.pinVal(&exGet)
		defer uExGet()
		exSet, err := vm.getProp(existingDesc, "set")
		if err != nil {
			return false, err
		}
		if !exGet.IsUndefined() || !exSet.IsUndefined() || hasAtomProp(vm, existingDesc.RefOffset(), "set") || hasAtomProp(vm, existingDesc.RefOffset(), "get") {
			return false, nil
		}
		exWrit, err := vm.getProp(existingDesc, "writable")
		if err != nil {
			return false, err
		}
		if !vm.isTruthy(exWrit) {
			return false, nil
		}
		valDescOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return false, err
		}
		uVD := vm.pinOff(&valDescOff)
		defer uVD()
		if err := vm.objectSetName(valDescOff, "value", val); err != nil {
			return false, err
		}
		return vm.definePropertyFromDescCore(receiver, keyVal, value.ObjectRef(valDescOff), false)
	}
	descObj, err := vm.buildDataDescriptorObj(val, true, true, true)
	if err != nil {
		return false, err
	}
	return vm.definePropertyFromDescCore(receiver, keyVal, descObj, false)
}

func (vm *VM) ordinarySetWithReceiver(targetOff uint32, keyVal, val, receiver value.Value) (bool, error) {
	uT := vm.pinOff(&targetOff)
	defer uT()
	uK := vm.pinVal(&keyVal)
	defer uK()
	uV := vm.pinVal(&val)
	defer uV()
	uR := vm.pinVal(&receiver)
	defer uR()

	// ES262 §10.4.5.5 TypedArray [[Set]](P, V, Receiver)
	if vm.arena.CellKindOf(targetOff) == arena.KindObject && (vm.arena.CellFlagsOf(targetOff)&objFlagTypedArray) != 0 && keyVal.IsString() {
		if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyVal.RefOffset())); isCanon {
			if vm.isTypedArrayImmutable(targetOff) {
				return false, nil
			}
			if receiver.IsObject() && receiver.RefOffset() == targetOff {
				if !isUint32 {
					kind, _, _, _ := vm.typedArrayRawInfo(targetOff)
					if isBigIntTypedArray(kind) {
						if _, err := vm.toBigIntVal(val); err != nil {
							return false, err
						}
					} else {
						if _, err := vm.toNumberVal(val); err != nil {
							return false, err
						}
					}
					return true, nil
				}
				if err := vm.typedArraySetElem(targetOff, idx, val); err != nil {
					return false, err
				}
				return true, nil
			}
			if !isUint32 {
				return true, nil
			}
			_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(targetOff)
			if oob || idx >= elemLen {
				return true, nil
			}
			return vm.ordinaryCommitToReceiver(keyVal, val, receiver)
		}
	}

	ownDesc, err := vm.getOwnPropertyDescriptorObj(value.ObjectRef(targetOff), keyVal)
	if err != nil {
		return false, err
	}
	if ownDesc.IsUndefined() {
		parent, err := vm.getPrototypeOfVal(value.ObjectRef(targetOff))
		if err != nil {
			return false, err
		}
		if parent.IsObject() {
			pOff := parent.RefOffset()
			if vm.arena.CellKindOf(pOff) == arena.KindProxy {
				return vm.proxySet(pOff, keyVal, val, receiver)
			}
			return vm.ordinarySetWithReceiver(pOff, keyVal, val, receiver)
		}
		return vm.ordinaryCommitToReceiver(keyVal, val, receiver)
	}

	uOwn := vm.pinVal(&ownDesc)
	defer uOwn()
	getFn, err := vm.getProp(ownDesc, "get")
	if err != nil {
		return false, err
	}
	uGet := vm.pinVal(&getFn)
	defer uGet()
	setFn, err := vm.getProp(ownDesc, "set")
	if err != nil {
		return false, err
	}
	if !getFn.IsUndefined() || !setFn.IsUndefined() || hasAtomProp(vm, ownDesc.RefOffset(), "set") || hasAtomProp(vm, ownDesc.RefOffset(), "get") {
		if !vm.isCallable(setFn) {
			return false, nil
		}
		_, err := vm.callValue(setFn, receiver, []value.Value{val})
		return err == nil, err
	}

	writVal, err := vm.getProp(ownDesc, "writable")
	if err != nil {
		return false, err
	}
	if !vm.isTruthy(writVal) || !receiver.IsObject() {
		return false, nil
	}
	existingDesc, err := vm.getOwnPropertyDescriptorObj(receiver, keyVal)
	if err != nil {
		return false, err
	}
	if !existingDesc.IsUndefined() {
		uEx := vm.pinVal(&existingDesc)
		defer uEx()
		exGet, err := vm.getProp(existingDesc, "get")
		if err != nil {
			return false, err
		}
		uExGet := vm.pinVal(&exGet)
		defer uExGet()
		exSet, err := vm.getProp(existingDesc, "set")
		if err != nil {
			return false, err
		}
		if !exGet.IsUndefined() || !exSet.IsUndefined() || hasAtomProp(vm, existingDesc.RefOffset(), "set") || hasAtomProp(vm, existingDesc.RefOffset(), "get") {
			return false, nil
		}
		exWrit, err := vm.getProp(existingDesc, "writable")
		if err != nil {
			return false, err
		}
		if !vm.isTruthy(exWrit) {
			return false, nil
		}
		valDescOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return false, err
		}
		uVD := vm.pinOff(&valDescOff)
		defer uVD()
		if err := vm.objectSetName(valDescOff, "value", val); err != nil {
			return false, err
		}
		return vm.definePropertyFromDescCore(receiver, keyVal, value.ObjectRef(valDescOff), false)
	}
	descObj, err := vm.buildDataDescriptorObj(val, true, true, true)
	if err != nil {
		return false, err
	}
	return vm.definePropertyFromDescCore(receiver, keyVal, descObj, false)
}

func hasAtomProp(vm *VM, objOff uint32, name string) bool {
	a, ok := vm.findKeyAtom(name)
	return ok && vm.arena.ObjectHas(objOff, a)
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
	if vm.isTruthy(res) {
		return true, nil
	}
	targetDesc, err := vm.getOwnPropertyDescriptorObj(value.ObjectRef(targetOff), keyVal)
	if err != nil {
		return false, err
	}
	if targetDesc.IsUndefined() {
		return false, nil
	}
	uTD := vm.pinVal(&targetDesc)
	confVal, err := vm.getProp(targetDesc, "configurable")
	uTD()
	if err != nil {
		return false, err
	}
	if !vm.isTruthy(confVal) {
		return false, vm.throwNewError("TypeError", "'has' on proxy: trap returned falsish for property which exists non-configurable in the proxy target")
	}
	extensibleTarget, err := vm.isExtensibleVal(value.ObjectRef(targetOff))
	if err != nil {
		return false, err
	}
	if !extensibleTarget {
		return false, vm.throwNewError("TypeError", "'has' on proxy: trap returned falsish for property but the proxy target is not extensible")
	}
	return false, nil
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
	if !vm.isTruthy(res) {
		return false, nil
	}
	targetDesc, err := vm.getOwnPropertyDescriptorObj(value.ObjectRef(targetOff), keyVal)
	if err != nil {
		return false, err
	}
	if targetDesc.IsUndefined() {
		return true, nil
	}
	uTD := vm.pinVal(&targetDesc)
	confVal, err := vm.getProp(targetDesc, "configurable")
	uTD()
	if err != nil {
		return false, err
	}
	if !vm.isTruthy(confVal) {
		return false, vm.throwNewError("TypeError", "'deleteProperty' on proxy: trap returned truish for property which is non-configurable in the proxy target")
	}
	extensibleTarget, err := vm.isExtensibleVal(value.ObjectRef(targetOff))
	if err != nil {
		return false, err
	}
	if !extensibleTarget {
		return false, vm.throwNewError("TypeError", "'deleteProperty' on proxy: trap returned truish for deleting property on non-extensible target")
	}
	return true, nil
}

func (vm *VM) proxyApply(proxyOff uint32, thisArg value.Value, args []value.Value) (value.Value, error) {
	leave, err := vm.enterProxyOp()
	if err != nil {
		return value.Undefined(), err
	}
	defer leave()

	callee, recv, callArgs, err := vm.resolveProxyApply(proxyOff, thisArg, args)
	if err != nil {
		return value.Undefined(), err
	}
	return vm.callValue(callee, recv, callArgs)
}

// resolveProxyApply performs the potentially allocating trap lookup and argument
// preparation, but leaves invocation to the caller so tail dispatch can enter a
// JS trap (or the forwarded target) without another activation.
func (vm *VM) resolveProxyApply(proxyOff uint32, thisArg value.Value, args []value.Value) (value.Value, value.Value, []value.Value, error) {
	if (vm.arena.CellFlagsOf(proxyOff) & proxyFlagCallable) == 0 {
		return value.Undefined(), value.Undefined(), nil, vm.throwNewError("TypeError", "proxy is not a function")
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
		return value.Undefined(), value.Undefined(), nil, err
	}
	uT := vm.pinOff(&targetOff)
	defer uT()
	uH := vm.pinOff(&handlerOff)
	defer uH()

	trap, ok, err := vm.proxyGetTrap(handlerOff, "apply")
	if err != nil {
		return value.Undefined(), value.Undefined(), nil, err
	}
	if !ok {
		return value.ObjectRef(targetOff), thisArg, args, nil
	}
	uTrap := vm.pinVal(&trap)
	defer uTrap()
	argsArr, err := vm.valueSliceToArray(args)
	if err != nil {
		return value.Undefined(), value.Undefined(), nil, err
	}
	return trap, value.ObjectRef(handlerOff), []value.Value{
		value.ObjectRef(targetOff),
		thisArg,
		value.ObjectRef(argsArr),
	}, nil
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
	savedListPins := len(vm.pinnedVals)
	for i := range list {
		vm.pinnedVals = append(vm.pinnedVals, &list[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedListPins] }()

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

	extensibleTarget, err := vm.isExtensibleVal(value.ObjectRef(targetOff))
	if err != nil {
		return nil, err
	}
	targetKeys, err := vm.ownKeysList(value.ObjectRef(targetOff))
	if err != nil {
		return nil, err
	}
	savedTargetPins := len(vm.pinnedVals)
	for i := range targetKeys {
		vm.pinnedVals = append(vm.pinnedVals, &targetKeys[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedTargetPins] }()

	var targetConfigurable, targetNonconfigurable []int
	for i := range targetKeys {
		tk := targetKeys[i]
		desc, err := vm.getOwnPropertyDescriptorObj(value.ObjectRef(targetOff), tk)
		if err != nil {
			return nil, err
		}
		if desc.IsObject() {
			uD := vm.pinVal(&desc)
			confVal, err := vm.getProp(desc, "configurable")
			uD()
			if err != nil {
				return nil, err
			}
			if !vm.isTruthy(confVal) {
				targetNonconfigurable = append(targetNonconfigurable, i)
				continue
			}
		}
		targetConfigurable = append(targetConfigurable, i)
	}
	if extensibleTarget && len(targetNonconfigurable) == 0 {
		return list, nil
	}
	remainingStr := make(map[string]struct{}, len(seenStr))
	for k := range seenStr {
		remainingStr[k] = struct{}{}
	}
	remainingSym := make(map[uint32]struct{}, len(seenSym))
	for k := range seenSym {
		remainingSym[k] = struct{}{}
	}
	consumeKey := func(k value.Value) bool {
		if k.IsString() {
			s := vm.arena.ReadString(k.RefOffset())
			if _, ok := remainingStr[s]; ok {
				delete(remainingStr, s)
				return true
			}
			return false
		}
		if k.IsSymbol() {
			symID := vm.arena.SymbolID(k.RefOffset())
			if _, ok := remainingSym[symID]; ok {
				delete(remainingSym, symID)
				return true
			}
			return false
		}
		return false
	}
	for _, idx := range targetNonconfigurable {
		if !consumeKey(targetKeys[idx]) {
			return nil, vm.throwNewError("TypeError", "'ownKeys' on proxy: trap result did not include non-configurable key")
		}
	}
	if extensibleTarget {
		return list, nil
	}
	for _, idx := range targetConfigurable {
		if !consumeKey(targetKeys[idx]) {
			return nil, vm.throwNewError("TypeError", "'ownKeys' on proxy: trap result did not include key of non-extensible target")
		}
	}
	if len(remainingStr) > 0 || len(remainingSym) > 0 {
		return nil, vm.throwNewError("TypeError", "'ownKeys' on proxy: trap returned extra keys for non-extensible target")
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
	uRes := vm.pinVal(&res)
	defer uRes()

	targetVal := value.ObjectRef(targetOff)
	targetDesc, err := vm.getOwnPropertyDescriptorObj(targetVal, keyVal)
	if err != nil {
		return value.Undefined(), err
	}
	uTD := vm.pinVal(&targetDesc)
	defer uTD()

	if res.IsUndefined() {
		if targetDesc.IsUndefined() {
			return value.Undefined(), nil
		}
		tFields, err := vm.readPropDescFields(targetDesc)
		if err != nil {
			return value.Undefined(), err
		}
		if !tFields.conf {
			return value.Undefined(), vm.throwNewError("TypeError", "'getOwnPropertyDescriptor' on proxy: trap returned undefined for non-configurable property")
		}
		extensibleTarget, err := vm.isExtensibleVal(targetVal)
		if err != nil {
			return value.Undefined(), err
		}
		if !extensibleTarget {
			return value.Undefined(), vm.throwNewError("TypeError", "'getOwnPropertyDescriptor' on proxy: trap returned undefined for property on non-extensible target")
		}
		return value.Undefined(), nil
	}

	extensibleTarget, err := vm.isExtensibleVal(targetVal)
	if err != nil {
		return value.Undefined(), err
	}
	rFields, err := vm.readPropDescFields(res)
	if err != nil {
		return value.Undefined(), err
	}
	uRF := vm.pinPropDesc(&rFields)
	defer uRF()

	if rFields.hasGet && !rFields.get.IsUndefined() && !vm.isCallable(rFields.get) {
		return value.Undefined(), vm.throwNewError("TypeError", "Getter must be a function")
	}
	if rFields.hasSet && !rFields.set.IsUndefined() && !vm.isCallable(rFields.set) {
		return value.Undefined(), vm.throwNewError("TypeError", "Setter must be a function")
	}
	if rFields.isAccessor() && rFields.isData() {
		return value.Undefined(), vm.throwNewError("TypeError", "Invalid property descriptor. Cannot both specify accessors and a value or writable attribute")
	}
	// CompletePropertyDescriptor
	if rFields.isGeneric() || rFields.isData() {
		if !rFields.hasVal {
			rFields.hasVal = true
			rFields.val = value.Undefined()
		}
		if !rFields.hasWrit {
			rFields.hasWrit = true
			rFields.writ = false
		}
	} else {
		if !rFields.hasGet {
			rFields.hasGet = true
			rFields.get = value.Undefined()
		}
		if !rFields.hasSet {
			rFields.hasSet = true
			rFields.set = value.Undefined()
		}
	}
	if !rFields.hasEnum {
		rFields.hasEnum = true
		rFields.enum = false
	}
	if !rFields.hasConf {
		rFields.hasConf = true
		rFields.conf = false
	}

	var tPtr *propDescFields
	if targetDesc.IsObject() {
		tf, err := vm.readPropDescFields(targetDesc)
		if err != nil {
			return value.Undefined(), err
		}
		uTF := vm.pinPropDesc(&tf)
		defer uTF()
		tPtr = &tf
	}
	if !vm.isCompatiblePropDescFields(extensibleTarget, &rFields, tPtr) {
		return value.Undefined(), vm.throwNewError("TypeError", "'getOwnPropertyDescriptor' on proxy: trap returned incompatible descriptor")
	}
	if !rFields.conf {
		if tPtr == nil || tPtr.conf {
			return value.Undefined(), vm.throwNewError("TypeError", "'getOwnPropertyDescriptor' on proxy: trap reported non-configurable for property that does not exist or is configurable on target")
		}
		if rFields.hasWrit && !rFields.writ && tPtr.writ {
			return value.Undefined(), vm.throwNewError("TypeError", "'getOwnPropertyDescriptor' on proxy: trap reported non-configurable and non-writable for writable property on target")
		}
	}

	// FromPropertyDescriptor(rFields)
	descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	uOut := vm.pinOff(&descOff)
	defer uOut()
	if rFields.isData() {
		_ = vm.objectSetName(descOff, "value", rFields.val)
		_ = vm.objectSetName(descOff, "writable", value.Bool(rFields.writ))
	} else {
		_ = vm.objectSetName(descOff, "get", rFields.get)
		_ = vm.objectSetName(descOff, "set", rFields.set)
	}
	_ = vm.objectSetName(descOff, "enumerable", value.Bool(rFields.enum))
	_ = vm.objectSetName(descOff, "configurable", value.Bool(rFields.conf))
	return value.ObjectRef(descOff), nil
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
	if !vm.isTruthy(res) {
		return false, nil
	}

	// ES262 §10.5.6 [[DefineOwnProperty]] invariant checks.
	targetVal := value.ObjectRef(targetOff)
	extensibleTarget, err := vm.isExtensibleVal(targetVal)
	if err != nil {
		return false, err
	}
	targetDesc, err := vm.getOwnPropertyDescriptorObj(targetVal, keyVal)
	if err != nil {
		return false, err
	}
	uTD := vm.pinVal(&targetDesc)
	defer uTD()

	dFields, err := vm.readPropDescFields(desc)
	if err != nil {
		return false, err
	}
	uDF := vm.pinPropDesc(&dFields)
	defer uDF()
	settingConfigFalse := dFields.hasConf && !dFields.conf

	if targetDesc.IsUndefined() {
		if !extensibleTarget {
			return false, vm.throwNewError("TypeError", "'defineProperty' on proxy: trap returned truish for adding property to non-extensible target")
		}
		if settingConfigFalse {
			return false, vm.throwNewError("TypeError", "'defineProperty' on proxy: trap returned truish for defining non-configurable property on non-existent target property")
		}
		return true, nil
	}

	tFields, err := vm.readPropDescFields(targetDesc)
	if err != nil {
		return false, err
	}
	uTF := vm.pinPropDesc(&tFields)
	defer uTF()

	if !vm.isCompatiblePropDescFields(extensibleTarget, &dFields, &tFields) {
		return false, vm.throwNewError("TypeError", "'defineProperty' on proxy: trap returned truish for defining incompatible property")
	}
	if settingConfigFalse && tFields.conf {
		return false, vm.throwNewError("TypeError", "'defineProperty' on proxy: trap returned truish for defining non-configurable property that is configurable on target")
	}
	if tFields.isData() && !tFields.conf && tFields.writ && dFields.hasWrit && !dFields.writ {
		return false, vm.throwNewError("TypeError", "'defineProperty' on proxy: trap returned truish for defining non-writable property that is configurable=false, writable=true on target")
	}
	return true, nil
}

type propDescFields struct {
	hasEnum bool
	enum    bool
	hasConf bool
	conf    bool
	hasVal  bool
	val     value.Value
	hasWrit bool
	writ    bool
	hasGet  bool
	get     value.Value
	hasSet  bool
	set     value.Value
}

func (d *propDescFields) isData() bool {
	return d.hasVal || d.hasWrit
}

func (d *propDescFields) isAccessor() bool {
	return d.hasGet || d.hasSet
}

func (d *propDescFields) isGeneric() bool {
	return !d.isData() && !d.isAccessor()
}

func (vm *VM) pinPropDesc(d *propDescFields) func() {
	uV := vm.pinVal(&d.val)
	uG := vm.pinVal(&d.get)
	uS := vm.pinVal(&d.set)
	return func() {
		uS()
		uG()
		uV()
	}
}

func (vm *VM) readPropDescFields(desc value.Value) (propDescFields, error) {
	var out propDescFields
	uOut := vm.pinPropDesc(&out)
	defer uOut()
	uD := vm.pinVal(&desc)
	defer uD()
	hasField := func(name string) (bool, value.Value, error) {
		na, err := vm.internString(name)
		if err != nil {
			return false, value.Undefined(), err
		}
		uNa := vm.pinOff(&na)
		found, err := vm.opIn(value.StringRef(na), desc)
		if err != nil || !found {
			uNa()
			return false, value.Undefined(), err
		}
		v, err := vm.getPropertyAtom(desc, na)
		uNa()
		return true, v, err
	}
	if he, ev, err := hasField("enumerable"); err != nil {
		return out, err
	} else if he {
		out.hasEnum = true
		out.enum = vm.isTruthy(ev)
	}
	if hc, cv, err := hasField("configurable"); err != nil {
		return out, err
	} else if hc {
		out.hasConf = true
		out.conf = vm.isTruthy(cv)
	}
	if hv, vv, err := hasField("value"); err != nil {
		return out, err
	} else if hv {
		out.hasVal = true
		out.val = vv
	}
	if hw, wv, err := hasField("writable"); err != nil {
		return out, err
	} else if hw {
		out.hasWrit = true
		out.writ = vm.isTruthy(wv)
	}
	if hg, gv, err := hasField("get"); err != nil {
		return out, err
	} else if hg {
		out.hasGet = true
		out.get = gv
	}
	if hs, sv, err := hasField("set"); err != nil {
		return out, err
	} else if hs {
		out.hasSet = true
		out.set = sv
	}
	return out, nil
}

func (vm *VM) isCompatiblePropDescFields(extensible bool, desc, current *propDescFields) bool {
	if current == nil {
		return extensible
	}
	if !desc.hasEnum && !desc.hasConf && !desc.hasVal && !desc.hasWrit && !desc.hasGet && !desc.hasSet {
		return true
	}
	if !current.conf {
		if desc.hasConf && desc.conf {
			return false
		}
		if desc.hasEnum && desc.enum != current.enum {
			return false
		}
	}
	if desc.isGeneric() {
		return true
	}
	if current.isData() != desc.isData() {
		if !current.conf {
			return false
		}
		return true
	}
	if current.isData() && desc.isData() {
		if !current.conf && !current.writ {
			if desc.hasWrit && desc.writ {
				return false
			}
			if desc.hasVal && !vm.sameValue(desc.val, current.val) {
				return false
			}
		}
		return true
	}
	// Both accessor descriptors
	if !current.conf {
		if desc.hasSet && !vm.sameValue(desc.set, current.set) {
			return false
		}
		if desc.hasGet && !vm.sameValue(desc.get, current.get) {
			return false
		}
	}
	return true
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
	uRes := vm.pinVal(&res)
	defer uRes()
	extensibleTarget, err := vm.isExtensibleVal(value.ObjectRef(targetOff))
	if err != nil {
		return value.Undefined(), err
	}
	if !extensibleTarget {
		targetProto, err := vm.getPrototypeOfVal(value.ObjectRef(targetOff))
		if err != nil {
			return value.Undefined(), err
		}
		if !vm.sameValue(res, targetProto) {
			return value.Undefined(), vm.throwNewError("TypeError", "'getPrototypeOf' on proxy: trap returned different prototype for non-extensible target")
		}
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
	if !vm.isTruthy(res) {
		return false, nil
	}
	extensibleTarget, err := vm.isExtensibleVal(value.ObjectRef(targetOff))
	if err != nil {
		return false, err
	}
	if extensibleTarget {
		return true, nil
	}
	targetProto, err := vm.getPrototypeOfVal(value.ObjectRef(targetOff))
	if err != nil {
		return false, err
	}
	if !vm.sameValue(proto, targetProto) {
		return false, vm.throwNewError("TypeError", "'setPrototypeOf' on proxy: trap returned truish for setting a new prototype on non-extensible target")
	}
	return true, nil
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
		if len(vm.modList) > 0 && vm.arena.CellKindOf(off) == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(off); mod != nil {
				return vm.moduleNsDeleteProperty(mod, isDeferred, keyAtom)
			}
		}
		if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagTypedArray) != 0 && vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
				_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(off)
				if oob || !isUint32 || idx >= elemLen {
					return true, nil
				}
				return false, nil
			}
		}
		if vm.arena.CellKindOf(off) == arena.KindClosure && keyAtom == vm.atoms.prototype {
			uK := vm.pinOff(&keyAtom)
			err := vm.ensureClosurePrototype(off)
			uK()
			if err != nil {
				return false, err
			}
			off = obj.RefOffset()
		}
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
		dense := vm.arena.ArrayDenseLen(off)
		bytes, err := vm.reserveOwnKeys(uint64(dense) + uint64(vm.arena.ObjectCount(off)) + 1)
		if err != nil {
			return nil, err
		}
		defer vm.releaseHeapScratch(bytes)
		if vm.arena.ArrayPropTable(off) == arena.NullOffset {
			return vm.materializeOwnKeys(obj, dense, true, []string{"length"}, nil)
		}
		names := vm.arrayOwnStringKeysUnchecked(off, false, true)
		return vm.materializeOwnKeys(obj, 0, false, names, vm.arena.ObjectSymbolKeys(off))
	case arena.KindObject, arena.KindClosure:
		if len(vm.modList) > 0 && vm.arena.CellKindOf(off) == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(off); mod != nil {
				return vm.moduleNsOwnKeys(mod, isDeferred)
			}
		}
		var indices uint32
		if vm.arena.CellKindOf(off) == arena.KindObject && vm.arena.CellFlagsOf(off)&objFlagTypedArray != 0 {
			_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(off)
			if !oob {
				indices = elemLen
			}
		}
		if vm.arena.CellKindOf(off) == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
			var err error
			off, err = vm.ensureClosureMeta(off)
			if err != nil {
				return nil, err
			}
		}
		bytes, err := vm.reserveOwnKeys(uint64(indices) + uint64(vm.arena.ObjectCount(off)))
		if err != nil {
			return nil, err
		}
		defer vm.releaseHeapScratch(bytes)
		return vm.materializeOwnKeys(obj, indices, false, vm.objectStringKeys(off, false), vm.arena.ObjectSymbolKeys(off))
	}
	return nil, nil
}

func (vm *VM) materializeOwnKeys(obj value.Value, indices uint32, denseArray bool, names []string, syms []uint32) ([]value.Value, error) {
	// Pin symbol offsets before any interning can move the arena. Bulk roots
	// live in pinVals, so GC does not need a pointer-deduplication map for them.
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, obj)
	defer vm.popPinVals(pv)
	for _, sk := range syms {
		if vm.arena.CellFlagsOf(sk)&arena.SymFlagPrivate == 0 {
			vm.pinVals = append(vm.pinVals, value.SymbolRef(sk))
		}
	}
	stringsBase := len(vm.pinVals)
	var digits [10]byte
	for i := uint32(0); i < indices; i++ {
		if denseArray {
			if _, has := vm.arena.ArrayHasDenseElem(vm.pinVals[pv].RefOffset(), i); !has {
				continue
			}
		}
		sOff, err := vm.internString(string(strconv.AppendUint(digits[:0], uint64(i), 10)))
		if err != nil {
			return nil, err
		}
		vm.pinVals = append(vm.pinVals, value.StringRef(sOff))
	}
	for _, name := range names {
		sOff, err := vm.internString(name)
		if err != nil {
			return nil, err
		}
		vm.pinVals = append(vm.pinVals, value.StringRef(sOff))
	}
	out := make([]value.Value, len(vm.pinVals)-pv-1)
	n := copy(out, vm.pinVals[stringsBase:])
	copy(out[n:], vm.pinVals[pv+1:stringsBase])
	return out, nil
}

func (vm *VM) definePropertyBool(obj, key, desc value.Value) (bool, error) {
	if !obj.IsObject() {
		return false, vm.throwNewError("TypeError", "defineProperty called on non-object")
	}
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
	uKA := vm.pinOff(&keyAtom)
	defer uKA()
	if !desc.IsObject() {
		return false, vm.throwNewError("TypeError", "Property description must be an object")
	}
	if vm.arena.CellKindOf(obj.RefOffset()) == arena.KindProxy {
		return vm.proxyDefineProperty(obj.RefOffset(), vm.keyAtomToValue(keyAtom), desc)
	}
	if vm.arena.CellKindOf(obj.RefOffset()) == arena.KindClosure && keyAtom == vm.atoms.prototype {
		if err := vm.ensureClosurePrototype(obj.RefOffset()); err != nil {
			return false, err
		}
	}
	return vm.definePropertyFromDescCore(obj, vm.keyAtomToValue(keyAtom), desc, false)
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
	uObj := vm.pinVal(&obj)
	defer uObj()
	uProto := vm.pinVal(&proto)
	defer uProto()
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
	if off == vm.arena.GetRoot(arena.RootObjectProto) {
		return false, nil
	}
	ext, err := vm.isExtensibleVal(obj)
	if err != nil {
		return false, err
	}
	if !ext {
		return false, nil
	}
	if newProto != arena.NullOffset {
		// ES262 §10.1.2.1 OrdinarySetPrototypeOf step 7:
		// Walk ordinary prototypes for cycle detection under step and fuel bounds
		// (SEC-37). Stop immediately at any Proxy (non-ordinary [[GetPrototypeOf]])
		// without invoking its getPrototypeOf trap.
		const maxProtoCycleDepth = 256
		cur := newProto
		done := false
		for steps := 0; steps < maxProtoCycleDepth; steps++ {
			if err := vm.chargeFuel(1); err != nil {
				return false, err
			}
			if cur == off {
				return false, nil
			}
			if vm.arena.CellKindOf(cur) == arena.KindProxy {
				done = true
				break
			}
			cur = vm.protoOf(cur)
			if cur == arena.NullOffset {
				done = true
				break
			}
		}
		if !done {
			return false, nil
		}
	}
	off = obj.RefOffset()
	newProto = arena.NullOffset
	if proto.IsObject() {
		newProto = proto.RefOffset()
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
	if !vm.hasNonExtensible {
		return true, nil
	}
	var slotAtom uint32
	if vm.hot != nil && vm.hot.noExtEpoch == vm.gcEpoch && vm.hot.noExtAtom != arena.NullOffset {
		slotAtom = vm.hot.noExtAtom
	} else {
		var ok bool
		slotAtom, ok = vm.arena.FindInternedString(slotNonExtensible)
		if !ok {
			return true, nil
		}
		if vm.hot != nil {
			vm.hot.noExtAtom = slotAtom
			vm.hot.noExtEpoch = vm.gcEpoch
		}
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
	// Integer-indexed exotic objects cannot become non-extensible when their
	// backing buffer can resize, even when the current view has zero length.
	if vm.isTypedArray(obj) {
		_, buf, _, _ := vm.typedArrayRawInfo(off)
		if buf != arena.NullOffset && vm.isArrayBufferResizable(buf) {
			return false, nil
		}
	}
	if ck == arena.KindArray {
		vm.arena.SetCellFlags(off, vm.arena.CellFlagsOf(off)|arrFlagNonExtensible)
		return true, nil
	}
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, off)
	defer vm.popPinOffs(po)
	if ck == arena.KindClosure || (ck == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) {
		var err error
		off, err = vm.ensureClosureMeta(off)
		if err != nil {
			return false, err
		}
		vm.pinOffs[po] = off
	}
	if err := vm.objectSetName(off, slotNonExtensible, value.Bool(true)); err != nil {
		return false, err
	}
	vm.hasNonExtensible = true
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

		revokeFnOff, err := vm.newNativeObjectLen("", vm.revokeProxyNativeID, 0)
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
		uT := vm.pinVal(&target)
		defer uT()
		ka, err := vm.propKeyAtom(key)
		if err != nil {
			return value.Undefined(), err
		}
		if vm.arena.CellKindOf(target.RefOffset()) == arena.KindObject &&
			(vm.arena.CellFlagsOf(target.RefOffset())&objFlagTypedArray) != 0 &&
			vm.arena.CellKindOf(ka) == arena.KindString {
			if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(ka)); isCanon {
				if !isUint32 {
					return value.Bool(false), nil
				}
				_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(target.RefOffset())
				return value.Bool(!oob && idx < elemLen), nil
			}
		}
		ok, err := vm.opIn(vm.keyAtomToValue(ka), target)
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
