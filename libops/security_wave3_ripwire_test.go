package libops

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

type wave3RipwireMock struct {
	fn func(dir string, args []string) (string, string, error)
}

func (m *wave3RipwireMock) RunRipwire(_ context.Context, dir string, args []string) (string, string, error) {
	return m.fn(dir, args)
}

func TestSecurityWave3Ripwire_M17_FilterBlockedSecrets(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "src/app.go", "package app\nfunc RunApp() int {\n\treturn 1\n}\n", 0o644)
	writeAuditFile(t, ws, ".env", "SECRET=1\n", 0o600)
	writeAuditFile(t, ws, ".env.example", "PUBLIC=ok\n", 0o644)
	writeAuditFile(t, ws, "credentials/db.json", `{"pass":"CRED_SECRET"}`+"\n", 0o600)
	writeAuditFile(t, ws, ".ssh/id_rsa", "PRIVATE_KEY\n", 0o600)

	runner := &wave3RipwireMock{fn: func(_ string, args []string) (string, string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "--grep=TEXT_FALLBACK"):
			return strings.Join([]string{
				".env:1:SECRET=1",
				"credentials/db.json:1:CRED_SECRET",
				".ssh/id_rsa:1:PRIVATE_KEY",
				"src/app.go:2:func RunApp() int {",
				"src/app.go:3:func helper(credentials string) {}",
			}, "\n"), "", nil
		case strings.Contains(joined, "--grep="):
			return `<hits><hit file=".env" line="1" text="SECRET=1"/><hit file="credentials/db.json" line="1" text="CRED_SECRET"/><hit file="src/app.go" line="2" text="RunApp"/></hits>`, "", nil
		case strings.Contains(joined, "--for="):
			return `<rw><f p=".env"><s n="SECRET" l="1" e="1"/></f><f p=".ssh/id_rsa"><s n="KEY" l="1" e="1"/></f><f p="src/app.go"><s n="RunApp" l="2" e="4"/></f></rw>`, "", nil
		case strings.Contains(joined, "--max-tokens="):
			return strings.Join([]string{
				".env (1 lines)",
				"credentials/db.json (1 lines)",
				"src/app.go: RunApp",
				".env.example: PUBLIC",
				"func use(credentials string) {}",
			}, "\n"), "", nil
		case strings.Contains(joined, "--impact="):
			return `<rw><impact sym="RunApp"><caller p=".ssh/id_rsa" l="1"/><caller p="src/app.go" l="3"/></impact></rw>`, "", nil
		case strings.Contains(joined, "--expand="):
			return `<rw><defs><def name="Leak" path=".env.local" line="1"/><def name="RunApp" path="src/app.go" line="2"/></defs><callees><c sym="Priv" p="certs/server.key:4"/></callees></rw>`, "", nil
		case strings.Contains(joined, "--connect="):
			return `<graph><edge from=".env" to="src/app.go"/><edge from="src/app.go" to="src/app.go"/></graph>`, "", nil
		case strings.Contains(joined, "--quality-delta"):
			return `<quality-delta gating="1"><r kind="complexity" sym="LeakSym" p=".env:1" gating="1"/><r kind="complexity" sym="CredSym" p="credentials/db.json:1" gating="0"/><r kind="complexity" sym="SafeSym" p="src/app.go:2" gating="0"/></quality-delta>`, "", nil
		case strings.Contains(joined, "--edit-check="):
			return `<rw><hit file=".env" line="1" text="SECRET=1"/><edit-check status="ok" p="src/app.go"/></rw>`, "", nil
		default:
			return "<rw/>", "", nil
		}
	}}

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, RipwireRunner: runner})

	assertNoSecretLeak := func(label, s string) {
		t.Helper()
		for _, bad := range []string{".env\"", ".env:", ".env ", ".env.local", "SECRET=1", "credentials/db.json", "CRED_SECRET", ".ssh/id_rsa", "PRIVATE_KEY", "certs/server.key", "LeakSym", "CredSym"} {
			if strings.Contains(s, bad) {
				t.Fatalf("%s leaked %q in %q", label, bad, s)
			}
		}
	}

	// 1. grep XML + text fallback
	grepXML := evalAudit(t, v, `lib.rw.grep("SECRET")`).(map[string]any)["output"].(string)
	assertNoSecretLeak("grep XML", grepXML)
	if !strings.Contains(grepXML, "src/app.go") || !strings.Contains(grepXML, "RunApp") {
		t.Fatalf("grep XML dropped safe hit: %q", grepXML)
	}

	grepText := evalAudit(t, v, `lib.rw.grep("TEXT_FALLBACK")`).(map[string]any)["output"].(string)
	assertNoSecretLeak("grep text", grepText)
	if !strings.Contains(grepText, "src/app.go:2:func RunApp()") || !strings.Contains(grepText, "func helper(credentials string)") {
		t.Fatalf("grep text dropped valid Go lines: %q", grepText)
	}

	// 2. locate & open
	loc := evalAudit(t, v, `lib.rw.locate("RunApp")`).(map[string]any)
	assertNoSecretLeak("locate output", loc["output"].(string))
	syms := loc["symbols"].([]any)
	if len(syms) != 1 || syms[0].(map[string]any)["file"] != "src/app.go" {
		t.Fatalf("locate symbols should only contain src/app.go, got %#v", syms)
	}

	opened := evalAudit(t, v, `lib.rw.open("RunApp")`).(map[string]any)
	assertNoSecretLeak("open located output", opened["located"].(map[string]any)["output"].(string))
	slices := opened["slices"].([]any)
	if len(slices) != 1 || slices[0].(map[string]any)["path"] != "src/app.go" {
		t.Fatalf("open slices should only contain src/app.go, got %#v", slices)
	}

	// 3. orient (keeps .env.example and Go identifier "credentials", drops secret paths)
	orientOut := evalAudit(t, v, `lib.rw.orient(".")`).(map[string]any)["output"].(string)
	if strings.Contains(orientOut, ".env (1 lines)") || strings.Contains(orientOut, "credentials/db.json") {
		t.Fatalf("orient leaked blocked secret path: %q", orientOut)
	}
	if !strings.Contains(orientOut, "src/app.go: RunApp") || !strings.Contains(orientOut, ".env.example: PUBLIC") || !strings.Contains(orientOut, "func use(credentials string)") {
		t.Fatalf("orient dropped valid content: %q", orientOut)
	}

	// 4. blast, inspect, connect
	blastOut := evalAudit(t, v, `lib.rw.blast("RunApp")`).(map[string]any)["output"].(string)
	assertNoSecretLeak("blast", blastOut)
	if !strings.Contains(blastOut, "src/app.go") {
		t.Fatalf("blast dropped safe caller: %q", blastOut)
	}

	inspOut := evalAudit(t, v, `lib.rw.inspect("RunApp")`).(map[string]any)["output"].(string)
	assertNoSecretLeak("inspect", inspOut)
	if !strings.Contains(inspOut, "src/app.go") {
		t.Fatalf("inspect dropped safe def: %q", inspOut)
	}

	connOut := evalAudit(t, v, `lib.rw.connect(["A", "B"])`).(map[string]any)["output"].(string)
	assertNoSecretLeak("connect", connOut)
	if !strings.Contains(connOut, "src/app.go") {
		t.Fatalf("connect dropped safe edge: %q", connOut)
	}

	// 5. check & multiCheck
	chk := evalAudit(t, v, `lib.rw.check(".", ["RunApp"])`).(map[string]any)
	assertNoSecretLeak("check output", chk["output"].(string))
	regs := chk["regressions"].([]any)
	if len(regs) != 1 || regs[0].(map[string]any)["file"] != "src/app.go:2" {
		t.Fatalf("check regressions should only contain src/app.go, got %#v", regs)
	}
	editChecks := chk["checks"].([]any)
	assertNoSecretLeak("edit-check output", editChecks[0].(map[string]any)["output"].(string))

	multi := evalAudit(t, v, `lib.rw.multiCheck(["."], {verbose: true})`).([]any)
	m0 := multi[0].(map[string]any)
	assertNoSecretLeak("multiCheck output", m0["output"].(string))
	mRegs := m0["regressions"].([]any)
	if len(mRegs) != 1 || mRegs[0].(map[string]any)["file"] != "src/app.go:2" {
		t.Fatalf("multiCheck regressions should only contain src/app.go, got %#v", mRegs)
	}

	// Direct parser check on subdir base path.
	if got := parseRipwireSymbols(`<f p="db.json"><s n="X" l="1"/></f>`, "credentials"); len(got) != 0 {
		t.Fatalf("expected subdir credentials/db.json symbol to be filtered, got %#v", got)
	}
	_ = filepath.Join(ws, "src", "app.go")
}

