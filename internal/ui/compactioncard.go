package ui

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"sort"
	"strings"
	"time"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget/material"

	"github.com/esu-rs/ace/internal/compaction"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/session"
	"github.com/esu-rs/ace/internal/ui/fonts"
)

const (
	// compactionFrame is the time between two frames of the compaction
	// card's animations.
	compactionFrame = time.Second / 30
	// compactionRows is how many spans the card's list shows at once, and
	// compactionRowHeight the height of one.
	compactionRows      = 6
	compactionRowHeight = unit.Dp(26)
	// compactionRowsPerSec is how fast the list runs through the spans of an
	// applied plan.
	compactionRowsPerSec = 3
)

// fateOrder is the order in which the compaction card lists what happens to
// items. The empty action stands for items no op covers yet.
var fateOrder = []session.CompactionAction{
	session.CompactKeep, session.CompactSummarize, session.CompactDrop, compaction.Untouched, "",
}

// fateStyle returns the past-tense name and the color of an action.
func fateStyle(action session.CompactionAction) (name string, col color.NRGBA) {
	switch action {
	case session.CompactKeep:
		return "kept", uiPalette.Good
	case session.CompactSummarize:
		return "summarized", uiPalette.Violet
	case session.CompactDrop:
		return "dropped", uiPalette.Danger
	case compaction.Untouched:
		return "left as is", uiPalette.Accent
	default:
		return "not decided yet", uiPalette.Border
	}
}

// compactionView is the state of the compaction card: what it derives from
// the progress it shows, and its animations. The animations only move what
// the progress reports; none of them stands for a completion percentage.
type compactionView struct {
	progress *compaction.Progress // the update last shown
	fates    []session.CompactionAction
	last     time.Time
	// settled goes from 0 to 1 as an applied plan takes effect in the map.
	settled float64
	// scroll is the position of the span list, in rows.
	scroll float64
	// bars holds the drawn length of each token bar, as a fraction of the
	// longest possible one.
	bars []float64
}

// update takes in progress p and advances the animations to now.
func (v *compactionView) update(p *compaction.Progress, now time.Time) {
	if v.progress == nil || !v.progress.Started.Equal(p.Started) {
		*v = compactionView{}
	}
	if v.progress != p {
		if v.progress != nil && v.progress.Draft != p.Draft {
			v.scroll = 0
		}
		v.progress = p
		v.fates = itemFates(p.Items, p.Spans)
	}
	dt := 0.0
	if !v.last.IsZero() {
		dt = min(max(now.Sub(v.last).Seconds(), 0), maxScrollFrameDt)
	}
	v.last = now

	if applied := len(p.Spans) > 0 && !p.Draft && p.Stage != compaction.StageWrite; applied {
		v.settled = approach(v.settled, 1, 4*dt)
	} else {
		v.settled = 0
	}
	end := float64(max(len(p.Spans)-compactionRows, 0))
	if p.Draft {
		v.scroll = approach(v.scroll, end, 10*dt)
	} else {
		v.scroll = min(v.scroll+compactionRowsPerSec*dt, end)
	}
	bars := tokenBars(p)
	longest := longestBar(p)
	for len(v.bars) < len(bars) {
		v.bars = append(v.bars, 0)
	}
	v.bars = v.bars[:len(bars)]
	for i, b := range bars {
		v.bars[i] = approach(v.bars[i], float64(b.tokens)/float64(longest), 6*dt)
	}
}

// approach moves x toward target by the fraction that exponential easing
// covers in rate, which is the elapsed time in units of the time constant.
func approach(x, target, rate float64) float64 {
	x += (target - x) * (1 - math.Exp(-rate))
	if math.Abs(target-x) < 0.002 {
		return target
	}
	return x
}

// itemFates returns what spans do to each of items: the action of the
// narrowest span over it, the last of them on a tie, or "" if there is none.
// The previous checkpoint is one item even if spans divide it.
func itemFates(items []compaction.ProgressItem, spans []compaction.Span) []session.CompactionAction {
	fates := make([]session.CompactionAction, len(items))
	widths := make([]int64, len(items))
	for _, sp := range spans {
		width := sp.ToSeq - sp.FromSeq
		i := sort.Search(len(items), func(i int) bool { return items[i].ToSeq >= sp.FromSeq })
		for ; i < len(items) && items[i].FromSeq <= sp.ToSeq; i++ {
			if fates[i] == "" || width <= widths[i] {
				fates[i], widths[i] = sp.Action, width
			}
		}
	}
	return fates
}

