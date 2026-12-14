package compiler

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/mjabbur/libcm"
)

type varKind uint8

const (
	varVar varKind = iota
	varLet
	varConst
	varParam
	varFunc
)

type varDecl struct {
	name     string
	kind     varKind
	scopeID  int
	slot     uint16
	captured bool
	paramTDZ bool // parameter binding in non-simple param list (starts in TDZ, slot assigned after arg slots)
	initPC   int  // Phase-1 bytecode PC of OpInitName; -1 if not yet initialized or param/hoisted
}

type lexScope struct {
	id          int
	parentID    int
	isFuncScope bool
	entryPC     int
	hasHoisted  bool
	decls       map[string]*varDecl
	declOrder   []*varDecl
	varCrossed  map[string]struct{} // var names hoisted through this block scope
}

type hoistedFunc struct {
	scopeID  int
	entryPC  int
	childIdx uint16
	name     string
	line     uint32
}

type reboxSite struct {
	pc      int
	scopeID int
}

type nameRef struct {
	name    string
	scopeID int
	pc      int
	line    uint32
}

type resolveKind uint8

const (
	resLocal resolveKind = iota
	resUpvalue
	resGlobal
)

// resolveUnit assigns deterministic pre-order ProtoIDs, local slots, and runs
// the deferred variable/upvalue resolution pass across the FuncProto tree.
func resolveUnit(unit *CompiledUnit) error {
	if unit == nil || unit.Main == nil {
		return nil
	}
	var nextProtoID uint32
	if err := assignSlotsTree(unit.Main, &nextProtoID); err != nil {
		return err
	}
	if unit.Module != nil {
		if err := resolveModuleMeta(unit.Main, unit.Module); err != nil {
			return err
		}
	}
	return resolveFuncTree(unit.Main)
}

func resolveModuleMeta(mainFn *FuncProto, mod *ModuleMeta) error {
	if len(mainFn.scopes) == 0 {
		return nil
	}
	root := mainFn.scopes[0]
	for i := range mod.Imports {
		imp := &mod.Imports[i]
		if imp.Kind == ImportSideEffect {
			continue
		}
		d, ok := root.decls[imp.LocalName]
		if !ok {
			return fmt.Errorf("%w: unresolved import binding %q", libcm.ErrSyntax, imp.LocalName)
		}
		imp.LocalSlot = d.slot
		d.captured = true
		if int(d.slot) < len(mainFn.CapturedLocals) {
			mainFn.CapturedLocals[d.slot] = true
		}
		if int(d.slot) < len(mainFn.LocalTDZ) {
			// Imported bindings inherit the target module's live BoxCell (which carries its own TDZ state).
			mainFn.LocalTDZ[d.slot] = false
		}
	}

	seenExports := make(map[string]struct{}, len(mod.Exports))
	for i := range mod.Exports {
		exp := &mod.Exports[i]
		if exp.Kind != ExportStar {
			if _, dup := seenExports[exp.ExportName]; dup {
				return fmt.Errorf("%w: duplicate export %q", libcm.ErrSyntax, exp.ExportName)
			}
			seenExports[exp.ExportName] = struct{}{}
		}
		if exp.Kind == ExportLocal {
			d, ok := root.decls[exp.LocalName]
			if !ok {
				return fmt.Errorf("%w: export %q is not defined", libcm.ErrSyntax, exp.LocalName)
			}
			exp.LocalSlot = d.slot
			d.captured = true
			if int(d.slot) < len(mainFn.CapturedLocals) {
				mainFn.CapturedLocals[d.slot] = true
			}
		}
	}

	var remainingHoisted []hoistedFunc
	for _, hf := range mainFn.hoistedFuncs {
		if hf.scopeID != 0 {
			remainingHoisted = append(remainingHoisted, hf)
			continue
		}
		if d, ok := root.decls[hf.name]; ok {
			mod.HoistedFuncs = append(mod.HoistedFuncs, HoistedFuncExport{
				LocalName: hf.name,
				LocalSlot: d.slot,
				ChildIdx:  hf.childIdx,
			})
		} else {
			remainingHoisted = append(remainingHoisted, hf)
		}
	}
	mainFn.hoistedFuncs = remainingHoisted
	return nil
}

