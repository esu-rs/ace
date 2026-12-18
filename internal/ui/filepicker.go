package ui

import (
	"context"
	"errors"
	"fmt"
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

// chooseFile shows a file-selection dialog filtered to extensions and returns
// the chosen local path without opening it; callers apply their own checks
// before opening. It returns errFilePickerCanceled if the user dismisses the
// dialog or ctx is canceled. Where the platform supports it (the XDG portal),
// canceling ctx also closes the dialog; the modal Win32 dialog cannot be
// closed from ace and only returns once the user dismisses it.
func (p *filePicker) chooseFile(ctx context.Context, extensions ...string) (string, error) {
	if p == nil {
		return "", errFilePickerUnsupported
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.os.chooseFile(ctx, extensions...)
}

// fileChooserResponseErr maps the response code of an XDG Desktop Portal
// file chooser request to an error. 0 (success) maps to nil and 1 (the user
// canceled) to errFilePickerCanceled. 2 means the interaction ended some
// other way, for example because the portal backend failed; it and any
// unknown code are reported as errors rather than treated as a cancel.
func fileChooserResponseErr(code uint32) error {
	switch code {
	case 0:
		return nil
	case 1:
		return errFilePickerCanceled
	case 2:
		return errors.New("the desktop portal ended the file chooser without a selection (response code 2)")
	default:
		return fmt.Errorf("the desktop portal returned unexpected response code %d", code)
	}
}

// portalOwnerLost reports whether the body of an org.freedesktop.DBus
// NameOwnerChanged signal (name, old owner, new owner) shows owner, the unique
// bus name serving portalName, giving that name up: the portal service exited
// or was replaced, so a request it was serving will never get a Response.
func portalOwnerLost(body []any, portalName, owner string) bool {
	if len(body) < 3 || owner == "" {
		return false
	}
	name, ok1 := body[0].(string)
	oldOwner, ok2 := body[1].(string)
	newOwner, ok3 := body[2].(string)
	return ok1 && ok2 && ok3 && name == portalName && oldOwner == owner && newOwner != owner
}
