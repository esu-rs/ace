package ui

import (
	"fmt"
	"image"
	"image/color"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/io/event"
	"gioui.org/io/key"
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
	rows        map[string]*nodeRows

	// editorSynced records, per editor, the text it last exchanged with its
	// bound state key. An editor whose text differs from it holds an edit
	// the user made, which is written to state; an editor whose text still
	// matches it takes the state value instead. Tracking this per editor lets
	// several text_inputs share one bind without overwriting each other.
	editorSynced map[string]string

	// editorOrder lists the editor keys laid out by the last completed layout
	// pass, in layout order; passEditors accumulates the current pass. Only
	// editors in editorOrder exist after a pass, so stale editors from an
	// earlier tree shape can never write their text into state.
	editorOrder []string
	passEditors []string

	// env and envErr are the result of the last evaluation of the computed
	// expressions; envState and envComputed are the state and expressions it
	// was evaluated from. See computedEnv.
	env         map[string]any
	envErr      error
	envState    map[string]any
	envComputed map[string]string
	envGen      int // counts the evaluations
}

// nodeRows holds the measured rows of a table or diff node, and what they were
// measured from.
type nodeRows struct {
	cache     rowCache
	columns   []string
	rows      [][]string
	lines     []string
	templated bool // a cell holds a {{placeholder}}, so the rows depend on the environment
	envGen    int
}

// nodeRowCache returns the row cache of the table or diff node at path, emptied
// if the node, or an environment its cells refer to, changed.
func (r *panelRuntime) nodeRowCache(path string, node hitl.UINode) *rowCache {
	nr, ok := r.rows[path]
	if !ok || !slices.Equal(nr.columns, node.Columns) || !slices.Equal(nr.lines, node.DiffLines) ||
		!slices.EqualFunc(nr.rows, node.Rows, slices.Equal[[]string]) {
		nr = &nodeRows{columns: node.Columns, rows: node.Rows, lines: node.DiffLines, envGen: r.envGen}
		nr.templated = slices.ContainsFunc(node.Rows, func(row []string) bool {
			return slices.ContainsFunc(row, func(cell string) bool { return strings.Contains(cell, "{{") })
		})
		r.rows[path] = nr
	}
	if nr.envGen != r.envGen {
		nr.envGen = r.envGen
		if nr.templated {
			nr.cache = rowCache{}
		}
	}
	return &nr.cache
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
		rows:        make(map[string]*nodeRows),

		editorSynced: make(map[string]string),
	}
}

// computedEnv returns the panel's environment: its state plus the values of
// the computed expressions. The expressions are evaluated again only when the
// state or the expressions differ from those of the last evaluation, so an
// idle panel costs no expression evaluation per frame.
func (r *panelRuntime) computedEnv(computed map[string]string) (map[string]any, error) {
	if r.env != nil && maps.Equal(r.envComputed, computed) && sameStateMap(r.envState, r.state) {
		return r.env, r.envErr
	}
	r.env, r.envErr = hitl.EvalComputed(r.state, computed)
	r.envGen++
	r.envState = hitl.CloneAnyMap(r.state)
	r.envComputed = cloneStringMap(computed)
	return r.env, r.envErr
}

// sameStateMap reports whether a and b hold the same panel state, treating
// nil and empty slices and maps as equal.
func sameStateMap(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !sameStateValue(av, bv) {
			return false
		}
	}
	return true
}

