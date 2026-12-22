package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

// gatedReasoningProvider streams the first main response's reasoning, then
// holds the response open until release is closed. The response then
// finishes the trace and replies, or fails if fail is set. Every other request
// is answered by the embedded serverToolProvider.
type gatedReasoningProvider struct {
	serverToolProvider
	release chan struct{}
	fail    bool
	started bool
}

func (p *gatedReasoningProvider) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	p.mu.Lock()
	first := !p.started && req.JSONSchema == nil && req.ToolChoice != "none" && !isPlanRequest(req)
	p.started = p.started || first
	p.mu.Unlock()
	if !first {
		return p.serverToolProvider.StreamResponse(ctx, req)
	}
	ch := make(chan provider.StreamEvent, 8)
	go func() {
		defer close(ch)
		ch <- provider.StreamEvent{Type: provider.EventReasoningDelta, Delta: "Weighing the options"}
		<-p.release
		if p.fail {
			ch <- provider.StreamEvent{Type: provider.EventFailed, Err: errors.New("upstream went away")}
			return
		}
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindReasoning, Summary: []string{"Weighing the options"}}}
		for _, ev := range finalReply("Done.", 100, nil) {
			ch <- ev
		}
	}()
	return ch, nil
}

// reasoningEntries returns the reasoning narrations of turn 1.
func reasoningEntries(b *hitl.Board) []hitl.NarrationEntry {
	var out []hitl.NarrationEntry
	for _, tb := range b.Turns {
		if tb.TurnID != 1 {
			continue
		}
		for _, st := range tb.Steps {
			for _, n := range st.Narrations {
				if n.Kind == "reasoning" {
					out = append(out, n)
				}
			}
		}
	}
	return out
}

func TestReasoningTraceIsMarkedStreamingUntilItEnds(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "completed"
		if fail {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			p := &gatedReasoningProvider{release: make(chan struct{}), fail: fail}
			eng, err := New(Config{
				WorkspaceDir:   t.TempDir(),
				HarnessDir:     t.TempDir(),
				MainModel:      "test/main",
				MainEffort:     "low",
				ReviewerModel:  "test/rev",
				ReviewerEffort: "low",
				Client:         p,
				Store:          newTestStore(t),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := eng.SubmitUserInput("think about it", nil); err != nil {
				t.Fatal(err)
			}

			deadline := time.Now().Add(15 * time.Second)
			for {
				b, _, _, _ := eng.Snapshot()
				if rs := reasoningEntries(b); len(rs) == 1 && rs[0].Streaming {
					break
				}
				if time.Now().After(deadline) {
					close(p.release)
					t.Fatal("expected the trace to be marked as streaming while it streams")
				}
				time.Sleep(2 * time.Millisecond)
			}

			close(p.release)
			if !eng.WaitIdle(30 * time.Second) {
				t.Fatal("timed out waiting for the turn to finish")
			}
			b, _, _, _ := eng.Snapshot()
			rs := reasoningEntries(b)
			if len(rs) != 1 || rs[0].Streaming || rs[0].Text != "Weighing the options" {
				t.Fatalf("expected one finished trace, got %+v", rs)
			}
		})
	}

	raw, err := json.Marshal(hitl.NarrationEntry{Kind: "reasoning", Text: "x", Streaming: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "true") {
		t.Fatalf("the streaming flag must never be saved, got %s", raw)
	}
}

type noReasoningDoneProvider struct {
	serverToolProvider
	advance chan struct{}
	finish  chan struct{}
	started bool
}

func (p *noReasoningDoneProvider) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	p.mu.Lock()
	first := !p.started && req.JSONSchema == nil && req.ToolChoice != "none" && !isPlanRequest(req)
	p.started = p.started || first
	p.mu.Unlock()
	if !first {
		return p.serverToolProvider.StreamResponse(ctx, req)
	}
	ch := make(chan provider.StreamEvent, 8)
	go func() {
		defer close(ch)
		ch <- provider.StreamEvent{Type: provider.EventReasoningDelta, Delta: "Weighing the options"}
		<-p.advance
		ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: "Answer."}
		<-p.finish
		// Simulate emitTerminalFallbacks emitting KindReasoning on response.completed.
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindReasoning, Summary: []string{"Weighing the options."}}}
		msg := say("Answer.")
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &msg}
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 100, OutputTokens: 10}}
	}()
	return ch, nil
}

