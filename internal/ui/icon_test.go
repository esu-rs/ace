package ui

import "testing"

// unrelatedEvent is an event that reports no native window.
type unrelatedEvent struct{}

func (unrelatedEvent) ImplementsEvent() {}

// TestWindowIconWaitsForTheNativeWindow checks that events that report no
// native window neither set the icon nor use up the one attempt to set it.
// The window is nil, so any attempt to reach it would panic.
func TestWindowIconWaitsForTheNativeWindow(t *testing.T) {
	i := newWindowIcon(nil)
	i.listenEvents(nil)
	i.listenEvents(unrelatedEvent{})
	for _, evt := range zeroViewEvents() {
		i.listenEvents(evt)
	}
	if i.done {
		t.Fatal("an event without a native window used up the attempt to set the icon")
	}
}
