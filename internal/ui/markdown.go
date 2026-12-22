package ui

import (
	"fmt"
	"image"
	"image/color"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
	"golang.org/x/image/math/fixed"

	"github.com/esu-rs/ace/internal/ui/fonts"
)

type mdBlockKind uint8

const (
	mdBlockParagraph mdBlockKind = iota
	mdBlockHeading
	mdBlockCode
	mdBlockQuote
	mdBlockList
	mdBlockTable
	mdBlockRule
)

const (
	// mdTabWidth is the tab stop width used when rendering code.
	mdTabWidth = 4
	// maxListDepth is the deepest list nesting level; more deeply indented
	// items render at this level.
	maxListDepth = 4
	// maxQuoteDepth is the deepest blockquote nesting level; quote markers
	// beyond it are dropped and their content renders at this level.
	maxQuoteDepth = 4
	// maxInlineNesting bounds nested emphasis, strikethrough, link labels, and
	// image descriptions; delimiters nested deeper render as plain text.
	maxInlineNesting = 16
	// maxMDImageHeight caps the rendered height of a Markdown image.
	maxMDImageHeight = unit.Dp(480)
	// maxTableCols and maxTableCells bound a pipe table rendered as a grid,
	// which lays out every cell when it is first shown and whenever its width
	// changes; a larger table renders as its source lines in a code block
	// instead, so no content is lost.
	maxTableCols  = 64
	maxTableCells = 5000
)

type mdDoc struct {
	Blocks []mdBlock
}

type mdBlock struct {
	Kind       mdBlockKind
	Level      int          // 1..6 for headings
	Spans      []mdSpan     // paragraph or heading spans
	CodeLang   string       // optional fenced code info string
	CodeText   string       // verbatim code block content
	Quote      []mdBlock    // nested blocks inside a blockquote
	ListItems  []mdListItem // items in a contiguous list block
	TableHead  [][]mdSpan   // table header cells
	TableRows  [][][]mdSpan // table body rows -> cells -> spans
	TableAlign []text.Alignment
	tableRows  *rowCache // measured body rows; set by parseMarkdownCached
}

type mdListItem struct {
	Depth   int // 0..maxListDepth nesting depth
	Ordered bool
	Number  int // displayed number: a list's first item sets the start, later items count up
	Task    int // 0 = normal bullet/number, 1 = unchecked [ ], 2 = checked [x]
	Spans   []mdSpan
}

type mdSpan struct {
	Text   string
	Bold   bool
	Italic bool
	Code   bool
	Strike bool
	Link   bool
	URL    string // link destination when Link is set
	Title  string // optional link or image title
	Image  bool   // inline image; Text holds its alt text
	Src    string // image destination when Image is set
	Muted  bool   // secondary text added at render time (link destinations, image errors)
}

// MarkdownImage is the state of a local Markdown image, as reported by the
// mdThemeOpts.Image hook.
type MarkdownImage struct {
	Ready  bool
	Failed bool
	Err    string
	Op     paint.ImageOp
	Size   image.Point // pixel size of Op
}

// cachedMarkdown is a parsed Markdown text and the measured sizes of its
// blocks.
type cachedMarkdown struct {
	raw string
	doc mdDoc
	// sizes holds each block's size when last laid out as layout describes;
	// zero means not measured yet.
	sizes  []image.Point
	layout mdLayoutKey
}

// mdLayoutKey holds everything besides the text that block sizes depend on.
type mdLayoutKey struct {
	minW, maxW int
	size       unit.Sp
	metric     unit.Metric
}

type mdThemeOpts struct {
	BaseSize  unit.Sp
	TextColor color.NRGBA
	MutedCol  color.NRGBA
	CodeBg    color.NRGBA

	// OpenLink, when non-nil, makes links whose URL scheme is http, https,
	// or mailto clickable and is called with the destination when one is
	// clicked. Such a link is followed by the site it leads to, in muted text,
	// unless its label names it (see linkTarget). Other links render styled
	// but inert, followed by their URL when it differs from the label.
	OpenLink func(url string)
	// Image, when non-nil, resolves local image destinations (relative or
	// absolute paths and file: URLs), passed as written in the Markdown
	// except that backslash escapes are resolved. It is called every frame
	// the image is laid out, so it must be cheap; it owns path resolution,
	// access checks, decoding, caching, and invalidating the window once a
	// pending image is ready. Images with any other scheme, or starting with
	// two slashes or backslashes in any mix, never reach the hook.
	Image func(dest string) MarkdownImage
}

func defaultMDTheme() mdThemeOpts {
	return mdThemeOpts{
		BaseSize:  bodyTextSize,
		TextColor: uiPalette.Text,
		MutedCol:  uiPalette.TextMuted,
		CodeBg:    uiPalette.CardAlt,
	}
}

// linkClickable reports whether a link to url gets a click target.
func (o mdThemeOpts) linkClickable(url string) bool {
	if o.OpenLink == nil {
		return false
	}
	switch mdURLScheme(url) {
	case "http", "https", "mailto":
		return true
	}
	return false
}

// mdURLScheme returns the lowercase URI scheme of dest, or "" when it has
// none. A single letter before the colon is a Windows drive letter
// (C:\img.png), not a scheme.
func mdURLScheme(dest string) string {
	dest = strings.TrimSpace(dest)
	colon := strings.IndexByte(dest, ':')
	if colon < 2 {
		return ""
	}
	for i := 0; i < colon; i++ {
		c := dest[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return ""
		}
	}
	return strings.ToLower(dest[:colon])
}

// hasDualSlashPrefix reports whether s starts with any two-character pair of
// forward or back slashes (//, \\, /\, or \/).
func hasDualSlashPrefix(s string) bool {
	return len(s) >= 2 && (s[0] == '/' || s[0] == '\\') && (s[1] == '/' || s[1] == '\\')
}

// isRemoteImageSource reports whether an image destination must not be
// handed to the local image hook: any control character, any scheme other than
// local file:, remote/UNC file: URLs (file://host/..., file://///...,
// file:/\..., and percent-encoded equivalents), and network-path references
// starting with two slashes or backslashes in any mix (//, \\, /\, or \/, all
// UNC paths on Windows).
func isRemoteImageSource(dest string) bool {
	dest = strings.TrimSpace(dest)
	for i := 0; i < len(dest); i++ {
		if dest[i] < 0x20 || dest[i] == 0x7f {
			return true
		}
	}
	if hasDualSlashPrefix(dest) {
		return true
	}
	scheme := mdURLScheme(dest)
	if scheme == "" {
		return false
	}
	if scheme != "file" {
		return true
	}
	rest := dest[len("file:"):]
	// Reject file: UNC/remote authorities and mixed slash prefixes:
	// - file://host/... where host is neither empty nor localhost
	// - file://///... (4+ slashes after file:, leaving //host/... path)
	// - file:\\..., file:/\..., file:\/..., file:///\\..., and percent-encoded forms
	if hasDualSlashPrefix(rest) {
		if rest[0] != '/' || rest[1] != '/' {
			return true
		}
		afterSlashes := rest[2:]
		endAuth := strings.IndexAny(afterSlashes, `/\?#`)
		auth := afterSlashes
		pathPart := ""
		if endAuth >= 0 {
			auth = afterSlashes[:endAuth]
			pathPart = afterSlashes[endAuth:]
		}
		if auth != "" && !strings.EqualFold(auth, "localhost") {
			return true
		}
		if len(pathPart) >= 1 && pathPart[0] == '\\' {
			return true
		}
		if hasDualSlashPrefix(pathPart) {
			return true
		}
		if decoded, err := url.PathUnescape(pathPart); err == nil {
			trimmed := strings.TrimPrefix(decoded, "/")
			if hasDualSlashPrefix(decoded) || hasDualSlashPrefix(trimmed) {
				return true
			}
		}
		return false
	}
	if decoded, err := url.PathUnescape(rest); err == nil {
		trimmed := strings.TrimPrefix(decoded, "/")
		if hasDualSlashPrefix(decoded) || hasDualSlashPrefix(trimmed) {
			return true
		}
	}
	return false
}

func (a *App) parseMarkdownCached(key, raw string) *cachedMarkdown {
	if a.mdCache == nil {
		a.mdCache = make(map[string]*cachedMarkdown)
	}
	if key != "" {
		if entry, ok := a.mdCache[key]; ok && entry.raw == raw {
			return entry
		}
	}
	entry := &cachedMarkdown{raw: raw, doc: parseMarkdown(raw)}
	addRowCaches(entry.doc.Blocks)
	entry.sizes = make([]image.Point, len(entry.doc.Blocks))
	if key != "" {
		if len(a.mdCache) >= 512 {
			clear(a.mdCache)
		}
		a.mdCache[key] = entry
	}
	return entry
}

// addRowCaches gives every table in blocks a cache for its rows.
func addRowCaches(blocks []mdBlock) {
	for i := range blocks {
		if blocks[i].Kind == mdBlockTable {
			blocks[i].tableRows = &rowCache{}
		}
		addRowCaches(blocks[i].Quote)
	}
}

// hasImage reports whether b shows an image, whose size can change once it
// has loaded.
func (b mdBlock) hasImage() bool {
	image := func(sp mdSpan) bool { return sp.Image }
	if slices.ContainsFunc(b.Spans, image) || slices.ContainsFunc(b.Quote, mdBlock.hasImage) {
		return true
	}
	for _, it := range b.ListItems {
		if slices.ContainsFunc(it.Spans, image) {
			return true
		}
	}
	for _, cell := range b.TableHead {
		if slices.ContainsFunc(cell, image) {
			return true
		}
	}
	return slices.ContainsFunc(b.TableRows, rowHasImage)
}

// rowHasImage reports whether a table row shows an image.
func rowHasImage(row [][]mdSpan) bool {
	return slices.ContainsFunc(row, func(cell []mdSpan) bool {
		return slices.ContainsFunc(cell, func(sp mdSpan) bool { return sp.Image })
	})
}

