package oracle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"time"
)

const defaultTimeout = 5 * time.Second

// RuntimeName identifies a supported external JS/TS oracle binary.
type RuntimeName string

const (
	RuntimeBun     RuntimeName = "bun"
	RuntimeNode    RuntimeName = "node"
	RuntimeQuickJS RuntimeName = "qjs"
)

// DetectedRuntime describes an installed external oracle executable found on $PATH.
type DetectedRuntime struct {
	Name       RuntimeName
	Path       string
	SupportsTS bool
}

// Result holds the JSON-normalized outcome of evaluating a corpus snippet.
type Result struct {
	OK          bool   `json:"ok"`
	Value       any    `json:"value,omitempty"`
	IsUndefined bool   `json:"is_undefined,omitempty"`
	ErrorKind   string `json:"error_kind,omitempty"`
	Message     string `json:"message,omitempty"`
}

// DetectRuntimes probes $PATH for bun, node, and qjs in preference order.
func DetectRuntimes() []DetectedRuntime {
	candidates := []struct {
		name       RuntimeName
		supportsTS bool
	}{
		{name: RuntimeBun, supportsTS: true},
		{name: RuntimeNode, supportsTS: false},
		{name: RuntimeQuickJS, supportsTS: false},
	}

	var found []DetectedRuntime
	for _, c := range candidates {
		path, err := exec.LookPath(string(c.name))
		if err != nil || !oracleRuntimeWorks(path, c.name) {
			continue
		}
		found = append(found, DetectedRuntime{
			Name:       c.name,
			Path:       path,
			SupportsTS: c.supportsTS,
		})
	}
	return found
}

// oracleRuntimeWorks rejects stale shims/wrappers that exist on $PATH but cannot
// actually execute a trivial snippet (e.g. offline toolchain bootstrappers).
func oracleRuntimeWorks(path string, name RuntimeName) bool {
	args, err := harnessArgs(name, ModeJS)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdin = strings.NewReader("")
	return cmd.Run() == nil
}

// Runner executes JS/TS snippets against a single detected external oracle runtime.
type Runner struct {
	Runtime DetectedRuntime
	Timeout time.Duration
}

// NewRunner creates a Runner for rt with a default execution timeout.
func NewRunner(rt DetectedRuntime) *Runner {
	return &Runner{
		Runtime: rt,
		Timeout: defaultTimeout,
	}
}

// SupportsCase reports whether this external oracle runtime can meaningfully verify c.
func (r *Runner) SupportsCase(c Case) bool {
	if c.Mode == ModeTS && !r.Runtime.SupportsTS {
		return false
	}
	if slices.Contains(c.OracleSkip, "*") || slices.Contains(c.OracleSkip, string(r.Runtime.Name)) {
		return false
	}
	return true
}

// Eval executes source under mode using the configured external runtime.
func (r *Runner) Eval(ctx context.Context, mode Mode, source string) (Result, error) {
	if mode == ModeTS && !r.Runtime.SupportsTS {
		return Result{}, fmt.Errorf("oracle runtime %q does not support TypeScript mode", r.Runtime.Name)
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args, err := harnessArgs(r.Runtime.Name, mode)
	if err != nil {
		return Result{}, err
	}

	cmd := exec.CommandContext(ctx, r.Runtime.Path, args...)
	cmd.Stdin = strings.NewReader(source)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return Result{}, fmt.Errorf("oracle %s failed (%w): stderr=%q stdout=%q", r.Runtime.Name, err, strings.TrimSpace(stderr.String()), strings.TrimSpace(stdout.String()))
	}
	return ParseOracleOutput(stdout.Bytes())
}

// ParseOracleOutput decodes the JSON envelope emitted by an oracle harness script.
func ParseOracleOutput(data []byte) (Result, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return Result{}, errors.New("oracle emitted empty output")
	}
	var res Result
	if err := json.Unmarshal(trimmed, &res); err != nil {
		return Result{}, fmt.Errorf("decode oracle output %q: %w", string(trimmed), err)
	}
	return res, nil
}

