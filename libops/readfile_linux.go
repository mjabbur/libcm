//go:build linux

package libops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

func openWorkspaceRootFD(path string, info os.FileInfo) (int, error) {
	if path == "" || info == nil {
		return -1, nil
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, nil
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		syscall.Close(fd)
		return -1, nil
	}
	si, ok := info.Sys().(*syscall.Stat_t)
	if !ok || si.Dev != st.Dev || si.Ino != st.Ino || (st.Mode&syscall.S_IFMT) != syscall.S_IFDIR {
		syscall.Close(fd)
		return -1, nil
	}
	return fd, nil
}

func (r *Runtime) closeWorkspaceRootFD() {
	if r.rootFD >= 0 {
		_ = syscall.Close(r.rootFD)
		r.rootFD = -1
	}
}

func (c *dirRootCache) closeFD() {
	if c.hasFD {
		_ = syscall.Close(c.fd)
		c.fd = 0
		c.hasFD = false
		c.fdDir = ""
	}
}

func openDirNoSymlink(rootFD int, dir string) (int, error) {
	if dir == "." || dir == "" {
		return syscall.Openat(rootFD, ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	}
	cur := rootFD
	owned := false
	for seg := range strings.SplitSeq(dir, "/") {
		if seg == "" || seg == "." || seg == ".." {
			if owned {
				_ = syscall.Close(cur)
			}
			return -1, syscall.EINVAL
		}
		next, err := syscall.Openat(cur, seg, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if owned {
			_ = syscall.Close(cur)
		}
		if err != nil {
			return -1, err
		}
		cur = next
		owned = true
	}
	return cur, nil
}

func syscallReadBounded(fd int, size int64, maxBytes int, scratch []byte) ([]byte, bool, error) {
	return readBounded(func(b []byte) (int, error) {
		for {
			n, err := syscall.Read(fd, b)
			if err != syscall.EINTR {
				return n, err
			}
		}
	}, size, maxBytes, scratch)
}

func (r *Runtime) readRelFileFast(clean, origLabel string, maxBytes int, scratch []byte, cache *dirRootCache) ([]byte, bool, error, bool) {
	data, trunc, _, err, handled := r.readRelFileFastMode(clean, origLabel, maxBytes, scratch, cache)
	return data, trunc, err, handled
}

func (r *Runtime) readRelFileFastMode(clean, origLabel string, maxBytes int, scratch []byte, cache *dirRootCache) ([]byte, bool, fs.FileMode, error, bool) {
	r.rootFDMu.RLock()
	defer r.rootFDMu.RUnlock()
	if r.rootFD < 0 {
		return nil, false, 0, nil, false
	}
	dir, leaf := ".", clean
	if i := strings.LastIndexByte(clean, '/'); i >= 0 {
		dir, leaf = clean[:i], clean[i+1:]
	}
	if leaf == "" || leaf == "." || leaf == ".." {
		return nil, false, 0, fmt.Errorf("%w: %q", ErrSandboxEscape, origLabel), true
	}
	var dirFD int
	if dir == "." || dir == "" {
		dirFD = r.rootFD
	} else if cache.hasFD && cache.fdDir == dir {
		dirFD = cache.fd
	} else {
		fd, err := openDirNoSymlink(r.rootFD, dir)
		cache.closeFD()
		if err != nil {
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				return nil, false, 0, fmt.Errorf("%w: %q", ErrSandboxEscape, origLabel), true
			}
			if errors.Is(err, syscall.ENOENT) {
				return nil, false, 0, &os.PathError{Op: "open", Path: origLabel, Err: syscall.ENOENT}, true
			}
			return nil, false, 0, err, true
		}
		cache.fd = fd
		cache.hasFD = true
		cache.fdDir = dir
		dirFD = fd
	}
	fd, err := syscall.Openat(dirFD, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, false, 0, fmt.Errorf("%w: symlink %q is not allowed", ErrSandboxEscape, origLabel), true
		}
		return nil, false, 0, &os.PathError{Op: "open", Path: origLabel, Err: err}, true
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, false, 0, &os.PathError{Op: "stat", Path: origLabel, Err: err}, true
	}
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		return nil, false, 0, fmt.Errorf("%w: %q", errPathIsDir, origLabel), true
	case syscall.S_IFREG:
	default:
		return nil, false, 0, fmt.Errorf("unsupported workspace file type: %q", origLabel), true
	}
	data, trunc, rerr := syscallReadBounded(fd, st.Size, maxBytes, scratch)
	if rerr != nil {
		return nil, false, 0, rerr, true
	}
	return data, trunc, fs.FileMode(st.Mode & 0o777), nil, true
}

