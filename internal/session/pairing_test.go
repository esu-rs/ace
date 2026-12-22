package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func mustAppendItem(t *testing.T, s *Store, turn int, it Item) Record {
	t.Helper()
	rec, err := s.AppendItem(turn, "s1", it)
	if err != nil {
		t.Fatalf("AppendItem(%+v): %v", it, err)
	}
	return rec
}

func mustAppendAudit(t *testing.T, s *Store, turn int, a AuditRecord) Record {
	t.Helper()
	rec, err := s.AppendAudit(turn, "s1", a)
	if err != nil {
		t.Fatalf("AppendAudit(%+v): %v", a, err)
	}
	return rec
}

// reusedCallSession builds two turns that both use provider call ID "call_0",
// each with a reviewer verdict and a spilled shell output.
func reusedCallSession(t *testing.T) (s *Store, calls, results [2]Record) {
	t.Helper()
	s, err := Create(t.TempDir(), "sess-reuse")
	if err != nil {
		t.Fatal(err)
	}
	for turn := 1; turn <= 2; turn++ {
		mustAppendItem(t, s, turn, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: fmt.Sprintf("request %d", turn)}}})
		calls[turn-1] = mustAppendItem(t, s, turn, Item{Kind: KindToolCall, CallID: "call_0", ToolName: "shell", Arguments: fmt.Sprintf(`{"command":"echo turn%d"}`, turn)})
		mustAppendAudit(t, s, turn, AuditRecord{Kind: AuditReviewer, CallID: "call_0", Summary: fmt.Sprintf("allow: turn %d", turn)})
		spill, err := s.WriteSpill("call_0", []byte(fmt.Sprintf("turn%d line1\nturn%d line2\n", turn, turn)))
		if err != nil {
			t.Fatal(err)
		}
		results[turn-1] = mustAppendItem(t, s, turn, Item{Kind: KindToolResult, CallID: "call_0", ToolName: "shell", OutputText: fmt.Sprintf("turn%d", turn), Truncated: true, SpillPath: spill})
	}
	return s, calls, results
}

