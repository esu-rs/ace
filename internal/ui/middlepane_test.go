package ui

import (
	"fmt"
	"image"
	"math"
	"strings"
	"testing"
	"time"

	"gioui.org/f32"
	"gioui.org/io/input"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/esu-rs/ace/internal/hitl"
)

// paneHarness renders frames of one widget at a given size, 16 ms apart.
type paneHarness struct {
	ops    op.Ops
	router input.Router
	now    time.Time
}

func (h *paneHarness) render(size image.Point, w layout.Widget) layout.Dimensions {
	h.ops.Reset()
	h.now = h.now.Add(16 * time.Millisecond)
	gtx := layout.Context{
		Ops:         &h.ops,
		Source:      h.router.Source(),
		Now:         h.now,
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(size),
	}
	dims := w(gtx)
	h.router.Frame(gtx.Ops)
	return dims
}

// fixedBlock is a Middle-pane block *height pixels tall.
func fixedBlock(height *int) middleBlock {
	return middleBlock{layout: func(gtx layout.Context) layout.Dimensions {
		return layout.Dimensions{Size: image.Pt(gtx.Constraints.Max.X, *height)}
	}}
}

// pixelGtx is a context for computing pixel geometry at 1 px per dp.
var pixelGtx = layout.Context{Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}}

func barThumbTop(g barGeometry) int {
	return g.pad + int(math.Round(float64(g.frac)*float64(g.track-g.thumb)))
}

func TestMiddleScrollbarDragKeepsTheIndicatorUnderThePointer(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	a.middlePinnedBottom = false
	// One very tall block among many short ones: row-based mapping (and
	// estimates from whichever rows are on screen) would make the indicator
	// drift from the pointer.
	tall, short := 2000, 40
	blocks := []middleBlock{fixedBlock(&tall)}
	for range 30 {
		blocks = append(blocks, fixedBlock(&short))
	}
	size := image.Pt(600, 400)
	var h paneHarness
	frame := func() {
		h.render(size, func(gtx layout.Context) layout.Dimensions {
			return a.layoutSmoothMiddleList(gtx, blocks, false)
		})
	}
	frame()
	frame()

	g := a.middleBarGeometry(pixelGtx, len(blocks), size.Y)
	if !g.scrollable || g.frac != 0 {
		t.Fatalf("expected a scrollbar at the top, got %+v", g)
	}
	barX := float32(size.X - 5)
	y0 := float32(barThumbTop(g) + 10)
	h.router.Queue(pointer.Event{Kind: pointer.Press, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(barX, y0)})
	frame()
	start := barThumbTop(a.middleBarGeometry(pixelGtx, len(blocks), size.Y))
	for _, dy := range []float32{100, 200, 130} {
		h.router.Queue(pointer.Event{Kind: pointer.Move, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(barX, y0+dy)})
		frame()
		got := barThumbTop(a.middleBarGeometry(pixelGtx, len(blocks), size.Y))
		if want := start + int(dy); got < want-1 || got > want+1 {
			t.Fatalf("dragged %vpx: indicator top at %d, want %d", dy, got, want)
		}
	}
	if pos := a.middleList.Position; pos.First == 0 && pos.Offset == 0 {
		t.Fatal("dragging the indicator down must scroll the pane")
	}

	// Dragging to the bottom of the track reaches the very end of the content.
	h.router.Queue(pointer.Event{Kind: pointer.Move, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(barX, float32(size.Y+200))})
	frame()
	h.router.Queue(pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: f32.Pt(barX, float32(size.Y+200))})
	frame()
	if a.middleBar.dragging {
		t.Fatal("releasing the pointer must end the drag")
	}
	if a.middleList.Position.BeforeEnd {
		t.Fatalf("dragging to the bottom must reach the end, got %+v", a.middleList.Position)
	}
}

