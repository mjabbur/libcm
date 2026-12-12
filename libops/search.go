package libops

import (
	"bytes"
	"strings"

	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func (r *Runtime) bindSearchHelpers(v *vm.VM, libObj value.Value) error {
	if err := setHostMethod(v, libObj, "grepSummary", r.opGrepSummary); err != nil {
		return err
	}
	return setHostMethod(v, libObj, "grepContext", r.opGrepContext)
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

	var optsVal value.Value
	// Support both (query, opts?) and (dir, query, opts?).
	if len(args) >= 2 && args[0].IsString() && (args[1].IsString() || isRegExpVal(v, args[1])) {
		ga.searchPath = v.Arena().ReadString(args[0].RefOffset())
		ga.queryVal = args[1]
		if len(args) >= 3 {
			optsVal = args[2]
		}
	} else {
		ga.queryVal = args[0]
		if len(args) >= 2 {
			optsVal = args[1]
		}
	}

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

	files, err := r.globFiles(ga.searchPath, ".", 0, r.cfg.MaxFiles)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	var matchedFiles []any
	totalMatches := 0
	truncated := false

	for _, relPath := range files {
		data, _, _, rerr := r.readFileBounded(relPath, r.cfg.MaxBytes)
		if rerr != nil || bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		lines := splitLines(string(data))
		fileCount := 0
		firstLine := 0
		preview := ""
		for i, line := range lines {
			if matcher(line) {
				fileCount++
				totalMatches++
				if firstLine == 0 {
					firstLine = i + 1
					preview = truncateText(strings.TrimSpace(line), 160, 160, "...")
				}
				if totalMatches >= ga.maxMatches {
					truncated = true
					break
				}
			}
		}
		if fileCount > 0 {
			matchedFiles = append(matchedFiles, host.OrderedObject{
				{Key: "path", Value: relPath},
				{Key: "count", Value: fileCount},
				{Key: "firstLine", Value: firstLine},
				{Key: "preview", Value: preview},
			})
			if len(matchedFiles) >= ga.maxFiles {
				truncated = true
				break
			}
		}
		if truncated {
			break
		}
	}

	if matchedFiles == nil {
		matchedFiles = []any{}
	}
	res := host.OrderedObject{
		{Key: "query", Value: ga.queryText},
		{Key: "totalMatches", Value: totalMatches},
		{Key: "totalFiles", Value: len(matchedFiles)},
		{Key: "truncated", Value: truncated},
		{Key: "files", Value: matchedFiles},
	}
	return r.toValue(v, res)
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

	files, err := r.globFiles(ga.searchPath, ".", 0, r.cfg.MaxFiles)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	var hits []any
	truncated := false
	totalBytes := 0

	for _, relPath := range files {
		data, _, _, rerr := r.readFileBounded(relPath, r.cfg.MaxBytes)
		if rerr != nil || bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		lines := splitLines(string(data))
		for i, line := range lines {
			if !matcher(line) {
				continue
			}
			lineNum := i + 1
			s, e := clampLineRange(lineNum-ga.radius, lineNum+ga.radius, len(lines))
			ctxStr := formatNumberedLines(lines[s-1:e], s, ": ", false)
			if totalBytes+len(ctxStr) > r.cfg.MaxOutputBytes {
				truncated = true
				break
			}
			totalBytes += len(ctxStr)
			hits = append(hits, host.OrderedObject{
				{Key: "path", Value: relPath},
				{Key: "line", Value: lineNum},
				{Key: "match", Value: line},
				{Key: "start", Value: s},
				{Key: "end", Value: e},
				{Key: "context", Value: ctxStr},
			})
			if len(hits) >= ga.maxMatches {
				truncated = true
				break
			}
		}
		if truncated {
			break
		}
	}

	if hits == nil {
		hits = []any{}
	}
	res := host.OrderedObject{
		{Key: "query", Value: ga.queryText},
		{Key: "totalHits", Value: len(hits)},
		{Key: "truncated", Value: truncated},
		{Key: "hits", Value: hits},
	}
	return r.toValue(v, res)
}
