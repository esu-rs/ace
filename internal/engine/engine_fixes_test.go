package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

// scriptedStep is one scripted main-model response.
type scriptedStep struct {
	items           []session.Item
	reasoningDeltas []string
	err             error // sent as EventFailed instead of items
}

// scriptedProvider is a provider mock with per-step errors, reasoning
// deltas, scripted reviewer verdicts, and a scripted compaction plan.
type scriptedProvider struct {
	mu           sync.Mutex
	steps        []scriptedStep
	idx          int
	verdicts     []string
	revIdx       int
	reviewCalls  int
	planText     string
	planCalls    int
	blockPlan    bool // the compaction planning call blocks until canceled
	probeTokens  int
	mainRequests int
}

func (m *scriptedProvider) StreamResponse(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := make(chan provider.StreamEvent, 64)
	done := func(text string) {
		msg := session.Item{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: text}}}
		ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: text}
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &msg}
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 100, OutputTokens: 10}}
		close(ch)
	}
	switch {
	case req.JSONSchema != nil && req.JSONSchema.Name == "ace_command_review":
		m.reviewCalls++
		resp := `{"verdict":"allow","reason":"ok","suggested_fix":""}`
		if m.revIdx < len(m.verdicts) {
			resp = m.verdicts[m.revIdx]
		}
		m.revIdx++
		done(resp)
		return ch, nil
	case req.JSONSchema != nil && req.JSONSchema.Name == "ace_compaction_plan":
		m.planCalls++
		if m.blockPlan {
			go func() {
				<-ctx.Done()
				ch <- provider.StreamEvent{Type: provider.EventFailed, Err: ctx.Err()}
				close(ch)
			}()
			return ch, nil
		}
		plan := m.planText
		if plan == "" {
			plan = `{"preset":"tier1_prune_tools","default_action":"","keep_recent_turns":0,"drop_previous_checkpoint":false,"reason":"test","ops":[]}`
		}
		done(plan)
		return ch, nil
	case req.ToolChoice == "none":
		done("Summary of earlier context.")
		return ch, nil
	}

	m.mainRequests++
	var st scriptedStep
	if m.idx < len(m.steps) {
		st = m.steps[m.idx]
	}
	m.idx++
	if st.err != nil {
		ch <- provider.StreamEvent{Type: provider.EventFailed, Err: st.err}
		close(ch)
		return ch, nil
	}
	for _, d := range st.reasoningDeltas {
		ch <- provider.StreamEvent{Type: provider.EventReasoningDelta, Delta: d}
	}
	for _, it := range st.items {
		cp := it
		if cp.Kind == session.KindMessage {
			ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: cp.TextContent()}
		}
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &cp}
	}
	ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 1500, OutputTokens: 50}}
	close(ch)
	return ch, nil
}

func (m *scriptedProvider) ProbeInputTokens(ctx context.Context, req provider.Request) (provider.Usage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.probeTokens
	if n == 0 {
		n = 5000
	}
	return provider.Usage{InputTokens: n}, nil
}

func (m *scriptedProvider) SetTLSDowngradePolicy(provider.TLSDowngradePolicy) {}

func (m *scriptedProvider) LastTLSStatus() provider.TLSStatus {
	return provider.TLSStatus{VersionName: "TLS 1.3", CurveName: "X25519MLKEM768", PQCVerified: true}
}

func newScriptedEngine(t *testing.T, mp *scriptedProvider) (*Engine, *session.Store, string) {
	t.Helper()
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-"+strings.ReplaceAll(t.Name(), "/", "-"))
	if err != nil {
		t.Fatal(err)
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
	return eng, store, workDir
}

func call(id, tool string, args any) session.Item {
	raw, _ := json.Marshal(args)
	return session.Item{Kind: session.KindToolCall, CallID: id, ToolName: tool, Arguments: string(raw)}
}

func say(text string) session.Item {
	return session.Item{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: text}}}
}