func TestMiddleScrollbarDragMovesContentSteadily(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	a.middlePinnedBottom = false
	// Only the tall first block is on screen before the drag. Estimating the
	// others from it, then remapping the drag as they came into view, would
	// move the content unevenly and even backwards.
	tall, short := 1000, 40
	blocks := []middleBlock{fixedBlock(&tall)}
	for range 30 {
		blocks = append(blocks, fixedBlock(&short))
	}
	// itemH is block i's height in the list, padding included.
	itemH := func(i int) int {
		top, bottom := middleItemPads(i, len(blocks))
		body := short
		if i == 0 {
			body = tall
		}
		return int(top) + body + int(bottom)
	}
	// contentTop is how far the pane is scrolled into the content.
	contentTop := func() int {
		pos := a.middleList.Position
		y := pos.Offset
		for i := range pos.First {
			y += itemH(i)
		}
		return y
	}
	size := image.Pt(600, 400)
	var h paneHarness
	frame := func() {
		h.render(size, func(gtx layout.Context) layout.Dimensions {
			return a.layoutSmoothMiddleList(gtx, blocks, false)
		})
	}
	frame()
	frame()

	// The pointer reaches the bar before pressing it, as a mouse does, and
	// every block gets measured.
	barX := float32(size.X - 5)
	h.router.Queue(pointer.Event{Kind: pointer.Move, Source: pointer.Mouse, Position: f32.Pt(barX, 200)})
	frame()
	for i, got := range a.middleHeights {
		if want := itemH(i); got != want {
			t.Fatalf("block %d measured %d px, want %d", i, got, want)
		}
	}

	y0 := float32(barThumbTop(a.middleBarGeometry(pixelGtx, len(blocks), size.Y)) + 5)
	h.router.Queue(pointer.Event{Kind: pointer.Press, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(barX, y0)})
	frame()
	// Drag down past the tall block into the short ones, stopping short of
	// the end.
	prev, y := contentTop(), y0
	for y < 300 {
		y += 10
		h.router.Queue(pointer.Event{Kind: pointer.Move, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(barX, y)})
		frame()
		got := contentTop()
		if got < prev {
			t.Fatalf("dragging down to y=%v moved the content back from %d to %d px", y, prev, got)
		}
		prev = got
	}
	if pos := a.middleList.Position; pos.First == 0 || !pos.BeforeEnd {
		t.Fatalf("expected the drag to end among the short blocks, got %+v", pos)
	}

	// Releasing leaves the indicator where it was dropped.
	thumb := barThumbTop(a.middleBarGeometry(pixelGtx, len(blocks), size.Y))
	h.router.Queue(pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: f32.Pt(barX, y)})
	frame()
	if got := barThumbTop(a.middleBarGeometry(pixelGtx, len(blocks), size.Y)); got < thumb-1 || got > thumb+1 {
		t.Fatalf("the indicator moved from %d to %d on release", thumb, got)
	}
}

func TestDownwardScrollReattachesWhileContentKeepsGrowing(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	a.middlePinnedBottom = false
	short, last := 40, 40
	var blocks []middleBlock
	for range 19 {
		blocks = append(blocks, fixedBlock(&short))
	}
	blocks = append(blocks, fixedBlock(&last))
	size := image.Pt(600, 400)
	var h paneHarness
	frame := func() {
		h.render(size, func(gtx layout.Context) layout.Dimensions {
			return a.layoutSmoothMiddleList(gtx, blocks, false)
		})
	}
	frame()

	// The last block grows on every frame, as a streamed reply does, so the
	// scroll never lands exactly on the end; reaching close to it must
	// re-attach auto-follow anyway.
	h.router.Queue(pointer.Event{Kind: pointer.Scroll, Source: pointer.Mouse, Position: f32.Pt(300, 200), Scroll: f32.Pt(0, 2000)})
	for range 40 {
		last += 10
		frame()
	}
	if !a.middlePinnedBottom {
		t.Fatalf("scrolling down to the end of growing content must re-attach auto-follow, pos=%+v", a.middleList.Position)
	}
}

