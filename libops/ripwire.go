package libops

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

type execRipwireRunner struct {
	workspace      *Runtime
	timeout        time.Duration
	maxOutputBytes int
}

func (rw *execRipwireRunner) RunRipwire(ctx context.Context, dir string, args []string) (string, string, error) {
	runCtx, cancel := context.WithTimeout(ctx, rw.timeout)
	defer cancel()
	f, cwd, err := rw.workspace.openCommandDir(dir)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	fullArgs := make([]string, 0, len(args)+1)
	fullArgs = append(fullArgs, ".")
	fullArgs = append(fullArgs, args...)
	return runBoundedCommand(runCtx, cwd, "ripwire", fullArgs, nil, rw.maxOutputBytes)
}

func (r *Runtime) bindRipwireHelpers(v *vm.VM, libObj value.Value) error {
	poLib := v.PushPinOff(libObj.RefOffset())
	rwObj, err := v.NewObjectWithCap(12)
	if err != nil {
		v.PopPinOff(poLib)
		return err
	}
	poRW := v.PushPinOff(rwObj.RefOffset())

	methods := []struct {
		name string
		fn   vm.HostFunc
	}{
		{"orient", r.opRWOrient},
		{"locate", r.opRWLocate},
		{"grep", r.opRWGrep},
		{"blast", r.opRWBlast},
		{"check", r.opRWCheck},
		{"open", r.opRWOpen},
		{"inspect", r.opRWInspect},
		{"connect", r.opRWConnect},
		{"multiCheck", r.opRWMultiCheck},
	}
	for _, m := range methods {
		if err := setHostMethod(v, value.ObjectRef(v.GetPinOff(poRW)), m.name, m.fn); err != nil {
			v.PopPinOff(poRW)
			v.PopPinOff(poLib)
			return err
		}
	}
	rwVal := value.ObjectRef(v.PopPinOff(poRW))
	libVal := value.ObjectRef(v.PopPinOff(poLib))
	return v.ObjectSet(libVal, "rw", rwVal)
}

func (r *Runtime) requireRipwire() (RipwireRunner, error) {
	if r.ripwireRunner == nil {
		return nil, fmt.Errorf("%w: lib.rw is disabled (set Config.AllowRipwire or Config.RipwireRunner)", ErrDisabled)
	}
	return r.ripwireRunner, nil
}

var (
	reXMLLegendBlock = regexp.MustCompile(`(?is)<(legend|help|key)\b[^>]*>.*?</(?:legend|help|key)>`)
	reXMLComment     = regexp.MustCompile(`(?s)<!--.*?-->`)
	reMultiBlank     = regexp.MustCompile(`\n{3,}`)
)

// stripRipwireLegend removes verbose XML legend/help/key blocks and comments
// emitted by ripwire so agent scripts get compact, token-efficient output.
func stripRipwireLegend(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = reXMLLegendBlock.ReplaceAllString(s, "")
	s = reXMLComment.ReplaceAllString(s, "")
	s = reMultiBlank.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

type rwSymbol struct {
	File    string
	Name    string
	Line    int
	EndLine int
}

// parseRipwireSymbols extracts file/symbol line ranges from ripwire XML output.
// Supports both terse (<f p="..."><s n="..." l="10" e="25"/></f>) and verbose
// (<file path="..."><sym name="..." line="10" endLine="25"/></file>) attributes.
func parseRipwireSymbols(raw string) []rwSymbol {
	dec := xml.NewDecoder(strings.NewReader(raw))
	dec.Strict = false
	var syms []rwSymbol
	var curFile string

	for {
		tok, err := dec.Token()
		if err == io.EOF || err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			tag := strings.ToLower(t.Name.Local)
			attrs := make(map[string]string, len(t.Attr))
			for _, a := range t.Attr {
				attrs[strings.ToLower(a.Name.Local)] = a.Value
			}
			switch tag {
			case "f", "file":
				if p := firstAttr(attrs, "p", "path", "file"); p != "" {
					curFile = p
				}
			case "s", "sym", "symbol", "hit", "match":
				file := firstAttr(attrs, "file", "path", "p")
				if file == "" {
					file = curFile
				}
				name := firstAttr(attrs, "n", "name", "sym", "symbol")
				line, endLine := parseLineAttrs(attrs)
				if file != "" && (line > 0 || name != "") {
					syms = append(syms, rwSymbol{
						File:    file,
						Name:    name,
						Line:    line,
						EndLine: endLine,
					})
				}
			}
		case xml.EndElement:
			tag := strings.ToLower(t.Name.Local)
			if tag == "f" || tag == "file" {
				curFile = ""
			}
		}
	}
	return syms
}

