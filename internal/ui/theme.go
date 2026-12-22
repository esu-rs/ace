package ui

import (
	"image"
	"image/color"
	"io"
	"strings"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/io/clipboard"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/ui/fonts"
)

// Palette defines ace's warm, papery light-mode color system.
type Palette struct {
	Bg         color.NRGBA
	Surface    color.NRGBA
	Card       color.NRGBA
	CardAlt    color.NRGBA
	Border     color.NRGBA
	GraphEdge  color.NRGBA
	Text       color.NRGBA
	TextMuted  color.NRGBA
	OnSolid    color.NRGBA
	Accent     color.NRGBA
	AccentSoft color.NRGBA
	Good       color.NRGBA
	GoodBg     color.NRGBA
	Warn       color.NRGBA
	WarnBg     color.NRGBA
	Danger     color.NRGBA
	DangerBg   color.NRGBA
	Violet     color.NRGBA
	VioletBg   color.NRGBA
	Teal       color.NRGBA
	TealBg     color.NRGBA
	GoodEdge   color.NRGBA
	LineNumber color.NRGBA
}

var uiPalette = Palette{
	Bg:         color.NRGBA{R: 246, G: 244, B: 236, A: 255}, // #F6F4EC — warm papery #f5f6f7-shifted canvas
	Surface:    color.NRGBA{R: 236, G: 232, B: 220, A: 255}, // #ECE8DC — warm archival oatmeal sidebars & bottom bar
	Card:       color.NRGBA{R: 252, G: 251, B: 247, A: 255}, // #FCFBF7 — crisp warm ivory card sheets
	CardAlt:    color.NRGBA{R: 241, G: 238, B: 228, A: 255}, // #F1EEE4 — warm parchment inset/decision container
	Border:     color.NRGBA{R: 213, G: 207, B: 192, A: 255}, // #D5CFC0 — warm stone hairline border
	GraphEdge:  color.NRGBA{R: 146, G: 139, B: 124, A: 255}, // #928B7C — legible resting DAG edge/arrowhead stroke
	Text:       color.NRGBA{R: 31, G: 35, B: 40, A: 255},    // #1F2328 — deep charcoal ink (14.35:1 on Bg)
	TextMuted:  color.NRGBA{R: 92, G: 90, B: 82, A: 255},    // #5C5A52 — warm slate-umber muted ink (6.27:1 on Bg)
	OnSolid:    color.NRGBA{R: 252, G: 251, B: 247, A: 255}, // #FCFBF7 — warm cream-white label on solid buttons
	Accent:     color.NRGBA{R: 26, G: 86, B: 176, A: 255},   // #1A56B0 — deep cobalt ink
	AccentSoft: color.NRGBA{R: 227, G: 236, B: 248, A: 255}, // #E3ECF8 — soft cobalt wash
	Good:       color.NRGBA{R: 21, G: 110, B: 67, A: 255},   // #156E43 — deep forest-emerald ink
	GoodBg:     color.NRGBA{R: 225, G: 241, B: 231, A: 255}, // #E1F1E7 — soft sage-mint wash
	Warn:       color.NRGBA{R: 148, G: 83, B: 5, A: 255},    // #945305 — deep ochre-amber ink
	WarnBg:     color.NRGBA{R: 248, G: 237, B: 214, A: 255}, // #F8EDD6 — soft warm amber wash
	Danger:     color.NRGBA{R: 184, G: 40, B: 40, A: 255},   // #B82828 — deep brick-crimson ink
	DangerBg:   color.NRGBA{R: 250, G: 227, B: 225, A: 255}, // #FAE3E1 — soft rose wash
	Violet:     color.NRGBA{R: 99, G: 52, B: 168, A: 255},   // #6334A8 — deep plum-violet ink
	VioletBg:   color.NRGBA{R: 237, G: 229, B: 248, A: 255}, // #EDE5F8 — soft lavender wash
	Teal:       color.NRGBA{R: 14, G: 100, B: 116, A: 255},  // #0E6474 — deep lagoon ink
	TealBg:     color.NRGBA{R: 219, G: 239, B: 242, A: 255}, // #DBEFF2 — soft lagoon wash
	GoodEdge:   color.NRGBA{R: 12, G: 60, B: 39, A: 255},    // #0C3C27 — dark green outline for GoodBg on Surface
	LineNumber: color.NRGBA{R: 132, G: 126, B: 110, A: 255}, // #847E6E — resting line numbers beside code
}

