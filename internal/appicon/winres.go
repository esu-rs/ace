package appicon

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
)

// WindowsArches lists the Windows architectures ace builds for. Each needs its
// own resource object, because a COFF object names the machine it targets.
// Callers must not modify it.
var WindowsArches = []string{"386", "amd64", "arm64"}

// WindowsIconSizes lists the sizes, in pixels, of the images in ace's Windows
// icon: the small and large icon sizes at common display scales, and 256 for
// Explorer's large icon views. Windows picks the image closest to the size it
// needs. Callers must not modify it.
var WindowsIconSizes = []int{16, 20, 24, 32, 40, 48, 64, 256}

// Resource types, the resource language, and the ID of ace's icon group.
// Explorer shows the first icon group in an executable, and Gio loads the
// group with ID 1 as the icon of its windows.
const (
	rtIcon      = 3
	rtGroupIcon = 14
	langNeutral = 0
	iconGroupID = 1
)

// WindowsResourceFile returns the name of the resource object for goarch.
// The .syso extension makes the Go toolchain link the object into the binary
// of the package whose directory holds it, and the _windows_<goarch> suffix
// limits that to builds for that target.
func WindowsResourceFile(goarch string) string {
	return "rsrc_windows_" + goarch + ".syso"
}

// WindowsResourceObject returns a COFF object for goarch whose .rsrc section
// holds ace's icon: one RT_ICON resource per entry of WindowsIconSizes, with
// IDs from 1 in that order, and the RT_GROUP_ICON resource iconGroupID that
// lists them. The object holds no timestamps, so with a given Go release the
// output depends only on the artwork and goarch. Another release may compress
// the 256-pixel PNG differently.
func WindowsResourceObject(goarch string) ([]byte, error) {
	machine, relocType, err := coffTarget(goarch)
	if err != nil {
		return nil, err
	}
	images := make([][]byte, len(WindowsIconSizes))
	resources := make([]resource, 0, len(WindowsIconSizes)+1)
	for i, size := range WindowsIconSizes {
		img, err := Render(size)
		if err != nil {
			return nil, err
		}
		if images[i], err = iconImage(img); err != nil {
			return nil, err
		}
		resources = append(resources, resource{typ: rtIcon, id: uint32(i + 1), data: images[i]})
	}
	group, err := groupIconDir(WindowsIconSizes, images)
	if err != nil {
		return nil, err
	}
	resources = append(resources, resource{typ: rtGroupIcon, id: iconGroupID, data: group})
	sect, relocs := resourceSection(resources)
	return coffObject(machine, relocType, sect, relocs), nil
}

// coffTarget returns the COFF machine type for goarch and the relocation type
// that stores an address as an offset from the image base, which is how a
// resource data entry points at its data.
func coffTarget(goarch string) (machine, relocType uint16, err error) {
	switch goarch {
	case "386":
		// IMAGE_FILE_MACHINE_I386 and IMAGE_REL_I386_DIR32NB.
		return 0x014c, 0x0007, nil
	case "amd64":
		// IMAGE_FILE_MACHINE_AMD64 and IMAGE_REL_AMD64_ADDR32NB.
		return 0x8664, 0x0003, nil
	case "arm64":
		// IMAGE_FILE_MACHINE_ARM64 and IMAGE_REL_ARM64_ADDR32NB.
		return 0xaa64, 0x0002, nil
	}
	return 0, 0, fmt.Errorf("no Windows resource object is defined for GOARCH %q", goarch)
}

// iconImage encodes img as one image of an icon resource. The 256-pixel image
// is a PNG, which keeps it small and which Windows reads since Vista; smaller
// images are 32-bit DIBs, which every reader of icon resources understands.
func iconImage(img *image.NRGBA) ([]byte, error) {
	if img.Rect.Dx() < 256 {
		return iconDIB(img), nil
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("encode the %d-pixel icon image: %w", img.Rect.Dx(), err)
	}
	return buf.Bytes(), nil
}

