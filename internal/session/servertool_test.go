package session

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	searchRaw   = `{"id":"st_s","type":"openrouter:web_search","status":"completed","action":{"type":"search","query":"go 1.26 release notes","sources":[{"type":"url","url":"https://go.dev/doc/go1.26"},{"type":"url","url":" "}]}}`
	fetchRaw    = `{"id":"st_f","type":"openrouter:web_fetch","status":"completed","url":"https://example.com","title":"Example Domain","content":"Example Domain\n\nThis domain is for examples.","httpStatus":200,"retrieved_at":"2026-12-19T10:00:00Z"}`
	datetimeRaw = `{"id":"st_d","type":"openrouter:datetime","status":"completed","datetime":"2026-12-19T10:00:00.000Z","timezone":"UTC"}`
)

func serverItem(callID, raw string) Item {
	var meta struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(raw), &meta)
	return Item{Kind: KindServerTool, CallID: callID, ToolName: meta.Type, RawItem: json.RawMessage(raw)}
}

func TestParseServerToolCallReadsEachTool(t *testing.T) {
	search := ParseServerToolCall(serverItem("st_s", searchRaw))
	if search.Type != ServerToolWebSearch || search.Query != "go 1.26 release notes" || len(search.Sources) != 1 || search.Sources[0] != "https://go.dev/doc/go1.26" {
		t.Fatalf("unexpected search call: %+v", search)
	}
	if search.Failed() || search.Summary() != "search: go 1.26 release notes" || search.Arguments() != `{"query":"go 1.26 release notes"}` {
		t.Fatalf("unexpected search rendering: failed=%v summary=%q args=%s", search.Failed(), search.Summary(), search.Arguments())
	}
	if txt := search.Text(0); !strings.HasPrefix(txt, "web_search: go 1.26 release notes\nstatus: completed\nsources:\n- https://go.dev/doc/go1.26") {
		t.Fatalf("unexpected search text:\n%s", txt)
	}

	fetch := ParseServerToolCall(serverItem("st_f", fetchRaw))
	if fetch.URL != "https://example.com" || fetch.Title != "Example Domain" || fetch.HTTPStatus != 200 || !strings.Contains(fetch.Content, "for examples") {
		t.Fatalf("unexpected fetch call: %+v", fetch)
	}
	if fetch.Summary() != "fetch: https://example.com" || fetch.Arguments() != `{"url":"https://example.com"}` {
		t.Fatalf("unexpected fetch rendering: %q %s", fetch.Summary(), fetch.Arguments())
	}
	if txt := fetch.Text(0); !strings.Contains(txt, "status: completed (HTTP 200)") || !strings.Contains(txt, "title: Example Domain") || !strings.HasSuffix(txt, "This domain is for examples.") {
		t.Fatalf("unexpected fetch text:\n%s", txt)
	}

	dt := ParseServerToolCall(serverItem("st_d", datetimeRaw))
	if dt.Summary() != "current date and time" || dt.Arguments() != "{}" || !strings.Contains(dt.Text(0), "datetime: 2026-12-19T10:00:00.000Z (UTC)") {
		t.Fatalf("unexpected datetime rendering: %+v / %q", dt, dt.Text(0))
	}
}

func TestParseServerToolCallErrorsAndMalformedItems(t *testing.T) {
	cases := []struct {
		name, raw, wantErr string
		failed             bool
	}{
		{"string error", `{"type":"openrouter:web_fetch","status":"failed","url":"https://x.test","error":"fetch timed out"}`, "fetch timed out", true},
		{"object error", `{"type":"openrouter:web_search","error":{"code":"rate_limited","message":"too many searches"}}`, "too many searches", true},
		{"null error", `{"type":"openrouter:web_search","status":"in_progress","error":null}`, "", false},
		{"other status", `{"type":"openrouter:web_search","status":"incomplete"}`, "", true},
	}
	for _, tc := range cases {
		c := ParseServerToolRaw(json.RawMessage(tc.raw), "")
		if c.Error != tc.wantErr || c.Failed() != tc.failed {
			t.Errorf("%s: error=%q failed=%v, want %q %v", tc.name, c.Error, c.Failed(), tc.wantErr, tc.failed)
		}
	}

	// A malformed item keeps the fields that decoded, and falls back to the
	// recorded type.
	odd := ParseServerToolCall(Item{Kind: KindServerTool, ToolName: ServerToolWebFetch, RawItem: json.RawMessage(`{"url":"https://x.test","httpStatus":"oops"}`)})
	if odd.Type != ServerToolWebFetch || odd.URL != "https://x.test" || odd.Summary() != "fetch: https://x.test" {
		t.Fatalf("unexpected best-effort parse: %+v", odd)
	}
	if got := ParseServerToolCall(Item{Kind: KindServerTool, RawItem: json.RawMessage(`not json`)}); got.ShortName() != "server_tool" || got.Summary() != "server_tool" {
		t.Fatalf("unexpected parse of garbage: %+v", got)
	}
	// Summaries are one line even when a query isn't.
	if got := ParseServerToolRaw(json.RawMessage(`{"type":"openrouter:web_search","action":{"query":"a\nb\tc"}}`), "").Summary(); got != "search: a b c" {
		t.Fatalf("summary kept whitespace: %q", got)
	}
}