func TestCallSeqPairsReusedCallIDs(t *testing.T) {
	s, calls, results := reusedCallSession(t)

	for i := range results {
		if results[i].Item.CallSeq != calls[i].Seq {
			t.Fatalf("result %d paired with call seq %d, want %d", i, results[i].Item.CallSeq, calls[i].Seq)
		}
	}

	idx, err := s.QueryHistory(HistoryQuery{View: ViewToolIndex})
	if err != nil {
		t.Fatal(err)
	}
	if idx.Returned != 2 {
		t.Fatalf("tool_index returned %d entries, want 2: %+v", idx.Returned, idx)
	}
	for i, e := range idx.Entries {
		if e.Seq != calls[i].Seq || e.ResultSeq != results[i].Seq {
			t.Fatalf("tool_index entry %d paired call %d with result %d; want %d with %d", i, e.Seq, e.ResultSeq, calls[i].Seq, results[i].Seq)
		}
		if want := fmt.Sprintf("allow: turn %d", i+1); e.Verdict != want {
			t.Fatalf("tool_index entry %d verdict %q, want %q", i, e.Verdict, want)
		}
		if !e.HasSpill {
			t.Fatalf("tool_index entry %d should report has_spill", i)
		}
	}

	// Spill by tool-call seq or tool-result seq returns that call's own output.
	for i := range calls {
		want := fmt.Sprintf("turn%d line1", i+1)
		for _, seq := range []int64{calls[i].Seq, results[i].Seq} {
			res, err := s.QueryHistory(HistoryQuery{View: ViewSpill, Seq: seq})
			if err != nil || !strings.Contains(res.SpillText, want) {
				t.Fatalf("spill by seq %d: got %q err=%v, want it to contain %q", seq, res.SpillText, err, want)
			}
		}
	}

	// A reused call_id is ambiguous and must name the seqs to use instead.
	_, err = s.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "call_0"})
	if err == nil || !strings.Contains(err.Error(), "reused") || !strings.Contains(err.Error(), fmt.Sprint(calls[0].Seq)) || !strings.Contains(err.Error(), fmt.Sprint(calls[1].Seq)) {
		t.Fatalf("expected ambiguity error listing call seqs %d and %d, got %v", calls[0].Seq, calls[1].Seq, err)
	}

	// Item view: calls carry arguments only (no duplicate text); results carry call_seq.
	items, err := s.QueryHistory(HistoryQuery{View: ViewItem, CallID: "call_0"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range items.Entries {
		switch e.Kind {
		case KindToolCall:
			if e.Text != "" || e.Arguments == "" {
				t.Fatalf("tool call entry should have arguments and no text: %+v", e)
			}
		case KindToolResult:
			if e.CallSeq == 0 {
				t.Fatalf("tool result entry missing call_seq: %+v", e)
			}
		}
	}
}

func TestCallSeqFIFOWithinOneBatch(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-batch")
	if err != nil {
		t.Fatal(err)
	}
	c1 := mustAppendItem(t, s, 1, Item{Kind: KindToolCall, CallID: "dup", ToolName: "shell", Arguments: `{"command":"a"}`})
	c2 := mustAppendItem(t, s, 1, Item{Kind: KindToolCall, CallID: "dup", ToolName: "shell", Arguments: `{"command":"b"}`})
	a1 := mustAppendAudit(t, s, 1, AuditRecord{Kind: AuditReviewer, CallID: "dup", Summary: "allow: a"})
	r1 := mustAppendItem(t, s, 1, Item{Kind: KindToolResult, CallID: "dup", ToolName: "shell", OutputText: "A"})
	a2 := mustAppendAudit(t, s, 1, AuditRecord{Kind: AuditReviewer, CallID: "dup", Summary: "allow: b"})
	r2 := mustAppendItem(t, s, 1, Item{Kind: KindToolResult, CallID: "dup", ToolName: "shell", OutputText: "B"})
	if a1.Audit.CallSeq != c1.Seq || r1.Item.CallSeq != c1.Seq || a2.Audit.CallSeq != c2.Seq || r2.Item.CallSeq != c2.Seq {
		t.Fatalf("FIFO pairing wrong: a1=%d r1=%d a2=%d r2=%d (calls %d, %d)", a1.Audit.CallSeq, r1.Item.CallSeq, a2.Audit.CallSeq, r2.Item.CallSeq, c1.Seq, c2.Seq)
	}
	// An audit written after both calls were answered pairs with the newest call.
	late := mustAppendAudit(t, s, 1, AuditRecord{Kind: AuditDecision, CallID: "dup", Summary: "late"})
	if late.Audit.CallSeq != c2.Seq {
		t.Fatalf("late audit paired with %d, want newest call %d", late.Audit.CallSeq, c2.Seq)
	}
	if got, ok := s.ResultForCall(c1.Seq); !ok || got.Seq != r1.Seq {
		t.Fatalf("ResultForCall(%d) = %d, %v; want %d", c1.Seq, got.Seq, ok, r1.Seq)
	}
}

func TestCallSeqValidation(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-validate")
	if err != nil {
		t.Fatal(err)
	}
	c := mustAppendItem(t, s, 1, Item{Kind: KindToolCall, CallID: "x", ToolName: "shell"})
	msg := mustAppendItem(t, s, 1, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "hi"}}})

	if _, err := s.AppendItem(1, "s1", Item{Kind: KindToolResult, CallID: "x", CallSeq: msg.Seq}); err == nil {
		t.Fatal("expected a result whose call_seq is not an open call to be rejected")
	}
	if _, err := s.AppendItem(1, "s1", Item{Kind: KindToolResult, CallID: "other", CallSeq: c.Seq}); err == nil {
		t.Fatal("expected a result whose call_id differs from its call_seq's call to be rejected")
	}
	if _, err := s.AppendItem(1, "s1", Item{Kind: KindToolCall, CallID: "y", CallSeq: c.Seq}); err == nil {
		t.Fatal("expected call_seq on a tool call to be rejected")
	}
	if _, err := s.AppendAudit(1, "s1", AuditRecord{Kind: AuditReviewer, CallID: "x", CallSeq: msg.Seq}); err == nil {
		t.Fatal("expected an audit whose call_seq is not a tool call to be rejected")
	}
	r := mustAppendItem(t, s, 1, Item{Kind: KindToolResult, CallID: "x", CallSeq: c.Seq, OutputText: "ok"})
	if r.Item.CallSeq != c.Seq {
		t.Fatalf("explicit call_seq not preserved: %d", r.Item.CallSeq)
	}
	if _, err := s.AppendItem(1, "s1", Item{Kind: KindToolResult, CallID: "x", CallSeq: c.Seq}); err == nil {
		t.Fatal("expected a second result for an already answered call to be rejected")
	}
}

