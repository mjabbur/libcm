package libops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

var errPathIsDir = errors.New("path is a directory")

var (
	fileBufMu   sync.Mutex
	fileBufList []*[]byte
)

func getFileBuf() *[]byte {
	fileBufMu.Lock()
	if n := len(fileBufList); n > 0 {
		bp := fileBufList[n-1]
		fileBufList[n-1] = nil
		fileBufList = fileBufList[:n-1]
		fileBufMu.Unlock()
		*bp = (*bp)[:0]
		return bp
	}
	fileBufMu.Unlock()
	b := make([]byte, 0, 64*1024)
	return &b
}

func putFileBuf(bp *[]byte) {
	if cap(*bp) > 512*1024 {
		return
	}
	*bp = (*bp)[:0]
	fileBufMu.Lock()
	if len(fileBufList) < 2 {
		fileBufList = append(fileBufList, bp)
	}
	fileBufMu.Unlock()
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
	if isBlockedSecretRelPath(r.relSlash(candidate)) {
		return "", fmt.Errorf("%w: %q", ErrBlockedPath, relOrAbs)
	}
	if err := r.checkWorkspaceRoot(); err != nil {
		return "", err
	}
	// Fast path: when every component of candidate inside the pinned workspace
	// Root exists and is not a symlink, candidate is already canonical without
	// re-lstat'ing ancestor directories above WorkspaceRoot via EvalSymlinks.
	if r.root != nil && r.verifyCanonicalInRoot(candidate) {
		return candidate, nil
	}
	resolved, err := r.resolveLongestAncestor(candidate, relOrAbs)
	if err != nil {
		return "", err
	}
	root, rel, err := r.openWorkspacePath(resolved)
	if err != nil {
		return "", err
	}
	// Check resolved path through Root for consistent escape errors. This
	// check is not authorization: every caller must also perform I/O via Root.
	if _, err := root.Stat(rel); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return "", fmt.Errorf("%w: %q: %v", ErrSandboxEscape, relOrAbs, err)
	}
	return resolved, nil
}

func (r *Runtime) verifyCanonicalInRoot(candidate string) bool {
	if candidate == r.resolvedRoot {
		_, err := r.root.Stat(".")
		return err == nil
	}
	if len(candidate) <= len(r.resolvedRoot) || r.resolvedRoot == "/" ||
		candidate[len(r.resolvedRoot)] != os.PathSeparator || !strings.HasPrefix(candidate, r.resolvedRoot) {
		return false
	}
	rel := candidate[len(r.resolvedRoot)+1:]
	for i := 0; i < len(rel); {
		sep := strings.IndexByte(rel[i:], os.PathSeparator)
		var end int
		isLast := false
		if sep < 0 {
			end = len(rel)
			isLast = true
		} else {
			end = i + sep
		}
		info, err := r.root.Lstat(rel[:end])
		if err != nil {
			return false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return false
		}
		if !isLast && !info.IsDir() {
			return false
		}
		i = end + 1
	}
	return true
}

// resolveLongestAncestor walks from candidate up to r.resolvedRoot, resolving
// symlinks on the longest existing ancestor (including dangling symlinks) and
// validating workspace confinement and secret-path blocking on the resolved
// ancestor combined with any non-existent trailing segments.
func (r *Runtime) resolveLongestAncestor(candidate, relOrAbs string) (string, error) {
	const maxSymlinkHops = 40
	cur := candidate
	var tail []string
	hops := 0

	joinTail := func(base string) string {
		if len(tail) == 0 {
			return filepath.Clean(base)
		}
		parts := make([]string, 0, len(tail)+1)
		parts = append(parts, base)
		for i := len(tail) - 1; i >= 0; i-- {
			parts = append(parts, tail[i])
		}
		return filepath.Clean(filepath.Join(parts...))
	}

	for cur != r.resolvedRoot {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			full := joinTail(resolved)
			if !isWithinRoot(r.resolvedRoot, full) {
				return "", fmt.Errorf("%w: symlink %q resolves outside workspace", ErrSandboxEscape, relOrAbs)
			}
			if isBlockedSecretRelPath(r.relSlash(full)) {
				return "", fmt.Errorf("%w: %q", ErrBlockedPath, relOrAbs)
			}
			return full, nil
		} else {
			if linfo, lerr := os.Lstat(cur); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
				hops++
				if hops > maxSymlinkHops {
					return "", fmt.Errorf("%w: too many symlink hops for %q", ErrSandboxEscape, relOrAbs)
				}
				target, rerr := os.Readlink(cur)
				if rerr != nil {
					return "", fmt.Errorf("%w: %q: %v", ErrSandboxEscape, relOrAbs, rerr)
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(cur), target)
				}
				target = filepath.Clean(target)
				full := joinTail(target)
				if !isWithinRoot(r.resolvedRoot, full) {
					return "", fmt.Errorf("%w: symlink %q resolves outside workspace", ErrSandboxEscape, relOrAbs)
				}
				if isBlockedSecretRelPath(r.relSlash(full)) {
					return "", fmt.Errorf("%w: %q", ErrBlockedPath, relOrAbs)
				}
				cur = target
				continue
			}
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				tail = append(tail, filepath.Base(cur))
				cur = parent
				continue
			}
			return "", fmt.Errorf("%w: %q: %v", ErrSandboxEscape, relOrAbs, err)
		}
	}
	return joinTail(r.resolvedRoot), nil
}

