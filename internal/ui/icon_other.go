//go:build (!darwin || ios) && (!linux || android)

package ui

import (
	"gioui.org/app"
	"gioui.org/io/event"
)

// setWindowIcon does nothing here. On Windows, ace's icon is a resource in
// ace.exe (cmd/ace/rsrc_windows_*.syso, generated from internal/appicon),
// which Gio loads as the window class icon, so the title bar, taskbar button,
// and Alt+Tab entry show it without any runtime work. ace sets no icon on
// Gio's other platforms.
func setWindowIcon(*app.Window, event.Event) (handled bool, err error) {
	return false, nil
}
