package host_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

var (
	fuzzHostBaseOnce sync.Once
	fuzzHostBaseImg  *vm.BaseImage
	fuzzHostBaseErr  error
)

func getFuzzHostBaseImage() (*vm.BaseImage, error) {
	fuzzHostBaseOnce.Do(func() {
		cfg := libcm.DefaultConfig()
		cfg.FuelLimit = 100_000_000
		fuzzHostBaseImg, fuzzHostBaseErr = vm.BuildBaseImage(cfg)
	})
	return fuzzHostBaseImg, fuzzHostBaseErr
}

type byteCursor struct {
	b []byte
	i int
}

func (c *byteCursor) nextByte() (byte, bool) {
	if c.i >= len(c.b) {
		return 0, false
	}
	v := c.b[c.i]
	c.i++
	return v, true
}

func (c *byteCursor) nextStr(maxLen int) string {
	nByte, ok := c.nextByte()
	if !ok {
		return ""
	}
	n := int(nByte) % (maxLen + 1)
	if n == 0 || c.i >= len(c.b) {
		return ""
	}
	avail := len(c.b) - c.i
	if n > avail {
		n = avail
	}
	s := string(c.b[c.i : c.i+n])
	c.i += n
	return s
}

func buildFuzzGoValue(c *byteCursor, depth int) any {
	tag, ok := c.nextByte()
	if !ok {
		return nil
	}
	if depth >= 6 {
		tag %= 7
	} else {
		tag %= 12
	}
	switch tag {
	case 0:
		return nil
	case 1:
		b, _ := c.nextByte()
		return b%2 == 0
	case 2:
		b, _ := c.nextByte()
		return int(int8(b))
	case 3:
		b, _ := c.nextByte()
		return int64(b) * 1000
	case 4:
		b, _ := c.nextByte()
		return float64(b) * 0.25
	case 5:
		return c.nextStr(24)
	case 6:
		return json.Number("42.5")
	case 7:
		cntB, _ := c.nextByte()
		n := int(cntB) % 5
		arr := make([]string, n)
		for i := range arr {
			arr[i] = c.nextStr(12)
		}
		return arr
	case 8:
		cntB, _ := c.nextByte()
		n := int(cntB) % 5
		arr := make([]any, n)
		for i := range arr {
			arr[i] = buildFuzzGoValue(c, depth+1)
		}
		return arr
	case 9:
		cntB, _ := c.nextByte()
		n := int(cntB) % 5
		m := make(map[string]any, n)
		for i := 0; i < n; i++ {
			k := c.nextStr(10)
			m[k] = buildFuzzGoValue(c, depth+1)
		}
		return m
	case 10:
		cntB, _ := c.nextByte()
		n := int(cntB) % 5
		oo := make(host.OrderedObject, n)
		for i := range oo {
			oo[i] = host.KV{
				Key:   c.nextStr(10),
				Value: buildFuzzGoValue(c, depth+1),
			}
		}
		return oo
	default:
		return math.Copysign(0, -1)
	}
}

func assertValidConvertErr(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	if errors.Is(err, host.ErrLimitExceeded) ||
		errors.Is(err, host.ErrType) ||
		errors.Is(err, libcm.ErrOutOfMemory) ||
		errors.Is(err, libcm.ErrOutOfFuel) {
		return
	}
	t.Fatalf("unexpected conversion error: %v", err)
}

func FuzzGoToValueRoundTrip(f *testing.F) {
	f.Add([]byte(`{"alpha":1,"beta":[true,null,"hi"],"nested":{"z":3.5}}`))
	f.Add([]byte(`[1,2,3,"four",{"k":"v"}]`))
	f.Add([]byte{9, 3, 1, 'a', 2, 7, 1, 'b', 8, 2, 5, 3, 'x', 'y', 'z', 10, 1, 1, 'k', 4, 9})
	f.Add([]byte{})
	f.Add([]byte{0xff, 0x00, 0xfe, 0x80})

	f.Fuzz(func(t *testing.T, data []byte) {
		img, err := getFuzzHostBaseImage()
		if err != nil {
			t.Fatalf("BuildBaseImage: %v", err)
		}
		cfg := libcm.DefaultConfig()
		cfg.FuelLimit = 10_000_000
		v, err := vm.NewFromBase(img, cfg)
		if err != nil {
			t.Fatalf("NewFromBase: %v", err)
		}
		lim := host.ConvertLimits{
			MaxDepth:       16,
			MaxNodes:       2048,
			MaxBytes:       64 * 1024,
			MaxStringBytes: 4096,
		}

		// Path 1: Byte-driven structured Go value (maps, OrderedObject, []string, []any, primitives).
		cur := &byteCursor{b: data}
		src := buildFuzzGoValue(cur, 0)
		val1, err := host.GoToValue(v, src, lim)
		assertValidConvertErr(t, err)
		if err == nil {
			rt1, err := host.ValueToGo(v, val1, lim)
			assertValidConvertErr(t, err)
			if err == nil {
				// Round-trip back to arena and ValueToOrderedGo must stay deterministic.
				val2, err := host.GoToValue(v, rt1, lim)
				assertValidConvertErr(t, err)
				if err == nil {
					ord1, err1 := host.ValueToOrderedGo(v, val2, lim)
					assertValidConvertErr(t, err1)
					val3, err := host.GoToValue(v, rt1, lim)
					assertValidConvertErr(t, err)
					if err == nil && err1 == nil {
						ord2, err2 := host.ValueToOrderedGo(v, val3, lim)
						assertValidConvertErr(t, err2)
						if err2 == nil && !reflect.DeepEqual(ord1, ord2) {
							t.Fatalf("non-deterministic GoToValue/ValueToOrderedGo round-trip:\n1: %#v\n2: %#v", ord1, ord2)
						}
					}
				}
			}
		}

		// Path 2: JSON payload round-trip when data parses as JSON.
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var parsed any
		if jErr := dec.Decode(&parsed); jErr == nil {
			jv, err := host.GoToValue(v, parsed, lim)
			assertValidConvertErr(t, err)
			if err == nil {
				_, err = host.ValueToGo(v, jv, lim)
				assertValidConvertErr(t, err)
				_, err = host.ValueToOrderedGo(v, jv, lim)
				assertValidConvertErr(t, err)
			}
		}
	})
}

