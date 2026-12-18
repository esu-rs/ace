//go:build windows

package ui

import (
	"runtime"
	"syscall"

	"golang.org/x/sys/windows"
)

// openURLWithOS opens u with its registered protocol handler through
// ShellExecuteW. ShellExecute may delegate to COM-based shell extensions, so
// it runs on a dedicated OS thread with COM initialized as single-threaded.
func openURLWithOS(u string) error {
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(u)
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		// The goroutine exits while still locked, which terminates the thread,
		// so its COM state never leaks to other goroutines.
		runtime.LockOSThread()
		const sFalse = syscall.Errno(1) // COM was already initialized on this thread.
		if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE); err == nil || err == sFalse {
			defer windows.CoUninitialize()
		}
		done <- windows.ShellExecute(0, verb, target, nil, nil, windows.SW_SHOWNORMAL)
	}()
	return <-done
}