// layoutMarkdown renders the Markdown subset parseMarkdown recognizes using
// standard gioui.org packages: ATX headings; paragraphs with hard line
// breaks; emphasis, strong, strikethrough, and inline code; inline links with
// optional titles, <scheme:...> and <email> autolinks, and inline images;
// fenced code blocks with a copy button; ordered, unordered, and task lists
// nested up to maxListDepth; blockquotes nested up to maxQuoteDepth; GFM pipe
// tables with column alignment; and thematic breaks. Setext headings,
// indented code blocks, reference links, raw HTML, and footnotes are not
// recognized and render as plain text.
func (a *App) layoutMarkdown(gtx layout.Context, cacheKey, src string, opts mdThemeOpts) layout.Dimensions {
	if strings.TrimSpace(src) == "" {
		return layout.Dimensions{}
	}
	if opts.BaseSize <= 0 {
		opts.BaseSize = bodyTextSize
	}
	if opts.TextColor.A == 0 {
		opts.TextColor = uiPalette.Text
	}
	if opts.MutedCol.A == 0 {
		opts.MutedCol = uiPalette.TextMuted
	}
	if opts.CodeBg.A == 0 {
		opts.CodeBg = uiPalette.CardAlt
	}

	md := a.parseMarkdownCached(cacheKey, src)
	blocks := md.doc.Blocks
	if len(blocks) == 0 {
		return layout.Dimensions{}
	}
	lk := mdLayoutKey{minW: gtx.Constraints.Min.X, maxW: gtx.Constraints.Max.X, size: opts.BaseSize, metric: gtx.Metric}
	if md.layout != lk {
		md.layout = lk
		clear(md.sizes)
	}
	gapAbove := func(i int) int {
		switch {
		case i == 0:
			return 0
		case blocks[i].Kind == mdBlockHeading:
			return gtx.Dp(unit.Dp(12))
		default:
			return gtx.Dp(unit.Dp(8))
		}
	}
	total := 0
	for i, sz := range md.sizes {
		total += gapAbove(i) + sz.Y
	}

	// A block out of view keeps its place without being laid out, so that a
	// long text costs no more per frame than what shows of it.
	outer := a.view
	defer a.withView(outer)()
	size := image.Point{X: gtx.Constraints.Min.X}
	bgtx := gtx
	bgtx.Constraints.Min.Y = 0
	for i, b := range blocks {
		size.Y += gapAbove(i)
		dims := layout.Dimensions{Size: md.sizes[i]}
		view := outer.child(size.Y, total, dims.Size.Y)
		lo, hi := view.span(dims.Size.Y)
		if dims.Size.Y == 0 || lo < hi || b.hasImage() {
			a.view = &view
			off := op.Offset(image.Pt(0, size.Y)).Push(gtx.Ops)
			dims = a.layoutMDBlock(bgtx, fmt.Sprintf("%s:b%d", cacheKey, i), b, opts)
			off.Pop()
			md.sizes[i] = dims.Size
		}
		if outer != nil {
			outer.used = outer.used || view.used
		}
		size.X = max(size.X, dims.Size.X)
		size.Y += dims.Size.Y
	}
	return layout.Dimensions{Size: gtx.Constraints.Constrain(size)}
}

func (a *App) layoutMDBlock(gtx layout.Context, blockKey string, b mdBlock, opts mdThemeOpts) layout.Dimensions {
	switch b.Kind {
	case mdBlockHeading:
		var sz unit.Sp
		col := opts.TextColor
		switch b.Level {
		case 1:
			sz = opts.BaseSize * 1.34
		case 2:
			sz = opts.BaseSize * 1.18
		case 3:
			sz = opts.BaseSize * 1.08
		case 4, 5:
			sz = opts.BaseSize
		default:
			sz = opts.BaseSize * 0.95
			col = opts.MutedCol
		}
		headSpans := make([]mdSpan, len(b.Spans))
		for i, sp := range b.Spans {
			sp.Bold = true
			headSpans[i] = sp
		}
		if b.Level <= 2 {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutMDText(gtx, blockKey, headSpans, sz, col, opts, text.Start)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if b.Level != 1 {
						return layout.Dimensions{}
					}
					return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, drawDividerH)
				}),
			)
		}
		return a.layoutMDText(gtx, blockKey, headSpans, sz, col, opts, text.Start)

	case mdBlockParagraph:
		return a.layoutMDText(gtx, blockKey, b.Spans, opts.BaseSize, opts.TextColor, opts, text.Start)

	case mdBlockRule:
		return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4)}.Layout(gtx, drawDividerH)

	case mdBlockCode:
		return a.layoutMDCodeBlock(gtx, blockKey, b, opts)

	case mdBlockQuote:
		quoteOpts := opts
		quoteOpts.TextColor = opts.MutedCol
		return layout.Stack{}.Layout(gtx,
			layout.Expanded(func(gtx layout.Context) layout.Dimensions {
				wPx, hPx := gtx.Constraints.Min.X, gtx.Constraints.Min.Y
				if wPx <= 0 || hPx <= 0 {
					return layout.Dimensions{Size: gtx.Constraints.Min}
				}
				rr := clip.UniformRRect(image.Rect(0, 0, wPx, hPx), gtx.Dp(unit.Dp(5)))
				paint.FillShape(gtx.Ops, opts.CodeBg, rr.Op(gtx.Ops))
				barW := gtx.Dp(unit.Dp(3.5))
				if barW < 3 {
					barW = 3
				}
				barClip := rr.Push(gtx.Ops)
				fillRect(gtx, image.Pt(barW, hPx), uiPalette.Accent)
				barClip.Pop()
				return layout.Dimensions{Size: gtx.Constraints.Min}
			}),
			layout.Stacked(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(7), Bottom: unit.Dp(7), Left: unit.Dp(13), Right: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					rows := make([]layout.FlexChild, 0, len(b.Quote)*2)
					for qi, qb := range b.Quote {
						qIdx, qBlk := qi, qb
						if qi > 0 {
							rows = append(rows, layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout))
						}
						rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.layoutMDBlock(gtx, fmt.Sprintf("%s:q%d", blockKey, qIdx), qBlk, quoteOpts)
						}))
					}
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
				})
			}),
		)

	case mdBlockList:
		rows := make([]layout.FlexChild, 0, len(b.ListItems)*2)
		for li, item := range b.ListItems {
			it := item
			itemKey := fmt.Sprintf("%s:li%d", blockKey, li)
			if li > 0 {
				rows = append(rows, layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout))
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				indentDp := unit.Dp(it.Depth * 18)
				return layout.Inset{Left: indentDp}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Start}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.layoutMDListMarker(gtx, it, opts)
						}),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return a.layoutMDText(gtx, itemKey, it.Spans, opts.BaseSize, opts.TextColor, opts, text.Start)
						}),
					)
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)

	case mdBlockTable:
		return a.layoutMDTable(gtx, blockKey, b, opts)
	}
	return layout.Dimensions{}
}

func (a *App) layoutMDListMarker(gtx layout.Context, it mdListItem, opts mdThemeOpts) layout.Dimensions {
	if it.Task > 0 {
		checked := it.Task == 2
		col := opts.MutedCol
		if checked {
			col = uiPalette.Good
		}
		return layout.Inset{Top: unit.Dp(3), Right: unit.Dp(7)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return drawCheckboxIcon(gtx, checked, col)
		})
	}
	if it.Ordered {
		lbl := material.Body2(a.th, fmt.Sprintf("%d.", it.Number))
		lbl.TextSize = opts.BaseSize
		lbl.Font.Weight = font.SemiBold
		lbl.Color = opts.MutedCol
		return layout.Inset{Right: unit.Dp(7)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			minW := gtx.Dp(unit.Dp(18))
			if gtx.Constraints.Min.X < minW && minW <= gtx.Constraints.Max.X {
				gtx.Constraints.Min.X = minW
			}
			return lbl.Layout(gtx)
		})
	}
	marker := "•"
	if it.Depth == 1 {
		marker = "–"
	} else if it.Depth >= 2 {
		// Use vector square at depth >= 2 so we never rely on non-Plex glyphs.
		sz := gtx.Dp(unit.Dp(5))
		if sz < 4 {
			sz = 4
		}
		topOff := gtx.Sp(opts.BaseSize)/2 - sz/2 + gtx.Dp(unit.Dp(2))
		if topOff < 0 {
			topOff = 0
		}
		boxW := gtx.Dp(unit.Dp(16))
		off := op.Offset(image.Pt(boxW/4, topOff)).Push(gtx.Ops)
		fillRect(gtx, image.Pt(sz, sz), opts.MutedCol)
		off.Pop()
		return layout.Dimensions{Size: image.Pt(boxW, topOff+sz)}
	}
	lbl := material.Body2(a.th, marker)
	lbl.TextSize = opts.BaseSize
	lbl.Font.Weight = font.Bold
	lbl.Color = opts.MutedCol
	return layout.Inset{Right: unit.Dp(7)}.Layout(gtx, lbl.Layout)
}

// expandTabs replaces every tab in s with spaces up to the next multiple of
// tabWidth columns (a tabWidth below 1 counts as 1). Each rune occupies one
// column, columns restart after '\n' and '\r', and all other bytes,
// including invalid UTF-8, are copied unchanged.
func expandTabs(s string, tabWidth int) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	tabWidth = max(tabWidth, 1)
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	col := 0
	for i := 0; i < len(s); {
		_, size := utf8.DecodeRuneInString(s[i:])
		switch s[i] {
		case '\t':
			n := tabWidth - col%tabWidth
			for range n {
				sb.WriteByte(' ')
			}
			col += n
		case '\n', '\r':
			sb.WriteByte(s[i])
			col = 0
		default:
			sb.WriteString(s[i : i+size])
			col++
		}
		i += size
	}
	return sb.String()
}

// layoutMDCodeBlock renders a code block, with line numbers, in the full width
// available. Its language and copy button sit above the code.
func (a *App) layoutMDCodeBlock(gtx layout.Context, blockKey string, b mdBlock, opts mdThemeOpts) layout.Dimensions {
	key := "mdcode:" + blockKey
	cpClk := a.copyClick(key)
	if cpClk.Clicked(gtx) {
		copyToClipboard(gtx, b.CodeText)
	}
	gtx.Constraints.Min.X = gtx.Constraints.Max.X
	return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(9), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(5)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							if b.CodeLang == "" {
								return layout.Dimensions{}
							}
							lbl := material.Caption(a.th, b.CodeLang)
							lbl.Font.Typeface = fonts.MonoTypeface
							lbl.Font.Weight = font.SemiBold
							lbl.TextSize = unit.Sp(12.5)
							lbl.Color = opts.MutedCol
							return lbl.Layout(gtx)
						}),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return drawActionButton(gtx, a.th, cpClk, "Copy", uiPalette.TextMuted, uiPalette.Card)
						}),
					)
				})
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutSource(gtx, key, b.CodeText, codeStyle(max(opts.BaseSize*0.86, minCodeTextSize)))
			}),
		)
	})
}

