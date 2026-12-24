package libops

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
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

func (r *Runtime) runRipwireMetered(v *vm.VM, ctx context.Context, runner RipwireRunner, dir string, args []string) (string, string, error) {
	if v != nil {
		if err := v.ChargeFuel(subprocessFuelCost); err != nil {
			return "", "", err
		}
	}
	return runner.RunRipwire(ctx, dir, args)
}

func (r *Runtime) requireRipwire() (RipwireRunner, error) {
	if r.ripwireRunner == nil {
		return nil, fmt.Errorf("%w: lib.rw is disabled (set Config.AllowRipwire or Config.RipwireRunner)", ErrDisabled)
	}
	return r.ripwireRunner, nil
}

var (
	ripwireRegexOnce    sync.Once
	reXMLLegendBlock    *regexp.Regexp
	reXMLComment        *regexp.Regexp
	reMultiBlank        *regexp.Regexp
	reRipwireLineSuffix *regexp.Regexp
)

func initRipwireRegexes() {
	ripwireRegexOnce.Do(func() {
		reXMLLegendBlock = regexp.MustCompile(`(?is)<(legend|help|key)\b[^>]*>.*?</(?:legend|help|key)>`)
		reXMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)
		reMultiBlank = regexp.MustCompile(`\n{3,}`)
		reRipwireLineSuffix = regexp.MustCompile(`:\d+(?:[:\-]\d+)*(?::.*)?$`)
	})
}

func stripRipwireLineSuffix(p string) string {
	initRipwireRegexes()
	return reRipwireLineSuffix.ReplaceAllString(p, "")
}

