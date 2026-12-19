package host_test

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func TestPhase2_SEC45_ImageMaxOutputBytesCheckedBeforeBase64Decode(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		MaxOutputBytes: 128,
		MaxOutputItems: 10,
	})
	if err != nil {
		t.Fatalf("BindAgentEnv: %v", err)
	}

	// Oversized payload with invalid base64 characters must fail with RangeError
	// (MaxOutputBytes check BEFORE base64.StdEncoding.DecodeString), not TypeError.
	oversizedInvalid := strings.Repeat("!", 2048)
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"dataURL", `image("data:image/png;base64,` + oversizedInvalid + `")`},
		{"objectBlock", `image({ mimeType: "image/png", data: "` + oversizedInvalid + `" })`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, evalErr := v.Eval(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			var re *vm.RuntimeError
			if !errors.As(evalErr, &re) || re.Name != "RangeError" {
				t.Fatalf("%s: expected RangeError (pre-decode limit check), got %v", tc.name, evalErr)
			}
		})
	}

	// Invalid base64 that fits within MaxOutputBytes still fails with TypeError.
	_, evalErr := v.Eval(`image("data:image/png;base64,!!!not-base64!!!")`, compiler.CompileOptions{Mode: compiler.ModeScript})
	var re *vm.RuntimeError
	if !errors.As(evalErr, &re) || re.Name != "TypeError" {
		t.Fatalf("small invalid base64: expected TypeError, got %v", evalErr)
	}

	// Valid base64 within MaxOutputBytes succeeds.
	validB64 := base64.StdEncoding.EncodeToString([]byte("png-bytes"))
	if _, evalErr := v.Eval(`image("data:image/png;base64,`+validB64+`")`, compiler.CompileOptions{Mode: compiler.ModeScript}); evalErr != nil {
		t.Fatalf("valid small image failed: %v", evalErr)
	}
	if len(env.Outputs()) != 1 {
		t.Fatalf("expected 1 image output, got %d", len(env.Outputs()))
	}
}