func (a *App) layoutMDTable(gtx layout.Context, blockKey string, b mdBlock, opts mdThemeOpts) layout.Dimensions {
	numCols := len(b.TableHead)
	if numCols == 0 {
		return layout.Dimensions{}
	}
	cellSize := opts.BaseSize * 0.90
	colAlign := func(c int) text.Alignment {
		if c < len(b.TableAlign) {
			return b.TableAlign[c]
		}
		return text.Start
	}

	var rows []layout.FlexChild
	if len(b.TableHead) > 0 {
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			cols := make([]layout.FlexChild, numCols)
			for ci := 0; ci < numCols; ci++ {
				colIdx := ci
				var cellSpans []mdSpan
				if colIdx < len(b.TableHead) {
					cellSpans = make([]mdSpan, len(b.TableHead[colIdx]))
					for si, sp := range b.TableHead[colIdx] {
						sp.Bold = true
						cellSpans[si] = sp
					}
				}
				cellKey := fmt.Sprintf("%s:h%d", blockKey, colIdx)
				cols[ci] = layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return layout.UniformInset(unit.Dp(6)).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return a.layoutMDText(gtx, cellKey, cellSpans, cellSize, uiPalette.Accent, opts, colAlign(colIdx))
					})
				})
			}
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Start}.Layout(gtx, cols...)
		}))
		rows = append(rows, layout.Rigid(drawDividerH))
	}

	rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		volatile := func(i int) bool { return rowHasImage(b.TableRows[i]) }
		return a.layoutRows(gtx, b.tableRows, len(b.TableRows), cellSize, volatile, func(gtx layout.Context, rIdx int) layout.Dimensions {
			rCells := b.TableRows[rIdx]
			return layout.Stack{}.Layout(gtx,
				layout.Expanded(func(gtx layout.Context) layout.Dimensions {
					if rIdx%2 == 1 {
						fillRect(gtx, gtx.Constraints.Min, opts.CodeBg)
					}
					return layout.Dimensions{Size: gtx.Constraints.Min}
				}),
				layout.Stacked(func(gtx layout.Context) layout.Dimensions {
					cols := make([]layout.FlexChild, numCols)
					for ci := range numCols {
						var cellSpans []mdSpan
						if ci < len(rCells) {
							cellSpans = rCells[ci]
						}
						cellKey := fmt.Sprintf("%s:r%d:c%d", blockKey, rIdx, ci)
						cols[ci] = layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.UniformInset(unit.Dp(6)).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
								return a.layoutMDText(gtx, cellKey, cellSpans, cellSize, opts.TextColor, opts, colAlign(ci))
							})
						})
					}
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Start}.Layout(gtx, cols...)
				}),
			)
		})
	}))

	return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(4), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// --- Images and links ---

// soleImage returns the image span when spans hold exactly one image and
// otherwise only whitespace.
func soleImage(spans []mdSpan) (mdSpan, bool) {
	var img mdSpan
	found := false
	for _, sp := range spans {
		if sp.Image {
			if found {
				return mdSpan{}, false
			}
			img, found = sp, true
			continue
		}
		if strings.TrimSpace(sp.Text) != "" {
			return mdSpan{}, false
		}
	}
	return img, found
}

// layoutMDText lays out a paragraph-like run of spans. An image alone in the
// run renders as an image block in its place; otherwise images render inline
// as alt-text chips and their image blocks follow the text, in order.
func (a *App) layoutMDText(gtx layout.Context, key string, spans []mdSpan, baseSize unit.Sp, baseCol color.NRGBA, opts mdThemeOpts, align text.Alignment) layout.Dimensions {
	if img, ok := soleImage(spans); ok {
		return a.layoutMDImage(gtx, key+":img0", img, opts)
	}
	var images []mdSpan
	for _, sp := range spans {
		if sp.Image {
			images = append(images, sp)
		}
	}
	if len(images) == 0 {
		return a.layoutRichSpans(gtx, key, spans, baseSize, baseCol, opts, align)
	}
	children := make([]layout.FlexChild, 0, 1+2*len(images))
	children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		return a.layoutRichSpans(gtx, key, spans, baseSize, baseCol, opts, align)
	}))
	for i, img := range images {
		imgKey, sp := fmt.Sprintf("%s:img%d", key, i), img
		children = append(children,
			layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutMDImage(gtx, imgKey, sp, opts)
			}),
		)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
}

func imageAltLabel(sp mdSpan) string {
	alt := strings.TrimSpace(sp.Text)
	if alt == "" {
		alt = "image"
	}
	return "[image: " + alt + "]"
}

// resolveMDImage decides how an image span renders. It returns fallback
// text spans when the image cannot be drawn: remote images, which are never
// fetched, render as their alt text and URL, and local images without a
// hook, or whose loading failed, render as their alt text and the error.
// Otherwise it returns the hook's state, which is either ready or pending.
func resolveMDImage(sp mdSpan, opts mdThemeOpts) (MarkdownImage, []mdSpan) {
	alt := mdSpan{Text: imageAltLabel(sp), Link: sp.Link, URL: sp.URL}
	if isRemoteImageSource(sp.Src) {
		if sp.Link && sp.URL != "" && sp.URL == sp.Src {
			return MarkdownImage{}, []mdSpan{{Text: imageAltLabel(sp)}, {Text: " "}, {Text: sp.Src, Link: true, URL: sp.Src}}
		}
		return MarkdownImage{}, []mdSpan{alt, {Text: " "}, {Text: sp.Src, Link: true, URL: sp.Src}}
	}
	if opts.Image == nil {
		return MarkdownImage{}, []mdSpan{alt}
	}
	img := opts.Image(sp.Src)
	if img.Failed || (img.Ready && (img.Size.X <= 0 || img.Size.Y <= 0)) {
		if img.Err == "" {
			return img, []mdSpan{alt}
		}
		return img, []mdSpan{alt, {Text: " " + img.Err, Muted: true}}
	}
	return img, nil
}

// layoutMDImage renders one image block: the image itself, a placeholder
// while it loads, or the fallback text from resolveMDImage.
func (a *App) layoutMDImage(gtx layout.Context, key string, sp mdSpan, opts mdThemeOpts) layout.Dimensions {
	img, fallback := resolveMDImage(sp, opts)
	if fallback != nil {
		return a.layoutRichSpans(gtx, key, fallback, opts.BaseSize, opts.TextColor, opts, text.Start)
	}
	if !img.Ready {
		return fillRoundedCard(gtx, opts.CodeBg, uiPalette.Border, unit.Dp(5), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, "Loading image…")
			lbl.Color = opts.MutedCol
			return lbl.Layout(gtx)
		})
	}

	size := mdImageDisplaySize(img.Size, gtx.Constraints.Max.X, gtx.Dp(maxMDImageHeight))
	if size.X <= 0 || size.Y <= 0 {
		return layout.Dimensions{}
	}
	draw := func(gtx layout.Context) layout.Dimensions {
		area := clip.Rect{Max: size}.Push(gtx.Ops)
		scale := f32.Pt(float32(size.X)/float32(img.Size.X), float32(size.Y)/float32(img.Size.Y))
		tr := op.Affine(f32.AffineId().Scale(f32.Point{}, scale)).Push(gtx.Ops)
		img.Op.Add(gtx.Ops)
		paint.PaintOp{}.Add(gtx.Ops)
		tr.Pop()
		area.Pop()
		return layout.Dimensions{Size: size}
	}
	if !sp.Link || !opts.linkClickable(sp.URL) {
		return draw(gtx)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.layoutMDLinkArea(gtx, "mdlink:"+key, sp.URL, opts, draw)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			site := []mdSpan{{Text: "Links to " + linkTarget(sp.URL, ""), Muted: true}}
			return a.layoutRichSpans(gtx, key+":site", site, opts.BaseSize*0.9, opts.TextColor, opts, text.Start)
		}),
	)
}

// mdImageDisplaySize scales a natural pixel size down to fit within maxW by
// maxH while preserving the aspect ratio; it never scales up.
func mdImageDisplaySize(natural image.Point, maxW, maxH int) image.Point {
	if natural.X <= 0 || natural.Y <= 0 || maxW <= 0 || maxH <= 0 {
		return image.Point{}
	}
	scale := min(1, float64(maxW)/float64(natural.X), float64(maxH)/float64(natural.Y))
	w := max(1, int(float64(natural.X)*scale+0.5))
	h := max(1, int(float64(natural.Y)*scale+0.5))
	return image.Pt(min(w, maxW), min(h, maxH))
}

// layoutMDLinkArea lays out w as a click target that passes url to
// opts.OpenLink, showing the pointer cursor over it.
func (a *App) layoutMDLinkArea(gtx layout.Context, clickKey, url string, opts mdThemeOpts, w layout.Widget) layout.Dimensions {
	clk := a.copyClick(clickKey)
	if clk.Clicked(gtx) && opts.OpenLink != nil {
		opts.OpenLink(url)
	}
	return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		pointer.CursorPointer.Add(gtx.Ops)
		return w(gtx)
	})
}

// prepareRichSpans expands tabs in inline code, gives image chips without
// alt text a label, and appends in muted text where each link leads when its
// label does not say so: the site of a clickable link, and the whole
// destination of any other.
func prepareRichSpans(spans []mdSpan, opts mdThemeOpts) []mdSpan {
	out := make([]mdSpan, 0, len(spans)+1)
	var label strings.Builder
	for i, sp := range spans {
		if sp.Code {
			sp.Text = expandTabs(sp.Text, mdTabWidth)
		}
		if sp.Image && strings.TrimSpace(sp.Text) == "" {
			sp.Text = "image"
		}
		out = append(out, sp)
		if !sp.Link || sp.Image {
			continue
		}
		label.WriteString(sp.Text)
		if i+1 < len(spans) && spans[i+1].Link && !spans[i+1].Image && spans[i+1].URL == sp.URL {
			continue
		}
		lbl := strings.TrimSpace(label.String())
		label.Reset()
		target := sp.URL
		if opts.linkClickable(sp.URL) {
			target = linkTarget(sp.URL, lbl)
		} else if sp.URL == lbl || sp.URL == "mailto:"+lbl {
			target = ""
		}
		if target != "" {
			out = append(out, mdSpan{Text: " (" + target + ")", Muted: true})
		}
	}
	return out
}

// linkTarget returns the site that a clickable link opens, or its mail address,
// to show next to a label that names neither. It returns "" for a label that
// does. Characters that could pass for others, such as Cyrillic letters in a
// host name, are always shown, as escapes.
func linkTarget(dest, label string) string {
	target := linkSite(dest)
	if escaped := strings.Trim(strconv.QuoteToASCII(target), `"`); escaped != target {
		return escaped
	}
	if strings.EqualFold(strings.TrimPrefix(label, "mailto:"), target) {
		return ""
	}
	// A label like https://example.com@other.com names other.com, but does not
	// look like it.
	if !strings.Contains(label, "@") && (strings.EqualFold(linkSite(label), target) || strings.EqualFold(linkSite("https://"+label), target)) {
		return ""
	}
	return target
}

// linkSite returns the host of a web address, the address of a mailto link, or
// raw itself if it is neither.
func linkSite(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	switch {
	case err != nil:
		return raw
	case strings.EqualFold(u.Scheme, "mailto"):
		return u.Opaque
	case u.Host != "":
		return u.Host
	default:
		return raw
	}
}

// --- Multi-span rich text layout using gioui.org/text ---

