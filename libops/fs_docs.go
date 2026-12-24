package libops

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func (r *Runtime) bindFSDocsHelpers(v *vm.VM, libObj value.Value) error {
	methods := []struct {
		name string
		fn   vm.HostFunc
	}{
		{"read", r.opRead},
		{"readFile", r.opRead},
		{"exists", r.opExists},
		{"range", r.opRange},
		{"slices", r.opSlices},
		{"aroundLine", r.opAroundLine},
		{"readJson", r.opReadJSON},
		{"glob", r.opGlob},
		{"listFiles", r.opGlob},
		{"tree", r.opTree},
		{"toc", r.opTOC},
		{"sections", r.opSections},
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

// lib.read(path, opts?) / lib.read({ path|file, start|startLine?, end|endLine?, maxBytes? }) / lib.readFile(...)
func (r *Runtime) opRead(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.read(path, opts?) requires a string path or { path|file } object")
	}
	var path string
	maxBytes := r.cfg.MaxBytes
	startLine := 0
	endLine := 0

	applyReadOpts := func(m map[string]any) {
		if n, ok := optInt(m, "maxBytes"); ok && n > 0 && n < maxBytes {
			maxBytes = n
		}
		if n, ok := optInt(m, "start"); ok && n > 0 {
			startLine = n
		} else if n, ok := optInt(m, "startLine"); ok && n > 0 {
			startLine = n
		}
		if n, ok := optInt(m, "end"); ok && n > 0 {
			endLine = n
		} else if n, ok := optInt(m, "endLine"); ok && n > 0 {
			endLine = n
		}
	}

	if args[0].IsString() {
		path = v.Arena().ReadString(args[0].RefOffset())
	} else if args[0].IsObject() {
		raw, err := r.toGo(v, args[0])
		if err != nil {
			return value.Undefined(), err
		}
		m, ok := raw.(map[string]any)
		if !ok {
			return value.Undefined(), v.ThrowTypeError("lib.read(path, opts?) requires a string path or { path|file } object")
		}
		p, ok := optString(m, "path")
		if !ok || p == "" {
			p, ok = optString(m, "file")
		}
		if !ok || p == "" {
			return value.Undefined(), v.ThrowTypeError("lib.read({ path|file }) requires a non-empty path or file")
		}
		path = p
		applyReadOpts(m)
	} else {
		return value.Undefined(), v.ThrowTypeError("lib.read(path, opts?) requires a string path or { path|file } object")
	}

	if len(args) >= 2 && args[1].IsObject() {
		opts, err := r.toGo(v, args[1])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
			applyReadOpts(m)
		}
	}

	data, _, _, err := r.readFileBounded(path, maxBytes)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	content := string(data)
	if startLine > 0 || endLine > 0 {
		lines, err := meteredSplitLines(v, content)
		if err != nil {
			return value.Undefined(), err
		}
		s, e := clampLineRange(startLine, endLine, len(lines))
		if len(lines) > 0 && s >= 1 && s <= e && e <= len(lines) {
			content = strings.Join(lines[s-1:e], "\n")
		} else {
			content = ""
		}
	}
	return v.NewString(content)
}

// lib.exists(path) returns true for an existing file or directory within WorkspaceRoot,
// false when absent, and throws SecurityError on workspace escape or blocked secret paths.
func (r *Runtime) opExists(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.exists(path) requires a string path")
	}
	path := v.Arena().ReadString(args[0].RefOffset())
	if err := v.ChargeFuel(2 + uint64(len(path))/64); err != nil {
		return value.Undefined(), err
	}
	resolved, err := r.resolvePath(path)
	if err != nil {
		msg := err.Error()
		if !strings.Contains(msg, "SecurityError") {
			msg = "SecurityError: " + msg
		}
		return value.Undefined(), v.ThrowError(msg)
	}
	root, rel, err := r.openWorkspacePath(resolved)
	if err != nil {
		return value.Undefined(), v.ThrowError("SecurityError: " + err.Error())
	}
	_, statErr := statWorkspaceEntry(root, rel)
	if statErr == nil {
		return value.Bool(true), nil
	}
	if errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, syscall.ENOTDIR) {
		return value.Bool(false), nil
	}
	msg := statErr.Error()
	if !strings.Contains(msg, "SecurityError") {
		msg = "SecurityError: " + msg
	}
	return value.Undefined(), v.ThrowError(msg)
}

// lib.range(path, start, end)
func (r *Runtime) opRange(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 3 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.range(path, start, end) requires (path, start, end)")
	}
	path := v.Arena().ReadString(args[0].RefOffset())
	start := int(args[1].AsFloat64())
	end := int(args[2].AsFloat64())

	slice, err := r.readLineSlice(v, path, start, end, false)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}
	return r.toValue(v, slice)
}

