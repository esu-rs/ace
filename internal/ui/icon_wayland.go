//go:build linux && !android && !nowayland

package ui

/*
#cgo linux pkg-config: wayland-client

#include <errno.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <wayland-client.h>

// Client glue for the staging protocol xdg-toplevel-icon-v1, equivalent to
// what wayland-scanner generates for it (private-code and client-header),
// limited to the requests ace sends. Gio's own glue does not cover it.

static const struct wl_interface ace_xdg_toplevel_icon_v1_interface;

// ace_xdg_toplevel_interface stands in for xdg_toplevel_interface, which
// Gio's xdg-shell glue defines with hidden visibility in another package.
// libwayland reads the argument interfaces of a message only for events it
// receives and to label new objects in WAYLAND_DEBUG output, and compares
// interfaces by name, so a stand-in with the right name is equivalent.
static const struct wl_interface ace_xdg_toplevel_interface = {
	"xdg_toplevel", 1,
	0, NULL,
	0, NULL,
};

static const struct wl_interface *ace_xdg_toplevel_icon_types[] = {
	NULL,
	&ace_xdg_toplevel_icon_v1_interface,
	&ace_xdg_toplevel_interface,
	&ace_xdg_toplevel_icon_v1_interface,
	&wl_buffer_interface,
	NULL,
};

static const struct wl_message ace_xdg_toplevel_icon_manager_v1_requests[] = {
	{ "destroy", "", ace_xdg_toplevel_icon_types + 0 },
	{ "create_icon", "n", ace_xdg_toplevel_icon_types + 1 },
	{ "set_icon", "o?o", ace_xdg_toplevel_icon_types + 2 },
};

static const struct wl_message ace_xdg_toplevel_icon_manager_v1_events[] = {
	{ "icon_size", "i", ace_xdg_toplevel_icon_types + 0 },
	{ "done", "", ace_xdg_toplevel_icon_types + 0 },
};

static const struct wl_interface ace_xdg_toplevel_icon_manager_v1_interface = {
	"xdg_toplevel_icon_manager_v1", 1,
	3, ace_xdg_toplevel_icon_manager_v1_requests,
	2, ace_xdg_toplevel_icon_manager_v1_events,
};

static const struct wl_message ace_xdg_toplevel_icon_v1_requests[] = {
	{ "destroy", "", ace_xdg_toplevel_icon_types + 0 },
	{ "set_name", "s", ace_xdg_toplevel_icon_types + 0 },
	{ "add_buffer", "oi", ace_xdg_toplevel_icon_types + 4 },
};

static const struct wl_interface ace_xdg_toplevel_icon_v1_interface = {
	"xdg_toplevel_icon_v1", 1,
	3, ace_xdg_toplevel_icon_v1_requests,
	0, NULL,
};

enum {
	ACE_XDG_TOPLEVEL_ICON_MANAGER_V1_DESTROY = 0,
	ACE_XDG_TOPLEVEL_ICON_MANAGER_V1_CREATE_ICON = 1,
	ACE_XDG_TOPLEVEL_ICON_MANAGER_V1_SET_ICON = 2,
	ACE_XDG_TOPLEVEL_ICON_V1_ADD_BUFFER = 2,
};

struct ace_xdg_toplevel_icon_manager_v1_listener {
	void (*icon_size)(void *data, struct wl_proxy *manager, int32_t size);
	void (*done)(void *data, struct wl_proxy *manager);
};

// ace_wl_icon holds the Wayland objects behind ace's toplevel icon. They live
// on a private event queue, so ace can wait for the compositor's replies
// without dispatching events that belong to Gio.
struct ace_wl_icon {
	struct wl_display *display;
	struct wl_event_queue *queue;
	struct wl_shm *shm;
	struct wl_proxy *manager;
	// sizes holds the icon sizes the compositor prefers, if it names any.
	int32_t sizes[16];
	int nsizes;
};

static void ace_icon_manager_icon_size(void *data, struct wl_proxy *manager, int32_t size) {
	struct ace_wl_icon *icon = data;
	if (icon->nsizes < (int)(sizeof icon->sizes / sizeof icon->sizes[0])) {
		icon->sizes[icon->nsizes++] = size;
	}
}

static void ace_icon_manager_done(void *data, struct wl_proxy *manager) {
}

static const struct ace_xdg_toplevel_icon_manager_v1_listener ace_icon_manager_listener = {
	ace_icon_manager_icon_size,
	ace_icon_manager_done,
};

static void ace_registry_global(void *data, struct wl_registry *registry, uint32_t name, const char *interface, uint32_t version) {
	struct ace_wl_icon *icon = data;
	if (strcmp(interface, wl_shm_interface.name) == 0 && icon->shm == NULL) {
		icon->shm = wl_registry_bind(registry, name, &wl_shm_interface, 1);
	} else if (strcmp(interface, ace_xdg_toplevel_icon_manager_v1_interface.name) == 0 && icon->manager == NULL) {
		icon->manager = wl_registry_bind(registry, name, &ace_xdg_toplevel_icon_manager_v1_interface, 1);
		if (icon->manager != NULL) {
			wl_proxy_add_listener(icon->manager, (void (**)(void))&ace_icon_manager_listener, icon);
		}
	}
}

static void ace_registry_global_remove(void *data, struct wl_registry *registry, uint32_t name) {
}

static const struct wl_registry_listener ace_registry_listener = {
	ace_registry_global,
	ace_registry_global_remove,
};

// ace_wl_icon_free destroys icon's objects and its queue. It is only for an
// icon that was never set on a toplevel.
static void ace_wl_icon_free(struct ace_wl_icon *icon) {
	if (icon->manager != NULL) {
		wl_proxy_marshal(icon->manager, ACE_XDG_TOPLEVEL_ICON_MANAGER_V1_DESTROY);
		wl_proxy_destroy(icon->manager);
	}
	if (icon->shm != NULL) {
		wl_shm_destroy(icon->shm);
	}
	wl_event_queue_destroy(icon->queue);
	free(icon);
}

// ace_wl_icon_new binds wl_shm and xdg_toplevel_icon_manager_v1 on a private
// queue, and collects the icon sizes the compositor prefers, which it sends
// once the manager is bound. It returns NULL if the connection fails or memory
// runs out. The returned icon's manager is NULL if the compositor does not
// support the protocol.
static struct ace_wl_icon *ace_wl_icon_new(struct wl_display *display) {
	struct ace_wl_icon *icon = calloc(1, sizeof *icon);
	if (icon == NULL) {
		return NULL;
	}
	icon->display = display;
	icon->queue = wl_display_create_queue(display);
	if (icon->queue == NULL) {
		free(icon);
		return NULL;
	}
	struct wl_display *wrapper = wl_proxy_create_wrapper(display);
	if (wrapper == NULL) {
		ace_wl_icon_free(icon);
		return NULL;
	}
	wl_proxy_set_queue((struct wl_proxy *)wrapper, icon->queue);
	struct wl_registry *registry = wl_display_get_registry(wrapper);
	wl_proxy_wrapper_destroy(wrapper);
	if (registry == NULL) {
		ace_wl_icon_free(icon);
		return NULL;
	}
	wl_registry_add_listener(registry, &ace_registry_listener, icon);
	int ok = wl_display_roundtrip_queue(display, icon->queue) >= 0;
	if (ok && icon->manager != NULL) {
		// The manager sends its preferred sizes after being bound, which the
		// first roundtrip only requested.
		ok = wl_display_roundtrip_queue(display, icon->queue) >= 0;
	}
	wl_registry_destroy(registry);
	if (!ok) {
		ace_wl_icon_free(icon);
		return NULL;
	}
	return icon;
}

// ace_wl_icon_set creates an xdg_toplevel_icon_v1 with one square wl_shm
// buffer per entry of sizes, each at the matching offset in the pool_size
// bytes of fd, and assigns it to toplevel. The compositor applies it on the
// toplevel's next commit. The icon, its buffers, and the queue are never
// destroyed: the protocol requires the buffers to outlive the icon, and ace's
// window keeps its icon until it closes. It returns 0 if memory runs out or
// the connection fails.
static int ace_wl_icon_set(struct ace_wl_icon *icon, struct wl_proxy *toplevel, int fd, int32_t pool_size, const int32_t *sizes, const int32_t *offsets, int n) {
	struct wl_shm_pool *pool = wl_shm_create_pool(icon->shm, fd, pool_size);
	if (pool == NULL) {
		return 0;
	}
	struct wl_proxy *xdg_icon = wl_proxy_marshal_constructor(icon->manager,
		ACE_XDG_TOPLEVEL_ICON_MANAGER_V1_CREATE_ICON, &ace_xdg_toplevel_icon_v1_interface, NULL);
	if (xdg_icon == NULL) {
		wl_shm_pool_destroy(pool);
		return 0;
	}
	for (int i = 0; i < n; i++) {
		struct wl_buffer *buffer = wl_shm_pool_create_buffer(pool, offsets[i], sizes[i], sizes[i], 4 * sizes[i], WL_SHM_FORMAT_ARGB8888);
		if (buffer == NULL) {
			// The icon is left unassigned; its buffers stay alive with it.
			wl_shm_pool_destroy(pool);
			return 0;
		}
		wl_proxy_marshal(xdg_icon, ACE_XDG_TOPLEVEL_ICON_V1_ADD_BUFFER, buffer, 1);
	}
	// Buffers keep their memory after their pool is destroyed.
	wl_shm_pool_destroy(pool);
	wl_proxy_marshal(icon->manager, ACE_XDG_TOPLEVEL_ICON_MANAGER_V1_SET_ICON, toplevel, xdg_icon);
	if (wl_display_flush(icon->display) < 0 && errno != EAGAIN) {
		return 0;
	}
	return 1;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"image"
	"slices"

	"gioui.org/app"
	"golang.org/x/sys/unix"

	"github.com/esu-rs/ace/internal/appicon"
)

// setWaylandIcon gives the toplevel in view an icon through the
// xdg-toplevel-icon-v1 protocol, with an image at each of linuxIconSizes and
// at each size the compositor prefers. It returns errWindowIconUnsupported if
// the compositor lacks the protocol; GNOME's Mutter, for one, takes window
// icons only from the desktop entry that matches the window's app ID.
//
// It runs on the goroutine that dispatches Gio's Wayland events, which is not
// dispatching while it handles this event, and it waits for the compositor
// only on its own event queue.
func setWaylandIcon(view app.WaylandViewEvent) error {
	icon := C.ace_wl_icon_new((*C.struct_wl_display)(view.Display))
	if icon == nil {
		return errors.New("could not query the Wayland compositor's globals")
	}
	if icon.manager == nil || icon.shm == nil {
		C.ace_wl_icon_free(icon)
		return errWindowIconUnsupported
	}
	preferred := make([]int, int(icon.nsizes))
	for i := range preferred {
		preferred[i] = int(icon.sizes[i])
	}
	sizes, err := waylandIconSizes(preferred)
	if err != nil {
		C.ace_wl_icon_free(icon)
		return err
	}
	imgs, err := renderIcons(sizes)
	if err != nil {
		C.ace_wl_icon_free(icon)
		return err
	}

	// Lay the images out back to back in one shared-memory file.
	csizes := make([]C.int32_t, len(sizes))
	offsets := make([]C.int32_t, len(sizes))
	total := 0
	for i, size := range sizes {
		csizes[i] = C.int32_t(size)
		offsets[i] = C.int32_t(total)
		total += 4 * size * size
	}
	fd, err := shmIconFile(imgs, total)
	if err != nil {
		C.ace_wl_icon_free(icon)
		return err
	}
	// The pool request carries a duplicate of fd, so it can be closed after.
	defer unix.Close(fd)
	if C.ace_wl_icon_set(icon, (*C.struct_wl_proxy)(view.Toplevel), C.int(fd), C.int32_t(total), &csizes[0], &offsets[0], C.int(len(sizes))) == 0 {
		return errors.New("the Wayland connection failed while setting the window icon")
	}
	return nil
}

// waylandIconSizes returns linuxIconSizes together with the sizes the
// compositor prefers, sorted and without duplicates. Preferred sizes larger
// than the artwork are left out, since the icon is never upscaled.
func waylandIconSizes(preferred []int) ([]int, error) {
	maxSize, err := appicon.MaxSize()
	if err != nil {
		return nil, err
	}
	sizes := slices.Clone(linuxIconSizes)
	for _, size := range preferred {
		if size >= 1 && size <= maxSize {
			sizes = append(sizes, size)
		}
	}
	slices.Sort(sizes)
	return slices.Compact(sizes), nil
}

// shmIconFile returns a memory-backed file of total bytes holding imgs back
// to back as wl_shm ARGB8888 pixels.
func shmIconFile(imgs []*image.NRGBA, total int) (int, error) {
	fd, err := unix.MemfdCreate("ace-icon", unix.MFD_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("create the window icon's shared memory: %w", err)
	}
	if err := writeShmIcons(fd, imgs, total); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func writeShmIcons(fd int, imgs []*image.NRGBA, total int) error {
	if err := unix.Ftruncate(fd, int64(total)); err != nil {
		return fmt.Errorf("size the window icon's shared memory: %w", err)
	}
	mem, err := unix.Mmap(fd, 0, total, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("map the window icon's shared memory: %w", err)
	}
	off := 0
	for _, img := range imgs {
		putShmARGB(mem[off:], img)
		off += 4 * img.Rect.Dx() * img.Rect.Dy()
	}
	if err := unix.Munmap(mem); err != nil {
		return fmt.Errorf("unmap the window icon's shared memory: %w", err)
	}
	return nil
}
