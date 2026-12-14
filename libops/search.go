package libops

import (
	"bytes"
	"os"
	"strings"

	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func (r *Runtime) bindSearchHelpers(v *vm.VM, libObj value.Value) error {
	methods := []struct {
		name string
		fn   vm.HostFunc
	}{
		{"grepSummary", r.opGrepSummary},
		{"grepContext", r.opGrepContext},
		{"grepCount", r.opGrepCount},
		{"multiGrep", r.opMultiGrep},
		{"scanFiles", r.opScanFiles},
		{"__scanFilesList", r.opScanFilesList},
		{"__scanFileText", r.opScanFileText},
		{"batchReplace", r.opBatchReplace},
	}
	for _, m := range methods {
		if err := setHostMethod(v, libObj, m.name, m.fn); err != nil {
			return err
		}
	}
	return nil
}

type grepArgs struct {
	queryVal      value.Value
	queryText     string
	searchPath    string
	isRegex       bool
	caseSensitive bool
	maxFiles      int
	maxMatches    int
	radius        int
}

func (r *Runtime) isExistingWorkspacePath(p string) bool {
	if p == "" {
		return false
	}
	abs, err := r.resolvePath(p)
	if err != nil {
		return false
	}
	_, err = os.Stat(abs)
	return err == nil
}

func (r *Runtime) resolveGrepPositionalArgs(v *vm.VM, args []value.Value) (queryVal value.Value, searchPath string, optsVal value.Value) {
	searchPath = "."
	if len(args) >= 2 {
		a0Str := args[0].IsString()
		a1Str := args[1].IsString()
		a0Rx := isRegExpVal(v, args[0])
		a1Rx := isRegExpVal(v, args[1])
		switch {
		case a0Rx && a1Str:
			searchPath = v.Arena().ReadString(args[1].RefOffset())
			queryVal = args[0]
			if len(args) >= 3 {
				optsVal = args[2]
			}
			return
		case a0Str && a1Rx:
			searchPath = v.Arena().ReadString(args[0].RefOffset())
			queryVal = args[1]
			if len(args) >= 3 {
				optsVal = args[2]
			}
			return
		case a0Str && a1Str:
			s0 := v.Arena().ReadString(args[0].RefOffset())
			s1 := v.Arena().ReadString(args[1].RefOffset())
			if !r.isExistingWorkspacePath(s0) && r.isExistingWorkspacePath(s1) {
				queryVal = args[0]
				searchPath = s1
			} else {
				searchPath = s0
				queryVal = args[1]
			}
			if len(args) >= 3 {
				optsVal = args[2]
			}
			return
		}
	}
	queryVal = args[0]
	if len(args) >= 2 {
		optsVal = args[1]
	}
	return
}

func (r *Runtime) parseGrepArgs(v *vm.VM, args []value.Value, defaultMaxFiles, defaultMaxMatches, defaultRadius int) (grepArgs, error) {
	if len(args) < 1 {
		return grepArgs{}, v.ThrowTypeError("grep requires at least a query argument")
	}

	ga := grepArgs{
		searchPath:    ".",
		caseSensitive: true,
		maxFiles:      defaultMaxFiles,
		maxMatches:    defaultMaxMatches,
		radius:        defaultRadius,
	}

	queryVal, searchPath, optsVal := r.resolveGrepPositionalArgs(v, args)
	ga.queryVal = queryVal
	ga.searchPath = searchPath

	if pat, _, ok := v.RegExpParts(ga.queryVal); ok {
		ga.queryText = pat
		ga.isRegex = true
	} else {
		ga.queryText = v.ToString(ga.queryVal)
	}

	if optsVal.IsObject() {
		raw, err := r.toGo(v, optsVal)
		if err != nil {
			return grepArgs{}, err
		}
		if m, ok := raw.(map[string]any); ok {
			if s, ok := optString(m, "path"); ok && s != "" {
				ga.searchPath = s
			} else if s, ok := optString(m, "dir"); ok && s != "" {
				ga.searchPath = s
			}
			if b, ok := optBool(m, "isRegex"); ok {
				ga.isRegex = b
			}
			if b, ok := optBool(m, "caseSensitive"); ok {
				ga.caseSensitive = b
			}
			if n, ok := optInt(m, "maxFiles"); ok && n > 0 {
				ga.maxFiles = n
			}
			if n, ok := optInt(m, "maxMatches"); ok && n > 0 {
				ga.maxMatches = n
			} else if n, ok := optInt(m, "maxHits"); ok && n > 0 {
				ga.maxMatches = n
			}
			if n, ok := optInt(m, "radius"); ok && n >= 0 {
				ga.radius = n
			}
		}
	}

	if ga.maxFiles <= 0 || ga.maxFiles > r.cfg.MaxFiles {
		ga.maxFiles = r.cfg.MaxFiles
	}
	if ga.maxMatches <= 0 || ga.maxMatches > r.cfg.MaxMatches {
		ga.maxMatches = r.cfg.MaxMatches
	}
	return ga, nil
}

func isRegExpVal(v *vm.VM, val value.Value) bool {
	_, _, ok := v.RegExpParts(val)
	return ok
}

// lib.grepSummary(query, opts?) or lib.grepSummary(dir, query, opts?)
func (r *Runtime) opGrepSummary(v *vm.VM, args []value.Value) (value.Value, error) {
	ga, err := r.parseGrepArgs(v, args, min(15, r.cfg.MaxFiles), r.cfg.MaxMatches, 0)
	if err != nil {
		return value.Undefined(), err
	}
	matcher, err := buildMatcher(v, ga.queryVal, ga.isRegex, ga.caseSensitive)
	if err != nil {
		return value.Undefined(), v.ThrowTypeError(err.Error())
	}
	res, err := r.grepSummaryCore(v, ga, matcher)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	return r.toValue(v, res)
}

func (r *Runtime) grepSummaryCore(v *vm.VM, ga grepArgs, matcher func(string) bool) (host.OrderedObject, error) {
	files, filesTrunc, err := r.scanGlob(ga.searchPath, ".", r.cfg.MaxFiles)
	if err != nil {
		return nil, err
	}

	matchedFiles := make([]any, 0)
	totalMatches := 0
	truncated := filesTrunc

	for _, relPath := range files {
		fileLimit := ga.maxMatches - totalMatches
		if len(matchedFiles) >= ga.maxFiles {
			fileLimit = 0
		}
		fileCount, firstLine, preview, hitCap, fileTrunc := r.scanFileMatches(relPath, matcher, fileLimit)
		if fileTrunc {
			truncated = true
		}
		if len(matchedFiles) < ga.maxFiles && fileCount > 0 {
			totalMatches += fileCount
			matchedFiles = append(matchedFiles, host.OrderedObject{
				{Key: "path", Value: relPath},
				{Key: "count", Value: fileCount},
				{Key: "firstLine", Value: firstLine},
				{Key: "preview", Value: preview},
			})
		}
		if hitCap {
			truncated = true
			break
		}
	}

	return host.OrderedObject{
		{Key: "query", Value: ga.queryText},
		{Key: "totalMatches", Value: totalMatches},
		{Key: "totalFiles", Value: len(matchedFiles)},
		{Key: "truncated", Value: truncated},
		{Key: "files", Value: matchedFiles},
	}, nil
}

func (r *Runtime) scanFileMatches(relPath string, matcher func(string) bool, maxMatches int) (count, firstLine int, preview string, hitCap, fileTrunc bool) {
	data, fileTrunc, _, rerr := r.readFileBounded(relPath, r.cfg.MaxBytes)
	if rerr != nil || bytes.IndexByte(data, 0) >= 0 {
		return 0, 0, "", false, false
	}
	for i, line := range splitLines(string(data)) {
		if !matcher(line) {
			continue
		}
		if count >= maxMatches {
			return count, firstLine, preview, true, fileTrunc
		}
		count++
		if firstLine == 0 {
			firstLine = i + 1
			preview = truncateText(strings.TrimSpace(line), 160, 160, "...")
		}
	}
	return count, firstLine, preview, false, fileTrunc
}

// lib.grepCount(query, opts?) or lib.grepCount(dir, query, opts?)
// Returns { query, count, files, truncated }. With opts.perFile=true, files is
// a per-file breakdown array [{path, count}].
func (r *Runtime) opGrepCount(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.grepCount requires a query argument")
	}
	ga, err := r.parseGrepArgs(v, args, r.cfg.MaxFiles, r.cfg.MaxMatches, 0)
	if err != nil {
		return value.Undefined(), err
	}
	perFile, err := r.parseGrepPerFileOpt(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	matcher, err := buildMatcher(v, ga.queryVal, ga.isRegex, ga.caseSensitive)
	if err != nil {
		return value.Undefined(), v.ThrowTypeError(err.Error())
	}
	files, filesTrunc, err := r.scanGlob(ga.searchPath, ".", r.cfg.MaxFiles)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	count, matchedFiles, breakdown, truncated := r.grepCountFiles(files, matcher, ga)
	truncated = truncated || filesTrunc
	var filesVal any = matchedFiles
	if perFile {
		filesVal = breakdown
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "query", Value: ga.queryText},
		{Key: "count", Value: count},
		{Key: "files", Value: filesVal},
		{Key: "truncated", Value: truncated},
	})
}