func TestSpillReadableWhileCallRunning(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-running")
	if err != nil {
		t.Fatal(err)
	}
	c := mustAppendItem(t, s, 1, Item{Kind: KindToolCall, CallID: "run", ToolName: "shell"})
	if _, err := s.QueryHistory(HistoryQuery{View: ViewSpill, Seq: c.Seq}); err == nil {
		t.Fatal("expected no spill before one is written")
	}
	p, err := s.WriteSpill("run", []byte("live output\n"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.QueryHistory(HistoryQuery{View: ViewSpill, Seq: c.Seq})
	if err != nil || !strings.Contains(res.SpillText, "live output") {
		t.Fatalf("spill of running call not readable by call seq: %+v err=%v", res, err)
	}
	mustAppendItem(t, s, 1, Item{Kind: KindToolResult, CallID: "run", ToolName: "shell", SpillPath: p, Truncated: true})
	res, err = s.QueryHistory(HistoryQuery{View: ViewSpill, Seq: c.Seq})
	if err != nil || !strings.Contains(res.SpillText, "live output") {
		t.Fatalf("spill not readable after result persisted: %+v err=%v", res, err)
	}
	if res, err := s.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "run"}); err != nil || !strings.Contains(res.SpillText, "live output") {
		t.Fatalf("unambiguous call_id lookup failed: %+v err=%v", res, err)
	}
}

func TestReloadProducesIdenticalProjection(t *testing.T) {
	s, _, _ := reusedCallSession(t)
	mustAppendItem(t, s, 2, Item{Kind: KindToolCall, CallID: "dec", ToolName: "decision_prompt", Arguments: `{"title":"Pick"}`})
	mustAppendItem(t, s, 2, Item{Kind: KindToolResult, CallID: "dec", ToolName: "decision_prompt", OutputText: `{"status":"decided"}`, HumanText: "Decision \"Pick\": A"})
	mustAppendItem(t, s, 2, Item{Kind: KindMessage, Role: RoleAssistant, Parts: []ContentPart{{Kind: PartText, Text: "done"}}})
	if _, err := s.AppendCompaction(2, "s1", CompactionCheckpoint{
		UpToSeq:           s.LastSeq() - 1,
		Tier:              "agent_plan",
		MaterializedItems: []Item{{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "[Summary]"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	mustAppendItem(t, s, 3, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "after compaction"}}})

	reloaded, warnings, err := Open(s.Dir())
	if err != nil || warnings != 0 {
		t.Fatalf("Open: warnings=%d err=%v", warnings, err)
	}
	if !reflect.DeepEqual(s.ActiveContext("sys"), reloaded.ActiveContext("sys")) {
		t.Fatal("ActiveContext differs after reload")
	}
	if !reflect.DeepEqual(s.TopLevelTranscript(), reloaded.TopLevelTranscript()) {
		t.Fatal("TopLevelTranscript differs after reload")
	}
	for _, view := range []HistoryView{ViewTopLevel, ViewUserOnly, ViewToolIndex} {
		a, errA := s.QueryHistory(HistoryQuery{View: view})
		b, errB := reloaded.QueryHistory(HistoryQuery{View: view})
		if errA != nil || errB != nil || RenderHistoryResult(a) != RenderHistoryResult(b) {
			t.Fatalf("view %s differs after reload (errA=%v errB=%v):\n%s\n---\n%s", view, errA, errB, RenderHistoryResult(a), RenderHistoryResult(b))
		}
	}
	// Appending after reload continues the same log cleanly.
	mustAppendItem(t, reloaded, 4, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "more"}}})
	if cp, _ := reloaded.LastCompaction(); cp == nil || cp.UpToSeq != s.LastSeq()-3 {
		t.Fatalf("reloaded checkpoint wrong: %+v", cp)
	}
}

