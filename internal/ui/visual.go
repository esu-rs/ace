package ui

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/io/event"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/ui/fonts"
)

// panelRuntime holds persistent interactive state (slider positions, toggle
// booleans, pan/zoom camera) for one agent-authored VisualPanel across frames.
type panelRuntime struct {
	state       map[string]any
	baseState   map[string]any
	computed    map[string]string
	sliders     map[string]*widget.Float
	bools       map[string]*widget.Bool
	clicks      map[string]*widget.Clickable
	editors     map[string]*widget.Editor
	editorBinds map[string]string
	graphs      map[string]*graphCamera
}

type graphCamera struct {
	panX       float32
	panY       float32
	zoom       float32
	dragging   bool
	dragLast   f32.Point
	dragMoved  bool
	resetClick widget.Clickable
}

func cloneSingleValue(v any) any {
	m := hitl.CloneAnyMap(map[string]any{"v": v})
	return m["v"]
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func newPanelRuntime(initial map[string]any, computed map[string]string) *panelRuntime {
	st := hitl.CloneAnyMap(initial)
	if st == nil {
		st = make(map[string]any)
	}
	base := hitl.CloneAnyMap(initial)
	if base == nil {
		base = make(map[string]any)
	}
	return &panelRuntime{
		state:       st,
		baseState:   base,
		computed:    cloneStringMap(computed),
		sliders:     make(map[string]*widget.Float),
		bools:       make(map[string]*widget.Bool),
		clicks:      make(map[string]*widget.Clickable),
		editors:     make(map[string]*widget.Editor),
		editorBinds: make(map[string]string),
		graphs:      make(map[string]*graphCamera),
	}
}

func (r *panelRuntime) notifyStateChanged(gtx layout.Context, env map[string]any) {
	fresh := hitl.EvalComputed(r.state, r.computed)
	for k := range env {
		delete(env, k)
	}
	for k, v := range fresh {
		env[k] = v
	}
	gtx.Execute(op.InvalidateCmd{})
}

func (r *panelRuntime) syncEditorsToState() {
	for edKey, bind := range r.editorBinds {
		if bind == "" {
			continue
		}
		if ed, ok := r.editors[edKey]; ok {
			r.state[bind] = ed.Text()
		}
	}
}

func (r *panelRuntime) slider(key string, initial float32) *widget.Float {
	if f, ok := r.sliders[key]; ok {
		return f
	}
	f := &widget.Float{Value: initial}
	r.sliders[key] = f
	return f
}

func (r *panelRuntime) toggle(key string, initial bool) *widget.Bool {
	if b, ok := r.bools[key]; ok {
		return b
	}
	b := &widget.Bool{Value: initial}
	r.bools[key] = b
	return b
}

func (r *panelRuntime) click(key string) *widget.Clickable {
	if c, ok := r.clicks[key]; ok {
		return c
	}
	c := &widget.Clickable{}
	r.clicks[key] = c
	return c
}

func (r *panelRuntime) editor(key, bind, initial string) *widget.Editor {
	r.editorBinds[key] = bind
	if ed, ok := r.editors[key]; ok {
		return ed
	}
	ed := &widget.Editor{SingleLine: true}
	ed.SetText(initial)
	r.editors[key] = ed
	return ed
}

func (r *panelRuntime) graphCam(key string) *graphCamera {
	if g, ok := r.graphs[key]; ok {
		return g
	}
	g := &graphCamera{zoom: 1.0}
	r.graphs[key] = g
	return g
}

func (a *App) runtimeForPanel(scopeKey string, panel hitl.VisualPanel) *panelRuntime {
	if scopeKey == "" {
		scopeKey = panel.ID
	}
	rt, ok := a.panelRuntimes[scopeKey]
	if !ok {
		rt = newPanelRuntime(panel.State, panel.Computed)
		a.panelRuntimes[scopeKey] = rt
		return rt
	}
	rt.computed = cloneStringMap(panel.Computed)
	for k, v := range panel.State {
		baseVal, hadBase := rt.baseState[k]
		_, exists := rt.state[k]
		if !exists || !hadBase || !reflect.DeepEqual(baseVal, v) {
			rt.baseState[k] = cloneSingleValue(v)
			rt.state[k] = cloneSingleValue(v)
			if s, isStr := v.(string); isStr {
				for edKey, bind := range rt.editorBinds {
					if bind == k {
						if ed, ok := rt.editors[edKey]; ok && ed.Text() != s {
							ed.SetText(s)
						}
					}
				}
			}
		}
	}
	return rt
}

// layoutVisualPanel walks a declarative hitl.VisualPanel directly in Gio's
// immediate-mode frame loop, evaluating computed expressions at 60 FPS.
// embeddedInDecision distinguishes blocking decision-bound visuals (whose live
// state is sent automatically on Submit) from standalone exploratory visuals
// (which stay local to the UI).
func (a *App) layoutVisualPanel(gtx layout.Context, scopeKey string, panel hitl.VisualPanel, embeddedInDecision bool) layout.Dimensions {
	rt := a.runtimeForPanel(scopeKey, panel)
	env := hitl.EvalComputed(rt.state, panel.Computed)

	badgeText, badgeFg, badgeBg := "EXPLORATORY • LOCAL ONLY", uiPalette.TextMuted, uiPalette.CardAlt
	hintText := "Controls update this view locally; mention chosen values in your prompt to send them to ace."
	if embeddedInDecision {
		badgeText, badgeFg, badgeBg = "STATE INCLUDED ON SUBMIT", uiPalette.Good, uiPalette.GoodBg
		hintText = "Interactive control values and node selections here are included automatically when you submit this decision."
	}

	return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(12), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceBetween, Alignment: layout.Middle}.Layout(gtx,
							layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
								lbl := material.Body1(a.th, hitl.InterpolateTemplate(panel.Title, env))
								lbl.Font.Weight = font.Bold
								lbl.Color = uiPalette.Text
								return lbl.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return drawPill(gtx, a.th, badgeText, badgeFg, badgeBg)
							}),
						)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if panel.Subtitle == "" {
							return layout.Dimensions{}
						}
						lbl := material.Caption(a.th, hitl.InterpolateTemplate(panel.Subtitle, env))
						lbl.Color = uiPalette.TextMuted
						return layout.Inset{Top: unit.Dp(2)}.Layout(gtx, lbl.Layout)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						lbl := material.Caption(a.th, hintText)
						lbl.Color = uiPalette.TextMuted
						lbl.TextSize = unit.Sp(12.5)
						return layout.Inset{Top: unit.Dp(3)}.Layout(gtx, lbl.Layout)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutUINode(gtx, rt, env, panel.ID, panel.Root, 0)
			}),
		)
	})
}

