package vm

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

const slotRawJSON = "\x00rawjson"

func (vm *VM) initJSONStdlib() error {
	jsonOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.setWellKnown(wkJSONObj, jsonOff)
	uJ := vm.pinOff(&jsonOff)
	defer uJ()

	if err := vm.setMethodLen(jsonOff, "parse", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var rawArg, reviver value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			rawArg = args[0]
		}
		if len(args) > 1 {
			reviver = args[1]
		}
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, reviver)
		raw, err := vm.toStringVal(rawArg)
		reviver = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.chargeFuel(1 + uint64(len(raw))/16); err != nil {
			return value.Undefined(), err
		}
		pv = len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, reviver)
		var unfiltered value.Value
		var srcTree *jsonSourceNode
		hasReviver := vm.isCallable(reviver)
		if hasReviver {
			unfiltered, srcTree, err = vm.parseJSONStringWithSource(raw)
		} else {
			unfiltered, err = vm.parseJSONString(raw)
		}
		reviver = vm.pinVals[pv]
		if err != nil {
			vm.pinVals = vm.pinVals[:pv]
			return value.Undefined(), err
		}
		if !hasReviver {
			vm.pinVals = vm.pinVals[:pv]
			return unfiltered, nil
		}
		defer func() {
			vm.pinVals = vm.pinVals[:pv]
		}()
		uUnf := vm.pinVal(&unfiltered)
		defer uUnf()
		uRev := vm.pinVal(&reviver)
		defer uRev()
		rootOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		rootVal := value.ObjectRef(rootOff)
		uRoot := vm.pinVal(&rootVal)
		defer uRoot()
		if _, err := vm.createDataProperty(rootVal, vm.atoms.empty, unfiltered, true); err != nil {
			return value.Undefined(), err
		}
		return vm.internalizeJSONProperty(rootVal, vm.atoms.empty, reviver, srcTree, 0)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(jsonOff, "stringify", 3, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		val := args[0]
		var replacer value.Value = value.Undefined()
		if len(args) > 1 {
			replacer = args[1]
		}
		var spaceArg value.Value = value.Undefined()
		if len(args) > 2 {
			spaceArg = args[2]
		}

		pvBase := len(vm.pinVals)
		poBase := len(vm.pinOffs)
		defer func() {
			vm.pinVals = vm.pinVals[:pvBase]
			vm.pinOffs = vm.pinOffs[:poBase]
		}()

		valPin := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, val)
		replArgPin := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, replacer)
		spacePin := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, spaceArg)

		// Process replacer (callable or array property list) BEFORE space coercion per ECMAScript §25.5.2.
		var allowKeys []string
		var hasAllowList bool
		hasReplFn := false
		if vm.isCallable(replacer) {
			hasReplFn = true
		} else if replacer.IsObject() {
			isArr, err := vm.isArrayValue(replacer)
			if err != nil {
				return value.Undefined(), err
			}
			replacer = vm.pinVals[replArgPin]
			if isArr {
				hasAllowList = true
				allowKeys, err = vm.collectReplacerAllowList(replacer)
				if err != nil {
					return value.Undefined(), err
				}
			}
		}

		spaceArg = vm.pinVals[spacePin]
		indent, err := vm.parseJSONSpace(spaceArg)
		if err != nil {
			return value.Undefined(), err
		}
		val = vm.pinVals[valPin]

		toJSONAtom, err := vm.internString("toJSON")
		if err != nil {
			return value.Undefined(), err
		}
		toJSONPin := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, toJSONAtom)

		primValPin := -1
		if pAtom, ok := vm.arena.FindInternedString(slotPrimitiveVal); ok {
			primValPin = len(vm.pinOffs)
			vm.pinOffs = append(vm.pinOffs, pAtom)
		}

		replPin := -1
		if hasReplFn {
			replPin = replArgPin
		}

		allowBase := len(vm.pinOffs)
		if hasAllowList && len(allowKeys) > 0 {
			for _, ks := range allowKeys {
				ka, err := vm.internString(ks)
				if err != nil {
					return value.Undefined(), err
				}
				vm.pinOffs = append(vm.pinOffs, ka)
			}
		}

		val = vm.pinVals[valPin]
		var holder value.Value = value.Undefined()
		if hasReplFn {
			wrapOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			if err != nil {
				return value.Undefined(), err
			}
			holder = value.ObjectRef(wrapOff)
			hPin := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, holder)
			val = vm.pinVals[valPin]
			if _, err := vm.createDataProperty(holder, vm.atoms.empty, val, false); err != nil {
				return value.Undefined(), err
			}
			holder = vm.pinVals[hPin]
			val = vm.pinVals[valPin]
		}

		st := stringifyState{
			vm:         vm,
			allowCount: len(allowKeys),
			allowBase:  allowBase,
			hasAllow:   hasAllowList,
			replPin:    replPin,
			hasReplFn:  hasReplFn,
			indent:     indent,
			toJSONPin:  toJSONPin,
			primValPin: primValPin,
			maxOut:     vm.cfg.MaxOutputBytes,
		}
		if val.IsObject() {
			st.sb.Grow(128)
		}
		st.activePins = st.activeBuf[:0]

		ok, err := st.stringifyNode(val, -1, vm.atoms.empty, holder, 0)
		if err != nil {
			return value.Undefined(), err
		}
		if !ok {
			return value.Undefined(), nil
		}
		off, err := vm.allocString(st.sb.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(jsonOff, "rawJSON", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var textArg value.Value = value.Undefined()
		if len(args) > 0 {
			textArg = args[0]
		}
		jsonStr, err := vm.toStringVal(textArg)
		if err != nil {
			return value.Undefined(), err
		}
		if len(jsonStr) == 0 {
			return value.Undefined(), vm.throwNewError("SyntaxError", "JSON.rawJSON cannot parse empty string")
		}
		isJSONWS := func(b byte) bool {
			return b == ' ' || b == '\t' || b == '\n' || b == '\r'
		}
		if isJSONWS(jsonStr[0]) || isJSONWS(jsonStr[len(jsonStr)-1]) {
			return value.Undefined(), vm.throwNewError("SyntaxError", "JSON.rawJSON text must not have leading or trailing whitespace")
		}
		if jsonStr[0] == '{' || jsonStr[0] == '[' {
			return value.Undefined(), vm.throwNewError("SyntaxError", "JSON.rawJSON text must be a primitive JSON value")
		}
		if _, err := vm.parseJSONString(jsonStr); err != nil {
			return value.Undefined(), err
		}
		rawAtom, err := vm.allocString(jsonStr)
		if err != nil {
			return value.Undefined(), err
		}
		uRaw := vm.pinOff(&rawAtom)
		defer uRaw()
		objOff, err := vm.allocObject(arena.NullOffset)
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinOff(&objOff)
		defer uObj()
		if err := vm.objectSetName(objOff, slotRawJSON, value.StringRef(rawAtom)); err != nil {
			return value.Undefined(), err
		}
		propAtom, err := vm.internString("rawJSON")
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(objOff, propAtom, value.StringRef(rawAtom), arena.PropFlagEnumerable); err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectSetName(objOff, slotNonExtensible, value.Bool(true)); err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(objOff, vm.arena.CellFlagsOf(objOff)|objFlagFrozen)
		return value.ObjectRef(objOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(jsonOff, "isRawJSON", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(false), nil
		}
		off := args[0].RefOffset()
		if vm.arena.CellKindOf(off) != arena.KindObject {
			return value.Bool(false), nil
		}
		_, ok := vm.objectGetName(off, slotRawJSON)
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}

	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		if sOff, err := vm.internString("JSON"); err == nil {
			_ = vm.objectDefineProp(jsonOff, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		}
		uTag()
	}

	return vm.defineGlobal("JSON", value.ObjectRef(jsonOff))
}

func (vm *VM) parseJSONSpace(space value.Value) (string, error) {
	if space.IsObject() {
		if prim, ok := vm.unboxPrimitive(space); ok {
			if prim.IsNumber() {
				nf, err := vm.toNumberVal(space)
				if err != nil {
					return "", err
				}
				space = value.Number(nf)
			} else if prim.IsString() {
				s, err := vm.toStringVal(space)
				if err != nil {
					return "", err
				}
				return truncateJSONSpaceString(s), nil
			}
		}
	}
	if space.IsNumber() {
		n, err := vm.toIntegerOrInfinity(space)
		if err != nil {
			return "", err
		}
		if math.IsNaN(n) || n < 1 {
			return "", nil
		}
		if n > 10 {
			n = 10
		}
		return strings.Repeat(" ", int(n)), nil
	}
	if space.IsString() {
		return truncateJSONSpaceString(vm.arena.ReadString(space.RefOffset())), nil
	}
	return "", nil
}

func truncateJSONSpaceString(s string) string {
	if len(s) <= 10 {
		return s
	}
	isASCII := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			isASCII = false
			break
		}
	}
	if isASCII {
		return s[:10]
	}
	u16 := utf16.Encode([]rune(s))
	if len(u16) > 10 {
		u16 = u16[:10]
	}
	return string(utf16.Decode(u16))
}

