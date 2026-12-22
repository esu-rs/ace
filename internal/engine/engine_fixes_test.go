package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/esu-rs/ace/internal/compaction"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
	"github.com/esu-rs/ace/internal/shell"
)

// scriptedStep is one scripted main-model response.
type scriptedStep struct {
	items           []session.Item
	reasoningDeltas []string
	err             error // sent as EventFailed instead of items

	// A response that never finishes: after items, it streams a thought and
	// cutText, and then fails with cutErr or, with hang, waits for a cancel.
	cutText string
	cutErr  error
	hang    bool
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

// isPlanRequest reports whether req asks the model for a compaction plan, or
// for a revised one.
func isPlanRequest(req provider.Request) bool {
	return slices.ContainsFunc(req.Input, func(it session.Item) bool {
		return strings.HasPrefix(it.TextContent(), "This is a request from ace, not from the user: compact the context now")
	})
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
	case isPlanRequest(req):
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
		ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &session.Item{Kind: session.KindToolCall, CallID: "c-plan", ToolName: "compact_context", Arguments: plan}}
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 100, OutputTokens: 10}}
		close(ch)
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
	if st.hang || st.cutErr != nil {
		ch <- provider.StreamEvent{Type: provider.EventReasoningDelta, Delta: "unfinished thought"}
		if st.cutText != "" {
			ch <- provider.StreamEvent{Type: provider.EventTextDelta, Delta: st.cutText}
		}
		if st.cutErr != nil {
			ch <- provider.StreamEvent{Type: provider.EventFailed, Err: st.cutErr}
			close(ch)
			return ch, nil
		}
		go func() {
			<-ctx.Done()
			ch <- provider.StreamEvent{Type: provider.EventFailed, Err: ctx.Err()}
			close(ch)
		}()
		return ch, nil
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

func (m *scriptedProvider) LastTLSStatus() provider.TLSStatus {
	return provider.TLSStatus{VersionName: "TLS 1.3", CurveName: "X25519MLKEM768", CipherName: "TLS_AES_256_GCM_SHA384"}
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
				eng.SubmitDecision(ev.Decision.CallSeq, map[string]any{"db": "pg"}, "keep it simple")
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

// The reviewer sees all of an answer the human typed, however long.
func TestReviewerSeesTheWholeTypedAnswer(t *testing.T) {
	spec := hitl.DecisionSpec{Title: "Scope", Questions: []hitl.DecisionQuestion{{ID: "q", Prompt: "What may I change?", Kind: "text"}}}
	answer := strings.Repeat("Refactor the parser as you see fit. ", 30) + "But never touch\nthe release branch."
	got := describeDecision(spec, map[string]any{"q": answer}, "")
	if !strings.Contains(got, "But never touch the release branch.") {
		t.Fatalf("the end of the human's answer is missing:\n%s", got)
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

	board, _, _, _ := eng.Snapshot()
	st := board.Step(1, "step-1")
	if st == nil || len(st.Visuals) != 2 || st.Visuals[0].ID == st.Visuals[1].ID {
		t.Fatalf("expected two panels with distinct ids, got %+v", st)
	}
	res := resultsByCallID(store)
	if !strings.Contains(res["v1"].OutputText, `"`+st.Visuals[0].ID+`"`) {
		t.Fatalf("the result should report the assigned id: %+v", res["v1"])
	}
}

// view_attachment opens PNG and JPEG images only, recognized by content
// regardless of the name, and tells the model how to convert anything else.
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
		"photo.webp":    []byte("RIFF\x1a\x00\x00\x00WEBPVP8L"),
		"anim.gif":      []byte("GIF89a\x01\x00\x01\x00"),
		"cut.png":       buf.Bytes()[:40],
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

	for _, name := range []string{"doc.pdf", "disguised.png", "notes.txt", "photo.webp", "anim.gif"} {
		r := view(name)
		if !r.IsError || len(r.Attachments) != 0 || !strings.Contains(r.OutputText, "is not a PNG or JPEG image") ||
			!strings.Contains(r.OutputText, "render what you need to PNG") || !strings.Contains(r.OutputText, "extract the text") {
			t.Errorf("%s should be refused with advice on what to do instead: %+v", name, r)
		}
	}
	if r := view("cut.png"); !r.IsError || len(r.Attachments) != 0 || !strings.Contains(r.OutputText, "damaged") {
		t.Errorf("an image cut off after its header should be refused: %+v", r)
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
				eng.ResolveApproval(ev.Approval.CallSeq, true, "only this once")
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

// The card keeps the user's note apart from the output, also after a restart.
func TestApprovalNoteOnCardIsSeparateFromOutput(t *testing.T) {
	boardArgs := map[string]any{
		"tasks":          []any{map[string]any{"id": "work", "title": "Work", "status": "active"}},
		"active_step_id": "work",
	}
	mp := &scriptedProvider{
		verdicts: []string{`{"verdict":"ask_human","reason":"writes files","suggested_fix":""}`},
		steps: []scriptedStep{
			{items: []session.Item{call("b", "update_board", boardArgs)}},
			{items: []session.Item{call("s1", "shell", map[string]any{"command": "echo approved"})}},
			{items: []session.Item{say("ok")}},
		},
	}
	eng, store, workDir := newScriptedEngine(t, mp)
	events := eng.Subscribe()
	go func() {
		for ev := range events {
			if ev.Kind == EventApprovalRequested {
				eng.ResolveApproval(ev.Approval.CallSeq, true, "only this once")
			}
		}
	}()
	runTurnAndWait(t, eng, "run")
	reopened, _, err := session.Open(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := New(Config{WorkspaceDir: workDir, HarnessDir: filepath.Dir(filepath.Dir(store.Dir())), MainModel: "m", Client: &scriptedProvider{}, Store: reopened})
	if err != nil {
		t.Fatal(err)
	}
	for name, e := range map[string]*Engine{"live": eng, "restarted": restarted} {
		board, _, _, _ := e.Snapshot()
		st := board.Step(1, "work")
		if st == nil || len(st.Tools) != 1 {
			t.Fatalf("%s: expected one card, got %+v", name, st)
		}
		if c := st.Tools[0]; c.ApprovalNote != "only this once" || !strings.HasPrefix(c.Output, "exit_code: 0") || c.TimedOut {
			t.Errorf("%s: note %q, output %q, timed out %v", name, c.ApprovalNote, c.Output, c.TimedOut)
		}
	}
}

// A denial and the feedback typed with it reach the model and the reviewer.
func TestApprovalDenialReachesModelAndReviewer(t *testing.T) {
	mp := &scriptedProvider{
		verdicts: []string{`{"verdict":"ask_human","reason":"writes files","suggested_fix":""}`},
		steps: []scriptedStep{
			{items: []session.Item{call("s1", "shell", map[string]any{"command": "echo denied-command"})}},
			{items: []session.Item{say("ok")}},
		},
	}
	eng, store, _ := newScriptedEngine(t, mp)
	events := eng.Subscribe()
	go func() {
		for ev := range events {
			if ev.Kind == EventApprovalRequested {
				eng.ResolveApproval(ev.Approval.CallSeq, false, "Stop retrying")
			}
		}
	}()
	runTurnAndWait(t, eng, "run")
	s1 := resultsByCallID(store)["s1"]
	if !s1.IsError || !strings.Contains(s1.OutputText, "The user denied this call") || !strings.Contains(s1.OutputText, "Stop retrying") ||
		!strings.Contains(s1.HumanText, "Denied") || !strings.Contains(s1.HumanText, "Stop retrying") {
		t.Fatalf("expected the denial and feedback in the result, got %+v", s1)
	}
	for _, entry := range store.TopLevelTranscript() {
		if entry.Via == "approval_prompt" && strings.Contains(entry.Text, "Stop retrying") {
			return
		}
	}
	t.Fatal("expected the denial in the reviewer's top-level transcript")
}

// The state of a compaction is published while it runs and cleared as soon as
// it ends, so that a decision prompt later in the turn never shows it.
func TestCompactionProgressEndsWithTheCompaction(t *testing.T) {
	mp := &scriptedProvider{steps: []scriptedStep{
		{items: []session.Item{say("Looking."), call("s1", "shell", map[string]any{"command": "echo hi"})}},
		{items: []session.Item{
			call("c1", "compact_context", map[string]any{"preset": "tier1_prune_tools"}),
			call("d1", "decision_prompt", map[string]any{"title": "Pick", "context": "ctx", "questions": []any{
				map[string]any{"id": "q", "prompt": "Which?", "kind": "text"},
			}}),
		}},
		{items: []session.Item{say("ok")}},
	}}
	eng, store, _ := newScriptedEngine(t, mp)
	events := eng.Subscribe()
	stages := make(chan compaction.Stage, 64)
	stuck := make(chan bool, 1)
	go func() {
		for ev := range events {
			if ev.Telemetry != nil && ev.Telemetry.CompactionProgress != nil {
				select {
				case stages <- ev.Telemetry.CompactionProgress.Stage:
				default:
				}
			}
			if ev.Kind == EventDecisionRequested {
				stuck <- eng.Telemetry().CompactionProgress != nil
				eng.SubmitDecision(ev.Decision.CallSeq, map[string]any{"q": "a"}, "")
			}
		}
	}()
	runTurnAndWait(t, eng, "run")
	if r := resultsByCallID(store)["c1"]; r.IsError {
		t.Fatalf("compact_context failed: %s", r.OutputText)
	}
	select {
	case s := <-stuck:
		if s {
			t.Fatal("the decision prompt still shows a compaction in progress")
		}
	default:
		t.Fatal("the decision prompt never opened")
	}
	if len(stages) == 0 {
		t.Fatal("the compaction reported no progress")
	}

	if err := eng.RequestManualCompact(""); err != nil {
		t.Fatal(err)
	}
	if !eng.WaitIdle(10 * time.Second) {
		t.Fatal("manual compaction did not finish")
	}
	if p := eng.Telemetry().CompactionProgress; p != nil {
		t.Fatalf("progress outlived the manual compaction: %+v", p)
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
	board, _, _, _ := eng.Snapshot()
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
	board, _, _, _ := eng.Snapshot()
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
	board, _, _, _ := eng2.Snapshot()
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
	if tel := eng.Telemetry(); !tel.Busy || !tel.ManualCompaction || tel.SteeringQueued != 1 {
		t.Fatalf("expected a manual compaction with one message waiting, got %+v", tel)
	}
	eng.Cancel()

	sawCanceledTurn, finished := false, false
	timeout := time.After(10 * time.Second)
	for !finished {
		select {
		case ev := <-events:
			switch ev.Kind {
			case EventTurnStarted:
				if eng.Telemetry().ManualCompaction {
					t.Fatal("the turn that follows a manual compaction is still reported as one")
				}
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
				eng.ResolveApproval(ev.Approval.CallSeq, true, "")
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

func TestBoundReviewerTranscriptPreservesCurrentTurnAndBoundsOversizedEntries(t *testing.T) {
	// 1. 66 entries where top[1] alone nearly fills the budget and top[64..65]
	// are the current turn, whose user constraint must survive.
	top := make([]session.TopLevelEntry, 66)
	top[0] = session.TopLevelEntry{Seq: 1, TurnID: 1, Role: session.RoleUser, Text: "Initial goal"}
	top[1] = session.TopLevelEntry{Seq: 2, TurnID: 1, Role: session.RoleUser, Text: strings.Repeat("A", maxReviewerTranscriptBytes-100)}
	for i := 2; i < 64; i++ {
		top[i] = session.TopLevelEntry{Seq: int64(i + 1), TurnID: 1, Role: session.RoleAssistant, Text: "step"}
	}
	top[64] = session.TopLevelEntry{Seq: 65, TurnID: 2, Role: session.RoleUser, Text: "Do NOT delete production files"}
	top[65] = session.TopLevelEntry{Seq: 66, TurnID: 2, Role: session.RoleAssistant, Text: "Checking workspace"}

	got := boundReviewerTranscript(top)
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
	got2 := boundReviewerTranscript(hugeGoal)
	if len(got2) != 3 || got2[2].Text != "Never push to remote" {
		t.Fatalf("oversized top[0] dropped later user instructions: len=%d", len(got2))
	}
	if !utf8.ValidString(got2[0].Text) || len(got2[0].Text) > maxReviewerTranscriptBytes/2 {
		t.Fatalf("trimmed top[0] invalid UTF-8 or over half budget: valid=%v len=%d", utf8.ValidString(got2[0].Text), len(got2[0].Text))
	}

	// 3. Oversized current-turn assistant reply (> 256 KB) must still retain top[0],
	// the current turn's opening user constraint, and a bounded UTF-8 slice of the reply.
	hugeReply := []session.TopLevelEntry{
		{Seq: 1, TurnID: 1, Role: session.RoleUser, Text: "Initial goal"},
		{Seq: 2, TurnID: 2, Role: session.RoleUser, Text: "Only touch foo.go"},
		{Seq: 3, TurnID: 2, Role: session.RoleAssistant, Text: strings.Repeat("日", 100_000)}, // 300 KB UTF-8
	}
	got3 := boundReviewerTranscript(hugeReply)
	if len(got3) != 3 || got3[1].Text != "Only touch foo.go" || !utf8.ValidString(got3[2].Text) {
		t.Fatalf("oversized current-turn entry dropped constraint or corrupted UTF-8: len=%d", len(got3))
	}
	totalBytes := 0
	for _, e := range got3 {
		totalBytes += len(e.Text)
	}
	if totalBytes > maxReviewerTranscriptBytes {
		t.Fatalf("bounded transcript exceeded budget: %d > %d", totalBytes, maxReviewerTranscriptBytes)
	}

	// 4. Single-entry and two-entry oversized transcripts must also be bounded.
	singleHuge := []session.TopLevelEntry{
		{Seq: 1, TurnID: 1, Role: session.RoleUser, Text: strings.Repeat("Z", 400_000)},
	}
	got4 := boundReviewerTranscript(singleHuge)
	if len(got4) != 1 || len(got4[0].Text) > maxReviewerTranscriptBytes {
		t.Fatalf("single oversized entry was not bounded: len=%d bytes=%d", len(got4), len(got4[0].Text))
	}
	pairHuge := []session.TopLevelEntry{
		{Seq: 1, TurnID: 1, Role: session.RoleUser, Text: strings.Repeat("X", 300_000)},
		{Seq: 2, TurnID: 1, Role: session.RoleAssistant, Text: strings.Repeat("Y", 300_000)},
	}
	got5 := boundReviewerTranscript(pairHuge)
	if len(got5) != 2 || len(got5[0].Text)+len(got5[1].Text) > maxReviewerTranscriptBytes {
		t.Fatalf("two-entry oversized transcript was not bounded: len=%d bytes=%d", len(got5), len(got5[0].Text)+len(got5[1].Text))
	}
}

type zeroUsageIncompleteClient struct {
	step int
}

func (c *zeroUsageIncompleteClient) StreamResponse(context.Context, provider.Request) (<-chan provider.StreamEvent, error) {
	c.step++
	ch := make(chan provider.StreamEvent, 4)
	msg := say("ok")
	ch <- provider.StreamEvent{Type: provider.EventItemDone, Item: &msg}
	if c.step == 1 {
		ch <- provider.StreamEvent{Type: provider.EventCompleted, Usage: &provider.Usage{InputTokens: 350_000, OutputTokens: 20}}
	} else {
		ch <- provider.StreamEvent{Type: provider.EventIncomplete, IncompleteReason: "max_output_tokens", Usage: &provider.Usage{InputTokens: 0, OutputTokens: 10}}
	}
	close(ch)
	return ch, nil
}
func (c *zeroUsageIncompleteClient) ProbeInputTokens(context.Context, provider.Request) (provider.Usage, error) {
	return provider.Usage{InputTokens: 5000}, nil
}
func (c *zeroUsageIncompleteClient) LastTLSStatus() provider.TLSStatus { return provider.TLSStatus{} }

func TestStreamZeroInputTokensDoesNotClobberCurrentInputTokens(t *testing.T) {
	harnessDir := t.TempDir()
	workDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-zero-usage")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := New(Config{
		WorkspaceDir: workDir,
		HarnessDir:   harnessDir,
		MainModel:    "test/main",
		Client:       &zeroUsageIncompleteClient{},
		Store:        store,
	})
	if err != nil {
		t.Fatal(err)
	}
	runTurnAndWait(t, eng, "first")
	if got := eng.Telemetry().CurrentInputTokens; got != 350_000 {
		t.Fatalf("expected 350000 input tokens after step 1, got %d", got)
	}
	runTurnAndWait(t, eng, "second")
	if got := eng.Telemetry().CurrentInputTokens; got != 350_000 {
		t.Fatalf("zero InputTokens on EventIncomplete clobbered CurrentInputTokens to %d", got)
	}
}

func TestSubscribeUnsubscribeAndShutdownCloseChannels(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := session.Create(harnessDir, "sess-unsub")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := New(Config{
		WorkspaceDir: t.TempDir(),
		HarnessDir:   harnessDir,
		MainModel:    "test/main",
		Client:       &scriptedProvider{},
		Store:        store,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch1 := eng.Subscribe()
	ch2 := eng.Subscribe()
	eng.Unsubscribe(ch1)

	select {
	case _, ok := <-ch1:
		if ok {
			t.Fatal("expected unsubscribed channel to close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for unsubscribed channel to close")
	}

	eng.Shutdown()
	select {
	case _, ok := <-ch2:
		if ok {
			t.Fatal("expected remaining subscriber channel to close on Shutdown")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Shutdown to close subscriber channel")
	}

	// Subscribing after Shutdown on an idle engine returns a closed channel immediately.
	ch3 := eng.Subscribe()
	if _, ok := <-ch3; ok {
		t.Fatal("expected Subscribe after Shutdown to return a closed channel")
	}
}

func TestDecisionPivotWithReusedCallIDDoesNotInheritPriorQA(t *testing.T) {
	spec1 := map[string]any{
		"title":   "Choose database",
		"context": "Pick DB",
		"questions": []any{map[string]any{
			"id": "db", "prompt": "DB?", "kind": "single_choice",
			"options": []any{map[string]any{"id": "pg", "label": "Postgres"}, map[string]any{"id": "sq", "label": "SQLite"}},
		}},
	}
	spec2 := map[string]any{
		"title":   "Choose license",
		"context": "Pick license",
		"questions": []any{map[string]any{
			"id": "lic", "prompt": "License?", "kind": "single_choice",
			"options": []any{map[string]any{"id": "mit", "label": "MIT"}, map[string]any{"id": "gpl", "label": "GPL"}},
		}},
	}
	sp := &scriptedProvider{
		steps: []scriptedStep{
			{items: []session.Item{call("call_0", "decision_prompt", spec1)}},
			{items: []session.Item{
				say("Postgres is better, actually let's pick a license instead."),
				call("call_0", "decision_prompt", spec2),
			}},
			{items: []session.Item{say("Done.")}},
		},
	}
	eng, _, _ := newScriptedEngine(t, sp)
	events := eng.Subscribe()
	defer eng.Unsubscribe(events)

	if err := eng.SubmitUserInput("decide", nil); err != nil {
		t.Fatal(err)
	}
	seenDecisions := 0
	var secondCard *hitl.DecisionCard
	deadline := time.After(5 * time.Second)
	for seenDecisions < 2 {
		select {
		case ev := <-events:
			if ev.Kind == EventDecisionRequested && ev.Decision != nil {
				seenDecisions++
				if seenDecisions == 1 {
					eng.AskDecisionClarification(ev.Decision.CallSeq, "Why Postgres?", map[string]any{"db": "pg"})
				} else {
					secondCard = ev.Decision
					eng.SubmitDecision(ev.Decision.CallSeq, map[string]any{"lic": "mit"}, "")
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for 2 decisions (got %d)", seenDecisions)
		}
	}
	if !eng.WaitIdle(5 * time.Second) {
		t.Fatal("engine did not settle")
	}
	if secondCard == nil || secondCard.Spec.Title != "Choose license" {
		t.Fatalf("unexpected second card: %+v", secondCard)
	}
	if len(secondCard.QA) != 0 {
		t.Fatalf("unrelated pivoted decision inherited prior Q&A: %+v", secondCard.QA)
	}
}

// The prompts are built with format verbs, and a wrong argument would show up
// in them as "%!".
func TestPromptsAreFormattedCompletely(t *testing.T) {
	env := shell.EnvInfo{OS: "linux", Arch: "amd64", ShellName: "bash", ShellPath: "/bin/bash", Warning: "a shell warning"}
	sys := BuildSystemPrompt("/work/project", "/home/me/.ace_harness", env)
	for _, want := range []string{"linux / amd64", "bash (/bin/bash)", "a shell warning", "/work/project", "harness directory (/home/me/.ace_harness)", "400000", "100000", "https://github.com/esu-rs/ace"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt is missing %q", want)
		}
	}
	texts := map[string]string{"system prompt": sys}
	for _, td := range ToolDefinitions() {
		texts[td.Name] = td.Description
	}
	for name, text := range texts {
		if strings.Contains(text, "%!") || strings.Contains(text, "%d") || strings.Contains(text, "%s") {
			t.Errorf("%s has a format verb without a matching argument:\n%s", name, text)
		}
	}
}

// Moving to another step shows the model its open Carried Thoughts, and what
// it has left out.
func TestUpdateBoardReviewsThoughtsOnStepChange(t *testing.T) {
	eng, _, _ := newScriptedEngine(t, &scriptedProvider{})
	eng.board.StartTurn(1, "request")
	update := func(args map[string]any) string {
		t.Helper()
		res := eng.runUpdateBoard(1, call("b", "update_board", args))
		if res.IsError {
			t.Fatalf("update failed: %s", res.OutputText)
		}
		return res.OutputText
	}
	task := func(id, status string) map[string]any {
		return map[string]any{"id": id, "title": id, "status": status}
	}

	if out := update(map[string]any{"tasks": []any{task("look", "active"), task("fix", "pending"), task("check", "pending"), task("finished", "pending")}}); strings.Contains(out, "Carried Thoughts") {
		t.Errorf("the first plan needs no reminder, got %q", out)
	}
	eng.upsertToolCard(hitl.ToolCard{CallID: "s1", ToolName: "shell"})
	if out := update(map[string]any{"active_step_id": "fix"}); !strings.Contains(out, "no Carried Thoughts for this request yet") {
		t.Errorf("a step change after work without any thoughts should be pointed out, got %q", out)
	}
	thought := map[string]any{"id": "a1", "kind": "assumption", "text": "The cache is cold.", "status": "open"}
	if out := update(map[string]any{"upsert_thoughts": []any{thought}}); strings.Contains(out, "Open Carried Thoughts") {
		t.Errorf("an update that stays on its step needs no review, got %q", out)
	}
	out := update(map[string]any{"active_step_id": "finished"})
	for _, want := range []string{"Open Carried Thoughts: a1 (assumption).", "Settle any", "still pending: check."} {
		if !strings.Contains(out, want) {
			t.Errorf("finishing should mention %q, got %q", want, out)
		}
	}
	thought["status"] = "resolved"
	if out := update(map[string]any{"upsert_thoughts": []any{thought}, "tasks": []any{task("look", "done"), task("fix", "done"), task("check", "done"), task("finished", "active")}}); strings.Contains(out, "Carried Thoughts") || strings.Contains(out, "still pending") {
		t.Errorf("nothing is left to review, got %q", out)
	}
}