const (
	linuxDirentReclenOff = int(unsafe.Offsetof(syscall.Dirent{}.Reclen))
	linuxDirentTypeOff   = int(unsafe.Offsetof(syscall.Dirent{}.Type))
	linuxDirentNameOff   = int(unsafe.Offsetof(syscall.Dirent{}.Name))
)

const maxWalkScratchDepth = 16

type walkScratch struct {
	bufs [maxWalkScratchDepth][]walkDirEntry
}

var (
	walkScratchMu   sync.Mutex
	walkScratchList []*walkScratch
)

func getWalkScratch() *walkScratch {
	walkScratchMu.Lock()
	if n := len(walkScratchList); n > 0 {
		s := walkScratchList[n-1]
		walkScratchList[n-1] = nil
		walkScratchList = walkScratchList[:n-1]
		walkScratchMu.Unlock()
		return s
	}
	walkScratchMu.Unlock()
	return new(walkScratch)
}

func putWalkScratch(s *walkScratch) {
	for i := range s.bufs {
		if cap(s.bufs[i]) > 4096 {
			s.bufs[i] = nil
		} else {
			clear(s.bufs[i][:cap(s.bufs[i])])
			s.bufs[i] = s.bufs[i][:0]
		}
	}
	walkScratchMu.Lock()
	if len(walkScratchList) < 4 {
		walkScratchList = append(walkScratchList, s)
	}
	walkScratchMu.Unlock()
}

func readDirEntriesFromFD(fd int, dst []walkDirEntry, charge func(uint64) error) ([]walkDirEntry, error) {
	entries := dst[:0]
	var buf [8192]byte
	for {
		n, rerr := syscall.ReadDirent(fd, buf[:])
		if rerr == syscall.EINTR {
			continue
		}
		if rerr != nil {
			return entries, rerr
		}
		if n <= 0 {
			return entries, nil
		}
		count, perr := appendLinuxDirents(&entries, buf[:n], fd)
		if perr != nil {
			return entries, perr
		}
		if charge != nil && count > 0 {
			if cerr := charge(uint64(count)); cerr != nil {
				return entries, cerr
			}
		}
	}
}

func readDirEntries(f *os.File, _ *os.Root, charge func(uint64) error) ([]walkDirEntry, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return readDirEntriesFallback(f, charge)
	}
	var entries []walkDirEntry
	var readErr error
	if err := rc.Control(func(fd uintptr) {
		entries, readErr = readDirEntriesFromFD(int(fd), nil, charge)
	}); err != nil {
		return nil, err
	}
	return entries, readErr
}

func statAtMode(dirFD int, name string) (fs.FileMode, error) {
	fd, err := syscall.Openat(dirFD, name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fs.ModeSymlink, nil
		}
		return 0, err
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return 0, err
	}
	return linuxStatMode(st.Mode), nil
}

func linuxStatMode(m uint32) fs.FileMode {
	var out fs.FileMode
	switch m & syscall.S_IFMT {
	case syscall.S_IFDIR:
		out = fs.ModeDir
	case syscall.S_IFLNK:
		out = fs.ModeSymlink
	case syscall.S_IFIFO:
		out = fs.ModeNamedPipe
	case syscall.S_IFCHR:
		out = fs.ModeDevice | fs.ModeCharDevice
	case syscall.S_IFBLK:
		out = fs.ModeDevice
	case syscall.S_IFSOCK:
		out = fs.ModeSocket
	}
	return out
}

func appendLinuxDirents(entries *[]walkDirEntry, buf []byte, dirFD int) (int, error) {
	// A visitor may retain either the basename or the complete path. Publish
	// immutable strings, never views into the next walk's scratch storage.
	var names strings.Builder
	names.Grow(len(buf) / 2)
	count := 0
	for pos := 0; pos < len(buf); {
		if pos+linuxDirentNameOff > len(buf) {
			return count, syscall.EIO
		}
		reclen := int(binary.NativeEndian.Uint16(buf[pos+linuxDirentReclenOff:]))
		if reclen <= linuxDirentNameOff || pos+reclen > len(buf) {
			return count, syscall.EIO
		}
		typ := buf[pos+linuxDirentTypeOff]
		nameArea := buf[pos+linuxDirentNameOff : pos+reclen]
		pos += reclen
		nul := bytes.IndexByte(nameArea, 0)
		if nul <= 0 || bytes.IndexByte(nameArea[:nul], '/') >= 0 {
			return count, syscall.EIO
		}
		nameArea = nameArea[:nul]
		if (len(nameArea) == 1 && nameArea[0] == '.') ||
			(len(nameArea) == 2 && nameArea[0] == '.' && nameArea[1] == '.') {
			continue
		}
		start := names.Len()
		names.Write(nameArea)
		nameStr := names.String()[start:]
		mode, ok := linuxDirentMode(typ)
		if !ok {
			fm, serr := statAtMode(dirFD, nameStr)
			if serr != nil {
				if errors.Is(serr, syscall.ENOENT) || errors.Is(serr, syscall.ENOTDIR) {
					continue
				}
				return count, serr
			}
			mode = fm
		}
		*entries = append(*entries, walkDirEntry{name: nameStr, mode: mode, known: true})
		count++
	}
	return count, nil
}