// iconDIB encodes img as a 32-bit icon DIB: a BITMAPINFOHEADER whose height
// covers both bitmaps, the non-premultiplied BGRA pixels bottom-up, and the
// 1-bit AND mask, set where a pixel is fully transparent, that readers without
// alpha support use instead of the alpha channel.
func iconDIB(img *image.NRGBA) []byte {
	le := binary.LittleEndian
	w, h := img.Rect.Dx(), img.Rect.Dy()
	maskStride := (w + 31) / 32 * 4
	pixelBytes := 4 * w * h
	out := make([]byte, 40+pixelBytes+maskStride*h)
	le.PutUint32(out[0:], 40)
	le.PutUint32(out[4:], uint32(w))
	le.PutUint32(out[8:], uint32(2*h))
	le.PutUint16(out[12:], 1)
	le.PutUint16(out[14:], 32)
	le.PutUint32(out[20:], uint32(pixelBytes+maskStride*h))
	pix := out[40 : 40+pixelBytes]
	mask := out[40+pixelBytes:]
	for row := 0; row < h; row++ {
		y := img.Rect.Min.Y + h - 1 - row
		for x := 0; x < w; x++ {
			p := img.PixOffset(img.Rect.Min.X+x, y)
			q := 4 * (row*w + x)
			pix[q+0] = img.Pix[p+2]
			pix[q+1] = img.Pix[p+1]
			pix[q+2] = img.Pix[p+0]
			pix[q+3] = img.Pix[p+3]
			if img.Pix[p+3] == 0 {
				mask[row*maskStride+x/8] |= 0x80 >> (x % 8)
			}
		}
	}
	return out
}

// groupIconDir encodes the GRPICONDIR of an RT_GROUP_ICON resource listing
// the icon images, which are the RT_ICON resources 1, 2, and so on, in the
// order of sizes.
func groupIconDir(sizes []int, images [][]byte) ([]byte, error) {
	le := binary.LittleEndian
	out := make([]byte, 6+14*len(sizes))
	le.PutUint16(out[2:], 1)
	le.PutUint16(out[4:], uint16(len(sizes)))
	for i, size := range sizes {
		if size < 1 || size > 256 {
			return nil, fmt.Errorf("an icon image cannot be %d pixels; Windows icon images are 1 to 256 pixels", size)
		}
		e := out[6+14*i:]
		// A width or height of 0 means 256 pixels.
		e[0] = byte(size % 256)
		e[1] = byte(size % 256)
		le.PutUint16(e[4:], 1)
		le.PutUint16(e[6:], 32)
		le.PutUint32(e[8:], uint32(len(images[i])))
		le.PutUint16(e[12:], uint16(i+1))
	}
	return out, nil
}

// resource is one Win32 resource, in the neutral language.
type resource struct {
	typ  uint32
	id   uint32
	data []byte
}

