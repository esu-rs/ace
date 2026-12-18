//go:build windows

package ui

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"unicode/utf16"
	"unsafe"

	"gioui.org/app"
	"gioui.org/io/event"
	"golang.org/x/sys/windows"
)

var (
	comdlg32DLL            = windows.NewLazySystemDLL("comdlg32.dll")
	procGetOpenFileNameW   = comdlg32DLL.NewProc("GetOpenFileNameW")
	procCommDlgExtendedErr = comdlg32DLL.NewProc("CommDlgExtendedError")
)

const (
	ofnNoChangeDir    = 0x00000008
	ofnPathMustExist  = 0x00000800
	ofnFileMustExist  = 0x00001000
	ofnExplorer       = 0x00080000
	maxWin32PathUTF16 = 32768
)

// openFileNameW matches Win32 OPENFILENAMEW (https://learn.microsoft.com/en-us/windows/win32/api/commdlg/ns-commdlg-openfilenamew).
type openFileNameW struct {
	StructSize      uint32
	Owner           uintptr
	Instance        uintptr
	Filter          *uint16
	CustomFilter    *uint16
	MaxCustomFilter uint32
	FilterIndex     uint32
	File            *uint16
	MaxFile         uint32
	FileTitle       *uint16
	MaxFileTitle    uint32
	InitialDir      *uint16
	Title           *uint16
	Flags           uint32
	FileOffset      uint16
	FileExtension   uint16
	DefExt          *uint16
	CustData        uintptr
	FnHook          uintptr
	TemplateName    *uint16
	PvReserved      uintptr
	DwReserved      uint32
	FlagsEx         uint32
}

type filePickerOS struct {
	hwnd atomic.Uintptr
}

func (p *filePickerOS) listenEvents(evt event.Event) {
	if view, ok := evt.(app.Win32ViewEvent); ok {
		p.hwnd.Store(view.HWND)
	}
}

// chooseFile shows the Win32 Open dialog and returns the chosen path. The
// dialog is modal to the ace window, so ctx cannot dismiss it; the user does.
// GetOpenFileNameW initializes COM/OLE on its calling thread, so it runs on a
// dedicated locked goroutine that exits without unlocking, letting the runtime
// terminate the COM-touched OS thread instead of returning it to the pool.
func (p *filePickerOS) chooseFile(_ context.Context, extensions ...string) (string, error) {
	type pickResult struct {
		path string
		err  error
	}
	done := make(chan pickResult, 1)
	go func() {
		runtime.LockOSThread()

		pathUTF16 := make([]uint16, maxWin32PathUTF16)
		filterUTF16 := buildWin32FileFilter(extensions)
		titleUTF16, _ := windows.UTF16FromString("Attach File")

		ofn := openFileNameW{
			StructSize: uint32(unsafe.Sizeof(openFileNameW{})),
			Owner:      p.hwnd.Load(),
			File:       &pathUTF16[0],
			MaxFile:    uint32(len(pathUTF16)),
			Flags:      ofnExplorer | ofnFileMustExist | ofnPathMustExist | ofnNoChangeDir,
		}
		if len(filterUTF16) > 0 {
			ofn.Filter = &filterUTF16[0]
			ofn.FilterIndex = 1
		}
		if len(titleUTF16) > 0 {
			ofn.Title = &titleUTF16[0]
		}

		r, _, _ := procGetOpenFileNameW.Call(uintptr(unsafe.Pointer(&ofn)))
		runtime.KeepAlive(pathUTF16)
		runtime.KeepAlive(filterUTF16)
		runtime.KeepAlive(titleUTF16)

		if r == 0 {
			extErr, _, _ := procCommDlgExtendedErr.Call()
			if extErr == 0 {
				done <- pickResult{err: errFilePickerCanceled}
				return
			}
			done <- pickResult{err: fmt.Errorf("Win32 file dialog failed (0x%x)", uint32(extErr))}
			return
		}

		chosen := windows.UTF16ToString(pathUTF16)
		if strings.TrimSpace(chosen) == "" {
			done <- pickResult{err: errFilePickerCanceled}
			return
		}
		done <- pickResult{path: chosen}
	}()
	res := <-done
	return res.path, res.err
}

func buildWin32FileFilter(extensions []string) []uint16 {
	var globs []string
	var labels []string
	for _, raw := range extensions {
		ext := strings.TrimSpace(raw)
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		globs = append(globs, "*"+strings.ToLower(ext))
		labels = append(labels, "*"+strings.ToLower(ext))
	}
	if len(globs) == 0 {
		return nil
	}
	desc := fmt.Sprintf("Supported Attachments (%s)", strings.Join(labels, ", "))
	spec := strings.Join(globs, ";")
	rawFilter := desc + "\x00" + spec + "\x00All Files (*.*)\x00*.*\x00\x00"
	return utf16.Encode([]rune(rawFilter))
}