func assignSlotsTree(fn *FuncProto, nextProtoID *uint32) error {
	fn.ProtoID = *nextProtoID
	*nextProtoID++
	// Parameters first (always in scope 0 with kind == varParam and !paramTDZ).
	var slot uint32
	if len(fn.scopes) > 0 {
		for _, d := range fn.scopes[0].declOrder {
			if d.kind == varParam && !d.paramTDZ {
				if slot >= math.MaxUint16 {
					return fmt.Errorf("%w: too many local variables in %q", libcm.ErrSyntax, fn.Name)
				}
				d.slot = uint16(slot)
				slot++
			}
		}
	}
	// Remaining locals across all lexical scopes in deterministic order.
	for _, sc := range fn.scopes {
		for _, d := range sc.declOrder {
			if d.kind == varParam && !d.paramTDZ {
				continue
			}
			if slot >= math.MaxUint16 {
				return fmt.Errorf("%w: too many local variables in %q", libcm.ErrSyntax, fn.Name)
			}
			d.slot = uint16(slot)
			slot++
		}
	}
	fn.LocalCount = uint16(slot)
	if len(fn.scopes) > 1 {
		for _, sc := range fn.scopes[1:] {
			if !sc.isFuncScope {
				continue
			}
			for _, d := range sc.declOrder {
				if d.kind != varVar {
					continue
				}
				if pd, ok := fn.scopes[0].decls[d.name]; ok && pd.kind == varParam {
					fn.ParamToBodyCopies = append(fn.ParamToBodyCopies, ParamVarCopy{
						ParamSlot: pd.slot,
						BodySlot:  d.slot,
					})
				}
			}
		}
	}
	if slot > 0 {
		fn.CapturedLocals = make([]bool, slot)
		fn.LocalTDZ = make([]bool, slot)
		for _, sc := range fn.scopes {
			for _, d := range sc.declOrder {
				if d.kind == varLet || d.kind == varConst || d.paramTDZ {
					fn.LocalTDZ[d.slot] = true
				}
			}
		}
	}
	for _, child := range fn.ChildFuncs {
		if err := assignSlotsTree(child, nextProtoID); err != nil {
			return err
		}
	}
	return nil
}

func resolveFuncTree(fn *FuncProto) error {
	// Resolve children before parent so parent's CapturedLocals and upvalue
	// chains are finalized before parent's bytecode is rewritten.
	for _, child := range fn.ChildFuncs {
		if err := resolveFuncTree(child); err != nil {
			return err
		}
	}
	return rewriteFuncBytecode(fn)
}

func lookupInFuncScopes(fn *FuncProto, scopeID int, name string) *varDecl {
	for id := scopeID; id >= 0 && id < len(fn.scopes); {
		sc := fn.scopes[id]
		if d, ok := sc.decls[name]; ok {
			return d
		}
		id = sc.parentID
	}
	return nil
}

