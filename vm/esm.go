package vm

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

type moduleState uint8

const (
	modStateUnlinked moduleState = iota
	modStateLinked
	modStateEvaluating
	modStateEvaluatingAsync
	modStateEvaluated
	modStateError
)

type moduleKind uint8

const (
	modKindJS moduleKind = iota
	modKindJSON
	modKindText
	modKindBytes
	modKindSource
)

type moduleCacheKey struct {
	id   string
	kind moduleKind
}

type moduleRecord struct {
	id                string
	kind              moduleKind
	unit              *compiler.CompiledUnit
	protoID           uint16
	protoBaseID       uint32
	constsOff         uint32
	state             moduleState
	deps              map[string]*moduleRecord
	reqDeps           []*moduleRecord
	depOrder          []*moduleRecord
	locals            []value.Value
	exportBoxes       map[string]uint32
	exportBoxIdx      map[string]int
	exportBoxList     []uint32
	nsObjOff          uint32
	nsBoxOff          uint32
	deferredNsObjOff  uint32
	deferredNsBoxOff  uint32
	sourceObjOff      uint32
	sourceBoxOff      uint32
	metaObjOff        uint32
	evalErr           error
	evalErrVal        value.Value
	evalResult        value.Value
	hasErrVal         bool
	hasTLA            bool
	asyncEval         bool
	asyncEvalOrder    uint64
	pendingAsyncDeps  int
	asyncParents      []*moduleRecord
	topLevelPromiseID int32
	cycleRoot         *moduleRecord
	dfsIndex          int
	dfsAncestorIndex  int
}

func (m *moduleRecord) depForReq(reqIdx int, spec string) *moduleRecord {
	if reqIdx >= 0 && reqIdx < len(m.reqDeps) && m.reqDeps[reqIdx] != nil {
		return m.reqDeps[reqIdx]
	}
	if m.deps != nil {
		return m.deps[spec]
	}
	return nil
}

// initAbstractModuleSourceStdlib initializes the %AbstractModuleSource% intrinsic
// and its prototype (ES262 §28.1 / source-phase-imports). It is stored in well-known
// slots (RootUser0) and intentionally NOT exposed on globalThis.
func (vm *VM) initAbstractModuleSourceStdlib() error {
	protoOff := vm.getWellKnown(wkAbstractModuleSourceProto)
	uProto := vm.pinOff(&protoOff)
	defer uProto()

	ctorOff, err := vm.registerNativeCtor("AbstractModuleSource", 0, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Undefined(), vm.throwNewError("TypeError", "AbstractModuleSource cannot be called or constructed")
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkAbstractModuleSourceCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	// %AbstractModuleSource%.prototype: { writable: false, enumerable: false, configurable: false }
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(protoOff), arena.PropFlagLive); err != nil {
		return err
	}
	// %AbstractModuleSource%.prototype.constructor: { writable: true, enumerable: false, configurable: true }
	if err := vm.objectDefineProp(protoOff, vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// get %AbstractModuleSource%.prototype[Symbol.toStringTag]
	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		getterOff, err := vm.registerNativeLen("get [Symbol.toStringTag]", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() || vm.arena.CellKindOf(thisVal.RefOffset()) != arena.KindObject {
				return value.Undefined(), nil
			}
			v, ok := vm.objectGetName(thisVal.RefOffset(), slotModuleSourceClassName)
			if !ok || !v.IsString() {
				return value.Undefined(), nil
			}
			return v, nil
		})
		if err != nil {
			uTag()
			return err
		}
		uGet := vm.pinOff(&getterOff)
		accOff, err := vm.allocAccessor(getterOff, arena.NullOffset)
		uGet()
		if err != nil {
			uTag()
			return err
		}
		uAcc := vm.pinOff(&accOff)
		err = vm.objectDefineProp(protoOff, tagSym, value.InternalRef(accOff), arena.PropFlagAccessor|arena.PropFlagConfigurable)
		uAcc()
		uTag()
		if err != nil {
			return err
		}
	}
	return nil
}

func (vm *VM) opImportMeta(moduleID string) (value.Value, error) {
	if mod, ok := vm.modules[moduleCacheKey{id: moduleID, kind: modKindJS}]; ok && mod != nil {
		if mod.metaObjOff == arena.NullOffset {
			off, err := vm.allocObject(arena.NullOffset)
			if err != nil {
				return value.Undefined(), err
			}
			mod.metaObjOff = off
		}
		return value.ObjectRef(mod.metaObjOff), nil
	}
	off, err := vm.allocObject(arena.NullOffset)
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(off), nil
}

func (m *moduleRecord) addExportBox(name string, boxOff uint32) {
	if idx, ok := m.exportBoxIdx[name]; ok {
		m.exportBoxList[idx] = boxOff
		m.exportBoxes[name] = boxOff
		return
	}
	idx := len(m.exportBoxList)
	m.exportBoxList = append(m.exportBoxList, boxOff)
	m.exportBoxIdx[name] = idx
	m.exportBoxes[name] = boxOff
}

func (vm *VM) findModuleNamespace(off uint32) *moduleRecord {
	if len(vm.modList) == 0 || off == arena.NullOffset {
		return nil
	}
	for _, m := range vm.modList {
		if m != nil && m.nsObjOff == off {
			return m
		}
	}
	return nil
}

func (vm *VM) findModuleNamespaceEx(off uint32) (*moduleRecord, bool) {
	if len(vm.modList) == 0 || off == arena.NullOffset {
		return nil, false
	}
	for _, m := range vm.modList {
		if m == nil {
			continue
		}
		if m.nsObjOff == off {
			return m, false
		}
		if m.deferredNsObjOff == off {
			return m, true
		}
	}
	return nil, false
}

func (vm *VM) ensureDeferredNamespaceObj(m *moduleRecord) (uint32, error) {
	if m == nil {
		return arena.NullOffset, nil
	}
	if m.deferredNsObjOff != arena.NullOffset {
		return m.deferredNsObjOff, nil
	}
	dnsOff, err := vm.allocObject(arena.NullOffset)
	if err != nil {
		return arena.NullOffset, err
	}
	m.deferredNsObjOff = dnsOff
	// Define non-writable, non-enumerable, non-configurable [Symbol.toStringTag] = "Deferred Module".
	tagSym := vm.getWellKnown(wkSymToStringTag)
	if tagSym != arena.NullOffset {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, tagSym, arena.NullOffset)
		modTagAtom, err := vm.internString("Deferred Module")
		if err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			return arena.NullOffset, err
		}
		vm.pinOffs[po+1] = modTagAtom
		tagSym = vm.pinOffs[po]
		err = vm.objectDefineProp(m.deferredNsObjOff, tagSym, value.StringRef(vm.pinOffs[po+1]), arena.PropFlagLive)
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			return arena.NullOffset, err
		}
	}
	if err := vm.objectSetName(m.deferredNsObjOff, slotNonExtensible, value.Bool(true)); err != nil {
		return arena.NullOffset, err
	}
	vm.hasNonExtensible = true
	return m.deferredNsObjOff, nil
}

func (vm *VM) ensureDeferredNamespaceBox(m *moduleRecord) (uint32, error) {
	if m == nil {
		return arena.NullOffset, nil
	}
	if m.deferredNsBoxOff != arena.NullOffset {
		return m.deferredNsBoxOff, nil
	}
	dnsOff, err := vm.ensureDeferredNamespaceObj(m)
	if err != nil {
		return arena.NullOffset, err
	}
	dnsBoxOff, err := vm.allocBoxCell(value.ObjectRef(dnsOff))
	if err != nil {
		return arena.NullOffset, err
	}
	m.deferredNsBoxOff = dnsBoxOff
	return dnsBoxOff, nil
}

func (vm *VM) setProtoBaseModuleID(protoBaseID uint32, id string) {
	if id == "" {
		return
	}
	if vm.protoModuleIDs == nil {
		vm.protoModuleIDs = make(map[uint32]string)
	}
	vm.protoModuleIDs[protoBaseID] = id
}

func (vm *VM) frameModuleID(f *callFrame) string {
	if f == nil {
		return ""
	}
	if vm.protoModuleIDs != nil {
		if id, ok := vm.protoModuleIDs[f.protoBaseID]; ok {
			return id
		}
	}
	if f.proto != nil {
		return f.proto.ModuleID
	}
	return ""
}

// ModuleCompileError identifies a compiler failure while loading a dependency.
// Unwrap preserves the underlying error for errors.Is and errors.As.
type ModuleCompileError struct{ Err error }

func (e *ModuleCompileError) Error() string { return e.Err.Error() }
func (e *ModuleCompileError) Unwrap() error { return e.Err }

func (vm *VM) moduleKindFromAttrs(attrs []compiler.ImportAttribute) (moduleKind, error) {
	// Static unsupported keys are resolution errors (including Test262's
	// ensure-linking-error fixtures). Dynamic calls reject them during extraction.
	for _, a := range attrs {
		if a.Key != "type" {
			return modKindJS, vm.throwNewError("SyntaxError", "unsupported import attribute key")
		}
	}
	for _, a := range attrs {
		switch a.Value {
		case "json":
			return modKindJSON, nil
		case "text":
			return modKindText, nil
		case "bytes":
			return modKindBytes, nil
		default:
			return modKindJS, vm.throwNewError("TypeError", fmt.Sprintf("unsupported import attribute type %q", a.Value))
		}
	}
	return modKindJS, nil
}

