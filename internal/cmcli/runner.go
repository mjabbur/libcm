package cmcli

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/libops"
	"github.com/mjabbur/libcm/vm"
)

const (
	DefaultMaxOutputBytes = 12 * 1024
	MinMaxOutputBytes     = 512
	MaxAllowedOutputBytes = 1024 * 1024
	DefaultTimeoutMS      = 60_000
	MaxTimeoutMS          = 300_000
	DefaultMemoryBytes    = 64 * 1024 * 1024
	DefaultFuelLimit      = 50_000_000
)

type ExecuteOptions struct {
	Workspace string
	Code      string
	Apply     bool
	Verbose   bool
	MaxOutput int
	TimeoutMS int64
}

type ExecuteResult struct {
	Output    string
	IsError   bool
	Telemetry TelemetryEvent
}

func isASCIIIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isASCIIWordByte(c byte) bool {
	return isASCIIIdentStart(c) || (c >= '0' && c <= '9')
}

func containsAwaitKeyword(code string) bool {
	const kw = "await"
	for i := 0; i <= len(code)-len(kw); {
		idx := strings.Index(code[i:], kw)
		if idx < 0 {
			return false
		}
		pos := i + idx
		end := pos + len(kw)
		if (pos == 0 || !isASCIIWordByte(code[pos-1])) && (end == len(code) || !isASCIIWordByte(code[end])) {
			return true
		}
		i = pos + 1
	}
	return false
}

func parseLibHelperAt(code string, pos int) (key string, next int, ok bool) {
	if pos > 0 && isASCIIWordByte(code[pos-1]) {
		return "", pos + 4, false
	}
	j := pos + 4
	ns := ""
	switch {
	case strings.HasPrefix(code[j:], "rw.") && j+3 < len(code) && isASCIIIdentStart(code[j+3]):
		ns = "rw"
		j += 3
	case strings.HasPrefix(code[j:], "git.") && j+4 < len(code) && isASCIIIdentStart(code[j+4]):
		ns = "git"
		j += 4
	}
	if j >= len(code) || !isASCIIIdentStart(code[j]) {
		return "", pos + 4, false
	}
	k := j + 1
	for k < len(code) && isASCIIWordByte(code[k]) {
		k++
	}
	name := code[j:k]
	if ns == "" && (name == "rw" || name == "git") {
		return "", k, false
	}
	if ns != "" {
		return "lib." + ns + "." + name, k, true
	}
	return "lib." + name, k, true
}

func extractHelpersUsed(code string) []string {
	var seen map[string]struct{}
	var out []string
	for i := 0; i < len(code); {
		idx := strings.Index(code[i:], "lib.")
		if idx < 0 {
			break
		}
		key, next, ok := parseLibHelperAt(code, i+idx)
		i = next
		if !ok {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{}, 4)
		}
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			out = append(out, key)
		}
	}
	if len(out) > 1 {
		sort.Strings(out)
	}
	return out
}

func wrapCode(code string) string {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return "(function(){})()"
	}
	if containsAwaitKeyword(code) {
		return "(async function(){\n" + code + "\n})()"
	}
	return "(function(){\n" + code + "\n})()"
}

func hasLibopsPolicyPrefix(msg string) bool {
	return strings.HasPrefix(msg, "libcm/libops: ceiling_unrepresentable:") ||
		strings.HasPrefix(msg, "libcm/libops: filter_config_present:") ||
		strings.HasPrefix(msg, "libcm/libops: config_detection_failed:")
}

func classifyError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, libcm.ErrSyntax):
		return "Syntax"
	case errors.Is(err, libcm.ErrUnsupportedSyntax):
		return "UnsupportedSyntax"
	case errors.Is(err, libcm.ErrOutOfFuel):
		return "OutOfFuel"
	case errors.Is(err, libcm.ErrOutOfMemory):
		return "OutOfMemory"
	case errors.Is(err, libcm.ErrDeadlock):
		return "Deadlock"
	case errors.Is(err, libops.ErrSandboxEscape), errors.Is(err, libops.ErrBlockedPath):
		return "Security"
	case errors.Is(err, libops.ErrDisabled):
		return "Permission"
	case errors.Is(err, libops.ErrLimitExceeded):
		return "LimitExceeded"
	default:
		msg := err.Error()
		policyMsg := msg
		// Host policy errors cross the guest boundary as JavaScript Error objects.
		// Inspect the structured RuntimeError message rather than searching arbitrary
		// wrapper text for a policy prefix.
		var runtimeErr *vm.RuntimeError
		if errors.As(err, &runtimeErr) && runtimeErr.Name == "Error" {
			policyMsg = runtimeErr.Message
		}
		if hasLibopsPolicyPrefix(policyMsg) {
			return "Security"
		}
		if strings.Contains(msg, "escapes workspace root") || strings.Contains(msg, "SecurityError") {
			return "Security"
		}
		return "Script"
	}
}

