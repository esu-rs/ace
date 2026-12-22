//go:build darwin && !ios

package ui

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework UniformTypeIdentifiers

#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <AppKit/AppKit.h>
#include <UniformTypeIdentifiers/UniformTypeIdentifiers.h>

// aceOpenPanel is the panel being shown, or nil. Only the main thread uses it.
static NSOpenPanel *aceOpenPanel;

// acePickFile shows an open panel for one file with one of the given
// extensions, separated by commas, and waits for it to close. The panel is a
// sheet on the window of view, an NSView, if there is one. It returns the
// chosen path, which the caller frees, or NULL if the user canceled. It must
// not run on the main thread, which shows the panel meanwhile.
static char *acePickFile(uintptr_t view, const char *extensions) {
	__block char *path = NULL;
	dispatch_semaphore_t closed = dispatch_semaphore_create(0);
	dispatch_async(dispatch_get_main_queue(), ^{
		NSOpenPanel *panel = [NSOpenPanel openPanel];
		panel.message = @"Attach Image";
		panel.prompt = @"Attach";
		panel.canChooseFiles = YES;
		panel.canChooseDirectories = NO;
		panel.allowsMultipleSelection = NO;
		NSMutableArray<UTType *> *types = [NSMutableArray array];
		for (NSString *extension in [[NSString stringWithUTF8String:extensions] componentsSeparatedByString:@","]) {
			UTType *type = [UTType typeWithFilenameExtension:extension];
			if (type != nil && ![types containsObject:type]) {
				[types addObject:type];
			}
		}
		panel.allowedContentTypes = types;

		void (^onClose)(NSModalResponse) = ^(NSModalResponse response) {
			if (response == NSModalResponseOK && panel.URL != nil) {
				path = strdup(panel.URL.fileSystemRepresentation);
			}
			aceOpenPanel = nil;
			dispatch_semaphore_signal(closed);
		};
		aceOpenPanel = panel;
		NSWindow *window = view == 0 ? nil : ((__bridge NSView *)(void *)view).window;
		if (window != nil) {
			[panel beginSheetModalForWindow:window completionHandler:onClose];
		} else {
			[panel beginWithCompletionHandler:onClose];
		}
	});
	dispatch_semaphore_wait(closed, DISPATCH_TIME_FOREVER);
	return path;
}

// aceCancelPicker closes the panel being shown, as its Cancel button does.
static void aceCancelPicker(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		[aceOpenPanel cancel:nil];
	});
}
*/
import "C"

import (
	"context"
	"strings"
	"sync/atomic"
	"unsafe"

	"gioui.org/app"
	"gioui.org/io/event"
)

type filePickerOS struct {
	view atomic.Uintptr
}

func (p *filePickerOS) listenEvents(evt event.Event) {
	if view, ok := evt.(app.AppKitViewEvent); ok {
		p.view.Store(view.View)
	}
}

// chooseFile shows an open panel as a sheet on the ace window and returns the
// chosen path. Canceling ctx closes the panel.
func (p *filePickerOS) chooseFile(ctx context.Context, extensions ...string) (string, error) {
	names := make([]string, len(extensions))
	for i, ext := range extensions {
		names[i] = strings.TrimPrefix(ext, ".")
	}
	list := C.CString(strings.Join(names, ","))
	defer C.free(unsafe.Pointer(list))
	stop := context.AfterFunc(ctx, func() { C.aceCancelPicker() })
	defer stop()

	path := C.acePickFile(C.uintptr_t(p.view.Load()), list)
	if path == nil {
		return "", errFilePickerCanceled
	}
	defer C.free(unsafe.Pointer(path))
	return C.GoString(path), nil
}