type shapedPiece struct {
	span         mdSpan // style of the piece; Text holds only the shaped portion
	call         op.CallOp
	width        int
	trimmedWidth int
	height       int
	ascent       int
	descent      int
	padX         int
	complete     bool // the piece holds all of the text it was shaped from
}

// isPillSpan reports whether a span renders on a pill background (inline
// code and image chips).
func isPillSpan(sp mdSpan) bool {
	return sp.Code || sp.Image
}

func isSinglePlainSpan(spans []mdSpan) bool {
	if len(spans) != 1 {
		return false
	}
	sp := spans[0]
	return !sp.Code && !sp.Strike && !sp.Link && !sp.Image && !sp.Muted
}

func (a *App) layoutRichSpans(gtx layout.Context, key string, spans []mdSpan, baseSize unit.Sp, baseCol color.NRGBA, opts mdThemeOpts, align text.Alignment) layout.Dimensions {
	if len(spans) == 0 {
		return layout.Dimensions{}
	}
	spans = prepareRichSpans(spans, opts)
	// Fast path for single-style plain paragraphs/headings (preserves full UAX#14 paragraph shaping).
	if isSinglePlainSpan(spans) {
		sp := spans[0]
		f := font.Font{Typeface: fonts.SansTypeface, Weight: font.Normal}
		if sp.Bold {
			f.Weight = font.Bold
		}
		if sp.Italic {
			f.Style = font.Italic
		}
		colMacro := op.Record(gtx.Ops)
		paint.ColorOp{Color: baseCol}.Add(gtx.Ops)
		colMat := colMacro.Stop()
		return widget.Label{
			Alignment:       align,
			LineHeightScale: 1.32,
		}.Layout(gtx, a.th.Shaper, f, baseSize, sp.Text, colMat)
	}

	maxW := gtx.Constraints.Max.X
	if maxW <= 0 {
		return layout.Dimensions{}
	}
	lines := a.wrapRichSpans(gtx, spans, baseSize, baseCol, opts, maxW)

	defaultLineH := int(float32(gtx.Sp(baseSize)) * 1.35)
	if defaultLineH < 12 {
		defaultLineH = 12
	}
	codePadY := gtx.Dp(unit.Dp(1.5))

	var totalSize image.Point
	var firstBaseline int
	hasFirstBaseline := false
	linkIdx := 0

	for _, pieces := range lines {
		if len(pieces) == 0 {
			totalSize.Y += defaultLineH
			continue
		}
		maxAsc, maxDesc := 0, 0
		lineW := 0
		for _, p := range pieces {
			if p.ascent > maxAsc {
				maxAsc = p.ascent
			}
			if p.descent > maxDesc {
				maxDesc = p.descent
			}
			lineW += p.width + 2*p.padX
		}
		lineH := int(float32(maxAsc+maxDesc) * 1.18)
		if lineH < defaultLineH {
			lineH = defaultLineH
		}
		if !hasFirstBaseline {
			firstBaseline = totalSize.Y + maxAsc
			hasFirstBaseline = true
		}

		xOff := 0
		if lineW < maxW {
			switch align {
			case text.Middle:
				xOff = (maxW - lineW) / 2
			case text.End:
				xOff = maxW - lineW
			}
		}

		curX := xOff
		for _, p := range pieces {
			pieceTotalW := p.width + 2*p.padX
			yTop := totalSize.Y + (maxAsc - p.ascent)

			if isPillSpan(p.span) && pieceTotalW > 0 {
				pillRect := image.Rect(
					curX,
					yTop-codePadY,
					curX+pieceTotalW,
					yTop+p.ascent+p.descent+codePadY,
				)
				rr := clip.UniformRRect(pillRect, gtx.Dp(unit.Dp(4)))
				if p.span.Image {
					paint.FillShape(gtx.Ops, uiPalette.AccentSoft, rr.Op(gtx.Ops))
				} else {
					paint.FillShape(gtx.Ops, opts.CodeBg, rr.Op(gtx.Ops))
					paint.FillShape(gtx.Ops, uiPalette.Border, clip.Stroke{Path: rr.Path(gtx.Ops), Width: 1}.Op())
				}
			}

			glyphOff := op.Offset(image.Pt(curX+p.padX, yTop)).Push(gtx.Ops)
			p.call.Add(gtx.Ops)
			glyphOff.Pop()

			if p.span.Link && !p.span.Image && p.width > 0 {
				ulY := totalSize.Y + maxAsc + max(1, gtx.Dp(unit.Dp(1.5)))
				ulH := max(1, gtx.Dp(unit.Dp(1.2)))
				paint.FillShape(gtx.Ops, uiPalette.Accent, clip.Rect(image.Rect(curX+p.padX, ulY, curX+p.padX+p.width, ulY+ulH)).Op())
			}
			if p.span.Strike && p.width > 0 {
				stY := totalSize.Y + maxAsc - p.ascent/3
				stH := max(1, gtx.Dp(unit.Dp(1.2)))
				col := baseCol
				switch {
				case p.span.Link || p.span.Image:
					col = uiPalette.Accent
				case p.span.Muted:
					col = opts.MutedCol
				}
				paint.FillShape(gtx.Ops, col, clip.Rect(image.Rect(curX+p.padX, stY, curX+p.padX+p.width, stY+stH)).Op())
			}
			if p.span.Link && pieceTotalW > 0 && opts.linkClickable(p.span.URL) {
				area := image.Rect(curX, totalSize.Y, curX+pieceTotalW, totalSize.Y+lineH)
				a.layoutMDLinkHitArea(gtx, fmt.Sprintf("mdlink:%s:%d", key, linkIdx), p.span.URL, area, opts)
				linkIdx++
			}

			curX += pieceTotalW
		}

		if lineW > totalSize.X {
			totalSize.X = lineW
		}
		totalSize.Y += lineH
	}

	dims := layout.Dimensions{Size: gtx.Constraints.Constrain(totalSize)}
	if hasFirstBaseline {
		dims.Baseline = dims.Size.Y - firstBaseline
	}
	return dims
}

// layoutMDLinkHitArea places a link click target over area.
func (a *App) layoutMDLinkHitArea(gtx layout.Context, clickKey, url string, area image.Rectangle, opts mdThemeOpts) {
	off := op.Offset(area.Min).Push(gtx.Ops)
	hit := gtx
	hit.Constraints = layout.Exact(area.Size())
	a.layoutMDLinkArea(hit, clickKey, url, opts, func(gtx layout.Context) layout.Dimensions {
		return layout.Dimensions{Size: gtx.Constraints.Min}
	})
	off.Pop()
}

// wrapRichSpans breaks spans into visual lines at most maxW pixels wide
// (a single word or grapheme wider than maxW overflows). Each '\n' starts a
// new line; an empty logical line yields a nil entry. Leading spaces and
// tabs are dropped at the start of wrapped lines, except inside pills.
func (a *App) wrapRichSpans(gtx layout.Context, spans []mdSpan, baseSize unit.Sp, baseCol color.NRGBA, opts mdThemeOpts, maxW int) [][]shapedPiece {
	codePadX := gtx.Dp(unit.Dp(4))
	if codePadX < 2 {
		codePadX = 2
	}
	var lines [][]shapedPiece
	for _, lSpans := range splitSpansOnNewline(spans) {
		if len(lSpans) == 0 {
			lines = append(lines, nil)
			continue
		}
		var line []shapedPiece
		lineX := 0
		wrapped := false
		breakLine := func() {
			lines = append(lines, line)
			line = nil
			lineX = 0
			wrapped = true
		}

		next := 0
		var cur mdSpan
		pending := false
		for pending || next < len(lSpans) {
			if !pending {
				cur = lSpans[next]
				next++
			}
			pending = false

			if lineX == 0 && wrapped && !isPillSpan(cur) {
				cur.Text = strings.TrimLeft(cur.Text, " \t")
			}
			if cur.Text == "" {
				continue
			}

			padX := 0
			if isPillSpan(cur) {
				padX = codePadX
			}
			availW := maxW - lineX - 2*padX
			if availW <= 0 && lineX > 0 {
				breakLine()
				pending = true
				continue
			}
			if availW < 1 {
				availW = 1
			}
			col := baseCol
			if cur.Muted {
				col = opts.MutedCol
			}

			piece, runesFit := a.shapeSingleLineSpan(gtx, cur, baseSize, col, availW, padX, lineX == 0)
			fitW := piece.width
			if !piece.complete && !isPillSpan(cur) {
				fitW = piece.trimmedWidth
			}
			if lineX > 0 && (runesFit == 0 || fitW+2*padX > maxW-lineX) {
				breakLine()
				pending = true
				continue
			}

			if runesFit <= 0 {
				// Guaranteed forward progress even in ultra-narrow constraints.
				_, sz := utf8.DecodeRuneInString(cur.Text)
				head := cur
				head.Text = cur.Text[:sz]
				piece, _ = a.shapeSingleLineSpan(gtx, head, baseSize, col, max(availW, 64), padX, true)
				piece.complete = sz == len(cur.Text)
				runesFit = 1
			}
			if !piece.complete && !isPillSpan(cur) {
				piece.width = piece.trimmedWidth
			}

			byteOff := len(cur.Text)
			if !piece.complete {
				byteOff = runeIndexToByteOffset(cur.Text, runesFit)
			}
			piece.span.Text = cur.Text[:byteOff]
			line = append(line, piece)
			lineX += piece.width + 2*padX

			if !piece.complete {
				breakLine()
				if rest := cur.Text[byteOff:]; rest != "" {
					cur.Text = rest
					pending = true
				}
			}
		}
		if len(line) > 0 {
			lines = append(lines, line)
		}
	}
	return lines
}

// mdSpanFont returns the font, size, and color used to shape sp, where
// baseCol is the color of plain text.
func mdSpanFont(sp mdSpan, baseSize unit.Sp, baseCol color.NRGBA) (font.Font, unit.Sp, color.NRGBA) {
	f := font.Font{Typeface: fonts.SansTypeface, Weight: font.Normal}
	sz := baseSize
	col := baseCol
	if sp.Code {
		f.Typeface = fonts.MonoTypeface
		sz = baseSize * 0.89
	}
	if sp.Image {
		sz = baseSize * 0.89
	}
	if sp.Bold {
		f.Weight = font.Bold
	}
	if sp.Italic && !sp.Code {
		f.Style = font.Italic
	}
	if sp.Link || sp.Image {
		col = uiPalette.Accent
	}
	return f, sz, col
}

const (
	// wrapGuardRunes is how many shaped runes must follow the second line
	// before the first line of a prefix is trusted to match the full text.
	wrapGuardRunes = 64
	// wrapMinAdvanceEm is the smallest average rune advance, in ems, assumed
	// when sizing the first prefix; narrower text just takes another round.
	wrapMinAdvanceEm = 0.25
)