func isWebURL(p string) bool {
	lower := strings.ToLower(p)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func normalizeNonWebURL(p string) (string, bool) {
	schemeIdx := strings.Index(p, "://")
	if schemeIdx <= 0 || isWebURL(p) {
		return "", false
	}
	scheme := p[:schemeIdx]
	if strings.ContainsAny(scheme, "/\\?# \t:") {
		return "", false
	}
	rest := p[schemeIdx+len("://"):]
	if q := strings.IndexAny(rest, "?#"); q >= 0 {
		rest = rest[:q]
	}
	if strings.ContainsRune(rest, '%') {
		if unescaped, err := url.PathUnescape(rest); err == nil {
			rest = unescaped
		}
	}
	rest = strings.ReplaceAll(rest, "\\", "/")
	if !strings.HasPrefix(rest, "/") {
		if idx := strings.IndexByte(rest, '/'); idx > 0 {
			host := rest[:idx]
			if !isBlockedSecretDir(host) && !isBlockedSecretName(host) {
				rest = rest[idx:]
			}
		}
	}
	rest = stripRipwireLineSuffix(rest)
	return rest, true
}

func isBlockedRipwirePath(raw, baseRelDir string) bool {
	p := strings.TrimSpace(raw)
	p = strings.Trim(p, `"'`)
	if p == "" || isWebURL(p) {
		return false
	}
	if urlPath, ok := normalizeNonWebURL(p); ok {
		if urlPath == "" {
			return false
		}
		p = urlPath
	}
	p = stripRipwireLineSuffix(p)
	p = strings.ReplaceAll(p, "\\", "/")
	if isBlockedSecretRelPath(p) {
		return true
	}
	if baseRelDir != "" && baseRelDir != "." && !strings.HasPrefix(p, "/") {
		if isBlockedSecretRelPath(baseRelDir + "/" + p) {
			return true
		}
	}
	return false
}

func hasBlockedRipwirePathAttr(attrs []xml.Attr, baseRelDir string) bool {
	for _, a := range attrs {
		if isBlockedRipwirePath(a.Value, baseRelDir) {
			return true
		}
		for line := range strings.SplitSeq(a.Value, "\n") {
			if lineShouldBeFiltered(line, baseRelDir) {
				return true
			}
		}
	}
	return false
}

// filterRipwireOutput omits XML elements and plain-text lines referencing blocked secret paths.
func filterRipwireOutput(cleaned, baseRelDir string) string {
	if strings.TrimSpace(cleaned) == "" {
		return cleaned
	}
	initRipwireRegexes()
	if xmlFiltered, ok := filterRipwireXML(cleaned, baseRelDir); ok {
		res := reMultiBlank.ReplaceAllString(xmlFiltered, "\n\n")
		return strings.TrimSpace(res)
	}
	res := filterRipwireTextLines(cleaned, baseRelDir)
	res = reMultiBlank.ReplaceAllString(res, "\n\n")
	return strings.TrimSpace(res)
}

func filterRipwireXML(cleaned, baseRelDir string) (string, bool) {
	dec := xml.NewDecoder(strings.NewReader(cleaned))
	dec.Strict = true

	var buf strings.Builder
	enc := xml.NewEncoder(&buf)

	skipDepth := 0
	sawElement := false
	filteredAny := false
	var pendingText strings.Builder
	hasPendingText := false

	flushText := func() error {
		if !hasPendingText {
			return nil
		}
		rawText := pendingText.String()
		pendingText.Reset()
		hasPendingText = false
		filtText := filterRipwireTextLines(rawText, baseRelDir)
		if filtText != rawText {
			filteredAny = true
		}
		return enc.EncodeToken(xml.CharData(filtText))
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", false
		}
		if cd, ok := tok.(xml.CharData); ok {
			if skipDepth == 0 {
				pendingText.Write(cd)
				hasPendingText = true
			}
			continue
		}
		if err := flushText(); err != nil {
			return "", false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			sawElement = true
			if skipDepth > 0 {
				skipDepth++
				continue
			}
			if hasBlockedRipwirePathAttr(t.Attr, baseRelDir) {
				skipDepth = 1
				filteredAny = true
				continue
			}
			if err := enc.EncodeToken(t); err != nil {
				return "", false
			}
		case xml.EndElement:
			if skipDepth > 0 {
				skipDepth--
				continue
			}
			if err := enc.EncodeToken(t); err != nil {
				return "", false
			}
		case xml.ProcInst, xml.Directive, xml.Comment:
			if skipDepth > 0 {
				continue
			}
			if shouldDropXMLMetaToken(t, baseRelDir) {
				filteredAny = true
				continue
			}
			if err := enc.EncodeToken(t); err != nil {
				return "", false
			}
		default:
			if skipDepth > 0 {
				continue
			}
			if err := enc.EncodeToken(t); err != nil {
				return "", false
			}
		}
	}
	if err := flushText(); err != nil {
		return "", false
	}

	if !sawElement {
		return "", false
	}
	if !filteredAny {
		return cleaned, true
	}
	if err := enc.Flush(); err != nil {
		return "", false
	}
	return buf.String(), true
}

func shouldDropXMLMetaToken(tok xml.Token, baseRelDir string) bool {
	var text string
	switch t := tok.(type) {
	case xml.ProcInst:
		text = strings.TrimSpace(t.Target + " " + string(t.Inst))
	case xml.Directive:
		text = string(t)
	case xml.Comment:
		text = string(t)
	default:
		return false
	}
	return text != "" && filterRipwireTextLines(text, baseRelDir) != text
}