func (a *App) layoutUINode(gtx layout.Context, rt *panelRuntime, env map[string]any, path string, node hitl.UINode, depth int) layout.Dimensions {
	if depth > hitl.MaxVisualDepth {
		return layout.Dimensions{}
	}

	switch node.Type {
	case "vstack":
		children := make([]layout.FlexChild, 0, len(node.Children)*2)
		for i, ch := range node.Children {
			idx, child := i, ch
			if i > 0 {
				children = append(children, layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout))
			}
			children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutUINode(gtx, rt, env, fmt.Sprintf("%s.v%d", path, idx), child, depth+1)
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)

	case "hstack", "grid":
		children := make([]layout.FlexChild, 0, len(node.Children)*2)
		for i, ch := range node.Children {
			idx, child := i, ch
			if i > 0 {
				children = append(children, layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout))
			}
			children = append(children, layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return a.layoutUINode(gtx, rt, env, fmt.Sprintf("%s.h%d", path, idx), child, depth+1)
			}))
		}
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Start}.Layout(gtx, children...)

	case "card":
		return fillRoundedCard(gtx, uiPalette.CardAlt, uiPalette.Border, unit.Dp(6), unit.Dp(10), func(gtx layout.Context) layout.Dimensions {
			var parts []layout.FlexChild
			if node.Title != "" {
				parts = append(parts, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Body2(a.th, hitl.InterpolateTemplate(node.Title, env))
					lbl.Font.Weight = font.SemiBold
					lbl.Color = uiPalette.Text
					return layout.Inset{Bottom: unit.Dp(6)}.Layout(gtx, lbl.Layout)
				}))
			}
			for i, ch := range node.Children {
				idx, child := i, ch
				if i > 0 {
					parts = append(parts, layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout))
				}
				parts = append(parts, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutUINode(gtx, rt, env, fmt.Sprintf("%s.c%d", path, idx), child, depth+1)
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, parts...)
		})

	case "text":
		txt := hitl.InterpolateTemplate(node.Text, env)
		lbl := material.Body2(a.th, txt)
		lbl.Color = uiPalette.Text
		if node.Tone == "muted" {
			lbl.Color = uiPalette.TextMuted
		}
		return lbl.Layout(gtx)

	case "callout":
		fg, bg := toneColors(node.Tone)
		return fillRoundedCard(gtx, bg, fg, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
			lbl := material.Body2(a.th, hitl.InterpolateTemplate(node.Text, env))
			lbl.Color = fg
			return lbl.Layout(gtx)
		})

	case "metric":
		fg, _ := toneColors(node.Tone)
		borderCol := uiPalette.Border
		if node.Tone != "" {
			borderCol = fg
		}
		valStr := resolveNodeValue(node.Value, env)
		if node.Unit != "" {
			valStr += " " + node.Unit
		}
		return fillRoundedCard(gtx, uiPalette.Bg, borderCol, unit.Dp(6), unit.Dp(10), func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, hitl.InterpolateTemplate(node.Label, env))
					lbl.Color = uiPalette.TextMuted
					return lbl.Layout(gtx)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.H6(a.th, valStr)
					lbl.Font.Weight = font.Bold
					lbl.Color = fg
					return layout.Inset{Top: unit.Dp(2)}.Layout(gtx, lbl.Layout)
				}),
			)
		})

	case "table":
		return a.layoutTableNode(gtx, env, node)

	case "diff":
		return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
			children := make([]layout.FlexChild, 0, len(node.DiffLines))
			for _, ln := range node.DiffLines {
				line := ln
				children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, line)
					lbl.Font.Typeface = fonts.MonoTypeface
					lbl.TextSize = unit.Sp(13)
					switch {
					case strings.HasPrefix(line, "+"):
						lbl.Color = uiPalette.Good
					case strings.HasPrefix(line, "-"):
						lbl.Color = uiPalette.Danger
					case strings.HasPrefix(line, "@@"):
						lbl.Color = uiPalette.Accent
					default:
						lbl.Color = uiPalette.TextMuted
					}
					return lbl.Layout(gtx)
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
		})

	case "slider":
		return a.layoutSliderNode(gtx, rt, env, path, node)

	case "toggle":
		return a.layoutToggleNode(gtx, rt, env, path, node)

	case "select":
		return a.layoutSelectNode(gtx, rt, env, path, node)

	case "checkbox_group":
		return a.layoutCheckboxGroupNode(gtx, rt, env, path, node)

	case "text_input":
		return a.layoutTextInputNode(gtx, rt, env, path, node)

	case "graph":
		return a.layoutGraphNode(gtx, rt, env, path, node.Graph)

	case "plot":
		return a.layoutPlotNode(gtx, env, node.Plot)

	case "canvas":
		return a.layoutCanvasNode(gtx, env, node.Canvas)
	}
	return layout.Dimensions{}
}

func (a *App) layoutTableNode(gtx layout.Context, env map[string]any, node hitl.UINode) layout.Dimensions {
	var rows []layout.FlexChild
	if len(node.Columns) > 0 {
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			cols := make([]layout.FlexChild, len(node.Columns))
			for i, col := range node.Columns {
				c := col
				cols[i] = layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, hitl.InterpolateTemplate(c, env))
					lbl.Font.Weight = font.Bold
					lbl.Color = uiPalette.Accent
					return layout.UniformInset(unit.Dp(4)).Layout(gtx, lbl.Layout)
				})
			}
			return layout.Flex{Axis: layout.Horizontal}.Layout(gtx, cols...)
		}))
		rows = append(rows, layout.Rigid(drawDividerH))
	}
	for rIdx, row := range node.Rows {
		r := row
		alt := rIdx%2 == 1
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Stack{}.Layout(gtx,
				layout.Expanded(func(gtx layout.Context) layout.Dimensions {
					if alt {
						fillRect(gtx, gtx.Constraints.Min, uiPalette.CardAlt)
					}
					return layout.Dimensions{Size: gtx.Constraints.Min}
				}),
				layout.Stacked(func(gtx layout.Context) layout.Dimensions {
					cols := make([]layout.FlexChild, len(r))
					for i, cell := range r {
						c := cell
						cols[i] = layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							lbl := material.Caption(a.th, hitl.InterpolateTemplate(c, env))
							lbl.Color = uiPalette.Text
							return layout.UniformInset(unit.Dp(4)).Layout(gtx, lbl.Layout)
						})
					}
					return layout.Flex{Axis: layout.Horizontal}.Layout(gtx, cols...)
				}),
			)
		}))
	}
	return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(4), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func safeNormRange(val, minV, maxV float64) float32 {
	if math.IsNaN(val) || math.IsNaN(minV) || math.IsNaN(maxV) || maxV <= minV {
		return 0
	}
	if val <= minV {
		return 0
	}
	if val >= maxV {
		return 1
	}
	span := maxV - minV
	var ratio float64
	if math.IsInf(span, 1) {
		ratio = (val*0.5 - minV*0.5) / (maxV*0.5 - minV*0.5)
	} else {
		ratio = (val - minV) / span
	}
	if math.IsNaN(ratio) || ratio < 0 {
		return 0
	}
	if ratio > 1 {
		return 1
	}
	return float32(ratio)
}

