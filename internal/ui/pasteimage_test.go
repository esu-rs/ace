package ui

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"strings"
	"testing"

	"gioui.org/app"
	"gioui.org/io/key"
	"gioui.org/io/transfer"

	"github.com/esu-rs/ace/internal/session"
)

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 4, 3))
	img.Set(1, 1, color.NRGBA{R: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPasteIntoTheComposer(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	var h paneHarness
	frame := func() { h.render(image.Pt(1380, 860), a.layoutRoot) }
	frame()
	h.router.Source().Execute(key.FocusCmd{Tag: &a.composer})
	frame()
	paste := func() {
		h.router.Queue(key.Event{Name: "V", Modifiers: key.ModShortcut, State: key.Press}, key.Event{Name: "V", Modifiers: key.ModShortcut, State: key.Release})
		frame()
	}
	answer := func(mime string, data []byte) {
		h.router.Queue(transfer.DataEvent{Type: mime, Open: func() io.ReadCloser { return io.NopCloser(bytes.NewReader(data)) }})
		frame()
	}
	attached := func() []session.ContentPart {
		t.Helper()
		waitForAttachments(t, a)
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.pendingAttachments
	}

	// Text is pasted by the editor, once, and attaches nothing.
	a.clipboardImage = func(*app.Window) func() ([]byte, error) { return nil }
	a.composer.SetText("")
	paste()
	if !h.router.ClipboardRequested() {
		t.Fatal("pasting must read the clipboard")
	}
	answer("application/text", []byte("some text"))
	if a.composer.Text() != "some text" || len(attached()) != 0 {
		t.Fatalf("text %q, %d attachments", a.composer.Text(), len(attached()))
	}

	// An image that ace finds itself is attached, and the text stays, even
	// while it is selected.
	a.composer.SetCaret(0, a.composer.Len())
	a.clipboardImage = func(*app.Window) func() ([]byte, error) {
		return func() ([]byte, error) { return testPNG(t), nil }
	}
	paste()
	if h.router.ClipboardRequested() {
		t.Error("an image must not start a text paste too")
	}
	if got := attached(); len(got) != 1 || got[0].MIMEType != session.MIMEPNG || got[0].Filename != "pasted image" {
		t.Fatalf("attachments = %+v", got)
	}

	// So is an image that the platform's clipboard read brings.
	a.clipboardImage = func(*app.Window) func() ([]byte, error) { return nil }
	paste()
	bmp := append([]byte("BM\x00\x00\x00\x00\x00\x00\x00\x00\x36\x00\x00\x00"), buildDIB(dibSpec{header: 40, bitCount: 24, width: 1, rows: [][]uint32{{0xFF0000}}})...)
	if !h.router.ClipboardRequested() {
		t.Fatal("pasting must read the clipboard")
	}
	answer(mimeBMP, bmp)
	if got := attached(); len(got) != 2 || got[1].MIMEType != session.MIMEPNG {
		t.Fatalf("attachments = %+v", got)
	}
	if a.composer.Text() != "some text" {
		t.Errorf("pasting an image changed the text to %q", a.composer.Text())
	}

	paste()
	answer(session.MIMEPNG, append(testPNG(t), make([]byte, maxComposerAttachByte)...))
	if got := attached(); len(got) != 2 || len(a.attachErrs) != 1 || !strings.Contains(a.attachErrs[0], "20 MB") {
		t.Errorf("an image over the size limit: %d attachments, errors %q", len(got), a.attachErrs)
	}

	// A failure is shown, and the next paste clears it.
	for _, read := range []func() ([]byte, error){
		func() ([]byte, error) { return nil, errors.New("no luck") },
		func() ([]byte, error) { return []byte("not an image"), nil },
	} {
		a.clipboardImage = func(*app.Window) func() ([]byte, error) { return read }
		paste()
		if got := attached(); len(got) != 2 {
			t.Fatalf("%d attachments after a failed paste", len(got))
		}
		a.mu.Lock()
		if len(a.attachErrs) != 1 || !strings.HasPrefix(a.attachErrs[0], "pasted image: ") {
			t.Errorf("errors = %q", a.attachErrs)
		}
		a.mu.Unlock()
	}
}
