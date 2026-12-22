package ui

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
	"golang.org/x/image/math/fixed"

	"github.com/esu-rs/ace/internal/config"
	"github.com/esu-rs/ace/internal/engine"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
	"github.com/esu-rs/ace/internal/ui/fonts"
)

type noopClient struct{}

func (noopClient) StreamResponse(context.Context, provider.Request) (<-chan provider.StreamEvent, error) {
	ch := make(chan provider.StreamEvent)
	close(ch)
	return ch, nil
}
func (noopClient) ProbeInputTokens(context.Context, provider.Request) (provider.Usage, error) {
	return provider.Usage{}, nil
}
func (noopClient) LastTLSStatus() provider.TLSStatus {
	return provider.TLSStatus{VersionName: "TLS 1.3", CurveName: "X25519MLKEM768", CipherName: "TLS_AES_256_GCM_SHA384"}
}

func TestAppLayoutRendersAllFourPanelsDynamicVisualsAndTimeTravel(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-test")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "deepseek/deepseek-v4.1-flash",
		MainEffort:     "high",
		ReviewerModel:  "openai/gpt-5-mini",
		ReviewerEffort: "low",
		Client:         noopClient{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}

	appUI := NewApp(eng)

	// Populate rich multi-step board with visuals, tools, thoughts, decisions, and Finished quiz.
	b := hitl.NewBoard()
	b.StartTurn(1, "Design and test caching layer")
	_, _ = b.ApplyUpdate(hitl.BoardUpdate{
		Tasks: []hitl.TaskItem{
			{ID: "step-1", Title: "Inspect repo", Description: "Baseline environment", Status: hitl.TaskDone},
			{ID: "step-2", Title: "Explore tradeoffs", Description: "Interactive latency vs. RAM", Status: hitl.TaskActive},
		},
		ActiveStepID: "step-2",
		UpsertThoughts: []hitl.CarriedThought{
			{ID: "q1", Kind: hitl.ThoughtQuestion, Text: "Is 512MB RAM acceptable?", Status: hitl.ThoughtOpen},
			{ID: "a1", Kind: hitl.ThoughtAssumption, Text: "Workloads are read-heavy", Status: hitl.ThoughtResolved, Note: "Confirmed via benchmark"},
		},
	})
	st2 := b.Step(1, "step-2")
	st2.Narrations = []hitl.NarrationEntry{
		{Kind: "reasoning", Text: "Evaluating LRU vs. S3-FIFO cache behavior."},
		{Kind: "narration", Text: "Here is an interactive tradeoff model you can drag."},
	}
	st2.Tools = []hitl.ToolCard{
		{CallID: "c1", ToolName: "shell", Summary: "go test ./...", Status: "done", ReviewerVerdict: "allow", ReviewerReason: "read-only test run", HasSpill: true, Output: "ok"},
	}
	if _, err := store.WriteSpill("c1", []byte("line 1\nline 2\nline 3\n")); err != nil {
		t.Fatal(err)
	}
	c1Key := toolCardKey{turn: 1, step: "step-2", callID: "c1"}
	appUI.toolExpanded[c1Key] = true
	sv := appUI.spillView(c1Key)
	appUI.requestSpillPage(sv, st2.Tools[0], spillFirst)
	waitForUI(t, appUI, func() bool { return !sv.loading })
	if !sv.active || sv.totalLines != 3 || !reflect.DeepEqual(sv.pageStarts, []spillPos{{line: 1}}) {
		t.Fatalf("expected lazy spill page loaded, got %+v", sv)
	}
	vis := hitl.VisualPanel{
		ID:       "tradeoff-1",
		Title:    "Cache Size vs. Latency",
		Subtitle: "Drag the slider to explore p99 latency",
		State:    map[string]any{"cache_mb": 256.0, "selected_node": "cache"},
		Computed: map[string]string{"p99_ms": "round(100 / sqrt(cache_mb) + 3)"},
		Root: hitl.UINode{
			Type: "vstack",
			Children: []hitl.UINode{
				{Type: "slider", Label: "Cache Budget", Bind: "cache_mb", Min: 16, Max: 1024, Step: 16, Unit: "MB"},
				{Type: "metric", Label: "Estimated p99", Value: "{{p99_ms}}", Unit: "ms", Tone: "good"},
				{Type: "graph", Graph: &hitl.GraphSpec{
					Direction:  "LR",
					SelectBind: "selected_node",
					Nodes: []hitl.GraphNode{
						{ID: "req", Label: "Request"},
						{ID: "cache", Label: "Cache ({{cache_mb}}MB)", Tone: "info"},
						{ID: "db", Label: "Storage"},
					},
					Edges: []hitl.GraphEdge{
						{From: "req", To: "cache", Label: "lookup"},
						{From: "cache", To: "db", Label: "miss"},
					},
				}},
				{Type: "plot", Plot: &hitl.PlotSpec{
					Kind: "line", Title: "Latency Curve", XMin: 16, XMax: 1024,
					Series: []hitl.PlotSeries{{Name: "p99", Formula: "100 / sqrt(x) + 3", Samples: 32}},
				}},
				{Type: "canvas", Canvas: &hitl.CanvasSpec{
					Width: 300, Height: 100,
					Shapes: []hitl.CanvasShape{
						{Kind: "rect", X: 10, Y: 10, WExpr: "clamp(cache_mb / 4, 20, 260)", H: 30, Fill: "#58A6FF"},
						{Kind: "circle", X: 150, Y: 70, R: 14, Stroke: "good"},
						{Kind: "text", X: 16, Y: 20, Text: "{{p99_ms}} ms"},
					},
				}},
			},
		},
	}
	st2.Visuals = []hitl.VisualPanel{vis}

	appUI.mu.Lock()
	appUI.board = b
	appUI.mu.Unlock()

	var ops op.Ops
	var router input.Router
	gtx := layout.Context{
		Ops:         &ops,
		Source:      router.Source(),
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(image.Pt(1380, 1200)),
	}

	// Render live step-2 with standalone visual first (populates step-scoped runtime).
	dimsStep := appUI.layoutRoot(gtx)
	if dimsStep.Size.X != 1380 || dimsStep.Size.Y != 1200 {
		t.Fatalf("unexpected step dimensions: %v", dimsStep.Size)
	}

	// Now present a blocking decision embedding a visual with the same panel.ID.
	appUI.mu.Lock()
	appUI.pendingDecision = &hitl.DecisionCard{
		CallID: "dec-1",
		Spec: hitl.DecisionSpec{
			Title:   "Select eviction policy",
			Context: "Pick the policy before coding.",
			Visual:  &vis,
			Questions: []hitl.DecisionQuestion{
				{ID: "policy", Prompt: "Policy", Kind: "single_choice", Options: []hitl.Option{
					{ID: "lru", Label: "LRU"},
					{ID: "s3fifo", Label: "S3-FIFO"},
				}},
			},
		},
		Pending: true,
	}
	appUI.mu.Unlock()

	ops.Reset()
	gtx.Constraints = layout.Exact(image.Pt(1380, 860))
	dims := appUI.layoutRoot(gtx)
	if dims.Size.X != 1380 || dims.Size.Y != 860 {
		t.Fatalf("unexpected root dimensions: %v", dims.Size)
	}

	// Time-travel to completed step-1 and render snapshot cleanly.
	appUI.followLive = false
	appUI.selectedTurnID = 1
	appUI.selectedStepID = "step-1"
	ops.Reset()
	dims2 := appUI.layoutRoot(gtx)
	if dims2.Size.X != 1380 || dims2.Size.Y != 860 {
		t.Fatalf("unexpected time-travel dimensions: %v", dims2.Size)
	}
	router.Frame(gtx.Ops)
	labels := renderedLabels(&router)
	for _, want := range []string{
		"Live step is blocked waiting for your input!", // Middle banner (decision pending on step-2)
		"Baseline environment",                         // Middle header: step-1 description
		"Marked complete with no separate narration or tool calls recorded while this step was active.", // Middle body: step-1 has no items
		"CARRIED THOUGHTS • step-1", // Right pane bound to step-1's snapshot
	} {
		if !containsLabel(labels, want) {
			t.Fatalf("time-travel frame missing %q; rendered labels: %q", want, labels)
		}
	}
	for _, unwanted := range []string{"Interactive latency vs. RAM", "go test ./...", "Select eviction policy", "CARRIED THOUGHTS • LIVE"} {
		if containsLabel(labels, unwanted) {
			t.Fatalf("time-travel frame still shows live step-2 content %q", unwanted)
		}
	}

	// Verify attachment loading + composer chip rendering.
	attachDir := t.TempDir()
	shotPath := filepath.Join(attachDir, "shot.png")
	var shot bytes.Buffer
	if err := png.Encode(&shot, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shotPath, shot.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	part, err := appUI.loadAttachmentFromPath(shotPath)
	if err != nil || part.Kind != session.PartImage || part.MIMEType != "image/png" || part.Filename != "shot.png" || part.DataBase64 == "" {
		t.Fatalf("unexpected attachment part: %+v err=%v", part, err)
	}
	appUI.mu.Lock()
	appUI.pendingAttachments = []session.ContentPart{part}
	appUI.mu.Unlock()
	ops.Reset()
	dims3 := appUI.layoutRoot(gtx)
	if dims3.Size.X != 1380 || dims3.Size.Y != 860 {
		t.Fatalf("unexpected dimensions with attachment chip: %v", dims3.Size)
	}

	// Verify HiDPI (2x PxPerDp) rendering on live step-2 produces valid dimensions without panicking.
	appUI.followLive = true
	hiGtx := layout.Context{
		Ops:         &ops,
		Source:      router.Source(),
		Metric:      unit.Metric{PxPerDp: 2, PxPerSp: 2},
		Constraints: layout.Exact(image.Pt(2760, 1720)),
	}
	ops.Reset()
	dimsHi := appUI.layoutRoot(hiGtx)
	if dimsHi.Size.X != 2760 || dimsHi.Size.Y != 1720 {
		t.Fatalf("unexpected HiDPI dimensions: %v", dimsHi.Size)
	}

	// Verify standalone and decision-embedded visuals sharing panel.ID have isolated runtime states.
	stepKey := stepPanelScopeKey(1, "step-2", "tradeoff-1")
	decKey := decisionPanelScopeKey(*appUI.pendingDecision)
	if stepKey == decKey {
		t.Fatalf("expected distinct runtime scope keys, both=%q", stepKey)
	}
	if appUI.panelRuntimes[stepKey] == nil || appUI.panelRuntimes[decKey] == nil {
		t.Fatalf("expected both scoped runtimes initialized, keys=%v", appUI.panelRuntimes)
	}
	appUI.panelRuntimes[decKey].state["cache_mb"] = 512.0
	if appUI.panelRuntimes[stepKey].state["cache_mb"] == 512.0 {
		t.Fatal("mutating decision visual leaked into standalone step visual runtime")
	}

	// Verify pre-decision Q&A re-presentation preserves draft answers and text/multi_choice defaults.
	appUI.decisionAnswers["policy"] = "s3fifo"
	appUI.decisionNoteEd.SetText("Prefer low tail latency")
	appUI.mu.Lock()
	rePresented := *appUI.pendingDecision
	rePresented.CallID = "dec-2"
	rePresented.QA = []hitl.QAPair{{Question: "RAM overhead?", Answer: "~16 MB"}}
	rePresented.Spec.Questions = append(rePresented.Spec.Questions,
		hitl.DecisionQuestion{ID: "tags", Prompt: "Tags", Kind: "multi_choice", Default: []any{"a"}, Options: []hitl.Option{{ID: "a", Label: "A"}}},
		hitl.DecisionQuestion{ID: "name", Prompt: "Name", Kind: "text", Default: "cache-v2"},
		hitl.DecisionQuestion{ID: "workers", Prompt: "Workers", Kind: "slider", Min: 4, Max: 32, Step: 4},
	)
	appUI.pendingDecision = &rePresented
	appUI.mu.Unlock()
	appUI.followLive = true
	ops.Reset()
	_ = appUI.layoutRoot(gtx)
	if appUI.decisionAnswers["policy"] != "s3fifo" || appUI.decisionNoteEd.Text() != "Prefer low tail latency" {
		t.Fatalf("pre-decision Q&A wiped draft answers/note: answers=%+v note=%q", appUI.decisionAnswers, appUI.decisionNoteEd.Text())
	}
	if appUI.decisionAnswers["name"] != "cache-v2" {
		t.Fatalf("expected text default preserved, got %+v", appUI.decisionAnswers["name"])
	}
	if m, ok := appUI.decisionAnswers["tags"].(map[string]bool); !ok || !m["a"] {
		t.Fatalf("expected multi_choice slice default normalized, got %#v", appUI.decisionAnswers["tags"])
	}
	collected := appUI.collectDecisionAnswers(rePresented)
	if collected["workers"] != 4.0 {
		t.Fatalf("expected untouched slider question to default to Min=4.0 on submit, got %#v", collected["workers"])
	}
	chkSel := normalizeCheckboxState([]any{"tls", "pqc"})
	if !chkSel["tls"] || !chkSel["pqc"] {
		t.Fatalf("expected checkbox_group JSON slice state preserved, got %#v", chkSel)
	}
}

func TestAppConcurrentEventPumpAndLayoutRaceFree(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-race")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "m",
		MainEffort:     "low",
		ReviewerModel:  "r",
		ReviewerEffort: "low",
		Client:         noopClient{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	appUI := NewApp(eng)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 50; i++ {
			b := hitl.NewBoard()
			b.StartTurn(i, "concurrent")
			appUI.handleEngineEvent(engine.Event{Kind: engine.EventStepFlipped, TurnID: i, StepID: "step-1", Board: b})
			appUI.handleEngineEvent(engine.Event{Kind: engine.EventTelemetry, Telemetry: &engine.Telemetry{Busy: true, Phase: "thinking"}})
		}
	}()

	var ops op.Ops
	var router input.Router
	for i := 0; i < 50; i++ {
		ops.Reset()
		gtx := layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1200, 800)),
		}
		_ = appUI.layoutRoot(gtx)
	}
	wg.Wait()
}