func isWithinRoot(root, target string) bool {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	if cleanTarget == cleanRoot {
		return true
	}
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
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
	root, rel, err := r.openWorkspacePath(resolved)
	if err != nil {
		return nil, false, err
	}
	slash := filepath.ToSlash(filepath.Clean(rel))
	if isBlockedSecretRelPath(slash) {
		return nil, false, fmt.Errorf("%w: %q", ErrBlockedPath, origLabel)
	}
	if slash != "" && slash != "." && slash != ".." && !strings.HasPrefix(slash, "/") && !strings.HasPrefix(slash, "../") {
		var cache dirRootCache
		defer cache.close()
		if d, tr, ferr, handled := r.readRelFileFast(slash, origLabel, maxBytes, scratch, &cache); handled {
			return d, tr, ferr
		}
	}
	return r.readRootFile(root, rel, origLabel, maxBytes, scratch)
}

func (r *Runtime) readRootFile(root *os.Root, rel, origLabel string, maxBytes int, scratch []byte) ([]byte, bool, error) {
	f, info, err := openWorkspaceEntry(root, rel)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	return readOpenedRegularFile(f, info, origLabel, maxBytes, scratch)
}

func readOpenedRegularFile(f *os.File, info fs.FileInfo, origLabel string, maxBytes int, scratch []byte) ([]byte, bool, error) {
	if info.IsDir() {
		return nil, false, fmt.Errorf("%w: %q", errPathIsDir, origLabel)
	}

	return readBounded(f.Read, info.Size(), maxBytes, scratch)
}

// Stat is only a sizing hint. Always probe for growth, without overflowing
// the limit for callers using MaxInt or preallocating an entire sparse file.
func readBounded(read func([]byte) (int, error), size int64, maxBytes int, scratch []byte) ([]byte, bool, error) {
	limit := maxBytes
	if limit < int(^uint(0)>>1) {
		limit++
	}
	hint := 512
	if size > 0 {
		hint = int(min(size, 1<<20)) + 1
	}
	buf := scratch[:0]
	if cap(buf) < min(hint, limit) {
		buf = make([]byte, 0, min(hint, limit))
	}
	for len(buf) < limit {
		if len(buf) == cap(buf) {
			newCap := len(buf) + min(len(buf), limit-len(buf))
			next := make([]byte, len(buf), newCap)
			copy(next, buf)
			buf = next
		}
		n, err := read(buf[len(buf):min(cap(buf), limit)])
		if n > 0 {
			buf = buf[:len(buf)+n]
		}
		if err == io.EOF || (err == nil && n == 0) {
			break
		}
		if err != nil {
			return nil, false, err
		}
	}
	if len(buf) > maxBytes {
		return buf[:maxBytes], true, nil
	}
	return buf, false, nil
}

type dirRootCache struct {
	r       *Runtime
	dirRel  string
	root    *os.Root
	cleanup func()
	fd      int
	hasFD   bool
	fdDir   string
}

func (c *dirRootCache) close() {
	c.closeFD()
	if c.cleanup != nil {
		c.cleanup()
		c.cleanup = nil
	}
	c.root = nil
	c.dirRel = ""
}

