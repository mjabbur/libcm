package vm

import (
	"errors"
	"math"
	"math/big"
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
		vm.collectGC()
		off, err = vm.arena.AllocBigInt(neg, mag)
	}
	if err != nil {
		return value.Undefined(), err
	}
	return value.BigIntRef(off), nil
}

func (vm *VM) allocBigIntFromDecimal(decStr string) (value.Value, error) {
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

func (vm *VM) bigIntToString(v value.Value, radix int) string {
	return vm.valueToBigInt(v).Text(radix)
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
		bi, ok := vm.parseBigIntString(vm.arena.ReadString(prim.RefOffset()))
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

func (vm *VM) parseBigIntString(s string) (*big.Int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return new(big.Int), true
	}
	neg := false
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		s = s[1:]
		if s == "" {
			return nil, false
		}
	}
	// ECMAScript StringToBigInt does not allow signs before 0x/0b/0o.
	base := 10
	digits := s
	if len(s) >= 2 && s[0] == '0' {
		switch s[1] {
		case 'x', 'X':
			if neg {
				return nil, false
			}
			base = 16
			digits = s[2:]
		case 'b', 'B':
			if neg {
				return nil, false
			}
			base = 2
			digits = s[2:]
		case 'o', 'O':
			if neg {
				return nil, false
			}
			base = 8
			digits = s[2:]
		}
	}
	if digits == "" {
		return nil, false
	}
	// Reject underscores or signs inside digits.
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c == '_' || c == '+' || c == '-' {
			return nil, false
		}
	}
	// Quick upper bound check before parsing huge strings.
	if int64(len(digits))*4 > vm.maxBigIntBits()+64 {
		return nil, false
	}
	bi, ok := new(big.Int).SetString(digits, base)
	if !ok {
		return nil, false
	}
	if neg && bi.Sign() != 0 {
		bi.Neg(bi)
	}
	return bi, true
}

// ---- BigInt Operators ----

func (vm *VM) bigIntBinaryOp(op func(a, b *big.Int) (*big.Int, error), aVal, bVal value.Value) (value.Value, error) {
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
		return new(big.Int).Mul(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntDiv(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		if y.Sign() == 0 {
			return nil, vm.throwNewError("RangeError", "Division by zero")
		}
		return new(big.Int).Quo(x, y), nil
	}, a, b)
}

func (vm *VM) opBigIntMod(a, b value.Value) (value.Value, error) {
	return vm.bigIntBinaryOp(func(x, y *big.Int) (*big.Int, error) {
		if y.Sign() == 0 {
			return nil, vm.throwNewError("RangeError", "Division by zero")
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
		if exp > maxBits || int64(x.BitLen()-1)*exp > maxBits {
			return nil, libcm.ErrOutOfMemory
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
		if int64(x.BitLen())+shift > vm.maxBigIntBits() {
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
			if int64(x.BitLen())+shift > vm.maxBigIntBits() {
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
	f := vm.toNumber(v)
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

func (vm *VM) initBigIntStdlib() error {
	bp := vm.getWellKnown(wkBigIntProto)
	uBP := vm.pinOff(&bp)
	defer uBP()

	if err := vm.setMethod(bp, "toString", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "BigInt.prototype.toString requires that 'this' be a BigInt")
		}
		radix := 10
		if len(args) > 0 && !args[0].IsUndefined() {
			r := vm.toNumber(args[0])
			if math.IsNaN(r) || math.IsInf(r, 0) || math.Trunc(r) < 2 || math.Trunc(r) > 36 {
				return value.Undefined(), vm.throwNewError("RangeError", "toString() radix argument must be between 2 and 36")
			}
			radix = int(math.Trunc(r))
		}
		off, err := vm.allocString(vm.bigIntToString(thisVal, radix))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(bp, "valueOf", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "BigInt.prototype.valueOf requires that 'this' be a BigInt")
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	// [Symbol.toStringTag] = "BigInt"
	if err := vm.setMethodLen(bp, "toLocaleString", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "BigInt.prototype.toLocaleString requires that 'this' be a BigInt")
		}
		sOff, err := vm.allocString(vm.bigIntToString(thisVal, 10))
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
		if arg.IsBigInt() {
			return arg, nil
		}
		if arg.IsBool() {
			if arg.AsBool() {
				return vm.allocBigInt(big.NewInt(1))
			}
			return vm.allocBigInt(new(big.Int))
		}
		if arg.IsInt32() {
			return vm.allocBigInt(big.NewInt(int64(arg.AsInt32())))
		}
		if arg.IsFloat() {
			f := arg.AsFloat64()
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
				return value.Undefined(), vm.throwNewError("RangeError", "The number cannot be converted to a BigInt because it is not an integer")
			}
			bi, _ := new(big.Float).SetFloat64(f).Int(nil)
			return vm.allocBigInt(bi)
		}
		if arg.IsString() {
			bi, ok := vm.parseBigIntString(vm.arena.ReadString(arg.RefOffset()))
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
		if len(args) < 2 || !args[1].IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert to a BigInt")
		}
		bits, err := vm.parseBigIntBitWidth(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		if bits == 0 {
			return vm.allocBigInt(new(big.Int))
		}
		x := vm.valueToBigInt(args[1])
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
		if len(args) < 2 || !args[1].IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert to a BigInt")
		}
		bits, err := vm.parseBigIntBitWidth(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		if bits == 0 {
			return vm.allocBigInt(new(big.Int))
		}
		x := vm.valueToBigInt(args[1])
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