func firstAttr(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != "" {
			return v
		}
	}
	return ""
}

func parseLineAttrs(attrs map[string]string) (int, int) {
	if rng := firstAttr(attrs, "lines", "span", "range"); rng != "" {
		parts := strings.SplitN(rng, "-", 2)
		if len(parts) == 2 {
			s, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
			e, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
			return s, e
		}
	}
	line, _ := strconv.Atoi(firstAttr(attrs, "l", "line", "start", "startline"))
	endLine, _ := strconv.Atoi(firstAttr(attrs, "e", "end", "endline"))
	if endLine < line {
		endLine = line
	}
	return line, endLine
}

// lib.rw.orient(dir = ".", opts?)
// opts: number (maxTokens) or { maxTokens?: number (default 2000), topK?: number }
func (r *Runtime) opRWOrient(v *vm.VM, args []value.Value) (value.Value, error) {
	runner, err := r.requireRipwire()
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	dir := "."
	maxTokens := 2000
	topK := 0

	if len(args) >= 1 && args[0].IsString() {
		dir = v.Arena().ReadString(args[0].RefOffset())
	}
	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
		if args[1].IsNumber() {
			if n := int(args[1].AsFloat64()); n > 0 {
				maxTokens = n
			}
		} else if args[1].IsObject() {
			opts, err := r.toGo(v, args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if m, ok := opts.(map[string]any); ok {
				if n, ok := optInt(m, "maxTokens"); ok && n > 0 {
					maxTokens = n
				}
				if n, ok := optInt(m, "topK"); ok && n > 0 {
					topK = n
				}
			}
		}
	}

	resolved, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	rwArgs := []string{fmt.Sprintf("--max-tokens=%d", maxTokens)}
	if topK > 0 {
		rwArgs = append(rwArgs, fmt.Sprintf("--top-k=%d", topK))
	}
	stdout, stderr, err := runner.RunRipwire(context.Background(), resolved, rwArgs)
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire orient failed: %s", msg))
	}

	cleaned := r.clampOutput(stripRipwireLegend(stdout))
	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "output", Value: cleaned},
	})
}

// lib.rw.locate(task, dir = ".")
func (r *Runtime) opRWLocate(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.rw.locate(task, dir?) requires a task string")
	}
	task := v.Arena().ReadString(args[0].RefOffset())
	dir := "."
	if len(args) >= 2 && args[1].IsString() {
		dir = v.Arena().ReadString(args[1].RefOffset())
	}
	res, _, err := r.rwLocateDir(task, dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	return r.toValue(v, res)
}

func (r *Runtime) rwLocateDir(task, dir string) (host.OrderedObject, []rwSymbol, error) {
	runner, err := r.requireRipwire()
	if err != nil {
		return nil, nil, err
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return nil, nil, err
	}
	stdout, stderr, err := runner.RunRipwire(context.Background(), resolved, []string{"--for=" + task, "--signatures-only"})
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, nil, fmt.Errorf("ripwire locate failed: %s", msg)
	}
	cleaned := r.clampOutput(stripRipwireLegend(stdout))
	syms := parseRipwireSymbols(cleaned)
	symsAny := make([]any, len(syms))
	for i, s := range syms {
		symsAny[i] = host.OrderedObject{
			{Key: "file", Value: s.File},
			{Key: "name", Value: s.Name},
			{Key: "line", Value: s.Line},
			{Key: "endLine", Value: s.EndLine},
		}
	}
	return host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "task", Value: task},
		{Key: "output", Value: cleaned},
		{Key: "symbols", Value: symsAny},
	}, syms, nil
}