func TestReasoningTraceStopsStreamingWhenReplyStartsWithoutItemDone(t *testing.T) {
	p := &noReasoningDoneProvider{advance: make(chan struct{}), finish: make(chan struct{})}
	eng, err := New(Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     t.TempDir(),
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         p,
		Store:          newTestStore(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.SubmitUserInput("think then answer", nil); err != nil {
		t.Fatal(err)
	}

	waitFor := func(cond func([]hitl.NarrationEntry) bool, msg string) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			b, _, _, _ := eng.Snapshot()
			if cond(reasoningEntries(b)) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal(msg)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	advanced, finished := false, false
	defer func() {
		if !advanced {
			close(p.advance)
		}
		if !finished {
			close(p.finish)
		}
	}()

	waitFor(func(rs []hitl.NarrationEntry) bool { return len(rs) == 1 && rs[0].Streaming },
		"expected reasoning trace to mark Streaming while deltas arrive")
	advanced = true
	close(p.advance)
	waitFor(func(rs []hitl.NarrationEntry) bool { return len(rs) == 1 && !rs[0].Streaming },
		"expected reasoning trace to stop Streaming as soon as reply text begins")
	finished = true
	close(p.finish)

	if !eng.WaitIdle(30 * time.Second) {
		t.Fatal("timed out waiting for the turn to finish")
	}
	b, _, _, _ := eng.Snapshot()
	rs := reasoningEntries(b)
	if len(rs) != 1 || rs[0].Streaming || rs[0].Text != "Weighing the options." {
		t.Fatalf("expected fallback KindReasoning item to update the single trace in place, got %+v", rs)
	}
}

func TestInterleavedReasoningWithoutItemDoneStartsFreshTrace(t *testing.T) {
	p := &serverToolProvider{responses: [][]provider.StreamEvent{
		finalReply("Done.", 100, []provider.StreamEvent{
			{Type: provider.EventReasoningDelta, Delta: "First thought"},
			serverStarted("st_1", searchStartedRaw),
			serverDone("st_1", searchDoneRaw),
			{Type: provider.EventReasoningDelta, Delta: "Second thought"},
		}),
	}}
	eng := newServerToolEngine(t, p, nil)
	runTurnAndWait(t, eng, "think, search, think")

	b, _, _, _ := eng.Snapshot()
	st := b.Step(1, "step-1")
	if st == nil {
		t.Fatal("expected step-1")
	}
	var rs []hitl.NarrationEntry
	for _, n := range st.Narrations {
		if n.Kind == "reasoning" {
			rs = append(rs, n)
		}
	}
	if len(rs) != 2 || rs[0].Text != "First thought" || rs[1].Text != "Second thought" || rs[0].Streaming || rs[1].Streaming {
		t.Fatalf("expected two distinct finished reasoning traces, got %+v", rs)
	}
	if len(st.Tools) != 1 || !(rs[0].Order < st.Tools[0].Order && st.Tools[0].Order < rs[1].Order) {
		t.Fatalf("expected chronological order reasoning0 < tool < reasoning1, got r0=%d tool=%+v r1=%d", rs[0].Order, st.Tools, rs[1].Order)
	}
}

func TestInterleavedReasoningDeferredFallbackMatchesTracesInOrder(t *testing.T) {
	msg := say("Done.")
	p := &serverToolProvider{responses: [][]provider.StreamEvent{{
		{Type: provider.EventReasoningDelta, Delta: "First draft"},
		serverStarted("st_1", searchStartedRaw),
		serverDone("st_1", searchDoneRaw),
		{Type: provider.EventReasoningDelta, Delta: "Second draft"},
		{Type: provider.EventTextDelta, Delta: "Done."},
		// Simulate emitTerminalFallbacks delivering both KindReasoning items at response.completed.
		{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindReasoning, Summary: []string{"First final"}}},
		{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindReasoning, Summary: []string{"Second final"}}},
		{Type: provider.EventItemDone, Item: &msg},
		{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 100, OutputTokens: 10}},
	}}}
	eng := newServerToolEngine(t, p, nil)
	runTurnAndWait(t, eng, "think, search, think, finalize")

	b, _, _, _ := eng.Snapshot()
	st := b.Step(1, "step-1")
	if st == nil {
		t.Fatal("expected step-1")
	}
	var rs []hitl.NarrationEntry
	for _, n := range st.Narrations {
		if n.Kind == "reasoning" {
			rs = append(rs, n)
		}
	}
	if len(rs) != 2 || rs[0].Text != "First final" || rs[1].Text != "Second final" || rs[0].Streaming || rs[1].Streaming {
		t.Fatalf("expected both deferred reasoning items matched in order without duplication, got %+v", rs)
	}
	if len(st.Tools) != 1 || !(rs[0].Order < st.Tools[0].Order && st.Tools[0].Order < rs[1].Order) {
		t.Fatalf("expected chronological order reasoning0 < tool < reasoning1, got r0=%d tool=%+v r1=%d", rs[0].Order, st.Tools, rs[1].Order)
	}
}

