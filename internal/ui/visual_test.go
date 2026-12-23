package ui

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"slices"
	"testing"

	"gioui.org/f32"
	"gioui.org/io/event"
	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/ui/fonts"
)

func newVisualTestApp() *App {
	return &App{
		th:            newAceTheme(),
		mdCache:       map[string]*cachedMarkdown{},
		copyClicks:    map[string]*widget.Clickable{},
		sources:       map[string]*sourceText{},
		panelRuntimes: map[string]*panelRuntime{},
	}
}

// graphHarness lays out a graph viewport inside a parent scroll handler that
// stands in for the scrollable page (a layout.List), driving both through a
// real input.Router.
type graphHarness struct {
	a            *App
	rt           *panelRuntime
	cam          *graphCamera
	spec         *hitl.GraphSpec
	env          map[string]any
	ops          op.Ops
	r            input.Router
	parentTag    *int
	parentScroll float32
}

func newGraphHarness() *graphHarness {
	spec := &hitl.GraphSpec{
		SelectBind: "sel",
		Nodes:      []hitl.GraphNode{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}, {ID: "c", Label: "C"}},
		Edges:      []hitl.GraphEdge{{From: "a", To: "b"}, {From: "b", To: "c"}},
	}
	rt := newPanelRuntime(map[string]any{"sel": ""}, nil)
	return &graphHarness{
		a:         newVisualTestApp(),
		rt:        rt,
		cam:       rt.graphCam("g"),
		spec:      spec,
		env:       map[string]any{"sel": ""},
		parentTag: new(int),
	}
}

func (h *graphHarness) frame() {
	h.ops.Reset()
	gtx := layout.Context{
		Ops:         &h.ops,
		Source:      h.r.Source(),
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Constraints{Max: image.Pt(600, 400)},
	}
	for {
		ev, ok := gtx.Event(pointer.Filter{Target: h.parentTag, Kinds: pointer.Scroll, ScrollY: pointer.ScrollRange{Min: -1e6, Max: 1e6}})
		if !ok {
			break
		}
		if pe, ok := ev.(pointer.Event); ok {
			h.parentScroll += pe.Scroll.Y
		}
	}
	area := clip.Rect{Max: image.Pt(600, 400)}.Push(gtx.Ops)
	event.Op(gtx.Ops, h.parentTag)
	h.a.layoutGraphViewport(gtx, h.rt, h.env, h.cam, h.spec)
	area.Pop()
	h.r.Frame(&h.ops)
}

func (h *graphHarness) pointer(kind pointer.Kind, p f32.Point, buttons pointer.Buttons, mods key.Modifiers) {
	h.r.Queue(pointer.Event{Kind: kind, Position: p, Buttons: buttons, Modifiers: mods, Source: pointer.Mouse})
	h.frame()
}

func (h *graphHarness) wheel(p f32.Point, dy float32, mods key.Modifiers) {
	h.r.Queue(pointer.Event{Kind: pointer.Scroll, Position: p, Scroll: f32.Pt(0, dy), Modifiers: mods, Source: pointer.Mouse})
	h.frame()
}

func (h *graphHarness) hover(p f32.Point) {
	h.frame()
	h.pointer(pointer.Move, p, 0, 0)
	h.frame()
}

func (h *graphHarness) nodeCenter(id string) f32.Point {
	for _, ln := range hitl.ComputeGraphLayout(h.spec).Nodes {
		if ln.Node.ID == id {
			return f32.Pt(h.cam.panX+(ln.X+ln.W/2)*h.cam.zoom, h.cam.panY+(ln.Y+ln.H/2)*h.cam.zoom)
		}
	}
	panic("no node " + id)
}

func TestGraphPlainWheelScrollsPage(t *testing.T) {
	h := newGraphHarness()
	over := f32.Pt(300, 140)
	h.hover(over)
	h.wheel(over, 120, 0)
	h.wheel(over, -40, 0)
	if h.parentScroll != 80 {
		t.Fatalf("page received %v of plain wheel scrolling over the graph, want 80", h.parentScroll)
	}
	if h.cam.zoom != 1 {
		t.Fatalf("plain wheel must not zoom the graph, zoom = %v", h.cam.zoom)
	}
}

