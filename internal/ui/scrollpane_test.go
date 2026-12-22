package ui

import (
	"fmt"
	"image"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"gioui.org/f32"
	"gioui.org/io/input"
	"gioui.org/io/pointer"
	"gioui.org/layout"

	"github.com/esu-rs/ace/internal/hitl"
)

// sidePaneBoard returns a board whose task map and carried thoughts are both
// taller than the window.
func sidePaneBoard(t *testing.T) *hitl.Board {
	t.Helper()
	b := hitl.NewBoard()
	for turn := 1; turn <= 5; turn++ {
		b.StartTurn(turn, fmt.Sprintf("Request %d", turn))
		var tasks []hitl.TaskItem
		for i := range 12 {
			st := hitl.TaskPending
			if i == 0 {
				st = hitl.TaskActive
			}
			tasks = append(tasks, hitl.TaskItem{ID: fmt.Sprintf("s%d", i), Title: fmt.Sprintf("Step %d", i), Status: st})
		}
		if _, err := b.ApplyUpdate(hitl.BoardUpdate{Tasks: tasks, ActiveStepID: "s0"}); err != nil {
			t.Fatal(err)
		}
	}
	addThoughts(t, b, 0, 20)
	return b
}

func addThoughts(t *testing.T, b *hitl.Board, from, to int) {
	t.Helper()
	var ths []hitl.CarriedThought
	for i := from; i < to; i++ {
		ths = append(ths, hitl.CarriedThought{ID: fmt.Sprintf("t%d", i), Kind: hitl.ThoughtLead, Status: hitl.ThoughtOpen, Text: "Thought\n\n- one\n- two"})
	}
	if _, err := b.ApplyUpdate(hitl.BoardUpdate{UpsertThoughts: ths}); err != nil {
		t.Fatal(err)
	}
}

func TestSidePanesScrollAndFollowLikeTheMiddlePane(t *testing.T) {
	for _, side := range []struct {
		name string
		x    float32
		pane func(*App) *scrollPane
		grow func(*testing.T, *hitl.Board)
	}{
		{"task map", 150, func(a *App) *scrollPane { return &a.left }, func(t *testing.T, b *hitl.Board) { b.StartTurn(6, "Another request") }},
		{"carried thoughts", 1230, func(a *App) *scrollPane { return &a.right }, func(t *testing.T, b *hitl.Board) { addThoughts(t, b, 20, 24) }},
	} {
		t.Run(side.name, func(t *testing.T) {
			a := newTestEnv(t, noopClient{}).app
			b := sidePaneBoard(t)
			a.board = b
			var h paneHarness
			frames := func(n int) {
				for range n {
					h.render(image.Pt(1380, 860), a.layoutRoot)
				}
			}
			p := side.pane(a)
			// top is how far the pane is scrolled down, in pixels.
			top := func() int {
				y := p.list.Position.Offset
				for i := range p.list.Position.First {
					y += p.heights[i]
				}
				return y
			}
			frames(90)
			if !p.attached || p.list.Position.BeforeEnd || top() == 0 {
				t.Fatalf("a pane starts out following its end, got attached=%v pos=%+v", p.attached, p.list.Position)
			}

			// New content is followed smoothly.
			before := top()
			side.grow(t, b)
			frames(2)
			if !p.list.Position.BeforeEnd {
				t.Fatal("the pane jumped to the new end instead of gliding there")
			}
			frames(90)
			if p.list.Position.BeforeEnd || top() <= before {
				t.Fatalf("the pane did not follow new content: %d to %d px, pos=%+v", before, top(), p.list.Position)
			}

			// The wheel scrolls smoothly over rows that take clicks, and
			// covers its whole distance.
			end := top()
			h.router.Queue(pointer.Event{Kind: pointer.Scroll, Source: pointer.Mouse, Position: f32.Pt(side.x, 400), Scroll: f32.Pt(0, -300)})
			frames(1)
			if d := end - top(); d <= 0 || d >= 300 {
				t.Fatalf("expected the first frame to cover part of the 300 px, got %d", d)
			}
			frames(60)
			if d := end - top(); d != 300 || p.attached {
				t.Fatalf("the wheel moved the pane up %d px, want 300; attached=%v", d, p.attached)
			}

			// Detached, the pane stays put as content arrives, until its
			// button is clicked.
			held := top()
			if side.name == "carried thoughts" {
				addThoughts(t, b, 24, 26)
			}
			frames(20)
			if top() != held {
				t.Fatalf("a detached pane moved from %d to %d px", held, top())
			}
			// The button is in the pane's bottom right corner.
			at := f32.Pt(0, 0)
			for _, n := range h.router.AppendSemantics(nil) {
				r := n.Desc.Bounds
				if n.Desc.Gestures&input.ClickGesture != 0 && r.Dx() == 30 && r.Dy() == 30 && absF32(float32(r.Min.X)-side.x) < 160 {
					at = f32.Pt(float32(r.Min.X+15), float32(r.Min.Y+15))
				}
			}
			if at == (f32.Point{}) {
				t.Fatal("a pane scrolled away from its end shows a button")
			}
			h.router.Queue(pointer.Event{Kind: pointer.Press, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: at})
			frames(1)
			h.router.Queue(pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: at})
			frames(90)
			if !p.attached || p.list.Position.BeforeEnd {
				t.Fatalf("the button must return to the end, got attached=%v pos=%+v", p.attached, p.list.Position)
			}
		})
	}
}

func absF32(v float32) float32 { return max(v, -v) }