func (r *Runtime) parseGrepPerFileOpt(v *vm.VM, args []value.Value) (bool, error) {
	var optsVal value.Value
	if len(args) >= 2 && args[0].IsString() && (args[1].IsString() || isRegExpVal(v, args[1])) {
		if len(args) >= 3 {
			optsVal = args[2]
		}
	} else if len(args) >= 2 {
		optsVal = args[1]
	}
	if !optsVal.IsObject() {
		return false, nil
	}
	m, err := r.optsMap(v, optsVal)
	if err != nil {
		return false, err
	}
	perFile, _ := optBool(m, "perFile")
	return perFile, nil
}

func (r *Runtime) grepCountFiles(files []string, matcher func(string) bool, ga grepArgs) (count, matchedFiles int, breakdown []any, truncated bool) {
	breakdown = make([]any, 0)
	for _, relPath := range files {
		fileLimit := ga.maxMatches - count
		if matchedFiles >= ga.maxFiles {
			fileLimit = 0
		}
		fileCount, _, _, hitCap, fileTrunc := r.scanFileMatches(relPath, matcher, fileLimit)
		if fileTrunc {
			truncated = true
		}
		if matchedFiles < ga.maxFiles && fileCount > 0 {
			count += fileCount
			matchedFiles++
			breakdown = append(breakdown, host.OrderedObject{
				{Key: "path", Value: relPath},
				{Key: "count", Value: fileCount},
			})
		}
		if hitCap {
			truncated = true
			break
		}
	}
	return count, matchedFiles, breakdown, truncated
}