func TestOpenPairsLegacyLogWithoutCallSeq(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions", "legacy")
	if err := os.MkdirAll(filepath.Join(dir, OutputsSubdir), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"seq":1,"turn_id":1,"timestamp":"2026-01-01T00:00:00Z","kind":"item","item":{"kind":"tool_call","call_id":"call_0","tool_name":"shell","arguments":"{}"}}`,
		`{"seq":2,"turn_id":1,"timestamp":"2026-01-01T00:00:00Z","kind":"audit","audit":{"kind":"reviewer","call_id":"call_0","summary":"allow: one"}}`,
		`{"seq":3,"turn_id":1,"timestamp":"2026-01-01T00:00:00Z","kind":"item","item":{"kind":"tool_result","call_id":"call_0","tool_name":"shell","output_text":"one"}}`,
		`{"seq":4,"turn_id":2,"timestamp":"2026-01-01T00:00:00Z","kind":"item","item":{"kind":"tool_call","call_id":"call_0","tool_name":"shell","arguments":"{}"}}`,
		`{"seq":5,"turn_id":2,"timestamp":"2026-01-01T00:00:00Z","kind":"audit","audit":{"kind":"reviewer","call_id":"call_0","summary":"allow: two"}}`,
		`{"seq":6,"turn_id":2,"timestamp":"2026-01-01T00:00:00Z","kind":"item","item":{"kind":"tool_result","call_id":"call_0","tool_name":"shell","output_text":"two"}}`,
	}
	if err := os.WriteFile(filepath.Join(dir, EventsFileName), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := s.QueryHistory(HistoryQuery{View: ViewToolIndex})
	if err != nil || idx.Returned != 2 {
		t.Fatalf("tool_index: %+v err=%v", idx, err)
	}
	if idx.Entries[0].ResultSeq != 3 || idx.Entries[0].Verdict != "allow: one" || idx.Entries[1].ResultSeq != 6 || idx.Entries[1].Verdict != "allow: two" {
		t.Fatalf("legacy pairing wrong: %+v", idx.Entries)
	}
}

func TestQueryHistoryRenderedSizeNeverExceedsMaxBytes(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-size")
	if err != nil {
		t.Fatal(err)
	}
	heavy := strings.Repeat("<\"\\\x01é>", 400)
	var seqs []int64
	for i := 0; i < 60; i++ {
		text := fmt.Sprintf("entry %d %s", i, strings.Repeat(heavy, i%7))
		role := RoleUser
		if i%2 == 1 {
			role = RoleAssistant
		}
		rec := mustAppendItem(t, s, 1+i/10, Item{Kind: KindMessage, Role: role, Parts: []ContentPart{{Kind: PartText, Text: text}}})
		seqs = append(seqs, rec.Seq)
		c := mustAppendItem(t, s, 1+i/10, Item{Kind: KindToolCall, CallID: fmt.Sprintf("c%d", i), ToolName: strings.Repeat("t", 1+i%5), Arguments: `{"command":"` + strings.Repeat("\\\"", i*40) + `"}`})
		mustAppendAudit(t, s, 1+i/10, AuditRecord{Kind: AuditReviewer, CallID: c.Item.CallID, Summary: "allow: " + strings.Repeat("\x02", i*30)})
		mustAppendItem(t, s, 1+i/10, Item{Kind: KindToolResult, CallID: c.Item.CallID, ToolName: c.Item.ToolName, OutputText: strings.Repeat(heavy, i%5)})
	}

	for _, maxBytes := range []int{1000, 1500, 2600, 5000, 12000, 48000} {
		for _, view := range []HistoryView{ViewTopLevel, ViewUserOnly, ViewToolIndex} {
			res, err := s.QueryHistory(HistoryQuery{View: view, MaxBytes: maxBytes})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(RenderHistoryResult(res)); got > maxBytes {
				t.Fatalf("view %s max_bytes=%d rendered %d bytes", view, maxBytes, got)
			}
		}
		res, err := s.QueryHistory(HistoryQuery{View: ViewItem, FromSeq: 1, MaxBytes: maxBytes})
		if err != nil {
			t.Fatal(err)
		}
		if got := len(RenderHistoryResult(res)); got > maxBytes {
			t.Fatalf("item view max_bytes=%d rendered %d bytes", maxBytes, got)
		}
	}

	// Paging through top_level with next_offset returns every message exactly once.
	var got []int64
	offset := 0
	for pages := 0; ; pages++ {
		if pages > 200 {
			t.Fatal("top_level paging did not terminate")
		}
		res, err := s.QueryHistory(HistoryQuery{View: ViewTopLevel, Offset: offset, MaxBytes: 3000})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range res.Entries {
			got = append(got, e.Seq)
		}
		if !res.HasMore {
			break
		}
		if res.NextOffset <= offset {
			t.Fatalf("next_offset %d did not advance past %d", res.NextOffset, offset)
		}
		offset = res.NextOffset
	}
	if !reflect.DeepEqual(got, seqs) {
		t.Fatalf("paged seqs %v, want %v", got, seqs)
	}
}