// Whatever the scroll position does from one frame to the next, every item
// must be told to draw at least the part of it that ends up in view.
func TestScrollPaneItemsDrawEverythingInView(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	heights := make([]int, 40)
	for i := range heights {
		heights[i] = 20 + rng.IntN(60)
		if i%6 == 0 {
			heights[i] = 1500 + rng.IntN(6000)
		}
	}
	size := image.Pt(400, 500)
	p := newScrollPane()
	views := make(map[int]itemView)
	var h paneHarness
	frame := func() {
		clear(views)
		h.render(size, func(gtx layout.Context) layout.Dimensions {
			return p.layout(gtx, len(heights), paneOptions{button: 30}, func(gtx layout.Context, idx int, view *itemView) layout.Dimensions {
				lo, hi := view.span(heights[idx])
				views[idx] = itemView{top: lo, bottom: hi}
				return layout.Dimensions{Size: image.Pt(gtx.Constraints.Max.X, heights[idx])}
			})
		})
	}
	check := func(what string) {
		t.Helper()
		pos := p.list.Position
		y := -pos.Offset
		for i := pos.First; i < len(heights) && y < size.Y; i++ {
			lo, hi := max(0, -y), min(heights[i], size.Y-y)
			if v, ok := views[i]; hi > lo && (!ok || v.top > lo || v.bottom < hi) {
				t.Fatalf("%s: item %d shows %d..%d but drew %d..%d (laid out %v), pos=%+v", what, i, lo, hi, v.top, v.bottom, ok, pos)
			}
			y += heights[i]
		}
	}
	for step := range 600 {
		what := ""
		switch rng.IntN(6) {
		case 0:
			p.attached = false
			first := rng.IntN(len(heights))
			p.list.Position = layout.Position{First: first, Offset: rng.IntN(heights[first]), BeforeEnd: true}
			what = "jump"
		case 1:
			d := rng.IntN(6000) - 3000
			h.router.Queue(pointer.Event{Kind: pointer.Scroll, Source: pointer.Mouse, Position: f32.Pt(100, 200), Scroll: f32.Pt(0, float32(d))})
			what = fmt.Sprintf("wheel %d", d)
		case 2:
			heights[rng.IntN(len(heights))] += rng.IntN(900)
			what = "grow"
		case 3:
			i := rng.IntN(len(heights))
			heights[i] = max(20, heights[i]/3)
			what = "shrink"
		case 4:
			p.attach()
			what = "attach"
		default:
			what = "idle"
		}
		frame()
		check(fmt.Sprintf("step %d, %s", step, what))
	}
}

func TestItemViewSpan(t *testing.T) {
	var none *itemView
	if lo, hi := none.span(70); lo != 0 || hi != 70 {
		t.Fatalf("without a view everything is drawn, got %d..%d", lo, hi)
	}
	// A widget as tall as its item draws exactly the part in view.
	v := &itemView{windowed: true, top: 1000, bottom: 1500, height: 9000}
	if lo, hi := v.span(9000); lo != 1000 || hi != 1500 || !v.used {
		t.Fatalf("got %d..%d", lo, hi)
	}
	// One that is 200 px shorter could sit anywhere in those 200 px.
	if lo, hi := v.span(8800); lo != 800 || hi != 1500 {
		t.Fatalf("got %d..%d", lo, hi)
	}
	// The child 3000 px down a widget filling the item is out of view.
	c := v.child(3000, 9000, 400)
	if lo, hi := c.span(400); hi > lo {
		t.Fatalf("a child out of view drew %d..%d", lo, hi)
	}
}

func TestStepChangeKeepsTheLiveThoughtsInPlace(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	b := sidePaneBoard(t)
	a.board = b
	var h paneHarness
	frames := func(n int) {
		for range n {
			h.render(image.Pt(1380, 860), a.layoutRoot)
		}
	}
	frames(90)
	h.router.Queue(pointer.Event{Kind: pointer.Scroll, Source: pointer.Mouse, Position: f32.Pt(1230, 400), Scroll: f32.Pt(0, -300)})
	frames(60)
	held := a.right.list.Position
	if _, err := b.ApplyUpdate(hitl.BoardUpdate{ActiveStepID: "s1"}); err != nil {
		t.Fatal(err)
	}
	frames(3)
	if a.selectedStepID != "s1" || a.right.list.Position != held || a.right.attached {
		t.Fatalf("moving to the next live step moved the thoughts from %+v to %+v", held, a.right.list.Position)
	}
}

func TestLongOutputDrawsOnlyWhatIsInView(t *testing.T) {
	// cost is the size of the drawing of a frame that shows n lines of output.
	cost := func(n int) int {
		a := newTestEnv(t, noopClient{}).app
		b := hitl.NewBoard()
		b.StartTurn(1, "req")
		st := b.ActiveStep()
		st.AppendTool(hitl.ToolCard{CallID: "c", CallSeq: 9, ToolName: "shell", Status: "done", Output: strings.Repeat("a line of output\n", n)})
		st.AppendNarration(hitl.NarrationEntry{Kind: "narration", Text: "```\n" + strings.Repeat("a line of code\n", n) + "```"})
		a.board = b
		a.toolExpanded[toolCardKey{callSeq: 9}] = true
		var h paneHarness
		most := 0
		a.middle.attached = false
		for i, offset := range []int{0, 0, 600, 1200} {
			a.middle.list.Position = layout.Position{First: 1 + i%2, Offset: offset, BeforeEnd: true}
			h.render(image.Pt(1380, 860), a.layoutRoot)
			h.render(image.Pt(1380, 860), a.layoutRoot)
			most = max(most, reflect.ValueOf(&h.ops).Elem().FieldByName("Internal").FieldByName("data").Len())
		}
		return most
	}
	short, long := cost(200), cost(6000)
	if long > short*3/2 {
		t.Fatalf("6000 lines take %d bytes of drawing, 200 lines %d", long, short)
	}
}
