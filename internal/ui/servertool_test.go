package ui

import (
	"image"
	"testing"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"github.com/esu-rs/ace/internal/engine"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/session"
)

func TestServerToolCardShowsShortNameAndExaNote(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	var h frameHarness
	for _, tc := range []struct {
		card   hitl.ToolCard
		name   string
		viaExa bool
	}{
		{hitl.ToolCard{CallID: "st_f", ToolName: session.ServerToolWebFetch, ServerSide: true, Status: "done", Summary: "fetch: https://example.com", Output: "web_fetch: https://example.com\nstatus: completed (HTTP 200)"}, "web_fetch", true},
		{hitl.ToolCard{CallID: "st_s", ToolName: session.ServerToolWebSearch, ServerSide: true, Status: "running", Summary: "search: gio"}, "web_search", true},
		{hitl.ToolCard{CallID: "st_d", ToolName: session.ServerToolDatetime, ServerSide: true, Status: "done", Summary: "current date and time", Output: "datetime\nstatus: completed"}, "datetime", false},
		// Only server-side cards are server tools, whatever their name.
		{hitl.ToolCard{CallID: "c1", ToolName: session.ServerToolWebFetch, Status: "done", Output: "x"}, session.ServerToolWebFetch, false},
	} {
		key := newToolCardKey(1, "step-1", tc.card)
		a.toolExpanded[key] = true
		h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutToolCard(gtx, key, tc.card) }, nil)
		labels := h.labels()
		if !containsLabel(labels, tc.name) {
			t.Errorf("%s: expected the tool named %q, labels=%q", tc.card.CallID, tc.name, labels)
		}
		if got := containsLabel(labels, "via Exa"); got != tc.viaExa {
			t.Errorf("%s: via Exa pill shown=%v, want %v", tc.card.CallID, got, tc.viaExa)
		}
		if got := containsLabel(labels, exaPrivacyNote); got != tc.viaExa {
			t.Errorf("%s: privacy note shown=%v, want %v", tc.card.CallID, got, tc.viaExa)
		}
	}

	// Collapsed, a web card keeps its pill but not the note.
	card := hitl.ToolCard{CallID: "st_g", ToolName: session.ServerToolWebSearch, ServerSide: true, Status: "done", Summary: "search: x"}
	key := newToolCardKey(1, "step-1", card)
	h.render(func(gtx layout.Context) layout.Dimensions { return a.layoutToolCard(gtx, key, card) }, nil)
	if labels := h.labels(); !containsLabel(labels, "via Exa") || containsLabel(labels, exaPrivacyNote) {
		t.Errorf("collapsed web card: labels=%q", labels)
	}
}

func TestServerToolCardStaysExpandedWhenCallSeqIsAssigned(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	card := hitl.ToolCard{
		CallID:     "st_tmp_1",
		ToolName:   session.ServerToolWebSearch,
		ServerSide: true,
		Status:     "running",
		Summary:    "search: gio",
		Order:      3,
	}
	kStreaming := newToolCardKey(1, "step-1", card)
	a.toolExpanded[kStreaming] = true

	// Once the response finishes and the item is persisted, CallSeq is filled in.
	card.CallSeq = 42
	card.Status = "done"
	card.Output = "web_search: gio\nstatus: completed"
	kPersisted := newToolCardKey(1, "step-1", card)
	if kPersisted != kStreaming {
		t.Fatalf("assigning CallSeq changed server-tool card key from %v to %v", kStreaming, kPersisted)
	}
	if !a.isToolExpanded(kPersisted, card) {
		t.Fatal("expected expanded server-tool card to remain expanded after CallSeq is assigned")
	}

	// Non-server tool cards continue to key by CallSeq when present.
	shellCard := hitl.ToolCard{CallID: "c1", CallSeq: 43, ToolName: "shell", Order: 4}
	if got := newToolCardKey(1, "step-1", shellCard); got != (toolCardKey{callSeq: 43}) {
		t.Fatalf("expected non-server tool card keyed by CallSeq, got %+v", got)
	}
}

func TestBottomBarMarksAnUpperBoundContextSize(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	var ops op.Ops
	var router input.Router
	for _, upper := range []bool{true, false} {
		a.handleEngineEvent(engine.Event{Kind: engine.EventTelemetry, Telemetry: &engine.Telemetry{
			CurrentInputTokens:    24_500,
			InputTokensUpperBound: upper,
		}})
		ops.Reset()
		gtx := layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1380, 860)),
		}
		a.layoutRoot(gtx)
		router.Frame(gtx.Ops)
		want := "ctx 24.5k / 400k"
		if upper {
			want = "ctx ≤24.5k / 400k"
		}
		if _, ok := labelContaining(renderedLabels(&router), want); !ok {
			t.Errorf("upper bound %v: expected %q in the bottom bar, labels=%q", upper, want, renderedLabels(&router))
		}
	}
}

func TestWidgetStateForContentNoLongerShownIsSwept(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	gone := a.copyClick("gone")
	goneSel := a.selectable("gone")

	// Shown again just before the next sweep.
	a.widgetFrame = 2*widgetSweepInterval - 1
	keep := a.copyClick("keep")
	keepSel := a.selectable("keep")

	var h frameHarness
	h.frame(a) // this frame sweeps
	if a.widgetFrame != 2*widgetSweepInterval {
		t.Fatalf("layoutRoot must count frames, at %d", a.widgetFrame)
	}
	if _, ok := a.copyClicks["gone"]; ok {
		t.Fatal("a copy button not laid out for a full interval must be dropped")
	}
	if _, ok := a.selectables["gone"]; ok {
		t.Fatal("a selectable not laid out for a full interval must be dropped")
	}
	if a.copyClicks["keep"] != keep || a.selectables["keep"] != keepSel {
		t.Fatal("recently shown widgets must keep their state")
	}
	if a.copyClick("gone") == gone || a.selectable("gone") == goneSel {
		t.Fatal("a dropped widget must be recreated fresh when shown again")
	}
}