func TestComposerCtrlReturnSubmitsWhenFocused(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-shortcut")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "m",
		MainEffort:     "low",
		ReviewerModel:  "r",
		ReviewerEffort: "low",
		Client:         noopClient{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	appUI := NewApp(eng)
	appUI.composer.SetText("run check")

	var ops op.Ops
	var router input.Router
	frame := func(focusComposer bool) {
		ops.Reset()
		gtx := layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1200, 800)),
		}
		if focusComposer {
			gtx.Execute(key.FocusCmd{Tag: &appUI.composer})
		}
		_ = appUI.layoutRoot(gtx)
		router.Frame(gtx.Ops)
	}

	// Frame 1 registers key filters and requests composer focus; frame 2
	// confirms the focus took effect before the shortcut is sent.
	frame(true)
	frame(false)
	if !router.Source().Focused(&appUI.composer) {
		t.Fatal("expected the composer to hold keyboard focus before Ctrl+Return")
	}
	router.Queue(key.Event{Name: key.NameReturn, Modifiers: key.ModCtrl, State: key.Press})
	// Frame 3 dispatches Ctrl+Return to the root shortcut while the composer is focused.
	frame(false)
	waitForUI(t, appUI, func() bool { return !appUI.submitting })
	if appUI.composer.Text() != "" {
		t.Fatalf("expected Ctrl+Return to submit and clear composer, remaining=%q", appUI.composer.Text())
	}
	if !router.Source().Focused(&appUI.composer) {
		t.Fatal("expected the composer to keep focus after submitting")
	}
	eng.Cancel()
	eng.WaitIdle(2 * time.Second)
	if !storeHasUserMessage(store, "run check") {
		t.Fatal("expected Ctrl+Return to submit 'run check' to the engine")
	}
}