// Text sizes. Content is set in these; labels and other metadata (pills,
// buttons, and the bottom bar) stay smaller.
const (
	bodyTextSize      = unit.Sp(16.75) // narration, summaries, and requests
	reasoningTextSize = unit.Sp(15.5)
	secondaryTextSize = unit.Sp(15) // task titles, thoughts, and tool card details
	noteTextSize      = unit.Sp(14.5)
	codeTextSize      = unit.Sp(14.25) // commands and tool output
	minCodeTextSize   = unit.Sp(13.5)
	composerTextSize  = unit.Sp(16.5)
)

func newAceTheme() *material.Theme {
	th := material.NewTheme()
	th.Shaper = text.NewShaper(text.WithCollection(fonts.Collection()))
	th.Face = fonts.SansTypeface
	th.TextSize = unit.Sp(19)
	th.Palette = material.Palette{
		Bg:         uiPalette.Bg,
		Fg:         uiPalette.Text,
		ContrastBg: uiPalette.Accent,
		ContrastFg: uiPalette.OnSolid,
	}
	return th
}

func toneColors(tone string) (fg, bg color.NRGBA) {
	switch strings.ToLower(tone) {
	case "good", "allow", "done", "resolved":
		return uiPalette.Good, uiPalette.GoodBg
	case "warn", "ask_human", "assumption", "question", "awaiting_approval":
		return uiPalette.Warn, uiPalette.WarnBg
	case "danger", "error", "reject", "denied", "risk":
		return uiPalette.Danger, uiPalette.DangerBg
	case "finding":
		return uiPalette.Teal, uiPalette.TealBg
	case "violet", "idea", "reasoning":
		return uiPalette.Violet, uiPalette.VioletBg
	case "info", "lead", "active", "running":
		return uiPalette.Accent, uiPalette.AccentSoft
	default:
		return uiPalette.TextMuted, uiPalette.CardAlt
	}
}

func fillRect(gtx layout.Context, size image.Point, col color.NRGBA) {
	if size.X <= 0 || size.Y <= 0 {
		return
	}
	paint.FillShape(gtx.Ops, col, clip.Rect{Max: size}.Op())
}

func fillRoundedCard(gtx layout.Context, bg, border color.NRGBA, radius unit.Dp, pad unit.Dp, w layout.Widget) layout.Dimensions {
	outerMinX := gtx.Constraints.Min.X
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			wPx, hPx := gtx.Constraints.Min.X, gtx.Constraints.Min.Y
			if wPx <= 0 || hPx <= 0 {
				return layout.Dimensions{Size: gtx.Constraints.Min}
			}
			r := gtx.Dp(radius)
			maxR := wPx / 2
			if hPx/2 < maxR {
				maxR = hPx / 2
			}
			if r > maxR {
				r = maxR
			}
			rect := image.Rect(0, 0, wPx, hPx)
			rr := clip.UniformRRect(rect, r)
			if bg.A > 0 {
				paint.FillShape(gtx.Ops, bg, rr.Op(gtx.Ops))
			}
			if border.A > 0 {
				paint.FillShape(gtx.Ops, border, clip.Stroke{
					Path:  rr.Path(gtx.Ops),
					Width: 1,
				}.Op())
			}
			return layout.Dimensions{Size: gtx.Constraints.Min}
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			if outerMinX > gtx.Constraints.Min.X {
				if outerMinX > gtx.Constraints.Max.X {
					gtx.Constraints.Min.X = gtx.Constraints.Max.X
				} else {
					gtx.Constraints.Min.X = outerMinX
				}
			}
			return layout.UniformInset(pad).Layout(gtx, w)
		}),
	)
}

// drawShadowBelow draws the shadow that a box of the given size casts on what
// lies below it.
func drawShadowBelow(gtx layout.Context, size image.Point) {
	h := gtx.Dp(unit.Dp(9))
	defer op.Offset(image.Pt(0, size.Y)).Push(gtx.Ops).Pop()
	defer clip.Rect{Max: image.Pt(size.X, h)}.Push(gtx.Ops).Pop()
	shade := uiPalette.Text
	shade.A = 70
	faded := shade
	faded.A = 0
	paint.LinearGradientOp{Stop2: f32.Pt(0, float32(h)), Color1: shade, Color2: faded}.Add(gtx.Ops)
	paint.PaintOp{}.Add(gtx.Ops)
}

