package ui

import (
	"image"
	"image/color"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/gesture"
	"gioui.org/io/clipboard"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/system"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"golang.org/x/image/math/fixed"

	"github.com/esu-rs/ace/internal/ui/fonts"
)

// sourceText shows text line by line, as written: code, commands, tool
// output, and requests. It differs from widget.Selectable in two ways:
//
//   - It can number the text's lines in a gutter, so that a long line that
//     wraps cannot be mistaken for several. The text still selects and copies
//     as one, without the numbers.
//   - It shapes and draws only the rows in view (see itemView). Gio's text
//     shaper caches only its 1000 most recent lines and glyph paths, so text
//     that needs more of them than that on screen is shaped and drawn from
//     scratch on every frame, which takes long enough to freeze the window.
//
// It belongs to the UI goroutine.
type sourceText struct {
	raw     string // the text last given to setText
	loaded  bool   // setText has run
	text    string // raw as displayed
	lines   []sourceLine
	metrics sourceMetrics
	rowH    int // height of a row, in pixels
	base    int // distance from a row's top to its baseline, in pixels
	gutter  int // width of the line-number gutter, in pixels
	// advance is the width of a character: exact for a monospaced font's
	// ASCII characters, and otherwise an upper bound.
	advance fixed.Int26_6
	digits  [10]text.Glyph
	// rowsBefore[i] is how many rows precede line i; the last entry is the
	// number of rows in the whole text.
	rowsBefore []int

	click    gesture.Click
	drag     gesture.Drag
	dragging bool
	focused  bool
	// anchor and head are the ends of the selection, as byte offsets into
	// text; head is the end that moves.
	anchor, head int

	glyphs   []text.Glyph // scratch: the glyphs of one line
	clusters []sourceCluster
}

// sourceLine is one line of a sourceText, without its line break.
type sourceLine struct {
	start, end int  // byte range in the text
	ascii      bool // only printable ASCII characters
}

// sourceCluster is a group of characters drawn as one unit.
type sourceCluster struct {
	start, end int           // byte range in the text
	x0, x1     fixed.Int26_6 // horizontal extent
	rtl        bool          // read from right to left
}

// sourceMetrics holds everything that the row layout of a text depends on.
type sourceMetrics struct {
	font      font.Font
	ppem      int
	width     int // of the whole widget, gutter included
	locale    system.Locale
	gap       int // between the line numbers and the text
	numbers   bool
	lastLine  int // number of the last line
	lineCount int
}

// sourceStyle is how a sourceText looks.
type sourceStyle struct {
	font  font.Font
	size  unit.Sp
	color color.NRGBA
	// numbers shows line numbers, counting from firstLine (0 counts from 1).
	numbers   bool
	firstLine int
	// maxRows, if positive, hides every row past that many.
	maxRows int
	// display, if set, converts the text for display. It must always convert
	// equal text alike.
	display func(string) string
}

// codeStyle is the style of numbered monospaced text.
func codeStyle(size unit.Sp) sourceStyle {
	return sourceStyle{
		font:    font.Font{Typeface: fonts.MonoTypeface},
		size:    size,
		color:   uiPalette.Text,
		numbers: true,
		display: displayCode,
	}
}

// displayCode expands tabs, which Gio would draw as single spaces, and turns
// Windows line breaks into plain ones, whose carriage return it would draw as
// a space. It also drops a carriage return at the very end, which in streamed
// output can be the first half of a line break.
func displayCode(s string) string {
	s = strings.ReplaceAll(strings.TrimSuffix(s, "\r"), "\r\n", "\n")
	return expandTabs(s, mdTabWidth)
}

// displayUntrusted also shows invisible and bidi characters as visible
// escapes, so that a command cannot look different from what would run.
func displayUntrusted(s string) string { return displayCode(escapeInvisibleRunes(s)) }

// layoutSource lays out src in the full width available, as the sourceText
// kept under key.
func (a *App) layoutSource(gtx layout.Context, key, src string, st sourceStyle) layout.Dimensions {
	dims, _ := a.layoutSourceText(gtx, a.source(key), src, st)
	return dims
}