// layoutCompactionCard shows a running compaction: its stage, a map of the
// context colored by what happens to each item, the spans of the plan as the
// model writes them or as they were applied, and every measured size.
func (a *App) layoutCompactionCard(gtx layout.Context, p *compaction.Progress) layout.Dimensions {
	now := gtx.Now
	if now.IsZero() {
		now = time.Now()
	}
	v := &a.compaction
	v.update(p, now)
	gtx.Execute(op.InvalidateCmd{At: now.Add(compactionFrame)})

	gtx.Constraints.Min.X = gtx.Constraints.Max.X
	return fillRoundedCard(gtx, uiPalette.Card, uiPalette.Violet, unit.Dp(9), unit.Dp(14), func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		add := func(gap unit.Dp, w layout.Widget) {
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Top: gap}.Layout(gtx, w)
			}))
		}
		add(0, func(gtx layout.Context) layout.Dimensions { return a.compactionHeader(gtx, p, now) })
		add(10, func(gtx layout.Context) layout.Dimensions { return a.compactionStages(gtx, p) })
		add(8, func(gtx layout.Context) layout.Dimensions {
			lbl := material.Body2(a.th, escapeInvisibleRunes(p.Detail))
			lbl.TextSize = secondaryTextSize
			lbl.Color = uiPalette.Text
			return lbl.Layout(gtx)
		})
		add(2, func(gtx layout.Context) layout.Dimensions { return a.caption(gtx, compactionActivity(p)) })
		if len(p.Items) > 0 {
			add(12, func(gtx layout.Context) layout.Dimensions { return v.layoutMap(gtx, now) })
			add(6, a.compactionLegend)
		}
		if len(p.Spans) > 0 {
			add(10, a.compactionSpans)
		}
		if p.Excerpt != "" {
			add(10, func(gtx layout.Context) layout.Dimensions {
				return a.layoutTail(gtx, gtx.Dp(unit.Dp(96)), uiPalette.Card, func(gtx layout.Context) layout.Dimensions {
					lbl := material.Body2(a.th, escapeInvisibleRunes(p.Excerpt))
					lbl.TextSize = noteTextSize
					lbl.Color = uiPalette.TextMuted
					return lbl.Layout(gtx)
				})
			})
		}
		if len(tokenBars(p)) > 0 {
			add(12, func(gtx layout.Context) layout.Dimensions { return a.compactionTokens(gtx, p, now) })
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// compactionHeader lays out the card's title, attempt, and elapsed time.
func (a *App) compactionHeader(gtx layout.Context, p *compaction.Progress, now time.Time) layout.Dimensions {
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions { return drawSpinner(gtx, uiPalette.Violet, now) }),
		layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, "COMPACTING CONTEXT")
			lbl.Font.Weight = font.Bold
			lbl.Color = uiPalette.Violet
			return lbl.Layout(gtx)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if p.Attempts < 2 {
				return layout.Dimensions{}
			}
			return drawPill(gtx, a.th, fmt.Sprintf("attempt %d of %d", p.Attempt, p.Attempts), uiPalette.Violet, uiPalette.VioletBg)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.caption(gtx, formatDur(max(now.Sub(p.Started), 0)))
		}),
	)
}

