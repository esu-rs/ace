//go:build darwin && !ios

package ui

import (
	"gioui.org/app"
	"gioui.org/io/event"
)

// zeroViewEvents returns the view event Gio sends when a window's view is
// detached, which carries no view.
func zeroViewEvents() []event.Event {
	return []event.Event{app.AppKitViewEvent{}}
}