func TestSpillPagingCoversEveryLineOnce(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-spill-paging")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for i := 0; i < 300; i++ {
		lines = append(lines, fmt.Sprintf("line %d %s", i+1, strings.Repeat("\"\\", i%50)))
	}
	if _, err := s.WriteSpill("p", []byte(strings.Join(lines, "\n")+"\n")); err != nil {
		t.Fatal(err)
	}
	next, nextByte := 1, 0
	var seen []string
	for pages := 0; ; pages++ {
		if pages > 500 {
			t.Fatal("spill paging did not terminate")
		}
		res, err := s.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "p", StartLine: next, StartByte: nextByte, MaxLines: 40, MaxBytes: 1200})
		if err != nil {
			t.Fatal(err)
		}
		if got := len(RenderHistoryResult(res)); got > 1200 {
			t.Fatalf("spill page rendered %d bytes", got)
		}
		for _, l := range strings.Split(strings.TrimSuffix(res.SpillText, "\n"), "\n") {
			if l != "" && !strings.Contains(l, "(from byte") {
				seen = append(seen, l)
			}
		}
		if !res.HasMore {
			break
		}
		next, nextByte = res.NextStartLine, res.NextStartByte
	}
	for i := range lines {
		prefix := fmt.Sprintf("%d: line %d ", i+1, i+1)
		if i >= len(seen) || !strings.HasPrefix(seen[i], prefix) {
			t.Fatalf("line %d missing or out of order in paged spill output", i+1)
		}
	}
}