func (c *dirRootCache) rootFor(relSlash, origLabel string) (*os.Root, string, error) {
	slash := filepath.ToSlash(relSlash)
	dir := "."
	leaf := slash
	if i := strings.LastIndexByte(slash, '/'); i >= 0 {
		dir = slash[:i]
		leaf = slash[i+1:]
	}
	if c.root != nil && dir == c.dirRel {
		return c.root, leaf, nil
	}
	c.close()
	if dir == "." || dir == "" {
		c.root = c.r.root
		c.dirRel = "."
		return c.root, leaf, nil
	}
	root, cleanup, err := walkWorkspaceDirs(c.r.root, strings.Split(dir, "/"), origLabel)
	if err != nil {
		return nil, "", err
	}
	c.root = root
	c.cleanup = cleanup
	c.dirRel = dir
	return c.root, leaf, nil
}

// readRelFileBoundedInto reads a clean workspace-relative path produced by a
// validated workspace walk, reusing a cached pinned directory root across
// consecutive files in the same directory. Leaf symlink and identity checks
// are still enforced via openLeafInRoot.
func (r *Runtime) readRelFileBoundedInto(rel, origLabel string, maxBytes int, scratch []byte, cache *dirRootCache) ([]byte, bool, error) {
	if maxBytes <= 0 || maxBytes > r.cfg.MaxBytes {
		maxBytes = r.cfg.MaxBytes
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || strings.ContainsRune(clean, 0) {
		return nil, false, fmt.Errorf("%w: %q", ErrSandboxEscape, origLabel)
	}
	if isBlockedSecretRelPath(clean) {
		return nil, false, fmt.Errorf("%w: %q", ErrBlockedPath, origLabel)
	}
	cache.r = r
	if data, trunc, err, handled := r.readRelFileFast(clean, origLabel, maxBytes, scratch, cache); handled {
		return data, trunc, err
	}
	root, leaf, err := cache.rootFor(clean, clean)
	if err != nil {
		return nil, false, err
	}
	f, info, err := openLeafInRoot(root, filepath.FromSlash(leaf), clean, true)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	return readOpenedRegularFile(f, info, origLabel, maxBytes, scratch)
}

// isDefaultSkippedDir reports directories skipped by default during recursive workspace walks.
func isDefaultSkippedDir(name string) bool {
	switch strings.ToLower(name) {
	case ".git", ".ssh", ".aws", "node_modules":
		return true
	default:
		return false
	}
}

// isBlockedSecretRelPath reports whether a workspace-relative path references a
// protected secret/sensitive directory (.ssh, .aws, .git) or file (.env, .env.*
// except safe templates, id_rsa*, id_ed25519*, id_dsa*, id_ecdsa*, *.pem, *.key,
// *.crt, *.cer, *.der, *.p12, *.pfx, and explicit credential files).
// blockLower returns s lowercased without allocating for already-lowercase ASCII.
func blockLower(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return strings.ToLower(s)
		}
		if c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				} else if b[j] >= 0x80 {
					return strings.ToLower(s)
				}
			}
			return string(b)
		}
	}
	return s
}

func isBlockedSecretRelPath(rel string) bool {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "" || rel == "." {
		return false
	}
	start := 0
	for i := 0; i <= len(rel); i++ {
		if i == len(rel) || rel[i] == '/' {
			if seg := rel[start:i]; seg != "" && (isBlockedSecretDir(seg) || isBlockedSecretName(seg)) {
				return true
			}
			start = i + 1
		}
	}
	return false
}

func isBlockedSecretDir(seg string) bool {
	lower := blockLower(seg)
	norm := strings.TrimRight(lower, ". ")
	if norm == ".ssh" || norm == ".aws" || norm == ".git" {
		return true
	}
	if idx := strings.IndexByte(lower, ':'); idx >= 0 {
		prefix := strings.TrimRight(lower[:idx], ". ")
		if prefix == ".ssh" || prefix == ".aws" || prefix == ".git" {
			return true
		}
	}
	return false
}

func isBlockedSecretName(name string) bool {
	lower := blockLower(name)
	if matchBlockedSecretName(strings.TrimRight(lower, ". ")) {
		return true
	}
	if idx := strings.IndexByte(lower, ':'); idx >= 0 {
		if matchBlockedSecretName(strings.TrimRight(lower[:idx], ". ")) {
			return true
		}
	}
	return false
}

