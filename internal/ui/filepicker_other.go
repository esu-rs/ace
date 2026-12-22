//go:build !windows && (!linux || android) && (!darwin || ios)

package ui

import (
	"context"

	"gioui.org/io/event"
)

type filePickerOS struct{}

func (p *filePickerOS) listenEvents(event.Event) {}

func (p *filePickerOS) chooseFile(context.Context, ...string) (string, error) {
	return "", errFilePickerUnsupported
}
