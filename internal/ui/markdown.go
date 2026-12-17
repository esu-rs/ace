package ui

import (
	"fmt"
	"image"
	"image/color"
	"strings"
	"unicode"
	"unicode/utf8"

	"gioui.org/f32"
	"gioui.org/font"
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
}

type mdListItem struct {
	Depth   int // 0..4 nesting depth
	Ordered bool
	Number  int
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
}

type cachedMarkdown struct {
	raw string
	doc mdDoc
}

type mdThemeOpts struct {
	BaseSize  unit.Sp
	TextColor color.NRGBA
	MutedCol  color.NRGBA
	CodeBg    color.NRGBA
}

func defaultMDTheme() mdThemeOpts {
	return mdThemeOpts{
		BaseSize:  unit.Sp(15.75),
		TextColor: uiPalette.Text,
		MutedCol:  uiPalette.TextMuted,
		CodeBg:    uiPalette.CardAlt,
	}
}

func (a *App) parseMarkdownCached(key, raw string) mdDoc {
	if a.mdCache == nil {
		a.mdCache = make(map[string]cachedMarkdown)
	}
	if key != "" {
		if entry, ok := a.mdCache[key]; ok && entry.raw == raw {
			return entry.doc
		}
	}
	doc := parseMarkdown(raw)
	if key != "" {
		if len(a.mdCache) >= 512 {
			clear(a.mdCache)
		}
		a.mdCache[key] = cachedMarkdown{raw: raw, doc: doc}
	}
	return doc
}

// layoutMarkdown renders CommonMark + GFM Markdown (headings, bold, italic,
// bold-italic, inline code pills, fenced code blocks with copy/selection,
// nested ordered/unordered/task lists, blockquotes, GFM pipe tables, links,
// strikethrough, and horizontal rules) using pure standard gioui.org packages.
func (a *App) layoutMarkdown(gtx layout.Context, cacheKey, src string, opts mdThemeOpts) layout.Dimensions {
	if strings.TrimSpace(src) == "" {
		return layout.Dimensions{}
	}
	if opts.BaseSize <= 0 {
		opts.BaseSize = unit.Sp(15.75)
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

	doc := a.parseMarkdownCached(cacheKey, src)
	if len(doc.Blocks) == 0 {
		return layout.Dimensions{}
	}

	children := make([]layout.FlexChild, 0, len(doc.Blocks)*2)
	for i, blk := range doc.Blocks {
		idx, b := i, blk
		if i > 0 {
			gap := unit.Dp(8)
			if b.Kind == mdBlockHeading {
				gap = unit.Dp(12)
			}
			children = append(children, layout.Rigid(layout.Spacer{Height: gap}.Layout))
		}
		blockKey := fmt.Sprintf("%s:b%d", cacheKey, idx)
		children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.layoutMDBlock(gtx, blockKey, b, opts)
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
}

func (a *App) layoutMDBlock(gtx layout.Context, blockKey string, b mdBlock, opts mdThemeOpts) layout.Dimensions {
	switch b.Kind {
	case mdBlockHeading:
		sz := opts.BaseSize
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
					return a.layoutRichSpans(gtx, headSpans, sz, col, opts, text.Start)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if b.Level != 1 {
						return layout.Dimensions{}
					}
					return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, drawDividerH)
				}),
			)
		}
		return a.layoutRichSpans(gtx, headSpans, sz, col, opts, text.Start)

	case mdBlockParagraph:
		return a.layoutRichSpans(gtx, b.Spans, opts.BaseSize, opts.TextColor, opts, text.Start)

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
							return a.layoutRichSpans(gtx, it.Spans, opts.BaseSize, opts.TextColor, opts, text.Start)
						}),
					)
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)

	case mdBlockTable:
		return a.layoutMDTable(gtx, b, opts)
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

