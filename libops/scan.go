package libops

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

// jsArrayElems returns the raw arena Values of a JS array, preserving element
// identity (needed to keep RegExp values intact). Returns ok=false when val is
// not an array, or ErrLimitExceeded / ErrOutOfFuel if the array is sparse or
// exceeds maxElems.
func jsArrayElems(v *vm.VM, val value.Value, maxElems int) ([]value.Value, bool, error) {
	if !val.IsObject() {
		return nil, false, nil
	}
	a := v.Arena()
	off := val.RefOffset()
	if a.CellKindOf(off) != arena.KindArray {
		return nil, false, nil
	}
	if maxElems <= 0 {
		maxElems = 1024
	}
	n := a.ArrayLen(off)
	if uint64(n) > uint64(maxElems) {
		return nil, true, fmt.Errorf("%w: array length %d exceeds limit %d", ErrLimitExceeded, n, maxElems)
	}
	denseLen := a.ArrayDenseLen(off)
	if n > denseLen {
		return nil, true, fmt.Errorf("%w: sparse array length %d exceeds dense backing %d", ErrLimitExceeded, n, denseLen)
	}
	if n > 0 {
		if err := v.ChargeFuel(uint64(n)); err != nil {
			return nil, true, err
		}
	}
	out := make([]value.Value, 0, n)
	for i := uint32(0); i < n; i++ {
		out = append(out, a.ArrayGet(off, i))
	}
	return out, true, nil
}

// optsMap converts an optional opts object argument into a Go map.
func (r *Runtime) optsMap(v *vm.VM, val value.Value) (map[string]any, error) {
	if !val.IsObject() {
		return map[string]any{}, nil
	}
	gv, err := r.toGo(v, val)
	if err != nil {
		return nil, err
	}
	if m, ok := gv.(map[string]any); ok {
		return m, nil
	}
	return map[string]any{}, nil
}

// scanGlob walks patternOrDir (relative to cwd) and returns up to limit matched
// file paths, reporting whether additional matches existed.
func (r *Runtime) scanGlob(patternOrDir, cwd string, limit int) ([]string, bool, error) {
	if limit <= 0 {
		limit = r.cfg.MaxFiles
	}
	searchRoot, globPat, singleFile, err := r.resolveScanRoot(patternOrDir, cwd)
	if err != nil {
		return nil, false, err
	}
	if singleFile != "" {
		return []string{singleFile}, false, nil
	}
	return r.walkGlobMatches(searchRoot, globPat, limit)
}

func (r *Runtime) resolveScanRoot(patternOrDir, cwd string) (searchRoot, globPat, singleFile string, err error) {
	baseDir, err := r.resolvePath(cwd)
	if err != nil {
		return "", "", "", err
	}
	if hasGlobMeta(patternOrDir) {
		pat, err := r.validateGlobPattern(patternOrDir, cwd, baseDir)
		if err != nil {
			return "", "", "", err
		}
		return baseDir, pat, "", nil
	}
	target := joinScanCWD(patternOrDir, cwd)
	resolved, err := r.resolvePath(target)
	if err != nil {
		return "", "", "", err
	}
	info, err := r.workspaceStat(resolved)
	if err != nil {
		return "", "", "", err
	}
	if !info.IsDir() {
		return "", "", r.relSlash(resolved), nil
	}
	return resolved, "**/*", "", nil
}

func joinScanCWD(p, cwd string) string {
	if cwd != "." && cwd != "" && !filepath.IsAbs(p) {
		return filepath.Join(cwd, p)
	}
	return p
}

func (r *Runtime) walkGlobMatches(searchRoot, globPat string, limit int) ([]string, bool, error) {
	gm := compileGlobMatcher(globPat)
	results := make([]string, 0, min(limit, 64))
	truncated := false
	errLimit := errors.New("limit reached")
	walkErr := r.workspaceWalkDir(searchRoot, nil, func(path string, d fs.DirEntry, err error) error {
		return r.visitGlobEntry(searchRoot, gm, path, d, err, limit, &results, &truncated, errLimit)
	})
	if walkErr != nil && !errors.Is(walkErr, errLimit) {
		return nil, false, walkErr
	}
	sort.Strings(results)
	return results, truncated, nil
}