func lerpRange(minV, maxV, t float64) float64 {
	if t <= 0 {
		return minV
	}
	if t >= 1 {
		return maxV
	}
	return (1-t)*minV + t*maxV
}

func (a *App) layoutSliderNode(gtx layout.Context, rt *panelRuntime, env map[string]any, path string, node hitl.UINode) layout.Dimensions {
	minV := node.Min
	maxV := node.Max
	if math.IsNaN(minV) || math.IsInf(minV, 0) {
		minV = 0
	}
	if math.IsNaN(maxV) || math.IsInf(maxV, 0) || maxV <= minV {
		maxV = minV + 100
	}
	cur := minV
	if node.Bind != "" {
		if f, ok := anyToFloat(rt.state[node.Bind]); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
			cur = f
		}
	}
	if cur < minV {
		cur = minV
	}
	if cur > maxV {
		cur = maxV
	}
	norm := safeNormRange(cur, minV, maxV)
	sl := rt.slider(path+"."+node.Bind, norm)
	if sl.Update(gtx) {
		val := lerpRange(minV, maxV, float64(sl.Value))
		if node.Step > 0 && !math.IsNaN(node.Step) && !math.IsInf(node.Step, 0) {
			steps := math.Round((val - minV) / node.Step)
			if !math.IsNaN(steps) && !math.IsInf(steps, 0) {
				val = minV + steps*node.Step
			}
		}
		if val < minV {
			val = minV
		}
		if val > maxV {
			val = maxV
		}
		cur = val
		norm = safeNormRange(cur, minV, maxV)
		if node.Bind != "" {
			prev, hasPrev := anyToFloat(rt.state[node.Bind])
			rt.state[node.Bind] = val
			if !hasPrev || prev != val {
				rt.notifyStateChanged(gtx, env)
			}
		}
	}
	if !sl.Dragging() {
		sl.Value = norm
	}

	valLabel := formatFloatTrim(cur)
	if node.Unit != "" {
		valLabel += " " + node.Unit
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceBetween, Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, hitl.InterpolateTemplate(node.Label, env))
					lbl.Color = uiPalette.Text
					lbl.Font.Weight = font.SemiBold
					return lbl.Layout(gtx)
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, valLabel)
					lbl.Color = uiPalette.Accent
					lbl.Font.Typeface = fonts.MonoTypeface
					return lbl.Layout(gtx)
				}),
			)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min.X = gtx.Constraints.Max.X
			s := material.Slider(a.th, sl)
			s.Color = uiPalette.Accent
			return s.Layout(gtx)
		}),
	)
}

func (a *App) layoutToggleNode(gtx layout.Context, rt *panelRuntime, env map[string]any, path string, node hitl.UINode) layout.Dimensions {
	initVal := false
	if b, ok := rt.state[node.Bind].(bool); ok {
		initVal = b
	}
	tb := rt.toggle(path+"."+node.Bind, initVal)
	tb.Value = initVal
	if tb.Update(gtx) && node.Bind != "" {
		rt.state[node.Bind] = tb.Value
		rt.notifyStateChanged(gtx, env)
	}
	sw := material.Switch(a.th, tb, node.Label)
	sw.Color.Enabled = uiPalette.Accent
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(sw.Layout),
		layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Body2(a.th, hitl.InterpolateTemplate(node.Label, env))
			lbl.Color = uiPalette.Text
			return lbl.Layout(gtx)
		}),
	)
}

func (a *App) layoutSelectNode(gtx layout.Context, rt *panelRuntime, env map[string]any, path string, node hitl.UINode) layout.Dimensions {
	cur, _ := rt.state[node.Bind].(string)
	var rows []layout.FlexChild
	if node.Label != "" {
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, hitl.InterpolateTemplate(node.Label, env))
			lbl.Color = uiPalette.TextMuted
			return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
		}))
	}
	hasDescriptions := false
	for _, opt := range node.Options {
		if opt.Description != "" {
			hasDescriptions = true
			break
		}
	}
	if hasDescriptions {
		for _, opt := range node.Options {
			o := opt
			clk := rt.click(path + ".opt." + o.ID)
			if clk.Clicked(gtx) && node.Bind != "" && cur != o.ID {
				rt.state[node.Bind] = o.ID
				cur = o.ID
				rt.notifyStateChanged(gtx, env)
			}
			selected := cur == o.ID
			bg, border := uiPalette.Bg, uiPalette.Border
			titleCol := uiPalette.Text
			iconCol := uiPalette.TextMuted
			if selected {
				bg, border = uiPalette.AccentSoft, uiPalette.Accent
				titleCol = uiPalette.Accent
				iconCol = uiPalette.Accent
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return fillRoundedCard(gtx, bg, border, unit.Dp(6), unit.Dp(7), func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											return drawRadioIcon(gtx, selected, iconCol)
										}),
										layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
										layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
											lbl := material.Body2(a.th, o.Label)
											lbl.Font.Weight = font.SemiBold
											lbl.Color = titleCol
											return lbl.Layout(gtx)
										}),
									)
								}),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									if o.Description == "" {
										return layout.Dimensions{}
									}
									lbl := material.Caption(a.th, o.Description)
									lbl.Color = uiPalette.TextMuted
									return layout.Inset{Left: unit.Dp(22), Top: unit.Dp(2)}.Layout(gtx, lbl.Layout)
								}),
							)
						})
					})
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	}

	btnChildren := make([]layout.FlexChild, 0, len(node.Options)*2)
	for i, opt := range node.Options {
		o := opt
		if i > 0 {
			btnChildren = append(btnChildren, layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout))
		}
		clk := rt.click(path + ".opt." + o.ID)
		if clk.Clicked(gtx) && node.Bind != "" && cur != o.ID {
			rt.state[node.Bind] = o.ID
			cur = o.ID
			rt.notifyStateChanged(gtx, env)
		}
		fg, bg := uiPalette.Text, uiPalette.Bg
		if cur == o.ID {
			fg, bg = uiPalette.OnSolid, uiPalette.Accent
		}
		btnChildren = append(btnChildren, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return drawActionButton(gtx, a.th, clk, o.Label, fg, bg)
		}))
	}
	rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal}.Layout(gtx, btnChildren...)
	}))
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

