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
	name        string
	kind        varKind
	scopeID     int
	slot        uint16
	captured    bool
	paramTDZ    bool // parameter binding in non-simple param list (starts in TDZ, slot assigned after arg slots)
	isGlobalVar bool // top-level ModeScript var/function bound on global object
	initPC      int  // Phase-1 bytecode PC of OpInitName; -1 if not yet initialized or param/hoisted
}

type lexScope struct {
	id              int
	parentID        int
	isFuncScope     bool
	entryPC         int
	hasHoisted      bool
	decls           map[string]*varDecl
	declOrder       []*varDecl
	varCrossed      map[string]struct{} // var names hoisted through this block scope
	inlineDeclOrder [2]*varDecl
	inlineDecls     [2]varDecl
	inlineDeclUsed  uint8
}

func (sc *lexScope) lookupDecl(name string) (*varDecl, bool) {
	if sc.decls != nil {
		d, ok := sc.decls[name]
		return d, ok
	}
	for _, d := range sc.declOrder {
		if d.name == name {
			return d, true
		}
	}
	return nil, false
}

func (sc *lexScope) allocDecl(name string, kind varKind, scopeID, initPC int) *varDecl {
	var d *varDecl
	if int(sc.inlineDeclUsed) < len(sc.inlineDecls) {
		d = &sc.inlineDecls[sc.inlineDeclUsed]
		sc.inlineDeclUsed++
	} else {
		d = &varDecl{}
	}
	d.name = name
	d.kind = kind
	d.scopeID = scopeID
	d.initPC = initPC
	return d
}