func (r *Runtime) visitGlobEntry(searchRoot string, gm globMatcher, path string, d fs.DirEntry, err error, limit int, results *[]string, truncated *bool, errLimit error) error {
	if err != nil || path == searchRoot {
		return nil
	}
	var relFromBase string
	if len(path) > len(searchRoot) && searchRoot != "/" && path[len(searchRoot)] == os.PathSeparator && strings.HasPrefix(path, searchRoot) {
		relFromBase = path[len(searchRoot)+1:]
	} else {
		var relErr error
		relFromBase, relErr = filepath.Rel(searchRoot, path)
		if relErr != nil {
			return nil
		}
	}
	if !d.IsDir() && !d.Type().IsRegular() {
		return nil
	}

	if d.IsDir() {
		if isDefaultSkippedDir(d.Name()) {
			return filepath.SkipDir
		}
		return nil
	}
	if !gm.match(filepath.ToSlash(relFromBase)) {
		return nil
	}
	relRoot := r.relSlash(path)
	if isBlockedSecretRelPath(relRoot) {
		return nil
	}
	if len(*results) >= limit {
		*truncated = true
		return errLimit
	}
	*results = append(*results, relRoot)
	return nil
}

func vWrapSandbox(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrSandboxEscape}, args...)...)
}

type pathCollector struct {
	seen      map[string]bool
	out       []string
	limit     int
	truncated bool
}

func (c *pathCollector) add(rel string) {
	if c.seen[rel] {
		return
	}
	if len(c.out) >= c.limit {
		c.truncated = true
		return
	}
	c.seen[rel] = true
	c.out = append(c.out, rel)
}

// collectPathInputs expands an explicit array of workspace-relative paths into
// a sorted, deduplicated, capped list of files. Every input path is confined
// fail-closed via resolvePath; a single escape aborts the whole call.
func (r *Runtime) collectPathInputs(v *vm.VM, elems []value.Value, cwd string, limit int) ([]string, bool, error) {
	if _, err := r.resolvePath(cwd); err != nil {
		return nil, false, err
	}
	col := &pathCollector{seen: make(map[string]bool), limit: limit}
	for _, el := range elems {
		resolved, isDir, err := r.resolveInputPath(v, el, cwd)
		if err != nil {
			return nil, false, err
		}
		if err := r.collectResolvedInput(col, resolved, isDir); err != nil {
			return nil, false, err
		}
	}
	sort.Strings(col.out)
	return col.out, col.truncated, nil
}

func (r *Runtime) resolveInputPath(v *vm.VM, el value.Value, cwd string) (string, bool, error) {
	if !el.IsString() {
		return "", false, v.ThrowTypeError("lib.scanFiles: path array must contain strings")
	}
	p := joinScanCWD(v.Arena().ReadString(el.RefOffset()), cwd)
	resolved, err := r.resolvePath(p)
	if err != nil {
		return "", false, err
	}
	info, err := r.workspaceStat(resolved)
	if err != nil {
		return "", false, err
	}
	return resolved, info.IsDir(), nil
}

func (r *Runtime) collectResolvedInput(col *pathCollector, resolved string, isDir bool) error {
	if !isDir {
		col.add(r.relSlash(resolved))
		return nil
	}
	// A single directory walk yields unique paths, so at most len(col.seen)
	// entries can overlap; col.limit+1 bounds traversal while guaranteeing
	// enough unseen files to fill col.limit and detect overflow.
	walkCap := max(1, col.limit+1)
	sub, tr, err := r.scanGlob(r.relSlash(resolved), ".", walkCap)
	if err != nil {
		return err
	}
	for _, f := range sub {
		col.add(f)
	}
	if tr {
		col.truncated = true
	}
	return nil
}

