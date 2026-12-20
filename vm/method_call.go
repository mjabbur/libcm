package vm

import (
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

type collectionMethodIDs struct {
	mapGet, mapSet, mapHas, mapDelete int32
	setAdd, setHas, setDelete         int32
	ready                             bool
}

//go:noinline
func (vm *VM) execCallMethod(constsOff uint32, nameIdx uint16, argc int) error {
	base := len(vm.stack) - argc - 1
	recv := vm.stack[base]
	nameOff := vm.arena.ValueArrayGet(constsOff, uint32(nameIdx)).RefOffset()
	var callee value.Value
	var resolved bool
	// Only non-allocating lookups here: arguments are still rooted on the stack.
	if recv.IsObject() {
		off := recv.RefOffset()
		switch vm.arena.CellKindOf(off) {
		case arena.KindArray:
			if vm.arena.ArrayPropTable(off) == arena.NullOffset && nameOff != vm.atoms.length {
				callee, resolved = vm.builtinMethod(vm.arena.ArrayProto(off), nameOff)
			}
		case arena.KindObject:
			if c, fl, ok := vm.arena.ObjectGetEntry(off, nameOff); ok {
				if fl&arena.PropFlagAccessor == 0 {
					callee, resolved = c, true
				}
			} else if flags := vm.arena.CellFlagsOf(off); flags&(objFlagMap|objFlagSet) != 0 {
				if ic := vm.builtinMethodEntry(vm.arena.ObjectProto(off), nameOff); ic != nil {
					if ic.nid >= 0 && vm.collectionIDs.ready && !vm.restoredFromSnapshot && (vm.prof == nil || vm.prof.mode == ProfileOff) {
						if handled, err := vm.execMapSetMethodFast(ic, flags, base, argc); handled {
							return err
						}
					}
					callee, resolved = ic.callee, true
				}
			}
		}
	} else if recv.IsString() && nameOff != vm.atoms.length {
		callee, resolved = vm.builtinMethod(vm.arena.GetRoot(arena.RootStringProto), nameOff)
	}
	var args []value.Value
	natBase := -1
	if argc > 0 {
		if vm.nativeArgTop+argc <= len(vm.nativeArgBuf) {
			natBase = vm.nativeArgTop
			vm.nativeArgTop += argc
			args = vm.nativeArgBuf[natBase:vm.nativeArgTop]
		} else {
			args = make([]value.Value, argc)
		}
		copy(args, vm.stack[base+1:])
	}
	vm.stack = vm.stack[:base]
	var err error
	if !resolved {
		callee, recv, err = vm.resolveCallMethod(recv, nameOff, args, natBase < 0)
	}
	if err == nil {
		switch {
		case callee.IsObject() && vm.arena.CellKindOf(callee.RefOffset()) == arena.KindClosure:
			err = vm.invokeJSClosure(callee.RefOffset(), recv, args)
		case callee.IsObject() && vm.arena.CellKindOf(callee.RefOffset()) == arena.KindObject &&
			vm.arena.CellFlagsOf(callee.RefOffset())&objFlagNativeFn != 0 && (natBase >= 0 || argc == 0):
			err = vm.invokeNativePinned(callee.RefOffset(), callee, recv, args)
		default:
			err = vm.invokeCallable(callee, recv, args, false)
		}
	}
	if natBase >= 0 {
		vm.nativeArgTop = natBase
	}
	return err
}

func (vm *VM) execMapSetMethodFast(ic *methodICEntry, flags uint16, base, argc int) (bool, error) {
	recv := vm.stack[base]
	arg0, arg1 := value.Undefined(), value.Undefined()
	if argc > 0 {
		arg0 = vm.stack[base+1]
		if argc > 1 {
			arg1 = vm.stack[base+2]
		}
	}
	var res value.Value
	var ok bool
	var err error
	ids := &vm.collectionIDs
	if flags&objFlagMap != 0 && ic.proto == vm.hot.methodProtos[3] {
		switch ic.nid {
		case ids.mapGet:
			res, _, err = vm.mapGetEntry(recv.RefOffset(), arg0)
		case ids.mapSet:
			res, err = vm.mapSetEntryVal(recv, arg0, arg1)
		case ids.mapHas:
			_, ok, err = vm.mapGetEntry(recv.RefOffset(), arg0)
			res = value.Bool(ok)
		case ids.mapDelete:
			ok, err = vm.mapDeleteEntry(recv.RefOffset(), arg0)
			res = value.Bool(ok)
		default:
			return false, nil
		}
	} else if flags&objFlagSet != 0 && ic.proto == vm.hot.methodProtos[4] {
		switch ic.nid {
		case ids.setAdd:
			res, err = vm.setAddEntryVal(recv, arg0)
		case ids.setHas:
			ok, err = vm.setHasValue(recv.RefOffset(), arg0)
			res = value.Bool(ok)
		case ids.setDelete:
			ok, err = vm.setRemoveValue(recv.RefOffset(), arg0)
			res = value.Bool(ok)
		default:
			return false, nil
		}
	} else {
		return false, nil
	}
	// Mutating helpers return the reloaded receiver. The stack may have moved
	// during GC; never retain a slice of it across the call.
	vm.stack = vm.stack[:base]
	if err == nil {
		vm.stack = append(vm.stack, res)
	}
	return true, err
}
