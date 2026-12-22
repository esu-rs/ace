//go:build windows

package ui

import (
	"image/color"
	"unsafe"

	"gioui.org/app"
	"gioui.org/io/event"
	"golang.org/x/sys/windows"
)

// colorTitleBar gives the native title bar ace's colors once Gio reports the
// window. That needs Windows 11; Windows 10 rejects the attributes and keeps
// its own title bar, so the results don't matter.
func colorTitleBar(evt event.Event) {
	view, ok := evt.(app.Win32ViewEvent)
	if !ok || view.HWND == 0 {
		return
	}
	set := func(attribute uint32, c color.NRGBA) {
		ref := colorRef(c)
		_ = windows.DwmSetWindowAttribute(windows.HWND(view.HWND), attribute, unsafe.Pointer(&ref), uint32(unsafe.Sizeof(ref)))
	}
	set(windows.DWMWA_CAPTION_COLOR, uiPalette.Surface)
	set(windows.DWMWA_TEXT_COLOR, uiPalette.Text)
}

// colorRef returns c as a Win32 COLORREF, 0x00BBGGRR.
func colorRef(c color.NRGBA) uint32 {
	return uint32(c.R) | uint32(c.G)<<8 | uint32(c.B)<<16
}
