package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodeJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func noise(w, h int, alpha bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i+8 <= len(img.Pix); i += 8 {
		binary.LittleEndian.PutUint64(img.Pix[i:], rng.Uint64())
	}
	if !alpha {
		for i := 3; i < len(img.Pix); i += 4 {
			img.Pix[i] = 255
		}
	}
	return img
}

func checkPrepared(t *testing.T, got PreparedImage) image.Image {
	t.Helper()
	img, format, err := image.Decode(bytes.NewReader(got.Data))
	if err != nil {
		t.Fatal(err)
	}
	if size := img.Bounds().Size(); size.X != got.Width || size.Y != got.Height || "image/"+format != got.MIMEType {
		t.Fatalf("reported %dx%d %s, got %v %s", got.Width, got.Height, got.MIMEType, size, format)
	}
	if max(got.Width, got.Height) > maxImageSide || len(got.Data) > maxImageBytes {
		t.Fatalf("over the limits: %dx%d, %d bytes", got.Width, got.Height, len(got.Data))
	}
	return img
}

func TestPrepareImageKeepsSmallImages(t *testing.T) {
	raw := encodePNG(t, noise(200, 100, true))
	got, err := prepareImage(raw)
	if err != nil || got.Changed || !bytes.Equal(got.Data, raw) || got.MIMEType != "image/png" || got.Width != 200 || got.Height != 100 {
		t.Fatalf("a small image must be sent as it is, got %+v, %v", got, err)
	}
}

func TestPrepareImageFitsLargeImages(t *testing.T) {
	flat := image.NewNRGBA(image.Rect(0, 0, 6000, 1500))
	for i := range flat.Pix {
		flat.Pix[i] = 255
	}
	paletted := image.NewPaletted(image.Rect(0, 0, 4000, 300), color.Palette{color.White, color.Black})
	for _, tc := range []struct {
		name     string
		raw      []byte
		wantMIME string // "" for either
		wantW    int
	}{
		{"wide screenshot", encodePNG(t, flat), "", 3000},
		{"detailed and opaque", encodePNG(t, noise(2400, 1600, false)), "image/jpeg", 0},
		{"detailed with transparency", encodePNG(t, noise(2400, 1600, true)), "image/png", 0},
		{"wide with a palette", encodePNG(t, paletted), "", 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := prepareImage(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			img := checkPrepared(t, got)
			if !got.Changed || (tc.wantMIME != "" && got.MIMEType != tc.wantMIME) || (tc.wantW > 0 && got.Width != tc.wantW) {
				t.Fatalf("got %dx%d %s, changed %v", got.Width, got.Height, got.MIMEType, got.Changed)
			}
			if tc.wantMIME == "image/png" && isOpaque(img) {
				t.Fatal("transparency was lost")
			}
		})
	}
}

func TestPrepareImageRejectsWhatCannotFit(t *testing.T) {
	// A PNG header that claims 20000x20000 pixels is refused before decoding.
	bomb := encodePNG(t, image.NewGray(image.Rect(0, 0, 1, 1)))
	binary.BigEndian.PutUint32(bomb[16:], 20_000)
	binary.BigEndian.PutUint32(bomb[20:], 20_000)
	binary.BigEndian.PutUint32(bomb[29:], crc32.ChecksumIEEE(bomb[12:29]))
	if _, err := prepareImage(bomb); err == nil || !strings.Contains(err.Error(), "64-megapixel limit") {
		t.Fatalf("got %v", err)
	}
	small := encodePNG(t, noise(20, 20, false))
	photo := encodeJPEG(t, noise(40, 40, false))
	for name, raw := range map[string][]byte{
		"PNG header only":  small[:40],
		"cut-off PNG":      small[:len(small)-20],
		"cut-off JPEG":     photo[:len(photo)/2],
		"PNG bit flip":     append(append(bytes.Clone(small[:60]), small[60]^1), small[61:]...),
		"JPEG header only": []byte("\xff\xd8\xff\xe0\x00\x10JFIF"),
	} {
		if _, err := prepareImage(raw); err == nil || !strings.Contains(err.Error(), "damaged") {
			t.Errorf("%s: got %v, want it refused as damaged", name, err)
		}
	}
	for name, raw := range map[string]string{
		"empty": "", "text": "text", "SVG": "<svg/>", "PDF": "%PDF-1.7", "GIF": "GIF89a\x01\x00\x01\x00", "WebP": "RIFF\x1a\x00\x00\x00WEBPVP8L", "BMP": "BM",
	} {
		if _, err := prepareImage([]byte(raw)); !errors.Is(err, ErrNotImage) {
			t.Errorf("%s: got %v, want ErrNotImage", name, err)
		}
	}
}

