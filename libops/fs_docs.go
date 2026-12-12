package libops

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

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
	for _, m := range methods {
		if err := setHostMethod(v, libObj, m.name, m.fn); err != nil {
			return err
		}
	}
	return nil
}

// lib.read(path, opts?) / lib.readFile(path, opts?)
// opts: { start?, end?, startLine?, endLine?, maxBytes? }
func (r *Runtime) opRead(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 1 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.read(path, opts?) requires a string path")
	}
	path := v.Arena().ReadString(args[0].RefOffset())
	maxBytes := r.cfg.MaxBytes
	startLine := 0
	endLine := 0

	if len(args) >= 2 && args[1].IsObject() {
		opts, err := r.toGo(v, args[1])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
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
	}

	data, _, _, err := r.readFileBounded(path, maxBytes)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	content := string(data)
	if startLine > 0 || endLine > 0 {
		lines := splitLines(content)
		s, e := clampLineRange(startLine, endLine, len(lines))
		if s <= e {
			content = strings.Join(lines[s-1:e], "\n")
		} else {
			content = ""
		}
	}
	return v.NewString(content)
}

// lib.range(path, start, end)
func (r *Runtime) opRange(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 3 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.range(path, start, end) requires (path, start, end)")
	}
	path := v.Arena().ReadString(args[0].RefOffset())
	start := int(args[1].AsFloat64())
	end := int(args[2].AsFloat64())

	slice, err := r.readLineSlice(path, start, end, false)
	if err != nil {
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
		slice, err := r.readLineSlice(path, start, end, true)
		if err != nil {
			return value.Undefined(), v.ThrowError(err.Error())
		}
		return r.toValue(v, slice)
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
		slice, err := r.readLineSlice(p, start, end, true)
		if err != nil {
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

	slice, err := r.readLineSlice(path, start, end, true)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	slice["line"] = line
	return r.toValue(v, slice)
}

func (r *Runtime) readLineSlice(path string, start, end int, numbered bool) (map[string]any, error) {
	data, truncated, resolved, err := r.readFileBounded(path, r.cfg.MaxBytes)
	if err != nil {
		return nil, err
	}
	lines := splitLines(string(data))
	totalLines := len(lines)
	s, e := clampLineRange(start, end, totalLines)

	var content string
	if s <= e && totalLines > 0 {
		selected := lines[s-1 : e]
		if numbered {
			content = formatNumberedLines(selected, s, ": ", false)
		} else {
			content = strings.Join(selected, "\n")
		}
	}
	return map[string]any{
		"path":       r.relSlash(resolved),
		"start":      s,
		"end":        e,
		"totalLines": totalLines,
		"truncated":  truncated,
		"content":    r.clampOutput(content),
	}, nil
}

func clampLineRange(start, end, totalLines int) (int, int) {
	if totalLines == 0 {
		return 0, 0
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

	files, err := r.globFiles(patternOrDir, cwd, maxDepth, limit)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	return r.toValue(v, files)
}

func (r *Runtime) globFiles(patternOrDir, cwd string, maxDepth, limit int) ([]string, error) {
	if limit <= 0 || limit > r.cfg.MaxFiles {
		limit = r.cfg.MaxFiles
	}
	baseDir, err := r.resolvePath(cwd)
	if err != nil {
		return nil, err
	}

	var searchRoot string
	var globPat string
	if hasGlobMeta(patternOrDir) {
		searchRoot = baseDir
		globPat = filepath.ToSlash(patternOrDir)
		// Reject explicit traversal in glob patterns fail-closed.
		for _, seg := range strings.Split(globPat, "/") {
			if seg == ".." {
				return nil, fmt.Errorf("%w: glob pattern %q contains '..'", ErrSandboxEscape, patternOrDir)
			}
		}
	} else {
		target := patternOrDir
		if cwd != "." && cwd != "" && !filepath.IsAbs(patternOrDir) {
			target = filepath.Join(cwd, patternOrDir)
		}
		resolved, err := r.resolvePath(target)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return []string{r.relSlash(resolved)}, nil
		}
		searchRoot = resolved
		globPat = "**/*"
	}

	results := make([]string, 0, min(limit, 64))
	errLimit := errors.New("limit reached")
	walkErr := filepath.WalkDir(searchRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == searchRoot {
			return nil
		}
		relFromBase, relErr := filepath.Rel(searchRoot, path)
		if relErr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(relFromBase)
		depth := strings.Count(relSlash, "/") + 1

		// Check symlinks so escaping symlinks are never traversed or returned.
		if d.Type()&os.ModeSymlink != 0 {
			real, serr := filepath.EvalSymlinks(path)
			if serr != nil || !isWithinRoot(r.resolvedRoot, filepath.Clean(real)) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}

		if d.IsDir() {
			if isDefaultSkippedDir(d.Name()) {
				return filepath.SkipDir
			}
			if maxDepth > 0 && depth > maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if maxDepth > 0 && depth > maxDepth {
			return nil
		}
		if matchGlob(globPat, relSlash) {
			results = append(results, r.relSlash(path))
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
	info, err := os.Stat(root)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	if !info.IsDir() {
		return v.NewString(r.relSlash(root))
	}

	var lines []string
	truncated := false
	var walk func(cur string, depth int)
	walk = func(cur string, depth int) {
		if depth > maxDepth || truncated {
			return
		}
		entries, err := os.ReadDir(cur)
		if err != nil {
			return
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Name() < entries[j].Name()
		})
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() && isDefaultSkippedDir(name) {
				continue
			}
			full := filepath.Join(cur, name)
			if e.Type()&os.ModeSymlink != 0 {
				real, serr := filepath.EvalSymlinks(full)
				if serr != nil || !isWithinRoot(r.resolvedRoot, filepath.Clean(real)) {
					continue
				}
			}
			if len(lines) >= limit {
				truncated = true
				return
			}
			indent := strings.Repeat("  ", depth-1)
			if e.IsDir() {
				lines = append(lines, indent+name+"/")
				walk(full, depth+1)
			} else {
				lines = append(lines, indent+name)
			}
		}
	}
	walk(root, 1)
	if truncated {
		lines = append(lines, fmt.Sprintf("... (truncated at %d entries)", limit))
	}
	return v.NewString(r.clampOutput(strings.Join(lines, "\n")))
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
	// If it looks like a path escape attempt, enforce sandbox fail-closed rather than treating as markdown.
	if strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "..") {
		if r.resolvedRoot != "" {
			if _, err := r.resolvePath(trimmed); err != nil {
				return "", err
			}
		}
	}
	if r.resolvedRoot != "" {
		resolved, err := r.resolvePath(trimmed)
		if err != nil {
			if errors.Is(err, ErrSandboxEscape) {
				return "", err
			}
			return mdPathOrText, nil
		}
		info, serr := os.Stat(resolved)
		if serr == nil && !info.IsDir() {
			data, _, _, rerr := r.readFileBounded(trimmed, r.cfg.MaxBytes)
			if rerr != nil {
				return "", rerr
			}
			return string(data), nil
		}
	}
	return mdPathOrText, nil
}

func parseMarkdownHeadings(md string) ([]mdHeading, []string) {
	lines := splitLines(md)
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
	raw := v.Arena().ReadString(args[0].RefOffset())
	md, err := r.resolveMarkdownInput(raw)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	headings, _ := parseMarkdownHeadings(md)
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

// lib.sections(mdPathOrText, headingPattern, opts?)
// opts: { maxSections = 3, maxLines = 120, isRegex = false }
func (r *Runtime) opSections(v *vm.VM, args []value.Value) (value.Value, error) {
	if len(args) < 2 || !args[0].IsString() {
		return value.Undefined(), v.ThrowTypeError("lib.sections(mdPathOrText, headingPattern, opts?) requires 2 arguments")
	}
	raw := v.Arena().ReadString(args[0].RefOffset())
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
		return value.Undefined(), v.ThrowTypeError(err.Error())
	}

	headings, lines := parseMarkdownHeadings(md)
	var out []any
	for _, h := range headings {
		if !matcher(h.Title) {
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
		content := strings.Join(secLines, "\n")
		out = append(out, host.OrderedObject{
			{Key: "level", Value: h.Level},
			{Key: "title", Value: h.Title},
			{Key: "line", Value: h.Line},
			{Key: "endLine", Value: h.EndLine},
			{Key: "truncated", Value: truncated},
			{Key: "content", Value: r.clampOutput(content)},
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

func buildMatcher(v *vm.VM, val value.Value, forceRegex, caseSensitive bool) (func(string) bool, error) {
	if pat, flags, ok := v.RegExpParts(val); ok {
		re, err := compileRE2(pat, flags)
		if err != nil {
			return nil, err
		}
		return re.MatchString, nil
	}
	query := v.ToString(val)
	if forceRegex {
		flags := ""
		if !caseSensitive {
			flags = "i"
		}
		re, err := compileRE2(query, flags)
		if err != nil {
			return nil, err
		}
		return re.MatchString, nil
	}
	if caseSensitive {
		return func(s string) bool { return strings.Contains(s, query) }, nil
	}
	lq := strings.ToLower(query)
	return func(s string) bool { return strings.Contains(strings.ToLower(s), lq) }, nil
}

func compileRE2(pattern, flags string) (*regexp.Regexp, error) {
	prefix := ""
	if strings.Contains(flags, "i") {
		prefix += "i"
	}
	if strings.Contains(flags, "m") {
		prefix += "m"
	}
	if strings.Contains(flags, "s") {
		prefix += "s"
	}
	expr := pattern
	if prefix != "" {
		expr = "(?" + prefix + ")" + pattern
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid RE2 regex %q: %w", pattern, err)
	}
	return re, nil
}
