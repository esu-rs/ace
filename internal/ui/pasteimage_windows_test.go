//go:build windows

package ui

import (
	"bytes"
	"errors"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

const clipboardTestEnv = "ACE_TEST_PRIVATE_CLIPBOARD"

// TestClipboardImage runs itself in a second process with a window station of
// its own, which has its own clipboard. So the test neither reads nor changes
// the one of whoever runs it.
func TestClipboardImage(t *testing.T) {
	if os.Getenv(clipboardTestEnv) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestClipboardImage$", "-test.v")
		cmd.Env = append(os.Environ(), clipboardTestEnv+"=1")
		out, err := cmd.CombinedOutput()
		switch {
		case err == nil && bytes.Contains(out, []byte("--- SKIP: TestClipboardImage")):
			t.Skipf("%s", out)
		case err != nil || !bytes.Contains(out, []byte("--- PASS: TestClipboardImage")):
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const allAccess = 0x37F // WINSTA_ALL_ACCESS
	station, _, err := user32DLL.NewProc("CreateWindowStationW").Call(0, 0, allAccess, 0)
	if station == 0 {
		t.Fatalf("CreateWindowStation: %v", err)
	}
	if r, _, err := user32DLL.NewProc("SetProcessWindowStation").Call(station); r == 0 {
		t.Fatalf("SetProcessWindowStation: %v", err)
	}

	if r, _, err := procOpenClipboard.Call(0); errors.Is(err, windows.ERROR_ACCESS_DENIED) && r == 0 {
		t.Skip("Windows denies access to every clipboard, as it does while the screen is locked")
	}
	_, _, _ = procCloseClipboard.Call()

	type entry struct {
		format uintptr
		data   []byte
	}
	put := func(entries ...entry) {
		t.Helper()
		if r, _, err := procOpenClipboard.Call(0); r == 0 {
			t.Fatalf("OpenClipboard: %v", err)
		}
		defer func() { _, _, _ = procCloseClipboard.Call() }()
		if r, _, err := user32DLL.NewProc("EmptyClipboard").Call(); r == 0 {
			t.Fatalf("EmptyClipboard: %v", err)
		}
		for _, e := range entries {
			const moveable = 2 // GMEM_MOVEABLE
			mem, _, err := kernel32DLL.NewProc("GlobalAlloc").Call(moveable, uintptr(len(e.data)))
			if mem == 0 {
				t.Fatalf("GlobalAlloc: %v", err)
			}
			addr, _, _ := procGlobalLock.Call(mem)
			_, _, _ = procRtlMoveMemory.Call(addr, uintptr(unsafe.Pointer(&e.data[0])), uintptr(len(e.data)))
			_, _, _ = procGlobalUnlock.Call(mem)
			if r, _, err := user32DLL.NewProc("SetClipboardData").Call(e.format, mem); r == 0 {
				t.Fatalf("SetClipboardData(%d): %v", e.format, err)
			}
		}
	}

	text, _ := windows.ByteSliceFromString("text")
	wide, _ := windows.UTF16FromString("text")
	unicode := unsafe.Slice((*byte)(unsafe.Pointer(&wide[0])), 2*len(wide))
	pngEntry := entry{clipboardFormatPNG(), testPNG(t)}
	green := [][]uint32{{0x00FF00, 0x00FF00}}
	dib := entry{cfDIB, buildDIB(dibSpec{header: 40, bitCount: 32, width: 2, rows: green})}
	dibV5 := entry{cfDIBV5, buildDIB(dibSpec{header: 124, bitCount: 32, compression: biBitfields, masks: []uint32{0xFF0000, 0xFF00, 0xFF, 0xFF000000}, width: 2, rows: [][]uint32{{0x8000FF00, 0xFF00FF00}}})}

	for name, tc := range map[string]struct {
		put  []entry
		want color.Color // the color at (1, 1) or, for a bitmap, (0, 0); nil for no image
	}{
		"empty":                {nil, nil},
		"text":                 {[]entry{{cfUnicodeText, unicode}}, nil},
		"ANSI text":            {[]entry{{1, text}}, nil},
		"an image and text":    {[]entry{pngEntry, dib, {cfUnicodeText, unicode}}, nil},
		"PNG":                  {[]entry{pngEntry}, color.NRGBA{R: 200, A: 255}},
		"PNG after a bitmap":   {[]entry{dib, pngEntry}, color.NRGBA{R: 200, A: 255}},
		"a bitmap":             {[]entry{dib}, bmpGreen},
		"a bitmap with alpha":  {[]entry{dibV5}, color.NRGBA{G: 0xFF, A: 0x80}},
		"both kinds of bitmap": {[]entry{dibV5, dib}, color.NRGBA{G: 0xFF, A: 0x80}},
	} {
		put(tc.put...)
		read := clipboardImage(nil)
		if (read != nil) != (tc.want != nil) {
			t.Errorf("%s: found an image = %v", name, read != nil)
			continue
		}
		if read == nil {
			continue
		}
		raw, err := read()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		at := 0
		if img.Bounds().Dx() == 4 { // the PNG
			at = 1
		}
		if got := color.NRGBAModel.Convert(img.At(at, at)); got != tc.want {
			t.Errorf("%s: got color %v, want %v", name, got, tc.want)
		}
	}

	// The clipboard changes after ace found an image on it.
	put(dib)
	read := clipboardImage(nil)
	put(entry{cfUnicodeText, unicode})
	if _, err := read(); err == nil {
		t.Error("expected an error once the image is gone")
	}
}
