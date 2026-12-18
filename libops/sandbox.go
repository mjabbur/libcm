package libops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

var errPathIsDir = errors.New("path is a directory")

var fileBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

func getFileBuf() *[]byte {
	return fileBufPool.Get().(*[]byte)
}

func putFileBuf(bp *[]byte) {
	if cap(*bp) <= 64*1024 {
		*bp = (*bp)[:0]
		fileBufPool.Put(bp)
	}
}

// resolvePath confines relOrAbs strictly inside r.resolvedRoot.
// It rejects NUL bytes, lexical path traversal (..), absolute paths outside
// WorkspaceRoot, and symlinks resolving outside WorkspaceRoot (fail-closed).
func (r *Runtime) resolvePath(relOrAbs string) (string, error) {
	if r.resolvedRoot == "" {
		return "", fmt.Errorf("%w: WorkspaceRoot is not configured", ErrDisabled)
	}
	if strings.ContainsRune(relOrAbs, 0) {
		return "", fmt.Errorf("%w: NUL byte in path", ErrSandboxEscape)
	}

	raw := strings.TrimSpace(relOrAbs)
	if raw == "" {
		raw = "."
	}

	var candidate string
	if filepath.IsAbs(raw) {
		candidate = filepath.Clean(raw)
	} else {
		candidate = filepath.Clean(filepath.Join(r.resolvedRoot, raw))
	}

	if !isWithinRoot(r.resolvedRoot, candidate) {
		return "", fmt.Errorf("%w: %q", ErrSandboxEscape, relOrAbs)
	}
	if candidate == r.resolvedRoot {
		return candidate, nil
	}
	if len(r.resolvedRoot) > 1 && len(candidate) > len(r.resolvedRoot)+1 && candidate[len(r.resolvedRoot)] == os.PathSeparator && strings.HasPrefix(candidate, r.resolvedRoot) {
		rel := candidate[len(r.resolvedRoot)+1:]
		allRegular := true
		for i := 0; i <= len(rel); i++ {
			if i == len(rel) || rel[i] == os.PathSeparator {
				sub := candidate[:len(r.resolvedRoot)+1+i]
				info, lerr := os.Lstat(sub)
				if lerr != nil || info.Mode()&os.ModeSymlink != 0 {
					allRegular = false
					break
				}
			}
		}
		if allRegular {
			return candidate, nil
		}
	}

	// Resolve symlinks on candidate if it exists, otherwise on its nearest existing ancestor.
	resolved, err := filepath.EvalSymlinks(candidate)
	if err == nil {
		resolved = filepath.Clean(resolved)
		if !isWithinRoot(r.resolvedRoot, resolved) {
			return "", fmt.Errorf("%w: symlink %q resolves outside workspace", ErrSandboxEscape, relOrAbs)
		}
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%w: cannot resolve %q: %v", ErrSandboxEscape, relOrAbs, err)
	}

	// Walk up to the nearest existing ancestor to ensure no intermediate symlink escapes.
	cur := candidate
	var suffix []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("%w: %q", ErrSandboxEscape, relOrAbs)
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if realAnc, aerr := filepath.EvalSymlinks(cur); aerr == nil {
			realAnc = filepath.Clean(realAnc)
			if !isWithinRoot(r.resolvedRoot, realAnc) {
				return "", fmt.Errorf("%w: symlink ancestor of %q resolves outside workspace", ErrSandboxEscape, relOrAbs)
			}
			// Reconstruct resolved path with remaining non-existent suffix.
			parts := make([]string, 0, len(suffix)+1)
			parts = append(parts, realAnc)
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			final := filepath.Clean(filepath.Join(parts...))
			if !isWithinRoot(r.resolvedRoot, final) {
				return "", fmt.Errorf("%w: %q", ErrSandboxEscape, relOrAbs)
			}
			return final, nil
		}
	}
}

