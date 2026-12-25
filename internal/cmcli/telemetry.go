package cmcli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TelemetryEvent records strictly non-sensitive execution metadata (no code, paths, or secrets).
type TelemetryEvent struct {
	TS          string   `json:"ts"`
	Engine      string   `json:"engine"`
	Caller      string   `json:"caller"`
	OK          bool     `json:"ok"`
	ErrorKind   string   `json:"error_kind,omitempty"`
	DurationMS  int64    `json:"duration_ms"`
	OutputBytes int      `json:"output_bytes"`
	Truncated   bool     `json:"truncated"`
	Apply       bool     `json:"apply"`
	HelpersUsed []string `json:"helpers_used,omitempty"`
}

func telemetryDisabled() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("CM_NO_TELEMETRY")))
	return v == "1" || v == "true" || v == "yes"
}

func telemetryPath() string {
	if override := strings.TrimSpace(os.Getenv("CM_TELEMETRY_PATH")); override != "" {
		return override
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(xdg, "cm", "telemetry.jsonl")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "cm", "telemetry.jsonl")
}

var ancestorCallerFn = detectCallerFromAncestors

func detectCaller() string {
	if explicit := strings.TrimSpace(os.Getenv("CM_CALLER")); explicit != "" {
		return explicit
	}
	if os.Getenv("ANTIGRAVITY_CONVERSATION_ID") != "" {
		return "antigravity"
	}
	if os.Getenv("VIBE_SESSION_ID") != "" || os.Getenv("VIBE_HOME") != "" || os.Getenv("VIBE_CWD") != "" || os.Getenv("MISTRAL_VIBE") != "" {
		return "vibe"
	}
	if os.Getenv("PI_SESSION_ID") != "" || os.Getenv("PI_CODING_AGENT") != "" {
		return "pi"
	}
	if c := ancestorCallerFn(); c != "" {
		return c
	}
	return "cli"
}

// recordTelemetryBestEffort appends a single JSONL metadata record with 0600 permissions.
// It fails open (never breaks cm run when state dir is read-only inside a sandbox).
func recordTelemetryBestEffort(ev TelemetryEvent) {
	if telemetryDisabled() {
		return
	}
	p := telemetryPath()
	if p == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	line = append(line, '\n')
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Chmod(0o600)
	_, _ = f.Write(line)
}

type StatsSummary struct {
	WindowDays   int            `json:"window_days"`
	Path         string         `json:"path"`
	Total        int            `json:"total"`
	OK           int            `json:"ok"`
	Errors       int            `json:"errors"`
	SuccessRate  float64        `json:"success_rate_pct"`
	ApplyCount   int            `json:"apply_count"`
	Truncated    int            `json:"truncated_count"`
	P50MS        int64          `json:"p50_ms"`
	P95MS        int64          `json:"p95_ms"`
	ByCaller     map[string]int `json:"by_caller"`
	ByEngine     map[string]int `json:"by_engine"`
	ByErrorKind  map[string]int `json:"by_error_kind"`
	TopHelpers   []HelperCount  `json:"top_helpers"`
}

type HelperCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func ComputeStats(path string, days int, now time.Time) (StatsSummary, error) {
	summary := StatsSummary{
		WindowDays:  days,
		Path:        path,
		ByCaller:    map[string]int{},
		ByEngine:    map[string]int{},
		ByErrorKind: map[string]int{},
	}

	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return summary, nil
		}
		return summary, err
	}
	defer f.Close()

	var cutoff time.Time
	if days > 0 {
		cutoff = now.Add(-time.Duration(days) * 24 * time.Hour)
	}

	var durations []int64
	helperCounts := map[string]int{}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev TelemetryEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if !cutoff.IsZero() {
			ts, err := time.Parse(time.RFC3339, ev.TS)
			if err == nil && ts.Before(cutoff) {
				continue
			}
		}
		summary.Total++
		if ev.OK {
			summary.OK++
		} else {
			summary.Errors++
			kind := ev.ErrorKind
			if kind == "" {
				kind = "Unknown"
			}
			summary.ByErrorKind[kind]++
		}
		if ev.Apply {
			summary.ApplyCount++
		}
		if ev.Truncated {
			summary.Truncated++
		}
		if ev.Caller != "" {
			summary.ByCaller[ev.Caller]++
		}
		if ev.Engine != "" {
			summary.ByEngine[ev.Engine]++
		}
		durations = append(durations, ev.DurationMS)
		for _, h := range ev.HelpersUsed {
			helperCounts[h]++
		}
	}
	if err := sc.Err(); err != nil {
		return summary, err
	}

	if summary.Total > 0 {
		summary.SuccessRate = float64(summary.OK) * 100.0 / float64(summary.Total)
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		summary.P50MS = percentile(durations, 50)
		summary.P95MS = percentile(durations, 95)
	}

	helpers := make([]HelperCount, 0, len(helperCounts))
	for k, v := range helperCounts {
		helpers = append(helpers, HelperCount{Name: k, Count: v})
	}
	sort.Slice(helpers, func(i, j int) bool {
		if helpers[i].Count != helpers[j].Count {
			return helpers[i].Count > helpers[j].Count
		}
		return helpers[i].Name < helpers[j].Name
	})
	if len(helpers) > 12 {
		helpers = helpers[:12]
	}
	summary.TopHelpers = helpers
	return summary, nil
}

func percentile(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := (len(sorted)*p + 99) / 100
	if idx > 0 {
		idx--
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func runStatsCLI(args []string, stdout, stderr io.Writer) int {
	days := 7
	asJSON := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--days" && i+1 < len(args):
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 0 {
				fmt.Fprintf(stderr, "invalid --days value: %s\n", args[i+1])
				return 2
			}
			days = n
			i++
		case strings.HasPrefix(arg, "--days="):
			raw := strings.TrimPrefix(arg, "--days=")
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 {
				fmt.Fprintf(stderr, "invalid --days value: %s\n", raw)
				return 2
			}
			days = n
		case arg == "--json":
			asJSON = true
		case arg == "-h" || arg == "--help":
			fmt.Fprintln(stdout, "Usage: cm stats [--days 7|30|0] [--json]")
			return 0
		default:
			fmt.Fprintf(stderr, "unknown flag for stats: %s\n", arg)
			return 2
		}
	}

	p := telemetryPath()
	summary, err := ComputeStats(p, days, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(stderr, "failed to read telemetry: %v\n", err)
		return 1
	}

	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(summary)
		return 0
	}

	windowLabel := fmt.Sprintf("last %dd", summary.WindowDays)
	if summary.WindowDays == 0 {
		windowLabel = "all time"
	}
	fmt.Fprintf(stdout, "=== CM TELEMETRY STATS (%s) ===\n", windowLabel)
	fmt.Fprintf(stdout, "Source: %s\n", summary.Path)
	fmt.Fprintf(stdout, "Runs: %d | OK: %d (%.1f%%) | Errors: %d | Apply: %d | Truncated: %d\n",
		summary.Total, summary.OK, summary.SuccessRate, summary.Errors, summary.ApplyCount, summary.Truncated)
	fmt.Fprintf(stdout, "Latency: p50=%dms | p95=%dms\n", summary.P50MS, summary.P95MS)
	if len(summary.ByCaller) > 0 {
		b, _ := json.Marshal(summary.ByCaller)
		fmt.Fprintf(stdout, "Callers: %s\n", string(b))
	}
	if len(summary.ByErrorKind) > 0 {
		b, _ := json.Marshal(summary.ByErrorKind)
		fmt.Fprintf(stdout, "Error kinds: %s\n", string(b))
	}
	if len(summary.TopHelpers) > 0 {
		fmt.Fprintln(stdout, "Top helpers:")
		for _, h := range summary.TopHelpers {
			fmt.Fprintf(stdout, "  %4d  %s\n", h.Count, h.Name)
		}
	}
	return 0
}