func TestGraphCtrlWheelZooms(t *testing.T) {
	h := newGraphHarness()
	over := f32.Pt(300, 140)
	h.hover(over)
	h.r.Queue(key.Event{Name: key.NameCtrl, State: key.Press, Modifiers: key.ModCtrl})
	h.frame()
	h.frame()

	before := h.cam.zoom
	h.wheel(over, -120, key.ModCtrl)
	if h.parentScroll != 0 {
		t.Fatalf("page scrolled by %v during Ctrl+wheel over the graph", h.parentScroll)
	}
	if want := before * graphZoomFactor(-120); math.Abs(float64(h.cam.zoom-want)) > 1e-5 || h.cam.zoom <= before {
		t.Fatalf("Ctrl+wheel up zoom = %v, want %v", h.cam.zoom, want)
	}

	// Releasing Ctrl hands the wheel back to the page.
	h.r.Queue(key.Event{Name: key.NameCtrl, State: key.Release})
	h.frame()
	h.frame()
	zoom := h.cam.zoom
	h.wheel(over, 120, 0)
	if h.parentScroll != 120 || h.cam.zoom != zoom {
		t.Fatalf("after releasing Ctrl: page scroll %v (want 120), zoom %v (want %v)", h.parentScroll, h.cam.zoom, zoom)
	}
}

func TestGraphCtrlFromPointerModifiers(t *testing.T) {
	h := newGraphHarness()
	over := f32.Pt(300, 140)
	h.frame()
	// Entering with Ctrl already held arms zooming from the pointer modifiers.
	h.pointer(pointer.Move, over, 0, key.ModCtrl)
	h.frame()
	h.wheel(over, -120, key.ModCtrl)
	if h.parentScroll != 0 || h.cam.zoom <= 1 {
		t.Fatalf("Ctrl held on entry: page scroll %v, zoom %v", h.parentScroll, h.cam.zoom)
	}
}

func TestGraphZoomScalesWithDelta(t *testing.T) {
	small, notch := graphZoomFactor(-12), graphZoomFactor(-120)
	if small <= 1 || notch <= small {
		t.Fatalf("zoom factors: 12 units %v, 120 units %v", small, notch)
	}
	if got := math.Log(float64(notch)) / math.Log(float64(small)); math.Abs(got-10) > 1e-3 {
		t.Fatalf("zoom should be proportional to the scroll delta, log ratio %v", got)
	}
	if math.Abs(float64(notch)-1.12) > 0.005 {
		t.Fatalf("one wheel notch zooms by %v, want about 1.12", notch)
	}
	if graphZoomFactor(120) >= 1 {
		t.Fatal("scrolling down must zoom out")
	}
	if graphZoomFactor(-1e6) != graphZoomFactor(-graphMaxScrollPerEvent) {
		t.Fatal("a single huge scroll event must be capped")
	}

	cam := &graphCamera{zoom: 1, panX: 10, panY: -20}
	anchor := f32.Pt(200, 100)
	gx, gy := (anchor.X-cam.panX)/cam.zoom, (anchor.Y-cam.panY)/cam.zoom
	if !cam.zoomAround(1.5, anchor) {
		t.Fatal("zoomAround reported no change")
	}
	if ax, ay := cam.panX+gx*cam.zoom, cam.panY+gy*cam.zoom; math.Abs(float64(ax-anchor.X)) > 1e-3 || math.Abs(float64(ay-anchor.Y)) > 1e-3 {
		t.Fatalf("anchor moved to (%v, %v)", ax, ay)
	}
	for range 20 {
		cam.zoomAround(2, anchor)
	}
	if cam.zoom != graphMaxZoom || cam.zoomAround(2, anchor) {
		t.Fatalf("zoom should clamp at %v, got %v", graphMaxZoom, cam.zoom)
	}
}

func TestGraphZoomButtons(t *testing.T) {
	a := newVisualTestApp()
	h := newGraphHarness()
	var ops op.Ops
	var r input.Router
	frame := func() {
		ops.Reset()
		gtx := layout.Context{Ops: &ops, Source: r.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Constraints{Max: image.Pt(700, 600)}}
		a.layoutGraphNode(gtx, h.rt, h.env, "g", h.spec)
		r.Frame(&ops)
	}
	frame()
	center := h.cam.viewCenter
	h.cam.zoomInClick.Click()
	frame()
	if math.Abs(float64(h.cam.zoom-graphButtonZoom)) > 1e-6 {
		t.Fatalf("+ button zoom = %v, want %v", h.cam.zoom, graphButtonZoom)
	}
	if h.cam.panX != center.X*(1-graphButtonZoom) || h.cam.panY != center.Y*(1-graphButtonZoom) {
		t.Fatalf("+ button should zoom around the viewport center, pan = (%v, %v)", h.cam.panX, h.cam.panY)
	}
	h.cam.zoomOutClick.Click()
	frame()
	h.cam.zoomOutClick.Click()
	frame()
	if want := float32(1 / graphButtonZoom); math.Abs(float64(h.cam.zoom-want)) > 1e-5 {
		t.Fatalf("after + then − twice, zoom = %v, want %v", h.cam.zoom, want)
	}
	h.cam.resetClick.Click()
	frame()
	if h.cam.zoom != 1 || h.cam.panX != 0 || h.cam.panY != 0 {
		t.Fatalf("reset view left zoom %v pan (%v, %v)", h.cam.zoom, h.cam.panX, h.cam.panY)
	}
}