// Photos are turned upright, because the orientation tag would be lost, or
// ignored by the model.
func TestPrepareImageAppliesEXIFOrientation(t *testing.T) {
	// Upright, the image has a red corner at the top left and a blue one at
	// the top right. Each case stores it the way a camera held differently does.
	const w, h = 64, 32
	upright := func(x, y int) color.RGBA {
		switch {
		case y >= h/2:
			return color.RGBA{G: 200, A: 255}
		case x < w/2:
			return color.RGBA{R: 255, A: 255}
		default:
			return color.RGBA{B: 255, A: 255}
		}
	}
	// stored returns the size stored for an orientation, and the upright
	// position shown by its pixel (x, y).
	stored := map[int]func(x, y int) (int, int){
		1: func(x, y int) (int, int) { return x, y },
		2: func(x, y int) (int, int) { return w - 1 - x, y },
		3: func(x, y int) (int, int) { return w - 1 - x, h - 1 - y },
		4: func(x, y int) (int, int) { return x, h - 1 - y },
		5: func(x, y int) (int, int) { return y, x },
		6: func(x, y int) (int, int) { return w - 1 - y, x },
		7: func(x, y int) (int, int) { return w - 1 - y, h - 1 - x },
		8: func(x, y int) (int, int) { return y, h - 1 - x },
	}
	for o, at := range stored {
		size := image.Rect(0, 0, w, h)
		if o >= 5 {
			size = image.Rect(0, 0, h, w)
		}
		img := image.NewRGBA(size)
		for y := range size.Dy() {
			for x := range size.Dx() {
				img.SetRGBA(x, y, upright(at(x, y)))
			}
		}
		for _, order := range []binary.AppendByteOrder{binary.LittleEndian, binary.BigEndian} {
			got, err := prepareImage(jpegWithOrientation(t, img, order, uint16(o)))
			if err != nil {
				t.Fatal(err)
			}
			out := checkPrepared(t, got)
			if got.Width != w || got.Height != h {
				t.Fatalf("orientation %d: got %dx%d", o, got.Width, got.Height)
			}
			for _, p := range []image.Point{{X: 8, Y: 8}, {X: 56, Y: 8}, {X: 8, Y: 26}, {X: 56, Y: 26}} {
				r, g, b, _ := out.At(p.X, p.Y).RGBA()
				want := upright(p.X, p.Y)
				if near := func(a uint32, b uint8) bool { return max(int(a>>8)-int(b), int(b)-int(a>>8)) < 40 }; !near(r, want.R) || !near(g, want.G) || !near(b, want.B) {
					t.Errorf("orientation %d at %v: got %d,%d,%d, want %v", o, p, r>>8, g>>8, b>>8, want)
				}
			}
		}
	}
}

func jpegWithOrientation(t *testing.T, img image.Image, order binary.AppendByteOrder, orientation uint16) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	exif := []byte("Exif\x00\x00")
	if order == binary.AppendByteOrder(binary.LittleEndian) {
		exif = append(exif, "II"...)
	} else {
		exif = append(exif, "MM"...)
	}
	exif = order.AppendUint16(exif, 42)
	exif = order.AppendUint32(exif, 8)
	exif = order.AppendUint16(exif, 2) // two entries: an unrelated one first
	for _, e := range [][2]uint16{{0x0100, 7}, {0x0112, orientation}} {
		exif = order.AppendUint16(exif, e[0])
		exif = order.AppendUint16(exif, 3)
		exif = order.AppendUint32(exif, 1)
		exif = order.AppendUint16(exif, e[1])
		exif = append(exif, 0, 0)
	}
	out := append([]byte{}, buf.Bytes()[:2]...)
	out = append(out, 0xFF, 0xE1)
	out = binary.BigEndian.AppendUint16(out, uint16(len(exif)+2))
	out = append(out, exif...)
	return append(out, buf.Bytes()[2:]...)
}

func TestShrinkImageAveragesPixels(t *testing.T) {
	// A horizontal and vertical gradient keeps its average color, whatever the ratio.
	src := image.NewRGBA(image.Rect(10, 20, 10+250, 20+130)) // not at the origin
	for y := range 130 {
		for x := range 250 {
			src.SetRGBA(10+x, 20+y, color.RGBA{R: uint8(x), G: uint8(y), B: 77, A: 255})
		}
	}
	for _, size := range []image.Point{{X: 125, Y: 65}, {X: 249, Y: 129}, {X: 97, Y: 41}, {X: 1, Y: 1}} {
		got := shrinkImage(src, size.X, size.Y)
		if got.Bounds().Size() != size {
			t.Fatalf("size %v, want %v", got.Bounds().Size(), size)
		}
		for _, p := range []image.Point{{}, {X: size.X / 2, Y: size.Y / 2}, {X: size.X - 1, Y: size.Y - 1}} {
			c := got.At(p.X, p.Y).(color.RGBA)
			wantR := (float64(p.X)+0.5)*250/float64(size.X) - 0.5
			wantG := (float64(p.Y)+0.5)*130/float64(size.Y) - 0.5
			if dr, dg := float64(c.R)-wantR, float64(c.G)-wantG; dr > 1 || dr < -1 || dg > 1 || dg < -1 || c.B != 77 || c.A != 255 {
				t.Errorf("%v at %v: got %v, want about %.1f, %.1f, 77, 255", size, p, c, wantR, wantG)
			}
		}
	}
}