func resolveOutputCap(requested int) (int, error) {
	if requested == 0 {
		return DefaultMaxOutputBytes, nil
	}
	if requested < MinMaxOutputBytes || requested > MaxAllowedOutputBytes {
		return 0, fmt.Errorf("max-output must be between %d and %d bytes", MinMaxOutputBytes, MaxAllowedOutputBytes)
	}
	return requested, nil
}

func resolveTimeout(requestedMS int64) (time.Duration, error) {
	if requestedMS == 0 {
		return time.Duration(DefaultTimeoutMS) * time.Millisecond, nil
	}
	if requestedMS < 0 || requestedMS > MaxTimeoutMS {
		return 0, fmt.Errorf("timeout must be between 1 and %d milliseconds", MaxTimeoutMS)
	}
	return time.Duration(requestedMS) * time.Millisecond, nil
}

// Execute runs a JS/TS codemode script against the given workspace using libcm + libops.
func Execute(opts ExecuteOptions) ExecuteResult {
	start := time.Now()
	helpers := extractHelpersUsed(opts.Code)

	ev := TelemetryEvent{
		TS:          start.UTC().Format(time.RFC3339),
		Engine:      "libcm",
		Caller:      detectCaller(),
		Apply:       opts.Apply,
		HelpersUsed: helpers,
	}

	capBytes, capErr := resolveOutputCap(opts.MaxOutput)
	cmdTimeout, timeoutErr := resolveTimeout(opts.TimeoutMS)
	if capErr != nil || timeoutErr != nil {
		optionErr := capErr
		if optionErr == nil {
			optionErr = timeoutErr
		} else if timeoutErr != nil {
			optionErr = fmt.Errorf("%v; %v", capErr, timeoutErr)
		}
		msg := fmt.Sprintf("=== Error ===\n[Usage] %v", optionErr)
		ev.OK = false
		ev.ErrorKind = "Usage"
		ev.DurationMS = time.Since(start).Milliseconds()
		ev.OutputBytes = len(msg) + 1
		return ExecuteResult{Output: msg, IsError: true, Telemetry: ev}
	}

	finish := func(output string, isErr bool, errKind string, truncated bool) ExecuteResult {
		if len(output) > capBytes-1 {
			output, truncated = truncateUTF8Bytes(output, capBytes, "")
		}
		ev.OK = !isErr
		ev.ErrorKind = errKind
		ev.DurationMS = time.Since(start).Milliseconds()
		ev.OutputBytes = len(output) + 1
		ev.Truncated = truncated
		return ExecuteResult{
			Output:    output,
			IsError:   isErr,
			Telemetry: ev,
		}
	}

	vmCfg := libcm.DefaultConfig()
	vmCfg.MemoryLimitBytes = DefaultMemoryBytes
	vmCfg.FuelLimit = DefaultFuelLimit
	vmCfg.MaxOutputBytes = 4 * 1024 * 1024

	v, err := vm.NewDirect(vmCfg)
	if err != nil {
		msg := fmt.Sprintf("=== Error ===\n[Init] %v", err)
		return finish(msg, true, "Init", false)
	}

	env, err := host.BindAgentEnv(v, host.EnvConfig{
		MaxOutputBytes: 4 * 1024 * 1024,
		MaxLogEntries:  2000,
		MaxLogBytes:    512 * 1024,
	})
	if err != nil {
		msg := fmt.Sprintf("=== Error ===\n[Init] %v", err)
		return finish(msg, true, "Init", false)
	}

	libCfg := libops.DefaultConfig(opts.Workspace)
	libCfg.AllowGit = true
	libCfg.AllowRipwire = true
	libCfg.AllowWrite = opts.Apply
	libCfg.CommandTimeout = cmdTimeout
	libCfg.MaxBytes = 2 * 1024 * 1024
	libCfg.MaxFiles = 2000
	libCfg.MaxMatches = 500
	libCfg.MaxOutputBytes = 512 * 1024

	rt, err := libops.Bind(v, libCfg)
	if err != nil {
		msg := fmt.Sprintf("=== Error ===\n[Init] %v", err)
		return finish(msg, true, "Init", false)
	}
	defer rt.Close()

	wrapped := wrapCode(opts.Code)
	val, evalErr := v.Eval(wrapped, compiler.CompileOptions{Mode: compiler.ModeScript})
	if evalErr == nil && v.IsPromise(val) {
		state, resolved, ok := v.PromiseState(val)
		if ok {
			switch state {
			case "fulfilled":
				val = resolved
			case "rejected":
				reasonGo, convErr := host.ValueToGo(v, resolved, host.DefaultConvertLimits())
				if convErr == nil && reasonGo != nil {
					evalErr = fmt.Errorf("%w: %v", libcm.ErrRuntime, reasonGo)
				} else {
					evalErr = fmt.Errorf("%w: promise rejected", libcm.ErrRuntime)
				}
			default:
				evalErr = libcm.ErrDeadlock
			}
		}
	}

	var parts []string
	var returnGoVal any
	hasReturnVal := false
	var outLines []string

	for _, item := range env.Outputs() {
		if item.Kind == "text" {
			outLines = append(outLines, item.Text)
		}
	}
	for _, entry := range env.Logs() {
		if entry.Level == "" || entry.Level == "log" || entry.Level == "info" {
			outLines = append(outLines, entry.Message)
		} else {
			outLines = append(outLines, fmt.Sprintf("[%s] %s", entry.Level, entry.Message))
		}
	}
	if len(outLines) > 0 {
		parts = append(parts, "=== Output ===\n"+strings.Join(outLines, "\n"))
	}

	isErr := false
	errKind := ""
	if evalErr != nil {
		isErr = true
		errKind = classifyError(evalErr)
		errLine := fmt.Sprintf("=== Error ===\n[%s] %v", errKind, evalErr)
		if hint := errorHintFor(opts.Code, helpers, evalErr.Error()); hint != "" {
			errLine += "\n[HINT] " + hint
		}
		parts = append(parts, errLine)
	} else if !val.IsUndefined() {
		goVal, convErr := host.ValueToGo(v, val, host.DefaultConvertLimits())
		if convErr != nil {
			isErr = true
			errKind = classifyError(convErr)
			parts = append(parts, fmt.Sprintf("=== Error ===\n[%s] %v", errKind, convErr))
		} else {
			returnGoVal = goVal
			hasReturnVal = true
			formatted := formatReturnValue(goVal)
			parts = append(parts, "=== Return ===\n"+formatted)
		}
	}

	if !isErr {
		stagedPaths := rt.StagedPaths()
		if len(stagedPaths) > 0 {
			if opts.Apply {
				if commitErr := rt.CommitStaged(); commitErr != nil {
					isErr = true
					errKind = classifyError(commitErr)
					parts = append(parts, fmt.Sprintf("=== Error ===\n[%s] apply staged changes failed: %v", errKind, commitErr))
				} else {
					var b strings.Builder
					fmt.Fprintf(&b, "=== Applied (%d file(s)) ===", len(stagedPaths))
					for _, p := range stagedPaths {
						fmt.Fprintf(&b, "\n  - %s", p)
					}
					parts = append(parts, b.String())
				}
			} else {
				var b strings.Builder
				fmt.Fprintf(&b, "=== Staged Changes (Pending Approval: %d file(s)) ===", len(stagedPaths))
				for _, p := range stagedPaths {
					fmt.Fprintf(&b, "\n  - %s", p)
				}
				b.WriteString("\n[HINT] Re-run with `--apply` to write staged changes to disk.")
				parts = append(parts, b.String())
			}
		}
	}

	joined := "Execution completed with no output."
	if len(parts) > 0 {
		joined = strings.Join(parts, "\n\n")
	}

	var structureOutline string
	if hasReturnVal && len(joined) > capBytes-1 {
		structureOutline = summarizeValueStructure(returnGoVal)
	}
	bounded, truncated := truncateUTF8Bytes(joined, capBytes, structureOutline)
	return finish(bounded, isErr, errKind, truncated)
}

func formatReturnValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return "null"
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprintf("%v", x)
		}
		return string(b)
	}
}

func formatSize(n int) string {
	if n >= 1024 {
		return fmt.Sprintf("%.1fKB", float64(n)/1024.0)
	}
	return fmt.Sprintf("%dB", n)
}

func summarizeValueStructure(v any) string {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			return ""
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			val := x[k]
			raw, _ := json.Marshal(val)
			sz := formatSize(len(raw))
			switch sub := val.(type) {
			case []any:
				parts = append(parts, fmt.Sprintf("%s(arr[%d],%s)", k, len(sub), sz))
			case map[string]any:
				parts = append(parts, fmt.Sprintf("%s(obj{%d},%s)", k, len(sub), sz))
			case string:
				parts = append(parts, fmt.Sprintf("%s(str,%s)", k, formatSize(len(sub))))
			default:
				parts = append(parts, fmt.Sprintf("%s(%s)", k, sz))
			}
		}
		if len(parts) > 8 {
			parts = append(parts[:8], fmt.Sprintf("+%d more", len(parts)-8))
		}
		return strings.Join(parts, ", ")
	case []any:
		raw, _ := json.Marshal(x)
		return fmt.Sprintf("arr[%d] (%s)", len(x), formatSize(len(raw)))
	default:
		return ""
	}
}