// extractImportAttributes implements ES262 EvaluateImportCall steps 9-10 for
// validating and extracting options.with attributes from a dynamic import call.
func (vm *VM) extractImportAttributes(optsVal value.Value) ([]compiler.ImportAttribute, error) {
	if optsVal.IsUndefined() {
		return nil, nil
	}
	uOpts := vm.pinVal(&optsVal)
	defer uOpts()

	if !optsVal.IsObject() {
		return nil, vm.throwNewError("TypeError", "import() options must be an object")
	}
	withVal, err := vm.getProp(optsVal, "with")
	if err != nil {
		return nil, err
	}
	if withVal.IsUndefined() {
		return nil, nil
	}
	if !withVal.IsObject() {
		return nil, vm.throwNewError("TypeError", "import() options.with must be an object")
	}
	uWith := vm.pinVal(&withVal)
	defer uWith()

	ownKeys, err := vm.ownKeysList(withVal)
	if err != nil {
		return nil, err
	}
	savedPins := len(vm.pinnedVals)
	for i := range ownKeys {
		vm.pinnedVals = append(vm.pinnedVals, &ownKeys[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

	var enumKeyIdx []int
	for i := range ownKeys {
		k := ownKeys[i]
		if !k.IsString() {
			continue
		}
		desc, err := vm.getOwnPropertyDescriptorObj(withVal, k)
		if err != nil {
			return nil, err
		}
		if !desc.IsObject() {
			continue
		}
		uD := vm.pinVal(&desc)
		enumVal, err := vm.getProp(desc, "enumerable")
		uD()
		if err != nil {
			return nil, err
		}
		if vm.isTruthy(enumVal) {
			enumKeyIdx = append(enumKeyIdx, i)
		}
	}

	if len(enumKeyIdx) == 0 {
		return nil, nil
	}
	var attrs []compiler.ImportAttribute
	hasUnsupportedKey := false
	for _, idx := range enumKeyIdx {
		if err := vm.chargeFuel(1); err != nil {
			return nil, err
		}
		k := ownKeys[idx]
		val, err := vm.getElem(withVal, k)
		if err != nil {
			return nil, err
		}
		if !val.IsString() {
			return nil, vm.throwNewError("TypeError", "import attribute value must be a string")
		}
		k = ownKeys[idx] // getElem can run user code and move the pinned keys.
		if vm.arena.StringLen(k.RefOffset()) != 4 || vm.arena.ReadString(k.RefOffset()) != "type" {
			hasUnsupportedKey = true
			continue
		}
		valStr := ""
		if vm.arena.StringLen(val.RefOffset()) <= 64 {
			valStr = vm.arena.ReadString(val.RefOffset())
		}
		attrs = append(attrs, compiler.ImportAttribute{Key: "type", Value: valStr})
	}
	if hasUnsupportedKey {
		return nil, vm.throwNewError("TypeError", "unsupported import attribute key")
	}
	if len(attrs) > 1 {
		sort.Slice(attrs, func(i, j int) bool {
			return attrs[i].Key < attrs[j].Key
		})
	}
	return attrs, nil
}

// utf8TextPart returns the length of the next maximal subpart and whether it is valid.
func utf8TextPart(s string) (int, bool) {
	r, n := utf8.DecodeRuneInString(s)
	if r != utf8.RuneError || n != 1 || s[0] < 0x80 {
		return n, true
	}
	b := s[0]
	need := 0
	switch {
	case b >= 0xc2 && b <= 0xdf:
		need = 2
	case b >= 0xe0 && b <= 0xef:
		need = 3
	case b >= 0xf0 && b <= 0xf4:
		need = 4
	default:
		return 1, false
	}
	i := 1
	for i < need && i < len(s) {
		c := s[i]
		if c < 0x80 || c > 0xbf || (i == 1 && ((b == 0xe0 && c < 0xa0) || (b == 0xed && c > 0x9f) || (b == 0xf0 && c < 0x90) || (b == 0xf4 && c > 0x8f))) {
			break
		}
		i++
	}
	return i, false
}

// decodeUTF8Text implements UTF-8 decode without BOM, replacing each maximal
// ill-formed subpart. Count first so expansion is bounded before allocating.
func (vm *VM) decodeUTF8Text(source string) (string, error) {
	source = strings.TrimPrefix(source, "\xef\xbb\xbf")
	if err := vm.chargeFuel(1 + uint64(len(source))/16); err != nil {
		return "", err
	}
	size := uint64(0)
	collected := false
	for i := 0; i < len(source); {
		n, valid := utf8TextPart(source[i:])
		i += n
		if valid {
			size += uint64(n)
		} else {
			size += 3
		}
		if size > uint64(vm.arena.RemainingBytes()) {
			if !collected {
				if err := vm.collectGC(); err != nil {
					return "", err
				}
				collected = true
			}
			if size > uint64(vm.arena.RemainingBytes()) {
				return "", libcm.ErrOutOfMemory
			}
		}
	}
	var out strings.Builder
	out.Grow(int(size))
	for i := 0; i < len(source); {
		n, valid := utf8TextPart(source[i:])
		if valid {
			out.WriteString(source[i : i+n])
		} else {
			out.WriteString("\ufffd")
		}
		i += n
	}
	return out.String(), nil
}

// loadModuleGraph resolves, compiles, and caches a module and its dependencies.
const (
	maxModuleGraphDepth   = 256
	maxModuleGraphModules = 4096
)

var errModuleGraphLimit = fmt.Errorf("%w: module graph limit exceeded", libcm.ErrOutOfMemory)

func (vm *VM) loadModuleGraph(specifier, referrer string, phase compiler.ImportPhase, attrs []compiler.ImportAttribute) (*moduleRecord, error) {
	start := len(vm.modList)
	m, err := vm.loadModuleGraphAt(specifier, referrer, phase, attrs, 0)
	if err != nil {
		vm.rollbackModuleLoad(start)
	}
	return m, err
}

func (vm *VM) rollbackModuleLoad(start int) {
	for _, m := range vm.modList[start:] {
		key := moduleCacheKey{id: m.id, kind: m.kind}
		if vm.modules[key] == m {
			delete(vm.modules, key)
		}
	}
	clear(vm.modList[start:])
	vm.modList = vm.modList[:start]
}

func (vm *VM) loadModuleGraphAt(specifier, referrer string, phase compiler.ImportPhase, attrs []compiler.ImportAttribute, depth int) (*moduleRecord, error) {
	if depth >= maxModuleGraphDepth {
		return nil, errModuleGraphLimit
	}
	if err := vm.chargeFuel(1); err != nil {
		return nil, err
	}
	kind, err := vm.moduleKindFromAttrs(attrs)
	if err != nil {
		return nil, err
	}
	if phase == compiler.ImportPhaseSource {
		if kind != modKindJS {
			return nil, vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not have a source phase representation", specifier))
		}
		if vm.moduleSourceResolver != nil {
			resolvedID, srcObj, found, err := vm.moduleSourceResolver(vm, specifier, referrer)
			if err != nil {
				return nil, err
			}
			if found {
				uSrc := vm.pinVal(&srcObj)
				defer uSrc()
				if !srcObj.IsObject() {
					return nil, vm.throwNewError("TypeError", "ModuleSourceResolver returned a non-object value")
				}
				key := moduleCacheKey{id: resolvedID, kind: modKindSource}
				if existing, ok := vm.modules[key]; ok {
					return existing, nil
				}
				if len(vm.modList) >= maxModuleGraphModules {
					return nil, errModuleGraphLimit
				}
				srcBoxOff, err := vm.allocBoxCell(srcObj)
				if err != nil {
					return nil, err
				}
				mod := &moduleRecord{
					id:                resolvedID,
					kind:              modKindSource,
					state:             modStateEvaluated,
					deps:              make(map[string]*moduleRecord),
					exportBoxes:       make(map[string]uint32),
					exportBoxIdx:      make(map[string]int),
					nsObjOff:          arena.NullOffset,
					nsBoxOff:          arena.NullOffset,
					deferredNsObjOff:  arena.NullOffset,
					deferredNsBoxOff:  arena.NullOffset,
					sourceObjOff:      srcObj.RefOffset(),
					sourceBoxOff:      srcBoxOff,
					metaObjOff:        arena.NullOffset,
					evalErrVal:        value.Undefined(),
					evalResult:        value.Undefined(),
					topLevelPromiseID: -1,
				}
				if vm.modules == nil {
					vm.modules = make(map[moduleCacheKey]*moduleRecord)
				}
				vm.modules[key] = mod
				vm.modList = append(vm.modList, mod)
				return mod, nil
			}
		}
		if vm.moduleResolver == nil {
			return nil, vm.throwNewError("Error", "ES modules require a host-injected ModuleResolver")
		}
		// Resolve through regular moduleResolver: unresolvable specifiers fail with a host
		// Error (non-SyntaxError); resolved SourceText/synthetic modules have no source-phase
		// representation and throw SyntaxError per ES262 GetModuleSource.
		if _, _, err := vm.moduleResolver(specifier, referrer); err != nil {
			return nil, vm.throwNewError("Error", fmt.Sprintf("module resolution failed: %q", specifier))
		}
		return nil, vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not have a source phase representation", specifier))
	}

	if vm.moduleResolver == nil {
		return nil, vm.throwNewError("Error", "ES modules require a host-injected ModuleResolver")
	}
	resolvedID, source, err := vm.moduleResolver(specifier, referrer)
	if err != nil {
		return nil, vm.throwNewError("Error", fmt.Sprintf("module resolution failed: %q", specifier))
	}
	key := moduleCacheKey{id: resolvedID, kind: kind}
	if existing, ok := vm.modules[key]; ok {
		return existing, nil
	}

	if len(vm.modList) >= maxModuleGraphModules {
		return nil, errModuleGraphLimit
	}

	// Synthetic default-export modules: JSON, text, bytes.
	if kind != modKindJS {
		var defaultVal value.Value
		switch kind {
		case modKindJSON:
			if err := vm.chargeFuel(1 + uint64(len(source))/16); err != nil {
				return nil, err
			}
			defaultVal, err = vm.parseJSONString(source)
			if err != nil {
				return nil, err
			}
		case modKindText:
			text, err := vm.decodeUTF8Text(source)
			if err != nil {
				return nil, err
			}
			sOff, err := vm.allocString(text)
			if err != nil {
				return nil, err
			}
			defaultVal = value.StringRef(sOff)
		case modKindBytes:
			raw := []byte(source)
			bufOff, err := vm.newImmutableArrayBufferFromBytes(raw)
			if err != nil {
				return nil, err
			}
			uBuf := vm.pinOff(&bufOff)
			taOff, err := vm.newTypedArrayView(taUint8, bufOff, 0, uint32(len(raw)))
			uBuf()
			if err != nil {
				return nil, err
			}
			defaultVal = value.ObjectRef(taOff)
		}
		uDef := vm.pinVal(&defaultVal)
		defer uDef()

		defaultBoxOff, err := vm.allocBoxCell(defaultVal)
		if err != nil {
			return nil, err
		}
		mod := &moduleRecord{
			id:                resolvedID,
			kind:              kind,
			state:             modStateUnlinked,
			deps:              make(map[string]*moduleRecord),
			exportBoxes:       make(map[string]uint32),
			exportBoxIdx:      make(map[string]int),
			nsObjOff:          arena.NullOffset,
			nsBoxOff:          arena.NullOffset,
			deferredNsObjOff:  arena.NullOffset,
			deferredNsBoxOff:  arena.NullOffset,
			sourceObjOff:      arena.NullOffset,
			sourceBoxOff:      arena.NullOffset,
			metaObjOff:        arena.NullOffset,
			evalErrVal:        value.Undefined(),
			evalResult:        value.Undefined(),
			topLevelPromiseID: -1,
		}
		mod.addExportBox("default", defaultBoxOff)
		if vm.modules == nil {
			vm.modules = make(map[moduleCacheKey]*moduleRecord)
		}
		vm.modules[key] = mod
		vm.modList = append(vm.modList, mod)
		return mod, nil
	}

	unit, err := compiler.Compile(source, compiler.CompileOptions{
		Mode:           compiler.ModeModule,
		Filename:       resolvedID,
		MaxSourceBytes: vm.cfg.EffectiveMaxSourceBytes(),
	})
	if err != nil {
		return nil, &ModuleCompileError{Err: err}
	}
	protoID, err := vm.registerProtoTree(unit.Main)
	if err != nil {
		return nil, err
	}
	protoBaseID := uint32(protoID) - unit.Main.ProtoID
	if resolvedID != "" && unit.Main.ModuleID != resolvedID {
		vm.setProtoBaseModuleID(protoBaseID, resolvedID)
	}
	tmplOff := vm.getTemplateOff(protoID)
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)

	mod := &moduleRecord{
		id:                resolvedID,
		kind:              modKindJS,
		unit:              unit,
		protoID:           protoID,
		protoBaseID:       protoBaseID,
		constsOff:         constsOff,
		state:             modStateUnlinked,
		deps:              make(map[string]*moduleRecord),
		exportBoxes:       make(map[string]uint32),
		exportBoxIdx:      make(map[string]int),
		nsObjOff:          arena.NullOffset,
		nsBoxOff:          arena.NullOffset,
		deferredNsObjOff:  arena.NullOffset,
		deferredNsBoxOff:  arena.NullOffset,
		sourceObjOff:      arena.NullOffset,
		sourceBoxOff:      arena.NullOffset,
		metaObjOff:        arena.NullOffset,
		evalErrVal:        value.Undefined(),
		evalResult:        value.Undefined(),
		hasTLA:            (unit.Module != nil && unit.Module.HasTLA) || unit.Main.IsAsync,
		topLevelPromiseID: -1,
	}
	if vm.modules == nil {
		vm.modules = make(map[moduleCacheKey]*moduleRecord)
	}
	vm.modules[key] = mod
	vm.modList = append(vm.modList, mod)

	if unit.Module != nil && len(unit.Module.Requests) > 0 {
		mod.reqDeps = make([]*moduleRecord, len(unit.Module.Requests))
		seenDep := make(map[*moduleRecord]bool, len(unit.Module.Requests))
		for i, req := range unit.Module.Requests {
			depMod, err := vm.loadModuleGraphAt(req.Specifier, resolvedID, req.Phase, req.Attributes, depth+1)
			if err != nil {
				return nil, err
			}
			mod.reqDeps[i] = depMod
			if _, exists := mod.deps[req.Specifier]; !exists {
				mod.deps[req.Specifier] = depMod
			}
			if req.Phase != compiler.ImportPhaseSource && !seenDep[depMod] {
				seenDep[depMod] = true
				mod.depOrder = append(mod.depOrder, depMod)
			}
		}
	}
	return mod, nil
}

// collectUnlinked gathers all modStateUnlinked modules reachable from root in DFS order.
func (vm *VM) collectUnlinked(root *moduleRecord, seen map[*moduleRecord]bool, out *[]*moduleRecord, depth int) error {
	if root == nil || seen[root] {
		return nil
	}
	if depth >= maxModuleGraphDepth || len(seen) >= maxModuleGraphModules {
		return errModuleGraphLimit
	}
	if err := vm.chargeFuel(1); err != nil {
		return err
	}
	seen[root] = true
	for _, dep := range root.depOrder {
		if err := vm.collectUnlinked(dep, seen, out, depth+1); err != nil {
			return err
		}
	}
	if root.state == modStateUnlinked {
		*out = append(*out, root)
	}
	return nil
}

// instantiateModuleGraph links all unlinked modules reachable from root:
// allocates live-binding KindBoxCells, resolves re-export chains, links imports
// to shared KindBoxCells, builds sorted Module namespace objects, and hoists
// top-level function declarations for cyclic call support.
func (vm *VM) instantiateModuleGraph(root *moduleRecord) error {
	var unlinked []*moduleRecord
	if err := vm.collectUnlinked(root, make(map[*moduleRecord]bool), &unlinked, 0); err != nil {
		return err
	}
	if len(unlinked) == 0 {
		return nil
	}

	// Pass A: Allocate locals, own KindBoxCells for non-import captured slots,
	// local export boxes, and empty null-prototype Module namespace objects.
	for _, m := range unlinked {
		if m.unit != nil {
			proto := m.unit.Main
			importSlots := make(map[uint16]bool)
			if m.unit.Module != nil {
				for _, imp := range m.unit.Module.Imports {
					if imp.Kind != compiler.ImportSideEffect {
						importSlots[imp.LocalSlot] = true
					}
				}
			}

			if proto.LocalCount > 0 {
				m.locals = make([]value.Value, proto.LocalCount)
				for i := 0; i < int(proto.LocalCount); i++ {
					if i < len(proto.LocalTDZ) && proto.LocalTDZ[i] {
						m.locals[i] = value.TDZ()
					} else {
						m.locals[i] = value.Undefined()
					}
				}
				for slot, captured := range proto.CapturedLocals {
					if !captured || slot >= len(m.locals) || importSlots[uint16(slot)] {
						continue
					}
					boxOff, err := vm.allocBoxCell(m.locals[slot])
					if err != nil {
						return err
					}
					m.locals[slot] = value.InternalRef(boxOff)
				}
			}

			if m.unit.Module != nil {
				for _, exp := range m.unit.Module.Exports {
					if exp.Kind == compiler.ExportLocal && !importSlots[exp.LocalSlot] {
						boxVal := m.locals[exp.LocalSlot]
						m.addExportBox(exp.ExportName, boxVal.RefOffset())
					}
				}
			}
		}

		nsOff, err := vm.allocObject(arena.NullOffset)
		if err != nil {
			return err
		}
		m.nsObjOff = nsOff
		nsBoxOff, err := vm.allocBoxCell(value.ObjectRef(m.nsObjOff))
		if err != nil {
			return err
		}
		m.nsBoxOff = nsBoxOff

		// Define non-writable, non-enumerable, non-configurable [Symbol.toStringTag] = "Module".
		tagSym := vm.getWellKnown(wkSymToStringTag)
		if tagSym != arena.NullOffset {
			uTag := vm.pinOff(&tagSym)
			modTagAtom, err := vm.internString("Module")
			if err != nil {
				uTag()
				return err
			}
			err = vm.objectDefineProp(m.nsObjOff, tagSym, value.StringRef(modTagAtom), arena.PropFlagLive)
			uTag()
			if err != nil {
				return err
			}
		}
	}

	// Pass B: Resolve re-exports (including `import { x } from "a"; export { x };`,
	// `import source x from "..."; export { x };`, ExportReexport, ExportStarAs, ExportStar).
	for _, m := range unlinked {
		if m.unit == nil || m.unit.Module == nil {
			continue
		}
		for _, exp := range m.unit.Module.Exports {
			switch exp.Kind {
			case compiler.ExportLocal:
				if _, ok := m.exportBoxes[exp.ExportName]; ok {
					continue
				}
				boxOff, status, err := vm.resolveExportBox(m, exp.ExportName, make(map[resolveKey]bool))
				if err != nil {
					return err
				}
				if status != exportResolved {
					return vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not provide an export named %q", m.id, exp.ExportName))
				}
				m.addExportBox(exp.ExportName, boxOff)
			case compiler.ExportReexport:
				target := m.depForReq(exp.ReqIdx, exp.Specifier)
				boxOff, status, err := vm.resolveExportBox(target, exp.ImportName, make(map[resolveKey]bool))
				if err != nil {
					return err
				}
				if status != exportResolved {
					return vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not provide an export named %q", target.id, exp.ImportName))
				}
				m.addExportBox(exp.ExportName, boxOff)
			case compiler.ExportStarAs:
				target := m.depForReq(exp.ReqIdx, exp.Specifier)
				m.addExportBox(exp.ExportName, target.nsBoxOff)
			}
		}
	}
	// Resolve `export * from "spec"` after explicit local/named re-exports so local exports take precedence.
	// When two `export *` sources provide different bindings for the same non-default name,
	// treat the name as ambiguous and do not bind either.
	for _, m := range unlinked {
		if m.unit == nil || m.unit.Module == nil {
			continue
		}
		starBindings := make(map[string]uint32)
		ambiguous := make(map[string]bool)
		for _, exp := range m.unit.Module.Exports {
			if exp.Kind != compiler.ExportStar {
				continue
			}
			target := m.depForReq(exp.ReqIdx, exp.Specifier)
			names, err := vm.collectExportNames(target, make(map[*moduleRecord]bool), 0)
			if err != nil {
				return err
			}
			for _, name := range names {
				if name == "default" {
					continue
				}
				if _, exists := m.exportBoxes[name]; exists {
					continue
				}
				if ambiguous[name] {
					continue
				}
				boxOff, status, err := vm.resolveExportBox(target, name, make(map[resolveKey]bool))
				if err != nil {
					return err
				}
				if status == exportAmbiguous {
					ambiguous[name] = true
					delete(starBindings, name)
					continue
				}
				if status == exportUnresolved {
					continue
				}
				if prev, seen := starBindings[name]; seen {
					if prev != boxOff {
						ambiguous[name] = true
						delete(starBindings, name)
					}
				} else {
					starBindings[name] = boxOff
				}
			}
		}
		if len(starBindings) > 0 {
			starNames := make([]string, 0, len(starBindings))
			for name := range starBindings {
				starNames = append(starNames, name)
			}
			sort.Strings(starNames)
			for _, name := range starNames {
				m.addExportBox(name, starBindings[name])
			}
		}
	}

	// Pass C: Link imports to shared KindBoxCells, define sorted live namespace getters,
	// and hoist top-level function declarations.
	for _, m := range unlinked {
		if m.unit != nil && m.unit.Module != nil {
			for _, imp := range m.unit.Module.Imports {
				switch imp.Kind {
				case compiler.ImportSideEffect:
					continue
				case compiler.ImportSource:
					target := m.depForReq(imp.ReqIdx, imp.Specifier)
					if target == nil || target.sourceBoxOff == arena.NullOffset {
						return vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not have a source phase representation", imp.Specifier))
					}
					m.locals[imp.LocalSlot] = value.InternalRef(target.sourceBoxOff)
				case compiler.ImportNamespace:
					target := m.depForReq(imp.ReqIdx, imp.Specifier)
					if imp.IsDeferred {
						dnsBoxOff, err := vm.ensureDeferredNamespaceBox(target)
						if err != nil {
							return err
						}
						m.locals[imp.LocalSlot] = value.InternalRef(dnsBoxOff)
					} else {
						m.locals[imp.LocalSlot] = value.InternalRef(target.nsBoxOff)
					}
				case compiler.ImportNamed:
					target := m.depForReq(imp.ReqIdx, imp.Specifier)
					boxOff, status, err := vm.resolveExportBox(target, imp.ImportName, make(map[resolveKey]bool))
					if err != nil {
						return err
					}
					if status != exportResolved {
						return vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not provide an export named %q", target.id, imp.ImportName))
					}
					m.locals[imp.LocalSlot] = value.InternalRef(boxOff)
				}
			}
		}

		// Populate Module namespace object with sorted live-binding getters.
		exportNames := make([]string, 0, len(m.exportBoxes))
		for k := range m.exportBoxes {
			exportNames = append(exportNames, k)
		}
		sort.Strings(exportNames)
		for _, name := range exportNames {
			boxOff := m.exportBoxes[name]
			gIdx := len(vm.modBoxGetters)
			vm.modBoxGetters = append(vm.modBoxGetters, boxOff)
			exportName := name
			getterOff, err := vm.registerNative("get "+exportName, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
				bOff := vm.modBoxGetters[gIdx]
				v := vm.arena.BoxGet(bOff)
				if v.IsTDZ() {
					return value.Undefined(), vm.throwNewError("ReferenceError", fmt.Sprintf("Cannot access '%s' before initialization", exportName))
				}
				return v, nil
			})
			if err != nil {
				return err
			}
			uGet := vm.pinOff(&getterOff)
			accOff, err := vm.allocAccessor(getterOff, arena.NullOffset)
			uGet()
			if err != nil {
				return err
			}
			uAcc := vm.pinOff(&accOff)
			keyAtom, err := vm.internString(exportName)
			if err != nil {
				uAcc()
				return err
			}
			err = vm.objectDefineProp(m.nsObjOff, keyAtom, value.InternalRef(accOff), arena.PropFlagAccessor|arena.PropFlagEnumerable)
			uAcc()
			if err != nil {
				return err
			}
		}
		// Module namespace objects are non-extensible per ECMAScript spec.
		if err := vm.objectSetName(m.nsObjOff, slotNonExtensible, value.Bool(true)); err != nil {
			return err
		}
		vm.hasNonExtensible = true

		// Pre-instantiate top-level hoisted function declarations so cyclic modules can call them.
		if m.unit != nil && m.unit.Module != nil {
			for _, hf := range m.unit.Module.HoistedFuncs {
				closVal, err := vm.allocModuleHoistedClosure(m, hf.ChildIdx)
				if err != nil {
					return err
				}
				slot := int(hf.LocalSlot)
				if slot < len(m.locals) {
					if slot < len(m.unit.Main.CapturedLocals) && m.unit.Main.CapturedLocals[slot] {
						vm.arena.BoxSet(m.locals[slot].RefOffset(), closVal)
					} else {
						m.locals[slot] = closVal
					}
				}
			}
		}

		m.state = modStateLinked
	}

	return nil
}

type resolveKey struct {
	mod  *moduleRecord
	name string
}

type exportResolution uint8

const (
	exportUnresolved exportResolution = iota
	exportResolved
	exportAmbiguous
)

func (vm *VM) resolveExportBox(m *moduleRecord, exportName string, visited map[resolveKey]bool) (uint32, exportResolution, error) {
	return vm.resolveExportBoxAt(m, exportName, visited, 0)
}

func (vm *VM) resolveExportBoxAt(m *moduleRecord, exportName string, visited map[resolveKey]bool, depth int) (uint32, exportResolution, error) {
	if depth >= maxModuleGraphDepth || len(visited) >= maxModuleGraphModules {
		return arena.NullOffset, exportUnresolved, errModuleGraphLimit
	}
	if err := vm.chargeFuel(1); err != nil {
		return arena.NullOffset, exportUnresolved, err
	}
	if m == nil {
		return arena.NullOffset, exportUnresolved, nil
	}
	key := resolveKey{mod: m, name: exportName}
	if visited[key] {
		return arena.NullOffset, exportUnresolved, nil
	}
	visited[key] = true
	if boxOff, ok := m.exportBoxes[exportName]; ok {
		return boxOff, exportResolved, nil
	}
	if m.unit == nil || m.unit.Module == nil {
		return arena.NullOffset, exportUnresolved, nil
	}
	for _, exp := range m.unit.Module.Exports {
		if exp.Kind == compiler.ExportLocal && exp.ExportName == exportName {
			// Handle `import { x } from "dep"; export { x };` and `import source x from "..."; export { x };`
			for _, imp := range m.unit.Module.Imports {
				if imp.LocalName == exp.LocalName {
					if imp.Kind == compiler.ImportNamed {
						return vm.resolveExportBoxAt(m.depForReq(imp.ReqIdx, imp.Specifier), imp.ImportName, visited, depth+1)
					}
					if imp.Kind == compiler.ImportSource {
						target := m.depForReq(imp.ReqIdx, imp.Specifier)
						if target == nil || target.sourceBoxOff == arena.NullOffset {
							return arena.NullOffset, exportUnresolved, vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not have a source phase representation", imp.Specifier))
						}
						m.addExportBox(exportName, target.sourceBoxOff)
						return target.sourceBoxOff, exportResolved, nil
					}
					if imp.Kind == compiler.ImportNamespace {
						target := m.depForReq(imp.ReqIdx, imp.Specifier)
						if imp.IsDeferred {
							dnsBoxOff, err := vm.ensureDeferredNamespaceBox(target)
							if err != nil {
								return arena.NullOffset, exportUnresolved, err
							}
							m.addExportBox(exportName, dnsBoxOff)
							return dnsBoxOff, exportResolved, nil
						}
						m.addExportBox(exportName, target.nsBoxOff)
						return target.nsBoxOff, exportResolved, nil
					}
				}
			}
		}
		if exp.Kind == compiler.ExportReexport && exp.ExportName == exportName {
			return vm.resolveExportBoxAt(m.depForReq(exp.ReqIdx, exp.Specifier), exp.ImportName, visited, depth+1)
		}
		if exp.Kind == compiler.ExportStarAs && exp.ExportName == exportName {
			target := m.depForReq(exp.ReqIdx, exp.Specifier)
			m.addExportBox(exportName, target.nsBoxOff)
			return target.nsBoxOff, exportResolved, nil
		}
	}
	if exportName != "default" {
		var starOff uint32
		found := false
		for _, exp := range m.unit.Module.Exports {
			if exp.Kind == compiler.ExportStar {
				// ResolveExport shares its resolve set across star branches: a previously
				// explored binding has already contributed to an earlier branch.
				boxOff, status, err := vm.resolveExportBoxAt(m.depForReq(exp.ReqIdx, exp.Specifier), exportName, visited, depth+1)
				if err != nil {
					return arena.NullOffset, exportUnresolved, err
				}
				if status == exportAmbiguous {
					return arena.NullOffset, exportAmbiguous, nil
				}
				if status == exportResolved {
					if found && starOff != boxOff {
						// Ambiguous export * resolution.
						return arena.NullOffset, exportAmbiguous, nil
					}
					starOff = boxOff
					found = true
				}
			}
		}
		if found {
			return starOff, exportResolved, nil
		}
	}
	return arena.NullOffset, exportUnresolved, nil
}

func (vm *VM) collectExportNames(m *moduleRecord, visited map[*moduleRecord]bool, depth int) ([]string, error) {
	if m == nil || visited[m] {
		return nil, nil
	}
	if depth >= maxModuleGraphDepth || len(visited) >= maxModuleGraphModules {
		return nil, errModuleGraphLimit
	}
	if err := vm.chargeFuel(1); err != nil {
		return nil, err
	}
	visited[m] = true
	seen := make(map[string]bool)
	var out []string
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for k := range m.exportBoxes {
		add(k)
	}
	if m.unit != nil && m.unit.Module != nil {
		for _, exp := range m.unit.Module.Exports {
			switch exp.Kind {
			case compiler.ExportLocal, compiler.ExportReexport, compiler.ExportStarAs:
				add(exp.ExportName)
			case compiler.ExportStar:
				names, err := vm.collectExportNames(m.depForReq(exp.ReqIdx, exp.Specifier), visited, depth+1)
				if err != nil {
					return nil, err
				}
				for _, name := range names {
					if name != "default" {
						add(name)
					}
				}
			}
		}
	}
	return out, nil
}

func (vm *VM) allocModuleHoistedClosure(m *moduleRecord, childIdx uint16) (value.Value, error) {
	if int(childIdx) >= len(m.unit.Main.ChildFuncs) {
		return value.Undefined(), nil
	}
	childProto := m.unit.Main.ChildFuncs[childIdx]
	childProtoID := uint16(m.protoBaseID + childProto.ProtoID)
	tmplOff := vm.getTemplateOff(childProtoID)
	uvCount := uint32(len(childProto.Upvalues))
	extraThis := childProto.IsArrow
	arrLen := uvCount
	if extraThis {
		arrLen++
	}
	var uvArrOff uint32 = arena.NullOffset
	if arrLen > 0 {
		var err error
		uvArrOff, err = vm.allocValueArray(arrLen)
		if err != nil {
			return value.Undefined(), err
		}
		for i, desc := range childProto.Upvalues {
			if desc.IsLocal && int(desc.Index) < len(m.locals) {
				vm.arena.ValueArraySet(uvArrOff, uint32(i), m.locals[desc.Index])
			}
		}
		if extraThis {
			vm.arena.ValueArraySet(uvArrOff, uvCount, value.Undefined())
		}
	}
	uUv := vm.pinOff(&uvArrOff)
	tmplOff = vm.getTemplateOff(childProtoID)
	fnProto := vm.arena.GetRoot(arena.RootFunctionProto)
	closOff, err := vm.allocClosure(tmplOff, uvArrOff, fnProto)
	uUv()
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(closOff), nil
}

func (vm *VM) recordModuleEvalError(m *moduleRecord, err error) {
	m.state = modStateError
	m.asyncEval = false
	var sig jsThrowSignal
	var re *RuntimeError
	switch {
	case errors.As(err, &sig):
		m.evalErrVal = sig.val
		m.hasErrVal = true
	case errors.As(err, &re) && (re.Thrown != 0 || re.Message == "0" || (re.Name == "" && re.Message == "")):
		m.evalErrVal = re.Thrown
		m.hasErrVal = true
	default:
		m.evalErr = err
	}
}

func (m *moduleRecord) savedEvalError() error {
	if m.hasErrVal {
		return jsThrowSignal{val: m.evalErrVal}
	}
	return m.evalErr
}

func (vm *VM) errorToJSValue(e error) (value.Value, error) {
	if isFatalVMError(e) {
		return value.Undefined(), e
	}
	var sig jsThrowSignal
	var re *RuntimeError
	switch {
	case errors.As(e, &sig):
		return sig.val, nil
	case errors.As(e, &re):
		if re.Thrown != 0 || re.Message == "0" || (re.Name == "" && re.Message == "") {
			return re.Thrown, nil
		}
		kind := re.Name
		if kind == "" {
			kind = "Error"
		}
		return vm.newErrorObject(kind, re.Message)
	case errors.Is(e, libcm.ErrSyntax):
		return vm.newErrorObject("SyntaxError", e.Error())
	default:
		return vm.newErrorObject("Error", e.Error())
	}
}

func (vm *VM) executeSyncModule(m *moduleRecord) (value.Value, error) {
	if m.unit == nil {
		m.evalResult = value.Undefined()
		return value.Undefined(), nil
	}
	tmplOff := vm.getTemplateOff(m.protoID)
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
	m.constsOff = constsOff

	locals := m.locals
	m.locals = nil
	stopDepth := len(vm.frames)
	baseSP := len(vm.stack)
	frame := callFrame{
		proto:       m.unit.Main,
		protoBaseID: m.protoBaseID,
		closureOff:  arena.NullOffset,
		constsOff:   m.constsOff,
		pc:          0,
		baseSP:      baseSP,
		baseLP:      -1,
		thisVal:     value.Undefined(),
		locals:      locals,
		suspendID:   -1,
	}
	vm.frames = append(vm.frames, frame)
	res, err := vm.runLoop(stopDepth)
	if err != nil {
		if len(vm.frames) > stopDepth {
			vm.popFramesTo(stopDepth)
		}
		if len(vm.stack) > baseSP {
			vm.stack = vm.stack[:baseSP]
		}
		for len(vm.tryStack) > 0 && vm.tryStack[len(vm.tryStack)-1].frameIdx >= stopDepth {
			vm.tryStack = vm.tryStack[:len(vm.tryStack)-1]
		}
		for len(vm.pending) > 0 && vm.pending[len(vm.pending)-1].frameIdx >= stopDepth {
			vm.pending = vm.pending[:len(vm.pending)-1]
		}
		return value.Undefined(), err
	}
	m.evalResult = res
	return res, nil
}

func (vm *VM) executeAsyncModule(m *moduleRecord) error {
	tmplOff := vm.getTemplateOff(m.protoID)
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
	m.constsOff = constsOff

	locals := m.locals
	m.locals = nil
	savedVals := len(vm.pinnedVals)
	for i := range locals {
		vm.pinnedVals = append(vm.pinnedVals, &locals[i])
	}
	prevFrames := len(vm.frames)
	bodyPID, err := vm.startAsyncFrame(m.unit.Main, m.protoID, m.protoBaseID, arena.NullOffset, m.constsOff, value.Undefined(), nil)
	vm.pinnedVals = vm.pinnedVals[:savedVals]
	if err != nil {
		return err
	}
	if len(vm.frames) <= prevFrames {
		vm.attachReaction(bodyPID, promiseReaction{
			kind:      reactModuleEval,
			moduleRef: m,
		})
		return nil
	}
	f := &vm.frames[len(vm.frames)-1]
	if f.baseLP >= 0 {
		vm.localsBuf = vm.localsBuf[:f.baseLP]
		f.baseLP = -1
	}
	f.locals = locals
	if f.suspendID >= 0 && int(f.suspendID) < len(vm.suspended) {
		if err := vm.chargeFrameLocals(len(vm.localsBuf)+len(locals), len(locals)); err != nil {
			return err
		}
		vm.setSuspendedLocals(vm.suspended[f.suspendID], locals)
	}

	vm.attachReaction(bodyPID, promiseReaction{
		kind:      reactModuleEval,
		moduleRef: m,
	})

	stopDepth := prevFrames
	_, err = vm.runLoop(stopDepth)
	if err != nil {
		var settled asyncSettledSignal
		if errors.As(err, &settled) {
			return nil
		}
		return err
	}
	return nil
}

func (vm *VM) handleModuleEvalReaction(m *moduleRecord, state promiseState, val value.Value) error {
	if m == nil {
		return nil
	}
	if state == promiseRejected {
		vm.asyncModuleExecutionRejected(m, val)
		return nil
	}
	return vm.asyncModuleExecutionFulfilled(m, val)
}

func (vm *VM) asyncModuleExecutionFulfilled(m *moduleRecord, res value.Value) error {
	if m.state == modStateError {
		return nil
	}
	m.state = modStateEvaluated
	m.asyncEval = false
	m.evalResult = res
	m.locals = nil
	if m.topLevelPromiseID >= 0 {
		vm.fulfillPromise(m.topLevelPromiseID, res)
	}

	var execList []*moduleRecord
	gatherAvailableAncestors(m, &execList, make(map[*moduleRecord]bool))
	sort.Slice(execList, func(i, j int) bool {
		return execList[i].asyncEvalOrder < execList[j].asyncEvalOrder
	})

	for _, anc := range execList {
		if anc.state == modStateError {
			continue
		}
		if anc.hasTLA {
			if err := vm.executeAsyncModule(anc); err != nil {
				return err
			}
		} else {
			ancRes, err := vm.executeSyncModule(anc)
			if err != nil {
				if isFatalVMError(err) {
					return err
				}
				reason, err2 := vm.errorToJSValue(err)
				if err2 != nil {
					return err2
				}
				vm.asyncModuleExecutionRejected(anc, reason)
			} else {
				anc.state = modStateEvaluated
				anc.asyncEval = false
				anc.locals = nil
				if anc.topLevelPromiseID >= 0 {
					vm.fulfillPromise(anc.topLevelPromiseID, ancRes)
				}
			}
		}
	}
	return nil
}

func (vm *VM) asyncModuleExecutionRejected(m *moduleRecord, reason value.Value) {
	if m.state == modStateError {
		return
	}
	m.state = modStateError
	m.asyncEval = false
	m.evalErrVal = reason
	m.hasErrVal = true
	m.locals = nil
	if m.topLevelPromiseID >= 0 {
		vm.rejectPromise(m.topLevelPromiseID, reason)
	}
	for _, parent := range m.asyncParents {
		vm.asyncModuleExecutionRejected(parent, reason)
	}
}

func gatherAvailableAncestors(m *moduleRecord, execList *[]*moduleRecord, seen map[*moduleRecord]bool) {
	for _, parent := range m.asyncParents {
		if seen[parent] {
			continue
		}
		if parent.cycleRoot != nil && parent.cycleRoot.state == modStateError {
			continue
		}
		if parent.state == modStateError {
			continue
		}
		parent.pendingAsyncDeps--
		if parent.pendingAsyncDeps == 0 {
			seen[parent] = true
			*execList = append(*execList, parent)
			if !parent.hasTLA {
				gatherAvailableAncestors(parent, execList, seen)
			}
		}
	}
}

// evaluateModuleAsync implements ES2022 Cyclic Module Record Evaluate() and returns
// the Promise ID representing module completion (already settled for synchronous modules).
func (vm *VM) evaluateModuleAsync(root *moduleRecord) (int32, error) {
	if root.state == modStateEvaluatingAsync || root.state == modStateEvaluated || root.state == modStateError {
		if root.cycleRoot != nil {
			root = root.cycleRoot
		}
		if root.topLevelPromiseID >= 0 {
			return root.topLevelPromiseID, nil
		}
		pid, _, err := vm.newPromise()
		if err != nil {
			return -1, err
		}
		root.topLevelPromiseID = pid
		if root.state == modStateError {
			reason, err2 := vm.errorToJSValue(root.savedEvalError())
			if err2 != nil {
				return -1, err2
			}
			vm.rejectPromise(pid, reason)
		} else if root.state == modStateEvaluated {
			vm.fulfillPromise(pid, value.Undefined())
		}
		return pid, nil
	}

	pid, _, err := vm.newPromise()
	if err != nil {
		return -1, err
	}
	root.topLevelPromiseID = pid

	var stack []*moduleRecord
	_, evalErr := vm.innerModuleEvaluation(root, &stack, 0, 0)
	if evalErr != nil {
		for _, m := range stack {
			vm.recordModuleEvalError(m, evalErr)
			m.cycleRoot = root
			m.locals = nil
		}
		if root.state != modStateError {
			vm.recordModuleEvalError(root, evalErr)
		}
		if isFatalVMError(evalErr) {
			return -1, evalErr
		}
		reason, err2 := vm.errorToJSValue(evalErr)
		if err2 != nil {
			return -1, err2
		}
		vm.rejectPromise(pid, reason)
		return pid, nil
	}

	if !root.asyncEval {
		vm.fulfillPromise(pid, root.evalResult)
	}
	return pid, nil
}

func (vm *VM) innerModuleEvaluation(m *moduleRecord, stack *[]*moduleRecord, index, depth int) (int, error) {
	switch m.state {
	case modStateEvaluated:
		return index, nil
	case modStateError:
		return index, m.savedEvalError()
	case modStateEvaluating, modStateEvaluatingAsync:
		return index, nil
	}

	if depth >= maxModuleGraphDepth || index >= maxModuleGraphModules {
		return index, errModuleGraphLimit
	}
	if err := vm.chargeFuel(1); err != nil {
		return index, err
	}
	m.state = modStateEvaluating
	m.dfsIndex = index
	m.dfsAncestorIndex = index
	index++
	m.pendingAsyncDeps = 0
	*stack = append(*stack, m)

	var evaluationList []*moduleRecord
	if m.unit != nil && m.unit.Module != nil && len(m.unit.Module.Requests) > 0 {
		seenEval := make(map[*moduleRecord]bool)
		var seenDeferred map[*moduleRecord]bool
		for i, req := range m.unit.Module.Requests {
			if req.Phase == compiler.ImportPhaseSource {
				continue
			}
			dep := m.depForReq(i, req.Specifier)
			if dep == nil {
				continue
			}
			if req.IsDeferred || req.Phase == compiler.ImportPhaseDefer {
				if seenDeferred == nil {
					seenDeferred = make(map[*moduleRecord]bool)
				}
				if err := vm.gatherAsynchronousTransitiveDependencies(dep, seenDeferred, &evaluationList, seenEval, 0); err != nil {
					return index, err
				}
			} else if !seenEval[dep] {
				seenEval[dep] = true
				evaluationList = append(evaluationList, dep)
			}
		}
	} else {
		evaluationList = m.depOrder
	}

	for _, dep := range evaluationList {
		var err error
		index, err = vm.innerModuleEvaluation(dep, stack, index, depth+1)
		if err != nil {
			return index, err
		}
		if dep.state == modStateEvaluating {
			if dep.dfsAncestorIndex < m.dfsAncestorIndex {
				m.dfsAncestorIndex = dep.dfsAncestorIndex
			}
		} else {
			if dep.cycleRoot != nil {
				dep = dep.cycleRoot
			}
			if dep.state == modStateError {
				return index, dep.savedEvalError()
			}
		}
		if dep.asyncEval {
			m.pendingAsyncDeps++
			dep.asyncParents = append(dep.asyncParents, m)
		}
	}

	if m.pendingAsyncDeps > 0 || m.hasTLA {
		m.asyncEval = true
		vm.nextAsyncEvalOrder++
		m.asyncEvalOrder = vm.nextAsyncEvalOrder
		if m.pendingAsyncDeps == 0 {
			if err := vm.executeAsyncModule(m); err != nil {
				return index, err
			}
		}
	} else {
		if _, err := vm.executeSyncModule(m); err != nil {
			return index, err
		}
	}

	if m.dfsAncestorIndex == m.dfsIndex {
		for {
			n := len(*stack) - 1
			req := (*stack)[n]
			*stack = (*stack)[:n]
			if !req.asyncEval {
				req.state = modStateEvaluated
			} else {
				req.state = modStateEvaluatingAsync
			}
			req.cycleRoot = m
			if req == m {
				break
			}
		}
	}
	return index, nil
}

// prepareEntryModule loads, instantiates, and initiates ES2022 evaluation of a
// top-level entry module and its static dependency graph, returning the top-level
// evaluation Promise ID.
func (vm *VM) prepareEntryModule(unit *compiler.CompiledUnit, protoID uint16, protoBaseID uint32, constsOff uint32) (int32, error) {
	if vm.moduleResolver == nil && vm.moduleSourceResolver == nil {
		errObj, err := vm.newErrorObject("Error", "ES modules require a host-injected ModuleResolver")
		if err != nil {
			return -1, err
		}
		return -1, vm.makeRuntimeError(errObj)
	}
	if len(vm.modList) >= maxModuleGraphModules {
		return -1, errModuleGraphLimit
	}
	start := len(vm.modList)
	referrer := unit.Filename
	if referrer != "" && unit.Main.ModuleID != referrer {
		vm.setProtoBaseModuleID(protoBaseID, referrer)
	}

	entryMod := &moduleRecord{
		id:                referrer,
		kind:              modKindJS,
		unit:              unit,
		protoID:           protoID,
		protoBaseID:       protoBaseID,
		constsOff:         constsOff,
		state:             modStateUnlinked,
		deps:              make(map[string]*moduleRecord),
		exportBoxes:       make(map[string]uint32),
		exportBoxIdx:      make(map[string]int),
		nsObjOff:          arena.NullOffset,
		nsBoxOff:          arena.NullOffset,
		deferredNsObjOff:  arena.NullOffset,
		deferredNsBoxOff:  arena.NullOffset,
		sourceObjOff:      arena.NullOffset,
		sourceBoxOff:      arena.NullOffset,
		metaObjOff:        arena.NullOffset,
		evalErrVal:        value.Undefined(),
		evalResult:        value.Undefined(),
		hasTLA:            (unit.Module != nil && unit.Module.HasTLA) || unit.Main.IsAsync,
		topLevelPromiseID: -1,
	}
	// Register entryMod in vm.modules so cyclic imports back to the entry module
	// resolve to the same record instead of recompiling a duplicate.
	entryKey := moduleCacheKey{id: referrer, kind: modKindJS}
	previous := vm.modules[entryKey]
	if referrer != "" {
		if vm.modules == nil {
			vm.modules = make(map[moduleCacheKey]*moduleRecord)
		}
		vm.modules[entryKey] = entryMod
	}
	vm.modList = append(vm.modList, entryMod)

	if unit.Module != nil && len(unit.Module.Requests) > 0 {
		entryMod.reqDeps = make([]*moduleRecord, len(unit.Module.Requests))
		seenDep := make(map[*moduleRecord]bool, len(unit.Module.Requests))
		for i, req := range unit.Module.Requests {
			depMod, err := vm.loadModuleGraphAt(req.Specifier, referrer, req.Phase, req.Attributes, 1)
			if err != nil {
				vm.rollbackModuleLoad(start)
				if previous != nil {
					vm.modules[entryKey] = previous
				}
				var sig jsThrowSignal
				if errors.As(err, &sig) {
					return -1, vm.makeRuntimeError(sig.val)
				}
				return -1, err
			}
			entryMod.reqDeps[i] = depMod
			if _, exists := entryMod.deps[req.Specifier]; !exists {
				entryMod.deps[req.Specifier] = depMod
			}
			if req.Phase != compiler.ImportPhaseSource && !seenDep[depMod] {
				seenDep[depMod] = true
				entryMod.depOrder = append(entryMod.depOrder, depMod)
			}
		}
	}

	if err := vm.instantiateModuleGraph(entryMod); err != nil {
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			return -1, vm.makeRuntimeError(sig.val)
		}
		return -1, err
	}

	evalPID, err := vm.evaluateModuleAsync(entryMod)
	if err != nil {
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			return -1, vm.makeRuntimeError(sig.val)
		}
		return -1, err
	}

	return evalPID, nil
}