func checkboxMapToSlice(sel map[string]bool, options []hitl.Option) []string {
	out := make([]string, 0, len(sel))
	seen := make(map[string]bool, len(options))
	for _, opt := range options {
		seen[opt.ID] = true
		if sel[opt.ID] {
			out = append(out, opt.ID)
		}
	}
	var extras []string
	for k, on := range sel {
		if on && !seen[k] {
			extras = append(extras, k)
		}
	}
	sort.Strings(extras)
	out = append(out, extras...)
	return out
}

func (a *App) layoutCheckboxGroupNode(gtx layout.Context, rt *panelRuntime, env map[string]any, path string, node hitl.UINode) layout.Dimensions {
	selected := normalizeCheckboxState(rt.state[node.Bind])
	var rows []layout.FlexChild
	if node.Label != "" {
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, hitl.InterpolateTemplate(node.Label, env))
			lbl.Color = uiPalette.TextMuted
			return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
		}))
	}
	mutated := false
	for _, opt := range node.Options {
		o := opt
		b := rt.toggle(path+".chk."+o.ID, selected[o.ID])
		b.Value = selected[o.ID]
		if b.Update(gtx) {
			selected[o.ID] = b.Value
			mutated = true
		}
		cb := material.CheckBox(a.th, b, o.Label)
		cb.Color = uiPalette.Accent
		cb.IconColor = uiPalette.Accent
		rows = append(rows, layout.Rigid(cb.Layout))
		if o.Description != "" {
			desc := o.Description
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Caption(a.th, desc)
				lbl.Color = uiPalette.TextMuted
				return layout.Inset{Left: unit.Dp(28), Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
			}))
		}
	}
	if node.Bind != "" {
		rt.state[node.Bind] = checkboxMapToSlice(selected, node.Options)
		if mutated {
			rt.notifyStateChanged(gtx, env)
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

func (a *App) layoutTextInputNode(gtx layout.Context, rt *panelRuntime, env map[string]any, path string, node hitl.UINode) layout.Dimensions {
	initText, _ := rt.state[node.Bind].(string)
	ed := rt.editor(path+"."+node.Bind, node.Bind, initText)
	dims := layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if node.Label == "" {
				return layout.Dimensions{}
			}
			lbl := material.Caption(a.th, hitl.InterpolateTemplate(node.Label, env))
			lbl.Color = uiPalette.TextMuted
			return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, lbl.Layout)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
				e := material.Editor(a.th, ed, node.Placeholder)
				e.Color = uiPalette.Text
				e.HintColor = uiPalette.TextMuted
				return e.Layout(gtx)
			})
		}),
	)
	if node.Bind != "" {
		newText := ed.Text()
		prev, ok := rt.state[node.Bind].(string)
		if !ok || prev != newText {
			rt.state[node.Bind] = newText
			rt.notifyStateChanged(gtx, env)
		}
	}
	return dims
}