func drawPill(gtx layout.Context, th *material.Theme, label string, fg, bg color.NRGBA) layout.Dimensions {
	return drawOutlinedPill(gtx, th, label, fg, bg, color.NRGBA{})
}

// drawOutlinedPill is drawPill with a thin outline, for a pill whose fill is
// close to the color behind it. A transparent edge draws none.
func drawOutlinedPill(gtx layout.Context, th *material.Theme, label string, fg, bg, edge color.NRGBA) layout.Dimensions {
	gtx.Constraints.Min = image.Point{}
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			if gtx.Constraints.Min.X <= 0 || gtx.Constraints.Min.Y <= 0 {
				return layout.Dimensions{Size: gtx.Constraints.Min}
			}
			rr := clip.UniformRRect(image.Rectangle{Max: gtx.Constraints.Min}, gtx.Dp(unit.Dp(5)))
			paint.FillShape(gtx.Ops, bg, rr.Op(gtx.Ops))
			if edge.A > 0 {
				paint.FillShape(gtx.Ops, edge, clip.Stroke{Path: rr.Path(gtx.Ops), Width: float32(max(gtx.Dp(1), 1))}.Op())
			}
			return layout.Dimensions{Size: gtx.Constraints.Min}
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3), Left: unit.Dp(7), Right: unit.Dp(7)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				lbl := material.Caption(th, label)
				lbl.Color = fg
				lbl.Font.Weight = font.SemiBold
				lbl.TextSize = unit.Sp(12.5)
				return lbl.Layout(gtx)
			})
		}),
	)
}

func drawActionButton(gtx layout.Context, th *material.Theme, btn *widget.Clickable, label string, fg, bg color.NRGBA) layout.Dimensions {
	gtx.Constraints.Min = image.Point{}
	return btn.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		gtx.Constraints.Min = image.Point{}
		return layout.Stack{}.Layout(gtx,
			layout.Expanded(func(gtx layout.Context) layout.Dimensions {
				if gtx.Constraints.Min.X <= 0 || gtx.Constraints.Min.Y <= 0 {
					return layout.Dimensions{Size: gtx.Constraints.Min}
				}
				r := gtx.Dp(unit.Dp(6))
				rect := image.Rect(0, 0, gtx.Constraints.Min.X, gtx.Constraints.Min.Y)
				c := bg
				isLightFill := approxLuma(bg) > 170
				if btn.Hovered() {
					c = hoverShade(c)
				}
				rr := clip.UniformRRect(rect, r)
				paint.FillShape(gtx.Ops, c, rr.Op(gtx.Ops))
				if isLightFill {
					paint.FillShape(gtx.Ops, uiPalette.Border, clip.Stroke{
						Path:  rr.Path(gtx.Ops),
						Width: 1,
					}.Op())
				}
				return layout.Dimensions{Size: gtx.Constraints.Min}
			}),
			layout.Stacked(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(12), Right: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Body2(th, label)
					lbl.Color = fg
					lbl.Font.Weight = font.SemiBold
					lbl.TextSize = unit.Sp(13.5)
					return lbl.Layout(gtx)
				})
			}),
		)
	})
}

func approxLuma(c color.NRGBA) int {
	return (int(c.R)*299 + int(c.G)*587 + int(c.B)*114) / 1000
}

func hoverShade(c color.NRGBA) color.NRGBA {
	if approxLuma(c) > 170 {
		sub := func(v, d uint8) uint8 {
			if v < d {
				return 0
			}
			return v - d
		}
		return color.NRGBA{R: sub(c.R, 11), G: sub(c.G, 11), B: sub(c.B, 13), A: c.A}
	}
	add := func(v, d uint8) uint8 {
		if int(v)+int(d) > 255 {
			return 255
		}
		return v + d
	}
	return color.NRGBA{R: add(c.R, 18), G: add(c.G, 18), B: add(c.B, 18), A: c.A}
}

func copyToClipboard(gtx layout.Context, text string) {
	gtx.Execute(clipboard.WriteCmd{
		Type: "application/text",
		Data: io.NopCloser(strings.NewReader(text)),
	})
}

func drawDividerH(gtx layout.Context) layout.Dimensions {
	size := image.Pt(gtx.Constraints.Max.X, 1)
	fillRect(gtx, size, uiPalette.Border)
	return layout.Dimensions{Size: size}
}