func (a *App) layoutMDCodeBlock(gtx layout.Context, blockKey string, b mdBlock, opts mdThemeOpts) layout.Dimensions {
	cpClk := a.copyClick("mdcode:" + blockKey)
	if cpClk.Clicked(gtx) {
		copyToClipboard(gtx, b.CodeText)
	}
	codeSize := opts.BaseSize * 0.86
	if codeSize < unit.Sp(12.5) {
		codeSize = unit.Sp(12.5)
	}
	return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(9), func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		if b.CodeLang != "" {
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(5)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceBetween, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							lbl := material.Caption(a.th, b.CodeLang)
							lbl.Font.Typeface = fonts.MonoTypeface
							lbl.Font.Weight = font.SemiBold
							lbl.TextSize = unit.Sp(12)
							lbl.Color = opts.MutedCol
							return lbl.Layout(gtx)
						}),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return drawActionButton(gtx, a.th, cpClk, "Copy", uiPalette.TextMuted, uiPalette.Card)
						}),
					)
				})
			}))
		}
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, b.CodeText)
			lbl.State = a.selectable("mdcode:" + blockKey)
			lbl.Font.Typeface = fonts.MonoTypeface
			lbl.TextSize = codeSize
			lbl.Color = uiPalette.Text
			return lbl.Layout(gtx)
		}))
		if b.CodeLang == "" {
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.E.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return drawActionButton(gtx, a.th, cpClk, "Copy", uiPalette.TextMuted, uiPalette.Card)
					})
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func (a *App) layoutMDTable(gtx layout.Context, b mdBlock, opts mdThemeOpts) layout.Dimensions {
	numCols := len(b.TableHead)
	for _, r := range b.TableRows {
		if len(r) > numCols {
			numCols = len(r)
		}
	}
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
				cols[ci] = layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return layout.UniformInset(unit.Dp(6)).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return a.layoutRichSpans(gtx, cellSpans, cellSize, uiPalette.Accent, opts, colAlign(colIdx))
					})
				})
			}
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Start}.Layout(gtx, cols...)
		}))
		rows = append(rows, layout.Rigid(drawDividerH))
	}

	for ri, row := range b.TableRows {
		rCells := row
		alt := ri%2 == 1
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Stack{}.Layout(gtx,
				layout.Expanded(func(gtx layout.Context) layout.Dimensions {
					if alt {
						fillRect(gtx, gtx.Constraints.Min, opts.CodeBg)
					}
					return layout.Dimensions{Size: gtx.Constraints.Min}
				}),
				layout.Stacked(func(gtx layout.Context) layout.Dimensions {
					cols := make([]layout.FlexChild, numCols)
					for ci := 0; ci < numCols; ci++ {
						colIdx := ci
						var cellSpans []mdSpan
						if colIdx < len(rCells) {
							cellSpans = rCells[colIdx]
						}
						cols[ci] = layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.UniformInset(unit.Dp(6)).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
								return a.layoutRichSpans(gtx, cellSpans, cellSize, opts.TextColor, opts, colAlign(colIdx))
							})
						})
					}
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Start}.Layout(gtx, cols...)
				}),
			)
		}))
	}

	return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(4), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// --- Multi-span rich-text layout engine using standard gioui.org/text ---

type shapedPiece struct {
	span         mdSpan
	call         op.CallOp
	width        int
	trimmedWidth int
	height       int
	ascent       int
	descent      int
	padX         int
}

func isSinglePlainSpan(spans []mdSpan) bool {
	if len(spans) != 1 {
		return false
	}
	sp := spans[0]
	return !sp.Code && !sp.Strike && !sp.Link
}

