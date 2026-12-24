//go:build linux

package libops

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

const linuxTmpfsMagic = 0x01021994

func isPermanentLinkErr(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP)
}

func linkGitMetadata(root *os.Root, src, dst string) (linked bool, disable bool) {
	parent, _, err := openGitMetadata(root, filepath.Dir(src), true)
	if err != nil {
		return false, false
	}
	defer parent.Close()
	pinned, _ := pinnedCommandDir(parent, "", nil)
	return linkGitMetadataPinned(pinned, filepath.Base(src), dst)
}

func linkGitMetadataPinned(pinnedDir, baseName, dst string) (linked bool, disable bool) {
	if pinnedDir == "" {
		return false, false
	}
	// Linux link(2) does not dereference the basename if it is a symlink.
	// Pinning the parent prevents traversal of any swapped ancestor. The caller
	// still checks that the new link matches the regular file it opened.
	err := os.Link(filepath.Join(pinnedDir, baseName), dst)
	if err == nil {
		return true, false
	}
	return false, isPermanentLinkErr(err)
}

// Only auto-select private runtime directories or root-owned sticky /dev/shm.
// A writable non-sticky parent permits replacement of the private view itself.
func trustedGitTmpfsParent(dir string) bool {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	if dir == "/dev/shm" {
		return st.Uid == 0 && info.Mode()&os.ModeSticky != 0
	}
	return st.Uid == uint32(os.Geteuid()) && info.Mode().Perm() == 0700
}

// mkGitViewTempDir creates a private 0700 temp directory for the read-only Git
// metadata view. When TMPDIR is unset (or set to the default "/tmp") and
// os.TempDir() lives on a different non-tmpfs filesystem from root (where hard
// links fail with EXDEV), it tries writable tmpfs directories (XDG_RUNTIME_DIR,
// /dev/shm) with ample free space before falling back to os.TempDir().
func mkGitViewTempDir(root *os.Root) (string, error) {
	td := os.Getenv("TMPDIR")
	if td == "" || filepath.Clean(td) == "/tmp" {
		useTmpfs := true
		tmpDir := os.TempDir()
		if root != nil {
			wsInfo, wsErr := root.Stat(".")
			tmpInfo, tmpErr := os.Stat(tmpDir)
			if wsErr == nil && tmpErr == nil {
				wsStat, ok1 := wsInfo.Sys().(*syscall.Stat_t)
				tmpStat, ok2 := tmpInfo.Sys().(*syscall.Stat_t)
				if ok1 && ok2 && wsStat.Dev == tmpStat.Dev {
					useTmpfs = false
				}
			}
		}
		if useTmpfs {
			var tmpFS syscall.Statfs_t
			if err := syscall.Statfs(tmpDir, &tmpFS); err == nil && tmpFS.Type == linuxTmpfsMagic {
				useTmpfs = false
			}
		}
		if useTmpfs {
			const minAvailBytes = uint64(maxGitMetadataCopy) * 2
			for _, cand := range []string{os.Getenv("XDG_RUNTIME_DIR"), "/dev/shm"} {
				if !trustedGitTmpfsParent(cand) {
					continue
				}
				var st syscall.Statfs_t
				if err := syscall.Statfs(cand, &st); err != nil || st.Type != linuxTmpfsMagic || st.Bsize <= 0 {
					continue
				}
				if uint64(st.Bavail) < (minAvailBytes+uint64(st.Bsize)-1)/uint64(st.Bsize) {
					continue
				}
				if dir, err := os.MkdirTemp(cand, "libcm-git-*"); err == nil {
					return dir, nil
				}
			}
		}
	}
	return os.MkdirTemp("", "libcm-git-*")
}
