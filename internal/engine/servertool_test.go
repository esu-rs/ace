package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/compaction"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

// serverToolProvider scripts main-model responses as raw stream events, so a
// test can send server-tool events, and records the main and probe requests.
type serverToolProvider struct {
	mu        sync.Mutex
	responses [][]provider.StreamEvent
	idx       int
	mainReqs  []provider.Request
	probeReqs []provider.Request
	planCalls int
	policy    provider.TLSDowngradePolicy
	// probe returns the result of the n-th probe (0-based).
	probe func(n int) (provider.Usage, error)
}

func (p *serverToolProvider) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch := make(chan provider.StreamEvent, 64)
	reply := func(text string) {
		msg := say(text)
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &msg}
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 100, OutputTokens: 10}}
		close(ch)
	}
	switch {
	case req.JSONSchema != nil && req.JSONSchema.Name == "ace_command_review":
		reply(`{"verdict":"allow","reason":"ok","suggested_fix":""}`)
		return ch, nil
	case req.JSONSchema != nil && req.JSONSchema.Name == "ace_compaction_plan":
		p.planCalls++
		reply(`{"preset":"tier2_full","default_action":"","keep_recent_turns":0,"drop_previous_checkpoint":false,"reason":"test","ops":[]}`)
		return ch, nil
	case req.ToolChoice == "none":
		reply("Summary of earlier context.")
		return ch, nil
	}
	p.mainReqs = append(p.mainReqs, req)
	var evs []provider.StreamEvent
	if p.idx < len(p.responses) {
		evs = p.responses[p.idx]
	}
	p.idx++
	if len(evs) == 0 {
		evs = finalReply("Done.", 100, nil)
	}
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (p *serverToolProvider) ProbeInputTokens(ctx context.Context, req provider.Request) (provider.Usage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.probeReqs)
	p.probeReqs = append(p.probeReqs, req)
	if p.probe != nil {
		return p.probe(n)
	}
	return provider.Usage{InputTokens: 50_000}, nil
}

func (p *serverToolProvider) SetTLSDowngradePolicy(pol provider.TLSDowngradePolicy) {
	p.mu.Lock()
	p.policy = pol
	p.mu.Unlock()
}

func (p *serverToolProvider) LastTLSStatus() provider.TLSStatus {
	return provider.TLSStatus{VersionName: "TLS 1.3", CurveName: "X25519MLKEM768", PQCVerified: true}
}

const (
	searchStartedRaw = `{"id":"st_1","type":"openrouter:web_search","status":"in_progress"}`
	searchDoneRaw    = `{"id":"st_1","type":"openrouter:web_search","status":"completed","action":{"type":"search","query":"gio layout","sources":[{"type":"url","url":"https://gioui.org/doc/learn"}]}}`
)

func serverItem(callID, raw string) *session.Item {
	var meta struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(raw), &meta)
	return &session.Item{Kind: session.KindServerTool, CallID: callID, ToolName: meta.Type, RawItem: json.RawMessage(raw)}
}

func serverStarted(callID, raw string) provider.StreamEvent {
	it := serverItem(callID, raw)
	return provider.StreamEvent{Type: provider.EventServerToolStarted, CallID: callID, ToolName: it.ToolName, Item: it}
}

func serverDone(callID, raw string) provider.StreamEvent {
	return provider.StreamEvent{Type: provider.EventItemDone, Item: serverItem(callID, raw)}
}

// finalReply ends a response with a message and usage, after the given
// events.
func finalReply(text string, inputTokens int, before []provider.StreamEvent) []provider.StreamEvent {
	msg := say(text)
	evs := append([]provider.StreamEvent(nil), before...)
	return append(evs,
		provider.StreamEvent{Type: provider.EventTextDelta, Delta: text},
		provider.StreamEvent{Type: provider.EventItemDone, Item: &msg},
		provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: inputTokens, OutputTokens: 10, CostUSD: 0.01}},
	)
}

