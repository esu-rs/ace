//go:build (!darwin || ios) && (!linux || android)

package ui

import "gioui.org/io/event"

// zeroViewEvents returns no events: ace sets no icon at runtime here.
func zeroViewEvents() []event.Event {
	return nil
}
