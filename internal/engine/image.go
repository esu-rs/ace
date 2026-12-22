package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"reflect"
	"time"

	"github.com/esu-rs/ace/internal/session"
)

const (
	// maxImageSide is the longest side of an image sent to the model, in
	// pixels. Claude rejects anything longer in a request with more than 20
	// images, and scales images down further by itself.
	maxImageSide = 3000
	// maxImageBytes is the largest image sent: 5 MB once encoded as base64,
	// the lowest limit among Claude's providers.
	maxImageBytes = 3_750_000
	// keepImageBytes is the size up to which an image that fits the limits is
	// sent as it is. Larger ones are compressed if that saves much, because
	// every later request sends them again.
	keepImageBytes = 512_000
	// maxImagePixels bounds what is decoded, which takes up to 8 bytes of
	// memory per pixel.
	maxImagePixels = 64_000_000
	jpegQuality    = 90

	imageSupportTimeout = 5 * time.Second
)

// imageSupporter is implemented by provider clients that can tell whether a
// model accepts images.
type imageSupporter interface {
	AcceptsImages(ctx context.Context, model string) (bool, error)
}

// ErrNotImage reports a file that is neither a PNG nor a JPEG image.
var ErrNotImage = errors.New("not a PNG or JPEG image")

// PreparedImage is an image ready to send to the model.
type PreparedImage struct {
	Data          []byte
	MIMEType      string
	Width, Height int
	// Changed reports that the model sees a different picture than the file
	// holds, because it was scaled down, turned upright, or compressed.
	// Removing metadata does not count.
	Changed bool

	// What the file itself holds.
	FileMIMEType          string
	FileWidth, FileHeight int
}

// Part returns the message part that sends the image; name labels it.
func (img PreparedImage) Part(name string) session.ContentPart {
	return session.ContentPart{
		Kind:       session.PartImage,
		MIMEType:   img.MIMEType,
		DataBase64: base64.StdEncoding.EncodeToString(img.Data),
		Filename:   name,
	}
}

// PrepareImage checks the file content raw, and returns it as it should be sent
// to the main model: at most maxImageSide pixels long, at most maxImageBytes
// large, upright, and without metadata. Every image that ace sends, whether
// attached by the user or viewed by the agent, goes through it. It fails if the
// model does not accept images, or if raw is not a PNG or JPEG image that can
// be decoded in full. It can take a few seconds.
func (e *Engine) PrepareImage(raw []byte) (PreparedImage, error) {
	if !e.acceptsImages() {
		return PreparedImage{}, fmt.Errorf("the main model (%s) does not accept images", e.cfg.MainModel)
	}
	return prepareImage(raw)
}

// lookUpImageSupport reports whether the main model accepts images. It assumes
// so when it cannot tell; the provider then decides.
func (e *Engine) lookUpImageSupport() bool {
	client, ok := e.cfg.Client.(imageSupporter)
	if !ok {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), imageSupportTimeout)
	defer cancel()
	accepts, err := client.AcceptsImages(ctx, e.cfg.MainModel)
	return accepts || err != nil
}

