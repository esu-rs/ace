package engine

import (
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

func empty() scriptedStep {
	return scriptedStep{items: []session.Item{{Kind: session.KindReasoning, ReasoningText: "Hmm."}}}
}

func boardNotices(eng *Engine) string {
	board, _, _, _ := eng.Snapshot()
	var b strings.Builder
	for _, tb := range board.Turns {
		for _, st := range tb.Steps {
			for _, n := range st.Narrations {
				if n.Kind == "notice" {
					b.WriteString(n.Text + "\n")
				}
			}
		}
	}
	return b.String()
}

func TestEmptyReplyIsAskedForAgainOnce(t *testing.T) {
	t.Run("then answered", func(t *testing.T) {
		mp := &scriptedProvider{steps: []scriptedStep{empty(), {items: []session.Item{say("Here it is.")}}}}
		eng, _, _ := newScriptedEngine(t, mp)
		runTurnAndWait(t, eng, "question")
		if mp.mainRequests != 2 || !strings.Contains(boardNotices(eng), "asking it once more") {
			t.Fatalf("expected one retry with a notice, got %d requests and %q", mp.mainRequests, boardNotices(eng))
		}
	})
	t.Run("then empty again", func(t *testing.T) {
		mp := &scriptedProvider{steps: []scriptedStep{empty(), empty(), {items: []session.Item{say("Must not be asked for.")}}}}
		eng, _, _ := newScriptedEngine(t, mp)
		runTurnAndWait(t, eng, "question")
		if mp.mainRequests != 2 || !strings.Contains(boardNotices(eng), "ends without an answer") {
			t.Fatalf("expected the turn to end with a notice after one retry, got %d requests and %q", mp.mainRequests, boardNotices(eng))
		}
	})
	t.Run("after the finished summary", func(t *testing.T) {
		done := session.Item{Kind: session.KindToolCall, CallID: "c1", ToolName: "update_board", Arguments: `{"finished_summary":"All done."}`}
		mp := &scriptedProvider{steps: []scriptedStep{{items: []session.Item{done}}, empty()}}
		eng, _, _ := newScriptedEngine(t, mp)
		runTurnAndWait(t, eng, "question")
		if mp.mainRequests != 2 || strings.Contains(boardNotices(eng), "empty reply") {
			t.Fatalf("a turn with a finished summary may end silently, got %d requests and %q", mp.mainRequests, boardNotices(eng))
		}
	})
}

// An answer to one prompt never resolves a later one, even if the provider
// reused the call ID.
func TestLateAnswerDoesNotResolveALaterPrompt(t *testing.T) {
	eng, _, _ := newScriptedEngine(t, &scriptedProvider{})
	approvals, decisions := make(chan approvalReply, 1), make(chan decisionReply, 1)
	eng.mu.Lock()
	eng.pendingApproval, eng.approvalCh = &ApprovalPrompt{CallID: "call_1", CallSeq: 20}, approvals
	eng.pendingDecision, eng.decisionCh = &hitl.DecisionCard{CallID: "call_1", CallSeq: 20}, decisions
	eng.mu.Unlock()
	for _, seq := range []int64{0, 10} {
		eng.ResolveApproval(seq, true, "")
		eng.SubmitDecision(seq, nil, "")
		eng.AskDecisionClarification(seq, "why?", nil)
	}
	if len(approvals) != 0 || len(decisions) != 0 {
		t.Fatal("an answer to another prompt was accepted")
	}
	eng.ResolveApproval(20, true, "")
	eng.SubmitDecision(20, nil, "")
	if len(approvals) != 1 || len(decisions) != 1 {
		t.Fatal("the answer to the pending prompt was not accepted")
	}
}

// A cut-off response already has its own notice and is not asked for again.
func TestCutOffEmptyReplyIsNotRetried(t *testing.T) {
	p := &serverToolProvider{responses: [][]provider.StreamEvent{{
		{Type: provider.EventReasoningDelta, Delta: "Thinking"},
		{Type: provider.EventIncomplete, IncompleteReason: "max_output_tokens", Usage: &provider.Usage{InputTokens: 100}},
	}}}
	eng := newServerToolEngine(t, p, nil)
	runTurnAndWait(t, eng, "question")
	if len(p.mainReqs) != 1 || !strings.Contains(boardNotices(eng), "cut off (max_output_tokens)") {
		t.Fatalf("expected one request and the cut-off notice, got %d and %q", len(p.mainReqs), boardNotices(eng))
	}
}