func sameStateValue(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		return ok && sameStateMap(x, y)
	case map[string]bool:
		y, ok := b.(map[string]bool)
		return ok && maps.Equal(x, y)
	case []string:
		y, ok := b.([]string)
		return ok && slices.Equal(x, y)
	case []float64:
		y, ok := b.([]float64)
		return ok && slices.Equal(x, y)
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !sameStateValue(x[i], y[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func (r *panelRuntime) notifyStateChanged(gtx layout.Context, env map[string]any) {
	fresh, _ := hitl.EvalComputed(r.state, r.computed)
	for k := range env {
		delete(env, k)
	}
	for k, v := range fresh {
		env[k] = v
	}
	// env is the environment that computedEnv cached for the previous state,
	// rewritten in place; drop it so the next frame evaluates afresh.
	r.env = nil
	gtx.Execute(op.InvalidateCmd{})
}

// beginLayoutPass starts tracking which text editors the current layout of
// the panel tree uses.
func (r *panelRuntime) beginLayoutPass() {
	r.passEditors = r.passEditors[:0]
}

// endLayoutPass drops editors that the pass did not lay out (for example
// after an in-place panel update moved or removed a text_input) and records
// the layout order used by syncEditorsToState.
func (r *panelRuntime) endLayoutPass() {
	live := make(map[string]bool, len(r.passEditors))
	for _, k := range r.passEditors {
		live[k] = true
	}
	for k := range r.editors {
		if !live[k] {
			delete(r.editors, k)
			delete(r.editorBinds, k)
			delete(r.editorSynced, k)
		}
	}
	r.editorOrder = append(r.editorOrder[:0], r.passEditors...)
}

// syncEditorsToState writes edits not yet copied into state (see
// pushEditor) for every editor laid out by the last layout pass, in layout
// order, so when two inputs sharing a bind were both edited the later one
// wins.
func (r *panelRuntime) syncEditorsToState() {
	for _, edKey := range r.editorOrder {
		bind := r.editorBinds[edKey]
		if bind == "" {
			continue
		}
		if ed, ok := r.editors[edKey]; ok {
			r.pushEditor(edKey, ed, bind)
		}
	}
}

// pullEditor shows the bound state value in an editor that holds no edit of
// its own, for example after another text_input with the same bind changed
// it.
func (r *panelRuntime) pullEditor(key string, ed *widget.Editor, bind string) {
	s, ok := r.state[bind].(string)
	if !ok || ed.Text() != r.editorSynced[key] || ed.Text() == s {
		return
	}
	ed.SetText(s)
	r.editorSynced[key] = s
}

// pushEditor writes an editor's text into its bound state key when the user
// edited it since the last exchange, or when the key holds no string yet.
// It reports whether state changed.
func (r *panelRuntime) pushEditor(key string, ed *widget.Editor, bind string) bool {
	text := ed.Text()
	prev, isStr := r.state[bind].(string)
	if text == r.editorSynced[key] && isStr {
		return false
	}
	r.editorSynced[key] = text
	if isStr && prev == text {
		return false
	}
	r.state[bind] = text
	return true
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
	if !slices.Contains(r.passEditors, key) {
		r.passEditors = append(r.passEditors, key)
	}
	if ed, ok := r.editors[key]; ok {
		return ed
	}
	ed := &widget.Editor{SingleLine: true}
	ed.SetText(initial)
	r.editors[key] = ed
	r.editorSynced[key] = initial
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

// seedBindDefaults gives every control bind (and graph select_bind) that has
// no state value yet a neutral default, so expressions referencing a bind key
// evaluate before the user first touches the control. It also moves a slider's
// value into the slider's range, so that expressions and answers use the value
// that the slider shows.
func seedBindDefaults(state map[string]any, n *hitl.UINode) {
	if n.Bind != "" {
		if v, ok := state[n.Bind]; ok {
			if f, isNum := anyToFloat(v); isNum && n.Type == "slider" && n.Min < n.Max && (f < n.Min || f > n.Max) {
				state[n.Bind] = min(max(f, n.Min), n.Max)
			}
		} else {
			switch n.Type {
			case "slider":
				if !math.IsNaN(n.Min) && !math.IsInf(n.Min, 0) {
					state[n.Bind] = n.Min
				} else {
					state[n.Bind] = 0.0
				}
			case "toggle":
				state[n.Bind] = false
			case "select", "text_input":
				state[n.Bind] = ""
			case "checkbox_group":
				state[n.Bind] = []string{}
			}
		}
	}
	if n.Type == "graph" && n.Graph != nil && n.Graph.SelectBind != "" {
		if _, ok := state[n.Graph.SelectBind]; !ok {
			state[n.Graph.SelectBind] = ""
		}
	}
	for i := range n.Children {
		seedBindDefaults(state, &n.Children[i])
	}
}

func (a *App) runtimeForPanel(scopeKey string, panel hitl.VisualPanel) *panelRuntime {
	if scopeKey == "" {
		scopeKey = panel.ID
	}
	rt, ok := a.panelRuntimes[scopeKey]
	if !ok {
		rt = newPanelRuntime(panel.State, panel.Computed)
		seedBindDefaults(rt.state, &panel.Root)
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
						if ed, ok := rt.editors[edKey]; ok {
							if ed.Text() != s {
								ed.SetText(s)
							}
							rt.editorSynced[edKey] = s
						}
					}
				}
			}
		}
	}
	seedBindDefaults(rt.state, &panel.Root)
	return rt
}