func TestStickyHeaderCollapsesTheBlockFromAnywhereInIt(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	a.middlePinnedBottom = false
	short, tall := 40, 1000
	collapsed := false
	sticky := fixedBlock(&tall)
	sticky.sticky = func() (stickyHeader, bool) {
		if collapsed {
			return stickyHeader{}, false
		}
		return stickyHeader{
			bg:     uiPalette.Card,
			border: uiPalette.Border,
			row: func(gtx layout.Context) layout.Dimensions {
				return material.Body2(a.th, "Sticky header").Layout(gtx)
			},
			collapse: func() {
				collapsed = true
				tall = 40
			},
		}, true
	}
	blocks := []middleBlock{fixedBlock(&short), sticky}
	for range 13 {
		blocks = append(blocks, fixedBlock(&short))
	}
	size := image.Pt(600, 400)
	var h paneHarness
	frame := func() []string {
		h.render(size, func(gtx layout.Context) layout.Dimensions {
			return a.layoutSmoothMiddleList(gtx, blocks, false)
		})
		return renderedLabels(&h.router)
	}
	frame()

	// The block's own header is still in view: no sticky header.
	a.middleList.Position = layout.Position{First: 1, Offset: 3}
	if labels := frame(); containsLabel(labels, "Sticky header") || a.stickyCollapse != nil {
		t.Fatalf("no sticky header while the block's header is in view, labels=%q", labels)
	}

	a.middleList.Position = layout.Position{First: 1, Offset: 300}
	if labels := frame(); !containsLabel(labels, "Sticky header") || a.stickyCollapse == nil || a.stickyIndex != 1 {
		t.Fatalf("expected the scrolled-past block's header kept in view, labels=%q", labels)
	}

	a.stickyBtn.Click()
	frame()
	if !collapsed {
		t.Fatal("clicking the sticky header must collapse its block")
	}
	if pos := a.middleList.Position; pos.First != 1 || pos.Offset != 0 {
		t.Fatalf("expected the collapsed block's header brought into view, got %+v", pos)
	}
	if a.stickyCollapse != nil {
		t.Fatal("a collapsed block has no sticky header")
	}
}

func TestLeavingStickyHeaderClipsAboveTopEdge(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	a.middlePinnedBottom = false
	short, tall := 40, 1000
	collapsed := false
	topClicked := false
	var topBtn widget.Clickable
	sticky := fixedBlock(&tall)
	sticky.sticky = func() (stickyHeader, bool) {
		if collapsed {
			return stickyHeader{}, false
		}
		return stickyHeader{
			bg:     uiPalette.Card,
			border: uiPalette.Border,
			row: func(gtx layout.Context) layout.Dimensions {
				return material.Body2(a.th, "Sticky header").Layout(gtx)
			},
			collapse: func() {
				collapsed = true
				tall = 40
			},
		}, true
	}
	blocks := []middleBlock{fixedBlock(&short), sticky}
	for range 13 {
		blocks = append(blocks, fixedBlock(&short))
	}
	const topH = 80
	size := image.Pt(600, topH+400)
	var h paneHarness
	frame := func() {
		h.render(size, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if topBtn.Clicked(gtx) {
						topClicked = true
					}
					return topBtn.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return layout.Dimensions{Size: image.Pt(gtx.Constraints.Max.X, topH)}
					})
				}),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return a.layoutSmoothMiddleList(gtx, blocks, false)
				}),
			)
		})
	}

	// Prime measured heights, then position block 1 so only 10 px of its card
	// remain visible (the sticky header slides up past y = 0).
	a.middleList.Position = layout.Position{First: 1, Offset: 0}
	frame()
	_, botPad := middleItemPads(1, len(blocks))
	a.middleList.Position = layout.Position{First: 1, Offset: a.middleHeights[1] - int(botPad) - 10}
	frame()
	if a.stickyCollapse == nil || a.stickyIndex != 1 {
		t.Fatal("expected leaving sticky header active for block 1")
	}

	// Clicking above the Middle list top edge must hit the header above it,
	// not the clipped-off upper portion of the leaving sticky header.
	h.router.Queue(pointer.Event{Kind: pointer.Press, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(300, topH-10)})
	frame()
	h.router.Queue(pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: f32.Pt(300, topH-10)})
	frame()
	frame()
	if collapsed || !topClicked {
		t.Fatalf("click above Middle list top edge: collapsed=%v topClicked=%v, want false/true", collapsed, topClicked)
	}

	// Clicking inside the visible 10 px sliver still collapses the block.
	h.router.Queue(pointer.Event{Kind: pointer.Press, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(300, topH+5)})
	frame()
	h.router.Queue(pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: f32.Pt(300, topH+5)})
	frame()
	frame()
	if !collapsed {
		t.Fatal("expected click inside the visible portion of the leaving sticky header to collapse the block")
	}
}

