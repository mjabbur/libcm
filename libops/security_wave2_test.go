package libops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func evalFuelUsed(t *testing.T, v *vm.VM, src string, limit uint64) (uint64, error) {
	t.Helper()
	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("compile %q: %v", src, err)
	}
	v.ResetFuel(limit)
	if err := v.StartCompiled(unit); err != nil {
		t.Fatalf("start %q: %v", src, err)
	}
	_, _, err = v.Step()
	return v.FuelUsed(), err
}

type wave2GitRecorder struct {
	calls [][]string
}

func (g *wave2GitRecorder) RunGit(_ context.Context, _ string, args []string) (string, string, error) {
	cp := append([]string(nil), args...)
	g.calls = append(g.calls, cp)
	if len(args) > 0 && args[0] == "status" {
		return "## main\n", "", nil
	}
	return "", "", nil
}

type wave2RWRecorder struct {
	calls [][]string
}

func (r *wave2RWRecorder) RunRipwire(_ context.Context, _ string, args []string) (string, string, error) {
	cp := append([]string(nil), args...)
	r.calls = append(r.calls, cp)
	return `<quality-delta gating="0"/>`, "", nil
}

func TestWave2_M04_GlobDPNoBacktrackingAndFuel(t *testing.T) {
	// 1. Direct pathological pattern: (**/a/) * 13 + x vs (a/) * 26 + y
	var pSegs []string
	for range 13 {
		pSegs = append(pSegs, "**", "a")
	}
	pSegs = append(pSegs, "x")
	sSegs := make([]string, 0, 27)
	for range 26 {
		sSegs = append(sSegs, "a")
	}
	sSegs = append(sSegs, "y")

	start := time.Now()
	if matchSegments(pSegs, sSegs) {
		t.Fatalf("expected pathological pattern not to match")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("matchSegments took %v (>50ms), exponential backtracking still present", elapsed)
	}

	// Positive sanity checks for DP matcher.
	for _, tc := range []struct {
		pat, path string
		want      bool
	}{
		{"**/*.go", "a/b/c.go", true},
		{"a/**/b/**/c", "a/b/c", true},
		{"a/**/b/**/c", "a/x/y/b/z/c", true},
		{"a/**/b/**/c", "a/x/b/z/d", false},
		{"**/**/**", "x/y", true},
	} {
		if got := matchGlob(tc.pat, tc.path); got != tc.want {
			t.Fatalf("matchGlob(%q, %q) = %v, want %v", tc.pat, tc.path, got, tc.want)
		}
	}

	// 2. End-to-end lib.glob finishes fast and charges fuel proportional to pattern work.
	ws := t.TempDir()
	deepDir := filepath.Join(ws, strings.Repeat("a/", 20))
	if err := os.MkdirAll(deepDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeAuditFile(t, ws, strings.Repeat("a/", 20)+"y", "ok", 0644)

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})
	simpleFuel, err := evalFuelUsed(t, v, `lib.glob("*.zzz")`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("simple glob failed: %v", err)
	}
	pathoPat := strings.Repeat("**/a/", 13) + "x"
	t0 := time.Now()
	pathoFuel, err := evalFuelUsed(t, v, fmt.Sprintf(`lib.glob(%q)`, pathoPat), libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("pathological glob failed: %v", err)
	}
	if elapsed := time.Since(t0); elapsed > 50*time.Millisecond {
		t.Fatalf("lib.glob pathological pattern took %v (>50ms)", elapsed)
	}
	if pathoFuel <= simpleFuel+50 {
		t.Fatalf("expected pathological glob to charge noticeably more fuel: simple=%d patho=%d", simpleFuel, pathoFuel)
	}
}

func TestWave2_M05_ScanGlobWalkChargesFuel(t *testing.T) {
	small, large := t.TempDir(), t.TempDir()
	for i := range 2 {
		writeAuditFile(t, small, fmt.Sprintf("dir/%04d.txt", i), "hello\n", 0644)
	}
	for i := range 240 {
		writeAuditFile(t, large, fmt.Sprintf("dir/%04d.txt", i), "hello\n", 0644)
	}

	vSmall, _ := bindAuditRuntime(t, Config{WorkspaceRoot: small})
	vLarge, _ := bindAuditRuntime(t, Config{WorkspaceRoot: large})

	expr := `lib.scanFiles("dir/**/*.zzz", {pattern: "x"})`
	smallFuel, err := evalFuelUsed(t, vSmall, expr, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("small scanFiles failed: %v", err)
	}
	largeFuel, err := evalFuelUsed(t, vLarge, expr, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("large scanFiles failed: %v", err)
	}
	if largeFuel < smallFuel+200 {
		t.Fatalf("scanGlob walk did not charge proportional fuel: small=%d large=%d", smallFuel, largeFuel)
	}

	// Tight fuel budget must return unwrapped ErrOutOfFuel (not swallowed by try/catch).
	_, err = evalFuelUsed(t, vLarge, `try { `+expr+`; } catch (e) { "caught"; }`, smallFuel+32)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected unwrapped ErrOutOfFuel on tight budget, got %v", err)
	}
}