func drawDividerV(gtx layout.Context) layout.Dimensions {
	size := image.Pt(1, gtx.Constraints.Max.Y)
	fillRect(gtx, size, uiPalette.Border)
	return layout.Dimensions{Size: size}
}

// drawChevron renders a crisp GPU vector disclosure chevron (down when expanded,
// right when collapsed), replacing Unicode U+25BE/U+25B8 which are absent from
// IBM Plex's glyph table and Gio's Common-script shaper fallback.
func drawChevron(gtx layout.Context, expanded bool, col color.NRGBA) layout.Dimensions {
	size := gtx.Dp(unit.Dp(14))
	if size < 10 {
		size = 10
	}
	sw := float32(gtx.Dp(unit.Dp(1.8)))
	if sw < 1.4 {
		sw = 1.4
	}
	s := float32(size)
	var p clip.Path
	p.Begin(gtx.Ops)
	if expanded {
		p.MoveTo(f32.Pt(0.20*s, 0.36*s))
		p.LineTo(f32.Pt(0.50*s, 0.68*s))
		p.LineTo(f32.Pt(0.80*s, 0.36*s))
	} else {
		p.MoveTo(f32.Pt(0.36*s, 0.20*s))
		p.LineTo(f32.Pt(0.68*s, 0.50*s))
		p.LineTo(f32.Pt(0.36*s, 0.80*s))
	}
	paint.FillShape(gtx.Ops, col, clip.Stroke{Path: p.End(), Width: sw}.Op())
	return layout.Dimensions{Size: image.Pt(size, size)}
}

// drawScrollToBottomButton renders a floating circular downward-arrow button,
// size across, shown while a pane is detached above the end of its content.
func drawScrollToBottomButton(gtx layout.Context, btn *widget.Clickable, size unit.Dp) layout.Dimensions {
	gtx.Constraints.Min = image.Point{}
	return btn.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		d := max(gtx.Dp(size), 20)
		bg := uiPalette.Accent
		if btn.Hovered() {
			bg = hoverShade(bg)
		}
		el := clip.Ellipse{Max: image.Pt(d, d)}
		paint.FillShape(gtx.Ops, bg, el.Op(gtx.Ops))
		ringW := float32(gtx.Dp(unit.Dp(1.5)))
		if ringW < 1 {
			ringW = 1
		}
		paint.FillShape(gtx.Ops, uiPalette.OnSolid, clip.Stroke{Path: el.Path(gtx.Ops), Width: ringW}.Op())

		sw := float32(gtx.Dp(unit.Dp(2.1)))
		if sw < 1.6 {
			sw = 1.6
		}
		s := float32(d)
		var shaft clip.Path
		shaft.Begin(gtx.Ops)
		shaft.MoveTo(f32.Pt(0.50*s, 0.26*s))
		shaft.LineTo(f32.Pt(0.50*s, 0.70*s))
		paint.FillShape(gtx.Ops, uiPalette.OnSolid, clip.Stroke{Path: shaft.End(), Width: sw}.Op())

		var head clip.Path
		head.Begin(gtx.Ops)
		head.MoveTo(f32.Pt(0.31*s, 0.53*s))
		head.LineTo(f32.Pt(0.50*s, 0.72*s))
		head.LineTo(f32.Pt(0.69*s, 0.53*s))
		paint.FillShape(gtx.Ops, uiPalette.OnSolid, clip.Stroke{Path: head.End(), Width: sw}.Op())
		return layout.Dimensions{Size: image.Pt(d, d)}
	})
}