func resultsByCallID(store *session.Store) map[string]session.Item {
	out := make(map[string]session.Item)
	for _, r := range store.Records() {
		if r.Kind == session.RecordItem && r.Item != nil && r.Item.Kind == session.KindToolResult {
			out[r.Item.CallID] = *r.Item
		}
	}
	return out
}

func runTurnAndWait(t *testing.T, eng *Engine, input string) {
	t.Helper()
	if err := eng.SubmitUserInput(input, nil); err != nil {
		t.Fatal(err)
	}
	if !eng.WaitIdle(30 * time.Second) {
		t.Fatal("timed out waiting for the turn to finish")
	}
}

func shellCmd(windows, unix string) string {
	if runtime.GOOS == "windows" {
		return windows
	}
	return unix
}

// A rejected or invalid call stops the rest of its batch; a command that ran
// and failed (nonzero exit) does not.
func TestBatchStopsAfterRejectButNotAfterNonzeroExit(t *testing.T) {
	mp := &scriptedProvider{
		verdicts: []string{
			`{"verdict":"allow","reason":"ok","suggested_fix":""}`,
			`{"verdict":"allow","reason":"ok","suggested_fix":""}`,
			`{"verdict":"reject","reason":"too broad","suggested_fix":"narrow it"}`,
		},
		steps: []scriptedStep{
			{items: []session.Item{
				call("a1", "shell", map[string]any{"command": "exit 3"}),
				call("a2", "shell", map[string]any{"command": "echo after-failure"}),
			}},
			{items: []session.Item{
				call("b1", "shell", map[string]any{"command": "echo rejected"}),
				call("b2", "shell", map[string]any{"command": "echo never"}),
				call("b3", "shell", map[string]any{"command": "echo never", "cmd": "typo"}),
			}},
			{items: []session.Item{
				call("c1", "shell", map[string]any{"command": "echo x", "timeout": 5}),
				call("c2", "shell", map[string]any{"command": "echo never"}),
			}},
			{items: []session.Item{say("Done.")}},
		},
	}
	eng, store, _ := newScriptedEngine(t, mp)
	runTurnAndWait(t, eng, "go")

	res := resultsByCallID(store)
	if a1 := res["a1"]; !a1.IsError || !strings.Contains(a1.OutputText, "exit_code: 3") {
		t.Fatalf("a1 should have run and failed with exit code 3: %+v", a1)
	}
	if a2 := res["a2"]; a2.IsError || !strings.Contains(a2.OutputText, "after-failure") {
		t.Fatalf("a2 should run after a nonzero exit: %+v", a2)
	}
	if b1 := res["b1"]; !b1.IsError || !strings.Contains(b1.OutputText, "narrow it") {
		t.Fatalf("b1 should be rejected with the suggested fix: %+v", b1)
	}
	for _, id := range []string{"b2", "b3"} {
		if r := res[id]; !r.IsError || !strings.Contains(r.OutputText, "stopped the batch") || r.CallSeq == 0 {
			t.Fatalf("%s should be skipped after the reject and paired by seq: %+v", id, r)
		}
	}
	if c1 := res["c1"]; !c1.IsError || !strings.Contains(c1.OutputText, `unknown field "timeout"`) {
		t.Fatalf("c1 should be rejected for an unknown argument: %+v", c1)
	}
	if c2 := res["c2"]; !strings.Contains(c2.OutputText, "stopped the batch") {
		t.Fatalf("c2 should be skipped after invalid arguments: %+v", c2)
	}
	if mp.reviewCalls != 3 {
		t.Fatalf("expected 3 reviewer calls (a1, a2, b1), got %d", mp.reviewCalls)
	}
}

