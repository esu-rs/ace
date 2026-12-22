//go:build !windows && (!darwin || ios)

package ui

import "gioui.org/app"

// clipboardImage returns nil: here, the editor's own clipboard read brings an
// image (see handlePaste).
func clipboardImage(*app.Window) func() ([]byte, error) { return nil }
