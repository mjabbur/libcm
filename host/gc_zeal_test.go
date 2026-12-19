package host_test

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func TestGCZealHostGoToValueAndValueToGo(t *testing.T) {
	for _, zeal := range []uint32{1, 3} {
		zeal := zeal
		t.Run(fmt.Sprintf("zeal=%d", zeal), func(t *testing.T) {
			v, err := vm.New(libcm.DefaultConfig())
			if err != nil {
				t.Fatalf("vm.New: %v", err)
			}
			v.SetGCZeal(zeal)

			input := map[string]any{
				"name":   "libcm",
				"count":  float64(42),
				"active": true,
				"tags":   []any{"alpha", "beta", "gamma", float64(7)},
				"nested": map[string]any{
					"a": "one",
					"b": []any{map[string]any{"k": "v1"}, map[string]any{"k": "v2"}},
				},
			}

			val, err := host.GoToValue(v, input, host.ConvertLimits{})
			if err != nil {
				t.Fatalf("GoToValue under GCZeal(%d): %v", zeal, err)
			}
			if v.Arena().GCCount() == 0 {
				t.Fatalf("expected GCZeal(%d) to trigger GC during GoToValue", zeal)
			}

			out, err := host.ValueToGo(v, val, host.ConvertLimits{})
			if err != nil {
				t.Fatalf("ValueToGo under GCZeal(%d): %v", zeal, err)
			}
			if !reflect.DeepEqual(out, input) {
				t.Fatalf("round-trip mismatch under GCZeal(%d):\ngot:  %#v\nwant: %#v", zeal, out, input)
			}

			// Also test OrderedObject round-trip under GCZeal.
			oo := host.OrderedObject{
				{Key: "first", Value: "1"},
				{Key: "second", Value: []any{"x", "y", "z"}},
				{Key: "third", Value: host.OrderedObject{{Key: "inner", Value: float64(99)}}},
			}
			ooVal, err := host.GoToValue(v, oo, host.ConvertLimits{})
			if err != nil {
				t.Fatalf("GoToValue(OrderedObject) under GCZeal(%d): %v", zeal, err)
			}
			ooOut, err := host.ValueToOrderedGo(v, ooVal, host.ConvertLimits{})
			if err != nil {
				t.Fatalf("ValueToOrderedGo under GCZeal(%d): %v", zeal, err)
			}
			if !reflect.DeepEqual(ooOut, oo) {
				t.Fatalf("OrderedObject mismatch under GCZeal(%d):\ngot:  %#v\nwant: %#v", zeal, ooOut, oo)
			}
		})
	}
}