func (vm *VM) collectReplacerAllowList(replacer value.Value) ([]string, error) {
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, replacer)
	defer func() { vm.pinVals = vm.pinVals[:pv] }()

	var arrLen int64
	if vm.arena.CellKindOf(replacer.RefOffset()) == arena.KindArray {
		arrLen = int64(vm.arena.ArrayLen(replacer.RefOffset()))
	} else {
		lenVal, err := vm.getPropertyAtom(replacer, vm.atoms.length)
		if err != nil {
			return nil, err
		}
		arrLen, err = vm.toLengthVal(lenVal)
		if err != nil {
			return nil, err
		}
		replacer = vm.pinVals[pv]
	}
	if err := vm.checkArrayAllocLimit(uint64(arrLen), 16); err != nil {
		return nil, err
	}
	allowKeys := make([]string, 0, int(arrLen))
	seen := make(map[string]bool, int(arrLen))
	for i := int64(0); i < arrLen; i++ {
		el, err := vm.getElem(replacer, value.NumberOrInt32(float64(i)))
		if err != nil {
			return nil, err
		}
		replacer = vm.pinVals[pv]
		var ks string
		hasKey := false
		if el.IsString() {
			ks = vm.arena.ReadString(el.RefOffset())
			hasKey = true
		} else if el.IsNumber() {
			ks = formatJSNumber(el.AsFloat64())
			hasKey = true
		} else if el.IsObject() {
			if prim, ok := vm.unboxPrimitive(el); ok && (prim.IsString() || prim.IsNumber()) {
				ks, err = vm.toStringVal(el)
				if err != nil {
					return nil, err
				}
				replacer = vm.pinVals[pv]
				hasKey = true
			}
		}
		if hasKey && !seen[ks] {
			seen[ks] = true
			allowKeys = append(allowKeys, ks)
		}
	}
	return allowKeys, nil
}

type stringifyState struct {
	vm         *VM
	sb         strings.Builder
	allowCount int
	allowBase  int
	hasAllow   bool
	replPin    int
	hasReplFn  bool
	indent     string
	toJSONPin  int
	primValPin int
	maxOut     int
	activePins []int
	activeBuf  [16]int
}

func (st *stringifyState) checkMaxOut() error {
	if st.maxOut > 0 && st.sb.Len() > st.maxOut {
		return st.vm.throwNewError("RangeError", fmt.Sprintf("JSON.stringify output exceeds MaxOutputBytes (%d)", st.maxOut))
	}
	return nil
}

func (st *stringifyState) stringifyNode(val value.Value, keyIdx int64, keyAtom uint32, holder value.Value, depth int) (bool, error) {
	if depth > st.vm.cfg.MaxJSONDepth {
		return false, st.vm.throwNewError("RangeError", "JSON.stringify maximum depth exceeded")
	}
	if err := st.vm.chargeFuel(1); err != nil {
		return false, err
	}
	if !st.hasReplFn && !val.IsObject() && !val.IsBigInt() {
		if val.IsUndefined() || val.IsHole() || val.IsTDZ() || val.IsSymbol() {
			return false, nil
		}
		st.writePrimitive(val)
		return true, st.checkMaxOut()
	}

	prepared, keep, err := st.prepareValue(val, keyIdx, keyAtom, holder)
	if err != nil || !keep {
		return false, err
	}
	return true, st.writePrepared(prepared, depth)
}

func (st *stringifyState) prepareValue(val value.Value, keyIdx int64, keyAtom uint32, holder value.Value) (value.Value, bool, error) {
	vm := st.vm
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, val, holder)
	valPin := pv
	holderPin := pv + 1
	po := len(vm.pinOffs)
	keyPin := -1
	if keyAtom != arena.NullOffset {
		keyPin = po
		vm.pinOffs = append(vm.pinOffs, keyAtom)
	}
	defer func() {
		vm.pinVals = vm.pinVals[:pv]
		vm.pinOffs = vm.pinOffs[:po]
	}()

	getKeyVal := func() (value.Value, error) {
		if keyPin >= 0 {
			return value.StringRef(vm.pinOffs[keyPin]), nil
		}
		var kOff uint32
		var err error
		if keyIdx >= 0 {
			var idxBuf [24]byte
			kOff, err = vm.allocString(string(strconv.AppendInt(idxBuf[:0], keyIdx, 10)))
		} else {
			kOff = vm.atoms.empty
		}
		if err != nil {
			return value.Undefined(), err
		}
		keyPin = len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, kOff)
		return value.StringRef(kOff), nil
	}

	if val.IsObject() || val.IsBigInt() {
		toJSONAtom := vm.pinOffs[st.toJSONPin]
		toJSONFn, err := vm.getPropertyAtom(val, toJSONAtom)
		if err != nil {
			return value.Undefined(), false, err
		}
		val = vm.pinVals[valPin]
		if vm.isCallable(toJSONFn) {
			fnPin := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, toJSONFn)
			keyVal, err := getKeyVal()
			toJSONFn = vm.pinVals[fnPin]
			val = vm.pinVals[valPin]
			if err != nil {
				return value.Undefined(), false, err
			}
			val, err = vm.callValue(toJSONFn, val, []value.Value{keyVal})
			if err != nil {
				return value.Undefined(), false, err
			}
			vm.pinVals[valPin] = val
		}
	}

	if st.hasReplFn {
		keyVal, err := getKeyVal()
		if err != nil {
			return value.Undefined(), false, err
		}
		val = vm.pinVals[valPin]
		holder = vm.pinVals[holderPin]
		replFn := vm.pinVals[st.replPin]
		val, err = vm.callValue(replFn, holder, []value.Value{keyVal, val})
		if err != nil {
			return value.Undefined(), false, err
		}
		vm.pinVals[valPin] = val
	}

	if val.IsObject() && vm.arena.CellKindOf(val.RefOffset()) == arena.KindObject && st.primValPin >= 0 {
		primAtom := vm.pinOffs[st.primValPin]
		if prim, ok := vm.arena.ObjectGet(val.RefOffset(), primAtom); ok {
			switch {
			case prim.IsNumber():
				nf, err := vm.toNumberVal(val)
				if err != nil {
					return value.Undefined(), false, err
				}
				val = value.Number(nf)
			case prim.IsString():
				s, err := vm.toStringVal(val)
				if err != nil {
					return value.Undefined(), false, err
				}
				sOff, err := vm.allocString(s)
				if err != nil {
					return value.Undefined(), false, err
				}
				val = value.StringRef(sOff)
			case prim.IsBool():
				val = prim
			case prim.IsBigInt():
				return value.Undefined(), false, vm.throwNewError("TypeError", "Do not know how to serialize a BigInt")
			}
		}
	}

	if val.IsUndefined() || val.IsHole() || val.IsTDZ() || val.IsSymbol() {
		return value.Undefined(), false, nil
	}
	if val.IsBigInt() {
		return value.Undefined(), false, vm.throwNewError("TypeError", "Do not know how to serialize a BigInt")
	}
	if val.IsObject() && vm.isCallable(val) {
		return value.Undefined(), false, nil
	}
	return val, true, nil
}