// A graph opens with all of it in view, unless its text would get too small, and
// stays where the user moved it.
func TestGraphOpensFitted(t *testing.T) {
	chain := func(direction string, n int) *hitl.GraphSpec {
		spec := &hitl.GraphSpec{Direction: direction}
		for i := range n {
			id := fmt.Sprintf("n%d", i)
			spec.Nodes = append(spec.Nodes, hitl.GraphNode{ID: id, Label: id})
			if i > 0 {
				spec.Edges = append(spec.Edges, hitl.GraphEdge{From: fmt.Sprintf("n%d", i-1), To: id})
			}
		}
		return spec
	}
	a := newVisualTestApp()
	for _, scale := range []float32{1, 1.5, 2} {
		for _, tc := range []struct {
			direction string
			nodes     int
			zoom      float32 // 0 for anything between graphMinFit and 1
			cutOff    bool
		}{
			{"LR", 1, 1, false}, {"LR", 2, 1, false}, {"LR", 3, 0, false}, {"LR", 4, 0, false}, {"LR", 8, graphMinFit, true},
			{"TB", 1, 1, false}, {"TB", 2, 1, false}, {"TB", 3, 1, false}, {"TB", 4, 0, false}, {"TB", 5, 0, false}, {"TB", 9, graphMinFit, true},
		} {
			rt := newPanelRuntime(map[string]any{}, nil)
			spec := chain(tc.direction, tc.nodes)
			var ops op.Ops
			var r input.Router
			view := layout.Context{Ops: &ops, Source: r.Source(), Metric: unit.Metric{PxPerDp: scale, PxPerSp: scale}, Constraints: layout.Constraints{Max: image.Pt(int(674*scale), 5000)}}
			a.layoutGraphNode(view, rt, nil, "g", spec)
			r.Frame(&ops)
			cam := rt.graphCam("g")
			name := fmt.Sprintf("%s with %d nodes at scale %v", tc.direction, tc.nodes, scale)
			if tc.zoom != 0 && cam.zoom != tc.zoom || cam.zoom < graphMinFit || cam.zoom > 1 {
				t.Errorf("%s opens at zoom %v, want %v", name, cam.zoom, tc.zoom)
			}
			size, dpr := cam.fit(view, spec)
			if h := float32(size.Y) / dpr; h > graphMaxHeight {
				t.Errorf("%s has a view %v dp high", name, h)
			}
			cutOff := false
			for _, ln := range cam.cachedLayout.Nodes {
				cutOff = cutOff || (ln.X+ln.W)*cam.zoom*dpr > float32(size.X) || (ln.Y+ln.H)*cam.zoom*dpr > float32(size.Y)
			}
			if cutOff != tc.cutOff {
				t.Errorf("%s: cut off = %v, want %v (zoom %v, view %v)", name, cutOff, tc.cutOff, cam.zoom, size)
			}
			// The header says so from the first frame on.
			if want := fmt.Sprintf("%d%%", int(math.Round(float64(cam.zoom)*100))); !containsLabel(renderedLabels(&r), want) {
				t.Errorf("%s: the header lacks %q, labels %q", name, want, renderedLabels(&r))
			}
		}
	}

	h := newGraphHarness()
	h.spec = chain("LR", 4)
	h.frame()
	fitted := h.cam.zoom
	at := f32.Pt(300, 200)
	h.hover(at)
	h.pointer(pointer.Press, at, pointer.ButtonPrimary, 0)
	h.pointer(pointer.Move, at.Add(f32.Pt(30, 0)), pointer.ButtonPrimary, 0)
	h.pointer(pointer.Release, at.Add(f32.Pt(30, 0)), 0, 0)
	h.frame()
	if h.cam.panX != 30 || h.cam.zoom != fitted {
		t.Fatalf("after a drag by 30, pan %v and zoom %v, want 30 and %v", h.cam.panX, h.cam.zoom, fitted)
	}
	h.cam.reset()
	h.frame()
	if h.cam.panX != 0 || h.cam.zoom != fitted {
		t.Fatalf("resetting the view should fit it again, got pan %v and zoom %v, want 0 and %v", h.cam.panX, h.cam.zoom, fitted)
	}
}

