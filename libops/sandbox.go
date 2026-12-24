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
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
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
	if isBlockedSecretRelPath(r.relSlash(candidate)) {
		return "", fmt.Errorf("%w: %q", ErrBlockedPath, relOrAbs)
	}
	if err := r.checkWorkspaceRoot(); err != nil {
		return "", err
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
	return r.readRootFile(root, rel, origLabel, maxBytes, scratch)
}

func (r *Runtime) readRootFile(root *os.Root, rel, origLabel string, maxBytes int, scratch []byte) ([]byte, bool, error) {
	f, info, err := openWorkspaceEntry(root, rel)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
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

	capHint := int(min(size, int64(maxBytes)))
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
		n, rerr := f.Read(buf[len(buf) : capHint+1])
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
func isBlockedSecretRelPath(rel string) bool {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "" || rel == "." {
		return false
	}
	segs := strings.Split(rel, "/")
	for _, seg := range segs {
		if isBlockedSecretDir(seg) || isBlockedSecretName(seg) {
			return true
		}
	}
	return false
}

func isBlockedSecretDir(seg string) bool {
	lower := strings.ToLower(seg)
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
	lower := strings.ToLower(name)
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
	prev := make([]bool, sLen+1)
	curr := make([]bool, sLen+1)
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
	if err := r.resolveStaticGlobPrefix(patternBase, cwd); err != nil {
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

func (r *Runtime) workspaceWalkDir(abs string, charge func(uint64) error, visit fs.WalkDirFunc) error {
	root, rel, err := r.openWorkspacePath(abs)
	if err != nil {
		return err
	}
	return fs.WalkDir(workspaceFS{root: root, charge: charge}, filepath.ToSlash(rel), func(name string, d fs.DirEntry, err error) error {
		return visit(filepath.Join(r.resolvedRoot, filepath.FromSlash(name)), d, err)
	})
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