func TestMiddleScrollbarDragDoesNotFightAutoFollow(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	a.middlePinnedBottom = false
	short, last := 40, 40
	var blocks []middleBlock
	for range 19 {
		blocks = append(blocks, fixedBlock(&short))
	}
	blocks = append(blocks, fixedBlock(&last))
	size := image.Pt(600, 400)
	var h paneHarness
	frame := func() {
		h.render(size, func(gtx layout.Context) layout.Dimensions {
			return a.layoutSmoothMiddleList(gtx, blocks, false)
		})
	}
	frame()
	frame()

	// Dragging to the bottom without releasing must not re-pin or auto-follow
	// while the user still holds the thumb and content keeps growing.
	barX := float32(size.X - 5)
	y0 := float32(barThumbTop(a.middleBarGeometry(pixelGtx, len(blocks), size.Y)) + 5)
	h.router.Queue(pointer.Event{Kind: pointer.Press, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(barX, y0)})
	frame()
	h.router.Queue(pointer.Event{Kind: pointer.Move, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(barX, float32(size.Y+200))})
	frame()
	if !a.middleBar.dragging || a.middlePinnedBottom || a.middleList.Position.BeforeEnd {
		t.Fatalf("expected active drag at bottom without re-pinning, dragging=%v pinned=%v pos=%+v", a.middleBar.dragging, a.middlePinnedBottom, a.middleList.Position)
	}
	last += 400
	for range 5 {
		frame()
	}
	if !a.middleBar.dragging || a.middlePinnedBottom || !a.middleList.Position.BeforeEnd {
		t.Fatalf("growing content during an active drag must not re-pin or auto-follow, dragging=%v pinned=%v pos=%+v", a.middleBar.dragging, a.middlePinnedBottom, a.middleList.Position)
	}
	h.router.Queue(pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: f32.Pt(barX, float32(size.Y+200))})
	frame()
	if a.middleBar.dragging {
		t.Fatal("expected drag to end on release")
	}

	// Even when already pinned at the bottom, grabbing and holding the thumb
	// pauses auto-follow until released.
	a.middlePinnedBottom = true
	for range 60 {
		frame()
	}
	if a.middleList.Position.BeforeEnd {
		t.Fatalf("expected auto-follow to reach bottom before drag, pos=%+v", a.middleList.Position)
	}
	yBot := float32(barThumbTop(a.middleBarGeometry(pixelGtx, len(blocks), size.Y)) + 5)
	h.router.Queue(pointer.Event{Kind: pointer.Press, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(barX, yBot)})
	frame()
	frame()
	if !a.middleBar.dragging {
		t.Fatal("expected scrollbar drag active after pressing bottom thumb")
	}
	heldPos := a.middleList.Position
	last += 400
	for range 5 {
		frame()
	}
	if !a.middleList.Position.BeforeEnd || a.middleList.Position.First != heldPos.First || a.middleList.Position.Offset != heldPos.Offset {
		t.Fatalf("auto-follow moved viewport while holding scrollbar thumb: held=%+v got=%+v", heldPos, a.middleList.Position)
	}
	h.router.Queue(pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: f32.Pt(barX, yBot)})
	frame()
}

func TestReasoningTraceIsLiveWhileStreamingThenCollapses(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	var lines []string
	for i := range 60 {
		lines = append(lines, fmt.Sprintf("Step %d of the plan.", i+1))
	}
	nk := narrationKey{turn: 1, step: "s1", order: 1}
	entry := hitl.NarrationEntry{Kind: "reasoning", Text: strings.Join(lines, "\n\n"), Order: 1, Streaming: true}

	var h frameHarness
	render := func() (layout.Dimensions, []string) {
		var dims layout.Dimensions
		h.render(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min = image.Point{}
			dims = a.layoutNarrationBlock(gtx, nk, entry)
			return dims
		}, nil)
		return dims, h.labels()
	}

	dims, labels := render()
	if !containsLabel(labels, "Thinking…") {
		t.Fatalf("a streaming trace shows live, labels=%q", labels)
	}
	if maxH := 8 + 30 + 6 + int(liveReasoningMaxHeight) + 8; dims.Size.Y > maxH || dims.Size.Y < int(liveReasoningMaxHeight) {
		t.Fatalf("a long live trace fills its fixed-height box: height %d, want between %d and %d", dims.Size.Y, int(liveReasoningMaxHeight), maxH)
	}

	entry.Streaming = false
	if _, labels := render(); !containsLabel(labels, "Reasoning trace (click to expand)") {
		t.Fatalf("a complete trace collapses, labels=%q", labels)
	}

	// The user's choice wins over the default: a live trace collapsed by a
	// click stays collapsed while it streams, and one opened stays open once
	// complete.
	entry.Streaming = true
	a.reasonToggleClick(nk).Click()
	if _, labels := render(); !containsLabel(labels, "Reasoning trace (click to expand)") {
		t.Fatalf("clicking a live trace collapses it, labels=%q", labels)
	}
	entry.Text += "\n\nOne more step."
	if _, labels := render(); !containsLabel(labels, "Reasoning trace (click to expand)") {
		t.Fatalf("a collapsed live trace stays collapsed as it grows, labels=%q", labels)
	}
	a.reasonToggleClick(nk).Click()
	if dims, labels := render(); !containsLabel(labels, "Reasoning trace") || dims.Size.Y <= 400 {
		t.Fatalf("clicking a collapsed trace opens it in full: height %d, labels=%q", dims.Size.Y, labels)
	}
	entry.Streaming = false
	if _, labels := render(); !containsLabel(labels, "Reasoning trace") {
		t.Fatalf("an opened trace stays open once complete, labels=%q", labels)
	}

	// A different trace that inherits the key shows by its own state.
	other := hitl.NarrationEntry{Kind: "reasoning", Text: "Unrelated thoughts", Order: 1, Streaming: true}
	if a.reasoningMode(nk, other) != reasonLive {
		t.Fatal("a different streaming trace under the same key shows live")
	}
}