func filterRipwireTextLines(s, baseRelDir string) string {
	lines := strings.Split(s, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if lineShouldBeFiltered(line, baseRelDir) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func lineShouldBeFiltered(line, baseRelDir string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}

	lead := trimmed
	for _, prefix := range []string{"### ", "## ", "# ", "- ", "* "} {
		if strings.HasPrefix(lead, prefix) {
			lead = strings.TrimSpace(strings.TrimPrefix(lead, prefix))
			break
		}
	}
	if lead != "" {
		if idx := strings.IndexByte(lead, ':'); idx > 0 {
			cand := strings.TrimSpace(lead[:idx])
			if !strings.ContainsAny(cand, " \t") && isBlockedRipwirePath(cand, baseRelDir) {
				return true
			}
		}
		if idx := strings.Index(lead, " ("); idx > 0 {
			cand := strings.TrimSpace(lead[:idx])
			if !strings.ContainsAny(cand, " \t") && isBlockedRipwirePath(cand, baseRelDir) {
				return true
			}
		}
		if !strings.ContainsAny(lead, " \t") && isBlockedRipwirePath(lead, baseRelDir) {
			return true
		}
	}

	tokens := strings.FieldsFunc(trimmed, func(r rune) bool {
		switch r {
		case ' ', '\t', '"', '\'', '`', '(', ')', '[', ']', '{', '}', '<', '>', ',', ';', '=':
			return true
		default:
			return false
		}
	})
	prevKey := ""
	for _, rawTok := range tokens {
		tok := strings.Trim(rawTok, ":")
		if tok == "" {
			prevKey = ""
			continue
		}
		cands := ripwireTokenCandidates(tok)
		for _, cand := range cands {
			if isBlockedRipwirePath(cand, baseRelDir) && looksLikePathOrSecretFilename(cand, prevKey) {
				return true
			}
		}
		prevKey = strings.ToLower(tok)
	}
	return false
}

func ripwireTokenCandidates(tok string) []string {
	lower := strings.ToLower(tok)
	if schemeIdx := strings.Index(lower, "://"); schemeIdx >= 0 {
		scheme := lower[:schemeIdx]
		prefix := ""
		if colon := strings.LastIndexByte(scheme, ':'); colon >= 0 {
			prefix = tok[:colon]
			scheme = scheme[colon+1:]
		}
		urlPart := tok
		if prefix != "" {
			urlPart = tok[len(prefix)+1:]
		}
		var cands []string
		if prefix != "" && strings.ContainsAny(prefix, `/\.`) {
			cands = append(cands, prefix)
		}
		if scheme == "" || isWebURL(urlPart) {
			return cands
		}
		cands = append(cands, urlPart)
		if norm, ok := normalizeNonWebURL(urlPart); ok && norm != "" {
			cands = append(cands, norm)
		}
		return cands
	}
	cands := []string{tok}
	if idx := strings.IndexByte(tok, ':'); idx > 0 {
		cands = append(cands, tok[:idx])
	}
	return cands
}

func looksLikePathOrSecretFilename(cand, prevKey string) bool {
	if strings.ContainsAny(cand, `/\`) || strings.Contains(cand, ".") {
		return true
	}
	lower := strings.ToLower(cand)
	for _, prefix := range []string{"id_rsa", "id_ed25519", "id_dsa", "id_ecdsa"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	switch prevKey {
	case "file", "filepath", "filename", "path", "p", "rel", "relpath",
		"src", "dst", "from", "to", "target", "source", "dir", "href", "uri", "url":
		return true
	}
	return false
}

func (r *Runtime) cleanRipwireOutput(raw, resolvedDir string) string {
	stripped := stripRipwireLegend(raw)
	filtered := filterRipwireOutput(stripped, r.relSlash(resolvedDir))
	return r.clampOutput(filtered)
}

// stripRipwireLegend removes verbose XML legend/help/key blocks and comments
// emitted by ripwire so agent scripts get compact, token-efficient output.
func stripRipwireLegend(raw string) string {
	initRipwireRegexes()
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

func xmlAttrMap(raw []xml.Attr) map[string]string {
	attrs := make(map[string]string, len(raw))
	for _, a := range raw {
		attrs[strings.ToLower(a.Name.Local)] = a.Value
	}
	return attrs
}

func attrOrDefault(m map[string]string, key, def string) string {
	if v := m[key]; v != "" {
		return v
	}
	return def
}

// parseRipwireSymbols extracts file/symbol line ranges from ripwire XML output.
// Supports both terse (<f p="..."><s n="..." l="10" e="25"/></f>) and verbose
// (<file path="..."><sym name="..." line="10" endLine="25"/></file>) attributes.
func parseRipwireSymbols(raw, baseRelDir string) []rwSymbol {
	dec := xml.NewDecoder(strings.NewReader(raw))
	dec.Strict = false
	var syms []rwSymbol
	var curFile string
	curFileBlocked := false

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch strings.ToLower(t.Name.Local) {
			case "f", "file":
				if p := firstAttr(xmlAttrMap(t.Attr), "p", "path", "file"); p != "" {
					curFileBlocked = isBlockedRipwirePath(p, baseRelDir)
					if curFileBlocked {
						curFile = ""
					} else {
						curFile = p
					}
				}
			case "s", "sym", "symbol", "hit", "match":
				if sym, ok := parseRipwireSymbolElem(xmlAttrMap(t.Attr), baseRelDir, curFile, curFileBlocked); ok {
					syms = append(syms, sym)
				}
			}
		case xml.EndElement:
			tag := strings.ToLower(t.Name.Local)
			if tag == "f" || tag == "file" {
				curFile = ""
				curFileBlocked = false
			}
		}
	}
	return syms
}

func parseRipwireSymbolElem(attrs map[string]string, baseRelDir, curFile string, curFileBlocked bool) (rwSymbol, bool) {
	file := firstAttr(attrs, "file", "path", "p")
	if file == "" {
		if curFileBlocked {
			return rwSymbol{}, false
		}
		file = curFile
	}
	if file == "" || isBlockedRipwirePath(file, baseRelDir) {
		return rwSymbol{}, false
	}
	name := firstAttr(attrs, "n", "name", "sym", "symbol")
	line, endLine := parseLineAttrs(attrs)
	if line <= 0 && name == "" {
		return rwSymbol{}, false
	}
	return rwSymbol{
		File:    file,
		Name:    name,
		Line:    line,
		EndLine: endLine,
	}, true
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
	stdout, stderr, err := r.runRipwireMetered(v, context.Background(), runner, resolved, rwArgs)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire orient failed: %s", msg))
	}

	cleaned := r.cleanRipwireOutput(stdout, resolved)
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
	res, _, err := r.rwLocateDir(v, task, dir)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}
	return r.toValue(v, res)
}

func (r *Runtime) rwLocateDir(v *vm.VM, task, dir string) (host.OrderedObject, []rwSymbol, error) {
	runner, err := r.requireRipwire()
	if err != nil {
		return nil, nil, err
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return nil, nil, err
	}
	stdout, stderr, err := r.runRipwireMetered(v, context.Background(), runner, resolved, []string{"--for=" + task, "--signatures-only"})
	if err != nil {
		if isFuelError(err) {
			return nil, nil, err
		}
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, nil, fmt.Errorf("ripwire locate failed: %s", msg)
	}
	cleaned := r.cleanRipwireOutput(stdout, resolved)
	syms := parseRipwireSymbols(cleaned, r.relSlash(resolved))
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
	stdout, stderr, err := r.runRipwireMetered(v, context.Background(), runner, resolved, []string{"--grep=" + query})
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire grep failed: %s", msg))
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "query", Value: query},
		{Key: "output", Value: r.cleanRipwireOutput(stdout, resolved)},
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
	stdout, stderr, err := r.runRipwireMetered(v, context.Background(), runner, resolved, []string{"--impact=" + sym})
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire blast failed: %s", msg))
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "symbol", Value: sym},
		{Key: "output", Value: r.cleanRipwireOutput(stdout, resolved)},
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

type qualityDeltaState struct {
	sawTopLevel   bool
	sawDeltaRoot  bool
	inDelta       bool
	deltaDepth    int
	sawRootGating bool
	gating        int
	gatingRows    int
	stack         []string
	regressions   []rwRegression
}

func parseDeltaRootGating(attrs map[string]string) (int, bool) {
	gStr, ok := attrs["gating"]
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(gStr))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func parseDeltaRegression(attrs map[string]string, baseRelDir string) (rwRegression, bool) {
	file := firstAttr(attrs, "p", "file", "path")
	if isBlockedRipwirePath(file, baseRelDir) {
		return rwRegression{}, false
	}
	return rwRegression{
		Kind:   attrs["kind"],
		Sym:    firstAttr(attrs, "sym", "members"),
		File:   file,
		Was:    attrs["was"],
		Now:    attrs["now"],
		Sev:    attrOrDefault(attrs, "sev", "major"),
		Origin: attrOrDefault(attrs, "origin", "preexisting-worse"),
		Gating: attrs["gating"] == "1" || strings.EqualFold(attrs["gating"], "true"),
	}, true
}

func (s *qualityDeltaState) enterStart(t xml.StartElement, baseRelDir string) bool {
	tag := strings.ToLower(t.Name.Local)
	if len(s.stack) == 0 {
		if s.sawTopLevel {
			// Reject multiple top-level elements (e.g. trailing forged <r/>).
			return false
		}
		s.sawTopLevel = true
	}
	attrs := xmlAttrMap(t.Attr)
	switch tag {
	case "quality-delta", "quality_delta", "delta":
		if !s.sawDeltaRoot && (len(s.stack) == 0 || (len(s.stack) == 1 && s.stack[0] == "rw")) {
			s.sawDeltaRoot = true
			s.inDelta = true
			s.deltaDepth = len(s.stack) + 1
			s.gating, s.sawRootGating = parseDeltaRootGating(attrs)
		}
	case "r":
		if s.inDelta && len(s.stack) == s.deltaDepth {
			if reg, ok := parseDeltaRegression(attrs, baseRelDir); ok {
				if reg.Gating {
					s.gatingRows++
				}
				s.regressions = append(s.regressions, reg)
			}
		}
	}
	s.stack = append(s.stack, tag)
	return true
}

func (s *qualityDeltaState) exitEnd() {
	if len(s.stack) > 0 {
		s.stack = s.stack[:len(s.stack)-1]
	}
	if len(s.stack) < s.deltaDepth {
		s.inDelta = false
	}
}

func (s *qualityDeltaState) resolvedGating(exitCode int) int {
	if s.sawRootGating {
		return s.gating
	}
	if s.gatingRows > 0 {
		return s.gatingRows
	}
	if exitCode == 2 {
		return len(s.regressions)
	}
	return 0
}

func parseQualityDelta(cleaned, baseRelDir string, exitCode int) (gating int, regressions []rwRegression) {
	dec := xml.NewDecoder(strings.NewReader(cleaned))
	dec.Strict = true
	var st qualityDeltaState

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			// Strict XML requirement: reject malformed/unclosed XML rather than accepting partial tags.
			return 0, nil
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if !st.enterStart(t, baseRelDir) {
				return 0, nil
			}
		case xml.EndElement:
			st.exitEnd()
		}
	}
	if !st.sawDeltaRoot {
		return 0, nil
	}
	return st.resolvedGating(exitCode), st.regressions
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

func (r *Runtime) cleanRipwireWithStderr(resolved, baseRelDir, stdout, stderr string) string {
	cleaned := r.cleanRipwireOutput(stdout, resolved)
	if cleaned == "" && stderr != "" {
		cleaned = r.clampOutput(filterRipwireOutput(strings.TrimSpace(stderr), baseRelDir))
	}
	return cleaned
}

func (r *Runtime) parseCheckSymbols(v *vm.VM, args []value.Value) ([]string, bool, error) {
	if len(args) < 2 || args[1].IsUndefined() || args[1].IsNull() {
		return nil, false, nil
	}
	if args[1].IsString() {
		s := strings.TrimSpace(v.Arena().ReadString(args[1].RefOffset()))
		if s == "" {
			return nil, false, nil
		}
		if err := v.ChargeFuel(1); err != nil {
			return nil, false, err
		}
		return []string{s}, false, nil
	}
	elems, capped, isArr, err := jsArrayElemsCapped(v, args[1], r.cfg.MaxFiles)
	if err != nil {
		if isFuelError(err) {
			return nil, false, err
		}
		return nil, false, v.ThrowError(err.Error())
	}
	if !isArr {
		return nil, false, nil
	}
	symbols := make([]string, 0, len(elems))
	for _, elem := range elems {
		symbols = append(symbols, v.ToString(elem))
	}
	return symbols, capped, nil
}

func (r *Runtime) runEditChecks(v *vm.VM, ctx context.Context, runner RipwireRunner, resolved, baseRelDir string, symbols []string) ([]any, bool, error) {
	allOK := true
	checks := make([]any, 0, len(symbols))
	for _, sym := range symbols {
		if ctx.Err() != nil {
			return nil, false, v.ThrowError(ctx.Err().Error())
		}
		ecOut, ecErrOut, ecErr := r.runRipwireMetered(v, ctx, runner, resolved, []string{"--edit-check=" + sym})
		if isFuelError(ecErr) {
			return nil, false, ecErr
		}
		ecOK := ecErr == nil
		if !ecOK {
			allOK = false
		}
		checks = append(checks, host.OrderedObject{
			{Key: "symbol", Value: sym},
			{Key: "ok", Value: ecOK},
			{Key: "output", Value: r.cleanRipwireWithStderr(resolved, baseRelDir, ecOut, ecErrOut)},
		})
	}
	return checks, allOK, nil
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
	symbols, truncated, err := r.parseCheckSymbols(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.CommandTimeout)
	defer cancel()
	stdout, stderr, runErr := r.runRipwireMetered(v, ctx, runner, resolved, []string{"--quality-delta", "--legend=compact"})
	if isFuelError(runErr) {
		return value.Undefined(), runErr
	}
	exitCode := ripwireExitCode(runErr)
	baseRelDir := r.relSlash(resolved)
	cleaned := r.cleanRipwireWithStderr(resolved, baseRelDir, stdout, stderr)
	gating, allRegs := parseQualityDelta(cleaned, baseRelDir, exitCode)
	status, partial := classifyQualityDelta(exitCode, gating)
	regressions, regsTrunc := capRegressions(allRegs, 20)
	if regsTrunc {
		truncated = true
	}

	checks, allChecksOK, err := r.runEditChecks(v, ctx, runner, resolved, baseRelDir, symbols)
	if err != nil {
		return value.Undefined(), err
	}

	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: baseRelDir},
		{Key: "ok", Value: exitCode == 0 && gating == 0 && allChecksOK},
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

	located, syms, err := r.rwLocateDir(v, task, dir)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}

	resolvedDir, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	baseRelDir := r.relSlash(resolvedDir)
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
		if isBlockedRipwirePath(sym.File, baseRelDir) || isBlockedRipwirePath(targetPath, ".") {
			continue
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
	stdout, stderr, runErr := r.runRipwireMetered(v, context.Background(), runner, resolved, []string{"--expand=" + symbol})
	if runErr != nil {
		if isFuelError(runErr) {
			return value.Undefined(), runErr
		}
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = runErr.Error()
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire inspect failed: %s", msg))
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "symbol", Value: symbol},
		{Key: "output", Value: r.cleanRipwireOutput(stdout, resolved)},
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
	stdout, stderr, runErr := r.runRipwireMetered(v, context.Background(), runner, resolved, []string{"--connect=" + strings.Join(symbols, ",")})
	if runErr != nil {
		if isFuelError(runErr) {
			return value.Undefined(), runErr
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("ripwire connect failed: %s", ripwireErrMsg(stderr, runErr)))
	}
	symsAny := make([]any, len(symbols))
	for i, s := range symbols {
		symsAny[i] = s
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "symbols", Value: symsAny},
		{Key: "path", Value: r.relSlash(resolved)},
		{Key: "output", Value: r.cleanRipwireOutput(stdout, resolved)},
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
		item, itemErr := r.runMultiCheckItem(v, ctx, runner, resolved, verbose)
		if itemErr != nil {
			return value.Undefined(), itemErr
		}
		results = append(results, item)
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
		if err := v.ChargeFuel(1); err != nil {
			return nil, err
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

func (r *Runtime) runMultiCheckItem(v *vm.VM, ctx context.Context, runner RipwireRunner, resolved string, verbose bool) (host.OrderedObject, error) {
	stdout, stderr, runErr := r.runRipwireMetered(v, ctx, runner, resolved, []string{"--quality-delta", "--legend=compact"})
	if isFuelError(runErr) {
		return nil, runErr
	}
	exitCode := ripwireExitCode(runErr)
	baseRelDir := r.relSlash(resolved)
	cleaned := r.cleanRipwireWithStderr(resolved, baseRelDir, stdout, stderr)
	gating, allRegs := parseQualityDelta(cleaned, baseRelDir, exitCode)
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
	return item, nil
}