func TestWave2_M09_BinaryFuelAndDeclarativeScanTruncated(t *testing.T) {
	// 1. Binary NUL-containing files in grepSummary / grepContext must charge fuel proportional to bytes read.
	small, large := t.TempDir(), t.TempDir()
	writeAuditFile(t, small, "bin0.dat", "\x00abc", 0644)
	blob := "\x00" + strings.Repeat("B", 32*1024)
	for i := range 12 {
		writeAuditFile(t, large, fmt.Sprintf("bin%02d.dat", i), blob, 0644)
	}

	vSmall, _ := bindAuditRuntime(t, Config{WorkspaceRoot: small})
	vLarge, _ := bindAuditRuntime(t, Config{WorkspaceRoot: large})

	for _, expr := range []string{`lib.grepSummary("needle")`, `lib.grepContext("needle")`} {
		sf, err := evalFuelUsed(t, vSmall, expr, libcm.DefaultConfig().FuelLimit)
		if err != nil {
			t.Fatalf("%s small failed: %v", expr, err)
		}
		lf, err := evalFuelUsed(t, vLarge, expr, libcm.DefaultConfig().FuelLimit)
		if err != nil {
			t.Fatalf("%s large failed: %v", expr, err)
		}
		if lf < sf+5000 {
			t.Fatalf("%s binary files did not charge proportional fuel: small=%d large=%d", expr, sf, lf)
		}
		_, err = evalFuelUsed(t, vLarge, `try { `+expr+`; } catch (e) { "caught"; }`, sf+100)
		if !errors.Is(err, libcm.ErrOutOfFuel) {
			t.Fatalf("%s expected unwrapped ErrOutOfFuel on binary files, got %v", expr, err)
		}
	}

	// 2. Declarative scanFiles truncated semantics.
	ws := t.TempDir()
	writeAuditFile(t, ws, "a.txt", "hit\n", 0644)
	writeAuditFile(t, ws, "b.txt", "hit\n", 0644)
	writeAuditFile(t, ws, "c.txt", "no\n", 0644)

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, MaxBytes: 64})
	res := evalAudit(t, v, `lib.scanFiles("*.txt", { pattern: "hit", maxMatches: 2 })`).(map[string]any)
	if int(res["totalMatches"].(float64)) != 2 {
		t.Fatalf("totalMatches = %v, want 2", res["totalMatches"])
	}
	if res["truncated"].(bool) {
		t.Fatalf("expected truncated=false when c.txt has no hits, got true")
	}

	// Adding a hit in c.txt must trigger truncated=true.
	writeAuditFile(t, ws, "c.txt", "hit\n", 0644)
	res2 := evalAudit(t, v, `lib.scanFiles("*.txt", { pattern: "hit", maxMatches: 2 })`).(map[string]any)
	if int(res2["totalMatches"].(float64)) != 2 || !res2["truncated"].(bool) {
		t.Fatalf("expected totalMatches=2 and truncated=true when extra hit exists, got %#v", res2)
	}

	// File exceeding MaxBytes must set truncated=true.
	wsBig := t.TempDir()
	writeAuditFile(t, wsBig, "big.txt", strings.Repeat("x", 200), 0644)
	vBig, _ := bindAuditRuntime(t, Config{WorkspaceRoot: wsBig, MaxBytes: 64})
	resBig := evalAudit(t, vBig, `lib.scanFiles("*.txt", { pattern: "x" })`).(map[string]any)
	if int(resBig["scanned"].(float64)) != 0 || !resBig["truncated"].(bool) {
		t.Fatalf("expected scanned=0 and truncated=true for >MaxBytes file, got %#v", resBig)
	}
}

