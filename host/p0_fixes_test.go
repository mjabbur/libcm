package host_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func TestP01_SparseArrayRejectsWithoutOOM(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(`const a = []; a.length = 5e8; a;`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	limits := host.DefaultConvertLimits()
	if got, err := host.ValueToGo(v, res, limits); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for sparse array length 5e8, got val=%v err=%v", got, err)
	}
	if got, err := host.ValueToOrderedGo(v, res, limits); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded (ordered) for sparse array length 5e8, got val=%v err=%v", got, err)
	}
}

func stepAsyncTool(t *testing.T, v *vm.VM, env *host.AgentEnv, src string, payload any) []host.OutputItem {
	t.Helper()
	if err := v.Start(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if st, _, err := v.Step(); err != nil || st != vm.StatusIdle {
		t.Fatalf("Step 1: status=%v err=%v", st, err)
	}
	pending := v.PendingHostCalls()
	if len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}
	if err := env.ResolveToolCall(pending[0].ID, payload); err != nil {
		t.Fatalf("ResolveToolCall: %v", err)
	}
	if st, _, err := v.Step(); err != nil || st != vm.StatusDone {
		t.Fatalf("Step 2: status=%v err=%v", st, err)
	}
	return env.Outputs()
}

func TestP03_ConfiguredMaxStringBytesAllowsLargeResult(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 16 * 1024 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		Limits: host.ConvertLimits{
			MaxDepth:       64,
			MaxNodes:       100_000,
			MaxBytes:       4 * 1024 * 1024,
			MaxStringBytes: 2 * 1024 * 1024,
		},
		Tools: []host.ToolSpec{{Name: "readBig", Async: true}},
	})
	if err != nil {
		t.Fatalf("BindAgentEnv: %v", err)
	}
	payload := strings.Repeat("a", 1500*1024) // 1.5 MiB (> 1 MiB default)
	outs := stepAsyncTool(t, v, env, `(async () => { const s = await tools.readBig(); text(String(s.length)); })()`, payload)
	if len(outs) != 1 || outs[0].Text != "1536000" {
		t.Fatalf("unexpected outputs: %#v", outs)
	}
}

func TestP03_ExceedingMaxStringBytesRejectsWithCatchableRangeError(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		Limits: host.ConvertLimits{MaxStringBytes: 64},
		Tools:  []host.ToolSpec{{Name: "readBig", Async: true}},
	})
	if err != nil {
		t.Fatalf("BindAgentEnv: %v", err)
	}
	src := `(async () => {
		let caught = "none";
		try {
			await tools.readBig();
		} catch (e) {
			caught = (e instanceof RangeError ? "RangeError" : e.name) + ":" + e.message;
		}
		text(caught);
	})()`
	outs := stepAsyncTool(t, v, env, src, strings.Repeat("x", 128))
	if len(outs) != 1 || !strings.HasPrefix(outs[0].Text, "RangeError:") || !strings.Contains(outs[0].Text, "MaxStringBytes") {
		t.Fatalf("unexpected caught error outputs: %#v", outs)
	}
}

func TestP04_DrainOutputsLogsAndMaxOutputItems(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		MaxOutputBytes: 10,
		MaxOutputItems: 3,
		MaxLogEntries:  2,
		MaxLogBytes:    10,
	})
	if err != nil {
		t.Fatalf("BindAgentEnv: %v", err)
	}

	if _, err := v.Eval(`text("aaa"); text("bbb"); console.log("12345");`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval 1: %v", err)
	}
	if outs := env.DrainOutputs(); len(outs) != 2 || len(env.Outputs()) != 0 {
		t.Fatalf("DrainOutputs 1 = %#v, remaining = %d", outs, len(env.Outputs()))
	}
	if logs := env.DrainLogs(); len(logs) != 1 || len(env.Logs()) != 0 {
		t.Fatalf("DrainLogs 1 = %#v, remaining = %d", logs, len(env.Logs()))
	}

	res, err := v.Eval(`
		let byteErr = "";
		try { text("ccccc"); } catch (e) { byteErr = e.name; }
		text("cc");
		let itemErr = "";
		try { text(""); } catch (e) { itemErr = e.name; }
		console.log("67890");
		console.log("drop");
		byteErr + ":" + itemErr;
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval 2: %v", err)
	}
	if got := v.Arena().ReadString(res.RefOffset()); got != "RangeError:RangeError" {
		t.Fatalf("expected RangeError:RangeError, got %q", got)
	}
	if outs := env.DrainOutputs(); len(outs) != 1 || outs[0].Text != "cc" {
		t.Fatalf("DrainOutputs 2 = %#v", outs)
	}
	if logs := env.DrainLogs(); len(logs) != 1 || logs[0].Message != "67890" {
		t.Fatalf("DrainLogs 2 = %#v", logs)
	}

	env.ResetOutputs()
	if _, err := v.Eval(`text("fresh"); console.log("ok");`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval after ResetOutputs: %v", err)
	}
	if len(env.Outputs()) != 1 || len(env.Logs()) != 1 {
		t.Fatalf("expected 1 output and 1 log after ResetOutputs, got %d/%d", len(env.Outputs()), len(env.Logs()))
	}
}