func (st *stringifyState) writePrepared(val value.Value, depth int) error {
	if !val.IsObject() {
		st.writePrimitive(val)
		return st.checkMaxOut()
	}

	vm := st.vm
	off := val.RefOffset()
	objPin := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, off)
	for _, pIdx := range st.activePins {
		if vm.pinOffs[pIdx] == off {
			vm.pinOffs = vm.pinOffs[:objPin]
			return vm.throwNewError("TypeError", "Converting circular structure to JSON")
		}
	}
	st.activePins = append(st.activePins, objPin)
	defer func() {
		st.activePins = st.activePins[:len(st.activePins)-1]
		vm.pinOffs = vm.pinOffs[:objPin]
	}()

	k := vm.arena.CellKindOf(off)
	if k == arena.KindObject {
		if rawVal, ok := vm.objectGetName(off, slotRawJSON); ok && rawVal.IsString() {
			st.sb.WriteString(vm.arena.ReadString(rawVal.RefOffset()))
			return st.checkMaxOut()
		}
	}
	if k == arena.KindArray {
		return st.writeArray(objPin, depth)
	}
	if k == arena.KindProxy {
		isArr, err := vm.isArrayValue(value.ObjectRef(off))
		if err != nil {
			return err
		}
		if isArr {
			return st.writeProxyArray(objPin, depth)
		}
		return st.writeProxyObject(objPin, depth)
	}
	return st.writeObject(objPin, depth)
}

func (st *stringifyState) writeArray(arrPin int, depth int) error {
	vm := st.vm
	off := vm.pinOffs[arrPin]
	n := vm.arena.ArrayLen(off)
	if n == 0 {
		st.sb.WriteString("[]")
		return st.checkMaxOut()
	}
	st.sb.WriteByte('[')
	for i := uint32(0); i < n; i++ {
		if i > 0 {
			st.sb.WriteByte(',')
		}
		if st.indent != "" {
			st.sb.WriteByte('\n')
			writeIndent(&st.sb, st.indent, depth+1)
		}
		off = vm.pinOffs[arrPin]
		var el value.Value
		if v, hasDense := vm.arena.ArrayHasDenseElem(off, i); hasDense {
			el = v
		} else if vm.arena.ArrayPropTable(off) != arena.NullOffset || vm.arrayProtoIndexDirty {
			var err error
			el, err = vm.getElem(value.ObjectRef(off), value.Int32(int32(i)))
			if err != nil {
				return err
			}
			off = vm.pinOffs[arrPin]
		} else {
			el = value.Undefined()
		}
		ok, err := st.stringifyNode(el, int64(i), arena.NullOffset, value.ObjectRef(off), depth+1)
		if err != nil {
			return err
		}
		if !ok {
			st.sb.WriteString("null")
			if err := st.checkMaxOut(); err != nil {
				return err
			}
		}
	}
	if st.indent != "" {
		st.sb.WriteByte('\n')
		writeIndent(&st.sb, st.indent, depth)
	}
	st.sb.WriteByte(']')
	return st.checkMaxOut()
}

func (st *stringifyState) writeProxyArray(arrPin int, depth int) error {
	vm := st.vm
	off := vm.pinOffs[arrPin]
	lenVal, err := vm.getPropertyAtom(value.ObjectRef(off), vm.atoms.length)
	if err != nil {
		return err
	}
	arrLen, err := vm.toLengthVal(lenVal)
	if err != nil {
		return err
	}
	if arrLen == 0 {
		st.sb.WriteString("[]")
		return st.checkMaxOut()
	}
	st.sb.WriteByte('[')
	for i := int64(0); i < arrLen; i++ {
		if i > 0 {
			st.sb.WriteByte(',')
		}
		if st.indent != "" {
			st.sb.WriteByte('\n')
			writeIndent(&st.sb, st.indent, depth+1)
		}
		off = vm.pinOffs[arrPin]
		el, err := vm.getElem(value.ObjectRef(off), value.NumberOrInt32(float64(i)))
		if err != nil {
			return err
		}
		off = vm.pinOffs[arrPin]
		ok, err := st.stringifyNode(el, i, arena.NullOffset, value.ObjectRef(off), depth+1)
		if err != nil {
			return err
		}
		if !ok {
			st.sb.WriteString("null")
			if err := st.checkMaxOut(); err != nil {
				return err
			}
		}
	}
	if st.indent != "" {
		st.sb.WriteByte('\n')
		writeIndent(&st.sb, st.indent, depth)
	}
	st.sb.WriteByte(']')
	return st.checkMaxOut()
}