// opImportCall executes `import(spec, opts)`, `import.defer(spec, opts)`, or
// `import.source(spec, opts)` per ES262 EvaluateImportCall and returns a Promise.
func (vm *VM) opImportCall(specVal, optsVal value.Value, referrer string, phase compiler.ImportPhase) (value.Value, error) {
	uSpec := vm.pinVal(&specVal)
	defer uSpec()
	uOpts := vm.pinVal(&optsVal)
	defer uOpts()

	pid, pVal, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	uP := vm.pinVal(&pVal)
	defer uP()

	rejectErr := func(e error) (value.Value, error) {
		if isFatalVMError(e) {
			return value.Undefined(), e
		}
		reason, err2 := vm.errorToJSValue(e)
		if err2 != nil {
			return value.Undefined(), err2
		}
		vm.rejectPromise(pid, reason)
		return pVal, nil
	}

	specStr, err := vm.toStringVal(specVal)
	if err != nil {
		return rejectErr(err)
	}
	attrs, err := vm.extractImportAttributes(optsVal)
	if err != nil {
		return rejectErr(err)
	}

	if phase == compiler.ImportPhaseSource {
		if vm.moduleResolver == nil && vm.moduleSourceResolver == nil {
			errVal, err2 := vm.newErrorObject("TypeError", "ES dynamic import.source() requires a host-injected ModuleResolver or ModuleSourceResolver")
			if err2 != nil {
				return value.Undefined(), err2
			}
			vm.rejectPromise(pid, errVal)
			return pVal, nil
		}
	} else if vm.moduleResolver == nil {
		msg := "ES dynamic import() requires a host-injected ModuleResolver"
		if phase == compiler.ImportPhaseDefer {
			msg = "ES dynamic import.defer() requires a host-injected ModuleResolver"
		}
		errVal, err2 := vm.newErrorObject("TypeError", msg)
		if err2 != nil {
			return value.Undefined(), err2
		}
		vm.rejectPromise(pid, errVal)
		return pVal, nil
	}

	vm.enqueueMicrotask(microtask{
		kind:        mtImportDynamic,
		promiseID:   pid,
		specStr:     specStr,
		referrer:    referrer,
		importPhase: phase,
		importAttrs: attrs,
	})
	return pVal, nil
}

