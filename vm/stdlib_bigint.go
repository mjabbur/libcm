package vm

import (
	"errors"
	"math"
	"math/big"
	"math/bits"
	"strings"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) maxBigIntBits() int64 {
	limit := int64(arena.MaxBigIntBytes) * 8
	if vm != nil && vm.arena != nil && vm.arena.LimitBytes() > 0 {
		arenaBits := int64(vm.arena.LimitBytes()) * 8
		if arenaBits < limit {
			limit = arenaBits
		}
	}
	return limit
}

// allocBigInt stores bi in a canonical KindBigInt arena cell, triggering GC once on OOM.
func (vm *VM) allocBigInt(bi *big.Int) (value.Value, error) {
	if bi == nil || bi.Sign() == 0 {
		return vm.allocBigIntRaw(false, nil)
	}
	if int64(bi.BitLen()) > vm.maxBigIntBits() {
		return value.Undefined(), libcm.ErrOutOfMemory
	}
	return vm.allocBigIntRaw(bi.Sign() < 0, bi.Bytes())
}

func (vm *VM) allocBigIntRaw(neg bool, mag []byte) (value.Value, error) {
	if uint64(len(mag)) > uint64(arena.MaxBigIntBytes) {
		return value.Undefined(), libcm.ErrOutOfMemory
	}
	if err := vm.chargeFuel(1 + uint64(len(mag))/64); err != nil {
		return value.Undefined(), err
	}
	off, err := vm.arena.AllocBigInt(neg, mag)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return value.Undefined(), err
		}
		off, err = vm.arena.AllocBigInt(neg, mag)
	}
	if err != nil {
		return value.Undefined(), err
	}
	return value.BigIntRef(off), nil
}

// Estimate limb operations rather than the size of the result. This also
// bounds individual math/big calls when a host supplies very large fuel.
const maxBigIntWork = 1 << 27

func (vm *VM) chargeBigIntWork(work uint64) error {
	if work > maxBigIntWork {
		return libcm.ErrOutOfFuel
	}
	return vm.chargeFuel(1 + work/16)
}

func (vm *VM) bigIntLimbs(v value.Value) uint64 {
	return (uint64(len(vm.arena.BigIntBytes(v.RefOffset()))) + bits.UintSize/8 - 1) / (bits.UintSize / 8)
}

func (vm *VM) chargeBigIntConversion(limbs uint64, radix int) error {
	if radix&(radix-1) == 0 {
		return vm.chargeBigIntWork(limbs)
	}
	return vm.chargeBigIntWork(limbs + limbs*limbs/4)
}

func (vm *VM) allocBigIntFromDecimal(decStr string) (value.Value, error) {
	// Serialized bytecode constants use signed decimal, not JS prefix syntax.
	if err := vm.chargeFuel(1 + uint64(len(decStr))/32); err != nil {
		return value.Undefined(), err
	}
	digits := strings.TrimLeft(strings.TrimLeft(decStr, "+-"), "0")
	if uint64(len(digits)) > uint64(vm.maxBigIntBits())/3+1 {
		return value.Undefined(), libcm.ErrOutOfMemory
	}
	if err := vm.chargeBigIntConversion((uint64(len(digits))+15)/16, 10); err != nil {
		return value.Undefined(), err
	}
	bi, ok := new(big.Int).SetString(decStr, 10)
	if !ok {
		return value.Undefined(), libcm.ErrSyntax
	}
	return vm.allocBigInt(bi)
}

func (vm *VM) valueToBigInt(v value.Value) *big.Int {
	if !v.IsBigInt() {
		return new(big.Int)
	}
	off := v.RefOffset()
	bi := new(big.Int).SetBytes(vm.arena.BigIntBytes(off))
	if vm.arena.BigIntSign(off) {
		bi.Neg(bi)
	}
	return bi
}

func (vm *VM) bigIntIsZero(v value.Value) bool {
	if !v.IsBigInt() {
		return true
	}
	return len(vm.arena.BigIntBytes(v.RefOffset())) == 0
}

func (vm *VM) bigIntToString(v value.Value, radix int) (string, error) {
	n := uint64(len(vm.arena.BigIntBytes(v.RefOffset())))
	if n*8/uint64(bits.Len(uint(radix))-1)+1 > uint64(vm.memoryBudget()) {
		return "", libcm.ErrOutOfMemory
	}
	if err := vm.chargeBigIntConversion(vm.bigIntLimbs(v), radix); err != nil {
		return "", err
	}
	return vm.valueToBigInt(v).Text(radix), nil
}