// decision_prompt ends its batch, and the decision reaches the reviewer's
// transcript as readable text.
func TestDecisionPromptEndsBatchAndRecordsReadableDecision(t *testing.T) {
	spec := map[string]any{
		"title":   "Database",
		"context": "Pick one.",
		"questions": []any{map[string]any{
			"id": "db", "prompt": "Which database?", "kind": "single_choice",
			"options": []any{map[string]any{"id": "pg", "label": "Postgres"}, map[string]any{"id": "sq", "label": "SQLite"}},
		}},
	}
	mp := &scriptedProvider{steps: []scriptedStep{
		{items: []session.Item{call("d1", "decision_prompt", spec), call("s1", "shell", map[string]any{"command": "echo early"})}},
		{items: []session.Item{say("Using Postgres.")}},
	}}
	eng, store, _ := newScriptedEngine(t, mp)
	events := eng.Subscribe()
	go func() {
		for ev := range events {
			if ev.Kind == EventDecisionRequested {
				eng.SubmitDecision(ev.Decision.CallID, map[string]any{"db": "pg"}, "keep it simple")
			}
		}
	}()
	runTurnAndWait(t, eng, "choose")

	res := resultsByCallID(store)
	d1 := res["d1"]
	if d1.IsError || !strings.Contains(d1.HumanText, "Which database?: Postgres") || !strings.Contains(d1.HumanText, "keep it simple") {
		t.Fatalf("decision result should carry a readable HumanText: %+v", d1)
	}
	if s1 := res["s1"]; !strings.Contains(s1.OutputText, "stopped the batch") {
		t.Fatalf("a call batched after decision_prompt must not run: %+v", s1)
	}
	found := false
	for _, e := range store.TopLevelTranscript() {
		if e.Via == "decision_prompt" && strings.Contains(e.Text, "Postgres") {
			found = true
		}
	}
	if !found {
		t.Fatal("the decision should appear in the reviewer's top-level transcript")
	}
}

// A context-length rejection compacts the context and retries the step once.
func TestContextLengthErrorCompactsAndRetriesOnce(t *testing.T) {
	tooLong := &provider.APIError{StatusCode: 400, Message: "This endpoint's maximum context length is 200000 tokens. However, you requested about 250000 tokens."}
	mp := &scriptedProvider{steps: []scriptedStep{
		{items: []session.Item{say("First answer.")}},
		{err: tooLong},
		{items: []session.Item{say("Answer after compaction.")}},
		{err: tooLong},
		{err: tooLong},
	}}
	eng, store, _ := newScriptedEngine(t, mp)
	runTurnAndWait(t, eng, "first")
	runTurnAndWait(t, eng, "second")

	if cp, _ := store.LastCompaction(); cp == nil {
		t.Fatal("expected a compaction checkpoint after the context-length error")
	}
	sawAnswer := false
	for _, e := range store.TopLevelTranscript() {
		if strings.Contains(e.Text, "Answer after compaction.") {
			sawAnswer = true
		}
	}
	if !sawAnswer {
		t.Fatal("the step should be retried after compacting")
	}

	// Two rejections in a row end the turn with an error instead of looping.
	runTurnAndWait(t, eng, "third")
	if mp.mainRequests != 5 {
		t.Fatalf("expected exactly one retry for the third turn (5 main requests total), got %d", mp.mainRequests)
	}
	sawErr := false
	for _, r := range store.Records() {
		if r.Kind == session.RecordAudit && r.Audit != nil && r.Audit.Kind == session.AuditError && strings.Contains(r.Audit.Summary, "maximum context length") {
			sawErr = true
		}
	}
	if !sawErr {
		t.Fatal("expected the repeated context-length error to be recorded")
	}
}