func (sc *lexScope) insertDecl(d *varDecl) {
	if sc.decls == nil && len(sc.declOrder) >= 8 {
		sc.decls = make(map[string]*varDecl, len(sc.declOrder)+4)
		for _, prev := range sc.declOrder {
			sc.decls[prev.name] = prev
		}
	}
	if sc.decls != nil {
		sc.decls[d.name] = d
	}
	sc.declOrder = append(sc.declOrder, d)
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
		d, ok := root.lookupDecl(imp.LocalName)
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
			d, ok := root.lookupDecl(exp.LocalName)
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
		if d, ok := root.lookupDecl(hf.name); ok {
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
			if (d.kind == varParam && !d.paramTDZ) || d.isGlobalVar {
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
				if pd, ok := fn.scopes[0].lookupDecl(d.name); ok && pd.kind == varParam {
					fn.ParamToBodyCopies = append(fn.ParamToBodyCopies, ParamVarCopy{
						ParamSlot: pd.slot,
						BodySlot:  d.slot,
					})
				}
			}
		}
	}
	if slot > 0 {
		if int(slot) <= len(fn.inlineCaptured) {
			fn.CapturedLocals = fn.inlineCaptured[:slot]
			fn.LocalTDZ = fn.inlineTDZ[:slot]
		} else {
			fn.CapturedLocals = make([]bool, slot)
			fn.LocalTDZ = make([]bool, slot)
		}
		for _, sc := range fn.scopes {
			for _, d := range sc.declOrder {
				if d.isGlobalVar {
					continue
				}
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
		if d, ok := sc.lookupDecl(name); ok {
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
		if d.isGlobalVar {
			return resGlobal, 0, nil, nil
		}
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
			decl := fn.scopes[0].allocDecl("arguments", varVar, 0, -1)
			decl.slot = slot
			fn.scopes[0].insertDecl(decl)
		}
		d, _ := fn.scopes[0].lookupDecl("arguments")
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
	fn.inlineScopes[0] = nil
	fn.rootScope = lexScope{}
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
	var globalVars []string
	if fn.parent == nil && len(fn.scopes) > 0 {
		for _, d := range fn.scopes[0].declOrder {
			if d.isGlobalVar && d.kind == varVar {
				globalVars = append(globalVars, d.name)
			}
		}
	}
	if len(fn.hoistedFuncs) == 0 && len(fn.reboxSites) == 0 && len(fn.nameRefs) == 0 && len(resetByPC) == 0 && len(globalVars) == 0 {
		clearPhase1State(fn)
		peepholeOptimize(fn)
		return nil
	}

	// Fast in-place rewrite when no instructions are inserted (only 3-byte name ops
	// are replaced by 3-byte resolved ops, preserving all PCs, jumps, and line entries).
	if len(fn.hoistedFuncs) == 0 && len(fn.reboxSites) == 0 && len(resetByPC) == 0 && len(globalVars) == 0 {
		for pc := 0; pc < len(oldCode); {
			op := Opcode(oldCode[pc])
			size := op.InstSize()
			if pc+size > len(oldCode) {
				return fmt.Errorf("%w: truncated bytecode in %q at pc=%d", libcm.ErrSyntax, fn.Name, pc)
			}
			switch op {
			case OpGetName, OpGetNameSoft:
				refIdx := readU16(oldCode, pc+1)
				ref := fn.nameRefs[refIdx]
				kind, idx, _, err := resolveName(fn, ref.scopeID, ref.name)
				if err != nil {
					return err
				}
				var newOp Opcode
				switch kind {
				case resLocal:
					newOp = OpGetLocal
				case resUpvalue:
					newOp = OpGetUpvalue
				case resGlobal:
					cidx, err := fn.addStringConst(ref.name)
					if err != nil {
						return err
					}
					idx = cidx
					if op == OpGetNameSoft {
						newOp = OpGetGlobalSoft
					} else {
						newOp = OpGetGlobal
					}
				}
				oldCode[pc] = byte(newOp)
				oldCode[pc+1] = byte(idx)
				oldCode[pc+2] = byte(idx >> 8)
			case OpSetName:
				refIdx := readU16(oldCode, pc+1)
				ref := fn.nameRefs[refIdx]
				kind, idx, decl, err := resolveName(fn, ref.scopeID, ref.name)
				if err != nil {
					return err
				}
				var newOp Opcode
				if decl != nil && decl.kind == varConst {
					switch kind {
					case resLocal:
						newOp = OpSetConstLocal
					case resUpvalue:
						newOp = OpSetConstUpvalue
					}
				} else {
					switch kind {
					case resLocal:
						newOp = OpSetLocal
					case resUpvalue:
						newOp = OpSetUpvalue
					case resGlobal:
						cidx, err := fn.addStringConst(ref.name)
						if err != nil {
							return err
						}
						idx = cidx
						newOp = OpSetGlobal
					}
				}
				oldCode[pc] = byte(newOp)
				oldCode[pc+1] = byte(idx)
				oldCode[pc+2] = byte(idx >> 8)
			case OpInitName:
				refIdx := readU16(oldCode, pc+1)
				ref := fn.nameRefs[refIdx]
				decl := lookupInFuncScopes(fn, ref.scopeID, ref.name)
				var newOp Opcode
				var idx uint16
				if decl != nil && !decl.isGlobalVar {
					newOp = OpInitLocal
					idx = decl.slot
				} else {
					cidx, err := fn.addStringConst(ref.name)
					if err != nil {
						return err
					}
					newOp = OpDeclareGlobal
					idx = cidx
				}
				oldCode[pc] = byte(newOp)
				oldCode[pc+1] = byte(idx)
				oldCode[pc+2] = byte(idx >> 8)
			}
			pc += size
		}
		clearPhase1State(fn)
		peepholeOptimize(fn)
		return nil
	}

	newCode := make([]byte, 0, len(oldCode))
	var oldToNewBuf [128]int
	var oldToNew []int
	if len(oldCode)+1 <= len(oldToNewBuf) {
		oldToNew = oldToNewBuf[:len(oldCode)+1]
	} else {
		oldToNew = make([]int, len(oldCode)+1)
	}
	for i := range oldToNew {
		oldToNew[i] = -1
	}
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
				if decl != nil && !decl.isGlobalVar {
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
		if oldPC == 0 && len(globalVars) > 0 {
			var hoistedTop map[string]struct{}
			if hlist := hoistedByPC[0]; len(hlist) > 0 {
				hoistedTop = make(map[string]struct{}, len(hlist))
				for _, hf := range hlist {
					hoistedTop[hf.name] = struct{}{}
				}
			}
			for _, gname := range globalVars {
				if _, already := hoistedTop[gname]; already {
					continue
				}
				cidx, err := fn.addStringConst(gname)
				if err != nil {
					return err
				}
				newCode = append(newCode, byte(OpPushUndef))
				appendU16(OpDeclareGlobal, cidx)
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
			if decl != nil && !decl.isGlobalVar {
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
		if f.oldTarget < 0 || f.oldTarget >= len(oldToNew) || oldToNew[f.oldTarget] < 0 {
			return fmt.Errorf("%w: invalid jump target %d in %q", libcm.ErrSyntax, f.oldTarget, fn.Name)
		}
		newTarget := oldToNew[f.oldTarget]
		rel := int32(newTarget - (f.newPatchPos + 4))
		binary.LittleEndian.PutUint32(newCode[f.newPatchPos:f.newPatchPos+4], uint32(rel))
	}

	for _, f := range tFixups {
		instEnd := f.newPatchPos + 8
		var catchRel, finRel int32
		if f.oldCatchTarget >= 0 {
			if f.oldCatchTarget >= len(oldToNew) || oldToNew[f.oldCatchTarget] < 0 {
				return fmt.Errorf("%w: invalid try catch target %d in %q", libcm.ErrSyntax, f.oldCatchTarget, fn.Name)
			}
			catchRel = int32(oldToNew[f.oldCatchTarget] - instEnd)
		}
		if f.oldFinTarget >= 0 {
			if f.oldFinTarget >= len(oldToNew) || oldToNew[f.oldFinTarget] < 0 {
				return fmt.Errorf("%w: invalid try finally target %d in %q", libcm.ErrSyntax, f.oldFinTarget, fn.Name)
			}
			finRel = int32(oldToNew[f.oldFinTarget] - instEnd)
		}
		binary.LittleEndian.PutUint32(newCode[f.newPatchPos:f.newPatchPos+4], uint32(catchRel))
		binary.LittleEndian.PutUint32(newCode[f.newPatchPos+4:f.newPatchPos+8], uint32(finRel))
	}

	// Remap line table entries in-place to new bytecode offsets.
	if len(fn.LineTable) > 0 {
		outIdx := 0
		for _, entry := range fn.LineTable {
			oldIdx := int(entry.PC)
			if oldIdx >= 0 && oldIdx < len(oldToNew) && oldToNew[oldIdx] >= 0 {
				newPC := uint32(oldToNew[oldIdx])
				if outIdx > 0 && fn.LineTable[outIdx-1].PC == newPC {
					fn.LineTable[outIdx-1].Line = entry.Line
					continue
				}
				fn.LineTable[outIdx] = LineEntry{PC: newPC, Line: entry.Line}
				outIdx++
			}
		}
		fn.LineTable = fn.LineTable[:outIdx]
	}

	fn.Code = newCode
	clearPhase1State(fn)
	peepholeOptimize(fn)
	return nil
}

// isUncapturedLocal reports whether slot is guaranteed not to be boxed in a closure.
func isUncapturedLocal(fn *FuncProto, slot uint16) bool {
	return int(slot) >= len(fn.CapturedLocals) || !fn.CapturedLocals[slot]
}

// peepholeOptimize fuses high-frequency uncaptured-local numeric & loop sequences
// into fuel-exact superinstructions without altering observable semantics.
func peepholeOptimize(fn *FuncProto) {
	code := fn.Code
	if len(code) < 9 {
		return
	}

	// Fast zero-alloc pre-scan: bail immediately if no candidate fusion exists.
	hasCandidate := false
	for pc := 0; pc < len(code); {
		op := Opcode(code[pc])
		sz := op.InstSize()
		if pc+sz > len(code) {
			return
		}
		if op == OpGetLocal {
			slot := readU16(code, pc+1)
			if isUncapturedLocal(fn, slot) {
				if pc+11 <= len(code) &&
					Opcode(code[pc+3]) == OpToNumeric &&
					Opcode(code[pc+4]) == OpDup &&
					Opcode(code[pc+5]) == OpUnitInc &&
					Opcode(code[pc+6]) == OpSetLocal &&
					readU16(code, pc+7) == slot &&
					Opcode(code[pc+9]) == OpPop &&
					Opcode(code[pc+10]) == OpPop {
					hasCandidate = true
					break
				}
				if pc+9 <= len(code) && Opcode(code[pc+3]) == OpPushInt32 {
					op3 := Opcode(code[pc+8])
					if op3 == OpAdd || op3 == OpSub || op3 == OpMul || op3 == OpBitAnd || op3 == OpUShr {
						hasCandidate = true
						break
					}
					if op3 == OpLt && pc+14 <= len(code) && Opcode(code[pc+9]) == OpJumpIfFalse {
						hasCandidate = true
						break
					}
				}
				if pc+12 <= len(code) &&
					Opcode(code[pc+3]) == OpGetLocal &&
					isUncapturedLocal(fn, readU16(code, pc+4)) &&
					Opcode(code[pc+6]) == OpLt &&
					Opcode(code[pc+7]) == OpJumpIfFalse {
					hasCandidate = true
					break
				}
			}
		}
		pc += sz
	}
	if !hasCandidate {
		return
	}

	// Pass 1: mark all jump and try handler target PCs so we never fuse across a label.
	var targetBuf [256]bool
	var isTarget []bool
	if len(code)+1 <= len(targetBuf) {
		isTarget = targetBuf[:len(code)+1]
	} else {
		isTarget = make([]bool, len(code)+1)
	}
	markTarget := func(t int) {
		if t >= 0 && t < len(isTarget) {
			isTarget[t] = true
		}
	}
	for pc := 0; pc < len(code); {
		op := Opcode(code[pc])
		sz := op.InstSize()
		switch op {
		case OpJump, OpJumpIfFalse, OpJumpIfTrue, OpJumpIfNullish, OpJumpIfNotNullish, OpEndFinally, OpPopPending:
			markTarget(pc + sz + int(readI32(code, pc+1)))
		case OpUnwindJump:
			markTarget(pc + sz + int(readI32(code, pc+5)))
		case OpPushTry:
			if catchRel := readI32(code, pc+1); catchRel != 0 {
				markTarget(pc + sz + int(catchRel))
			}
			if finRel := readI32(code, pc+5); finRel != 0 {
				markTarget(pc + sz + int(finRel))
			}
		}
		pc += sz
	}

	// Pass 2: emit fused bytecode while recording PC mapping and jump/try fixups.
	var oldToNewBuf [256]int
	var oldToNew []int
	if len(code)+1 <= len(oldToNewBuf) {
		oldToNew = oldToNewBuf[:len(code)+1]
	} else {
		oldToNew = make([]int, len(code)+1)
	}
	for i := range oldToNew {
		oldToNew[i] = -1
	}

	newCode := make([]byte, 0, len(code))
	var jFixups []jumpFixup
	var tFixups []tryFixup
	fusedAny := false

	for pc := 0; pc < len(code); {
		oldToNew[pc] = len(newCode)
		op := Opcode(code[pc])
		sz := op.InstSize()

		if op == OpGetLocal {
			slot := readU16(code, pc+1)
			if isUncapturedLocal(fn, slot) {
				// Pattern 1: GetLocal(s) + ToNumeric + Dup + UnitInc + SetLocal(s) + Pop + Pop
				if pc+11 <= len(code) &&
					!isTarget[pc+3] && !isTarget[pc+4] && !isTarget[pc+5] &&
					!isTarget[pc+6] && !isTarget[pc+9] && !isTarget[pc+10] &&
					Opcode(code[pc+3]) == OpToNumeric &&
					Opcode(code[pc+4]) == OpDup &&
					Opcode(code[pc+5]) == OpUnitInc &&
					Opcode(code[pc+6]) == OpSetLocal &&
					readU16(code, pc+7) == slot &&
					Opcode(code[pc+9]) == OpPop &&
					Opcode(code[pc+10]) == OpPop {
					newCode = append(newCode, byte(OpIncLocalInt32), byte(slot), byte(slot>>8))
					fusedAny = true
					pc += 11
					continue
				}

				// Pattern 2: GetLocal(s) + PushInt32(imm) + Lt + JumpIfFalse(rel)
				if pc+14 <= len(code) &&
					!isTarget[pc+3] && !isTarget[pc+8] && !isTarget[pc+9] &&
					Opcode(code[pc+3]) == OpPushInt32 &&
					Opcode(code[pc+8]) == OpLt &&
					Opcode(code[pc+9]) == OpJumpIfFalse {
					rel := readI32(code, pc+10)
					oldTarget := pc + 14 + int(rel)
					newCode = append(newCode, byte(OpLtLocalInt32JumpFalse),
						code[pc+1], code[pc+2],
						code[pc+4], code[pc+5], code[pc+6], code[pc+7])
					patchPos := len(newCode)
					newCode = append(newCode, 0, 0, 0, 0)
					jFixups = append(jFixups, jumpFixup{newPatchPos: patchPos, oldTarget: oldTarget})
					fusedAny = true
					pc += 14
					continue
				}

				// Pattern 3: GetLocal(sA) + GetLocal(sB) + Lt + JumpIfFalse(rel)
				if pc+12 <= len(code) &&
					!isTarget[pc+3] && !isTarget[pc+6] && !isTarget[pc+7] &&
					Opcode(code[pc+3]) == OpGetLocal &&
					isUncapturedLocal(fn, readU16(code, pc+4)) &&
					Opcode(code[pc+6]) == OpLt &&
					Opcode(code[pc+7]) == OpJumpIfFalse {
					rel := readI32(code, pc+8)
					oldTarget := pc + 12 + int(rel)
					newCode = append(newCode, byte(OpLtLocalLocalJumpFalse),
						code[pc+1], code[pc+2],
						code[pc+4], code[pc+5])
					patchPos := len(newCode)
					newCode = append(newCode, 0, 0, 0, 0)
					jFixups = append(jFixups, jumpFixup{newPatchPos: patchPos, oldTarget: oldTarget})
					fusedAny = true
					pc += 12
					continue
				}

				// Pattern 4: GetLocal(s) + PushInt32(imm) + {Add, Sub, Mul, BitAnd, UShr}
				if pc+9 <= len(code) &&
					!isTarget[pc+3] && !isTarget[pc+8] &&
					Opcode(code[pc+3]) == OpPushInt32 {
					var fusedOp Opcode
					switch Opcode(code[pc+8]) {
					case OpAdd:
						fusedOp = OpAddLocalInt32
					case OpSub:
						fusedOp = OpSubLocalInt32
					case OpMul:
						fusedOp = OpMulLocalInt32
					case OpBitAnd:
						fusedOp = OpBitAndLocalInt32
					case OpUShr:
						fusedOp = OpUShrLocalInt32
					}
					if fusedOp != 0 {
						newCode = append(newCode, byte(fusedOp),
							code[pc+1], code[pc+2],
							code[pc+4], code[pc+5], code[pc+6], code[pc+7])
						fusedAny = true
						pc += 9
						continue
					}
				}
			}
		}

		// Copy non-fused instruction, recording jump/try fixups.
		switch op {
		case OpJump, OpJumpIfFalse, OpJumpIfTrue, OpJumpIfNullish, OpJumpIfNotNullish, OpEndFinally, OpPopPending:
			rel := readI32(code, pc+1)
			oldTarget := pc + sz + int(rel)
			newCode = append(newCode, byte(op))
			patchPos := len(newCode)
			newCode = append(newCode, 0, 0, 0, 0)
			jFixups = append(jFixups, jumpFixup{newPatchPos: patchPos, oldTarget: oldTarget})
		case OpUnwindJump:
			rel := readI32(code, pc+5)
			oldTarget := pc + sz + int(rel)
			newCode = append(newCode, code[pc:pc+5]...)
			patchPos := len(newCode)
			newCode = append(newCode, 0, 0, 0, 0)
			jFixups = append(jFixups, jumpFixup{newPatchPos: patchPos, oldTarget: oldTarget})
		case OpPushTry:
			catchRel := readI32(code, pc+1)
			finRel := readI32(code, pc+5)
			catchTarget := -1
			if catchRel != 0 {
				catchTarget = pc + sz + int(catchRel)
			}
			finTarget := -1
			if finRel != 0 {
				finTarget = pc + sz + int(finRel)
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
			newCode = append(newCode, code[pc:pc+sz]...)
		}
		pc += sz
	}
	if !fusedAny {
		return
	}
	oldToNew[len(code)] = len(newCode)

	for _, f := range jFixups {
		newTarget := oldToNew[f.oldTarget]
		rel := int32(newTarget - (f.newPatchPos + 4))
		binary.LittleEndian.PutUint32(newCode[f.newPatchPos:f.newPatchPos+4], uint32(rel))
	}
	for _, f := range tFixups {
		instEnd := f.newPatchPos + 8
		var catchRel, finRel int32
		if f.oldCatchTarget >= 0 {
			catchRel = int32(oldToNew[f.oldCatchTarget] - instEnd)
		}
		if f.oldFinTarget >= 0 {
			finRel = int32(oldToNew[f.oldFinTarget] - instEnd)
		}
		binary.LittleEndian.PutUint32(newCode[f.newPatchPos:f.newPatchPos+4], uint32(catchRel))
		binary.LittleEndian.PutUint32(newCode[f.newPatchPos+4:f.newPatchPos+8], uint32(finRel))
	}

	if len(fn.LineTable) > 0 {
		outIdx := 0
		for _, entry := range fn.LineTable {
			oldIdx := int(entry.PC)
			if oldIdx >= 0 && oldIdx < len(oldToNew) && oldToNew[oldIdx] >= 0 {
				newPC := uint32(oldToNew[oldIdx])
				if outIdx > 0 && fn.LineTable[outIdx-1].PC == newPC {
					fn.LineTable[outIdx-1].Line = entry.Line
					continue
				}
				fn.LineTable[outIdx] = LineEntry{PC: newPC, Line: entry.Line}
				outIdx++
			}
		}
		fn.LineTable = fn.LineTable[:outIdx]
	}

	fn.Code = newCode
}
