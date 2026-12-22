package ui

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"testing"
)

// dibSpec describes a bitmap for buildDIB.
type dibSpec struct {
	header      int // the size of the header
	bitCount    int
	compression uint32
	masks       []uint32 // written right after the first 40 bytes
	repeatMasks bool     // written again after a larger header
	palette     []color.NRGBA
	topDown     bool
	width       int
	rows        [][]uint32 // pixel values or palette indexes, from the top
}

func buildDIB(s dibSpec) []byte {
	le := binary.LittleEndian
	out := make([]byte, s.header)
	height := int32(len(s.rows))
	if s.topDown {
		height = -height
	}
	le.PutUint32(out[0:], uint32(s.header))
	le.PutUint32(out[4:], uint32(s.width))
	le.PutUint32(out[8:], uint32(height))
	le.PutUint16(out[12:], 1)
	le.PutUint16(out[14:], uint16(s.bitCount))
	le.PutUint32(out[16:], s.compression)
	le.PutUint32(out[32:], uint32(len(s.palette)))
	for i, m := range s.masks {
		if s.header == 40 {
			out = le.AppendUint32(out, m)
		} else {
			le.PutUint32(out[40+4*i:], m)
		}
	}
	if s.repeatMasks {
		for _, m := range s.masks[:3] {
			out = le.AppendUint32(out, m)
		}
	}
	for _, c := range s.palette {
		out = append(out, c.B, c.G, c.R, 0)
	}
	for i := range s.rows {
		row := s.rows[i]
		if !s.topDown {
			row = s.rows[len(s.rows)-1-i]
		}
		line := make([]byte, (len(row)*s.bitCount+31)/32*4)
		for x, v := range row {
			if s.bitCount < 8 {
				line[x*s.bitCount/8] |= byte(v) << (8 - s.bitCount - x*s.bitCount%8)
				continue
			}
			for b := range s.bitCount / 8 {
				line[x*s.bitCount/8+b] = byte(v >> (8 * b))
			}
		}
		out = append(out, line...)
	}
	return out
}

var (
	bmpRed   = color.NRGBA{R: 0xFF, A: 0xFF}
	bmpGreen = color.NRGBA{G: 0xFF, A: 0xFF}
	bmpBlue  = color.NRGBA{B: 0xFF, A: 0xFF}
)