func FuzzPrepareImage(f *testing.F) {
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8)), nil)
	f.Add(buf.Bytes())
	f.Add(withJPEGMetadata(buf.Bytes()))
	buf.Reset()
	_ = png.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8)))
	f.Add(withPNGMetadata(buf.Bytes()))
	f.Add([]byte("\xff\xd8\xff\xe1\x00\x20Exif\x00\x00II*\x00\x08\x00\x00\x00\xff\xff\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if o := exifOrientation(raw); o < 1 || o > 8 {
			t.Fatalf("orientation %d", o)
		}
		want, _, err := DecodeImage(raw, 1_000_000)
		if err != nil {
			return
		}
		got, err := prepareImage(raw)
		if err != nil {
			t.Fatalf("an image that decodes was refused: %v", err)
		}
		if !got.Changed && !decodesTo(got.Data, want) {
			t.Fatal("the picture changed")
		}
		if again := stripMetadata(got.MIMEType, got.Data); !bytes.Equal(again, got.Data) {
			t.Fatal("metadata was left in")
		}
	})
}

// textOnlyProvider is a scriptedProvider whose model does not accept images.
type textOnlyProvider struct {
	scriptedProvider
	lookups int
}

func (p *textOnlyProvider) AcceptsImages(context.Context, string) (bool, error) {
	p.lookups++
	return false, nil
}

func TestImagesAreRefusedForATextOnlyModel(t *testing.T) {
	p := &textOnlyProvider{}
	eng, _, workDir := newScriptedEngine(t, &p.scriptedProvider)
	eng.cfg.Client = p
	path := filepath.Join(workDir, "shot.png")
	raw := encodePNG(t, noise(20, 20, false))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.PrepareImage(raw); err == nil || !strings.Contains(err.Error(), "does not accept images") {
		t.Fatalf("PrepareImage: got %v", err)
	}
	call := pendingCall{item: session.Item{Kind: session.KindToolCall, CallID: "c1", ToolName: "view_attachment", Arguments: `{"path":"shot.png"}`}}
	res, _ := eng.runReviewedViewAttachment(context.Background(), 1, call)
	if !res.IsError || !strings.Contains(res.OutputText, "does not accept images") || p.reviewCalls != 0 {
		t.Fatalf("view_attachment: got %+v after %d reviews", res, p.reviewCalls)
	}
	if p.lookups != 1 {
		t.Fatalf("looked the model up %d times", p.lookups)
	}
}

func TestViewAttachmentShrinksLargeImages(t *testing.T) {
	eng, _, workDir := newScriptedEngine(t, &scriptedProvider{})
	raw := encodePNG(t, image.NewGray(image.Rect(0, 0, 4500, 900)))
	if err := os.WriteFile(filepath.Join(workDir, "wide.png"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	call := pendingCall{item: session.Item{Kind: session.KindToolCall, CallID: "c1", ToolName: "view_attachment", Arguments: `{"path":"wide.png"}`}}
	res, _ := eng.runReviewedViewAttachment(context.Background(), 1, call)
	if res.IsError || len(res.Attachments) != 1 || !strings.Contains(res.OutputText, "4500x900 pixels") || !strings.Contains(res.OutputText, "at 3000x600 pixels") {
		t.Fatalf("got %+v", res.OutputText)
	}
	sent, err := base64.StdEncoding.DecodeString(res.Attachments[0].DataBase64)
	if err != nil {
		t.Fatal(err)
	}
	if img, mime, err := DecodeImage(sent, MaxImagePixels); err != nil || img.Bounds().Size() != image.Pt(3000, 600) || mime != res.Attachments[0].MIMEType {
		t.Fatalf("sent %s, %v", mime, err)
	}
}

// When the provider rejects a request that holds an image, the error says how
// to recover, since every later request would fail alike.
func TestRejectedImageSuggestsCompact(t *testing.T) {
	rejected := &provider.APIError{StatusCode: 400, Message: "Could not process image"}
	for _, withImage := range []bool{true, false} {
		eng, _, _ := newScriptedEngine(t, &scriptedProvider{steps: []scriptedStep{{err: rejected}}})
		events := eng.Subscribe()
		var parts []session.ContentPart
		if withImage {
			parts = append(parts, session.ContentPart{Kind: session.PartImage, MIMEType: "image/png", DataBase64: "AAAA"})
		}
		if err := eng.SubmitUserInput("look", parts); err != nil {
			t.Fatal(err)
		}
		for ev := range events {
			if ev.Kind != EventError {
				continue
			}
			if got := strings.Contains(ev.Err.Error(), "press Compact"); got != withImage || !errors.Is(ev.Err, rejected) {
				t.Fatalf("withImage=%v: got %v", withImage, ev.Err)
			}
			break
		}
	}
}
