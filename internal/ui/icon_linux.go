//go:build linux && !android

package ui

import (
	"image"

	"gioui.org/app"
	"gioui.org/io/event"

	"github.com/esu-rs/ace/internal/appicon"
)

// linuxIconSizes are the sizes, in pixels, of the icon images ace gives X11
// window managers and Wayland compositors, which scale the closest one to the
// size they show. They stop at 128 so the X11 property fits in one request
// without the BIG-REQUESTS extension.
var linuxIconSizes = []int{16, 24, 32, 48, 64, 128}

// setWindowIcon sets the window icon once Gio reports the native window:
// through the _NET_WM_ICON property on X11 (icon_x11.go), and through the
// xdg-toplevel-icon-v1 protocol on Wayland compositors that support it
// (icon_wayland.go). The native calls go through w.Run, which runs them where
// Gio uses the X11 or Wayland connection; on Linux that is this goroutine,
// the one that reads window events.
func setWindowIcon(w *app.Window, evt event.Event) (handled bool, err error) {
	switch view := evt.(type) {
	case app.X11ViewEvent:
		if view.Display == nil || view.Window == 0 {
			return false, nil
		}
		w.Run(func() { err = setX11Icon(view) })
		return true, err
	case app.WaylandViewEvent:
		if view.Display == nil || view.Toplevel == nil {
			return false, nil
		}
		w.Run(func() { err = setWaylandIcon(view) })
		return true, err
	}
	return false, nil
}

// renderIcons renders the icon at each of sizes.
func renderIcons(sizes []int) ([]*image.NRGBA, error) {
	imgs := make([]*image.NRGBA, len(sizes))
	for i, size := range sizes {
		img, err := appicon.Render(size)
		if err != nil {
			return nil, err
		}
		imgs[i] = img
	}
	return imgs, nil
}

// netWMIcon packs imgs as the value of the _NET_WM_ICON property: for each
// image, its width and height, then its pixels row by row as
// non-premultiplied 0xAARRGGBB values.
func netWMIcon(imgs []*image.NRGBA) []uint32 {
	n := 0
	for _, img := range imgs {
		n += 2 + img.Rect.Dx()*img.Rect.Dy()
	}
	data := make([]uint32, 0, n)
	for _, img := range imgs {
		w, h := img.Rect.Dx(), img.Rect.Dy()
		data = append(data, uint32(w), uint32(h))
		for y := img.Rect.Min.Y; y < img.Rect.Max.Y; y++ {
			for x := img.Rect.Min.X; x < img.Rect.Max.X; x++ {
				p := img.Pix[img.PixOffset(x, y):]
				data = append(data, uint32(p[3])<<24|uint32(p[0])<<16|uint32(p[1])<<8|uint32(p[2]))
			}
		}
	}
	return data
}

// putShmARGB writes img to dst as wl_shm ARGB8888 pixels, packed with a
// stride of four bytes per pixel: each pixel is a little-endian 0xAARRGGBB
// value (bytes B, G, R, A) with premultiplied alpha, as Wayland buffers use.
func putShmARGB(dst []byte, img *image.NRGBA) {
	i := 0
	for y := img.Rect.Min.Y; y < img.Rect.Max.Y; y++ {
		for x := img.Rect.Min.X; x < img.Rect.Max.X; x++ {
			p := img.Pix[img.PixOffset(x, y):]
			a := uint32(p[3])
			dst[i+0] = premultiply(p[2], a)
			dst[i+1] = premultiply(p[1], a)
			dst[i+2] = premultiply(p[0], a)
			dst[i+3] = p[3]
			i += 4
		}
	}
}

// premultiply returns c scaled by alpha a, both out of 255, rounded to nearest.
func premultiply(c uint8, a uint32) uint8 {
	return uint8((uint32(c)*a + 127) / 255)
}
