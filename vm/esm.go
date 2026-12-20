package vm

import (
	"errors"
	"fmt"
	"sort"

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

type moduleRecord struct {
	id                string
	unit              *compiler.CompiledUnit
	protoID           uint16
	protoBaseID       uint32
	constsOff         uint32
	state             moduleState
	deps              map[string]*moduleRecord
	depOrder          []*moduleRecord
	locals            []value.Value
	exportBoxes       map[string]uint32
	exportBoxIdx      map[string]int
	exportBoxList     []uint32
	nsObjOff          uint32
	nsBoxOff          uint32
	deferredNsObjOff  uint32
	deferredNsBoxOff  uint32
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

func (vm *VM) opImportMeta(moduleID string) (value.Value, error) {
	if mod, ok := vm.modules[moduleID]; ok && mod != nil {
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

// loadModuleGraph resolves, compiles, and caches a module and all of its static
// transitive dependencies without executing any module bodies.
func (vm *VM) loadModuleGraph(specifier, referrer string) (*moduleRecord, error) {
	if vm.moduleResolver == nil {
		return nil, vm.throwNewError("Error", "ES modules require a host-injected ModuleResolver")
	}
	resolvedID, source, err := vm.moduleResolver(specifier, referrer)
	if err != nil {
		return nil, vm.throwNewError("Error", fmt.Sprintf("module resolution failed: %q", specifier))
	}
	if existing, ok := vm.modules[resolvedID]; ok {
		return existing, nil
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
		metaObjOff:        arena.NullOffset,
		evalErrVal:        value.Undefined(),
		evalResult:        value.Undefined(),
		hasTLA:            (unit.Module != nil && unit.Module.HasTLA) || unit.Main.IsAsync,
		topLevelPromiseID: -1,
	}
	if vm.modules == nil {
		vm.modules = make(map[string]*moduleRecord)
	}
	vm.modules[resolvedID] = mod
	vm.modList = append(vm.modList, mod)

	if unit.Module != nil {
		for _, depSpec := range unit.Module.Dependencies {
			depMod, err := vm.loadModuleGraph(depSpec, resolvedID)
			if err != nil {
				// Clean up unlinked module on load failure so cache is not poisoned.
				delete(vm.modules, resolvedID)
				for i := len(vm.modList) - 1; i >= 0; i-- {
					if vm.modList[i] == mod {
						vm.modList = append(vm.modList[:i], vm.modList[i+1:]...)
						break
					}
				}
				return nil, err
			}
			mod.deps[depSpec] = depMod
			mod.depOrder = append(mod.depOrder, depMod)
		}
	}
	return mod, nil
}

// collectUnlinked gathers all modStateUnlinked modules reachable from root in DFS order.
func collectUnlinked(root *moduleRecord, seen map[*moduleRecord]bool, out *[]*moduleRecord) {
	if root == nil || seen[root] {
		return
	}
	seen[root] = true
	for _, dep := range root.depOrder {
		collectUnlinked(dep, seen, out)
	}
	if root.state == modStateUnlinked {
		*out = append(*out, root)
	}
}

// instantiateModuleGraph links all unlinked modules reachable from root:
// allocates live-binding KindBoxCells, resolves re-export chains, links imports
// to shared KindBoxCells, builds sorted Module namespace objects, and hoists
// top-level function declarations for cyclic call support.
func (vm *VM) instantiateModuleGraph(root *moduleRecord) error {
	var unlinked []*moduleRecord
	collectUnlinked(root, make(map[*moduleRecord]bool), &unlinked)
	if len(unlinked) == 0 {
		return nil
	}

	// Pass A: Allocate locals, own KindBoxCells for non-import captured slots,
	// local export boxes, and empty null-prototype Module namespace objects.
	for _, m := range unlinked {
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
	// ExportReexport, ExportStarAs, ExportStar).
	for _, m := range unlinked {
		if m.unit.Module == nil {
			continue
		}
		for _, exp := range m.unit.Module.Exports {
			switch exp.Kind {
			case compiler.ExportLocal:
				if _, ok := m.exportBoxes[exp.ExportName]; ok {
					continue
				}
				boxOff, ok, err := vm.resolveExportBox(m, exp.ExportName, make(map[resolveKey]bool))
				if err != nil {
					return err
				}
				if !ok {
					return vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not provide an export named %q", m.id, exp.ExportName))
				}
				m.addExportBox(exp.ExportName, boxOff)
			case compiler.ExportReexport:
				target := m.deps[exp.Specifier]
				boxOff, ok, err := vm.resolveExportBox(target, exp.ImportName, make(map[resolveKey]bool))
				if err != nil {
					return err
				}
				if !ok {
					return vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not provide an export named %q", target.id, exp.ImportName))
				}
				m.addExportBox(exp.ExportName, boxOff)
			case compiler.ExportStarAs:
				target := m.deps[exp.Specifier]
				m.addExportBox(exp.ExportName, target.nsBoxOff)
			}
		}
	}
	// Resolve `export * from "spec"` after explicit local/named re-exports so local exports take precedence.
	// When two `export *` sources provide different bindings for the same non-default name,
	// treat the name as ambiguous and do not bind either.
	for _, m := range unlinked {
		if m.unit.Module == nil {
			continue
		}
		starBindings := make(map[string]uint32)
		ambiguous := make(map[string]bool)
		for _, exp := range m.unit.Module.Exports {
			if exp.Kind != compiler.ExportStar {
				continue
			}
			target := m.deps[exp.Specifier]
			names := vm.collectExportNames(target, make(map[*moduleRecord]bool))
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
				boxOff, ok, err := vm.resolveExportBox(target, name, make(map[resolveKey]bool))
				if err != nil {
					// Ambiguous star re-exports are omitted from namespace objects per ES262 §16.2.1.6.3;
					// explicit imports of the ambiguous name still throw SyntaxError via resolveExportBox.
					ambiguous[name] = true
					delete(starBindings, name)
					continue
				}
				if !ok {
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
		if m.unit.Module != nil {
			for _, imp := range m.unit.Module.Imports {
				switch imp.Kind {
				case compiler.ImportSideEffect:
					continue
				case compiler.ImportNamespace:
					target := m.deps[imp.Specifier]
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
					target := m.deps[imp.Specifier]
					boxOff, ok, err := vm.resolveExportBox(target, imp.ImportName, make(map[resolveKey]bool))
					if err != nil {
						return err
					}
					if !ok {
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
		if m.unit.Module != nil {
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

func (vm *VM) resolveExportBox(m *moduleRecord, exportName string, visited map[resolveKey]bool) (uint32, bool, error) {
	if m == nil {
		return arena.NullOffset, false, nil
	}
	key := resolveKey{mod: m, name: exportName}
	if visited[key] {
		return arena.NullOffset, false, nil
	}
	visited[key] = true
	if boxOff, ok := m.exportBoxes[exportName]; ok {
		return boxOff, true, nil
	}
	if m.unit.Module == nil {
		return arena.NullOffset, false, nil
	}
	for _, exp := range m.unit.Module.Exports {
		if exp.Kind == compiler.ExportLocal && exp.ExportName == exportName {
			// Handle `import { x } from "dep"; export { x };`
			for _, imp := range m.unit.Module.Imports {
				if imp.LocalName == exp.LocalName {
					if imp.Kind == compiler.ImportNamed {
						return vm.resolveExportBox(m.deps[imp.Specifier], imp.ImportName, visited)
					}
					if imp.Kind == compiler.ImportNamespace {
						target := m.deps[imp.Specifier]
						if imp.IsDeferred {
							dnsBoxOff, err := vm.ensureDeferredNamespaceBox(target)
							if err != nil {
								return arena.NullOffset, false, err
							}
							m.addExportBox(exportName, dnsBoxOff)
							return dnsBoxOff, true, nil
						}
						m.addExportBox(exportName, target.nsBoxOff)
						return target.nsBoxOff, true, nil
					}
				}
			}
		}
		if exp.Kind == compiler.ExportReexport && exp.ExportName == exportName {
			return vm.resolveExportBox(m.deps[exp.Specifier], exp.ImportName, visited)
		}
		if exp.Kind == compiler.ExportStarAs && exp.ExportName == exportName {
			target := m.deps[exp.Specifier]
			m.addExportBox(exportName, target.nsBoxOff)
			return target.nsBoxOff, true, nil
		}
	}
	if exportName != "default" {
		var starOff uint32
		found := false
		for _, exp := range m.unit.Module.Exports {
			if exp.Kind == compiler.ExportStar {
				branchVisited := make(map[resolveKey]bool, len(visited))
				for k, v := range visited {
					branchVisited[k] = v
				}
				boxOff, ok, err := vm.resolveExportBox(m.deps[exp.Specifier], exportName, branchVisited)
				if err != nil {
					return arena.NullOffset, false, err
				}
				if ok {
					if found && starOff != boxOff {
						// Ambiguous export * resolution.
						return arena.NullOffset, false, nil
					}
					starOff = boxOff
					found = true
				}
			}
		}
		if found {
			return starOff, true, nil
		}
	}
	return arena.NullOffset, false, nil
}

func (vm *VM) collectExportNames(m *moduleRecord, visited map[*moduleRecord]bool) []string {
	if m == nil || visited[m] {
		return nil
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
	if m.unit.Module != nil {
		for _, exp := range m.unit.Module.Exports {
			switch exp.Kind {
			case compiler.ExportLocal, compiler.ExportReexport, compiler.ExportStarAs:
				add(exp.ExportName)
			case compiler.ExportStar:
				for _, name := range vm.collectExportNames(m.deps[exp.Specifier], visited) {
					if name != "default" {
						add(name)
					}
				}
			}
		}
	}
	return out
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
		localCount:  len(locals),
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
	f.localCount = len(locals)
	if f.suspendID >= 0 && int(f.suspendID) < len(vm.suspended) {
		vm.suspended[f.suspendID].Locals = locals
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
	_, evalErr := vm.innerModuleEvaluation(root, &stack, 0)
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

func (vm *VM) innerModuleEvaluation(m *moduleRecord, stack *[]*moduleRecord, index int) (int, error) {
	switch m.state {
	case modStateEvaluated:
		return index, nil
	case modStateError:
		return index, m.savedEvalError()
	case modStateEvaluating, modStateEvaluatingAsync:
		return index, nil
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
		for _, req := range m.unit.Module.Requests {
			dep := m.deps[req.Specifier]
			if dep == nil {
				continue
			}
			if req.IsDeferred {
				vm.gatherAsynchronousTransitiveDependencies(dep, make(map[*moduleRecord]bool), &evaluationList, seenEval)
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
		index, err = vm.innerModuleEvaluation(dep, stack, index)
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
	if vm.moduleResolver == nil {
		errObj, err := vm.newErrorObject("Error", "ES modules require a host-injected ModuleResolver")
		if err != nil {
			return -1, err
		}
		return -1, vm.makeRuntimeError(errObj)
	}
	referrer := unit.Filename
	if referrer != "" && unit.Main.ModuleID != referrer {
		vm.setProtoBaseModuleID(protoBaseID, referrer)
	}

	entryMod := &moduleRecord{
		id:                referrer,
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
		metaObjOff:        arena.NullOffset,
		evalErrVal:        value.Undefined(),
		evalResult:        value.Undefined(),
		hasTLA:            (unit.Module != nil && unit.Module.HasTLA) || unit.Main.IsAsync,
		topLevelPromiseID: -1,
	}
	// Register entryMod in vm.modules so cyclic imports back to the entry module
	// resolve to the same record instead of recompiling a duplicate.
	if referrer != "" {
		if vm.modules == nil {
			vm.modules = make(map[string]*moduleRecord)
		}
		vm.modules[referrer] = entryMod
	}
	vm.modList = append(vm.modList, entryMod)

	for _, depSpec := range unit.Module.Dependencies {
		depMod, err := vm.loadModuleGraph(depSpec, referrer)
		if err != nil {
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				return -1, vm.makeRuntimeError(sig.val)
			}
			return -1, err
		}
		entryMod.deps[depSpec] = depMod
		entryMod.depOrder = append(entryMod.depOrder, depMod)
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

// opImportDynamic executes `import(specifier)` and returns a Promise resolving to
// the target module's namespace object (or rejecting on any resolver/compile/eval error).
func (vm *VM) opImportDynamic(specVal value.Value, referrer string) (value.Value, error) {
	uSpec := vm.pinVal(&specVal)
	defer uSpec()

	pid, pVal, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	uP := vm.pinVal(&pVal)
	defer uP()

	rejectErr := func(e error) (value.Value, error) {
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
	if vm.moduleResolver == nil {
		errVal, err2 := vm.newErrorObject("TypeError", "ES dynamic import() requires a host-injected ModuleResolver")
		if err2 != nil {
			return value.Undefined(), err2
		}
		vm.rejectPromise(pid, errVal)
		return pVal, nil
	}

	vm.enqueueMicrotask(microtask{
		kind:      mtImportDynamic,
		promiseID: pid,
		specStr:   specStr,
		referrer:  referrer,
	})
	return pVal, nil
}

func (vm *VM) finishImportDynamic(pid int32, specStr, referrer string) error {
	rejectErr := func(e error) error {
		reason, err2 := vm.errorToJSValue(e)
		if err2 != nil {
			return err2
		}
		vm.rejectPromise(pid, reason)
		return nil
	}

	mod, err := vm.loadModuleGraph(specStr, referrer)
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

func isModuleSCCEvaluated(m *moduleRecord) bool {
	if m == nil {
		return false
	}
	if m.cycleRoot != nil {
		return m.cycleRoot.state == modStateEvaluated
	}
	return m.state == modStateEvaluated
}

func (vm *VM) gatherAsynchronousTransitiveDependencies(m *moduleRecord, seen map[*moduleRecord]bool, out *[]*moduleRecord, inOut map[*moduleRecord]bool) {
	if m == nil || seen[m] {
		return
	}
	seen[m] = true
	if m.state == modStateEvaluating || isModuleSCCEvaluated(m) {
		return
	}
	if m.hasTLA {
		if !inOut[m] {
			inOut[m] = true
			*out = append(*out, m)
		}
		return
	}
	for _, dep := range m.depOrder {
		vm.gatherAsynchronousTransitiveDependencies(dep, seen, out, inOut)
	}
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
	_, evalErr := vm.innerModuleEvaluation(m, &stack, 0)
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
func (vm *VM) opImportDefer(specVal value.Value, referrer string) (value.Value, error) {
	uSpec := vm.pinVal(&specVal)
	defer uSpec()

	pid, pVal, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	uP := vm.pinVal(&pVal)
	defer uP()

	rejectErr := func(e error) (value.Value, error) {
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
	if vm.moduleResolver == nil {
		errVal, err2 := vm.newErrorObject("TypeError", "ES dynamic import.defer() requires a host-injected ModuleResolver")
		if err2 != nil {
			return value.Undefined(), err2
		}
		vm.rejectPromise(pid, errVal)
		return pVal, nil
	}

	cbOff, err := vm.registerNative("", func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Undefined(), vm.finishImportDefer(pid, specStr, referrer)
	})
	if err != nil {
		return value.Undefined(), err
	}
	vm.enqueueMicrotask(microtask{
		kind:  mtReaction,
		state: promiseFulfilled,
		reaction: promiseReaction{
			kind:        reactThen,
			childPID:    -1,
			onFulfilled: value.ObjectRef(cbOff),
		},
	})
	return pVal, nil
}

func (vm *VM) finishImportDefer(pid int32, specStr, referrer string) error {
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

	mod, err := vm.loadModuleGraph(specStr, referrer)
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
	vm.gatherAsynchronousTransitiveDependencies(mod, make(map[*moduleRecord]bool), &asyncDeps, make(map[*moduleRecord]bool))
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
