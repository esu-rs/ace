package ui

import (
	"image"
	"math"
	"slices"
	"time"

	"gioui.org/gesture"
	"gioui.org/io/event"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
)

const (
	// paneBarMinor is the width of a pane scrollbar's indicator and
	// paneBarPad the padding around it, as in material.Scrollbar.
	paneBarMinor = unit.Dp(6)
	paneBarPad   = unit.Dp(2)
	// paneBarMinThumb is the shortest a pane scrollbar's indicator gets.
	paneBarMinThumb = unit.Dp(38)
	// paneAttachSlop is how close to the end of a pane a downward scroll must
	// come to re-attach auto-follow. Streamed content can grow the pane
	// between frames, so requiring the exact end would let a busy stream keep
	// the user from ever reaching it.
	paneAttachSlop = unit.Dp(48)
	// paneOverscan is how far beyond a pane's edges an item is told it is in
	// view (see itemView), so that small shifts of the content within a frame
	// never expose anything undrawn.
	paneOverscan = unit.Dp(96)
	// maxScrollFrameDt bounds the time step, in seconds, of one frame of
	// scroll animation. The bound is loose so that the animation keeps pace
	// with the clock through slow frames instead of stalling and then
	// catching up.
	maxScrollFrameDt = 0.25
)

// scrollPane is the state of one vertically scrolling pane. The three panes
// share it, so they scroll and follow new content alike:
//
//   - the wheel scrolls smoothly, with exponential easing at the display's
//     frame rate, over any content that does not use the wheel itself (a
//     flowchart zooms with it);
//   - while attached, the pane glides along with the end of its content;
//     scrolling up detaches it at once, and scrolling down to the end, or
//     clicking the floating down-arrow button, attaches it again;
//   - a scrollbar at the pane's edge maps positions in pixels rather than in
//     items, which range from one line to thousands of pixels tall.
//
// It belongs to the UI goroutine.
type scrollPane struct {
	list layout.List
	// attached reports whether the pane follows the end of its content.
	attached     bool
	wheelTag     byte
	wheelRemPx   float64 // wheel distance still to scroll, in pixels
	lastScrollAt time.Time
	toEndBtn     widget.Clickable
	// heights caches the measured height of each item, padding included, by
	// index, at list width heightsW; 0 means not measured yet.
	heights  []int
	heightsW int
	bar      paneScrollbar
	// placed records where the last list pass assumed each of its windowed
	// items to be (see layoutItems).
	placed []placedItem
	// measureOps receives the discarded drawing of measureItems.
	measureOps op.Ops
}

func newScrollPane() scrollPane {
	return scrollPane{list: layout.List{Axis: layout.Vertical}, attached: true}
}

// paneItem lays out item idx of a pane, padding included. Items with long
// content draw only the part that view says can be seen.
type paneItem func(gtx layout.Context, idx int, view *itemView) layout.Dimensions

// paneOptions adapts a scrollPane to one pane.
type paneOptions struct {
	// frozen keeps a pane whose content is a past snapshot from attaching to
	// its end when scrolled there.
	frozen bool
	// button is the diameter of the down-arrow button, and buttonInset its
	// distance from the pane's bottom right corner.
	button      unit.Dp
	buttonInset layout.Inset
	// onToEnd runs when the down-arrow button is clicked.
	onToEnd func()
	// overlay draws over the list, which is listW pixels wide.
	overlay func(gtx layout.Context, listW int)
}

// itemView tells the widgets of a pane item which part of the item can be
// seen, so that long text draws only that part. The zero value means that
// everything must be drawn.
type itemView struct {
	windowed bool
	// top and bottom bound the visible part, in pixels from the item's top.
	top, bottom int
	// height is the item's height when last laid out, or 0 when unknown.
	height int
	// used reports that a widget drew only part of itself.
	used bool
}

// span returns the range of pixels, from its own top, that a widget h pixels
// tall within the item must draw. The widget need not know where in the item
// it is: it lies somewhere within the item's height, so it draws everything
// that any such place could show.
func (v *itemView) span(h int) (lo, hi int) {
	if v == nil || !v.windowed {
		return 0, h
	}
	v.used = true
	slack := max(0, v.height-h)
	lo = min(max(0, v.top-slack), h)
	return lo, min(max(lo, v.bottom), h)
}

