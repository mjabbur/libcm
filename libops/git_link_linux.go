//go:build linux

package libops

import (
	"os"
	"path/filepath"
)

func linkGitMetadata(root *os.Root, src, dst string) bool {
	parent, err := openGitMetadata(root, filepath.Dir(src), true)
	if err != nil {
		return false
	}
	defer parent.Close()
	pinned, _ := pinnedCommandDir(parent, "", nil)
	// Linux link(2) does not dereference the basename if it is a symlink.
	// Pinning the parent prevents traversal of any swapped ancestor. The caller
	// still checks that the new link matches the regular file it opened.
	return os.Link(filepath.Join(pinned, filepath.Base(src)), dst) == nil
}
