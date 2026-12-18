//go:build !windows

package engine

import (
	"os"
	"syscall"
)

// openRegularFileNoBlock opens path read-only with O_NONBLOCK|O_CLOEXEC so a
// path swapped to a FIFO after pre-open stat cannot block indefinitely.
func openRegularFileNoBlock(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}