func (r *Runtime) scanFileEntries(relPaths []string, maxFiles, maxBytes, previewLines int) ([]any, int, bool, error) {
	entries := make([]any, 0, len(relPaths))
	truncated := false
	for _, rel := range relPaths {
		entry, ok, err := r.buildScanEntry(rel, maxBytes, previewLines)
		if err != nil {
			return nil, 0, false, err
		}
		if !ok {
			continue
		}
		if len(entries) >= maxFiles {
			truncated = true
			break
		}
		entries = append(entries, entry)
	}
	return entries, len(entries), truncated, nil
}

func (r *Runtime) buildScanEntry(rel string, maxBytes, previewLines int) (host.OrderedObject, bool, error) {
	resolved, err := r.resolvePath(rel)
	if err != nil {
		return nil, false, err
	}
	info, err := r.workspaceStat(resolved)
	if err != nil || info.IsDir() {
		return nil, false, nil
	}
	data, tr, _, rerr := r.readFileBounded(rel, maxBytes)
	if rerr != nil || tr || bytes.IndexByte(data, 0) >= 0 {
		return nil, false, nil
	}
	entry := host.OrderedObject{
		{Key: "path", Value: rel},
		{Key: "bytes", Value: int(info.Size())},
		{Key: "lines", Value: countDataLines(data)},
	}
	if previewLines > 0 && len(data) > 0 {
		lines := strings.Split(string(data), "\n")
		if len(lines) > previewLines {
			lines = lines[:previewLines]
		}
		entry = append(entry, host.KV{Key: "preview", Value: r.clampOutput(strings.Join(lines, "\n"))})
	}
	return entry, true, nil
}

func countDataLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

type scanOpts struct {
	cwd          string
	maxFiles     int
	maxBytes     int
	previewLines int
}

func (r *Runtime) parseScanOpts(v *vm.VM, args []value.Value, idx int) (scanOpts, error) {
	so := scanOpts{
		cwd:      ".",
		maxFiles: r.cfg.MaxFiles,
		maxBytes: r.cfg.MaxBytes,
	}
	if len(args) <= idx || !args[idx].IsObject() {
		return so, nil
	}
	opts, err := r.optsMap(v, args[idx])
	if err != nil {
		return scanOpts{}, err
	}
	if s, ok := optString(opts, "cwd"); ok && strings.TrimSpace(s) != "" {
		so.cwd = s
	}
	if n, ok := optInt(opts, "maxFiles"); ok && n > 0 && n < so.maxFiles {
		so.maxFiles = n
	}
	if n, ok := optInt(opts, "limit"); ok && n > 0 && n < so.maxFiles {
		so.maxFiles = n
	}
	if n, ok := optInt(opts, "maxBytes"); ok && n > 0 && n < so.maxBytes {
		so.maxBytes = n
	}
	if n, ok := optInt(opts, "previewLines"); ok && n > 0 {
		so.previewLines = n
	}
	return so, nil
}

func (r *Runtime) resolveScanTargets(v *vm.VM, targetVal value.Value, cwd string, maxFiles int, fnName string) ([]string, bool, error) {
	elems, ok, err := jsArrayElems(v, targetVal, max(maxFiles, 1024))
	if err != nil {
		if errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrInterrupted) {
			return nil, false, err
		}
		return nil, false, v.ThrowError(err.Error())
	}
	if ok {
		relPaths, truncated, err := r.collectPathInputs(v, elems, cwd, maxFiles)
		if err != nil {
			return nil, false, v.ThrowError(err.Error())
		}
		return relPaths, truncated, nil
	}
	if !targetVal.IsString() {
		return nil, false, v.ThrowTypeError(fnName + " expects a glob string or array of paths")
	}
	pat := v.Arena().ReadString(targetVal.RefOffset())
	files, tr, err := r.scanGlob(pat, cwd, maxFiles+1)
	if err != nil {
		return nil, false, v.ThrowError(err.Error())
	}
	truncated := tr
	if len(files) > maxFiles {
		files = files[:maxFiles]
		truncated = true
	}
	return files, truncated, nil
}

