package main

// The rsrc_windows_<arch>.syso files in this directory hold ace's application
// icon as Win32 resources. The Go toolchain links them into ace.exe, which
// gives the executable its icon in Explorer, and Gio uses the same icon for
// the window's title bar, taskbar button, and Alt+Tab entry. They are
// generated from internal/appicon; regenerate them after changing the
// artwork with go generate ./cmd/ace.

//go:generate go run ../../internal/appicon/genwinres
