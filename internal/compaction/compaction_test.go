package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

type scriptedProvider struct {
	streamReplies     []string
	streamErrs        []error
	streamIncompletes []bool
	streamCalls       int
	probeCounts       []int
	probeErrs         []error
	probeCalls        int
	lastInputs        [][]session.Item
	lastReqs          []provider.Request
	lastProbeReqs     []provider.Request
}

func (p *scriptedProvider) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	idx := p.streamCalls
	p.streamCalls++
	p.lastInputs = append(p.lastInputs, req.Input)
	p.lastReqs = append(p.lastReqs, req)

	ch := make(chan provider.StreamEvent, 4)
	if idx < len(p.streamErrs) && p.streamErrs[idx] != nil {
		ch <- provider.StreamEvent{Type: provider.EventFailed, Err: p.streamErrs[idx]}
		close(ch)
		return ch, nil
	}
	reply := ""
	if idx < len(p.streamReplies) {
		reply = p.streamReplies[idx]
	}
	ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: reply}
	u := &provider.Usage{InputTokens: 410000, CachedTokens: 400000, OutputTokens: 200, CostUSD: 0.02}
	if idx < len(p.streamIncompletes) && p.streamIncompletes[idx] {
		ch <- provider.StreamEvent{Type: provider.EventIncomplete, Usage: u, IncompleteReason: "max_output_tokens"}
	} else {
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: u}
	}
	close(ch)
	return ch, nil
}

func (p *scriptedProvider) ProbeInputTokens(ctx context.Context, req provider.Request) (provider.Usage, error) {
	idx := p.probeCalls
	p.probeCalls++
	p.lastProbeReqs = append(p.lastProbeReqs, req)
	if idx < len(p.probeErrs) && p.probeErrs[idx] != nil {
		return provider.Usage{}, p.probeErrs[idx]
	}
	tokens := 50_000
	if idx < len(p.probeCounts) {
		tokens = p.probeCounts[idx]
	}
	return provider.Usage{InputTokens: tokens, OutputTokens: 2, CostUSD: 0.001}, nil
}

func (p *scriptedProvider) LastTLSStatus() provider.TLSStatus { return provider.TLSStatus{} }

func seedSession(t *testing.T) *session.Store {
	t.Helper()
	store, err := session.Create(t.TempDir(), "sess-comp-test")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.AppendItem(1, "s1", session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleUser,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: "Design spec v1"}},
	})
	_, _ = store.AppendItem(1, "s1", session.Item{
		Kind:             session.KindReasoning,
		ReasoningID:      "rs_1",
		EncryptedContent: "enc_1",
	})
	_, _ = store.AppendItem(1, "s1", session.Item{
		Kind:      session.KindToolCall,
		CallID:    "c1",
		ToolName:  "shell",
		Arguments: `{"command":"cat big.log"}`,
	})
	_, _ = store.AppendItem(1, "s1", session.Item{
		Kind:       session.KindToolResult,
		CallID:     "c1",
		ToolName:   "shell",
		OutputText: "exact schema dump line 1",
	})
	_, _ = store.AppendItem(1, "s1", session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleAssistant,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: "Done step 1."}},
	})
	return store
}

func TestMaterializePlanKeepDropSummarizeIsProtocolSafe(t *testing.T) {
	store := seedSession(t)

	plan := Plan{
		DefaultAction: "tier1_prune_tools",
		Ops: []session.CompactionOp{
			{Action: session.CompactDrop, FromSeq: 2, ToSeq: 3, Note: "noisy call"},
			{Action: session.CompactKeep, FromSeq: 4, ToSeq: 4},
		},
	}
	items, upTo, err := MaterializePlan(store, plan)
	if err != nil {
		t.Fatalf("MaterializePlan failed: %v", err)
	}
	// The newest model response (seq 5) stays uncompacted.
	if upTo != 4 {
		t.Fatalf("expected upTo=4, got %d", upTo)
	}
	// Every materialized item must be a clean MessageItem (no dangling tool calls or encrypted reasoning).
	var joined strings.Builder
	for _, it := range items {
		if it.Kind != session.KindMessage {
			t.Fatalf("expected protocol-safe MessageItem, got %s", it.Kind)
		}
		joined.WriteString(it.TextContent())
		joined.WriteByte('\n')
	}
	all := joined.String()
	if !strings.Contains(all, "Design spec v1") || !strings.Contains(all, "[Dropped seq 2..3: noisy call]") || !strings.Contains(all, "exact schema dump line 1") || strings.Contains(all, "Done step 1.") {
		t.Fatalf("unexpected materialized text:\n%s", all)
	}
}