// resolveName resolves name starting at scopeID inside fn, walking enclosing
// functions and recording upvalue capture chains as needed.
func resolveName(fn *FuncProto, scopeID int, name string) (resolveKind, uint16, *varDecl, error) {
	if d := lookupInFuncScopes(fn, scopeID, name); d != nil {
		return resLocal, d.slot, d, nil
	}
	// Lazily materialize `arguments` binding on the nearest enclosing non-arrow function.
	if name == "arguments" && fn.parent != nil && !fn.IsArrow {
		if fn.ArgumentsSlot < 0 {
			if int(fn.LocalCount) >= math.MaxUint16 {
				return 0, 0, nil, fmt.Errorf("%w: too many local variables in %q", libcm.ErrSyntax, fn.Name)
			}
			slot := fn.LocalCount
			fn.LocalCount++
			fn.CapturedLocals = append(fn.CapturedLocals, false)
			fn.LocalTDZ = append(fn.LocalTDZ, false)
			fn.ArgumentsSlot = int32(slot)
			decl := &varDecl{
				name:    "arguments",
				kind:    varVar,
				scopeID: 0,
				slot:    slot,
				initPC:  -1,
			}
			fn.scopes[0].decls["arguments"] = decl
			fn.scopes[0].declOrder = append(fn.scopes[0].declOrder, decl)
		}
		d := fn.scopes[0].decls["arguments"]
		return resLocal, uint16(fn.ArgumentsSlot), d, nil
	}
	if fn.parent == nil {
		return resGlobal, 0, nil, nil
	}
	parentKind, parentIdx, decl, err := resolveName(fn.parent, fn.parentScopeID, name)
	if err != nil {
		return 0, 0, nil, err
	}
	if parentKind == resGlobal {
		return resGlobal, 0, nil, nil
	}
	isLocal := parentKind == resLocal
	if isLocal && decl != nil {
		decl.captured = true
		if int(decl.slot) < len(fn.parent.CapturedLocals) {
			fn.parent.CapturedLocals[decl.slot] = true
		}
	}
	uvIdx, err := addUpvalue(fn, UpvalueDesc{
		Name:    name,
		IsLocal: isLocal,
		Index:   parentIdx,
	})
	if err != nil {
		return 0, 0, nil, err
	}
	return resUpvalue, uvIdx, decl, nil
}

func addUpvalue(fn *FuncProto, desc UpvalueDesc) (uint16, error) {
	for i, existing := range fn.Upvalues {
		if existing.IsLocal == desc.IsLocal && existing.Index == desc.Index {
			return uint16(i), nil
		}
	}
	if len(fn.Upvalues) >= math.MaxUint16 {
		return 0, fmt.Errorf("%w: too many upvalues in %q", libcm.ErrSyntax, fn.Name)
	}
	idx := uint16(len(fn.Upvalues))
	fn.Upvalues = append(fn.Upvalues, desc)
	return idx, nil
}

type jumpFixup struct {
	newPatchPos int
	oldTarget   int
}

type tryFixup struct {
	newPatchPos    int
	oldCatchTarget int
	oldFinTarget   int
}

func clearPhase1State(fn *FuncProto) {
	fn.scopes = nil
	fn.nameRefs = nil
	fn.hoistedFuncs = nil
	fn.reboxSites = nil
	fn.parent = nil
	fn.constStrMap = nil
	fn.constFloatMap = nil
	fn.constBigIntMap = nil
}

