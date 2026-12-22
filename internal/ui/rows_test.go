package ui

import (
	"fmt"
	"image"
	"strings"
	"testing"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"github.com/esu-rs/ace/internal/hitl"
)

func rowsContext(ops *op.Ops, width int) layout.Context {
	ops.Reset()
	return layout.Context{Ops: ops, Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Constraints{Max: image.Pt(width, 1e6)}}
}

// Whatever part of an item can be seen, every row in it is laid out, wherever
// in the item the rows are, and hidden rows still take up their place.
func TestLayoutRowsDrawsEveryVisibleRow(t *testing.T) {
	const n, viewH = 200, 300
	rowH := func(i int) int { return 10 + i%7*5 }
	a := &App{}
	var ops op.Ops
	rc := &rowCache{}
	var laidOut map[int]bool
	row := func(_ layout.Context, i int) layout.Dimensions {
		laidOut[i] = true
		return layout.Dimensions{Size: image.Pt(400, rowH(i))}
	}
	frame := func(width int, view *itemView) layout.Dimensions {
		laidOut = map[int]bool{}
		defer a.withView(view)()
		return a.layoutRows(rowsContext(&ops, width), rc, n, 0, nil, row)
	}

	full := frame(500, nil)
	if len(laidOut) != n {
		t.Fatalf("without a view, laid out %d of %d rows", len(laidOut), n)
	}
	for _, above := range []int{0, 40, 700} { // height of what precedes the rows in the item
		itemH := above + full.Size.Y + 60
		for top := -200; top < itemH; top += 97 {
			got := frame(500, &itemView{windowed: true, top: top, bottom: top + viewH, height: itemH})
			if got != full {
				t.Fatalf("size changed from %v to %v", full, got)
			}
			y := above
			for i := range n {
				if y < top+viewH && y+rowH(i) > top && !laidOut[i] {
					t.Fatalf("above=%d top=%d: visible row %d was not laid out", above, top, i)
				}
				y += rowH(i)
			}
			if above == 0 && len(laidOut) > 40 {
				t.Fatalf("laid out %d rows for a %d-pixel view", len(laidOut), viewH)
			}
		}
	}

	// Another width means other heights: everything is measured again.
	frame(300, &itemView{windowed: true, bottom: viewH, height: full.Size.Y})
	if len(laidOut) != n {
		t.Fatalf("after a width change, laid out %d of %d rows", len(laidOut), n)
	}
}

// Measured table rows are dropped when the table changes, or when the values
// that its cells show do.
func TestNodeRowCacheFollowsContentAndEnvironment(t *testing.T) {
	node := func(cell string) hitl.UINode {
		return hitl.UINode{Type: "table", Columns: []string{"a"}, Rows: [][]string{{cell}, {"plain"}}}
	}
	for _, tc := range []struct {
		name string
		cell string
		then func(rt *panelRuntime) hitl.UINode
		kept bool
	}{
		{"nothing changed", "{{x}}", func(rt *panelRuntime) hitl.UINode { return node("{{x}}") }, true},
		{"cell changed", "one", func(rt *panelRuntime) hitl.UINode { return node("two") }, false},
		{"value shown changed", "{{x}}", func(rt *panelRuntime) hitl.UINode { rt.state["x"] = 2.0; return node("{{x}}") }, false},
		{"value not shown changed", "one", func(rt *panelRuntime) hitl.UINode { rt.state["x"] = 2.0; return node("one") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := newPanelRuntime(map[string]any{"x": 1.0}, nil)
			_, _ = rt.computedEnv(nil)
			rc := rt.nodeRowCache("p", node(tc.cell))
			rc.sizes = []image.Point{{X: 9, Y: 9}, {X: 9, Y: 9}}
			next := tc.then(rt)
			_, _ = rt.computedEnv(nil)
			if kept := len(rt.nodeRowCache("p", next).sizes) == 2; kept != tc.kept {
				t.Fatalf("kept the measured rows = %v, want %v", kept, tc.kept)
			}
		})
	}
}

// Tables and diffs take the same space whether or not all of them is in view.
func TestLongTablesAndDiffsKeepTheirSize(t *testing.T) {
	var md strings.Builder
	md.WriteString("Intro.\n\n| a | b |\n|---|---|\n")
	table := hitl.UINode{Type: "table", Columns: []string{"a", "b"}}
	diff := hitl.UINode{Type: "diff"}
	for i := range 300 {
		long := strings.Repeat("word ", i%30)
		fmt.Fprintf(&md, "| row %d | %s |\n", i, long)
		table.Rows = append(table.Rows, []string{fmt.Sprint(i), long})
		diff.DiffLines = append(diff.DiffLines, "+"+long)
	}
	for name, draw := range map[string]func(a *App, gtx layout.Context) layout.Dimensions{
		"markdown": func(a *App, gtx layout.Context) layout.Dimensions {
			return a.layoutMarkdown(gtx, "k", md.String(), defaultMDTheme())
		},
		"table": func(a *App, gtx layout.Context) layout.Dimensions {
			return a.layoutVisualPanel(gtx, "k", hitl.VisualPanel{ID: "p", Title: "T", Root: table}, false)
		},
		"diff": func(a *App, gtx layout.Context) layout.Dimensions {
			return a.layoutVisualPanel(gtx, "k", hitl.VisualPanel{ID: "p", Title: "T", Root: diff}, false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newVisualTestApp()
			var ops op.Ops
			var r input.Router
			gtx := func() layout.Context {
				g := rowsContext(&ops, 400)
				g.Source = r.Source()
				return g
			}
			full := draw(a, gtx())
			for _, top := range []int{0, 1000, full.Size.Y - 300} {
				restore := a.withView(&itemView{windowed: true, top: top, bottom: top + 300, height: full.Size.Y})
				got := draw(a, gtx())
				used := a.view.used
				restore()
				if got.Size != full.Size || !used {
					t.Fatalf("top=%d: size %v (windowed %v), want %v (windowed)", top, got.Size, used, full.Size)
				}
			}
		})
	}
}