// lib.slices(itemsOrPath, start?, end?)
// Form 1: lib.slices(path, start?, end?) -> { path, start, end, totalLines, content }
// Form 2: lib.slices([{ path|file, start|startLine?, end|endLine? }, ...]) -> [...]
func (r *Runtime) opSlices(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.slices requires a path or array of slice specs")
	}
	if args[0].IsString() {
		path := v.Arena().ReadString(args[0].RefOffset())
		start := 1
		end := 0
		if len(args) >= 2 && args[1].IsNumber() {
			start = int(args[1].AsFloat64())
		}
		if len(args) >= 3 && args[2].IsNumber() {
			end = int(args[2].AsFloat64())
		}
		slice, err := r.readLineSlice(v, path, start, end, true)
		if err != nil {
			if isFuelError(err) {
				return value.Undefined(), err
			}
			return value.Undefined(), v.ThrowError(err.Error())
		}
		return r.toValue(v, slice)
	}

	if fastOut, handled, ferr := r.trySlicesFast(v, args[0]); handled {
		return fastOut, ferr
	}

	rawSpecs, err := r.toGo(v, args[0])
	if err != nil {
		return value.Undefined(), err
	}
	specs, ok := rawSpecs.([]any)
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.slices: first argument must be a path string or array of slice specs")
	}
	if len(specs) > r.cfg.MaxFiles {
		specs = specs[:r.cfg.MaxFiles]
	}

	results := make([]any, 0, len(specs))
	totalBytes := 0
	for _, rawSpec := range specs {
		m, ok := rawSpec.(map[string]any)
		if !ok {
			return value.Undefined(), v.ThrowTypeError("lib.slices: each spec must be an object")
		}
		p, ok := optString(m, "path")
		if !ok {
			p, ok = optString(m, "file")
		}
		if !ok || p == "" {
			return value.Undefined(), v.ThrowTypeError("lib.slices: spec requires path or file")
		}
		start := 1
		if n, ok := optInt(m, "start"); ok && n > 0 {
			start = n
		} else if n, ok := optInt(m, "startLine"); ok && n > 0 {
			start = n
		}
		end := 0
		if n, ok := optInt(m, "end"); ok && n > 0 {
			end = n
		} else if n, ok := optInt(m, "endLine"); ok && n > 0 {
			end = n
		}
		slice, err := r.readLineSlice(v, p, start, end, true)
		if err != nil {
			if isFuelError(err) {
				return value.Undefined(), err
			}
			return value.Undefined(), v.ThrowError(err.Error())
		}
		if content, ok := slice["content"].(string); ok {
			if totalBytes+len(content) > r.cfg.MaxBytes {
				remain := r.cfg.MaxBytes - totalBytes
				if remain <= 0 {
					break
				}
				slice["content"] = truncateText(content, remain, remain, "\n... [truncated]")
				slice["truncated"] = true
				totalBytes = r.cfg.MaxBytes
				results = append(results, slice)
				break
			}
			totalBytes += len(content)
		}
		results = append(results, slice)
	}
	return r.toValue(v, results)
}

// lib.aroundLine(path, line, radius = 15)
func (r *Runtime) opAroundLine(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 2 || !args[0].IsString() || !args[1].IsNumber() {
		return value.Undefined(), v.ThrowTypeError("lib.aroundLine(path, line, radius?) requires (path, line)")
	}
	path := v.Arena().ReadString(args[0].RefOffset())
	line := int(args[1].AsFloat64())
	if line < 1 {
		line = 1
	}
	radius := 15
	if len(args) >= 3 && args[2].IsNumber() {
		radius = int(args[2].AsFloat64())
		if radius < 0 {
			radius = 0
		}
	}
	start := line - radius
	if start < 1 {
		start = 1
	}
	end := line + radius

	slice, err := r.readLineSlice(v, path, start, end, true)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}
	slice["line"] = line
	return r.toValue(v, slice)
}

