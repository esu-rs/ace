package ui

import (
	"image"
	"math"
	"testing"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/semantic"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/text"
	"gioui.org/unit"
	"golang.org/x/image/math/fixed"

	"github.com/esu-rs/ace/internal/engine"
)

func TestComposerTextIsVerticallyCentered(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	for _, scale := range []float32{1, 1.25, 1.5, 1.75, 2, 3} {
		var ops op.Ops
		gtx := layout.Context{
			Ops:         &ops,
			Metric:      unit.Metric{PxPerDp: scale, PxPerSp: scale},
			Constraints: layout.Constraints{Max: image.Pt(int(600*scale), int(400*scale))},
		}
		// The cursor runs from the font's ascent above the baseline to its
		// descent below it.
		a.th.Shaper.LayoutString(text.Parameters{Font: font.Font{Typeface: a.th.Face}, PxPerEm: fixed.I(gtx.Sp(composerTextSize)), MaxWidth: 1000}, "x")
		g, _ := a.th.Shaper.NextGlyph()
		for _, s := range []string{"", "One line"} {
			a.composer.SetText(s)
			box := a.layoutComposerBox(gtx, "Hint")
			baseline := float64(gtx.Dp(14)) + float64(a.composer.CaretCoords().Y)
			middle := baseline + float64(g.Descent-g.Ascent)/64/2
			if off := middle - float64(box.Size.Y)/2; math.Abs(off) > 1 {
				t.Errorf("at scale %v with text %q, the cursor's middle is %.1f px below that of its %d px box", scale, s, off, box.Size.Y)
			}
		}
	}
}

func TestClickingTheComposerPaddingFocusesIt(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	var h paneHarness
	frame := func() { h.render(image.Pt(1380, 860), a.layoutRoot) }
	frame()
	h.router.Source().Execute(key.FocusCmd{}) // ace focuses the composer at startup
	frame()
	var editor image.Rectangle
	for _, n := range h.router.AppendSemantics(nil) {
		if n.Desc.Class == semantic.Editor {
			editor = n.Desc.Bounds
		}
	}
	if editor.Empty() || h.router.Source().Focused(&a.composer) {
		t.Fatalf("expected an unfocused composer, found one at %v", editor)
	}
	at := f32.Pt(float32(editor.Min.X-6), float32(editor.Min.Y-6))
	h.router.Queue(pointer.Event{Kind: pointer.Press, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: at})
	frame()
	h.router.Queue(pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: at})
	frame()
	if !h.router.Source().Focused(&a.composer) {
		t.Fatal("clicking beside the text inside the box must focus it")
	}
}

// The user can type as soon as ace starts, and the composer doesn't take the
// focus back once they have moved it.
func TestComposerIsFocusedAtStartup(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	var h frameHarness
	h.frame(a)
	h.router.Queue(key.EditEvent{Text: "hello"})
	h.frame(a)
	if got := a.composer.Text(); got != "hello" {
		t.Fatalf("the composer holds %q after typing at startup, want %q", got, "hello")
	}
	h.router.Source().Execute(key.FocusCmd{})
	h.frame(a)
	h.frame(a)
	if h.router.Source().Focused(&a.composer) {
		t.Fatal("the composer took the focus back")
	}
}

func TestSendButtonSaysWhatSendingDoes(t *testing.T) {
	a := newTestEnv(t, noopClient{}).app
	var h frameHarness
	for _, c := range []struct {
		tel  engine.Telemetry
		want string
	}{
		{engine.Telemetry{}, "Send"},
		{engine.Telemetry{Busy: true}, "Steer"},
		{engine.Telemetry{Busy: true, SteeringQueued: 2}, "Steer (2)"},
		{engine.Telemetry{Busy: true, ManualCompaction: true}, "Send"},
		{engine.Telemetry{Busy: true, ManualCompaction: true, SteeringQueued: 1}, "Send (1)"},
	} {
		a.handleEngineEvent(engine.Event{Kind: engine.EventTelemetry, Telemetry: &c.tel})
		h.frame(a)
		if !containsLabel(h.labels(), c.want) {
			t.Errorf("expected a %q button, labels=%q", c.want, h.labels())
		}
	}
}