func TestRunAutoCompactionRetriesAndFallsBackToFullSummary(t *testing.T) {
	store := seedSession(t)
	planJSON, _ := json.Marshal(Plan{
		DefaultAction: "tier1_prune_tools",
		Reason:        "prune tools",
		Ops:           []session.CompactionOp{},
	})

	// All 4 plan attempts (initial + 3 retries) stay over 100k -> must fall back automatically to full summary.
	fp := &scriptedProvider{
		streamReplies: []string{
			string(planJSON),
			string(planJSON),
			string(planJSON),
			string(planJSON),
			"Concise full handoff summary of turn 1.",
		},
		probeCounts: []int{150_000, 130_000, 115_000, 105_000, 42_000},
	}

	out, err := RunAutoOrManual(context.Background(), fp, store, Options{
		Model:        "test/main",
		Effort:       "high",
		SystemPrompt: "You are ace.",
		CurrentInput: 410_000,
		TurnID:       1,
		StepID:       "s1",
	})
	if err != nil {
		t.Fatalf("RunAutoOrManual failed: %v", err)
	}
	if !out.UsedFallback {
		t.Fatal("expected automatic Tier 2 full-summary fallback after 3 trim retries")
	}
	if out.Checkpoint.Tier != "tier2_full" || out.Checkpoint.AfterTokens != 42_000 {
		t.Fatalf("unexpected fallback checkpoint: %+v", out.Checkpoint)
	}
	// Verify retry prompt passed exact measured count (150000) and target (100000).
	if len(fp.lastInputs) < 2 {
		t.Fatalf("expected retry calls, got %d", len(fp.lastInputs))
	}
	retryTail := fp.lastInputs[1][len(fp.lastInputs[1])-1].TextContent()
	if !strings.Contains(retryTail, "150000") || !strings.Contains(retryTail, "100000") {
		t.Fatalf("retry prompt missing exact current/target counts: %s", retryTail)
	}
}

func TestRunAutoCompactionSucceedsOnSecondAttempt(t *testing.T) {
	store := seedSession(t)
	plan1, _ := json.Marshal(Plan{DefaultAction: "keep", Reason: "first try"})
	plan2, _ := json.Marshal(Plan{
		Preset:        "tier2_full",
		DefaultAction: "drop",
		Reason:        "trimmed",
		Ops: []session.CompactionOp{
			{Action: session.CompactSummarize, FromSeq: 1, ToSeq: 5, Summary: "Turn 1 distilled."},
		},
	})

	fp := &scriptedProvider{
		streamReplies: []string{string(plan1), string(plan2)},
		probeCounts:   []int{120_000, 82_000},
	}

	out, err := RunAutoOrManual(context.Background(), fp, store, Options{
		Model:        "test/main",
		Effort:       "medium",
		SystemPrompt: "You are ace.",
		CurrentInput: 405_000,
		TurnID:       1,
		StepID:       "s1",
	})
	if err != nil {
		t.Fatalf("RunAutoOrManual failed: %v", err)
	}
	if out.UsedFallback || out.Checkpoint.Retries != 1 || out.Checkpoint.AfterTokens != 82_000 {
		t.Fatalf("unexpected compaction outcome: %+v", out)
	}
	// The summary replaces seq 1..4; the newest response (seq 5) stays as is.
	active := store.ActiveContext("You are ace.")
	if len(active) != 3 || !strings.Contains(active[1].TextContent(), "[Summary of seq 1..4]") || active[2].TextContent() != "Done step 1." {
		t.Fatalf("active context not updated cleanly: %+v", active)
	}
}