func (vm *VM) finishImportDynamic(pid int32, specStr, referrer string, attrs []compiler.ImportAttribute) error {
	rejectErr := func(e error) error {
		if isFatalVMError(e) {
			return e
		}
		reason, err2 := vm.errorToJSValue(e)
		if err2 != nil {
			return err2
		}
		vm.rejectPromise(pid, reason)
		return nil
	}

	mod, err := vm.loadModuleGraph(specStr, referrer, compiler.ImportPhaseEval, attrs)
	if err != nil {
		return rejectErr(err)
	}
	if err := vm.instantiateModuleGraph(mod); err != nil {
		return rejectErr(err)
	}
	evalPID, err := vm.evaluateModuleAsync(mod)
	if err != nil {
		return rejectErr(err)
	}

	vm.attachReaction(evalPID, promiseReaction{
		kind:      reactImportDynamic,
		childPID:  pid,
		moduleRef: mod,
	})
	return nil
}

func (vm *VM) finishImportSource(pid int32, specStr, referrer string, attrs []compiler.ImportAttribute) error {
	rejectErr := func(e error) error {
		if isFatalVMError(e) {
			return e
		}
		reason, err2 := vm.errorToJSValue(e)
		if err2 != nil {
			return err2
		}
		vm.rejectPromise(pid, reason)
		return nil
	}

	mod, err := vm.loadModuleGraph(specStr, referrer, compiler.ImportPhaseSource, attrs)
	if err != nil {
		return rejectErr(err)
	}
	if mod == nil || mod.sourceObjOff == arena.NullOffset {
		return rejectErr(vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not have a source phase representation", specStr)))
	}
	vm.fulfillPromise(pid, value.ObjectRef(mod.sourceObjOff))
	return nil
}

func isModuleSCCEvaluated(m *moduleRecord) bool {
	if m == nil {
		return false
	}
	if m.cycleRoot != nil {
		return m.cycleRoot.state == modStateEvaluated
	}
	return m.state == modStateEvaluated
}

func (vm *VM) gatherAsynchronousTransitiveDependencies(m *moduleRecord, seen map[*moduleRecord]bool, out *[]*moduleRecord, inOut map[*moduleRecord]bool, depth int) error {
	if m == nil || seen[m] {
		return nil
	}
	if depth >= maxModuleGraphDepth || len(seen) >= maxModuleGraphModules {
		return errModuleGraphLimit
	}
	if err := vm.chargeFuel(1); err != nil {
		return err
	}
	seen[m] = true
	if m.state == modStateEvaluating || isModuleSCCEvaluated(m) {
		return nil
	}
	if m.hasTLA {
		if !inOut[m] {
			inOut[m] = true
			*out = append(*out, m)
		}
		return nil
	}
	for _, dep := range m.depOrder {
		if err := vm.gatherAsynchronousTransitiveDependencies(dep, seen, out, inOut, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func readyForSyncExecution(m *moduleRecord, seen map[*moduleRecord]bool) bool {
	if m == nil || seen[m] {
		return true
	}
	seen[m] = true
	if isModuleSCCEvaluated(m) {
		return true
	}
	if m.state == modStateError || (m.cycleRoot != nil && m.cycleRoot.state == modStateError) {
		return true
	}
	if m.state == modStateEvaluating || m.state == modStateEvaluatingAsync {
		return false
	}
	if m.cycleRoot != nil && (m.cycleRoot.state == modStateEvaluating || m.cycleRoot.state == modStateEvaluatingAsync) {
		return false
	}
	if m.hasTLA {
		return false
	}
	for _, dep := range m.depOrder {
		if !readyForSyncExecution(dep, seen) {
			return false
		}
	}
	return true
}

func (vm *VM) ensureDeferredNamespaceEvaluation(m *moduleRecord) error {
	if m == nil {
		return nil
	}
	if isModuleSCCEvaluated(m) {
		return nil
	}
	if m.state == modStateError {
		return m.savedEvalError()
	}
	if m.cycleRoot != nil && m.cycleRoot.state == modStateError {
		return m.cycleRoot.savedEvalError()
	}
	if !readyForSyncExecution(m, make(map[*moduleRecord]bool)) {
		return vm.throwNewError("TypeError", fmt.Sprintf("Cannot synchronously evaluate module %q", m.id))
	}
	var stack []*moduleRecord
	_, evalErr := vm.innerModuleEvaluation(m, &stack, 0, 0)
	if evalErr != nil {
		for _, rec := range stack {
			vm.recordModuleEvalError(rec, evalErr)
			rec.cycleRoot = m
			rec.locals = nil
		}
		if m.state != modStateError {
			vm.recordModuleEvalError(m, evalErr)
		}
		return evalErr
	}
	if m.topLevelPromiseID >= 0 && !m.asyncEval {
		vm.fulfillPromise(m.topLevelPromiseID, m.evalResult)
	}
	return nil
}

// opImportDefer executes `import.defer(specifier)` and returns a Promise resolving
// to the target module's deferred namespace object after evaluating any transitive
// top-level-await dependencies.
func (vm *VM) finishImportDefer(pid int32, specStr, referrer string, attrs []compiler.ImportAttribute) error {
	rejectErr := func(e error) error {
		if isFatalVMError(e) {
			return e
		}
		reason, err2 := vm.errorToJSValue(e)
		if err2 != nil {
			return err2
		}
		vm.rejectPromise(pid, reason)
		return nil
	}

	mod, err := vm.loadModuleGraph(specStr, referrer, compiler.ImportPhaseDefer, attrs)
	if err != nil {
		return rejectErr(err)
	}
	if err := vm.instantiateModuleGraph(mod); err != nil {
		return rejectErr(err)
	}
	dnsOff, err := vm.ensureDeferredNamespaceObj(mod)
	if err != nil {
		return err
	}

	var asyncDeps []*moduleRecord
	if err := vm.gatherAsynchronousTransitiveDependencies(mod, make(map[*moduleRecord]bool), &asyncDeps, make(map[*moduleRecord]bool), 0); err != nil {
		return rejectErr(err)
	}
	if len(asyncDeps) == 0 {
		vm.fulfillPromise(pid, value.ObjectRef(dnsOff))
		return nil
	}

	allPID, _, err := vm.newPromise()
	if err != nil {
		return err
	}
	arrOff, err := vm.allocArray(uint32(len(asyncDeps)))
	if err != nil {
		return err
	}
	uArr := vm.pinOff(&arrOff)
	defer uArr()

	comb := &promiseCombinator{
		targetPID:     allPID,
		resultsArrOff: arrOff,
		remaining:     len(asyncDeps),
	}
	for i, dep := range asyncDeps {
		depEvalPID, err := vm.evaluateModuleAsync(dep)
		if err != nil {
			return rejectErr(err)
		}
		vm.attachReaction(depEvalPID, promiseReaction{
			kind:          reactAll,
			combinator:    comb,
			combinatorIdx: uint32(i),
		})
	}

	onFulOff, err := vm.registerNative("", func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		dOff, err := vm.ensureDeferredNamespaceObj(mod)
		if err != nil {
			return value.Undefined(), err
		}
		vm.fulfillPromise(pid, value.ObjectRef(dOff))
		return value.Undefined(), nil
	})
	if err != nil {
		return err
	}
	uFul := vm.pinOff(&onFulOff)
	defer uFul()
	onRejOff, err := vm.registerNative("", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		reason := value.Undefined()
		if len(args) > 0 {
			reason = args[0]
		}
		vm.rejectPromise(pid, reason)
		return value.Undefined(), nil
	})
	if err != nil {
		return err
	}
	uRej := vm.pinOff(&onRejOff)
	defer uRej()

	vm.attachReaction(allPID, promiseReaction{
		kind:        reactThen,
		childPID:    -1,
		onFulfilled: value.ObjectRef(onFulOff),
		onRejected:  value.ObjectRef(onRejOff),
	})
	return nil
}

// ---- Module Namespace Exotic Object & Global Lex Helpers ----

func (m *moduleRecord) sortedExportNames() []string {
	if len(m.exportBoxes) == 0 {
		return nil
	}
	names := make([]string, 0, len(m.exportBoxes))
	for k := range m.exportBoxes {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func (vm *VM) isSymbolLikeNamespaceKey(isDeferred bool, keyAtom uint32) bool {
	ck := vm.arena.CellKindOf(keyAtom)
	if ck == arena.KindSymbol {
		return true
	}
	return isDeferred && ck == arena.KindString && vm.arena.ReadString(keyAtom) == "then"
}

func (vm *VM) moduleNsObjOff(m *moduleRecord, isDeferred bool) uint32 {
	if isDeferred {
		return m.deferredNsObjOff
	}
	return m.nsObjOff
}

func (vm *VM) moduleNsTagString(isDeferred bool) string {
	if isDeferred {
		return "Deferred Module"
	}
	return "Module"
}

func (vm *VM) moduleNsGet(m *moduleRecord, isDeferred bool, keyAtom uint32, receiver value.Value) (value.Value, error) {
	if vm.isSymbolLikeNamespaceKey(isDeferred, keyAtom) {
		nsOff := vm.moduleNsObjOff(m, isDeferred)
		if nsOff != arena.NullOffset {
			if v, fl, ok := vm.arena.ObjectGetEntry(nsOff, keyAtom); ok {
				return vm.resolvePropEntry(receiver, v, fl)
			}
		}
		return value.Undefined(), nil
	}
	if isDeferred {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, keyAtom)
		err := vm.ensureDeferredNamespaceEvaluation(m)
		keyAtom = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			return value.Undefined(), err
		}
	}
	name := vm.toStringNoAlloc(value.StringRef(keyAtom))
	boxOff, ok := m.exportBoxes[name]
	if !ok {
		return value.Undefined(), nil
	}
	v := vm.arena.BoxGet(boxOff)
	if v.IsTDZ() {
		return value.Undefined(), vm.throwNewError("ReferenceError", fmt.Sprintf("Cannot access '%s' before initialization", name))
	}
	return v, nil
}

func (vm *VM) moduleNsHasProperty(m *moduleRecord, isDeferred bool, keyAtom uint32) (bool, error) {
	if vm.isSymbolLikeNamespaceKey(isDeferred, keyAtom) {
		nsOff := vm.moduleNsObjOff(m, isDeferred)
		if nsOff == arena.NullOffset {
			return false, nil
		}
		return vm.arena.ObjectHas(nsOff, keyAtom), nil
	}
	if isDeferred {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, keyAtom)
		err := vm.ensureDeferredNamespaceEvaluation(m)
		keyAtom = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			return false, err
		}
	}
	name := vm.toStringNoAlloc(value.StringRef(keyAtom))
	_, ok := m.exportBoxes[name]
	return ok, nil
}