func TestTopLevelTranscriptIncludesHumanControlInput(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-human")
	if err != nil {
		t.Fatal(err)
	}
	mustAppendItem(t, s, 1, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "clean up"}}})
	mustAppendItem(t, s, 1, Item{Kind: KindToolCall, CallID: "d1", ToolName: "decision_prompt", Arguments: `{}`})
	mustAppendItem(t, s, 1, Item{Kind: KindToolResult, CallID: "d1", ToolName: "decision_prompt", OutputText: `{"status":"decided"}`, HumanText: "Decision: delete old branches"})
	mustAppendItem(t, s, 1, Item{Kind: KindToolCall, CallID: "sh", ToolName: "shell", Arguments: `{}`})
	mustAppendItem(t, s, 1, Item{Kind: KindToolResult, CallID: "sh", ToolName: "shell", OutputText: "Denied by user.", IsError: true, HumanText: "Denied: not prod"})
	mustAppendItem(t, s, 1, Item{Kind: KindToolCall, CallID: "plain", ToolName: "shell", Arguments: `{}`})
	mustAppendItem(t, s, 1, Item{Kind: KindToolResult, CallID: "plain", ToolName: "shell", OutputText: "ordinary output"})

	top := s.TopLevelTranscript()
	if len(top) != 3 {
		t.Fatalf("expected user message plus two human-control entries, got %+v", top)
	}
	if top[1].Role != RoleUser || top[1].Via != "decision_prompt" || top[1].Text != "Decision: delete old branches" {
		t.Fatalf("decision entry wrong: %+v", top[1])
	}
	if top[2].Role != RoleUser || top[2].Via != "approval_prompt" || top[2].Text != "Denied: not prod" {
		t.Fatalf("approval feedback entry wrong: %+v", top[2])
	}
	res, err := s.QueryHistory(HistoryQuery{View: ViewUserOnly})
	if err != nil || res.Returned != 3 || res.Entries[1].Via != "decision_prompt" {
		t.Fatalf("user_only view should include human-control input: %+v err=%v", res, err)
	}
}

// The user reads the finished summary like a message, so it belongs to the
// conversation, but only if the board took it.
func TestTopLevelTranscriptIncludesFinishedSummaries(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-summary")
	if err != nil {
		t.Fatal(err)
	}
	update := func(turn int, args string, isError bool) Record {
		mustAppendItem(t, s, turn, Item{Kind: KindToolCall, CallID: "call_0", ToolName: "update_board", Arguments: args})
		return mustAppendItem(t, s, turn, Item{Kind: KindToolResult, CallID: "call_0", ToolName: "update_board", OutputText: "Board updated.", IsError: isError})
	}
	mustAppendItem(t, s, 1, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "clean up"}}})
	update(1, `{"active_step_id":"look"}`, false)
	update(1, `{"active_step_id":"finished","finished_summary":"Refused."}`, true)
	update(1, `{"active_step_id":"finished","finished_summary":"  "}`, false)
	first := update(1, `{"active_step_id":"finished","finished_summary":"Left for you: delete uploads/."}`, false)
	mustAppendItem(t, s, 2, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "yes, do that"}}})
	second := update(2, `{"finished_summary":"Deleted."}`, false)
	mustAppendItem(t, s, 3, Item{Kind: KindToolCall, CallID: "call_0", ToolName: "update_board", Arguments: `{"finished_summary":"Not applied yet."}`})

	want := []TopLevelEntry{
		{Seq: 1, TurnID: 1, StepID: "s1", Role: RoleUser, Text: "clean up"},
		{Seq: first.Seq, TurnID: 1, StepID: "s1", Role: RoleAssistant, Via: ViaFinishedSummary, Text: "Left for you: delete uploads/."},
		{Seq: first.Seq + 1, TurnID: 2, StepID: "s1", Role: RoleUser, Text: "yes, do that"},
		{Seq: second.Seq, TurnID: 2, StepID: "s1", Role: RoleAssistant, Via: ViaFinishedSummary, Text: "Deleted."},
	}
	if got := s.TopLevelTranscript(); !reflect.DeepEqual(got, want) {
		t.Fatalf("transcript = %+v\nwant %+v", got, want)
	}
	for view, wantCount := range map[HistoryView]int{ViewTopLevel: 4, ViewUserOnly: 2} {
		if res, err := s.QueryHistory(HistoryQuery{View: view}); err != nil || res.Returned != wantCount {
			t.Errorf("%s returned %d entries (%v), want %d", view, res.Returned, err, wantCount)
		}
	}
}

