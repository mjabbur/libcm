package vm

import (
	"math"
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

func (vm *VM) initMathNumStdlib() error {
	// ---- Number.prototype ----
	np := vm.getWellKnown(wkNumberProto)
	if err := vm.setMethod(np, "toFixed", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsNumber() {
			return value.Undefined(), vm.throwNewError("TypeError", "Number.prototype.toFixed requires a number")
		}
		digits := 0
		if len(args) > 0 && !args[0].IsUndefined() {
			digits = int(vm.toInt32(args[0]))
		}
		if digits < 0 || digits > 100 {
			return value.Undefined(), vm.throwNewError("RangeError", "toFixed() digits argument must be between 0 and 100")
		}
		f := thisVal.AsFloat64()
		var s string
		if math.IsNaN(f) || math.IsInf(f, 0) {
			s = formatJSNumber(f)
		} else {
			s = strconv.FormatFloat(f, 'f', digits, 64)
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethod(np, "toString", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsNumber() {
			return value.Undefined(), vm.throwNewError("TypeError", "Number.prototype.toString requires a number")
		}
		radix := 10
		if len(args) > 0 && !args[0].IsUndefined() {
			radix = int(vm.toInt32(args[0]))
		}
		if radix < 2 || radix > 36 {
			return value.Undefined(), vm.throwNewError("RangeError", "toString() radix argument must be between 2 and 36")
		}
		f := thisVal.AsFloat64()
		var s string
		if radix == 10 || math.IsNaN(f) || math.IsInf(f, 0) {
			s = formatJSNumber(f)
		} else {
			s = strconv.FormatInt(int64(f), radix)
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	// ---- Number constructor/function + statics ----
	numCtor, err := vm.registerNative("Number", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Int32(0), nil
		}
		v := args[0]
		if v.IsBigInt() {
			f, _ := vm.valueToBigInt(v).Float64()
			return value.NumberOrInt32(f), nil
		}
		f, err := vm.toNumberVal(v)
		if err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(f), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkNumberCtor, numCtor)
	uNum := vm.pinOff(&numCtor)
	defer uNum()
	_ = vm.objectSetName(numCtor, "prototype", value.ObjectRef(vm.getWellKnown(wkNumberProto)))
	_ = vm.objectSetName(numCtor, "MAX_SAFE_INTEGER", value.Number(jsMaxSafeInteger))
	_ = vm.objectSetName(numCtor, "MIN_SAFE_INTEGER", value.Number(jsMinSafeInteger))
	_ = vm.objectSetName(numCtor, "EPSILON", value.Number(jsEpsilon))
	_ = vm.objectSetName(numCtor, "NaN", value.Number(math.NaN()))
	_ = vm.objectSetName(numCtor, "POSITIVE_INFINITY", value.Number(math.Inf(1)))
	_ = vm.objectSetName(numCtor, "NEGATIVE_INFINITY", value.Number(math.Inf(-1)))

	if err := vm.setMethod(numCtor, "isNaN", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsNumber() {
			return value.Bool(false), nil
		}
		return value.Bool(math.IsNaN(args[0].AsFloat64())), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethod(numCtor, "isFinite", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsNumber() {
			return value.Bool(false), nil
		}
		f := args[0].AsFloat64()
		return value.Bool(!math.IsNaN(f) && !math.IsInf(f, 0)), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethod(numCtor, "isInteger", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsNumber() {
			return value.Bool(false), nil
		}
		f := args[0].AsFloat64()
		return value.Bool(!math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethod(numCtor, "isSafeInteger", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		s := strings.TrimSpace(vm.toStringNoAlloc(args[0]))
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
			radix = int(vm.toInt32(args[1]))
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
		s := strings.TrimSpace(vm.toStringNoAlloc(args[0]))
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

	_ = vm.setMethod(numCtor, "parseInt", parseIntFn)
	_ = vm.setMethod(numCtor, "parseFloat", parseFloatFn)

	// ---- Boolean ----
	boolCtor, err := vm.registerNative("Boolean", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Bool(false), nil
		}
		return value.Bool(vm.isTruthy(args[0])), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkBooleanCtor, boolCtor)
	_ = vm.objectSetName(boolCtor, "prototype", value.ObjectRef(vm.getWellKnown(wkBooleanProto)))

	// ---- Math ----
	mathOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.setWellKnown(wkMathObj, mathOff)
	uMath := vm.pinOff(&mathOff)
	defer uMath()
	_ = vm.objectSetName(mathOff, "PI", value.Number(math.Pi))
	_ = vm.objectSetName(mathOff, "E", value.Number(math.E))

	unaryMath := func(name string, fn func(float64) float64) error {
		return vm.setMethod(mathOff, name, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			if len(args) == 0 {
				return value.Number(math.NaN()), nil
			}
			return value.NumberOrInt32(fn(vm.toNumber(args[0]))), nil
		})
	}
	_ = unaryMath("abs", math.Abs)
	_ = unaryMath("ceil", math.Ceil)
	_ = unaryMath("floor", math.Floor)
	_ = unaryMath("trunc", math.Trunc)
	_ = unaryMath("sqrt", math.Sqrt)
	_ = unaryMath("log", math.Log)
	_ = unaryMath("exp", math.Exp)
	_ = unaryMath("round", func(f float64) float64 {
		if math.IsNaN(f) || math.IsInf(f, 0) || f == 0 {
			return f
		}
		// JS Math.round rounds halves toward +Infinity.
		return math.Floor(f + 0.5)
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
	_ = vm.setMethod(mathOff, "pow", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) < 2 {
			return value.Number(math.NaN()), nil
		}
		return value.NumberOrInt32(jsPow(vm.toNumber(args[0]), vm.toNumber(args[1]))), nil
	})
	_ = vm.setMethod(mathOff, "min", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		res := math.Inf(1)
		for _, a := range args {
			f := vm.toNumber(a)
			if math.IsNaN(f) {
				return value.Number(math.NaN()), nil
			}
			if f < res || (f == 0 && res == 0 && math.Signbit(f)) {
				res = f
			}
		}
		return value.NumberOrInt32(res), nil
	})
	_ = vm.setMethod(mathOff, "max", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		res := math.Inf(-1)
		for _, a := range args {
			f := vm.toNumber(a)
			if math.IsNaN(f) {
				return value.Number(math.NaN()), nil
			}
			if f > res || (f == 0 && res == 0 && !math.Signbit(f)) {
				res = f
			}
		}
		return value.NumberOrInt32(res), nil
	})

	// Attach globals.
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	_ = vm.objectSetName(g, "Number", value.ObjectRef(numCtor))
	_ = vm.objectSetName(g, "Boolean", value.ObjectRef(boolCtor))
	_ = vm.objectSetName(g, "Math", value.ObjectRef(mathOff))
	_ = vm.setMethod(g, "parseInt", parseIntFn)
	_ = vm.setMethod(g, "parseFloat", parseFloatFn)
	_ = vm.setMethod(g, "isNaN", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Bool(true), nil
		}
		return value.Bool(math.IsNaN(vm.toNumber(args[0]))), nil
	})
	_ = vm.setMethod(g, "isFinite", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Bool(false), nil
		}
		f := vm.toNumber(args[0])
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