// child returns the view for a widget at offset y within a widget h pixels
// tall that this view is for. childH is the child's height when last laid
// out, or 0 when unknown.
func (v *itemView) child(y, h, childH int) itemView {
	if v == nil || !v.windowed {
		return itemView{}
	}
	return itemView{windowed: true, top: v.top - y, bottom: v.bottom - y, height: childH + max(0, v.height-h)}
}

// rowCache remembers the size of each row of a tall widget, so that rows out of
// view keep their place without being laid out. Whoever owns it replaces it
// when the rows' content changes.
type rowCache struct {
	sizes  []image.Point // zero means not measured yet
	layout mdLayoutKey
}

// layoutRows stacks n rows vertically, laying out only those that can be seen,
// those that rc has no size for, and those that volatile reports can change
// size by themselves. textSize is the text size that the caller varies, if any.
func (a *App) layoutRows(gtx layout.Context, rc *rowCache, n int, textSize unit.Sp, volatile func(i int) bool, row func(gtx layout.Context, i int) layout.Dimensions) layout.Dimensions {
	gtx.Constraints.Min.Y = 0
	key := mdLayoutKey{minW: gtx.Constraints.Min.X, maxW: gtx.Constraints.Max.X, size: textSize, metric: gtx.Metric}
	if rc.layout != key || len(rc.sizes) != n {
		rc.layout, rc.sizes = key, make([]image.Point, n)
	}
	total := 0
	for _, sz := range rc.sizes {
		total += sz.Y
	}
	lo, hi := a.view.span(total)
	size := image.Point{X: gtx.Constraints.Min.X}
	for i, sz := range rc.sizes {
		if sz.Y == 0 || (size.Y < hi && size.Y+sz.Y > lo) || (volatile != nil && volatile(i)) {
			off := op.Offset(image.Pt(0, size.Y)).Push(gtx.Ops)
			sz = row(gtx, i).Size
			off.Pop()
			rc.sizes[i] = sz
		}
		size.X = max(size.X, sz.X)
		size.Y += sz.Y
	}
	return layout.Dimensions{Size: size}
}

// placedItem is where a list pass assumed an item to be: its top, in pixels
// from the pane's top, and its height.
type placedItem struct {
	idx, y, height int
}

// reset returns the pane to the top of new content, attached or not.
func (p *scrollPane) reset(attached bool) {
	p.list.Position = layout.Position{}
	p.attached = attached
	p.wheelRemPx = 0
	p.lastScrollAt = time.Time{}
	p.heights = p.heights[:0]
	p.bar.dragging = false
}

// attach makes the pane follow the end of its content.
func (p *scrollPane) attach() {
	p.attached = true
	p.wheelRemPx = 0
}