func TestWave2_M10_ExistsChargesHostFuel(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "a.txt", "ok", 0644)
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	// Pre-populate globals so fuel measurements isolate lib.exists itself.
	evalAudit(t, v, `globalThis.__shortPath = "a.txt"; globalThis.__longPath = "dir/".repeat(1024) + "a.txt";`)

	shortFuel, err := evalFuelUsed(t, v, `lib.exists(__shortPath)`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("short exists failed: %v", err)
	}
	longFuel, err := evalFuelUsed(t, v, `lib.exists(__longPath)`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("long exists failed: %v", err)
	}
	if longFuel < shortFuel+50 {
		t.Fatalf("lib.exists did not scale fuel with path length: short=%d long=%d", shortFuel, longFuel)
	}
	_, err = evalFuelUsed(t, v, `try { lib.exists(__longPath); } catch (e) { "caught"; }`, shortFuel+10)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected unwrapped ErrOutOfFuel for long lib.exists path, got %v", err)
	}
}

func TestWave2_M11_SubprocessFuel(t *testing.T) {
	ws := t.TempDir()
	gitRec := &wave2GitRecorder{}
	rwRec := &wave2RWRecorder{}
	v, _ := bindAuditRuntime(t, Config{
		WorkspaceRoot: ws,
		GitRunner:     gitRec,
		RipwireRunner: rwRec,
	})

	gitFuel, err := evalFuelUsed(t, v, `lib.git.status(".")`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("git.status failed: %v", err)
	}
	if gitFuel < subprocessFuelCost {
		t.Fatalf("git.status used %d fuel, want >= %d", gitFuel, subprocessFuelCost)
	}
	_, err = evalFuelUsed(t, v, `try { lib.git.status("."); } catch (e) { "caught"; }`, subprocessFuelCost/2)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("git.status expected ErrOutOfFuel on tight budget, got %v", err)
	}

	rw1Fuel, err := evalFuelUsed(t, v, `lib.rw.check(".")`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("rw.check(0 syms) failed: %v", err)
	}
	rw4Fuel, err := evalFuelUsed(t, v, `lib.rw.check(".", ["A", "B", "C"])`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("rw.check(3 syms) failed: %v", err)
	}
	if rw4Fuel < rw1Fuel+3*subprocessFuelCost {
		t.Fatalf("rw.check did not charge subprocess fuel per symbol: base=%d with3=%d", rw1Fuel, rw4Fuel)
	}
}

func TestWave2_M12_BoundedArraysBeforeToGo(t *testing.T) {
	ws := t.TempDir()
	gitRec := &wave2GitRecorder{}
	rwRec := &wave2RWRecorder{}
	tightLimits := host.DefaultConvertLimits()
	tightLimits.MaxNodes = 200

	v, _ := bindAuditRuntime(t, Config{
		WorkspaceRoot: ws,
		MaxFiles:      10,
		Limits:        tightLimits,
		GitRunner:     gitRec,
		RipwireRunner: rwRec,
	})

	// 1. lib.git.diff caps opts.paths to MaxFiles=10 without failing toGo on 2000 elements.
	evalAudit(t, v, `lib.git.diff(".", { paths: new Array(2000).fill(".") })`)
	if len(gitRec.calls) != 1 {
		t.Fatalf("expected 1 git diff call, got %d", len(gitRec.calls))
	}
	sep := slices.Index(gitRec.calls[0], "--")
	if sep < 0 {
		t.Fatalf("expected '--' in git diff args: %v", gitRec.calls[0])
	}
	pathArgs := gitRec.calls[0][sep+1:]
	if len(pathArgs) > 10 {
		t.Fatalf("git.diff passed %d paths (>MaxFiles=10)", len(pathArgs))
	}

	// 2. lib.rw.check bounds symbols array before toGo.
	rwRec.calls = nil
	chk := evalAudit(t, v, `lib.rw.check(".", new Array(2000).fill("Sym"))`).(map[string]any)
	if !chk["truncated"].(bool) {
		t.Fatalf("expected rw.check truncated=true when symbols exceed MaxFiles")
	}
	if len(rwRec.calls) != 11 { // 1 quality-delta + 10 edit-checks
		t.Fatalf("expected 11 ripwire calls (1+10), got %d", len(rwRec.calls))
	}

	// 3. lib.git.multiStatus bounds dirs array before toGo.
	gitRec.calls = nil
	ms := evalAudit(t, v, `lib.git.multiStatus(new Array(2000).fill("."), { log: 0 })`).([]any)
	if len(ms) != 10 {
		t.Fatalf("expected 10 multiStatus results (capped to MaxFiles=10), got %d", len(ms))
	}
	if len(gitRec.calls) != 10 {
		t.Fatalf("expected 10 git status calls, got %d", len(gitRec.calls))
	}
}