func truncateUTF8Bytes(s string, capBytes int, structureOutline string) (string, bool) {
	// Reserve 1 byte for the trailing newline emitted by runCLI (fmt.Fprintln)
	// so total stdout+stderr bytes (body + marker + trailing '\n') never exceed capBytes.
	maxBody := capBytes - 1
	if maxBody < 0 {
		maxBody = 0
	}
	if len(s) <= maxBody {
		return s, false
	}

	var hint string
	if structureOutline != "" {
		candidate := fmt.Sprintf("\n\n[Output truncated at %d / %d bytes | structure: %s — narrow query or format with lib.text()]", capBytes, len(s), structureOutline)
		if len(candidate) <= maxBody {
			hint = candidate
		}
	}
	if hint == "" {
		candidate := fmt.Sprintf("\n\n[Output truncated at %d / %d bytes — narrow query or pass --max-output]", capBytes, len(s))
		if len(candidate) <= maxBody {
			hint = candidate
		}
	}
	if hint == "" {
		const shortHint = "\n[truncated]"
		if len(shortHint) <= maxBody {
			hint = shortHint
		} else {
			end := maxBody
			for end > 0 && !utf8.RuneStart(shortHint[end]) {
				end--
			}
			return shortHint[:end], true
		}
	}

	prefixBudget := maxBody - len(hint)
	if prefixBudget < 0 {
		prefixBudget = 0
	}
	end := prefixBudget
	if end > len(s) {
		end = len(s)
	}
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + hint, true
}

var knownLibHelpers = []string{
	"lib.aroundLine",
	"lib.batch",
	"lib.batchReplace",
	"lib.compact",
	"lib.dedupe",
	"lib.exists",
	"lib.glob",
	"lib.grepContext",
	"lib.grepCount",
	"lib.grepSummary",
	"lib.groupBy",
	"lib.headTail",
	"lib.listFiles",
	"lib.multiGrep",
	"lib.numberLines",
	"lib.parallel",
	"lib.pick",
	"lib.range",
	"lib.read",
	"lib.readFile",
	"lib.readJson",
	"lib.scanFiles",
	"lib.sections",
	"lib.sequence",
	"lib.slices",
	"lib.text",
	"lib.toc",
	"lib.tree",
	"lib.truncate",
	"lib.git.changedFiles",
	"lib.git.diff",
	"lib.git.diffStat",
	"lib.git.log",
	"lib.git.multiStatus",
	"lib.git.show",
	"lib.git.status",
	"lib.git.worktrees",
	"lib.rw.blast",
	"lib.rw.check",
	"lib.rw.connect",
	"lib.rw.grep",
	"lib.rw.inspect",
	"lib.rw.locate",
	"lib.rw.multiCheck",
	"lib.rw.open",
	"lib.rw.orient",
}

var knownLibHelperSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(knownLibHelpers))
	for _, h := range knownLibHelpers {
		m[h] = struct{}{}
	}
	return m
}()

type shapeHintRule struct {
	helper  string
	chainRe *regexp.Regexp
	hint    string
}

var (
	shapeHintOnce  sync.Once
	shapeHintRules []shapeHintRule
)

