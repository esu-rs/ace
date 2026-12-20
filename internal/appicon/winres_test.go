package appicon

import (
	"bytes"
	"cmp"
	"debug/pe"
	"encoding/binary"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// windowsResourceDir is where the committed resource objects live, relative
// to this package: cmd/ace, the package that builds ace.exe.
const windowsResourceDir = "../../cmd/ace"

func TestWindowsResourceObjects(t *testing.T) {
	for _, goarch := range WindowsArches {
		obj, err := WindowsResourceObject(goarch)
		if err != nil {
			t.Fatalf("WindowsResourceObject(%q): %v", goarch, err)
		}
		checkWindowsResourceObject(t, goarch, obj)
	}
}

// TestCommittedWindowsResourcesAreCurrent checks that the .syso files linked
// into ace.exe hold the current icon, and that there are no others. It
// compares decoded pixels rather than bytes, so a change in how a Go release
// compresses the 256-pixel PNG does not fail it.
func TestCommittedWindowsResourcesAreCurrent(t *testing.T) {
	var want []string
	for _, goarch := range WindowsArches {
		name := WindowsResourceFile(goarch)
		want = append(want, name)
		obj, err := os.ReadFile(filepath.Join(windowsResourceDir, name))
		if err != nil {
			t.Fatalf("%v (regenerate with go generate ./cmd/ace)", err)
		}
		t.Run(goarch, func(t *testing.T) {
			checkWindowsResourceObject(t, goarch, obj)
		})
	}
	got, err := filepath.Glob(filepath.Join(windowsResourceDir, "*.syso"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		got[i] = filepath.Base(got[i])
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s holds the resource objects %v, want %v", windowsResourceDir, got, want)
	}
}

func TestWindowsResourceObjectRejectsUnknownArchitectures(t *testing.T) {
	if _, err := WindowsResourceObject("riscv64"); err == nil {
		t.Fatal("WindowsResourceObject(riscv64) succeeded, want an error")
	}
}

// checkWindowsResourceObject parses obj the way a linker and Windows' resource
// loader read it and checks that it holds exactly ace's icon group, with every
// image identical to Render at its size.
func checkWindowsResourceObject(t *testing.T, goarch string, obj []byte) {
	t.Helper()
	wantMachine, wantReloc, err := coffTarget(goarch)
	if err != nil {
		t.Fatal(err)
	}
	f, err := pe.NewFile(bytes.NewReader(obj))
	if err != nil {
		t.Fatalf("parse the COFF object: %v", err)
	}
	if f.Machine != wantMachine {
		t.Fatalf("machine = %#x, want %#x", f.Machine, wantMachine)
	}
	if f.OptionalHeader != nil || len(f.Sections) != 1 {
		t.Fatalf("got an optional header %v and %d sections, want a plain object with one section", f.OptionalHeader != nil, len(f.Sections))
	}
	s := f.Sections[0]
	if s.Name != ".rsrc" || s.Characteristics != coffRsrcFlags {
		t.Fatalf("section %q has flags %#x, want .rsrc with %#x", s.Name, s.Characteristics, coffRsrcFlags)
	}
	if len(f.COFFSymbols) != 1 {
		t.Fatalf("got %d symbols, want only the section symbol", len(f.COFFSymbols))
	}
	sym := f.COFFSymbols[0]
	if name, err := sym.FullName(f.StringTable); err != nil || name != ".rsrc" || sym.SectionNumber != 1 || sym.Value != 0 || sym.Type != 0 || sym.StorageClass != coffSymClassStatic {
		t.Fatalf("the symbol is %+v, want the static section symbol of .rsrc", sym)
	}
	sect, err := s.Data()
	if err != nil {
		t.Fatal(err)
	}
	relocated := make(map[uint32]bool)
	for _, r := range s.Relocs {
		if r.SymbolTableIndex != 0 || r.Type != wantReloc {
			t.Fatalf("relocation %+v, want type %#x against the section symbol", r, wantReloc)
		}
		relocated[r.VirtualAddress] = true
	}

	le := binary.LittleEndian
	type dirEntry struct{ id, target uint32 }
	readDir := func(off uint32) []dirEntry {
		t.Helper()
		if int(off)+16 > len(sect) {
			t.Fatalf("a resource directory at %d runs past the section", off)
		}
		if named := le.Uint16(sect[off+12:]); named != 0 {
			t.Fatalf("the resource directory at %d has %d named entries, want only IDs", off, named)
		}
		n := uint32(le.Uint16(sect[off+14:]))
		var entries []dirEntry
		for i := range n {
			e := off + 16 + 8*i
			entries = append(entries, dirEntry{id: le.Uint32(sect[e:]), target: le.Uint32(sect[e+4:])})
		}
		if !slices.IsSortedFunc(entries, func(a, b dirEntry) int { return cmp.Compare(a.id, b.id) }) {
			t.Fatalf("the resource directory at %d is not sorted by ID: %v", off, entries)
		}
		return entries
	}
	subdir := func(e dirEntry) uint32 {
		t.Helper()
		if e.target&0x80000000 == 0 {
			t.Fatalf("entry %v points at data, want a subdirectory", e)
		}
		return e.target &^ 0x80000000
	}

	type key struct{ typ, id uint32 }
	data := make(map[key][]byte)
	var keys []key
	for _, typ := range readDir(0) {
		for _, name := range readDir(subdir(typ)) {
			langs := readDir(subdir(name))
			if len(langs) != 1 || langs[0].id != langNeutral || langs[0].target&0x80000000 != 0 {
				t.Fatalf("resource %d/%d has languages %v, want one neutral data entry", typ.id, name.id, langs)
			}
			entry := langs[0].target
			if !relocated[entry] {
				t.Fatalf("the data entry of resource %d/%d at %d has no relocation", typ.id, name.id, entry)
			}
			// Before linking, the address field holds the data's offset in
			// the section; the relocation adds the section's address.
			off, size := le.Uint32(sect[entry:]), le.Uint32(sect[entry+4:])
			if off%8 != 0 || uint64(off)+uint64(size) > uint64(len(sect)) {
				t.Fatalf("resource %d/%d has data at %d+%d in a %d-byte section", typ.id, name.id, off, size, len(sect))
			}
			k := key{typ.id, name.id}
			data[k] = sect[off : off+size]
			keys = append(keys, k)
		}
	}
	if len(relocated) != len(keys) {
		t.Fatalf("got %d relocations for %d resources", len(relocated), len(keys))
	}
	var wantKeys []key
	for i := range WindowsIconSizes {
		wantKeys = append(wantKeys, key{rtIcon, uint32(i + 1)})
	}
	wantKeys = append(wantKeys, key{rtGroupIcon, iconGroupID})
	if !slices.Equal(keys, wantKeys) {
		t.Fatalf("got resources %v, want %v", keys, wantKeys)
	}

	group := data[key{rtGroupIcon, iconGroupID}]
	if len(group) < 6 {
		t.Fatalf("the icon group is only %d bytes", len(group))
	}
	count := int(le.Uint16(group[4:]))
	if le.Uint16(group[0:]) != 0 || le.Uint16(group[2:]) != 1 || count != len(WindowsIconSizes) || len(group) != 6+14*count {
		t.Fatalf("the icon group header is % x, want %d icon images", group[:6], len(WindowsIconSizes))
	}
	for i, size := range WindowsIconSizes {
		e := group[6+14*i:]
		id := uint32(le.Uint16(e[12:]))
		img := data[key{rtIcon, id}]
		if int(e[0]) != size%256 || int(e[1]) != size%256 || e[2] != 0 || e[3] != 0 || le.Uint16(e[4:]) != 1 || le.Uint16(e[6:]) != 32 || int(le.Uint32(e[8:])) != len(img) {
			t.Fatalf("icon group entry %d is % x, want a %d-pixel 32-bit image of %d bytes", i, e[:14], size, len(img))
		}
		got := decodeIconImage(t, img)
		want, err := Render(size)
		if err != nil {
			t.Fatal(err)
		}
		if got.Rect != want.Rect || !bytes.Equal(got.Pix, want.Pix) {
			t.Fatalf("the %d-pixel icon image does not match Render(%d)", size, size)
		}
	}
}

// decodeIconImage decodes one icon image: a PNG, or a 32-bit DIB whose AND
// mask must agree with its alpha channel.
func decodeIconImage(t *testing.T, data []byte) *image.NRGBA {
	t.Helper()
	if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode a PNG icon image: %v", err)
		}
		nrgba, ok := img.(*image.NRGBA)
		if !ok {
			t.Fatalf("a PNG icon image decodes to %T, want 8-bit RGBA", img)
		}
		return nrgba
	}
	le := binary.LittleEndian
	if len(data) < 40 {
		t.Fatalf("a DIB icon image is only %d bytes", len(data))
	}
	w, h2 := int(int32(le.Uint32(data[4:]))), int(int32(le.Uint32(data[8:])))
	h := h2 / 2
	maskStride := (w + 31) / 32 * 4
	if le.Uint32(data[0:]) != 40 || w <= 0 || h2 != 2*w || le.Uint16(data[12:]) != 1 || le.Uint16(data[14:]) != 32 || le.Uint32(data[16:]) != 0 || len(data) != 40+4*w*h+maskStride*h {
		t.Fatalf("a DIB icon image has the header % x and %d bytes, want a square 32-bit BI_RGB image with its mask", data[:40], len(data))
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	pix := data[40:]
	mask := data[40+4*w*h:]
	for row := 0; row < h; row++ {
		y := h - 1 - row
		for x := 0; x < w; x++ {
			p := pix[4*(row*w+x):]
			q := img.PixOffset(x, y)
			img.Pix[q+0], img.Pix[q+1], img.Pix[q+2], img.Pix[q+3] = p[2], p[1], p[0], p[3]
			masked := mask[row*maskStride+x/8]&(0x80>>(x%8)) != 0
			if masked != (p[3] == 0) {
				t.Fatalf("the %d-pixel DIB's mask at (%d, %d) is %v for alpha %d", w, x, y, masked, p[3])
			}
		}
	}
	return img
}