func prepareImage(raw []byte) (PreparedImage, error) {
	src, mime, err := DecodeImage(raw, maxImagePixels)
	if err != nil {
		return PreparedImage{}, err
	}
	width, height := src.Bounds().Dx(), src.Bounds().Dy()
	out := PreparedImage{FileMIMEType: mime, FileWidth: width, FileHeight: height}
	orientation := 1
	if mime == session.MIMEJPEG {
		orientation = exifOrientation(raw)
	}

	// The file's own encoding can be sent if it needs no other change than
	// losing its metadata.
	var own []byte
	if max(width, height) <= maxImageSide && orientation == 1 {
		if own = stripMetadata(mime, raw); len(own) > maxImageBytes || !decodesTo(own, src) {
			own = nil
		}
	}
	if own != nil && len(own) <= keepImageBytes {
		out.Data, out.MIMEType, out.Width, out.Height = own, mime, width, height
		return out, nil
	}

	for side := maxImageSide; ; side = side * 3 / 4 {
		img := src
		if w, h := fitWithin(width, height, side); w != width || h != height {
			img = shrinkImage(src, w, h)
		}
		img = uprightImage(img, orientation)
		best, bestMIME, changed := own, mime, false
		if best == nil && (!isOpaque(img) || mime != session.MIMEJPEG) {
			var buf bytes.Buffer
			if err := png.Encode(&buf, img); err != nil {
				return PreparedImage{}, fmt.Errorf("encode the image: %w", err)
			}
			best, bestMIME, changed = buf.Bytes(), session.MIMEPNG, true
		}
		if isOpaque(img) {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: jpegQuality}); err != nil {
				return PreparedImage{}, fmt.Errorf("encode the image: %w", err)
			}
			// Lose detail only for a clear saving, or to fit at all.
			if best == nil || len(best) > maxImageBytes || buf.Len() < len(best)/4*3 {
				best, bestMIME, changed = buf.Bytes(), session.MIMEJPEG, true
			}
		}
		if len(best) <= maxImageBytes {
			out.Data, out.MIMEType, out.Changed = best, bestMIME, changed
			out.Width, out.Height = img.Bounds().Dx(), img.Bounds().Dy()
			return out, nil
		}
	}
}

// DecodeImage decodes raw in full if it is a PNG or JPEG image of at most
// maxPixels pixels, and returns its MIME type. The content decides, never a
// file name. No other format is supported, whatever decoders are linked in.
func DecodeImage(raw []byte, maxPixels int64) (img image.Image, mime string, err error) {
	// A panic in a decoder, on malformed input, becomes an error.
	defer func() {
		if r := recover(); r != nil {
			img, mime, err = nil, "", fmt.Errorf("the image is damaged: %v", r)
		}
	}()
	var (
		decode       func(io.Reader) (image.Image, error)
		decodeConfig func(io.Reader) (image.Config, error)
	)
	switch {
	case bytes.HasPrefix(raw, []byte(pngSignature)):
		mime, decode, decodeConfig = session.MIMEPNG, png.Decode, png.DecodeConfig
	case bytes.HasPrefix(raw, []byte(jpegSignature)):
		mime, decode, decodeConfig = session.MIMEJPEG, jpeg.Decode, jpeg.DecodeConfig
	default:
		return nil, "", ErrNotImage
	}
	cfg, err := decodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, "", fmt.Errorf("the image is damaged: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, "", errors.New("the image is empty")
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return nil, "", fmt.Errorf("the image is %dx%d pixels, over the %d-megapixel limit", cfg.Width, cfg.Height, maxPixels/1_000_000)
	}
	if img, err = decode(bytes.NewReader(raw)); err != nil {
		return nil, "", fmt.Errorf("the image is damaged: %w", err)
	}
	return img, mime, nil
}

// decodesTo reports whether raw decodes to exactly the picture want.
func decodesTo(raw []byte, want image.Image) bool {
	got, _, err := DecodeImage(raw, maxImagePixels)
	return err == nil && reflect.DeepEqual(got, want)
}

func isOpaque(img image.Image) bool {
	o, ok := img.(interface{ Opaque() bool })
	return ok && o.Opaque()
}

// fitWithin returns w×h scaled down so that neither side exceeds side.
func fitWithin(w, h, side int) (int, int) {
	longest := max(w, h)
	if longest <= side {
		return w, h
	}
	scale := func(v int) int { return max(1, (v*side+longest/2)/longest) }
	return scale(w), scale(h)
}

