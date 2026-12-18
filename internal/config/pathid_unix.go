//go:build !windows

package config

import (
	"os"
	"syscall"
)

// finalPathInside is a no-op on Unix: resolveRealPath already resolves every
// symlink, which is the only kind of alias an unprivileged process can create.
func finalPathInside(harnessDir, targetPath string) bool {
	return false
}

// canSkipIdentityWalk reports whether targetPath is a regular file with a
// single hard link. The caller must already have verified that its resolved
// path lies outside the harness; such a file cannot be a harness file unless
// a bind mount (which requires root) exposes part of the harness elsewhere.
func canSkipIdentityWalk(targetPath string) bool {
	info, err := os.Stat(targetPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