// lib.scanFiles(patternOrPaths, opts?)
// When opts is a plain object containing a `pattern` property (string or RegExp),
// executes a pure-Go declarative filter scan without JS callbacks, returning
// {scanned, matched, totalMatches, truncated, results: [{path, count, matches: [{line, text}]}]}.
// Otherwise preserves the metadata scan returning {files, totalFiles, truncated}.
func (r *Runtime) opScanFiles(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.scanFiles requires a glob pattern or path array")
	}
	if len(args) >= 2 && args[1].IsObject() {
		if patVal, ok := v.ObjectGet(args[1], "pattern"); ok && !patVal.IsUndefined() && !patVal.IsNull() {
			return r.opScanFilesDeclarative(v, args[0], args[1], patVal)
		}
	}
	so, err := r.parseScanOpts(v, args, 1)
	if err != nil {
		return value.Undefined(), err
	}
	relPaths, truncated, err := r.resolveScanTargets(v, args[0], so.cwd, so.maxFiles, "lib.scanFiles")
	if err != nil {
		return value.Undefined(), err
	}
	entries, total, flag, serr := r.scanFileEntries(relPaths, so.maxFiles, so.maxBytes, so.previewLines)
	if serr != nil {
		return value.Undefined(), v.ThrowError(serr.Error())
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "files", Value: entries},
		{Key: "totalFiles", Value: total},
		{Key: "truncated", Value: truncated || flag},
	})
}

type declarativeScanOpts struct {
	scanOpts
	maxMatches    int
	caseSensitive bool
	forceRegex    bool
}

func (r *Runtime) parseDeclarativeScanOpts(v *vm.VM, optsVal value.Value) declarativeScanOpts {
	d := declarativeScanOpts{
		scanOpts: scanOpts{
			cwd:      ".",
			maxFiles: r.cfg.MaxFiles,
			maxBytes: r.cfg.MaxBytes,
		},
		maxMatches:    r.cfg.MaxMatches,
		caseSensitive: true,
	}
	if s, ok := v.ObjectGet(optsVal, "cwd"); ok && s.IsString() {
		if trimmed := strings.TrimSpace(v.Arena().ReadString(s.RefOffset())); trimmed != "" {
			d.cwd = trimmed
		}
	}
	if n, ok := v.ObjectGet(optsVal, "maxFiles"); ok && n.IsNumber() {
		if iv := int(n.AsFloat64()); iv > 0 && iv < d.maxFiles {
			d.maxFiles = iv
		}
	}
	if n, ok := v.ObjectGet(optsVal, "limit"); ok && n.IsNumber() {
		if iv := int(n.AsFloat64()); iv > 0 && iv < d.maxFiles {
			d.maxFiles = iv
		}
	}
	if n, ok := v.ObjectGet(optsVal, "maxBytes"); ok && n.IsNumber() {
		if iv := int(n.AsFloat64()); iv > 0 && iv < d.maxBytes {
			d.maxBytes = iv
		}
	}
	if n, ok := v.ObjectGet(optsVal, "maxMatches"); ok && n.IsNumber() {
		if iv := int(n.AsFloat64()); iv > 0 && iv < d.maxMatches {
			d.maxMatches = iv
		}
	}
	if b, ok := v.ObjectGet(optsVal, "caseSensitive"); ok && b.IsBool() {
		d.caseSensitive = b.AsBool()
	}
	if b, ok := v.ObjectGet(optsVal, "regex"); ok && b.IsBool() {
		d.forceRegex = b.AsBool()
	}
	return d
}

