package engine

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/session"
)

// private marks everything in the test images that must not be sent.
const private = "PRIVATE"

func pngChunk(kind, data string) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	out = append(out, kind...)
	out = append(out, data...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out[4:]))
}

// withPNGMetadata adds a color space and all sorts of private data to a PNG.
func withPNGMetadata(raw []byte) []byte {
	const ihdrEnd = 8 + 12 + 13
	out := bytes.Clone(raw[:ihdrEnd])
	out = append(out, pngChunk("gAMA", "\x00\x00\xb1\x8f")...)
	out = append(out, pngChunk("tEXt", "Comment\x00"+private)...)
	out = append(out, pngChunk("iTXt", "XML:com.adobe.xmp\x00\x00\x00\x00\x00"+private)...)
	out = append(out, pngChunk("eXIf", "II*\x00"+private)...)
	out = append(out, pngChunk("tIME", private)...)
	out = append(out, pngChunk("acTL", "\x00\x00\x00\x02\x00\x00\x00\x00")...)
	out = append(out, pngChunk("prVt", private)...)
	const iend = 12
	out = append(out, raw[ihdrEnd:len(raw)-iend]...)
	out = append(out, pngChunk("fdAT", private)...) // a further frame of an animation
	out = append(out, raw[len(raw)-iend:]...)
	return append(out, private...)
}

func jpegSegment(marker byte, data string) []byte {
	out := []byte{0xFF, marker}
	out = binary.BigEndian.AppendUint16(out, uint16(len(data)+2))
	return append(out, data...)
}

// withJPEGMetadata adds a color profile and all sorts of private data,
// including a second picture, to a JPEG.
func withJPEGMetadata(raw []byte) []byte {
	out := bytes.Clone(raw[:2])
	out = append(out, jpegSegment(0xE0, "JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x01\x03"+private+"!!")...) // a 1x3 thumbnail
	out = append(out, jpegSegment(0xE0, "JFXX\x00\x10"+private)...)
	out = append(out, jpegSegment(0xE1, "Exif\x00\x00II*\x00"+private)...)
	out = append(out, jpegSegment(0xE1, "http://ns.adobe.com/xap/1.0/\x00"+private)...)
	out = append(out, jpegSegment(0xE2, "ICC_PROFILE\x00\x01\x01profile")...)
	out = append(out, jpegSegment(0xE2, "MPF\x00"+private)...)
	out = append(out, jpegSegment(0xED, "Photoshop 3.0\x00"+private)...)
	out = append(out, jpegSegment(0xEE, "Adobe\x00\x64\x00\x00\x00\x00\x01"+private)...)
	out = append(out, jpegSegment(0xFE, private)...)
	out = append(out, 0xFF) // padding before a marker is allowed
	out = append(out, raw[2:]...)
	out = append(out, private...)
	return append(out, raw...)
}

// What is sent holds nothing but the picture and its color space, and the
// picture stays exactly the same.
func TestOnlyThePictureIsSent(t *testing.T) {
	picture := noise(60, 40, false)
	for _, tc := range []struct {
		name string
		raw  []byte
		keep []string
	}{
		{"PNG", withPNGMetadata(encodePNG(t, picture)), []string{"IHDR", "gAMA", "IDAT", "IEND"}},
		{"JPEG", withJPEGMetadata(encodeJPEG(t, picture)), []string{"JFIF", "ICC_PROFILE\x00\x01\x01profile", "Adobe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if n := bytes.Count(tc.raw, []byte(private)); n < 7 {
				t.Fatalf("the test image holds only %d private parts", n)
			}
			want, _, err := DecodeImage(tc.raw, MaxImagePixels)
			if err != nil {
				t.Fatal(err)
			}
			got, err := prepareImage(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if got.Changed {
				t.Error("the image was encoded again although only metadata had to go")
			}
			if !decodesTo(got.Data, want) {
				t.Error("the picture changed")
			}
			for _, gone := range []string{private, "Exif", "acTL"} {
				if bytes.Contains(got.Data, []byte(gone)) {
					t.Errorf("%q is still in what would be sent", gone)
				}
			}
			for _, kept := range tc.keep {
				if !bytes.Contains(got.Data, []byte(kept)) {
					t.Errorf("%q is missing", kept)
				}
			}
			if tc.name == "JPEG" && bytes.Count(got.Data, []byte(jpegSignature)) != 1 {
				t.Error("the second picture is still there")
			}
		})
	}
}

// Images that are encoded again lose their metadata too.
func TestShrunkImagesHaveNoMetadata(t *testing.T) {
	wide := image.NewNRGBA(image.Rect(0, 0, 4000, 200))
	for name, raw := range map[string][]byte{
		"PNG":  withPNGMetadata(encodePNG(t, wide)),
		"JPEG": withJPEGMetadata(encodeJPEG(t, wide)),
	} {
		got, err := prepareImage(raw)
		if err != nil || !got.Changed || got.Width != 3000 {
			t.Fatalf("%s: got %dx%d, changed %v, %v", name, got.Width, got.Height, got.Changed, err)
		}
		if bytes.Contains(got.Data, []byte(private)) {
			t.Errorf("%s: private data is still there", name)
		}
	}
}

// A file whose parts cannot be told apart yields nothing rather than a guess.
func TestStripMetadataGivesUpOnOddFiles(t *testing.T) {
	photo, shot := encodeJPEG(t, noise(16, 16, false)), encodePNG(t, noise(16, 16, false))
	for name, tc := range map[string]struct{ mime, raw string }{
		"JPEG without an end":           {session.MIMEJPEG, string(photo[:len(photo)-2])},
		"JPEG with a stray byte":        {session.MIMEJPEG, string(photo[:2]) + "x" + string(photo[2:])},
		"JPEG with a segment too big":   {session.MIMEJPEG, "\xff\xd8\xff\xe1\xff\xffabc"},
		"JPEG with a segment too small": {session.MIMEJPEG, "\xff\xd8\xff\xe1\x00\x01abc"},
		"JPEG cut inside a marker":      {session.MIMEJPEG, "\xff\xd8\xff\xe1\x00"},
		"PNG without an end":            {session.MIMEPNG, string(shot[:len(shot)-12])},
		"PNG with a chunk too big":      {session.MIMEPNG, pngSignature + "\xff\xff\xff\xffIHDR" + strings.Repeat("x", 20)},
		"not the type":                  {session.MIMEPNG, string(photo)},
	} {
		if out := stripMetadata(tc.mime, []byte(tc.raw)); out != nil {
			t.Errorf("%s: got %d bytes, want nothing", name, len(out))
		}
	}
}
