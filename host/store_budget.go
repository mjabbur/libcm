package host

import (
	"encoding"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

var jsonMarshalerType = reflect.TypeFor[json.Marshaler]()
var textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
var isZeroType = reflect.TypeFor[interface{ IsZero() bool }]()

// Preflight built-in JSON shapes without building a second copy. Container
// work and recursion are bounded even for cyclic or heavily shared values.
// Do not invoke arbitrary marshal callbacks: their output cannot be bounded.
func checkStoreValue(val any, budget int) error {
	if !storeValueFits(reflect.ValueOf(val), &budget, 0) {
		return fmt.Errorf("%w: store value too large, nested, or not bounded JSON", ErrLimitExceeded)
	}
	return nil
}

func storeValueFits(v reflect.Value, left *int, depth int) bool {
	if *left <= 0 || depth >= 128 {
		return false
	}
	if !v.IsValid() {
		*left -= 4
		return *left >= 0
	}
	if v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		if v.IsNil() {
			*left -= 4
			return *left >= 0
		}
		if v.Kind() == reflect.Interface || v.Type() == reflect.TypeFor[*json.RawMessage]() {
			return storeValueFits(v.Elem(), left, depth+1)
		}
	}
	t := v.Type()
	if t == reflect.TypeFor[json.RawMessage]() {
		if v.IsNil() {
			*left -= 4
			return *left >= 0
		}
		// Marshal compacts RawMessage and HTML-escapes its bytes. Bound the
		// expansion without parsing or allocating a second copy.
		if v.Len() > *left/6 {
			return false
		}
		*left -= 6 * v.Len()
		return true
	}
	if t.Implements(jsonMarshalerType) || t.Implements(textMarshalerType) ||
		(v.CanAddr() && (v.Addr().Type().Implements(jsonMarshalerType) || v.Addr().Type().Implements(textMarshalerType))) {
		return false
	}
	switch v.Kind() {
	case reflect.Pointer:
		return storeValueFits(v.Elem(), left, depth+1)
	case reflect.String:
		return storeStringFits(v.String(), left, t != reflect.TypeFor[json.Number]())
	case reflect.Map:
		if v.IsNil() {
			*left -= 4
			return *left >= 0
		}
		*left -= 2
		if v.Len() > *left {
			return false
		}
		it := v.MapRange()
		for i := 0; it.Next(); i++ {
			k := it.Key()
			if k.Type().Implements(textMarshalerType) || reflect.PointerTo(k.Type()).Implements(textMarshalerType) {
				return false
			}
			// String or integer keys, as supported by encoding/json.
			switch k.Kind() {
			case reflect.String:
				if !storeStringFits(k.String(), left, true) {
					return false
				}
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
				*left -= 2 + storeNumberSize(k)
			default:
				return false
			}
			*left -= 1
			if i > 0 {
				*left -= 1
			}
			if !storeValueFits(it.Value(), left, depth+1) {
				return false
			}
		}
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			*left -= 4
			return *left >= 0
		}
		*left -= 2
		if v.Len() > *left {
			return false
		}
		if v.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 &&
			!reflect.PointerTo(t.Elem()).Implements(jsonMarshalerType) && !reflect.PointerTo(t.Elem()).Implements(textMarshalerType) {
			if v.Len() > (*left/4)*3 {
				return false
			}
			*left -= ((v.Len() + 2) / 3) * 4
			return true
		}
		for i := 0; i < v.Len(); i++ {
			if i > 0 {
				*left -= 1
			}
			if !storeValueFits(v.Index(i), left, depth+1) {
				return false
			}
		}
	case reflect.Struct:
		*left -= 2
		count := 0
		for i := 0; i < v.NumField(); i++ {
			f := t.Field(i)
			tag := f.Tag.Get("json")
			name, opts, _ := strings.Cut(tag, ",")
			if (f.PkgPath != "" && !f.Anonymous) || tag == "-" {
				continue
			}
			field := v.Field(i)
			quoted := false
			for opt := range strings.SplitSeq(opts, ",") {
				if !field.IsValid() {
					break
				}
				switch opt {
				case "string":
					quoted = true
				case "omitzero":
					if f.Type.Implements(isZeroType) || reflect.PointerTo(f.Type).Implements(isZeroType) {
						return false
					}
					if field.IsZero() {
						field = reflect.Value{}
					}
				case "omitempty":
					if field.IsValid() && storeJSONEmpty(field) {
						field = reflect.Value{}
					}
				}
			}
			if !field.IsValid() {
				continue
			}
			if name == "" {
				name = f.Name
			}
			// Count named fields. Embedded structs may flatten into their parent;
			// their value is still traversed to bound its work and output.
			if !f.Anonymous || strings.HasPrefix(tag, name) {
				if count > 0 {
					*left -= 1
				}
				count++
				*left -= 1
				if !storeStringFits(name, left, true) {
					return false
				}
			}
			before := *left
			if !storeValueFits(field, left, depth+1) {
				return false
			}
			if quoted {
				q := field
				if q.Kind() == reflect.Pointer && !q.IsNil() {
					q = q.Elem()
				}
				switch q.Kind() {
				case reflect.String:
					// The inner JSON string is already HTML-escaped; the outer
					// quoting can double its quotes and backslashes.
					*left -= before - *left
					fallthrough
				case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
					reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
					reflect.Float32, reflect.Float64:
					*left -= 2
				}
			}
		}
	case reflect.Bool:
		*left -= 4
		if !v.Bool() {
			*left -= 1
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		*left -= storeNumberSize(v)
	default:
		return false
	}
	return *left >= 0
}

func storeJSONEmpty(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Struct:
		return false
	default:
		return v.IsZero()
	}
}

func storeNumberSize(v reflect.Value) int {
	var scratch [32]byte
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return len(strconv.AppendInt(scratch[:0], v.Int(), 10))
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		mag := math.Abs(f)
		fmt := byte('f')
		if mag != 0 && (mag < 1e-6 || mag >= 1e21) {
			fmt = 'e'
		}
		if v.Kind() == reflect.Float32 {
			fmt = 'f'
			if mag != 0 && (float32(mag) < 1e-6 || float32(mag) >= 1e21) {
				fmt = 'e'
			}
		}
		b := strconv.AppendFloat(scratch[:0], f, fmt, -1, v.Type().Bits())
		n := len(b)
		if fmt == 'e' && n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			n--
		}
		return n
	default:
		return len(strconv.AppendUint(scratch[:0], v.Uint(), 10))
	}
}

func storeStringFits(s string, left *int, quoted bool) bool {
	if quoted {
		*left -= 2
	}
	if len(s) > *left {
		return false
	}
	*left -= len(s)
	if !quoted {
		return true
	}
	for len(s) != 0 {
		c := s[0]
		if c < utf8.RuneSelf {
			switch c {
			case '\\', '"', '\b', '\f', '\n', '\r', '\t':
				*left -= 1
			case '<', '>', '&':
				*left -= 5
			default:
				if c < 0x20 {
					*left -= 5
				}
			}
			s = s[1:]
		} else {
			r, n := utf8.DecodeRuneInString(s)
			if r == utf8.RuneError && n == 1 {
				*left -= 5
			}
			if r == '\u2028' || r == '\u2029' {
				*left -= 3
			}
			s = s[n:]
		}
		if *left < 0 {
			return false
		}
	}
	return true
}