func linuxDirentMode(typ byte) (fs.FileMode, bool) {
	switch typ {
	case 1:
		return fs.ModeNamedPipe, true
	case 2:
		return fs.ModeDevice | fs.ModeCharDevice, true
	case 4:
		return fs.ModeDir, true
	case 6:
		return fs.ModeDevice, true
	case 8:
		return 0, true
	case 10:
		return fs.ModeSymlink, true
	case 12:
		return fs.ModeSocket, true
	default:
		return 0, false
	}
}

func pathBaseName(relSlash string) string {
	if relSlash == "." || relSlash == "" {
		return "."
	}
	if i := strings.LastIndexByte(relSlash, '/'); i >= 0 {
		return relSlash[i+1:]
	}
	return relSlash
}

func joinRelSlash(dir, name string) string {
	if dir == "." || dir == "" {
		return name
	}
	return dir + "/" + name
}

func (r *Runtime) readDirRelFast(relSlash string, charge func(uint64) error) ([]walkDirEntry, bool, error) {
	r.rootFDMu.RLock()
	if r.rootFD < 0 {
		r.rootFDMu.RUnlock()
		return nil, false, nil
	}
	fd, err := openDirNoSymlink(r.rootFD, relSlash)
	r.rootFDMu.RUnlock()
	if err != nil {
		return nil, true, err
	}
	defer syscall.Close(fd)
	if charge != nil {
		if err := charge(1); err != nil {
			return nil, true, err
		}
	}
	entries, err := readDirEntriesFromFD(fd, nil, charge)
	if err != nil {
		return nil, true, err
	}
	slices.SortFunc(entries, func(a, b walkDirEntry) int { return strings.Compare(a.name, b.name) })
	return entries, true, nil
}

func (r *Runtime) walkDirFast(relSlash string, charge func(uint64) error, visit func(string, walkDirEntry, error) error) (bool, error) {
	r.rootFDMu.RLock()
	if r.rootFD < 0 {
		r.rootFDMu.RUnlock()
		return false, nil
	}
	startFD, err := openDirNoSymlink(r.rootFD, relSlash)
	r.rootFDMu.RUnlock()
	if err != nil {
		return false, nil
	}
	defer syscall.Close(startFD)
	if err := visit(relSlash, walkDirEntry{name: pathBaseName(relSlash), mode: fs.ModeDir, known: true}, nil); err != nil {
		if errors.Is(err, fs.SkipDir) || errors.Is(err, fs.SkipAll) {
			return true, nil
		}
		return true, err
	}
	scratch := getWalkScratch()
	defer putWalkScratch(scratch)
	err = rawWalkDir(startFD, relSlash, 0, scratch, charge, visit)
	if errors.Is(err, fs.SkipAll) {
		err = nil
	}
	return true, err
}

func rawWalkDir(curFD int, curRel string, depth int, scratch *walkScratch, charge func(uint64) error, visit func(string, walkDirEntry, error) error) error {
	if charge != nil {
		if err := charge(1); err != nil {
			return err
		}
	}
	var entries []walkDirEntry
	var rerr error
	if depth < maxWalkScratchDepth {
		entries, rerr = readDirEntriesFromFD(curFD, scratch.bufs[depth][:0], charge)
		scratch.bufs[depth] = entries
	} else {
		entries, rerr = readDirEntriesFromFD(curFD, nil, charge)
	}
	if rerr != nil {
		err := visit(curRel, walkDirEntry{}, rerr)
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
			nextFD, oerr := syscall.Openat(curFD, name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
			if oerr != nil {
				if errors.Is(oerr, syscall.ELOOP) || errors.Is(oerr, syscall.ENOTDIR) {
					oerr = fmt.Errorf("%w: symlink %q is not allowed", ErrSandboxEscape, childRel)
				}
				verr := visit(childRel, d, oerr)
				if verr != nil && !errors.Is(verr, fs.SkipDir) {
					return verr
				}
				continue
			}
			werr := func() error {
				defer syscall.Close(nextFD)
				return rawWalkDir(nextFD, childRel, depth+1, scratch, charge, visit)
			}()
			if werr != nil {
				return werr
			}
		}
	}
	return nil
}