// layoutGraphNode renders an auto-laid-out flowchart/DAG using Gio's GPU vector
// paths (clip.Path, clip.Stroke, op.Affine) with smooth pan, zoom, and click selection.
func (a *App) layoutGraphNode(gtx layout.Context, rt *panelRuntime, env map[string]any, path string, spec *hitl.GraphSpec) layout.Dimensions {
	if spec == nil || len(spec.Nodes) == 0 {
		return layout.Dimensions{}
	}
	cam := rt.graphCam(path)
	if cam.resetClick.Clicked(gtx) {
		cam.panX, cam.panY, cam.zoom = 0, 0, 1.0
		gtx.Execute(op.InvalidateCmd{})
	}

	lay := hitl.ComputeGraphLayout(spec)
	dpr := gtx.Metric.PxPerDp
	if dpr <= 0 {
		dpr = 1
	}
	height := gtx.Dp(unit.Dp(280))
	desiredH := int((lay.Height + 24) * dpr)
	if desiredH < height && lay.Height > 120 {
		height = desiredH
	}
	size := image.Pt(gtx.Constraints.Max.X, height)
	if size.X <= 0 || size.Y <= 0 {
		return layout.Dimensions{}
	}
	effZoom := cam.zoom * dpr

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceBetween, Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, fmt.Sprintf("Flowchart (%d nodes) — drag to pan, scroll to zoom, click node to select", len(spec.Nodes)))
					lbl.Color = uiPalette.TextMuted
					return lbl.Layout(gtx)
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return drawActionButton(gtx, a.th, &cam.resetClick, "Reset view", uiPalette.Text, uiPalette.Bg)
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			areaClip := clip.UniformRRect(image.Rect(0, 0, size.X, size.Y), gtx.Dp(unit.Dp(6))).Push(gtx.Ops)
			paint.Fill(gtx.Ops, uiPalette.Bg)

			// Register pointer hit area for pan, zoom, and node selection.
			event.Op(gtx.Ops, cam)
			for {
				ev, ok := gtx.Event(pointer.Filter{
					Target:  cam,
					Kinds:   pointer.Press | pointer.Drag | pointer.Release | pointer.Cancel | pointer.Scroll,
					ScrollX: pointer.ScrollRange{Min: -500, Max: 500},
					ScrollY: pointer.ScrollRange{Min: -500, Max: 500},
				})
				if !ok {
					break
				}
				pe, ok := ev.(pointer.Event)
				if !ok {
					continue
				}
				switch pe.Kind {
				case pointer.Press:
					cam.dragging = true
					cam.dragMoved = false
					cam.dragLast = pe.Position
				case pointer.Drag:
					if cam.dragging {
						dx := pe.Position.X - cam.dragLast.X
						dy := pe.Position.Y - cam.dragLast.Y
						if math.Abs(float64(dx))+math.Abs(float64(dy)) > 2 {
							cam.dragMoved = true
						}
						cam.panX += dx
						cam.panY += dy
						cam.dragLast = pe.Position
						gtx.Execute(op.InvalidateCmd{})
					}
				case pointer.Release:
					if cam.dragging && !cam.dragMoved && spec.SelectBind != "" {
						// Inverse transform physical pointer coordinate into logical graph space.
						gx := (pe.Position.X - cam.panX) / effZoom
						gy := (pe.Position.Y - cam.panY) / effZoom
						for _, ln := range lay.Nodes {
							if gx >= ln.X && gx <= ln.X+ln.W && gy >= ln.Y && gy <= ln.Y+ln.H {
								if rt.state[spec.SelectBind] != ln.Node.ID {
									rt.state[spec.SelectBind] = ln.Node.ID
									rt.notifyStateChanged(gtx, env)
								}
								break
							}
						}
					}
					cam.dragging = false
				case pointer.Cancel:
					cam.dragging = false
				case pointer.Scroll:
					factor := float32(1.0)
					if pe.Scroll.Y < 0 {
						factor = 1.12
					} else if pe.Scroll.Y > 0 {
						factor = 0.89
					}
					nextZoom := cam.zoom * factor
					if nextZoom < 0.4 {
						nextZoom = 0.4
					}
					if nextZoom > 2.5 {
						nextZoom = 2.5
					}
					if cam.zoom != nextZoom {
						cam.zoom = nextZoom
						gtx.Execute(op.InvalidateCmd{})
					}
				}
			}

			// Apply unified affine transform (HiDPI scale + zoom + pan).
			// Child text inside this transform uses 1x metric so boxes and labels scale together cleanly.
			aff := f32.AffineId().Scale(f32.Pt(0, 0), f32.Pt(effZoom, effZoom)).Offset(f32.Pt(cam.panX, cam.panY))
			tr := op.Affine(aff).Push(gtx.Ops)
			graphGtx := gtx
			graphGtx.Metric = unit.Metric{PxPerDp: 1, PxPerSp: 1}

			selectedID, _ := rt.state[spec.SelectBind].(string)

			// Draw cubic Bézier edges + arrowheads.
			for _, le := range lay.Edges {
				edgeCol := uiPalette.GraphEdge
				strokeW := float32(1.8)
				if le.Edge.Highlight != "" {
					if v, err := hitl.EvalExpr(le.Edge.Highlight, env); err == nil && truthy(v) {
						edgeCol = uiPalette.Accent
						strokeW = 2.8
					}
				}
				if selectedID != "" && (le.Edge.From == selectedID || le.Edge.To == selectedID) {
					edgeCol = uiPalette.Accent
					strokeW = 2.6
				}

				if le.Edge.Dashed {
					drawDashedCubic(gtx.Ops, f32.Pt(le.X0, le.Y0), f32.Pt(le.CX1, le.CY1), f32.Pt(le.CX2, le.CY2), f32.Pt(le.X1, le.Y1), edgeCol, strokeW)
				} else {
					var p clip.Path
					p.Begin(gtx.Ops)
					p.MoveTo(f32.Pt(le.X0, le.Y0))
					p.CubeTo(f32.Pt(le.CX1, le.CY1), f32.Pt(le.CX2, le.CY2), f32.Pt(le.X1, le.Y1))
					paint.FillShape(gtx.Ops, edgeCol, clip.Stroke{Path: p.End(), Width: strokeW}.Op())
				}

				// Draw clean directional arrowhead at (X1, Y1).
				drawArrowHead(gtx.Ops, f32.Pt(le.CX2, le.CY2), f32.Pt(le.X1, le.Y1), edgeCol)

				if le.Edge.Label != "" {
					lblOff := op.Offset(image.Pt(int(le.LabelX)-24, int(le.LabelY)-8)).Push(gtx.Ops)
					lGtx := graphGtx
					lGtx.Constraints = layout.Constraints{Max: image.Pt(110, 20)}
					lbl := material.Caption(a.th, hitl.InterpolateTemplate(le.Edge.Label, env))
					lbl.Color = uiPalette.TextMuted
					lbl.TextSize = unit.Sp(11.5)
					lbl.Layout(lGtx)
					lblOff.Pop()
				}
			}

			// Draw node boxes.
			for _, ln := range lay.Nodes {
				fg, bg := toneColors(ln.Node.Tone)
				if ln.Node.Tone == "" {
					fg, bg = uiPalette.Text, uiPalette.Card
				}
				borderCol := uiPalette.Border
				borderW := float32(1.4)
				if ln.Node.Highlight != "" {
					if v, err := hitl.EvalExpr(ln.Node.Highlight, env); err == nil && truthy(v) {
						borderCol = uiPalette.Warn
						borderW = 2.4
					}
				}
				if selectedID != "" && ln.Node.ID == selectedID {
					borderCol = uiPalette.Accent
					borderW = 2.6
				}

				rect := image.Rect(int(ln.X), int(ln.Y), int(ln.X+ln.W), int(ln.Y+ln.H))
				rr := clip.UniformRRect(rect, 8)
				paint.FillShape(gtx.Ops, bg, rr.Op(gtx.Ops))
				paint.FillShape(gtx.Ops, borderCol, clip.Stroke{Path: rr.Path(gtx.Ops), Width: borderW}.Op())

				off := op.Offset(image.Pt(int(ln.X)+8, int(ln.Y)+7)).Push(gtx.Ops)
				nGtx := graphGtx
				nGtx.Constraints = layout.Constraints{Max: image.Pt(int(ln.W)-16, int(ln.H)-12)}
				layout.Flex{Axis: layout.Vertical}.Layout(nGtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						lbl := material.Caption(a.th, hitl.InterpolateTemplate(ln.Node.Label, env))
						lbl.Color = fg
						lbl.Font.Weight = font.Bold
						lbl.TextSize = unit.Sp(12.5)
						lbl.MaxLines = 1
						return lbl.Layout(gtx)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if ln.Node.Subtitle == "" {
							return layout.Dimensions{}
						}
						lbl := material.Caption(a.th, hitl.InterpolateTemplate(ln.Node.Subtitle, env))
						lbl.Color = uiPalette.TextMuted
						lbl.TextSize = unit.Sp(11.5)
						lbl.MaxLines = 1
						return lbl.Layout(gtx)
					}),
				)
				off.Pop()
			}

			tr.Pop()
			areaClip.Pop()

			// Outer border.
			outerRR := clip.UniformRRect(image.Rect(0, 0, size.X, size.Y), gtx.Dp(unit.Dp(6)))
			paint.FillShape(gtx.Ops, uiPalette.Border, clip.Stroke{Path: outerRR.Path(gtx.Ops), Width: 1}.Op())
			return layout.Dimensions{Size: size}
		}),
	)
}