func (r *Runtime) trySlicesFast(v *vm.VM, specsVal value.Value) (value.Value, bool, error) {
	if r.cfg.Limits != host.DefaultConvertLimits() {
		return value.Undefined(), false, nil
	}
	a := v.Arena()
	if !specsVal.IsObject() || a.CellKindOf(specsVal.RefOffset()) != arena.KindArray || v.IsCallable(specsVal) {
		return value.Undefined(), false, nil
	}
	n := int(a.ArrayLen(specsVal.RefOffset()))
	if n > r.cfg.MaxFiles {
		n = r.cfg.MaxFiles
	}
	if n > 64 {
		return value.Undefined(), false, nil
	}
	type sliceSpec struct {
		path  string
		start int
		end   int
	}
	var stackSpecs [16]sliceSpec
	specs := stackSpecs[:0]
	for i := 0; i < n; i++ {
		el := a.ArrayGet(specsVal.RefOffset(), uint32(i))
		if !el.IsObject() || a.CellKindOf(el.RefOffset()) != arena.KindObject || a.CellFlagsOf(el.RefOffset()) != 0 || v.IsCallable(el) {
			return value.Undefined(), false, nil
		}
		var pathStr string
		if pv, ok := v.ObjectGet(el, "path"); ok && pv.IsString() {
			pathStr = a.ReadString(pv.RefOffset())
		} else if fv, ok := v.ObjectGet(el, "file"); ok && fv.IsString() {
			pathStr = a.ReadString(fv.RefOffset())
		} else {
			return value.Undefined(), false, nil
		}
		if pathStr == "" {
			return value.Undefined(), false, nil
		}
		start := 1
		if sv, ok := v.ObjectGet(el, "start"); ok && sv.IsNumber() {
			if iv := int(sv.AsFloat64()); iv > 0 {
				start = iv
			}
		} else if sv, ok := v.ObjectGet(el, "startLine"); ok && sv.IsNumber() {
			if iv := int(sv.AsFloat64()); iv > 0 {
				start = iv
			}
		}
		end := 0
		if ev, ok := v.ObjectGet(el, "end"); ok && ev.IsNumber() {
			if iv := int(ev.AsFloat64()); iv > 0 {
				end = iv
			}
		} else if ev, ok := v.ObjectGet(el, "endLine"); ok && ev.IsNumber() {
			if iv := int(ev.AsFloat64()); iv > 0 {
				end = iv
			}
		}
		specs = append(specs, sliceSpec{path: pathStr, start: start, end: end})
	}

	arrVal, err := v.NewArray(uint32(len(specs)))
	if err != nil {
		return value.Undefined(), true, err
	}
	poArr := v.PushPinOff(arrVal.RefOffset())
	totalBytes := 0
	for _, sp := range specs {
		relPath, s, e, totalLines, truncated, content, err := r.readLineSliceFields(v, sp.path, sp.start, sp.end, true)
		if err != nil {
			v.PopPinOff(poArr)
			if isFuelError(err) {
				return value.Undefined(), true, err
			}
			return value.Undefined(), true, v.ThrowError(err.Error())
		}
		stopAfter := false
		if totalBytes+len(content) > r.cfg.MaxBytes {
			remain := r.cfg.MaxBytes - totalBytes
			if remain <= 0 {
				break
			}
			content = truncateText(content, remain, remain, "\n... [truncated]")
			truncated = true
			totalBytes = r.cfg.MaxBytes
			stopAfter = true
		} else {
			totalBytes += len(content)
		}

		obj, err := v.NewObjectWithCap(6)
		if err != nil {
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		poObj := v.PushPinOff(obj.RefOffset())
		pVal, err := v.NewString(relPath)
		if err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		if err := v.ObjectSetPinned(poObj, "path", pVal); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		if err := v.ObjectSetPinned(poObj, "start", value.NumberOrInt32(float64(s))); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		if err := v.ObjectSetPinned(poObj, "end", value.NumberOrInt32(float64(e))); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		if err := v.ObjectSetPinned(poObj, "totalLines", value.NumberOrInt32(float64(totalLines))); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		if err := v.ObjectSetPinned(poObj, "truncated", value.Bool(truncated)); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		cVal, err := v.NewString(content)
		if err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		if err := v.ObjectSetPinned(poObj, "content", cVal); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		objOut := value.ObjectRef(v.PopPinOff(poObj))
		if err := v.ArrayPushPinned(poArr, objOut); err != nil {
			v.PopPinOff(poArr)
			return value.Undefined(), true, err
		}
		if stopAfter {
			break
		}
	}
	return value.ObjectRef(v.PopPinOff(poArr)), true, nil
}

func (r *Runtime) readLineSlice(v *vm.VM, path string, start, end int, numbered bool) (map[string]any, error) {
	relPath, s, e, totalLines, truncated, content, err := r.readLineSliceFields(v, path, start, end, numbered)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"path":       relPath,
		"start":      s,
		"end":        e,
		"totalLines": totalLines,
		"truncated":  truncated,
		"content":    content,
	}, nil
}

func (r *Runtime) readLineSliceFields(v *vm.VM, path string, start, end int, numbered bool) (relPath string, s, e, totalLines int, truncated bool, content string, err error) {
	resolved, err := r.resolvePath(path)
	if err != nil {
		return "", 0, 0, 0, false, "", err
	}
	bp := getFileBuf()
	defer putFileBuf(bp)
	data, truncated, err := r.readResolvedFileBoundedInto(resolved, path, r.cfg.MaxBytes, *bp)
	if err != nil {
		return "", 0, 0, 0, false, "", err
	}
	if cap(data) >= cap(*bp) {
		*bp = data[:0]
	}
	if err := v.ChargeFuel(1 + uint64(len(data))/32); err != nil {
		return "", 0, 0, 0, false, "", err
	}
	totalLines = 0
	if len(data) > 0 {
		totalLines = 1 + bytesCountNewlines(data)
	}
	s, e = clampLineRange(start, end, totalLines)

	if s <= e && totalLines > 0 {
		if !numbered && bytesIndexByte(data, '\r') < 0 {
			sliceStart, sliceEnd := -1, -1
			lineNum := 0
			for pos := 0; pos <= len(data); {
				if pos == len(data) {
					if data[len(data)-1] != '\n' {
						break
					}
					lineNum++
					if lineNum > e {
						break
					}
					if lineNum == s {
						sliceStart = len(data)
					}
					if lineNum == e {
						sliceEnd = len(data)
						break
					}
					pos++
					continue
				}
				nl := bytesIndexByte(data[pos:], '\n')
				var lineEnd int
				if nl < 0 {
					lineEnd = len(data)
				} else {
					lineEnd = pos + nl
				}
				lineNum++
				if lineNum > e {
					break
				}
				if lineNum == s {
					sliceStart = pos
				}
				if lineNum == e {
					sliceEnd = lineEnd
					break
				}
				if nl < 0 {
					break
				}
				pos = lineEnd + 1
			}
			if sliceStart >= 0 && sliceEnd >= sliceStart {
				content = string(data[sliceStart:sliceEnd])
			}
			return r.relSlash(resolved), s, e, totalLines, truncated, r.clampOutput(content), nil
		}
		var sb strings.Builder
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
				nl := bytesIndexByte(data[pos:], '\n')
				if nl < 0 {
					lineBytes = data[pos:]
					pos = len(data) + 1
				} else {
					endPos := pos + nl
					if endPos > pos && data[endPos-1] == '\r' {
						lineBytes = data[pos : endPos-1]
					} else {
						lineBytes = data[pos:endPos]
					}
					pos = endPos + 1
				}
			}
			lineNum++
			if lineNum > e {
				break
			}
			if lineNum >= s {
				if lineNum > s {
					sb.WriteByte('\n')
				}
				if numbered {
					sb.WriteString(strconv.Itoa(lineNum))
					sb.WriteString(": ")
				}
				sb.Write(lineBytes)
			}
		}
		content = sb.String()
	}
	return r.relSlash(resolved), s, e, totalLines, truncated, r.clampOutput(content), nil
}