func FuzzHostConvertLimits(f *testing.F) {
	f.Add([]byte("hello-world"), uint8(2), uint16(5), uint16(32), uint16(4), uint8(0))
	f.Add([]byte{1, 2, 3, 4, 5}, uint8(1), uint16(1), uint16(1), uint16(1), uint8(1))
	f.Add([]byte{}, uint8(0), uint16(0), uint16(0), uint16(0), uint8(2))
	f.Add([]byte("abcdefghijklmnopqrstuvwxyz"), uint8(4), uint16(16), uint16(64), uint16(8), uint8(3))

	f.Fuzz(func(t *testing.T, data []byte, maxDepth uint8, maxNodes uint16, maxBytes uint16, maxStr uint16, mode uint8) {
		img, err := getFuzzHostBaseImage()
		if err != nil {
			t.Fatalf("BuildBaseImage: %v", err)
		}
		cfg := libcm.DefaultConfig()
		cfg.FuelLimit = 10_000_000
		v, err := vm.NewFromBase(img, cfg)
		if err != nil {
			t.Fatalf("NewFromBase: %v", err)
		}

		lim := host.ConvertLimits{
			MaxDepth:       int(maxDepth%12) + 1,
			MaxNodes:       int(maxNodes%64) + 1,
			MaxBytes:       int(maxBytes%256) + 1,
			MaxStringBytes: int(maxStr%32) + 1,
		}

		switch mode % 4 {
		case 0:
			// Deeply nested structure testing MaxDepth & MaxNodes.
			depth := int(maxDepth%16) + 1
			var cur any = string(data)
			for i := 0; i < depth; i++ {
				if i%2 == 0 {
					cur = map[string]any{"k": cur}
				} else {
					cur = host.OrderedObject{{Key: "o", Value: cur}}
				}
			}
			val, err := host.GoToValue(v, cur, lim)
			if err != nil {
				assertValidConvertErr(t, err)
			} else {
				_, err = host.ValueToGo(v, val, lim)
				assertValidConvertErr(t, err)
				_, err = host.ValueToOrderedGo(v, val, lim)
				assertValidConvertErr(t, err)
			}
		case 1:
			// Cyclic Go-side containers MUST fail closed with host.ErrType (or ErrLimitExceeded if limit hit first).
			if len(data)%2 == 0 {
				m := map[string]any{"s": string(data)}
				m["self"] = m
				_, err := host.GoToValue(v, m, host.DefaultConvertLimits())
				if !errors.Is(err, host.ErrType) {
					t.Fatalf("cyclic map returned %v, want ErrType", err)
				}
			} else {
				oo := make(host.OrderedObject, 1)
				oo[0] = host.KV{Key: "self", Value: oo}
				_, err := host.GoToValue(v, oo, host.DefaultConvertLimits())
				if !errors.Is(err, host.ErrType) {
					t.Fatalf("cyclic OrderedObject returned %v, want ErrType", err)
				}
			}
		case 2:
			// Cyclic arena object MUST fail closed with host.ErrType.
			obj, err := v.NewObject()
			if err != nil {
				t.Fatalf("NewObject: %v", err)
			}
			if err := v.ObjectSet(obj, "self", obj); err != nil {
				t.Fatalf("ObjectSet: %v", err)
			}
			if _, err := host.ValueToGo(v, obj, lim); !errors.Is(err, host.ErrType) && !errors.Is(err, host.ErrLimitExceeded) {
				t.Fatalf("cyclic arena object ValueToGo returned %v", err)
			}
			if _, err := host.ValueToOrderedGo(v, obj, lim); !errors.Is(err, host.ErrType) && !errors.Is(err, host.ErrLimitExceeded) {
				t.Fatalf("cyclic arena object ValueToOrderedGo returned %v", err)
			}
		case 3:
			// Wide string slice & NaN/Inf/unsupported type handling.
			ss := []string{string(data), string(data) + "x"}
			val, err := host.GoToValue(v, ss, lim)
			if err != nil {
				assertValidConvertErr(t, err)
			} else {
				_, err = host.ValueToGo(v, val, lim)
				assertValidConvertErr(t, err)
			}
			// Unsupported type must always return ErrType.
			if _, err := host.GoToValue(v, struct{ X int }{1}, lim); !errors.Is(err, host.ErrType) {
				t.Fatalf("unsupported struct returned %v, want ErrType", err)
			}
			// NaN / Inf arena numbers normalize to nil.
			res, err := host.ValueToGo(v, value.NumberOrInt32(math.NaN()), lim)
			if err == nil && res != nil {
				t.Fatalf("NaN ValueToGo = %#v, want nil", res)
			}
		}
	})
}