// lib.rw.grep(query, dir = ".", opts?) or lib.rw.grep(dir, query, opts?)
func (r *Runtime) opRWGrep(v *vm.VM, args []value.Value) (value.Value, error) {
	runner, err := r.requireRipwire()
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	query, dir, err := r.resolveRWGrepArgs(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	stdout, stderr, err := runner.RunRipwire(context.Background(), resolved, []string{"--grep=" + query})
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire grep failed: %s", msg))
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "query", Value: query},
		{Key: "output", Value: r.clampOutput(stripRipwireLegend(stdout))},
	})
}

func (r *Runtime) resolveRWGrepArgs(v *vm.VM, args []value.Value) (query, dir string, err error) {
	if len(args) < 1 || !args[0].IsString() {
		return "", "", v.ThrowTypeError("lib.rw.grep(query, dir?) requires a query string")
	}
	s0 := v.Arena().ReadString(args[0].RefOffset())
	query = s0
	dir = "."
	if len(args) >= 2 {
		switch {
		case args[1].IsString():
			s1 := v.Arena().ReadString(args[1].RefOffset())
			if r.isExistingWorkspacePath(s0) && !r.isExistingWorkspacePath(s1) {
				dir = s0
				query = s1
			} else {
				query = s0
				dir = s1
			}
		case args[1].IsObject():
			m, optErr := r.optsMap(v, args[1])
			if optErr != nil {
				return "", "", optErr
			}
			if p, ok := optString(m, "path"); ok && p != "" {
				dir = p
			} else if d, ok := optString(m, "dir"); ok && d != "" {
				dir = d
			}
		}
	}
	return query, dir, nil
}

// lib.rw.blast(sym, dir = ".")
func (r *Runtime) opRWBlast(v *vm.VM, args []value.Value) (value.Value, error) {
	runner, err := r.requireRipwire()
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	if len(args) < 1 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.rw.blast(sym, dir?) requires a symbol string")
	}
	sym := v.Arena().ReadString(args[0].RefOffset())
	dir := "."
	if len(args) >= 2 && args[1].IsString() {
		dir = v.Arena().ReadString(args[1].RefOffset())
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	stdout, stderr, err := runner.RunRipwire(context.Background(), resolved, []string{"--impact=" + sym})
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire blast failed: %s", msg))
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "symbol", Value: sym},
		{Key: "output", Value: r.clampOutput(stripRipwireLegend(stdout))},
	})
}

type rwRegression struct {
	Kind   string
	Sym    string
	File   string
	Was    string
	Now    string
	Sev    string
	Origin string
	Gating bool
}

func (reg rwRegression) toObject() host.OrderedObject {
	return host.OrderedObject{
		{Key: "kind", Value: reg.Kind},
		{Key: "sym", Value: reg.Sym},
		{Key: "file", Value: reg.File},
		{Key: "was", Value: reg.Was},
		{Key: "now", Value: reg.Now},
		{Key: "sev", Value: reg.Sev},
		{Key: "origin", Value: reg.Origin},
	}
}

func ripwireExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	var coder interface{ ExitCode() int }
	if errors.As(err, &coder) {
		return coder.ExitCode()
	}
	return 1
}

