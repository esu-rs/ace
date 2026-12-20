package appicon

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestArtworkIsSquareOnATransparentBackground(t *testing.T) {
	src, err := master()
	if err != nil {
		t.Fatal(err)
	}
	n := src.Rect.Dx()
	if n < 256 {
		t.Fatalf("the artwork is %d pixels, want at least 256 so every platform size renders without upscaling", n)
	}
	for _, p := range []image.Point{{0, 0}, {n - 1, 0}, {0, n - 1}, {n - 1, n - 1}} {
		if a := src.NRGBAAt(p.X, p.Y).A; a != 0 {
			t.Errorf("the artwork's corner %v has alpha %d, want a transparent background", p, a)
		}
	}
}

func TestRenderAtFullSizeReproducesTheArtwork(t *testing.T) {
	src, err := master()
	if err != nil {
		t.Fatal(err)
	}
	n := src.Rect.Dx()
	got, err := Render(n)
	if err != nil {
		t.Fatal(err)
	}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			want := src.NRGBAAt(x, y)
			if want.A == 0 {
				want = color.NRGBA{}
			}
			if g := got.NRGBAAt(x, y); g != want {
				t.Fatalf("Render(%d) at (%d, %d) = %v, want the artwork's %v", n, x, y, g, want)
			}
		}
	}
}

func TestRenderSizes(t *testing.T) {
	sizes := append([]int{1, 2, 3, 7, 128, 129, 512}, WindowsIconSizes...)
	for _, size := range sizes {
		img, err := Render(size)
		if err != nil {
			t.Fatalf("Render(%d): %v", size, err)
		}
		if img.Rect != image.Rect(0, 0, size, size) {
			t.Fatalf("Render(%d) has bounds %v", size, img.Rect)
		}
		opaque := false
		for i := 3; i < len(img.Pix); i += 4 {
			if img.Pix[i] != 0 {
				opaque = true
				break
			}
		}
		if !opaque {
			t.Errorf("Render(%d) is fully transparent", size)
		}
	}
}

// TestAreaAverage checks the averaging on an image small enough to work out
// by hand: a 2×2 image of opaque red, transparent, transparent, and opaque
// blue averages to one pixel that is half covered, with the color of the two
// opaque pixels mixed equally and none of the transparent pixels' color.
func TestAreaAverage(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	src.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	src.SetNRGBA(1, 0, color.NRGBA{G: 255})
	src.SetNRGBA(0, 1, color.NRGBA{G: 255})
	src.SetNRGBA(1, 1, color.NRGBA{B: 255, A: 255})
	dst := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	areaAverage(dst, image.Point{}, src, 1)
	// Alpha is 510/4 = 127.5 and each color 65025/510 = 127.5, both rounded up.
	if got, want := dst.NRGBAAt(0, 0), (color.NRGBA{R: 128, B: 128, A: 128}); got != want {
		t.Fatalf("areaAverage = %v, want %v", got, want)
	}
}

// TestAreaTapsCoverTheAxis checks that every output pixel draws on exactly
// its share of the source axis, with each source pixel fully used once.
func TestAreaTapsCoverTheAxis(t *testing.T) {
	for _, tc := range []struct{ n, size int }{{774, 16}, {774, 256}, {774, 774}, {10, 3}, {3, 2}, {5, 1}} {
		taps := areaTaps(tc.n, tc.size)
		used := make([]uint64, tc.n)
		for j, row := range taps {
			var sum uint64
			for _, tap := range row {
				if tap.weight == 0 {
					t.Fatalf("areaTaps(%d, %d)[%d] has a zero-weight tap", tc.n, tc.size, j)
				}
				sum += tap.weight
				used[tap.src] += tap.weight
			}
			if sum != uint64(tc.n) {
				t.Fatalf("areaTaps(%d, %d)[%d] weights add up to %d, want %d", tc.n, tc.size, j, sum, tc.n)
			}
		}
		for i, u := range used {
			if u != uint64(tc.size) {
				t.Fatalf("areaTaps(%d, %d) uses source pixel %d for %d units, want %d", tc.n, tc.size, i, u, tc.size)
			}
		}
	}
}

func TestRenderInsetCentersTheArtwork(t *testing.T) {
	const size, art = 64, 32
	got, err := RenderInset(size, art)
	if err != nil {
		t.Fatal(err)
	}
	inner, err := Render(art)
	if err != nil {
		t.Fatal(err)
	}
	const off = (size - art) / 2
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			want := color.NRGBA{}
			if x >= off && x < off+art && y >= off && y < off+art {
				want = inner.NRGBAAt(x-off, y-off)
			}
			if g := got.NRGBAAt(x, y); g != want {
				t.Fatalf("RenderInset(%d, %d) at (%d, %d) = %v, want %v", size, art, x, y, g, want)
			}
		}
	}
}

func TestRenderRejectsSizesItCannotProduce(t *testing.T) {
	n, err := MaxSize()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ size, art int }{{0, 0}, {-1, -1}, {16, 0}, {16, 17}, {n + 1, n + 1}} {
		if _, err := RenderInset(tc.size, tc.art); err == nil {
			t.Errorf("RenderInset(%d, %d) succeeded, want an error", tc.size, tc.art)
		}
	}
}

func TestDecodeArtworkRejectsNonSquareImages(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeArtwork(buf.Bytes()); err == nil {
		t.Fatal("decodeArtwork accepted a 4x3 image")
	}
	if _, err := decodeArtwork([]byte("not a PNG")); err == nil {
		t.Fatal("decodeArtwork accepted data that is not a PNG")
	}
}
