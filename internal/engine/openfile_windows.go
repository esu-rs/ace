//go:build windows

package engine

import "os"

// openRegularFileNoBlock opens path read-only on Windows after the caller has
// verified the target is a regular file.
func openRegularFileNoBlock(path string) (*os.File, error) {
	return os.Open(path)
}