// compactionStages lays out the stages of the current attempt.
func (a *App) compactionStages(gtx layout.Context, p *compaction.Progress) layout.Dimensions {
	type step struct {
		stage compaction.Stage
		label string
	}
	steps := []step{{compaction.StageApply, "Apply"}, {compaction.StageMeasure, "Measure"}, {compaction.StageCommit, "Save"}}
	switch p.Method {
	case compaction.MethodPlan:
		steps = append([]step{{compaction.StageWrite, "Plan"}}, steps...)
	case compaction.MethodSummary:
		steps = append([]step{{compaction.StageWrite, "Summarize"}}, steps...)
	}
	status := hitl.TaskDone
	var cells []layout.FlexChild
	for i, st := range steps {
		if st.stage == p.Stage {
			status = hitl.TaskActive
		} else if status == hitl.TaskActive {
			status = hitl.TaskPending
		}
		state := status
		if i > 0 {
			cells = append(cells, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				size := image.Pt(gtx.Dp(unit.Dp(22)), max(gtx.Dp(unit.Dp(1)), 1))
				fillRect(gtx, size, uiPalette.Border)
				return layout.Dimensions{Size: size}
			}), layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout))
		}
		cells = append(cells,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions { return drawTaskStatusIcon(gtx, a.th, state) }),
			layout.Rigid(layout.Spacer{Width: unit.Dp(4)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := material.Body2(a.th, st.label)
				lbl.TextSize = secondaryTextSize
				lbl.Color = uiPalette.TextMuted
				if state == hitl.TaskActive {
					lbl.Color = uiPalette.Text
					lbl.Font.Weight = font.SemiBold
				}
				return lbl.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
		)
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, cells...)
}

// compactionActivity says what the compaction is waiting for.
func compactionActivity(p *compaction.Progress) string {
	switch p.Stage {
	case compaction.StageWrite:
		switch {
		case p.WrittenBytes > 0 && p.Method == compaction.MethodPlan:
			return fmt.Sprintf("Writing the plan: %s so far, %s", formatBytes(p.WrittenBytes), plural(len(p.Spans), "span"))
		case p.WrittenBytes > 0:
			return fmt.Sprintf("Writing: %s so far", formatBytes(p.WrittenBytes))
		case p.ReasoningBytes > 0:
			return fmt.Sprintf("Reasoning: %s so far", formatBytes(p.ReasoningBytes))
		default:
			return "Waiting for the model's first output"
		}
	case compaction.StageApply:
		return "Building the compacted context"
	case compaction.StageMeasure:
		return "Waiting for the provider's exact token count of the compacted context"
	default:
		return "Saving the checkpoint to the session log"
	}
}

// layoutMap draws the context as a strip with one cell per item, as wide as
// the item's share of the bytes and in the color of its fate. When a plan is
// applied, dropped cells sink to a sliver and summarized ones to less than
// half their height, while the rest stay.
func (v *compactionView) layoutMap(gtx layout.Context, now time.Time) layout.Dimensions {
	size := image.Pt(gtx.Constraints.Max.X, gtx.Dp(unit.Dp(30)))
	defer clip.UniformRRect(image.Rectangle{Max: size}, gtx.Dp(unit.Dp(4))).Push(gtx.Ops).Pop()
	fillRect(gtx, size, uiPalette.CardAlt)

	items := v.progress.Items
	total := 0
	for _, it := range items {
		total += it.Bytes
	}
	if total == 0 {
		return layout.Dimensions{Size: size}
	}
	remains := func(action session.CompactionAction) float64 {
		switch action {
		case session.CompactDrop:
			return 1 - 0.85*v.settled
		case session.CompactSummarize:
			return 1 - 0.6*v.settled
		default:
			return 1
		}
	}
	// Runs of cells too narrow to tell apart are drawn as one.
	gap := max(gtx.Dp(unit.Dp(1)), 1)
	sum, x := 0, 0
	for i := 0; i < len(items); {
		fate := v.fates[i]
		next := x
		for ; i < len(items) && v.fates[i] == fate; i++ {
			sum += items[i].Bytes
			next = int(int64(sum) * int64(size.X) / int64(total))
			if next-x > 3*gap {
				i++
				break
			}
		}
		right := next
		if next-x > 3*gap && next < size.X {
			right -= gap
		}
		_, col := fateStyle(fate)
		h := int(math.Round(float64(size.Y) * remains(fate)))
		if right > x {
			paint.FillShape(gtx.Ops, col, clip.Rect(image.Rect(x, size.Y-h, right, size.Y)).Op())
		}
		x = next
	}

	if v.progress.Stage != compaction.StageCommit {
		drawSweep(gtx, size, now, 70)
	}
	return layout.Dimensions{Size: size}
}

