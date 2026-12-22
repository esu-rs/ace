package engine

import (
	"bytes"
	"encoding/binary"

	"github.com/esu-rs/ace/internal/session"
)

const (
	pngSignature  = "\x89PNG\r\n\x1a\n"
	jpegSignature = "\xff\xd8\xff"
)

// stripMetadata returns the PNG or JPEG file raw with only the parts that are
// needed to draw it, without touching the compressed picture. Everything else
// goes, known or not: location and camera data, comments, thumbnails, further
// frames or pictures, and whatever follows the end of the image. It returns nil
// if raw is not structured as expected.
func stripMetadata(mime string, raw []byte) []byte {
	if mime == session.MIMEPNG {
		return stripPNG(raw)
	}
	return stripJPEG(raw)
}

// stripPNG keeps the chunks that hold the picture and its color space.
func stripPNG(raw []byte) []byte {
	const overhead = 12 // length, type, and checksum
	rest, ok := bytes.CutPrefix(raw, []byte(pngSignature))
	if !ok {
		return nil
	}
	out := append(make([]byte, 0, len(raw)), pngSignature...)
	for len(rest) >= overhead {
		size := int64(binary.BigEndian.Uint32(rest)) + overhead
		if size > int64(len(rest)) {
			return nil
		}
		chunk := rest[:size]
		rest = rest[size:]
		switch string(chunk[4:8]) {
		case "IHDR", "PLTE", "IDAT", "tRNS", "gAMA", "cHRM", "sRGB", "iCCP", "cICP":
			out = append(out, chunk...)
		case "IEND":
			return append(out, chunk...)
		}
	}
	return nil // There is no IEND chunk.
}

// JPEG markers.
const (
	jpegSOF0  = 0xC0 // start of frame: baseline
	jpegSOF2  = 0xC2 // start of frame: progressive
	jpegDHT   = 0xC4 // Huffman tables
	jpegRST0  = 0xD0 // restart, inside a scan
	jpegRST7  = 0xD7
	jpegEOI   = 0xD9 // end of image
	jpegSOS   = 0xDA // start of scan, which the compressed picture follows
	jpegDQT   = 0xDB // quantization tables
	jpegDRI   = 0xDD // restart interval
	jpegAPP0  = 0xE0
	jpegAPP2  = 0xE2
	jpegAPP14 = 0xEE
)

// stripJPEG keeps the segments that hold the picture and its color space.
func stripJPEG(raw []byte) []byte {
	if !bytes.HasPrefix(raw, []byte(jpegSignature)) {
		return nil
	}
	out := append(make([]byte, 0, len(raw)), raw[:2]...)
	for i := 2; i+2 <= len(raw); {
		if raw[i] != 0xFF {
			return nil
		}
		marker := raw[i+1]
		if marker == 0xFF { // padding
			i++
			continue
		}
		if marker == jpegEOI {
			return append(out, 0xFF, jpegEOI)
		}
		if i+4 > len(raw) {
			return nil
		}
		size := int(binary.BigEndian.Uint16(raw[i+2:]))
		end := i + 2 + size
		if size < 2 || end > len(raw) {
			return nil
		}
		data := keptJPEGSegment(marker, raw[i+4:end])
		if data != nil {
			out = append(out, 0xFF, marker)
			out = binary.BigEndian.AppendUint16(out, uint16(len(data)+2))
			out = append(out, data...)
		}
		i = end
		if marker == jpegSOS {
			end = jpegScanEnd(raw, i)
			out = append(out, raw[i:end]...)
			i = end
		}
	}
	return nil // There is no end marker.
}

// keptJPEGSegment returns what to keep of a segment's data, or nil to drop the
// segment.
func keptJPEGSegment(marker byte, data []byte) []byte {
	const (
		jfifSize  = 14 // up to the size of the thumbnail, which comes last
		adobeSize = 12
	)
	switch marker {
	case jpegDHT, jpegSOS, jpegDQT, jpegDRI:
		return data
	case jpegAPP0:
		if bytes.HasPrefix(data, []byte("JFIF\x00")) && len(data) >= jfifSize {
			jfif := bytes.Clone(data[:jfifSize])
			jfif[12], jfif[13] = 0, 0 // no thumbnail
			return jfif
		}
	case jpegAPP2:
		if bytes.HasPrefix(data, []byte("ICC_PROFILE\x00")) {
			return data
		}
	case jpegAPP14: // It tells how the colors are stored.
		if bytes.HasPrefix(data, []byte("Adobe")) && len(data) >= adobeSize {
			return data[:adobeSize]
		}
	default:
		if marker >= jpegSOF0 && marker <= jpegSOF2 {
			return data
		}
	}
	return nil
}

// jpegScanEnd returns where the compressed data that starts at i ends: at the
// next marker, other than a restart, or at the end of raw.
func jpegScanEnd(raw []byte, i int) int {
	for ; i+1 < len(raw); i++ {
		if next := raw[i+1]; raw[i] == 0xFF && next != 0 && next != 0xFF && (next < jpegRST0 || next > jpegRST7) {
			return i
		}
	}
	return len(raw)
}