func TestDecodeDIB(t *testing.T) {
	// Three columns wide, so that rows need padding, and different at the top
	// and the bottom.
	rgb := [][]uint32{{0xFF0000, 0x00FF00, 0x0000FF}, {0x0000FF, 0x0000FF, 0xFF0000}}
	want := [][]color.NRGBA{{bmpRed, bmpGreen, bmpBlue}, {bmpBlue, bmpBlue, bmpRed}}
	bgraMasks := []uint32{0xFF0000, 0xFF00, 0xFF, 0xFF000000}
	palette := []color.NRGBA{bmpRed, bmpGreen, bmpBlue}
	indexes := [][]uint32{{0, 1, 2}, {2, 2, 0}}

	for name, tc := range map[string]struct {
		spec dibSpec
		want [][]color.NRGBA
	}{
		"24 bits":                      {dibSpec{header: 40, bitCount: 24, rows: rgb}, want},
		"24 bits, top down":            {dibSpec{header: 40, bitCount: 24, rows: rgb, topDown: true}, want},
		"32 bits, unused fourth byte":  {dibSpec{header: 40, bitCount: 32, rows: [][]uint32{{0xFF0000, 0x7F00FF00, 0xFF0000FF}, rgb[1]}}, want},
		"32 bits, masks":               {dibSpec{header: 40, bitCount: 32, compression: biBitfields, masks: bgraMasks[:3], rows: rgb}, want},
		"32 bits, other order":         {dibSpec{header: 40, bitCount: 32, compression: biBitfields, masks: []uint32{0xFF, 0xFF00, 0xFF0000}, rows: [][]uint32{{0x0000FF, 0x00FF00, 0xFF0000}, {0xFF0000, 0xFF0000, 0x0000FF}}}, want},
		"V5 with alpha":                {dibSpec{header: 124, bitCount: 32, compression: biBitfields, masks: bgraMasks, rows: [][]uint32{{0x80FF0000, 0xFF00FF00}}}, [][]color.NRGBA{{{R: 0xFF, A: 0x80}, bmpGreen}}},
		"V5 with an empty alpha":       {dibSpec{header: 124, bitCount: 32, compression: biBitfields, masks: bgraMasks, rows: rgb}, want},
		"V5 with the masks repeated":   {dibSpec{header: 124, bitCount: 32, compression: biBitfields, masks: bgraMasks, repeatMasks: true, rows: rgb}, want},
		"V5 without masks, top down":   {dibSpec{header: 124, bitCount: 32, rows: rgb, topDown: true}, want},
		"16 bits, 5-5-5":               {dibSpec{header: 40, bitCount: 16, rows: [][]uint32{{0x7C00, 0x03E0, 0x001F}, {0x001F, 0x001F, 0x7C00}}}, want},
		"16 bits, 5-6-5":               {dibSpec{header: 40, bitCount: 16, compression: biBitfields, masks: []uint32{0xF800, 0x07E0, 0x001F}, rows: [][]uint32{{0xF800, 0x07E0, 0x001F}, {0x001F, 0x001F, 0xF800}}}, want},
		"8 bits":                       {dibSpec{header: 40, bitCount: 8, palette: palette, rows: indexes}, want},
		"4 bits":                       {dibSpec{header: 40, bitCount: 4, palette: palette, rows: indexes}, want},
		"1 bit":                        {dibSpec{header: 40, bitCount: 1, palette: palette[:2], rows: [][]uint32{{0, 1, 1}, {1, 0, 0}}}, [][]color.NRGBA{{bmpRed, bmpGreen, bmpGreen}, {bmpGreen, bmpRed, bmpRed}}},
		"8 bits, index beyond palette": {dibSpec{header: 40, bitCount: 8, palette: palette, rows: [][]uint32{{0, 200}}}, [][]color.NRGBA{{bmpRed, {A: 0xFF}}}},
	} {
		tc.spec.width = len(tc.spec.rows[0])
		dib := buildDIB(tc.spec)
		check := func(how string, raw []byte, err error) {
			t.Helper()
			if err != nil {
				t.Errorf("%s, %s: %v", name, how, err)
				return
			}
			img, err := png.Decode(bytes.NewReader(raw))
			if err != nil || img.Bounds().Size() != image.Pt(len(tc.want[0]), len(tc.want)) {
				t.Errorf("%s, %s: got %v, %v", name, how, img, err)
				return
			}
			for y, row := range tc.want {
				for x, c := range row {
					if got := color.NRGBAModel.Convert(img.At(x, y)); got != c {
						t.Errorf("%s, %s: pixel (%d, %d) = %v, want %v", name, how, x, y, got, c)
					}
				}
			}
		}
		raw, err := pngFromDIB(dib)
		check("as a DIB", raw, err)
		// A global memory block is often larger than its content.
		raw, err = pngFromDIB(append(bytes.Clone(dib), make([]byte, 12)...))
		check("with bytes to spare", raw, err)

		header := append([]byte("BM"), make([]byte, bmpFileHeaderSize-2)...)
		pixels := len(dib) - len(tc.spec.rows)*((tc.spec.width*tc.spec.bitCount+31)/32*4)
		binary.LittleEndian.PutUint32(header[10:], uint32(bmpFileHeaderSize+pixels))
		raw, err = pngFromBMP(append(header, dib...))
		check("as a BMP file", raw, err)

		// Whatever is missing or wrong must be an error or a picture, never a
		// panic.
		for n := range dib {
			if _, err := pngFromDIB(dib[:n]); err == nil {
				t.Errorf("%s: cut to %d of %d bytes, it still decodes", name, n, len(dib))
			}
		}
		rng := rand.New(rand.NewPCG(1, 2))
		for range 2000 {
			bad := bytes.Clone(dib)
			for range 1 + rng.IntN(3) {
				bad[rng.IntN(min(len(bad), 60))] = byte(rng.Uint32())
			}
			if w, h := int32(binary.LittleEndian.Uint32(bad[4:])), int32(binary.LittleEndian.Uint32(bad[8:])); int64(w)*int64(h) > 1_000_000 {
				continue // It is refused for its size alone, or takes too long.
			}
			_, _ = pngFromDIB(bad)
		}
	}

	huge := buildDIB(dibSpec{header: 40, bitCount: 24, width: 3, rows: rgb})
	for _, size := range [][2]uint32{{1 << 30, 1 << 30}, {0x7FFFFFFF, 0x80000000}, {100_000, 1000}, {0, 5}, {5, 0}, {0xFFFFFFFF, 5}} {
		binary.LittleEndian.PutUint32(huge[4:], size[0])
		binary.LittleEndian.PutUint32(huge[8:], size[1])
		if _, err := pngFromDIB(huge); err == nil {
			t.Errorf("a bitmap that claims to be %dx%d must be refused", int32(size[0]), int32(size[1]))
		}
	}
	if _, err := pngFromDIB(buildDIB(dibSpec{header: 40, bitCount: 8, compression: 1, palette: palette, width: 3, rows: indexes})); err == nil {
		t.Error("a run-length-encoded bitmap must be refused")
	}
}