// drawSweep draws a band of light passing over an area, to show that work is
// going on.
func drawSweep(gtx layout.Context, size image.Point, now time.Time, alpha uint8) {
	const period = 2400 * time.Millisecond
	band := max(size.X/5, 1)
	phase := float64(now.UnixNano()%int64(period)) / float64(period)
	x := int(phase*float64(size.X+2*band)) - 2*band
	light := uiPalette.OnSolid
	light.A = alpha
	faded := light
	faded.A = 0
	defer clip.Rect{Max: size}.Push(gtx.Ops).Pop()
	for i, stops := range [2][2]color.NRGBA{{faded, light}, {light, faded}} {
		off := op.Offset(image.Pt(x+i*band, 0)).Push(gtx.Ops)
		area := clip.Rect{Max: image.Pt(band, size.Y)}.Push(gtx.Ops)
		paint.LinearGradientOp{Stop2: f32.Pt(float32(band), 0), Color1: stops[0], Color2: stops[1]}.Add(gtx.Ops)
		paint.PaintOp{}.Add(gtx.Ops)
		area.Pop()
		off.Pop()
	}
}

// compactionLegend names the colors of the map, with the number and size of
// the items in each.
func (a *App) compactionLegend(gtx layout.Context) layout.Dimensions {
	v := &a.compaction
	count := make(map[session.CompactionAction]int)
	bytes := make(map[session.CompactionAction]int)
	for i, it := range v.progress.Items {
		count[v.fates[i]]++
		bytes[v.fates[i]] += it.Bytes
	}
	var entries []layout.Widget
	for _, action := range fateOrder {
		if count[action] == 0 {
			continue
		}
		name, col := fateStyle(action)
		label := fmt.Sprintf("%s %s (%s)", plural(count[action], "item"), name, formatBytes(bytes[action]))
		entries = append(entries, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					d := gtx.Dp(unit.Dp(9))
					fillRect(gtx, image.Pt(d, d), col)
					return layout.Dimensions{Size: image.Pt(d, d)}
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(5)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions { return a.caption(gtx, label) }),
			)
		})
	}
	return layoutWrapped(gtx, unit.Dp(14), unit.Dp(2), entries)
}

// layoutWrapped lays out ws from left to right, starting a new row whenever
// the next one does not fit.
func layoutWrapped(gtx layout.Context, gapX, gapY unit.Dp, ws []layout.Widget) layout.Dimensions {
	var size image.Point
	x, y, rowH := 0, 0, 0
	for _, w := range ws {
		cgtx := gtx
		cgtx.Constraints.Min = image.Point{}
		m := op.Record(gtx.Ops)
		dims := w(cgtx)
		call := m.Stop()
		if x > 0 && x+dims.Size.X > gtx.Constraints.Max.X {
			x, y, rowH = 0, y+rowH+gtx.Dp(gapY), 0
		}
		off := op.Offset(image.Pt(x, y)).Push(gtx.Ops)
		call.Add(gtx.Ops)
		off.Pop()
		size.X = max(size.X, x+dims.Size.X)
		rowH = max(rowH, dims.Size.Y)
		size.Y = y + rowH
		x += dims.Size.X + gtx.Dp(gapX)
	}
	return layout.Dimensions{Size: size}
}

// compactionSpans lists the plan's spans, a few rows at a time: while the
// model writes, the newest ones; after that, all of them in passing.
func (a *App) compactionSpans(gtx layout.Context) layout.Dimensions {
	v := &a.compaction
	spans := v.progress.Spans
	rowH := gtx.Dp(compactionRowHeight)
	size := image.Pt(gtx.Constraints.Max.X, min(len(spans), compactionRows)*rowH)
	defer clip.Rect{Max: size}.Push(gtx.Ops).Pop()
	first := int(v.scroll)
	for i := first; i < len(spans) && i <= first+compactionRows; i++ {
		y := int(math.Round((float64(i) - v.scroll) * float64(rowH)))
		off := op.Offset(image.Pt(0, y)).Push(gtx.Ops)
		rgtx := gtx
		rgtx.Constraints = layout.Exact(image.Pt(size.X, rowH))
		a.compactionSpan(rgtx, spans[i])
		off.Pop()
	}
	return layout.Dimensions{Size: size}
}