func TestSecondCompactionCanDropPreviousCheckpointAndShowsItInManifest(t *testing.T) {
	store := seedSession(t)
	_, err := store.AppendCompaction(1, "s1", session.CompactionCheckpoint{
		UpToSeq: 5,
		Tier:    "tier1_prune_tools",
		MaterializedItems: []session.Item{
			{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "OLD_CHECKPOINT_BLOB"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.AppendItem(2, "s2", session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleUser,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: "Turn 2 request"}},
	})

	// Retaining previous checkpoint by default:
	kept, _, err := MaterializePlan(store, Plan{DefaultAction: "keep"})
	if err != nil {
		t.Fatal(err)
	}
	foundOld := false
	for _, it := range kept {
		if strings.Contains(it.TextContent(), "OLD_CHECKPOINT_BLOB") {
			foundOld = true
		}
	}
	if !foundOld {
		t.Fatal("expected previous checkpoint retained when DropPreviousCheckpoint is false")
	}

	// Dropping previous checkpoint explicitly:
	replaced, _, err := MaterializePlan(store, Plan{DefaultAction: "keep", DropPreviousCheckpoint: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range replaced {
		if strings.Contains(it.TextContent(), "OLD_CHECKPOINT_BLOB") {
			t.Fatal("expected previous checkpoint dropped when DropPreviousCheckpoint is true")
		}
	}

	// Compaction prompt must disclose carried checkpoint bytes to the model.
	prevCP, _ := store.LastCompaction()
	prompt := buildCompactionPrompt(store.BuildActiveManifest(), prevCP, 0, 410_000, "")
	if !strings.Contains(prompt, "Previous compaction checkpoint carried in context") || !strings.Contains(prompt, "drop_previous_checkpoint") {
		t.Fatalf("expected previous checkpoint disclosure in compaction prompt:\n%s", prompt)
	}
}

func TestRunAutoCompactionPreservesToolsWithToolChoiceNoneForPromptCache(t *testing.T) {
	store := seedSession(t)
	planJSON, _ := json.Marshal(Plan{DefaultAction: "tier1_prune_tools", Reason: "prune"})
	fp := &scriptedProvider{
		streamReplies: []string{string(planJSON)},
		probeCounts:   []int{45_000},
	}
	tools := []provider.ToolDefinition{
		{Name: "shell", Description: "run", Parameters: json.RawMessage(`{"type":"object"}`)},
	}
	_, err := RunAutoOrManual(context.Background(), fp, store, Options{
		Model:        "test/main",
		Effort:       "high",
		SystemPrompt: "You are ace.",
		Tools:        tools,
		CurrentInput: 405_000,
		TurnID:       1,
		StepID:       "s1",
	})
	if err != nil {
		t.Fatalf("RunAutoOrManual failed: %v", err)
	}
	if len(fp.lastReqs) != 1 || fp.lastReqs[0].DisableTools || len(fp.lastReqs[0].Tools) != 1 || fp.lastReqs[0].ToolChoice != "none" {
		t.Fatalf("expected compaction call to preserve tools with tool_choice=none for prefix cache, got %+v", fp.lastReqs)
	}
}

func TestCompactionKeepsToolResultAttachmentsAndAvoidsSeveredReasoningBoundary(t *testing.T) {
	store, err := session.Create(t.TempDir(), "sess-comp-mm")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.AppendItem(1, "s1", session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleUser,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: "Inspect diagram"}},
	})
	_, _ = store.AppendItem(1, "s1", session.Item{
		Kind:      session.KindToolCall,
		CallID:    "c-img",
		ToolName:  "view_attachment",
		Arguments: `{"path":"arch.png"}`,
	})
	_, _ = store.AppendItem(1, "s1", session.Item{
		Kind:       session.KindToolResult,
		CallID:     "c-img",
		ToolName:   "view_attachment",
		OutputText: "Loaded attachment arch.png",
		Attachments: []session.ContentPart{
			{Kind: session.PartImage, MIMEType: "image/png", DataBase64: "AAAA", Filename: "arch.png"},
		},
	})
	// Turn 2 has a reasoning item immediately preceding an assistant reply.
	_, _ = store.AppendItem(2, "s2", session.Item{
		Kind:             session.KindReasoning,
		ReasoningID:      "rs_2",
		EncryptedContent: "enc_2",
	})
	_, _ = store.AppendItem(2, "s2", session.Item{
		Kind:      session.KindToolCall,
		CallID:    "c-open",
		ToolName:  "shell",
		Arguments: `{"command":"ls"}`,
	})

	// With c-open still unpaired at the tail, adjustCutoffToCleanBoundary must step
	// back past BOTH c-open (seq 5) AND its paired reasoning item rs_2 (seq 4), stopping at seq 3.
	items, upTo, err := MaterializePlan(store, Plan{
		DefaultAction: "drop",
		Ops: []session.CompactionOp{
			{Action: session.CompactKeep, FromSeq: 3, ToSeq: 3},
		},
	})
	if err != nil {
		t.Fatalf("MaterializePlan failed: %v", err)
	}
	if upTo != 3 {
		t.Fatalf("expected clean cutoff at seq 3 (not severing seq 4 reasoning from seq 5 tool_call), got %d", upTo)
	}
	keptAttachment := false
	for _, it := range items {
		if it.AttachmentCount() == 1 {
			keptAttachment = true
		}
	}
	if !keptAttachment {
		t.Fatalf("expected kept KindToolResult attachment preserved in materialized items, got %+v", items)
	}
}