// Diagnostic formatting has no error channel. Avoid doing expensive work
// when formatting a thrown value after fuel has already been exhausted.
func (vm *VM) bigIntDiagnostic(v value.Value) string {
	s, err := vm.bigIntToString(v, 10)
	if err != nil {
		return "[BigInt]"
	}
	return s
}

// toBigIntVal implements ES262 ToBigInt(argument).
func (vm *VM) toBigIntVal(v value.Value) (value.Value, error) {
	prim, err := vm.toPrimitive(v, "number")
	if err != nil {
		return value.Undefined(), err
	}
	if prim.IsBigInt() {
		return prim, nil
	}
	if prim.IsBool() {
		if prim.AsBool() {
			return vm.allocBigInt(big.NewInt(1))
		}
		return vm.allocBigInt(new(big.Int))
	}
	if prim.IsString() {
		bi, ok, err := vm.parseBigIntString(unsafeBytesString(vm.arena.StringBytes(prim.RefOffset())))
		if err != nil {
			return value.Undefined(), err
		}
		if !ok {
			return value.Undefined(), vm.throwNewError("SyntaxError", "Cannot convert string to a BigInt")
		}
		return vm.allocBigInt(bi)
	}
	return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert value to a BigInt")
}

// bigIntToUint64Mod returns the low 64 bits (two's complement) of bi per ES262 ToBigInt64/ToBigUint64.
func bigIntToUint64Mod(bi *big.Int) uint64 {
	if bi == nil || bi.Sign() == 0 {
		return 0
	}
	b := bi.Bytes()
	var u uint64
	start := 0
	if len(b) > 8 {
		start = len(b) - 8
	}
	for i := start; i < len(b); i++ {
		u = (u << 8) | uint64(b[i])
	}
	if bi.Sign() < 0 {
		u = -u
	}
	return u
}

func (vm *VM) bigIntEqual(a, b value.Value) bool {
	if !a.IsBigInt() || !b.IsBigInt() {
		return false
	}
	oa, ob := a.RefOffset(), b.RefOffset()
	if oa == ob {
		return true
	}
	if vm.arena.BigIntSign(oa) != vm.arena.BigIntSign(ob) {
		return false
	}
	ba := vm.arena.BigIntBytes(oa)
	bb := vm.arena.BigIntBytes(ob)
	if len(ba) != len(bb) {
		return false
	}
	for i := range ba {
		if ba[i] != bb[i] {
			return false
		}
	}
	return true
}

// bigIntCmpNumber compares a BigInt against a float64 Number.
// Returns (cmp, ok) where ok=false if f is NaN.
func (vm *VM) bigIntCmpNumber(biVal value.Value, f float64) (int, bool) {
	if math.IsNaN(f) {
		return 0, false
	}
	if math.IsInf(f, 1) {
		return -1, true
	}
	if math.IsInf(f, -1) {
		return 1, true
	}
	bi := vm.valueToBigInt(biVal)
	bf := new(big.Float).SetPrec(256).SetFloat64(f)
	biF := new(big.Float).SetPrec(256).SetInt(bi)
	if int(bi.BitLen()) > 200 {
		// Exact comparison using big.Rat for very large BigInts.
		br := new(big.Rat).SetInt(bi)
		fr := new(big.Rat).SetFloat64(f)
		if fr == nil {
			return 0, false
		}
		return br.Cmp(fr), true
	}
	return biF.Cmp(bf), true
}

func (vm *VM) bigIntEqualNumber(biVal value.Value, f float64) bool {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return false
	}
	if math.Trunc(f) != f {
		return false
	}
	cmp, ok := vm.bigIntCmpNumber(biVal, f)
	return ok && cmp == 0
}