// present_visual calls without an id get distinct ids instead of replacing
// each other.
func TestPresentVisualDefaultIDsDoNotOverwrite(t *testing.T) {
	panel := func(title string) map[string]any {
		return map[string]any{"title": title, "root": map[string]any{"type": "text", "text": title}}
	}
	mp := &scriptedProvider{steps: []scriptedStep{
		{items: []session.Item{call("v1", "present_visual", panel("Flowchart")), call("v2", "present_visual", panel("Plot"))}},
		{items: []session.Item{say("Shown.")}},
	}}
	eng, store, _ := newScriptedEngine(t, mp)
	runTurnAndWait(t, eng, "show")

	board, _, _, _, _ := eng.Snapshot()
	st := board.Step(1, "step-1")
	if st == nil || len(st.Visuals) != 2 || st.Visuals[0].ID == st.Visuals[1].ID {
		t.Fatalf("expected two panels with distinct ids, got %+v", st)
	}
	res := resultsByCallID(store)
	if !strings.Contains(res["v1"].OutputText, `"`+st.Visuals[0].ID+`"`) {
		t.Fatalf("the result should report the assigned id: %+v", res["v1"])
	}
}

// view_attachment refuses PDFs before review and non-images after reading;
// an image is recognized by content regardless of its name.
func TestViewAttachmentAcceptsOnlyDecodableImages(t *testing.T) {
	mp := &scriptedProvider{}
	eng, _, workDir := newScriptedEngine(t, mp)

	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"doc.pdf":       []byte("%PDF-1.7\n"),
		"disguised.png": []byte("%PDF-1.7\n"),
		"notes.txt":     []byte("hello"),
		"image.bin":     buf.Bytes(),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(workDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	view := func(name string) session.Item {
		res, canceled := eng.runReviewedViewAttachment(context.Background(), 0, pendingCall{item: call("v-"+name, "view_attachment", map[string]any{"path": name}), seq: 1})
		if canceled {
			t.Fatalf("%s: unexpected cancel", name)
		}
		return res
	}

	if r := view("doc.pdf"); !r.IsError || !strings.Contains(r.OutputText, "pdftoppm") || mp.reviewCalls != 0 {
		t.Fatalf("a .pdf path should be refused before review with rendering guidance: %+v (reviews %d)", r, mp.reviewCalls)
	}
	if r := view("disguised.png"); !r.IsError || !strings.Contains(r.OutputText, "does not open PDFs") {
		t.Fatalf("PDF content under an image name should be refused: %+v", r)
	}
	if r := view("notes.txt"); !r.IsError || !strings.Contains(r.OutputText, "not a PNG, JPEG, GIF, or WebP image") {
		t.Fatalf("a text file should be refused: %+v", r)
	}
	r := view("image.bin")
	if r.IsError || len(r.Attachments) != 1 || r.Attachments[0].MIMEType != "image/png" || !strings.Contains(r.OutputText, "4x3") {
		t.Fatalf("a PNG should load regardless of its name: %+v", r)
	}
}

// Feedback typed while approving reaches the model with the result.
func TestApprovalNoteReachesModel(t *testing.T) {
	mp := &scriptedProvider{
		verdicts: []string{`{"verdict":"ask_human","reason":"writes files","suggested_fix":""}`},
		steps: []scriptedStep{
			{items: []session.Item{call("s1", "shell", map[string]any{"command": "echo approved"})}},
			{items: []session.Item{say("ok")}},
		},
	}
	eng, store, _ := newScriptedEngine(t, mp)
	events := eng.Subscribe()
	go func() {
		for ev := range events {
			if ev.Kind == EventApprovalRequested {
				eng.ResolveApproval(ev.Approval.CallID, true, "only this once")
			}
		}
	}()
	runTurnAndWait(t, eng, "run")
	s1 := resultsByCallID(store)["s1"]
	if s1.IsError || !strings.HasPrefix(s1.OutputText, "Note from the user, who approved this command: only this once") ||
		!strings.Contains(s1.OutputText, "approved") || !strings.Contains(s1.HumanText, "only this once") {
		t.Fatalf("approval note should reach the model and the transcript: %+v", s1)
	}
}

// The Finished summary falls back to the final response's text only.
func TestFinishedSummaryIgnoresEarlierCommentary(t *testing.T) {
	mp := &scriptedProvider{steps: []scriptedStep{
		{items: []session.Item{say("Checking the build first."), call("s1", "shell", map[string]any{"command": "echo hi"})}},
		{items: nil},
	}}
	eng, _, _ := newScriptedEngine(t, mp)
	runTurnAndWait(t, eng, "go")
	board, _, _, _, _ := eng.Snapshot()
	fin := board.Step(1, hitl.FinishedStepID)
	if fin == nil || fin.FinishedSummary != "" {
		t.Fatalf("expected no fallback summary from earlier commentary, got %+v", fin)
	}
}

// Streamed reasoning-summary parts are replaced by the finished item's
// summary joined with blank lines.
func TestReasoningNarrationUsesFinishedSummary(t *testing.T) {
	reasoning := session.Item{Kind: session.KindReasoning, Summary: []string{"**Plan**", "**Check**"}}
	mp := &scriptedProvider{steps: []scriptedStep{
		{reasoningDeltas: []string{"**Plan**", "**Check**"}, items: []session.Item{reasoning, say("Done.")}},
	}}
	eng, _, _ := newScriptedEngine(t, mp)
	runTurnAndWait(t, eng, "go")
	board, _, _, _, _ := eng.Snapshot()
	st := board.Step(1, "step-1")
	if st == nil {
		t.Fatal("missing step-1")
	}
	var got []string
	for _, n := range st.Narrations {
		if n.Kind == "reasoning" {
			got = append(got, n.Text)
		}
	}
	if len(got) != 1 || got[0] != "**Plan**\n\n**Check**" {
		t.Fatalf("expected one reasoning narration with separated parts, got %q", got)
	}
}

// A fresh engine on a reopened session restores the board from per-turn
// snapshots and refills tool output from the paired results.
func TestRestoredBoardRefillsToolOutputBySeq(t *testing.T) {
	boardArgs := map[string]any{
		"tasks":          []any{map[string]any{"id": "work", "title": "Work", "status": "active"}},
		"active_step_id": "work",
	}
	mp := &scriptedProvider{steps: []scriptedStep{
		{items: []session.Item{call("b", "update_board", boardArgs)}},
		{items: []session.Item{call("same-id", "shell", map[string]any{"command": "echo first-output"})}},
		{items: []session.Item{say("one")}},
		{items: []session.Item{call("same-id", "shell", map[string]any{"command": "echo second-output"})}},
		{items: []session.Item{say("two")}},
	}}
	eng, store, workDir := newScriptedEngine(t, mp)
	runTurnAndWait(t, eng, "one")
	runTurnAndWait(t, eng, "two")

	reopened, _, err := session.Open(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	eng2, err := New(Config{WorkspaceDir: workDir, HarnessDir: filepath.Dir(filepath.Dir(store.Dir())), MainModel: "m", Client: &scriptedProvider{}, Store: reopened})
	if err != nil {
		t.Fatal(err)
	}
	board, _, _, _, _ := eng2.Snapshot()
	first := board.Step(1, "work")
	second := board.Step(2, "step-1")
	if first == nil || len(first.Tools) != 1 || !strings.Contains(first.Tools[0].Output, "first-output") || first.Tools[0].CallSeq == 0 {
		t.Fatalf("turn 1 card should be restored with its own output: %+v", first)
	}
	if second == nil || len(second.Tools) != 1 || !strings.Contains(second.Tools[0].Output, "second-output") {
		t.Fatalf("turn 2 card (same call_id) should be restored with its own output: %+v", second)
	}
}

// Every subscriber gets its own copy, made before any copy is enqueued, so a
// consumer mutating its event cannot race with copying for the others.
func TestPublishCopiesBeforeEnqueue(t *testing.T) {
	eng, _, _ := newScriptedEngine(t, &scriptedProvider{})
	a, b := eng.Subscribe(), eng.Subscribe()
	const n = 300
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			ev := <-a
			ev.Approval.CallID = "mutated"
		}
	}()
	bad := 0
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			ev := <-b
			if ev.Approval.CallID != "orig" {
				bad++
			}
		}
	}()
	for i := 0; i < n; i++ {
		eng.emit(Event{Kind: EventApprovalRequested, Approval: &ApprovalPrompt{CallID: "orig"}})
	}
	wg.Wait()
	if bad != 0 {
		t.Fatalf("%d events seen mutated by another subscriber", bad)
	}
}

