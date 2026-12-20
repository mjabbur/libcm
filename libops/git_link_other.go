//go:build !linux

package libops

import "os"

// Without a descriptor-based source path, use the bounded rooted copy instead
// of reopening the untrusted source pathname to make a hard link.
func linkGitMetadata(_ *os.Root, _, _ string) bool { return false }