// compactionSpan lays out one row of the span list.
func (a *App) compactionSpan(gtx layout.Context, sp compaction.Span) layout.Dimensions {
	name, col := fateStyle(sp.Action)
	line := func(s string, col color.NRGBA, mono bool) layout.Widget {
		return func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(a.th, s)
			lbl.Color = col
			lbl.MaxLines = 1
			if mono {
				lbl.Font.Typeface = fonts.MonoTypeface
			}
			return lbl.Layout(gtx)
		}
	}
	seqs := fmt.Sprintf("seq %d", sp.FromSeq)
	if sp.ToSeq != sp.FromSeq {
		seqs = fmt.Sprintf("seq %d–%d", sp.FromSeq, sp.ToSeq)
	}
	amount := ""
	if sp.Items > 0 {
		amount = fmt.Sprintf("%s, %s", plural(sp.Items, "item"), formatBytes(sp.Bytes))
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			bar := image.Pt(max(gtx.Dp(unit.Dp(3)), 1), gtx.Dp(compactionRowHeight)-gtx.Dp(unit.Dp(6)))
			fillRect(gtx, bar, col)
			return layout.Dimensions{Size: bar}
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Exact(image.Pt(gtx.Dp(unit.Dp(94)), gtx.Constraints.Max.Y))
			return layout.W.Layout(gtx, line(name, col, false))
		}),
		layout.Rigid(line(seqs, uiPalette.Text, true)),
		layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
		layout.Flexed(1, line(escapeInvisibleRunes(sp.Note), uiPalette.TextMuted, false)),
		layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
		layout.Rigid(line(amount, uiPalette.TextMuted, false)),
	)
}

// tokenBar is one row of the card's size comparison.
type tokenBar struct {
	label, value string
	tokens       int // 0 when not known
	col          color.NRGBA
	pending      bool // being measured
}

// tokenBars returns the sizes that p has measured: the context before the
// compaction, and each compacted context.
func tokenBars(p *compaction.Progress) []tokenBar {
	var bars []tokenBar
	if p.BeforeTokens > 0 {
		bars = append(bars, tokenBar{label: "Before", value: formatCount(p.BeforeTokens) + " tokens", tokens: p.BeforeTokens, col: uiPalette.GraphEdge})
	}
	label := func(m compaction.Method, attempt int) string {
		switch m {
		case compaction.MethodPlan:
			return fmt.Sprintf("Plan %d", attempt)
		case compaction.MethodSummary:
			return fmt.Sprintf("Summary %d", attempt)
		case compaction.MethodModelFree:
			return fmt.Sprintf("Model-free %d", attempt)
		default:
			return "After"
		}
	}
	measured := false
	for _, c := range p.Candidates {
		b := tokenBar{label: label(c.Method, c.Attempt), tokens: c.Tokens}
		switch {
		case c.OverWindow:
			b.value, b.col = "over the context window", uiPalette.Danger
		case c.Fits:
			b.value, b.col = formatCount(c.Tokens)+" tokens, fits", uiPalette.Good
		default:
			b.value, b.col = formatCount(c.Tokens)+" tokens, over target", uiPalette.Warn
		}
		bars = append(bars, b)
		measured = c.Method == p.Method && c.Attempt == p.Attempt
	}
	if p.Stage == compaction.StageMeasure && !measured {
		bars = append(bars, tokenBar{label: label(p.Method, p.Attempt), value: "measuring…", pending: true})
	}
	return bars
}

// longestBar returns the token count that a full-length bar stands for.
func longestBar(p *compaction.Progress) int {
	longest := max(p.BeforeTokens, p.TargetTokens, 1)
	for _, c := range p.Candidates {
		longest = max(longest, c.Tokens)
	}
	return longest
}