func newServerToolEngine(t *testing.T, p *serverToolProvider, store *session.Store) *Engine {
	t.Helper()
	if store == nil {
		var err error
		store, err = session.Create(t.TempDir(), "sess-"+strings.ReplaceAll(t.Name(), "/", "-"))
		if err != nil {
			t.Fatal(err)
		}
	}
	eng, err := New(Config{
		WorkspaceDir:   t.TempDir(),
		HarnessDir:     t.TempDir(),
		MainModel:      "test/main",
		MainEffort:     "low",
		ReviewerModel:  "test/rev",
		ReviewerEffort: "low",
		Client:         p,
		Store:          store,
	})
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

// serverCards returns the server-side tool cards of a turn, in step order.
func serverCards(b *hitl.Board, turnID int) []hitl.ToolCard {
	var out []hitl.ToolCard
	for _, tb := range b.Turns {
		if tb == nil || tb.TurnID != turnID {
			continue
		}
		for _, task := range tb.Tasks {
			if st := tb.Steps[task.ID]; st != nil {
				for _, tc := range st.Tools {
					if tc.ServerSide {
						out = append(out, tc)
					}
				}
			}
		}
	}
	return out
}

func TestServerToolCallsShowAsCardsAndPersistForReplay(t *testing.T) {
	p := &serverToolProvider{responses: [][]provider.StreamEvent{
		finalReply("Gio lays out with flex.", 8000, []provider.StreamEvent{
			serverStarted("st_1", searchStartedRaw),
			serverDone("st_1", searchDoneRaw),
		}),
		finalReply("Again.", 900, nil),
	}}
	eng := newServerToolEngine(t, p, nil)
	store := eng.cfg.Store
	runTurnAndWait(t, eng, "how does gio lay out?")

	if len(p.mainReqs) == 0 || len(p.mainReqs[0].ServerTools) != len(provider.DefaultServerTools()) {
		t.Fatalf("the main request must offer the server tools, got %+v", p.mainReqs)
	}
	board, tel, _, _, _ := eng.Snapshot()
	cards := serverCards(board, 1)
	if len(cards) != 1 {
		t.Fatalf("expected one server tool card (started and done are one call), got %+v", cards)
	}
	c := cards[0]
	if c.CallID != "st_1" || c.ToolName != session.ServerToolWebSearch || c.Status != "done" || c.Summary != "search: gio layout" ||
		c.Arguments != `{"query":"gio layout"}` || !strings.Contains(c.Output, "https://gioui.org/doc/learn") {
		t.Fatalf("unexpected server tool card: %+v", c)
	}
	if tel.CurrentInputTokens != 8000 || !tel.InputTokensUpperBound {
		t.Fatalf("a response that ran server tools reports an upper bound, got %d (upper bound %v)", tel.CurrentInputTokens, tel.InputTokensUpperBound)
	}

	var persisted []session.Item
	for _, r := range store.Records() {
		if r.Kind == session.RecordItem && r.Item != nil && r.Item.Kind == session.KindServerTool {
			persisted = append(persisted, *r.Item)
		}
	}
	if len(persisted) != 1 || string(persisted[0].RawItem) != searchDoneRaw {
		t.Fatalf("expected the finished server tool item persisted verbatim, got %+v", persisted)
	}

	// The next request replays the item, and a response without server
	// tools reports an exact size again.
	runTurnAndWait(t, eng, "and again?")
	replayed := false
	for _, it := range p.mainReqs[len(p.mainReqs)-1].Input {
		if it.Kind == session.KindServerTool && it.CallID == "st_1" {
			replayed = true
		}
	}
	if !replayed {
		t.Fatal("the server tool item must be replayed to the model")
	}
	if _, tel, _, _, _ = eng.Snapshot(); tel.CurrentInputTokens != 900 || tel.InputTokensUpperBound {
		t.Fatalf("expected an exact size after a response without server tools, got %d (upper bound %v)", tel.CurrentInputTokens, tel.InputTokensUpperBound)
	}

	// A new engine on the same log restores the card with its output.
	restored := newServerToolEngine(t, &serverToolProvider{}, store)
	rb, _, _, _, _ := restored.Snapshot()
	if rc := serverCards(rb, 1); len(rc) != 1 || rc[0].Status != "done" || !strings.Contains(rc[0].Output, "https://gioui.org/doc/learn") {
		t.Fatalf("expected the restored card to show the search, got %+v", rc)
	}
}

func TestServerToolCardSettlesWhenTheResponseFails(t *testing.T) {
	p := &serverToolProvider{responses: [][]provider.StreamEvent{{
		serverStarted("st_9", `{"id":"st_9","type":"openrouter:web_fetch","status":"in_progress","url":"https://example.com"}`),
		{Type: provider.EventFailed, Err: errors.New("upstream went away")},
	}}}
	eng := newServerToolEngine(t, p, nil)
	runTurnAndWait(t, eng, "fetch example.com")

	board, _, _, _, _ := eng.Snapshot()
	cards := serverCards(board, 1)
	if len(cards) != 1 || cards[0].Status != "error" || cards[0].Summary != "fetch: https://example.com" {
		t.Fatalf("expected the unfinished fetch card marked as an error, got %+v", cards)
	}
}

func TestServerToolCardSettlesWhenTheResponseIsIncomplete(t *testing.T) {
	const unfinishedFetch = `{"id":"st_10","type":"openrouter:web_fetch","status":"in_progress","url":"https://example.com"}`
	for _, tc := range []struct {
		name   string
		events []provider.StreamEvent
	}{
		{
			name: "started only",
			events: []provider.StreamEvent{
				serverStarted("st_10", unfinishedFetch),
				{Type: provider.EventIncomplete, IncompleteReason: "max_output_tokens", Usage: &provider.Usage{InputTokens: 1000, OutputTokens: 16}},
			},
		},
		{
			name: "incomplete output item still in_progress",
			events: []provider.StreamEvent{
				serverStarted("st_10", unfinishedFetch),
				serverDone("st_10", unfinishedFetch),
				{Type: provider.EventIncomplete, IncompleteReason: "max_output_tokens", Usage: &provider.Usage{InputTokens: 1000, OutputTokens: 16}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &serverToolProvider{responses: [][]provider.StreamEvent{tc.events}}
			eng := newServerToolEngine(t, p, nil)
			runTurnAndWait(t, eng, "fetch example.com")

			board, _, _, _, _ := eng.Snapshot()
			cards := serverCards(board, 1)
			if len(cards) != 1 || cards[0].Status != "error" || cards[0].Summary != "fetch: https://example.com" {
				t.Fatalf("expected the unfinished fetch card settled as an error after response.incomplete, got %+v", cards)
			}
		})
	}
}

func TestServerToolReusedCallIDPreservesDistinctCardsAndRestoresOutput(t *testing.T) {
	const (
		searchStart = `{"id":"st_tmp_1","type":"openrouter:web_search","status":"in_progress"}`
		searchDone  = `{"id":"st_tmp_1","type":"openrouter:web_search","status":"completed","action":{"type":"search","query":"gio layout","sources":[{"type":"url","url":"https://gioui.org/doc/learn"}]}}`
		fetchStart  = `{"id":"st_tmp_1","type":"openrouter:web_fetch","status":"in_progress","url":"https://example.com"}`
		fetchDone   = `{"id":"st_tmp_1","type":"openrouter:web_fetch","status":"completed","url":"https://example.com","title":"Example","content":"Fetched body","httpStatus":200}`
	)
	histCall := session.Item{
		Kind:      session.KindToolCall,
		CallID:    "hist-1",
		ToolName:  "session_history",
		Arguments: `{"view":"top_level"}`,
	}
	p := &serverToolProvider{responses: [][]provider.StreamEvent{
		{
			serverStarted("st_tmp_1", searchStart),
			serverDone("st_tmp_1", searchDone),
			{Type: provider.EventItemDone, Item: &histCall},
			{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 2000, OutputTokens: 10}},
		},
		finalReply("Both done.", 2500, []provider.StreamEvent{
			serverStarted("st_tmp_1", fetchStart),
			serverDone("st_tmp_1", fetchDone),
		}),
	}}
	eng := newServerToolEngine(t, p, nil)
	store := eng.cfg.Store
	runTurnAndWait(t, eng, "search then fetch")

	board, _, _, _, _ := eng.Snapshot()
	cards := serverCards(board, 1)
	if len(cards) != 2 {
		t.Fatalf("expected two distinct server tool cards for reused CallID, got %+v", cards)
	}
	if cards[0].ToolName != session.ServerToolWebSearch || cards[0].CallID != "st_tmp_1" || cards[0].Status != "done" ||
		cards[0].Summary != "search: gio layout" || cards[0].CallSeq <= 0 || !strings.Contains(cards[0].Output, "https://gioui.org/doc/learn") {
		t.Fatalf("unexpected first server tool card: %+v", cards[0])
	}
	if cards[1].ToolName != session.ServerToolWebFetch || cards[1].CallID != "st_tmp_1" || cards[1].Status != "done" ||
		cards[1].Summary != "fetch: https://example.com" || cards[1].CallSeq <= cards[0].CallSeq || !strings.Contains(cards[1].Output, "Fetched body") {
		t.Fatalf("unexpected second server tool card: %+v", cards[1])
	}

	// Restoring via persisted CallSeq pairs each card with its own log record.
	restored := newServerToolEngine(t, &serverToolProvider{}, store)
	rb, _, _, _, _ := restored.Snapshot()
	rc := serverCards(rb, 1)
	if len(rc) != 2 ||
		rc[0].ToolName != session.ServerToolWebSearch || !strings.Contains(rc[0].Output, "https://gioui.org/doc/learn") ||
		rc[1].ToolName != session.ServerToolWebFetch || !strings.Contains(rc[1].Output, "Fetched body") {
		t.Fatalf("unexpected restored cards (CallSeq pairing): %+v", rc)
	}

	// Legacy board snapshots without CallSeq still pair chronologically by CallID.
	snap, ok := board.SnapshotTurn(1)
	if !ok {
		t.Fatal("expected turn 1 board snapshot")
	}
	for _, st := range snap.Turn.Steps {
		for i := range st.Tools {
			if st.Tools[i].ServerSide {
				st.Tools[i].CallSeq = 0
			}
		}
	}
	rawSnap, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendBoardSnapshot(1, hitl.FinishedStepID, rawSnap); err != nil {
		t.Fatal(err)
	}
	legacyRestored := newServerToolEngine(t, &serverToolProvider{}, store)
	lb, _, _, _, _ := legacyRestored.Snapshot()
	lc := serverCards(lb, 1)
	if len(lc) != 2 ||
		lc[0].ToolName != session.ServerToolWebSearch || !strings.Contains(lc[0].Output, "https://gioui.org/doc/learn") ||
		lc[1].ToolName != session.ServerToolWebFetch || !strings.Contains(lc[1].Output, "Fetched body") {
		t.Fatalf("unexpected restored cards (legacy FIFO fallback): %+v", lc)
	}
}

func TestMeasureActiveContextHandlesTLSDowngrade(t *testing.T) {
	overThreshold := compaction.AutoCompactThreshold + 50_000
	ranTools := []provider.StreamEvent{serverStarted("st_1", searchStartedRaw), serverDone("st_1", searchDoneRaw)}
	tlsErr := &provider.TLSDowngradeError{
		Reason:   "mock no PQC",
		Observed: provider.TLSStatus{Version: 0x0304, VersionName: "TLS 1.3", CurveName: "X25519"},
	}

	for _, tc := range []struct {
		name    string
		approve bool
	}{
		{"approved retries probe and skips unnecessary compaction", true},
		{"denied ends turn without compaction or duplicate prompt", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &serverToolProvider{
				responses: [][]provider.StreamEvent{finalReply("Found it.", overThreshold, ranTools)},
			}
			p.probe = func(int) (provider.Usage, error) {
				if !p.policy.AllowNonPQC {
					return provider.Usage{}, tlsErr
				}
				return provider.Usage{InputTokens: 120_000}, nil
			}
			eng := newServerToolEngine(t, p, nil)
			runTurnAndWait(t, eng, "search something")

			events := eng.Subscribe()
			defer eng.Unsubscribe(events)
			if err := eng.SubmitUserInput("next", nil); err != nil {
				t.Fatal(err)
			}

			tlsPrompts := 0
			finished := false
			var gotErr error
			timeout := time.After(15 * time.Second)
			for !finished && gotErr == nil {
				select {
				case ev := <-events:
					switch ev.Kind {
					case EventTLSDowngrade:
						tlsPrompts++
						eng.ResolveTLSDowngrade(tc.approve, false)
					case EventTurnFinished:
						finished = true
					case EventError:
						gotErr = ev.Err
					}
				case <-timeout:
					t.Fatal("timed out waiting for turn outcome after TLS downgrade in probe")
				}
			}
			if !eng.WaitIdle(15 * time.Second) {
				t.Fatal("timed out waiting for engine idle")
			}
			for draining := true; draining; {
				select {
				case ev := <-events:
					if ev.Kind == EventTLSDowngrade {
						tlsPrompts++
					}
				default:
					draining = false
				}
			}
			if tlsPrompts != 1 {
				t.Fatalf("expected 1 TLS downgrade prompt, got %d", tlsPrompts)
			}
			if p.planCalls != 0 {
				t.Fatalf("expected no compaction, got planCalls=%d", p.planCalls)
			}
			if tc.approve {
				if !finished || gotErr != nil {
					t.Fatalf("expected turn to finish cleanly after TLS approval, finished=%v err=%v", finished, gotErr)
				}
				if len(p.probeReqs) != 2 || len(p.mainReqs) != 2 {
					t.Fatalf("expected 2 probes and 2 main requests, got probes=%d main=%d", len(p.probeReqs), len(p.mainReqs))
				}
			} else {
				var gotTLS *provider.TLSDowngradeError
				if finished || !errors.As(gotErr, &gotTLS) {
					t.Fatalf("expected TLS downgrade error after denial, finished=%v err=%v", finished, gotErr)
				}
				if len(p.probeReqs) != 1 || len(p.mainReqs) != 1 {
					t.Fatalf("expected turn to stop after denied probe, got probes=%d main=%d", len(p.probeReqs), len(p.mainReqs))
				}
			}
		})
	}
}