func TestVerifyAndCommitAgentPlanPairsInFlightToolCallsAndAvoidsSeveringAssistantBatch(t *testing.T) {
	store := seedSession(t) // seq 1..5 completed Turn 1
	// Turn 2: [user message (6), Step 1: KindReasoning(7), KindMessage(8, commentary), KindToolCall(9, compact_context)]
	_, _ = store.AppendItem(2, "s2", session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleUser,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: "Continue and compact old logs"}},
	})
	_, _ = store.AppendItem(2, "s2", session.Item{
		Kind:             session.KindReasoning,
		ReasoningID:      "rs_live",
		EncryptedContent: "enc_live",
	})
	_, _ = store.AppendItem(2, "s2", session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleAssistant,
		Phase: "commentary",
		Parts: []session.ContentPart{{Kind: session.PartText, Text: "Compacting noisy logs first."}},
	})
	_, _ = store.AppendItem(2, "s2", session.Item{
		Kind:      session.KindToolCall,
		CallID:    "call_compact_live",
		ToolName:  "compact_context",
		Arguments: `{"preset":"tier1_prune_tools"}`,
	})

	fp := &scriptedProvider{probeCounts: []int{120_000, 48_000}}

	// Attempt 1: over 100k -> must NOT commit to store.
	committed, after, _, _, err := VerifyAndCommitAgentPlan(context.Background(), fp, store, Options{
		Model:        "test/main",
		Effort:       "high",
		SystemPrompt: "System",
		CurrentInput: 200_000,
		TurnID:       2,
		StepID:       "s2",
	}, Plan{Preset: "tier1_prune_tools"})
	if err != nil {
		t.Fatalf("VerifyAndCommitAgentPlan failed: %v", err)
	}
	if committed || after != 120_000 {
		t.Fatalf("expected over-budget plan not to commit, committed=%v after=%d", committed, after)
	}
	if cp, seq := store.LastCompaction(); seq != 0 || cp != nil {
		t.Fatal("over-budget plan must not persist a compaction record")
	}

	// Verify ProbeInputTokens received a synthetically paired KindToolResult for call_compact_live!
	if len(fp.lastProbeReqs) != 1 {
		t.Fatalf("expected 1 probe request, got %d", len(fp.lastProbeReqs))
	}
	openProbeCalls := make(map[string]int)
	for _, it := range fp.lastProbeReqs[0].Input {
		if it.Kind == session.KindToolCall {
			openProbeCalls[it.CallID]++
		} else if it.Kind == session.KindToolResult {
			openProbeCalls[it.CallID]--
		}
	}
	if openProbeCalls["call_compact_live"] != 0 {
		t.Fatalf("expected in-flight compact_context call to be paired in ProbeInputTokens input, got counts %+v", openProbeCalls)
	}

	// Attempt 2: under 100k -> commits cleanly, backing up before the ENTIRE live assistant step [seq 7,8,9] to seq 6!
	committed, after, _, cp, err := VerifyAndCommitAgentPlan(context.Background(), fp, store, Options{
		Model:        "test/main",
		Effort:       "high",
		SystemPrompt: "System",
		CurrentInput: 200_000,
		TurnID:       2,
		StepID:       "s2",
	}, Plan{Preset: "tier1_prune_tools", Reason: "pruned"})
	if err != nil || !committed || after != 48_000 {
		t.Fatalf("expected under-budget plan to commit, committed=%v after=%d err=%v", committed, after, err)
	}
	if cp.UpToSeq != 6 {
		t.Fatalf("expected cutoff at seq 6 so [Reasoning(7), AssistantMsg(8), ToolCall(9)] stay intact together, got UpToSeq=%d", cp.UpToSeq)
	}
}

