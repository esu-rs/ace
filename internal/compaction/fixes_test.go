package compaction

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

func joinedText(items []session.Item) string {
	var b strings.Builder
	for _, it := range items {
		b.WriteString(it.TextContent())
		b.WriteByte('\n')
	}
	return b.String()
}

// seedWithCheckpoint returns a store whose seq 1..5 are compacted into a
// checkpoint (seq 6), followed by turn 2: user (7), call (8), result (9),
// and the newest response (10).
func seedWithCheckpoint(t *testing.T) *session.Store {
	t.Helper()
	store := seedSession(t)
	if _, err := store.AppendCompaction(1, "s1", session.CompactionCheckpoint{
		UpToSeq:           5,
		Tier:              "tier1_prune_tools",
		MaterializedItems: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "OLD_CHECKPOINT_BLOB"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, it := range []session.Item{
		{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Turn 2 request"}}},
		{Kind: session.KindToolCall, CallID: "c2", ToolName: "shell", Arguments: `{"command":"ls"}`},
		{Kind: session.KindToolResult, CallID: "c2", ToolName: "shell", OutputText: "listing"},
		{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Turn 2 answer"}}},
	} {
		if _, err := store.AppendItem(2, "s2", it); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func TestMaterializePlanRejectsOpsThatChangeNothing(t *testing.T) {
	store := seedWithCheckpoint(t)
	cases := []struct {
		name string
		plan Plan
		want string
	}{
		{"nonexistent seqs", Plan{Ops: []session.CompactionOp{{Action: session.CompactSummarize, FromSeq: 500, ToSeq: 900, Summary: "x"}}}, "covers no item"},
		{"protected newest response", Plan{Ops: []session.CompactionOp{{Action: session.CompactDrop, FromSeq: 10, ToSeq: 10}}}, "seq 10 onward stays uncompacted"},
		{"carried checkpoint", Plan{Ops: []session.CompactionOp{{Action: session.CompactDrop, FromSeq: 1, ToSeq: 3}}}, "drop_previous_checkpoint=true"},
		{"keep on replaced checkpoint", Plan{DropPreviousCheckpoint: true, Ops: []session.CompactionOp{{Action: session.CompactKeep, FromSeq: 1, ToSeq: 1}}}, "cannot be kept"},
	}
	for _, tc := range cases {
		if _, _, err := MaterializePlan(store, tc.plan); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: expected error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestReplacedCheckpointLeavesTombstonesInOrder(t *testing.T) {
	store := seedWithCheckpoint(t)

	// No ops: the whole replaced checkpoint gets a tombstone.
	items, upTo, err := MaterializePlan(store, Plan{Preset: "tier2_full"})
	if err != nil {
		t.Fatal(err)
	}
	all := joinedText(items)
	if upTo != 9 || !strings.Contains(all, "[Dropped seq 1..5: previously compacted context") || strings.Contains(all, "OLD_CHECKPOINT_BLOB") {
		t.Fatalf("expected a tombstone for seq 1..5 (upTo %d):\n%s", upTo, all)
	}

	// A summary of part of the old range plus a drop spanning old and new
	// ranges: the uncovered rest is tombstoned, in seq order.
	items, _, err = MaterializePlan(store, Plan{DropPreviousCheckpoint: true, DefaultAction: "keep", Ops: []session.CompactionOp{
		{Action: session.CompactSummarize, FromSeq: 1, ToSeq: 2, Summary: "Spec v1 agreed."},
		{Action: session.CompactDrop, FromSeq: 4, ToSeq: 8, Note: "old listing"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	all = joinedText(items)
	order := []string{"[Summary of seq 1..2]", "[Dropped seq 3: previously compacted", "[Dropped seq 4..5: old listing]", "[Dropped seq 7..8: old listing]", "(c2)]\nlisting"}
	pos := -1
	for _, want := range order {
		i := strings.Index(all, want)
		if i <= pos {
			t.Fatalf("expected %q after position %d in:\n%s", want, pos, all)
		}
		pos = i
	}
}

func TestMaterializePlanProtectsNewestResponseAndItsResults(t *testing.T) {
	store := seedSession(t) // 1 user, 2 reasoning, 3 call, 4 result, 5 answer
	for _, it := range []session.Item{
		{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "next"}}},
		{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Running it."}}},
		{Kind: session.KindToolCall, CallID: "c9", ToolName: "shell", Arguments: `{"command":"go test"}`},
		{Kind: session.KindToolResult, CallID: "c9", ToolName: "shell", OutputText: "FRESH_RESULT"},
	} {
		if _, err := store.AppendItem(2, "s2", it); err != nil {
			t.Fatal(err)
		}
	}
	items, upTo, err := MaterializePlan(store, Plan{Preset: "tier2_full"})
	if err != nil {
		t.Fatal(err)
	}
	if upTo != 6 || strings.Contains(joinedText(items), "FRESH_RESULT") {
		t.Fatalf("expected seq 7..9 (the newest response and its result) left uncompacted, got upTo %d", upTo)
	}
	if _, err := store.AppendCompaction(2, "s2", session.CompactionCheckpoint{
		UpToSeq:           upTo,
		Tier:              "tier2_full",
		MaterializedItems: items,
	}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range store.ActiveContext("") {
		if it.Kind == session.KindToolResult && it.OutputText == "FRESH_RESULT" {
			found = true
		}
	}
	if !found {
		t.Fatal("the fresh tool result should still be in the active context after commit")
	}
}

func TestContextLengthPlanningErrorUsesModelFreeFallback(t *testing.T) {
	store := seedWithCheckpoint(t)
	tooLong := &provider.APIError{StatusCode: 400, ErrorType: "context_length_exceeded", Message: "too long"}
	fp := &scriptedProvider{
		streamErrs: []error{tooLong},
		// Tier 1 still exceeds the window; dropping everything older fits.
		probeErrs:   []error{tooLong, nil},
		probeCounts: []int{0, 12_000},
	}
	out, err := RunAutoOrManual(context.Background(), fp, store, Options{Model: "m", SystemPrompt: "S", TurnID: 2, StepID: "s2"})
	if err != nil {
		t.Fatalf("RunAutoOrManual: %v", err)
	}
	if fp.streamCalls != 1 {
		t.Fatalf("expected no further model calls after the context-length error, got %d", fp.streamCalls)
	}
	cp := out.Checkpoint
	if !out.UsedFallback || cp.Tier != "tier2_full" || cp.AfterTokens != 12_000 || !strings.Contains(cp.Reason, "model-free") || cp.UpToSeq != 9 {
		t.Fatalf("unexpected model-free checkpoint: %+v", cp)
	}
}

func TestZeroTokenProbeIsNotTreatedAsVerified(t *testing.T) {
	store := seedSession(t)
	fp := &scriptedProvider{probeCounts: []int{0}}
	committed, _, _, _, err := VerifyAndCommitAgentPlan(context.Background(), fp, store, Options{Model: "m"}, Plan{Preset: "tier1_prune_tools"})
	if committed || !errors.Is(err, errZeroProbe) {
		t.Fatalf("expected a zero-token probe to fail verification, got committed=%v err=%v", committed, err)
	}
	if cp, _ := store.LastCompaction(); cp != nil {
		t.Fatal("nothing may be committed on an unverified probe")
	}
}

func TestFullSummaryFallbackRecordsWhyAndHowManyRetries(t *testing.T) {
	store := seedSession(t)
	fp := &scriptedProvider{
		streamErrs:    []error{errors.New("upstream 502")},
		streamReplies: []string{"", "Handoff summary."},
		probeCounts:   []int{30_000},
	}
	out, err := RunAutoOrManual(context.Background(), fp, store, Options{Model: "m", SystemPrompt: "S", TurnID: 1, StepID: "s1"})
	if err != nil {
		t.Fatalf("RunAutoOrManual: %v", err)
	}
	cp := out.Checkpoint
	if cp.Retries != 0 || !strings.Contains(cp.Reason, "the planning call failed: upstream 502") {
		t.Fatalf("expected 0 retries and the real cause, got retries=%d reason=%q", cp.Retries, cp.Reason)
	}
}

func TestFullSummaryFallbackDropsTailProtectionWhenTailAloneExceedsTarget(t *testing.T) {
	store := seedSession(t) // seq 1..5, newest response is seq 5
	fp := &scriptedProvider{
		streamErrs: []error{errors.New("planning call failed")},
		// Attempt 1 (protectTail=true) summarizes seq 1..4, probe still measures 120k (tail alone > 100k);
		// Attempt 2 (protectTail=false) summarizes entire seq 1..5, probe measures 15k -> must succeed!
		streamReplies: []string{"", "Summary without tail.", "Full summary including newest response."},
		probeCounts:   []int{120_000, 15_000},
	}
	out, err := RunAutoOrManual(context.Background(), fp, store, Options{
		Model: "m", SystemPrompt: "S", TurnID: 1, StepID: "s1",
	})
	if err != nil {
		t.Fatalf("RunAutoOrManual wedged instead of dropping tail protection: %v", err)
	}
	if out.Checkpoint.UpToSeq != 5 || out.Checkpoint.AfterTokens != 15_000 {
		t.Fatalf("expected full compaction through seq 5 at 15000 tokens, got %+v", out.Checkpoint)
	}
}

func TestVerifyAndCommitAgentPlanDoesNotFabricateTokenCountOnContextLength(t *testing.T) {
	store := seedSession(t)
	tooLong := &provider.APIError{StatusCode: 400, ErrorType: "context_length_exceeded", Message: "too long"}
	fp := &scriptedProvider{probeErrs: []error{tooLong}}
	committed, after, _, _, err := VerifyAndCommitAgentPlan(context.Background(), fp, store, Options{Model: "m"}, Plan{Preset: "tier1_prune_tools"})
	if err != nil || committed || after >= 0 {
		t.Fatalf("expected committed=false, after=-1 (not fabricated 100001), err=nil; got committed=%v after=%d err=%v", committed, after, err)
	}
}

func TestFullSummaryPromptHasNoBackwardsSeqRangeWhenOnlyPriorCheckpointCompactable(t *testing.T) {
	store := seedSession(t)
	if _, err := store.AppendCompaction(1, "s1", session.CompactionCheckpoint{
		UpToSeq:           5,
		Tier:              "tier1_prune_tools",
		MaterializedItems: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "OLD"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	// Only one post-checkpoint item, which is the newest assistant response (protected tail).
	if _, err := store.AppendItem(2, "s2", session.Item{
		Kind: session.KindMessage, Role: session.RoleAssistant,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: "Latest response"}},
	}); err != nil {
		t.Fatal(err)
	}
	fp := &scriptedProvider{
		streamErrs:    []error{errors.New("plan failed")},
		streamReplies: []string{"", "Summary of prior checkpoint."},
		probeCounts:   []int{12_000},
	}
	if _, err := RunAutoOrManual(context.Background(), fp, store, Options{Model: "m", SystemPrompt: "S", TurnID: 2, StepID: "s2"}); err != nil {
		t.Fatalf("RunAutoOrManual: %v", err)
	}
	if len(fp.lastInputs) < 2 {
		t.Fatalf("expected fallback prompt call")
	}
	prompt := fp.lastInputs[1][len(fp.lastInputs[1])-1].TextContent()
	if strings.Contains(prompt, "plus seq 7..5") || strings.Contains(prompt, "plus seq 6..5") {
		t.Fatalf("backwards seq range in fallback prompt:\n%s", prompt)
	}
}
