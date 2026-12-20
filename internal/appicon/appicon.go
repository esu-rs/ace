// Package appicon holds ace's application icon and renders it at the pixel
// sizes each platform asks for.
//
// The artwork is one master PNG, ace.png. Every rendering is derived from it
// by exact area averaging in integer arithmetic, so a given size renders to
// the same pixels on every platform, architecture, and Go version. The icon is
// never upscaled.
package appicon

import (
	"bytes"
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"sync"
)

// masterPNG is the icon artwork at full resolution: a square PNG on a
// transparent background.
//
//go:embed ace.png
var masterPNG []byte

var (
	masterOnce sync.Once
	masterImg  *image.NRGBA
	masterErr  error
)

// master returns the decoded artwork, decoding it on first use. Callers must
// not modify it.
func master() (*image.NRGBA, error) {
	masterOnce.Do(func() {
		masterImg, masterErr = decodeArtwork(masterPNG)
	})
	return masterImg, masterErr
}

// decodeArtwork decodes a square PNG into an NRGBA image anchored at (0, 0).
func decodeArtwork(data []byte) (*image.NRGBA, error) {
	src, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode the icon artwork: %w", err)
	}
	b := src.Bounds()
	if b.Dx() != b.Dy() || b.Dx() == 0 {
		return nil, fmt.Errorf("the icon artwork is %dx%d pixels, want a nonempty square", b.Dx(), b.Dy())
	}
	img := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			img.SetNRGBA(x, y, color.NRGBAModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA))
		}
	}
	return img, nil
}

// MaxSize returns the edge length of the artwork in pixels, the largest size
// the icon renders at.
func MaxSize() (int, error) {
	src, err := master()
	if err != nil {
		return 0, err
	}
	return src.Rect.Dx(), nil
}

// Render returns the icon as a size×size image whose artwork fills the whole
// canvas.
func Render(size int) (*image.NRGBA, error) {
	return RenderInset(size, size)
}

// RenderInset returns a size×size transparent canvas with the artwork scaled
// to art×art pixels and centered on it, for platforms whose icon grid keeps a
// margin around the artwork.
func RenderInset(size, art int) (*image.NRGBA, error) {
	src, err := master()
	if err != nil {
		return nil, err
	}
	if art < 1 || art > size {
		return nil, fmt.Errorf("cannot render the icon artwork at %d pixels on a %d-pixel canvas", art, size)
	}
	if n := src.Rect.Dx(); art > n {
		return nil, fmt.Errorf("cannot render the icon at %d pixels: the artwork is %d pixels, and the icon is never upscaled", art, n)
	}
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	off := (size - art) / 2
	areaAverage(dst, image.Pt(off, off), src, art)
	return dst, nil
}

// areaAverage scales the square image src, anchored at (0, 0), down to
// size×size pixels and writes them to dst with their top-left corner at at.
//
// Each output pixel is the exact average of the source area it covers. Color
// is weighted by alpha, so fully transparent source pixels contribute coverage
// but no color, and the result is non-premultiplied. Everything is computed in
// integers and rounded to nearest, which makes the output identical wherever
// it is computed. size must be between 1 and the width of src.
func areaAverage(dst *image.NRGBA, at image.Point, src *image.NRGBA, size int) {
	n := src.Rect.Dx()
	taps := areaTaps(n, size)
	// Each axis's weights add up to n, so the weights of one output pixel add
	// up to n².
	total := uint64(n) * uint64(n)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var sa, sr, sg, sb uint64
			for _, ty := range taps[y] {
				row := ty.src * src.Stride
				for _, tx := range taps[x] {
					o := row + 4*tx.src
					wa := ty.weight * tx.weight * uint64(src.Pix[o+3])
					sa += wa
					sr += wa * uint64(src.Pix[o])
					sg += wa * uint64(src.Pix[o+1])
					sb += wa * uint64(src.Pix[o+2])
				}
			}
			a := (sa + total/2) / total
			if a == 0 {
				// Leave the pixel fully transparent with zero color.
				continue
			}
			q := dst.PixOffset(at.X+x, at.Y+y)
			dst.Pix[q+0] = uint8((sr + sa/2) / sa)
			dst.Pix[q+1] = uint8((sg + sa/2) / sa)
			dst.Pix[q+2] = uint8((sb + sa/2) / sa)
			dst.Pix[q+3] = uint8(a)
		}
	}
}

// areaTap is one source pixel's share of an output pixel along one axis.
type areaTap struct {
	src    int
	weight uint64
}

// areaTaps returns, for each of the size output pixels along an axis of n
// source pixels, the source pixels it overlaps and by how much. Lengths are
// measured in units of 1/(n·size) of the axis, so a source pixel spans size
// units, an output pixel spans n units, and every overlap is an integer.
func areaTaps(n, size int) [][]areaTap {
	taps := make([][]areaTap, size)
	for j := range taps {
		lo, hi := j*n, (j+1)*n
		for i := lo / size; i*size < hi; i++ {
			w := min((i+1)*size, hi) - max(i*size, lo)
			taps[j] = append(taps[j], areaTap{src: i, weight: uint64(w)})
		}
	}
	return taps
}