func bytesIndexByte(b []byte, c byte) int {
	s := unsafe.String(unsafe.SliceData(b), len(b))
	return strings.IndexByte(s, c)
}

func bytesCountNewlines(b []byte) int {
	s := unsafe.String(unsafe.SliceData(b), len(b))
	return strings.Count(s, "\n")
}

func clampLineRange(start, end, totalLines int) (int, int) {
	if totalLines == 0 {
		return 1, 0
	}
	if start < 1 {
		start = 1
	}
	if end <= 0 || end > totalLines {
		end = totalLines
	}
	if start > totalLines {
		return totalLines + 1, totalLines
	}
	if end < start {
		end = start
	}
	return start, end
}

// lib.readJson(path)
func (r *Runtime) opReadJSON(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.readJson(path) requires a string path")
	}
	path := v.Arena().ReadString(args[0].RefOffset())
	data, truncated, _, err := r.readFileBounded(path, r.cfg.MaxBytes)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	if err := v.ChargeFuel(1 + uint64(len(data))/32); err != nil {
		return value.Undefined(), err
	}
	if truncated {
		return value.Undefined(), v.ThrowRangeError(fmt.Sprintf("lib.readJson: file %q exceeds MaxBytes (%d)", path, r.cfg.MaxBytes))
	}
	var parsed any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return value.Undefined(), v.ThrowError(fmt.Sprintf("lib.readJson: invalid JSON in %q: %v", path, err))
	}
	return r.toValue(v, parsed)
}