func parseQualityDelta(cleaned string, exitCode int) (gating int, regressions []rwRegression) {
	dec := xml.NewDecoder(strings.NewReader(cleaned))
	dec.Strict = false
	sawRootGating := false
	gatingRows := 0

	for {
		tok, err := dec.Token()
		if err == io.EOF || err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		tag := strings.ToLower(se.Name.Local)
		attrs := make(map[string]string, len(se.Attr))
		for _, a := range se.Attr {
			attrs[strings.ToLower(a.Name.Local)] = a.Value
		}
		switch tag {
		case "quality-delta", "quality_delta", "delta":
			if gStr, ok := attrs["gating"]; ok {
				if n, nerr := strconv.Atoi(strings.TrimSpace(gStr)); nerr == nil && n >= 0 {
					gating = n
					sawRootGating = true
				}
			}
		case "r":
			sev := attrs["sev"]
			if sev == "" {
				sev = "major"
			}
			origin := attrs["origin"]
			if origin == "" {
				origin = "preexisting-worse"
			}
			isGating := attrs["gating"] == "1" || strings.EqualFold(attrs["gating"], "true")
			if isGating {
				gatingRows++
			}
			regressions = append(regressions, rwRegression{
				Kind:   attrs["kind"],
				Sym:    firstAttr(attrs, "sym", "members"),
				File:   firstAttr(attrs, "p", "file", "path"),
				Was:    attrs["was"],
				Now:    attrs["now"],
				Sev:    sev,
				Origin: origin,
				Gating: isGating,
			})
		}
	}

	if !sawRootGating {
		if gatingRows > 0 {
			gating = gatingRows
		} else if exitCode == 2 {
			gating = len(regressions)
		}
	}
	return gating, regressions
}

func capRegressions(regs []rwRegression, limit int) ([]any, bool) {
	if len(regs) == 0 || limit <= 0 {
		return []any{}, len(regs) > 0 && limit <= 0
	}
	if len(regs) <= limit {
		out := make([]any, len(regs))
		for i, r := range regs {
			out[i] = r.toObject()
		}
		return out, false
	}
	out := make([]any, 0, limit)
	for _, r := range regs {
		if r.Gating {
			out = append(out, r.toObject())
			if len(out) >= limit {
				return out, true
			}
		}
	}
	for _, r := range regs {
		if !r.Gating {
			out = append(out, r.toObject())
			if len(out) >= limit {
				return out, true
			}
		}
	}
	return out, true
}

func classifyQualityDelta(exitCode, gating int) (status string, partial bool) {
	switch {
	case exitCode == 6:
		return "partial", true
	case exitCode == 2 || gating > 0:
		return "gating_regressions", false
	case exitCode == 0 && gating == 0:
		return "ok", false
	default:
		return "error", false
	}
}

// lib.rw.check(dir = ".", symbols?)
func (r *Runtime) opRWCheck(v *vm.VM, args []value.Value) (value.Value, error) {
	runner, err := r.requireRipwire()
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	dir := "."
	if len(args) >= 1 && args[0].IsString() {
		dir = v.Arena().ReadString(args[0].RefOffset())
	}
	var symbols []string
	truncated := false
	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
		if args[1].IsString() {
			if s := strings.TrimSpace(v.Arena().ReadString(args[1].RefOffset())); s != "" {
				symbols = []string{s}
			}
		} else {
			raw, err := r.toGo(v, args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if arr, ok := raw.([]any); ok {
				if len(arr) > r.cfg.MaxFiles {
					arr = arr[:r.cfg.MaxFiles]
					truncated = true
				}
				for _, elem := range arr {
					symbols = append(symbols, fmt.Sprint(elem))
				}
			}
		}
	}

	resolved, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.CommandTimeout)
	defer cancel()
	stdout, stderr, runErr := runner.RunRipwire(ctx, resolved, []string{"--quality-delta", "--legend=compact"})
	exitCode := ripwireExitCode(runErr)
	cleaned := r.clampOutput(stripRipwireLegend(stdout))
	if cleaned == "" && stderr != "" {
		cleaned = r.clampOutput(strings.TrimSpace(stderr))
	}
	gating, allRegs := parseQualityDelta(cleaned, exitCode)
	status, partial := classifyQualityDelta(exitCode, gating)
	regressions, regsTrunc := capRegressions(allRegs, 20)
	if regsTrunc {
		truncated = true
	}

	allChecksOK := true
	checks := make([]any, 0, len(symbols))
	for _, sym := range symbols {
		if ctx.Err() != nil {
			return value.Undefined(), v.ThrowError(ctx.Err().Error())
		}
		ecOut, ecErrOut, ecErr := runner.RunRipwire(ctx, resolved, []string{"--edit-check=" + sym})
		ecOK := ecErr == nil
		if !ecOK {
			allChecksOK = false
		}
		outStr := r.clampOutput(stripRipwireLegend(ecOut))
		if outStr == "" && ecErrOut != "" {
			outStr = r.clampOutput(strings.TrimSpace(ecErrOut))
		}
		checks = append(checks, host.OrderedObject{
			{Key: "symbol", Value: sym},
			{Key: "ok", Value: ecOK},
			{Key: "output", Value: outStr},
		})
	}

	okFlag := exitCode == 0 && gating == 0 && allChecksOK

	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "ok", Value: okFlag},
		{Key: "status", Value: status},
		{Key: "partial", Value: partial},
		{Key: "exitCode", Value: exitCode},
		{Key: "gating", Value: gating},
		{Key: "regressions", Value: regressions},
		{Key: "truncated", Value: truncated},
		{Key: "output", Value: cleaned},
		{Key: "checks", Value: checks},
	})
}