func TestBoardSnapshotRetentionKeepsLatestPerTurnInMemory(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-snap")
	if err != nil {
		t.Fatal(err)
	}
	var seqs []int64
	for i, turn := range []int{1, 1, 1, 2, 2} {
		rec, err := s.AppendBoardSnapshot(turn, "s", json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)))
		if err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, rec.Seq)
	}
	nonEmpty := 0
	for _, r := range s.Records() {
		if r.Kind == RecordBoardSnapshot && len(r.BoardSnap) > 0 {
			nonEmpty++
		}
	}
	if nonEmpty != 2 {
		t.Fatalf("expected only the latest snapshot per turn to keep bytes in memory, got %d", nonEmpty)
	}
	latest := s.LatestBoardSnapshots()
	if len(latest) != 2 || latest[0].Seq != seqs[2] || latest[1].Seq != seqs[4] || string(latest[0].BoardSnap) != `{"n":2}` || string(latest[1].BoardSnap) != `{"n":4}` {
		t.Fatalf("LatestBoardSnapshots wrong: %+v", latest)
	}
	raw, err := os.ReadFile(filepath.Join(s.Dir(), EventsFileName))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(raw), `"kind":"board_snapshot"`); got != 5 {
		t.Fatalf("all snapshots must remain on disk, found %d", got)
	}
	reloaded, _, err := Open(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(latest, reloaded.LatestBoardSnapshots()) {
		t.Fatal("reloaded store retained different snapshots")
	}
}

func TestAppendRefusesLogChangedOutsideStore(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-foreign")
	if err != nil {
		t.Fatal(err)
	}
	mustAppendItem(t, s, 1, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "a"}}})
	path := filepath.Join(s.Dir(), EventsFileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(append([]byte(nil), before...), []byte(`{"partial`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendItem(1, "s1", Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "b"}}}); err == nil || !strings.Contains(err.Error(), "changed outside") {
		t.Fatalf("expected append onto a foreign-modified log to be refused, got %v", err)
	}
	if s.LastSeq() != 1 {
		t.Fatalf("refused append must not advance seq, LastSeq=%d", s.LastSeq())
	}
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := mustAppendItem(t, s, 1, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "c"}}})
	if rec.Seq != 2 {
		t.Fatalf("append after restoring the log got seq %d, want 2", rec.Seq)
	}
	if _, _, err := Open(s.Dir()); err != nil {
		t.Fatalf("log should reload cleanly: %v", err)
	}
}

func TestAssistantTextAfter(t *testing.T) {
	s, err := Create(t.TempDir(), "sess-after")
	if err != nil {
		t.Fatal(err)
	}
	mustAppendItem(t, s, 1, Item{Kind: KindMessage, Role: RoleAssistant, Parts: []ContentPart{{Kind: PartText, Text: "before"}}})
	mark := s.LastSeq()
	mustAppendItem(t, s, 1, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "user"}}})
	mustAppendItem(t, s, 1, Item{Kind: KindMessage, Role: RoleAssistant, Parts: []ContentPart{{Kind: PartText, Text: " first "}}})
	mustAppendItem(t, s, 2, Item{Kind: KindMessage, Role: RoleAssistant, Parts: []ContentPart{{Kind: PartText, Text: "other turn"}}})
	mustAppendItem(t, s, 1, Item{Kind: KindMessage, Role: RoleAssistant, Parts: []ContentPart{{Kind: PartText, Text: "second"}}})
	if got := s.AssistantTextAfter(1, mark); !reflect.DeepEqual(got, []string{"first", "second"}) {
		t.Fatalf("AssistantTextAfter = %q", got)
	}
}

func TestHistoryShowsCodeWithoutHTMLEscapes(t *testing.T) {
	store, err := Create(t.TempDir(), "sess-code")
	if err != nil {
		t.Fatal(err)
	}
	const code = "if a < b && c > d { ch <- x }"
	rec := mustAppendItem(t, store, 1, Item{Kind: KindMessage, Role: RoleAssistant, Parts: []ContentPart{{Kind: PartText, Text: code}}})
	for _, q := range []HistoryQuery{{View: ViewTopLevel}, {View: ViewItem, Seq: rec.Seq}} {
		res, err := store.QueryHistory(q)
		if err != nil {
			t.Fatal(err)
		}
		if out := RenderHistoryResult(res); !strings.Contains(out, code) {
			t.Errorf("view %s does not show the code as written:\n%s", q.View, out)
		}
	}
}
