//go:build linux && !android

package ui

import (
	"image"
	"image/color"
	"slices"
	"testing"

	"gioui.org/app"
	"gioui.org/io/event"
)

// zeroViewEvents returns the view events Gio sends when a window goes away,
// which carry no window.
func zeroViewEvents() []event.Event {
	return []event.Event{app.X11ViewEvent{}, app.WaylandViewEvent{}}
}

// iconTestImage returns a 2×1 image: a half-transparent orange pixel and a
// fully transparent one whose color must not survive premultiplication.
func iconTestImage() *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	img.SetNRGBA(0, 0, color.NRGBA{R: 0xff, G: 0x80, B: 0x10, A: 0x80})
	img.SetNRGBA(1, 0, color.NRGBA{R: 0x12, G: 0x34, B: 0x56, A: 0})
	return img
}

func TestNetWMIcon(t *testing.T) {
	small := iconTestImage()
	big := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	big.SetNRGBA(0, 0, color.NRGBA{R: 1, G: 2, B: 3, A: 4})
	got := netWMIcon([]*image.NRGBA{small, big})
	want := []uint32{2, 1, 0x80ff8010, 0x00123456, 1, 1, 0x04010203}
	if !slices.Equal(got, want) {
		t.Fatalf("netWMIcon = %#x, want %#x", got, want)
	}
}

func TestPutShmARGB(t *testing.T) {
	got := make([]byte, 8)
	putShmARGB(got, iconTestImage())
	// Premultiplied by 0x80/0xff: 0xff → 0x80, 0x80 → 0x40, 0x10 → 0x08, in
	// B, G, R, A byte order; the transparent pixel becomes all zero.
	want := []byte{0x08, 0x40, 0x80, 0x80, 0, 0, 0, 0}
	if !slices.Equal(got, want) {
		t.Fatalf("putShmARGB = % x, want % x", got, want)
	}
}

func TestWaylandIconSizes(t *testing.T) {
	got, err := waylandIconSizes([]int{64, 96, 0, -8, 1 << 20, 96})
	if err != nil {
		t.Fatal(err)
	}
	want := []int{16, 24, 32, 48, 64, 96, 128}
	if !slices.Equal(got, want) {
		t.Fatalf("waylandIconSizes = %v, want %v", got, want)
	}
}

func TestLinuxIconSizesRender(t *testing.T) {
	imgs, err := renderIcons(linuxIconSizes)
	if err != nil {
		t.Fatal(err)
	}
	for i, img := range imgs {
		if s := linuxIconSizes[i]; img.Rect != image.Rect(0, 0, s, s) {
			t.Fatalf("the %d-pixel icon has bounds %v", s, img.Rect)
		}
	}
}
