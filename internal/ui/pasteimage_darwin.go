//go:build darwin && !ios

package ui

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit

#include <stdlib.h>
#include <string.h>
#include <AppKit/AppKit.h>

// The clipboard's image types, in order of preference. Most programs provide
// TIFF, and screenshots are PNG.
static NSArray<NSPasteboardType> *aceImageTypes(void) {
	return @[NSPasteboardTypePNG, @"public.jpeg", NSPasteboardTypeTIFF];
}

// aceClipboardHasImage reports whether the clipboard holds an image and no
// text. It must run on the main thread.
static int aceClipboardHasImage(void) {
	@autoreleasepool {
		NSPasteboard *board = [NSPasteboard generalPasteboard];
		if ([board availableTypeFromArray:@[NSPasteboardTypeString]] != nil) {
			return 0;
		}
		return [board availableTypeFromArray:aceImageTypes()] != nil;
	}
}

static void *aceCopyData(NSData *data, size_t *len) {
	if (data == nil || [data length] == 0) {
		return NULL;
	}
	void *copy = malloc([data length]);
	if (copy != NULL) {
		memcpy(copy, [data bytes], [data length]);
		*len = [data length];
	}
	return copy;
}

// aceCopyClipboardImage returns a copy of the image on the clipboard, which the
// caller frees, or NULL. It sets tiff if that is a TIFF image. It must run on
// the main thread.
static void *aceCopyClipboardImage(size_t *len, int *tiff) {
	@autoreleasepool {
		NSPasteboard *board = [NSPasteboard generalPasteboard];
		NSPasteboardType type = [board availableTypeFromArray:aceImageTypes()];
		if (type == nil) {
			return NULL;
		}
		*tiff = [type isEqualToString:NSPasteboardTypeTIFF];
		return aceCopyData([board dataForType:type], len);
	}
}

// acePNGFromTIFF converts a TIFF image to PNG. It returns a buffer that the
// caller frees, or NULL.
static void *acePNGFromTIFF(const void *data, size_t len, size_t *pngLen) {
	@autoreleasepool {
		NSBitmapImageRep *rep = [NSBitmapImageRep imageRepWithData:[NSData dataWithBytes:data length:len]];
		if (rep == nil) {
			return NULL;
		}
		return aceCopyData([rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}], pngLen);
	}
}
*/
import "C"

import (
	"bytes"
	"errors"
	"unsafe"

	"gioui.org/app"
)

// clipboardImage returns a function that reads the image on the clipboard, or
// nil if there is none or the clipboard also holds text. w.Run makes the calls
// on the main thread, where AppKit needs them.
func clipboardImage(w *app.Window) func() ([]byte, error) {
	if w == nil {
		return nil
	}
	has := C.int(0)
	w.Run(func() { has = C.aceClipboardHasImage() })
	if has == 0 {
		return nil
	}
	return func() ([]byte, error) {
		var (
			data unsafe.Pointer
			size C.size_t
			tiff C.int
		)
		w.Run(func() { data = C.aceCopyClipboardImage(&size, &tiff) })
		if data == nil {
			return nil, errors.New("the clipboard no longer holds an image")
		}
		defer C.free(data)
		if tiff == 0 {
			return pastedFile(copyBuffer(data, size))
		}
		var pngSize C.size_t
		converted := C.acePNGFromTIFF(data, size, &pngSize)
		if converted == nil {
			return nil, errors.New("AppKit could not convert the image")
		}
		defer C.free(converted)
		return copyBuffer(converted, pngSize), nil
	}
}

func copyBuffer(data unsafe.Pointer, size C.size_t) []byte {
	return bytes.Clone(unsafe.Slice((*byte)(data), int(size)))
}