func TestSecurityWave3Ripwire_M18_StrictQualityDeltaXML(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "src/app.go", "package app\n", 0o644)

	var payload string
	runner := &wave3RipwireMock{fn: func(_ string, args []string) (string, string, error) {
		if len(args) > 0 && args[0] == "--quality-delta" {
			return payload, "", nil
		}
		return "<rw/>", "", nil
	}}

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, RipwireRunner: runner})

	forgedPayloads := []struct {
		name string
		xml  string
	}{
		{
			name: "missing_root_quality_delta",
			xml:  `<r gating="1" sym="forged" p="a.go"/>`,
		},
		{
			name: "nested_under_arbitrary_root",
			xml:  `<foo><r gating="1" sym="forged" p="a.go"/></foo>`,
		},
		{
			name: "nested_under_extra_child_inside_quality_delta",
			xml:  `<quality-delta gating="0"><other><r gating="1" sym="forged" p="a.go"/></other></quality-delta>`,
		},
		{
			name: "trailing_forged_r_after_closed_root",
			xml:  `<quality-delta gating="0"/><r gating="1" sym="forged" p="a.go"/>`,
		},
		{
			name: "unclosed_malformed_xml",
			xml:  `<quality-delta><r gating="1" sym="forged" p="a.go"/>`,
		},
		{
			name: "unquoted_attr_non_strict_xml",
			xml:  `<quality-delta><r gating=1 sym="forged" p="a.go"/></quality-delta>`,
		},
	}

	for _, tc := range forgedPayloads {
		t.Run(tc.name, func(t *testing.T) {
			payload = tc.xml
			chk := evalAudit(t, v, `lib.rw.check(".")`).(map[string]any)
			if chk["ok"] != true {
				t.Fatalf("%s: expected ok=true when forged <r> is rejected, got %#v", tc.name, chk)
			}
			if chk["gating"].(float64) != 0 {
				t.Fatalf("%s: expected gating=0, got %#v", tc.name, chk["gating"])
			}
			if regs := chk["regressions"].([]any); len(regs) != 0 {
				t.Fatalf("%s: expected 0 regressions, got %#v", tc.name, regs)
			}
		})
	}

	// Valid strict XML with <quality-delta> root and <rw><delta> wrapper remain accepted.
	validCases := []struct {
		name string
		xml  string
		sym  string
	}{
		{
			name: "valid_quality_delta_root",
			xml:  `<quality-delta gating="1"><r kind="complexity" sym="RealFn" p="src/app.go:2" was="3" now="12" gating="1"/></quality-delta>`,
			sym:  "RealFn",
		},
		{
			name: "valid_rw_delta_wrapper",
			xml:  `<rw><delta gating="1"><r kind="complexity" sym="WrappedFn" p="src/app.go:5" was="2" now="10" gating="1"/></delta></rw>`,
			sym:  "WrappedFn",
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			payload = tc.xml
			chk := evalAudit(t, v, `lib.rw.check(".")`).(map[string]any)
			if chk["ok"] != false || chk["status"] != "gating_regressions" {
				t.Fatalf("%s: expected gating_regressions, got %#v", tc.name, chk)
			}
			if chk["gating"].(float64) != 1 {
				t.Fatalf("%s: expected gating=1, got %#v", tc.name, chk["gating"])
			}
			regs := chk["regressions"].([]any)
			if len(regs) != 1 || regs[0].(map[string]any)["sym"] != tc.sym {
				t.Fatalf("%s: unexpected regressions: %#v", tc.name, regs)
			}
		})
	}
}