func TestUpperBoundInputIsMeasuredBeforeAutoCompaction(t *testing.T) {
	overThreshold := compaction.AutoCompactThreshold + 50_000
	ranTools := []provider.StreamEvent{serverStarted("st_1", searchStartedRaw), serverDone("st_1", searchDoneRaw)}

	for _, tc := range []struct {
		name        string
		probe       func(n int) (provider.Usage, error)
		wantCompact bool
	}{
		{"exact size below the threshold skips compaction", func(int) (provider.Usage, error) {
			return provider.Usage{InputTokens: 120_000, CostUSD: 0.001}, nil
		}, false},
		{"exact size over the threshold compacts", func(int) (provider.Usage, error) {
			return provider.Usage{InputTokens: overThreshold}, nil
		}, true},
		{"failed measurement compacts on the upper bound", func(n int) (provider.Usage, error) {
			if n == 0 {
				return provider.Usage{}, errors.New("probe failed")
			}
			return provider.Usage{InputTokens: 50_000}, nil
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &serverToolProvider{
				responses: [][]provider.StreamEvent{finalReply("Found it.", overThreshold, ranTools)},
				probe:     tc.probe,
			}
			eng := newServerToolEngine(t, p, nil)
			runTurnAndWait(t, eng, "search something")
			if p.planCalls != 0 || len(p.probeReqs) != 0 {
				t.Fatalf("nothing should be measured or compacted before the next step (plans=%d probes=%d)", p.planCalls, len(p.probeReqs))
			}

			runTurnAndWait(t, eng, "next")
			if len(p.probeReqs) == 0 {
				t.Fatal("expected the upper-bound size to be measured")
			}
			probe := p.probeReqs[0]
			if len(probe.ServerTools) != len(provider.DefaultServerTools()) || len(probe.Tools) == 0 || len(probe.Input) == 0 {
				t.Fatalf("the measurement must probe the next request's context and tools, got %+v", probe)
			}
			if compacted := p.planCalls > 0; compacted != tc.wantCompact {
				t.Fatalf("compacted=%v, want %v", compacted, tc.wantCompact)
			}
			if !tc.wantCompact {
				_, tel, _, _, _ := eng.Snapshot()
				if tel.InputTokensUpperBound {
					t.Fatal("a response without server tools leaves an exact size")
				}
			}
		})
	}
}