func isWithinRoot(root, target string) bool {
	if target == root {
		return true
	}
	if len(target) > len(root) && root != "/" && target[len(root)] == os.PathSeparator && strings.HasPrefix(target, root) {
		return true
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

func (r *Runtime) relSlash(absPath string) string {
	if len(absPath) > len(r.resolvedRoot) && r.resolvedRoot != "/" && absPath[len(r.resolvedRoot)] == os.PathSeparator && strings.HasPrefix(absPath, r.resolvedRoot) {
		return filepath.ToSlash(absPath[len(r.resolvedRoot)+1:])
	}
	if absPath == r.resolvedRoot {
		return "."
	}
	rel, err := filepath.Rel(r.resolvedRoot, absPath)
	if err != nil {
		return filepath.ToSlash(absPath)
	}
	return filepath.ToSlash(rel)
}

// readFileBounded reads at most maxBytes bytes from a sandbox-confined file path.
// It returns the content, whether the file was truncated, and any error.
func (r *Runtime) readFileBounded(relOrAbs string, maxBytes int) (data []byte, truncated bool, resolved string, err error) {
	resolved, err = r.resolvePath(relOrAbs)
	if err != nil {
		return nil, false, "", err
	}
	data, truncated, err = r.readResolvedFileBounded(resolved, relOrAbs, maxBytes)
	return data, truncated, resolved, err
}

func (r *Runtime) readResolvedFileBounded(resolved, origLabel string, maxBytes int) (data []byte, truncated bool, err error) {
	return r.readResolvedFileBoundedInto(resolved, origLabel, maxBytes, nil)
}

func (r *Runtime) readResolvedFileBoundedInto(resolved, origLabel string, maxBytes int, scratch []byte) (data []byte, truncated bool, err error) {
	if maxBytes <= 0 || maxBytes > r.cfg.MaxBytes {
		maxBytes = r.cfg.MaxBytes
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if info.IsDir() {
		return nil, false, fmt.Errorf("%w: %q", errPathIsDir, origLabel)
	}

	size := info.Size()
	if size <= 0 {
		lr := io.LimitReader(f, int64(maxBytes)+1)
		buf, err := io.ReadAll(lr)
		if err != nil {
			return nil, false, err
		}
		if len(buf) > maxBytes {
			return buf[:maxBytes], true, nil
		}
		return buf, false, nil
	}

	capHint := int(size)
	if capHint > maxBytes {
		capHint = maxBytes
	}
	var buf []byte
	if cap(scratch) >= capHint+1 {
		buf = scratch[:0]
	} else {
		buf = make([]byte, 0, capHint+1)
	}
	for len(buf) < capHint+1 {
		if len(buf) == cap(buf) {
			break
		}
		n, rerr := f.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, false, rerr
		}
	}
	if len(buf) > maxBytes {
		return buf[:maxBytes], true, nil
	}
	return buf, false, nil
}

// isDefaultSkippedDir reports directories skipped by default during recursive workspace walks.
func isDefaultSkippedDir(name string) bool {
	switch name {
	case ".git", "node_modules":
		return true
	default:
		return false
	}
}

type globMatcher struct {
	matchAll  bool
	extSuffix string // e.g. ".go" for "**/*.go"
	pSegs     []string
}

func compileGlobMatcher(pattern string) globMatcher {
	pattern = filepath.ToSlash(filepath.Clean(pattern))
	if pattern == "." || pattern == "**" || pattern == "**/*" {
		return globMatcher{matchAll: true}
	}
	if strings.HasPrefix(pattern, "**/*") {
		rest := pattern[4:]
		if len(rest) > 0 && !strings.ContainsAny(rest, "/*?[\\") {
			return globMatcher{extSuffix: rest}
		}
	}
	return globMatcher{pSegs: strings.Split(pattern, "/")}
}

func (m globMatcher) match(relPath string) bool {
	if m.matchAll {
		return true
	}
	relPath = filepath.ToSlash(filepath.Clean(relPath))
	if m.extSuffix != "" {
		return strings.HasSuffix(relPath, m.extSuffix)
	}
	sSegs := strings.Split(relPath, "/")
	return matchSegments(m.pSegs, sSegs)
}

// matchGlob matches a slash-separated relative path against a glob pattern supporting
// '*', '?', and '**' path segments.
func matchGlob(pattern, relPath string) bool {
	return compileGlobMatcher(pattern).match(relPath)
}

func matchSegments(pSegs, sSegs []string) bool {
	for len(pSegs) > 0 {
		p := pSegs[0]
		if p == "**" {
			// Skip consecutive ** segments.
			for len(pSegs) > 1 && pSegs[1] == "**" {
				pSegs = pSegs[1:]
			}
			if len(pSegs) == 1 {
				return true
			}
			rest := pSegs[1:]
			for i := 0; i <= len(sSegs); i++ {
				if matchSegments(rest, sSegs[i:]) {
					return true
				}
			}
			return false
		}
		if len(sSegs) == 0 {
			return false
		}
		ok, err := filepath.Match(p, sSegs[0])
		if err != nil || !ok {
			return false
		}
		pSegs = pSegs[1:]
		sSegs = sSegs[1:]
	}
	return len(sSegs) == 0
}

// validateGlobPattern validates the non-glob prefix of a pattern and returns
// a normalized pattern relative to baseDir. Glob metacharacters cannot be
// passed to resolvePath directly, so resolving the static prefix is the
// fail-closed equivalent for symlink confinement.
func (r *Runtime) validateGlobPattern(pattern, cwd, baseDir string) (string, error) {
	if err := checkGlobLexicalSafety(pattern); err != nil {
		return "", err
	}
	clean := filepath.Clean(pattern)
	patternBase, err := r.normalizeGlobBase(pattern, clean, baseDir)
	if err != nil {
		return "", err
	}
	if err := r.resolveStaticGlobPrefix(patternBase, cwd); err != nil {
		return "", err
	}
	return filepath.ToSlash(patternBase), nil
}

func checkGlobLexicalSafety(pattern string) error {
	if strings.ContainsRune(pattern, 0) {
		return fmt.Errorf("%w: NUL byte in glob pattern", ErrSandboxEscape)
	}
	for _, seg := range strings.Split(filepath.ToSlash(pattern), "/") {
		if seg == ".." {
			return fmt.Errorf("%w: glob pattern %q contains '..'", ErrSandboxEscape, pattern)
		}
	}
	return nil
}

func (r *Runtime) normalizeGlobBase(pattern, clean, baseDir string) (string, error) {
	if !filepath.IsAbs(clean) {
		return clean, nil
	}
	if !isWithinRoot(r.resolvedRoot, clean) {
		return "", fmt.Errorf("%w: glob pattern %q", ErrSandboxEscape, pattern)
	}
	rel, err := filepath.Rel(baseDir, clean)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: glob pattern %q is outside search directory", ErrSandboxEscape, pattern)
	}
	return rel, nil
}

func (r *Runtime) resolveStaticGlobPrefix(patternBase, cwd string) error {
	// Resolve everything before the first metacharacter. This catches both
	// lexical escapes and a static directory symlink that escapes the root.
	parts := strings.Split(filepath.ToSlash(patternBase), "/")
	static := make([]string, 0, len(parts))
	for _, part := range parts {
		if hasGlobMeta(part) {
			break
		}
		static = append(static, part)
	}
	if len(static) == 0 {
		return nil
	}
	prefix := filepath.FromSlash(strings.Join(static, "/"))
	if cwd != "." && cwd != "" && !filepath.IsAbs(prefix) {
		prefix = filepath.Join(cwd, prefix)
	}
	_, err := r.resolvePath(prefix)
	return err
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// limitedBuffer caps bytes written to prevent unbounded subprocess output.
type limitedBuffer struct {
	buf       bytes.Buffer
	maxBytes  int
	truncated bool
}

func (lb *limitedBuffer) Write(p []byte) (int, error) {
	if lb.maxBytes <= 0 {
		return len(p), nil
	}
	remain := lb.maxBytes - lb.buf.Len()
	if remain <= 0 {
		lb.truncated = true
		return len(p), nil
	}
	if len(p) > remain {
		lb.buf.Write(p[:remain])
		lb.truncated = true
		return len(p), nil
	}
	lb.buf.Write(p)
	return len(p), nil
}

func runBoundedCommand(ctx context.Context, dir, bin string, args []string, extraEnv []string, maxOutputBytes int) (string, string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		baseEnv := os.Environ()
		filtered := make([]string, 0, len(baseEnv)+len(extraEnv))
		for _, entry := range baseEnv {
			skip := false
			for _, ex := range extraEnv {
				if eq := strings.IndexByte(ex, '='); eq > 0 && strings.HasPrefix(entry, ex[:eq+1]) {
					skip = true
					break
				}
			}
			if !skip {
				filtered = append(filtered, entry)
			}
		}
		filtered = append(filtered, extraEnv...)
		cmd.Env = filtered
	}
	stdout := &limitedBuffer{maxBytes: maxOutputBytes}
	stderr := &limitedBuffer{maxBytes: maxOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	return stdout.buf.String(), stderr.buf.String(), err
}
