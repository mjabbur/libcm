package libops

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
)

func TestFSDocsFuelProportionalToScan(t *testing.T) {
	small, large := t.TempDir(), t.TempDir()
	for _, ws := range []string{small, large} {
		padding := 0
		entries := 2
		if ws == large {
			padding = 16 << 10
			entries = 256
		}
		writeAuditFile(t, ws, "lines.txt", "line\n"+strings.Repeat("x", padding), 0644)
		writeAuditFile(t, ws, "data.json", "{}"+strings.Repeat(" ", padding), 0644)
		for i := range entries {
			writeAuditFile(t, ws, fmt.Sprintf("dir/%04d.txt", i), "", 0644)
		}
	}
	for _, tc := range []struct {
		name, expr string
		slowSlices bool
	}{
		{"range", `lib.range("lines.txt", 1, 1)`, false},
		{"slices-path", `lib.slices("lines.txt", 1, 1)`, false},
		{"slices-array", `lib.slices([{path: "lines.txt", start: 1, end: 1}])`, false},
		{"slices-fallback", `lib.slices([{path: "lines.txt", start: 1, end: 1}])`, true},
		{"aroundLine", `lib.aroundLine("lines.txt", 1, 0)`, false},
		{"readJson", `lib.readJson("data.json")`, false},
		{"glob", `lib.glob("*.no-match", {cwd: "dir"})`, false},
		{"tree", `lib.tree("dir", {limit: 1})`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{WorkspaceRoot: small, Limits: host.DefaultConvertLimits()}
			if tc.slowSlices {
				cfg.Limits.MaxDepth++
			}
			vSmall, _ := bindAuditRuntime(t, cfg)
			cfg.WorkspaceRoot = large
			vLarge, _ := bindAuditRuntime(t, cfg)
			unit, err := compiler.Compile(`try { `+tc.expr+`; } catch(e) { "caught"; }`, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil {
				t.Fatal(err)
			}
			vSmall.ResetFuel(libcm.DefaultConfig().FuelLimit)
			if err := vSmall.StartCompiled(unit); err != nil {
				t.Fatal(err)
			}
			if _, _, err := vSmall.Step(); err != nil {
				t.Fatal(err)
			}
			used := vSmall.FuelUsed()
			vLarge.ResetFuel(used + 32)
			if err := vLarge.StartCompiled(unit); err != nil {
				t.Fatal(err)
			}
			if _, _, err := vLarge.Step(); err != libcm.ErrOutOfFuel {
				t.Fatalf("wanted unwrapped ErrOutOfFuel, got %v (small input used %d fuel)", err, used)
			}
			vLarge.ResetFuel(libcm.DefaultConfig().FuelLimit)
			if err := vLarge.StartCompiled(unit); err != nil {
				t.Fatal(err)
			}
			if _, _, err := vLarge.Step(); err != nil || vLarge.FuelUsed() < used+200 {
				t.Fatalf("large input did not use proportional fuel: small=%d large=%d, err=%v", used, vLarge.FuelUsed(), err)
			}
		})
	}
}
