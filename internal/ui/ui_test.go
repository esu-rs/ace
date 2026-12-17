package ui

import (
	"context"
	"image"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/esu-rs/ace/internal/config"
	"github.com/esu-rs/ace/internal/engine"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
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
func (noopClient) SetTLSDowngradePolicy(provider.TLSDowngradePolicy) {}
func (noopClient) LastTLSStatus() provider.TLSStatus {
	return provider.TLSStatus{Version: 0x0304, VersionName: "TLS 1.3", CurveName: "X25519MLKEM768", PQCVerified: true}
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
	appUI.toolExpanded["c1"] = true
	sv := appUI.spillView("c1")
	appUI.loadSpillPage(sv, "c1", 1)
	if !sv.active || sv.totalLines != 3 {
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

	// Verify attachment reader helper + composer chip rendering.
	part, err := readAttachmentFromReader(namedReadCloser{ReadCloser: io.NopCloser(strings.NewReader("fake-png-bytes")), name: "/tmp/shot.png"})
	if err != nil || part.Kind != session.PartImage || part.MIMEType != "image/png" || part.Filename != "shot.png" {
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
	stepKey := "step:1:step-2:tradeoff-1"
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
	frame := func() {
		ops.Reset()
		gtx := layout.Context{
			Ops:         &ops,
			Source:      router.Source(),
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1200, 800)),
		}
		_ = appUI.layoutRoot(gtx)
		router.Frame(gtx.Ops)
	}

	// Frame 1 registers key filters and focuses composer.
	frame()
	router.Queue(key.Event{Name: key.NameReturn, Modifiers: key.ModCtrl, State: key.Press})
	// Frame 2 dispatches Ctrl+Return and clears composer upon submission.
	frame()
	if appUI.composer.Text() != "" {
		t.Fatalf("expected Ctrl+Return to submit and clear composer, remaining=%q", appUI.composer.Text())
	}
	eng.Cancel()
	eng.WaitIdle(2_000_000_000)
}

type namedReadCloser struct {
	io.ReadCloser
	name string
}

func (n namedReadCloser) Name() string { return n.name }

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
	_ = fillRoundedCard(gtx, darkPalette.Card, darkPalette.Border, unit.Dp(8), unit.Dp(10), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				d := material.Slider(appUI.th, &sl).Layout(gtx)
				sliderWidth = d.Size.X
				return d
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				d := fillRoundedCard(gtx, darkPalette.Bg, darkPalette.Border, unit.Dp(6), unit.Dp(6), func(gtx layout.Context) layout.Dimensions {
					return material.Editor(appUI.th, &ed, "").Layout(gtx)
				})
				editorWidth = d.Size.X
				return d
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				d := drawActionButton(gtx, appUI.th, &btn, "Submit", darkPalette.Bg, darkPalette.Good)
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

	// 4. Composer file attachment validation must block ~/.ace_harness files and route SVG to PartFile.
	cfgPath := filepath.Join(harnessDir, config.ConfigFileName)
	if err := os.WriteFile(cfgPath, []byte(`{"api_key":"sk-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fSecret, err := os.Open(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fSecret.Close()
	if _, err := appUI.readValidatedAttachment(fSecret); err == nil {
		t.Fatal("expected readValidatedAttachment to reject ~/.ace_harness/config.json")
	}
	svgPart, err := readAttachmentFromReader(namedReadCloser{
		ReadCloser: io.NopCloser(strings.NewReader(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)),
		name:       "diagram.svg",
	})
	if err != nil || svgPart.Kind != session.PartFile || svgPart.MIMEType != "image/svg+xml" {
		t.Fatalf("expected SVG routed to PartFile with image/svg+xml, got %+v err=%v", svgPart, err)
	}
}
