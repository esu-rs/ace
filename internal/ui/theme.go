package ui

import (
	"image"
	"image/color"
	"io"
	"strings"

	"gioui.org/font"
	"gioui.org/font/gofont"
	"gioui.org/io/clipboard"
	"gioui.org/layout"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

// Palette defines ace's high-contrast dark slate developer color system.
type Palette struct {
	Bg         color.NRGBA
	Surface    color.NRGBA
	Card       color.NRGBA
	CardAlt    color.NRGBA
	Border     color.NRGBA
	Text       color.NRGBA
	TextMuted  color.NRGBA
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
}

var darkPalette = Palette{
	Bg:         color.NRGBA{R: 15, G: 19, B: 26, A: 255},
	Surface:    color.NRGBA{R: 22, G: 27, B: 36, A: 255},
	Card:       color.NRGBA{R: 29, G: 36, B: 49, A: 255},
	CardAlt:    color.NRGBA{R: 35, G: 43, B: 58, A: 255},
	Border:     color.NRGBA{R: 48, G: 59, B: 79, A: 255},
	Text:       color.NRGBA{R: 233, G: 238, B: 247, A: 255},
	TextMuted:  color.NRGBA{R: 146, G: 160, B: 184, A: 255},
	Accent:     color.NRGBA{R: 88, G: 166, B: 255, A: 255},
	AccentSoft: color.NRGBA{R: 31, G: 55, B: 89, A: 255},
	Good:       color.NRGBA{R: 52, G: 211, B: 153, A: 255},
	GoodBg:     color.NRGBA{R: 18, G: 56, B: 46, A: 255},
	Warn:       color.NRGBA{R: 251, G: 191, B: 36, A: 255},
	WarnBg:     color.NRGBA{R: 66, G: 52, B: 20, A: 255},
	Danger:     color.NRGBA{R: 248, G: 113, B: 113, A: 255},
	DangerBg:   color.NRGBA{R: 72, G: 27, B: 31, A: 255},
	Violet:     color.NRGBA{R: 167, G: 139, B: 250, A: 255},
	VioletBg:   color.NRGBA{R: 46, G: 35, B: 74, A: 255},
}

func newAceTheme() *material.Theme {
	th := material.NewTheme()
	th.Shaper = text.NewShaper(text.WithCollection(gofont.Collection()))
	th.Palette = material.Palette{
		Bg:         darkPalette.Bg,
		Fg:         darkPalette.Text,
		ContrastBg: darkPalette.Accent,
		ContrastFg: color.NRGBA{R: 10, G: 14, B: 20, A: 255},
	}
	return th
}

func toneColors(tone string) (fg, bg color.NRGBA) {
	switch strings.ToLower(tone) {
	case "good", "allow", "done", "resolved":
		return darkPalette.Good, darkPalette.GoodBg
	case "warn", "ask_human", "assumption", "question", "awaiting_approval":
		return darkPalette.Warn, darkPalette.WarnBg
	case "danger", "error", "reject", "denied", "risk":
		return darkPalette.Danger, darkPalette.DangerBg
	case "violet", "idea", "reasoning":
		return darkPalette.Violet, darkPalette.VioletBg
	case "info", "lead", "active", "running":
		return darkPalette.Accent, darkPalette.AccentSoft
	default:
		return darkPalette.TextMuted, darkPalette.CardAlt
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

func drawPill(gtx layout.Context, th *material.Theme, label string, fg, bg color.NRGBA) layout.Dimensions {
	gtx.Constraints.Min = image.Point{}
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			if gtx.Constraints.Min.X <= 0 || gtx.Constraints.Min.Y <= 0 {
				return layout.Dimensions{Size: gtx.Constraints.Min}
			}
			r := gtx.Dp(unit.Dp(5))
			rect := image.Rect(0, 0, gtx.Constraints.Min.X, gtx.Constraints.Min.Y)
			paint.FillShape(gtx.Ops, bg, clip.UniformRRect(rect, r).Op(gtx.Ops))
			return layout.Dimensions{Size: gtx.Constraints.Min}
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: unit.Dp(2), Bottom: unit.Dp(2), Left: unit.Dp(6), Right: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				lbl := material.Caption(th, label)
				lbl.Color = fg
				lbl.Font.Weight = font.SemiBold
				lbl.TextSize = unit.Sp(11)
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
				if btn.Hovered() {
					c = brighten(c, 16)
				}
				paint.FillShape(gtx.Ops, c, clip.UniformRRect(rect, r).Op(gtx.Ops))
				return layout.Dimensions{Size: gtx.Constraints.Min}
			}),
			layout.Stacked(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: unit.Dp(5), Bottom: unit.Dp(5), Left: unit.Dp(10), Right: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Body2(th, label)
					lbl.Color = fg
					lbl.Font.Weight = font.SemiBold
					lbl.TextSize = unit.Sp(12)
					return lbl.Layout(gtx)
				})
			}),
		)
	})
}

func brighten(c color.NRGBA, delta uint8) color.NRGBA {
	add := func(v, d uint8) uint8 {
		if int(v)+int(d) > 255 {
			return 255
		}
		return v + d
	}
	return color.NRGBA{R: add(c.R, delta), G: add(c.G, delta), B: add(c.B, delta), A: c.A}
}

func copyToClipboard(gtx layout.Context, text string) {
	gtx.Execute(clipboard.WriteCmd{
		Type: "application/text",
		Data: io.NopCloser(strings.NewReader(text)),
	})
}

func drawDividerH(gtx layout.Context) layout.Dimensions {
	size := image.Pt(gtx.Constraints.Max.X, 1)
	fillRect(gtx, size, darkPalette.Border)
	return layout.Dimensions{Size: size}
}

func drawDividerV(gtx layout.Context) layout.Dimensions {
	size := image.Pt(1, gtx.Constraints.Max.Y)
	fillRect(gtx, size, darkPalette.Border)
	return layout.Dimensions{Size: size}
}
