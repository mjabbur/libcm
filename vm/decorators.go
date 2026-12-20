package vm

import (
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

// The intrinsic Symbol constructor, not the potentially shadowed global,
// roots the immutable Symbol.metadata property.
func (vm *VM) decoratorMetadataSymbol() (value.Value, error) {
	if sym, ok := vm.objectGetName(vm.getWellKnown(wkSymbolCtor), "metadata"); ok && sym.IsSymbol() {
		return sym, nil
	}
	return value.Undefined(), vm.throwNewError("TypeError", "missing intrinsic Symbol.metadata")
}

func (vm *VM) newDecoratorMetadata(super value.Value) (value.Value, error) {
	defer vm.pinVal(&super)()
	key, err := vm.decoratorMetadataSymbol()
	if err != nil {
		return value.Undefined(), err
	}
	parent := arena.NullOffset
	if super.IsObject() {
		inherited, err := vm.getPropertyAtom(super, key.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		if inherited.IsObject() {
			parent = inherited.RefOffset()
		} else if !inherited.IsUndefined() && !inherited.IsNull() {
			return value.Undefined(), vm.throwNewError("TypeError", "superclass decorator metadata must be an object or null")
		}
	}
	off, err := vm.allocObject(parent)
	return value.ObjectRef(off), err
}

func (vm *VM) publishDecoratorMetadata(class, metadata value.Value) error {
	defer vm.pinVal(&class)()
	defer vm.pinVal(&metadata)()
	key, err := vm.decoratorMetadataSymbol()
	if err != nil {
		return err
	}
	return vm.execDefineProp(class, key, metadata, 7)
}

// Internal dense arrays hold decorator results and initializer lists. They are
// never passed to user code, so indexing them cannot dispatch to JS getters.
const (
	decoratedValue = iota
	decoratedTransforms
	decoratedExtras
)
const (
	decoratorStateExtras = iota
	decoratorStateActive
)

func (vm *VM) newDecoratorArray(vals ...value.Value) (value.Value, error) {
	base := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, vals...)
	defer vm.popPinVals(base)
	off, err := vm.allocArray(uint32(len(vals)))
	if err != nil {
		return value.Undefined(), err
	}
	defer vm.pinOff(&off)()
	for i := range vals {
		if err := vm.arraySetNoFuel(off, uint32(i), vm.pinVals[base+i]); err != nil {
			return value.Undefined(), err
		}
	}
	return value.ObjectRef(off), nil
}

type decoratorProperty struct {
	name string
	val  value.Value
}

func (vm *VM) newDecoratorObject(props ...decoratorProperty) (value.Value, error) {
	base := len(vm.pinVals)
	for _, p := range props {
		vm.pinVals = append(vm.pinVals, p.val)
	}
	defer vm.popPinVals(base)
	cap := uint32(2)
	for cap*3 < uint32(len(props))*4 {
		cap *= 2
	}
	off, err := vm.allocObjectWithPropCap(vm.arena.GetRoot(arena.RootObjectProto), cap)
	if err != nil {
		return value.Undefined(), err
	}
	defer vm.pinOff(&off)()
	for i, p := range props {
		key, err := vm.internString(p.name)
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(off, key, vm.pinVals[base+i], arena.PropFlagDefault); err != nil {
			return value.Undefined(), err
		}
	}
	return value.ObjectRef(off), nil
}

func (vm *VM) decoratorContext(flags uint16, kind, name, callbacks, metadata value.Value) (value.Value, error) {
	defer vm.pinVal(&kind)()
	defer vm.pinVal(&name)()
	defer vm.pinVal(&callbacks)()
	defer vm.pinVal(&metadata)()
	add := func() value.Value { return vm.arena.ArrayGet(callbacks.RefOffset(), 0) }
	if flags&compiler.DecoratorKindMask == compiler.DecoratorClass {
		return vm.newDecoratorObject(decoratorProperty{"kind", kind}, decoratorProperty{"name", name},
			decoratorProperty{"addInitializer", add()}, decoratorProperty{"metadata", metadata})
	}
	var props []decoratorProperty
	for i, name := range [...]string{"has", "get", "set"} {
		if fn := vm.arena.ArrayGet(callbacks.RefOffset(), uint32(i+1)); !fn.IsUndefined() {
			props = append(props, decoratorProperty{name, fn})
		}
	}
	access, err := vm.newDecoratorObject(props...)
	if err != nil {
		return value.Undefined(), err
	}
	return vm.newDecoratorObject(decoratorProperty{"kind", kind}, decoratorProperty{"name", name},
		decoratorProperty{"static", value.Bool(flags&compiler.DecoratorStatic != 0)},
		decoratorProperty{"private", value.Bool(flags&compiler.DecoratorPrivate != 0)},
		decoratorProperty{"access", access}, decoratorProperty{"addInitializer", add()},
		decoratorProperty{"metadata", metadata})
}

func (vm *VM) nameDecoratorOriginal(kind uint16, key, original value.Value) error {
	defer vm.pinVal(&original)()
	name := ""
	if key.IsString() {
		name = vm.arena.ReadString(key.RefOffset())
	} else if key.IsSymbol() {
		if desc, ok := vm.symbolDescriptionString(key.RefOffset()); ok {
			if vm.arena.CellFlagsOf(key.RefOffset())&arena.SymFlagPrivate != 0 {
				name = desc
			} else {
				name = "[" + desc + "]"
			}
		}
	}
	switch kind {
	case compiler.DecoratorMethod:
		return vm.setAnonymousFuncName(original, name)
	case compiler.DecoratorGetter:
		return vm.setAnonymousFuncName(original, "get "+name)
	case compiler.DecoratorSetter:
		return vm.setAnonymousFuncName(original, "set "+name)
	case compiler.DecoratorAutoAccessor:
		if err := vm.setAnonymousFuncName(vm.arena.ArrayGet(original.RefOffset(), 0), "get "+name); err != nil {
			return err
		}
		return vm.setAnonymousFuncName(vm.arena.ArrayGet(original.RefOffset(), 1), "set "+name)
	default:
		return nil
	}
}

func (vm *VM) applyDecorators(flags uint16, metadata, key, original, list, factory value.Value) (value.Value, error) {
	defer vm.pinVal(&metadata)()
	defer vm.pinVal(&key)()
	defer vm.pinVal(&original)()
	defer vm.pinVal(&list)()
	defer vm.pinVal(&factory)()

	kind := flags & compiler.DecoratorKindMask
	kinds := [...]string{"class", "method", "getter", "setter", "field", "accessor"}
	kindOff, err := vm.internString(kinds[kind])
	if err != nil {
		return value.Undefined(), err
	}
	kindVal := value.StringRef(kindOff)
	defer vm.pinVal(&kindVal)()
	name := key
	if flags&compiler.DecoratorPrivate != 0 {
		name = value.StringRef(vm.arena.SymbolDesc(key.RefOffset()))
	}
	defer vm.pinVal(&name)()

	if err := vm.nameDecoratorOriginal(kind, key, original); err != nil {
		return value.Undefined(), err
	}
	extras, err := vm.newDecoratorArray()
	if err != nil {
		return value.Undefined(), err
	}
	defer vm.pinVal(&extras)()
	transforms := value.Undefined()
	defer vm.pinVal(&transforms)()
	if kind == compiler.DecoratorField || kind == compiler.DecoratorAutoAccessor {
		transforms, err = vm.newDecoratorArray()
		if err != nil {
			return value.Undefined(), err
		}
	}
	for i := vm.arena.ArrayLen(list.RefOffset()); i > 0; i-- {
		original, err = vm.applyDecorator(flags, kindVal, metadata, key, name, original,
			vm.arena.ArrayGet(list.RefOffset(), i-1), factory, extras, transforms)
		if err != nil {
			return value.Undefined(), err
		}
	}
	return vm.newDecoratorArray(original, transforms, extras)
}

func (vm *VM) applyDecorator(flags uint16, kindVal, metadata, key, name, original, dec, factory, extras, transforms value.Value) (value.Value, error) {
	if !vm.isCallable(dec) {
		return value.Undefined(), vm.throwNewError("TypeError", "decorator is not callable")
	}
	defer vm.pinVal(&kindVal)()
	defer vm.pinVal(&metadata)()
	defer vm.pinVal(&key)()
	defer vm.pinVal(&name)()
	defer vm.pinVal(&original)()
	defer vm.pinVal(&dec)()
	defer vm.pinVal(&factory)()
	defer vm.pinVal(&transforms)()

	state, err := vm.newDecoratorArray(extras, value.Bool(true))
	if err != nil {
		return value.Undefined(), err
	}
	defer vm.pinVal(&state)()
	callbacks, err := vm.callValue(factory, value.Undefined(), []value.Value{key, state})
	if err != nil {
		return value.Undefined(), err
	}
	context, err := vm.decoratorContext(flags, kindVal, name, callbacks, metadata)
	if err != nil {
		return value.Undefined(), err
	}
	defer vm.pinVal(&context)()

	kind := flags & compiler.DecoratorKindMask
	input := original
	if kind == compiler.DecoratorAutoAccessor {
		input, err = vm.newDecoratorObject(decoratorProperty{"get", vm.arena.ArrayGet(original.RefOffset(), 0)},
			decoratorProperty{"set", vm.arena.ArrayGet(original.RefOffset(), 1)})
		if err != nil {
			return value.Undefined(), err
		}
	}
	out, err := vm.callValue(dec, value.Undefined(), []value.Value{input, context})
	if err != nil {
		// Escaped addInitializer callbacks are closed even on an abrupt return.
		_ = vm.arena.ArraySet(state.RefOffset(), decoratorStateActive, value.Bool(false))
		return value.Undefined(), err
	}
	if err := vm.arena.ArraySet(state.RefOffset(), decoratorStateActive, value.Bool(false)); err != nil {
		return value.Undefined(), err
	}
	if out.IsUndefined() {
		return original, nil
	}
	if kind == compiler.DecoratorAutoAccessor {
		return vm.applyAccessorDecoratorResult(out, original, transforms)
	}
	if !vm.isCallable(out) {
		return value.Undefined(), vm.throwNewError("TypeError", "decorator must return a function or undefined")
	}
	if kind == compiler.DecoratorField {
		_, err := vm.arrayPush(transforms.RefOffset(), out)
		return original, err
	}
	return out, nil
}

func (vm *VM) applyAccessorDecoratorResult(out, pair, transforms value.Value) (value.Value, error) {
	if !out.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "accessor decorator must return an object or undefined")
	}
	defer vm.pinVal(&out)()
	defer vm.pinVal(&pair)()
	defer vm.pinVal(&transforms)()
	for i, name := range [...]string{"get", "set", "init"} {
		key, err := vm.internString(name)
		if err != nil {
			return value.Undefined(), err
		}
		fn, err := vm.getPropertyAtom(out, key)
		if err != nil {
			return value.Undefined(), err
		}
		if fn.IsUndefined() {
			continue
		}
		if !vm.isCallable(fn) {
			return value.Undefined(), vm.throwNewError("TypeError", "accessor decorator result ."+name+" must be a function or undefined")
		}
		if i == 2 {
			if _, err := vm.arrayPush(transforms.RefOffset(), fn); err != nil {
				return value.Undefined(), err
			}
		} else if err := vm.arraySetNoFuel(pair.RefOffset(), uint32(i), fn); err != nil {
			return value.Undefined(), err
		}
	}
	return pair, nil
}