func (vm *VM) moduleNsGetOwnPropertyDescriptor(m *moduleRecord, isDeferred bool, keyAtom uint32) (value.Value, error) {
	if vm.isSymbolLikeNamespaceKey(isDeferred, keyAtom) {
		tagSym := vm.getWellKnown(wkSymToStringTag)
		if tagSym != arena.NullOffset && keyAtom == tagSym {
			tagAtom, err := vm.internString(vm.moduleNsTagString(isDeferred))
			if err != nil {
				return value.Undefined(), err
			}
			uTag := vm.pinOff(&tagAtom)
			defer uTag()
			descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			if err != nil {
				return value.Undefined(), err
			}
			uD := vm.pinOff(&descOff)
			defer uD()
			if err := vm.objectSetName(descOff, "value", value.StringRef(tagAtom)); err != nil {
				return value.Undefined(), err
			}
			if err := vm.objectSetName(descOff, "writable", value.Bool(false)); err != nil {
				return value.Undefined(), err
			}
			if err := vm.objectSetName(descOff, "enumerable", value.Bool(false)); err != nil {
				return value.Undefined(), err
			}
			if err := vm.objectSetName(descOff, "configurable", value.Bool(false)); err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(descOff), nil
		}
		return value.Undefined(), nil
	}
	if isDeferred {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, keyAtom)
		err := vm.ensureDeferredNamespaceEvaluation(m)
		keyAtom = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			return value.Undefined(), err
		}
	}
	name := vm.toStringNoAlloc(value.StringRef(keyAtom))
	boxOff, ok := m.exportBoxes[name]
	if !ok {
		return value.Undefined(), nil
	}
	val := vm.arena.BoxGet(boxOff)
	if val.IsTDZ() {
		return value.Undefined(), vm.throwNewError("ReferenceError", "Cannot access '"+name+"' before initialization")
	}
	uV := vm.pinVal(&val)
	defer uV()
	descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	uD := vm.pinOff(&descOff)
	defer uD()
	if err := vm.objectSetName(descOff, "value", val); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(descOff, "writable", value.Bool(true)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(descOff, "enumerable", value.Bool(true)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(descOff, "configurable", value.Bool(false)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(descOff), nil
}

func (vm *VM) moduleNsOwnKeys(m *moduleRecord, isDeferred bool) ([]value.Value, error) {
	if isDeferred {
		if err := vm.ensureDeferredNamespaceEvaluation(m); err != nil {
			return nil, err
		}
	}
	names := m.sortedExportNames()
	tagSym := vm.getWellKnown(wkSymToStringTag)
	extra := 0
	if tagSym != arena.NullOffset {
		extra = 1
	}
	out := make([]value.Value, 0, len(names)+extra)
	savedPins := len(vm.pinnedVals)
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
	for _, name := range names {
		sOff, err := vm.internString(name)
		if err != nil {
			return nil, err
		}
		out = append(out, value.StringRef(sOff))
		vm.pinnedVals = append(vm.pinnedVals, &out[len(out)-1])
	}
	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		out = append(out, value.SymbolRef(tagSym))
	}
	return out, nil
}

func (vm *VM) moduleNsOwnPropNames(m *moduleRecord, isDeferred bool) ([]string, error) {
	if isDeferred {
		if err := vm.ensureDeferredNamespaceEvaluation(m); err != nil {
			return nil, err
		}
	}
	return m.sortedExportNames(), nil
}

func (vm *VM) moduleNsOwnStringKeysChecked(m *moduleRecord, isDeferred bool) ([]string, error) {
	if isDeferred {
		if err := vm.ensureDeferredNamespaceEvaluation(m); err != nil {
			return nil, err
		}
	}
	names := m.sortedExportNames()
	for _, name := range names {
		if boxOff, ok := m.exportBoxes[name]; ok && vm.arena.BoxGet(boxOff).IsTDZ() {
			return nil, vm.throwNewError("ReferenceError", fmt.Sprintf("Cannot access '%s' before initialization", name))
		}
	}
	return names, nil
}

func (vm *VM) moduleNsSetProperty(_ *moduleRecord, _ bool, _ uint32, _ value.Value) (bool, error) {
	return false, nil
}

func (vm *VM) moduleNsDeleteProperty(m *moduleRecord, isDeferred bool, keyAtom uint32) (bool, error) {
	if vm.isSymbolLikeNamespaceKey(isDeferred, keyAtom) {
		nsOff := vm.moduleNsObjOff(m, isDeferred)
		if nsOff != arena.NullOffset && vm.arena.ObjectHas(nsOff, keyAtom) {
			return false, nil
		}
		return true, nil
	}
	if isDeferred {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, keyAtom)
		err := vm.ensureDeferredNamespaceEvaluation(m)
		keyAtom = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			return false, err
		}
	}
	name := vm.toStringNoAlloc(value.StringRef(keyAtom))
	if _, ok := m.exportBoxes[name]; ok {
		return false, nil
	}
	return true, nil
}