// shapeSingleLineSpan shapes the first visual line of sp.Text within availW
// pixels and returns it with the number of runes it covers. At the start of
// a line it breaks inside a word only when no UAX #14 break opportunity fits
// (WrapHeuristically); elsewhere it breaks only at break opportunities
// (WrapWords), so a word that does not fit overflows and the caller moves it
// to the next line.
//
// Only a prefix of sp.Text is shaped, so wrapping a paragraph costs time
// linear in its length. Line breaking and shaping depend on a bounded amount
// of following text, so the first line of a prefix matches the first line of
// the full text once the prefix holds two complete lines plus wrapGuardRunes
// more runes, or ends in a hard line break; otherwise the prefix doubles
// until one of those holds or it covers the whole text. MaxLines 3 keeps
// truncation away from the first two lines.
func (a *App) shapeSingleLineSpan(
	gtx layout.Context,
	sp mdSpan,
	baseSize unit.Sp,
	baseCol color.NRGBA,
	availW int,
	padX int,
	atLineStart bool,
) (shapedPiece, int) {
	f, sz, col := mdSpanFont(sp, baseSize, baseCol)
	wrapPol := text.WrapWords
	if atLineStart {
		wrapPol = text.WrapHeuristically
	}
	pxPerEm := gtx.Sp(sz)
	params := text.Parameters{
		Font:             f,
		PxPerEm:          fixed.I(pxPerEm),
		MaxLines:         3,
		MaxWidth:         availW,
		Truncator:        "\u200b",
		WrapPolicy:       wrapPol,
		Locale:           gtx.Locale,
		DisableSpaceTrim: true,
	}
	minAdvance := max(1, int(float32(pxPerEm)*wrapMinAdvanceEm))
	limit := 3*(availW/minAdvance+1) + 2*wrapGuardRunes

	sh := a.th.Shaper
	var (
		glyphs     []text.Glyph
		runes      int
		prefixEnd  int
		prefixRune int
	)
	for {
		prefixEnd, prefixRune = 0, 0
		for prefixEnd < len(sp.Text) && prefixRune < limit {
			_, n := utf8.DecodeRuneInString(sp.Text[prefixEnd:])
			prefixEnd += n
			prefixRune++
		}
		whole := prefixEnd == len(sp.Text)
		sh.LayoutString(params, sp.Text[:prefixEnd])

		glyphs = glyphs[:0]
		runes = 0
		hardBreak := false
		line := 0
		line2Runes := 0
		thirdLine := false
		for g, ok := sh.NextGlyph(); ok; g, ok = sh.NextGlyph() {
			if line == 0 {
				if g.Flags&text.FlagTruncator != 0 {
					break
				}
				runes += int(g.Runes)
				if g.Flags&text.FlagParagraphBreak != 0 {
					hardBreak = true
					break
				}
				glyphs = append(glyphs, g)
			} else if line == 1 {
				line2Runes += int(g.Runes)
			} else {
				thirdLine = true
				break
			}
			if g.Flags&text.FlagLineBreak != 0 {
				line++
			}
		}
		if whole || hardBreak || (thirdLine && runes+line2Runes+wrapGuardRunes <= prefixRune) {
			piece := a.drawShapedLine(gtx, glyphs, col, padX)
			piece.span = sp
			piece.complete = whole && runes >= prefixRune
			return piece, runes
		}
		limit *= 2
	}
}

// drawShapedLine records the glyphs of one shaped line and measures them.
func (a *App) drawShapedLine(gtx layout.Context, glyphs []text.Glyph, col color.NRGBA, padX int) shapedPiece {
	sh := a.th.Shaper
	colMacro := op.Record(gtx.Ops)
	paint.ColorOp{Color: col}.Add(gtx.Ops)
	colMat := colMacro.Stop()

	drawMacro := op.Record(gtx.Ops)
	var (
		firstX      fixed.Int26_6
		baseline    int
		minX        int
		maxX        int
		trimmedMaxX int
		minY        int
		maxY        int
		runStart    int
		runOff      f32.Point
	)
	const maxRunGlyphs = 32
	flushRun := func(end int) {
		if end <= runStart {
			return
		}
		t := op.Affine(f32.AffineId().Offset(runOff)).Push(gtx.Ops)
		run := glyphs[runStart:end]
		outline := clip.Outline{Path: sh.Shape(run)}.Op().Push(gtx.Ops)
		colMat.Add(gtx.Ops)
		paint.PaintOp{}.Add(gtx.Ops)
		outline.Pop()
		if bm := sh.Bitmaps(run); bm != (op.CallOp{}) {
			bm.Add(gtx.Ops)
		}
		t.Pop()
		runStart = end
	}

	for i, g := range glyphs {
		var gx1 int
		if i == 0 {
			firstX = g.X
			baseline = int(g.Y)
			gx1 = g.Advance.Ceil()
			maxX = gx1
			minY = int(g.Y) - g.Ascent.Ceil()
			maxY = int(g.Y) + g.Descent.Ceil()
		} else {
			gx0 := (g.X - firstX).Floor()
			gx1 = (g.X - firstX + g.Advance).Ceil()
			minX = min(minX, gx0)
			maxX = max(maxX, gx1)
			minY = min(minY, int(g.Y)-g.Ascent.Ceil())
			maxY = max(maxY, int(g.Y)+g.Descent.Ceil())
		}
		if g.Bounds.Min != g.Bounds.Max && gx1 > trimmedMaxX {
			trimmedMaxX = gx1
		}
		if i == runStart {
			runOff = f32.Pt(float32(g.X-firstX)/64.0, float32(g.Y))
		}
		if i+1-runStart == maxRunGlyphs {
			flushRun(i + 1)
		}
	}
	flushRun(len(glyphs))
	call := drawMacro.Stop()

	w := max(0, maxX-minX)
	tw := min(max(0, trimmedMaxX-minX), w)
	return shapedPiece{
		call:         call,
		width:        w,
		trimmedWidth: tw,
		height:       max(0, maxY-minY),
		ascent:       max(0, baseline-minY),
		descent:      max(0, maxY-baseline),
		padX:         padX,
	}
}

func splitSpansOnNewline(spans []mdSpan) [][]mdSpan {
	var lines [][]mdSpan
	var cur []mdSpan
	for _, sp := range spans {
		parts := strings.Split(sp.Text, "\n")
		for i, part := range parts {
			if i > 0 {
				lines = append(lines, cur)
				cur = nil
			}
			if part != "" || (sp.Image && len(parts) == 1) {
				piece := sp
				piece.Text = part
				cur = append(cur, piece)
			}
		}
	}
	lines = append(lines, cur)
	return lines
}

func runeIndexToByteOffset(s string, runeCount int) int {
	off := 0
	for i := 0; i < runeCount && off < len(s); i++ {
		_, sz := utf8.DecodeRuneInString(s[off:])
		off += sz
	}
	return off
}

// --- Block parser for ace's Markdown subset ---

func parseMarkdown(src string) mdDoc {
	norm := strings.ReplaceAll(src, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	return mdDoc{Blocks: parseMDLines(strings.Split(norm, "\n"), 0)}
}

// parseMDLines parses lines nested inside quoteDepth blockquotes. At
// maxQuoteDepth, further quote markers are stripped so deeper quotes render
// flattened into the deepest allowed level.
func parseMDLines(lines []string, quoteDepth int) []mdBlock {
	if quoteDepth >= maxQuoteDepth {
		flat := make([]string, len(lines))
		for i, line := range lines {
			for {
				rest, ok := stripQuotePrefix(line)
				if !ok {
					break
				}
				line = rest
			}
			flat[i] = line
		}
		lines = flat
	}

	var blocks []mdBlock
	n := len(lines)
	i := 0

	for i < n {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			i++
			continue
		}

		// 1. Fenced code block (``` or ~~~).
		if fenceChar, fenceLen, lang, ok := parseFenceOpen(line); ok {
			fenceIndent := leadingIndentCols(line)
			i++
			var codeLines []string
			for i < n {
				if isFenceClose(lines[i], fenceChar, fenceLen, fenceIndent) {
					i++
					break
				}
				codeLines = append(codeLines, stripLeadingIndentCols(lines[i], fenceIndent))
				i++
			}
			blocks = append(blocks, mdBlock{
				Kind:     mdBlockCode,
				CodeLang: lang,
				CodeText: strings.Join(codeLines, "\n"),
			})
			continue
		}

		// 2. ATX Heading (# .. ######).
		if lvl, title, ok := parseATXHeading(line); ok {
			blocks = append(blocks, mdBlock{
				Kind:  mdBlockHeading,
				Level: lvl,
				Spans: parseInlineSpans(title),
			})
			i++
			continue
		}

		// 3. Horizontal rule (---, ***, ___).
		if isHorizontalRule(line) {
			blocks = append(blocks, mdBlock{Kind: mdBlockRule})
			i++
			continue
		}

		// 4. Blockquote (> ...).
		if quoteRest, ok := stripQuotePrefix(line); ok {
			quoteLines := []string{quoteRest}
			i++
			for i < n {
				if qr, ok2 := stripQuotePrefix(lines[i]); ok2 {
					quoteLines = append(quoteLines, qr)
					i++
				} else {
					break
				}
			}
			blocks = append(blocks, mdBlock{
				Kind:  mdBlockQuote,
				Quote: parseMDLines(quoteLines, quoteDepth+1),
			})
			continue
		}

		// 5. GFM Pipe Table (header row + delimiter row). As in GFM, a body
		// row's cells beyond the header's count are dropped and missing
		// cells render empty.
		if i+1 < n {
			if headCells, aligns, ok := parseTableHeader(lines[i], lines[i+1]); ok {
				start := i
				i += 2
				for i < n {
					rowTrim := strings.TrimSpace(lines[i])
					if rowTrim == "" || !strings.Contains(rowTrim, "|") {
						break
					}
					if _, _, _, isFence := parseFenceOpen(lines[i]); isFence {
						break
					}
					i++
				}
				bodyLines := lines[start+2 : i]
				if len(headCells) > maxTableCols || len(headCells)*(len(bodyLines)+1) > maxTableCells {
					blocks = append(blocks, mdBlock{
						Kind:     mdBlockCode,
						CodeText: strings.Join(lines[start:i], "\n"),
					})
					continue
				}
				headSpans := make([][]mdSpan, len(headCells))
				for ci, c := range headCells {
					headSpans[ci] = parseInlineSpans(c)
				}
				bodyRows := make([][][]mdSpan, 0, len(bodyLines))
				for _, rowLine := range bodyLines {
					rawCells := splitTableRow(rowLine)
					if len(rawCells) > len(headCells) {
						rawCells = rawCells[:len(headCells)]
					}
					rowSpans := make([][]mdSpan, len(rawCells))
					for ci, c := range rawCells {
						rowSpans[ci] = parseInlineSpans(c)
					}
					bodyRows = append(bodyRows, rowSpans)
				}
				blocks = append(blocks, mdBlock{
					Kind:       mdBlockTable,
					TableHead:  headSpans,
					TableRows:  bodyRows,
					TableAlign: aligns,
				})
				continue
			}
		}

		// 6. Ordered, Unordered, and GFM Task Lists (with nesting & continuation lines).
		if item, contentIndent, ok := parseListMarker(line); ok {
			items := []mdListItem{item}
			// rawTexts holds each item's lines, joined once at the end so long
			// continuations stay linear.
			rawTexts := [][]string{{item.Spans[0].Text}}
			i++
			for i < n {
				cur := lines[i]
				curTrim := strings.TrimSpace(cur)
				if curTrim == "" {
					// Peek ahead: keep a single blank line inside a loose list if another list item follows immediately.
					if i+1 < n {
						if _, _, nextIsList := parseListMarker(lines[i+1]); nextIsList {
							i++
							continue
						}
					}
					break
				}
				if _, _, _, isFence := parseFenceOpen(cur); isFence {
					break
				}
				if _, _, isHead := parseATXHeading(cur); isHead {
					break
				}
				if isHorizontalRule(cur) {
					break
				}
				if _, isQuote := stripQuotePrefix(cur); isQuote {
					break
				}
				if nextItem, nextIndent, isList := parseListMarker(cur); isList {
					items = append(items, nextItem)
					rawTexts = append(rawTexts, []string{nextItem.Spans[0].Text})
					contentIndent = nextIndent
					i++
					continue
				}
				if leadingIndentCols(cur) >= max(2, contentIndent) {
					last := len(rawTexts) - 1
					rawTexts[last] = append(rawTexts[last], curTrim)
					i++
					continue
				}
				break
			}
			for idx := range items {
				items[idx].Spans = parseInlineSpans(strings.Join(rawTexts[idx], "\n"))
			}
			numberListItems(items)
			blocks = append(blocks, mdBlock{
				Kind:      mdBlockList,
				ListItems: items,
			})
			continue
		}

		// 7. Paragraph (collect until blank line or block opener).
		var paraLines []string
		for i < n {
			cur := lines[i]
			if strings.TrimSpace(cur) == "" {
				break
			}
			if len(paraLines) > 0 {
				if _, _, _, isFence := parseFenceOpen(cur); isFence {
					break
				}
				if _, _, isHead := parseATXHeading(cur); isHead {
					break
				}
				if isHorizontalRule(cur) {
					break
				}
				if _, isQuote := stripQuotePrefix(cur); isQuote {
					break
				}
				if _, _, isList := parseListMarker(cur); isList {
					break
				}
				if i+1 < n {
					if _, _, isTbl := parseTableHeader(cur, lines[i+1]); isTbl {
						break
					}
				}
			}
			clean := strings.TrimRight(cur, " \t")
			if hasOddTrailingBackslashes(clean) {
				clean = clean[:len(clean)-1]
			}
			paraLines = append(paraLines, clean)
			i++
		}
		blocks = append(blocks, mdBlock{
			Kind:  mdBlockParagraph,
			Spans: parseInlineSpans(strings.Join(paraLines, "\n")),
		})
	}

	return blocks
}

