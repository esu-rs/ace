//go:build !windows && (!linux || android)

package ui

import (
	"io"

	"gioui.org/io/event"
)

type filePickerOS struct{}

func (p *filePickerOS) listenEvents(event.Event) {}

func (p *filePickerOS) chooseFile(...string) (io.ReadCloser, error) {
	return nil, errFilePickerUnsupported
}
