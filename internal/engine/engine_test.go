package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
	tlsBlocked   bool
	policy       provider.TLSDowngradePolicy
}

func (m *mockEngineProvider) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ch := make(chan provider.StreamEvent, 16)
	if m.tlsBlocked && !m.policy.AllowNonPQC {
		ch <- provider.StreamEvent{
			Type: provider.EventFailed,
			Err:  &provider.TLSDowngradeError{Reason: "mock no PQC"},
		}
		close(ch)
		return ch, nil
	}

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

	// Tier 2 compaction summarization call disables tools (ToolChoice == "none").
	if req.ToolChoice == "none" {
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

func (m *mockEngineProvider) SetTLSDowngradePolicy(p provider.TLSDowngradePolicy) {
	m.mu.Lock()
	m.policy = p
	m.mu.Unlock()
}

func (m *mockEngineProvider) LastTLSStatus() provider.TLSStatus {
	return provider.TLSStatus{VersionName: "TLS 1.3", CurveName: "X25519MLKEM768", PQCVerified: true}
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
					eng.AskDecisionClarification("c-dec-1", "How much RAM does Fast use?", map[string]any{"mode": "fast"})
				} else if ev.Decision.CallID == "c-dec-2" {
					if len(ev.Decision.QA) == 1 && strings.Contains(ev.Decision.QA[0].Answer, "20 MB") {
						sawPopulatedAnswer = true
					}
					eng.SubmitDecision("c-dec-2", map[string]any{"mode": "fast"}, "Go with fast.")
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
	board, tel, _, _, _ := eng.Snapshot()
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

func TestEngineReviewerRejectCapEscalatesAndHarnessDirBlocked(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-rev-cap")
	if err != nil {
		t.Fatal(err)
	}

	badShell, _ := json.Marshal(map[string]any{"command": "echo bad"})
	mp := &mockEngineProvider{
		revDecisions: []string{
			`{"verdict":"reject","reason":"bad syntax 1","suggested_fix":"fix 1"}`,
			`{"verdict":"reject","reason":"bad syntax 2","suggested_fix":"fix 2"}`,
			`{"verdict":"reject","reason":"bad syntax 3","suggested_fix":"fix 3"}`,
		},
		mainSteps: [][]session.Item{
			{{Kind: session.KindToolCall, CallID: "c1", ToolName: "shell", Arguments: string(badShell)}},
			{{Kind: session.KindToolCall, CallID: "c2", ToolName: "shell", Arguments: string(badShell)}},
			{{Kind: session.KindToolCall, CallID: "c3", ToolName: "shell", Arguments: string(badShell)}},
			{{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Stopping after denial."}}}},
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

	escalated := false
	done := false
	timeout := time.After(10 * time.Second)
	for !done {
		select {
		case ev := <-events:
			switch ev.Kind {
			case EventApprovalRequested:
				if ev.Approval.CallID == "c3" && strings.Contains(ev.Approval.Reason, "3 consecutive auto-rejects") {
					escalated = true
				}
				eng.ResolveApproval(ev.Approval.CallID, false, "Stop retrying")
			case EventTurnFinished:
				done = true
			case EventError:
				t.Fatalf("unexpected error: %v", ev.Err)
			}
		case <-timeout:
			t.Fatal("timed out waiting for escalation")
		}
	}
	if !escalated {
		t.Fatal("expected 3rd consecutive reviewer reject to escalate to ask_human")
	}
}

func TestEngineTLSDowngradeApprovalFlow(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-tls")
	if err != nil {
		t.Fatal(err)
	}

	mp := &mockEngineProvider{
		tlsBlocked: true,
		mainSteps: [][]session.Item{
			{{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Connected after approval."}}}},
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

	events := eng.Subscribe()
	if err := eng.SubmitUserInput("hello", nil); err != nil {
		t.Fatal(err)
	}

	sawTLS := false
	done := false
	timeout := time.After(10 * time.Second)
	for !done {
		select {
		case ev := <-events:
			switch ev.Kind {
			case EventTLSDowngrade:
				sawTLS = true
				eng.ResolveTLSDowngrade(true, false)
			case EventTurnFinished:
				done = true
			case EventError:
				t.Fatalf("unexpected error: %v", ev.Err)
			}
		case <-timeout:
			t.Fatal("timed out waiting for TLS approval flow")
		}
	}
	if !sawTLS {
		t.Fatal("expected EventTLSDowngrade before proceeding")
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
	if !results["c-s2"].IsError || !strings.Contains(results["c-s2"].OutputText, "canceled") {
		t.Fatalf("expected skipped c-s2 paired with cancel result, got %+v", results["c-s2"])
	}
}

type probeTLSMock struct {
	mockEngineProvider
	probeTLSOnce bool
}

func (p *probeTLSMock) ProbeInputTokens(ctx context.Context, req provider.Request) (provider.Usage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.probeTLSOnce && !p.policy.AllowNonPQC {
		return provider.Usage{}, &provider.TLSDowngradeError{Reason: "mid-session probe no PQC"}
	}
	return provider.Usage{InputTokens: 12000, OutputTokens: 2}, nil
}

func TestEngineAgentCompactHandlesTLSDowngradeAndSpillPagination(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-compact-tls")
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
	mp := &probeTLSMock{
		mockEngineProvider: mockEngineProvider{
			mainSteps: [][]session.Item{
				{{Kind: session.KindToolCall, CallID: "c-comp", ToolName: "compact_context", Arguments: string(compactArgs)}},
				{{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Compacted."}}}},
			},
		},
		probeTLSOnce: true,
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
	p1, err := eng.ReadSpillPage("c-spill", 1, 2)
	if err != nil || !p1.HasMore || p1.EndLine != 2 || !strings.Contains(p1.SpillText, "1: alpha") {
		t.Fatalf("unexpected spill page 1: %+v err=%v", p1, err)
	}
	p2, err := eng.ReadSpillPage("c-spill", 3, 2)
	if err != nil || p2.HasMore || p2.EndLine != 4 || !strings.Contains(p2.SpillText, "4: delta") {
		t.Fatalf("unexpected spill page 2: %+v err=%v", p2, err)
	}

	// Verify compact_context probe hitting TLS downgrade pauses cleanly for approval and succeeds.
	events := eng.Subscribe()
	if err := eng.SubmitUserInput("Compact now", nil); err != nil {
		t.Fatal(err)
	}
	sawTLS := false
	done := false
	timeout := time.After(10 * time.Second)
	for !done {
		select {
		case ev := <-events:
			if ev.Kind == EventTLSDowngrade {
				sawTLS = true
				eng.ResolveTLSDowngrade(true, false)
			}
			if ev.Kind == EventTurnFinished {
				done = true
			}
			if ev.Kind == EventError {
				t.Fatalf("unexpected error: %v", ev.Err)
			}
		case <-timeout:
			t.Fatal("timed out waiting for compact_context TLS flow")
		}
	}
	if !sawTLS {
		t.Fatal("expected EventTLSDowngrade during compact_context probe")
	}
	cp, _ := store.LastCompaction()
	if cp == nil || cp.AfterTokens != 12000 {
		t.Fatalf("expected committed compaction checkpoint with AfterTokens=12000, got %+v", cp)
	}
	_, tel, _, _, _ := eng.Snapshot()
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
		res, _ := eng2.runReviewedViewAttachment(context.Background(), 1, session.Item{
			Kind:      session.KindToolCall,
			CallID:    "c-hardlink",
			ToolName:  "view_attachment",
			Arguments: string(attArgs),
		})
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
		res, _ := eng3.runReviewedViewAttachment(context.Background(), 1, session.Item{
			Kind:      session.KindToolCall,
			CallID:    "c-hardlink-events",
			ToolName:  "view_attachment",
			Arguments: string(attArgs),
		})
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
	shellRes, _ := eng.runReviewedShell(context.Background(), 0, session.Item{
		Kind:      session.KindToolCall,
		CallID:    "c-bad-cwd",
		ToolName:  "shell",
		Arguments: string(badShellArgs),
	})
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
					eng.AskDecisionClarification("c-dec-a", "What is SQLite write concurrency?", map[string]any{"db": "sq", "stale_key": "drop_me"})
				} else if ev.Decision.CallID == "c-dec-b" {
					rePresentedQA = ev.Decision.QA
					if _, leaked := ev.Decision.Answers["stale_key"]; leaked {
						t.Fatalf("expected unknown stale draft answer key filtered out, got %+v", ev.Decision.Answers)
					}
					eng.SubmitDecision("c-dec-b", map[string]any{"db": "sq"}, "SQLite chosen.")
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
	board, _, _, _, _ := eng.Snapshot()
	if stPrep := board.Step(1, "prep"); stPrep != nil && len(stPrep.Decisions) != 0 {
		t.Fatalf("expected migrated unsubmitted DecisionCard removed from old prep step, got %+v", stPrep.Decisions)
	}
	if stDecide := board.Step(1, "decide"); stDecide == nil || len(stDecide.Decisions) != 1 || !stDecide.Decisions[0].Submitted {
		t.Fatalf("expected submitted DecisionCard on decide step, got %+v", stDecide)
	}

	// Verify ValidateAttachmentFile and sniffMIME magic-byte + charset stripping behavior.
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
	if got := sniffMIME("misnamed.png", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'}); got != "image/jpeg" {
		t.Fatalf("expected JPEG magic bytes to win over .png extension, got %q", got)
	}
	if got := sniffMIME("plain.txt", []byte("hello world")); got != "text/plain" {
		t.Fatalf("expected stripped MIME without charset suffix, got %q", got)
	}
}