func (st *stringifyState) writeObject(objPin int, depth int) error {
	vm := st.vm
	off := vm.pinOffs[objPin]

	var keysBase int
	var keyCount int
	if st.hasAllow {
		keysBase = st.allowBase
		keyCount = st.allowCount
	} else {
		rawKeys := vm.arena.ObjectKeysEnumerable(off)
		if len(rawKeys) == 0 {
			st.sb.WriteString("{}")
			return st.checkMaxOut()
		}
		type idxKey struct {
			idx  uint32
			atom uint32
		}
		var idxKeys []idxKey
		var strKeys []uint32
		for _, ka := range rawKeys {
			if vm.isInternalKeyAtom(ka) {
				continue
			}
			if idx, ok := vm.arena.StringParseArrayIndex(ka); ok {
				idxKeys = append(idxKeys, idxKey{idx: idx, atom: ka})
			} else {
				strKeys = append(strKeys, ka)
			}
		}
		if len(idxKeys) > 1 {
			sort.Slice(idxKeys, func(i, j int) bool { return idxKeys[i].idx < idxKeys[j].idx })
		}
		keysBase = len(vm.pinOffs)
		for _, ik := range idxKeys {
			vm.pinOffs = append(vm.pinOffs, ik.atom)
		}
		vm.pinOffs = append(vm.pinOffs, strKeys...)
		keyCount = len(idxKeys) + len(strKeys)
		if keyCount == 0 {
			st.sb.WriteString("{}")
			return st.checkMaxOut()
		}
	}
	popKeys := func() {
		if !st.hasAllow {
			vm.pinOffs = vm.pinOffs[:keysBase]
		}
	}

	st.sb.WriteByte('{')
	written := 0
	for i := 0; i < keyCount; i++ {
		ka := vm.pinOffs[keysBase+i]
		if !st.hasAllow && vm.isInternalKeyAtom(ka) {
			continue
		}
		if depth+1 > vm.cfg.MaxJSONDepth {
			popKeys()
			return vm.throwNewError("RangeError", "JSON.stringify maximum depth exceeded")
		}
		if err := vm.chargeFuel(1); err != nil {
			popKeys()
			return err
		}
		off = vm.pinOffs[objPin]
		var v value.Value
		var err error
		if !st.hasAllow {
			var pFl uint32
			var ok bool
			v, pFl, ok = vm.arena.ObjectGetEntry(off, ka)
			if !ok {
				v, err = vm.getPropertyAtom(value.ObjectRef(off), ka)
				if err != nil {
					popKeys()
					return err
				}
			} else if (pFl & arena.PropFlagAccessor) != 0 {
				v, err = vm.resolvePropEntry(value.ObjectRef(off), v, pFl)
				if err != nil {
					popKeys()
					return err
				}
			}
		} else {
			v, err = vm.getPropertyAtom(value.ObjectRef(off), ka)
			if err != nil {
				popKeys()
				return err
			}
		}
		off = vm.pinOffs[objPin]
		ka = vm.pinOffs[keysBase+i]

		if !st.hasReplFn && !v.IsObject() && !v.IsBigInt() {
			if v.IsUndefined() || v.IsHole() || v.IsTDZ() || v.IsSymbol() {
				continue
			}
			if written > 0 {
				st.sb.WriteByte(',')
			}
			if st.indent != "" {
				st.sb.WriteByte('\n')
				writeIndent(&st.sb, st.indent, depth+1)
			}
			writeJSONString(&st.sb, vm.arena.ReadString(ka))
			if st.indent != "" {
				st.sb.WriteString(": ")
			} else {
				st.sb.WriteByte(':')
			}
			st.writePrimitive(v)
			if err := st.checkMaxOut(); err != nil {
				popKeys()
				return err
			}
			written++
			continue
		}

		prepared, keep, err := st.prepareValue(v, -1, ka, value.ObjectRef(off))
		if err != nil {
			popKeys()
			return err
		}
		if !keep {
			continue
		}
		ka = vm.pinOffs[keysBase+i]
		if written > 0 {
			st.sb.WriteByte(',')
		}
		if st.indent != "" {
			st.sb.WriteByte('\n')
			writeIndent(&st.sb, st.indent, depth+1)
		}
		writeJSONString(&st.sb, vm.arena.ReadString(ka))
		if st.indent != "" {
			st.sb.WriteString(": ")
		} else {
			st.sb.WriteByte(':')
		}
		if err := st.writePrepared(prepared, depth+1); err != nil {
			popKeys()
			return err
		}
		written++
	}
	popKeys()
	if written > 0 && st.indent != "" {
		st.sb.WriteByte('\n')
		writeIndent(&st.sb, st.indent, depth)
	}
	st.sb.WriteByte('}')
	return st.checkMaxOut()
}

func (st *stringifyState) writeProxyObject(objPin int, depth int) error {
	vm := st.vm
	off := vm.pinOffs[objPin]

	var keysBase int
	var keyCount int
	if st.hasAllow {
		keysBase = st.allowBase
		keyCount = st.allowCount
	} else {
		keysArrVal, err := vm.objectOwnKeysArray(value.ObjectRef(off))
		if err != nil {
			return err
		}
		keysOff := keysArrVal.RefOffset()
		n := int(vm.arena.ArrayLen(keysOff))
		if n == 0 {
			st.sb.WriteString("{}")
			return st.checkMaxOut()
		}
		keysBase = len(vm.pinOffs)
		keyCount = n
		kaPin := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, keysOff)
		for i := 0; i < n; i++ {
			kVal := vm.arena.ArrayGet(vm.pinOffs[kaPin], uint32(i))
			ka, err := vm.propKeyAtom(kVal)
			if err != nil {
				vm.pinOffs = vm.pinOffs[:keysBase]
				return err
			}
			vm.pinOffs = append(vm.pinOffs, ka)
		}
		// Remove temporary keysOff at keysBase while keeping interned keyAtoms tightly packed.
		copy(vm.pinOffs[keysBase:], vm.pinOffs[keysBase+1:])
		vm.pinOffs = vm.pinOffs[:keysBase+n]
		defer func() { vm.pinOffs = vm.pinOffs[:keysBase] }()
	}

	st.sb.WriteByte('{')
	written := 0
	for i := 0; i < keyCount; i++ {
		if depth+1 > vm.cfg.MaxJSONDepth {
			return vm.throwNewError("RangeError", "JSON.stringify maximum depth exceeded")
		}
		if err := vm.chargeFuel(1); err != nil {
			return err
		}
		ka := vm.pinOffs[keysBase+i]
		off = vm.pinOffs[objPin]
		v, err := vm.getPropertyAtom(value.ObjectRef(off), ka)
		if err != nil {
			return err
		}
		off = vm.pinOffs[objPin]
		ka = vm.pinOffs[keysBase+i]
		prepared, keep, err := st.prepareValue(v, -1, ka, value.ObjectRef(off))
		if err != nil {
			return err
		}
		if !keep {
			continue
		}
		ka = vm.pinOffs[keysBase+i]
		if written > 0 {
			st.sb.WriteByte(',')
		}
		if st.indent != "" {
			st.sb.WriteByte('\n')
			writeIndent(&st.sb, st.indent, depth+1)
		}
		writeJSONString(&st.sb, vm.arena.ReadString(ka))
		if st.indent != "" {
			st.sb.WriteString(": ")
		} else {
			st.sb.WriteByte(':')
		}
		if err := st.writePrepared(prepared, depth+1); err != nil {
			return err
		}
		written++
	}
	if written > 0 && st.indent != "" {
		st.sb.WriteByte('\n')
		writeIndent(&st.sb, st.indent, depth)
	}
	st.sb.WriteByte('}')
	return st.checkMaxOut()
}

func (st *stringifyState) writePrimitive(v value.Value) {
	if v.IsNull() {
		st.sb.WriteString("null")
		return
	}
	if v.IsBool() {
		if v.AsBool() {
			st.sb.WriteString("true")
		} else {
			st.sb.WriteString("false")
		}
		return
	}
	if v.IsNumber() {
		writeJSONNumber(&st.sb, v)
		return
	}
	if v.IsString() {
		writeJSONString(&st.sb, st.vm.arena.ReadString(v.RefOffset()))
		return
	}
}

func writeIndent(sb *strings.Builder, indent string, count int) {
	for i := 0; i < count; i++ {
		sb.WriteString(indent)
	}
}