func (vm *VM) parseBigIntString(s string) (*big.Int, bool, error) {
	if err := vm.chargeFuel(1 + uint64(len(s))/32); err != nil {
		return nil, false, err
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return new(big.Int), true, nil
	}
	neg := false
	signed := false
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		signed = true
		s = s[1:]
		if s == "" {
			return nil, false, nil
		}
	}
	// ECMAScript StringToBigInt does not allow signs before 0x/0b/0o.
	base := 10
	digits := s
	if len(s) >= 2 && s[0] == '0' {
		switch s[1] {
		case 'x', 'X':
			if signed {
				return nil, false, nil
			}
			base = 16
			digits = s[2:]
		case 'b', 'B':
			if signed {
				return nil, false, nil
			}
			base = 2
			digits = s[2:]
		case 'o', 'O':
			if signed {
				return nil, false, nil
			}
			base = 8
			digits = s[2:]
		}
	}
	if digits == "" {
		return nil, false, nil
	}
	// Reject underscores or signs inside digits.
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c == '_' || c == '+' || c == '-' {
			return nil, false, nil
		}
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return new(big.Int), true, nil
	}
	// Number of bits per digit, rounded down for decimal size rejection.
	bitsPerDigit := bits.Len(uint(base - 1))
	minBitsPerDigit := bits.Len(uint(base)) - 1
	if uint64(len(digits)-1)*uint64(minBitsPerDigit) >= uint64(vm.maxBigIntBits()) {
		return nil, false, libcm.ErrOutOfMemory
	}
	limbs := (uint64(len(digits))*uint64(bitsPerDigit) + 63) / 64
	if err := vm.chargeBigIntConversion(limbs, base); err != nil {
		return nil, false, err
	}
	bi, ok := new(big.Int).SetString(digits, base)
	if !ok {
		return nil, false, nil
	}
	if neg && bi.Sign() != 0 {
		bi.Neg(bi)
	}
	if int64(bi.BitLen()) > vm.maxBigIntBits() {
		return nil, false, libcm.ErrOutOfMemory
	}
	return bi, true, nil
}

// ---- BigInt Operators ----

func (vm *VM) bigIntBinaryOp(op func(a, b *big.Int) (*big.Int, error), aVal, bVal value.Value) (value.Value, error) {
	if err := vm.chargeBigIntWork(vm.bigIntLimbs(aVal) + vm.bigIntLimbs(bVal)); err != nil {
		return value.Undefined(), err
	}
	a := vm.valueToBigInt(aVal)
	b := vm.valueToBigInt(bVal)
	res, err := op(a, b)
	if err != nil {
		return value.Undefined(), err
	}
	return vm.allocBigInt(res)
}