// shrinkImage scales src down to w×h by averaging the pixels that each new
// pixel covers. It converts one row of src at a time, because a large photo
// already takes hundreds of megabytes once decoded.
func shrinkImage(src image.Image, w, h int) image.Image {
	b := src.Bounds()
	row := image.NewRGBA(image.Rect(0, 0, b.Dx(), 1))
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	line := make([]float32, w*4) // the current source row, scaled to w
	sum := make([]float32, w*4)  // the destination row being added up
	scale := float64(b.Dy()) / float64(h)
	dy := 0
	flush := func() {
		out := dst.Pix[dy*dst.Stride:]
		for i, v := range sum {
			out[i] = uint8(min(v/float32(scale)+0.5, 255))
		}
		clear(sum)
		dy++
	}
	for y := range b.Dy() {
		draw.Draw(row, row.Rect, src, image.Pt(b.Min.X, b.Min.Y+y), draw.Src)
		shrinkRow(line, row.Pix)
		// Source row y covers y to y+1, which one or two new rows share.
		for top, bottom := float64(y), float64(y+1); dy < h && top < bottom; {
			end := float64(dy+1) * scale
			weight := float32(min(bottom, end) - top)
			for i, v := range line {
				sum[i] += v * weight
			}
			if end > bottom {
				break
			}
			flush()
			top = end
		}
	}
	if dy < h {
		flush() // Rounding left the last row a hair short of its end.
	}
	return dst
}

// shrinkRow scales one row of RGBA pixels down to the width of dst by averaging.
func shrinkRow(dst []float32, src []uint8) {
	clear(dst)
	w := len(dst) / 4
	scale := float64(len(src)/4) / float64(w)
	x := 0
	for i := 0; i < len(src); i += 4 {
		for left, right := float64(i/4), float64(i/4+1); x < w && left < right; {
			end := float64(x+1) * scale
			weight := float32((min(right, end) - left) / scale)
			for c := range 4 {
				dst[x*4+c] += float32(src[i+c]) * weight
			}
			if end > right {
				break
			}
			left = end
			x++
		}
	}
}

// uprightImage applies an EXIF orientation (1 to 8) to img.
func uprightImage(img image.Image, orientation int) image.Image {
	if orientation == 1 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	src := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(src, src.Rect, img, b.Min, draw.Src)
	size := image.Rect(0, 0, w, h)
	if orientation >= 5 {
		size = image.Rect(0, 0, h, w)
	}
	dst := image.NewRGBA(size)
	for y := range h {
		for x := range w {
			dx, dy := x, y
			switch orientation {
			case 2:
				dx = w - 1 - x
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dy = h - 1 - y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			}
			copy(dst.Pix[dst.PixOffset(dx, dy):][:4], src.Pix[src.PixOffset(x, y):][:4])
		}
	}
	return dst
}

// exifOrientation returns the orientation (1 to 8) that the EXIF data of a
// JPEG file gives, or 1 without one.
func exifOrientation(raw []byte) int {
	for i := 2; i+4 <= len(raw) && raw[i] == 0xFF; {
		marker := raw[i+1]
		size := int(binary.BigEndian.Uint16(raw[i+2:]))
		if marker == 0xDA || size < 2 || i+2+size > len(raw) {
			break // The image data starts, or the file is malformed.
		}
		if exif, ok := bytes.CutPrefix(raw[i+4:i+2+size], []byte("Exif\x00\x00")); marker == 0xE1 && ok {
			return tiffOrientation(exif)
		}
		i += 2 + size
	}
	return 1
}

// tiffOrientation returns the orientation tag of EXIF data, or 1 without one.
func tiffOrientation(tiff []byte) int {
	const tag, short, entrySize = 0x0112, 3, 12
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	dir := int64(order.Uint32(tiff[4:]))
	if dir+2 > int64(len(tiff)) {
		return 1
	}
	entries := tiff[dir+2:]
	for range order.Uint16(tiff[dir:]) {
		if len(entries) < entrySize {
			break
		}
		if order.Uint16(entries) == tag && order.Uint16(entries[2:]) == short {
			if v := int(order.Uint16(entries[8:])); v >= 1 && v <= 8 {
				return v
			}
			break
		}
		entries = entries[entrySize:]
	}
	return 1
}