// lib.glob(dirOrPattern?, opts?) / lib.listFiles(dirOrPattern?, opts?)
// opts: { cwd?, maxDepth?, limit? }
func (r *Runtime) opGlob(v *vm.VM, args []value.Value) (value.Value, error) {
	patternOrDir := "."
	cwd := "."
	maxDepth := 0 // 0 = unlimited
	limit := r.cfg.MaxFiles

	if len(args) >= 1 && args[0].IsString() {
		patternOrDir = v.Arena().ReadString(args[0].RefOffset())
	}
	if len(args) >= 2 && args[1].IsObject() {
		opts, err := r.toGo(v, args[1])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
			if s, ok := optString(m, "cwd"); ok && s != "" {
				cwd = s
			}
			if n, ok := optInt(m, "maxDepth"); ok && n > 0 {
				maxDepth = n
			}
			if n, ok := optInt(m, "limit"); ok && n > 0 && n < limit {
				limit = n
			}
		}
	}

	files, err := r.globFiles(v, patternOrDir, cwd, maxDepth, limit)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}
	if r.cfg.Limits == host.DefaultConvertLimits() {
		outArr, err := v.NewArray(uint32(len(files)))
		if err != nil {
			return value.Undefined(), err
		}
		poArr := v.PushPinOff(outArr.RefOffset())
		for _, f := range files {
			fs, err := v.NewString(f)
			if err != nil {
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
			if err := v.ArrayPushPinned(poArr, fs); err != nil {
				v.PopPinOff(poArr)
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(v.PopPinOff(poArr)), nil
	}
	return r.toValue(v, files)
}

func (r *Runtime) resolveGlobSearchRoot(v *vm.VM, patternOrDir, cwd, baseDir string, maxDepth int) (searchRoot, globPat string, depthOffset int, immediate []string, done bool, err error) {
	if !hasGlobMeta(patternOrDir) {
		target := patternOrDir
		if cwd != "." && cwd != "" && !filepath.IsAbs(patternOrDir) {
			target = filepath.Join(cwd, patternOrDir)
		}
		resolved, err := r.resolvePath(target)
		if err != nil {
			return "", "", 0, nil, false, err
		}
		info, err := r.workspaceStat(resolved)
		if err != nil {
			return "", "", 0, nil, false, err
		}
		if !info.IsDir() {
			return "", "", 0, []string{r.relSlash(resolved)}, true, v.ChargeFuel(1)
		}
		return resolved, "**/*", 0, nil, false, nil
	}
	sr, pat, singleFile, dOff, empty, err := r.narrowGlobRoot(patternOrDir, cwd, baseDir)
	if err != nil {
		return "", "", 0, nil, false, err
	}
	if empty {
		return "", "", 0, []string{}, true, nil
	}
	if singleFile != "" {
		if maxDepth > 0 && r.singleFileDepthFromBase(baseDir, singleFile) > maxDepth {
			return "", "", 0, []string{}, true, v.ChargeFuel(1)
		}
		return "", "", 0, []string{singleFile}, true, v.ChargeFuel(1)
	}
	if maxDepth > 0 && dOff >= maxDepth {
		return "", "", 0, []string{}, true, nil
	}
	return sr, pat, dOff, nil, false, nil
}

func (r *Runtime) singleFileDepthFromBase(baseDir, singleFile string) int {
	relFromBase := singleFile
	if baseDir != r.resolvedRoot {
		if rel, rerr := filepath.Rel(baseDir, filepath.Join(r.resolvedRoot, filepath.FromSlash(singleFile))); rerr == nil {
			relFromBase = filepath.ToSlash(rel)
		}
	}
	return strings.Count(relFromBase, "/") + 1
}

func (r *Runtime) globFiles(v *vm.VM, patternOrDir, cwd string, maxDepth, limit int) ([]string, error) {
	if limit <= 0 || limit > r.cfg.MaxFiles {
		limit = r.cfg.MaxFiles
	}
	baseDir, err := r.resolvePath(cwd)
	if err != nil {
		return nil, err
	}
	searchRoot, globPat, depthOffset, immediate, done, err := r.resolveGlobSearchRoot(v, patternOrDir, cwd, baseDir, maxDepth)
	if err != nil || done {
		return immediate, err
	}

	gm := compileGlobMatcher(globPat)
	results := make([]string, 0, min(limit, 64))
	errLimit := errors.New("limit reached")
	searchRootRel := r.relSlash(searchRoot)
	walkErr := r.workspaceWalkDir(searchRoot, v.ChargeFuel, func(rel string, d walkDirEntry, err error) error {
		if err != nil {
			if isFuelError(err) {
				return err
			}
			return nil
		}
		if rel == searchRootRel {
			return nil
		}
		relSlash, ok := relUnderSearchRoot(searchRootRel, rel)
		if !ok {
			return nil
		}
		depth := depthOffset + strings.Count(relSlash, "/") + 1

		if !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}

		outPath := rel
		if d.IsDir() {
			if isDefaultSkippedDir(d.Name()) {
				return fs.SkipDir
			}
			if isBlockedSecretRelPath(outPath) {
				return fs.SkipDir
			}
			if maxDepth > 0 && depth > maxDepth {
				return fs.SkipDir
			}
			if !gm.canMatchDirPrefix(relSlash) {
				return fs.SkipDir
			}
			return nil
		}
		if maxDepth > 0 && depth > maxDepth {
			return nil
		}
		if isBlockedSecretRelPath(outPath) {
			return nil
		}
		matched, merr := gm.matchMetered(relSlash, v.ChargeFuel)
		if merr != nil {
			return merr
		}
		if matched {
			results = append(results, outPath)
			if len(results) >= limit {
				return errLimit
			}
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errLimit) {
		return nil, walkErr
	}
	sort.Strings(results)
	return results, nil
}

// lib.tree(dir = ".", opts?)
// opts: { maxDepth = 3, limit = 120 }
func (r *Runtime) opTree(v *vm.VM, args []value.Value) (value.Value, error) {
	dir := "."
	maxDepth := 3
	limit := 120
	if r.cfg.MaxFiles < limit {
		limit = r.cfg.MaxFiles
	}

	if len(args) >= 1 && args[0].IsString() {
		dir = v.Arena().ReadString(args[0].RefOffset())
	}
	if len(args) >= 2 && args[1].IsObject() {
		opts, err := r.toGo(v, args[1])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
			if n, ok := optInt(m, "maxDepth"); ok && n > 0 {
				maxDepth = n
			}
			if n, ok := optInt(m, "limit"); ok && n > 0 {
				if n > r.cfg.MaxFiles {
					n = r.cfg.MaxFiles
				}
				limit = n
			}
		}
	}

	root, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	info, err := r.workspaceStat(root)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	if !info.IsDir() {
		if err := v.ChargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		return v.NewString(r.relSlash(root))
	}

	var lines []string
	truncated := false
	relRoot := r.relSlash(root)
	var walk func(relCur string, depth int) error
	walk = func(relCur string, depth int) error {
		if depth > maxDepth || truncated {
			return nil
		}
		entries, err := r.treeReadDir(relCur, v.ChargeFuel)
		if err != nil {
			if isFuelError(err) {
				return err
			}
			if relCur == relRoot {
				return nil
			}
			return nil
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() && isDefaultSkippedDir(name) {
				continue
			}
			fullRel := joinRelSlash(relCur, name)
			if isBlockedSecretRelPath(fullRel) {
				continue
			}
			if !e.IsDir() && !e.Type().IsRegular() {
				continue
			}

			if len(lines) >= limit {
				truncated = true
				return nil
			}
			indent := strings.Repeat("  ", depth-1)
			if e.IsDir() {
				lines = append(lines, indent+name+"/")
				if err := walk(fullRel, depth+1); err != nil {
					return err
				}
			} else {
				lines = append(lines, indent+name)
			}
		}
		return nil
	}
	if err := walk(relRoot, 1); err != nil {
		return value.Undefined(), err
	}
	if truncated {
		lines = append(lines, fmt.Sprintf("... (truncated at %d entries)", limit))
	}
	return v.NewString(r.clampOutput(strings.Join(lines, "\n")))
}

func (r *Runtime) treeReadDir(relSlash string, charge func(uint64) error) ([]walkDirEntry, error) {
	if entries, handled, err := r.readDirRelFast(relSlash, charge); handled {
		return entries, err
	}
	abs := filepath.Join(r.resolvedRoot, filepath.FromSlash(relSlash))
	des, err := r.workspaceReadDir(abs, charge)
	if err != nil {
		return nil, err
	}
	out := make([]walkDirEntry, 0, len(des))
	for _, e := range des {
		out = append(out, walkDirEntry{name: e.Name(), mode: e.Type(), known: true})
	}
	return out, nil
}

type mdHeading struct {
	Level   int
	Title   string
	Line    int // 1-based
	EndLine int // 1-based inclusive
}

// resolveMarkdownInput treats mdPathOrText as a sandbox-confined file path if it is
// a single line pointing to an existing file (rejecting traversal attempts fail-closed),
// otherwise as raw Markdown text.
func (r *Runtime) resolveMarkdownInput(mdPathOrText string) (string, error) {
	if strings.ContainsRune(mdPathOrText, '\n') || strings.ContainsRune(mdPathOrText, '\r') {
		return mdPathOrText, nil
	}
	trimmed := strings.TrimSpace(mdPathOrText)
	if trimmed == "" {
		return "", nil
	}
	if r.resolvedRoot != "" {
		resolved, err := r.resolvePath(trimmed)
		if err != nil {
			if errors.Is(err, ErrSandboxEscape) || strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "..") {
				return "", err
			}
			return mdPathOrText, nil
		}
		info, serr := r.workspaceStat(resolved)
		if serr == nil && !info.IsDir() {
			data, _, rerr := r.readResolvedFileBounded(resolved, trimmed, min(r.cfg.MaxBytes, maxTextBytes))
			if rerr != nil {
				return "", rerr
			}
			return string(data), nil
		}
	}
	return mdPathOrText, nil
}

func (r *Runtime) resolveMarkdownHeadings(v *vm.VM, mdPathOrText string) ([]mdHeading, error) {
	if strings.ContainsRune(mdPathOrText, '\n') || strings.ContainsRune(mdPathOrText, '\r') {
		return parseMarkdownHeadingsOnly(mdPathOrText, false), nil
	}
	trimmed := strings.TrimSpace(mdPathOrText)
	if trimmed == "" {
		return nil, nil
	}
	if r.resolvedRoot != "" {
		resolved, err := r.resolvePath(trimmed)
		if err != nil {
			if errors.Is(err, ErrSandboxEscape) || strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "..") {
				return nil, err
			}
			return parseMarkdownHeadingsOnly(mdPathOrText, false), nil
		}
		bp := getFileBuf()
		defer putFileBuf(bp)
		data, _, rerr := r.readResolvedFileBoundedInto(resolved, trimmed, r.cfg.MaxBytes, *bp)
		if rerr == nil {
			if cap(data) >= cap(*bp) {
				*bp = data[:0]
			}
			if len(data) == 0 {
				return nil, nil
			}
			s := unsafe.String(unsafe.SliceData(data), len(data))
			if err := v.ChargeFuel(1 + uint64(len(s))/64); err != nil {
				return nil, err
			}
			return parseMarkdownHeadingsOnly(s, true), nil
		}
		if !errors.Is(rerr, os.ErrNotExist) && !errors.Is(rerr, errPathIsDir) {
			return nil, rerr
		}
	}
	return parseMarkdownHeadingsOnly(mdPathOrText, false), nil
}