func matchBlockedSecretName(lowerBase string) bool {
	if lowerBase == "" {
		return false
	}
	if lowerBase == ".env" {
		return true
	}
	if strings.HasPrefix(lowerBase, ".env.") {
		for _, safe := range []string{".example", ".sample", ".template", ".dist", ".schema"} {
			if strings.HasSuffix(lowerBase, safe) {
				return false
			}
		}
		return true
	}
	switch lowerBase {
	case "credentials", "credentials.json", ".credentials", ".credentials.json":
		return true
	}
	for _, prefix := range []string{"id_rsa", "id_ed25519", "id_dsa", "id_ecdsa"} {
		if strings.HasPrefix(lowerBase, prefix) {
			return true
		}
	}
	for _, suffix := range []string{".pem", ".key", ".crt", ".cer", ".der", ".p12", ".pfx", ".credentials", ".credentials.json"} {
		if strings.HasSuffix(lowerBase, suffix) {
			return true
		}
	}
	return false
}

const maxGlobDoubleStars = 32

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
	raw := strings.Split(pattern, "/")
	pSegs := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "**" && len(pSegs) > 0 && pSegs[len(pSegs)-1] == "**" {
			continue
		}
		pSegs = append(pSegs, seg)
	}
	return globMatcher{pSegs: pSegs}
}

func (m globMatcher) match(relPath string) bool {
	matched, _ := m.matchWithSteps(relPath)
	return matched
}

func (m globMatcher) matchMetered(relPath string, charge func(uint64) error) (bool, error) {
	matched, steps := m.matchWithSteps(relPath)
	if charge != nil {
		if err := charge(1 + uint64(steps)/4); err != nil {
			return false, err
		}
	}
	return matched, nil
}

func (m globMatcher) matchWithSteps(relPath string) (bool, int) {
	if m.matchAll {
		return true, 1
	}
	relPath = filepath.ToSlash(filepath.Clean(relPath))
	if m.extSuffix != "" {
		return strings.HasSuffix(relPath, m.extSuffix), 1
	}
	sSegs := strings.Split(relPath, "/")
	return matchSegmentsDP(m.pSegs, sSegs)
}

// canMatchDirPrefix reports whether any regular file inside the directory at
// relDir (slash-separated, relative to searchRoot) can possibly match m.
// Returning false guarantees no descendant file can match, enabling fs.SkipDir.
func (m globMatcher) canMatchDirPrefix(relDir string) bool {
	if m.matchAll || m.extSuffix != "" {
		return true
	}
	if len(m.pSegs) == 0 {
		return false
	}
	segIdx := 0
	for pos := 0; pos < len(relDir); {
		slash := strings.IndexByte(relDir[pos:], '/')
		var seg string
		if slash < 0 {
			seg = relDir[pos:]
			pos = len(relDir)
		} else {
			seg = relDir[pos : pos+slash]
			pos += slash + 1
		}
		if seg == "" || seg == "." {
			continue
		}
		if segIdx >= len(m.pSegs) {
			return false
		}
		p := m.pSegs[segIdx]
		if p == "**" {
			return true
		}
		ok, err := filepath.Match(p, seg)
		if err != nil || !ok {
			return false
		}
		segIdx++
	}
	// A file inside this directory has at least segIdx+1 segments.
	return segIdx < len(m.pSegs)
}

// matchGlob matches a slash-separated relative path against a glob pattern supporting
// '*', '?', and '**' path segments.
func matchGlob(pattern, relPath string) bool {
	return compileGlobMatcher(pattern).match(relPath)
}

func matchSegments(pSegs, sSegs []string) bool {
	matched, _ := matchSegmentsDP(pSegs, sSegs)
	return matched
}

// matchSegmentsDP matches pattern segments against path segments in O(P*S) time
// using iterative dynamic programming to avoid exponential backtracking on
// patterns with multiple '**' segments.
func matchSegmentsDP(pSegs, sSegs []string) (bool, int) {
	sLen := len(sSegs)
	var prevArr, currArr [33]bool
	var prev, curr []bool
	if sLen < len(prevArr) {
		prev = prevArr[:sLen+1]
		curr = currArr[:sLen+1]
	} else {
		prev = make([]bool, sLen+1)
		curr = make([]bool, sLen+1)
	}
	prev[0] = true
	steps := 0

	for i := 0; i < len(pSegs); i++ {
		p := pSegs[i]
		if p == "**" {
			// Skip consecutive ** segments if called directly without compileGlobMatcher.
			for i+1 < len(pSegs) && pSegs[i+1] == "**" {
				i++
			}
			curr[0] = prev[0]
			anyTrue := curr[0]
			for j := 1; j <= sLen; j++ {
				curr[j] = prev[j] || curr[j-1]
				if curr[j] {
					anyTrue = true
				}
			}
			steps += sLen + 1
			if !anyTrue {
				return false, steps
			}
		} else {
			curr[0] = false
			anyTrue := false
			for j := 1; j <= sLen; j++ {
				if prev[j-1] {
					steps++
					ok, err := filepath.Match(p, sSegs[j-1])
					curr[j] = err == nil && ok
					if curr[j] {
						anyTrue = true
					}
				} else {
					curr[j] = false
				}
			}
			if !anyTrue {
				return false, steps
			}
		}
		prev, curr = curr, prev
	}
	return prev[sLen], steps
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
	if _, _, _, err := r.resolveStaticGlobPrefix(patternBase, cwd); err != nil {
		return "", err
	}
	return filepath.ToSlash(patternBase), nil
}

