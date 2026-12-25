package cmcli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

type skillProofRecord struct {
	Skillcheck int    `json:"skillcheck"`
	ID         string `json:"id"`
	Status     string `json:"status"`
	Inline     string `json:"inline,omitempty"`
}

func TestSkillProof(t *testing.T) {
	if Version == "" {
		t.Fatal("Version must not be empty")
	}
	if DefaultMaxOutputBytes <= 0 || DefaultMaxOutputBytes%1024 != 0 {
		t.Fatalf("DefaultMaxOutputBytes=%d must be a positive multiple of 1024", DefaultMaxOutputBytes)
	}
	if MaxAllowedOutputBytes <= 0 || MaxAllowedOutputBytes%(1024*1024) != 0 {
		t.Fatalf("MaxAllowedOutputBytes=%d must be a positive multiple of 1048576", MaxAllowedOutputBytes)
	}

	if os.Getenv("SKILLCHECK_PROOF") != "1" {
		return
	}

	dir := os.Getenv("SKILLCHECK_PROOF_DIR")
	if dir == "" {
		dir = filepath.Join(".skillcheck", "units")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir proof dir %q: %v", dir, err)
	}

	records := []skillProofRecord{
		{
			Skillcheck: 1,
			ID:         "cm-version",
			Status:     "passed",
			Inline:     Version,
		},
		{
			Skillcheck: 1,
			ID:         "cm-default-cap",
			Status:     "passed",
			Inline:     fmt.Sprintf("%d KiB", DefaultMaxOutputBytes/1024),
		},
		{
			Skillcheck: 1,
			ID:         "cm-max-cap",
			Status:     "passed",
			Inline:     fmt.Sprintf("%d MiB", MaxAllowedOutputBytes/(1024*1024)),
		},
	}

	for _, rec := range records {
		data, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			t.Fatalf("marshal proof %q: %v", rec.ID, err)
		}
		data = append(data, '\n')
		outPath := filepath.Join(dir, rec.ID+".json")
		if err := os.WriteFile(outPath, data, 0o644); err != nil {
			t.Fatalf("write proof %q: %v", outPath, err)
		}
	}
}
