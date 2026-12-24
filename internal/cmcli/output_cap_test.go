package cmcli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTotalOutputCapIncludingMarkerAndNewline(t *testing.T) {
	ws := t.TempDir()
	telFile := filepath.Join(t.TempDir(), "telemetry.jsonl")
	t.Setenv("CM_TELEMETRY_PATH", telFile)
	t.Setenv("CM_NO_TELEMETRY", "")

	for _, capBytes := range []int{512, 12288, 32768} {
		t.Run(fmt.Sprintf("cap_%d_truncated", capBytes), func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := fmt.Sprintf(`return "x".repeat(%d);`, capBytes+500)
			exitCode := Main([]string{"run", "--workspace", ws, "--max-output", strconv.Itoa(capBytes), code}, strings.NewReader(""), &out, &errBuf)
			if exitCode != 0 {
				t.Fatalf("unexpected exit %d: stdout=%q stderr=%q", exitCode, out.String(), errBuf.String())
			}
			total := out.Len() + errBuf.Len()
			if total > capBytes {
				t.Fatalf("total emitted bytes %d exceeds cap %d", total, capBytes)
			}
			if !utf8.Valid(out.Bytes()) {
				t.Fatalf("stdout is not valid UTF-8")
			}
			if !strings.Contains(out.String(), "[Output truncated at ") {
				t.Fatalf("expected visible truncation marker in stdout:\n%s", out.String())
			}
			// Verify telemetry OutputBytes matches exact emitted bytes.
			rawTel, err := os.ReadFile(telFile)
			if err != nil {
				t.Fatalf("read telemetry: %v", err)
			}
			lines := strings.Split(strings.TrimSpace(string(rawTel)), "\n")
			var ev TelemetryEvent
			if err := json.Unmarshal([]byte(lines[len(lines)-1]), &ev); err != nil {
				t.Fatalf("unmarshal telemetry: %v", err)
			}
			if !ev.Truncated {
				t.Fatalf("expected telemetry Truncated=true")
			}
			if ev.OutputBytes != total {
				t.Fatalf("telemetry OutputBytes=%d, want exact emitted total=%d", ev.OutputBytes, total)
			}
		})
	}
}

func TestTotalOutputCapExactAndPlusOneBoundaries(t *testing.T) {
	ws := t.TempDir()
	const capBytes = 512
	// "=== Return ===\n" is 15 bytes; trailing "\n" from fmt.Fprintln is 1 byte.
	// Exact fit payload length = capBytes - 15 - 1 = 496 bytes.
	const exactPayload = capBytes - len("=== Return ===\n") - 1

	t.Run("exact_cap_no_truncation", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := fmt.Sprintf(`return "a".repeat(%d);`, exactPayload)
		exitCode := Main([]string{"run", "--workspace", ws, "--max-output", strconv.Itoa(capBytes), code}, strings.NewReader(""), &out, &errBuf)
		if exitCode != 0 {
			t.Fatalf("unexpected exit %d: %s %s", exitCode, out.String(), errBuf.String())
		}
		if total := out.Len() + errBuf.Len(); total != capBytes {
			t.Fatalf("exact boundary total=%d, want %d", total, capBytes)
		}
		if strings.Contains(out.String(), "[Output truncated") {
			t.Fatalf("exact fit should not truncate:\n%s", out.String())
		}
	})

	t.Run("cap_plus_one_truncates_within_cap", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := fmt.Sprintf(`return "a".repeat(%d);`, exactPayload+1)
		exitCode := Main([]string{"run", "--workspace", ws, "--max-output", strconv.Itoa(capBytes), code}, strings.NewReader(""), &out, &errBuf)
		if exitCode != 0 {
			t.Fatalf("unexpected exit %d: %s %s", exitCode, out.String(), errBuf.String())
		}
		if total := out.Len() + errBuf.Len(); total > capBytes {
			t.Fatalf("cap+1 total=%d exceeds cap %d", total, capBytes)
		}
		if !strings.Contains(out.String(), "[Output truncated at 512") {
			t.Fatalf("expected truncation marker on cap+1:\n%s", out.String())
		}
	})
}

func TestTotalOutputCapMultibyteUTF8Boundaries(t *testing.T) {
	ws := t.TempDir()
	// Mix 2-byte (é), 3-byte (漢), and 4-byte (🚀) UTF-8 runes across every offset near 512.
	for pad := 0; pad < 4; pad++ {
		var out, errBuf bytes.Buffer
		code := fmt.Sprintf(`return "%s" + "é漢🚀".repeat(120);`, strings.Repeat("x", pad))
		exitCode := Main([]string{"run", "--workspace", ws, "--max-output", "512", code}, strings.NewReader(""), &out, &errBuf)
		if exitCode != 0 {
			t.Fatalf("pad=%d unexpected exit %d", pad, exitCode)
		}
		if total := out.Len() + errBuf.Len(); total > 512 {
			t.Fatalf("pad=%d total=%d exceeds 512", pad, total)
		}
		if !utf8.Valid(out.Bytes()) {
			t.Fatalf("pad=%d invalid UTF-8 in truncated output", pad)
		}
		if !strings.Contains(out.String(), "[Output truncated at 512") {
			t.Fatalf("pad=%d missing truncation marker:\n%s", pad, out.String())
		}
	}
}