type multiGrepOpts struct {
	basePath      string
	maxFiles      int
	maxMatches    int
	caseSensitive bool
	forceRegex    bool
}

// lib.multiGrep(queries, opts?)
func (r *Runtime) opMultiGrep(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.multiGrep requires an array of queries")
	}
	elems, ok := jsArrayElems(v, args[0])
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.multiGrep expects an array of queries")
	}
	opts, err := r.parseMultiGrepOpts(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	results := make([]any, 0, len(elems))
	for _, el := range elems {
		res, err := r.runMultiGrepQuery(v, el, opts)
		if err != nil {
			return value.Undefined(), err
		}
		results = append(results, res)
	}
	return r.toValue(v, results)
}

func (r *Runtime) parseMultiGrepOpts(v *vm.VM, args []value.Value) (multiGrepOpts, error) {
	opts := multiGrepOpts{
		basePath:      ".",
		maxFiles:      r.cfg.MaxFiles,
		maxMatches:    r.cfg.MaxMatches,
		caseSensitive: true,
	}
	if len(args) < 2 || !args[1].IsObject() {
		return opts, nil
	}
	shared, err := r.optsMap(v, args[1])
	if err != nil {
		return multiGrepOpts{}, err
	}
	if s, ok := optString(shared, "path"); ok && s != "" {
		opts.basePath = s
	} else if s, ok := optString(shared, "dir"); ok && s != "" {
		opts.basePath = s
	}
	if n, ok := optInt(shared, "maxFiles"); ok && n > 0 && n < opts.maxFiles {
		opts.maxFiles = n
	}
	if n, ok := optInt(shared, "maxMatches"); ok && n > 0 && n < opts.maxMatches {
		opts.maxMatches = n
	}
	if b, ok := optBool(shared, "caseSensitive"); ok {
		opts.caseSensitive = b
	}
	if b, ok := optBool(shared, "isRegex"); ok {
		opts.forceRegex = b
	}
	return opts, nil
}

