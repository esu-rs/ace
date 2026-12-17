package hitl

import (
	"math"
	"testing"
)

func TestBoardStepFlipSnapshotsAndTurnReset(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "Implement parser")

	flipped, err := b.ApplyUpdate(BoardUpdate{
		Tasks: []TaskItem{
			{ID: "s1", Title: "Read code", Status: TaskDone},
			{ID: "s2", Title: "Write parser", Status: TaskActive},
		},
		ActiveStepID: "s2",
		UpsertThoughts: []CarriedThought{
			{ID: "t1", Kind: ThoughtAssumption, Text: "Input is UTF-8", Status: ThoughtOpen},
		},
	})
	if err != nil || !flipped {
		t.Fatalf("expected step flip, flipped=%v err=%v", flipped, err)
	}
	if b.ActiveStepID != "s2" {
		t.Fatalf("expected active step s2, got %s", b.ActiveStepID)
	}
	tb := b.CurrentTurn()
	if tb.Tasks[len(tb.Tasks)-1].ID != FinishedStepID {
		t.Fatal("Finished must always remain at the bottom of the task list")
	}

	// Update thoughts on s2, then advance to Finished.
	_, err = b.ApplyUpdate(BoardUpdate{
		UpsertThoughts: []CarriedThought{
			{ID: "t1", Kind: ThoughtAssumption, Text: "Input is UTF-8", Status: ThoughtResolved},
			{ID: "t2", Kind: ThoughtLead, Text: "Check edge cases", Status: ThoughtOpen},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	b.MarkTurnFinished("Parser implemented.", &QuizSpec{
		Title: "Quick check",
		Questions: []QuizQuestion{
			{ID: "q1", Prompt: "Why?", Options: []Option{{ID: "a", Label: "A"}}, CorrectID: "a", Explanation: "Because."},
		},
	})

	// Start turn 2: live Right pane must clear, while turn 1 snapshots preserve historical thoughts.
	b.StartTurn(2, "Add benchmarks")
	if len(b.LiveThoughts) != 0 {
		t.Fatalf("expected live thoughts cleared on new request, got %+v", b.LiveThoughts)
	}
	fin1 := b.Step(1, FinishedStepID)
	if fin1 == nil || len(fin1.ThoughtsSnapshot) != 2 || fin1.FinishedSummary != "Parser implemented." {
		t.Fatalf("historical snapshot lost: %+v", fin1)
	}
}

func TestExprEvaluatorAndTemplateInterpolation(t *testing.T) {
	state := map[string]any{
		"batch_size": 64.0,
		"cache_mb":   256.0,
		"async":      true,
	}
	computed := map[string]string{
		"latency_ms": "round(120 / sqrt(batch_size) + (async ? 4 : 15))",
		"memory_gb":  "fmt(2, cache_mb / 1024)",
		"tier":       `latency_ms < 25 ? "fast" : "slow"`,
	}
	env := EvalComputed(state, computed)
	lat, err := EvalNumber("latency_ms", env)
	if err != nil || math.Abs(lat-19) > 1e-6 {
		t.Fatalf("expected latency_ms=19, got %v err=%v", lat, err)
	}
	txt := InterpolateTemplate("Latency: {{latency_ms}}ms ({{tier}}), RAM: {{memory_gb}} GB", env)
	if txt != "Latency: 19ms (fast), RAM: 0.25 GB" {
		t.Fatalf("unexpected interpolated text: %q", txt)
	}
}

func TestComputeGraphLayoutHandlesCyclesAndDirections(t *testing.T) {
	spec := &GraphSpec{
		Direction: "TB",
		Nodes: []GraphNode{
			{ID: "a", Label: "Start"},
			{ID: "b", Label: "Review"},
			{ID: "c", Label: "Execute"},
		},
		Edges: []GraphEdge{
			{From: "a", To: "b"},
			{From: "b", To: "c"},
			{From: "c", To: "a", Label: "retry"},
			{From: "b", To: "b", Label: "self"},
		},
	}
	lay := ComputeGraphLayout(spec)
	if len(lay.Nodes) != 3 || len(lay.Edges) != 4 {
		t.Fatalf("unexpected layout counts: nodes=%d edges=%d", len(lay.Nodes), len(lay.Edges))
	}
	if lay.Nodes[0].Rank != 0 || lay.Nodes[1].Rank != 1 || lay.Nodes[2].Rank != 2 {
		t.Fatalf("unexpected ranks: %+v", lay.Nodes)
	}
	if !lay.Edges[2].IsBackEdge || !lay.Edges[3].IsBackEdge {
		t.Fatalf("expected cycle and self-loop marked as back-edges: %+v", lay.Edges)
	}
	if lay.Width <= 0 || lay.Height <= 0 {
		t.Fatalf("invalid canvas bounds: %vx%v", lay.Width, lay.Height)
	}
}

func TestValidateVisualPanelBounds(t *testing.T) {
	valid := &VisualPanel{
		Title: "Tradeoff Explorer",
		Root: UINode{
			Type: "vstack",
			Children: []UINode{
				{Type: "slider", Label: "Threads", Bind: "threads", Min: 1, Max: 16, Step: 1},
				{Type: "plot", Plot: &PlotSpec{
					XMin: 1, XMax: 16,
					Series: []PlotSeries{{Name: "Throughput", Formula: "x * 10", Samples: 32}},
				}},
			},
		},
	}
	if err := ValidateVisualPanel(valid); err != nil {
		t.Fatalf("expected valid panel, got %v", err)
	}

	invalid := &VisualPanel{
		Title: "Bad",
		Root:  UINode{Type: "bogus_widget"},
	}
	if err := ValidateVisualPanel(invalid); err == nil {
		t.Fatal("expected error for unsupported node type")
	}
}

func TestBoardCloneAndPlaceholderRehoming(t *testing.T) {
	b := NewBoard()
	b.StartTurn(1, "Refactor")
	// Record early narration and tool activity on initial placeholder step-1 before update_board.
	if st1 := b.ActiveStep(); st1 != nil {
		st1.Narrations = append(st1.Narrations, NarrationEntry{Kind: "narration", Text: "Baseline probe output."})
		st1.Tools = append(st1.Tools, ToolCard{CallID: "c-probe", ToolName: "shell", Summary: "git status", Status: "done"})
	}
	// Replace initial placeholder step-1 with custom IDs without explicit ActiveStepID.
	_, err := b.ApplyUpdate(BoardUpdate{
		Tasks: []TaskItem{
			{ID: "audit", Title: "Audit", Status: TaskPending},
			{ID: "patch", Title: "Patch", Status: TaskPending},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.ActiveStepID != "audit" {
		t.Fatalf("expected ActiveStepID re-homed to audit, got %q", b.ActiveStepID)
	}
	auditStep := b.Step(1, "audit")
	if auditStep == nil || auditStep.Status != TaskActive || b.CurrentTurn().Tasks[0].Status != TaskActive {
		t.Fatalf("expected re-homed step promoted to TaskActive, got step=%+v task=%+v", auditStep, b.CurrentTurn().Tasks[0])
	}
	if len(auditStep.Narrations) != 1 || len(auditStep.Tools) != 1 {
		t.Fatalf("expected initial step-1 narration and tool card migrated onto re-homed step, got %+v", auditStep)
	}

	cp := b.Clone()
	cp.ActiveStepID = "patch"
	cp.Turns[0].Tasks[0].Title = "Mutated"
	if b.ActiveStepID != "audit" || b.Turns[0].Tasks[0].Title != "Audit" {
		t.Fatal("Board.Clone did not isolate mutations from original")
	}

	// Unary +, scientific notation, and uncomparable slice state in EvalComputed (must not panic).
	v, err := EvalNumber("+42 + (-2) + 1e2 * 1e-1", nil)
	if err != nil || v != 50 {
		t.Fatalf("expected evaluation = 50, got %v err=%v", v, err)
	}
	env := EvalComputed(map[string]any{"tags": []any{"a", "b"}}, map[string]string{"alias": "tags"})
	if env["alias"] == nil {
		t.Fatalf("expected slice variable evaluated without panic, got %+v", env)
	}

	// Quiz validation must reject mismatched correct_id.
	badQuiz := &QuizSpec{
		Title: "Check",
		Questions: []QuizQuestion{
			{ID: "q1", Prompt: "Pick", Options: []Option{{ID: "a", Label: "A"}}, CorrectID: "nonexistent"},
		},
	}
	if err := ValidateQuizSpec(badQuiz); err == nil {
		t.Fatal("expected ValidateQuizSpec to reject correct_id not matching any option")
	}
}

func TestExprPrecedenceEqualityValidationAndBoardAtomicity(t *testing.T) {
	// 1. Unary minus vs exponentiation precedence: -x^2 == -(x^2), 2^-3 == 0.125, and ** alias.
	if v, err := EvalNumber("-2^2", nil); err != nil || v != -4 {
		t.Fatalf("expected -2^2 == -4, got %v err=%v", v, err)
	}
	if v, err := EvalNumber("-x**2 + 10", map[string]any{"x": 3.0}); err != nil || v != 1 {
		t.Fatalf("expected -x**2 + 10 at x=3 to equal 1, got %v err=%v", v, err)
	}
	if v, err := EvalNumber("2^-3", nil); err != nil || math.Abs(v-0.125) > 1e-9 {
		t.Fatalf("expected 2^-3 == 0.125, got %v err=%v", v, err)
	}

	// 2. Strict type-respecting equality and comparison precedence (flag == x > 0).
	if eq, err := EvalExpr(`"01" == "1"`, nil); err != nil || eq != false {
		t.Fatalf("expected distinct numeric-looking strings not equal, got %v err=%v", eq, err)
	}
	if eq, err := EvalExpr(`true == 1`, nil); err != nil || eq != false {
		t.Fatalf("expected bool != number, got %v err=%v", eq, err)
	}
	if eq, err := EvalExpr(`1e-10 == 0`, nil); err != nil || eq != false {
		t.Fatalf("expected 1e-10 != 0, got %v err=%v", eq, err)
	}
	if eq, err := EvalExpr(`flag == x > 0`, map[string]any{"flag": true, "x": 5.0}); err != nil || eq != true {
		t.Fatalf("expected flag == (x > 0) to evaluate true, got %v err=%v", eq, err)
	}

	// 3. Tool-time ValidateExpr and ValidateVisualPanel checks (invalid builtin, missing bind, bad graph edge, extreme canvas).
	if err := ValidateExpr("unknown_fn(x)"); err == nil {
		t.Fatal("expected ValidateExpr to reject unknown function")
	}
	if err := ValidateVisualPanel(&VisualPanel{
		Title: "Missing bind",
		Root:  UINode{Type: "slider", Min: 0, Max: 10},
	}); err == nil {
		t.Fatal("expected slider without bind to fail validation")
	}
	if err := ValidateVisualPanel(&VisualPanel{
		Title: "Dangling graph edge",
		Root: UINode{
			Type: "graph",
			Graph: &GraphSpec{
				Direction: "TD",
				Nodes:     []GraphNode{{ID: "n1", Label: "N1"}},
				Edges:     []GraphEdge{{From: "n1", To: "missing"}},
			},
		},
	}); err == nil {
		t.Fatal("expected graph edge referencing unknown node to fail validation")
	}
	if err := ValidateVisualPanel(&VisualPanel{
		Title: "Huge canvas",
		Root:  UINode{Type: "canvas", Canvas: &CanvasSpec{Width: 1e100, Height: 200}},
	}); err == nil {
		t.Fatal("expected oversized canvas width to fail validation")
	}
	if err := ValidateDecisionSpec(&DecisionSpec{
		Title: "Bad default",
		Questions: []DecisionQuestion{
			{ID: "q1", Prompt: "Pick", Kind: "multi_choice", Default: []any{"ghost"}, Options: []Option{{ID: "a", Label: "A"}}},
		},
	}); err == nil {
		t.Fatal("expected multi_choice phantom default option to fail validation")
	}

	// 4. Board.ApplyUpdate atomicity, placeholder migration to explicit active step, orphan purge, and "Finished" case-insensitivity.
	b := NewBoard()
	b.StartTurn(1, "Test atomicity")
	b.ActiveStep().Narrations = append(b.ActiveStep().Narrations, NarrationEntry{Kind: "narration", Text: "early probe"})

	// Invalid FinishedQuiz must fail atomically without mutating Tasks or ActiveStepID.
	_, err := b.ApplyUpdate(BoardUpdate{
		Tasks:        []TaskItem{{ID: "custom-1", Title: "Custom", Status: TaskActive}},
		ActiveStepID: "custom-1",
		FinishedQuiz: &QuizSpec{Title: ""}, // invalid empty title
	})
	if err == nil {
		t.Fatal("expected invalid FinishedQuiz to fail ApplyUpdate")
	}
	if b.ActiveStepID != "step-1" || len(b.ActiveStep().Narrations) != 1 {
		t.Fatalf("failed ApplyUpdate partially mutated board: active=%q step=%+v", b.ActiveStepID, b.ActiveStep())
	}

	// Replacing step-1 with [pending s1, active s2] must migrate early work to active s2 (not pending s1).
	if _, err := b.ApplyUpdate(BoardUpdate{
		Tasks: []TaskItem{
			{ID: "s1", Title: "Pending prep", Status: TaskPending},
			{ID: "s2", Title: "Active work", Status: TaskActive},
			{ID: "s3", Title: "Drop later", Status: TaskPending},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if b.ActiveStepID != "s2" || len(b.Step(1, "s2").Narrations) != 1 || len(b.Step(1, "s1").Narrations) != 0 {
		t.Fatalf("expected early narration migrated to active s2, s1=%+v s2=%+v", b.Step(1, "s1"), b.Step(1, "s2"))
	}

	// Removing pending s3 must purge it from tb.Steps so a later ActiveStepID: "s3" is rejected.
	if _, err := b.ApplyUpdate(BoardUpdate{
		Tasks: []TaskItem{
			{ID: "s1", Title: "Pending prep", Status: TaskPending},
			{ID: "s2", Title: "Active work", Status: TaskActive},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: "s3"}); err == nil {
		t.Fatal("expected removed ghost step s3 to be rejected as ActiveStepID")
	}

	// Case-insensitive ActiveStepID: "Finished" must transition to FinishedStepID.
	if _, err := b.ApplyUpdate(BoardUpdate{ActiveStepID: "Finished", FinishedSummary: "All set."}); err != nil {
		t.Fatalf("expected case-insensitive Finished transition, got %v", err)
	}
	if b.ActiveStepID != FinishedStepID || b.Step(1, FinishedStepID).FinishedSummary != "All set." {
		t.Fatalf("expected ActiveStepID=finished with summary, got active=%q step=%+v", b.ActiveStepID, b.Step(1, FinishedStepID))
	}

	// Recursive deep-copy isolation on nested slices/maps inside CloneAnyMap.
	nested := map[string]any{"arr": []any{map[string]any{"k": "orig"}}}
	clonedMap := CloneAnyMap(nested)
	clonedMap["arr"].([]any)[0].(map[string]any)["k"] = "mutated"
	if nested["arr"].([]any)[0].(map[string]any)["k"] != "orig" {
		t.Fatal("CloneAnyMap failed to deep-clone nested map inside []any")
	}

	// Reject invalid task/thought enum values atomically without mutating Board.
	if _, err := b.ApplyUpdate(BoardUpdate{
		Tasks: []TaskItem{{ID: "step-2", Title: "Bad status", Status: "in_progress"}},
	}); err == nil {
		t.Fatal("expected invalid task status 'in_progress' to be rejected")
	}
	if _, err := b.ApplyUpdate(BoardUpdate{
		UpsertThoughts: []CarriedThought{{ID: "th-bad", Kind: "note", Text: "Bad kind", Status: ThoughtOpen}},
	}); err == nil {
		t.Fatal("expected invalid thought kind 'note' to be rejected")
	}
}