func writeJSONNumber(sb *strings.Builder, v value.Value) {
	if v.IsInt32() {
		var buf [16]byte
		sb.Write(strconv.AppendInt(buf[:0], int64(v.AsInt32()), 10))
		return
	}
	f := v.AsFloat64()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		sb.WriteString("null")
		return
	}
	if f == 0 {
		sb.WriteByte('0')
		return
	}
	if math.Trunc(f) == f && f >= -9007199254740991 && f <= 9007199254740991 {
		var buf [24]byte
		sb.Write(strconv.AppendInt(buf[:0], int64(f), 10))
		return
	}
	var buf [32]byte
	abs := math.Abs(f)
	if abs >= 1e-6 && abs < 1e21 {
		sb.Write(strconv.AppendFloat(buf[:0], f, 'f', -1, 64))
		return
	}
	b := strconv.AppendFloat(buf[:0], f, 'e', -1, 64)
	if idx := bytes.IndexByte(b, 'e'); idx >= 0 && idx+3 < len(b) && b[idx+2] == '0' {
		sb.Write(b[:idx+2])
		sb.Write(b[idx+3:])
		return
	}
	sb.Write(b)
}

func writeJSONString(sb *strings.Builder, s string) {
	sb.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b >= 0x20 && b < 0x80 {
			if b == '"' || b == '\\' {
				if start < i {
					sb.WriteString(s[start:i])
				}
				sb.WriteByte('\\')
				sb.WriteByte(b)
				i++
				start = i
				continue
			}
			i++
			continue
		}
		if b < 0x20 {
			if start < i {
				sb.WriteString(s[start:i])
			}
			switch b {
			case '\b':
				sb.WriteString(`\b`)
			case '\f':
				sb.WriteString(`\f`)
			case '\n':
				sb.WriteString(`\n`)
			case '\r':
				sb.WriteString(`\r`)
			case '\t':
				sb.WriteString(`\t`)
			default:
				const hex = "0123456789abcdef"
				sb.WriteString(`\u00`)
				sb.WriteByte(hex[b>>4])
				sb.WriteByte(hex[b&0x0f])
			}
			i++
			start = i
			continue
		}
		r, w := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && w == 1 {
			if start < i {
				sb.WriteString(s[start:i])
			}
			sb.WriteString(`\ufffd`)
			i++
			start = i
			continue
		}
		i += w
	}
	if start < len(s) {
		sb.WriteString(s[start:])
	}
	sb.WriteByte('"')
}

// parseJSONString deterministically parses a JSON string in a single recursive-descent
// pass directly into arena cells, preserving exact source key insertion order,
// strict RFC 8259 syntax validation, MaxJSONDepth, fuel metering, and GC rooting.
func (vm *VM) parseJSONString(raw string) (value.Value, error) {
	scanBudget := len(raw) * 4
	if len(raw) > math.MaxInt/4 {
		scanBudget = math.MaxInt
	} else if scanBudget < 4096 {
		scanBudget = 4096
	}
	p := jsonParser{vm: vm, s: raw, scanBudget: scanBudget}
	val, err := p.parseValue(0)
	if err != nil {
		return value.Undefined(), err
	}
	p.skipWS()
	if p.pos < len(p.s) {
		return value.Undefined(), p.syntaxError("Unexpected non-whitespace character after JSON data")
	}
	return val, nil
}

type jsonSourceNode struct {
	isPrim   bool
	source   string
	valPin   int
	elems    []*jsonSourceNode
	children map[string]*jsonSourceNode
}

func (vm *VM) parseJSONStringWithSource(raw string) (value.Value, *jsonSourceNode, error) {
	scanBudget := len(raw) * 4
	if len(raw) > math.MaxInt/4 {
		scanBudget = math.MaxInt
	} else if scanBudget < 4096 {
		scanBudget = 4096
	}
	p := jsonParser{vm: vm, s: raw, scanBudget: scanBudget, trackSrc: true}
	val, err := p.parseValue(0)
	if err != nil {
		return value.Undefined(), nil, err
	}
	p.skipWS()
	if p.pos < len(p.s) {
		return value.Undefined(), nil, p.syntaxError("Unexpected non-whitespace character after JSON data")
	}
	return val, p.lastNode, nil
}

type jsonParser struct {
	vm         *VM
	s          string
	pos        int
	scanBudget int
	buf        []byte
	trackSrc   bool
	lastNode   *jsonSourceNode
}

// countContainerEntries performs a zero-allocation byte scan over p.s[p.pos:]
// to count top-level entries inside the current '[' or '{' container (starting
// right after the opening delimiter and whitespace, where p.s[p.pos] != closeChar).
// Returns 0 if the scan budget is exhausted or the container is malformed/unterminated.
func (p *jsonParser) countContainerEntries(closeChar byte) uint32 {
	if p.scanBudget <= 0 {
		return 0
	}
	s := p.s
	i := p.pos
	n := len(s)
	limit := n
	if n-i > p.scanBudget {
		limit = i + p.scanBudget
	}
	nest := 0
	var count uint32 = 1
	for i < limit {
		b := s[i]
		switch b {
		case '"':
			i++
			for i < limit {
				c := s[i]
				if c == '"' {
					i++
					break
				}
				if c == '\\' {
					i += 2
					continue
				}
				i++
			}
			continue
		case '{', '[':
			nest++
		case '}', ']':
			if nest == 0 {
				p.scanBudget -= (i - p.pos) + 1
				if b == closeChar {
					return count
				}
				return 0
			}
			nest--
		case ',':
			if nest == 0 {
				count++
			}
		}
		i++
	}
	p.scanBudget -= i - p.pos
	return 0
}

func (p *jsonParser) syntaxError(msg string) error {
	return p.vm.throwNewError("SyntaxError", msg)
}

func (p *jsonParser) skipWS() {
	s := p.s
	i := p.pos
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			p.pos = i
			return
		}
	}
	p.pos = i
}

func (p *jsonParser) parseValue(depth int) (value.Value, error) {
	if depth > p.vm.cfg.MaxJSONDepth {
		return value.Undefined(), p.vm.throwNewError("RangeError", "JSON maximum nesting depth exceeded")
	}
	if err := p.vm.chargeFuel(1); err != nil {
		return value.Undefined(), err
	}
	p.skipWS()
	if p.pos >= len(p.s) {
		return value.Undefined(), p.syntaxError("Unexpected end of JSON input")
	}
	startPos := p.pos
	var val value.Value
	var err error
	switch p.s[p.pos] {
	case '{':
		return p.parseObject(depth)
	case '[':
		return p.parseArray(depth)
	case '"':
		str, err := p.parseString()
		if err != nil {
			return value.Undefined(), err
		}
		off, err := p.vm.allocString(str)
		if err != nil {
			return value.Undefined(), err
		}
		val = value.StringRef(off)
	case 't':
		if p.pos+4 <= len(p.s) && p.s[p.pos:p.pos+4] == "true" {
			p.pos += 4
			val = value.Bool(true)
		} else {
			return value.Undefined(), p.syntaxError("Unexpected token in JSON")
		}
	case 'f':
		if p.pos+5 <= len(p.s) && p.s[p.pos:p.pos+5] == "false" {
			p.pos += 5
			val = value.Bool(false)
		} else {
			return value.Undefined(), p.syntaxError("Unexpected token in JSON")
		}
	case 'n':
		if p.pos+4 <= len(p.s) && p.s[p.pos:p.pos+4] == "null" {
			p.pos += 4
			val = value.Null()
		} else {
			return value.Undefined(), p.syntaxError("Unexpected token in JSON")
		}
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		val, err = p.parseNumber()
		if err != nil {
			return value.Undefined(), err
		}
	default:
		return value.Undefined(), p.syntaxError("Unexpected token in JSON")
	}
	if p.trackSrc {
		valPin := len(p.vm.pinVals)
		p.vm.pinVals = append(p.vm.pinVals, val)
		p.lastNode = &jsonSourceNode{
			isPrim: true,
			source: p.s[startPos:p.pos],
			valPin: valPin,
		}
	}
	return val, nil
}

