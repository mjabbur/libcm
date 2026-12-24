package libops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func makeBatchTestWorkspace(t *testing.T, count int, fileSize int, contentPrefix string) string {
	t.Helper()
	ws := t.TempDir()
	if len(contentPrefix) > fileSize {
		t.Fatalf("prefix %d > fileSize %d", len(contentPrefix), fileSize)
	}
	payload := contentPrefix + strings.Repeat("a", fileSize-len(contentPrefix))
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("f%03d.txt", i)
		if err := os.WriteFile(filepath.Join(ws, name), []byte(payload), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

func TestSecurityReauditScan_BatchReplaceAbortsEarlyOnStagedBytesCap(t *testing.T) {
	const fileSize = 2048
	const manyCount = 64

	wsSmall := makeBatchTestWorkspace(t, 2, fileSize, "old")
	wsMany := makeBatchTestWorkspace(t, manyCount, fileSize, "old")

	cfgSmall := Config{
		WorkspaceRoot:  wsSmall,
		AllowWrite:     true,
		MaxFiles:       500,
		MaxBytes:       256 * 1024,
		MaxStagedFiles: 500,
		MaxStagedBytes: 4096, // Fits 1 file (2048 original + 2048 content = 4096), rejects 2nd.
	}
	cfgMany := cfgSmall
	cfgMany.WorkspaceRoot = wsMany

	vSmall, rtSmall := bindAuditRuntime(t, cfgSmall)
	vMany, rtMany := bindAuditRuntime(t, cfgMany)

	fuelSmall, errSmall := evalFuelUsed(t, vSmall, `lib.batchReplace("*.txt", "old", "new")`, libcm.DefaultConfig().FuelLimit)
	if errSmall == nil || !strings.Contains(errSmall.Error(), "resource limit exceeded") {
		t.Fatalf("small batchReplace expected limit error, got %v", errSmall)
	}
	if paths := rtSmall.StagedPaths(); len(paths) != 0 {
		t.Fatalf("small batchReplace staged partial paths: %v", paths)
	}

	fuelMany, errMany := evalFuelUsed(t, vMany, `lib.batchReplace("*.txt", "old", "new")`, libcm.DefaultConfig().FuelLimit)
	if errMany == nil || !strings.Contains(errMany.Error(), "resource limit exceeded") {
		t.Fatalf("many batchReplace expected limit error, got %v", errMany)
	}
	if paths := rtMany.StagedPaths(); len(paths) != 0 {
		t.Fatalf("many batchReplace staged partial paths: %v", paths)
	}

	// Reading and matching the remaining 62 x 2 KiB files would cost ~4000+ extra fuel;
	// early abort during planning should only differ by directory walk overhead.
	if delta := fuelMany - fuelSmall; delta > 500 {
		t.Fatalf("batchReplace did not abort early during planning: smallFuel=%d manyFuel=%d delta=%d", fuelSmall, fuelMany, delta)
	}

	// Verify apply:true also fails atomically without modifying disk or staging partial files.
	_, errApply := vMany.Eval(`lib.batchReplace("*.txt", "old", "new", {apply: true})`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if errApply == nil || !strings.Contains(errApply.Error(), "resource limit exceeded") {
		t.Fatalf("apply:true batchReplace expected limit error, got %v", errApply)
	}
	if paths := rtMany.StagedPaths(); len(paths) != 0 {
		t.Fatalf("apply:true batchReplace staged partial paths: %v", paths)
	}
	disk, err := os.ReadFile(filepath.Join(wsMany, "f000.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(disk), "old") {
		t.Fatalf("apply:true mutated disk despite ErrLimitExceeded: %q", string(disk[:min(len(disk), 16)]))
	}

	// Verify buildBatchPlanLocked directly returns unwrapped ErrLimitExceeded.
	rtMany.stageMu.Lock()
	_, _, planErr := rtMany.buildBatchPlanLocked(vMany, []string{"f000.txt", "f001.txt", "f002.txt"}, nil, "old", "new", false)
	rtMany.stageMu.Unlock()
	if !errors.Is(planErr, ErrLimitExceeded) {
		t.Fatalf("buildBatchPlanLocked expected ErrLimitExceeded, got %v", planErr)
	}
}

func TestSecurityReauditScan_BatchReplaceAbortsEarlyOnStagedFilesCap(t *testing.T) {
	const fileSize = 2048
	wsFew := makeBatchTestWorkspace(t, 3, fileSize, "old")
	wsMany := makeBatchTestWorkspace(t, 48, fileSize, "old")

	vFew, rtFew := bindAuditRuntime(t, Config{
		WorkspaceRoot:  wsFew,
		MaxFiles:       500,
		MaxBytes:       256 * 1024,
		MaxStagedFiles: 2,
		MaxStagedBytes: 1024 * 1024,
	})
	vMany, rtMany := bindAuditRuntime(t, Config{
		WorkspaceRoot:  wsMany,
		MaxFiles:       500,
		MaxBytes:       256 * 1024,
		MaxStagedFiles: 2,
		MaxStagedBytes: 1024 * 1024,
	})

	fuelFew, errFew := evalFuelUsed(t, vFew, `lib.batchReplace("*.txt", "old", "new")`, libcm.DefaultConfig().FuelLimit)
	if errFew == nil || !strings.Contains(errFew.Error(), "resource limit exceeded") {
		t.Fatalf("few batchReplace expected limit error, got %v", errFew)
	}
	fuelMany, errMany := evalFuelUsed(t, vMany, `lib.batchReplace("*.txt", "old", "new")`, libcm.DefaultConfig().FuelLimit)
	if errMany == nil || !strings.Contains(errMany.Error(), "resource limit exceeded") {
		t.Fatalf("many batchReplace expected limit error, got %v", errMany)
	}
	if len(rtFew.StagedPaths()) != 0 || len(rtMany.StagedPaths()) != 0 {
		t.Fatalf("expected 0 staged paths on cap failure, got few=%v many=%v", rtFew.StagedPaths(), rtMany.StagedPaths())
	}
	if delta := fuelMany - fuelFew; delta > 500 {
		t.Fatalf("batchReplace did not abort early on MaxStagedFiles: fewFuel=%d manyFuel=%d delta=%d", fuelFew, fuelMany, delta)
	}
}

func TestSecurityReauditScan_BatchReplaceUnchangedAndRestagedFiles(t *testing.T) {
	ws := makeBatchTestWorkspace(t, 5, 2048, "keep")
	// Only the last file matches; prior unchanged files must not consume staged budget.
	matchPayload := "old" + strings.Repeat("a", 2048-3)
	if err := os.WriteFile(filepath.Join(ws, "z_match.txt"), []byte(matchPayload), 0644); err != nil {
		t.Fatal(err)
	}

	v, rt := bindAuditRuntime(t, Config{
		WorkspaceRoot:  ws,
		MaxFiles:       500,
		MaxBytes:       256 * 1024,
		MaxStagedFiles: 1,
		MaxStagedBytes: 4096,
	})

	if _, err := v.Eval(`lib.batchReplace("*.txt", "old", "new")`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("expected unchanged files not to exhaust staged caps, got %v", err)
	}
	if got := rt.StagedPaths(); len(got) != 1 || got[0] != "z_match.txt" {
		t.Fatalf("unexpected staged paths: %v", got)
	}

	// Re-staging the already-staged file replaces its staged entry without exceeding caps.
	if _, err := v.Eval(`lib.batchReplace(["z_match.txt"], "new", "fin")`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("re-staging already-staged file within caps failed: %v", err)
	}

	// Adding a second distinct matching file exceeds MaxStagedFiles=1.
	if _, err := v.Eval(`lib.batchReplace(["f000.txt"], "keep", "next")`, compiler.CompileOptions{Mode: compiler.ModeScript}); err == nil || !strings.Contains(err.Error(), "resource limit exceeded") {
		t.Fatalf("expected MaxStagedFiles error on second distinct staged file, got %v", err)
	}
}
