package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestStoreAppendReloadAndCrashRecovery(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := Create(harnessDir, "sess-test-1")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	r1, err := store.AppendItem(1, "step-1", Item{
		Kind:  KindMessage,
		Role:  RoleUser,
		Parts: []ContentPart{{Kind: PartText, Text: "Build ace"}},
	})
	if err != nil || r1.Seq != 1 {
		t.Fatalf("AppendItem r1: rec=%+v err=%v", r1, err)
	}

	r2, err := store.AppendItem(1, "step-1", Item{
		Kind:             KindReasoning,
		ReasoningID:      "rs_1",
		EncryptedContent: "enc_blob_123",
		RawItem:          json.RawMessage(`{"type":"reasoning","id":"rs_1","encrypted_content":"enc_blob_123"}`),
	})
	if err != nil || r2.Seq != 2 {
		t.Fatalf("AppendItem r2: rec=%+v err=%v", r2, err)
	}

	// Simulate an interrupted crash leaving a partial trailing JSON line without newline.
	f, err := os.OpenFile(store.eventsPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"seq":3,"turn_id":1,"kind":"item","item":{"kind":"messa`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	reloaded, warnings, err := Open(store.Dir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if warnings != 1 {
		t.Fatalf("expected 1 crash-tail warning, got %d", warnings)
	}
	if reloaded.LastSeq() != 2 {
		t.Fatalf("expected LastSeq 2, got %d", reloaded.LastSeq())
	}
	got, ok := reloaded.GetBySeq(2)
	if !ok || got.Item == nil || got.Item.EncryptedContent != "enc_blob_123" {
		t.Fatalf("unexpected reloaded reasoning record: %+v", got)
	}

	// Verify appending after crash recovery starts cleanly on a new line and reloads cleanly.
	r3, err := reloaded.AppendItem(2, "step-2", Item{
		Kind:  KindMessage,
		Role:  RoleUser,
		Parts: []ContentPart{{Kind: PartText, Text: "Recovered turn"}},
	})
	if err != nil || r3.Seq != 3 {
		t.Fatalf("append after crash recovery failed: rec=%+v err=%v", r3, err)
	}
	reloaded2, w2, err := Open(store.Dir())
	if err != nil || w2 != 0 || reloaded2.LastSeq() != 3 {
		t.Fatalf("expected clean reload after post-recovery append, warnings=%d lastSeq=%d err=%v", w2, reloaded2.LastSeq(), err)
	}
}

func TestActiveContextCompactionAndTopLevelTranscript(t *testing.T) {
	store, err := Create(t.TempDir(), "sess-comp")
	if err != nil {
		t.Fatal(err)
	}

	_, _ = store.AppendItem(1, "s1", Item{
		Kind:  KindMessage,
		Role:  RoleUser,
		Parts: []ContentPart{{Kind: PartText, Text: "Initial request"}},
	})
	_, _ = store.AppendItem(1, "s1", Item{
		Kind:  KindMessage,
		Role:  RoleAssistant,
		Phase: "commentary",
		Parts: []ContentPart{{Kind: PartText, Text: "Inspecting workspace now."}},
	})
	_, _ = store.AppendItem(1, "s1", Item{
		Kind:      KindToolCall,
		CallID:    "call_1",
		ToolName:  "shell",
		Arguments: `{"command":"go test ./..."}`,
	})
	spillPath, err := store.WriteSpill("call_1", []byte("line one\nERROR: boom\nline three\n"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.AppendItem(1, "s1", Item{
		Kind:       KindToolResult,
		CallID:     "call_1",
		ToolName:   "shell",
		OutputText: "truncated output",
		Truncated:  true,
		SpillPath:  spillPath,
		TotalBytes: 31,
		TotalLines: 3,
	})
	_, _ = store.AppendAudit(1, "s1", AuditRecord{
		Kind:    AuditReviewer,
		CallID:  "call_1",
		Summary: "allow: read-only test run",
	})
	_, _ = store.AppendItem(1, "s1", Item{
		Kind:  KindMessage,
		Role:  RoleAssistant,
		Phase: "final_answer",
		Parts: []ContentPart{{Kind: PartText, Text: "Tests ran."}},
	})

	// Commit compaction up to seq 6 (all items so far).
	_, err = store.AppendCompaction(1, "s1", CompactionCheckpoint{
		UpToSeq:      6,
		Tier:         "agent_plan",
		BeforeTokens: 405000,
		AfterTokens:  12000,
		MaterializedItems: []Item{
			{
				Kind:  KindMessage,
				Role:  RoleUser,
				Parts: []ContentPart{{Kind: PartText, Text: "[Compacted summary of turns 1]"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// New turn after compaction.
	_, _ = store.AppendItem(2, "s2", Item{
		Kind:  KindMessage,
		Role:  RoleUser,
		Parts: []ContentPart{{Kind: PartText, Text: "Next task"}},
	})

	active := store.ActiveContext("You are ace.")
	if len(active) != 3 {
		t.Fatalf("expected 3 active items (system + checkpoint + new user), got %d", len(active))
	}
	if active[0].Role != RoleSystem || active[1].TextContent() != "[Compacted summary of turns 1]" || active[2].TextContent() != "Next task" {
		t.Fatalf("unexpected active context projection: %+v", active)
	}

	// Top-level transcript must still be lossless from turn 1 onward (including commentary).
	top := store.TopLevelTranscript()
	if len(top) != 4 {
		t.Fatalf("expected 4 top-level entries, got %d: %+v", len(top), top)
	}
	if top[0].Text != "Initial request" || top[1].Text != "Inspecting workspace now." || top[2].Text != "Tests ran." || top[3].Text != "Next task" {
		t.Fatalf("unexpected top-level entries: %+v", top)
	}

	// QueryHistory: user_only with regex
	res, err := store.QueryHistory(HistoryQuery{View: ViewUserOnly, Regex: "Initial"})
	if err != nil || res.Returned != 1 || res.Entries[0].Text != "Initial request" {
		t.Fatalf("unexpected user_only query result: %+v err=%v", res, err)
	}

	// QueryHistory: tool_index includes reviewer verdict and spill flag
	tRes, err := store.QueryHistory(HistoryQuery{View: ViewToolIndex})
	if err != nil || tRes.Returned != 1 || !tRes.Entries[0].HasSpill || tRes.Entries[0].Verdict != "allow: read-only test run" {
		t.Fatalf("unexpected tool_index result: %+v err=%v", tRes, err)
	}

	// QueryHistory: spill slicing & regex
	sRes, err := store.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "call_1", StartLine: 2, MaxLines: 2})
	if err != nil || !strings.Contains(sRes.SpillText, "2: ERROR: boom") || sRes.TotalLines != 3 {
		t.Fatalf("unexpected spill slice: %+v err=%v", sRes, err)
	}
	sRe, err := store.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "call_1", Regex: "ERROR"})
	if err != nil || sRe.Returned != 1 || sRe.Entries[0].LineNumber != 2 {
		t.Fatalf("unexpected spill regex: %+v err=%v", sRe, err)
	}
}

func TestQueryHistoryEncryptedReasoning(t *testing.T) {
	store, err := Create(t.TempDir(), "sess-reason")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := store.AppendItem(1, "s1", Item{
		Kind:             KindReasoning,
		ReasoningID:      "rs_enc",
		EncryptedContent: "opaque_ciphertext",
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := store.QueryHistory(HistoryQuery{View: ViewItem, Seq: rec.Seq})
	if err != nil || res.Returned != 1 || res.Entries[0].Text != "[encrypted/unavailable]" {
		t.Fatalf("expected [encrypted/unavailable], got %+v err=%v", res, err)
	}
}

func TestQuerySpillCRLFRegexAndManifestAttachmentBytes(t *testing.T) {
	store, err := Create(t.TempDir(), "sess-crlf")
	if err != nil {
		t.Fatal(err)
	}
	// Windows CRLF spill must match end-of-line $ anchors cleanly and avoid callID collisions.
	p1, err := store.WriteSpill("call:1", []byte("alpha\r\nERROR: boom\r\ngamma\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	p2, err := store.WriteSpill("call/1", []byte("different\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p1 == p2 {
		t.Fatalf("distinct call IDs collided on spill filename: %q", p1)
	}

	reRes, err := store.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "call:1", Regex: `boom$`})
	if err != nil || reRes.Returned != 1 || reRes.Entries[0].LineNumber != 2 || reRes.TotalLines != 3 {
		t.Fatalf("expected CRLF regex match on line 2, got %+v err=%v", reRes, err)
	}

	// Attachment-only messages must report non-zero factual bytes in BuildActiveManifest.
	_, err = store.AppendItem(1, "s1", Item{
		Kind: KindMessage,
		Role: RoleUser,
		Parts: []ContentPart{
			{Kind: PartImage, MIMEType: "image/png", DataBase64: strings.Repeat("A", 4096)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest := store.BuildActiveManifest()
	if len(manifest) != 1 || manifest[0].Bytes != 4096 {
		t.Fatalf("expected manifest bytes=4096 for image-only message, got %+v", manifest)
	}

	// Single oversized line in regex spill query and item query must respect maxBytes.
	hugeLine := "MATCH_ME:" + strings.Repeat("x", 120_000) + "\n"
	if _, err := store.WriteSpill("call-huge", []byte(hugeLine)); err != nil {
		t.Fatal(err)
	}
	hugeRes, err := store.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "call-huge", Regex: "MATCH_ME", MaxBytes: 4000})
	if err != nil || len(hugeRes.Entries) != 1 || len(hugeRes.Entries[0].Text) > 4000 || !hugeRes.Entries[0].Capped {
		t.Fatalf("expected one oversized regex spill line capped to max_bytes, got %+v err=%v", hugeRes, err)
	}
	if got := len(RenderHistoryResult(hugeRes)); got > 4000 {
		t.Fatalf("rendered regex spill result is %d bytes, exceeding max_bytes=4000", got)
	}
}

func TestOpenTruncatesValidJSONMissingTrailingNewline(t *testing.T) {
	harnessDir := t.TempDir()
	store, err := Create(harnessDir, "sess-no-nl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendItem(1, "s1", Item{
		Kind:  KindMessage,
		Role:  RoleUser,
		Parts: []ContentPart{{Kind: PartText, Text: "Committed line"}},
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate crash right after '}' before final '\n' was written.
	f, err := os.OpenFile(store.eventsPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"seq":2,"turn_id":1,"kind":"item","item":{"kind":"message","role":"user"}}`)
	_ = f.Close()

	reloaded, warnings, err := Open(store.Dir())
	if err != nil || warnings != 1 || reloaded.LastSeq() != 1 {
		t.Fatalf("expected unterminated JSON tail rolled back cleanly, warnings=%d lastSeq=%d err=%v", warnings, reloaded.LastSeq(), err)
	}
	if _, err := reloaded.AppendItem(1, "s1", Item{
		Kind:  KindMessage,
		Role:  RoleAssistant,
		Parts: []ContentPart{{Kind: PartText, Text: "Clean next append"}},
	}); err != nil {
		t.Fatal(err)
	}
	reloaded2, w2, err := Open(store.Dir())
	if err != nil || w2 != 0 || reloaded2.LastSeq() != 2 {
		t.Fatalf("expected clean reload after append, w2=%d lastSeq=%d err=%v", w2, reloaded2.LastSeq(), err)
	}
}

func TestSessionSecurityInvariantsDeepCloneAndHistoryBounds(t *testing.T) {
	harnessDir := t.TempDir()

	// 1. Create must reject ".", "..", separators, colons, trailing dots, and Windows reserved device names.
	for _, badID := range []string{".", "..", "a/b", `a\b`, "sess:ads", "sess.", "CON", "nul", "COM1", "-bad"} {
		if _, err := Create(harnessDir, badID); err == nil {
			t.Fatalf("expected Create to reject invalid sessionID %q", badID)
		}
	}

	store, err := Create(harnessDir, "sess-hardened")
	if err != nil {
		t.Fatal(err)
	}

	// 2. WriteSpill must handle reserved names, case-colliding IDs, and duplicate IDs across turns without clobbering.
	pCon, err := store.WriteSpill("CON", []byte("reserved-con-ok\n"))
	if err != nil {
		t.Fatalf("WriteSpill(CON) failed: %v", err)
	}
	pLower, err := store.WriteSpill("call_a", []byte("lower-turn\n"))
	if err != nil {
		t.Fatal(err)
	}
	pUpper, err := store.WriteSpill("call_A", []byte("upper-turn\n"))
	if err != nil {
		t.Fatal(err)
	}
	if pLower == pUpper || strings.EqualFold(pLower, pUpper) {
		t.Fatalf("case-distinct callIDs collided on case-insensitive FS: %q vs %q", pLower, pUpper)
	}
	pDup1, err := store.WriteSpill("call_0", []byte("first-turn-output\n"))
	if err != nil {
		t.Fatal(err)
	}
	rDup1, err := store.AppendItem(1, "s1", Item{
		Kind:       KindToolResult,
		CallID:     "call_0",
		ToolName:   "shell",
		OutputText: "first",
		SpillPath:  pDup1,
	})
	if err != nil {
		t.Fatal(err)
	}
	pDup2, err := store.WriteSpill("call_0", []byte("second-turn-output\n"))
	if err != nil {
		t.Fatal(err)
	}
	if pDup1 == pDup2 {
		t.Fatalf("duplicate call_id clobbered earlier permanent spill path: %q", pDup1)
	}
	if !strings.HasPrefix(filepath.Base(pCon), "spill-") {
		t.Fatalf("expected safe spill- prefix, got %q", filepath.Base(pCon))
	}
	// Earlier turn's spill must remain intact and queryable by Seq!
	spOld, err := store.QueryHistory(HistoryQuery{View: ViewSpill, Seq: rDup1.Seq})
	if err != nil || !strings.Contains(spOld.SpillText, "first-turn-output") {
		t.Fatalf("earlier turn spill was clobbered or lost: %+v err=%v", spOld, err)
	}

	// 3. Tampered SpillPath pointing outside session outputs/ (e.g. ~/.ace_harness/config.json) must be blocked.
	secretCfg := filepath.Join(harnessDir, "config.json")
	if err := os.WriteFile(secretCfg, []byte(`{"api_key":"sk-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rTamper, err := store.AppendItem(1, "s1", Item{
		Kind:       KindToolResult,
		CallID:     "c-tamper",
		ToolName:   "shell",
		OutputText: "fake",
		SpillPath:  secretCfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueryHistory(HistoryQuery{View: ViewSpill, Seq: rTamper.Seq}); err == nil {
		t.Fatal("expected QueryHistory(ViewSpill) to block SpillPath outside session outputs directory")
	}
	if _, err := store.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "c-tamper"}); err == nil {
		t.Fatal("expected QueryHistory(ViewSpill) by CallID to reject out-of-outputs SpillPath")
	}

	// 4. Deep-clone isolation: mutating returned items/records/checkpoints must never mutate Store internals.
	origParts := []ContentPart{{Kind: PartText, Text: "immutable-user-msg"}}
	rMsg, err := store.AppendItem(1, "s1", Item{
		Kind:  KindMessage,
		Role:  RoleUser,
		Parts: origParts,
	})
	if err != nil {
		t.Fatal(err)
	}
	origParts[0].Text = "MUTATED_BY_CALLER"
	rMsg.Item.Parts[0].Text = "MUTATED_ON_RETURN"
	gotMsg, _ := store.GetBySeq(rMsg.Seq)
	gotMsg.Item.Parts[0].Text = "MUTATED_ON_GET"
	active := store.ActiveContext("sys")
	for i := range active {
		if len(active[i].Parts) > 0 {
			active[i].Parts[0].Text = "MUTATED_ACTIVE"
		}
	}
	verifyMsg, _ := store.GetBySeq(rMsg.Seq)
	if verifyMsg.Item.TextContent() != "immutable-user-msg" {
		t.Fatalf("Store internal state mutated via aliased slice/pointer: got %q", verifyMsg.Item.TextContent())
	}

	// 5. Role & Compaction UpToSeq validation.
	if _, err := store.AppendItem(1, "s1", Item{Kind: KindMessage, Role: Role("spoofed")}); err == nil {
		t.Fatal("expected invalid message role to be rejected")
	}
	if _, err := store.AppendCompaction(1, "s1", CompactionCheckpoint{UpToSeq: 999, Tier: "agent_plan"}); err == nil {
		t.Fatal("expected future CompactionCheckpoint.UpToSeq > LastSeq to be rejected")
	}

	// 6. QueryHistory max_bytes under 6x JSON-escaped payload + $-anchored regex + oversized single-line EOF HasMore=false.
	escapedHeavy := strings.Repeat("<script>\"ansi\x1b[31m\"</script>\n", 2500) // ~70KB raw, >200KB JSON-escaped
	rEsc, err := store.AppendItem(2, "s2", Item{
		Kind:  KindMessage,
		Role:  RoleAssistant,
		Parts: []ContentPart{{Kind: PartText, Text: escapedHeavy}},
	})
	if err != nil {
		t.Fatal(err)
	}
	qEsc, err := store.QueryHistory(HistoryQuery{View: ViewItem, Seq: rEsc.Seq, MaxBytes: 4000})
	if err != nil {
		t.Fatal(err)
	}
	encRes, _ := json.MarshalIndent(qEsc, "", "  ")
	if len(encRes) > 4000 {
		t.Fatalf("JSON-escaped HistoryResult (%d bytes) exceeded MaxBytes=4000", len(encRes))
	}
	if len(qEsc.Entries) != 1 || len(qEsc.Entries[0].Text) < 500 || !strings.HasPrefix(qEsc.Entries[0].Text, "<script>") {
		t.Fatalf("expected one capped entry retaining a substantial non-empty prefix, got %+v", qEsc)
	}

	// $-anchored regex on ViewItem must not fail due to trailing space concatenation.
	qAnchor, err := store.QueryHistory(HistoryQuery{View: ViewItem, Seq: rMsg.Seq, Regex: `immutable-user-msg$`})
	if err != nil || qAnchor.Returned != 1 {
		t.Fatalf("expected $-anchored regex to match ViewItem, got %+v err=%v", qAnchor, err)
	}

	// A single line longer than max_bytes in ViewSpill non-regex mode is returned in
	// chunks: each page reports where the line continues, and paging with
	// start_line/start_byte reassembles the exact line.
	longLine := strings.Repeat("あ", 5000)
	if _, err := store.WriteSpill("c-1line", []byte(longLine+"\n")); err != nil {
		t.Fatal(err)
	}
	oneLine, err := store.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "c-1line", StartLine: 1, MaxBytes: 1000})
	if err != nil || !oneLine.HasMore || oneLine.EndLine != 1 || oneLine.TotalLines != 1 || oneLine.NextStartLine != 1 || oneLine.NextStartByte <= 0 {
		t.Fatalf("expected first chunk of oversized line with continuation, got %+v err=%v", oneLine, err)
	}
	var rebuilt strings.Builder
	page := oneLine
	for pages := 0; ; pages++ {
		if pages > 100 {
			t.Fatal("paging through a long spill line did not terminate")
		}
		if got := len(RenderHistoryResult(page)); got > 1000 {
			t.Fatalf("rendered spill page is %d bytes, exceeding max_bytes=1000", got)
		}
		text := strings.TrimSuffix(page.SpillText, "\n")
		if i := strings.Index(text, ": "); i >= 0 {
			text = text[i+2:]
		}
		if j := strings.LastIndex(text, " [line continues at byte "); j >= 0 {
			text = text[:j]
		}
		rebuilt.WriteString(text)
		if !page.HasMore {
			break
		}
		page, err = store.QueryHistory(HistoryQuery{View: ViewSpill, CallID: "c-1line", StartLine: page.NextStartLine, StartByte: page.NextStartByte, MaxBytes: 1000})
		if err != nil {
			t.Fatal(err)
		}
	}
	if rebuilt.String() != longLine {
		t.Fatalf("paged chunks did not reassemble the line: got %d bytes, want %d", rebuilt.Len(), len(longLine))
	}

	// 7. Concurrent readers & writers under -race.
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				_, _ = store.AppendItem(3, "s3", Item{
					Kind:  KindMessage,
					Role:  RoleUser,
					Parts: []ContentPart{{Kind: PartText, Text: "concurrent item"}},
				})
				_ = store.ActiveContext("sys")
				_ = store.Records()
				_, _ = store.QueryHistory(HistoryQuery{View: ViewTopLevel, Limit: 5})
			}
		}(w)
	}
	wg.Wait()

	// Concurrent appends must still produce unique, contiguous seqs in file order,
	// and the log must reload to the same state.
	recs := store.Records()
	for i, r := range recs {
		if r.Seq != int64(i+1) {
			t.Fatalf("record %d has seq %d; seqs must be contiguous from 1", i, r.Seq)
		}
	}
	reloaded, warnings, err := Open(store.Dir())
	if err != nil || warnings != 0 || reloaded.LastSeq() != store.LastSeq() {
		t.Fatalf("reload after concurrent appends: lastSeq=%d want %d warnings=%d err=%v", reloaded.LastSeq(), store.LastSeq(), warnings, err)
	}
}

func TestFitHistoryResultMixedEscapingAndNonUTF8SpillBounds(t *testing.T) {
	// Mixed 6x-escaped control-byte prefix + 1x ASCII tail must still fit maxBytes exactly.
	mixed := strings.Repeat("\x01", 600) + strings.Repeat("a", 2000)
	res := fitHistoryResult(HistoryResult{
		View:       ViewItem,
		TotalCount: 1,
		Returned:   1,
		Entries:    []HistoryEntry{{Seq: 1, Kind: KindToolResult, Text: mixed, Arguments: strings.Repeat("\x02", 400)}},
	}, 1200)
	if got := len(RenderHistoryResult(res)); got > 1200 {
		t.Fatalf("fitHistoryResult exceeded maxBytes=1200 on mixed-ratio entry: got %d", got)
	}
	if !res.Entries[0].Capped {
		t.Fatal("expected Capped=true after shrinking")
	}

	// Non-UTF-8 continuation-byte run must not skip unbounded spans in truncateUTF8Bytes or spill paging.
	nonUTF8 := strings.Repeat("\x80", 500)
	if got := truncateUTF8Bytes(nonUTF8, 100); len(got) < 97 || len(got) > 100 {
		t.Fatalf("truncateUTF8Bytes skipped unbounded non-UTF-8 bytes: len=%d", len(got))
	}
}