func getShapeHintRules() []shapeHintRule {
	shapeHintOnce.Do(func() {
		shapeHintRules = []shapeHintRule{
			{
				helper:  "lib.git.diff",
				chainRe: regexp.MustCompile(`\blib\.git\.diff\s*\([^)]*\)\s*\.[A-Za-z_]`),
				hint:    "lib.git.diff() returns {empty, diff, truncated} — use .diff",
			},
			{
				helper:  "lib.grepSummary",
				chainRe: regexp.MustCompile(`\blib\.grepSummary\s*\([^)]*\)\s*\.[A-Za-z_]`),
				hint:    "lib.grepSummary() returns {query, totalMatches, totalFiles, files} — use .files",
			},
			{
				helper:  "lib.grepContext",
				chainRe: regexp.MustCompile(`\blib\.grepContext\s*\([^)]*\)\s*\.[A-Za-z_]`),
				hint:    "lib.grepContext() returns {query, totalHits, hits} — use .hits",
			},
			{
				helper:  "lib.slices",
				chainRe: regexp.MustCompile(`\blib\.slices\s*\([^)]*\)\s*\.[A-Za-z_]`),
				hint:    "lib.slices() returns slice object(s) with .content — wrap with lib.text(...)",
			},
		}
	})
	return shapeHintRules
}

func errorHintFor(code string, helpers []string, errMsg string) string {
	lowerErr := strings.ToLower(errMsg)

	if hasHelper(helpers, "lib.readJson") &&
		(strings.Contains(errMsg, "RangeError") || strings.Contains(errMsg, "MaxBytes") || strings.Contains(lowerErr, "exceeds")) {
		return "file exceeds readJson limit (2 MiB); use lib.slices/lib.grepContext instead"
	}

	if strings.Contains(lowerErr, "not a function") {
		// 1. Check unknown lib.* helper names first.
		for _, h := range helpers {
			if _, ok := knownLibHelperSet[h]; !ok {
				if near := nearestHelpers(h, 3); len(near) > 0 {
					return fmt.Sprintf("unknown helper %s — did you mean %s? (see skill 'codemode')", h, strings.Join(near, ", "))
				}
				return fmt.Sprintf("unknown helper %s — see skill 'codemode'", h)
			}
		}
		// 2. Check direct chained calls on object-returning helpers first.
		rules := getShapeHintRules()
		for _, rule := range rules {
			if hasHelper(helpers, rule.helper) && rule.chainRe.MatchString(code) {
				return rule.hint
			}
		}
		// 3. Fall back to any object-returning helper referenced in the script.
		for _, rule := range rules {
			if hasHelper(helpers, rule.helper) {
				return rule.hint
			}
		}
	}

	return ""
}

func hasHelper(helpers []string, target string) bool {
	for _, h := range helpers {
		if h == target {
			return true
		}
	}
	return false
}

func nearestHelpers(unknown string, maxResults int) []string {
	ns := helperNamespace(unknown)
	type scored struct {
		name string
		dist int
	}
	var cands []scored
	uLow := strings.ToLower(unknown)
	for _, valid := range knownLibHelpers {
		if ns != "" && helperNamespace(valid) != ns {
			continue
		}
		vLow := strings.ToLower(valid)
		d := levenshtein(uLow, vLow)
		if strings.Contains(vLow, strings.TrimPrefix(uLow, ns)) || d <= 4 {
			cands = append(cands, scored{name: valid, dist: d})
		}
	}
	if len(cands) == 0 && ns != "" {
		// Retry across all namespaces if nothing matched inside namespace.
		for _, valid := range knownLibHelpers {
			d := levenshtein(uLow, strings.ToLower(valid))
			if d <= 5 {
				cands = append(cands, scored{name: valid, dist: d})
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].dist != cands[j].dist {
			return cands[i].dist < cands[j].dist
		}
		return cands[i].name < cands[j].name
	})
	if len(cands) > maxResults {
		cands = cands[:maxResults]
	}
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.name
	}
	return out
}

func helperNamespace(h string) string {
	switch {
	case strings.HasPrefix(h, "lib.git."):
		return "lib.git."
	case strings.HasPrefix(h, "lib.rw."):
		return "lib.rw."
	case strings.HasPrefix(h, "lib."):
		return "lib."
	default:
		return ""
	}
}

func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}