// layoutVisualPanel walks a declarative hitl.VisualPanel directly in Gio's
// immediate-mode frame loop, re-evaluating computed expressions whenever the
// panel's state changes. embeddedInDecision distinguishes blocking
// decision-bound visuals (whose live state is sent automatically on Submit)
// from standalone exploratory visuals (which stay local to the UI).
func (a *App) layoutVisualPanel(gtx layout.Context, scopeKey string, panel hitl.VisualPanel, embeddedInDecision bool) layout.Dimensions {
	rt := a.runtimeForPanel(scopeKey, panel)
	env, computeErr := rt.computedEnv(panel.Computed)

	badgeText, badgeFg, badgeBg := "EXPLORATORY • LOCAL ONLY", uiPalette.TextMuted, uiPalette.CardAlt
	hintText := "Controls update this view locally; mention chosen values in your prompt to send them to ace."
	if embeddedInDecision {
		badgeText, badgeFg, badgeBg = "STATE INCLUDED ON SUBMIT", uiPalette.Good, uiPalette.GoodBg
		hintText = "Interactive control values and node selections here are included automatically when you submit this decision."
	}

	rt.beginLayoutPass()
	defer rt.endLayoutPass()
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
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if computeErr == nil {
							return layout.Dimensions{}
						}
						lbl := material.Caption(a.th, "Computed values unavailable: "+strings.ReplaceAll(computeErr.Error(), "\n", "; "))
						lbl.Color = uiPalette.Danger
						lbl.MaxLines = 2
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
		valStr := metricValueText(node, env)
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
		return a.layoutTableNode(gtx, rt.nodeRowCache(path, node), env, node)

	case "diff":
		return fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(8), func(gtx layout.Context) layout.Dimensions {
			return a.layoutRows(gtx, rt.nodeRowCache(path, node), len(node.DiffLines), 0, nil, func(gtx layout.Context, i int) layout.Dimensions {
				line := node.DiffLines[i]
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
			})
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

// metricValueText renders a metric node's value: the value text is shown
// verbatim except for {{expr}} placeholders, which are evaluated; the unit,
// if any, follows after a space.
func metricValueText(node hitl.UINode, env map[string]any) string {
	s := hitl.InterpolateTemplate(node.Value, env)
	if node.Unit != "" {
		s += " " + node.Unit
	}
	return s
}

// tableGrid returns the column count of a table node (the widest of the
// header and every row) and its rows padded with empty cells to that count,
// so short rows stay aligned with the header.
func tableGrid(columns []string, rows [][]string) (int, [][]string) {
	numCols := len(columns)
	for _, r := range rows {
		numCols = max(numCols, len(r))
	}
	padded := make([][]string, len(rows))
	for i, r := range rows {
		if len(r) == numCols {
			padded[i] = r
			continue
		}
		row := make([]string, numCols)
		copy(row, r)
		padded[i] = row
	}
	return numCols, padded
}

// layoutTableNode lays out a table node, whose measured rows rc holds.
func (a *App) layoutTableNode(gtx layout.Context, rc *rowCache, env map[string]any, node hitl.UINode) layout.Dimensions {
	numCols, gridRows := tableGrid(node.Columns, node.Rows)
	if numCols == 0 {
		return layout.Dimensions{}
	}
	var rows []layout.FlexChild
	if len(node.Columns) > 0 {
		header := make([]string, numCols)
		copy(header, node.Columns)
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			cols := make([]layout.FlexChild, numCols)
			for i, col := range header {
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
	rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		return a.layoutRows(gtx, rc, len(gridRows), 0, nil, func(gtx layout.Context, rIdx int) layout.Dimensions {
			r := gridRows[rIdx]
			return layout.Stack{}.Layout(gtx,
				layout.Expanded(func(gtx layout.Context) layout.Dimensions {
					if rIdx%2 == 1 {
						fillRect(gtx, gtx.Constraints.Min, uiPalette.CardAlt)
					}
					return layout.Dimensions{Size: gtx.Constraints.Min}
				}),
				layout.Stacked(func(gtx layout.Context) layout.Dimensions {
					cols := make([]layout.FlexChild, len(r))
					for i, c := range r {
						cols[i] = layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							lbl := material.Caption(a.th, hitl.InterpolateTemplate(c, env))
							lbl.Color = uiPalette.Text
							return layout.UniformInset(unit.Dp(4)).Layout(gtx, lbl.Layout)
						})
					}
					return layout.Flex{Axis: layout.Horizontal}.Layout(gtx, cols...)
				}),
			)
		})
	}))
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
	if math.IsNaN(t) || t <= 0 {
		return minV
	}
	if t >= 1 {
		return maxV
	}
	return (1-t)*minV + t*maxV
}

// snapSliderValue maps a normalized slider position in [0, 1] to a value in
// [minV, maxV]. With a positive finite step the value snaps to the nearest
// minV + k*step that does not exceed maxV.
func snapSliderValue(norm float32, minV, maxV, step float64) float64 {
	t := float64(norm)
	if math.IsNaN(t) {
		t = 0
	}
	val := lerpRange(minV, maxV, t)
	if step > 0 && !math.IsNaN(step) && !math.IsInf(step, 0) {
		steps := math.Round((val - minV) / step)
		maxSteps := math.Floor((maxV-minV)/step + 1e-9)
		if !math.IsNaN(steps) && !math.IsInf(maxSteps, 0) {
			val = minV + math.Max(0, math.Min(steps, maxSteps))*step
		}
	}
	return math.Max(minV, math.Min(val, maxV))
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
		val := snapSliderValue(sl.Value, minV, maxV, node.Step)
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

	valLabel := hitl.FormatNumber(cur)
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
	edKey := path + "." + node.Bind
	ed := rt.editor(edKey, node.Bind, initText)
	if node.Bind != "" {
		rt.pullEditor(edKey, ed, node.Bind)
	}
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
	if node.Bind != "" && rt.pushEditor(edKey, ed, node.Bind) {
		rt.notifyStateChanged(gtx, env)
	}
	return dims
}

const (
	graphMinZoom float32 = 0.4
	graphMaxZoom float32 = 2.5
	// graphMinFit is the smallest zoom at which a graph opens. Text would be
	// hard to read below it, so a larger graph opens at its top left instead.
	graphMinFit float32 = 0.6
	// graphFlatHeight is the height of the view of a graph with a single row,
	// and graphMaxHeight limits that of any other.
	graphFlatHeight float32 = 280
	graphMaxHeight  float32 = 420
	// graphZoomPerScrollUnit makes one 120-unit mouse-wheel notch zoom by
	// about 12% (ln(1.12)/120); trackpads that report many small deltas zoom
	// proportionally to the distance scrolled.
	graphZoomPerScrollUnit = 0.000944
	// graphMaxScrollPerEvent caps the zoom applied by a single scroll event.
	graphMaxScrollPerEvent = 600
	// graphScrollClaim is the scroll range a graph claims while Ctrl is held
	// over it, large enough to take any single event in full.
	graphScrollClaim = 1 << 20
	graphButtonZoom  = 1.25
	// graphClickSlop is how far the pointer may travel between press and
	// release for the gesture to count as a click rather than a pan.
	graphClickSlop = unit.Dp(4)
)