func TestNarrowOverrideAtSpanStartDuplicateCallIDsAndDropPrevWithSummary(t *testing.T) {
	store := seedSession(t) // seq 1..5

	// 1. Narrow keep 1..1 must NOT be overwritten by broader summarize 1..5 starting at FromSeq=1!
	items, _, err := MaterializePlan(store, Plan{
		DefaultAction: "drop",
		Ops: []session.CompactionOp{
			{Action: session.CompactSummarize, FromSeq: 1, ToSeq: 5, Summary: "Summary of rest"},
			{Action: session.CompactKeep, FromSeq: 1, ToSeq: 1},
		},
	})
	if err != nil {
		t.Fatalf("MaterializePlan failed: %v", err)
	}
	var combined strings.Builder
	for _, it := range items {
		combined.WriteString(it.TextContent() + "\n")
	}
	if !strings.Contains(combined.String(), "Design spec v1") || !strings.Contains(combined.String(), "Summary of rest") {
		t.Fatalf("expected narrow keep 1..1 preserved alongside broader summarize 1..5, got:\n%s", combined.String())
	}

	// 2. Commit checkpoint up to seq 5, append Turn 2 (seq 6..7), then drop_previous_checkpoint=true with summarize 1..5!
	_, err = store.AppendCompaction(1, "s1", session.CompactionCheckpoint{
		UpToSeq:           5,
		Tier:              "tier1_prune_tools",
		MaterializedItems: items,
	})
	if err != nil {
		t.Fatal(err)
	}
	msgRec, err := store.AppendItem(2, "s2", session.Item{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Turn 2 msg"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Duplicate reused short call IDs ("dup") in Turn 2: two calls, only one result so far -> boundary must back up before BOTH "dup" calls!
	_, _ = store.AppendItem(2, "s2", session.Item{Kind: session.KindToolCall, CallID: "dup", ToolName: "shell", Arguments: `{}`})
	_, _ = store.AppendItem(2, "s2", session.Item{Kind: session.KindToolCall, CallID: "dup", ToolName: "shell", Arguments: `{}`})
	_, _ = store.AppendItem(2, "s2", session.Item{Kind: session.KindToolResult, CallID: "dup", ToolName: "shell", OutputText: "ok 1"})

	items2, upTo2, err := MaterializePlan(store, Plan{
		DefaultAction:          "keep",
		DropPreviousCheckpoint: true,
		Ops: []session.CompactionOp{
			{Action: session.CompactSummarize, FromSeq: 1, ToSeq: 5, Summary: "Re-summarized prior checkpoint 1..5"},
		},
	})
	if err != nil {
		t.Fatalf("MaterializePlan with DropPreviousCheckpoint summary failed: %v", err)
	}
	if upTo2 != msgRec.Seq {
		t.Fatalf("expected duplicate CallID reference counting to stop at seq %d before the 2 calls / 1 result batch, got %d", msgRec.Seq, upTo2)
	}
	var combined2 strings.Builder
	for _, it := range items2 {
		combined2.WriteString(it.TextContent() + "\n")
	}
	if !strings.Contains(combined2.String(), "Re-summarized prior checkpoint 1..5") || !strings.Contains(combined2.String(), "Turn 2 msg") {
		t.Fatalf("expected summary over dropped prior checkpoint 1..5 preserved, got:\n%s", combined2.String())
	}
}

func TestKeepRecentTurnsValidationAndFullSummaryFallbackRejectsUnverifiedOrIncomplete(t *testing.T) {
	store := seedSession(t) // only 1 turn in active
	if _, _, err := MaterializePlan(store, Plan{KeepRecentTurns: 1}); err == nil {
		t.Fatal("expected KeepRecentTurns >= active turns without prior checkpoint drop to return error")
	}

	// Full-summary fallback must reject probe failures rather than committing AfterTokens=0,
	// and must never commit an EventIncomplete truncated summary.
	planJSON, _ := json.Marshal(Plan{DefaultAction: "keep"})
	fpProbeErr := &scriptedProvider{
		streamReplies: []string{string(planJSON), string(planJSON), string(planJSON), string(planJSON), "Summary text"},
		probeCounts:   []int{150_000, 150_000, 150_000, 150_000},
		probeErrs:     []error{nil, nil, nil, nil, errors.New("503 probe down")},
	}
	if _, err := RunAutoOrManual(context.Background(), fpProbeErr, store, Options{Model: "m", Effort: "low", TurnID: 1}); err == nil {
		t.Fatal("expected RunAutoOrManual to fail when fallback ProbeInputTokens fails rather than committing AfterTokens=0")
	}

	fpIncomplete := &scriptedProvider{
		streamReplies:     []string{string(planJSON), string(planJSON), string(planJSON), string(planJSON), "Truncated summary..."},
		streamIncompletes: []bool{false, false, false, false, true},
		probeCounts:       []int{150_000, 150_000, 150_000, 150_000, 40_000},
	}
	cutStore := seedSession(t)
	cut, err := RunAutoOrManual(context.Background(), fpIncomplete, cutStore, Options{Model: "m", Effort: "low", TurnID: 1})
	if err != nil {
		t.Fatalf("expected a truncated full summary to end in the model-free fallback, got %v", err)
	}
	if !strings.Contains(cut.Checkpoint.Reason, "cut off or blocked") || strings.Contains(joinedText(cut.Checkpoint.MaterializedItems), "Truncated summary") {
		t.Fatalf("the truncated summary must not be committed, got %+v", cut.Checkpoint)
	}

	// ToolChoice="none" 400 fallback to DisableTools=true in callStructuredCompaction:
	fpToolChoice400 := &scriptedProvider{
		streamErrs:    []error{&provider.APIError{StatusCode: 400, Message: "tool_choice none unsupported"}, nil},
		streamReplies: []string{"", string(planJSON)},
		probeCounts:   []int{40_000},
	}
	tools := []provider.ToolDefinition{{Name: "shell", Description: "run", Parameters: json.RawMessage(`{"type":"object"}`)}}
	out, err := RunAutoOrManual(context.Background(), fpToolChoice400, store, Options{Model: "m", Effort: "low", Tools: tools, TurnID: 1})
	if err != nil || out.Checkpoint.AfterTokens != 40_000 {
		t.Fatalf("expected tool_choice=none 400 fallback to succeed with DisableTools=true, out=%+v err=%v", out, err)
	}
	if len(fpToolChoice400.lastReqs) < 2 || !fpToolChoice400.lastReqs[1].DisableTools {
		t.Fatalf("expected second compaction attempt to set DisableTools=true, got %+v", fpToolChoice400.lastReqs)
	}
}