func TestGraphDragPansAndClickSelects(t *testing.T) {
	h := newGraphHarness()
	start := h.nodeCenter("a")
	h.hover(start)

	// A slow drag in steps smaller than the click slop still pans once the
	// total distance exceeds it, and does not select the node it started on.
	h.pointer(pointer.Press, start, pointer.ButtonPrimary, 0)
	for dx := float32(2); dx <= 12; dx += 2 {
		h.pointer(pointer.Move, start.Add(f32.Pt(dx, 0)), pointer.ButtonPrimary, 0)
	}
	h.pointer(pointer.Release, start.Add(f32.Pt(12, 0)), 0, 0)
	if h.cam.panX != 12 || h.cam.panY != 0 {
		t.Fatalf("slow drag pan = (%v, %v), want (12, 0)", h.cam.panX, h.cam.panY)
	}
	if sel := h.rt.state["sel"]; sel != "" {
		t.Fatalf("a drag must not select a node, selected %v", sel)
	}

	// A click with a little jitter (within the slop) selects without panning.
	target := h.nodeCenter("b")
	h.pointer(pointer.Move, target, 0, 0)
	h.pointer(pointer.Press, target, pointer.ButtonPrimary, 0)
	h.pointer(pointer.Move, target.Add(f32.Pt(2, 1)), pointer.ButtonPrimary, 0)
	h.pointer(pointer.Release, target.Add(f32.Pt(2, 1)), 0, 0)
	if sel := h.rt.state["sel"]; sel != "b" {
		t.Fatalf("click on node b selected %v", sel)
	}
	if h.cam.panX != 12 || h.cam.panY != 0 {
		t.Fatalf("a click must not pan, pan = (%v, %v)", h.cam.panX, h.cam.panY)
	}
}

func TestGraphInsideListScrollsList(t *testing.T) {
	h := newGraphHarness()
	list := layout.List{Axis: layout.Vertical}
	var ops op.Ops
	var r input.Router
	frame := func() {
		ops.Reset()
		gtx := layout.Context{Ops: &ops, Source: r.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(600, 400))}
		list.Layout(gtx, 3, func(gtx layout.Context, i int) layout.Dimensions {
			if i == 1 {
				return h.a.layoutGraphViewport(gtx, h.rt, h.env, h.cam, h.spec)
			}
			return layout.Dimensions{Size: image.Pt(600, 300)}
		})
		r.Frame(&ops)
	}
	over := f32.Pt(300, 350)
	frame()
	r.Queue(pointer.Event{Kind: pointer.Move, Position: over, Source: pointer.Mouse})
	frame()
	frame()
	r.Queue(pointer.Event{Kind: pointer.Scroll, Position: over, Scroll: f32.Pt(0, 120), Source: pointer.Mouse})
	frame()
	if list.Position.First == 0 && list.Position.Offset == 0 {
		t.Fatalf("plain wheel over an embedded graph did not scroll the list: %+v", list.Position)
	}
	if h.cam.zoom != 1 {
		t.Fatalf("plain wheel zoomed the graph to %v", h.cam.zoom)
	}
}

// TestTextInputsSharingABindStayInSync types into each of two text_inputs
// bound to one key and checks that the edit reaches state, that the other
// input then shows it, and that the panel stops requesting frames.
func TestTextInputsSharingABindStayInSync(t *testing.T) {
	a := newVisualTestApp()
	var ops op.Ops
	var r input.Router
	frame := func(panel hitl.VisualPanel) (*panelRuntime, bool) {
		ops.Reset()
		gtx := layout.Context{Ops: &ops, Source: r.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Constraints{Max: image.Pt(600, 2000)}}
		a.layoutVisualPanel(gtx, "scope", panel, true)
		r.Frame(&ops)
		_, wake := r.WakeupTime()
		return a.panelRuntimes["scope"], wake
	}
	panel := hitl.VisualPanel{ID: "p", Title: "t", State: map[string]any{"name": "init"}, Root: hitl.UINode{Type: "vstack", Children: []hitl.UINode{
		{Type: "text_input", Bind: "name"},
		{Type: "text", Text: "Hello {{name}}"},
		{Type: "text_input", Bind: "name"},
	}}}
	var rt *panelRuntime
	for range 3 {
		rt, _ = frame(panel)
	}
	if len(rt.editorOrder) != 2 {
		t.Fatalf("editor order = %v", rt.editorOrder)
	}
	for i, typed := range []string{"from first", "from second"} {
		rt.editors[rt.editorOrder[i]].SetText(typed)
		rt, _ = frame(panel)
		if got := rt.state["name"]; got != typed {
			t.Fatalf("input %d: state = %v, want %q", i, got, typed)
		}
		rt, _ = frame(panel)
		for _, k := range rt.editorOrder {
			if got := rt.editors[k].Text(); got != typed {
				t.Fatalf("input %d: editor %s shows %q, want %q", i, k, got, typed)
			}
		}
		if _, wake := frame(panel); wake {
			t.Fatalf("input %d: the panel keeps requesting frames after the inputs agree", i)
		}
	}
}