func parseMarkdownHeadingsOnly(md string, cloneTitles bool) []mdHeading {
	var headings []mdHeading
	inFence := false
	fenceChar := byte(0)
	lineNum := 0
	totalLines := 0

	for pos := 0; pos <= len(md); {
		var line string
		if pos == len(md) {
			if len(md) == 0 || md[len(md)-1] != '\n' {
				break
			}
			lineNum++
			totalLines = lineNum
			break
		}
		nl := strings.IndexByte(md[pos:], '\n')
		if nl < 0 {
			line = md[pos:]
			pos = len(md) + 1
		} else {
			end := pos + nl
			if end > pos && md[end-1] == '\r' {
				line = md[pos : end-1]
			} else {
				line = md[pos:end]
			}
			pos = end + 1
		}
		lineNum++
		totalLines = lineNum

		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			ch := trimmed[0]
			if !inFence {
				inFence = true
				fenceChar = ch
			} else if ch == fenceChar {
				inFence = false
				fenceChar = 0
			}
			continue
		}
		if inFence {
			continue
		}
		if len(trimmed) > 0 && trimmed[0] == '#' {
			level := 0
			for level < len(trimmed) && level < 6 && trimmed[level] == '#' {
				level++
			}
			if level > 0 && level < len(trimmed) && (trimmed[level] == ' ' || trimmed[level] == '\t') {
				title := strings.TrimSpace(trimmed[level:])
				title = strings.TrimRight(title, "#")
				title = strings.TrimSpace(title)
				if cloneTitles {
					title = strings.Clone(title)
				}
				headings = append(headings, mdHeading{
					Level: level,
					Title: title,
					Line:  lineNum,
				})
			}
		}
	}

	for i := range headings {
		end := totalLines
		for j := i + 1; j < len(headings); j++ {
			if headings[j].Level <= headings[i].Level {
				end = headings[j].Line - 1
				break
			}
		}
		headings[i].EndLine = end
	}
	return headings
}