func TestReasoningTail(t *testing.T) {
	if s := "short trace"; reasoningTail(s) != s {
		t.Fatal("a short trace renders whole")
	}
	para := strings.Repeat("word ", 40) + "\n\n"
	long := strings.Repeat(para, 200)
	tail := reasoningTail(long)
	if len(tail) > liveReasoningTailBytes || len(tail) == 0 || !strings.HasSuffix(long, tail) || !strings.HasPrefix(tail, "word") {
		t.Fatalf("expected whole paragraphs from the end, got %d bytes starting %q", len(tail), tail[:min(len(tail), 10)])
	}
	fenced := "```\n" + long
	if reasoningTail(fenced) != fenced {
		t.Fatal("a cut inside a fenced code block must not happen")
	}
}

func TestUserRequestShowsOnTheTurnsFirstStep(t *testing.T) {
	b := hitl.NewBoard()
	b.StartTurn(1, "Build the thing")
	if req, ok := stepUserRequest(b, b.Step(1, "step-1")); !ok || req != "Build the thing" {
		t.Fatalf("the first step shows the request, got %q %v", req, ok)
	}
	if _, ok := stepUserRequest(b, b.Step(1, hitl.FinishedStepID)); ok {
		t.Fatal("the Finished step does not show the request")
	}
	if _, err := b.ApplyUpdate(hitl.BoardUpdate{
		Tasks: []hitl.TaskItem{
			{ID: "plan", Title: "Plan", Status: hitl.TaskDone},
			{ID: "build", Title: "Build", Status: hitl.TaskActive},
		},
		ActiveStepID: "build",
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := stepUserRequest(b, b.Step(1, "plan")); !ok {
		t.Fatal("the request moves with the turn's first task")
	}
	if _, ok := stepUserRequest(b, b.Step(1, "build")); ok {
		t.Fatal("later steps do not repeat the request")
	}

	env := newTestEnv(t, noopClient{})
	a := env.app
	a.mu.Lock()
	a.board = b
	a.mu.Unlock()
	var h frameHarness
	h.frame(a)
	if containsLabel(h.labels(), "YOUR REQUEST") {
		t.Fatal("the live later step does not show the request")
	}
	a.stepClick("1:plan").Click()
	h.frame(a)
	h.frame(a)
	if !containsLabel(h.labels(), "YOUR REQUEST") {
		t.Fatalf("the first step shows the request, labels=%q", h.labels())
	}
}

func TestLongUserRequestExpands(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	var lines []string
	for i := range 30 {
		lines = append(lines, fmt.Sprintf("requirement %d", i+1))
	}
	req := strings.Join(lines, "\n")
	var h frameHarness
	render := func(turnID int, text string) []string {
		h.render(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min = image.Point{}
			return a.layoutUserRequest(gtx, turnID, text)
		}, nil)
		return h.labels()
	}

	if labels := render(1, req); !containsLabel(labels, "Show full request") {
		t.Fatalf("a long request offers to show all of it, labels=%q", labels)
	}
	if got := a.selectable("req:1").Text(); got != req {
		t.Fatalf("the request is shown as typed, got %q", got)
	}
	a.requestViews[1].toggle.Click()
	render(1, req)
	if labels := render(1, req); !containsLabel(labels, "Show less") {
		t.Fatalf("an expanded request offers to show less, labels=%q", labels)
	}

	if labels := render(2, "Fix the bug"); containsLabel(labels, "Show full request") || containsLabel(labels, "Show less") {
		t.Fatalf("a short request has nothing to expand, labels=%q", labels)
	}
}
