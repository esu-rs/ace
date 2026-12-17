package ui

import (
	"errors"
	"io"
	"sync"

	"gioui.org/io/event"
)

var (
	errFilePickerCanceled    = errors.New("user canceled file selection")
	errFilePickerUnsupported = errors.New("native file picker is not available on this platform")
)

// filePicker opens native OS file-selection dialogs using only standard Gio
// view events and transitive dependencies already required by gioui.org
// (Win32 GetOpenFileNameW on Windows; XDG Desktop Portal over D-Bus on Linux),
// avoiding any dependency on gioui.org/x.
type filePicker struct {
	mu sync.Mutex
	os filePickerOS
}

func newFilePicker() *filePicker {
	return &filePicker{}
}

func (p *filePicker) listenEvents(evt event.Event) {
	if p == nil {
		return
	}
	p.os.listenEvents(evt)
}

func (p *filePicker) chooseFile(extensions ...string) (io.ReadCloser, error) {
	if p == nil {
		return nil, errFilePickerUnsupported
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.os.chooseFile(extensions...)
}