func parseMarkdownHeadings(lines []string) ([]mdHeading, []string) {
	var headings []mdHeading
	inFence := false
	fenceChar := byte(0)

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			ch := trimmed[0]
			if !inFence {
				inFence = true
				fenceChar = ch
			} else if ch == fenceChar {
				inFence = false
				fenceChar = 0
			}
			continue
		}
		if inFence {
			continue
		}
		if len(trimmed) > 0 && trimmed[0] == '#' {
			level := 0
			for level < len(trimmed) && level < 6 && trimmed[level] == '#' {
				level++
			}
			if level > 0 && level < len(trimmed) && (trimmed[level] == ' ' || trimmed[level] == '\t') {
				title := strings.TrimSpace(trimmed[level:])
				title = strings.TrimRight(title, "#")
				title = strings.TrimSpace(title)
				headings = append(headings, mdHeading{
					Level: level,
					Title: title,
					Line:  i + 1,
				})
			}
		}
	}

	// Compute EndLine for each heading (stops before the next heading of equal or higher level).
	totalLines := len(lines)
	for i := range headings {
		end := totalLines
		for j := i + 1; j < len(headings); j++ {
			if headings[j].Level <= headings[i].Level {
				end = headings[j].Line - 1
				break
			}
		}
		headings[i].EndLine = end
	}
	return headings, lines
}

// lib.toc(mdPathOrText)
func (r *Runtime) opTOC(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.toc(mdPathOrText) requires a string")
	}
	raw, err := boundedText(v, args[0], maxTextBytes)
	if err != nil {
		return value.Undefined(), err
	}
	if err := v.ChargeFuel(1 + uint64(len(raw))/64); err != nil {
		return value.Undefined(), err
	}
	headings, err := r.resolveMarkdownHeadings(v, raw)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(err.Error())
	}
	if len(headings) > 64 || r.cfg.Limits != host.DefaultConvertLimits() {
		out := make([]any, len(headings))
		for i, h := range headings {
			out[i] = host.OrderedObject{
				{Key: "level", Value: h.Level},
				{Key: "title", Value: h.Title},
				{Key: "line", Value: h.Line},
				{Key: "endLine", Value: h.EndLine},
			}
		}
		return r.toValue(v, out)
	}
	arrVal, err := v.NewArray(uint32(len(headings)))
	if err != nil {
		return value.Undefined(), err
	}
	poArr := v.PushPinOff(arrVal.RefOffset())
	for _, h := range headings {
		obj, err := v.NewObjectWithCap(4)
		if err != nil {
			v.PopPinOff(poArr)
			return value.Undefined(), err
		}
		poObj := v.PushPinOff(obj.RefOffset())
		if err := v.ObjectSetPinned(poObj, "level", value.NumberOrInt32(float64(h.Level))); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), err
		}
		titleVal, err := v.NewString(h.Title)
		if err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), err
		}
		if err := v.ObjectSetPinned(poObj, "title", titleVal); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), err
		}
		if err := v.ObjectSetPinned(poObj, "line", value.NumberOrInt32(float64(h.Line))); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), err
		}
		if err := v.ObjectSetPinned(poObj, "endLine", value.NumberOrInt32(float64(h.EndLine))); err != nil {
			v.PopPinOff(poObj)
			v.PopPinOff(poArr)
			return value.Undefined(), err
		}
		objOut := value.ObjectRef(v.PopPinOff(poObj))
		if err := v.ArrayPushPinned(poArr, objOut); err != nil {
			v.PopPinOff(poArr)
			return value.Undefined(), err
		}
	}
	return value.ObjectRef(v.PopPinOff(poArr)), nil
}