func TestVisualBoundsInPlaceResyncDecisionDraftRestoreAndAttachmentGuards(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-guards")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   workDir,
		HarnessDir:     harnessDir,
		MainModel:      "m",
		MainEffort:     "low",
		ReviewerModel:  "r",
		ReviewerEffort: "low",
		Client:         noopClient{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	appUI := NewApp(eng)

	var ops op.Ops
	var router input.Router
	newGtx := func(w, h int) layout.Context {
		ops.Reset()
		return layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(w, h)),
		}
	}

	// 1. fillRoundedCard must preserve incoming Min.X so sliders & empty editors span card width,
	// while standalone action buttons stay compact.
	gtx := newGtx(600, 200)
	var sl widget.Float
	var ed widget.Editor
	var btn widget.Clickable
	var sliderWidth, editorWidth, btnWidth int
	_ = fillRoundedCard(gtx, uiPalette.Card, uiPalette.Border, unit.Dp(8), unit.Dp(10), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				d := material.Slider(appUI.th, &sl).Layout(gtx)
				sliderWidth = d.Size.X
				return d
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				d := fillRoundedCard(gtx, uiPalette.Bg, uiPalette.Border, unit.Dp(6), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
					return material.Editor(appUI.th, &ed, "").Layout(gtx)
				})
				editorWidth = d.Size.X
				return d
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				d := drawActionButton(gtx, appUI.th, &btn, "Submit", uiPalette.OnSolid, uiPalette.Good)
				btnWidth = d.Size.X
				return d
			}),
		)
	})
	if sliderWidth < 500 || editorWidth < 500 {
		t.Fatalf("expected slider and empty editor inside fillRoundedCard to span full width (>=500px), got slider=%d editor=%d", sliderWidth, editorWidth)
	}
	if btnWidth <= 0 || btnWidth >= 300 {
		t.Fatalf("expected action button to stay compact (<300px), got %d", btnWidth)
	}

	// 2. Extreme/zero canvas & plot specs must clamp safely without NaN/OOM panics,
	// and in-place present_visual updates must resync panelRuntime state.
	extremePanel := hitl.VisualPanel{
		ID:    "extreme-1",
		Title: "Extreme Bounds",
		State: map[string]any{"k": 10.0, "checks": []any{"opt1"}},
		Root: hitl.UINode{
			Type: "vstack",
			Children: []hitl.UINode{
				{Type: "checkbox_group", Label: "Checks", Bind: "checks", Options: []hitl.Option{
					{ID: "opt1", Label: "Opt 1", Description: "Desc 1"},
					{ID: "opt2", Label: "Opt 2", Description: "Desc 2"},
				}},
				{Type: "plot", Plot: &hitl.PlotSpec{
					Kind: "bar", Title: "Bars", XLabel: "X", YLabel: "Latency (ms)",
					Series: []hitl.PlotSeries{
						{Name: "s1", Points: []hitl.PlotPoint{{X: -1e308, Y: 10}, {X: 1e308, Y: 30}, {X: math.NaN(), Y: 5}}},
					},
				}},
				{Type: "canvas", Canvas: &hitl.CanvasSpec{
					Width: 0, Height: -5,
					Shapes: []hitl.CanvasShape{
						{Kind: "bezier", X: -1e40, Y: 1e40, CX1: 1e38, CY1: -1e38, CX2: 1e35, CY2: 1e35, X2: 1e40, Y2: -1e40, Width: 99999},
						{Kind: "rect", X: 10, Y: 10, WExpr: "-5", H: 20, Fill: "good"},
						{Kind: "circle", X: 20, Y: 20, R: 0, Stroke: "warn"},
					},
				}},
			},
		},
	}
	_ = appUI.layoutVisualPanel(newGtx(800, 900), "step:1:s1:extreme-1", extremePanel, false)
	rt := appUI.panelRuntimes["step:1:s1:extreme-1"]
	if !reflect.DeepEqual(rt.state["checks"], []string{"opt1"}) {
		t.Fatalf("expected checkbox_group state normalized to []string{\"opt1\"}, got %#v", rt.state["checks"])
	}
	// Agent updates the same panel ID in place with a new state value k=42.0.
	extremePanel.State = map[string]any{"k": 42.0, "checks": []any{"opt1"}}
	_ = appUI.layoutVisualPanel(newGtx(800, 900), "step:1:s1:extreme-1", extremePanel, false)
	if rt.state["k"] != 42.0 {
		t.Fatalf("expected in-place present_visual update to resync k=42.0, got %#v", rt.state["k"])
	}

	// 3. Decision draft restoration from Engine ([]string multi_choice + _visual_state),
	// obsolete question/option filtering, live text editor read, and deep-copy isolation.
	appUI.mu.Lock()
	appUI.telemetry.Busy = true
	appUI.pendingDecision = &hitl.DecisionCard{
		CallID: "dec-restore-1",
		Answers: map[string]any{
			"features":      []string{"pqc", "removed_opt"},
			"mode":          "removed_mode",
			"obsolete_q":    "drop_me",
			"_visual_state": map[string]any{"k": 77.0, "nested": []string{"x"}},
		},
		QA: []hitl.QAPair{{Question: "Q?", Answer: "A."}},
		Spec: hitl.DecisionSpec{
			Title:   "Security Setup",
			Context: "Confirm parameters",
			Visual:  &extremePanel,
			Questions: []hitl.DecisionQuestion{
				{ID: "features", Prompt: "Features", Kind: "multi_choice", Options: []hitl.Option{
					{ID: "pqc", Label: "PQC", Description: "ML-KEM hybrid"},
					{ID: "zdr", Label: "ZDR", Description: "Zero data retention"},
				}},
				{ID: "mode", Prompt: "Mode", Kind: "single_choice", Default: "strict", Options: []hitl.Option{
					{ID: "strict", Label: "Strict"},
				}},
				{ID: "label", Prompt: "Label", Kind: "text"},
			},
		},
		Pending: true,
	}
	appUI.mu.Unlock()

	_ = appUI.layoutRoot(newGtx(1380, 860))
	if _, leaked := appUI.decisionAnswers["_visual_state"]; leaked {
		t.Fatal("_visual_state must be restored to panelRuntime, not stored in decisionAnswers")
	}
	if _, leaked := appUI.decisionAnswers["obsolete_q"]; leaked {
		t.Fatal("expected obsolete question removed from decisionAnswers")
	}
	if appUI.decisionAnswers["mode"] != "strict" {
		t.Fatalf("expected invalid single_choice draft replaced by valid default 'strict', got %#v", appUI.decisionAnswers["mode"])
	}
	// Simulate typing directly into the live decision text editor right before SubmitDecision.
	appUI.decisionEditors["label"].SetText("prod-cluster")
	sub := appUI.collectDecisionAnswers(*appUI.pendingDecision)
	if sub["label"] != "prod-cluster" {
		t.Fatalf("expected collectDecisionAnswers to read live editor text 'prod-cluster', got %#v", sub["label"])
	}
	if !reflect.DeepEqual(sub["features"], []string{"pqc"}) {
		t.Fatalf("expected restored & filtered multi_choice ['pqc'], got %#v", sub["features"])
	}
	visOut, ok := sub["_visual_state"].(map[string]any)
	if !ok || visOut["k"] != 77.0 {
		t.Fatalf("expected restored _visual_state k=77.0, got %#v", sub["_visual_state"])
	}
	// Mutating visOut slice must not mutate panelRuntime's internal slice!
	visOut["nested"].([]string)[0] = "mutated"
	decRT := appUI.panelRuntimes[decisionPanelScopeKey(*appUI.pendingDecision)]
	if decRT.state["nested"].([]string)[0] != "x" {
		t.Fatal("mutating submitted _visual_state leaked back into UI panelRuntime state")
	}

	// 4. Composer file attachment validation must block ~/.ace_harness files and refuse everything but PNG and JPEG images.
	cfgPath := filepath.Join(harnessDir, config.ConfigFileName)
	if err := os.WriteFile(cfgPath, []byte(`{"api_key":"sk-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := appUI.loadAttachmentFromPath(cfgPath); err == nil || !strings.Contains(err.Error(), "~/.ace_harness") || !strings.Contains(err.Error(), "prohibited") {
		t.Fatalf("expected loadAttachmentFromPath to fail with the ~/.ace_harness rejection, got %v", err)
	}
	// Only the content counts, so bytes merely named .png are refused too.
	otherDir := t.TempDir()
	for name, content := range map[string]string{
		"diagram.svg": `<svg xmlns="http://www.w3.org/2000/svg"></svg>`,
		"paper.pdf":   "%PDF-1.7\n%%EOF\n",
		"fake.png":    "fake-png-bytes",
		"anim.gif":    "GIF89a\x01\x00\x01\x00",
		"photo.webp":  "RIFF\x1a\x00\x00\x00WEBPVP8L",
		"notes.txt":   "hello",
	} {
		p := filepath.Join(otherDir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := appUI.loadAttachmentFromPath(p)
		if err == nil || !strings.Contains(err.Error(), "not a PNG or JPEG image") || !strings.Contains(err.Error(), "put its path in your message") {
			t.Errorf("expected %s to be refused with advice, got %+v err=%v", name, got, err)
		}
	}
	cut := filepath.Join(otherDir, "cut.png")
	if err := os.WriteFile(cut, encodePNG(t, 4, 3)[:40], 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := appUI.loadAttachmentFromPath(cut); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("expected an image cut off after its header to be refused, got %+v err=%v", got, err)
	}
}

func TestIBMPlexGlyphCoverageInlineImagePreviewAndEmptyStepCard(t *testing.T) {
	col := fonts.Collection()
	if len(col) != 7 {
		t.Fatalf("expected 7 embedded IBM Plex font faces, got %d", len(col))
	}

	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-plex-img")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "m",
		MainEffort:     "low",
		ReviewerModel:  "r",
		ReviewerEffort: "low",
		Client:         noopClient{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	appUI := NewApp(eng)
	if appUI.th.Face != fonts.SansTypeface {
		t.Fatalf("expected theme default face %q, got %q", fonts.SansTypeface, appUI.th.Face)
	}

	// 1. Every non-ASCII glyph retained as text in ace's UI chrome must resolve to a
	// non-.notdef glyph index in both IBM Plex Sans and IBM Plex Mono (without relying on OS fonts).
	strictShaper := text.NewShaper(text.NoSystemFonts(), text.WithCollection(col))
	requiredRunes := []rune{'✓', '–', '—', '−', '≤', '•', '×', '…', escapeOpen, escapeClose}
	for _, tf := range []font.Typeface{fonts.SansTypeface, fonts.MonoTypeface} {
		for _, r := range requiredRunes {
			strictShaper.LayoutString(text.Parameters{
				Font:    font.Font{Typeface: tf, Weight: font.Normal},
				PxPerEm: fixed.I(14),
			}, string(r))
			g, ok := strictShaper.NextGlyph()
			if !ok || uint16(g.ID&0xffff) == 0 {
				t.Fatalf("typeface %q missing required UI glyph %q (U+%04X)", tf, r, r)
			}
		}
	}

	// 2. Encode a valid 24x16 PNG and verify view_attachment cards auto-expand inline,
	// cache the decoded paint.ImageOp across frames, and render empty completed steps cleanly.
	var pngBuf bytes.Buffer
	srcImg := image.NewNRGBA(image.Rect(0, 0, 24, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 24; x++ {
			srcImg.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 10), G: uint8(y * 15), B: 200, A: 255})
		}
	}
	if err := png.Encode(&pngBuf, srcImg); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()

	b := hitl.NewBoard()
	b.StartTurn(1, "Inspect seahorse.png")
	_, _ = b.ApplyUpdate(hitl.BoardUpdate{
		Tasks: []hitl.TaskItem{
			{ID: "t1", Title: "Empty step", Status: hitl.TaskDone},
			{ID: "t2", Title: "Skipped step", Status: hitl.TaskSkipped},
			{ID: "t3", Title: "View image", Status: hitl.TaskActive},
			{ID: "t4", Title: "Pending step", Status: hitl.TaskPending},
		},
		ActiveStepID: "t3",
	})
	st3 := b.Step(1, "t3")
	imgCard := hitl.ToolCard{
		CallID:          "call-img-1",
		ToolName:        "view_attachment",
		Summary:         "view seahorse.png",
		Status:          "done",
		ReviewerVerdict: "allow",
		Output:          "Loaded attachment seahorse.png (image/png).",
		ImageMIME:       "image/png",
		ImageBytes:      pngBytes,
		ImageFilename:   "seahorse.png",
	}
	imgKey := toolCardKey{turn: 1, step: "t3", callID: "call-img-1"}
	if !appUI.isToolExpanded(imgKey, imgCard) {
		t.Fatal("expected view_attachment image card to expand inline by default")
	}
	st3.Tools = []hitl.ToolCard{imgCard}

	appUI.mu.Lock()
	appUI.board = b
	appUI.mu.Unlock()

	var ops op.Ops
	var router input.Router
	render := func() layout.Dimensions {
		ops.Reset()
		gtx := layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1380, 860)),
		}
		return appUI.layoutRoot(gtx)
	}

	dims := render()
	if dims.Size.X != 1380 || dims.Size.Y != 860 {
		t.Fatalf("unexpected root dimensions with inline image: %v", dims.Size)
	}
	imgCacheKey := toolImageKey{card: imgKey, byteLen: len(pngBytes)}
	firstCached := appUI.previews.get(imgCacheKey)
	if firstCached == nil {
		t.Fatal("expected the first frame to start decoding the inline image")
	}
	waitForUI(t, appUI, func() bool { return firstCached.state != previewLoading })
	if firstCached.state != previewReady || firstCached.size != image.Pt(24, 16) || firstCached.srcSize != image.Pt(24, 16) {
		t.Fatalf("expected cached decoded 24x16 image op, got %+v", firstCached)
	}
	_ = render()
	if appUI.previews.get(imgCacheKey) != firstCached {
		t.Fatal("expected the preview cache to reuse the decoded entry across frames")
	}

	// Render empty completed step t1 to exercise empty-step status card.
	appUI.followLive = false
	appUI.selectedTurnID = 1
	appUI.selectedStepID = "t1"
	dimsEmpty := render()
	if dimsEmpty.Size.X != 1380 || dimsEmpty.Size.Y != 860 {
		t.Fatalf("unexpected root dimensions on empty step: %v", dimsEmpty.Size)
	}

	// 3. Decompression-bomb guard: craft a minimal PNG IHDR header advertising 20000x20000
	// (400 MP > 25 MP cap) and verify toolImagePreview skips full pixel allocation safely.
	bombHdr := buildMinimalPNGHeader(20000, 20000)
	bombEntry := appUI.toolImagePreview(toolCardKey{turn: 1, step: "t3", callID: "call-bomb"}, bombHdr)
	waitForUI(t, appUI, func() bool { return bombEntry.state != previewLoading })
	if bombEntry.state != previewFailed || !strings.Contains(bombEntry.errMsg, "exceeds") || bombEntry.srcSize != image.Pt(20000, 20000) {
		t.Fatalf("expected oversized PNG dimensions blocked by decompression-bomb cap, got %+v", bombEntry)
	}

	// 4. Chronological interleaving: reasoning traces, tool calls, visuals, narrations,
	// and decisions must render strictly top-to-bottom in causal emission order rather than
	// grouping all reasoning traces above all tool calls.
	chronoStep := &hitl.StepSnapshot{TurnID: 2, StepID: "s1", Title: "Interleaved", Status: hitl.TaskActive}
	chronoStep.AppendNarration(hitl.NarrationEntry{Kind: "reasoning", Text: "R1"})
	chronoStep.AppendTool(hitl.ToolCard{CallID: "sh-1", ToolName: "shell", Summary: "cmd 1", Status: "done"})
	chronoStep.AppendNarration(hitl.NarrationEntry{Kind: "reasoning", Text: "R2"})
	chronoStep.UpsertVisual(hitl.VisualPanel{ID: "v-1", Title: "Chart", Root: hitl.UINode{Type: "text", Text: "hi"}})
	chronoStep.AppendTool(hitl.ToolCard{CallID: "sh-2", ToolName: "shell", Summary: "cmd 2", Status: "done"})
	chronoStep.AppendNarration(hitl.NarrationEntry{Kind: "narration", Text: "Final update"})
	// In-place visual update must keep its original chronological slot between R2 and sh-2!
	chronoStep.UpsertVisual(hitl.VisualPanel{ID: "v-1", Title: "Chart v2", Root: hitl.UINode{Type: "text", Text: "updated"}})

	gotItems := appUI.collectOrderedStepItems(chronoStep)
	var gotKinds []string
	for _, it := range gotItems {
		gotKinds = append(gotKinds, it.kind)
	}
	wantKinds := []string{
		"reasoning#0",
		"tool:sh-1",
		"reasoning#1",
		"visual:v-1",
		"tool:sh-2",
		"narration#2",
	}
	if !reflect.DeepEqual(gotKinds, wantKinds) {
		t.Fatalf("expected chronological interleaving %v, got %v", wantKinds, gotKinds)
	}
}

func buildMinimalPNGHeader(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte("\x89PNG\r\n\x1a\n"))
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	var lenBytes [4]byte
	binary.BigEndian.PutUint32(lenBytes[:], uint32(len(ihdr)))
	buf.Write(lenBytes[:])
	crc := crc32.NewIEEE()
	chunkType := []byte("IHDR")
	buf.Write(chunkType)
	_, _ = crc.Write(chunkType)
	buf.Write(ihdr[:])
	_, _ = crc.Write(ihdr[:])
	var crcBytes [4]byte
	binary.BigEndian.PutUint32(crcBytes[:], crc.Sum32())
	buf.Write(crcBytes[:])
	return buf.Bytes()
}

func TestComposerEnterSubmitsAndShiftEnterInsertsNewline(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-enter-shift")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "m",
		MainEffort:     "low",
		ReviewerModel:  "r",
		ReviewerEffort: "low",
		Client:         noopClient{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	appUI := NewApp(eng)

	var ops op.Ops
	var router input.Router
	frame := func(focusComposer bool) {
		ops.Reset()
		gtx := layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1200, 800)),
		}
		if focusComposer {
			gtx.Execute(key.FocusCmd{Tag: &appUI.composer})
		}
		_ = appUI.layoutRoot(gtx)
		router.Frame(gtx.Ops)
	}

	// Focus composer and seed initial line at the end of the buffer.
	frame(true)
	frame(false)
	appUI.composer.Insert("line 1")

	// Shift+Enter must insert a newline without submitting.
	router.Queue(key.Event{Name: key.NameReturn, Modifiers: key.ModShift, State: key.Press})
	frame(false)
	appUI.composer.Insert("line 2")
	if got := appUI.composer.Text(); got != "line 1\nline 2" {
		t.Fatalf("expected Shift+Return to insert newline without submitting, got %q", got)
	}

	// Bare Enter must submit the multi-line message and clear the composer.
	router.Queue(key.Event{Name: key.NameReturn, State: key.Press})
	frame(false)
	waitForUI(t, appUI, func() bool { return !appUI.submitting })
	if got := appUI.composer.Text(); got != "" {
		t.Fatalf("expected bare Return to submit and clear composer, remaining=%q", got)
	}

	eng.WaitIdle(2 * time.Second)
	foundSubmitted := false
	for _, rec := range store.Records() {
		if rec.Kind == session.RecordItem && rec.Item != nil && rec.Item.Role == session.RoleUser {
			if rec.Item.TextContent() == "line 1\nline 2" {
				foundSubmitted = true
			}
		}
	}
	if !foundSubmitted {
		t.Fatal("expected multi-line message 'line 1\\nline 2' persisted on bare Return submit")
	}
}

func TestSmoothAutoFollowUpwardScrollDetachAndScrollToBottomButton(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-smooth-scroll")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "m",
		MainEffort:     "low",
		ReviewerModel:  "r",
		ReviewerEffort: "low",
		Client:         noopClient{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	appUI := NewApp(eng)

	b := hitl.NewBoard()
	b.StartTurn(1, "Stream long analysis")
	st := b.Step(1, "step-1")
	for i := 0; i < 36; i++ {
		st.AppendNarration(hitl.NarrationEntry{
			Kind: "narration",
			Text: fmt.Sprintf("Paragraph **#%d** with enough vertical height to overflow the Middle viewport cleanly.", i+1),
		})
	}
	appUI.mu.Lock()
	appUI.board = b
	appUI.mu.Unlock()

	var ops op.Ops
	var router input.Router
	simNow := time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC)
	stepFrame := func() {
		simNow = simNow.Add(16 * time.Millisecond)
		ops.Reset()
		gtx := layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Now:         simNow,
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1380, 860)),
		}
		_ = appUI.layoutRoot(gtx)
		router.Frame(gtx.Ops)
	}

	// Frame 1 starts at top (BeforeEnd == true while pinned to bottom).
	stepFrame()
	if !appUI.middle.attached {
		t.Fatal("expected middle.attached=true initially")
	}
	if !appUI.middle.list.Position.BeforeEnd {
		t.Fatal("expected 36 blocks to overflow 860px viewport on frame 1")
	}

	// Advance frames and verify smooth multi-frame glide converges cleanly to !BeforeEnd.
	framesToBottom := 0
	for i := 0; i < 80 && appUI.middle.list.Position.BeforeEnd; i++ {
		stepFrame()
		framesToBottom++
	}
	if appUI.middle.list.Position.BeforeEnd {
		t.Fatalf("expected smooth auto-follow to reach bottom within 80 frames, pos=%+v", appUI.middle.list.Position)
	}
	if framesToBottom < 2 {
		t.Fatalf("expected multi-frame smooth glide rather than single-frame snap, took %d frames", framesToBottom)
	}

	posBefore := appUI.middle.list.Position

	// Queue an intentional upward wheel scroll inside the Middle pane (X=600, Y=350).
	router.Queue(pointer.Event{
		Kind:     pointer.Scroll,
		Source:   pointer.Mouse,
		Position: f32.Pt(600, 350),
		Scroll:   f32.Pt(0, -320),
	})
	stepFrame()
	if appUI.middle.attached {
		t.Fatal("expected upward wheel scroll to detach the Middle pane immediately")
	}
	for i := 0; i < 60 && appUI.middle.wheelRemPx != 0; i++ {
		stepFrame()
	}
	if !appUI.middle.list.Position.BeforeEnd {
		t.Fatalf("expected upward wheel scroll to move viewport above bottom, pos=%+v", appUI.middle.list.Position)
	}
	// The glide covers the whole scroll, though it crosses into earlier
	// blocks. Every block it scrolled past was laid out, so its height is
	// known.
	posAfter := appUI.middle.list.Position
	moved := posBefore.Offset - posAfter.Offset
	for i := posAfter.First; i < posBefore.First; i++ {
		moved += appUI.middle.heights[i]
	}
	if moved != 320 {
		t.Fatalf("expected the upward scroll to move 320px, moved %dpx (from %+v to %+v)", moved, posBefore, posAfter)
	}

	// Appending new blocks while detached must NOT yank the user's scroll position to bottom.
	detachedFirst := appUI.middle.list.Position.First
	detachedOffset := appUI.middle.list.Position.Offset
	for i := 0; i < 5; i++ {
		st.AppendNarration(hitl.NarrationEntry{Kind: "narration", Text: "New streamed block while user reads history."})
	}
	for i := 0; i < 6; i++ {
		stepFrame()
	}
	if appUI.middle.attached || !appUI.middle.list.Position.BeforeEnd {
		t.Fatal("expected detached scroll state preserved when new blocks arrive")
	}
	if appUI.middle.list.Position.First != detachedFirst || appUI.middle.list.Position.Offset != detachedOffset {
		t.Fatalf("expected detached scroll offset unchanged (%d,%d), got (%d,%d)",
			detachedFirst, detachedOffset, appUI.middle.list.Position.First, appUI.middle.list.Position.Offset)
	}

	// Click the floating SE down-arrow button to re-attach and glide back to bottom.
	// Middle pane spans X in [0.22*1380, 0.76*1380] = [304, 1048], Middle list sits above composer;
	// trigger its button via Click() and verify re-attachment + smooth convergence to bottom.
	appUI.middle.toEndBtn.Click()
	for i := 0; i < 80; i++ {
		stepFrame()
		if appUI.middle.attached && !appUI.middle.list.Position.BeforeEnd {
			break
		}
	}
	if !appUI.middle.attached || appUI.middle.list.Position.BeforeEnd {
		t.Fatalf("expected down-arrow button click to re-attach and reach bottom, pinned=%v pos=%+v",
			appUI.middle.attached, appUI.middle.list.Position)
	}
}

func TestMarkdownParserAndNativePureGioRenderer(t *testing.T) {
	sample := strings.Join([]string{
		"Short answer: **inbound PQC is only enforceable at the nginx/OpenSSL layer — `Waitress` never terminates TLS.**",
		"",
		"## What the code *actually* does with TLS",
		"",
		"- **No Python file imports `ssl` or touches TLS.** Zero hits for `ssl_context`, `_preferred_kex`, or `after_request`.",
		"  - Nested detail with ***bold italic***, **bold *and italic***, *italic **and bold***, and ~~legacy TLS 1.0~~.",
		"- [x] Enforce TLS 1.3 + `X25519_MLKEM768`",
		"- [ ] Split `/acs/media` VHost",
		"",
		"1. Check [Gio documentation](https://gioui.org/doc/architecture_(overview))",
		"2. Multiply 2 * 3 * 4 without turning `3` italic, while _standalone underscore italic_ works.",
		"",
		"`design_docs/deployment.md` already has:",
		"```nginx",
		"ssl_protocols TLSv1.2 TLSv1.3;",
		"ssl_ecdh_curve X25519MLKEM768:SecP384r1MLKEM1024:X25519;",
		"```",
		"",
		"> **Note:** Hybrid ML-KEM is *preferred* by default.",
		"",
		"| Layer | Pipe in Code | Enforced? |",
		"| :--- | :---: | ---: |",
		"| nginx | `a | b` | **Yes** |",
		"| Python | `c \\| d` | No |",
		"",
		"---",
		"```go",
		"// Unclosed streaming fence must still render as a code block",
		"func streaming() {}",
	}, "\n")

	doc := parseMarkdown(sample)
	if len(doc.Blocks) < 9 {
		t.Fatalf("expected >= 9 parsed Markdown blocks, got %d: %+v", len(doc.Blocks), doc.Blocks)
	}

	// Verify intraword underscores in snake_case stay literal (not Italic) while _standalone_ is Italic.
	snakeSpans := parseInlineSpans("vars ssl_protocols and _preferred_kex vs _real italic_ and 2 * 3 * 4")
	foundItalic := false
	for _, sp := range snakeSpans {
		if strings.Contains(sp.Text, "ssl_protocols") && sp.Italic {
			t.Fatalf("intraword snake_case 'ssl_protocols' must not become italic: %+v", snakeSpans)
		}
		if strings.Contains(sp.Text, "2 * 3 * 4") && sp.Italic {
			t.Fatalf("arithmetic '2 * 3 * 4' must not become italic: %+v", snakeSpans)
		}
		if sp.Text == "real italic" && sp.Italic {
			foundItalic = true
		}
	}
	if !foundItalic {
		t.Fatalf("expected '_real italic_' parsed as Italic, got %+v", snakeSpans)
	}

	// Verify nested **bold *and italic*** and `code` inside **bold**.
	nested := parseInlineSpans("**bold `code` and *both***")
	if len(nested) != 4 ||
		!(nested[0].Bold && !nested[0].Code && !nested[0].Italic) ||
		!(nested[1].Bold && nested[1].Code) ||
		!(nested[3].Bold && nested[3].Italic && nested[3].Text == "both") {
		t.Fatalf("unexpected nested inline spans: %+v", nested)
	}

	// Verify GFM pipe table preserved `a | b` inside backticks without splitting the cell.
	var tbl *mdBlock
	for i := range doc.Blocks {
		if doc.Blocks[i].Kind == mdBlockTable {
			tbl = &doc.Blocks[i]
			break
		}
	}
	if tbl == nil || len(tbl.TableHead) != 3 || len(tbl.TableRows) != 2 {
		t.Fatalf("expected 3-col x 2-row GFM table, got %+v", tbl)
	}
	if len(tbl.TableRows[0]) != 3 || len(tbl.TableRows[0][1]) != 1 || !tbl.TableRows[0][1][0].Code || tbl.TableRows[0][1][0].Text != "a | b" {
		t.Fatalf("expected backtick pipe cell `a | b` intact, got %+v", tbl.TableRows[0])
	}

	// Render across wide, narrow, and ultra-narrow widths to verify layout stability and AST cache reuse.
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-md")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "m",
		MainEffort:     "low",
		ReviewerModel:  "r",
		ReviewerEffort: "low",
		Client:         noopClient{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	appUI := NewApp(eng)

	var ops op.Ops
	var router input.Router
	prevHeight := 0
	for _, width := range []int{900, 220, 12} {
		ops.Reset()
		gtx := layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Metric:      unit.Metric{PxPerDp: 2, PxPerSp: 2},
			Constraints: layout.Constraints{Max: image.Pt(width, 10_000)},
		}
		dims := appUI.layoutMarkdown(gtx, "test:md:1", sample, defaultMDTheme())
		if dims.Size.X <= 0 || dims.Size.X > width || (dims.Size.Y <= prevHeight && dims.Size.Y < 10_000) {
			t.Fatalf("Markdown at width=%d should fit the width and wrap taller than %dpx at the previous width, got %v", width, prevHeight, dims.Size)
		}
		prevHeight = dims.Size.Y
	}
	if _, cached := appUI.mdCache["test:md:1"]; !cached {
		t.Fatal("expected parsed Markdown AST cached under key 'test:md:1'")
	}

	// Verify multi-span line shaping wraps strictly on UAX#14 word boundaries
	// (never splitting ordinary words mid-word on line 1) while stripping leading
	// fence indentation and ignoring 4-space-indented inner fences.
	wrapGtx := layout.Context{
		Ops:         &ops,
		Source:      router.Source(),
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Constraints{Max: image.Pt(180, 1000)},
	}
	prose := "alpha bravo charlie delta echo foxtrot golf hotel"
	ops.Reset()
	_, fitRunes := appUI.shapeSingleLineSpan(wrapGtx, mdSpan{Text: prose}, unit.Sp(16), uiPalette.Text, 180, 0, true)
	if fitRunes <= 0 || fitRunes >= len(prose) {
		t.Fatalf("expected partial line fit on prose, got fitRunes=%d of %d", fitRunes, len(prose))
	}
	cutPrefix := prose[:runeIndexToByteOffset(prose, fitRunes)]
	if !strings.HasSuffix(cutPrefix, " ") {
		t.Fatalf("expected wrapped line break strictly at word boundary (ending in space), got mid-word split %q", cutPrefix)
	}

	indentedFence := "  ```go\n  x := 1\n      ```\n  return x\n  ```"
	fencedDoc := parseMarkdown(indentedFence)
	if len(fencedDoc.Blocks) != 1 || fencedDoc.Blocks[0].Kind != mdBlockCode {
		t.Fatalf("expected single fenced code block, got %+v", fencedDoc.Blocks)
	}
	if want := "x := 1\n    ```\nreturn x"; fencedDoc.Blocks[0].CodeText != want {
		t.Fatalf("expected stripped fence indent and inner 6-col fence preserved, got %q want %q", fencedDoc.Blocks[0].CodeText, want)
	}
}

