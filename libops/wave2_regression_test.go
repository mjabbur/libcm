package libops

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestWave2_GrepRegexOverrideAndContextBufferReuse(t *testing.T) {
	ws := t.TempDir()
	crlf := string([]byte{13, 10})
	writeAuditFile(t, ws, "src/a.txt", "alpha"+crlf+"NEEDLE one"+crlf+"omega"+crlf, 0644)
	writeAuditFile(t, ws, "src/b.txt", "beta"+string([]byte{10})+"NEEDLE two"+string([]byte{10}), 0644)
	writeAuditFile(t, ws, "src/c.txt", "NEEDLE three", 0644)
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})
	// RegExp query with isRegex:false must still use regex semantics (no literalization).
	got := evalAudit(t, v, `lib.grepSummary(/NEEDLE|omega/, {path: "src", isRegex: false, maxMatches: 100}).totalMatches`)
	if got != float64(4) {
		t.Fatalf("regex override totalMatches = %v, want 4", got)
	}
	res := evalAudit(t, v, `lib.grepContext("NEEDLE", {path: "src", radius: 1, maxMatches: 100})`).(map[string]any)
	hits, ok := res["hits"].([]any)
	if !ok || len(hits) != 3 {
		t.Fatalf("grepContext hits = %#v", res["hits"])
	}
	byPath := map[string]string{}
	matchByPath := map[string]string{}
	for _, h := range hits {
		m := h.(map[string]any)
		byPath[m["path"].(string)] = m["context"].(string)
		matchByPath[m["path"].(string)] = m["match"].(string)
	}
	wantA := `1: alpha
2: NEEDLE one
3: omega`
	if byPath["src/a.txt"] != wantA || matchByPath["src/a.txt"] != "NEEDLE one" {
		t.Fatalf("a.txt context = %q match=%q", byPath["src/a.txt"], matchByPath["src/a.txt"])
	}
	if byPath["src/b.txt"] != "1: beta\n2: NEEDLE two\n3: " || matchByPath["src/b.txt"] != "NEEDLE two" {
		t.Fatalf("b.txt context = %q match=%q", byPath["src/b.txt"], matchByPath["src/b.txt"])
	}
	if byPath["src/c.txt"] != "1: NEEDLE three" || matchByPath["src/c.txt"] != "NEEDLE three" {
		t.Fatalf("c.txt context = %q match=%q", byPath["src/c.txt"], matchByPath["src/c.txt"])
	}
	// Re-run with a different query and verify earlier result object remained intact.
	_ = evalAudit(t, v, `lib.grepContext("omega", {path: "src", radius: 0})`)
	if matchByPath["src/a.txt"] != "NEEDLE one" || byPath["src/a.txt"] != wantA {
		t.Fatalf("context values corrupted after buffer reuse")
	}
}

type smallSizeInfo struct{ fs.FileInfo }

func (s smallSizeInfo) Size() int64 { return 3 }

func TestWave2_ReadOpenedRegularFileGrowsAfterStat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "grow.txt")
	if err := os.WriteFile(path, []byte("hello world"), 0644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	data, tr, err := readOpenedRegularFile(f, smallSizeInfo{info}, "grow.txt", 100, nil)
	if err != nil || tr || string(data) != "hello world" {
		t.Fatalf("growth read = %q trunc=%v err=%v", data, tr, err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	data, tr, err = readOpenedRegularFile(f, smallSizeInfo{info}, "grow.txt", 5, nil)
	if err != nil || !tr || string(data) != "hello" {
		t.Fatalf("bounded growth read = %q trunc=%v err=%v", data, tr, err)
	}
}

func TestWave2_TreeFastWalkPrunesSecretsAndSkipsSymlinks(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "src/a.txt", "a", 0644)
	writeAuditFile(t, ws, "src/sub/b.txt", "b", 0644)
	writeAuditFile(t, ws, "src/testdata/x.txt", "x", 0644)
	writeAuditFile(t, ws, "src/.env", "secret", 0644)
	if err := os.Symlink(filepath.Join(ws, "src", "sub"), filepath.Join(ws, "src", "linkdir")); err != nil {
		t.Fatal(err)
	}
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})
	got := evalAudit(t, v, `lib.tree("src")`).(string)
	if !strings.Contains(got, "a.txt") || !strings.Contains(got, "sub/\n  b.txt") {
		t.Fatalf("tree missing entries: %q", got)
	}
	if strings.Contains(got, "linkdir") || strings.Contains(got, ".env") {
		t.Fatalf("tree leaked symlink or protected entry: %q", got)
	}
}

func TestWave2_GrepContextGCZealPinning(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "src/a.txt", "alpha\nNEEDLE a\nomega\n", 0644)
	writeAuditFile(t, ws, "src/b.txt", "NEEDLE b\n", 0644)
	const src = `(() => {
		const r = lib.grepContext("NEEDLE", { path: "src", radius: 1, maxMatches: 100 });
		let s = "";
		for (const h of r.hits) s += h.path + ":" + h.line + ":" + h.match + ":" + h.start + "-" + h.end + ";";
		return s + "|" + r.totalHits;
	})()`
	want := "src/a.txt:2:NEEDLE a:1-3;src/b.txt:1:NEEDLE b:1-2;|2"
	for _, zeal := range []uint32{1, 7} {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 4 * 1024 * 1024
		cfg.FuelLimit = 50_000_000
		v, err := vm.NewDirect(cfg)
		if err != nil {
			t.Fatalf("NewDirect: %v", err)
		}
		v.SetGCZeal(zeal)
		rt, err := Bind(v, Config{WorkspaceRoot: ws})
		if err != nil {
			t.Fatalf("Bind: %v", err)
		}
		res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			rt.Close()
			t.Fatalf("GCZeal=%d Eval: %v", zeal, err)
		}
		got := v.ToString(res)
		rt.Close()
		if got != want {
			t.Fatalf("GCZeal=%d got %q, want %q", zeal, got, want)
		}
	}
}