// graphCamera is the pan/zoom state and pointer gesture tracker of one graph
// viewport.
//
// Gio delivers a scroll event to every handler under the pointer, innermost
// first; each handler takes the part of the delta its filter's ScrollRange
// allows and passes the rest to the enclosing handlers, and the router fixes
// the ranges from the filters registered in the previous frame. The graph
// therefore only claims vertical scrolling while the pointer is over it and
// Ctrl is known to be held (from the Ctrl key event, or from the modifiers of
// an earlier pointer event), so plain wheel and trackpad scrolling reaches the
// scrollable page around it. Otherwise it registers an empty range, which
// still delivers a zero-delta event carrying the current modifiers.
type graphCamera struct {
	panX, panY float32
	zoom       float32
	// moved is set once the user pans or zooms. Until then, the view fits the
	// graph (see fit).
	moved bool

	pressed    bool
	dragMoved  bool
	pressPos   f32.Point
	pressPan   f32.Point
	hovered    bool
	ctrlHeld   bool
	viewCenter f32.Point

	resetClick   widget.Clickable
	zoomInClick  widget.Clickable
	zoomOutClick widget.Clickable

	cachedSpec   *hitl.GraphSpec
	cachedLayout hitl.GraphLayout
}

// zoomArmed reports whether the camera claims scroll events for zooming.
func (c *graphCamera) zoomArmed() bool {
	return c.hovered && c.ctrlHeld
}

// graphZoomFactor converts a vertical scroll delta into a multiplicative
// zoom factor: scrolling up (negative delta) zooms in.
func graphZoomFactor(scrollY float32) float32 {
	d := math.Max(-graphMaxScrollPerEvent, math.Min(float64(scrollY), graphMaxScrollPerEvent))
	return float32(math.Exp(-d * graphZoomPerScrollUnit))
}

// zoomAround multiplies the zoom by factor (clamped to the zoom limits) while
// keeping the viewport point anchor fixed on screen. It reports whether the
// zoom changed.
func (c *graphCamera) zoomAround(factor float32, anchor f32.Point) bool {
	if c.zoom <= 0 ||
		math.IsNaN(float64(factor)) || math.IsInf(float64(factor), 0) || factor <= 0 ||
		math.IsNaN(float64(anchor.X)) || math.IsNaN(float64(anchor.Y)) {
		return false
	}
	next := c.zoom * factor
	if next < graphMinZoom {
		next = graphMinZoom
	}
	if next > graphMaxZoom {
		next = graphMaxZoom
	}
	if next == c.zoom {
		return false
	}
	ratio := next / c.zoom
	c.panX = anchor.X - (anchor.X-c.panX)*ratio
	c.panY = anchor.Y - (anchor.Y-c.panY)*ratio
	c.zoom = next
	c.moved = true
	return true
}

func (c *graphCamera) reset() {
	c.panX, c.panY, c.zoom, c.moved = 0, 0, 1, false
}

// fit returns the size of the view of spec in the width available, and the
// pixels per dp. Unless the user has panned or zoomed, it also shrinks the graph
// to fit into that view, but not below graphMinFit.
func (c *graphCamera) fit(gtx layout.Context, spec *hitl.GraphSpec) (size image.Point, dpr float32) {
	if c.cachedSpec != spec {
		c.cachedLayout = hitl.ComputeGraphLayout(spec)
		c.cachedSpec = spec
	}
	lay := c.cachedLayout
	dpr = gtx.Metric.PxPerDp
	if dpr <= 0 {
		dpr = 1
	}
	zoom := float32(1)
	if lay.Width > 0 {
		zoom = max(min(zoom, float32(gtx.Constraints.Max.X)/dpr/lay.Width), graphMinFit)
	}
	height := graphFlatHeight
	if lay.Height > 120 {
		height = min(lay.Height*zoom+24, graphMaxHeight)
		zoom = max(min(zoom, height/lay.Height), graphMinFit)
	}
	if !c.moved {
		c.panX, c.panY, c.zoom = 0, 0, zoom
	}
	size = image.Pt(gtx.Constraints.Max.X, int(height*dpr))
	c.viewCenter = f32.Pt(float32(size.X)/2, float32(size.Y)/2)
	return size, dpr
}

// update drains the viewport's key and pointer events, applying pans and
// zooms, and returns the viewport-local position of a completed click, if
// any. A press becomes a pan once the pointer has moved more than
// graphClickSlop from where it went down; only presses released within that
// distance count as clicks.
func (c *graphCamera) update(gtx layout.Context) (f32.Point, bool) {
	armed, hovered := c.zoomArmed(), c.hovered
	var click f32.Point
	clicked := false
	if c.hovered {
		for {
			ev, ok := gtx.Event(key.Filter{
				Name:     key.NameCtrl,
				Optional: key.ModCtrl | key.ModShift | key.ModAlt | key.ModSuper | key.ModCommand,
			})
			if !ok {
				break
			}
			if ke, ok := ev.(key.Event); ok {
				c.ctrlHeld = ke.State == key.Press
			}
		}
	}
	scrollY := pointer.ScrollRange{}
	if c.zoomArmed() {
		scrollY = pointer.ScrollRange{Min: -graphScrollClaim, Max: graphScrollClaim}
	}
	slop := float32(gtx.Dp(graphClickSlop))
	for {
		ev, ok := gtx.Event(pointer.Filter{
			Target:  c,
			Kinds:   pointer.Press | pointer.Drag | pointer.Release | pointer.Cancel | pointer.Enter | pointer.Leave | pointer.Scroll,
			ScrollY: scrollY,
		})
		if !ok {
			break
		}
		pe, ok := ev.(pointer.Event)
		if !ok {
			continue
		}
		switch pe.Kind {
		case pointer.Enter:
			c.hovered = true
			c.ctrlHeld = pe.Modifiers.Contain(key.ModCtrl)
		case pointer.Leave:
			c.hovered = false
		case pointer.Press:
			c.ctrlHeld = pe.Modifiers.Contain(key.ModCtrl)
			c.pressed = true
			c.dragMoved = false
			c.pressPos = pe.Position
			c.pressPan = f32.Pt(c.panX, c.panY)
		case pointer.Drag:
			if !c.pressed {
				break
			}
			delta := pe.Position.Sub(c.pressPos)
			if !c.dragMoved && float32(math.Hypot(float64(delta.X), float64(delta.Y))) > slop {
				c.dragMoved = true
			}
			if c.dragMoved {
				c.panX = c.pressPan.X + delta.X
				c.panY = c.pressPan.Y + delta.Y
				c.moved = true
				gtx.Execute(op.InvalidateCmd{})
			}
		case pointer.Release:
			if c.pressed && !c.dragMoved {
				click, clicked = pe.Position, true
			}
			c.pressed = false
			c.dragMoved = false
		case pointer.Cancel:
			c.pressed = false
			c.dragMoved = false
		case pointer.Scroll:
			c.ctrlHeld = pe.Modifiers.Contain(key.ModCtrl)
			if c.ctrlHeld && pe.Scroll.Y != 0 && c.zoomAround(graphZoomFactor(pe.Scroll.Y), pe.Position) {
				gtx.Execute(op.InvalidateCmd{})
			}
		}
	}
	if c.zoomArmed() != armed || c.hovered != hovered {
		// Lay out again so the Ctrl key filter and the scroll range match the
		// new state before the next key or wheel event is routed.
		gtx.Execute(op.InvalidateCmd{})
	}
	return click, clicked
}

