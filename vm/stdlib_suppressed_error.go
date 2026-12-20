package vm

import (
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) initSuppressedError() error {
	proto, err := vm.allocObject(vm.arena.GetRoot(arena.RootErrorProto))
	if err != nil {
		return err
	}
	vm.setWellKnown(wkSuppressedErrorProto, proto)
	name, err := vm.internString("SuppressedError")
	if err != nil {
		return err
	}
	defer vm.pinOff(&name)()
	if err := vm.objectDefineProp(vm.getWellKnown(wkSuppressedErrorProto), vm.atoms.name, value.StringRef(name), builtinMethodFlags); err != nil {
		return err
	}
	message, err := vm.internString("message")
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkSuppressedErrorProto), message, value.StringRef(vm.atoms.empty), builtinMethodFlags); err != nil {
		return err
	}

	ctor, err := vm.registerNativeCtorWithNewTarget("SuppressedError", 3, func(vm *VM, newTarget value.Value, args []value.Value, isNew bool) (value.Value, error) {
		errVal, suppressed, message := builtinArg(args, 0), builtinArg(args, 1), builtinArg(args, 2)
		defer vm.pinVal(&errVal)()
		defer vm.pinVal(&suppressed)()
		defer vm.pinVal(&message)()
		proto := vm.getWellKnown(wkSuppressedErrorProto)
		if isNew {
			var err error
			proto, err = vm.getPrototypeFromNewTarget(newTarget, wkSuppressedErrorProto)
			if err != nil {
				return value.Undefined(), err
			}
		}
		return vm.makeSuppressedError(proto, errVal, suppressed, message)
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkSuppressedErrorCtor, ctor)
	defer vm.pinOff(&ctor)()
	vm.arena.SetObjectProto(ctor, vm.getWellKnown(wkErrorCtor))
	if err := vm.linkBuiltinConstructorPrototype(ctor, wkSuppressedErrorProto); err != nil {
		return err
	}
	return vm.objectDefineProp(vm.arena.GetRoot(arena.RootGlobalObject), name, value.ObjectRef(ctor), builtinMethodFlags)
}

func (vm *VM) newSuppressedError(errVal, suppressedVal value.Value) (value.Value, error) {
	defer vm.pinVal(&errVal)()
	defer vm.pinVal(&suppressedVal)()
	message, err := vm.internString("An error was suppressed during disposal")
	if err != nil {
		return value.Undefined(), err
	}
	return vm.makeSuppressedError(vm.getWellKnown(wkSuppressedErrorProto), errVal, suppressedVal, value.StringRef(message))
}

func (vm *VM) makeSuppressedError(proto uint32, errVal, suppressed, message value.Value) (value.Value, error) {
	defer vm.pinVal(&errVal)()
	defer vm.pinVal(&suppressed)()
	defer vm.pinVal(&message)()
	obj, err := vm.allocObject(proto)
	if err != nil {
		return value.Undefined(), err
	}
	defer vm.pinOff(&obj)()
	vm.arena.SetCellFlags(obj, objFlagError)
	var msg string
	if !message.IsUndefined() {
		if message.IsObject() {
			message, err = vm.toPrimitive(message, "string")
			if err != nil {
				return value.Undefined(), err
			}
		}
		if message.IsString() {
			msg = vm.arena.ReadString(message.RefOffset())
		} else {
			msg, err = vm.toStringVal(message)
			if err != nil {
				return value.Undefined(), err
			}
			str, err := vm.allocString(msg)
			if err != nil {
				return value.Undefined(), err
			}
			message = value.StringRef(str)
		}
		atom, err := vm.internString("message")
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(obj, atom, message, builtinMethodFlags); err != nil {
			return value.Undefined(), err
		}
	}
	key, err := vm.internString("error")
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(obj, key, errVal, builtinMethodFlags); err != nil {
		return value.Undefined(), err
	}
	key, err = vm.internString("suppressed")
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(obj, key, suppressed, builtinMethodFlags); err != nil {
		return value.Undefined(), err
	}
	stack, err := vm.allocString(vm.formatStackTrace("SuppressedError", msg))
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(obj, slotErrorStack, value.StringRef(stack)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(obj), nil
}