// layout lays out the pane's n items and handles its scrolling.
func (p *scrollPane) layout(gtx layout.Context, n int, opts paneOptions, item paneItem) layout.Dimensions {
	listW := max(0, gtx.Constraints.Max.X-gtx.Dp(paneBarMinor+2*paneBarPad))
	viewH := gtx.Constraints.Max.Y
	p.syncHeights(n, listW)

	if p.toEndBtn.Clicked(gtx) {
		p.attach()
		pos := p.list.Position
		if keepWindow := pos.Count + 4; n > keepWindow && pos.First < n-keepWindow {
			p.list.Position.First = n - keepWindow
			p.list.Position.Offset = 0
		}
		if opts.onToEnd != nil {
			opts.onToEnd()
		}
		gtx.Execute(op.InvalidateCmd{})
	}

	// Drain wheel and trackpad scroll events.
	for {
		ev, ok := gtx.Event(pointer.Filter{
			Target:  &p.wheelTag,
			Kinds:   pointer.Scroll,
			ScrollY: pointer.ScrollRange{Min: -10_000, Max: 10_000},
		})
		if !ok {
			break
		}
		pe, ok := ev.(pointer.Event)
		if !ok || pe.Kind != pointer.Scroll || pe.Scroll.Y == 0 {
			continue
		}
		if pe.Scroll.Y < 0 {
			// Intentional upward scroll detaches auto-follow immediately.
			p.attached = false
			if p.wheelRemPx > 0 {
				p.wheelRemPx = 0
			}
		} else if p.wheelRemPx < 0 {
			p.wheelRemPx = 0
		}
		p.wheelRemPx += float64(pe.Scroll.Y)
	}

	// A scrollbar press or drag positions the list directly.
	if frac, ok := p.bar.update(gtx, p.barGeometry(gtx, n, viewH)); ok {
		p.wheelRemPx = 0
		if frac < 1 {
			p.attached = false
		}
		p.scrollTo(gtx, frac, n, viewH)
	}
	scrollingDown := p.wheelRemPx > 0

	now := gtx.Now
	if now.IsZero() {
		now = time.Now()
	}
	animating := false
	stepDt := func() float64 {
		animating = true
		dt := 1.0 / 60.0
		if !p.lastScrollAt.IsZero() {
			if d := now.Sub(p.lastScrollAt).Seconds(); d > 0 {
				dt = min(d, maxScrollFrameDt)
			}
		}
		p.lastScrollAt = now
		return dt
	}

	if math.Abs(p.wheelRemPx) >= 0.5 {
		alpha := 1.0 - math.Exp(-24.0*stepDt())
		step := p.wheelRemPx * alpha
		if math.Abs(p.wheelRemPx) < 2.0 {
			step = p.wheelRemPx
		}
		intStep := int(math.Round(step))
		if intStep == 0 {
			if p.wheelRemPx > 0 {
				intStep = 1
			} else {
				intStep = -1
			}
		}
		pos := p.list.Position
		if intStep > 0 && pos.Count > 0 && pos.First+pos.Count >= n {
			maxDown := -pos.OffsetLast
			if maxDown <= 0 {
				intStep = 0
				p.wheelRemPx = 0
			} else if intStep > maxDown {
				intStep = maxDown
				p.wheelRemPx = 0
			}
		}
		p.list.Position.Offset += intStep
		p.wheelRemPx -= float64(intStep)

		pos = p.list.Position
		if pos.First == 0 && pos.Offset <= 0 && p.wheelRemPx < 0 {
			p.list.Position.Offset = 0
			p.wheelRemPx = 0
		}
		if !pos.BeforeEnd && p.wheelRemPx > 0 {
			p.wheelRemPx = 0
		}
		if math.Abs(p.wheelRemPx) >= 0.5 {
			gtx.Execute(op.InvalidateCmd{})
		} else {
			p.wheelRemPx = 0
			animating = false
		}
	} else {
		p.wheelRemPx = 0
		if p.attached && !p.bar.dragging && p.list.Position.BeforeEnd && n > 0 {
			pos := p.list.Position
			if keepWindow := pos.Count + 6; pos.Count > 0 && n > keepWindow && pos.First < n-keepWindow {
				p.list.Position.First = n - (pos.Count + 4)
				p.list.Position.Offset = 0
				pos = p.list.Position
			}
			remPx := max(0, -pos.OffsetLast)
			avg := p.avgHeight(gtx, n)
			for i := pos.First + pos.Count; i < n; i++ {
				remPx += p.height(i, avg)
			}
			if remPx > 0 {
				alpha := 1.0 - math.Exp(-18.0*stepDt())
				step := int(math.Ceil(float64(remPx) * alpha))
				minStep := gtx.Dp(unit.Dp(2))
				if minStep < 2 {
					minStep = 2
				}
				if step < minStep {
					step = minStep
				}
				if step > remPx {
					step = remPx
				}
				p.list.Position.Offset += step
				gtx.Execute(op.InvalidateCmd{})
			}
		}
	}
	if !animating {
		p.lastScrollAt = time.Time{}
	}

	preFirst := p.list.Position.First
	preOffset := p.list.Position.Offset

	return layout.Stack{}.Layout(gtx,
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			size := gtx.Constraints.Max
			lgtx := gtx
			lgtx.Constraints.Max.X = listW
			lgtx.Constraints.Min.X = min(lgtx.Constraints.Min.X, listW)
			p.layoutItems(lgtx, n, item)

			after := p.list.Position
			if after.OffsetLast > 0 && (after.First > 0 || after.Offset > 0) {
				if after.First == 0 && after.Offset < after.OffsetLast {
					p.list.Position.Offset = 0
				} else {
					p.list.Position.Offset -= after.OffsetLast
				}
				gtx.Execute(op.InvalidateCmd{})
			}
			// Measure every item when the scrollbar asks to, and while the
			// pointer is on the bar whenever an item has no height yet (it is
			// new, or the content or width changed). This runs after the
			// list, so the items have handled this frame's input, and the bar
			// below is drawn with the measured heights.
			if p.bar.measure || (p.bar.overBar && slices.Contains(p.heights, 0)) {
				p.bar.measure = false
				p.measureItems(lgtx, n, item)
			}
			movedUp := after.First < preFirst || (after.First == preFirst && after.Offset < preOffset)
			// The end counts as reached within paneAttachSlop of it when
			// scrolling down, since the stream may have grown the content
			// since the scroll step was computed.
			nearEnd := !after.BeforeEnd || (after.First+after.Count >= n && -after.OffsetLast <= gtx.Dp(paneAttachSlop))
			switch {
			case p.bar.dragging:
			case movedUp && after.BeforeEnd:
				p.attached = false
				// Upward wheel momentum continues: moving into an earlier
				// item renumbers First, which is not a reason to stop.
				if p.wheelRemPx > 0 {
					p.wheelRemPx = 0
				}
			case opts.frozen:
			case !after.BeforeEnd && p.wheelRemPx >= 0, scrollingDown && nearEnd:
				p.attached = true
			}
			if p.attached && !p.bar.dragging && after.BeforeEnd {
				gtx.Execute(op.InvalidateCmd{})
			}
			return layout.Dimensions{Size: size}
		}),
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			p.layoutBar(gtx, p.barGeometry(gtx, n, viewH), listW)
			if opts.overlay != nil {
				opts.overlay(gtx, listW)
			}
			return layout.Dimensions{}
		}),
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			if p.attached || !p.list.Position.BeforeEnd {
				return layout.Dimensions{}
			}
			return layout.SE.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return opts.buttonInset.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return drawScrollToBottomButton(gtx, &p.toEndBtn, opts.button)
				})
			})
		}),
	)
}