func TestTextInputEditorsFollowTree(t *testing.T) {
	a := newVisualTestApp()
	var ops op.Ops
	var r input.Router
	layoutPanel := func(panel hitl.VisualPanel) *panelRuntime {
		ops.Reset()
		gtx := layout.Context{Ops: &ops, Source: r.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Constraints{Max: image.Pt(600, 2000)}}
		a.layoutVisualPanel(gtx, "scope", panel, true)
		r.Frame(&ops)
		return a.panelRuntimes["scope"]
	}
	input := hitl.UINode{Type: "text_input", Bind: "name"}
	panel := hitl.VisualPanel{ID: "p", Title: "t", State: map[string]any{"name": "init"}, Root: hitl.UINode{Type: "vstack", Children: []hitl.UINode{input}}}
	rt := layoutPanel(panel)
	if len(rt.editors) != 1 {
		t.Fatalf("expected one editor, got %d", len(rt.editors))
	}
	for _, ed := range rt.editors {
		ed.SetText("typed")
	}

	// The input moves to another position in an updated tree: the old
	// editor is dropped, so its text can never overwrite the new one's.
	panel.Root.Children = []hitl.UINode{{Type: "text", Text: "intro"}, input}
	rt = layoutPanel(panel)
	if len(rt.editors) != 1 || len(rt.editorOrder) != 1 {
		t.Fatalf("stale editors kept: editors %d, order %v", len(rt.editors), rt.editorOrder)
	}
	rt.editors[rt.editorOrder[0]].SetText("moved")
	rt.syncEditorsToState()
	if got := rt.state["name"]; got != "moved" {
		t.Fatalf("state after sync = %v, want moved", got)
	}

	// Two inputs bound to one key: the one laid out last always wins.
	panel.Root.Children = []hitl.UINode{input, {Type: "text_input", Bind: "name", Placeholder: "second"}}
	rt = layoutPanel(panel)
	if len(rt.editorOrder) != 2 {
		t.Fatalf("editor order = %v", rt.editorOrder)
	}
	for i := range 20 {
		rt.editors[rt.editorOrder[0]].SetText("first")
		rt.editors[rt.editorOrder[1]].SetText("last")
		rt.syncEditorsToState()
		if got := rt.state["name"]; got != "last" {
			t.Fatalf("sync %d: state = %v, want the later input's text", i, got)
		}
	}

	panel.Root.Children = []hitl.UINode{{Type: "text", Text: "no inputs"}}
	rt = layoutPanel(panel)
	if len(rt.editors) != 0 || len(rt.editorOrder) != 0 {
		t.Fatalf("removed inputs left editors behind: %v", rt.editorOrder)
	}
}

func TestTableGridPadsRaggedRows(t *testing.T) {
	n, rows := tableGrid([]string{"a", "b", "c"}, [][]string{{"1"}, {"1", "2", "3"}, {}, {"1", "2", "3", "4"}})
	if n != 4 {
		t.Fatalf("column count = %d, want 4", n)
	}
	for i, r := range rows {
		if len(r) != 4 {
			t.Fatalf("row %d has %d cells, want 4", i, len(r))
		}
	}
	if !slices.Equal(rows[0], []string{"1", "", "", ""}) || !slices.Equal(rows[3], []string{"1", "2", "3", "4"}) {
		t.Fatalf("padded rows = %q", rows)
	}

	a := newVisualTestApp()
	var ops op.Ops
	var r input.Router
	gtx := layout.Context{Ops: &ops, Source: r.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Constraints{Max: image.Pt(500, 1000)}}
	d := a.layoutTableNode(gtx, &rowCache{}, nil, hitl.UINode{Type: "table", Columns: []string{"a"}, Rows: [][]string{{"1", "2", "3"}, {}}})
	if d.Size.X <= 0 || d.Size.Y <= 0 {
		t.Fatalf("ragged table layout size %v", d.Size)
	}
}

// A slider must not show one value while expressions and answers use another.
func TestSliderStateStaysInItsRange(t *testing.T) {
	a := &App{panelRuntimes: make(map[string]*panelRuntime)}
	panel := func(start float64) hitl.VisualPanel {
		return hitl.VisualPanel{
			ID:       "p",
			State:    map[string]any{"mb": start},
			Computed: map[string]string{"double": "mb * 2"},
			Root:     hitl.UINode{Type: "vstack", Children: []hitl.UINode{{Type: "slider", Bind: "mb", Min: 10, Max: 100}}},
		}
	}
	for i, tc := range []struct{ start, want float64 }{{500, 100}, {-3, 10}, {42, 42}} {
		rt := a.runtimeForPanel(fmt.Sprintf("scope-%d", i), panel(tc.start))
		if got := rt.state["mb"]; got != tc.want {
			t.Errorf("start %v: state = %v, want %v", tc.start, got, tc.want)
		}
	}
	// The same holds when the agent updates a panel that is already shown.
	if rt := a.runtimeForPanel("scope-2", panel(900)); rt.state["mb"] != 100.0 {
		t.Errorf("after an update: state = %v, want 100", rt.state["mb"])
	}
}

