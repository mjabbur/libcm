package vm

import (
	"math"
	"math/big"
	"math/bits"
	"math/rand/v2"
	"strconv"
	"strings"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

const (
	jsMaxSafeInteger = 9007199254740991.0
	jsMinSafeInteger = -9007199254740991.0
	jsEpsilon        = 2.220446049250313e-16
)

func (vm *VM) thisNumberValue(v value.Value, method string) (float64, error) {
	if v.IsNumber() {
		return v.AsFloat64(), nil
	}
	if prim, ok := vm.unboxPrimitive(v); ok && prim.IsNumber() {
		return prim.AsFloat64(), nil
	}
	return 0, vm.throwNewError("TypeError", "Number.prototype."+method+" requires that 'this' be a Number")
}

func (vm *VM) thisBoolValue(v value.Value, method string) (bool, error) {
	if v.IsBool() {
		return v.AsBool(), nil
	}
	if prim, ok := vm.unboxPrimitive(v); ok && prim.IsBool() {
		return prim.AsBool(), nil
	}
	return false, vm.throwNewError("TypeError", "Boolean.prototype."+method+" requires that 'this' be a Boolean")
}

func roundFloatToDecimalDigits(absX float64, scale10 int) string {
	bits := math.Float64bits(absX)
	expBits := int((bits >> 52) & 0x7FF)
	frac := bits & ((1 << 52) - 1)
	var mant uint64
	var exp2 int
	if expBits == 0 {
		mant = frac
		exp2 = 1 - 1023 - 52
	} else {
		mant = (1 << 52) | frac
		exp2 = expBits - 1023 - 52
	}
	num := new(big.Int).SetUint64(mant)
	den := big.NewInt(1)
	if exp2 > 0 {
		num.Lsh(num, uint(exp2))
	} else if exp2 < 0 {
		den.Lsh(den, uint(-exp2))
	}
	if scale10 > 0 {
		p10 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale10)), nil)
		num.Mul(num, p10)
	} else if scale10 < 0 {
		p10 := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-scale10)), nil)
		den.Mul(den, p10)
	}
	var rem big.Int
	q, _ := new(big.Int).QuoRem(num, den, &rem)
	rem.Lsh(&rem, 1)
	if rem.Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	return q.String()
}

func exactDecimalExpAndRound(absX float64, sigDigits int) (string, int) {
	bits := math.Float64bits(absX)
	expBits := int((bits >> 52) & 0x7FF)
	frac := bits & ((1 << 52) - 1)
	var mant uint64
	var exp2 int
	if expBits == 0 {
		mant = frac
		exp2 = 1 - 1023 - 52
	} else {
		mant = (1 << 52) | frac
		exp2 = expBits - 1023 - 52
	}
	num := new(big.Int).SetUint64(mant)
	den := big.NewInt(1)
	if exp2 > 0 {
		num.Lsh(num, uint(exp2))
	} else if exp2 < 0 {
		den.Lsh(den, uint(-exp2))
	}
	e := int(math.Floor(math.Log10(absX)))
	ten := big.NewInt(10)
	cmpPow10 := func(p int) int {
		lhs := new(big.Int).Set(num)
		rhs := new(big.Int).Set(den)
		if p > 0 {
			rhs.Mul(rhs, new(big.Int).Exp(ten, big.NewInt(int64(p)), nil))
		} else if p < 0 {
			lhs.Mul(lhs, new(big.Int).Exp(ten, big.NewInt(int64(-p)), nil))
		}
		return lhs.Cmp(rhs)
	}
	for cmpPow10(e) < 0 {
		e--
	}
	for cmpPow10(e+1) >= 0 {
		e++
	}
	scale := sigDigits - 1 - e
	sNum := new(big.Int).Set(num)
	sDen := new(big.Int).Set(den)
	if scale > 0 {
		sNum.Mul(sNum, new(big.Int).Exp(ten, big.NewInt(int64(scale)), nil))
	} else if scale < 0 {
		sDen.Mul(sDen, new(big.Int).Exp(ten, big.NewInt(int64(-scale)), nil))
	}
	var rem big.Int
	q, _ := new(big.Int).QuoRem(sNum, sDen, &rem)
	rem.Lsh(&rem, 1)
	if rem.Cmp(sDen) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	m := q.String()
	if len(m) > sigDigits {
		m = m[:sigDigits]
		e++
	}
	return m, e
}