func (a *App) layoutRichSpans(gtx layout.Context, spans []mdSpan, baseSize unit.Sp, baseCol color.NRGBA, opts mdThemeOpts, align text.Alignment) layout.Dimensions {
	if len(spans) == 0 {
		return layout.Dimensions{}
	}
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

	logicalLines := splitSpansOnNewline(spans)
	defaultLineH := int(float32(gtx.Sp(baseSize)) * 1.35)
	if defaultLineH < 12 {
		defaultLineH = 12
	}
	codePadX := gtx.Dp(unit.Dp(4))
	if codePadX < 2 {
		codePadX = 2
	}
	codePadY := gtx.Dp(unit.Dp(1.5))

	var totalSize image.Point
	var firstBaseline int
	hasFirstBaseline := false

	flushVisualLine := func(pieces []shapedPiece) {
		if len(pieces) == 0 {
			totalSize.Y += defaultLineH
			return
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

			if p.span.Code && pieceTotalW > 0 {
				pillRect := image.Rect(
					curX,
					yTop-codePadY,
					curX+pieceTotalW,
					yTop+p.ascent+p.descent+codePadY,
				)
				rr := clip.UniformRRect(pillRect, gtx.Dp(unit.Dp(4)))
				paint.FillShape(gtx.Ops, opts.CodeBg, rr.Op(gtx.Ops))
				paint.FillShape(gtx.Ops, uiPalette.Border, clip.Stroke{Path: rr.Path(gtx.Ops), Width: 1}.Op())
			}

			glyphOff := op.Offset(image.Pt(curX+p.padX, yTop)).Push(gtx.Ops)
			p.call.Add(gtx.Ops)
			glyphOff.Pop()

			if p.span.Link && p.width > 0 {
				ulY := totalSize.Y + maxAsc + max(1, gtx.Dp(unit.Dp(1.5)))
				ulH := max(1, gtx.Dp(unit.Dp(1.2)))
				paint.FillShape(gtx.Ops, uiPalette.Accent, clip.Rect(image.Rect(curX+p.padX, ulY, curX+p.padX+p.width, ulY+ulH)).Op())
			}
			if p.span.Strike && p.width > 0 {
				stY := totalSize.Y + maxAsc - p.ascent/3
				stH := max(1, gtx.Dp(unit.Dp(1.2)))
				col := baseCol
				if p.span.Link {
					col = uiPalette.Accent
				}
				paint.FillShape(gtx.Ops, col, clip.Rect(image.Rect(curX+p.padX, stY, curX+p.padX+p.width, stY+stH)).Op())
			}

			curX += pieceTotalW
		}

		if lineW > totalSize.X {
			totalSize.X = lineW
		}
		totalSize.Y += lineH
	}

	for _, lSpans := range logicalLines {
		if len(lSpans) == 0 {
			totalSize.Y += defaultLineH
			continue
		}
		queue := make([]mdSpan, len(lSpans))
		copy(queue, lSpans)

		var linePieces []shapedPiece
		lineX := 0
		wrappedLine := false

		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]

			if lineX == 0 && wrappedLine && !cur.Code {
				cur.Text = strings.TrimLeft(cur.Text, " \t")
			}
			if cur.Text == "" {
				continue
			}

			padX := 0
			if cur.Code {
				padX = codePadX
			}
			availW := maxW - lineX - 2*padX
			if availW <= 0 && lineX > 0 {
				flushVisualLine(linePieces)
				linePieces = linePieces[:0]
				lineX = 0
				wrappedLine = true
				queue = append([]mdSpan{cur}, queue...)
				continue
			}
			if availW < 1 {
				availW = 1
			}

			piece, runesFit := a.shapeSingleLineSpan(gtx, cur, baseSize, baseCol, availW, padX, lineX == 0)
			totalRunes := utf8.RuneCountInString(cur.Text)
			fitW := piece.width
			if runesFit < totalRunes && !cur.Code {
				fitW = piece.trimmedWidth
			}

			if lineX > 0 && (runesFit == 0 || fitW+2*padX > maxW-lineX) {
				flushVisualLine(linePieces)
				linePieces = linePieces[:0]
				lineX = 0
				wrappedLine = true
				queue = append([]mdSpan{cur}, queue...)
				continue
			}

			if runesFit <= 0 {
				// Guaranteed forward progress even in ultra-narrow constraints.
				_, sz := utf8.DecodeRuneInString(cur.Text)
				head := cur
				head.Text = cur.Text[:sz]
				piece, _ = a.shapeSingleLineSpan(gtx, head, baseSize, baseCol, max(availW, 64), padX, true)
				runesFit = 1
			}
			if runesFit < totalRunes && !cur.Code {
				piece.width = piece.trimmedWidth
			}

			linePieces = append(linePieces, piece)
			lineX += piece.width + 2*padX

			if runesFit < totalRunes {
				flushVisualLine(linePieces)
				linePieces = linePieces[:0]
				lineX = 0
				wrappedLine = true

				byteOff := runeIndexToByteOffset(cur.Text, runesFit)
				rem := cur
				rem.Text = cur.Text[byteOff:]
				if rem.Text != "" {
					queue = append([]mdSpan{rem}, queue...)
				}
			}
		}

		if len(linePieces) > 0 {
			flushVisualLine(linePieces)
		}
	}

	dims := layout.Dimensions{Size: gtx.Constraints.Constrain(totalSize)}
	if hasFirstBaseline {
		dims.Baseline = dims.Size.Y - firstBaseline
	}
	return dims
}

