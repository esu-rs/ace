//go:build !windows && (!linux || android)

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