func TestWave2_M13_MeteredPureAndDiffFuel(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "small.txt", strings.Repeat("foo\n", 5), 0644)
	writeAuditFile(t, ws, "many.txt", strings.Repeat("foo\n", 4000), 0644)

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	// 1. lib.truncate scales fuel with input length even when maxChars is tiny.
	tSmall, err := evalFuelUsed(t, v, `lib.truncate("hello world", 4)`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("truncate small failed: %v", err)
	}
	tLarge, err := evalFuelUsed(t, v, `lib.truncate("a".repeat(65536), 4)`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("truncate large failed: %v", err)
	}
	if tLarge < tSmall+1500 {
		t.Fatalf("lib.truncate did not charge fuel proportional to input bytes: small=%d large=%d", tSmall, tLarge)
	}

	// 2. lib.text scales fuel with object size / marshaled bytes.
	objSmall, err := evalFuelUsed(t, v, `lib.text({ a: 1, b: 2 })`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("text small failed: %v", err)
	}
	objLarge, err := evalFuelUsed(t, v, `(() => { const o = {}; for (let i = 0; i < 200; i++) o["k" + i] = "v".repeat(100); return lib.text(o); })()`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("text large failed: %v", err)
	}
	if objLarge < objSmall+1000 {
		t.Fatalf("lib.text did not charge proportional fuel: small=%d large=%d", objSmall, objLarge)
	}

	// 3. lib.batchReplace charges fuel proportional to file lines/bytes for diffing.
	brSmall, err := evalFuelUsed(t, v, `lib.batchReplace(["small.txt"], "foo", "bar")`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("batchReplace small failed: %v", err)
	}
	brLarge, err := evalFuelUsed(t, v, `lib.batchReplace(["many.txt"], "foo", "bar")`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("batchReplace large failed: %v", err)
	}
	if brLarge < brSmall+5000 {
		t.Fatalf("batchReplace did not charge proportional diff fuel: small=%d large=%d", brSmall, brLarge)
	}

	// 4. Streaming coarse diff guard for > maxMyersDiffLines.
	oldBig := strings.Repeat("a\n", maxMyersDiffLines+100)
	newBig := strings.Repeat("b\n", maxMyersDiffLines+100)
	diff, trunc := buildUnifiedDiffBounded("huge.txt", oldBig, newBig, 1024)
	if !trunc || len(diff) > 1024 || !strings.HasPrefix(diff, "--- a/huge.txt\n") {
		t.Fatalf("streaming coarse diff unexpected: trunc=%v len=%d prefix=%q", trunc, len(diff), diff[:min(len(diff), 40)])
	}
}

func TestWave2_M14_GitViewChunkedCopyFuelAndCancel(t *testing.T) {
	ws := t.TempDir()
	payload := strings.Repeat("Z", 128*1024)
	writeAuditFile(t, ws, "blob.bin", payload, 0644)

	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// 1. Copy charges fuel proportional to copied bytes.
	dstDir := t.TempDir()
	var charged uint64
	b := gitViewBuilder{
		root:            root,
		ctx:             context.Background(),
		disableHardLink: true,
		charge: func(cost uint64) error {
			charged += cost
			return nil
		},
	}
	dst1 := filepath.Join(dstDir, "blob1.bin")
	if err := b.includeFile("blob.bin", dst1, false); err != nil {
		t.Fatalf("includeFile copy failed: %v", err)
	}
	if charged < uint64(len(payload))/32 {
		t.Fatalf("includeFile charged %d fuel for %d bytes, want >= %d", charged, len(payload), len(payload)/32)
	}

	// 2. Fuel exhaustion aborts copy with ErrOutOfFuel.
	var budget uint64 = 100
	bOOF := gitViewBuilder{
		root:            root,
		ctx:             context.Background(),
		disableHardLink: true,
		charge: func(cost uint64) error {
			if cost > budget {
				return libcm.ErrOutOfFuel
			}
			budget -= cost
			return nil
		},
	}
	if err := bOOF.includeFile("blob.bin", filepath.Join(dstDir, "blob2.bin"), false); !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel from includeFile, got %v", err)
	}

	// 3. Cancelled context aborts copy with context.Canceled.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	bCancel := gitViewBuilder{
		root:            root,
		ctx:             ctx,
		disableHardLink: true,
	}
	if err := bCancel.includeFile("blob.bin", filepath.Join(dstDir, "blob3.bin"), false); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from includeFile, got %v", err)
	}
}