// numberListItems assigns GFM display numbers to the ordered items of one
// list block: the first item of each run of ordered siblings keeps its own
// number as the start, and each later sibling counts up from it. An
// unordered sibling or a shallower item ends the run.
func numberListItems(items []mdListItem) {
	var next [maxListDepth + 1]int
	var inRun [maxListDepth + 1]bool
	for i := range items {
		d := min(max(items[i].Depth, 0), maxListDepth)
		for deeper := d + 1; deeper <= maxListDepth; deeper++ {
			inRun[deeper] = false
		}
		if !items[i].Ordered {
			inRun[d] = false
			continue
		}
		if inRun[d] {
			items[i].Number = next[d]
		}
		inRun[d] = true
		next[d] = items[i].Number + 1
	}
}

func leadingIndentCols(s string) int {
	cols := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ':
			cols++
		case '\t':
			cols += 4 - (cols % 4)
		default:
			return cols
		}
	}
	return cols
}

func parseFenceOpen(line string) (fenceChar byte, fenceLen int, lang string, ok bool) {
	s := strings.TrimLeft(line, " \t")
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return 0, 0, "", false
	}
	ch := s[0]
	k := 0
	for k < len(s) && s[k] == ch {
		k++
	}
	if k < 3 {
		return 0, 0, "", false
	}
	info := strings.TrimSpace(s[k:])
	// Per CommonMark, backtick fence info strings cannot contain backticks (those are inline code spans!).
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	if fields := strings.Fields(info); len(fields) > 0 {
		lang = fields[0]
	}
	return ch, k, lang, true
}

func stripLeadingIndentCols(s string, maxCols int) string {
	if maxCols <= 0 || s == "" {
		return s
	}
	cols := 0
	i := 0
	for i < len(s) && cols < maxCols {
		switch s[i] {
		case ' ':
			cols++
			i++
		case '\t':
			nextCol := cols + (4 - (cols % 4))
			if nextCol <= maxCols {
				cols = nextCol
				i++
			} else {
				return strings.Repeat(" ", nextCol-maxCols) + s[i+1:]
			}
		default:
			return s[i:]
		}
	}
	return s[i:]
}

func isFenceClose(line string, fenceChar byte, minLen int, openIndent int) bool {
	if leadingIndentCols(line) > max(3, openIndent) {
		return false
	}
	s := strings.TrimLeft(line, " \t")
	k := 0
	for k < len(s) && s[k] == fenceChar {
		k++
	}
	if k < minLen {
		return false
	}
	return strings.TrimSpace(s[k:]) == ""
}

func parseATXHeading(line string) (level int, title string, ok bool) {
	if leadingIndentCols(line) > 3 {
		return 0, "", false
	}
	s := strings.TrimLeft(line, " \t")
	k := 0
	for k < len(s) && s[k] == '#' {
		k++
	}
	if k < 1 || k > 6 {
		return 0, "", false
	}
	if k < len(s) && s[k] != ' ' && s[k] != '\t' {
		return 0, "", false
	}
	rest := strings.TrimSpace(s[k:])
	// Strip optional closing ATX hashes if preceded by whitespace.
	if trimmedHashes := strings.TrimRight(rest, "#"); len(trimmedHashes) < len(rest) {
		if trimmedHashes == "" || strings.HasSuffix(trimmedHashes, " ") || strings.HasSuffix(trimmedHashes, "\t") {
			rest = strings.TrimSpace(trimmedHashes)
		}
	}
	return k, rest, true
}

func isHorizontalRule(line string) bool {
	if leadingIndentCols(line) > 3 {
		return false
	}
	s := strings.TrimSpace(line)
	if len(s) < 3 {
		return false
	}
	ch := s[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	count := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ch:
			count++
		case ' ', '\t':
		default:
			return false
		}
	}
	return count >= 3
}

func stripQuotePrefix(line string) (string, bool) {
	if leadingIndentCols(line) > 3 {
		return "", false
	}
	s := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(s, ">") {
		return "", false
	}
	rest := strings.TrimPrefix(s[1:], " ")
	return rest, true
}

func parseListMarker(line string) (item mdListItem, contentIndent int, ok bool) {
	indent := leadingIndentCols(line)
	s := strings.TrimLeft(line, " \t")
	if len(s) < 2 {
		return mdListItem{}, 0, false
	}
	depth := min(indent/2, maxListDepth)

	// Unordered: -, *, + followed by space/tab.
	if (s[0] == '-' || s[0] == '*' || s[0] == '+') && (s[1] == ' ' || s[1] == '\t') {
		if isHorizontalRule(line) {
			return mdListItem{}, 0, false
		}
		body := strings.TrimLeft(s[2:], " \t")
		task := 0
		if len(body) >= 4 && body[0] == '[' && body[2] == ']' && (body[3] == ' ' || body[3] == '\t') {
			switch body[1] {
			case ' ':
				task = 1
				body = strings.TrimLeft(body[4:], " \t")
			case 'x', 'X':
				task = 2
				body = strings.TrimLeft(body[4:], " \t")
			}
		}
		return mdListItem{
			Depth: depth,
			Task:  task,
			Spans: []mdSpan{{Text: body}},
		}, indent + 2, true
	}

	// Ordered: 1..9 digits followed by '.' or ')' and space/tab.
	d := 0
	num := 0
	for d < len(s) && d < 9 && s[d] >= '0' && s[d] <= '9' {
		num = num*10 + int(s[d]-'0')
		d++
	}
	if d > 0 && d+1 < len(s) && (s[d] == '.' || s[d] == ')') && (s[d+1] == ' ' || s[d+1] == '\t') {
		body := strings.TrimLeft(s[d+2:], " \t")
		return mdListItem{
			Depth:   depth,
			Ordered: true,
			Number:  num,
			Spans:   []mdSpan{{Text: body}},
		}, indent + d + 2, true
	}
	return mdListItem{}, 0, false
}

func parseTableHeader(headerLine, delimLine string) ([]string, []text.Alignment, bool) {
	if !strings.Contains(headerLine, "|") || !strings.Contains(delimLine, "|") {
		return nil, nil, false
	}
	headCells := splitTableRow(headerLine)
	delimCells := splitTableRow(delimLine)
	if len(headCells) == 0 || len(headCells) != len(delimCells) {
		return nil, nil, false
	}
	aligns := make([]text.Alignment, len(delimCells))
	for i, dc := range delimCells {
		c := strings.TrimSpace(dc)
		if c == "" {
			return nil, nil, false
		}
		leftColon := strings.HasPrefix(c, ":")
		rightColon := strings.HasSuffix(c, ":")
		core := strings.TrimSuffix(strings.TrimPrefix(c, ":"), ":")
		if len(core) == 0 {
			return nil, nil, false
		}
		for j := 0; j < len(core); j++ {
			if core[j] != '-' {
				return nil, nil, false
			}
		}
		switch {
		case leftColon && rightColon:
			aligns[i] = text.Middle
		case rightColon:
			aligns[i] = text.End
		default:
			aligns[i] = text.Start
		}
	}
	return headCells, aligns, true
}