func (vm *VM) decoratorAddInitializer(state, fn value.Value) error {
	if vm.arena.ArrayGet(state.RefOffset(), decoratorStateActive) != value.Bool(true) {
		return vm.throwNewError("TypeError", "addInitializer may only be called during decoration")
	}
	if !vm.isCallable(fn) {
		return vm.throwNewError("TypeError", "addInitializer requires a function")
	}
	extra := vm.arena.ArrayGet(state.RefOffset(), decoratorStateExtras)
	_, err := vm.arrayPush(extra.RefOffset(), fn)
	return err
}

func (vm *VM) runDecoratorInitializers(result, receiver, initial value.Value, transform bool) (value.Value, error) {
	idx := uint32(decoratedExtras)
	if transform {
		idx = decoratedTransforms
	}
	list := vm.arena.ArrayGet(result.RefOffset(), idx)
	defer vm.pinVal(&list)()
	defer vm.pinVal(&receiver)()
	defer vm.pinVal(&initial)()
	count := vm.arena.ArrayLen(list.RefOffset())
	for i := uint32(0); i < count; i++ {
		if transform {
			// Returned initializers run in source (outer-to-inner) order.
			fn := vm.arena.ArrayGet(list.RefOffset(), count-1-i)
			var err error
			initial, err = vm.callValue1(fn, receiver, initial)
			if err != nil {
				return value.Undefined(), err
			}
		} else {
			fn := vm.arena.ArrayGet(list.RefOffset(), i)
			if _, err := vm.callValue(fn, receiver, nil); err != nil {
				return value.Undefined(), err
			}
		}
	}
	return initial, nil
}