// A throttled board update that was skipped is published shortly after.
func TestThrottledBoardUpdateIsFlushed(t *testing.T) {
	eng, _, _ := newScriptedEngine(t, &scriptedProvider{})
	eng.mu.Lock()
	eng.board.StartTurn(1, "x")
	eng.mu.Unlock()
	eng.upsertToolCard(hitl.ToolCard{CallID: "c", ToolName: "shell"})
	events := eng.Subscribe()
	eng.updateToolCardThrottled("c", func(c *hitl.ToolCard) { c.Output += "line1\n" })
	eng.updateToolCardThrottled("c", func(c *hitl.ToolCard) { c.Output += "line2\n" })
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Board == nil {
				continue
			}
			if st := ev.Board.ActiveStep(); st != nil && len(st.Tools) == 1 && st.Tools[0].Output == "line1\nline2\n" {
				return
			}
		case <-deadline:
			t.Fatal("the last throttled update was never published")
		}
	}
}

// A human gate restores the phase that was showing before it.
func TestHumanGateRestoresPhase(t *testing.T) {
	eng, _, _ := newScriptedEngine(t, &scriptedProvider{})
	eng.mu.Lock()
	eng.busy = true
	eng.telemetry.Phase = "reviewing shell"
	eng.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := eng.awaitHumanApproval(ctx, &ApprovalPrompt{CallID: "c"}); ok {
		t.Fatal("expected the canceled gate to report no reply")
	}
	if tel := eng.Telemetry(); tel.Phase != "reviewing shell" || tel.WaitingForHuman {
		t.Fatalf("expected the phase restored after the gate, got %+v", tel)
	}
}