func checkGlobLexicalSafety(pattern string) error {
	if strings.ContainsRune(pattern, 0) {
		return fmt.Errorf("%w: NUL byte in glob pattern", ErrSandboxEscape)
	}
	doubleStars := 0
	prevDoubleStar := false
	for _, seg := range strings.Split(filepath.ToSlash(pattern), "/") {
		if seg == ".." {
			return fmt.Errorf("%w: glob pattern %q contains '..'", ErrSandboxEscape, pattern)
		}
		if seg == "**" {
			if !prevDoubleStar {
				doubleStars++
				if doubleStars > maxGlobDoubleStars {
					return fmt.Errorf("%w: glob pattern exceeds maximum '**' segments (%d)", ErrLimitExceeded, maxGlobDoubleStars)
				}
			}
			prevDoubleStar = true
		} else {
			prevDoubleStar = false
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

func (r *Runtime) resolveStaticGlobPrefix(patternBase, cwd string) (resolvedPrefix string, staticSegs []string, restSegs []string, err error) {
	// Resolve everything before the first metacharacter. This catches both
	// lexical escapes and a static directory symlink that escapes the root.
	parts := strings.Split(filepath.ToSlash(patternBase), "/")
	splitAt := 0
	for splitAt < len(parts) {
		part := parts[splitAt]
		if hasGlobMeta(part) {
			break
		}
		splitAt++
	}
	static := parts[:splitAt]
	rest := parts[splitAt:]
	if len(static) == 0 {
		return "", nil, rest, nil
	}
	prefix := filepath.FromSlash(strings.Join(static, "/"))
	if cwd != "." && cwd != "" && !filepath.IsAbs(prefix) {
		prefix = filepath.Join(cwd, prefix)
	}
	resolved, err := r.resolvePath(prefix)
	if err != nil {
		return "", nil, nil, err
	}
	return resolved, static, rest, nil
}

// narrowGlobRoot validates a glob pattern and narrows searchRoot to its static
// non-symlink directory prefix (e.g. "src/**/*.rs" -> searchRoot=".../src",
// pattern="**/*.rs") so unrelated sibling trees (like target/) are never walked.
func (r *Runtime) narrowGlobRoot(pattern, cwd, baseDir string) (searchRoot, globPat, singleFile string, depthOffset int, empty bool, err error) {
	if err := checkGlobLexicalSafety(pattern); err != nil {
		return "", "", "", 0, false, err
	}
	clean := filepath.Clean(pattern)
	patternBase, err := r.normalizeGlobBase(pattern, clean, baseDir)
	if err != nil {
		return "", "", "", 0, false, err
	}
	resolvedPrefix, staticSegs, restSegs, err := r.resolveStaticGlobPrefix(patternBase, cwd)
	if err != nil {
		return "", "", "", 0, false, err
	}
	patSlash := filepath.ToSlash(patternBase)
	if len(staticSegs) == 0 || len(restSegs) == 0 {
		return baseDir, patSlash, "", 0, false, nil
	}
	for _, seg := range staticSegs {
		if seg == "" || seg == "." {
			return baseDir, patSlash, "", 0, false, nil
		}
		if isDefaultSkippedDir(seg) {
			return "", "", "", 0, true, nil
		}
	}
	staticSlash := strings.Join(staticSegs, "/")
	expectedPrefix := filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(staticSlash)))
	if resolvedPrefix != expectedPrefix {
		// Static prefix traversed a workspace-internal symlink; keep walking from
		// baseDir to preserve exact non-symlink-following walk semantics.
		return baseDir, patSlash, "", 0, false, nil
	}
	info, serr := r.workspaceStat(resolvedPrefix)
	if serr != nil {
		if errors.Is(serr, os.ErrNotExist) || errors.Is(serr, syscall.ENOTDIR) {
			return "", "", "", 0, true, nil
		}
		return "", "", "", 0, false, serr
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() && compileGlobMatcher(patSlash).match(staticSlash) {
			rel := r.relSlash(resolvedPrefix)
			if !isBlockedSecretRelPath(rel) {
				return "", "", rel, 0, false, nil
			}
		}
		return "", "", "", 0, true, nil
	}
	return resolvedPrefix, strings.Join(restSegs, "/"), "", len(staticSegs), false, nil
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
		if len(p) > 0 {
			lb.truncated = true
		}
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
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "XDG_CONFIG_HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "LC_ALL=C"}, extraEnv...)
	cmd.WaitDelay = 250 * time.Millisecond
	configureCommand(cmd)
	stdout := &limitedBuffer{maxBytes: maxOutputBytes}
	stderr := &limitedBuffer{maxBytes: maxOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.Process != nil && cmd.Cancel != nil {
		_ = cmd.Cancel()
	}
	return stdout.buf.String(), stderr.buf.String(), err
}

// openWorkspacePath converts a previously checked absolute name to a rooted path.
// All actual filesystem access must use the returned root, never the absolute name.
func (r *Runtime) openWorkspacePath(abs string) (*os.Root, string, error) {
	if r.resolvedRoot == "" || !isWithinRoot(r.resolvedRoot, abs) {
		return nil, "", fmt.Errorf("%w: %q", ErrSandboxEscape, abs)
	}
	rel, err := filepath.Rel(r.resolvedRoot, abs)
	if err != nil {
		return nil, "", err
	}
	return r.root, rel, nil
}

func (r *Runtime) checkWorkspaceRoot() error {
	// Preserve the fail-closed root replacement check at operation entry. A
	// later replacement cannot redirect the rooted filesystem operations.
	info, err := os.Stat(r.resolvedRoot)
	if err != nil || !os.SameFile(info, r.rootInfo) {
		return fmt.Errorf("%w: workspace root identity changed", ErrSandboxEscape)
	}
	return nil
}

// rejectSymlinkComponents verifies via root.Lstat that no existing path
// component along rel (parent directories or leaf) is a symlink.
func rejectSymlinkComponents(root *os.Root, rel string) error {
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == "" || clean == "." {
		return nil
	}
	segs := strings.Split(clean, "/")
	prefix := ""
	for _, seg := range segs {
		if seg == "" || seg == "." {
			continue
		}
		if prefix == "" {
			prefix = seg
		} else {
			prefix = prefix + "/" + seg
		}
		info, err := root.Lstat(filepath.FromSlash(prefix))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink component %q is not allowed", ErrSandboxEscape, prefix)
		}
	}
	return nil
}

func openWorkspaceEntry(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	clean := filepath.ToSlash(filepath.Clean(name))
	if clean == "" || clean == "." {
		return openLeafInRoot(root, ".", name, false)
	}
	segs := strings.Split(clean, "/")
	curRoot, closeRoots, err := walkWorkspaceDirs(root, segs[:len(segs)-1], name)
	defer closeRoots()
	if err != nil {
		return nil, nil, err
	}
	return openLeafInRoot(curRoot, segs[len(segs)-1], name, true)
}

func statWorkspaceEntry(root *os.Root, name string) (fs.FileInfo, error) {
	clean := filepath.ToSlash(filepath.Clean(name))
	if clean == "" || clean == "." {
		return root.Lstat(".")
	}
	segs := strings.Split(clean, "/")
	curRoot, closeRoots, err := walkWorkspaceDirs(root, segs[:len(segs)-1], name)
	defer closeRoots()
	if err != nil {
		return nil, err
	}
	info, err := curRoot.Lstat(segs[len(segs)-1])
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: symlink %q is not allowed", ErrSandboxEscape, name)
	}
	return info, nil
}