func TestServerToolTextCapsContentOnARuneBoundary(t *testing.T) {
	content := strings.Repeat("é", 100) // 200 bytes
	c := ServerToolCall{Type: ServerToolWebFetch, URL: "https://x.test", Content: content}
	txt := c.Text(51)
	if !strings.Contains(txt, "[... 150 more bytes not shown]") {
		t.Fatalf("expected the cap note, got %q", txt)
	}
	if !utf8.ValidString(txt) || strings.Count(txt, "é") != 25 {
		t.Fatalf("content was not cut on a rune boundary: %q", txt)
	}
	if full := c.Text(0); !strings.HasSuffix(full, content) {
		t.Fatal("Text(0) must not cap the content")
	}
}

func TestStoreValidatesAndReplaysServerToolItems(t *testing.T) {
	dir := t.TempDir()
	store, err := Create(dir, "sess-server-tools")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendItem(1, "s1", Item{Kind: KindServerTool, CallID: "st_bad", ToolName: ServerToolWebSearch, RawItem: json.RawMessage(`{"type":`)}); err == nil {
		t.Fatal("expected a server tool item without a valid raw item to be rejected")
	}
	if _, err := store.AppendItem(1, "s1", Item{Kind: KindServerTool, CallID: "st_none", ToolName: ServerToolWebSearch}); err == nil {
		t.Fatal("expected a server tool item without a raw item to be rejected")
	}
	user := Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "look it up"}}}
	for _, it := range []Item{user, serverItem("st_s", searchRaw), serverItem("st_f", fetchRaw), serverItem("st_d", datetimeRaw)} {
		if _, err := store.AppendItem(1, "s1", it); err != nil {
			t.Fatal(err)
		}
	}

	reopened, warnings, err := Open(store.Dir())
	if err != nil || warnings != 0 {
		t.Fatalf("reopen: warnings=%d err=%v", warnings, err)
	}
	active := reopened.ActiveContext("sys")
	if len(active) != 5 || active[2].Kind != KindServerTool || string(active[2].RawItem) != searchRaw || active[3].CallID != "st_f" {
		t.Fatalf("server tool items did not survive the round trip: %+v", active)
	}

	manifest := reopened.BuildActiveManifest()
	if len(manifest) != 4 || !strings.HasPrefix(manifest[1].Preview, "openrouter:web_search search: go 1.26") || manifest[2].Bytes == 0 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
}

func TestSessionHistoryListsServerToolCalls(t *testing.T) {
	store, err := Create(t.TempDir(), "sess-server-history")
	if err != nil {
		t.Fatal(err)
	}
	failed := `{"id":"st_x","type":"openrouter:web_fetch","status":"failed","url":"https://down.test","error":"HTTP 503"}`
	for _, it := range []Item{
		{Kind: KindToolCall, CallID: "c1", ToolName: "shell", Arguments: `{"command":"ls"}`},
		{Kind: KindToolResult, CallID: "c1", ToolName: "shell", OutputText: "a.txt"},
		serverItem("st_s", searchRaw),
		serverItem("st_f", fetchRaw),
		serverItem("st_x", failed),
	} {
		if _, err := store.AppendItem(1, "s1", it); err != nil {
			t.Fatal(err)
		}
	}

	idx, err := store.QueryHistory(HistoryQuery{View: ViewToolIndex})
	if err != nil {
		t.Fatal(err)
	}
	if idx.TotalCount != 4 {
		t.Fatalf("expected the shell call and 3 server tool calls, got %+v", idx.Entries)
	}
	search := idx.Entries[1]
	if search.Kind != KindServerTool || search.ToolName != ServerToolWebSearch || search.Arguments != `{"query":"go 1.26 release notes"}` || search.IsError || search.ResultSeq != 0 {
		t.Fatalf("unexpected server tool index entry: %+v", search)
	}
	if !idx.Entries[3].IsError {
		t.Fatalf("expected the failed fetch flagged as an error: %+v", idx.Entries[3])
	}

	byName, err := store.QueryHistory(HistoryQuery{View: ViewToolIndex, ToolName: ServerToolWebFetch})
	if err != nil || byName.TotalCount != 2 {
		t.Fatalf("tool_name filter: %+v, %v", byName.Entries, err)
	}
	byRegex, err := store.QueryHistory(HistoryQuery{View: ViewToolIndex, Regex: `go\.dev|release notes`})
	if err != nil || byRegex.TotalCount != 1 || byRegex.Entries[0].CallID != "st_s" {
		t.Fatalf("regex over server tool arguments: %+v, %v", byRegex.Entries, err)
	}

	item, err := store.QueryHistory(HistoryQuery{View: ViewItem, CallID: "st_f"})
	if err != nil || item.TotalCount != 1 {
		t.Fatalf("item view: %+v, %v", item.Entries, err)
	}
	if e := item.Entries[0]; e.Kind != KindServerTool || !strings.Contains(e.Text, "This domain is for examples.") || e.Arguments != `{"url":"https://example.com"}` {
		t.Fatalf("expected the fetched page in the item view, got %+v", e)
	}
	// Fetched page text is searchable.
	if hit, err := store.QueryHistory(HistoryQuery{View: ViewItem, FromSeq: 1, Regex: "for examples"}); err != nil || hit.TotalCount != 1 || hit.Entries[0].CallID != "st_f" {
		t.Fatalf("regex over fetched content: %+v, %v", hit.Entries, err)
	}
}
