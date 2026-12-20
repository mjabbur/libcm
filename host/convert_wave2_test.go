package host_test

import (
	"reflect"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func TestCodemodeWave2GoToValueFresh(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []any{
		map[string]any{"b": "bee", "a": []any{map[string]any{"b": "nested", "a": "atom"}}},
		host.OrderedObject{{Key: "a", Value: "old"}, {Key: "b", Value: "bee"}, {Key: "a", Value: []any{map[string]any{"b": "nested", "a": "atom"}}}},
	} {
		val, err := host.GoToValue(v, input, host.DefaultConvertLimits())
		if err != nil {
			t.Fatal(err)
		}
		p := v.PushPinOff(val.RefOffset())
		if err := v.CollectGC(); err != nil {
			t.Fatal(err)
		}
		val = val.WithRefOffset(v.PopPinOff(p))
		if keys := v.ObjectKeys(val); !reflect.DeepEqual(keys, []string{"a", "b"}) {
			t.Fatalf("%T: key order %v; want [a b]", input, keys)
		}
		got, err := host.ValueToGo(v, val, host.DefaultConvertLimits())
		want := map[string]any{"a": []any{map[string]any{"a": "atom", "b": "nested"}}, "b": "bee"}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%T: got %#v, %v; want %#v", input, got, err, want)
		}
	}
}