// lib.sections(mdPathOrText, headingPattern, opts?)
// opts: { maxSections = 3, maxLines = 120, isRegex = false }
func (r *Runtime) opSections(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 2 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.sections(mdPathOrText, headingPattern, opts?) requires 2 arguments")
	}
	raw, err := boundedText(v, args[0], maxTextBytes)
	if err != nil {
		return value.Undefined(), err
	}
	md, err := r.resolveMarkdownInput(raw)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	maxSections := 3
	maxLines := 120
	isRegex := false
	if len(args) >= 3 && args[2].IsObject() {
		opts, err := r.toGo(v, args[2])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
			if n, ok := optInt(m, "maxSections"); ok && n > 0 {
				maxSections = n
			}
			if n, ok := optInt(m, "maxLines"); ok && n > 0 {
				maxLines = n
			}
			if b, ok := optBool(m, "isRegex"); ok {
				isRegex = b
			}
		}
	}
	if maxSections > r.cfg.MaxMatches {
		maxSections = r.cfg.MaxMatches
	}

	matcher, err := buildMatcher(v, args[1], isRegex, false)
	if err != nil {
		return value.Undefined(), matcherTypeError(v, err)
	}

	lines, err := meteredSplitLines(v, md)
	if err != nil {
		return value.Undefined(), err
	}
	if !matcher.allow(len(md)) {
		return value.Undefined(), matcher.err
	}
	headings, lines := parseMarkdownHeadings(lines)
	var out []any
	for _, h := range headings {
		if !matcher.match(h.Title) {
			continue
		}
		startIdx := h.Line - 1
		endIdx := h.EndLine
		if endIdx > len(lines) {
			endIdx = len(lines)
		}
		secLines := lines[startIdx:endIdx]
		truncated := false
		if len(secLines) > maxLines {
			secLines = secLines[:maxLines]
			truncated = true
		}
		content := r.clampOutput(strings.Join(secLines, "\n"))
		out = append(out, host.OrderedObject{
			{Key: "level", Value: h.Level},
			{Key: "title", Value: h.Title},
			{Key: "line", Value: h.Line},
			{Key: "endLine", Value: h.EndLine},
			{Key: "truncated", Value: truncated},
			{Key: "content", Value: content},
			{Key: "text", Value: content},
		})
		if len(out) >= maxSections {
			break
		}
	}
	if out == nil {
		out = []any{}
	}
	return r.toValue(v, out)
}

func isFuelError(err error) bool {
	return errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrInterrupted)
}

func matcherTypeError(v *vm.VM, err error) error {
	if isFuelError(err) {
		return err
	}
	return v.ThrowTypeError(err.Error())
}

// Charge once per input buffer before matching potentially many lines.
type textMatcher struct {
	v            *vm.VM
	match        func(string) bool
	complexity   int
	err          error
	literal      string
	literalBytes []byte
}

func (m *textMatcher) allow(n int) bool {
	if m.err == nil {
		if n > maxTextBytes {
			m.err = m.v.ThrowRangeError("match input exceeds byte limit")
		} else {
			m.err = m.v.ChargeFuel(1 + uint64(n)*uint64(m.complexity)/256)
		}
	}
	return m.err == nil
}

func buildMatcher(v *vm.VM, val value.Value, forceRegex, caseSensitive bool) (*textMatcher, error) {
	m := &textMatcher{v: v, complexity: 1}
	pattern, flags, isRE := v.RegExpParts(val)
	if !isRE {
		limit := maxTextBytes
		if forceRegex {
			limit = maxRE2PatternBytes
		}
		var err error
		pattern, err = boundedText(v, val, limit)
		if err != nil {
			return nil, err
		}
		if !caseSensitive {
			flags = "i"
		}
	}
	if isRE || forceRegex {
		re, err := compileRE2(v, pattern, flags)
		if err != nil {
			return nil, err
		}
		m.match, m.complexity = re.MatchString, re.complexity
		return m, nil
	}
	if len(pattern) > maxTextBytes {
		return nil, v.ThrowRangeError("query exceeds byte limit")
	}
	if err := v.ChargeFuel(1 + uint64(len(pattern))/64); err != nil {
		return nil, err
	}
	if caseSensitive {
		m.literal = pattern
		m.literalBytes = []byte(pattern)
		m.match = func(s string) bool { return strings.Contains(s, pattern) }
	} else {
		q := strings.ToLower(pattern)
		m.match = func(s string) bool { return strings.Contains(strings.ToLower(s), q) }
	}
	return m, nil
}

const maxRE2PatternBytes = 4096
const maxRE2Complexity = 1024

type boundedRE2 struct {
	*regexp.Regexp
	complexity int
}

func compileRE2(v *vm.VM, pattern, flags string) (*boundedRE2, error) {
	if len(pattern) > maxRE2PatternBytes || len(flags) > 16 {
		return nil, v.ThrowRangeError("RE2 pattern exceeds byte limit")
	}
	if err := v.ChargeFuel(1 + uint64(len(pattern))/8); err != nil {
		return nil, err
	}
	prefix := ""
	for _, f := range "ims" {
		if strings.ContainsRune(flags, f) {
			prefix += string(f)
		}
	}
	expr := pattern
	if prefix != "" {
		expr = "(?" + prefix + ")" + pattern
	}
	parsed, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil, fmt.Errorf("invalid RE2 regex: %w", err)
	}
	complexity := re2Cost(parsed)
	if complexity > maxRE2Complexity {
		return nil, v.ThrowRangeError("RE2 pattern exceeds complexity limit")
	}
	if err := v.ChargeFuel(uint64(complexity)); err != nil {
		return nil, err
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid RE2 regex: %w", err)
	}
	return &boundedRE2{re, complexity}, nil
}

// Count expanded repetitions before regexp.Compile simplifies the syntax tree.
func re2Cost(re *syntax.Regexp) int {
	cost := 1 + len(re.Rune)
	for _, sub := range re.Sub {
		cost += re2Cost(sub)
		if cost > maxRE2Complexity {
			return maxRE2Complexity + 1
		}
	}
	if re.Op == syntax.OpRepeat {
		cost *= max(1, re.Min+1, re.Max)
	}
	return min(cost, maxRE2Complexity+1)
}