func TestSnapSliderValue(t *testing.T) {
	cases := []struct {
		norm                float32
		minV, maxV, step, w float64
	}{
		{0.5, 0, 10, 3, 6},
		{1, 0, 10, 3, 9},
		{0, 0, 10, 3, 0},
		{0.25, 0, 10, 0, 2.5},
		{0.33, 1, 2, 0.1, 1.3},
		{0.6, -5, 5, 2.5, 0},
		{0.9, -5, 5, 2.5, 5},
		{0.7, -5, 5, 2.5, 2.5},
		{1, 0, 1, 5, 0},
		{0.37, 0, 100, math.NaN(), 37},
		{0.37, 0, 100, math.Inf(1), 37},
	}
	for _, tc := range cases {
		got := snapSliderValue(tc.norm, tc.minV, tc.maxV, tc.step)
		if math.Abs(got-tc.w) > 1e-6 {
			t.Errorf("snapSliderValue(%v, %v, %v, %v) = %v, want %v", tc.norm, tc.minV, tc.maxV, tc.step, got, tc.w)
		}
		if got < tc.minV || got > tc.maxV {
			t.Errorf("snapSliderValue(%v, %v, %v, %v) = %v escapes the range", tc.norm, tc.minV, tc.maxV, tc.step, got)
		}
	}
}

func TestBarGeometry(t *testing.T) {
	series := func(xs ...float64) plotSeriesData {
		var s plotSeriesData
		for _, x := range xs {
			s.points = append(s.points, hitl.PlotPoint{X: x, Y: 1})
		}
		return s
	}
	if got := barSlot([]plotSeriesData{series(1, 2, 3), series(1, 2.5)}); got != 0.5 {
		t.Errorf("barSlot = %v, want 0.5", got)
	}
	if got := barSlot([]plotSeriesData{series(4), series(4)}); got != 1 {
		t.Errorf("barSlot with one distinct x = %v, want 1", got)
	}
	if got := barSlot([]plotSeriesData{series(0, 10)}); got != 10 {
		t.Errorf("barSlot = %v, want 10", got)
	}

	for _, n := range []int{1, 2, 3, 5} {
		slot := float32(100)
		barW, offs := barGroupLayout(slot, n)
		if len(offs) != n || math.Abs(float64(barW*float32(n)-0.8*slot)) > 1e-3 {
			t.Fatalf("%d series: bar width %v, offsets %v", n, barW, offs)
		}
		for i := range offs {
			if offs[i]-barW/2 < -slot/2 || offs[i]+barW/2 > slot/2 {
				t.Fatalf("%d series: bar %d leaves its slot", n, i)
			}
			if i > 0 && math.Abs(float64(offs[i]-offs[i-1]-barW)) > 1e-3 {
				t.Fatalf("%d series: bars %d and %d overlap or gap: %v", n, i-1, i, offs)
			}
		}
	}
	if barW, offs := barGroupLayout(100, 1); barW != 80 || offs[0] != 0 {
		t.Fatalf("single series bar should be centered, got width %v offset %v", barW, offs[0])
	}
	if barW, _ := barGroupLayout(2, 6); barW != 1 {
		t.Fatalf("bars must stay at least 1px wide, got %v", barW)
	}
}

func TestResolvePlotSeriesGaps(t *testing.T) {
	spec := &hitl.PlotSpec{
		XMin: -2, XMax: 2,
		Series: []hitl.PlotSeries{
			{Name: "sqrt", Formula: "sqrt(x)", Samples: 5},
			{Name: "pts", Points: []hitl.PlotPoint{{X: 0, Y: 1}, {X: 1, Y: math.NaN()}, {X: 2, Y: 3}}},
			{Name: "default", Formula: "x"},
			{Name: "capped", Formula: "x", Samples: 100000},
		},
	}
	got := resolvePlotSeries(spec, nil, []color.NRGBA{{A: 255}})
	if n := len(got[0].points); n != 3 || got[0].points[0].X != 0 || got[0].gapBefore[0] != true || got[0].gapBefore[1] {
		t.Fatalf("sqrt series: points %+v gaps %v", got[0].points, got[0].gapBefore)
	}
	if len(got[1].points) != 2 || !got[1].gapBefore[1] {
		t.Fatalf("static points: %+v gaps %v", got[1].points, got[1].gapBefore)
	}
	if len(got[2].points) != hitl.DefaultPlotSamples {
		t.Fatalf("default sample count = %d, want %d", len(got[2].points), hitl.DefaultPlotSamples)
	}
	if len(got[3].points) != hitl.MaxPlotSamples {
		t.Fatalf("sample count should cap at %d, got %d", hitl.MaxPlotSamples, len(got[3].points))
	}
}