// layoutGraphNode renders an auto-laid-out flowchart/DAG using Gio's GPU vector
// paths (clip.Path, clip.Stroke, op.Affine) with drag panning, Ctrl+scroll and
// button zooming, and click selection.
func (a *App) layoutGraphNode(gtx layout.Context, rt *panelRuntime, env map[string]any, path string, spec *hitl.GraphSpec) layout.Dimensions {
	if spec == nil || len(spec.Nodes) == 0 {
		return layout.Dimensions{}
	}
	cam := rt.graphCam(path)
	if cam.resetClick.Clicked(gtx) {
		cam.reset()
		gtx.Execute(op.InvalidateCmd{})
	}
	cam.fit(gtx, spec) // the header shows the zoom
	if cam.zoomInClick.Clicked(gtx) && cam.zoomAround(graphButtonZoom, cam.viewCenter) {
		gtx.Execute(op.InvalidateCmd{})
	}
	if cam.zoomOutClick.Clicked(gtx) && cam.zoomAround(1/graphButtonZoom, cam.viewCenter) {
		gtx.Execute(op.InvalidateCmd{})
	}

	hint := "drag to pan, Ctrl+scroll or +/− to zoom"
	if spec.SelectBind != "" {
		hint += ", click a node to select"
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Spacing: layout.SpaceBetween, Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, fmt.Sprintf("Flowchart (%d nodes) — %s", len(spec.Nodes), hint))
					lbl.Color = uiPalette.TextMuted
					return lbl.Layout(gtx)
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return drawActionButton(gtx, a.th, &cam.zoomOutClick, "−", uiPalette.Text, uiPalette.Bg)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(a.th, fmt.Sprintf("%d%%", int(math.Round(float64(cam.zoom)*100))))
					lbl.Color = uiPalette.TextMuted
					lbl.Font.Typeface = fonts.MonoTypeface
					return layout.Inset{Left: unit.Dp(6), Right: unit.Dp(6)}.Layout(gtx, lbl.Layout)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return drawActionButton(gtx, a.th, &cam.zoomInClick, "+", uiPalette.Text, uiPalette.Bg)
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return drawActionButton(gtx, a.th, &cam.resetClick, "Reset view", uiPalette.Text, uiPalette.Bg)
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.layoutGraphViewport(gtx, rt, env, cam, spec)
		}),
	)
}

// graphNodeAt returns the node whose box contains the viewport-local point
// p under the camera's pan and zoom.
func graphNodeAt(lay hitl.GraphLayout, cam *graphCamera, dpr float32, p f32.Point) (hitl.LayoutNode, bool) {
	effZoom := cam.zoom * dpr
	if effZoom <= 0 {
		return hitl.LayoutNode{}, false
	}
	gx := (p.X - cam.panX) / effZoom
	gy := (p.Y - cam.panY) / effZoom
	for _, ln := range lay.Nodes {
		if gx >= ln.X && gx <= ln.X+ln.W && gy >= ln.Y && gy <= ln.Y+ln.H {
			return ln, true
		}
	}
	return hitl.LayoutNode{}, false
}