func (p *jsonParser) parseArray(depth int) (value.Value, error) {
	p.pos++ // consume '['
	p.skipWS()
	if p.pos >= len(p.s) {
		return value.Undefined(), p.syntaxError("Unterminated JSON array")
	}
	if p.s[p.pos] == ']' {
		p.pos++
		arrOff, err := p.vm.allocArray(0)
		if err != nil {
			return value.Undefined(), err
		}
		if p.trackSrc {
			p.lastNode = &jsonSourceNode{}
		}
		return value.ObjectRef(arrOff), nil
	}
	initCap := p.countContainerEntries(']')
	if initCap == 0 {
		initCap = 4
	}
	arrOff, err := p.vm.allocArray(initCap)
	if err != nil && initCap > 4 && errors.Is(err, libcm.ErrOutOfMemory) {
		arrOff, err = p.vm.allocArray(4)
	}
	if err != nil {
		return value.Undefined(), err
	}
	var node *jsonSourceNode
	if p.trackSrc {
		node = &jsonSourceNode{}
	}
	po := len(p.vm.pinOffs)
	p.vm.pinOffs = append(p.vm.pinOffs, arrOff)
	for {
		ev, err := p.parseValue(depth + 1)
		arrOff = p.vm.pinOffs[po]
		if err != nil {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), err
		}
		if p.trackSrc {
			node.elems = append(node.elems, p.lastNode)
		}
		if _, err := p.vm.arrayPush(arrOff, ev); err != nil {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), err
		}
		arrOff = p.vm.pinOffs[po]
		p.skipWS()
		if p.pos >= len(p.s) {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), p.syntaxError("Unterminated JSON array")
		}
		ch := p.s[p.pos]
		if ch == ']' {
			p.pos++
			p.vm.pinOffs = p.vm.pinOffs[:po]
			if p.trackSrc {
				p.lastNode = node
			}
			return value.ObjectRef(arrOff), nil
		}
		if ch != ',' {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), p.syntaxError("Expected ',' or ']' in JSON array")
		}
		p.pos++ // consume ','
	}
}

func (p *jsonParser) parseObject(depth int) (value.Value, error) {
	p.pos++ // consume '{'
	p.skipWS()
	if p.pos >= len(p.s) {
		return value.Undefined(), p.syntaxError("Unterminated JSON object")
	}
	if p.s[p.pos] == '}' {
		p.pos++
		objOff, err := p.vm.allocObject(p.vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		if p.trackSrc {
			p.lastNode = &jsonSourceNode{}
		}
		return value.ObjectRef(objOff), nil
	}
	protoOff := p.vm.arena.GetRoot(arena.RootObjectProto)
	propCap := arena.PropTableCapForCount(p.countContainerEntries('}'))
	var (
		objOff uint32
		err    error
	)
	if propCap > 0 {
		objOff, err = p.vm.allocObjectWithPropCap(protoOff, propCap)
		if err != nil && propCap > 4 && errors.Is(err, libcm.ErrOutOfMemory) {
			objOff, err = p.vm.allocObject(p.vm.arena.GetRoot(arena.RootObjectProto))
		}
	} else {
		objOff, err = p.vm.allocObject(protoOff)
	}
	if err != nil {
		return value.Undefined(), err
	}
	var node *jsonSourceNode
	if p.trackSrc {
		node = &jsonSourceNode{children: make(map[string]*jsonSourceNode)}
	}
	po := len(p.vm.pinOffs)
	p.vm.pinOffs = append(p.vm.pinOffs, objOff)
	for {
		p.skipWS()
		if p.pos >= len(p.s) || p.s[p.pos] != '"' {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), p.syntaxError("Expected property name in JSON object")
		}
		key, err := p.parseString()
		if err != nil {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), err
		}
		p.skipWS()
		if p.pos >= len(p.s) || p.s[p.pos] != ':' {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), p.syntaxError("Expected ':' after property name in JSON object")
		}
		p.pos++ // consume ':'
		keyAtom, err := p.vm.internString(key)
		objOff = p.vm.pinOffs[po]
		if err != nil {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), err
		}
		kpo := len(p.vm.pinOffs)
		p.vm.pinOffs = append(p.vm.pinOffs, keyAtom)
		ev, err := p.parseValue(depth + 1)
		keyAtom = p.vm.pinOffs[kpo]
		objOff = p.vm.pinOffs[po]
		p.vm.pinOffs = p.vm.pinOffs[:kpo]
		if err != nil {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), err
		}
		if p.trackSrc {
			node.children[key] = p.lastNode
		}
		if err := p.vm.objectSet(objOff, keyAtom, ev); err != nil {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), err
		}
		objOff = p.vm.pinOffs[po]
		p.skipWS()
		if p.pos >= len(p.s) {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), p.syntaxError("Unterminated JSON object")
		}
		ch := p.s[p.pos]
		if ch == '}' {
			p.pos++
			p.vm.pinOffs = p.vm.pinOffs[:po]
			if p.trackSrc {
				p.lastNode = node
			}
			return value.ObjectRef(objOff), nil
		}
		if ch != ',' {
			p.vm.pinOffs = p.vm.pinOffs[:po]
			return value.Undefined(), p.syntaxError("Expected ',' or '}' in JSON object")
		}
		p.pos++ // consume ','
	}
}

func (p *jsonParser) parseString() (string, error) {
	p.pos++ // skip opening '"'
	start := p.pos
	s := p.s
	for i := start; i < len(s); i++ {
		b := s[i]
		if b == '"' {
			p.pos = i + 1
			return s[start:i], nil
		}
		if b == '\\' {
			return p.parseStringEscaped(start, i)
		}
		if b < 0x20 {
			return "", p.syntaxError("Unescaped control character in JSON string")
		}
	}
	return "", p.syntaxError("Unterminated JSON string")
}