// drawTaskStatusIcon renders the leading 16dp task-state indicator in TASK MAP:
// native IBM Plex glyphs for Done (✓ U+2713) and Skipped (– U+2013), and crisp
// GPU vector circles for Active and Pending (since U+25CF/U+25CB are absent in IBM Plex).
func drawTaskStatusIcon(gtx layout.Context, th *material.Theme, st hitl.TaskStatus) layout.Dimensions {
	box := gtx.Dp(unit.Dp(16))
	if box < 12 {
		box = 12
	}
	switch st {
	case hitl.TaskDone:
		c := gtx
		c.Constraints.Min = image.Pt(box, 0)
		c.Constraints.Max.X = box
		lbl := material.Caption(th, "✓")
		lbl.Color = uiPalette.Good
		lbl.Font.Weight = font.Bold
		lbl.Alignment = text.Middle
		return lbl.Layout(c)

	case hitl.TaskSkipped:
		c := gtx
		c.Constraints.Min = image.Pt(box, 0)
		c.Constraints.Max.X = box
		lbl := material.Caption(th, "–")
		lbl.Color = uiPalette.TextMuted
		lbl.Font.Weight = font.Bold
		lbl.Alignment = text.Middle
		return lbl.Layout(c)

	case hitl.TaskActive:
		r := gtx.Dp(unit.Dp(5))
		if r < 3 {
			r = 3
		}
		cx, cy := box/2, box/2
		el := clip.Ellipse{
			Min: image.Pt(cx-r, cy-r),
			Max: image.Pt(cx+r, cy+r),
		}
		paint.FillShape(gtx.Ops, uiPalette.Accent, el.Op(gtx.Ops))
		return layout.Dimensions{Size: image.Pt(box, box)}

	default: // TaskPending
		r := gtx.Dp(unit.Dp(5))
		if r < 3 {
			r = 3
		}
		sw := float32(gtx.Dp(unit.Dp(1.5)))
		if sw < 1.1 {
			sw = 1.1
		}
		cx, cy := box/2, box/2
		el := clip.Ellipse{
			Min: image.Pt(cx-r, cy-r),
			Max: image.Pt(cx+r, cy+r),
		}
		paint.FillShape(gtx.Ops, uiPalette.TextMuted, clip.Stroke{Path: el.Path(gtx.Ops), Width: sw}.Op())
		return layout.Dimensions{Size: image.Pt(box, box)}
	}
}

// drawRadioIcon renders a 16dp GPU vector radio indicator (outer ring + optional
// inner dot), replacing missing U+25CB/U+25CF glyphs.
func drawRadioIcon(gtx layout.Context, selected bool, col color.NRGBA) layout.Dimensions {
	size := gtx.Dp(unit.Dp(16))
	if size < 12 {
		size = 12
	}
	pad := gtx.Dp(unit.Dp(1.5))
	if pad < 1 {
		pad = 1
	}
	sw := float32(gtx.Dp(unit.Dp(1.6)))
	if sw < 1.2 {
		sw = 1.2
	}
	outer := clip.Ellipse{
		Min: image.Pt(pad, pad),
		Max: image.Pt(size-pad, size-pad),
	}
	paint.FillShape(gtx.Ops, col, clip.Stroke{Path: outer.Path(gtx.Ops), Width: sw}.Op())
	if selected {
		innerPad := gtx.Dp(unit.Dp(4.5))
		if innerPad <= pad {
			innerPad = pad + 2
		}
		if size-innerPad > innerPad {
			inner := clip.Ellipse{
				Min: image.Pt(innerPad, innerPad),
				Max: image.Pt(size-innerPad, size-innerPad),
			}
			paint.FillShape(gtx.Ops, col, inner.Op(gtx.Ops))
		}
	}
	return layout.Dimensions{Size: image.Pt(size, size)}
}

// drawCheckboxIcon renders a 16dp GPU vector checkbox indicator, replacing
// missing U+2610/U+2611 ballot-box glyphs.
func drawCheckboxIcon(gtx layout.Context, checked bool, col color.NRGBA) layout.Dimensions {
	size := gtx.Dp(unit.Dp(16))
	if size < 12 {
		size = 12
	}
	pad := gtx.Dp(unit.Dp(1))
	rect := image.Rect(pad, pad, size-pad, size-pad)
	rr := clip.UniformRRect(rect, gtx.Dp(unit.Dp(3)))
	sw := float32(gtx.Dp(unit.Dp(1.6)))
	if sw < 1.3 {
		sw = 1.3
	}
	if !checked {
		paint.FillShape(gtx.Ops, col, clip.Stroke{Path: rr.Path(gtx.Ops), Width: sw}.Op())
		return layout.Dimensions{Size: image.Pt(size, size)}
	}
	paint.FillShape(gtx.Ops, col, rr.Op(gtx.Ops))
	s := float32(size)
	var p clip.Path
	p.Begin(gtx.Ops)
	p.MoveTo(f32.Pt(0.26*s, 0.52*s))
	p.LineTo(f32.Pt(0.44*s, 0.70*s))
	p.LineTo(f32.Pt(0.76*s, 0.32*s))
	paint.FillShape(gtx.Ops, uiPalette.OnSolid, clip.Stroke{Path: p.End(), Width: sw}.Op())
	return layout.Dimensions{Size: image.Pt(size, size)}
}