func TestSilentEncryptedReasoningDoesNotStealDeferredSlot(t *testing.T) {
	msg := say("Done.")
	for _, tc := range []struct {
		name   string
		events []provider.StreamEvent
	}{
		{
			name: "completed with reply",
			events: []provider.StreamEvent{
				serverStarted("st_1", searchStartedRaw),
				serverDone("st_1", searchDoneRaw),
				{Type: provider.EventReasoningDelta, Delta: "Second draft"},
				{Type: provider.EventTextDelta, Delta: "Done."},
				{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindReasoning, EncryptedContent: "enc-first"}},
				{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindReasoning, Summary: []string{"Second final"}}},
				{Type: provider.EventItemDone, Item: &msg},
				{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 100, OutputTokens: 10}},
			},
		},
		{
			name: "incomplete during reasoning",
			events: []provider.StreamEvent{
				serverStarted("st_1", searchStartedRaw),
				serverDone("st_1", searchDoneRaw),
				{Type: provider.EventReasoningDelta, Delta: "Second draft"},
				{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindReasoning, EncryptedContent: "enc-first"}},
				{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindReasoning, Summary: []string{"Second final"}}},
				{Type: provider.EventIncomplete, IncompleteReason: "max_output_tokens", Usage: &provider.Usage{InputTokens: 100, OutputTokens: 10}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &serverToolProvider{responses: [][]provider.StreamEvent{tc.events}}
			eng := newServerToolEngine(t, p, nil)
			runTurnAndWait(t, eng, "search then think")

			b, _, _, _ := eng.Snapshot()
			st := b.Step(1, "step-1")
			if st == nil {
				t.Fatal("expected step-1")
			}
			var rs []hitl.NarrationEntry
			for _, n := range st.Narrations {
				if n.Kind == "reasoning" {
					rs = append(rs, n)
				}
			}
			if len(rs) != 1 || rs[0].Text != "Second final" || rs[0].Streaming {
				t.Fatalf("expected one finalized reasoning trace without duplication, got %+v", rs)
			}
			if len(st.Tools) != 1 || !(st.Tools[0].Order < rs[0].Order) {
				t.Fatalf("expected chronological order tool < reasoning, got tool=%+v r=%+v", st.Tools, rs[0])
			}
		})
	}
}

func newTestStore(t *testing.T) *session.Store {
	t.Helper()
	store, err := session.Create(t.TempDir(), "sess-"+strings.ReplaceAll(t.Name(), "/", "-"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}
