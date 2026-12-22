package ui

import (
	"fmt"
	"image"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/text"
	"golang.org/x/image/math/fixed"

	"github.com/esu-rs/ace/internal/ui/fonts"
)

// sourceHarness shows one sourceText, alone in a window.
type sourceHarness struct {
	paneHarness
	t     *testing.T
	a     *App
	v     *sourceText
	src   string
	st    sourceStyle
	width int
	dims  layout.Dimensions
	cut   bool
	clock time.Duration // time of the last pointer event
}

func newSourceHarness(t *testing.T, src string, width int) *sourceHarness {
	h := &sourceHarness{t: t, a: newVisualTestApp(), v: new(sourceText), src: src, st: codeStyle(codeTextSize), width: width}
	h.frame()
	return h
}

func (h *sourceHarness) frame() {
	h.render(image.Pt(h.width, 4000), func(gtx layout.Context) layout.Dimensions {
		gtx.Constraints.Min = image.Point{}
		h.dims, h.cut = h.a.layoutSourceText(gtx, h.v, h.src, h.st)
		return h.dims
	})
}

// at returns the position of the boundary before character col of row.
func (h *sourceHarness) at(row, col int) f32.Point {
	x := h.v.gutter + (h.v.advance * fixed.Int26_6(col)).Round()
	return f32.Pt(float32(x), (float32(row)+0.5)*float32(h.v.rowH))
}

func (h *sourceHarness) pointer(kind pointer.Kind, p f32.Point, mods key.Modifiers) {
	ev := pointer.Event{Kind: kind, Source: pointer.Mouse, Position: p, Time: h.clock, Modifiers: mods}
	if kind != pointer.Release {
		ev.Buttons = pointer.ButtonPrimary
	}
	h.router.Queue(ev)
	h.frame()
}

// click clicks n times in quick succession at p.
func (h *sourceHarness) click(p f32.Point, n int, mods key.Modifiers) {
	h.clock += time.Second
	for range n {
		h.pointer(pointer.Press, p, mods)
		h.pointer(pointer.Release, p, mods)
		h.clock += 20 * time.Millisecond
	}
}

func (h *sourceHarness) press(name key.Name) {
	h.router.Queue(key.Event{Name: name, Modifiers: key.ModShortcut, State: key.Press})
	h.frame()
}

func (h *sourceHarness) wantSelected(what, want string) {
	h.t.Helper()
	if got := h.v.selected(); got != want {
		h.t.Fatalf("%s selected %q, want %q", what, got, want)
	}
}

func TestSourceTextNumbersLinesNotRows(t *testing.T) {
	h := newSourceHarness(t, "short\n\n"+strings.Repeat("x", 100)+"\nlast\n", 300)
	v := h.v
	if len(v.lines) != 4 {
		t.Fatalf("the final line break does not start a line: got %d lines, want 4", len(v.lines))
	}
	perRow := v.textWidth() * 64 / int(v.advance)
	wrapped := (100 + perRow - 1) / perRow
	if wrapped < 2 {
		t.Fatalf("the long line must wrap, but %d characters fit a row", perRow)
	}
	want := []int{0, 1, 2, 2 + wrapped, 3 + wrapped}
	if fmt.Sprint(v.rowsBefore) != fmt.Sprint(want) {
		t.Fatalf("rows before each line: %v, want %v", v.rowsBefore, want)
	}
	if h.dims.Size != image.Pt(300, (3+wrapped)*v.rowH) || h.cut {
		t.Fatalf("size %v at %d px per row, cut=%v", h.dims.Size, v.rowH, h.cut)
	}
	// Every row of the wrapped line belongs to line 3.
	for row := 2; row < 2+wrapped; row++ {
		if got := v.lineOfRow(row); got != 2 {
			t.Fatalf("row %d is in line %d, want 3", row, got+1)
		}
	}

	// The gutter fits the last number, and numbers can start past 1.
	narrow := v.gutter
	h.st.firstLine = 1998
	h.frame()
	if v.metrics.lastLine != 2001 || v.gutter <= narrow {
		t.Fatalf("the last line is number %d, in a gutter %d px wide (%d px for one digit)", v.metrics.lastLine, v.gutter, narrow)
	}
	h.st.numbers = false
	h.frame()
	if v.gutter != 0 {
		t.Fatalf("text without numbers has no gutter, got %d px", v.gutter)
	}

	h.st.maxRows = 2
	h.frame()
	if !h.cut || h.dims.Size.Y != 2*v.rowH {
		t.Fatalf("a preview of 2 rows: height %d, cut=%v", h.dims.Size.Y, h.cut)
	}
}