func (r *Runtime) scanFileMatchingLines(data []byte, matchLine *textMatcher, remaining int) ([]any, bool) {
	text := string(data)
	var fileMatches []any
	lineNum := 0
	pos := 0
	for pos <= len(text) {
		lineNum++
		nl := strings.IndexByte(text[pos:], '\n')
		var line string
		if nl < 0 {
			line = text[pos:]
			pos = len(text) + 1
		} else {
			line = text[pos : pos+nl]
			pos += nl + 1
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 && pos > len(text) && len(data) > 0 && data[len(data)-1] == '\n' {
			break
		}
		if matchLine.match(line) {
			if len(fileMatches) >= remaining {
				return fileMatches, true
			}
			fileMatches = append(fileMatches, host.OrderedObject{
				{Key: "line", Value: lineNum},
				{Key: "text", Value: r.clampOutput(line)},
			})
		}
	}
	return fileMatches, false
}

func (r *Runtime) opScanFilesDeclarative(v *vm.VM, targetVal, optsVal, patVal value.Value) (value.Value, error) {
	d := r.parseDeclarativeScanOpts(v, optsVal)
	matchLine, err := buildMatcher(v, patVal, d.forceRegex, d.caseSensitive)
	if err != nil {
		return value.Undefined(), matcherTypeError(v, err)
	}

	relPaths, truncated, err := r.resolveScanTargets(v, targetVal, d.cwd, d.maxFiles, "lib.scanFiles")
	if err != nil {
		return value.Undefined(), err
	}

	results := make([]any, 0, min(len(relPaths), 32))
	scanned := 0
	totalMatches := 0
	for _, rel := range relPaths {
		if totalMatches >= d.maxMatches {
			truncated = true
			break
		}
		data, tr, _, rerr := r.readFileBounded(rel, d.maxBytes)
		if rerr != nil {
			if errors.Is(rerr, ErrSandboxEscape) || errors.Is(rerr, ErrDisabled) {
				return value.Undefined(), v.ThrowError(rerr.Error())
			}
			continue
		}
		if tr || bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		if !matchLine.allow(len(data)) {
			return value.Undefined(), matchLine.err
		}
		scanned++

		fileMatches, fileTrunc := r.scanFileMatchingLines(data, matchLine, d.maxMatches-totalMatches)
		if fileTrunc {
			truncated = true
		}
		if len(fileMatches) > 0 {
			totalMatches += len(fileMatches)
			results = append(results, host.OrderedObject{
				{Key: "path", Value: rel},
				{Key: "count", Value: len(fileMatches)},
				{Key: "matches", Value: fileMatches},
			})
		}
	}

	return r.toValue(v, host.OrderedObject{
		{Key: "scanned", Value: scanned},
		{Key: "matched", Value: len(results)},
		{Key: "totalMatches", Value: totalMatches},
		{Key: "truncated", Value: truncated},
		{Key: "results", Value: results},
	})
}

// lib.__scanFilesList(patternOrPaths, opts?) resolves matching files for callback-mode scanFiles.
func (r *Runtime) opScanFilesList(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.scanFiles requires a glob pattern or path array")
	}
	so, err := r.parseScanOpts(v, args, 1)
	if err != nil {
		return value.Undefined(), err
	}
	relPaths, truncated, err := r.resolveScanTargets(v, args[0], so.cwd, so.maxFiles, "lib.scanFiles")
	if err != nil {
		return value.Undefined(), err
	}
	vals := make([]any, len(relPaths))
	for i, p := range relPaths {
		vals[i] = p
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "paths", Value: vals},
		{Key: "maxBytes", Value: so.maxBytes},
		{Key: "truncated", Value: truncated},
	})
}