// layoutSourceText lays out src as v and reports whether st.maxRows hides any
// of it.
func (a *App) layoutSourceText(gtx layout.Context, v *sourceText, src string, st sourceStyle) (dims layout.Dimensions, cut bool) {
	sh := a.th.Shaper
	v.handleInput(gtx, sh)
	v.setText(src, st.display)
	v.measure(gtx, sh, st)

	rows := v.rowsBefore[len(v.lines)]
	if st.maxRows > 0 && rows > st.maxRows {
		rows, cut = st.maxRows, true
	}
	size := image.Pt(gtx.Constraints.Max.X, rows*v.rowH)
	lo, hi := a.view.span(size.Y)
	if hi > lo {
		v.draw(gtx, sh, st, size, lo/v.rowH, min(rows, (hi+v.rowH-1)/v.rowH))
	}
	return layout.Dimensions{Size: size}, cut
}

// setText shows s, converted by display. The selection stays if s only adds
// to the text shown before, as streamed output does.
func (v *sourceText) setText(s string, display func(string) string) {
	if v.loaded && s == v.raw {
		return
	}
	v.raw, v.loaded = s, true
	old := v.text
	v.text = s
	if display != nil {
		v.text = display(s)
	}
	if !strings.HasPrefix(v.text, old) {
		v.anchor, v.head = 0, 0
		v.dragging = false
	}

	v.lines = v.lines[:0]
	for start := 0; ; {
		end := len(v.text)
		n := strings.IndexByte(v.text[start:], '\n')
		if n >= 0 {
			end = start + n
		}
		v.lines = append(v.lines, sourceLine{start: start, end: end, ascii: isPrintableASCII(v.text[start:end])})
		start = end + 1
		// A final line break ends the last line rather than starting another.
		if n < 0 || start == len(v.text) {
			break
		}
	}
	v.rowsBefore = v.rowsBefore[:0]
}

