package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/config"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

type mockEngineProvider struct {
	mu           sync.Mutex
	mainSteps    [][]session.Item
	mainIdx      int
	revDecisions []string
	revIdx       int
}

func (m *mockEngineProvider) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ch := make(chan provider.StreamEvent, 16)
	// Reviewer call has JSONSchema set.
	if req.JSONSchema != nil && req.JSONSchema.Name == "ace_command_review" {
		resp := `{"verdict":"allow","reason":"safe read-only check","suggested_fix":""}`
		if m.revIdx < len(m.revDecisions) {
			resp = m.revDecisions[m.revIdx]
		}
		m.revIdx++
		ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: resp}
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 200, OutputTokens: 20, CostUSD: 0.0002}}
		close(ch)
		return ch, nil
	}

	// A compaction plan request, which this unusable reply fails, or the full
	// summary request that follows (ToolChoice == "none").
	if isPlanRequest(req) || req.ToolChoice == "none" {
		summary := "Compacted summary of prior context."
		msg := session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleAssistant,
			Parts: []session.ContentPart{{Kind: session.PartText, Text: summary}},
		}
		ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: summary}
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &msg}
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 300, OutputTokens: 25, CostUSD: 0.0003}}
		close(ch)
		return ch, nil
	}

	var items []session.Item
	if m.mainIdx < len(m.mainSteps) {
		items = m.mainSteps[m.mainIdx]
	}
	m.mainIdx++

	for _, it := range items {
		cp := it
		if cp.Kind == session.KindMessage {
			ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: cp.TextContent()}
		}
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &cp}
	}
	ch <- provider.StreamEvent{
		Type:  provider.EventCompleted,
		Usage: &provider.Usage{InputTokens: 1500, CachedTokens: 1000, OutputTokens: 120, CostUSD: 0.002},
	}
	close(ch)
	return ch, nil
}

func (m *mockEngineProvider) ProbeInputTokens(ctx context.Context, req provider.Request) (provider.Usage, error) {
	return provider.Usage{InputTokens: 5000, OutputTokens: 2}, nil
}

func (m *mockEngineProvider) LastTLSStatus() provider.TLSStatus {
	return provider.TLSStatus{VersionName: "TLS 1.3", CurveName: "X25519MLKEM768", CipherName: "TLS_AES_256_GCM_SHA384"}
}

