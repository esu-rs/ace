//go:build windows

package ui

import (
	"errors"
	"fmt"
	"runtime"
	"time"
	"unsafe"

	"gioui.org/app"
	"golang.org/x/sys/windows"
)

var (
	user32DLL   = windows.NewLazySystemDLL("user32.dll")
	kernel32DLL = windows.NewLazySystemDLL("kernel32.dll")

	procOpenClipboard              = user32DLL.NewProc("OpenClipboard")
	procCloseClipboard             = user32DLL.NewProc("CloseClipboard")
	procGetClipboardData           = user32DLL.NewProc("GetClipboardData")
	procEnumClipboardFormats       = user32DLL.NewProc("EnumClipboardFormats")
	procIsClipboardFormatAvailable = user32DLL.NewProc("IsClipboardFormatAvailable")
	procRegisterClipboardFormatW   = user32DLL.NewProc("RegisterClipboardFormatW")

	procGlobalLock    = kernel32DLL.NewProc("GlobalLock")
	procGlobalUnlock  = kernel32DLL.NewProc("GlobalUnlock")
	procGlobalSize    = kernel32DLL.NewProc("GlobalSize")
	procRtlMoveMemory = kernel32DLL.NewProc("RtlMoveMemory")
)

const (
	cfDIB         = 8
	cfUnicodeText = 13
	cfDIBV5       = 17
)

// clipboardFormatPNG returns the number of the "PNG" format, which browsers and
// Office, among others, provide.
func clipboardFormatPNG() uintptr {
	name, _ := windows.UTF16PtrFromString("PNG")
	format, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(name)))
	return format
}

// clipboardImage returns a function that reads the image on the clipboard, or
// nil if there is none or the clipboard also holds text.
func clipboardImage(*app.Window) func() ([]byte, error) {
	has := func(format uintptr) bool {
		r, _, _ := procIsClipboardFormatAvailable.Call(format)
		return r != 0
	}
	// Windows converts between its own text formats and between its own bitmap
	// formats, so these cover the others.
	if has(cfUnicodeText) || !has(clipboardFormatPNG()) && !has(cfDIB) {
		return nil
	}
	return readClipboardImage
}

func readClipboardImage() ([]byte, error) {
	data, isPNG, err := copyClipboardImage()
	if err != nil {
		return nil, err
	}
	if !isPNG {
		return pngFromDIB(data)
	}
	return pastedFile(data)
}

// copyClipboardImage returns a copy of the image on the clipboard: as PNG if a
// program provided that, and otherwise as a device-independent bitmap.
func copyClipboardImage() (data []byte, isPNG bool, err error) {
	// The clipboard belongs to the thread that opened it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Another program may have it open for a moment.
	for wait := 10 * time.Millisecond; ; wait *= 2 {
		r, _, callErr := procOpenClipboard.Call(0)
		if r != 0 {
			break
		}
		if wait > time.Second {
			return nil, false, fmt.Errorf("open the clipboard: %w", callErr)
		}
		time.Sleep(wait)
	}
	defer func() { _, _, _ = procCloseClipboard.Call() }()

	if data := copyClipboardData(clipboardFormatPNG()); len(data) > 0 {
		return data, true, nil
	}
	// Of the bitmap formats, the one that the program provided comes before
	// those that Windows converts it to.
	for format := uintptr(0); ; {
		if format, _, _ = procEnumClipboardFormats.Call(format); format == 0 {
			return nil, false, errors.New("the clipboard no longer holds an image")
		}
		if format == cfDIB || format == cfDIBV5 {
			if data := copyClipboardData(format); len(data) > 0 {
				return data, false, nil
			}
		}
	}
}

// copyClipboardData returns a copy of the open clipboard's data in the given
// format, or nil. The size is that of the memory block, whatever the data says.
func copyClipboardData(format uintptr) []byte {
	mem, _, _ := procGetClipboardData.Call(format)
	if mem == 0 {
		return nil
	}
	size, _, _ := procGlobalSize.Call(mem)
	addr, _, _ := procGlobalLock.Call(mem)
	if addr == 0 {
		return nil
	}
	defer func() { _, _, _ = procGlobalUnlock.Call(mem) }()
	if size == 0 {
		return nil
	}
	data := make([]byte, size)
	_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&data[0])), addr, size)
	return data
}