// resourceSection lays out the contents of a .rsrc section for res, which
// must be sorted by type and then by ID: the type, ID, and language levels of
// the resource directory, one data entry per resource, and the resource data.
// It returns the section and the offsets of the data entry fields that hold a
// data address. Each holds the data's offset in the section, which the linker
// turns into an address by adding the section's address, so each needs an
// image-base-relative relocation against the section.
func resourceSection(res []resource) (sect []byte, relocs []uint32) {
	type typeGroup struct {
		typ uint32
		res []resource
	}
	var groups []typeGroup
	for _, r := range res {
		if len(groups) == 0 || groups[len(groups)-1].typ != r.typ {
			groups = append(groups, typeGroup{typ: r.typ})
		}
		groups[len(groups)-1].res = append(groups[len(groups)-1].res, r)
	}

	// A directory is a 16-byte header followed by 8-byte entries, and a data
	// entry is 16 bytes. Data starts on an 8-byte boundary.
	off := 16 + 8*len(groups)
	typeDirs := make([]int, len(groups))
	for i, g := range groups {
		typeDirs[i] = off
		off += 16 + 8*len(g.res)
	}
	langDirs := make([]int, len(res))
	for i := range res {
		langDirs[i] = off
		off += 16 + 8
	}
	entries := make([]int, len(res))
	for i := range res {
		entries[i] = off
		off += 16
	}
	data := make([]int, len(res))
	for i, r := range res {
		off = align8(off)
		data[i] = off
		off += len(r.data)
	}
	sect = make([]byte, align8(off))

	le := binary.LittleEndian
	putDir := func(at, idEntries int) {
		le.PutUint16(sect[at+14:], uint16(idEntries))
	}
	putEntry := func(at int, id uint32, target int, subdir bool) {
		le.PutUint32(sect[at:], id)
		v := uint32(target)
		if subdir {
			v |= 0x80000000
		}
		le.PutUint32(sect[at+4:], v)
	}
	putDir(0, len(groups))
	k := 0
	for i, g := range groups {
		putEntry(16+8*i, g.typ, typeDirs[i], true)
		putDir(typeDirs[i], len(g.res))
		for j, r := range g.res {
			putEntry(typeDirs[i]+16+8*j, r.id, langDirs[k], true)
			putDir(langDirs[k], 1)
			putEntry(langDirs[k]+16, langNeutral, entries[k], false)
			le.PutUint32(sect[entries[k]:], uint32(data[k]))
			le.PutUint32(sect[entries[k]+4:], uint32(len(r.data)))
			copy(sect[data[k]:], r.data)
			relocs = append(relocs, uint32(entries[k]))
			k++
		}
	}
	return sect, relocs
}

func align8(n int) int {
	return (n + 7) &^ 7
}

// COFF layout constants: header and record sizes, the section's flags
// (initialized, read-only data), and the storage class of the section symbol.
const (
	coffFileHeaderSize    = 20
	coffSectionHeaderSize = 40
	coffRelocSize         = 10
	coffSymbolSize        = 18
	coffRsrcFlags         = 0x40000040
	coffSymClassStatic    = 3
)

// coffObject wraps sect in a COFF object for machine with a single .rsrc
// section. Each offset in relocs gets a relocation of type relocType against
// the section's own symbol, the only entry in the symbol table. Timestamps
// are left at zero so the output is reproducible.
func coffObject(machine, relocType uint16, sect []byte, relocs []uint32) []byte {
	le := binary.LittleEndian
	dataOff := coffFileHeaderSize + coffSectionHeaderSize
	relocOff := dataOff + len(sect)
	symOff := relocOff + coffRelocSize*len(relocs)
	// The string table that follows the symbols holds only its own 4-byte size.
	out := make([]byte, symOff+coffSymbolSize+4)

	le.PutUint16(out[0:], machine)
	le.PutUint16(out[2:], 1)
	le.PutUint32(out[8:], uint32(symOff))
	le.PutUint32(out[12:], 1)

	sh := out[coffFileHeaderSize:]
	copy(sh[0:8], ".rsrc")
	le.PutUint32(sh[16:], uint32(len(sect)))
	le.PutUint32(sh[20:], uint32(dataOff))
	le.PutUint32(sh[24:], uint32(relocOff))
	le.PutUint16(sh[32:], uint16(len(relocs)))
	le.PutUint32(sh[36:], coffRsrcFlags)

	copy(out[dataOff:], sect)
	for i, at := range relocs {
		r := out[relocOff+coffRelocSize*i:]
		le.PutUint32(r[0:], at)
		// r[4:8], the symbol index, stays 0: the section symbol.
		le.PutUint16(r[8:], relocType)
	}

	sym := out[symOff:]
	copy(sym[0:8], ".rsrc")
	le.PutUint16(sym[12:], 1)
	sym[16] = coffSymClassStatic
	le.PutUint32(out[symOff+coffSymbolSize:], 4)
	return out
}