// layoutItems lays out the list. Each item is told which part of it is in
// view before the list has settled where the item goes, so when that turns
// out to have been wrong by more than the overscan (an item of unknown height
// scrolled into view from below, or the content ended sooner than expected),
// the list is laid out again from the position the first pass settled on,
// and the first pass's drawing is discarded.
func (p *scrollPane) layoutItems(gtx layout.Context, n int, item paneItem) {
	overscan := gtx.Dp(paneOverscan)
	viewH := gtx.Constraints.Max.Y
	for pass := range 2 {
		m := op.Record(gtx.Ops)
		p.placed = p.placed[:0]
		laidOut := 0 // height of the items laid out in this pass
		p.list.Layout(gtx, n, func(gtx layout.Context, idx int) layout.Dimensions {
			// The list lays items out downward from the first visible one,
			// then upward from it.
			pos := p.list.Position
			y := laidOut - pos.Offset
			if idx < pos.First {
				y = -pos.Offset - p.heights[idx]
			}
			view := itemView{windowed: true, top: -y - overscan, bottom: viewH - y + overscan, height: p.heights[idx]}

			im := op.Record(gtx.Ops)
			dims := item(gtx, idx, &view)
			call := im.Stop()
			// The item goes inside the wheel area, not over it: a widget that
			// takes pointer input hides everything beneath it from the
			// pointer except the areas it is nested in.
			area := clip.Rect{Max: dims.Size}.Push(gtx.Ops)
			event.Op(gtx.Ops, &p.wheelTag)
			call.Add(gtx.Ops)
			area.Pop()

			if view.used {
				p.placed = append(p.placed, placedItem{idx: idx, y: y, height: view.height})
			}
			p.heights[idx] = dims.Size.Y
			laidOut += dims.Size.Y
			return dims
		})
		call := m.Stop()
		if pass > 0 || !p.misplaced(viewH, overscan) {
			call.Add(gtx.Ops)
			return
		}
	}
}

// misplaced reports whether a visible item of the last list pass was drawn
// for a place that differs from where it ended up by more than slop pixels.
func (p *scrollPane) misplaced(viewH, slop int) bool {
	pos := p.list.Position
	for _, it := range p.placed {
		y := -pos.Offset
		for i := pos.First; i < it.idx; i++ {
			y += p.heights[i]
		}
		for i := it.idx; i < pos.First; i++ {
			y -= p.heights[i]
		}
		h := p.heights[it.idx]
		if y >= viewH || y+h <= 0 {
			continue
		}
		if max(y-it.y, it.y-y)+max(h-it.height, it.height-h) > slop {
			return true
		}
	}
	return false
}