func TestMetricValueTextIsVerbatimOutsidePlaceholders(t *testing.T) {
	env := map[string]any{"n": 4.0, "tiny": 0.00042}
	cases := []struct {
		node hitl.UINode
		want string
	}{
		{hitl.UINode{Value: "2024-01-15"}, "2024-01-15"},
		{hitl.UINode{Value: "4-6"}, "4-6"},
		{hitl.UINode{Value: "n"}, "n"},
		{hitl.UINode{Value: "{{n * 2}}", Unit: "ms"}, "8 ms"},
		{hitl.UINode{Value: "{{tiny}}"}, "0.00042"},
		{hitl.UINode{Value: "{{n / 0}}"}, hitl.NonNumberMarker},
	}
	for _, tc := range cases {
		if got := metricValueText(tc.node, env); got != tc.want {
			t.Errorf("metricValueText(%q) = %q, want %q", tc.node.Value, got, tc.want)
		}
	}
}

func TestCanvasParseColor(t *testing.T) {
	cases := []struct {
		in           string
		col          color.NRGBA
		set, visible bool
	}{
		{"", color.NRGBA{}, false, false},
		{"#f00", color.NRGBA{R: 255, A: 255}, true, true},
		{"#00ff0080", color.NRGBA{G: 255, A: 128}, true, true},
		{"none", color.NRGBA{}, true, false},
		{"transparent", color.NRGBA{}, true, false},
		{"#ff000000", color.NRGBA{R: 255}, true, false},
		{"bogus", color.NRGBA{}, true, false},
	}
	for _, tc := range cases {
		col, set, visible := parseColor(tc.in)
		if set != tc.set || visible != tc.visible || (visible && col != tc.col) {
			t.Errorf("parseColor(%q) = %v, %v, %v; want %v, %v, %v", tc.in, col, set, visible, tc.col, tc.set, tc.visible)
		}
	}
	if col, set, visible := parseColor("good"); !set || !visible || col.A == 0 {
		t.Errorf("tone colors should resolve, got %v %v %v", col, set, visible)
	}
	if col, _, _ := parseColor("Navy"); col != (color.NRGBA{B: 128, A: 255}) {
		t.Errorf("named colors should resolve case-insensitively, got %v", col)
	}
}

func TestPlexCoversVisualSymbols(t *testing.T) {
	for _, ff := range fonts.Collection() {
		face := ff.Face.Face()
		for _, r := range hitl.NonNumberMarker + "−…•–" {
			if _, ok := face.NominalGlyph(r); !ok {
				t.Errorf("%s %v lacks %q", ff.Font.Typeface, ff.Font.Weight, r)
			}
		}
	}
}

func BenchmarkPlotMaxSeries(b *testing.B) {
	formula := "clamp(a * x^2 + b * sqrt(abs(x) + 1) - c * log(x + 2) + max(d, x / 3) * (x > e ? 1.5 : 0.5) + round(x * f) / 10, -1000, 1000)"
	spec := &hitl.PlotSpec{Kind: "line", XMin: 0, XMax: 10}
	for range hitl.MaxPlotSeries {
		spec.Series = append(spec.Series, hitl.PlotSeries{Name: "s", Formula: formula, Samples: hitl.MaxPlotSamples})
	}
	env := map[string]any{"a": 0.5, "b": 2.0, "c": 1.5, "d": 3.0, "e": 4.0, "f": 7.0}
	a := newVisualTestApp()
	var ops op.Ops
	var r input.Router
	for range b.N {
		ops.Reset()
		gtx := layout.Context{Ops: &ops, Source: r.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(900, 600))}
		a.layoutPlotNode(gtx, env, spec)
	}
}

