package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

// checkCoverage verifies that the applied spans of p cover each of its items
// once, in order.
func checkCoverage(t *testing.T, p Progress) {
	t.Helper()
	if p.Draft {
		t.Fatalf("expected an applied plan, got a draft: %+v", p)
	}
	next, items := int64(1), 0
	for _, sp := range p.Spans {
		if sp.FromSeq != next || sp.ToSeq < sp.FromSeq {
			t.Fatalf("spans must be contiguous from seq 1, got %+v", p.Spans)
		}
		next = sp.ToSeq + 1
		items += sp.Items
	}
	if last := p.Items[len(p.Items)-1].ToSeq; next != last+1 || items != len(p.Items) {
		t.Fatalf("spans cover %d items through seq %d, want %d through %d: %+v", items, next-1, len(p.Items), last, p.Spans)
	}
}

func TestProgressReportsWhatThePlanDoes(t *testing.T) {
	store := seedSession(t)
	first, _ := json.Marshal(Plan{DefaultAction: "keep"})
	second, _ := json.Marshal(Plan{DefaultAction: "tier1_prune_tools", Ops: []session.CompactionOp{
		{Action: session.CompactSummarize, FromSeq: 2, ToSeq: 3, Summary: "Read\nthe big log."},
		{Action: session.CompactDrop, FromSeq: 4, ToSeq: 4, Note: "old dump"},
	}})
	fp := &scriptedProvider{
		streamReplies: []string{string(first), string(second)},
		probeCounts:   []int{150_000, 42_000},
	}
	var got []Progress
	if _, err := RunAutoOrManual(context.Background(), fp, store, Options{
		Model: "m", CurrentInput: 410_000, TurnID: 1, StepID: "s1",
		OnProgress: func(p Progress) { got = append(got, p) },
	}); err != nil {
		t.Fatal(err)
	}

	type step struct {
		stage   Stage
		attempt int
	}
	var steps []step
	for _, p := range got {
		s := step{p.Stage, p.Attempt}
		if len(steps) == 0 || steps[len(steps)-1] != s {
			steps = append(steps, s)
		}
		if p.Method != MethodPlan || p.Attempts != MaxTrimRetries+1 || p.BeforeTokens != 410_000 || p.TargetTokens != TargetMaxTokens || p.Started.IsZero() || p.Detail == "" {
			t.Fatalf("unexpected progress: %+v", p)
		}
		if len(p.Items) != 5 || p.Items[2].Label != "shell call" || p.Items[0].Label != "user message" || p.Items[0].Bytes != len("Design spec v1") {
			t.Fatalf("progress must list the active items, got %+v", p.Items)
		}
	}
	want := []step{{StageWrite, 1}, {StageApply, 1}, {StageMeasure, 1}, {StageWrite, 2}, {StageApply, 2}, {StageMeasure, 2}, {StageCommit, 2}}
	if !reflect.DeepEqual(steps, want) {
		t.Fatalf("stages = %+v, want %+v", steps, want)
	}

	var draft *Progress
	for i := range got {
		if got[i].Draft && got[i].Attempt == 2 {
			draft = &got[i]
		}
		if got[i].Attempt == 1 && got[i].Stage == StageWrite && len(got[i].Candidates) != 0 {
			t.Fatal("nothing is measured before the first plan")
		}
	}
	if draft == nil || draft.WrittenBytes != len(second) || len(draft.Spans) != 2 ||
		draft.Spans[0] != (Span{FromSeq: 2, ToSeq: 3, Action: session.CompactSummarize, Note: "Read the big log.", Items: 2, Bytes: draft.Items[1].Bytes + draft.Items[2].Bytes}) {
		t.Fatalf("the ops the model has written must show while it writes, got %+v", draft)
	}

	last := got[len(got)-1]
	checkCoverage(t, last)
	var actions []session.CompactionAction
	for _, sp := range last.Spans {
		actions = append(actions, sp.Action)
	}
	if want := []session.CompactionAction{session.CompactKeep, session.CompactSummarize, session.CompactDrop, Untouched}; !reflect.DeepEqual(actions, want) {
		t.Fatalf("applied actions = %v, want %v", actions, want)
	}
	if want := []Candidate{{Method: MethodPlan, Attempt: 1, Tokens: 150_000}, {Method: MethodPlan, Attempt: 2, Tokens: 42_000, Fits: true}}; !reflect.DeepEqual(last.Candidates, want) {
		t.Fatalf("candidates = %+v, want %+v", last.Candidates, want)
	}
	// Earlier snapshots keep what they reported.
	for _, p := range got {
		if p.Attempt == 1 && len(p.Candidates) > 1 {
			t.Fatalf("a later measurement changed an earlier snapshot: %+v", p)
		}
	}
}