// lib.__scanFileText(path, maxBytes?) reads a non-binary workspace file or returns null if skipped.
func (r *Runtime) opScanFileText(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.__scanFileText requires a path string")
	}
	rel := v.Arena().ReadString(args[0].RefOffset())
	maxBytes := r.cfg.MaxBytes
	if len(args) >= 2 && args[1].IsNumber() {
		if n := int(args[1].AsFloat64()); n > 0 && n < maxBytes {
			maxBytes = n
		}
	}
	data, tr, _, err := r.readFileBounded(rel, maxBytes)
	if err != nil {
		if errors.Is(err, ErrSandboxEscape) || errors.Is(err, ErrDisabled) {
			return value.Undefined(), v.ThrowError(err.Error())
		}
		return value.Null(), nil
	}
	if tr || bytes.IndexByte(data, 0) >= 0 {
		return value.Null(), nil
	}
	return v.NewString(string(data))
}

// lib.batchReplace(globOrPaths, search, replace, opts?)
func boundedLiteralReplace(s, search, replacement string, limit, maxBytes int) (string, int, bool, error) {
	if search == "" || limit <= 0 {
		return s, 0, false, nil
	}
	var b strings.Builder
	count, from := 0, 0
	for count < limit {
		i := strings.Index(s[from:], search)
		if i < 0 {
			break
		}
		i += from
		if b.Len()+i-from+len(replacement) > maxBytes {
			return "", count, false, fmt.Errorf("%w: replacement output exceeds MaxBytes", ErrLimitExceeded)
		}
		b.WriteString(s[from:i])
		b.WriteString(replacement)
		from = i + len(search)
		count++
	}
	more := count == limit && strings.Contains(s[from:], search)
	if b.Len()+len(s)-from > maxBytes {
		return "", count, more, fmt.Errorf("%w: replacement output exceeds MaxBytes", ErrLimitExceeded)
	}
	b.WriteString(s[from:])
	return b.String(), count, more, nil
}

func boundedRegexReplace(re *boundedRE2, s, replacement string, limit, maxBytes int) (string, int, bool, error) {
	if limit <= 0 {
		return s, 0, false, nil
	}
	indices := re.FindAllStringIndex(s, limit+1)
	if len(indices) == 0 {
		return s, 0, false, nil
	}
	truncated := len(indices) > limit
	if truncated {
		indices = indices[:limit]
	}
	var b strings.Builder
	from := 0
	for _, m := range indices {
		if b.Len()+m[0]-from+len(replacement) > maxBytes {
			return "", len(indices), truncated, fmt.Errorf("%w: replacement output exceeds MaxBytes", ErrLimitExceeded)
		}
		b.WriteString(s[from:m[0]])
		b.WriteString(replacement)
		from = m[1]
	}
	if b.Len()+len(s)-from > maxBytes {
		return "", len(indices), truncated, fmt.Errorf("%w: replacement output exceeds MaxBytes", ErrLimitExceeded)
	}
	b.WriteString(s[from:])
	return b.String(), len(indices), truncated, nil
}

type plannedWrite struct {
	rel                     string
	original, base, content []byte
	mode                    os.FileMode
	count                   int
}

func (r *Runtime) opBatchReplace(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 3 {
		return value.Undefined(), v.ThrowTypeError("lib.batchReplace requires (globOrPaths, search, replace, opts?)")
	}
	so, apply, err := r.parseBatchReplaceOpts(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	regex, literal, isRegex, err := parseReplaceMatcher(v, args[1])
	if err != nil {
		return value.Undefined(), err
	}
	relPaths, truncated, err := r.resolveScanTargets(v, args[0], so.cwd, so.maxFiles, "lib.batchReplace")
	if err != nil {
		return value.Undefined(), err
	}
	sort.Strings(relPaths)
	replaceStr := v.ToString(args[2])

	// Reading against staged state, preparing the whole batch, publishing it,
	// and optionally committing it are one serialized state transition.
	r.stageMu.Lock()
	defer r.stageMu.Unlock()
	plan, planTrunc, err := r.buildBatchPlanLocked(v, relPaths, regex, literal, replaceStr, isRegex)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}
	filesOut, totalReplacements, diffStr, diffTrunc, err := r.applyBatchPlanLocked(plan, apply)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	return r.toValue(v, host.OrderedObject{
		{Key: "filesChanged", Value: len(filesOut)},
		{Key: "replacements", Value: totalReplacements},
		{Key: "applied", Value: apply},
		{Key: "diff", Value: diffStr},
		{Key: "files", Value: filesOut},
		{Key: "truncated", Value: truncated || planTrunc || diffTrunc},
	})
}