func walkWorkspaceDirs(root *os.Root, dirs []string, origName string) (*os.Root, func(), error) {
	curRoot := root
	var openedRoots []*os.Root
	cleanup := func() {
		for i := len(openedRoots) - 1; i >= 0; i-- {
			_ = openedRoots[i].Close()
		}
	}
	for _, seg := range dirs {
		nextRoot, err := openWorkspaceDir(curRoot, seg, origName)
		if err != nil {
			cleanup()
			return nil, func() {}, err
		}
		openedRoots = append(openedRoots, nextRoot)
		curRoot = nextRoot
	}
	return curRoot, cleanup, nil
}

func openWorkspaceDir(curRoot *os.Root, seg, origName string) (*os.Root, error) {
	info, err := curRoot.Lstat(seg)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: symlink component %q in %q", ErrSandboxEscape, seg, origName)
	}
	if !info.IsDir() {
		return nil, &os.PathError{Op: "open", Path: origName, Err: syscall.ENOTDIR}
	}
	nextRoot, err := curRoot.OpenRoot(seg)
	if err != nil {
		return nil, err
	}
	nextInfo, err := nextRoot.Stat(".")
	if err != nil || !os.SameFile(info, nextInfo) || !nextInfo.IsDir() {
		_ = nextRoot.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: workspace directory %q changed identity", ErrSandboxEscape, seg)
	}
	return nextRoot, nil
}