func (vm *VM) moduleNsDefineOwnProperty(
	m *moduleRecord,
	isDeferred bool,
	keyAtom uint32,
	hasGet, hasSet, hasVal, hasWrit, hasEnum, hasConf bool,
	valField value.Value,
	writBool, enumBool, confBool bool,
) (bool, error) {
	isAccessorDesc := hasGet || hasSet
	if vm.isSymbolLikeNamespaceKey(isDeferred, keyAtom) {
		tagSym := vm.getWellKnown(wkSymToStringTag)
		if tagSym == arena.NullOffset || keyAtom != tagSym {
			return false, nil
		}
		if isAccessorDesc || (hasConf && confBool) || (hasEnum && enumBool) || (hasWrit && writBool) {
			return false, nil
		}
		if hasVal {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, valField)
			tagAtom, err := vm.internString(vm.moduleNsTagString(isDeferred))
			valField = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
			if err != nil {
				return false, err
			}
			if !vm.sameValue(valField, value.StringRef(tagAtom)) {
				return false, nil
			}
		}
		return true, nil
	}
	if isDeferred {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, keyAtom)
		vm.pinVals = append(vm.pinVals, valField)
		err := vm.ensureDeferredNamespaceEvaluation(m)
		keyAtom = vm.pinOffs[po]
		valField = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			return false, err
		}
	}
	name := vm.toStringNoAlloc(value.StringRef(keyAtom))
	boxOff, ok := m.exportBoxes[name]
	if !ok {
		return false, nil
	}
	curVal := vm.arena.BoxGet(boxOff)
	if curVal.IsTDZ() {
		return false, vm.throwNewError("ReferenceError", "Cannot access '"+name+"' before initialization")
	}
	if isAccessorDesc || (hasConf && confBool) || (hasEnum && !enumBool) || (hasWrit && !writBool) {
		return false, nil
	}
	if hasVal && !vm.sameValue(valField, curVal) {
		return false, nil
	}
	return true, nil
}