// Lines that measure decides not to shape must take one row when shaped.
func TestSourceTextRowsMatchTheShaper(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	const chars = "abc XYZ 019 .,-_/{}\"'|Wil"
	for _, face := range []font.Typeface{fonts.MonoTypeface, fonts.SansTypeface} {
		var lines []string
		for range 300 {
			var sb strings.Builder
			for range rng.IntN(80) {
				sb.WriteByte(chars[rng.IntN(len(chars))])
			}
			lines = append(lines, sb.String())
		}
		h := newSourceHarness(t, strings.Join(lines, "\n"), 100)
		h.st.font.Typeface = face
		for _, width := range []int{120, 333, 480} {
			h.width = width
			h.frame()
			for i, ln := range h.v.lines {
				rows := 0
				for _, g := range h.v.shape(h.a.th.Shaper, ln) {
					if g.Flags&text.FlagLineBreak != 0 {
						rows++
					}
				}
				if got := h.v.rowsBefore[i+1] - h.v.rowsBefore[i]; got != rows {
					t.Fatalf("%s at %d px: line %q takes %d rows, measured %d", face, width, lines[i], rows, got)
				}
			}
		}
	}
}

func TestSourceTextSelectsAcrossLinesAndCopiesWithoutNumbers(t *testing.T) {
	h := newSourceHarness(t, "first line\n\nif x == yy {\n\treturn\n}", 600)

	h.clock += time.Second
	h.pointer(pointer.Press, h.at(0, 6), 0)
	h.pointer(pointer.Move, h.at(1, 3), 0)
	h.pointer(pointer.Move, h.at(2, 4), 0)
	h.wantSelected("dragging", "line\n\nif x")
	h.pointer(pointer.Release, h.at(2, 4), 0)
	h.pointer(pointer.Move, h.at(3, 2), 0)
	h.wantSelected("moving after the release", "line\n\nif x")

	h.press("C")
	if typ, copied, ok := h.router.WriteClipboard(); !ok || typ != "application/text" || string(copied) != "line\n\nif x" {
		t.Fatalf("copied %q as %q, ok=%v", copied, typ, ok)
	}

	h.click(h.at(2, 4), 1, key.ModShift)
	h.click(h.at(0, 0), 1, key.ModShift)
	h.wantSelected("Shift+click before the start", "first ")
	h.click(h.at(2, 8), 2, 0)
	h.wantSelected("double-clicking a word", "yy")
	h.click(h.at(2, 5), 2, 0)
	h.wantSelected("double-clicking an operator", "==")
	h.click(h.at(2, 1), 3, 0)
	h.wantSelected("triple-clicking", "if x == yy {")
	h.press("A")
	h.wantSelected("selecting everything", "first line\n\nif x == yy {\n    return\n}")
	h.click(h.at(4, 1), 1, 0)
	h.wantSelected("a plain click", "")

	// Positions outside the text go to the nearest end of the nearest row.
	sh := h.a.th.Shaper
	for _, c := range []struct {
		pos  image.Point
		want int
	}{
		{image.Pt(-50, -50), 0},
		{image.Pt(5000, 2), len("first line")},
		{image.Pt(5000, 5000), len(h.v.text)},
	} {
		if got := h.v.offsetAt(sh, c.pos); got != c.want {
			t.Fatalf("offset at %v is %d, want %d", c.pos, got, c.want)
		}
	}
}

func TestSourceTextKeepsTheSelectionWhileTextIsAdded(t *testing.T) {
	h := newSourceHarness(t, "one two", 600)
	h.click(h.at(0, 5), 2, 0)
	h.wantSelected("double-clicking", "two")
	h.src += "\nthree"
	h.frame()
	h.wantSelected("after output arrived, the click still", "two")
	h.src = "other text"
	h.frame()
	h.wantSelected("after the text was replaced, the click", "")
}