func (a *App) shapeSingleLineSpan(
	gtx layout.Context,
	sp mdSpan,
	baseSize unit.Sp,
	baseCol color.NRGBA,
	availW int,
	padX int,
	atLineStart bool,
) (shapedPiece, int) {
	f := font.Font{Typeface: fonts.SansTypeface, Weight: font.Normal}
	sz := baseSize
	col := baseCol
	if sp.Code {
		f.Typeface = fonts.MonoTypeface
		sz = baseSize * 0.89
	}
	if sp.Bold {
		f.Weight = font.Bold
	}
	if sp.Italic && !sp.Code {
		f.Style = font.Italic
	}
	if sp.Link {
		col = uiPalette.Accent
	}

	wrapPol := text.WrapWords
	if atLineStart {
		wrapPol = text.WrapHeuristically
	}

	// MaxLines: 2 keeps line 1 non-truncating inside go-text/typesetting so
	// WrapHeuristically wraps strictly at UAX#14 word boundaries (only falling
	// back to grapheme splits when a single overlong token exceeds availW),
	// while bounding lookahead wrapping work to at most one extra line.
	sh := a.th.Shaper
	sh.LayoutString(text.Parameters{
		Font:             f,
		PxPerEm:          fixed.I(gtx.Sp(sz)),
		MaxLines:         2,
		MaxWidth:         availW,
		Truncator:        "\u200b",
		WrapPolicy:       wrapPol,
		Locale:           gtx.Locale,
		DisableSpaceTrim: true,
	}, sp.Text)

	colMacro := op.Record(gtx.Ops)
	paint.ColorOp{Color: col}.Add(gtx.Ops)
	colMat := colMacro.Stop()

	drawMacro := op.Record(gtx.Ops)
	var (
		glyphBuf    [32]text.Glyph
		line        = glyphBuf[:0]
		first       = true
		firstX      fixed.Int26_6
		baseline    int
		minX        int
		maxX        int
		trimmedMaxX int
		minY        int
		maxY        int
		runes       int
		lineOff     f32.Point
	)

	flushRun := func() {
		if len(line) == 0 {
			return
		}
		t := op.Affine(f32.AffineId().Offset(lineOff)).Push(gtx.Ops)
		path := sh.Shape(line)
		outline := clip.Outline{Path: path}.Op().Push(gtx.Ops)
		colMat.Add(gtx.Ops)
		paint.PaintOp{}.Add(gtx.Ops)
		outline.Pop()
		if bm := sh.Bitmaps(line); bm != (op.CallOp{}) {
			bm.Add(gtx.Ops)
		}
		t.Pop()
		line = line[:0]
	}

	for g, ok := sh.NextGlyph(); ok; g, ok = sh.NextGlyph() {
		if g.Flags&text.FlagTruncator != 0 {
			break
		}
		if g.Flags&text.FlagParagraphBreak != 0 {
			runes += int(g.Runes)
			break
		}
		runes += int(g.Runes)
		var gx1 int
		if first {
			first = false
			firstX = g.X
			baseline = int(g.Y)
			minX = 0
			gx1 = g.Advance.Ceil()
			maxX = gx1
			minY = int(g.Y) - g.Ascent.Ceil()
			maxY = int(g.Y) + g.Descent.Ceil()
		} else {
			gx0 := (g.X - firstX).Floor()
			gx1 = (g.X - firstX + g.Advance).Ceil()
			gy0 := int(g.Y) - g.Ascent.Ceil()
			gy1 := int(g.Y) + g.Descent.Ceil()
			if gx0 < minX {
				minX = gx0
			}
			if gx1 > maxX {
				maxX = gx1
			}
			if gy0 < minY {
				minY = gy0
			}
			if gy1 > maxY {
				maxY = gy1
			}
		}
		if g.Bounds.Min != g.Bounds.Max && gx1 > trimmedMaxX {
			trimmedMaxX = gx1
		}
		if len(line) == 0 {
			lineOff = f32.Pt(float32(g.X-firstX)/64.0, float32(g.Y))
		}
		line = append(line, g)
		if g.Flags&text.FlagLineBreak != 0 || len(line) == cap(line) {
			flushRun()
			if g.Flags&text.FlagLineBreak != 0 {
				break
			}
		}
	}
	flushRun()
	call := drawMacro.Stop()

	w := maxX - minX
	if w < 0 {
		w = 0
	}
	tw := trimmedMaxX - minX
	if tw < 0 {
		tw = 0
	}
	if tw > w {
		tw = w
	}
	h := maxY - minY
	if h < 0 {
		h = 0
	}
	asc := baseline - minY
	if asc < 0 {
		asc = 0
	}
	desc := maxY - baseline
	if desc < 0 {
		desc = 0
	}
	return shapedPiece{
		span:         sp,
		call:         call,
		width:        w,
		trimmedWidth: tw,
		height:       h,
		ascent:       asc,
		descent:      desc,
		padX:         padX,
	}, runes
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
			if part != "" {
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

// --- Pure-Go CommonMark + GFM Markdown Parser ---

func parseMarkdown(src string) mdDoc {
	norm := strings.ReplaceAll(src, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")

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
			sub := parseMarkdown(strings.Join(quoteLines, "\n"))
			blocks = append(blocks, mdBlock{
				Kind:  mdBlockQuote,
				Quote: sub.Blocks,
			})
			continue
		}

		// 5. GFM Pipe Table (header row + delimiter row).
		if i+1 < n {
			if headCells, aligns, ok := parseTableHeader(lines[i], lines[i+1]); ok {
				headSpans := make([][]mdSpan, len(headCells))
				for ci, c := range headCells {
					headSpans[ci] = parseInlineSpans(c)
				}
				i += 2
				var bodyRows [][][]mdSpan
				for i < n {
					rowTrim := strings.TrimSpace(lines[i])
					if rowTrim == "" || !strings.Contains(rowTrim, "|") {
						break
					}
					if _, _, _, isFence := parseFenceOpen(lines[i]); isFence {
						break
					}
					rawCells := splitTableRow(lines[i])
					rowSpans := make([][]mdSpan, len(rawCells))
					for ci, c := range rawCells {
						rowSpans[ci] = parseInlineSpans(c)
					}
					bodyRows = append(bodyRows, rowSpans)
					i++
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
			rawTexts := []string{item.Spans[0].Text}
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
					rawTexts = append(rawTexts, nextItem.Spans[0].Text)
					contentIndent = nextIndent
					i++
					continue
				}
				if leadingIndentCols(cur) >= max(2, contentIndent) {
					rawTexts[len(rawTexts)-1] += "\n" + curTrim
					i++
					continue
				}
				break
			}
			for idx := range items {
				items[idx].Spans = parseInlineSpans(rawTexts[idx])
			}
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
			if strings.HasSuffix(clean, `\`) && !strings.HasSuffix(clean, `\\`) {
				clean = strings.TrimSuffix(clean, `\`)
			}
			paraLines = append(paraLines, clean)
			i++
		}
		blocks = append(blocks, mdBlock{
			Kind:  mdBlockParagraph,
			Spans: parseInlineSpans(strings.Join(paraLines, "\n")),
		})
	}

	return mdDoc{Blocks: blocks}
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
	rest := s[1:]
	if strings.HasPrefix(rest, " ") {
		rest = rest[1:]
	}
	return rest, true
}

func parseListMarker(line string) (item mdListItem, contentIndent int, ok bool) {
	indent := leadingIndentCols(line)
	s := strings.TrimLeft(line, " \t")
	if len(s) < 2 {
		return mdListItem{}, 0, false
	}
	depth := indent / 2
	if depth > 4 {
		depth = 4
	}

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

func splitTableRow(line string) []string {
	s := strings.TrimSpace(line)
	if strings.HasPrefix(s, "|") {
		s = s[1:]
	}
	if strings.HasSuffix(s, "|") && !strings.HasSuffix(s, `\|`) {
		s = s[:len(s)-1]
	}
	var cells []string
	var buf strings.Builder
	inTicks := 0
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) && inTicks == 0 {
			if s[i+1] == '|' {
				buf.WriteByte('|')
			} else {
				buf.WriteByte('\\')
				buf.WriteByte(s[i+1])
			}
			i += 2
			continue
		}
		if s[i] == '`' {
			k := 0
			for i+k < len(s) && s[i+k] == '`' {
				k++
			}
			if inTicks == 0 {
				inTicks = k
			} else if inTicks == k {
				inTicks = 0
			}
			buf.WriteString(s[i : i+k])
			i += k
			continue
		}
		if s[i] == '|' && inTicks == 0 {
			cells = append(cells, strings.TrimSpace(buf.String()))
			buf.Reset()
			i++
			continue
		}
		buf.WriteByte(s[i])
		i++
	}
	cells = append(cells, strings.TrimSpace(buf.String()))
	return cells
}

// --- Inline Markdown Span Parser ---

func parseInlineSpans(s string) []mdSpan {
	raw := parseInlineStyled(s, mdSpan{})
	if len(raw) == 0 {
		return nil
	}
	// Coalesce adjacent spans with identical formatting attributes.
	out := make([]mdSpan, 0, len(raw))
	for _, sp := range raw {
		if sp.Text == "" {
			continue
		}
		if n := len(out); n > 0 && sameSpanStyle(out[n-1], sp) {
			out[n-1].Text += sp.Text
		} else {
			out = append(out, sp)
		}
	}
	return out
}

func sameSpanStyle(a, b mdSpan) bool {
	return a.Bold == b.Bold &&
		a.Italic == b.Italic &&
		a.Code == b.Code &&
		a.Strike == b.Strike &&
		a.Link == b.Link
}

func parseInlineStyled(s string, base mdSpan) []mdSpan {
	var out []mdSpan
	var plain strings.Builder

	flushPlain := func() {
		if plain.Len() > 0 {
			sp := base
			sp.Text = plain.String()
			out = append(out, sp)
			plain.Reset()
		}
	}

	for i := 0; i < len(s); {
		ch := s[i]

		// 1. Backslash escape of ASCII punctuation.
		if ch == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]) {
			plain.WriteByte(s[i+1])
			i += 2
			continue
		}

		// 2. Inline code span (`...` or ``...``).
		if ch == '`' {
			k := 0
			for i+k < len(s) && s[i+k] == '`' {
				k++
			}
			if closeIdx := findExactBacktickRun(s, i+k, k); closeIdx >= 0 {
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

		// 3. Inline link [label](url).
		if ch == '[' {
			if label, nextPos, ok := matchInlineLink(s, i); ok {
				flushPlain()
				linkBase := base
				linkBase.Link = true
				out = append(out, parseInlineStyled(label, linkBase)...)
				i = nextPos
				continue
			}
		}

		// 4. Strikethrough ~~...~~.
		if ch == '~' && i+1 < len(s) && s[i+1] == '~' {
			if closeIdx := findClosingDelimiter(s, i+2, "~~", false); closeIdx > i+2 {
				if !isSpaceAtStart(s[i+2:closeIdx]) && !isSpaceAtEnd(s[i+2:closeIdx]) {
					flushPlain()
					stBase := base
					stBase.Strike = true
					out = append(out, parseInlineStyled(s[i+2:closeIdx], stBase)...)
					i = closeIdx + 2
					continue
				}
			}
		}

		// 5. Emphasis & Strong (***...***, **...**, __...__, *...*, _..._).
		if ch == '*' || ch == '_' {
			isUnderscore := ch == '_'
			// Intraword underscore protection: foo_bar_baz must stay literal.
			if isUnderscore && i > 0 {
				prevRune, _ := utf8.DecodeLastRuneInString(s[:i])
				if unicode.IsLetter(prevRune) || unicode.IsDigit(prevRune) {
					plain.WriteByte(ch)
					i++
					continue
				}
			}

			run := 0
			for i+run < len(s) && s[i+run] == ch {
				run++
			}
			// Do not open emphasis on a bare leading-underscore snake_case identifier
			// such as _preferred_kex in prose so it cannot swallow a later _italic_ span.
			if isUnderscore && run == 1 && isLeadingSnakeIdentifier(s[i+1:]) {
				plain.WriteByte(ch)
				i++
				continue
			}
			for _, tryLen := range emphasisTryLengths(run) {
				delim := s[i : i+tryLen]
				bodyStart := i + tryLen
				if bodyStart >= len(s) {
					continue
				}
				firstBodyRune, _ := utf8.DecodeRuneInString(s[bodyStart:])
				if unicode.IsSpace(firstBodyRune) {
					continue
				}
				closeIdx := findClosingDelimiter(s, bodyStart, delim, isUnderscore)
				if closeIdx > bodyStart {
					flushPlain()
					emBase := base
					if tryLen >= 2 {
						emBase.Bold = true
					}
					if tryLen == 1 || tryLen == 3 {
						emBase.Italic = true
					}
					out = append(out, parseInlineStyled(s[bodyStart:closeIdx], emBase)...)
					i = closeIdx + tryLen
					goto nextChar
				}
			}
		}

		plain.WriteByte(ch)
		i++
	nextChar:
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

func findExactBacktickRun(s string, from int, want int) int {
	for i := from; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		k := 0
		for i+k < len(s) && s[i+k] == '`' {
			k++
		}
		if k == want {
			return i
		}
		i += k
	}
	return -1
}

func findClosingDelimiter(s string, from int, delim string, intrawordCheck bool) int {
	dLen := len(delim)
	ch := delim[0]
	for i := from; i+dLen <= len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		// Skip inline code spans so delimiters inside `code` never close outer emphasis!
		if s[i] == '`' {
			k := 0
			for i+k < len(s) && s[i+k] == '`' {
				k++
			}
			if closeTicks := findExactBacktickRun(s, i+k, k); closeTicks >= 0 {
				i = closeTicks + k
				continue
			}
			i += k
			continue
		}
		if s[i] != ch {
			i++
			continue
		}
		run := 0
		for i+run < len(s) && s[i+run] == ch {
			run++
		}
		if run < dLen {
			i += run
			continue
		}
		// A single * or _ must not steal one half of an inner ** or __ pair;
		// odd runs >= 3 (e.g. closing *italic **and bold***) can close both.
		if dLen == 1 && run%2 == 0 {
			i += run
			continue
		}
		// Consume the trailing dLen characters of a longer run so any leading
		// characters remain inside the body to close nested emphasis
		// (e.g. **bold *and italic*** -> body "bold *and italic*").
		candPos := i + (run - dLen)
		prevRune, _ := utf8.DecodeLastRuneInString(s[:i])
		if unicode.IsSpace(prevRune) {
			i += run
			continue
		}
		if intrawordCheck && i+run < len(s) {
			nextRune, _ := utf8.DecodeRuneInString(s[i+run:])
			if unicode.IsLetter(nextRune) || unicode.IsDigit(nextRune) {
				i += run
				continue
			}
		}
		return candPos
	}
	return -1
}

func matchInlineLink(s string, openBracket int) (label string, nextPos int, ok bool) {
	depth := 0
	closeBracket := -1
	for i := openBracket; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == '`' {
			k := 0
			for i+k < len(s) && s[i+k] == '`' {
				k++
			}
			if ct := findExactBacktickRun(s, i+k, k); ct >= 0 {
				i = ct + k
				continue
			}
			i += k
			continue
		}
		if s[i] == '[' {
			depth++
		} else if s[i] == ']' {
			depth--
			if depth == 0 {
				closeBracket = i
				break
			}
		}
		if s[i] == '\n' {
			return "", 0, false
		}
		i++
	}
	if closeBracket <= openBracket+1 || closeBracket+1 >= len(s) || s[closeBracket+1] != '(' {
		return "", 0, false
	}
	pDepth := 0
	for j := closeBracket + 1; j < len(s); j++ {
		if s[j] == '\\' && j+1 < len(s) {
			j++
			continue
		}
		if s[j] == '\n' {
			return "", 0, false
		}
		if s[j] == '(' {
			pDepth++
		} else if s[j] == ')' {
			pDepth--
			if pDepth == 0 {
				lbl := s[openBracket+1 : closeBracket]
				return lbl, j + 1, true
			}
		}
	}
	return "", 0, false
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

func isLeadingSnakeIdentifier(afterUnderscore string) bool {
	if afterUnderscore == "" {
		return false
	}
	sawAlnum := false
	sawInnerUnderscore := false
	var lastRune rune
	for off := 0; off < len(afterUnderscore); {
		r, sz := utf8.DecodeRuneInString(afterUnderscore[off:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sawAlnum = true
			lastRune = r
			off += sz
			continue
		}
		if r == '_' && sawAlnum {
			sawInnerUnderscore = true
			lastRune = r
			off += sz
			continue
		}
		break
	}
	return sawAlnum && sawInnerUnderscore && lastRune != '_'
}

func isASCIIPunct(b byte) bool {
	return (b >= '!' && b <= '/') ||
		(b >= ':' && b <= '@') ||
		(b >= '[' && b <= '`') ||
		(b >= '{' && b <= '~')
}