// A Cancel that lands after the turn's last check still discards queued
// steering instead of launching it.
func TestLateCancelDiscardsQueuedSteering(t *testing.T) {
	eng, _, _ := newScriptedEngine(t, &scriptedProvider{})
	eng.mu.Lock()
	eng.busy = true
	eng.idleDone = make(chan struct{})
	eng.board.StartTurn(1, "x")
	eng.turnCounter = 1
	eng.steering = []queuedSteering{{Text: "queued"}}
	eng.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	eng.finishTurnState(ctx, opTurn, false, false)
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if eng.busy || eng.turnCounter != 1 || len(eng.steering) != 0 {
		t.Fatalf("expected idle with the queue discarded, got busy=%v turn=%d steering=%d", eng.busy, eng.turnCounter, len(eng.steering))
	}
	st := eng.board.ActiveStep()
	if st == nil || len(st.Narrations) == 0 || !strings.Contains(st.Narrations[len(st.Narrations)-1].Text, "Discarded 1 queued message") {
		t.Fatalf("expected a notice about the discarded message, got %+v", st)
	}
}

// Canceling a manual compaction does not report a canceled turn, and input
// typed meanwhile still runs.
func TestCanceledManualCompactionRunsQueuedInput(t *testing.T) {
	mp := &scriptedProvider{blockPlan: true, steps: []scriptedStep{{items: []session.Item{say("Handled the queued request.")}}}}
	eng, store, _ := newScriptedEngine(t, mp)
	if _, err := store.AppendItem(1, "step-1", session.Item{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "earlier"}}}); err != nil {
		t.Fatal(err)
	}
	events := eng.Subscribe()
	if err := eng.RequestManualCompact(""); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mp.mu.Lock()
		started := mp.planCalls > 0
		mp.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("compaction planning never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := eng.SubmitUserInput("new request", nil); err != nil {
		t.Fatal(err)
	}
	eng.Cancel()

	sawCanceledTurn, finished := false, false
	timeout := time.After(10 * time.Second)
	for !finished {
		select {
		case ev := <-events:
			switch ev.Kind {
			case EventTurnCanceled:
				sawCanceledTurn = true
			case EventTurnFinished:
				finished = true
			}
		case <-timeout:
			t.Fatal("the queued request never ran")
		}
	}
	if sawCanceledTurn {
		t.Fatal("a canceled compaction must not be reported as a canceled turn")
	}
	if cp, _ := store.LastCompaction(); cp != nil {
		t.Fatal("a canceled compaction must not commit a checkpoint")
	}
}