// lib.rw.open(task, dir = ".", opts?)
// opts: { top?: number (default 3), maxLines?: number (default 80) }
func (r *Runtime) opRWOpen(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.rw.open(task, dir?, opts?) requires a task string")
	}
	task := v.Arena().ReadString(args[0].RefOffset())
	dir := "."
	top := 3
	maxLines := 80

	if len(args) >= 2 && args[1].IsString() {
		dir = v.Arena().ReadString(args[1].RefOffset())
	}
	if len(args) >= 3 && args[2].IsObject() {
		opts, err := r.toGo(v, args[2])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
			if n, ok := optInt(m, "top"); ok && n > 0 {
				top = n
			}
			if n, ok := optInt(m, "maxLines"); ok && n > 0 {
				maxLines = n
			}
		}
	}
	if top > r.cfg.MaxFiles {
		top = r.cfg.MaxFiles
	}

	located, syms, err := r.rwLocateDir(task, dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	resolvedDir, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	slices := make([]any, 0, min(top, len(syms)))
	totalBytes := 0
	for _, sym := range syms {
		if len(slices) >= top {
			break
		}
		// Resolve symbol file relative to dir (or workspace root if already workspace-relative).
		targetPath := sym.File
		if !filepath.IsAbs(targetPath) && dir != "." && dir != "" {
			candidate := filepath.Join(resolvedDir, targetPath)
			if rel, rerr := filepath.Rel(r.resolvedRoot, candidate); rerr == nil {
				targetPath = rel
			}
		}
		start := sym.Line
		if start < 1 {
			start = 1
		}
		end := sym.EndLine
		if end < start {
			end = start + maxLines - 1
		}
		if end-start+1 > maxLines {
			end = start + maxLines - 1
		}
		sl, slErr := r.readLineSlice(v, targetPath, start, end, true)
		if slErr != nil {
			if isFuelError(slErr) {
				return value.Undefined(), slErr
			}
			continue
		}
		sl["name"] = sym.Name
		if content, ok := sl["content"].(string); ok {
			if totalBytes+len(content) > r.cfg.MaxBytes {
				remain := r.cfg.MaxBytes - totalBytes
				if remain <= 0 {
					break
				}
				sl["content"] = truncateText(content, remain, remain, "\n... [truncated]")
				sl["truncated"] = true
				totalBytes = r.cfg.MaxBytes
				slices = append(slices, sl)
				break
			}
			totalBytes += len(content)
		}
		slices = append(slices, sl)
	}

	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolvedDir)},
		{Key: "task", Value: task},
		{Key: "located", Value: located},
		{Key: "slices", Value: slices},
	})
}

func validateRipwireToken(kind, s string) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("%s must not be empty", kind)
	}
	if strings.ContainsRune(s, 0) {
		return fmt.Errorf("%s contains NUL byte", kind)
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("%s must not start with '-'", kind)
	}
	return nil
}