func openLeafInRoot(curRoot *os.Root, leaf, origName string, rejectSymlink bool) (*os.File, fs.FileInfo, error) {
	before, err := curRoot.Lstat(leaf)
	if err != nil {
		return nil, nil, err
	}
	if rejectSymlink && before.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("%w: symlink %q is not allowed", ErrSandboxEscape, origName)
	}
	if !before.Mode().IsRegular() && !before.IsDir() {
		return nil, nil, fmt.Errorf("unsupported workspace file type: %q", origName)
	}
	f, err := curRoot.OpenFile(leaf, os.O_RDONLY|workspaceNonblock, 0)
	if err != nil {
		return nil, nil, err
	}
	after, err := verifySameFileIdentity(before, f, origName)
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, after, nil
}

func verifySameFileIdentity(before fs.FileInfo, f *os.File, origName string) (fs.FileInfo, error) {
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, after) || (!after.Mode().IsRegular() && !after.IsDir()) {
		return nil, fmt.Errorf("workspace entry changed type or identity: %q", origName)
	}
	return after, nil
}

func (r *Runtime) workspaceStat(abs string) (fs.FileInfo, error) {
	root, rel, err := r.openWorkspacePath(abs)
	if err != nil {
		return nil, err
	}
	info, err := root.Lstat(rel)
	if err == nil && !info.Mode().IsRegular() && !info.IsDir() {
		return nil, fmt.Errorf("unsupported workspace file type: %q", rel)
	}
	return info, err
}

func (r *Runtime) workspaceReadDir(abs string, charge func(uint64) error) ([]fs.DirEntry, error) {
	root, rel, err := r.openWorkspacePath(abs)
	if err != nil {
		return nil, err
	}
	return fs.ReadDir(workspaceFS{root: root, charge: charge}, filepath.ToSlash(rel))
}

type workspaceFS struct {
	root   *os.Root
	charge func(uint64) error
}