// measureItems records the height of every item that the list did not just
// lay out, by laying it out once more with input disabled and discarding what
// it draws. gtx is the list's context. With every height measured, the
// scrollbar maps positions exactly instead of through estimates that change
// as items come into view, which would move the content unevenly, and even
// backwards, under a steady drag. Since this lays out every item, it runs
// only while the scrollbar is in use, not on every frame.
func (p *scrollPane) measureItems(gtx layout.Context, n int, item paneItem) {
	pos := p.list.Position
	mgtx := gtx
	mgtx.Ops = &p.measureOps
	mgtx.Source = gtx.Source.Disabled()
	// The main-axis constraints layout.List gives its children.
	mgtx.Constraints.Min.Y = 0
	mgtx.Constraints.Max.Y = 1e6
	for i := range min(n, len(p.heights)) {
		if i >= pos.First && i < pos.First+pos.Count {
			continue
		}
		p.measureOps.Reset()
		// Nothing of the item is in view.
		p.heights[i] = item(mgtx, i, &itemView{windowed: true}).Size.Y
	}
	p.measureOps.Reset()
}

// syncHeights sizes the height cache for n items laid out at width, dropping
// every measurement when the width changed.
func (p *scrollPane) syncHeights(n, width int) {
	if width != p.heightsW {
		p.heightsW = width
		clear(p.heights)
	}
	if len(p.heights) > n {
		p.heights = p.heights[:n]
	}
	if k := n - len(p.heights); k > 0 {
		p.heights = append(p.heights, make([]int, k)...)
	}
}

// avgHeight returns the average measured height of the first n items, or a
// typical item height when none is measured.
func (p *scrollPane) avgHeight(gtx layout.Context, n int) int {
	sum, known := 0, 0
	for _, h := range p.heights[:min(n, len(p.heights))] {
		if h > 0 {
			sum += h
			known++
		}
	}
	if known == 0 {
		return gtx.Dp(unit.Dp(72))
	}
	return sum / known
}

// height returns item i's measured height, or avg if it has none.
func (p *scrollPane) height(i, avg int) int {
	if i < len(p.heights) && p.heights[i] > 0 {
		return p.heights[i]
	}
	return avg
}

// extent estimates the height of all n items and how far the pane is scrolled
// down into them, in pixels. Unmeasured items count at the average measured
// height.
func (p *scrollPane) extent(gtx layout.Context, n int) (total, top int) {
	avg := p.avgHeight(gtx, n)
	first := min(p.list.Position.First, n)
	for i := range n {
		h := p.height(i, avg)
		if i < first {
			top += h
		}
		total += h
	}
	return total, top + p.list.Position.Offset
}

// scrollTo scrolls the list so that the fraction frac of the content's
// scrollable height lies above the pane; 1 scrolls to the end.
func (p *scrollPane) scrollTo(gtx layout.Context, frac float32, n, viewH int) {
	if n == 0 {
		return
	}
	total, _ := p.extent(gtx, n)
	top := int(math.Round(float64(frac) * float64(max(total-viewH, 0))))
	if frac >= 1 {
		// Past the last item: the list stops at its end, which the estimate
		// may place too high.
		top = total
	}
	avg := p.avgHeight(gtx, n)
	i := 0
	for ; i < n-1; i++ {
		h := p.height(i, avg)
		if top < h {
			break
		}
		top -= h
	}
	p.list.Position.First = i
	p.list.Position.Offset = top
}

// paneScrollbar is a pane's scrollbar. A pane's items range from one line to
// thousands of pixels tall, so the scrollbar maps the scroll position in
// pixels, through the measured item heights, rather than in rows as
// material.Scrollbar does; and it positions the list from where the pointer
// is rather than by how far it moved, so a dragged indicator stays under the
// pointer. When the pointer reaches the bar or presses it, every item is
// measured (see measureItems), so a drag maps exactly.
type paneScrollbar struct {
	drag     gesture.Drag
	hover    gesture.Hover // over the indicator
	hovered  bool
	dragging bool
	grab     float32 // pointer offset from the indicator's top, in pixels
	frac     float32 // scroll fraction the press or drag asks for
	// thumb is the indicator's length when the drag began; it is kept while
	// dragging, since the heights it comes from can still change (an item
	// that is streaming, or every item when a press measures them).
	thumb int
	// barHover tracks the pointer over the whole bar; overBar is its state.
	barHover gesture.Hover
	overBar  bool
	// measure asks the pane to measure every item this frame.
	measure bool
}

// barGeometry is the layout of a pane scrollbar, in pixels.
type barGeometry struct {
	scrollable bool
	pad        int     // padding at each end of the track
	track      int     // length of the track between the paddings
	thumb      int     // length of the indicator
	frac       float32 // scroll fraction: 0 at the top, 1 at the end
}