func TestWaitIdleWaitsThroughChainedQueuedTurnAndShutdownPreventsChaining(t *testing.T) {
	mp := &scriptedProvider{blockPlan: true, steps: []scriptedStep{{items: []session.Item{say("Chained done.")}}}}
	eng, store, _ := newScriptedEngine(t, mp)
	if _, err := store.AppendItem(1, "step-1", session.Item{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "earlier"}}}); err != nil {
		t.Fatal(err)
	}
	if err := eng.RequestManualCompact(""); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mp.mu.Lock()
		started := mp.planCalls > 0
		mp.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("compaction never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := eng.SubmitUserInput("queued after compact", nil); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan bool, 1)
	go func() { waitDone <- eng.WaitIdle(10 * time.Second) }()
	time.Sleep(30 * time.Millisecond)
	eng.Cancel()
	if !<-waitDone {
		t.Fatal("WaitIdle timed out")
	}
	// When WaitIdle returned true, the chained turn must already be completely finished and engine idle.
	if eng.Telemetry().Busy || mp.mainRequests != 1 {
		t.Fatalf("WaitIdle returned prematurely before chained turn finished: busy=%v mainRequests=%d", eng.Telemetry().Busy, mp.mainRequests)
	}

	// Shutdown during manual compaction with queued input must NOT launch the queued turn.
	mp2 := &scriptedProvider{blockPlan: true, steps: []scriptedStep{{items: []session.Item{say("Must not run")}}}}
	eng2, store2, _ := newScriptedEngine(t, mp2)
	_, _ = store2.AppendItem(1, "step-1", session.Item{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "earlier"}}})
	if err := eng2.RequestManualCompact(""); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		mp2.mu.Lock()
		started := mp2.planCalls > 0
		mp2.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("compaction 2 never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := eng2.SubmitUserInput("queued during shutdown", nil); err != nil {
		t.Fatal(err)
	}
	eng2.Shutdown()
	if !eng2.WaitIdle(5 * time.Second) {
		t.Fatal("WaitIdle after Shutdown timed out")
	}
	if mp2.mainRequests != 0 {
		t.Fatalf("Shutdown should discard queued input without launching a new turn, got %d requests", mp2.mainRequests)
	}
}

func TestBareHumanApprovalIsRecordedInTopLevelTranscript(t *testing.T) {
	mp := &scriptedProvider{
		verdicts: []string{`{"verdict":"ask_human","reason":"needs approval","suggested_fix":""}`},
		steps: []scriptedStep{
			{items: []session.Item{call("s1", "shell", map[string]any{"command": "echo bare-ok"})}},
			{items: []session.Item{say("ok")}},
		},
	}
	eng, store, _ := newScriptedEngine(t, mp)
	events := eng.Subscribe()
	go func() {
		for ev := range events {
			if ev.Kind == EventApprovalRequested {
				eng.ResolveApproval(ev.Approval.CallID, true, "")
			}
		}
	}()
	runTurnAndWait(t, eng, "run")
	found := false
	for _, e := range store.TopLevelTranscript() {
		if e.Via == "approval_prompt" && strings.Contains(e.Text, "Approved") {
			found = true
		}
	}
	if !found {
		t.Fatalf("bare human approval without typed note should be recorded in TopLevelTranscript: %+v", store.TopLevelTranscript())
	}
}
