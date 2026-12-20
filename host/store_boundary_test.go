package host

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestMemoryStoreChargesKeyBytesAndPreflightsValues(t *testing.T) {
	s := NewMemoryStore(8, 12)
	if err := s.Set("abcd", "123456"); err != nil || s.used != 12 {
		t.Fatalf("initial charge: %d %v", s.used, err)
	}
	if err := s.Set("k", nil); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("accepted second key outside budget: %v", err)
	}
	if err := s.Set("abcd", ""); err != nil || s.used != 6 {
		t.Fatalf("replacement charge: %d %v", s.used, err)
	}
	if err := s.Delete("abcd"); err != nil || s.used != 0 {
		t.Fatalf("delete charge: %d %v", s.used, err)
	}
	for _, tc := range []struct {
		key string
		val any
	}{
		{strings.Repeat("k", MaxStoreKeyBytes+1), 0}, {"k", strings.Repeat("x", 4096)},
		{"k", []any{strings.Repeat("x", 4096)}}, {"k", strings.Repeat("&", 3)},
	} {
		if err := s.Set(tc.key, tc.val); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("accepted oversized input: %v", err)
		}
	}
}

func TestHostConversionChecksObjectAndStringLimits(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := v.NewObjectWithCap(32)
	if err != nil {
		t.Fatal(err)
	}
	uObj := v.PinVal(&obj)
	defer uObj()
	for i := 0; i < 32; i++ {
		if err := v.ObjectSet(obj, strings.Repeat("x", i+1), value.Int32(0)); err != nil {
			t.Fatal(err)
		}
	}
	for _, conv := range []func(*vm.VM, value.Value, ConvertLimits) (any, error){ValueToGo, ValueToOrderedGo} {
		if _, err := conv(v, obj, ConvertLimits{MaxNodes: 2}); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("object node limit: %v", err)
		}
	}
	s, err := v.NewString(strings.Repeat("x", 8192))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValueToGo(v, s, ConvertLimits{MaxStringBytes: 8}); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("string limit: %v", err)
	}
}

type countingKeyStore struct{ calls int }

func (s *countingKeyStore) Get(string) (any, bool, error) {
	s.calls++
	return nil, false, nil
}
func (s *countingKeyStore) Set(string, any) error { s.calls++; return nil }
func (*countingKeyStore) Delete(string) error     { return nil }

func TestHostStoreKeyBudget(t *testing.T) {
	const keyLen = 60 << 10
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	newVM := func(store Store, key string) *vm.VM {
		t.Helper()
		v, err := vm.New(libcm.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := BindAgentEnv(v, EnvConfig{Store: store}); err != nil {
			t.Fatal(err)
		}
		arg, err := v.NewString(key)
		if err != nil {
			t.Fatal(err)
		}
		defer v.PinVal(&arg)()
		if err := v.SetGlobal("key", arg); err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, call := range []string{"load(key)", "store(key, 1)"} {
		t.Run(call, func(t *testing.T) {
			store := &countingKeyStore{}
			v := newVM(store, strings.Repeat("k", keyLen))
			v.ResetFuel(4000)
			if _, err := v.Eval("for (let i = 0; i < 20; i++) "+call+";", opts); err != libcm.ErrOutOfFuel || store.calls != 2 {
				t.Fatalf("want unwrapped out of fuel after two key copies: got %v, %d calls", err, store.calls)
			}
		})
	}

	store := NewMemoryStore(1, 16)
	if _, ok, err := store.Get(strings.Repeat("k", MaxStoreKeyBytes+1)); ok || !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("oversized MemoryStore.Get: found=%t, err=%v", ok, err)
	}
	for _, tc := range []struct{ bytes, key int }{{16, 16}, {keyLen * 2, keyLen}} {
		v := newVM(NewMemoryStore(1, tc.bytes), strings.Repeat("k", tc.key))
		for _, call := range []string{"load(key)", "store(key, 1)"} {
			got, err := v.Eval("var ok; try { "+call+"; } catch (e) { ok = e instanceof RangeError; } ok;", opts)
			if err != nil || got != value.Bool(true) {
				t.Fatalf("%s: want RangeError, got %v, %v", call, got, err)
			}
		}
	}
}

type textStoreStringKey string

func (k textStoreStringKey) MarshalText() ([]byte, error) { return []byte(k), nil }

type pointerTextStoreStringKey string

func (k *pointerTextStoreStringKey) MarshalText() ([]byte, error) { return []byte(*k), nil }

func TestMemoryStorePreflightJSONExpansion(t *testing.T) {
	store := NewMemoryStore(4, 1<<16)
	for _, val := range []any{map[textStoreStringKey]int{"k": 1}, map[pointerTextStoreStringKey]int{"k": 1}} {
		if err := store.Set("map", val); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("store accepted a TextMarshaler string key: %v", err)
		}
	}
	for _, val := range []any{
		json.RawMessage(`"` + strings.Repeat("<>&", 128) + `"`),
		struct {
			N int `json:",string"`
		}{42},
		struct {
			S string `json:",string"`
		}{strings.Repeat("<>&\\\"", 128)},
	} {
		encoded, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		// Assert the preflight itself enforces the bound, not the final
		// size check after json.Marshal has already allocated the output.
		if err := checkStoreValue(val, len(encoded)-1); !errors.Is(err, ErrLimitExceeded) {
			t.Errorf("preflight underestimated %T: %v", val, err)
		}
		if err := store.Set("ok", val); err != nil {
			t.Errorf("ample budget for %T: %v", val, err)
		}
	}
}