func drawDashedCubic(ops *op.Ops, p0, c1, c2, p1 f32.Point, col color.NRGBA, width float32) {
	const steps = 24
	eval := func(t float32) f32.Point {
		u := 1 - t
		b0 := u * u * u
		b1 := 3 * u * u * t
		b2 := 3 * u * t * t
		b3 := t * t * t
		return f32.Pt(
			b0*p0.X+b1*c1.X+b2*c2.X+b3*p1.X,
			b0*p0.Y+b1*c1.Y+b2*c2.Y+b3*p1.Y,
		)
	}
	for i := 0; i < steps; i += 2 {
		a := eval(float32(i) / float32(steps))
		b := eval(float32(i+1) / float32(steps))
		var p clip.Path
		p.Begin(ops)
		p.MoveTo(a)
		p.LineTo(b)
		paint.FillShape(ops, col, clip.Stroke{Path: p.End(), Width: width}.Op())
	}
}

func drawArrowHead(ops *op.Ops, from, to f32.Point, col color.NRGBA) {
	dx := float64(to.X - from.X)
	dy := float64(to.Y - from.Y)
	dist := math.Hypot(dx, dy)
	if dist < 1e-3 {
		return
	}
	ux, uy := dx/dist, dy/dist
	const arrowLen = 8.0
	const arrowHalfW = 4.0
	bx := float64(to.X) - ux*arrowLen
	by := float64(to.Y) - uy*arrowLen
	px, py := -uy*arrowHalfW, ux*arrowHalfW

	var p clip.Path
	p.Begin(ops)
	p.MoveTo(to)
	p.LineTo(f32.Pt(float32(bx+px), float32(by+py)))
	p.LineTo(f32.Pt(float32(bx-px), float32(by-py)))
	p.Close()
	paint.FillShape(ops, col, clip.Outline{Path: p.End()}.Op())
}

// layoutPlotNode renders 2D line, bar, or scatter tradeoff plots directly via
// Gio GPU paths, re-evaluating formula series live as knobs move.
func (a *App) layoutPlotNode(gtx layout.Context, env map[string]any, spec *hitl.PlotSpec) layout.Dimensions {
	if spec == nil || len(spec.Series) == 0 {
		return layout.Dimensions{}
	}

	type resolvedSeries struct {
		name   string
		col    color.NRGBA
		points []hitl.PlotPoint
	}
	seriesColors := []color.NRGBA{uiPalette.Accent, uiPalette.Good, uiPalette.Warn, uiPalette.Violet, uiPalette.Danger}

	var allSeries []resolvedSeries
	minX, maxX := math.Inf(1), math.Inf(-1)
	minY, maxY := math.Inf(1), math.Inf(-1)

	for si, s := range spec.Series {
		col := seriesColors[si%len(seriesColors)]
		if c, ok := parseColor(s.Color); ok {
			col = c
		}
		var pts []hitl.PlotPoint
		if s.Formula != "" {
			samples := s.Samples
			if samples <= 1 {
				samples = 48
			}
			if samples > 1000 {
				samples = 1000
			}
			x0, x1 := spec.XMin, spec.XMax
			if math.IsNaN(x0) || math.IsInf(x0, 0) || math.IsNaN(x1) || math.IsInf(x1, 0) || x1 <= x0 {
				x0, x1 = 0, 10
			}
			localEnv := make(map[string]any, len(env)+1)
			for k, v := range env {
				localEnv[k] = v
			}
			for i := 0; i < samples; i++ {
				t := float64(i) / float64(samples-1)
				x := lerpRange(x0, x1, t)
				localEnv["x"] = x
				if y, err := hitl.EvalNumber(s.Formula, localEnv); err == nil && !math.IsNaN(y) && !math.IsInf(y, 0) {
					pts = append(pts, hitl.PlotPoint{X: x, Y: y})
				}
			}
		} else {
			for _, pt := range s.Points {
				if !math.IsNaN(pt.X) && !math.IsInf(pt.X, 0) && !math.IsNaN(pt.Y) && !math.IsInf(pt.Y, 0) {
					pts = append(pts, pt)
				}
			}
		}
		for _, pt := range pts {
			if pt.X < minX {
				minX = pt.X
			}
			if pt.X > maxX {
				maxX = pt.X
			}
			if pt.Y < minY {
				minY = pt.Y
			}
			if pt.Y > maxY {
				maxY = pt.Y
			}
		}
		allSeries = append(allSeries, resolvedSeries{name: s.Name, col: col, points: pts})
	}
	if math.IsInf(minX, 1) || math.IsInf(minY, 1) {
		return layout.Dimensions{}
	}
	kind := strings.ToLower(spec.Kind)
	if kind == "bar" {
		if minY > 0 {
			minY = 0
		}
		if maxY < 0 {
			maxY = 0
		}
	}
	if maxX == minX {
		maxX = minX + 1
	}
	if maxY == minY {
		maxY = minY + 1
	}

	w := gtx.Constraints.Max.X
	h := gtx.Dp(unit.Dp(210))
	if w <= 0 || h <= 0 {
		return layout.Dimensions{}
	}
	padL := float32(gtx.Dp(unit.Dp(48)))
	padR := float32(gtx.Dp(unit.Dp(16)))
	padT := float32(gtx.Dp(unit.Dp(16)))
	padB := float32(gtx.Dp(unit.Dp(28)))
	plotW := float32(w) - padL - padR
	plotH := float32(h) - padT - padB
	if plotW < 40 {
		plotW = 40
	}
	if plotH < 24 {
		plotH = 24
	}

	mapX := func(x float64) float32 { return padL + safeNormRange(x, minX, maxX)*plotW }
	mapY := func(y float64) float32 { return padT + plotH - safeNormRange(y, minY, maxY)*plotH }

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			var legend []layout.FlexChild
			if spec.Title != "" {
				legend = append(legend, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, hitl.InterpolateTemplate(spec.Title, env))
					lbl.Font.Weight = font.SemiBold
					lbl.Color = uiPalette.Text
					return layout.Inset{Right: unit.Dp(12)}.Layout(gtx, lbl.Layout)
				}))
			}
			if spec.YLabel != "" {
				legend = append(legend, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, "Y: "+hitl.InterpolateTemplate(spec.YLabel, env))
					lbl.Color = uiPalette.TextMuted
					return layout.Inset{Right: unit.Dp(10)}.Layout(gtx, lbl.Layout)
				}))
			}
			for _, rs := range allSeries {
				s := rs
				legend = append(legend, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Inset{Right: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return drawPill(gtx, a.th, s.name, s.col, uiPalette.CardAlt)
					})
				}))
			}
			return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, legend...)
			})
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			rect := image.Rect(0, 0, w, h)
			rr := clip.UniformRRect(rect, gtx.Dp(unit.Dp(6)))
			paint.FillShape(gtx.Ops, uiPalette.Bg, rr.Op(gtx.Ops))
			plotClip := rr.Push(gtx.Ops)

			// Gridlines and axes.
			for g := 0; g <= 4; g++ {
				y := padT + plotH*float32(g)/4
				var gp clip.Path
				gp.Begin(gtx.Ops)
				gp.MoveTo(f32.Pt(padL, y))
				gp.LineTo(f32.Pt(padL+plotW, y))
				paint.FillShape(gtx.Ops, uiPalette.Border, clip.Stroke{Path: gp.End(), Width: 0.7}.Op())
			}

			zeroY := mapY(0)
			for _, rs := range allSeries {
				if len(rs.points) == 0 {
					continue
				}
				switch kind {
				case "bar":
					barW := plotW / float32(len(rs.points)*2+1)
					if barW < 4 {
						barW = 4
					}
					for _, pt := range rs.points {
						px := mapX(pt.X)
						py := mapY(pt.Y)
						r := image.Rect(int(px-barW/2), int(py), int(px+barW/2), int(zeroY))
						paint.FillShape(gtx.Ops, rs.col, clip.Rect(r).Op())
					}
				case "scatter":
					for _, pt := range rs.points {
						cx, cy := mapX(pt.X), mapY(pt.Y)
						paint.FillShape(gtx.Ops, rs.col, clip.Ellipse{
							Min: image.Pt(int(cx-4), int(cy-4)),
							Max: image.Pt(int(cx+4), int(cy+4)),
						}.Op(gtx.Ops))
					}
				default: // line
					if len(rs.points) == 1 {
						cx, cy := mapX(rs.points[0].X), mapY(rs.points[0].Y)
						r := gtx.Dp(unit.Dp(4))
						paint.FillShape(gtx.Ops, rs.col, clip.Ellipse{
							Min: image.Pt(int(cx)-r, int(cy)-r),
							Max: image.Pt(int(cx)+r, int(cy)+r),
						}.Op(gtx.Ops))
					} else {
						var lp clip.Path
						lp.Begin(gtx.Ops)
						for i, pt := range rs.points {
							p := f32.Pt(mapX(pt.X), mapY(pt.Y))
							if i == 0 {
								lp.MoveTo(p)
							} else {
								lp.LineTo(p)
							}
						}
						paint.FillShape(gtx.Ops, rs.col, clip.Stroke{Path: lp.End(), Width: 2.2}.Op())
					}
				}
			}

			// Axis range labels.
			drawSmallTextAt(gtx, a.th, formatFloatTrim(maxY), 4, int(padT)-4, uiPalette.TextMuted)
			drawSmallTextAt(gtx, a.th, formatFloatTrim(minY), 4, int(padT+plotH)-8, uiPalette.TextMuted)
			drawSmallTextAt(gtx, a.th, formatFloatTrim(minX), int(padL), int(padT+plotH)+6, uiPalette.TextMuted)
			drawSmallTextAt(gtx, a.th, formatFloatTrim(maxX), int(padL+plotW)-32, int(padT+plotH)+6, uiPalette.TextMuted)
			if spec.XLabel != "" {
				drawSmallTextAt(gtx, a.th, hitl.InterpolateTemplate(spec.XLabel, env), int(padL+plotW/2)-24, int(padT+plotH)+6, uiPalette.TextMuted)
			}

			plotClip.Pop()
			paint.FillShape(gtx.Ops, uiPalette.Border, clip.Stroke{Path: rr.Path(gtx.Ops), Width: 1}.Op())
			return layout.Dimensions{Size: image.Pt(w, h)}
		}),
	)
}

