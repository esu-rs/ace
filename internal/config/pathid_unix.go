//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// finalPathInside is a no-op on Unix: ResolveRealPath already resolves every
// symlink, which is the only kind of alias an unprivileged process can create.
func finalPathInside(harnessDir, targetPath string) bool {
	return false
}

// canSkipIdentityWalk reports whether targetPath cannot alias an entry inside
// harnessDir once its resolved path has already been verified outside
// harnessDir: either a regular file with a single hard link, or a directory
// (unprivileged users cannot create directory hard links or bind mounts).
func canSkipIdentityWalk(targetPath string) bool {
	info, err := os.Stat(targetPath)
	if err != nil {
		return false
	}
	if info.IsDir() {
		return true
	}
	if !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

// openFileFastPath inspects an already-opened file descriptor on Linux via
// /proc/self/fd so single-link files outside harnessDir skip walking the
// harness tree without any TOCTOU window. Other Unix platforms fall back to
// ReferencesHarnessFile.
func openFileFastPath(harnessDir string, f *os.File, info os.FileInfo) (decided, inside bool) {
	if runtime.GOOS != "linux" || f == nil || info == nil {
		return false, false
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return false, false
	}
	var (
		fdPath  string
		linkErr error
	)
	if err := rc.Control(func(fd uintptr) {
		fdPath, linkErr = os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10))
	}); err != nil || linkErr != nil || !filepath.IsAbs(fdPath) {
		return false, false
	}
	if strings.HasSuffix(fdPath, " (deleted)") {
		if in, _ := pathInsideHarnessNoWalk(harnessDir, strings.TrimSuffix(fdPath, " (deleted)")); in {
			return true, true
		}
		return false, false
	}
	if in, _ := pathInsideHarnessNoWalk(harnessDir, fdPath); in {
		return true, true
	}
	if info.IsDir() {
		return true, false
	}
	if !info.Mode().IsRegular() {
		return false, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if ok && st.Nlink == 1 {
		return true, false
	}
	return false, false
}
