//go:build linux && !android && !nox11

package ui

/*
#cgo linux pkg-config: x11

#include <stdint.h>
#include <stdlib.h>
#include <X11/Xlib.h>
#include <X11/Xatom.h>

// aceSetNetWMIcon sets win's _NET_WM_ICON property to the n values in icon.
// Xlib takes 32-bit property data as an array of C longs, which are 64 bits
// wide on 64-bit systems, so the values are widened into a copy first. It
// returns 0 if the copy cannot be allocated.
static int aceSetNetWMIcon(Display *dpy, Window win, const uint32_t *icon, int n) {
	unsigned long *data = malloc(sizeof(unsigned long) * (size_t)n);
	if (data == NULL) {
		return 0;
	}
	for (int i = 0; i < n; i++) {
		data[i] = icon[i];
	}
	Atom prop = XInternAtom(dpy, "_NET_WM_ICON", False);
	XChangeProperty(dpy, win, prop, XA_CARDINAL, 32, PropModeReplace, (const unsigned char *)data, n);
	XFlush(dpy);
	free(data);
	return 1;
}
*/
import "C"

import (
	"errors"
	"unsafe"

	"gioui.org/app"
)

// setX11Icon sets the _NET_WM_ICON property of the window in view, which
// window managers and taskbars show as its icon. Gio initializes Xlib for
// use from several threads, so the display it reports can be used here.
func setX11Icon(view app.X11ViewEvent) error {
	imgs, err := renderIcons(linuxIconSizes)
	if err != nil {
		return err
	}
	data := netWMIcon(imgs)
	if C.aceSetNetWMIcon((*C.Display)(view.Display), C.Window(view.Window), (*C.uint32_t)(unsafe.Pointer(&data[0])), C.int(len(data))) == 0 {
		return errors.New("out of memory while setting the X11 window icon")
	}
	return nil
}