// CompareResult checks whether an evaluated Result matches the golden ExpectedResult.
func CompareResult(expect ExpectedResult, got Result) error {
	switch expect.Kind {
	case ExpectValue:
		if !got.OK {
			return fmt.Errorf("expected value %v, got error %s: %s", expect.Value, got.ErrorKind, got.Message)
		}
		if !reflect.DeepEqual(expect.Value, got.Value) {
			expJSON, _ := json.Marshal(expect.Value)
			gotJSON, _ := json.Marshal(got.Value)
			return fmt.Errorf("value mismatch:\n  want: %s\n   got: %s", expJSON, gotJSON)
		}
		return nil
	case ExpectError:
		if got.OK {
			gotJSON, _ := json.Marshal(got.Value)
			return fmt.Errorf("expected error %q, got value %s", expect.ErrorKind, gotJSON)
		}
		if expect.ErrorKind != "" && got.ErrorKind != string(expect.ErrorKind) {
			return fmt.Errorf("error_kind mismatch: want %q, got %q (message: %q)", expect.ErrorKind, got.ErrorKind, got.Message)
		}
		if expect.Message != "" && !strings.Contains(got.Message, expect.Message) {
			return fmt.Errorf("error message %q does not contain %q", got.Message, expect.Message)
		}
		return nil
	default:
		return fmt.Errorf("unsupported expect kind %q", expect.Kind)
	}
}

func harnessArgs(rt RuntimeName, mode Mode) ([]string, error) {
	switch rt {
	case RuntimeNode:
		return []string{"-e", nodeHarness}, nil
	case RuntimeBun:
		if mode == ModeTS {
			return []string{"-e", bunTSHarness}, nil
		}
		return []string{"-e", bunJSHarness}, nil
	case RuntimeQuickJS:
		return []string{"--std", "-e", qjsHarness}, nil
	default:
		return nil, fmt.Errorf("unsupported oracle runtime %q", rt)
	}
}

const nodeHarness = `
const fs = require("fs");
const src = fs.readFileSync(0, "utf8");
try {
  const val = (0, eval)('"use strict";\n' + src);
  process.stdout.write(JSON.stringify({ ok: true, value: val === undefined ? null : val, is_undefined: val === undefined }));
} catch (e) {
  process.stdout.write(JSON.stringify({ ok: false, error_kind: (e && e.name) ? String(e.name) : "Error", message: (e && e.message) ? String(e.message) : String(e) }));
}
`

const bunJSHarness = `
const fs = require("fs");
const src = fs.readFileSync(0, "utf8");
try {
  const val = (0, eval)('"use strict";\n' + src);
  process.stdout.write(JSON.stringify({ ok: true, value: val === undefined ? null : val, is_undefined: val === undefined }));
} catch (e) {
  process.stdout.write(JSON.stringify({ ok: false, error_kind: (e && e.name) ? String(e.name) : "Error", message: (e && e.message) ? String(e.message) : String(e) }));
}
`

const bunTSHarness = `
const fs = require("fs");
const raw = fs.readFileSync(0, "utf8");
try {
  const transpiler = new Bun.Transpiler({ loader: "ts" });
  const src = transpiler.transformSync(raw);
  const val = (0, eval)('"use strict";\n' + src);
  process.stdout.write(JSON.stringify({ ok: true, value: val === undefined ? null : val, is_undefined: val === undefined }));
} catch (e) {
  process.stdout.write(JSON.stringify({ ok: false, error_kind: (e && e.name) ? String(e.name) : "Error", message: (e && e.message) ? String(e.message) : String(e) }));
}
`

const qjsHarness = `
const src = std.in.readAsString();
try {
  const val = (0, eval)('"use strict";\n' + src);
  print(JSON.stringify({ ok: true, value: val === undefined ? null : val, is_undefined: val === undefined }));
} catch (e) {
  print(JSON.stringify({ ok: false, error_kind: (e && e.name) ? String(e.name) : "Error", message: (e && e.message) ? String(e.message) : String(e) }));
}
`