func (r *Runtime) parseBatchReplaceOpts(v *vm.VM, args []value.Value) (scanOpts, bool, error) {
	so, err := r.parseScanOpts(v, args, 3)
	if err != nil {
		return scanOpts{}, false, err
	}
	if len(args) < 4 || !args[3].IsObject() {
		return so, false, nil
	}
	opts, err := r.optsMap(v, args[3])
	if err != nil {
		return scanOpts{}, false, err
	}
	apply, _ := optBool(opts, "apply")
	if apply && !r.cfg.AllowWrite {
		return scanOpts{}, false, v.ThrowError("libcm/libops: capability disabled: batchReplace apply requires Config.AllowWrite")
	}
	return so, apply, nil
}

func parseReplaceMatcher(v *vm.VM, searchVal value.Value) (*boundedRE2, string, bool, error) {
	if pat, flags, ok := v.RegExpParts(searchVal); ok {
		re, err := compileRE2(v, pat, flags)
		if err != nil {
			return nil, "", false, matcherTypeError(v, err)
		}
		return re, "", true, nil
	}
	if searchVal.IsString() {
		return nil, v.Arena().ReadString(searchVal.RefOffset()), false, nil
	}
	return nil, "", false, v.ThrowTypeError("lib.batchReplace search must be a string or RegExp")
}

func (r *Runtime) buildBatchPlanLocked(v *vm.VM, relPaths []string, regex *boundedRE2, literal, replaceStr string, isRegex bool) ([]plannedWrite, bool, error) {
	plan := make([]plannedWrite, 0, len(relPaths))
	remainingMatches := r.cfg.MaxMatches
	truncated := false
	for _, rel := range relPaths {
		if remainingMatches == 0 {
			truncated = true
			break
		}
		pw, changed, fileTrunc, err := r.planBatchFileLocked(v, rel, regex, literal, replaceStr, isRegex, remainingMatches)
		if err != nil {
			return nil, false, err
		}
		if fileTrunc {
			truncated = true
		}
		if changed {
			plan = append(plan, pw)
			remainingMatches -= pw.count
		}
	}
	return plan, truncated, nil
}

func (r *Runtime) planBatchFileLocked(v *vm.VM, rel string, regex *boundedRE2, literal, replaceStr string, isRegex bool, remainingMatches int) (plannedWrite, bool, bool, error) {
	resolved, err := r.resolvePath(rel)
	if err != nil {
		return plannedWrite{}, false, false, err
	}
	info, err := r.workspaceStat(resolved)
	if err != nil || info.IsDir() {
		return plannedWrite{}, false, false, err
	}
	original, data, tr, err := r.readBatchTargetLocked(rel)
	if err != nil {
		return plannedWrite{}, false, false, err
	}
	if tr || bytes.IndexByte(data, 0) >= 0 {
		return plannedWrite{}, false, tr, nil
	}
	complexity := 1
	if regex != nil {
		complexity = regex.complexity
	}
	m := textMatcher{v: v, complexity: complexity}
	if !m.allow(len(data)) {
		return plannedWrite{}, false, false, m.err
	}
	content := string(data)
	newContent, count, wasTruncated, err := applyReplaceText(regex, literal, content, replaceStr, isRegex, remainingMatches, r.cfg.MaxBytes)
	if err != nil {
		return plannedWrite{}, false, false, err
	}
	if count == 0 || newContent == content {
		return plannedWrite{}, false, wasTruncated, nil
	}
	pw := plannedWrite{rel: rel, original: original, base: data, content: []byte(newContent), mode: info.Mode().Perm(), count: count}
	return pw, true, wasTruncated, nil
}

