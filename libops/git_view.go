package libops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxGitMetadataEntries = 250_000
	maxGitMetadataCopy    = 64 << 20 // fallback when hard links are unavailable
	maxGitConfigBytes     = 256 << 10
	maxGitPointerBytes    = 4096
)

type gitRepository struct{ top, gitDir, commonDir string } // all relative to Root

// Discover the repository without invoking Git. Even rev-parse would load
// repo config (including includes), and could follow a gitfile or commondir
// outside the workspace before we had a chance to validate it.
func findGitRepository(root *os.Root, dir string) (gitRepository, error) {
	if err := checkGitDirs(root, dir); err != nil {
		return gitRepository{}, err
	}
	for top := dir; ; top = filepath.Dir(top) {
		gitDir := filepath.Join(top, ".git")
		info, err := root.Lstat(gitDir)
		if errors.Is(err, os.ErrNotExist) {
			if top == "." {
				return gitRepository{}, errors.New("no git repository in workspace")
			}
			continue
		}
		if err != nil {
			return gitRepository{}, err
		}
		if !info.IsDir() {
			gitDir, err = gitMetadataPath(root, gitDir, "gitdir: ")
			if err != nil {
				return gitRepository{}, err
			}
			if err := checkGitDirs(root, gitDir); err != nil {
				return gitRepository{}, err
			}
		}
		commonDir, err := gitMetadataPath(root, filepath.Join(gitDir, "commondir"), "")
		if errors.Is(err, os.ErrNotExist) {
			commonDir = gitDir
		} else if err != nil {
			return gitRepository{}, err
		} else if err := checkGitDirs(root, commonDir); err != nil {
			return gitRepository{}, err
		}
		return gitRepository{top, gitDir, commonDir}, nil
	}
}

func checkGitDirs(root *os.Root, rel string) error {
	if rel == "." {
		return nil
	}
	path := ""
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		path = filepath.Join(path, part)
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return gitMetadataTypeError(path)
		}
	}
	return nil
}

func gitMetadataTypeError(path string) error {
	return fmt.Errorf("%w: unexpected git metadata type (symlinks are not allowed): %q", ErrSandboxEscape, path)
}

func gitMetadataPath(root *os.Root, name, prefix string) (string, error) {
	data, err := readGitMetadata(root, name, maxGitPointerBytes)
	if err != nil {
		return "", err
	}
	path, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), prefix)
	if !ok || path == "" || strings.ContainsAny(path, "\x00\r\n") {
		return "", fmt.Errorf("invalid git metadata path in %q", name)
	}
	path = filepath.FromSlash(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(root.Name(), filepath.Dir(name), path)
	}
	rel, err := filepath.Rel(root.Name(), path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return "", fmt.Errorf("%w: unconfined git metadata path in %q", ErrSandboxEscape, name)
	}
	return rel, nil
}

func readGitMetadata(root *os.Root, name string, limit int64) ([]byte, error) {
	f, _, err := openGitMetadata(root, name, false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("git metadata exceeds byte limit: %q", name)
	}
	return data, err
}

func openGitMetadata(root *os.Root, name string, dir bool) (*os.File, os.FileInfo, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if dir && !before.IsDir() || !dir && !before.Mode().IsRegular() {
		return nil, nil, gitMetadataTypeError(name)
	}
	f, err := root.OpenFile(name, os.O_RDONLY|workspaceNonblock, 0)
	if err != nil {
		return nil, nil, err
	}
	after, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !os.SameFile(before, after) {
		f.Close()
		return nil, nil, gitMetadataTypeError(name)
	}
	return f, after, nil
}

func openGitSubRoot(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, gitMetadataTypeError(name)
	}
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := sub.Stat(".")
	if err != nil {
		sub.Close()
		return nil, err
	}
	if !os.SameFile(before, after) || !after.IsDir() {
		sub.Close()
		return nil, gitMetadataTypeError(name)
	}
	return sub, nil
}