func isPrintableASCII(s string) bool {
	for i := range len(s) {
		if s[i] < ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// measure works out how many rows each line takes, if anything it depends on
// has changed. Lines that cannot be wide enough to wrap are not shaped.
func (v *sourceText) measure(gtx layout.Context, sh *text.Shaper, st sourceStyle) {
	first := max(st.firstLine, 1)
	m := sourceMetrics{
		font:      st.font,
		ppem:      max(gtx.Sp(st.size), 1),
		width:     gtx.Constraints.Max.X,
		locale:    gtx.Locale,
		gap:       gtx.Dp(unit.Dp(12)),
		numbers:   st.numbers,
		lastLine:  first + len(v.lines) - 1,
		lineCount: len(v.lines),
	}
	if m == v.metrics && len(v.rowsBefore) > 0 {
		return
	}
	v.metrics = m

	// Lay out the digits for the line numbers; "0" also gives the font's
	// vertical metrics.
	sh.LayoutString(text.Parameters{Font: m.font, PxPerEm: fixed.I(m.ppem), MaxWidth: 1e6, Locale: m.locale}, "0123456789")
	i := 0
	for g, ok := sh.NextGlyph(); ok; g, ok = sh.NextGlyph() {
		if i < len(v.digits) {
			v.digits[i] = g
			i++
		}
	}
	zero := v.digits[0]
	v.rowH = max(int(float32(m.ppem)*1.3+0.5), 1)
	v.base = (v.rowH + zero.Ascent.Ceil() - zero.Descent.Ceil()) / 2
	v.advance = fixed.I(m.ppem)
	if m.font.Typeface == fonts.MonoTypeface {
		v.advance = zero.Advance
	}
	v.gutter = 0
	if m.numbers {
		v.gutter = (zero.Advance * fixed.Int26_6(len(strconv.Itoa(m.lastLine)))).Ceil() + m.gap
	}

	v.rowsBefore = append(v.rowsBefore[:0], 0)
	rows := 0
	for _, ln := range v.lines {
		if ln.ascii && (v.advance*fixed.Int26_6(ln.end-ln.start)).Ceil() <= v.textWidth() {
			rows++
		} else {
			for _, g := range v.shape(sh, ln) {
				if g.Flags&text.FlagLineBreak != 0 {
					rows++
				}
			}
		}
		v.rowsBefore = append(v.rowsBefore, rows)
	}
}

// textWidth is the width left for the text beside the gutter.
func (v *sourceText) textWidth() int { return max(v.metrics.width-v.gutter, 1) }

// shape returns the glyphs of line ln, in reading order; the last glyph of
// each row has text.FlagLineBreak set. The slice is valid until the next call.
func (v *sourceText) shape(sh *text.Shaper, ln sourceLine) []text.Glyph {
	sh.LayoutString(text.Parameters{
		Font:     v.metrics.font,
		PxPerEm:  fixed.I(v.metrics.ppem),
		MaxWidth: v.textWidth(),
		Locale:   v.metrics.locale,
	}, v.text[ln.start:ln.end])
	v.glyphs = v.glyphs[:0]
	for g, ok := sh.NextGlyph(); ok; g, ok = sh.NextGlyph() {
		v.glyphs = append(v.glyphs, g)
	}
	return v.glyphs
}

// rowEnd returns the index just past the first row of gs.
func rowEnd(gs []text.Glyph) int {
	for i, g := range gs {
		if g.Flags&text.FlagLineBreak != 0 {
			return i + 1
		}
	}
	return len(gs)
}

// lineOfRow returns the index of the line that row belongs to.
func (v *sourceText) lineOfRow(row int) int {
	return sort.Search(len(v.lines)-1, func(i int) bool { return v.rowsBefore[i+1] > row })
}

// rowClusters returns the clusters of a row of glyphs whose text starts at
// byte offset start. The slice is valid until the next call.
func (v *sourceText) rowClusters(gs []text.Glyph, start int) []sourceCluster {
	v.clusters = v.clusters[:0]
	c := sourceCluster{start: start, end: start}
	open := false
	for _, g := range gs {
		if !open {
			c = sourceCluster{start: c.end, end: c.end, x0: g.X, x1: g.X + g.Advance, rtl: g.Flags&text.FlagTowardOrigin != 0}
			open = true
		}
		c.x0 = min(c.x0, g.X)
		c.x1 = max(c.x1, g.X+g.Advance)
		if g.Flags&text.FlagClusterBreak == 0 {
			continue
		}
		for range g.Runes {
			_, n := utf8.DecodeRuneInString(v.text[c.end:])
			c.end += n
		}
		v.clusters = append(v.clusters, c)
		open = false
	}
	return v.clusters
}

// draw draws rows from through to-1 and registers the text's input area.
func (v *sourceText) draw(gtx layout.Context, sh *text.Shaper, st sourceStyle, size image.Point, from, to int) {
	defer clip.Rect{Max: size}.Push(gtx.Ops).Pop()
	event.Op(gtx.Ops, v)
	v.click.Add(gtx.Ops)
	v.drag.Add(gtx.Ops)
	textArea := clip.Rect{Min: image.Pt(v.gutter, 0), Max: size}.Push(gtx.Ops)
	pass := pointer.PassOp{}.Push(gtx.Ops)
	pointer.CursorText.Add(gtx.Ops)
	pass.Pop()
	textArea.Pop()

	if v.gutter > 0 {
		x := v.gutter - v.metrics.gap/2
		paint.FillShape(gtx.Ops, uiPalette.Border, clip.Rect(image.Rect(x, from*v.rowH, x+1, to*v.rowH)).Op())
	}

	selStart, selEnd := min(v.anchor, v.head), max(v.anchor, v.head)
	if !v.focused {
		selEnd = selStart
	}
	first := max(st.firstLine, 1)
	for i := v.lineOfRow(from); i < len(v.lines) && v.rowsBefore[i] < to; i++ {
		ln := v.lines[i]
		row := v.rowsBefore[i]
		if v.gutter > 0 && row >= from {
			v.drawNumber(gtx, sh, first+i, row)
		}
		gs := v.shape(sh, ln)
		start := ln.start
		for len(gs) > 0 && row < to {
			end := rowEnd(gs)
			rowGlyphs := gs[:end]
			gs = gs[end:]
			if row < from && selEnd == selStart {
				row++
				continue
			}
			if selEnd > selStart {
				cs := v.rowClusters(rowGlyphs, start)
				if len(cs) > 0 {
					start = cs[len(cs)-1].end
				}
				if row >= from {
					v.drawSelection(gtx, cs, row, selStart, selEnd, len(gs) == 0 && selStart <= ln.end && ln.end < selEnd)
				}
			}
			if row >= from {
				v.drawRow(gtx, sh, rowGlyphs, image.Pt(v.gutter, row*v.rowH+v.base), st.color)
			}
			row++
		}
	}
}

// drawRow draws one row of glyphs with its baseline starting at at.
func (v *sourceText) drawRow(gtx layout.Context, sh *text.Shaper, gs []text.Glyph, at image.Point, col color.NRGBA) {
	if len(gs) == 0 {
		return
	}
	x := float32(at.X) + float32(gs[0].X)/64
	defer op.Affine(f32.AffineId().Offset(f32.Pt(x, float32(at.Y)))).Push(gtx.Ops).Pop()
	paint.FillShape(gtx.Ops, col, clip.Outline{Path: sh.Shape(gs)}.Op())
	if call := sh.Bitmaps(gs); call != (op.CallOp{}) {
		call.Add(gtx.Ops)
	}
}

// drawNumber draws line number n, right-aligned in the gutter, at row.
func (v *sourceText) drawNumber(gtx layout.Context, sh *text.Shaper, n, row int) {
	digits := strconv.Itoa(n)
	var gs [20]text.Glyph
	x := fixed.Int26_6(0)
	for i := range len(digits) {
		g := v.digits[digits[i]-'0']
		g.X = x
		x += g.Advance
		gs[i] = g
	}
	left := v.gutter - v.metrics.gap - x.Ceil()
	v.drawRow(gtx, sh, gs[:len(digits)], image.Pt(left, row*v.rowH+v.base), uiPalette.LineNumber)
}

// drawSelection highlights the part of a row's clusters within [from, to).
// newline also highlights the line break after them.
func (v *sourceText) drawSelection(gtx layout.Context, cs []sourceCluster, row, from, to int, newline bool) {
	x0, x1 := fixed.Int26_6(-1), fixed.Int26_6(0)
	rowRight := fixed.Int26_6(0)
	for _, c := range cs {
		rowRight = max(rowRight, c.x1)
		if c.end <= from || c.start >= to {
			continue
		}
		if x0 < 0 || c.x0 < x0 {
			x0 = c.x0
		}
		x1 = max(x1, c.x1)
	}
	if newline {
		if x0 < 0 {
			x0 = rowRight
		}
		x1 = max(x1, rowRight) + v.digits[0].Advance
	}
	if x0 < 0 || x1 <= x0 {
		return
	}
	col := uiPalette.Accent
	col.A = 0x60
	paint.FillShape(gtx.Ops, col, clip.Rect(image.Rect(v.gutter+x0.Floor(), row*v.rowH, v.gutter+x1.Ceil(), (row+1)*v.rowH)).Op())
}

// offsetAt returns the byte offset in the text of the character boundary
// nearest to position pos in the widget.
func (v *sourceText) offsetAt(sh *text.Shaper, pos image.Point) int {
	if len(v.rowsBefore) == 0 || v.rowH == 0 {
		return 0
	}
	rows := v.rowsBefore[len(v.lines)]
	row := pos.Y / v.rowH
	if pos.Y < 0 {
		row = 0
	}
	row = min(row, rows-1)
	i := v.lineOfRow(row)
	ln := v.lines[i]
	gs := v.shape(sh, ln)
	start := ln.start
	for r := v.rowsBefore[i]; ; r++ {
		end := rowEnd(gs)
		cs := v.rowClusters(gs[:end], start)
		if len(cs) > 0 {
			start = cs[len(cs)-1].end
		}
		gs = gs[end:]
		if r < row && len(gs) > 0 {
			continue
		}
		return nearestBoundary(cs, fixed.I(pos.X-v.gutter), ln.start)
	}
}

// nearestBoundary returns the start or end offset of the cluster in cs whose
// edge is nearest to x, or fallback if there are none. Of several at the same
// place it returns the last, so that the end of a row lies past its trailing
// space, which the shaper gives no width.
func nearestBoundary(cs []sourceCluster, x fixed.Int26_6, fallback int) int {
	best, dist := fallback, fixed.Int26_6(-1)
	try := func(off int, edge fixed.Int26_6) {
		if d := max(edge-x, x-edge); dist < 0 || d <= dist {
			best, dist = off, d
		}
	}
	for _, c := range cs {
		first, last := c.x0, c.x1
		if c.rtl {
			first, last = last, first
		}
		try(c.start, first)
		try(c.end, last)
	}
	return best
}

// wordAt returns the byte range of the word, run of spaces, or run of
// punctuation around offset off, within its line.
func (v *sourceText) wordAt(off int) (start, end int) {
	class := func(r rune) int {
		switch {
		case r == '\n':
			return 0
		case unicode.IsSpace(r):
			return 1
		case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r):
			return 2
		default:
			return 3
		}
	}
	start, end = off, off
	r, _ := utf8.DecodeRuneInString(v.text[off:])
	prev, _ := utf8.DecodeLastRuneInString(v.text[:off])
	want := class(r)
	// Between two runs, or at the end of a line, prefer the word before.
	if off == len(v.text) || want == 0 || (want != 2 && off > 0 && class(prev) == 2) {
		if off == 0 {
			return off, off
		}
		want = class(prev)
	}
	if want == 0 {
		return off, off
	}
	for start > 0 {
		r, n := utf8.DecodeLastRuneInString(v.text[:start])
		if class(r) != want {
			break
		}
		start -= n
	}
	for end < len(v.text) {
		r, n := utf8.DecodeRuneInString(v.text[end:])
		if class(r) != want {
			break
		}
		end += n
	}
	return start, end
}

// selected returns the selected text.
func (v *sourceText) selected() string {
	return v.text[min(v.anchor, v.head):max(v.anchor, v.head)]
}

// handleInput handles selecting with the pointer (dragging, Shift+click, and
// double or triple clicks for a word or line), and the select-all and copy
// shortcuts. It runs before setText and measure, since the pointer was over the
// text as laid out last frame.
func (v *sourceText) handleInput(gtx layout.Context, sh *text.Shaper) {
	for {
		ev, ok := v.click.Update(gtx.Source)
		if !ok {
			break
		}
		mousePress := ev.Kind == gesture.KindPress && ev.Source == pointer.Mouse
		tap := ev.Kind == gesture.KindClick && ev.Source != pointer.Mouse
		if !mousePress && !tap {
			continue
		}
		gtx.Execute(key.FocusCmd{Tag: v})
		off := v.offsetAt(sh, ev.Position)
		v.dragging = mousePress && ev.NumClicks < 2
		switch {
		case ev.Modifiers == key.ModShift:
			v.head = off
		case ev.NumClicks == 2:
			v.anchor, v.head = v.wordAt(off)
		case ev.NumClicks >= 3:
			ln := v.lines[sort.Search(len(v.lines)-1, func(i int) bool { return v.lines[i].end >= off })]
			v.anchor, v.head = ln.start, ln.end
		default:
			v.anchor, v.head = off, off
		}
	}
	for {
		ev, ok := v.drag.Update(gtx.Metric, gtx.Source, gesture.Both)
		if !ok {
			break
		}
		if !v.dragging || ev.Source != pointer.Mouse {
			continue
		}
		switch ev.Kind {
		case pointer.Drag, pointer.Release:
			v.head = v.offsetAt(sh, ev.Position.Round())
		}
		if ev.Kind == pointer.Release || ev.Kind == pointer.Cancel {
			v.dragging = false
		}
	}
	for {
		ev, ok := gtx.Event(
			key.FocusFilter{Target: v},
			key.Filter{Focus: v, Name: "C", Required: key.ModShortcut},
			key.Filter{Focus: v, Name: "A", Required: key.ModShortcut},
		)
		if !ok {
			break
		}
		switch ev := ev.(type) {
		case key.FocusEvent:
			v.focused = ev.Focus
		case key.Event:
			if ev.State != key.Press {
				continue
			}
			switch ev.Name {
			case "A":
				v.anchor, v.head = 0, len(v.text)
			case "C":
				if s := v.selected(); s != "" {
					gtx.Execute(clipboard.WriteCmd{Type: "application/text", Data: io.NopCloser(strings.NewReader(s))})
				}
			}
		}
	}
}