// layoutGraphViewport draws the graph canvas and handles its pointer input.
func (a *App) layoutGraphViewport(gtx layout.Context, rt *panelRuntime, env map[string]any, cam *graphCamera, spec *hitl.GraphSpec) layout.Dimensions {
	size, dpr := cam.fit(gtx, spec)
	if size.X <= 0 || size.Y <= 0 {
		return layout.Dimensions{}
	}
	lay := cam.cachedLayout

	areaClip := clip.UniformRRect(image.Rect(0, 0, size.X, size.Y), gtx.Dp(unit.Dp(6))).Push(gtx.Ops)
	paint.Fill(gtx.Ops, uiPalette.Bg)

	event.Op(gtx.Ops, cam)
	if pos, clicked := cam.update(gtx); clicked && spec.SelectBind != "" {
		if ln, ok := graphNodeAt(lay, cam, dpr, pos); ok && rt.state[spec.SelectBind] != ln.Node.ID {
			rt.state[spec.SelectBind] = ln.Node.ID
			rt.notifyStateChanged(gtx, env)
		}
	}
	effZoom := cam.zoom * dpr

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
			if v, err := hitl.EvalExpr(le.Edge.Highlight, env); err == nil && hitl.Truthy(v) {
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
			if v, err := hitl.EvalExpr(ln.Node.Highlight, env); err == nil && hitl.Truthy(v) {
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

// plotSeriesData is one resolved plot series: its finite points in x order
// of evaluation, with gapBefore[i] marking points that follow a skipped
// (non-finite or failed) formula sample, where a line must not be drawn.
type plotSeriesData struct {
	name      string
	col       color.NRGBA
	points    []hitl.PlotPoint
	gapBefore []bool
}

// resolvePlotSeries evaluates formula series and filters static points.
// Samples whose formula fails or is not a finite number are skipped and
// leave a gap.
func resolvePlotSeries(spec *hitl.PlotSpec, env map[string]any, palette []color.NRGBA) []plotSeriesData {
	out := make([]plotSeriesData, 0, len(spec.Series))
	var localEnv map[string]any
	for si, s := range spec.Series {
		sd := plotSeriesData{name: s.Name, col: palette[si%len(palette)]}
		if c, set, visible := parseColor(s.Color); set && visible {
			sd.col = c
		}
		gap := false
		add := func(pt hitl.PlotPoint) {
			sd.points = append(sd.points, pt)
			sd.gapBefore = append(sd.gapBefore, gap)
			gap = false
		}
		if strings.TrimSpace(s.Formula) != "" {
			samples := s.Samples
			if samples < 2 {
				samples = hitl.DefaultPlotSamples
			}
			samples = min(samples, hitl.MaxPlotSamples)
			x0, x1 := spec.XMin, spec.XMax
			if math.IsNaN(x0) || math.IsInf(x0, 0) || math.IsNaN(x1) || math.IsInf(x1, 0) || x1 <= x0 {
				x0, x1 = 0, 10
			}
			if localEnv == nil {
				localEnv = make(map[string]any, len(env)+1)
				for k, v := range env {
					localEnv[k] = v
				}
			}
			for i := 0; i < samples; i++ {
				x := lerpRange(x0, x1, float64(i)/float64(samples-1))
				localEnv["x"] = x
				if y, err := hitl.EvalNumber(s.Formula, localEnv); err == nil {
					add(hitl.PlotPoint{X: x, Y: y})
				} else {
					gap = true
				}
			}
		} else {
			for _, pt := range s.Points {
				if isFiniteF(pt.X) && isFiniteF(pt.Y) {
					add(pt)
				} else {
					gap = true
				}
			}
		}
		out = append(out, sd)
	}
	return out
}

func isFiniteF(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// barSlot returns the smallest distance between distinct x values across all
// series, or 1 when there is at most one distinct x. A bar plot gives each
// x position one slot of this width.
func barSlot(series []plotSeriesData) float64 {
	var xs []float64
	for _, s := range series {
		for _, pt := range s.points {
			xs = append(xs, pt.X)
		}
	}
	sort.Float64s(xs)
	slot := math.Inf(1)
	for i := 1; i < len(xs); i++ {
		if d := xs[i] - xs[i-1]; d > 0 && d < slot {
			slot = d
		}
	}
	if math.IsInf(slot, 1) {
		return 1
	}
	return slot
}

// barGroupLayout splits a slot of slotPx pixels into side-by-side bars, one
// per bar series, filling 80% of the slot. It returns the bar width and the
// center offset of each series' bar relative to the slot center.
func barGroupLayout(slotPx float32, nSeries int) (float32, []float32) {
	if nSeries <= 0 {
		return 0, nil
	}
	if math.IsNaN(float64(slotPx)) || math.IsInf(float64(slotPx), 0) || slotPx <= 0 {
		slotPx = float32(nSeries)
	}
	groupW := slotPx * 0.8
	barW := groupW / float32(nSeries)
	if barW < 1 {
		barW = 1
		groupW = float32(nSeries)
	}
	offsets := make([]float32, nSeries)
	for i := range offsets {
		offsets[i] = -groupW/2 + barW*(float32(i)+0.5)
	}
	return barW, offsets
}

// ensureDistinctBounds guarantees finite hi > lo in float64 even at large
// magnitudes (|lo| >= 2^53) where lo+1 rounds back to lo, while preserving
// valid wide spans whose difference overflows float64.
func ensureDistinctBounds(lo, hi float64) (float64, float64) {
	if hi > lo {
		return lo, hi
	}
	pad := math.Max(1.0, math.Abs(lo)*1e-12)
	hi = lo + pad
	if math.IsInf(hi, 0) {
		hi = lo
		lo = lo - pad
		if lo >= hi {
			lo = math.Nextafter(hi, math.Inf(-1))
		}
		return lo, hi
	}
	if hi <= lo {
		hi = math.Nextafter(lo, math.Inf(1))
	}
	return lo, hi
}

// layoutPlotNode renders 2D line, bar, or scatter tradeoff plots directly via
// Gio GPU paths, re-evaluating formula series live as knobs move.
func (a *App) layoutPlotNode(gtx layout.Context, env map[string]any, spec *hitl.PlotSpec) layout.Dimensions {
	if spec == nil || len(spec.Series) == 0 {
		return layout.Dimensions{}
	}
	seriesColors := []color.NRGBA{uiPalette.Accent, uiPalette.Good, uiPalette.Warn, uiPalette.Violet, uiPalette.Danger}
	allSeries := resolvePlotSeries(spec, env, seriesColors)

	minX, maxX := math.Inf(1), math.Inf(-1)
	minY, maxY := math.Inf(1), math.Inf(-1)
	for _, s := range allSeries {
		for _, pt := range s.points {
			minX, maxX = math.Min(minX, pt.X), math.Max(maxX, pt.X)
			minY, maxY = math.Min(minY, pt.Y), math.Max(maxY, pt.Y)
		}
	}
	if math.IsInf(minX, 1) || math.IsInf(minY, 1) {
		return layout.Dimensions{}
	}
	kind := strings.ToLower(spec.Kind)
	dataMinX, dataMaxX := minX, maxX
	slot := 0.0
	if kind == "bar" {
		minY, maxY = math.Min(minY, 0), math.Max(maxY, 0)
		// Half a slot of margin on each side keeps the outermost bars inside
		// the plot and centers a single category; scale up when |X| >= 2^53 so
		// minX and maxX stay distinct in float64.
		slot = barSlot(allSeries)
		halfSlot := slot / 2
		minPad := math.Max(halfSlot, math.Max(math.Abs(minX), math.Abs(maxX))*1e-12)
		if minX-minPad == minX || maxX+minPad == maxX {
			mag := math.Max(math.Abs(minX), math.Abs(maxX))
			minPad = math.Nextafter(mag, math.Inf(1)) - mag
		}
		if slot < minPad*2 {
			slot = minPad * 2
		}
		minX -= minPad
		maxX += minPad
	}
	minX, maxX = ensureDistinctBounds(minX, maxX)
	minY, maxY = ensureDistinctBounds(minY, maxY)

	w := gtx.Constraints.Max.X
	h := gtx.Dp(unit.Dp(210))
	if w <= 0 || h <= 0 {
		return layout.Dimensions{}
	}
	dpr := gtx.Metric.PxPerDp
	if dpr <= 0 {
		dpr = 1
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
				paint.FillShape(gtx.Ops, uiPalette.Border, clip.Stroke{Path: gp.End(), Width: 0.7 * dpr}.Op())
			}

			zeroY := mapY(0)
			var barW float32
			var barOffsets []float32
			if kind == "bar" {
				nBars := 0
				for _, s := range allSeries {
					if len(s.points) > 0 {
						nBars++
					}
				}
				barW, barOffsets = barGroupLayout(plotW*float32(slot/(maxX-minX)), nBars)
			}
			barIdx := 0
			dotR := float32(gtx.Dp(unit.Dp(4)))
			drawDot := func(col color.NRGBA, cx, cy float32) {
				paint.FillShape(gtx.Ops, col, clip.Ellipse{
					Min: image.Pt(int(cx-dotR), int(cy-dotR)),
					Max: image.Pt(int(cx+dotR), int(cy+dotR)),
				}.Op(gtx.Ops))
			}
			for _, rs := range allSeries {
				if len(rs.points) == 0 {
					continue
				}
				switch kind {
				case "bar":
					off := barOffsets[barIdx]
					barIdx++
					for _, pt := range rs.points {
						cx := mapX(pt.X) + off
						py := mapY(pt.Y)
						top, bottom := min(py, zeroY), max(py, zeroY)
						r := image.Rect(int(math.Round(float64(cx-barW/2))), int(top), int(math.Round(float64(cx+barW/2))), int(bottom))
						paint.FillShape(gtx.Ops, rs.col, clip.Rect(r).Op())
					}
				case "scatter":
					for _, pt := range rs.points {
						drawDot(rs.col, mapX(pt.X), mapY(pt.Y))
					}
				default: // line
					segStart := 0
					for i := 1; i <= len(rs.points); i++ {
						if i < len(rs.points) && !rs.gapBefore[i] {
							continue
						}
						seg := rs.points[segStart:i]
						segStart = i
						if len(seg) == 1 {
							drawDot(rs.col, mapX(seg[0].X), mapY(seg[0].Y))
							continue
						}
						var lp clip.Path
						lp.Begin(gtx.Ops)
						lp.MoveTo(f32.Pt(mapX(seg[0].X), mapY(seg[0].Y)))
						for _, pt := range seg[1:] {
							lp.LineTo(f32.Pt(mapX(pt.X), mapY(pt.Y)))
						}
						paint.FillShape(gtx.Ops, rs.col, clip.Stroke{Path: lp.End(), Width: 2.2 * dpr}.Op())
					}
				}
			}

			// Axis range labels.
			drawSmallTextAt(gtx, a.th, hitl.FormatNumber(maxY), gtx.Dp(4), int(padT)-gtx.Dp(4), uiPalette.TextMuted)
			drawSmallTextAt(gtx, a.th, hitl.FormatNumber(minY), gtx.Dp(4), int(padT+plotH)-gtx.Dp(8), uiPalette.TextMuted)
			xLabelY := int(padT+plotH) + gtx.Dp(6)
			drawSmallTextAt(gtx, a.th, hitl.FormatNumber(dataMinX), int(padL), xLabelY, uiPalette.TextMuted)
			drawSmallTextAt(gtx, a.th, hitl.FormatNumber(dataMaxX), int(padL+plotW)-gtx.Dp(32), xLabelY, uiPalette.TextMuted)
			if spec.XLabel != "" {
				drawSmallTextAt(gtx, a.th, hitl.InterpolateTemplate(spec.XLabel, env), int(padL+plotW/2)-gtx.Dp(24), xLabelY, uiPalette.TextMuted)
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

	st := rr.Push(gtx.Ops)
	tr := op.Affine(f32.AffineId().Scale(f32.Pt(0, 0), f32.Pt(scale, scale))).Push(gtx.Ops)
	canvasGtx := gtx
	canvasGtx.Metric = unit.Metric{PxPerDp: 1, PxPerSp: 1}

	// resolveCoord returns a shape coordinate from its reactive expression,
	// or its static value when no expression is set. It reports false when
	// the expression fails or is not a finite number; such shapes are not
	// drawn rather than drawn at a substitute position.
	resolveCoord := func(static float64, expr string) (float32, bool) {
		if strings.TrimSpace(expr) == "" {
			return clampCanvasCoord(static), true
		}
		v, err := hitl.EvalNumber(expr, env)
		if err != nil {
			return 0, false
		}
		return clampCanvasCoord(v), true
	}

	for _, sh := range spec.Shapes {
		fillCol, fillSet, fillVisible := parseColor(sh.Fill)
		strokeCol, strokeSet, strokeVisible := parseColor(sh.Stroke)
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
		x, okX := resolveCoord(sh.X, sh.XExpr)
		y, okY := resolveCoord(sh.Y, sh.YExpr)
		swDim, okW := resolveCoord(sh.W, sh.WExpr)
		shDim, okH := resolveCoord(sh.H, sh.HExpr)
		r, okR := resolveCoord(sh.R, sh.RExpr)
		if !okX || !okY || !okW || !okH || !okR {
			continue
		}
		// Lines and text fall back to a theme color when no color is set;
		// "none" hides them like any other shape.
		lineCol, lineVisible := strokeCol, strokeVisible
		if !strokeSet {
			lineCol, lineVisible = uiPalette.Accent, true
		}

		switch sh.Kind {
		case "rect":
			if swDim <= 0 || shDim <= 0 {
				continue
			}
			b := image.Rect(int(x), int(y), int(x+swDim), int(y+shDim))
			cr := clip.UniformRRect(b, 4)
			if fillVisible {
				paint.FillShape(gtx.Ops, fillCol, cr.Op(gtx.Ops))
			}
			if strokeVisible {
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
			if fillVisible {
				paint.FillShape(gtx.Ops, fillCol, el.Op(gtx.Ops))
			}
			if strokeVisible {
				paint.FillShape(gtx.Ops, strokeCol, clip.Stroke{Path: el.Path(gtx.Ops), Width: sw}.Op())
			}
		case "line":
			if !lineVisible {
				continue
			}
			var p clip.Path
			p.Begin(gtx.Ops)
			p.MoveTo(f32.Pt(x, y))
			p.LineTo(f32.Pt(clampCanvasCoord(sh.X2), clampCanvasCoord(sh.Y2)))
			paint.FillShape(gtx.Ops, lineCol, clip.Stroke{Path: p.End(), Width: sw}.Op())
		case "bezier":
			if !lineVisible {
				continue
			}
			var p clip.Path
			p.Begin(gtx.Ops)
			p.MoveTo(f32.Pt(x, y))
			p.CubeTo(
				f32.Pt(clampCanvasCoord(sh.CX1), clampCanvasCoord(sh.CY1)),
				f32.Pt(clampCanvasCoord(sh.CX2), clampCanvasCoord(sh.CY2)),
				f32.Pt(clampCanvasCoord(sh.X2), clampCanvasCoord(sh.Y2)),
			)
			paint.FillShape(gtx.Ops, lineCol, clip.Stroke{Path: p.End(), Width: sw}.Op())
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
				if fillVisible {
					paint.FillShape(gtx.Ops, fillCol, clip.Outline{Path: specPath}.Op())
				}
				if strokeVisible {
					paint.FillShape(gtx.Ops, strokeCol, clip.Stroke{Path: specPath, Width: sw}.Op())
				}
			}
		case "text":
			col, visible := fillCol, fillVisible
			if !fillSet {
				col, visible = uiPalette.Text, true
			}
			if visible {
				drawSmallTextAt(canvasGtx, a.th, hitl.InterpolateTemplate(sh.Text, env), int(x), int(y), col)
			}
		}
	}

	tr.Pop()
	st.Pop()
	paint.FillShape(gtx.Ops, uiPalette.Border, clip.Stroke{Path: rr.Path(gtx.Ops), Width: 1}.Op())
	return layout.Dimensions{Size: image.Pt(w, h)}
}

// drawSmallTextAt draws s in small text with its top left corner at (x, y),
// which are pixels of gtx, not dp.
func drawSmallTextAt(gtx layout.Context, th *material.Theme, s string, x, y int, col color.NRGBA) {
	off := op.Offset(image.Pt(x, y)).Push(gtx.Ops)
	c := gtx
	c.Constraints = layout.Constraints{Max: image.Pt(gtx.Dp(260), gtx.Dp(28))}
	lbl := material.Caption(th, s)
	lbl.Color = col
	lbl.TextSize = unit.Sp(11.5)
	lbl.Layout(c)
	off.Pop()
}

// parseColor resolves a visual color string (see hitl.ParseColor) to a paint
// color. set reports whether s names a color at all (false for the empty
// string, where the caller's default applies); visible is false for "none"
// and "transparent", and for strings validation would have rejected, meaning
// nothing is painted. Tone names map to the theme's tone foreground colors.
func parseColor(s string) (col color.NRGBA, set, visible bool) {
	c, err := hitl.ParseColor(s)
	if err != nil {
		return color.NRGBA{}, true, false
	}
	switch c.Kind {
	case hitl.ColorUnset:
		return color.NRGBA{}, false, false
	case hitl.ColorNone:
		return color.NRGBA{}, true, false
	case hitl.ColorTone:
		fg, _ := toneColors(c.Tone)
		return fg, true, true
	default:
		return c.RGBA, true, c.RGBA.A > 0
	}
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
			if hitl.Truthy(val) {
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