func (w workspaceFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, fs.ErrInvalid
	}
	f, _, err := openWorkspaceEntry(w.root, filepath.FromSlash(name))
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Charge while enumerating, before sorting, even for entries a caller filters
// out or never visits because it reaches its result limit.
func (w workspaceFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if w.charge != nil {
		if err := w.charge(1); err != nil {
			return nil, err
		}
	}
	file, err := w.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var entries []fs.DirEntry
	for {
		batch, err := file.(*os.File).ReadDir(64)
		if w.charge != nil {
			if fuelErr := w.charge(uint64(len(batch))); fuelErr != nil {
				return nil, fuelErr
			}
		}
		entries = append(entries, batch...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

type walkDirEntry struct {
	name  string
	mode  fs.FileMode
	known bool
	info  fs.FileInfo
}

func (d walkDirEntry) Name() string      { return d.name }
func (d walkDirEntry) IsDir() bool       { return d.mode.IsDir() }
func (d walkDirEntry) Type() fs.FileMode { return d.mode }
func (d walkDirEntry) Info() (fs.FileInfo, error) {
	if d.info != nil {
		return d.info, nil
	}
	return nil, fs.ErrInvalid
}

func walkDirEntryFromInfo(name string, info fs.FileInfo) walkDirEntry {
	return walkDirEntry{name: name, mode: info.Mode().Type(), known: true, info: info}
}

func openWalkStartRoot(root *os.Root, rel string) (*os.Root, func(), error) {
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == "" || clean == "." {
		return root, func() {}, nil
	}
	return walkWorkspaceDirs(root, strings.Split(clean, "/"), rel)
}

func (r *Runtime) workspaceWalkDir(abs string, charge func(uint64) error, visit func(string, walkDirEntry, error) error) error {
	root, rel, err := r.openWorkspacePath(abs)
	if err != nil {
		return err
	}
	relSlash, err := filepath.Rel(r.resolvedRoot, abs)
	if err != nil {
		return err
	}
	relSlash = filepath.ToSlash(relSlash)
	if relSlash == "" {
		relSlash = "."
	}
	if handled, ferr := r.walkDirFast(relSlash, charge, visit); handled {
		return ferr
	}
	startRoot, cleanup, err := openWalkStartRoot(root, rel)
	if err != nil {
		// Preserve fs.WalkDir behavior when abs is a regular file or error.
		info, serr := statWorkspaceEntry(root, rel)
		if serr != nil {
			return visit(relSlash, walkDirEntry{}, serr)
		}
		err = visit(relSlash, walkDirEntryFromInfo(pathBaseName(relSlash), info), nil)
		if errors.Is(err, fs.SkipDir) || errors.Is(err, fs.SkipAll) {
			return nil
		}
		return err
	}
	defer cleanup()

	info, err := startRoot.Stat(".")
	if err != nil {
		return visit(relSlash, walkDirEntry{}, err)
	}
	if err := visit(relSlash, walkDirEntryFromInfo(pathBaseName(relSlash), info), nil); err != nil {
		if errors.Is(err, fs.SkipDir) || errors.Is(err, fs.SkipAll) {
			return nil
		}
		return err
	}
	err = walkWorkspaceRootDir(startRoot, relSlash, charge, visit)
	if errors.Is(err, fs.SkipAll) {
		return nil
	}
	return err
}

func readDirEntriesFallback(f *os.File, charge func(uint64) error) ([]walkDirEntry, error) {
	var out []walkDirEntry
	for {
		batch, err := f.ReadDir(64)
		if charge != nil && len(batch) != 0 {
			if cerr := charge(uint64(len(batch))); cerr != nil {
				return nil, cerr
			}
		}
		for _, de := range batch {
			out = append(out, walkDirEntry{name: de.Name(), mode: de.Type(), known: true})
		}
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func walkWorkspaceRootDir(curRoot *os.Root, curRel string, charge func(uint64) error, visit func(string, walkDirEntry, error) error) error {
	if charge != nil {
		if err := charge(1); err != nil {
			return err
		}
	}
	f, err := curRoot.OpenFile(".", os.O_RDONLY|workspaceNonblock, 0)
	if err != nil {
		err = visit(curRel, walkDirEntry{}, err)
		if errors.Is(err, fs.SkipDir) {
			return nil
		}
		return err
	}
	entries, rerr := func() ([]walkDirEntry, error) {
		defer f.Close()
		return readDirEntries(f, curRoot, charge)
	}()
	if rerr != nil {
		err = visit(curRel, walkDirEntry{}, rerr)
		if errors.Is(err, fs.SkipDir) {
			return nil
		}
		return err
	}

	slices.SortFunc(entries, func(a, b walkDirEntry) int { return strings.Compare(a.name, b.name) })
	for _, d := range entries {
		name := d.name
		childRel := joinRelSlash(curRel, name)
		err := visit(childRel, d, nil)
		if err != nil {
			if errors.Is(err, fs.SkipDir) {
				if d.IsDir() {
					continue
				}
				return nil
			}
			return err
		}
		if d.IsDir() {
			nextRoot, oerr := openWorkspaceDir(curRoot, name, childRel)
			if oerr != nil {
				verr := visit(childRel, d, oerr)
				if verr != nil && !errors.Is(verr, fs.SkipDir) {
					return verr
				}
				continue
			}
			werr := func() error {
				defer nextRoot.Close()
				return walkWorkspaceRootDir(nextRoot, childRel, charge, visit)
			}()
			if werr != nil {
				return werr
			}
		}
	}
	return nil
}

func (r *Runtime) openCommandDir(abs string) (*os.File, string, error) {
	root, rel, err := r.openWorkspacePath(abs)
	if err != nil {
		return nil, "", err
	}
	if err := r.checkWorkspaceRoot(); err != nil {
		return nil, "", err
	}
	f, info, err := openWorkspaceEntry(root, rel)
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		f.Close()
		return nil, "", fmt.Errorf("workspace command requires a directory: %q", abs)
	}
	cwd, err := pinnedCommandDir(f, abs, info)
	if err != nil {
		f.Close()
		return nil, "", err
	}
	return f, cwd, nil
}