func (p *jsonParser) parseStringEscaped(start, i int) (string, error) {
	s := p.s
	buf := append(p.buf[:0], s[start:i]...)
	for i < len(s) {
		b := s[i]
		if b == '"' {
			p.pos = i + 1
			p.buf = buf
			return string(buf), nil
		}
		if b < 0x20 {
			return "", p.syntaxError("Unescaped control character in JSON string")
		}
		if b != '\\' {
			runStart := i
			i++
			for i < len(s) {
				c := s[i]
				if c == '"' || c == '\\' || c < 0x20 {
					break
				}
				i++
			}
			buf = append(buf, s[runStart:i]...)
			continue
		}
		i++
		if i >= len(s) {
			return "", p.syntaxError("Unterminated escape sequence in JSON string")
		}
		esc := s[i]
		i++
		switch esc {
		case '"', '\\', '/':
			buf = append(buf, esc)
		case 'b':
			buf = append(buf, '\b')
		case 'f':
			buf = append(buf, '\f')
		case 'n':
			buf = append(buf, '\n')
		case 'r':
			buf = append(buf, '\r')
		case 't':
			buf = append(buf, '\t')
		case 'u':
			r1, ok := parseHex4(s, i)
			if !ok {
				return "", p.syntaxError("Invalid Unicode escape in JSON string")
			}
			i += 4
			if r1 >= 0xD800 && r1 <= 0xDBFF {
				if i+6 <= len(s) && s[i] == '\\' && s[i+1] == 'u' {
					if r2, ok2 := parseHex4(s, i+2); ok2 && r2 >= 0xDC00 && r2 <= 0xDFFF {
						i += 6
						cp := utf16.DecodeRune(r1, r2)
						buf = utf8.AppendRune(buf, cp)
						continue
					}
				}
			}
			buf = utf8.AppendRune(buf, r1)
		default:
			return "", p.syntaxError("Invalid escape character in JSON string")
		}
	}
	return "", p.syntaxError("Unterminated JSON string")
}

func parseHex4(s string, i int) (rune, bool) {
	if i+4 > len(s) {
		return 0, false
	}
	var v rune
	for j := 0; j < 4; j++ {
		c := s[i+j]
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = rune(c - '0')
		case c >= 'a' && c <= 'f':
			d = rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = rune(c-'A') + 10
		default:
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}

func (p *jsonParser) parseNumber() (value.Value, error) {
	s := p.s
	start := p.pos
	i := start

	neg := false
	if s[i] == '-' {
		neg = true
		i++
		if i >= len(s) {
			return value.Undefined(), p.syntaxError("Invalid number in JSON")
		}
	}

	var intVal int64
	intDigits := 0
	if s[i] == '0' {
		i++
		intDigits = 1
		if i < len(s) && s[i] >= '0' && s[i] <= '9' {
			return value.Undefined(), p.syntaxError("Leading zero in JSON number")
		}
	} else if s[i] >= '1' && s[i] <= '9' {
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			if intDigits < 10 {
				intVal = intVal*10 + int64(s[i]-'0')
			}
			intDigits++
			i++
		}
	} else {
		return value.Undefined(), p.syntaxError("Invalid number in JSON")
	}

	isFloat := false
	if i < len(s) && s[i] == '.' {
		isFloat = true
		i++
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return value.Undefined(), p.syntaxError("Unterminated fraction in JSON number")
		}
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}

	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		isFloat = true
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return value.Undefined(), p.syntaxError("Invalid exponent in JSON number")
		}
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}

	p.pos = i

	if !isFloat {
		if neg && intVal == 0 {
			return value.Number(math.Copysign(0, -1)), nil
		}
		if intDigits <= 9 {
			if neg {
				return value.Int32(-int32(intVal)), nil
			}
			return value.Int32(int32(intVal)), nil
		}
		if intDigits == 10 {
			if neg {
				if intVal <= 2147483648 {
					return value.Int32(int32(-intVal)), nil
				}
			} else if intVal <= 2147483647 {
				return value.Int32(int32(intVal)), nil
			}
		}
	}

	f, err := strconv.ParseFloat(s[start:i], 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return value.Undefined(), p.syntaxError(err.Error())
	}
	return value.NumberOrInt32(f), nil
}

// GoToValue converts a Go JSON-compatible value into an arena Value,
// enforcing Config.MaxJSONDepth.
func (vm *VM) GoToValue(v any) (value.Value, error) {
	return vm.goToValueDepth(v, 0)
}

func (vm *VM) goToValueDepth(v any, depth int) (value.Value, error) {
	if depth > vm.cfg.MaxJSONDepth {
		return value.Undefined(), vm.throwNewError("RangeError", "JSON maximum nesting depth exceeded")
	}
	switch x := v.(type) {
	case nil:
		return value.Null(), nil
	case bool:
		return value.Bool(x), nil
	case float64:
		return value.NumberOrInt32(x), nil
	case int:
		return value.NumberOrInt32(float64(x)), nil
	case int64:
		return value.NumberOrInt32(float64(x)), nil
	case string:
		off, err := vm.allocString(x)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	case []any:
		arrOff, err := vm.allocArray(uint32(len(x)))
		if err != nil {
			return value.Undefined(), err
		}
		uA := vm.pinOff(&arrOff)
		defer uA()
		for _, item := range x {
			ev, err := vm.goToValueDepth(item, depth+1)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, ev); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(arrOff), nil
	case map[string]any:
		protoOff := vm.arena.GetRoot(arena.RootObjectProto)
		propCap := arena.PropTableCapForCount(uint32(len(x)))
		var (
			objOff uint32
			err    error
		)
		if propCap > 0 {
			objOff, err = vm.allocObjectWithPropCap(protoOff, propCap)
			if err != nil && propCap > 4 && errors.Is(err, libcm.ErrOutOfMemory) {
				objOff, err = vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			}
		} else {
			objOff, err = vm.allocObject(protoOff)
		}
		if err != nil {
			return value.Undefined(), err
		}
		uO := vm.pinOff(&objOff)
		defer uO()
		for k, val := range x {
			ev, err := vm.goToValueDepth(val, depth+1)
			if err != nil {
				return value.Undefined(), err
			}
			if err := vm.objectSetName(objOff, k, ev); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(objOff), nil
	default:
		return value.Undefined(), nil
	}
}

// ValueToGo converts an arena Value into a JSON-normalized Go value
// (nil, bool, float64, string, []any, map[string]any), enforcing
// Config.MaxJSONDepth and Config.MaxOutputBytes.
func (vm *VM) ValueToGo(v value.Value) (any, error) {
	budget := vm.cfg.MaxOutputBytes
	if !v.IsObject() {
		return vm.valueToGoRec(v, 0, &budget, nil)
	}
	visiting := make(map[uint32]bool)
	return vm.valueToGoRec(v, 0, &budget, visiting)
}

func (vm *VM) valueToGoRec(v value.Value, depth int, budget *int, visiting map[uint32]bool) (any, error) {
	if depth > vm.cfg.MaxJSONDepth {
		return nil, fmt.Errorf("libcm: MaxJSONDepth (%d) exceeded", vm.cfg.MaxJSONDepth)
	}
	if v.IsUndefined() || v.IsNull() || v.IsHole() || v.IsTDZ() {
		*budget -= 4
		if *budget < 0 {
			return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
		}
		return nil, nil
	}
	if v.IsBool() {
		*budget -= 5
		if *budget < 0 {
			return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
		}
		return v.AsBool(), nil
	}
	if v.IsNumber() {
		*budget -= 8
		if *budget < 0 {
			return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
		}
		f := v.AsFloat64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, nil
		}
		return f, nil
	}
	if v.IsString() {
		s := vm.arena.ReadString(v.RefOffset())
		*budget -= len(s) + 2
		if *budget < 0 {
			return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
		}
		return s, nil
	}
	if !v.IsObject() {
		return nil, nil
	}
	off := v.RefOffset()
	k := vm.arena.CellKindOf(off)
	if k == arena.KindClosure || (k == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) {
		return nil, nil
	}
	if visiting[off] {
		return nil, vm.throwNewError("TypeError", "Converting circular structure to JSON")
	}
	visiting[off] = true
	defer delete(visiting, off)

	if k == arena.KindArray {
		n := vm.arena.ArrayLen(off)
		if err := vm.checkArrayAllocLimit(uint64(n), 16); err != nil {
			return nil, err
		}
		out := make([]any, n)
		*budget -= 2
		for i := uint32(0); i < n; i++ {
			ev, err := vm.valueToGoRec(vm.arena.ArrayGet(off, i), depth+1, budget, visiting)
			if err != nil {
				return nil, err
			}
			out[i] = ev
		}
		return out, nil
	}

	if k == arena.KindObject {
		if (vm.arena.CellFlagsOf(off) & objFlagDate) != 0 {
			s, err := vm.dateToISOString(off)
			if err != nil {
				return nil, err
			}
			*budget -= len(s) + 2
			return s, nil
		}
		keys := vm.arena.ObjectKeys(off)
		out := make(map[string]any, len(keys))
		*budget -= 2
		for _, kOff := range keys {
			ks := vm.arena.ReadString(kOff)
			if isInternalKey(ks) {
				continue
			}
			val, _ := vm.arena.ObjectGet(off, kOff)
			if val.IsUndefined() {
				continue
			}
			if val.IsObject() {
				vk := vm.arena.CellKindOf(val.RefOffset())
				if vk == arena.KindClosure || (vk == arena.KindObject && (vm.arena.CellFlagsOf(val.RefOffset())&objFlagNativeFn) != 0) {
					continue
				}
			}
			*budget -= len(ks) + 3
			if *budget < 0 {
				return nil, fmt.Errorf("libcm: MaxOutputBytes (%d) exceeded", vm.cfg.MaxOutputBytes)
			}
			ev, err := vm.valueToGoRec(val, depth+1, budget, visiting)
			if err != nil {
				return nil, err
			}
			out[ks] = ev
		}
		return out, nil
	}
	return nil, nil
}