func TestSourceTextOffsetsStayOnCharacterBoundaries(t *testing.T) {
	src := "naïve café — 世界 🙂 é\nمرحبا بالعالم\n" + strings.Repeat("wrap 世界 ", 40)
	for _, face := range []font.Typeface{fonts.MonoTypeface, fonts.SansTypeface} {
		h := newSourceHarness(t, src, 260)
		h.st.font.Typeface = face
		h.frame()
		reached := 0
		for y := h.v.rowH / 2; y < h.dims.Size.Y; y += h.v.rowH {
			for x := 0; x < h.width; x += 3 {
				off := h.v.offsetAt(h.a.th.Shaper, image.Pt(x, y))
				if off < 0 || off > len(h.v.text) || (off < len(h.v.text) && !utf8.RuneStart(h.v.text[off])) {
					t.Fatalf("%s: offset %d at (%d,%d) splits a character", face, off, x, y)
				}
				ln := h.v.lines[h.v.lineOfRow(y/h.v.rowH)]
				if off < ln.start || off > ln.end {
					t.Fatalf("%s: offset %d at (%d,%d) is outside its line %d..%d", face, off, x, y, ln.start, ln.end)
				}
				reached = max(reached, off)
			}
		}
		if reached != len(h.v.text) {
			t.Fatalf("%s: the last position reaches offset %d of %d", face, reached, len(h.v.text))
		}
	}
}

func TestSourceTextSelectsRightToLeftText(t *testing.T) {
	src := "\u0645\u0631\u062d\u0628\u0627"
	h := newSourceHarness(t, src, 600)
	gs := h.v.shape(h.a.th.Shaper, h.v.lines[0])
	cs := h.v.rowClusters(gs, 0)
	if first, last := cs[0], cs[len(cs)-1]; !first.rtl || first.x0 <= last.x0 {
		t.Fatalf("the first character must be the rightmost, got %+v and %+v", first, last)
	}
	y := h.v.rowH / 2
	left, right := h.v.gutter+cs[len(cs)-1].x0.Floor(), h.v.gutter+cs[0].x1.Ceil()
	if start, end := h.v.offsetAt(h.a.th.Shaper, image.Pt(right, y)), h.v.offsetAt(h.a.th.Shaper, image.Pt(left, y)); start != 0 || end != len(src) {
		t.Fatalf("the text runs from offset %d at its right edge to %d at its left, want 0 to %d", start, end, len(src))
	}
}

// Output that arrives in the same frame as a pointer event must not change
// which character the event hits.
func TestSourceTextSelectsWhileTextIsAdded(t *testing.T) {
	h := newSourceHarness(t, "one two three", 600)
	h.clock += time.Second
	h.src += "\nfour"
	h.pointer(pointer.Press, h.at(0, 4), 0)
	h.src += "\nfive"
	h.pointer(pointer.Move, h.at(0, 7), 0)
	h.wantSelected("dragging while output arrives", "two")
	h.src += "\nsix"
	h.pointer(pointer.Release, h.at(0, 7), 0)
	h.click(h.at(0, 9), 2, 0)
	h.wantSelected("double-clicking", "three")
}

// Programs on Windows end lines with a carriage return and a line feed.
func TestSourceTextTakesWindowsLineBreaks(t *testing.T) {
	h := newSourceHarness(t, "first\r\n\r\n\tsecond\r\n", 600)
	if h.v.text != "first\n\n    second\n" || len(h.v.lines) != 3 {
		t.Fatalf("got %d lines of %q", len(h.v.lines), h.v.text)
	}
	for i, ln := range h.v.lines {
		if !ln.ascii {
			t.Errorf("line %d must need no shaping to be measured", i+1)
		}
	}
	h.click(h.at(2, 6), 3, 0)
	h.wantSelected("triple-clicking", "    second")

	// Output can arrive in pieces that divide a line break.
	h.src += "third\r"
	h.frame()
	h.src += "\nfourth"
	h.frame()
	h.wantSelected("after more output, the triple click still", "    second")
}

// Untouched, Gio draws a blank line as the font's missing-glyph box (see the
// blank-line-face patch in AGENTS.md).
func TestBlankLinesDrawNothing(t *testing.T) {
	sh := newVisualTestApp().th.Shaper
	for _, face := range []font.Typeface{fonts.MonoTypeface, fonts.SansTypeface} {
		for _, s := range []string{"a\n\nb", "a\n", "\n", "\n\n\nb"} {
			sh.LayoutString(text.Parameters{Font: font.Font{Typeface: face}, PxPerEm: fixed.I(16), MaxWidth: 1000}, s)
			for g, ok := sh.NextGlyph(); ok; g, ok = sh.NextGlyph() {
				if g.Runes == 0 && (g.ID != 0 || g.Advance != 0) {
					t.Errorf("%s: %q draws a glyph %v wide that stands for no character", face, s, g.Advance)
				}
			}
		}
	}
}
