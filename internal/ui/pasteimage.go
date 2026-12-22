package ui

import (
	"errors"
	"fmt"
	"io"

	"gioui.org/io/clipboard"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/transfer"
	"gioui.org/layout"

	"github.com/esu-rs/ace/internal/session"
)

var errClipboardChanged = errors.New("the clipboard no longer holds an image")

// mimeBMP is the only image format that WSLg offers for an image copied in
// Windows.
const mimeBMP = "image/bmp"

// handlePaste attaches the image on the clipboard when the user pastes into the
// composer. If the clipboard holds text, with or without an image, the editor
// pastes that as usual. It must run before the editor handles its events.
//
// On Windows and macOS, ace looks for an image itself. On Linux, the clipboard
// read that the editor makes brings the image (see "ace patch: paste-images" in
// the vendored Gio).
func (a *App) handlePaste(gtx layout.Context) {
	filters := []event.Filter{key.Filter{Focus: &a.composer, Required: key.ModShortcut, Name: "V"}}
	for _, mime := range []string{session.MIMEPNG, session.MIMEJPEG, mimeBMP} {
		filters = append(filters, transfer.TargetFilter{Target: &a.composer, Type: mime})
	}
	for {
		ev, ok := gtx.Event(filters...)
		if !ok {
			return
		}
		switch ev := ev.(type) {
		case key.Event:
			if ev.State != key.Press {
				continue
			}
			if read := a.clipboardImage(a.win); read != nil {
				a.attachPasted(read)
			} else {
				gtx.Execute(clipboard.ReadCmd{Tag: &a.composer})
			}
		case transfer.DataEvent:
			rc := ev.Open() // only valid now, not on the background goroutine
			a.attachPasted(func() ([]byte, error) {
				defer rc.Close()
				raw, err := io.ReadAll(rc)
				if err != nil {
					return nil, err
				}
				if ev.Type == mimeBMP {
					return pngFromBMP(raw)
				}
				return pastedFile(raw)
			})
		}
	}
}

// pastedFile applies the size limit of attached files to PNG or JPEG data from
// the clipboard. Bitmaps are limited by their pixels instead, because they are
// not compressed.
func pastedFile(raw []byte) ([]byte, error) {
	if len(raw) > maxComposerAttachByte {
		return nil, fmt.Errorf("the image is over the %d MB limit", maxComposerAttachByte/1_000_000)
	}
	return raw, nil
}

// attachPasted attaches the PNG or JPEG image that read returns. read runs on a
// background goroutine, because another program may take its time to provide
// the image, and converting a large one is slow. The composer shows
// "Attaching…" meanwhile.
func (a *App) attachPasted(read func() ([]byte, error)) {
	a.mu.Lock()
	a.clearSettledAttachErrsLocked()
	a.attachLoading++
	a.mu.Unlock()

	go func() {
		defer a.finishAttachLoad()
		part, err := a.loadPasted(read)
		if err != nil {
			a.recordAttachErr(fmt.Sprintf("pasted image: %v", err))
			return
		}
		a.mu.Lock()
		a.addPendingAttachmentLocked(part)
		a.mu.Unlock()
	}()
}

func (a *App) loadPasted(read func() ([]byte, error)) (session.ContentPart, error) {
	raw, err := read()
	if err != nil {
		return session.ContentPart{}, err
	}
	img, err := a.eng.PrepareImage(raw)
	if err != nil {
		return session.ContentPart{}, err
	}
	return img.Part("pasted image"), nil
}
