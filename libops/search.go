package libops

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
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
	poLib := v.PushPinOff(libObj.RefOffset())
	defer v.PopPinOff(poLib)
	for _, m := range methods {
		if err := setHostMethod(v, value.ObjectRef(v.GetPinOff(poLib)), m.name, m.fn); err != nil {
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
	_, err = r.workspaceStat(abs)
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
		a := v.Arena()
		off := optsVal.RefOffset()
		if r.cfg.Limits == host.DefaultConvertLimits() && a.CellKindOf(off) == arena.KindObject && a.CellFlagsOf(off) == 0 && !v.IsCallable(optsVal) && a.ObjectCount(off) <= 8 {
			if sv, ok := v.ObjectGet(optsVal, "path"); ok && sv.IsString() {
				if s := a.ReadString(sv.RefOffset()); s != "" {
					ga.searchPath = s
				}
			} else if sv, ok := v.ObjectGet(optsVal, "dir"); ok && sv.IsString() {
				if s := a.ReadString(sv.RefOffset()); s != "" {
					ga.searchPath = s
				}
			}
			if bv, ok := v.ObjectGet(optsVal, "isRegex"); ok && bv.IsBool() {
				ga.isRegex = bv.AsBool()
			}
			if bv, ok := v.ObjectGet(optsVal, "caseSensitive"); ok && bv.IsBool() {
				ga.caseSensitive = bv.AsBool()
			}
			if nv, ok := v.ObjectGet(optsVal, "maxFiles"); ok && nv.IsNumber() {
				if n, ok := optValInt(nv); ok && n > 0 {
					ga.maxFiles = n
				}
			}
			if nv, ok := v.ObjectGet(optsVal, "maxMatches"); ok && nv.IsNumber() {
				if n, ok := optValInt(nv); ok && n > 0 {
					ga.maxMatches = n
				}
			} else if nv, ok := v.ObjectGet(optsVal, "maxHits"); ok && nv.IsNumber() {
				if n, ok := optValInt(nv); ok && n > 0 {
					ga.maxMatches = n
				}
			}
			if nv, ok := v.ObjectGet(optsVal, "radius"); ok && nv.IsNumber() {
				if n, ok := optValInt(nv); ok && n >= 0 {
					ga.radius = n
				}
			}
		} else {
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

func optValInt(nv value.Value) (int, bool) {
	if nv.IsInt32() {
		return int(nv.AsInt32()), true
	}
	n := nv.AsFloat64()
	if math.IsNaN(n) {
		return 0, false
	}
	if n >= float64(math.MaxInt) {
		return math.MaxInt, true
	}
	if n <= float64(math.MinInt) {
		return math.MinInt, true
	}
	return int(n), true
}

// lib.grepSummary(query, opts?) or lib.grepSummary(dir, query, opts?)
func (r *Runtime) opGrepSummary(v *vm.VM, args []value.Value) (value.Value, error) {
	ga, err := r.parseGrepArgs(v, args, min(15, r.cfg.MaxFiles), r.cfg.MaxMatches, 0)
	if err != nil {
		return value.Undefined(), err
	}
	matcher, err := buildMatcher(v, ga.queryVal, ga.isRegex, ga.caseSensitive)
	if err != nil {
		return value.Undefined(), matcherTypeError(v, err)
	}
	files, filesTrunc, err := r.scanGlob(v, ga.searchPath, ".", r.cfg.MaxFiles)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}

	if ga.maxFiles > 64 || r.cfg.Limits != host.DefaultConvertLimits() {
		res, err := r.grepSummaryFromFiles(ga, files, filesTrunc, matcher)
		if err != nil {
			return value.Undefined(), err
		}
		return r.toValue(v, res)
	}

	arrVal, err := v.NewArray(uint32(min(len(files), ga.maxFiles)))
	if err != nil {
		return value.Undefined(), err
	}
	poArr := v.PushPinOff(arrVal.RefOffset())

	totalMatches := 0
	matchedCount := 0
	truncated := filesTrunc

	literalQuery := ""
	if !ga.isRegex && ga.caseSensitive && len(ga.queryText) > 0 {
		literalQuery = ga.queryText
	}
	bp := getFileBuf()
	defer putFileBuf(bp)

	for _, relPath := range files {
		fileLimit := ga.maxMatches - totalMatches
		if matchedCount >= ga.maxFiles {
			fileLimit = 0
		}
		fileCount, firstLine, preview, hitCap, fileTrunc := r.scanFileMatchesBuf(relPath, matcher, literalQuery, fileLimit, bp)
		if matcher.err != nil {
			v.PopPinOff(poArr)
			return value.Undefined(), matcher.err
		}
		if fileTrunc {
			truncated = true
		}
		if matchedCount < ga.maxFiles && fileCount > 0 {
			totalMatches += fileCount
			matchedCount++
			entryVal, err := v.NewObjectWithCap(4)
			if err != nil {
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
			poEntry := v.PushPinOff(entryVal.RefOffset())
			pStr, err := v.NewString(relPath)
			if err != nil {
				v.PopPinOff(poEntry)
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
			if err := v.ObjectSetPinned(poEntry, "path", pStr); err != nil {
				v.PopPinOff(poEntry)
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
			if err := v.ObjectSetPinned(poEntry, "count", value.NumberOrInt32(float64(fileCount))); err != nil {
				v.PopPinOff(poEntry)
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
			if err := v.ObjectSetPinned(poEntry, "firstLine", value.NumberOrInt32(float64(firstLine))); err != nil {
				v.PopPinOff(poEntry)
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
			prevStr, err := v.NewString(preview)
			if err != nil {
				v.PopPinOff(poEntry)
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
			if err := v.ObjectSetPinned(poEntry, "preview", prevStr); err != nil {
				v.PopPinOff(poEntry)
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
			entryVal = value.ObjectRef(v.PopPinOff(poEntry))
			if err := v.ArrayPushPinned(poArr, entryVal); err != nil {
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
		}
		if hitCap {
			truncated = true
			break
		}
	}

	resCap := uint32(5)
	addRegexHint := !ga.isRegex && totalMatches == 0 && looksLikeRegex(ga.queryText)
	if addRegexHint {
		resCap = 6
	}
	resObj, err := v.NewObjectWithCap(resCap)
	if err != nil {
		v.PopPinOff(poArr)
		return value.Undefined(), err
	}
	poRes := v.PushPinOff(resObj.RefOffset())
	qStr, err := v.NewString(ga.queryText)
	if err != nil {
		v.PopPinOff(poRes)
		v.PopPinOff(poArr)
		return value.Undefined(), err
	}
	if err := v.ObjectSetPinned(poRes, "query", qStr); err != nil {
		v.PopPinOff(poRes)
		v.PopPinOff(poArr)
		return value.Undefined(), err
	}
	if err := v.ObjectSetPinned(poRes, "totalMatches", value.NumberOrInt32(float64(totalMatches))); err != nil {
		v.PopPinOff(poRes)
		v.PopPinOff(poArr)
		return value.Undefined(), err
	}
	if err := v.ObjectSetPinned(poRes, "totalFiles", value.NumberOrInt32(float64(matchedCount))); err != nil {
		v.PopPinOff(poRes)
		v.PopPinOff(poArr)
		return value.Undefined(), err
	}
	if err := v.ObjectSetPinned(poRes, "truncated", value.Bool(truncated)); err != nil {
		v.PopPinOff(poRes)
		v.PopPinOff(poArr)
		return value.Undefined(), err
	}
	arrOut := value.ObjectRef(v.GetPinOff(poArr))
	if err := v.ObjectSetPinned(poRes, "files", arrOut); err != nil {
		v.PopPinOff(poRes)
		v.PopPinOff(poArr)
		return value.Undefined(), err
	}
	if addRegexHint {
		hStr, err := v.NewString(grepRegexHint)
		if err != nil {
			v.PopPinOff(poRes)
			v.PopPinOff(poArr)
			return value.Undefined(), err
		}
		if err := v.ObjectSetPinned(poRes, "hint", hStr); err != nil {
			v.PopPinOff(poRes)
			v.PopPinOff(poArr)
			return value.Undefined(), err
		}
	}
	resOut := value.ObjectRef(v.PopPinOff(poRes))
	v.PopPinOff(poArr)
	return resOut, nil
}

func (r *Runtime) grepSummaryCore(v *vm.VM, ga grepArgs, matcher *textMatcher) (host.OrderedObject, error) {
	files, filesTrunc, err := r.scanGlob(v, ga.searchPath, ".", r.cfg.MaxFiles)
	if err != nil {
		return nil, err
	}
	return r.grepSummaryFromFiles(ga, files, filesTrunc, matcher)
}

func (r *Runtime) grepSummaryFromFiles(ga grepArgs, files []string, filesTrunc bool, matcher *textMatcher) (host.OrderedObject, error) {

	matchedFiles := make([]any, 0)
	totalMatches := 0
	truncated := filesTrunc

	bp := getFileBuf()
	defer putFileBuf(bp)
	literalQuery := ""
	if !ga.isRegex && ga.caseSensitive && len(ga.queryText) > 0 {
		literalQuery = ga.queryText
	}

	for _, relPath := range files {
		fileLimit := ga.maxMatches - totalMatches
		if len(matchedFiles) >= ga.maxFiles {
			fileLimit = 0
		}
		fileCount, firstLine, preview, hitCap, fileTrunc := r.scanFileMatchesBuf(relPath, matcher, literalQuery, fileLimit, bp)
		if matcher.err != nil {
			return nil, matcher.err
		}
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

	out := host.OrderedObject{
		{Key: "query", Value: ga.queryText},
		{Key: "totalMatches", Value: totalMatches},
		{Key: "totalFiles", Value: len(matchedFiles)},
		{Key: "truncated", Value: truncated},
		{Key: "files", Value: matchedFiles},
	}
	if !ga.isRegex && totalMatches == 0 && looksLikeRegex(ga.queryText) {
		out = append(out, host.KV{Key: "hint", Value: grepRegexHint})
	}
	return out, nil
}

const grepRegexHint = "0 literal matches; query looks like a regex — pass /regex/ or {isRegex: true}"

func looksLikeRegex(q string) bool {
	if q == "" {
		return false
	}
	if strings.ContainsAny(q, "|^$") {
		return true
	}
	for _, tok := range []string{`\b`, `\d`, `\s`, `\w`, `\B`, `\D`, `\S`, `\W`, `.*`, `.+`} {
		if strings.Contains(q, tok) {
			return true
		}
	}
	if i := strings.IndexByte(q, '['); i >= 0 && strings.IndexByte(q[i+1:], ']') > 0 {
		return true
	}
	return false
}

func (r *Runtime) scanFileMatchesBuf(relPath string, matcher *textMatcher, literalQuery string, maxMatches int, bp *[]byte) (count, firstLine int, preview string, hitCap, fileTrunc bool) {
	resolved, rerr := r.resolvePath(relPath)
	if rerr != nil {
		return 0, 0, "", false, false
	}
	data, fileTrunc, rerr := r.readResolvedFileBoundedInto(resolved, relPath, min(r.cfg.MaxBytes, maxTextBytes), *bp)
	if rerr == nil && cap(data) >= cap(*bp) {
		*bp = data[:0]
	}
	if rerr != nil {
		return 0, 0, "", false, false
	}
	if ferr := matcher.v.ChargeFuel(1 + uint64(len(data))/32); ferr != nil {
		matcher.err = ferr
		return 0, 0, "", false, false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return 0, 0, "", false, false
	}
	if len(data) == 0 {
		return 0, 0, "", false, fileTrunc
	}
	if !matcher.allow(len(data)) {
		return
	}
	if literalQuery != "" {
		sAll := unsafe.String(unsafe.SliceData(data), len(data))
		if !strings.Contains(sAll, literalQuery) {
			return 0, 0, "", false, fileTrunc
		}
	}
	lineNum := 0
	for pos := 0; pos <= len(data); {
		var lineBytes []byte
		if pos == len(data) {
			if data[len(data)-1] != '\n' {
				break
			}
			lineBytes = nil
			pos++
		} else {
			nl := bytes.IndexByte(data[pos:], '\n')
			if nl < 0 {
				lineBytes = data[pos:]
				pos = len(data) + 1
			} else {
				end := pos + nl
				if end > pos && data[end-1] == '\r' {
					lineBytes = data[pos : end-1]
				} else {
					lineBytes = data[pos:end]
				}
				pos = end + 1
			}
		}
		var line string
		if len(lineBytes) > 0 {
			line = unsafe.String(unsafe.SliceData(lineBytes), len(lineBytes))
		}
		var matched bool
		if literalQuery != "" {
			matched = strings.Contains(line, literalQuery)
		} else {
			matched = matcher.match(line)
		}
		if matched {
			if count >= maxMatches {
				return count, firstLine, preview, true, fileTrunc
			}
			count++
			if firstLine == 0 {
				firstLine = lineNum + 1
				trimmed := strings.TrimSpace(line)
				preview = truncateText(trimmed, 160, 160, "...")
				if len(preview) > 0 {
					preview = strings.Clone(preview)
				}
			}
		}
		lineNum++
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
		return value.Undefined(), matcherTypeError(v, err)
	}
	files, filesTrunc, err := r.scanGlob(v, ga.searchPath, ".", r.cfg.MaxFiles)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}

	count, matchedFiles, breakdown, truncated := r.grepCountFiles(files, matcher, ga)
	if matcher.err != nil {
		return value.Undefined(), matcher.err
	}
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

func (r *Runtime) grepCountFiles(files []string, matcher *textMatcher, ga grepArgs) (count, matchedFiles int, breakdown []any, truncated bool) {
	breakdown = make([]any, 0)
	bp := getFileBuf()
	defer putFileBuf(bp)
	literalQuery := ""
	if !ga.isRegex && ga.caseSensitive && len(ga.queryText) > 0 {
		literalQuery = ga.queryText
	}
	for _, relPath := range files {
		fileLimit := ga.maxMatches - count
		if matchedFiles >= ga.maxFiles {
			fileLimit = 0
		}
		fileCount, _, _, hitCap, fileTrunc := r.scanFileMatchesBuf(relPath, matcher, literalQuery, fileLimit, bp)
		if matcher.err != nil {
			return
		}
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
	elems, ok, err := jsArrayElems(v, args[0], max(r.cfg.MaxFiles, 1024))
	if err != nil {
		if errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrInterrupted) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}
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
		return nil, matcherTypeError(v, err)
	}
	res, err := r.grepSummaryCore(v, ga, matcher)
	if err != nil {
		if matcher.err != nil {
			return nil, matcher.err
		}
		if isFuelError(err) {
			return nil, err
		}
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
		return value.Undefined(), matcherTypeError(v, err)
	}

	files, filesTrunc, err := r.scanGlob(v, ga.searchPath, ".", r.cfg.MaxFiles)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}

	st := contextScanState{hits: make([]any, 0), truncated: filesTrunc}
	for _, relPath := range files {
		r.scanContextFile(relPath, matcher, ga, &st)
		if matcher.err != nil {
			return value.Undefined(), matcher.err
		}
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

func (r *Runtime) scanContextFile(relPath string, matcher *textMatcher, ga grepArgs, st *contextScanState) {
	data, fileTrunc, _, rerr := r.readFileBounded(relPath, min(r.cfg.MaxBytes, maxTextBytes))
	if rerr != nil {
		return
	}
	if ferr := matcher.v.ChargeFuel(1 + uint64(len(data))/32); ferr != nil {
		matcher.err = ferr
		return
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return
	}
	if fileTrunc {
		st.truncated = true
	}
	if !matcher.allow(len(data)) {
		return
	}
	lines, err := meteredSplitLines(matcher.v, string(data))
	if err != nil {
		matcher.err = err
		return
	}
	fileMatched := false
	for i, line := range lines {
		if !matcher.match(line) {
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
