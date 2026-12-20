//go:build linux && !android && nowayland

package ui

import "gioui.org/app"

// setWaylandIcon is never reached: with the nowayland build tag, Gio has no
// Wayland backend and reports no Wayland windows.
func setWaylandIcon(app.WaylandViewEvent) error {
	return errWindowIconUnsupported
}