func TestProgressOfFallbacks(t *testing.T) {
	tooLong := &provider.APIError{StatusCode: 400, Message: "maximum context length exceeded"}
	if !provider.IsContextLengthError(tooLong) {
		t.Fatal("test setup: expected a context-length error")
	}

	// The plan fails, so the model writes one summary.
	var got []Progress
	opts := Options{Model: "m", TurnID: 1, StepID: "s1", OnProgress: func(p Progress) { got = append(got, p) }}
	fp := &scriptedProvider{streamErrs: []error{errors.New("plan failed")}, streamReplies: []string{"", "The summary."}, probeCounts: []int{42_000}}
	if _, err := RunAutoOrManual(context.Background(), fp, seedSession(t), opts); err != nil {
		t.Fatal(err)
	}
	last := got[len(got)-1]
	checkCoverage(t, last)
	if last.Method != MethodSummary || last.Excerpt != "The summary." || !strings.Contains(last.Detail, "plan failed") || last.Spans[0].Action != session.CompactSummarize {
		t.Fatalf("unexpected progress of the full summary: %+v", last)
	}

	// The context is too large for any model call.
	got = nil
	fp = &scriptedProvider{streamErrs: []error{tooLong}, probeErrs: []error{tooLong}, probeCounts: []int{0, 60_000}}
	if _, err := RunAutoOrManual(context.Background(), fp, seedSession(t), opts); err != nil {
		t.Fatal(err)
	}
	last = got[len(got)-1]
	checkCoverage(t, last)
	want := []Candidate{{Method: MethodModelFree, Attempt: 1, OverWindow: true}, {Method: MethodModelFree, Attempt: 2, Tokens: 60_000, Fits: true}}
	if last.Method != MethodModelFree || last.Stage != StageCommit || !reflect.DeepEqual(last.Candidates, want) {
		t.Fatalf("unexpected progress of the model-free fallback: %+v", last)
	}
}

func TestProgressOfAgentPlanOverACheckpoint(t *testing.T) {
	store := seedSession(t)
	if _, err := store.AppendCompaction(1, "s1", session.CompactionCheckpoint{
		UpToSeq:           4,
		Tier:              "tier1_prune_tools",
		MaterializedItems: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "OLD"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	var last Progress
	committed, _, _, _, err := VerifyAndCommitAgentPlan(context.Background(), &scriptedProvider{}, store,
		Options{Model: "m", TurnID: 1, StepID: "s1", OnProgress: func(p Progress) { last = p }},
		Plan{DropPreviousCheckpoint: true, IncludeTail: true, Ops: []session.CompactionOp{{Action: session.CompactSummarize, FromSeq: 1, ToSeq: 2, Summary: "start"}}})
	if err != nil || !committed {
		t.Fatalf("committed=%v err=%v", committed, err)
	}
	if last.Method != MethodAgent || last.Stage != StageCommit || last.Items[0] != (ProgressItem{FromSeq: 1, ToSeq: 4, Label: "previous checkpoint", Bytes: 3}) {
		t.Fatalf("unexpected progress: %+v", last)
	}
	if len(last.Spans) < 2 || last.Spans[0].Action != session.CompactSummarize || last.Spans[0].ToSeq != 2 || last.Spans[1].Action != session.CompactDrop || last.Spans[1].FromSeq != 3 {
		t.Fatalf("the replaced checkpoint must show as a summary and a tombstone, got %+v", last.Spans)
	}
	// Neither span covers the whole checkpoint, so its size belongs to none.
	if last.Spans[0].Bytes != 0 || last.Spans[1].Bytes != 0 {
		t.Fatalf("part of a checkpoint has no known size, got %+v", last.Spans)
	}
}

func TestPartialOps(t *testing.T) {
	ops := []session.CompactionOp{
		{Action: session.CompactDrop, FromSeq: 2, ToSeq: 3, Note: `quotes " and braces }]`},
		{Action: session.CompactSummarize, FromSeq: 4, ToSeq: 9, Summary: "line\nbreak"},
	}
	raw, _ := json.Marshal(map[string]any{"preset": "", "keep_recent_turns": 12, "ops": ops, "reason": "z"})
	full := "```json\n" + string(raw)
	seen := 0
	for i := range len(full) + 1 {
		got := partialOps(full[:i])
		if len(got) < seen || len(got) > len(ops) || (len(got) > 0 && !reflect.DeepEqual(got, ops[:len(got)])) {
			t.Fatalf("after %d bytes: got %+v following %d ops", i, got, seen)
		}
		seen = len(got)
	}
	if seen != len(ops) {
		t.Fatalf("got %d of %d ops from the whole plan", seen, len(ops))
	}
	for _, s := range []string{"", "no json", "[1,2]", `{"ops":{}}`, `{"ops":"x"}`} {
		if got := partialOps(s); len(got) != 0 {
			t.Errorf("partialOps(%q) = %+v", s, got)
		}
	}
}

func TestLastRunes(t *testing.T) {
	for _, c := range []struct {
		s    string
		n    int
		want string
	}{{"héllo", 4, "éllo"}, {"abc", 9, "abc"}, {"abc", 0, ""}, {"", 3, ""}} {
		if got := lastRunes(c.s, c.n); got != c.want {
			t.Errorf("lastRunes(%q, %d) = %q, want %q", c.s, c.n, got, c.want)
		}
	}
}