// compactionTokens compares the measured sizes with the target.
func (a *App) compactionTokens(gtx layout.Context, p *compaction.Progress, now time.Time) layout.Dimensions {
	v := &a.compaction
	labelW, valueW := gtx.Dp(unit.Dp(100)), gtx.Dp(unit.Dp(215))
	barW := max(gtx.Constraints.Max.X-labelW-valueW, 0)
	target := labelW + int(int64(barW)*int64(p.TargetTokens)/int64(longestBar(p)))
	text := func(s string, col color.NRGBA, width int) layout.Widget {
		return func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min.X, gtx.Constraints.Max.X = width, width
			lbl := material.Caption(a.th, s)
			lbl.Color = col
			lbl.MaxLines = 1
			return lbl.Layout(gtx)
		}
	}
	bars := tokenBars(p)
	rows := make([]layout.FlexChild, 0, len(bars)+1)
	for i, b := range bars {
		rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			valueCol := uiPalette.TextMuted
			if b.tokens > 0 && b.label != "Before" || b.col == uiPalette.Danger {
				valueCol = b.col
			}
			return layout.Inset{Bottom: unit.Dp(3)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(text(b.label, uiPalette.Text, labelW)),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						size := image.Pt(barW, gtx.Dp(unit.Dp(12)))
						fillRect(gtx, size, uiPalette.CardAlt)
						fillRect(gtx, image.Pt(int(math.Round(v.bars[i]*float64(barW))), size.Y), b.col)
						if b.pending {
							drawSweep(gtx, size, now, 255)
						}
						return layout.Dimensions{Size: size}
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						inset := gtx.Dp(unit.Dp(10))
						return layout.Inset{Left: unit.Dp(10)}.Layout(gtx, text(b.value, valueCol, max(valueW-inset, 0)))
					}),
				)
			})
		}))
	}
	rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		return layout.Inset{Top: unit.Dp(1)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min.X = 0
			m := op.Record(gtx.Ops)
			dims := a.caption(gtx, "target: at most "+formatCount(p.TargetTokens)+" tokens")
			call := m.Stop()
			x := min(target+gtx.Dp(unit.Dp(5)), max(gtx.Constraints.Max.X-dims.Size.X, 0))
			defer op.Offset(image.Pt(x, 0)).Push(gtx.Ops).Pop()
			call.Add(gtx.Ops)
			return layout.Dimensions{Size: image.Pt(gtx.Constraints.Max.X, dims.Size.Y)}
		})
	}))
	dims := layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)

	// The target line runs across every bar.
	dash := max(gtx.Dp(unit.Dp(3)), 1)
	lineW := max(gtx.Dp(unit.Dp(1.5)), 1)
	for y := 0; y < dims.Size.Y; y += 2 * dash {
		paint.FillShape(gtx.Ops, uiPalette.Text, clip.Rect(image.Rect(target, y, target+lineW, min(y+dash, dims.Size.Y))).Op())
	}
	return dims
}

// drawSpinner draws a turning arc.
func drawSpinner(gtx layout.Context, col color.NRGBA, now time.Time) layout.Dimensions {
	const period = 1100 * time.Millisecond
	d := max(gtx.Dp(unit.Dp(14)), 10)
	width := float32(max(gtx.Dp(unit.Dp(2)), 1))
	r := (float32(d) - width) / 2
	c := f32.Pt(float32(d)/2, float32(d)/2)
	angle := 2 * math.Pi * float64(now.UnixNano()%int64(period)) / float64(period)
	sin, cos := math.Sincos(angle)
	start := c.Add(f32.Pt(r*float32(cos), r*float32(sin)))
	var p clip.Path
	p.Begin(gtx.Ops)
	p.MoveTo(start)
	p.ArcTo(c, c, 1.5*math.Pi)
	paint.FillShape(gtx.Ops, col, clip.Stroke{Path: p.End(), Width: width}.Op())
	return layout.Dimensions{Size: image.Pt(d, d)}
}

// formatBytes formats n bytes in decimal units.
func formatBytes(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d B", n)
	case n < 1_000_000:
		return fmt.Sprintf("%.1f KB", float64(n)/1000)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/1_000_000)
	}
}

// formatCount formats n with thousands separators.
func formatCount(n int) string {
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// plural returns n and noun, in the plural unless n is 1.
func plural(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return formatCount(n) + " " + noun
}