func (vm *VM) deletePropertyNoThrow(obj value.Value, keyAtom uint32) error {
	if !obj.IsObject() {
		return nil
	}
	off := obj.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindProxy {
		_, err := vm.proxyDeleteProperty(off, vm.keyAtomToValue(keyAtom))
		return err
	}
	if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
		return nil
	}
	if vm.isInternalKeyAtom(keyAtom) {
		return nil
	}
	switch vm.arena.CellKindOf(off) {
	case arena.KindObject, arena.KindClosure:
		if _, fl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
			if (fl & arena.PropFlagConfigurable) == 0 {
				return nil
			}
			vm.arena.ObjectDelete(off, keyAtom)
		}
	case arena.KindArray:
		if keyAtom == vm.atoms.length {
			return nil
		}
		if vm.arena.ArrayPropTable(off) != arena.NullOffset {
			if _, fl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
				if (fl & arena.PropFlagConfigurable) == 0 {
					return nil
				}
				vm.arena.ObjectDelete(off, keyAtom)
				return nil
			}
		}
		if vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if idx, ok := vm.arena.StringParseArrayIndex(keyAtom); ok {
				vm.arena.ArrayClearDenseElem(off, idx)
			}
		}
	}
	return nil
}

// internalizeJSONProperty implements ES262 InternalizeJSONProperty(holder, name, reviver).
func (vm *VM) internalizeJSONProperty(holder value.Value, nameAtom uint32, reviver value.Value, srcNode *jsonSourceNode, depth int) (value.Value, error) {
	if depth > vm.cfg.MaxJSONDepth {
		return value.Undefined(), vm.throwNewError("RangeError", "JSON maximum nesting depth exceeded")
	}
	if err := vm.chargeFuel(1); err != nil {
		return value.Undefined(), err
	}
	uHolder := vm.pinVal(&holder)
	defer uHolder()
	uName := vm.pinOff(&nameAtom)
	defer uName()
	uRev := vm.pinVal(&reviver)
	defer uRev()

	val, err := vm.getPropertyAtom(holder, nameAtom)
	if err != nil {
		return value.Undefined(), err
	}
	uVal := vm.pinVal(&val)
	defer uVal()

	if val.IsObject() {
		isArr, err := vm.isArrayValue(val)
		if err != nil {
			return value.Undefined(), err
		}
		if isArr {
			lenVal, err := vm.getPropertyAtom(val, vm.atoms.length)
			if err != nil {
				return value.Undefined(), err
			}
			arrLen, err := vm.toLengthVal(lenVal)
			if err != nil {
				return value.Undefined(), err
			}
			for i := int64(0); i < arrLen; i++ {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				propAtom, err := vm.internString(strconv.FormatInt(i, 10))
				if err != nil {
					return value.Undefined(), err
				}
				uProp := vm.pinOff(&propAtom)
				var elemNode *jsonSourceNode
				if srcNode != nil && i < int64(len(srcNode.elems)) {
					elemNode = srcNode.elems[i]
				}
				newElem, err := vm.internalizeJSONProperty(val, propAtom, reviver, elemNode, depth+1)
				if err != nil {
					uProp()
					return value.Undefined(), err
				}
				uNew := vm.pinVal(&newElem)
				if newElem.IsUndefined() {
					err = vm.deletePropertyNoThrow(val, propAtom)
				} else {
					_, err = vm.createDataProperty(val, propAtom, newElem, false)
				}
				uNew()
				uProp()
				if err != nil {
					return value.Undefined(), err
				}
			}
		} else {
			keysArrVal, err := vm.objectOwnKeysArray(val)
			if err != nil {
				return value.Undefined(), err
			}
			uKeys := vm.pinVal(&keysArrVal)
			defer uKeys()
			n := vm.arena.ArrayLen(keysArrVal.RefOffset())
			for i := uint32(0); i < n; i++ {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				kVal := vm.arena.ArrayGet(keysArrVal.RefOffset(), i)
				if kVal.IsSymbol() {
					continue
				}
				propAtom, err := vm.propKeyAtom(kVal)
				if err != nil {
					return value.Undefined(), err
				}
				uProp := vm.pinOff(&propAtom)
				var childNode *jsonSourceNode
				if srcNode != nil && srcNode.children != nil {
					childNode = srcNode.children[vm.arena.ReadString(propAtom)]
				}
				newElem, err := vm.internalizeJSONProperty(val, propAtom, reviver, childNode, depth+1)
				if err != nil {
					uProp()
					return value.Undefined(), err
				}
				uNew := vm.pinVal(&newElem)
				if newElem.IsUndefined() {
					err = vm.deletePropertyNoThrow(val, propAtom)
				} else {
					_, err = vm.createDataProperty(val, propAtom, newElem, false)
				}
				uNew()
				uProp()
				if err != nil {
					return value.Undefined(), err
				}
			}
		}
	}

	ctxOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	uCtx := vm.pinOff(&ctxOff)
	defer uCtx()
	if srcNode != nil && srcNode.isPrim && vm.sameValue(val, vm.pinVals[srcNode.valPin]) {
		srcStrOff, err := vm.allocString(srcNode.source)
		if err != nil {
			return value.Undefined(), err
		}
		srcAtom, err := vm.internString("source")
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(ctxOff, srcAtom, value.StringRef(srcStrOff), arena.PropFlagDefault); err != nil {
			return value.Undefined(), err
		}
	}
	return vm.callValue(reviver, holder, []value.Value{value.StringRef(nameAtom), val, value.ObjectRef(ctxOff)})
}