// lib.rw.inspect(symbol, dir?, opts?)
func (r *Runtime) opRWInspect(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.rw.inspect(symbol, dir?, opts?) requires a symbol string")
	}
	symbol := v.Arena().ReadString(args[0].RefOffset())
	if err := validateRipwireToken("symbol", symbol); err != nil {
		return value.Undefined(), v.ThrowTypeError(err.Error())
	}
	dir := "."
	if len(args) >= 2 && args[1].IsString() {
		dir = v.Arena().ReadString(args[1].RefOffset())
	}
	runner, err := r.requireRipwire()
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	stdout, stderr, runErr := runner.RunRipwire(context.Background(), resolved, []string{"--expand=" + symbol})
	if runErr != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = runErr.Error()
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire inspect failed: %s", msg))
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "symbol", Value: symbol},
		{Key: "output", Value: r.clampOutput(stripRipwireLegend(stdout))},
	})
}

// lib.rw.connect(symbols, dir?, opts?) or lib.rw.connect(a, b, dir?, opts?)
func (r *Runtime) opRWConnect(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.rw.connect requires symbols")
	}
	symbols, dir, err := parseConnectArgs(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	runner, err := r.requireRipwire()
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	stdout, stderr, runErr := runner.RunRipwire(context.Background(), resolved, []string{"--connect=" + strings.Join(symbols, ",")})
	if runErr != nil {
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire connect failed: %s", ripwireErrMsg(stderr, runErr)))
	}
	symsAny := make([]any, len(symbols))
	for i, s := range symbols {
		symsAny[i] = s
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "symbols", Value: symsAny},
		{Key: "path", Value: r.relSlash(resolved)},
		{Key: "output", Value: r.clampOutput(stripRipwireLegend(stdout))},
	})
}

func parseConnectArgs(v *vm.VM, args []value.Value) ([]string, string, error) {
	elems, ok, err := jsArrayElems(v, args[0], 1024)
	if err != nil {
		if errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrInterrupted) {
			return nil, "", err
		}
		return nil, "", v.ThrowError(err.Error())
	}
	if ok {
		return parseConnectArrayArgs(v, elems, args[1:])
	}
	if len(args) < 2 || !args[0].IsString() || !args[1].IsString() {
		return nil, "", v.ThrowTypeError("lib.rw.connect requires a symbol array (2..16) or (a, b, dir?, opts?)")
	}
	a := v.Arena().ReadString(args[0].RefOffset())
	b := v.Arena().ReadString(args[1].RefOffset())
	if err := validateConnectSymbols([]string{a, b}); err != nil {
		return nil, "", v.ThrowTypeError(err.Error())
	}
	dir := "."
	if len(args) >= 3 && args[2].IsString() {
		dir = v.Arena().ReadString(args[2].RefOffset())
	}
	return []string{a, b}, dir, nil
}

func parseConnectArrayArgs(v *vm.VM, elems, rest []value.Value) ([]string, string, error) {
	if len(elems) < 2 || len(elems) > 16 {
		return nil, "", v.ThrowTypeError("lib.rw.connect(symbols) requires 2 to 16 symbol names")
	}
	symbols := make([]string, len(elems))
	for i, el := range elems {
		if !el.IsString() {
			return nil, "", v.ThrowTypeError("lib.rw.connect symbols must be strings")
		}
		symbols[i] = v.Arena().ReadString(el.RefOffset())
	}
	if err := validateConnectSymbols(symbols); err != nil {
		return nil, "", v.ThrowTypeError(err.Error())
	}
	dir := "."
	if len(rest) >= 1 && rest[0].IsString() {
		dir = v.Arena().ReadString(rest[0].RefOffset())
	}
	return symbols, dir, nil
}

func validateConnectSymbols(symbols []string) error {
	for _, s := range symbols {
		if err := validateRipwireToken("symbol", s); err != nil {
			return err
		}
	}
	return nil
}