// barGeometry lays out the scrollbar along a viewH-pixel pane showing n items
// at the list's current position.
func (p *scrollPane) barGeometry(gtx layout.Context, n, viewH int) barGeometry {
	pad := gtx.Dp(paneBarPad)
	g := barGeometry{pad: pad, track: viewH - 2*pad}
	pos := p.list.Position
	atTop := pos.First == 0 && pos.Offset <= 0
	if n == 0 || g.track <= 0 || (atTop && !pos.BeforeEnd) {
		// Everything fits.
		return g
	}
	g.scrollable = true
	total, top := p.extent(gtx, n)
	total = max(total, viewH+1)
	switch {
	case p.bar.dragging:
		g.frac = p.bar.frac
	case !pos.BeforeEnd:
		g.frac = 1
	case atTop:
		g.frac = 0
	default:
		g.frac = min(max(float32(top)/float32(total-viewH), 0), 1)
	}
	thumb := int(float32(g.track) * float32(viewH) / float32(total))
	if p.bar.dragging {
		thumb = p.bar.thumb
	}
	g.thumb = min(max(thumb, gtx.Dp(paneBarMinThumb)), g.track)
	return g
}

// update handles input on the scrollbar laid out last frame with geometry g.
// It reports the scroll fraction that a press or drag asks for, if any. A
// press on the track off the indicator centers the indicator there.
func (sb *paneScrollbar) update(gtx layout.Context, g barGeometry) (float32, bool) {
	sb.hovered = sb.hover.Update(gtx.Source)
	over := sb.barHover.Update(gtx.Source)
	if over && !sb.overBar {
		// Measure as the pointer arrives, so that a press then starts from
		// exact geometry.
		sb.measure = true
	}
	sb.overBar = over
	moved := false
	for {
		ev, ok := sb.drag.Update(gtx.Metric, gtx.Source, gesture.Vertical)
		if !ok {
			break
		}
		y := ev.Position.Y - float32(g.pad)
		switch ev.Kind {
		case pointer.Press:
			if !g.scrollable {
				continue
			}
			// A touch press arrives without hovering first; measuring again
			// also catches items that changed size off screen.
			sb.measure = true
			sb.dragging = true
			sb.thumb = g.thumb
			sb.grab = y - g.frac*float32(g.track-g.thumb)
			if sb.grab < 0 || sb.grab > float32(g.thumb) {
				sb.grab = float32(g.thumb) / 2
			}
		case pointer.Drag:
			if !sb.dragging {
				continue
			}
		default: // pointer.Release or pointer.Cancel
			sb.dragging = false
			continue
		}
		travel := float32(g.track - g.thumb)
		if travel <= 0 {
			continue
		}
		sb.frac = min(max((y-sb.grab)/travel, 0), 1)
		moved = true
	}
	return sb.frac, moved
}

// layoutBar draws the scrollbar with geometry g in the pane's columns from x
// to its right edge, and registers its input areas.
func (p *scrollPane) layoutBar(gtx layout.Context, g barGeometry, x int) {
	if !g.scrollable {
		return
	}
	sb := &p.bar
	size := image.Pt(gtx.Constraints.Max.X-x, gtx.Constraints.Max.Y)
	defer op.Offset(image.Pt(x, 0)).Push(gtx.Ops).Pop()

	area := clip.Rect{Max: size}.Push(gtx.Ops)
	sb.drag.Add(gtx.Ops)
	// The wheel scrolls the pane over its scrollbar too.
	pass := pointer.PassOp{}.Push(gtx.Ops)
	event.Op(gtx.Ops, &p.wheelTag)
	sb.barHover.Add(gtx.Ops)
	pass.Pop()
	area.Pop()

	minor := gtx.Dp(paneBarPad)
	top := g.pad + int(math.Round(float64(g.frac)*float64(g.track-g.thumb)))
	thumb := image.Rect(minor, top, size.X-minor, top+g.thumb)
	col := uiPalette.Text
	col.A = 150
	if sb.hovered || sb.dragging {
		col.A = 200
	}
	paint.FillShape(gtx.Ops, col, clip.UniformRRect(thumb, thumb.Dx()/2).Op(gtx.Ops))
	hover := clip.Rect(thumb).Push(gtx.Ops)
	pass = pointer.PassOp{}.Push(gtx.Ops)
	sb.hover.Add(gtx.Ops)
	pass.Pop()
	hover.Pop()
}