func TestBarPlotLargeMagnitudeXAndNaNGuards(t *testing.T) {
	a := newVisualTestApp()
	var ops op.Ops
	var r input.Router
	for _, x := range []float64{float64(int64(1) << 53), 1e16, 1.7e18} {
		ops.Reset()
		gtx := layout.Context{Ops: &ops, Source: r.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(600, 300))}
		spec := &hitl.PlotSpec{
			Kind: "bar",
			Series: []hitl.PlotSeries{
				{Name: "s1", Points: []hitl.PlotPoint{{X: x, Y: 42}}},
				{Name: "s2", Points: []hitl.PlotPoint{{X: x, Y: 18}}},
			},
		}
		dims := a.layoutPlotNode(gtx, nil, spec)
		if dims.Size.X <= 0 || dims.Size.Y <= 0 {
			t.Fatalf("bar plot at X=%g produced empty dims %v", x, dims.Size)
		}
		// Verify slot/(maxX-minX) calculation and barGroupLayout produce finite offsets.
		barW, offs := barGroupLayout(float32(math.Inf(1)), 2)
		if math.IsNaN(float64(barW)) || math.IsInf(float64(barW), 0) || math.IsNaN(float64(offs[0])) || math.IsNaN(float64(offs[1])) {
			t.Fatalf("barGroupLayout did not guard non-finite slotPx: barW=%v offs=%v", barW, offs)
		}
	}

	cam := &graphCamera{zoom: 1, panX: 10, panY: 20}
	if cam.zoomAround(float32(math.NaN()), f32.Pt(5, 5)) || cam.zoomAround(1.5, f32.Pt(float32(math.NaN()), 5)) {
		t.Fatal("zoomAround must reject NaN factor or anchor")
	}
	if math.IsNaN(lerpRange(0, 10, math.NaN())) {
		t.Fatal("lerpRange must not return NaN on NaN t")
	}
	if math.IsNaN(snapSliderValue(float32(math.NaN()), 0, 10, 1)) {
		t.Fatal("snapSliderValue must not return NaN on NaN norm")
	}
}

// The axis labels of a chart keep their place and size at every display scale,
// with room for a whole line of text.
func TestPlotLabelsFollowDisplayScale(t *testing.T) {
	a := newVisualTestApp()
	spec := &hitl.PlotSpec{
		XLabel: "seconds",
		Series: []hitl.PlotSeries{{Name: "s", Points: []hitl.PlotPoint{{X: 1, Y: 20}, {X: 9, Y: 300}}}},
	}
	names := []string{"300", "20", "1", "9", "seconds"}
	// boxes returns the area each label is drawn in, and the height of its text.
	boxes := func(scale float32) (map[string]image.Rectangle, int) {
		var ops op.Ops
		var r input.Router
		gtx := layout.Context{Ops: &ops, Source: r.Source(), Metric: unit.Metric{PxPerDp: scale, PxPerSp: scale}, Constraints: layout.Constraints{Max: image.Pt(int(600*scale), int(1000*scale))}}
		a.layoutPlotNode(gtx, nil, spec)
		r.Frame(&ops)
		out := map[string]image.Rectangle{}
		for _, n := range r.AppendSemantics(nil) {
			if slices.Contains(names, n.Desc.Label) {
				out[n.Desc.Label] = n.Desc.Bounds
			}
		}
		lbl := material.Caption(a.th, "300")
		lbl.TextSize = unit.Sp(11.5)
		return out, lbl.Layout(gtx).Size.Y
	}
	want, _ := boxes(1)
	for _, scale := range []float32{1, 1.25, 1.5, 2, 3} {
		got, textHeight := boxes(scale)
		for _, name := range names {
			g, w := got[name], want[name]
			if g.Empty() {
				t.Fatalf("scale %v: no label %q", scale, name)
			}
			if g.Dy() < textHeight {
				t.Errorf("scale %v: label %q is cut off, its text is %d px high and its area %d px", scale, name, textHeight, g.Dy())
			}
			// Rounding to whole pixels moves an edge by a dp or so.
			for _, d := range []float32{
				float32(g.Min.X)/scale - float32(w.Min.X), float32(g.Min.Y)/scale - float32(w.Min.Y),
				float32(g.Max.X)/scale - float32(w.Max.X), float32(g.Max.Y)/scale - float32(w.Max.Y),
			} {
				if absF32(d) > 2 {
					t.Errorf("scale %v: label %q is at %v px, want %v dp", scale, name, g, w)
					break
				}
			}
		}
	}
}

func TestEnsureDistinctBoundsPreservesWideFiniteRangesAndAvoidsInf(t *testing.T) {
	lo, hi := ensureDistinctBounds(-1e308, 1e308)
	if lo != -1e308 || hi != 1e308 {
		t.Fatalf("wide finite range corrupted: got (%g, %g), want (-1e308, 1e308)", lo, hi)
	}
	lo2, hi2 := ensureDistinctBounds(math.MaxFloat64, math.MaxFloat64)
	if math.IsInf(lo2, 0) || math.IsInf(hi2, 0) || !(lo2 < hi2) {
		t.Fatalf("MaxFloat64 equal bounds produced invalid range (%g, %g)", lo2, hi2)
	}
}
