//go:build !linux

package libops

import (
	"io/fs"
	"os"
)

func openWorkspaceRootFD(_ string, _ os.FileInfo) (int, error) { return -1, nil }

func (r *Runtime) closeWorkspaceRootFD() { r.rootFD = -1 }

func (c *dirRootCache) closeFD() {}

func (r *Runtime) readRelFileFast(_, _ string, _ int, _ []byte, _ *dirRootCache) ([]byte, bool, error, bool) {
	return nil, false, nil, false
}

func (r *Runtime) readRelFileFastMode(_, _ string, _ int, _ []byte, _ *dirRootCache) ([]byte, bool, fs.FileMode, error, bool) {
	return nil, false, 0, nil, false
}

func pathBaseName(relSlash string) string {
	if relSlash == "." || relSlash == "" {
		return "."
	}
	for i := len(relSlash) - 1; i >= 0; i-- {
		if relSlash[i] == '/' {
			return relSlash[i+1:]
		}
	}
	return relSlash
}

func joinRelSlash(dir, name string) string {
	if dir == "." || dir == "" {
		return name
	}
	return dir + "/" + name
}

func (r *Runtime) walkDirFast(_ string, _ func(uint64) error, _ func(string, walkDirEntry, error) error) (bool, error) {
	return false, nil
}

func (r *Runtime) readDirRelFast(_ string, _ func(uint64) error) ([]walkDirEntry, bool, error) {
	return nil, false, nil
}

func readDirEntries(f *os.File, _ *os.Root, charge func(uint64) error) ([]walkDirEntry, error) {
	return readDirEntriesFallback(f, charge)
}