// hasOddTrailingBackslashes reports whether s ends in an odd number of
// backslashes, which escape the character after it.
func hasOddTrailingBackslashes(s string) bool {
	n := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// splitTableRow splits a pipe table row into trimmed cell texts. A pipe
// splits cells unless it is escaped as \| (which becomes |, also inside code
// spans) or lies inside a code span. A backtick run opens a code span only
// when a run of the same length closes it later in the row, so a stray
// backtick never hides the remaining pipes.
func splitTableRow(line string) []string {
	s := strings.TrimPrefix(strings.TrimSpace(line), "|")
	if strings.HasSuffix(s, "|") && !hasOddTrailingBackslashes(s[:len(s)-1]) {
		s = s[:len(s)-1]
	}
	ticks := newTickIndex(s)
	var cells []string
	var buf strings.Builder
	codeClose, codeLen := -1, 0
	for i := 0; i < len(s); {
		c := s[i]
		if codeClose >= 0 {
			switch {
			case i == codeClose:
				buf.WriteString(s[i : i+codeLen])
				i += codeLen
				codeClose = -1
			case c == '\\' && i+1 < len(s) && s[i+1] == '|':
				buf.WriteByte('|')
				i += 2
			default:
				buf.WriteByte(c)
				i++
			}
			continue
		}
		switch {
		case c == '\\' && i+1 < len(s):
			if s[i+1] == '|' {
				buf.WriteByte('|')
			} else {
				buf.WriteByte('\\')
				buf.WriteByte(s[i+1])
			}
			i += 2
		case c == '`':
			k := 1
			for i+k < len(s) && s[i+k] == '`' {
				k++
			}
			if end := ticks.find(i+k, len(s), k); end >= 0 {
				codeClose, codeLen = end, k
			}
			buf.WriteString(s[i : i+k])
			i += k
		case c == '|':
			cells = append(cells, strings.TrimSpace(buf.String()))
			buf.Reset()
			i++
		default:
			buf.WriteByte(c)
			i++
		}
	}
	cells = append(cells, strings.TrimSpace(buf.String()))
	return cells
}

// tickIndex locates maximal backtick runs in a string by length.
type tickIndex struct {
	byLen map[int][]int32
}

func newTickIndex(s string) tickIndex {
	var idx tickIndex
	for i := 0; i < len(s); {
		j := strings.IndexByte(s[i:], '`')
		if j < 0 {
			break
		}
		start := i + j
		end := start + 1
		for end < len(s) && s[end] == '`' {
			end++
		}
		if idx.byLen == nil {
			idx.byLen = make(map[int][]int32)
		}
		idx.byLen[end-start] = append(idx.byLen[end-start], int32(start))
		i = end
	}
	return idx
}

// find returns the start of the first maximal run of exactly want backticks
// that starts at or after from and ends by hi, or -1. from must not point
// into the middle of a backtick run.
func (t tickIndex) find(from, hi, want int) int {
	starts := t.byLen[want]
	k := sort.Search(len(starts), func(j int) bool { return int(starts[j]) >= from })
	if k < len(starts) && int(starts[k])+want <= hi {
		return int(starts[k])
	}
	return -1
}

// --- Inline Markdown span parser ---

// parseInlineSpans parses emphasis (* and _, with _ never opening or closing
// inside a word), strong, strikethrough (~~), code spans, backslash escapes,
// inline links and images with optional titles, and autolinks.
//
// Every delimiter search is memoized, so parsing takes time linear in the
// input for each nesting level, and nesting stops at maxInlineNesting.
// The memos are sound because whether a delimiter run closes a span depends
// only on the run and its neighbors, never on the opener: a search from any
// position always reaches the same closer as a search from the next
// delimiter, code span, or escape it passes.
func parseInlineSpans(s string) []mdSpan {
	if s == "" {
		return nil
	}
	p := newInlineParser(s)
	raw := p.parse(0, len(s), 0, mdSpan{}, nil)
	if len(raw) == 0 {
		return nil
	}
	// Coalesce adjacent spans with identical formatting attributes in O(N)
	// time and memory using a strings.Builder for each matching run.
	out := make([]mdSpan, 0, len(raw))
	var run strings.Builder
	var cur mdSpan
	hasCur := false
	flush := func() {
		if !hasCur {
			return
		}
		cur.Text = run.String()
		run.Reset()
		out = append(out, cur)
		hasCur = false
	}
	for _, sp := range raw {
		if sp.Text == "" && !sp.Image {
			continue
		}
		if hasCur && sameSpanStyle(cur, sp) {
			run.WriteString(sp.Text)
			continue
		}
		flush()
		if sp.Image {
			out = append(out, sp)
			continue
		}
		cur = sp
		cur.Text = ""
		run.WriteString(sp.Text)
		hasCur = true
	}
	flush()
	return out
}

func sameSpanStyle(a, b mdSpan) bool {
	return !a.Image && !b.Image &&
		a.Bold == b.Bold &&
		a.Italic == b.Italic &&
		a.Code == b.Code &&
		a.Strike == b.Strike &&
		a.Link == b.Link &&
		a.URL == b.URL &&
		a.Title == b.Title &&
		a.Muted == b.Muted
}

// plainSpanText concatenates the text of spans.
func plainSpanText(spans []mdSpan) string {
	var sb strings.Builder
	for _, sp := range spans {
		sb.WriteString(sp.Text)
	}
	return sb.String()
}

// inlineParser holds indexes over one parseInlineSpans input that are shared
// by all nesting levels.
type inlineParser struct {
	src    string
	runEnd []int32 // runEnd[i] is the end of the run of bytes equal to src[i] that contains i
	// identEnd[i] is the end of the run of letters, digits, and underscores
	// that contains the rune at i, or i when that rune is none of those.
	identEnd []int32
	// nextUnderscore[i] is the index of the first '_' at or after i, or
	// len(src) when there is none.
	nextUnderscore []int32
	ticks          tickIndex
	path           []int32 // scratch for closer searches
	stack          []int32 // scratch for bracket and parenthesis matching
}

func newInlineParser(s string) *inlineParser {
	p := &inlineParser{
		src:            s,
		runEnd:         make([]int32, len(s)),
		identEnd:       make([]int32, len(s)),
		nextUnderscore: make([]int32, len(s)),
		ticks:          newTickIndex(s),
	}
	p.runEnd[len(s)-1] = int32(len(s))
	for i := len(s) - 2; i >= 0; i-- {
		if s[i] == s[i+1] {
			p.runEnd[i] = p.runEnd[i+1]
		} else {
			p.runEnd[i] = int32(i + 1)
		}
	}
	next := int32(len(s))
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '_' {
			next = int32(i)
		}
		p.nextUnderscore[i] = next
	}
	runStart := -1
	endRun := func(end int) {
		for k := runStart; k < end; k++ {
			p.identEnd[k] = int32(end)
		}
		runStart = -1
	}
	for off := 0; off < len(s); {
		r, sz := utf8.DecodeRuneInString(s[off:])
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			if runStart < 0 {
				runStart = off
			}
		} else {
			if runStart >= 0 {
				endRun(off)
			}
			for k := off; k < off+sz; k++ {
				p.identEnd[k] = int32(off)
			}
		}
		off += sz
	}
	if runStart >= 0 {
		endRun(len(s))
	}
	return p
}

// snakeIdentifierAt reports whether src[j:hi] starts with a snake_case
// identifier such as preferred_kex: a letter or digit followed by letters,
// digits, and underscores that include at least one underscore and do not
// end with one. It runs in constant time, so checking every underscore in a
// line stays linear.
func (p *inlineParser) snakeIdentifierAt(j, hi int) bool {
	if j >= hi {
		return false
	}
	r, _ := utf8.DecodeRuneInString(p.src[j:hi])
	if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
		return false
	}
	end := min(int(p.identEnd[j]), hi)
	return int(p.nextUnderscore[j]) < end && p.src[end-1] != '_'
}

// inlineFrame is one nesting level: the whole input or the body of an
// emphasis, strikethrough, link label, or image description. Frames start
// and end next to a delimiter byte, so they never split a backtick run.
// Memo entries are 0 when unknown, 1 for no match, and position+2 for a
// match.
type inlineFrame struct {
	p        *inlineParser
	lo, hi   int
	closers  [7][]int32
	brackets []int32
	parens   []int32
}

// runLen returns the number of bytes equal to src[i] from i to the end of
// their run or the frame.
func (f *inlineFrame) runLen(i int) int {
	return min(int(f.p.runEnd[i]), f.hi) - i
}

// findTicks returns the start of the first run of exactly want backticks at
// or after from within the frame, or -1.
func (f *inlineFrame) findTicks(from, want int) int {
	return f.p.ticks.find(from, f.hi, want)
}

// skipCodeSpan returns where scanning resumes after the backtick run at i:
// past the code span it opens, or past the run itself when unmatched.
func (f *inlineFrame) skipCodeSpan(i int) int {
	k := f.runLen(i)
	if end := f.findTicks(i+k, k); end >= 0 {
		return end + k
	}
	return i + k
}

func (f *inlineFrame) memo(table *[]int32) []int32 {
	if *table == nil {
		*table = make([]int32, f.hi-f.lo)
	}
	return *table
}

// findCloser returns the start of the closing delimiter for a dLen-long ch
// opener whose body starts at from, or -1. The closer is the last dLen bytes
// of the first run of ch at least dLen long (odd when dLen is 1, so a single
// delimiter never splits a double one) that follows a non-space and, for _,
// is not followed by a letter or digit. Escapes and code spans are skipped.
func (f *inlineFrame) findCloser(from int, ch byte, dLen int) int {
	slot := 6
	switch ch {
	case '*':
		slot = dLen - 1
	case '_':
		slot = 2 + dLen
	}
	memo := f.memo(&f.closers[slot])
	s, lo, hi := f.p.src, f.lo, f.hi
	path := f.p.path[:0]
	result := -1
	for i := from; i+dLen <= hi; {
		if v := memo[i-lo]; v != 0 {
			result = int(v) - 2
			break
		}
		path = append(path, int32(i))
		c := s[i]
		if c == '\\' && i+1 < hi {
			i += 2
			continue
		}
		if c == '`' {
			i = f.skipCodeSpan(i)
			continue
		}
		if c != ch {
			i++
			continue
		}
		run := f.runLen(i)
		if run < dLen || (dLen == 1 && run%2 == 0) {
			i += run
			continue
		}
		if prev, _ := utf8.DecodeLastRuneInString(s[lo:i]); unicode.IsSpace(prev) {
			i += run
			continue
		}
		if ch == '_' && i+run < hi {
			if next, _ := utf8.DecodeRuneInString(s[i+run : hi]); unicode.IsLetter(next) || unicode.IsDigit(next) {
				i += run
				continue
			}
		}
		result = i + run - dLen
		break
	}
	for _, pos := range path {
		memo[int(pos)-lo] = int32(result + 2)
	}
	f.p.path = path[:0]
	return result
}

// matchBracket returns the position of the ']' that balances the '[' at
// open on the same line, skipping escapes and code spans, or -1.
func (f *inlineFrame) matchBracket(open int) int {
	return f.matchPair(open, '[', ']', true, &f.brackets)
}

// matchParen returns the position of the ')' that balances the '(' at open
// on the same line, skipping escapes, or -1.
func (f *inlineFrame) matchParen(open int) int {
	return f.matchPair(open, '(', ')', false, &f.parens)
}