func clampCanvasCoord(v float64) float32 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	const maxCanvasCoord = 100_000.0
	if v > maxCanvasCoord {
		return maxCanvasCoord
	}
	if v < -maxCanvasCoord {
		return -maxCanvasCoord
	}
	return float32(v)
}

// layoutCanvasNode renders declarative 2D vector primitives scaled cleanly into
// the panel width via Gio's GPU vector pipeline.
func (a *App) layoutCanvasNode(gtx layout.Context, env map[string]any, spec *hitl.CanvasSpec) layout.Dimensions {
	if spec == nil {
		return layout.Dimensions{}
	}
	specW := spec.Width
	if specW <= 0 || math.IsNaN(specW) || math.IsInf(specW, 0) {
		specW = 600
	} else if specW > 10_000 {
		specW = 10_000
	}
	specH := spec.Height
	if specH <= 0 || math.IsNaN(specH) || math.IsInf(specH, 0) {
		specH = 320
	} else if specH > 10_000 {
		specH = 10_000
	}
	availW := float32(gtx.Constraints.Max.X)
	if availW <= 0 {
		return layout.Dimensions{}
	}
	dpr := gtx.Metric.PxPerDp
	if dpr <= 0 {
		dpr = 1
	}
	scale := availW / float32(specW)
	if maxScale := 1.5 * dpr; scale > maxScale {
		scale = maxScale
	}
	if scale <= 0 || math.IsNaN(float64(scale)) || math.IsInf(float64(scale), 0) {
		return layout.Dimensions{}
	}
	w := int(float32(specW) * scale)
	h := int(float32(specH) * scale)
	if w <= 0 || h <= 0 {
		return layout.Dimensions{}
	}
	rect := image.Rect(0, 0, w, h)
	rr := clip.UniformRRect(rect, gtx.Dp(unit.Dp(6)))
	paint.FillShape(gtx.Ops, uiPalette.Bg, rr.Op(gtx.Ops))

	st := clip.Rect(rect).Push(gtx.Ops)
	tr := op.Affine(f32.AffineId().Scale(f32.Pt(0, 0), f32.Pt(scale, scale))).Push(gtx.Ops)
	canvasGtx := gtx
	canvasGtx.Metric = unit.Metric{PxPerDp: 1, PxPerSp: 1}

	resolveCoord := func(static float64, expr string) float32 {
		if expr != "" {
			if v, err := hitl.EvalNumber(expr, env); err == nil {
				return clampCanvasCoord(v)
			}
		}
		return clampCanvasCoord(static)
	}

	for _, sh := range spec.Shapes {
		fillCol, hasFill := parseColor(sh.Fill)
		strokeCol, hasStroke := parseColor(sh.Stroke)
		sw := float32(1.8)
		if sh.Width > 0 && !math.IsNaN(sh.Width) && !math.IsInf(sh.Width, 0) {
			if sh.Width < 0.5 {
				sw = 0.5
			} else if sh.Width > 500 {
				sw = 500
			} else {
				sw = float32(sh.Width)
			}
		}
		x := resolveCoord(sh.X, sh.XExpr)
		y := resolveCoord(sh.Y, sh.YExpr)
		swDim := resolveCoord(sh.W, sh.WExpr)
		shDim := resolveCoord(sh.H, sh.HExpr)
		r := resolveCoord(sh.R, sh.RExpr)

		switch sh.Kind {
		case "rect":
			if swDim <= 0 || shDim <= 0 {
				continue
			}
			b := image.Rect(int(x), int(y), int(x+swDim), int(y+shDim))
			cr := clip.UniformRRect(b, 4)
			if hasFill {
				paint.FillShape(gtx.Ops, fillCol, cr.Op(gtx.Ops))
			}
			if hasStroke {
				paint.FillShape(gtx.Ops, strokeCol, clip.Stroke{Path: cr.Path(gtx.Ops), Width: sw}.Op())
			}
		case "circle":
			if r <= 0 {
				continue
			}
			el := clip.Ellipse{
				Min: image.Pt(int(x-r), int(y-r)),
				Max: image.Pt(int(x+r), int(y+r)),
			}
			if hasFill {
				paint.FillShape(gtx.Ops, fillCol, el.Op(gtx.Ops))
			}
			if hasStroke {
				paint.FillShape(gtx.Ops, strokeCol, clip.Stroke{Path: el.Path(gtx.Ops), Width: sw}.Op())
			}
		case "line":
			var p clip.Path
			p.Begin(gtx.Ops)
			p.MoveTo(f32.Pt(x, y))
			p.LineTo(f32.Pt(clampCanvasCoord(sh.X2), clampCanvasCoord(sh.Y2)))
			col := strokeCol
			if !hasStroke {
				col = uiPalette.Accent
			}
			paint.FillShape(gtx.Ops, col, clip.Stroke{Path: p.End(), Width: sw}.Op())
		case "bezier":
			var p clip.Path
			p.Begin(gtx.Ops)
			p.MoveTo(f32.Pt(x, y))
			p.CubeTo(
				f32.Pt(clampCanvasCoord(sh.CX1), clampCanvasCoord(sh.CY1)),
				f32.Pt(clampCanvasCoord(sh.CX2), clampCanvasCoord(sh.CY2)),
				f32.Pt(clampCanvasCoord(sh.X2), clampCanvasCoord(sh.Y2)),
			)
			col := strokeCol
			if !hasStroke {
				col = uiPalette.Accent
			}
			paint.FillShape(gtx.Ops, col, clip.Stroke{Path: p.End(), Width: sw}.Op())
		case "polygon":
			if len(sh.Points) >= 3 {
				var p clip.Path
				p.Begin(gtx.Ops)
				for i, pt := range sh.Points {
					fp := f32.Pt(clampCanvasCoord(pt[0]), clampCanvasCoord(pt[1]))
					if i == 0 {
						p.MoveTo(fp)
					} else {
						p.LineTo(fp)
					}
				}
				p.Close()
				specPath := p.End()
				if hasFill {
					paint.FillShape(gtx.Ops, fillCol, clip.Outline{Path: specPath}.Op())
				}
				if hasStroke {
					paint.FillShape(gtx.Ops, strokeCol, clip.Stroke{Path: specPath, Width: sw}.Op())
				}
			}
		case "text":
			col := fillCol
			if !hasFill {
				col = uiPalette.Text
			}
			drawSmallTextAt(canvasGtx, a.th, hitl.InterpolateTemplate(sh.Text, env), int(x), int(y), col)
		}
	}

	tr.Pop()
	st.Pop()
	paint.FillShape(gtx.Ops, uiPalette.Border, clip.Stroke{Path: rr.Path(gtx.Ops), Width: 1}.Op())
	return layout.Dimensions{Size: image.Pt(w, h)}
}