func ripwireErrMsg(stderr string, err error) string {
	if msg := strings.TrimSpace(stderr); msg != "" {
		return msg
	}
	return err.Error()
}

// lib.rw.multiCheck(dirs, opts?)
func (r *Runtime) opRWMultiCheck(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.rw.multiCheck(dirs[], opts?) requires an array of directories")
	}
	elems, ok, err := jsArrayElems(v, args[0], max(r.cfg.MaxFiles, 1024))
	if err != nil {
		if errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrInterrupted) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.rw.multiCheck(dirs[], opts?) requires an array of directories")
	}
	verbose := false
	if len(args) >= 2 && args[1].IsObject() {
		m, optErr := r.optsMap(v, args[1])
		if optErr != nil {
			return value.Undefined(), optErr
		}
		if b, ok := optBool(m, "verbose"); ok {
			verbose = b
		}
	}
	runner, err := r.requireRipwire()
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	resolvedDirs, err := r.resolveMultiCheckDirs(v, elems)
	if err != nil {
		return value.Undefined(), err
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.CommandTimeout)
	defer cancel()
	results := make([]any, 0, len(resolvedDirs))
	for _, resolved := range resolvedDirs {
		if ctx.Err() != nil {
			return value.Undefined(), v.ThrowError(ctx.Err().Error())
		}
		results = append(results, r.runMultiCheckItem(ctx, runner, resolved, verbose))
	}
	return r.toValue(v, results)
}

func (r *Runtime) resolveMultiCheckDirs(v *vm.VM, elems []value.Value) ([]string, error) {
	// Resolve every directory first so a sandbox escape anywhere in the batch
	// fails the entire call closed, even beyond the MaxFiles cap.
	resolvedDirs := make([]string, 0, len(elems))
	for _, el := range elems {
		if !el.IsString() {
			return nil, v.ThrowTypeError("lib.rw.multiCheck directories must be strings")
		}
		dir := v.Arena().ReadString(el.RefOffset())
		resolved, err := r.resolvePath(dir)
		if err != nil {
			return nil, v.ThrowError(err.Error())
		}
		resolvedDirs = append(resolvedDirs, resolved)
	}
	if len(resolvedDirs) > r.cfg.MaxFiles {
		resolvedDirs = resolvedDirs[:r.cfg.MaxFiles]
	}
	return resolvedDirs, nil
}

func (r *Runtime) runMultiCheckItem(ctx context.Context, runner RipwireRunner, resolved string, verbose bool) host.OrderedObject {
	stdout, stderr, runErr := runner.RunRipwire(ctx, resolved, []string{"--quality-delta", "--legend=compact"})
	exitCode := ripwireExitCode(runErr)
	cleaned := r.clampOutput(stripRipwireLegend(stdout))
	if cleaned == "" && stderr != "" {
		cleaned = r.clampOutput(strings.TrimSpace(stderr))
	}
	gating, allRegs := parseQualityDelta(cleaned, exitCode)
	status, partial := classifyQualityDelta(exitCode, gating)
	okFlag := exitCode == 0 && gating == 0

	item := host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "ok", Value: okFlag},
		{Key: "status", Value: status},
		{Key: "partial", Value: partial},
		{Key: "exitCode", Value: exitCode},
		{Key: "gating", Value: gating},
		{Key: "regressionsCount", Value: len(allRegs)},
	}
	if gating > 0 && len(allRegs) > 0 {
		regs, _ := capRegressions(allRegs, 10)
		item = append(item, host.KV{Key: "regressions", Value: regs})
	}
	if verbose {
		item = append(item, host.KV{Key: "output", Value: cleaned})
	} else if status == "error" && cleaned != "" {
		item = append(item, host.KV{Key: "output", Value: truncateText(cleaned, 500, 500, "...")})
	}
	if status == "error" && runErr != nil {
		item = append(item, host.KV{Key: "error", Value: ripwireErrMsg(stderr, runErr)})
	}
	return item
}
