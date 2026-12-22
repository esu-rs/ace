package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/reviewer"
	"github.com/esu-rs/ace/internal/session"
)

// longConversation returns turns of one short human message and three agent
// messages of 900 bytes each.
func longConversation(turns int) []session.TopLevelEntry {
	var top []session.TopLevelEntry
	add := func(turn int, role session.Role, text string) {
		top = append(top, session.TopLevelEntry{Seq: int64(len(top) + 1), TurnID: turn, Role: role, Text: text})
	}
	for turn := 1; turn <= turns; turn++ {
		add(turn, session.RoleUser, fmt.Sprintf("Request %d: never touch folder %d.", turn, turn))
		for range 3 {
			add(turn, session.RoleAssistant, strings.Repeat("a", 900))
		}
	}
	return top
}

func reviewerBytes(entries []session.TopLevelEntry) int {
	n := 0
	for _, e := range entries {
		n += len(e.Text)
	}
	return n
}

// An over-long transcript loses the agent's messages first, so every
// constraint of the human's still reaches the reviewer, with a note on what is
// missing.
func TestReviewerTranscriptDropsAgentTextFirst(t *testing.T) {
	top := longConversation(200)
	got := boundReviewerTranscript(top)
	if n := reviewerBytes(got); n > maxReviewerTranscriptBytes {
		t.Fatalf("over budget: %d bytes", n)
	}
	humans, agents := 0, 0
	for _, e := range got {
		switch {
		case e.Via == reviewer.ViaOmission:
		case e.Role == session.RoleUser:
			humans++
		default:
			agents++
		}
	}
	if humans != 200 {
		t.Fatalf("kept %d of 200 human messages", humans)
	}
	if got[1].Via != reviewer.ViaOmission || !strings.Contains(got[1].Text, fmt.Sprintf("%d of the agent's messages and 0 of the human's", 600-agents)) {
		t.Fatalf("expected a note counting the %d missing agent messages, got %+v", 600-agents, got[1])
	}
}

// Human messages go only when they alone are over budget: oldest first, and
// never the initial request, the current turn's request, or the newest entry.
func TestReviewerTranscriptDropsHumanTextLast(t *testing.T) {
	var top []session.TopLevelEntry
	for i := 1; i <= 100; i++ {
		top = append(top,
			session.TopLevelEntry{TurnID: i, Role: session.RoleUser, Text: fmt.Sprintf("Request %d. ", i) + strings.Repeat("h", 4_000)},
			session.TopLevelEntry{TurnID: i, Role: session.RoleAssistant, Text: fmt.Sprintf("Reply %d.", i)})
	}
	got := boundReviewerTranscript(top)
	if n := reviewerBytes(got); n > maxReviewerTranscriptBytes {
		t.Fatalf("over budget: %d bytes", n)
	}
	if !strings.HasPrefix(got[0].Text, "Request 1.") || strings.Contains(got[1].Text, " 0 of the human's") {
		t.Fatalf("expected the first request and a note that human messages are missing, got %q and %q", got[0].Text[:20], got[1].Text)
	}
	tail := got[len(got)-3:]
	if !strings.HasPrefix(tail[0].Text, "Request 99.") || !strings.HasPrefix(tail[1].Text, "Request 100.") || tail[2].Text != "Reply 100." {
		t.Fatalf("the newest entries must stay, got %.12q, %.12q, %.12q", tail[0].Text, tail[1].Text, tail[2].Text)
	}
}

// What is left out changes rarely as the conversation grows, so most reviewer
// calls extend the previous one's transcript and hit its prompt cache.
func TestReviewerTranscriptKeepsAStablePrefix(t *testing.T) {
	top := longConversation(400)
	changes := 0
	var prev []session.TopLevelEntry
	for n := 1200; n <= len(top); n++ {
		got := boundReviewerTranscript(top[:n])
		if prev != nil && !slices.Equal(prev, got[:min(len(prev), len(got))]) {
			changes++
		}
		prev = got
	}
	// 400 entries add about 280 KB: one change per 32 KB step.
	if changes == 0 || changes > 12 {
		t.Fatalf("the beginning of the transcript changed %d times over 400 calls", changes)
	}
}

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