func TestEngineFullHITLPreDecisionQAAndWallClockExclusion(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-e2e-1")
	if err != nil {
		t.Fatal(err)
	}

	echoCmd := `Write-Output "ace-shell-ok"`
	if runtime.GOOS != "windows" {
		echoCmd = `echo "ace-shell-ok"`
	}
	shellArgs, _ := json.Marshal(map[string]any{"command": echoCmd})

	boardInitArgs, _ := json.Marshal(hitl.BoardUpdate{
		Tasks: []hitl.TaskItem{
			{ID: "step-1", Title: "Probe shell", Status: hitl.TaskActive},
			{ID: "step-2", Title: "Decide strategy", Status: hitl.TaskPending},
		},
		ActiveStepID: "step-1",
		UpsertThoughts: []hitl.CarriedThought{
			{ID: "th-1", Kind: hitl.ThoughtQuestion, Text: "Which tradeoff?", Status: hitl.ThoughtOpen},
		},
	})
	decisionArgs, _ := json.Marshal(hitl.DecisionSpec{
		Title:   "Pick caching mode",
		Context: "Choose speed vs. memory.",
		Questions: []hitl.DecisionQuestion{
			{ID: "mode", Prompt: "Mode?", Kind: "single_choice", Options: []hitl.Option{
				{ID: "fast", Label: "Fast"},
				{ID: "lean", Label: "Lean"},
			}},
		},
	})
	boardFinishArgs, _ := json.Marshal(hitl.BoardUpdate{
		ActiveStepID:    hitl.FinishedStepID,
		FinishedSummary: "Completed with Fast mode.",
		FinishedQuiz: &hitl.QuizSpec{
			Title: "Check understanding",
			Questions: []hitl.QuizQuestion{
				{ID: "q1", Prompt: "What ran?", Options: []hitl.Option{{ID: "a", Label: "shell"}}, CorrectID: "a", Explanation: "Confirmed."},
			},
		},
	})

	mp := &mockEngineProvider{
		mainSteps: [][]session.Item{
			// Step 1: update_board + narrated update + shell command
			{
				{Kind: session.KindMessage, Role: session.RoleAssistant, Phase: "commentary", Parts: []session.ContentPart{{Kind: session.PartText, Text: "Probing shell now."}}},
				{Kind: session.KindToolCall, CallID: "c-board", ToolName: "update_board", Arguments: string(boardInitArgs)},
				{Kind: session.KindToolCall, CallID: "c-shell", ToolName: "shell", Arguments: string(shellArgs)},
			},
			// Step 2: call decision_prompt (user will ask a clarifying question first!)
			{
				{Kind: session.KindToolCall, CallID: "c-dec-1", ToolName: "decision_prompt", Arguments: string(decisionArgs)},
			},
			// Step 3: answer clarification and re-present decision_prompt (user will commit!)
			{
				{Kind: session.KindMessage, Role: session.RoleAssistant, Phase: "commentary", Parts: []session.ContentPart{{Kind: session.PartText, Text: "Fast uses ~20 MB extra RAM."}}},
				{Kind: session.KindToolCall, CallID: "c-dec-2", ToolName: "decision_prompt", Arguments: string(decisionArgs)},
			},
			// Step 4: mark Finished + final answer
			{
				{Kind: session.KindToolCall, CallID: "c-fin", ToolName: "update_board", Arguments: string(boardFinishArgs)},
				{Kind: session.KindMessage, Role: session.RoleAssistant, Phase: "final_answer", Parts: []session.ContentPart{{Kind: session.PartText, Text: "All done."}}},
			},
		},
	}

	eng, err := New(Config{
		WorkspaceDir:   workDir,
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "high",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         mp,
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}

	events := eng.Subscribe()
	totalStart := time.Now()
	if err := eng.SubmitUserInput("Run check and decide", nil); err != nil {
		t.Fatal(err)
	}

	var humanBlocked time.Duration
	var sawPopulatedAnswer bool
	done := false
	timeout := time.After(15 * time.Second)
	for !done {
		select {
		case ev := <-events:
			switch ev.Kind {
			case EventDecisionRequested:
				if ev.Decision.CallID == "c-dec-1" {
					// Simulate human taking 350ms to ask a pre-decision question.
					tWait := time.Now()
					time.Sleep(350 * time.Millisecond)
					humanBlocked += time.Since(tWait)
					eng.AskDecisionClarification(ev.Decision.CallSeq, "How much RAM does Fast use?", map[string]any{"mode": "fast"})
				} else if ev.Decision.CallID == "c-dec-2" {
					if len(ev.Decision.QA) == 1 && strings.Contains(ev.Decision.QA[0].Answer, "20 MB") {
						sawPopulatedAnswer = true
					}
					eng.SubmitDecision(ev.Decision.CallSeq, map[string]any{"mode": "fast"}, "Go with fast.")
				}
			case EventTurnFinished:
				done = true
			case EventError:
				t.Fatalf("unexpected engine error: %v", ev.Err)
			}
		case <-timeout:
			t.Fatal("timed out waiting for turn completion")
		}
	}

	totalElapsed := time.Since(totalStart)
	board, tel, _, _ := eng.Snapshot()
	if !sawPopulatedAnswer {
		t.Fatal("expected pre-decision Q&A answer to be populated on re-presented DecisionCard")
	}
	if tel.WallClockTime >= totalElapsed-200*time.Millisecond {
		t.Fatalf("expected WallClockTime (%v) to exclude human wait (%v) from totalElapsed (%v)", tel.WallClockTime, humanBlocked, totalElapsed)
	}
	fin := board.Step(1, hitl.FinishedStepID)
	if fin == nil || fin.Status != hitl.TaskDone || fin.FinishedSummary != "Completed with Fast mode." || fin.FinishedQuiz == nil {
		t.Fatalf("expected finished step marked TaskDone with summary and quiz, got: %+v", fin)
	}
	st1 := board.Step(1, "step-1")
	if st1 == nil || len(st1.Tools) != 1 || !strings.HasPrefix(st1.Tools[0].Output, "exit_code: 0") {
		t.Fatalf("expected shell ToolCard output finalized to FormattedText with exit_code header, got %+v", st1)
	}
	if len(st1.Decisions) != 1 || !st1.Decisions[0].Submitted {
		t.Fatalf("expected Q&A re-presentation to update DecisionCard in place (len=1, submitted=true), got %+v", st1.Decisions)
	}
	if tel.TotalCostUSD <= 0 {
		t.Fatalf("expected non-zero cost telemetry, got %+v", tel)
	}
	// Verify every tool call in the lossless store has a paired tool result.
	calls := make(map[string]bool)
	for _, r := range store.Records() {
		if r.Kind == session.RecordItem && r.Item != nil {
			if r.Item.Kind == session.KindToolCall {
				calls[r.Item.CallID] = true
			} else if r.Item.Kind == session.KindToolResult {
				delete(calls, r.Item.CallID)
			}
		}
	}
	if len(calls) != 0 {
		t.Fatalf("unpaired tool calls remaining in store: %+v", calls)
	}
}

func TestEngineRepeatedReviewerRejectsAreReturnedToModel(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-repeated-rejects")
	if err != nil {
		t.Fatal(err)
	}

	echoShell, _ := json.Marshal(map[string]any{"command": "echo ok"})
	allow := `{"verdict":"allow","reason":"read-only","suggested_fix":""}`
	shellStep := func(id string) []session.Item {
		return []session.Item{{Kind: session.KindToolCall, CallID: id, ToolName: "shell", Arguments: string(echoShell)}}
	}
	// Repeated rejects, including rejects separated by allowed calls, all go
	// back to the model with the reviewer's suggested fix.
	mp := &mockEngineProvider{
		revDecisions: []string{
			`{"verdict":"reject","reason":"bad syntax 1","suggested_fix":"fix 1"}`,
			allow,
			`{"verdict":"reject","reason":"bad syntax 2","suggested_fix":"fix 2"}`,
			allow,
			`{"verdict":"reject","reason":"bad syntax 3","suggested_fix":"fix 3"}`,
			`{"verdict":"reject","reason":"bad syntax 4","suggested_fix":"fix 4"}`,
		},
		mainSteps: [][]session.Item{
			shellStep("c1"),
			shellStep("c2"),
			shellStep("c3"),
			shellStep("c4"),
			shellStep("c5"),
			shellStep("c6"),
			{{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Continuing after repeated rejections."}}}},
		},
	}

	eng, err := New(Config{
		WorkspaceDir:   workDir,
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         mp,
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}

	events := eng.Subscribe()
	if err := eng.SubmitUserInput("Try command", nil); err != nil {
		t.Fatal(err)
	}

	var approvals []string
	done := false
	// Generous, because c2 and c4 start real shells.
	timeout := time.After(30 * time.Second)
	for !done {
		select {
		case ev := <-events:
			switch ev.Kind {
			case EventApprovalRequested:
				approvals = append(approvals, ev.Approval.CallID)
			case EventTurnFinished:
				done = true
			case EventError:
				t.Fatalf("unexpected error: %v", ev.Err)
			}
		case <-timeout:
			t.Fatal("timed out waiting for the turn to finish")
		}
	}
	if len(approvals) != 0 {
		t.Fatalf("repeated reviewer rejections must not trigger an automatic approval prompt, got %v", approvals)
	}

	// All reviewer rejections are returned to the model, while independently
	// allowed calls still run. A direct ask_human verdict remains covered by
	// the approval-flow tests.
	results := make(map[string]session.Item)
	for _, r := range store.Records() {
		if r.Kind == session.RecordItem && r.Item != nil && r.Item.Kind == session.KindToolResult {
			results[r.Item.CallID] = *r.Item
		}
	}
	for id, fix := range map[string]string{"c1": "fix 1", "c3": "fix 2", "c5": "fix 3", "c6": "fix 4"} {
		res := results[id]
		if !res.IsError || !strings.Contains(res.OutputText, "automated reviewer (not the user) rejected") || !strings.Contains(res.OutputText, fix) || res.HumanText != "" {
			t.Fatalf("expected %s returned to the model with %q and no human input, got %+v", id, fix, res)
		}
	}
	for _, id := range []string{"c2", "c4"} {
		if res := results[id]; res.IsError || !strings.HasPrefix(res.OutputText, "exit_code: 0") {
			t.Fatalf("expected allowed call %s to run, got %+v", id, res)
		}
	}
}

func TestEngineBlocksHarnessDirViewAttachmentAndPairsCanceledBatch(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-guard-cancel")
	if err != nil {
		t.Fatal(err)
	}

	// 1. view_attachment targeting ~/.ace_harness/config.json must be rejected unconditionally.
	badAttach, _ := json.Marshal(map[string]any{"path": harnessDir + "/config.json"})
	sleepCmd := `Start-Sleep -Seconds 20`
	if runtime.GOOS != "windows" {
		sleepCmd = `sleep 20`
	}
	sleepArgs, _ := json.Marshal(map[string]any{"command": sleepCmd})

	mp := &mockEngineProvider{
		mainSteps: [][]session.Item{
			{
				{Kind: session.KindToolCall, CallID: "c-att", ToolName: "view_attachment", Arguments: string(badAttach)},
			},
			{
				{Kind: session.KindToolCall, CallID: "c-s1", ToolName: "shell", Arguments: string(sleepArgs)},
				{Kind: session.KindToolCall, CallID: "c-s2", ToolName: "shell", Arguments: string(sleepArgs)},
			},
		},
	}
	eng, err := New(Config{
		WorkspaceDir:   workDir,
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         mp,
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}

	events := eng.Subscribe()
	if err := eng.SubmitUserInput("Inspect and sleep", nil); err != nil {
		t.Fatal(err)
	}

	// Cancel once shell c-s1 starts running so c-s1 is terminated and c-s2 must still receive a paired ToolResult.
	canceledTriggered := false
	done := false
	timeout := time.After(10 * time.Second)
	for !done {
		select {
		case ev := <-events:
			if ev.Kind == EventTelemetry && ev.Telemetry != nil && ev.Telemetry.Phase == "running shell" && !canceledTriggered {
				canceledTriggered = true
				go func() {
					time.Sleep(150 * time.Millisecond)
					eng.Cancel()
				}()
			}
			if ev.Kind == EventTurnCanceled {
				done = true
			}
		case <-timeout:
			t.Fatal("timed out waiting for turn cancel")
		}
	}

	// Verify c-att was blocked AND all 3 calls (c-att, c-s1, c-s2) have paired ToolResults.
	results := make(map[string]session.Item)
	for _, r := range store.Records() {
		if r.Kind == session.RecordItem && r.Item != nil && r.Item.Kind == session.KindToolResult {
			results[r.Item.CallID] = *r.Item
		}
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 paired tool results after mid-batch cancel, got %d: %+v", len(results), results)
	}
	if !results["c-att"].IsError || !strings.Contains(results["c-att"].OutputText, ".ace_harness") {
		t.Fatalf("expected c-att blocked with .ace_harness error, got %+v", results["c-att"])
	}
	if s1 := results["c-s1"]; !s1.IsError || !strings.Contains(s1.OutputText, "exit_code: -1") || !strings.Contains(strings.ToLower(s1.OutputText), "cancel") {
		t.Fatalf("expected running c-s1 killed and reported canceled with exit code -1, got %+v", s1)
	}
	if !results["c-s2"].IsError || !strings.Contains(results["c-s2"].OutputText, "canceled") {
		t.Fatalf("expected skipped c-s2 paired with cancel result, got %+v", results["c-s2"])
	}
}

type probeMock struct {
	mockEngineProvider
}

func (p *probeMock) ProbeInputTokens(context.Context, provider.Request) (provider.Usage, error) {
	return provider.Usage{InputTokens: 12000, OutputTokens: 2}, nil
}

func TestEngineAgentCompactAndSpillPagination(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-compact")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.WriteSpill("c-spill", []byte("alpha\nbeta\ngamma\ndelta\n")); err != nil {
		t.Fatal(err)
	}

	compactArgs, _ := json.Marshal(map[string]any{
		"default_action": "tier1_prune_tools",
		"reason":         "clean up",
	})
	mp := &probeMock{
		mockEngineProvider: mockEngineProvider{
			mainSteps: [][]session.Item{
				{{Kind: session.KindToolCall, CallID: "c-comp", ToolName: "compact_context", Arguments: string(compactArgs)}},
				{{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Compacted."}}}},
			},
		},
	}

	eng, err := New(Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         mp,
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify ReadSpillPage paginates cleanly through engine boundary.
	p1, err := eng.ReadSpillPage(0, "c-spill", 1, 0, 2)
	if err != nil || !p1.HasMore || p1.EndLine != 2 || !strings.Contains(p1.SpillText, "1: alpha") {
		t.Fatalf("unexpected spill page 1: %+v err=%v", p1, err)
	}
	p2, err := eng.ReadSpillPage(0, "c-spill", 3, 0, 2)
	if err != nil || p2.HasMore || p2.EndLine != 4 || !strings.Contains(p2.SpillText, "4: delta") {
		t.Fatalf("unexpected spill page 2: %+v err=%v", p2, err)
	}

	runTurnAndWait(t, eng, "Compact now")
	cp, _ := store.LastCompaction()
	if cp == nil || cp.AfterTokens != 12000 {
		t.Fatalf("expected committed compaction checkpoint with AfterTokens=12000, got %+v", cp)
	}
	_, tel, _, _ := eng.Snapshot()
	if tel.CurrentInputTokens != 1500 {
		t.Fatalf("expected subsequent step usage input_tokens=1500, got %d", tel.CurrentInputTokens)
	}
	if !eng.WaitIdle(2 * time.Second) {
		t.Fatal("expected WaitIdle to succeed after turn completion")
	}
}

func TestEngineEmitNeverDropsCriticalEventsUnderSnapshotFlood(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-flood")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := New(Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         &mockEngineProvider{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch := eng.Subscribe()
	ch2 := eng.Subscribe()
	// Enqueue one critical approval event, flood 200 snapshots and 600 notices, then finish.
	eng.emit(Event{Kind: EventApprovalRequested, Approval: &ApprovalPrompt{CallID: "must-survive"}})
	for i := 0; i < 200; i++ {
		eng.emit(Event{Kind: EventSnapshot, TurnID: i, Board: hitl.NewBoard()})
	}
	for i := 0; i < 600; i++ {
		eng.emit(Event{Kind: EventNotice, TurnID: 1, Message: "flood"})
	}
	eng.emit(Event{Kind: EventTurnFinished, TurnID: 1})

	sawApproval := false
	sawFinished := false
	approvalBeforeFinish := false
	timeout := time.After(3 * time.Second)
	for !sawFinished {
		select {
		case ev := <-ch:
			if ev.Kind == EventApprovalRequested && ev.Approval != nil && ev.Approval.CallID == "must-survive" {
				sawApproval = true
				ev.Approval.CallID = "mutated-by-sub1"
			}
			if ev.Kind == EventTurnFinished {
				sawFinished = true
				if sawApproval {
					approvalBeforeFinish = true
				}
			}
		case <-timeout:
			t.Fatal("timed out draining subscriber 1 after flood")
		}
	}
	if !sawApproval || !sawFinished || !approvalBeforeFinish {
		t.Fatalf("critical events were dropped or reordered under flood: approval=%v finished=%v fifo=%v", sawApproval, sawFinished, approvalBeforeFinish)
	}

	// Verify subscriber 2 received an isolated ApprovalPrompt clone unaffected by subscriber 1's mutation.
	sub2SawUnmutated := false
	sub2Finished := false
	for !sub2Finished {
		select {
		case ev := <-ch2:
			if ev.Kind == EventApprovalRequested && ev.Approval != nil && ev.Approval.CallID == "must-survive" {
				sub2SawUnmutated = true
			}
			if ev.Kind == EventTurnFinished {
				sub2Finished = true
			}
		case <-timeout:
			t.Fatal("timed out draining subscriber 2")
		}
	}
	if !sub2SawUnmutated {
		t.Fatal("subscriber 1 mutation leaked into subscriber 2's ApprovalPrompt pointer")
	}

	// Verify all tool definitions parse as valid JSON schemas and present_visual documents node types.
	foundVisualSchema := false
	for _, td := range ToolDefinitions() {
		var schema map[string]any
		if err := json.Unmarshal(td.Parameters, &schema); err != nil {
			t.Fatalf("tool %q has invalid JSON schema parameters: %v", td.Name, err)
		}
		if td.Name == "present_visual" && strings.Contains(string(td.Parameters), "vstack") && strings.Contains(string(td.Parameters), "graph") {
			foundVisualSchema = true
		}
	}
	if !foundVisualSchema {
		t.Fatal("expected present_visual tool schema to document valid UINode types")
	}

	// Verify hardlink inside workspace pointing to protected config.json is blocked by view_attachment.
	cfgPath := filepath.Join(harnessDir, config.ConfigFileName)
	if err := os.WriteFile(cfgPath, []byte(`{"api_key":"sk-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	linkPath := filepath.Join(workDir, "disguised.png")
	if err := os.Link(cfgPath, linkPath); err == nil {
		eng2, err := New(Config{
			WorkspaceDir:   workDir,
			HarnessDir:     harnessDir,
			MainModel:      "test/main",
			MainEffort:     "low",
			ReviewerModel:  "test/rev",
			ReviewerEffort: "low",
			Client:         &mockEngineProvider{},
			Store:          store,
		})
		if err != nil {
			t.Fatal(err)
		}
		attArgs, _ := json.Marshal(map[string]any{"path": linkPath})
		res, _ := eng2.runReviewedViewAttachment(context.Background(), 1, pendingCall{item: session.Item{
			Kind:      session.KindToolCall,
			CallID:    "c-hardlink",
			ToolName:  "view_attachment",
			Arguments: string(attArgs),
		}})
		if !res.IsError || !strings.Contains(res.OutputText, "Blocked") {
			t.Fatalf("expected hardlink to protected config.json blocked, got %+v", res)
		}
	}

	// Also verify hardlink to a session events.jsonl file inside ~/.ace_harness/sessions/ is blocked!
	sessEventsPath := filepath.Join(store.Dir(), "events.jsonl")
	sessLinkPath := filepath.Join(workDir, "disguised-log.png")
	if err := os.Link(sessEventsPath, sessLinkPath); err == nil {
		eng3, err := New(Config{
			WorkspaceDir:   workDir,
			HarnessDir:     harnessDir,
			MainModel:      "test/main",
			MainEffort:     "low",
			ReviewerModel:  "test/rev",
			ReviewerEffort: "low",
			Client:         &mockEngineProvider{},
			Store:          store,
		})
		if err != nil {
			t.Fatal(err)
		}
		attArgs, _ := json.Marshal(map[string]any{"path": sessLinkPath})
		res, _ := eng3.runReviewedViewAttachment(context.Background(), 1, pendingCall{item: session.Item{
			Kind:      session.KindToolCall,
			CallID:    "c-hardlink-events",
			ToolName:  "view_attachment",
			Arguments: string(attArgs),
		}})
		if !res.IsError || !strings.Contains(res.OutputText, "Blocked") {
			t.Fatalf("expected hardlink to protected session events.jsonl blocked, got %+v", res)
		}
	}
}

func TestEngineShellHarnessCWDGuardManualCompactSteeringAndPreDecisionWatermark(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-slice6-guards")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Workspace inside ~/.ace_harness must be rejected at engine construction.
	if _, err := New(Config{
		WorkspaceDir: filepath.Join(harnessDir, "sub"),
		HarnessDir:   harnessDir,
		MainModel:    "m", MainEffort: "low", ReviewerModel: "r", ReviewerEffort: "low",
		Client: &mockEngineProvider{},
		Store:  store,
	}); err == nil {
		t.Fatal("expected WorkspaceDir inside HarnessDir to be rejected by engine.New")
	}

	// 2. Shell call with CWD inside ~/.ace_harness must be hard-blocked before execution.
	mp := &mockEngineProvider{
		mainSteps: [][]session.Item{
			// Turn 1 (queued during manual compaction!): pre-decision Q&A without new narration across step flip!
			{
				{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Early probe before decision."}}},
				{Kind: session.KindToolCall, CallID: "c-dec-a", ToolName: "decision_prompt", Arguments: `{"title":"Arch Choice","context":"Pick DB","questions":[{"id":"db","prompt":"DB?","kind":"single_choice","options":[{"id":"pg","label":"Postgres"},{"id":"sq","label":"SQLite"}]}]}`},
			},
			// After AskDecisionClarification: model replaces placeholder step-1 with custom IDs via update_board and re-presents decision_prompt WITHOUT emitting any new assistant message!
			{
				{Kind: session.KindToolCall, CallID: "c-flip", ToolName: "update_board", Arguments: `{"tasks":[{"id":"prep","title":"Prep","status":"done"},{"id":"decide","title":"Decide","status":"active"}],"active_step_id":"decide"}`},
				{Kind: session.KindToolCall, CallID: "c-dec-b", ToolName: "decision_prompt", Arguments: `{"title":"Arch Choice","context":"Updated context with latency numbers","questions":[{"id":"db","prompt":"DB?","kind":"single_choice","options":[{"id":"pg","label":"Postgres"},{"id":"sq","label":"SQLite"}]}]}`},
			},
			{
				{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Completed Turn 1."}}},
			},
		},
	}

	eng, err := New(Config{
		WorkspaceDir:   workDir,
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         mp,
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}

	badShellArgs, _ := json.Marshal(map[string]any{
		"command": "echo should-not-run",
		"cwd":     harnessDir,
	})
	shellRes, _ := eng.runReviewedShell(context.Background(), 0, pendingCall{item: session.Item{
		Kind:      session.KindToolCall,
		CallID:    "c-bad-cwd",
		ToolName:  "shell",
		Arguments: string(badShellArgs),
	}})
	if !shellRes.IsError || !strings.Contains(shellRes.OutputText, "Blocked") {
		t.Fatalf("expected shell cwd inside HarnessDir blocked, got %+v", shellRes)
	}

	// Seed 1 item so RequestManualCompact has active history, then queue user steering while compacting!
	_, _ = store.AppendItem(0, "step-1", session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleUser,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: "Seed item"}},
	})

	events := eng.Subscribe()
	if err := eng.RequestManualCompact("trim seed"); err != nil {
		t.Fatal(err)
	}
	if err := eng.SubmitUserInput("Run Turn 1 after manual compact", nil); err != nil {
		t.Fatal(err)
	}

	var rePresentedQA []hitl.QAPair
	done := false
	timeout := time.After(10 * time.Second)
	for !done {
		select {
		case ev := <-events:
			switch ev.Kind {
			case EventDecisionRequested:
				if ev.Decision.CallID == "c-dec-a" {
					eng.AskDecisionClarification(ev.Decision.CallSeq, "What is SQLite write concurrency?", map[string]any{"db": "sq", "stale_key": "drop_me"})
				} else if ev.Decision.CallID == "c-dec-b" {
					rePresentedQA = ev.Decision.QA
					if _, leaked := ev.Decision.Answers["stale_key"]; leaked {
						t.Fatalf("expected unknown stale draft answer key filtered out, got %+v", ev.Decision.Answers)
					}
					eng.SubmitDecision(ev.Decision.CallSeq, map[string]any{"db": "sq"}, "SQLite chosen.")
				}
			case EventTurnFinished:
				done = true
			case EventError:
				t.Fatalf("unexpected engine error: %v", ev.Err)
			}
		case <-timeout:
			t.Fatal("timed out waiting for queued turn after manual compaction")
		}
	}

	if len(rePresentedQA) != 1 || rePresentedQA[0].Answer != "" {
		t.Fatalf("expected Q&A preserved across step flip WITHOUT hijacking pre-ask narration, got %+v", rePresentedQA)
	}
	board, _, _, _ := eng.Snapshot()
	if stPrep := board.Step(1, "prep"); stPrep != nil && len(stPrep.Decisions) != 0 {
		t.Fatalf("expected migrated unsubmitted DecisionCard removed from old prep step, got %+v", stPrep.Decisions)
	}
	if stDecide := board.Step(1, "decide"); stDecide == nil || len(stDecide.Decisions) != 1 || !stDecide.Decisions[0].Submitted {
		t.Fatalf("expected submitted DecisionCard on decide step, got %+v", stDecide)
	}

	// Verify that ValidateAttachmentFile guards the harness directory.
	cfgPath := filepath.Join(harnessDir, config.ConfigFileName)
	if err := os.WriteFile(cfgPath, []byte(`{"api_key":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgInfo, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.ValidateAttachmentFile(cfgPath, cfgInfo); err == nil {
		t.Fatal("expected ValidateAttachmentFile to reject file inside HarnessDir")
	}
	regPath := filepath.Join(workDir, "note.txt")
	if err := os.WriteFile(regPath, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	regInfo, err := os.Stat(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.ValidateAttachmentFile(regPath, regInfo); err != nil {
		t.Fatalf("expected ValidateAttachmentFile to accept regular workspace file, got %v", err)
	}
}

func TestViewAttachmentPopulatesInlineImageBytes(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-inline-img")
	if err != nil {
		t.Fatal(err)
	}

	// Write a real 12x8 PNG image inside workspace.
	var pngBuf bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 12, 8))
	img.SetNRGBA(0, 0, color.NRGBA{R: 88, G: 166, B: 255, A: 255})
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()
	imgPath := filepath.Join(workDir, "seahorse.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	attArgs, _ := json.Marshal(map[string]any{"path": "seahorse.png"})
	mp := &mockEngineProvider{
		mainSteps: [][]session.Item{
			{
				{Kind: session.KindToolCall, CallID: "c-view-img", ToolName: "view_attachment", Arguments: string(attArgs)},
			},
			{
				{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Inspected seahorse.png."}}},
			},
		},
	}

	eng, err := New(Config{
		WorkspaceDir:   workDir,
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         mp,
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := eng.SubmitUserInput("View seahorse.png", nil); err != nil {
		t.Fatal(err)
	}
	if !eng.WaitIdle(5 * time.Second) {
		t.Fatal("timed out waiting for view_attachment turn")
	}

	board, _, _, _ := eng.Snapshot()
	st := board.Step(1, "step-1")
	if st == nil || len(st.Tools) != 1 {
		t.Fatalf("expected 1 view_attachment tool card on step-1, got %+v", st)
	}
	tc := st.Tools[0]
	if tc.ImageMIME != "image/png" || tc.ImageFilename != "seahorse.png" || !bytes.Equal(tc.ImageBytes, pngBytes) {
		t.Fatalf("expected ToolCard populated with inline PNG bytes, got mime=%q file=%q len=%d", tc.ImageMIME, tc.ImageFilename, len(tc.ImageBytes))
	}

	// Board JSON snapshot must not duplicate raw image bytes.
	snapJSON, err := json.Marshal(board)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snapJSON), "ImageBytes") || strings.Contains(string(snapJSON), "image_bytes") {
		t.Fatalf("expected ImageBytes omitted from Board JSON snapshot, got %s", string(snapJSON))
	}
}

func TestRollingTPSWindowTrimmingAndInFlightEstimation(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-tps")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := New(Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         &mockEngineProvider{},
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := eng.Telemetry().TokensPerSec; got != 0 {
		t.Fatalf("expected initial TPS 0, got %v", got)
	}

	assertNear := func(label string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-4 {
			t.Fatalf("%s: got %.6f TPS, want %.6f TPS", label, got, want)
		}
	}

	// 1. Two samples totaling 800 tokens (<= 1,000 cap): 400/4s + 400/2s = 800 / 6s = 133.333333 TPS.
	eng.mu.Lock()
	eng.recordRollingTPSLocked(400, 4*time.Second)
	eng.recordRollingTPSLocked(400, 2*time.Second)
	eng.mu.Unlock()
	assertNear("800 tokens in 6s", eng.Telemetry().TokensPerSec, 800.0/6.0)

	// 2. Third sample of 600 tokens in 3s pushes total to 1,400 -> evicts oldest 400-token sample -> 1,000 / 5s = 200 TPS.
	eng.mu.Lock()
	eng.recordRollingTPSLocked(600, 3*time.Second)
	eng.mu.Unlock()
	assertNear("1000 tokens in 5s after full head eviction", eng.Telemetry().TokensPerSec, 200.0)

	// 3. Fourth sample of 300 tokens in 1s trims 75% (300/400) of oldest sample -> (100/0.5s + 600/3s + 300/1s) = 1,000 / 4.5s.
	eng.mu.Lock()
	eng.recordRollingTPSLocked(300, 1*time.Second)
	eng.mu.Unlock()
	assertNear("1000 tokens after proportional head trim", eng.Telemetry().TokensPerSec, 1000.0/4.5)

	// 4. Single burst > 1,000 tokens (2,500 tokens in 10s = 250 TPS) trims proportionally to 1,000 tokens in 4s = 250 TPS.
	eng.mu.Lock()
	eng.recordRollingTPSLocked(2500, 10*time.Second)
	eng.mu.Unlock()
	assertNear("single 2500-token burst", eng.Telemetry().TokensPerSec, 250.0)

	// 5. Live mid-stream in-flight delta bytes blend into Telemetry() after 200ms without mutating tpsWindow.
	eng.mu.Lock()
	eng.inFlightActive = true
	eng.inFlightBytes = 800 // ~200 tokens
	eng.inFlightStart = time.Now().Add(-500 * time.Millisecond)
	eng.mu.Unlock()
	liveTPS := eng.Telemetry().TokensPerSec
	if liveTPS <= 250.0 || liveTPS > 400.0 {
		t.Fatalf("expected live in-flight blended TPS in (250, 400], got %.3f", liveTPS)
	}

	eng.mu.Lock()
	eng.inFlightActive = false
	eng.inFlightBytes = 0
	eng.mu.Unlock()
	assertNear("post-inFlight window unchanged", eng.Telemetry().TokensPerSec, 250.0)

	// 6. Transient EventRetrying backoff sleep must be excluded from generation TPS denominator.
	retryClient := &retryOnceTPSMock{}
	storeRetry, err := session.Create(harnessDir, "sess-tps-retry")
	if err != nil {
		t.Fatal(err)
	}
	engRetry, err := New(Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     harnessDir,
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         retryClient,
		Store:          storeRetry,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engRetry.SubmitUserInput("Run after retry", nil); err != nil {
		t.Fatal(err)
	}
	if !engRetry.WaitIdle(5 * time.Second) {
		t.Fatal("timed out waiting for retry TPS turn")
	}
	// 100 output tokens generated in ~80ms after a 250ms retry backoff:
	// with retry sleep excluded, TPS must be well above 100/(0.25+0.08)=303 TPS (specifically ~600+ TPS).
	if gotTPS := engRetry.Telemetry().TokensPerSec; gotTPS < 400.0 {
		t.Fatalf("expected retry backoff excluded from TPS denominator (>= 400 TPS), got %.2f TPS", gotTPS)
	}
}

// Only what was generated after the first delta arrived counts toward the
// speed, because the clock starts there.
func TestTPSLeavesOutTokensFromBeforeTheClock(t *testing.T) {
	args := `{"active_step_id":"finished","finished_summary":"` + strings.Repeat("Done. ", 100) + `"}`
	call := &session.Item{Kind: session.KindToolCall, CallID: "c1", ToolName: "update_board", Arguments: args}
	for _, tc := range []struct {
		name     string
		events   []provider.StreamEvent
		usage    provider.Usage
		min, max float64
	}{
		{
			// Seen live: a provider that sends a whole tool call at once.
			name: "one burst",
			events: []provider.StreamEvent{
				{Type: provider.EventToolCallDelta, CallID: "c1", Delta: args},
				{Type: provider.EventItemDone, Item: call},
			},
			usage: provider.Usage{InputTokens: 10, OutputTokens: 300},
		},
		{
			// Seen live: a model that doesn't show its reasoning.
			name: "hidden reasoning",
			events: []provider.StreamEvent{
				{Type: provider.EventToolCallDelta, CallID: "c1", Delta: args[:1]},
				{Type: provider.EventToolCallDelta, CallID: "c1", Delta: args[1:]},
				{Type: provider.EventItemDone, Item: call},
			},
			usage: provider.Usage{InputTokens: 10, OutputTokens: 5100, ReasoningTokens: 5000},
			min:   1, max: 1000, // about 100 tokens in at least 100 ms
		},
		{
			name: "streamed reasoning",
			events: []provider.StreamEvent{
				{Type: provider.EventReasoningDelta, Delta: "L"},
				{Type: provider.EventReasoningDelta, Delta: strings.Repeat("et me see. ", 100)},
				{Type: provider.EventItemDone, Item: call},
			},
			usage: provider.Usage{InputTokens: 10, OutputTokens: 5100, ReasoningTokens: 5000},
			min:   1001, max: 51000, // about 5,100 tokens in at least 100 ms
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harnessDir := t.TempDir()
			store, err := session.Create(harnessDir, "sess-tps-clock")
			if err != nil {
				t.Fatal(err)
			}
			eng, err := New(Config{
				WorkspaceDir:   t.TempDir(),
				HarnessDir:     harnessDir,
				MainModel:      "test/main",
				MainEffort:     "low",
				ReviewerModel:  "test/rev",
				ReviewerEffort: "low",
				Client:         &slowStreamMock{events: tc.events, usage: tc.usage},
				Store:          store,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := eng.SubmitUserInput("Go", nil); err != nil {
				t.Fatal(err)
			}
			if !eng.WaitIdle(10 * time.Second) {
				t.Fatal("timed out waiting for the turn")
			}
			if got := eng.Telemetry().TokensPerSec; got < tc.min || got > tc.max {
				t.Fatalf("got %.0f TPS, want between %.0f and %.0f", got, tc.min, tc.max)
			}
		})
	}
}

// While the model writes a tool call, the phase, which the Cancel button shows,
// names the call and how large it is so far.
func TestPhaseShowsTheToolCallBeingWritten(t *testing.T) {
	store, err := session.Create(t.TempDir(), "sess-writing")
	if err != nil {
		t.Fatal(err)
	}
	mock := &steppedStreamMock{events: make(chan provider.StreamEvent)}
	eng, err := New(Config{WorkspaceDir: t.TempDir(), HarnessDir: t.TempDir(), MainModel: "test/main", MainEffort: "low", ReviewerModel: "test/rev", ReviewerEffort: "low", Client: mock, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.SubmitUserInput("Go", nil); err != nil {
		t.Fatal(err)
	}
	args := `{"finished_summary":"` + strings.Repeat("x", 2100) + `"}`
	call := &session.Item{Kind: session.KindToolCall, CallID: "c1", ToolName: "update_board", Arguments: args}
	for _, step := range []struct {
		ev   provider.StreamEvent
		want string
	}{
		{provider.StreamEvent{Type: provider.EventReasoningDelta, Delta: "Hm."}, "thinking"},
		{provider.StreamEvent{Type: provider.EventToolCallDelta, CallID: "c1", ToolName: "update_board", Delta: args[:600]}, "writing update_board"},
		{provider.StreamEvent{Type: provider.EventToolCallDelta, CallID: "c1", ToolName: "update_board", Delta: args[600:]}, "writing update_board, 2 KB"},
		{provider.StreamEvent{Type: provider.EventToolCallDelta, CallID: "c2", Delta: "{"}, "writing a tool call"},
		{provider.StreamEvent{Type: provider.EventToolCallDelta, CallID: "c4", ToolName: strings.Repeat("made_up_", 50), Delta: strings.Repeat("x", 1000)}, "writing a tool call, 1 KB"},
		{provider.StreamEvent{Type: provider.EventItemDone, Item: call}, "thinking"},
		{provider.StreamEvent{Type: provider.EventToolCallDelta, CallID: "c3", ToolName: "shell", Delta: "{"}, "writing shell"},
		{provider.StreamEvent{Type: provider.EventTextDelta, Delta: "So"}, "thinking"},
	} {
		mock.events <- step.ev
		deadline := time.Now().Add(5 * time.Second)
		for eng.Telemetry().Phase != step.want {
			if time.Now().After(deadline) {
				t.Fatalf("after %s %q, the phase is %q, want %q", step.ev.Type, step.ev.ToolName, eng.Telemetry().Phase, step.want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	close(mock.events)
	if !eng.WaitIdle(10 * time.Second) {
		t.Fatal("timed out waiting for the turn")
	}
}

// steppedStreamMock streams the events the test sends as its first response.
type steppedStreamMock struct {
	mockEngineProvider
	events chan provider.StreamEvent
	calls  atomic.Int32
}

func (m *steppedStreamMock) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	if m.calls.Add(1) == 1 {
		return m.events, nil
	}
	ch := make(chan provider.StreamEvent, 2)
	ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Done."}}}}
	ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 10, OutputTokens: 2}}
	close(ch)
	return ch, nil
}

// slowStreamMock sends events first, 50 ms apart, and then a closing message
// whose text comes in one piece.
type slowStreamMock struct {
	mockEngineProvider
	events []provider.StreamEvent
	usage  provider.Usage
	calls  atomic.Int32
}

func (m *slowStreamMock) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	ch := make(chan provider.StreamEvent, 8)
	first := m.calls.Add(1) == 1
	go func() {
		defer close(ch)
		if !first {
			msg := session.Item{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Done."}}}
			ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: "Done."}
			ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &msg}
			ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 10, OutputTokens: 2}}
			return
		}
		for _, ev := range m.events {
			ch <- ev
			time.Sleep(50 * time.Millisecond)
		}
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &m.usage}
	}()
	return ch, nil
}

type retryOnceTPSMock struct {
	mockEngineProvider
}

func (r *retryOnceTPSMock) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	ch := make(chan provider.StreamEvent, 8)
	go func() {
		defer close(ch)
		ch <- provider.StreamEvent{
			Type:       provider.EventRetrying,
			Attempt:    1,
			RetryAfter: 250 * time.Millisecond,
			Err:        &provider.APIError{StatusCode: 503, Message: "overloaded", Retryable: true},
		}
		time.Sleep(250 * time.Millisecond)
		msg := session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleAssistant,
			Parts: []session.ContentPart{{Kind: session.PartText, Text: "Recovered cleanly."}},
		}
		ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: "R"}
		time.Sleep(80 * time.Millisecond)
		ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: "ecovered cleanly."}
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &msg}
		ch <- provider.StreamEvent{
			Type:  provider.EventCompleted,
			Usage: &provider.Usage{InputTokens: 500, OutputTokens: 100, CostUSD: 0.001},
		}
	}()
	return ch, nil
}