func (vm *VM) moduleNsSetIntegrityLevel(m *moduleRecord, isDeferred bool, freeze bool) error {
	if isDeferred {
		if err := vm.ensureDeferredNamespaceEvaluation(m); err != nil {
			return err
		}
	}
	if !freeze {
		return nil
	}
	names := m.sortedExportNames()
	if len(names) == 0 {
		return nil
	}
	first := names[0]
	if vm.arena.BoxGet(m.exportBoxes[first]).IsTDZ() {
		return vm.throwNewError("ReferenceError", fmt.Sprintf("Cannot access '%s' before initialization", first))
	}
	return vm.throwNewError("TypeError", "Cannot freeze module namespace object")
}

func (vm *VM) moduleNsTestIntegrityLevel(m *moduleRecord, isDeferred bool, freeze bool) (bool, error) {
	if isDeferred {
		if err := vm.ensureDeferredNamespaceEvaluation(m); err != nil {
			return false, err
		}
	}
	names := m.sortedExportNames()
	for _, name := range names {
		if vm.arena.BoxGet(m.exportBoxes[name]).IsTDZ() {
			return false, vm.throwNewError("ReferenceError", fmt.Sprintf("Cannot access '%s' before initialization", name))
		}
		if freeze {
			return false, nil
		}
	}
	return true, nil
}

func (vm *VM) checkGlobalLexDecls(names []string) error {
	if len(names) == 0 {
		return nil
	}
	globalOff := vm.arena.GetRoot(arena.RootGlobalObject)
	if globalOff == arena.NullOffset {
		return nil
	}
	for _, name := range names {
		nameOff, ok := vm.findKeyAtom(name)
		if !ok {
			continue
		}
		if _, fl, hasOwn := vm.arena.ObjectGetEntry(globalOff, nameOff); hasOwn && (fl&arena.PropFlagConfigurable) == 0 {
			return vm.throwNewError("SyntaxError", fmt.Sprintf("Identifier '%s' has already been declared", name))
		}
	}
	return nil
}