func TestServerToolNoticesAndLateCost(t *testing.T) {
	eng := newServerToolEngine(t, &serverToolProvider{}, nil)
	runTurnAndWait(t, eng, "hello")

	eng.NoteServerToolBlocked(session.ServerToolWebFetch)
	board, before, _, _, _ := eng.Snapshot()
	found := false
	for _, tb := range board.Turns {
		for _, st := range tb.Steps {
			for _, n := range st.Narrations {
				if n.Kind == "notice" && strings.HasPrefix(n.Text, "Web fetch is turned off by this OpenRouter workspace's server tool policy") {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatal("expected a notice that web fetch is blocked")
	}

	eng.RecordLateUsage(provider.Usage{})
	eng.RecordLateUsage(provider.Usage{CostUSD: 0.25})
	_, after, _, _, _ := eng.Snapshot()
	if got := after.TotalCostUSD - before.TotalCostUSD; got < 0.2499 || got > 0.2501 {
		t.Fatalf("expected the late cost added once, got %+v", got)
	}
	audits := 0
	for _, r := range eng.cfg.Store.Records() {
		if r.Kind == session.RecordAudit && r.Audit != nil && r.Audit.Kind == session.AuditUsage && strings.Contains(r.Audit.Summary, "late cost=$0.2500") {
			audits++
		}
	}
	if audits != 1 {
		t.Fatalf("expected one late-cost audit record, got %d", audits)
	}
}