func drawSmallTextAt(gtx layout.Context, th *material.Theme, s string, x, y int, col color.NRGBA) {
	off := op.Offset(image.Pt(x, y)).Push(gtx.Ops)
	c := gtx
	c.Constraints = layout.Constraints{Max: image.Pt(260, 28)}
	lbl := material.Caption(th, s)
	lbl.Color = col
	lbl.TextSize = unit.Sp(11.5)
	lbl.Layout(c)
	off.Pop()
}

func resolveNodeValue(raw string, env map[string]any) string {
	if strings.Contains(raw, "{{") {
		return hitl.InterpolateTemplate(raw, env)
	}
	if v, err := hitl.EvalExpr(raw, env); err == nil {
		if f, ok := v.(float64); ok {
			return formatFloatTrim(f)
		}
		return fmt.Sprintf("%v", v)
	}
	return raw
}

func parseColor(s string) (color.NRGBA, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return color.NRGBA{}, false
	}
	if strings.HasPrefix(s, "#") && len(s) == 4 {
		r, err1 := strconv.ParseUint(string([]byte{s[1], s[1]}), 16, 8)
		g, err2 := strconv.ParseUint(string([]byte{s[2], s[2]}), 16, 8)
		b, err3 := strconv.ParseUint(string([]byte{s[3], s[3]}), 16, 8)
		if err1 == nil && err2 == nil && err3 == nil {
			return color.NRGBA{R: uint8(r), G: uint8(g), B: uint8(b), A: 255}, true
		}
	}
	if strings.HasPrefix(s, "#") && len(s) == 7 {
		r, err1 := strconv.ParseUint(s[1:3], 16, 8)
		g, err2 := strconv.ParseUint(s[3:5], 16, 8)
		b, err3 := strconv.ParseUint(s[5:7], 16, 8)
		if err1 == nil && err2 == nil && err3 == nil {
			return color.NRGBA{R: uint8(r), G: uint8(g), B: uint8(b), A: 255}, true
		}
	}
	fg, _ := toneColors(s)
	return fg, true
}

func anyToFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func formatFloatTrim(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "—"
	}
	if math.Abs(v-math.Round(v)) < 1e-6 && math.Abs(v) < 1e12 {
		return strconv.FormatInt(int64(math.Round(v)), 10)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != "" && x != "false" && x != "0"
	case []string:
		return len(x) > 0
	case []any:
		return len(x) > 0
	case map[string]bool:
		for _, on := range x {
			if on {
				return true
			}
		}
		return false
	default:
		return v != nil
	}
}

func normalizeCheckboxState(raw any) map[string]bool {
	if existing, ok := raw.(map[string]bool); ok && existing != nil {
		return existing
	}
	sel := make(map[string]bool)
	switch v := raw.(type) {
	case []string:
		for _, id := range v {
			if id != "" {
				sel[id] = true
			}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				sel[s] = true
			}
		}
	case map[string]any:
		for k, val := range v {
			if truthy(val) {
				sel[k] = true
			}
		}
	case string:
		if v != "" {
			sel[v] = true
		}
	}
	return sel
}