func rewriteFuncBytecode(fn *FuncProto) error {
	oldCode := fn.Code
	// Non-function lexical scopes reset their let/const slots (and allocate fresh
	// TDZ boxes for captured ones) on every scope entry, before any body code runs.
	var resetByPC map[int][]uint16
	for _, sc := range fn.scopes {
		if sc.isFuncScope || sc.entryPC < 0 || sc.entryPC >= len(oldCode) {
			continue
		}
		for _, d := range sc.declOrder {
			if d.kind == varLet || d.kind == varConst {
				if resetByPC == nil {
					resetByPC = make(map[int][]uint16)
				}
				resetByPC[sc.entryPC] = append(resetByPC[sc.entryPC], d.slot)
			}
		}
	}
	if len(fn.hoistedFuncs) == 0 && len(fn.reboxSites) == 0 && len(fn.nameRefs) == 0 && len(resetByPC) == 0 {
		clearPhase1State(fn)
		return nil
	}

	newCode := make([]byte, 0, len(oldCode))
	oldToNew := make(map[int]int, len(oldCode)/2+2)
	var jFixups []jumpFixup
	var tFixups []tryFixup
	var hoistedByPC map[int][]hoistedFunc
	if len(fn.hoistedFuncs) > 0 {
		hoistedByPC = make(map[int][]hoistedFunc)
		for _, hf := range fn.hoistedFuncs {
			hoistedByPC[hf.entryPC] = append(hoistedByPC[hf.entryPC], hf)
		}
	}
	var reboxByPC map[int][]int
	if len(fn.reboxSites) > 0 {
		reboxByPC = make(map[int][]int)
		for _, rs := range fn.reboxSites {
			reboxByPC[rs.pc] = append(reboxByPC[rs.pc], rs.scopeID)
		}
	}

	appendU16 := func(op Opcode, v uint16) {
		newCode = append(newCode, byte(op), byte(v), byte(v>>8))
	}

	for oldPC := 0; oldPC < len(oldCode); {
		oldToNew[oldPC] = len(newCode)
		if slots := resetByPC[oldPC]; len(slots) > 0 {
			for _, slot := range slots {
				appendU16(OpResetLocal, slot)
			}
		}
		if hlist := hoistedByPC[oldPC]; len(hlist) > 0 {
			for _, hf := range hlist {
				appendU16(OpNewClosure, hf.childIdx)
				decl := lookupInFuncScopes(fn, hf.scopeID, hf.name)
				if decl != nil {
					appendU16(OpInitLocal, decl.slot)
				} else {
					cidx, err := fn.addStringConst(hf.name)
					if err != nil {
						return err
					}
					appendU16(OpDeclareGlobal, cidx)
				}
			}
		}
		if rlist := reboxByPC[oldPC]; len(rlist) > 0 {
			for _, sid := range rlist {
				if sid >= 0 && sid < len(fn.scopes) {
					for _, d := range fn.scopes[sid].declOrder {
						if d.kind == varLet && d.captured {
							appendU16(OpReboxLocal, d.slot)
						}
					}
				}
			}
		}
		op := Opcode(oldCode[oldPC])
		size := op.InstSize()
		if oldPC+size > len(oldCode) {
			return fmt.Errorf("%w: truncated bytecode in %q at pc=%d", libcm.ErrSyntax, fn.Name, oldPC)
		}

		switch op {
		case OpGetName, OpGetNameSoft:
			refIdx := readU16(oldCode, oldPC+1)
			ref := fn.nameRefs[refIdx]
			kind, idx, _, err := resolveName(fn, ref.scopeID, ref.name)
			if err != nil {
				return err
			}
			switch kind {
			case resLocal:
				// OpGetLocal checks TDZ directly, so no separate OpCheckTDZ is needed.
				appendU16(OpGetLocal, idx)
			case resUpvalue:
				appendU16(OpGetUpvalue, idx)
			case resGlobal:
				cidx, err := fn.addStringConst(ref.name)
				if err != nil {
					return err
				}
				if op == OpGetNameSoft {
					appendU16(OpGetGlobalSoft, cidx)
				} else {
					appendU16(OpGetGlobal, cidx)
				}
			}

		case OpSetName:
			refIdx := readU16(oldCode, oldPC+1)
			ref := fn.nameRefs[refIdx]
			kind, idx, decl, err := resolveName(fn, ref.scopeID, ref.name)
			if err != nil {
				return err
			}
			if decl != nil && decl.kind == varConst {
				switch kind {
				case resLocal:
					appendU16(OpSetConstLocal, idx)
				case resUpvalue:
					appendU16(OpSetConstUpvalue, idx)
				}
				break
			}
			switch kind {
			case resLocal:
				// OpSetLocal checks TDZ directly, so no separate OpCheckTDZ is needed.
				appendU16(OpSetLocal, idx)
			case resUpvalue:
				appendU16(OpSetUpvalue, idx)
			case resGlobal:
				cidx, err := fn.addStringConst(ref.name)
				if err != nil {
					return err
				}
				appendU16(OpSetGlobal, cidx)
			}

		case OpInitName:
			refIdx := readU16(oldCode, oldPC+1)
			ref := fn.nameRefs[refIdx]
			decl := lookupInFuncScopes(fn, ref.scopeID, ref.name)
			if decl != nil {
				appendU16(OpInitLocal, decl.slot)
			} else {
				cidx, err := fn.addStringConst(ref.name)
				if err != nil {
					return err
				}
				appendU16(OpDeclareGlobal, cidx)
			}

		case OpJump, OpJumpIfFalse, OpJumpIfTrue, OpJumpIfNullish, OpJumpIfNotNullish, OpEndFinally, OpPopPending:
			rel := readI32(oldCode, oldPC+1)
			oldTarget := oldPC + size + int(rel)
			newCode = append(newCode, byte(op))
			patchPos := len(newCode)
			newCode = append(newCode, 0, 0, 0, 0)
			jFixups = append(jFixups, jumpFixup{newPatchPos: patchPos, oldTarget: oldTarget})

		case OpUnwindJump:
			rel := readI32(oldCode, oldPC+5)
			oldTarget := oldPC + size + int(rel)
			newCode = append(newCode, oldCode[oldPC:oldPC+5]...)
			patchPos := len(newCode)
			newCode = append(newCode, 0, 0, 0, 0)
			jFixups = append(jFixups, jumpFixup{newPatchPos: patchPos, oldTarget: oldTarget})

		case OpPushTry:
			catchRel := readI32(oldCode, oldPC+1)
			finRel := readI32(oldCode, oldPC+5)
			catchTarget := -1
			if catchRel != 0 {
				catchTarget = oldPC + size + int(catchRel)
			}
			finTarget := -1
			if finRel != 0 {
				finTarget = oldPC + size + int(finRel)
			}
			newCode = append(newCode, byte(op))
			patchPos := len(newCode)
			newCode = append(newCode, 0, 0, 0, 0, 0, 0, 0, 0)
			tFixups = append(tFixups, tryFixup{
				newPatchPos:    patchPos,
				oldCatchTarget: catchTarget,
				oldFinTarget:   finTarget,
			})

		default:
			newCode = append(newCode, oldCode[oldPC:oldPC+size]...)
		}

		oldPC += size
	}
	oldToNew[len(oldCode)] = len(newCode)

	for _, f := range jFixups {
		newTarget, ok := oldToNew[f.oldTarget]
		if !ok {
			return fmt.Errorf("%w: invalid jump target %d in %q", libcm.ErrSyntax, f.oldTarget, fn.Name)
		}
		rel := int32(newTarget - (f.newPatchPos + 4))
		binary.LittleEndian.PutUint32(newCode[f.newPatchPos:f.newPatchPos+4], uint32(rel))
	}

	for _, f := range tFixups {
		instEnd := f.newPatchPos + 8
		var catchRel, finRel int32
		if f.oldCatchTarget >= 0 {
			nt, ok := oldToNew[f.oldCatchTarget]
			if !ok {
				return fmt.Errorf("%w: invalid try catch target %d in %q", libcm.ErrSyntax, f.oldCatchTarget, fn.Name)
			}
			catchRel = int32(nt - instEnd)
		}
		if f.oldFinTarget >= 0 {
			nt, ok := oldToNew[f.oldFinTarget]
			if !ok {
				return fmt.Errorf("%w: invalid try finally target %d in %q", libcm.ErrSyntax, f.oldFinTarget, fn.Name)
			}
			finRel = int32(nt - instEnd)
		}
		binary.LittleEndian.PutUint32(newCode[f.newPatchPos:f.newPatchPos+4], uint32(catchRel))
		binary.LittleEndian.PutUint32(newCode[f.newPatchPos+4:f.newPatchPos+8], uint32(finRel))
	}

	// Remap line table entries to new bytecode offsets.
	if len(fn.LineTable) > 0 {
		remapped := make([]LineEntry, 0, len(fn.LineTable))
		for _, entry := range fn.LineTable {
			if newPC, ok := oldToNew[int(entry.PC)]; ok {
				if n := len(remapped); n > 0 && remapped[n-1].PC == uint32(newPC) {
					remapped[n-1].Line = entry.Line
					continue
				}
				remapped = append(remapped, LineEntry{PC: uint32(newPC), Line: entry.Line})
			}
		}
		fn.LineTable = remapped
	}

	fn.Code = newCode
	clearPhase1State(fn)
	return nil
}
