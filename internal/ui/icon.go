package ui

import (
	"errors"
	"fmt"
	"os"

	"gioui.org/app"
	"gioui.org/io/event"
)

// errWindowIconUnsupported reports that the platform offers no way to set
// ace's icon at runtime, such as a Wayland compositor without the
// xdg-toplevel-icon-v1 protocol. That is expected, so ace stays quiet about it.
var errWindowIconUnsupported = errors.New("the platform cannot set a window icon at runtime")

// windowIcon gives ace's window its application icon on the platforms where
// that happens at runtime: the Dock icon on macOS, and the window icon on X11
// and on Wayland compositors that support it (see setWindowIcon in
// icon_*.go). On Windows the icon is a resource in ace.exe that Gio loads for
// the window class, so nothing happens at runtime.
type windowIcon struct {
	win  *app.Window
	done bool
}

func newWindowIcon(w *app.Window) *windowIcon {
	return &windowIcon{win: w}
}

// listenEvents sets the icon when Gio first reports the native window, and
// ignores every event after that. A failure costs only the icon, so it is
// reported on the terminal instead of in the window.
func (i *windowIcon) listenEvents(evt event.Event) {
	if i.done {
		return
	}
	handled, err := setWindowIcon(i.win, evt)
	if !handled {
		return
	}
	i.done = true
	if err != nil && !errors.Is(err, errWindowIconUnsupported) {
		fmt.Fprintf(os.Stderr, "ace: warning: could not set the window icon: %v\n", err)
	}
}