func (f *inlineFrame) matchPair(open int, openCh, closeCh byte, codeSpans bool, table *[]int32) int {
	memo := f.memo(table)
	s, lo, hi := f.p.src, f.lo, f.hi
	if v := memo[open-lo]; v != 0 {
		return int(v) - 2
	}
	stack := f.p.stack[:0]
	result := -1
	i := open
scan:
	for i < hi {
		switch c := s[i]; {
		case c == '\\' && i+1 < hi:
			i += 2
			continue
		case c == '`' && codeSpans:
			i = f.skipCodeSpan(i)
			continue
		case c == '\n':
			break scan
		case c == openCh:
			if v := memo[i-lo]; v != 0 {
				if v == 1 {
					break scan
				}
				i = int(v) - 1 // just past the memoized closer
				continue
			}
			stack = append(stack, int32(i))
		case c == closeCh:
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			memo[int(top)-lo] = int32(i + 2)
			if len(stack) == 0 {
				result = i
				break scan
			}
		}
		i++
	}
	for _, pos := range stack {
		memo[int(pos)-lo] = 1
	}
	f.p.stack = stack[:0]
	return result
}

type mdLinkMatch struct {
	labelLo, labelHi int
	dest, title      string
	end              int
}

// matchLink matches [label](destination "optional title") with the '[' at
// open, all on one line. Only image descriptions may be empty.
func (f *inlineFrame) matchLink(open int, isImage bool) (mdLinkMatch, bool) {
	s := f.p.src
	closeBr := f.matchBracket(open)
	if closeBr < 0 || (closeBr == open+1 && !isImage) || closeBr+1 >= f.hi || s[closeBr+1] != '(' {
		return mdLinkMatch{}, false
	}
	closePar := f.matchParen(closeBr + 1)
	if closePar < 0 {
		return mdLinkMatch{}, false
	}
	dest, title := parseLinkTarget(s[closeBr+2 : closePar])
	return mdLinkMatch{labelLo: open + 1, labelHi: closeBr, dest: dest, title: title, end: closePar + 1}, true
}

// parseLinkTarget splits the text between a link's parentheses into its
// destination (optionally in <angle brackets>) and an optional title in
// "double quotes", 'single quotes', or (parentheses). Text that does not
// fit that shape is all destination. Backslash escapes are resolved.
func parseLinkTarget(raw string) (dest, title string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	if s[0] == '<' {
		if end := strings.IndexByte(s, '>'); end > 0 {
			rest := strings.TrimSpace(s[end+1:])
			if rest == "" {
				return unescapeMarkdown(s[1:end]), ""
			}
			if t, ok := parseLinkTitle(rest); ok {
				return unescapeMarkdown(s[1:end]), t
			}
		}
	}
	if sep := strings.IndexAny(s, " \t"); sep > 0 {
		if t, ok := parseLinkTitle(strings.TrimSpace(s[sep:])); ok {
			return unescapeMarkdown(s[:sep]), t
		}
	}
	return unescapeMarkdown(s), ""
}

func parseLinkTitle(s string) (string, bool) {
	if len(s) < 2 {
		return "", false
	}
	switch first, last := s[0], s[len(s)-1]; {
	case first == '"' && last == '"', first == '\'' && last == '\'', first == '(' && last == ')':
	default:
		return "", false
	}
	// The closing quote must not be escaped.
	backslashes := 0
	for i := len(s) - 2; i >= 1 && s[i] == '\\'; i-- {
		backslashes++
	}
	if backslashes%2 == 1 {
		return "", false
	}
	return unescapeMarkdown(s[1 : len(s)-1]), true
}

// unescapeMarkdown resolves backslash escapes of ASCII punctuation.
func unescapeMarkdown(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]) {
			i++
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// matchAutolink matches <scheme:...> or <email> starting at the '<' at
// open and returns the end of the match, the link URL, and its label.
func (f *inlineFrame) matchAutolink(open int) (end int, url, label string, ok bool) {
	s := f.p.src
	j := open + 1
	for j < f.hi && s[j] != '>' {
		if c := s[j]; c == '<' || c <= ' ' || c == 0x7f {
			return 0, "", "", false
		}
		j++
	}
	if j >= f.hi || j == open+1 {
		return 0, "", "", false
	}
	body := s[open+1 : j]
	switch {
	case isAutolinkURI(body):
		return j + 1, body, body, true
	case isAutolinkEmail(body):
		return j + 1, "mailto:" + body, body, true
	}
	return 0, "", "", false
}

// isAutolinkURI reports whether s is an absolute URI: a scheme of 2 to 32
// ASCII letters, digits, '+', '.', or '-' starting with a letter, then ':'.
func isAutolinkURI(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon < 2 || colon > 32 {
		return false
	}
	return mdURLScheme(s) != ""
}

// isAutolinkEmail reports whether s is an email address as CommonMark
// autolinks define it.
func isAutolinkEmail(s string) bool {
	at := strings.IndexByte(s, '@')
	if at <= 0 || at == len(s)-1 {
		return false
	}
	for i := 0; i < at; i++ {
		c := s[i]
		if !isASCIIAlnum(c) && !strings.ContainsRune(".!#$%&'*+/=?^_`{|}~-", rune(c)) {
			return false
		}
	}
	for _, label := range strings.Split(s[at+1:], ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			if !isASCIIAlnum(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// parse appends the spans of src[lo:hi], styled on top of base, to out.
func (p *inlineParser) parse(lo, hi, depth int, base mdSpan, out []mdSpan) []mdSpan {
	f := &inlineFrame{p: p, lo: lo, hi: hi}
	s := p.src
	nest := depth < maxInlineNesting
	var plain strings.Builder

	flushPlain := func() {
		if plain.Len() > 0 {
			sp := base
			sp.Text = plain.String()
			out = append(out, sp)
			plain.Reset()
		}
	}

	for i := lo; i < hi; {
		ch := s[i]

		// 1. Backslash escape of ASCII punctuation.
		if ch == '\\' && i+1 < hi && isASCIIPunct(s[i+1]) {
			plain.WriteByte(s[i+1])
			i += 2
			continue
		}

		// 2. Inline code span (`...` or ``...``).
		if ch == '`' {
			k := f.runLen(i)
			if closeIdx := f.findTicks(i+k, k); closeIdx >= 0 {
				flushPlain()
				content := s[i+k : closeIdx]
				if len(content) >= 2 && content[0] == ' ' && content[len(content)-1] == ' ' && strings.Trim(content, " ") != "" {
					content = content[1 : len(content)-1]
				}
				codeSpan := base
				codeSpan.Code = true
				codeSpan.Text = content
				out = append(out, codeSpan)
				i = closeIdx + k
				continue
			}
			plain.WriteString(s[i : i+k])
			i += k
			continue
		}

		// 3. Inline image ![alt](src "title").
		if nest && ch == '!' && i+1 < hi && s[i+1] == '[' {
			if m, ok := f.matchLink(i+1, true); ok {
				flushPlain()
				img := base
				img.Image = true
				img.Src = m.dest
				img.Title = m.title
				img.Text = plainSpanText(p.parse(m.labelLo, m.labelHi, depth+1, mdSpan{}, nil))
				out = append(out, img)
				i = m.end
				continue
			}
		}

		// 4. Inline link [label](url "title").
		if nest && ch == '[' {
			if m, ok := f.matchLink(i, false); ok {
				flushPlain()
				linkBase := base
				linkBase.Link = true
				linkBase.URL = m.dest
				linkBase.Title = m.title
				out = p.parse(m.labelLo, m.labelHi, depth+1, linkBase, out)
				i = m.end
				continue
			}
		}

		// 5. Autolink <scheme:...> or <email>.
		if ch == '<' {
			if end, url, label, ok := f.matchAutolink(i); ok {
				flushPlain()
				link := base
				link.Link = true
				link.URL = url
				link.Title = ""
				link.Text = label
				out = append(out, link)
				i = end
				continue
			}
		}

		// 6. Strikethrough ~~...~~.
		if nest && ch == '~' && i+1 < hi && s[i+1] == '~' && !isSpaceAtStart(s[i+2:hi]) {
			if closeIdx := f.findCloser(i+2, '~', 2); closeIdx > i+2 && !isSpaceAtEnd(s[i+2:closeIdx]) {
				flushPlain()
				stBase := base
				stBase.Strike = true
				out = p.parse(i+2, closeIdx, depth+1, stBase, out)
				i = closeIdx + 2
				continue
			}
		}

		// 7. Emphasis & Strong (***...***, **...**, __...__, *...*, _..._).
		if nest && (ch == '*' || ch == '_') {
			isUnderscore := ch == '_'
			// Intraword underscore protection: foo_bar_baz must stay literal.
			if isUnderscore && i > lo {
				prevRune, _ := utf8.DecodeLastRuneInString(s[lo:i])
				if unicode.IsLetter(prevRune) || unicode.IsDigit(prevRune) {
					plain.WriteByte(ch)
					i++
					continue
				}
			}

			run := f.runLen(i)
			// Do not open emphasis on a bare leading-underscore snake_case identifier
			// such as _preferred_kex in prose so it cannot swallow a later _italic_ span.
			if isUnderscore && run == 1 && f.p.snakeIdentifierAt(i+1, hi) {
				plain.WriteByte(ch)
				i++
				continue
			}
			matched := false
			for _, tryLen := range emphasisTryLengths(run) {
				bodyStart := i + tryLen
				if bodyStart >= hi {
					continue
				}
				firstBodyRune, _ := utf8.DecodeRuneInString(s[bodyStart:hi])
				if unicode.IsSpace(firstBodyRune) {
					continue
				}
				closeIdx := f.findCloser(bodyStart, ch, tryLen)
				if closeIdx > bodyStart {
					flushPlain()
					emBase := base
					if tryLen >= 2 {
						emBase.Bold = true
					}
					if tryLen == 1 || tryLen == 3 {
						emBase.Italic = true
					}
					out = p.parse(bodyStart, closeIdx, depth+1, emBase, out)
					i = closeIdx + tryLen
					matched = true
					break
				}
			}
			if matched {
				continue
			}
		}

		plain.WriteByte(ch)
		i++
	}

	flushPlain()
	return out
}

func emphasisTryLengths(run int) []int {
	switch {
	case run >= 3:
		return []int{3, 2, 1}
	case run == 2:
		return []int{2, 1}
	default:
		return []int{1}
	}
}

func isSpaceAtStart(s string) bool {
	if s == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsSpace(r)
}

func isSpaceAtEnd(s string) bool {
	if s == "" {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s)
	return unicode.IsSpace(r)
}

func isASCIIPunct(b byte) bool {
	return (b >= '!' && b <= '/') ||
		(b >= ':' && b <= '@') ||
		(b >= '[' && b <= '`') ||
		(b >= '{' && b <= '~')
}