func (r *Runtime) readBatchTargetLocked(rel string) (original, data []byte, truncated bool, err error) {
	if prev := r.staged[filepath.ToSlash(rel)]; prev != nil {
		return cloneBytes(prev.original), cloneBytes(prev.content), false, nil
	}
	data, tr, _, err := r.readFileBounded(rel, r.cfg.MaxBytes)
	if err != nil || tr {
		return nil, nil, tr, err
	}
	return cloneBytes(data), data, false, nil
}

func applyReplaceText(regex *boundedRE2, literal, content, replaceStr string, isRegex bool, limit, maxBytes int) (string, int, bool, error) {
	if isRegex {
		return boundedRegexReplace(regex, content, replaceStr, limit, maxBytes)
	}
	if literal != "" {
		return boundedLiteralReplace(content, literal, replaceStr, limit, maxBytes)
	}
	return content, 0, false, nil
}

func (r *Runtime) applyBatchPlanLocked(plan []plannedWrite, apply bool) ([]any, int, string, bool, error) {
	filesOut := make([]any, 0, len(plan))
	batchPaths := make([]string, 0, len(plan))
	totalReplacements := 0
	var diffBuilder strings.Builder
	diffTruncated := false
	// Pre-check staged file/byte limits atomically before mutating r.staged.
	if len(plan) > 0 {
		projectedFiles := len(r.staged)
		projectedBytes := r.stagedBytes
		seenNew := make(map[string]int, len(plan))
		for _, p := range plan {
			rel := filepath.ToSlash(p.rel)
			prev := r.staged[rel]
			origLen := len(p.original)
			if prev != nil {
				origLen = len(prev.original)
			}
			entryBytes := origLen + len(p.content)
			if prevBytes, ok := seenNew[rel]; ok {
				projectedBytes += entryBytes - prevBytes
			} else {
				if prev == nil {
					projectedFiles++
				} else {
					projectedBytes -= stagedEntryBytes(prev)
				}
				projectedBytes += entryBytes
			}
			seenNew[rel] = entryBytes
			if r.cfg.MaxStagedFiles > 0 && projectedFiles > r.cfg.MaxStagedFiles {
				return nil, 0, "", false, fmt.Errorf("%w: staged files %d exceeds MaxStagedFiles (%d)", ErrLimitExceeded, projectedFiles, r.cfg.MaxStagedFiles)
			}
			if r.cfg.MaxStagedBytes > 0 && projectedBytes > r.cfg.MaxStagedBytes {
				return nil, 0, "", false, fmt.Errorf("%w: staged bytes %d exceeds MaxStagedBytes (%d)", ErrLimitExceeded, projectedBytes, r.cfg.MaxStagedBytes)
			}
		}
	}
	// No staged state changes occur until every selected file has been checked.
	for _, p := range plan {
		if err := r.stageWriteLocked(p.rel, p.original, p.content, p.mode); err != nil {
			return nil, 0, "", false, err
		}
		batchPaths = append(batchPaths, filepath.ToSlash(p.rel))
		filesOut = append(filesOut, host.OrderedObject{{Key: "path", Value: p.rel}, {Key: "replacements", Value: p.count}})
		totalReplacements += p.count
		if r.cfg.MaxOutputBytes > 0 && diffBuilder.Len() >= r.cfg.MaxOutputBytes {
			diffTruncated = true
			continue
		}
		piece, pieceTrunc := buildUnifiedDiffBounded(p.rel, string(p.base), string(p.content), r.cfg.MaxOutputBytes-diffBuilder.Len())
		diffBuilder.WriteString(piece)
		if pieceTrunc {
			diffTruncated = true
		}
	}
	if apply && len(batchPaths) > 0 {
		if err := r.commitPathsLocked(batchPaths); err != nil {
			return nil, 0, "", false, err
		}
	}
	return filesOut, totalReplacements, diffBuilder.String(), diffTruncated, nil
}