// Only recognize inert values in exact, unsubsectioned sections. Never copy
// config text, follow includes, or ask a Git process to interpret this file.
func gitViewConfig(data []byte) string {
	section, filemode, format := "", "true", "sha1"
	continued := false
	for raw := range bytes.SplitSeq(data, []byte{'\n'}) {
		line := strings.TrimSpace(string(raw))
		if continued || strings.HasSuffix(line, `\`) {
			continued = strings.HasSuffix(line, `\`)
			continue
		}
		if strings.HasPrefix(line, "[") {
			section = ""
			if name, tail, ok := strings.Cut(line[1:], "]"); ok {
				tail = strings.TrimSpace(tail)
				if tail == "" || strings.HasPrefix(tail, "#") || strings.HasPrefix(tail, ";") {
					section = strings.ToLower(name)
				}
			}
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if i := strings.IndexAny(val, "#;"); i >= 0 {
			val = val[:i]
		}
		val = strings.ToLower(strings.TrimSpace(val))
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		switch section + "." + strings.ToLower(strings.TrimSpace(key)) {
		case "core.filemode":
			switch val {
			case "true", "yes", "on", "1":
				filemode = "true"
			case "false", "no", "off", "0":
				filemode = "false"
			}
		case "extensions.objectformat":
			if val == "sha1" || val == "sha256" {
				format = val
			}
		}
	}
	config := "[core]\n\tfilemode = " + filemode + "\n"
	if format == "sha256" {
		config += "\trepositoryformatversion = 1\n[extensions]\n\tobjectFormat = sha256\n"
	}
	return config
}

type gitView struct {
	dir           string
	worktreePaths map[string]string
}

type gitViewBuilder struct {
	root            *os.Root
	ctx             context.Context
	charge          func(uint64) error
	disableHardLink bool
	entries         int
	copiedBytes     int64
	copyBuf         []byte
}

// Create a private Git directory containing only allowlisted metadata. In
// particular, there are no alternates, config includes, hooks, or info files.
func gitReadOnlyView(ctx context.Context, root *os.Root, repo gitRepository, listWorktrees bool, charge func(uint64) error) (_ gitView, err error) {
	var view gitView
	view.dir, err = mkGitViewTempDir(root)
	if err != nil {
		return gitView{}, err
	}
	committed := false
	defer func() {
		if !committed {
			os.RemoveAll(view.dir)
		}
	}()
	canonical, err := filepath.EvalSymlinks(view.dir)
	if err != nil {
		return gitView{}, err
	}
	view.dir = canonical
	dst := filepath.Join(view.dir, ".git")
	if err := os.Mkdir(dst, 0700); err != nil {
		return gitView{}, err
	}
	b := gitViewBuilder{root: root, ctx: ctx, charge: charge}
	config, err := readGitMetadata(root, filepath.Join(repo.commonDir, "config"), maxGitConfigBytes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return gitView{}, err
	}
	if err := os.WriteFile(filepath.Join(dst, "config"), []byte(gitViewConfig(config)), 0600); err != nil {
		return gitView{}, err
	}
	headDir := repo.gitDir
	if listWorktrees {
		headDir = repo.commonDir
	}
	if err := b.copyText(filepath.Join(headDir, "HEAD"), filepath.Join(dst, "HEAD"), false); err != nil {
		return gitView{}, err
	}
	for _, name := range []string{"packed-refs", "shallow"} {
		if err := b.includeFileWithMtime(filepath.Join(repo.commonDir, name), filepath.Join(dst, name), true, false); err != nil {
			return gitView{}, err
		}
	}
	if err := b.includeRefs(filepath.Join(repo.commonDir, "refs"), filepath.Join(dst, "refs"), 0); err != nil {
		return gitView{}, err
	}
	if err := b.includeObjects(filepath.Join(repo.commonDir, "objects"), filepath.Join(dst, "objects")); err != nil {
		return gitView{}, err
	}
	if listWorktrees {
		if err := b.includeWorktrees(repo, &view, dst); err != nil {
			return gitView{}, err
		}
	} else {
		if err := b.includeFile(filepath.Join(repo.gitDir, "index"), filepath.Join(dst, "index"), true); err != nil {
			return gitView{}, err
		}
		if err := b.eachEntry(repo.gitDir, false, func(name string) error {
			if hash, ok := strings.CutPrefix(name, "sharedindex."); ok && isGitHex(strings.ToLower(hash), 40, 64) {
				return b.includeFile(filepath.Join(repo.gitDir, name), filepath.Join(dst, name), false)
			}
			return nil
		}); err != nil {
			return gitView{}, err
		}
	}
	committed = true
	return view, nil
}

func (b *gitViewBuilder) eachEntry(src string, optional bool, visit func(string) error) error {
	f, _, err := openGitMetadata(b.root, src, true)
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return b.eachDirFileEntry(f, visit)
}

func (b *gitViewBuilder) eachDirFileEntry(f *os.File, visit func(string) error) error {
	for {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		names, readErr := f.Readdirnames(128)
		b.entries += len(names)
		if b.entries > maxGitMetadataEntries {
			return errors.New("git metadata exceeds entry limit")
		}
		for _, name := range names {
			if err := visit(name); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (b *gitViewBuilder) copyText(src, dst string, optional bool) error {
	data, err := readGitMetadata(b.root, src, maxGitPointerBytes)
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0600)
}

// A verified hard link pins a regular file's identity, unlike a symlink that
// would let Git traverse a pathname that could change after validation. Never
// hand a link to Git unless its private destination matches the rooted Lstat.
// If linking fails (e.g. across volumes), copy via the rooted file handle.
func (b *gitViewBuilder) includeFile(src, dst string, optional bool) error {
	return b.includeFileWithMtime(src, dst, optional, true)
}

func (b *gitViewBuilder) includeFileWithMtime(src, dst string, optional, preserveMtime bool) error {
	f, info, err := openGitMetadata(b.root, src, false)
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if !b.disableHardLink {
		linked, disable := linkGitMetadata(b.root, src, dst)
		if disable {
			b.disableHardLink = true
		}
		if linked {
			linkedInfo, err := os.Lstat(dst)
			if err != nil {
				return err
			}
			if !linkedInfo.Mode().IsRegular() || !os.SameFile(info, linkedInfo) {
				return gitMetadataTypeError(src)
			}
			return nil
		}
	}
	return b.copyOpenedFile(f, info, dst, preserveMtime)
}

func (b *gitViewBuilder) includeFileFromRoot(dirRoot *os.Root, pinnedDir, name, dst string, preserveMtime bool) error {
	f, info, err := openGitMetadata(dirRoot, name, false)
	if err != nil {
		return err
	}
	defer f.Close()
	if !b.disableHardLink && pinnedDir != "" {
		linked, disable := linkGitMetadataPinned(pinnedDir, name, dst)
		if disable {
			b.disableHardLink = true
		}
		if linked {
			linkedInfo, err := os.Lstat(dst)
			if err != nil {
				return err
			}
			if !linkedInfo.Mode().IsRegular() || !os.SameFile(info, linkedInfo) {
				return gitMetadataTypeError(name)
			}
			return nil
		}
	}
	return b.copyOpenedFile(f, info, dst, preserveMtime)
}

func (b *gitViewBuilder) copyOpenedFile(f *os.File, info os.FileInfo, dst string, preserveMtime bool) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if info.Size() > maxGitMetadataCopy-b.copiedBytes {
		return errors.New("git metadata exceeds copy limit")
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	n, copyErr := b.copyFileChunked(out, f)
	closeErr := out.Close()
	b.copiedBytes += n
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if !preserveMtime {
		return nil
	}
	// In particular, Git uses the index mtime to detect racily clean files.
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

func (b *gitViewBuilder) copyFileChunked(dst io.Writer, src io.Reader) (int64, error) {
	const chunkSize = 32 * 1024
	if len(b.copyBuf) != chunkSize {
		b.copyBuf = make([]byte, chunkSize)
	}
	buf := b.copyBuf
	var total int64
	for {
		if err := b.ctx.Err(); err != nil {
			return total, err
		}
		remain := maxGitMetadataCopy - b.copiedBytes - total
		if remain < 0 {
			return total, errors.New("git metadata exceeds copy limit")
		}
		toRead := int64(len(buf))
		if toRead > remain+1 {
			toRead = remain + 1
		}
		n, rerr := src.Read(buf[:toRead])
		if n > 0 {
			if total+int64(n) > maxGitMetadataCopy-b.copiedBytes {
				return total, errors.New("git metadata exceeds copy limit")
			}
			if b.charge != nil {
				if ferr := b.charge(1 + uint64(n)/32); ferr != nil {
					return total, ferr
				}
			}
			nw, werr := dst.Write(buf[:n])
			total += int64(nw)
			if werr != nil {
				return total, werr
			}
			if nw != n {
				return total, io.ErrShortWrite
			}
		}
		if errors.Is(rerr, io.EOF) {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}

func (b *gitViewBuilder) includeRefs(src, dst string, depth int) error {
	if depth > 64 {
		return errors.New("git refs exceed depth limit")
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		return err
	}
	return b.eachEntry(src, depth == 0, func(name string) error {
		from, to := filepath.Join(src, name), filepath.Join(dst, name)
		info, err := b.root.Lstat(from)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return b.includeRefs(from, to, depth+1)
		}
		return b.includeFileWithMtime(from, to, false, false)
	})
}

func (b *gitViewBuilder) includeObjects(src, dst string) error {
	if err := os.Mkdir(dst, 0700); err != nil {
		return err
	}
	objRoot, err := openGitSubRoot(b.root, src)
	if err != nil {
		return err
	}
	defer objRoot.Close()
	objDir, err := objRoot.OpenFile(".", os.O_RDONLY|workspaceNonblock, 0)
	if err != nil {
		return err
	}
	defer objDir.Close()
	return b.eachDirFileEntry(objDir, func(name string) error {
		if name != "pack" && !isGitHex(name, 2, 2) {
			return nil // includes objects/info and all alternate stores
		}
		to := filepath.Join(dst, name)
		if err := os.Mkdir(to, 0700); err != nil {
			return err
		}
		return b.includeObjectSubdir(objRoot, name, to)
	})
}

// includeObjectSubdir closes each opened subdirectory root before returning so
// enumerating hundreds of loose-object fan-out directories never accumulates fds.
func (b *gitViewBuilder) includeObjectSubdir(objRoot *os.Root, name, to string) error {
	subRoot, err := openGitSubRoot(objRoot, name)
	if err != nil {
		return err
	}
	defer subRoot.Close()
	subDir, err := subRoot.OpenFile(".", os.O_RDONLY|workspaceNonblock, 0)
	if err != nil {
		return err
	}
	defer subDir.Close()
	pinnedSub := ""
	if !b.disableHardLink {
		pinnedSub, _ = pinnedCommandDir(subDir, "", nil)
	}
	return b.eachDirFileEntry(subDir, func(file string) error {
		if name == "pack" {
			stem, ext, _ := strings.Cut(file, ".")
			hash, ok := strings.CutPrefix(stem, "pack-")
			if !ok || !isGitHex(hash, 40, 64) || ext != "pack" && ext != "idx" && ext != "rev" && ext != "bitmap" {
				return nil
			}
		} else if !isGitHex(file, 38, 62) {
			return nil
		}
		return b.includeFileFromRoot(subRoot, pinnedSub, file, filepath.Join(to, file), false)
	})
}

func isGitHex(s string, n, m int) bool {
	if len(s) != n && len(s) != m {
		return false
	}
	for i := range len(s) {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (b *gitViewBuilder) includeWorktrees(repo gitRepository, view *gitView, dst string) error {
	main := repo.top
	if repo.gitDir != repo.commonDir {
		if filepath.Base(repo.commonDir) != ".git" {
			return errors.New("cannot locate main git worktree inside workspace")
		}
		main = filepath.Dir(repo.commonDir)
	}
	view.worktreePaths = map[string]string{filepath.ToSlash(view.dir): filepath.ToSlash(filepath.Clean(main))}
	return b.eachEntry(filepath.Join(repo.commonDir, "worktrees"), true, func(id string) error {
		src := filepath.Join(repo.commonDir, "worktrees", id)
		if err := checkGitDirs(b.root, src); err != nil {
			return err
		}
		gitfile, err := gitMetadataPath(b.root, filepath.Join(src, "gitdir"), "")
		if err != nil {
			return err
		}
		if err := checkGitDirs(b.root, filepath.Dir(gitfile)); err != nil {
			return err
		}
		backlink, err := gitMetadataPath(b.root, gitfile, "gitdir: ")
		if err != nil {
			return err
		}
		if backlink != src || filepath.Base(gitfile) != ".git" {
			return fmt.Errorf("invalid linked worktree backlink: %q", gitfile)
		}
		// Git checks the backlink for prunability. Give it a private stand-in
		// rather than allowing it to reopen the checked workspace pathname.
		stub, err := os.MkdirTemp(view.dir, "worktree-")
		if err != nil {
			return err
		}
		meta := filepath.Join(dst, "worktrees", id)
		if err := os.MkdirAll(meta, 0700); err != nil {
			return err
		}
		stubGitfile := filepath.Join(stub, ".git")
		if err := os.WriteFile(stubGitfile, []byte("gitdir: "+filepath.ToSlash(meta)+"\n"), 0600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(meta, "gitdir"), []byte(filepath.ToSlash(stubGitfile)+"\n"), 0600); err != nil {
			return err
		}
		if err := b.copyText(filepath.Join(src, "HEAD"), filepath.Join(meta, "HEAD"), false); err != nil {
			return err
		}
		if err := b.copyText(filepath.Join(src, "locked"), filepath.Join(meta, "locked"), true); err != nil {
			return err
		}
		view.worktreePaths[filepath.ToSlash(stub)] = filepath.ToSlash(filepath.Clean(filepath.Dir(gitfile)))
		return nil
	})
}

func (view gitView) restoreWorktreePaths(stdout string) string {
	var out strings.Builder
	for line := range strings.SplitAfterSeq(stdout, "\n") {
		out.WriteString(view.restoreWorktreeLine(line))
	}
	return out.String()
}

func (view gitView) restoreWorktreeLine(line string) string {
	trimmed := strings.TrimRight(line, "\r\n")
	suffix := line[len(trimmed):]
	if path, ok := strings.CutPrefix(trimmed, "worktree "); ok {
		if repl, ok := view.resolveWorktreePath(path); ok {
			return "worktree " + repl + suffix
		}
		return line
	}
	if pos := strings.Index(trimmed, "  "); pos >= 0 {
		// Unadorned `worktree list` output uses a padded path column.
		if repl, ok := view.resolveWorktreePath(trimmed[:pos]); ok {
			return repl + trimmed[pos:] + suffix
		}
	}
	return line
}

func (view gitView) resolveWorktreePath(path string) (string, bool) {
	if real, ok := view.worktreePaths[path]; ok {
		return real, true
	}
	if filepath.IsAbs(filepath.FromSlash(path)) || (view.dir != "" && strings.HasPrefix(path, filepath.ToSlash(view.dir))) {
		return "<outside-workspace>", true
	}
	return "", false
}
