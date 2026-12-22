//go:build !windows

package ui

import "gioui.org/io/event"

// colorTitleBar does nothing here: only Windows 11 lets a program choose the
// colors of its native title bar without drawing the bar itself.
func colorTitleBar(event.Event) {}
