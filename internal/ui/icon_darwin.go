//go:build darwin && !ios

package ui

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit

#include <stddef.h>
#include <AppKit/AppKit.h>

// aceSetDockIcon makes the PNG image in data the application icon, which the
// Dock and the app switcher show until ace exits. It must run on the main
// thread, and returns 0 if AppKit cannot read the image.
static int aceSetDockIcon(const void *data, size_t len) {
	@autoreleasepool {
		NSImage *icon = [[NSImage alloc] initWithData:[NSData dataWithBytes:data length:len]];
		if (icon == nil) {
			return 0;
		}
		[[NSApplication sharedApplication] setApplicationIconImage:icon];
		return 1;
	}
}
*/
import "C"

import (
	"bytes"
	"errors"
	"fmt"
	"image/png"
	"unsafe"

	"gioui.org/app"
	"gioui.org/io/event"

	"github.com/esu-rs/ace/internal/appicon"
)

// The Dock icon is a 512-pixel image laid out on Apple's app icon grid, where
// artwork 824 units wide sits on a 1024-unit canvas, so ace's icon lines up
// with the other icons in the Dock.
const (
	dockIconSize = 512
	dockIconArt  = dockIconSize * 824 / 1024
)

// setWindowIcon sets the Dock icon once Gio reports the window's view. ace is
// a plain executable rather than an app bundle, so macOS has no bundle icon
// to show for it, and setting the application icon at runtime is the only
// option. macOS windows have no title bar icon.
func setWindowIcon(w *app.Window, evt event.Event) (handled bool, err error) {
	view, ok := evt.(app.AppKitViewEvent)
	if !ok || view.View == 0 {
		return false, nil
	}
	img, err := appicon.RenderInset(dockIconSize, dockIconArt)
	if err != nil {
		return true, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return true, fmt.Errorf("encode the Dock icon: %w", err)
	}
	data := buf.Bytes()
	set := C.int(0)
	// AppKit must be called on the main thread, but Gio hands window events to
	// this goroutine. w.Run passes the call to the main thread, which runs it
	// while it waits for this goroutine to take the event, and returns once
	// the call is done.
	w.Run(func() {
		set = C.aceSetDockIcon(unsafe.Pointer(&data[0]), C.size_t(len(data)))
	})
	if set == 0 {
		return true, errors.New("AppKit could not read the Dock icon image")
	}
	return true, nil
}