func (r *Runtime) runMultiGrepQuery(v *vm.VM, el value.Value, opts multiGrepOpts) (host.OrderedObject, error) {
	if !el.IsString() && !isRegExpVal(v, el) {
		return nil, v.ThrowTypeError("lib.multiGrep queries must be strings or RegExp values")
	}
	ga := grepArgs{
		queryVal:      el,
		searchPath:    opts.basePath,
		caseSensitive: opts.caseSensitive,
		maxFiles:      opts.maxFiles,
		maxMatches:    opts.maxMatches,
	}
	if pat, _, ok := v.RegExpParts(el); ok {
		ga.queryText = pat
		ga.isRegex = true
	} else {
		ga.queryText = v.ToString(el)
		ga.isRegex = opts.forceRegex
	}
	matcher, err := buildMatcher(v, el, ga.isRegex, ga.caseSensitive)
	if err != nil {
		return nil, v.ThrowTypeError(err.Error())
	}
	res, err := r.grepSummaryCore(v, ga, matcher)
	if err != nil {
		return nil, v.ThrowError(err.Error())
	}
	return res, nil
}

type contextScanState struct {
	hits         []any
	matchedFiles int
	totalBytes   int
	truncated    bool
	stop         bool
}

// lib.grepContext(query, opts?) or lib.grepContext(dir, query, opts?)
func (r *Runtime) opGrepContext(v *vm.VM, args []value.Value) (value.Value, error) {
	ga, err := r.parseGrepArgs(v, args, r.cfg.MaxFiles, min(10, r.cfg.MaxMatches), 3)
	if err != nil {
		return value.Undefined(), err
	}
	matcher, err := buildMatcher(v, ga.queryVal, ga.isRegex, ga.caseSensitive)
	if err != nil {
		return value.Undefined(), v.ThrowTypeError(err.Error())
	}

	files, filesTrunc, err := r.scanGlob(ga.searchPath, ".", r.cfg.MaxFiles)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	st := contextScanState{hits: make([]any, 0), truncated: filesTrunc}
	for _, relPath := range files {
		r.scanContextFile(relPath, matcher, ga, &st)
		if st.stop {
			break
		}
	}

	res := host.OrderedObject{
		{Key: "query", Value: ga.queryText},
		{Key: "totalHits", Value: len(st.hits)},
		{Key: "truncated", Value: st.truncated},
		{Key: "hits", Value: st.hits},
	}
	return r.toValue(v, res)
}

func (r *Runtime) scanContextFile(relPath string, matcher func(string) bool, ga grepArgs, st *contextScanState) {
	data, fileTrunc, _, rerr := r.readFileBounded(relPath, r.cfg.MaxBytes)
	if rerr != nil || bytes.IndexByte(data, 0) >= 0 {
		return
	}
	if fileTrunc {
		st.truncated = true
	}
	lines := splitLines(string(data))
	fileMatched := false
	for i, line := range lines {
		if !matcher(line) {
			continue
		}
		if (!fileMatched && st.matchedFiles >= ga.maxFiles) || len(st.hits) >= ga.maxMatches {
			st.truncated = true
			st.stop = true
			return
		}
		if !r.appendContextHit(relPath, lines, i, line, ga.radius, st) {
			return
		}
		if !fileMatched {
			fileMatched = true
			st.matchedFiles++
		}
	}
}

func (r *Runtime) appendContextHit(relPath string, lines []string, idx int, line string, radius int, st *contextScanState) bool {
	lineNum := idx + 1
	s, e := clampLineRange(lineNum-radius, lineNum+radius, len(lines))
	ctxStr := formatNumberedLines(lines[s-1:e], s, ": ", false)
	if st.totalBytes+len(ctxStr) > r.cfg.MaxOutputBytes {
		st.truncated = true
		st.stop = true
		return false
	}
	st.totalBytes += len(ctxStr)
	st.hits = append(st.hits, host.OrderedObject{
		{Key: "path", Value: relPath},
		{Key: "line", Value: lineNum},
		{Key: "match", Value: line},
		{Key: "start", Value: s},
		{Key: "end", Value: e},
		{Key: "context", Value: ctxStr},
	})
	return true
}
