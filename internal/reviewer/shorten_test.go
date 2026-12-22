package reviewer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
	"github.com/esu-rs/ace/internal/shell"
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

// An over-long transcript loses the agent's messages first, so every
// constraint of the human's still reaches the reviewer, with a note on what is
// missing.
func TestShortenedTranscriptDropsAgentTextFirst(t *testing.T) {
	top := longConversation(200)
	got := shortenTranscript(top)
	if n := transcriptBytes(got); n > maxTranscriptBytes {
		t.Fatalf("over budget: %d bytes", n)
	}
	humans, agents := 0, 0
	for _, e := range got {
		switch {
		case e.Via == session.ViaHarnessNote:
		case e.Role == session.RoleUser:
			humans++
		default:
			agents++
		}
	}
	if humans != 200 {
		t.Fatalf("kept %d of 200 human messages", humans)
	}
	if got[1].Via != session.ViaHarnessNote || !strings.Contains(got[1].Text, fmt.Sprintf("%d of the agent's messages and 0 of the human's", 600-agents)) {
		t.Fatalf("expected a note counting the %d missing agent messages, got %+v", 600-agents, got[1])
	}
}

// Human messages go only when they alone are over budget: oldest first, and
// never the initial request, the current turn's request, or the newest entry.
func TestShortenedTranscriptDropsHumanTextLast(t *testing.T) {
	var top []session.TopLevelEntry
	for i := 1; i <= 100; i++ {
		top = append(top,
			session.TopLevelEntry{TurnID: i, Role: session.RoleUser, Text: fmt.Sprintf("Request %d. ", i) + strings.Repeat("h", 4_000)},
			session.TopLevelEntry{TurnID: i, Role: session.RoleAssistant, Text: fmt.Sprintf("Reply %d.", i)})
	}
	got := shortenTranscript(top)
	if n := transcriptBytes(got); n > maxTranscriptBytes {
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
func TestShortenedTranscriptKeepsAStablePrefix(t *testing.T) {
	top := longConversation(400)
	changes := 0
	var prev []session.TopLevelEntry
	for n := 1200; n <= len(top); n++ {
		got := shortenTranscript(top[:n])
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

func TestShortenedTranscriptPreservesCurrentTurnAndBoundsOversizedEntries(t *testing.T) {
	// 1. 66 entries where top[1] alone nearly fills the budget and top[64..65]
	// are the current turn, whose user constraint must survive.
	top := make([]session.TopLevelEntry, 66)
	top[0] = session.TopLevelEntry{Seq: 1, TurnID: 1, Role: session.RoleUser, Text: "Initial goal"}
	top[1] = session.TopLevelEntry{Seq: 2, TurnID: 1, Role: session.RoleUser, Text: strings.Repeat("A", maxTranscriptBytes-100)}
	for i := 2; i < 64; i++ {
		top[i] = session.TopLevelEntry{Seq: int64(i + 1), TurnID: 1, Role: session.RoleAssistant, Text: "step"}
	}
	top[64] = session.TopLevelEntry{Seq: 65, TurnID: 2, Role: session.RoleUser, Text: "Do NOT delete production files"}
	top[65] = session.TopLevelEntry{Seq: 66, TurnID: 2, Role: session.RoleAssistant, Text: "Checking workspace"}

	got := shortenTranscript(top)
	sawUserConstraint := false
	for _, e := range got {
		if e.Text == "Do NOT delete production files" {
			sawUserConstraint = true
		}
	}
	if !sawUserConstraint {
		t.Fatalf("quantization overshoot dropped the current turn's user constraint: len=%d", len(got))
	}

	// 2. Oversized top[0] (> 256 KB) must not blind the reviewer to later turns.
	hugeGoal := []session.TopLevelEntry{
		{Seq: 1, TurnID: 1, Role: session.RoleUser, Text: strings.Repeat("é", 160_000)}, // 320 KB multi-byte UTF-8
		{Seq: 2, TurnID: 1, Role: session.RoleAssistant, Text: "Ack"},
		{Seq: 3, TurnID: 2, Role: session.RoleUser, Text: "Never push to remote"},
	}
	got2 := shortenTranscript(hugeGoal)
	if len(got2) != 3 || got2[2].Text != "Never push to remote" {
		t.Fatalf("oversized top[0] dropped later user instructions: len=%d", len(got2))
	}
	if !utf8.ValidString(got2[0].Text) || len(got2[0].Text) > maxTranscriptBytes/2 {
		t.Fatalf("trimmed top[0] invalid UTF-8 or over half budget: valid=%v len=%d", utf8.ValidString(got2[0].Text), len(got2[0].Text))
	}

	// 3. Oversized current-turn assistant reply (> 256 KB) must still retain top[0],
	// the current turn's opening user constraint, and a bounded UTF-8 slice of the reply.
	hugeReply := []session.TopLevelEntry{
		{Seq: 1, TurnID: 1, Role: session.RoleUser, Text: "Initial goal"},
		{Seq: 2, TurnID: 2, Role: session.RoleUser, Text: "Only touch foo.go"},
		{Seq: 3, TurnID: 2, Role: session.RoleAssistant, Text: strings.Repeat("日", 100_000)}, // 300 KB UTF-8
	}
	got3 := shortenTranscript(hugeReply)
	if len(got3) != 3 || got3[1].Text != "Only touch foo.go" || !utf8.ValidString(got3[2].Text) {
		t.Fatalf("oversized current-turn entry dropped constraint or corrupted UTF-8: len=%d", len(got3))
	}
	totalBytes := 0
	for _, e := range got3 {
		totalBytes += len(e.Text)
	}
	if totalBytes > maxTranscriptBytes {
		t.Fatalf("bounded transcript exceeded budget: %d > %d", totalBytes, maxTranscriptBytes)
	}

	// 4. Single-entry and two-entry oversized transcripts must also be bounded.
	singleHuge := []session.TopLevelEntry{
		{Seq: 1, TurnID: 1, Role: session.RoleUser, Text: strings.Repeat("Z", 400_000)},
	}
	got4 := shortenTranscript(singleHuge)
	if len(got4) != 1 || len(got4[0].Text) > maxTranscriptBytes {
		t.Fatalf("single oversized entry was not bounded: len=%d bytes=%d", len(got4), len(got4[0].Text))
	}
	pairHuge := []session.TopLevelEntry{
		{Seq: 1, TurnID: 1, Role: session.RoleUser, Text: strings.Repeat("X", 300_000)},
		{Seq: 2, TurnID: 1, Role: session.RoleAssistant, Text: strings.Repeat("Y", 300_000)},
	}
	got5 := shortenTranscript(pairHuge)
	if len(got5) != 2 || len(got5[0].Text)+len(got5[1].Text) > maxTranscriptBytes {
		t.Fatalf("two-entry oversized transcript was not bounded: len=%d bytes=%d", len(got5), len(got5[0].Text)+len(got5[1].Text))
	}
}

// limitedProvider rejects every request whose input holds more text than its
// model's window.
type limitedProvider struct {
	window int
	sent   []int // the number of input items of each request
}

func (p *limitedProvider) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	p.sent = append(p.sent, len(req.Input))
	n := 0
	for _, it := range req.Input[1:] { // all but the rubric
		n += len(it.TextContent())
	}
	ch := make(chan provider.StreamEvent, 2)
	defer close(ch)
	if n > p.window {
		ch <- provider.StreamEvent{Type: provider.EventFailed, Err: &provider.APIError{StatusCode: 400, ErrorType: "context_length_exceeded", Message: "too long"}}
		return ch, nil
	}
	ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: `{"verdict":"allow","reason":"ok","suggested_fix":""}`}
	ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{}}
	return ch, nil
}

func (p *limitedProvider) ProbeInputTokens(context.Context, provider.Request) (provider.Usage, error) {
	return provider.Usage{}, nil
}

func (p *limitedProvider) LastTLSStatus() provider.TLSStatus { return provider.TLSStatus{} }

// The reviewer sees the whole conversation as long as its model takes it. Once
// the model rejects one as too long, that call and the later ones get a
// shortened one, and if that is still too long, the human decides.
func TestReviewShortensOnlyWhatTheModelRejects(t *testing.T) {
	top := longConversation(200) // 800 entries, about 550 KB
	whole := len(top) + 2        // with the rubric and the proposal
	review := func(rev *Reviewer, top []session.TopLevelEntry) Decision {
		t.Helper()
		dec, err := rev.Review(context.Background(), top, Proposal{ToolName: "shell", Command: "ls"})
		if err != nil {
			t.Fatal(err)
		}
		return dec
	}
	newReviewer := func(p *limitedProvider) *Reviewer {
		return New(p, "reviewer/model", "low", "/repo", "/home/me/.ace_harness", shell.EnvInfo{})
	}

	large := &limitedProvider{window: 1_000_000}
	rev := newReviewer(large)
	if dec := review(rev, top); dec.Verdict != VerdictAllow || !slices.Equal(large.sent, []int{whole}) {
		t.Errorf("a conversation that fits must arrive whole: %+v, sent %v", dec, large.sent)
	}

	medium := &limitedProvider{window: 300_000}
	rev = newReviewer(medium)
	for range 2 {
		if dec := review(rev, top); dec.Verdict != VerdictAllow {
			t.Fatalf("the shortened conversation fits, but got %+v", dec)
		}
	}
	if len(medium.sent) != 3 || medium.sent[0] != whole || medium.sent[1] >= whole || medium.sent[2] != medium.sent[1] {
		t.Errorf("want one whole conversation and then only shortened ones, sent %v", medium.sent)
	}

	small := &limitedProvider{window: 10_000}
	rev = newReviewer(small)
	for _, requests := range []int{2, 1} {
		small.sent = nil
		dec := review(rev, top)
		if dec.Verdict != VerdictAskHuman || !dec.FailClosed || !strings.Contains(dec.Reason, "too long for the reviewer's model") {
			t.Errorf("a conversation that never fits needs the human, got %+v", dec)
		}
		if len(small.sent) != requests {
			t.Errorf("made %d requests, want %d", len(small.sent), requests)
		}
	}

	// Shortening would change nothing here, so there is nothing to retry.
	small.sent = nil
	if dec := review(newReviewer(small), top[:80]); !dec.FailClosed || len(small.sent) != 1 {
		t.Errorf("got %+v after %d requests, want the human asked after one", dec, len(small.sent))
	}
}
