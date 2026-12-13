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
	modStateEvaluated
	modStateError
)

type moduleRecord struct {
	id            string
	unit          *compiler.CompiledUnit
	protoBaseID   uint32
	constsOff     uint32
	state         moduleState
	deps          map[string]*moduleRecord
	depOrder      []*moduleRecord
	locals        []value.Value
	exportBoxes   map[string]uint32
	exportBoxIdx  map[string]int
	exportBoxList []uint32
	nsObjOff      uint32
	nsBoxOff      uint32
	evalErr       error
	evalErrVal    value.Value
	hasErrVal     bool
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

func setModuleIDTree(fn *compiler.FuncProto, id string) {
	if fn == nil {
		return
	}
	fn.ModuleID = id
	for _, child := range fn.ChildFuncs {
		setModuleIDTree(child, id)
	}
}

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
		Mode:     compiler.ModeModule,
		Filename: resolvedID,
	})
	if err != nil {
		return nil, err
	}
	setModuleIDTree(unit.Main, resolvedID)

	protoID, err := vm.registerProtoTree(unit.Main)
	if err != nil {
		return nil, err
	}
	tmplOff := vm.getTemplateOff(protoID)
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)

	mod := &moduleRecord{
		id:           resolvedID,
		unit:         unit,
		protoBaseID:  uint32(protoID) - unit.Main.ProtoID,
		constsOff:    constsOff,
		state:        modStateUnlinked,
		deps:         make(map[string]*moduleRecord),
		exportBoxes:  make(map[string]uint32),
		exportBoxIdx: make(map[string]int),
		nsObjOff:     arena.NullOffset,
		nsBoxOff:     arena.NullOffset,
		evalErrVal:   value.Undefined(),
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
				boxOff, ok, err := vm.resolveExportBox(m, exp.ExportName, make(map[*moduleRecord]bool))
				if err != nil {
					return err
				}
				if !ok {
					return vm.throwNewError("SyntaxError", fmt.Sprintf("module %q does not provide an export named %q", m.id, exp.ExportName))
				}
				m.addExportBox(exp.ExportName, boxOff)
			case compiler.ExportReexport:
				target := m.deps[exp.Specifier]
				boxOff, ok, err := vm.resolveExportBox(target, exp.ImportName, make(map[*moduleRecord]bool))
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
				boxOff, ok, err := vm.resolveExportBox(target, name, make(map[*moduleRecord]bool))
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
					m.locals[imp.LocalSlot] = value.InternalRef(target.nsBoxOff)
				case compiler.ImportNamed:
					target := m.deps[imp.Specifier]
					boxOff, ok, err := vm.resolveExportBox(target, imp.ImportName, make(map[*moduleRecord]bool))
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

func (vm *VM) resolveExportBox(m *moduleRecord, exportName string, visited map[*moduleRecord]bool) (uint32, bool, error) {
	if m == nil || visited[m] {
		return arena.NullOffset, false, nil
	}
	visited[m] = true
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
				branchVisited := make(map[*moduleRecord]bool, len(visited))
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

// evaluateModule executes m and its static dependencies in DFS post-order.
// Cyclic dependencies observe modStateEvaluating and return immediately without recursion.
func (vm *VM) evaluateModule(m *moduleRecord) error {
	switch m.state {
	case modStateEvaluated, modStateEvaluating:
		return nil
	case modStateError:
		if m.hasErrVal {
			return jsThrowSignal{val: m.evalErrVal}
		}
		return m.evalErr
	}

	m.state = modStateEvaluating
	for _, dep := range m.depOrder {
		if err := vm.evaluateModule(dep); err != nil {
			vm.recordModuleEvalError(m, err)
			return err
		}
	}

	// Execute m's top-level body with its pre-linked locals.
	stopDepth := len(vm.frames)
	frame := callFrame{
		proto:       m.unit.Main,
		protoBaseID: m.protoBaseID,
		closureOff:  arena.NullOffset,
		constsOff:   m.constsOff,
		pc:          0,
		baseSP:      len(vm.stack),
		thisVal:     value.Undefined(),
		locals:      m.locals,
		suspendID:   -1,
	}
	vm.frames = append(vm.frames, frame)
	_, err := vm.runLoop(stopDepth)
	m.locals = nil
	if err != nil {
		vm.recordModuleEvalError(m, err)
		return err
	}

	m.state = modStateEvaluated
	return nil
}

// prepareEntryModule loads, instantiates, and evaluates all static dependencies
// for a top-level entry script that contains static import/export declarations,
// returning the entry script's pre-linked locals slice.
func (vm *VM) prepareEntryModule(unit *compiler.CompiledUnit, protoBaseID uint32, constsOff uint32) ([]value.Value, error) {
	if vm.moduleResolver == nil {
		errObj, err := vm.newErrorObject("Error", "ES modules require a host-injected ModuleResolver")
		if err != nil {
			return nil, err
		}
		return nil, vm.makeRuntimeError(errObj)
	}
	referrer := unit.Filename
	setModuleIDTree(unit.Main, referrer)

	entryMod := &moduleRecord{
		id:           referrer,
		unit:         unit,
		protoBaseID:  protoBaseID,
		constsOff:    constsOff,
		state:        modStateUnlinked,
		deps:         make(map[string]*moduleRecord),
		exportBoxes:  make(map[string]uint32),
		exportBoxIdx: make(map[string]int),
		nsObjOff:     arena.NullOffset,
		nsBoxOff:     arena.NullOffset,
		evalErrVal:   value.Undefined(),
	}
	// Register entryMod in vm.modules so cyclic imports back to the entry module
	// resolve to the same record instead of recompiling a duplicate.
	if referrer != "" {
		vm.modules[referrer] = entryMod
	}
	// Root entryMod temporarily in vm.modList during instantiation/dep evaluation so GC tracks its locals.
	entryIdx := len(vm.modList)
	vm.modList = append(vm.modList, entryMod)
	defer func() {
		if entryIdx < len(vm.modList) && vm.modList[entryIdx] == entryMod {
			vm.modList[entryIdx] = nil
		}
	}()

	for _, depSpec := range unit.Module.Dependencies {
		depMod, err := vm.loadModuleGraph(depSpec, referrer)
		if err != nil {
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				return nil, vm.makeRuntimeError(sig.val)
			}
			return nil, err
		}
		entryMod.deps[depSpec] = depMod
		entryMod.depOrder = append(entryMod.depOrder, depMod)
	}

	if err := vm.instantiateModuleGraph(entryMod); err != nil {
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			return nil, vm.makeRuntimeError(sig.val)
		}
		return nil, err
	}

	// Mark entryMod as evaluating before running dependencies so cyclic deps
	// back to entryMod observe modStateEvaluating instead of re-entering.
	entryMod.state = modStateEvaluating

	// Evaluate all static dependencies in DFS post-order before the entry script runs.
	for _, dep := range entryMod.depOrder {
		if err := vm.evaluateModule(dep); err != nil {
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				return nil, vm.makeRuntimeError(sig.val)
			}
			return nil, err
		}
	}

	return entryMod.locals, nil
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
		if isFatalVMError(e) {
			return value.Undefined(), e
		}
		var sig jsThrowSignal
		var re *RuntimeError
		var reason value.Value
		switch {
		case errors.As(e, &sig):
			reason = sig.val
		case errors.As(e, &re):
			if re.Thrown != 0 || re.Message == "0" || (re.Name == "" && re.Message == "") {
				reason = re.Thrown
			} else {
				kind := re.Name
				if kind == "" {
					kind = "Error"
				}
				var err2 error
				reason, err2 = vm.newErrorObject(kind, re.Message)
				if err2 != nil {
					return value.Undefined(), err2
				}
			}
		case errors.Is(e, libcm.ErrSyntax):
			var err2 error
			reason, err2 = vm.newErrorObject("SyntaxError", e.Error())
			if err2 != nil {
				return value.Undefined(), err2
			}
		default:
			var err2 error
			reason, err2 = vm.newErrorObject("Error", e.Error())
			if err2 != nil {
				return value.Undefined(), err2
			}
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

	mod, err := vm.loadModuleGraph(specStr, referrer)
	if err != nil {
		return rejectErr(err)
	}
	if err := vm.instantiateModuleGraph(mod); err != nil {
		return rejectErr(err)
	}
	if err := vm.evaluateModule(mod); err != nil {
		return rejectErr(err)
	}

	if err := vm.resolvePromise(pid, value.ObjectRef(mod.nsObjOff)); err != nil {
		return value.Undefined(), err
	}
	return pVal, nil
}