func TestBottomBarRollingTPSAndFileDropURIValidation(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-ui-tps-drop")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		WorkspaceDir:   workDir,
		HarnessDir:     harnessDir,
		MainModel:      "m",
		MainEffort:     "high",
		ReviewerModel:  "r",
		ReviewerEffort: "low",
		Client:         noopClient{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	appUI := NewApp(eng)

	// The engine publishes its rolling-window TPS in each telemetry event; the
	// bar must show the latest window value (rising or falling), not a peak
	// or cumulative figure.
	var ops op.Ops
	var router input.Router
	for _, tc := range []struct {
		tps  float64
		want string
	}{
		{0, "— TPS"},
		{123.4, "123 TPS"},
		{87.6, "88 TPS"},
		{0.2, "— TPS"},
	} {
		appUI.handleEngineEvent(engine.Event{Kind: engine.EventTelemetry, Telemetry: &engine.Telemetry{
			MainModel:          "deepseek/deepseek-v4.1",
			MainEffort:         "high",
			ReviewerModel:      "openai/gpt-5-mini",
			ReviewerEffort:     "low",
			TokensPerSec:       tc.tps,
			CurrentInputTokens: 24_500,
		}})
		ops.Reset()
		gtx := layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1380, 860)),
		}
		dims := appUI.layoutRoot(gtx)
		if dims.Size.X != 1380 || dims.Size.Y != 860 {
			t.Fatalf("unexpected root dimensions for tps=%v: %v", tc.tps, dims.Size)
		}
		router.Frame(gtx.Ops)
		stats := ""
		for _, l := range renderedLabels(&router) {
			if strings.Contains(l, "ctx 24.5k / 400k") {
				stats = l
			}
		}
		if !strings.HasPrefix(stats, tc.want+"  •  ctx 24.5k / 400k") {
			t.Fatalf("tps=%v: expected bottom bar stats to start with %q, got %q", tc.tps, tc.want, stats)
		}
	}

	// Verify file:// URI drop accepts regular workspace PNGs (including literal "%20" in filename
	// and file://localhost/... authority) without double-unescaping, and rejects ~/.ace_harness files.
	validPath := filepath.Join(workDir, "drop 100%20zoom.png")
	if err := os.WriteFile(validPath, encodePNG(t, 4, 3), 0o600); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(harnessDir, config.ConfigFileName)
	if err := os.WriteFile(secretPath, []byte(`{"api_key":"sk-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	toFileURI := func(host, p string) string {
		slashed := filepath.ToSlash(p)
		if runtime.GOOS == "windows" && len(slashed) >= 2 && slashed[1] == ':' {
			slashed = "/" + slashed
		}
		u := url.URL{Scheme: "file", Host: host, Path: slashed}
		return u.String()
	}

	uriList := toFileURI("localhost", validPath) + "\r\n" + toFileURI("", secretPath) + "\r\n"
	appUI.handleComposerFileDrop(io.NopCloser(strings.NewReader(uriList)))
	waitForAttachments(t, appUI)

	appUI.mu.Lock()
	gotCount := len(appUI.pendingAttachments)
	gotName := ""
	if gotCount > 0 {
		gotName = appUI.pendingAttachments[0].Filename
	}
	gotErrs := append([]string(nil), appUI.attachErrs...)
	appUI.mu.Unlock()

	if gotCount != 1 || gotName != "drop 100%20zoom.png" {
		t.Fatalf("expected valid workspace PNG with literal '%%20' attached intact, got count=%d name=%q", gotCount, gotName)
	}
	if len(gotErrs) != 1 || !strings.HasPrefix(gotErrs[0], config.ConfigFileName+": ") || !strings.Contains(gotErrs[0], "prohibited") {
		t.Fatalf("expected protected ~/.ace_harness drop rejected with a prohibited error naming the file, got %q", gotErrs)
	}
}

func TestTruncateRunes(t *testing.T) {
	for _, tc := range []struct {
		in   string
		max  int
		want string
	}{
		{"", 5, ""},
		{"  \n ", 5, ""},
		{"short", 5, "short"},
		{" a\n\tb  ", 5, "a b"},
		{"longer", 5, "longe..."},
		{"four five", 4, "four..."},
		{"four five", 5, "four ..."},
		{"four  ", 4, "four"},
		{"çé世界!", 4, "çé世界..."},
	} {
		if got := truncateRunes(tc.in, tc.max); got != tc.want {
			t.Errorf("truncateRunes(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
		}
	}
}

func TestPanickingImageDecoderFailsOnlyThePreview(t *testing.T) {
	res := loadPreview(func() decodedPreview { panic("index out of range") })
	if res.err == nil || !strings.Contains(res.err.Error(), "index out of range") {
		t.Fatalf("expected a failed preview, got %+v", res)
	}
}