func (vm *VM) opBigIntAdd(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		return new(big.Int).Add(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntUnit(a value.Value, delta int64) (value.Value, error) {
	uA := vm.pinVal(&a)
	defer uA()
	return vm.allocBigInt(new(big.Int).Add(vm.valueToBigInt(a), big.NewInt(delta)))
}

func (vm *VM) opBigIntSub(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		return new(big.Int).Sub(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntMul(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		if x.Sign() != 0 && y.Sign() != 0 && int64(x.BitLen())+int64(y.BitLen()) > vm.maxBigIntBits()+64 {
			return nil, libcm.ErrOutOfMemory
		}
		if err := vm.chargeBigIntWork(uint64(len(x.Bits())) * uint64(len(y.Bits()))); err != nil {
			return nil, err
		}
		return new(big.Int).Mul(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntDiv(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		if y.Sign() == 0 {
			return nil, vm.throwNewError("RangeError", "Division by zero")
		}
		if err := vm.chargeBigIntWork(uint64(len(x.Bits())) * uint64(len(y.Bits()))); err != nil {
			return nil, err
		}
		return new(big.Int).Quo(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntMod(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		if y.Sign() == 0 {
			return nil, vm.throwNewError("RangeError", "Division by zero")
		}
		if err := vm.chargeBigIntWork(uint64(len(x.Bits())) * uint64(len(y.Bits()))); err != nil {
			return nil, err
		}
		return new(big.Int).Rem(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntExp(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		if y.Sign() < 0 {
			return nil, vm.throwNewError("RangeError", "Exponent must be positive")
		}
		if y.Sign() == 0 {
			return big.NewInt(1), nil
		}
		if x.Sign() == 0 {
			return new(big.Int), nil
		}
		if x.Cmp(big.NewInt(1)) == 0 {
			return big.NewInt(1), nil
		}
		if x.Cmp(big.NewInt(-1)) == 0 {
			if y.Bit(0) == 1 {
				return big.NewInt(-1), nil
			}
			return big.NewInt(1), nil
		}
		if !y.IsInt64() {
			return nil, libcm.ErrOutOfMemory
		}
		exp := y.Int64()
		maxBits := vm.maxBigIntBits()
		baseBits := int64(x.BitLen() - 1)
		if exp < 0 || exp > maxBits || (baseBits > 0 && exp > maxBits/baseBits) {
			return nil, libcm.ErrOutOfMemory
		}
		// The sum of squared operand sizes over repeated squaring is
		// dominated by its largest term. Include exponent bit processing.
		limbs := (uint64(exp)*uint64(x.BitLen()) + 63) / 64
		if err := vm.chargeBigIntWork(limbs*limbs + uint64(y.BitLen())); err != nil {
			return nil, err
		}
		return new(big.Int).Exp(x, y, nil), nil
	}, a, b)
}

func (vm *VM) opBigIntNeg(a value.Value) (value.Value, error) {
	x := vm.valueToBigInt(a)
	return vm.allocBigInt(x.Neg(x))
}

func (vm *VM) opBigIntBitNot(a value.Value) (value.Value, error) {
	x := vm.valueToBigInt(a)
	return vm.allocBigInt(x.Not(x))
}

func (vm *VM) opBigIntBitAnd(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		return new(big.Int).And(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntBitOr(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		return new(big.Int).Or(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntBitXor(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		return new(big.Int).Xor(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntShl(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		if y.Sign() == 0 || x.Sign() == 0 {
			return new(big.Int).Set(x), nil
		}
		if y.Sign() < 0 {
			negY := new(big.Int).Neg(y)
			if !negY.IsUint64() || negY.Uint64() > uint64(x.BitLen())+1 {
				if x.Sign() < 0 {
					return big.NewInt(-1), nil
				}
				return new(big.Int), nil
			}
			return new(big.Int).Rsh(x, uint(negY.Uint64())), nil
		}
		if !y.IsInt64() {
			return nil, libcm.ErrOutOfMemory
		}
		shift := y.Int64()
		if shift < 0 || shift > vm.maxBigIntBits()-int64(x.BitLen()) {
			return nil, libcm.ErrOutOfMemory
		}
		return new(big.Int).Lsh(x, uint(shift)), nil
	}, a, b)
}

func (vm *VM) opBigIntShr(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		if y.Sign() == 0 || x.Sign() == 0 {
			return new(big.Int).Set(x), nil
		}
		if y.Sign() < 0 {
			negY := new(big.Int).Neg(y)
			if !negY.IsInt64() {
				return nil, libcm.ErrOutOfMemory
			}
			shift := negY.Int64()
			if shift < 0 || shift > vm.maxBigIntBits()-int64(x.BitLen()) {
				return nil, libcm.ErrOutOfMemory
			}
			return new(big.Int).Lsh(x, uint(shift)), nil
		}
		if !y.IsUint64() || y.Uint64() > uint64(x.BitLen())+1 {
			if x.Sign() < 0 {
				return big.NewInt(-1), nil
			}
			return new(big.Int), nil
		}
		return new(big.Int).Rsh(x, uint(y.Uint64())), nil
	}, a, b)
}

// ---- BigInt Stdlib ----

func (vm *VM) parseBigIntBitWidth(v value.Value) (int64, error) {
	if v.IsUndefined() {
		return 0, nil
	}
	f, err := vm.toNumberVal(v)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(f) {
		return 0, nil
	}
	f = math.Trunc(f)
	if f == 0 {
		return 0, nil
	}
	// ECMAScript ToIndex rejects negative values and integers > Number.MAX_SAFE_INTEGER.
	if math.IsInf(f, 0) || f < 0 || f > 9007199254740991 {
		return 0, vm.throwNewError("RangeError", "Invalid index")
	}
	return int64(f), nil
}

func (vm *VM) thisBigIntValue(v value.Value, method string) (value.Value, error) {
	if v.IsBigInt() {
		return v, nil
	}
	if prim, ok := vm.unboxPrimitive(v); ok && prim.IsBigInt() {
		return prim, nil
	}
	return value.Undefined(), vm.throwNewError("TypeError", "BigInt.prototype."+method+" requires that 'this' be a BigInt")
}

func (vm *VM) initBigIntStdlib() error {
	bp := vm.getWellKnown(wkBigIntProto)
	uBP := vm.pinOff(&bp)
	defer uBP()

	if err := vm.setMethod(bp, "toString", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		biVal, err := vm.thisBigIntValue(thisVal, "toString")
		if err != nil {
			return value.Undefined(), err
		}
		radix := 10
		if len(args) > 0 && !args[0].IsUndefined() {
			uThis := vm.pinVal(&biVal)
			r, err := vm.toNumberVal(args[0])
			uThis()
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsNaN(r) {
				r = 0
			} else if !math.IsInf(r, 0) {
				r = math.Trunc(r)
			}
			if math.IsInf(r, 0) || r < 2 || r > 36 {
				return value.Undefined(), vm.throwNewError("RangeError", "toString() radix argument must be between 2 and 36")
			}
			radix = int(r)
		}
		text, err := vm.bigIntToString(biVal, radix)
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(text)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(bp, "valueOf", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return vm.thisBigIntValue(thisVal, "valueOf")
	}); err != nil {
		return err
	}

	// [Symbol.toStringTag] = "BigInt"
	if err := vm.setMethodLen(bp, "toLocaleString", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		biVal, err := vm.thisBigIntValue(thisVal, "toLocaleString")
		if err != nil {
			return value.Undefined(), err
		}
		text, err := vm.bigIntToString(biVal, 10)
		if err != nil {
			return value.Undefined(), err
		}
		sOff, err := vm.allocString(text)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}
	tagSym := vm.getWellKnown(wkSymToStringTag)
	if tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.allocString("BigInt")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(bp, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}

	ctorOff, err := vm.registerNativeCtor("BigInt", 1, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "BigInt is not a constructor")
		}
		var arg value.Value = value.Undefined()
		if len(args) > 0 {
			arg = args[0]
		}
		prim, err := vm.toPrimitive(arg, "number")
		if err != nil {
			return value.Undefined(), err
		}
		if prim.IsBigInt() {
			return prim, nil
		}
		if prim.IsBool() {
			if prim.AsBool() {
				return vm.allocBigInt(big.NewInt(1))
			}
			return vm.allocBigInt(new(big.Int))
		}
		if prim.IsInt32() {
			return vm.allocBigInt(big.NewInt(int64(prim.AsInt32())))
		}
		if prim.IsFloat() {
			f := prim.AsFloat64()
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
				return value.Undefined(), vm.throwNewError("RangeError", "The number cannot be converted to a BigInt because it is not an integer")
			}
			bi, _ := new(big.Float).SetFloat64(f).Int(nil)
			return vm.allocBigInt(bi)
		}
		if prim.IsString() {
			bi, ok, err := vm.parseBigIntString(unsafeBytesString(vm.arena.StringBytes(prim.RefOffset())))
			if err != nil {
				return value.Undefined(), err
			}
			if !ok {
				return value.Undefined(), vm.throwNewError("SyntaxError", "Cannot convert string to a BigInt")
			}
			return vm.allocBigInt(bi)
		}
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert value to a BigInt")
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkBigIntCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkBigIntProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkBigIntProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "asUintN", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var bitsArg, biArg value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			bitsArg = args[0]
		}
		if len(args) > 1 {
			biArg = args[1]
		}
		uBi := vm.pinVal(&biArg)
		defer uBi()
		bits, err := vm.parseBigIntBitWidth(bitsArg)
		if err != nil {
			return value.Undefined(), err
		}
		biVal, err := vm.toBigIntVal(biArg)
		if err != nil {
			return value.Undefined(), err
		}
		if bits == 0 {
			return vm.allocBigInt(new(big.Int))
		}
		x := vm.valueToBigInt(biVal)
		if x.Sign() >= 0 && int64(x.BitLen()) <= bits {
			return vm.allocBigInt(x)
		}
		if bits > vm.maxBigIntBits() {
			return value.Undefined(), libcm.ErrOutOfMemory
		}
		mod := new(big.Int).Lsh(big.NewInt(1), uint(bits))
		res := new(big.Int).Mod(x, mod)
		return vm.allocBigInt(res)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "asIntN", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var bitsArg, biArg value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			bitsArg = args[0]
		}
		if len(args) > 1 {
			biArg = args[1]
		}
		uBi := vm.pinVal(&biArg)
		defer uBi()
		bits, err := vm.parseBigIntBitWidth(bitsArg)
		if err != nil {
			return value.Undefined(), err
		}
		biVal, err := vm.toBigIntVal(biArg)
		if err != nil {
			return value.Undefined(), err
		}
		if bits == 0 {
			return vm.allocBigInt(new(big.Int))
		}
		x := vm.valueToBigInt(biVal)
		if x.Sign() >= 0 {
			if int64(x.BitLen()) < bits {
				return vm.allocBigInt(x)
			}
		} else {
			absMinus1 := new(big.Int).Neg(x)
			absMinus1.Sub(absMinus1, big.NewInt(1))
			if int64(absMinus1.BitLen()) < bits {
				return vm.allocBigInt(x)
			}
		}
		if bits > vm.maxBigIntBits() {
			return value.Undefined(), libcm.ErrOutOfMemory
		}
		mod := new(big.Int).Lsh(big.NewInt(1), uint(bits))
		half := new(big.Int).Lsh(big.NewInt(1), uint(bits-1))
		res := new(big.Int).Mod(x, mod)
		if res.Cmp(half) >= 0 {
			res.Sub(res, mod)
		}
		return vm.allocBigInt(res)
	}); err != nil {
		return err
	}

	return vm.defineGlobal("BigInt", value.ObjectRef(ctorOff))
}
