package ui

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math/bits"

	"github.com/esu-rs/ace/internal/engine"
)

// bmpFileHeaderSize is the size of the header that a BMP file puts before the
// same data that the Windows clipboard holds as a device-independent bitmap.
const bmpFileHeaderSize = 14

// Values of biCompression.
const (
	biRGB            = 0
	biBitfields      = 3
	biAlphaBitfields = 6
)

var errBadBitmap = errors.New("the bitmap is damaged")

// pngFromBMP converts a BMP file to PNG.
func pngFromBMP(raw []byte) ([]byte, error) {
	if len(raw) < bmpFileHeaderSize || string(raw[:2]) != "BM" {
		return nil, errBadBitmap
	}
	pixels := int64(binary.LittleEndian.Uint32(raw[10:])) - bmpFileHeaderSize
	if pixels <= 0 {
		return nil, errBadBitmap
	}
	return bitmapToPNG(raw[bmpFileHeaderSize:], pixels)
}

// pngFromDIB converts a packed device-independent bitmap, the CF_DIB and
// CF_DIBV5 formats of the Windows clipboard, to PNG.
func pngFromDIB(dib []byte) ([]byte, error) {
	return bitmapToPNG(dib, 0)
}

func bitmapToPNG(dib []byte, pixels int64) ([]byte, error) {
	img, err := decodeDIB(dib, pixels)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	// This is not the encoding that is sent (see engine.PrepareImage).
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("convert the bitmap: %w", err)
	}
	return buf.Bytes(), nil
}

// decodeDIB decodes an uncompressed bitmap: a BITMAPINFOHEADER or one of its
// successors, then any color masks and palette, and then the pixels, which
// start at the offset pixels if that is not 0. It trusts none of the sizes in
// the header, because any program can put anything on the clipboard.
func decodeDIB(dib []byte, pixels int64) (image.Image, error) {
	const minHeader = 40
	if len(dib) < minHeader {
		return nil, errBadBitmap
	}
	u32 := func(at int) uint32 { return binary.LittleEndian.Uint32(dib[at:]) }
	headerSize := int64(u32(0))
	width, height := int64(int32(u32(4))), int64(int32(u32(8)))
	bitCount := int64(binary.LittleEndian.Uint16(dib[14:]))
	compression, colorsUsed := u32(16), int64(u32(32))
	topDown := height < 0
	if topDown {
		height = -height
	}
	if headerSize < minHeader || headerSize > int64(len(dib)) || width <= 0 || height == 0 {
		return nil, errBadBitmap
	}
	if width > engine.MaxImagePixels || height > engine.MaxImagePixels || width*height > engine.MaxImagePixels {
		return nil, fmt.Errorf("the image is %dx%d pixels, over the %d-megapixel limit", width, height, engine.MaxImagePixels/1_000_000)
	}

	at := headerSize
	var masks [4]uint32 // red, green, blue, and alpha
	switch {
	case compression == biRGB && (bitCount == 1 || bitCount == 4 || bitCount == 8):
	case compression == biRGB && bitCount == 16:
		masks = [4]uint32{0x7C00, 0x03E0, 0x001F}
	case compression == biRGB && (bitCount == 24 || bitCount == 32):
		masks = [4]uint32{0xFF0000, 0x00FF00, 0x0000FF}
	case (compression == biBitfields || compression == biAlphaBitfields) && (bitCount == 16 || bitCount == 32):
		// The masks follow the 40 bytes of the original header; the later,
		// larger headers have fields for them there.
		n := 3
		if headerSize >= minHeader+16 || compression == biAlphaBitfields {
			n = 4
		}
		if len(dib) < minHeader+4*n {
			return nil, errBadBitmap
		}
		for i := range n {
			masks[i] = u32(minHeader + 4*i)
		}
		if headerSize == minHeader {
			at += int64(4 * n)
		} else if rest := dib[headerSize:]; pixels == 0 && len(rest) >= 12 && bytes.Equal(rest[:12], dib[minHeader:minHeader+12]) {
			at += 12 // Some programs repeat the masks after a larger header.
		}
	default:
		return nil, fmt.Errorf("the bitmap's format is not supported (%d bits per pixel, compression %d)", bitCount, compression)
	}

	if bitCount <= 8 && colorsUsed == 0 {
		colorsUsed = 1 << bitCount
	}
	if bitCount <= 8 && colorsUsed > 1<<bitCount || at+4*colorsUsed > int64(len(dib)) {
		return nil, errBadBitmap
	}
	palette := dib[at : at+4*colorsUsed]
	if pixels == 0 {
		pixels = at + 4*colorsUsed
	}
	stride := (width*bitCount + 31) / 32 * 4
	if pixels+stride*height > int64(len(dib)) {
		return nil, errBadBitmap
	}

	img := image.NewNRGBA(image.Rect(0, 0, int(width), int(height)))
	var shift, limit [4]uint32
	for i, m := range masks {
		if m != 0 {
			shift[i] = uint32(bits.TrailingZeros32(m))
			limit[i] = m >> shift[i]
		}
	}
	channel := func(v uint32, i int) uint8 {
		if limit[i] == 0 {
			return 0
		}
		return uint8(uint64(v&masks[i]>>shift[i]) * 255 / uint64(limit[i]))
	}
	transparent := true // every alpha value is 0
	for y := range height {
		from := y
		if !topDown {
			from = height - 1 - y
		}
		row := dib[pixels+from*stride:][:stride]
		out := img.Pix[int(y)*img.Stride:][:img.Stride]
		for x := range width {
			px := out[4*x:][:4]
			if bitCount <= 8 {
				// The leftmost pixel is in the highest bits.
				bit := x * bitCount
				entry := 4 * (int64(row[bit/8]) >> (8 - bitCount - bit%8) & (1<<bitCount - 1))
				if entry < int64(len(palette)) {
					px[0], px[1], px[2] = palette[entry+2], palette[entry+1], palette[entry]
				}
				continue
			}
			var v uint32
			for i := range bitCount / 8 {
				v |= uint32(row[x*bitCount/8+i]) << (8 * i)
			}
			px[0], px[1], px[2], px[3] = channel(v, 0), channel(v, 1), channel(v, 2), channel(v, 3)
			transparent = transparent && px[3] == 0
		}
	}
	// Programs that don't use the alpha channel leave it 0, or have no mask
	// for it. They mean an opaque picture.
	if transparent {
		for i := 3; i < len(img.Pix); i += 4 {
			img.Pix[i] = 0xFF
		}
	}
	return img, nil
}
