//go:build linux && !android && nox11

package ui

import "gioui.org/app"

// setX11Icon is never reached: with the nox11 build tag, Gio has no X11
// backend and reports no X11 windows.
func setX11Icon(app.X11ViewEvent) error {
	return errWindowIconUnsupported
}