func formatExpString(sign, m string, e int) string {
	var sb strings.Builder
	sb.WriteString(sign)
	sb.WriteByte(m[0])
	if len(m) > 1 {
		sb.WriteByte('.')
		sb.WriteString(m[1:])
	}
	sb.WriteByte('e')
	if e >= 0 {
		sb.WriteByte('+')
		sb.WriteString(strconv.Itoa(e))
	} else {
		sb.WriteByte('-')
		sb.WriteString(strconv.Itoa(-e))
	}
	return sb.String()
}

func (vm *VM) initMathNumStdlib() error {
	// ---- Number.prototype ----
	np := vm.getWellKnown(wkNumberProto)
	uNP := vm.pinOff(&np)
	defer uNP()
	if err := vm.objectSetName(np, slotPrimitiveVal, value.Int32(0)); err != nil {
		return err
	}
	if err := vm.setMethodLen(np, "toFixed", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		x, err := vm.thisNumberValue(thisVal, "toFixed")
		if err != nil {
			return value.Undefined(), err
		}
		var fd float64
		if len(args) > 0 && !args[0].IsUndefined() {
			fd, err = vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if fd < 0 || fd > 100 || math.IsInf(fd, 0) {
			return value.Undefined(), vm.throwNewError("RangeError", "toFixed() digits argument must be between 0 and 100")
		}
		f := int(fd)
		var s string
		if math.IsNaN(x) {
			s = "NaN"
		} else if math.Abs(x) >= 1e21 {
			s = formatJSNumber(x)
		} else {
			sign := ""
			if x < 0 {
				sign = "-"
				x = -x
			}
			var m string
			if x == 0 {
				m = strings.Repeat("0", f+1)
			} else {
				m = roundFloatToDecimalDigits(x, f)
				if len(m) <= f {
					m = strings.Repeat("0", f+1-len(m)) + m
				}
			}
			if f > 0 {
				k := len(m)
				s = sign + m[:k-f] + "." + m[k-f:]
			} else {
				s = sign + m
			}
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(np, "toString", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		f, err := vm.thisNumberValue(thisVal, "toString")
		if err != nil {
			return value.Undefined(), err
		}
		radix := 10
		if len(args) > 0 && !args[0].IsUndefined() {
			rNum, err := vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if rNum < 2 || rNum > 36 {
				return value.Undefined(), vm.throwNewError("RangeError", "toString() radix argument must be between 2 and 36")
			}
			radix = int(rNum)
		}
		var s string
		if radix == 10 || math.IsNaN(f) || math.IsInf(f, 0) {
			s = formatJSNumber(f)
		} else if f == 0 {
			s = "0"
		} else if math.Abs(f) < 9223372036854775808 && math.Trunc(f) == f {
			s = strconv.FormatInt(int64(f), radix)
		} else {
			var bi big.Int
			new(big.Float).SetFloat64(f).Int(&bi)
			s = bi.Text(radix)
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(np, "toExponential", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		x, err := vm.thisNumberValue(thisVal, "toExponential")
		if err != nil {
			return value.Undefined(), err
		}
		hasFD := len(args) > 0 && !args[0].IsUndefined()
		var fd float64
		if hasFD {
			fd, err = vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		var s string
		if math.IsNaN(x) {
			s = "NaN"
		} else if math.IsInf(x, 1) {
			s = "Infinity"
		} else if math.IsInf(x, -1) {
			s = "-Infinity"
		} else {
			if hasFD && (fd < 0 || fd > 100 || math.IsInf(fd, 0)) {
				return value.Undefined(), vm.throwNewError("RangeError", "toExponential() argument must be between 0 and 100")
			}
			sign := ""
			if x < 0 {
				sign = "-"
				x = -x
			}
			if x == 0 {
				fi := int(fd)
				m := strings.Repeat("0", fi+1)
				s = formatExpString("", m, 0)
			} else if !hasFD {
				s = strconv.FormatFloat(x, 'e', -1, 64)
				if idx := strings.IndexByte(s, 'e'); idx >= 0 && idx+3 < len(s) && s[idx+2] == '0' {
					s = s[:idx+2] + s[idx+3:]
				}
				s = sign + s
			} else {
				fi := int(fd)
				m, e := exactDecimalExpAndRound(x, fi+1)
				s = formatExpString(sign, m, e)
			}
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(np, "toPrecision", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		x, err := vm.thisNumberValue(thisVal, "toPrecision")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || args[0].IsUndefined() {
			off, err := vm.allocString(formatJSNumber(x))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		pd, err := vm.toIntegerOrInfinity(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		var s string
		if math.IsNaN(x) {
			s = "NaN"
		} else if math.IsInf(x, 1) {
			s = "Infinity"
		} else if math.IsInf(x, -1) {
			s = "-Infinity"
		} else {
			if pd < 1 || pd > 100 || math.IsInf(pd, 0) {
				return value.Undefined(), vm.throwNewError("RangeError", "toPrecision() argument must be between 1 and 100")
			}
			p := int(pd)
			sign := ""
			if x < 0 {
				sign = "-"
				x = -x
			}
			var m string
			var e int
			if x == 0 {
				sign = ""
				m = strings.Repeat("0", p)
				e = 0
			} else {
				m, e = exactDecimalExpAndRound(x, p)
			}
			if e < -6 || e >= p {
				s = formatExpString(sign, m, e)
			} else if e == p-1 {
				s = sign + m
			} else if e >= 0 {
				s = sign + m[:e+1] + "." + m[e+1:]
			} else {
				s = sign + "0." + strings.Repeat("0", -(e+1)) + m
			}
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(np, "toLocaleString", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		f, err := vm.thisNumberValue(thisVal, "toLocaleString")
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(formatJSNumber(f))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(np, "valueOf", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		f, err := vm.thisNumberValue(thisVal, "valueOf")
		if err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(f), nil
	}); err != nil {
		return err
	}

	// ---- Number constructor/function + statics ----
	numCtor, err := vm.registerNativeCtor("Number", 1, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		res := value.Int32(0)
		if len(args) > 0 {
			v := args[0]
			if v.IsBigInt() {
				f, _ := vm.valueToBigInt(v).Float64()
				res = value.NumberOrInt32(f)
			} else {
				f, err := vm.toNumberVal(v)
				if err != nil {
					return value.Undefined(), err
				}
				res = value.NumberOrInt32(f)
			}
		}
		if isNew {
			return vm.toObject(res)
		}
		return res, nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkNumberCtor, numCtor)
	uNum := vm.pinOff(&numCtor)
	defer uNum()
	if err := vm.objectDefineProp(numCtor, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkNumberProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkNumberProto), vm.atoms.constructor, value.ObjectRef(numCtor), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	_ = vm.defineBuiltinProp(numCtor, "MAX_VALUE", value.Number(math.MaxFloat64), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(numCtor, "MIN_VALUE", value.Number(math.SmallestNonzeroFloat64), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(numCtor, "MAX_SAFE_INTEGER", value.Number(jsMaxSafeInteger), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(numCtor, "MIN_SAFE_INTEGER", value.Number(jsMinSafeInteger), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(numCtor, "EPSILON", value.Number(jsEpsilon), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(numCtor, "NaN", value.Number(math.NaN()), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(numCtor, "POSITIVE_INFINITY", value.Number(math.Inf(1)), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(numCtor, "NEGATIVE_INFINITY", value.Number(math.Inf(-1)), arena.PropFlagLive)

	if err := vm.setMethodLen(numCtor, "isNaN", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsNumber() {
			return value.Bool(false), nil
		}
		return value.Bool(math.IsNaN(args[0].AsFloat64())), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(numCtor, "isFinite", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsNumber() {
			return value.Bool(false), nil
		}
		f := args[0].AsFloat64()
		return value.Bool(!math.IsNaN(f) && !math.IsInf(f, 0)), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(numCtor, "isInteger", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsNumber() {
			return value.Bool(false), nil
		}
		f := args[0].AsFloat64()
		return value.Bool(!math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(numCtor, "isSafeInteger", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsNumber() {
			return value.Bool(false), nil
		}
		f := args[0].AsFloat64()
		return value.Bool(!math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f && f >= jsMinSafeInteger && f <= jsMaxSafeInteger), nil
	}); err != nil {
		return err
	}

	parseIntFn := func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Number(math.NaN()), nil
		}
		rawStr, err := vm.toStringVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.chargeFuel(1 + uint64(len(rawStr))/32); err != nil {
			return value.Undefined(), err
		}
		s := strings.TrimSpace(rawStr)
		if s == "" {
			return value.Number(math.NaN()), nil
		}
		neg := false
		if s[0] == '-' {
			neg = true
			s = s[1:]
		} else if s[0] == '+' {
			s = s[1:]
		}
		radix := 0
		if len(args) > 1 && !args[1].IsUndefined() {
			rf, err := vm.toNumberVal(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			radix = int(vm.toInt32(value.Number(rf)))
		}
		if radix == 0 {
			if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
				radix = 16
				s = s[2:]
			} else {
				radix = 10
			}
		} else if radix == 16 && (strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X")) {
			s = s[2:]
		}
		if radix < 2 || radix > 36 {
			return value.Number(math.NaN()), nil
		}
		var result float64
		digits := 0
		for i := 0; i < len(s); i++ {
			d := digitValue(s[i])
			if d < 0 || d >= radix {
				break
			}
			result = result*float64(radix) + float64(d)
			digits++
		}
		if digits == 0 {
			return value.Number(math.NaN()), nil
		}
		if neg {
			result = -result
		}
		return value.NumberOrInt32(result), nil
	}

	parseFloatFn := func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Number(math.NaN()), nil
		}
		rawStr, err := vm.toStringVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.chargeFuel(1 + uint64(len(rawStr))/32); err != nil {
			return value.Undefined(), err
		}
		s := strings.TrimSpace(rawStr)
		if s == "" {
			return value.Number(math.NaN()), nil
		}
		if strings.HasPrefix(s, "Infinity") || strings.HasPrefix(s, "+Infinity") {
			return value.Number(math.Inf(1)), nil
		}
		if strings.HasPrefix(s, "-Infinity") {
			return value.Number(math.Inf(-1)), nil
		}
		// Match longest valid float prefix.
		end := scanFloatPrefix(s)
		if end == 0 {
			return value.Number(math.NaN()), nil
		}
		f, err := strconv.ParseFloat(s[:end], 64)
		if err != nil {
			return value.Number(math.NaN()), nil
		}
		return value.NumberOrInt32(f), nil
	}

	parseIntObj, err := vm.registerNativeLen("parseInt", 2, parseIntFn)
	if err != nil {
		return err
	}
	uParseInt := vm.pinOff(&parseIntObj)
	defer uParseInt()
	parseFloatObj, err := vm.registerNativeLen("parseFloat", 1, parseFloatFn)
	if err != nil {
		return err
	}
	uParseFloat := vm.pinOff(&parseFloatObj)
	defer uParseFloat()
	if parseIntAtom, err := vm.internString("parseInt"); err != nil {
		return err
	} else if err := vm.objectDefineProp(numCtor, parseIntAtom, value.ObjectRef(parseIntObj), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if parseFloatAtom, err := vm.internString("parseFloat"); err != nil {
		return err
	} else if err := vm.objectDefineProp(numCtor, parseFloatAtom, value.ObjectRef(parseFloatObj), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// ---- Boolean ----
	bp := vm.getWellKnown(wkBooleanProto)
	uBP := vm.pinOff(&bp)
	defer uBP()
	if err := vm.objectSetName(bp, slotPrimitiveVal, value.Bool(false)); err != nil {
		return err
	}
	if err := vm.setMethodLen(bp, "toString", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		b, err := vm.thisBoolValue(thisVal, "toString")
		if err != nil {
			return value.Undefined(), err
		}
		s := "false"
		if b {
			s = "true"
		}
		off, err := vm.internString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(bp, "valueOf", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		b, err := vm.thisBoolValue(thisVal, "valueOf")
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(b), nil
	}); err != nil {
		return err
	}
	boolCtor, err := vm.registerNativeCtor("Boolean", 1, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		b := false
		if len(args) > 0 {
			b = vm.isTruthy(args[0])
		}
		res := value.Bool(b)
		if isNew {
			return vm.toObject(res)
		}
		return res, nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkBooleanCtor, boolCtor)
	uBool := vm.pinOff(&boolCtor)
	defer uBool()
	if err := vm.objectDefineProp(boolCtor, vm.atoms.prototype, value.ObjectRef(bp), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(bp, vm.atoms.constructor, value.ObjectRef(boolCtor), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// ---- Math ----
	mathOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.setWellKnown(wkMathObj, mathOff)
	uMath := vm.pinOff(&mathOff)
	defer uMath()
	_ = vm.defineBuiltinProp(mathOff, "PI", value.Number(math.Pi), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(mathOff, "E", value.Number(math.E), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(mathOff, "LN10", value.Number(math.Ln10), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(mathOff, "LN2", value.Number(math.Ln2), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(mathOff, "LOG10E", value.Number(math.Log10E), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(mathOff, "LOG2E", value.Number(math.Log2E), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(mathOff, "SQRT1_2", value.Number(1.0/math.Sqrt2), arena.PropFlagLive)
	_ = vm.defineBuiltinProp(mathOff, "SQRT2", value.Number(math.Sqrt2), arena.PropFlagLive)
	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		if sOff, err := vm.internString("Math"); err == nil {
			_ = vm.objectDefineProp(mathOff, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		}
	}

	unaryMath := func(name string, fn func(float64) float64) error {
		return vm.setMethodLen(mathOff, name, 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			if len(args) == 0 {
				return value.Number(math.NaN()), nil
			}
			f, err := vm.toNumberVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			return value.NumberOrInt32(fn(f)), nil
		})
	}
	_ = unaryMath("abs", math.Abs)
	_ = unaryMath("acos", math.Acos)
	_ = unaryMath("acosh", math.Acosh)
	_ = unaryMath("asin", math.Asin)
	_ = unaryMath("asinh", math.Asinh)
	_ = unaryMath("atan", math.Atan)
	_ = unaryMath("atanh", math.Atanh)
	_ = unaryMath("cbrt", math.Cbrt)
	_ = unaryMath("ceil", math.Ceil)
	_ = unaryMath("clz32", func(f float64) float64 {
		return float64(bits.LeadingZeros32(vm.toUint32(value.Number(f))))
	})
	_ = unaryMath("cos", math.Cos)
	_ = unaryMath("cosh", math.Cosh)
	_ = unaryMath("exp", math.Exp)
	_ = unaryMath("expm1", math.Expm1)
	_ = unaryMath("floor", math.Floor)
	_ = unaryMath("fround", func(f float64) float64 {
		return float64(float32(f))
	})
	_ = unaryMath("log", math.Log)
	_ = unaryMath("log1p", math.Log1p)
	_ = unaryMath("log10", math.Log10)
	_ = unaryMath("log2", math.Log2)
	_ = unaryMath("sin", math.Sin)
	_ = unaryMath("sinh", math.Sinh)
	_ = unaryMath("sqrt", math.Sqrt)
	_ = unaryMath("tan", math.Tan)
	_ = unaryMath("tanh", math.Tanh)
	_ = unaryMath("trunc", math.Trunc)
	_ = vm.setMethodLen(mathOff, "atan2", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) < 2 {
			return value.Number(math.NaN()), nil
		}
		y, err := vm.toNumberVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		x, err := vm.toNumberVal(args[1])
		if err != nil {
			return value.Undefined(), err
		}
		return value.Number(math.Atan2(y, x)), nil
	})
	_ = vm.setMethodLen(mathOff, "hypot", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Int32(0), nil
		}
		hasInf := false
		hasNaN := false
		var sumSq float64
		for _, a := range args {
			f, err := vm.toNumberVal(a)
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, 0) {
				hasInf = true
			} else if math.IsNaN(f) {
				hasNaN = true
			} else {
				sumSq += f * f
			}
		}
		if hasInf {
			return value.Number(math.Inf(1)), nil
		}
		if hasNaN {
			return value.Number(math.NaN()), nil
		}
		return value.NumberOrInt32(math.Sqrt(sumSq)), nil
	})
	_ = vm.setMethodLen(mathOff, "imul", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var a, b uint32
		if len(args) > 0 {
			fa, err := vm.toNumberVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			a = vm.toUint32(value.Number(fa))
		}
		if len(args) > 1 {
			fb, err := vm.toNumberVal(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			b = vm.toUint32(value.Number(fb))
		}
		return value.Int32(int32(a * b)), nil
	})
	_ = vm.setMethodLen(mathOff, "random", 0, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Number(rand.Float64()), nil
	})
	_ = unaryMath("round", func(f float64) float64 {
		if math.IsNaN(f) || math.IsInf(f, 0) || f == 0 {
			return f
		}
		if f >= -0.5 && f < 0 {
			return math.Copysign(0, -1)
		}
		if f > 0 && f < 0.5 {
			return 0
		}
		if math.Abs(f) >= 4503599627370496 {
			return f
		}
		t := math.Trunc(f)
		frac := f - t
		if frac >= 0.5 {
			return t + 1
		}
		if frac < -0.5 {
			return t - 1
		}
		return t
	})
	_ = unaryMath("sign", func(f float64) float64 {
		if math.IsNaN(f) || f == 0 {
			return f
		}
		if f > 0 {
			return 1
		}
		return -1
	})
	_ = unaryMath("f16round", func(f float64) float64 {
		return float16BitsToFloat64(float64ToFloat16Bits(f))
	})
	_ = vm.setMethodLen(mathOff, "pow", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) < 2 {
			return value.Number(math.NaN()), nil
		}
		u1 := vm.pinVal(&args[1])
		defer u1()
		base, err := vm.toNumberVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		exp, err := vm.toNumberVal(args[1])
		if err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(jsPow(base, exp)), nil
	})
	_ = vm.setMethodLen(mathOff, "min", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		res := math.Inf(1)
		hasNaN := false
		for i := range args {
			f, err := vm.toNumberVal(args[i])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsNaN(f) {
				hasNaN = true
			} else if !hasNaN && (f < res || (f == 0 && res == 0 && math.Signbit(f))) {
				res = f
			}
		}
		if hasNaN {
			return value.Number(math.NaN()), nil
		}
		return value.NumberOrInt32(res), nil
	})
	_ = vm.setMethodLen(mathOff, "max", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		res := math.Inf(-1)
		hasNaN := false
		for i := range args {
			f, err := vm.toNumberVal(args[i])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsNaN(f) {
				hasNaN = true
			} else if !hasNaN && (f > res || (f == 0 && res == 0 && !math.Signbit(f))) {
				res = f
			}
		}
		if hasNaN {
			return value.Number(math.NaN()), nil
		}
		return value.NumberOrInt32(res), nil
	})
	_ = vm.setMethodLen(mathOff, "sumPrecise", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		items := value.Undefined()
		if len(args) > 0 {
			items = args[0]
		}
		uItems := vm.pinVal(&items)
		defer uItems()
		it, err := vm.createIterator(items)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&it)
		defer uIt()
		nextFn, err := vm.getIteratorDirect(it)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()

		const (
			sumMinusZero = iota
			sumFinite
			sumPlusInf
			sumMinusInf
			sumNaN
		)
		state := sumMinusZero
		var acc, tmp big.Int
		for {
			nextVal, done, err := vm.iterStepWithNext(it, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			if !nextVal.IsNumber() {
				vm.iterCloseBestEffort(it)
				return value.Undefined(), vm.throwNewError("TypeError", "Math.sumPrecise requires all elements to be Numbers")
			}
			n := nextVal.AsFloat64()
			if state == sumNaN {
				continue
			}
			if math.IsNaN(n) {
				state = sumNaN
				continue
			}
			if math.IsInf(n, 1) {
				if state == sumMinusInf {
					state = sumNaN
				} else {
					state = sumPlusInf
				}
				continue
			}
			if math.IsInf(n, -1) {
				if state == sumPlusInf {
					state = sumNaN
				} else {
					state = sumMinusInf
				}
				continue
			}
			if state == sumPlusInf || state == sumMinusInf {
				continue
			}
			if n == 0 {
				if !math.Signbit(n) {
					state = sumFinite
				}
				continue
			}
			state = sumFinite
			b := math.Float64bits(n)
			sign := (b >> 63) != 0
			exp := int((b >> 52) & 0x7FF)
			frac := b & ((uint64(1) << 52) - 1)
			var mant uint64
			var shift uint
			if exp == 0 {
				mant = frac
				shift = 0
			} else {
				mant = (uint64(1) << 52) | frac
				shift = uint(exp - 1)
			}
			tmp.SetUint64(mant)
			tmp.Lsh(&tmp, shift)
			if sign {
				acc.Sub(&acc, &tmp)
			} else {
				acc.Add(&acc, &tmp)
			}
		}

		switch state {
		case sumNaN:
			return value.Number(math.NaN()), nil
		case sumPlusInf:
			return value.Number(math.Inf(1)), nil
		case sumMinusInf:
			return value.Number(math.Inf(-1)), nil
		case sumMinusZero:
			return value.Number(math.Copysign(0, -1)), nil
		default:
			if acc.Sign() == 0 {
				return value.Int32(0), nil
			}
			var denom big.Int
			denom.SetBit(&denom, 1074, 1)
			var r big.Rat
			r.SetFrac(&acc, &denom)
			f, _ := r.Float64()
			return value.NumberOrInt32(f), nil
		}
	})

	// Attach globals.
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	_ = vm.defineGlobal("Number", value.ObjectRef(numCtor))
	_ = vm.defineGlobal("Boolean", value.ObjectRef(boolCtor))
	_ = vm.defineGlobal("Math", value.ObjectRef(mathOff))
	_ = vm.defineGlobal("parseInt", value.ObjectRef(parseIntObj))
	_ = vm.defineGlobal("parseFloat", value.ObjectRef(parseFloatObj))
	_ = vm.setMethodLen(g, "isNaN", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Bool(true), nil
		}
		f, err := vm.toNumberVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(math.IsNaN(f)), nil
	})
	_ = vm.setMethodLen(g, "isFinite", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Bool(false), nil
		}
		f, err := vm.toNumberVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(!math.IsNaN(f) && !math.IsInf(f, 0)), nil
	})
	return nil
}

func digitValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'Z':
		return int(c-'A') + 10
	default:
		return -1
	}
}

func scanFloatPrefix(s string) int {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return 0
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		save := i
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			expDigits++
		}
		if expDigits == 0 {
			return save
		}
	}
	return i
}
