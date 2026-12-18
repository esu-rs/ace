//go:build !windows

package config

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
)

func restrictPrivatePath(path string, isDir bool) error {
	mode := os.FileMode(0o600)
	if isDir {
		mode = 0o700
	}
	return os.Chmod(path, mode)
}

func checkPrivatePath(path string, isDir bool) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("check permissions of %s: %w", path, err)
	}
	perr := &PermissionError{Path: path}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if uid := os.Geteuid(); int(st.Uid) != uid {
			perr.Problems = append(perr.Problems, fmt.Sprintf("it is owned by uid %d, not by you (uid %d)", st.Uid, uid))
			perr.Fix = append(perr.Fix, []string{"sudo", "chown", strconv.Itoa(uid), path})
		}
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		want := "600"
		if isDir {
			want = "700"
		}
		perr.Problems = append(perr.Problems, fmt.Sprintf("its mode %04o grants access to group or others", perm))
		perr.Fix = append(perr.Fix, []string{"chmod", want, path})
	}
	if len(perr.Problems) == 0 {
		return nil
	}
	return perr
}
