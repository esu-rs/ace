package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/session"
)

func serverToolRequest() Request {
	req := fixesRequest()
	req.Tools = []ToolDefinition{{Name: "shell", Description: "run a command", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}}
	req.ServerTools = DefaultServerTools()
	return req
}

// payloadTools decodes the tools array of a request payload.
func payloadTools(t *testing.T, raw []byte) (tools []map[string]any, body map[string]any) {
	t.Helper()
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	list, _ := body["tools"].([]any)
	for _, v := range list {
		m, _ := v.(map[string]any)
		tools = append(tools, m)
	}
	return tools, body
}

func toolTypes(tools []map[string]any) []string {
	out := make([]string, 0, len(tools))
	for _, tl := range tools {
		typ, _ := tl["type"].(string)
		out = append(out, typ)
	}
	return out
}

func TestBuildResponsesPayloadSendsServerToolsAfterFunctionTools(t *testing.T) {
	raw, _, err := buildResponsesPayload(serverToolRequest(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	tools, body := payloadTools(t, raw)
	if got := strings.Join(toolTypes(tools), ","); got != "function,openrouter:web_search,openrouter:web_fetch,openrouter:datetime" {
		t.Fatalf("unexpected tools order: %s", got)
	}
	search, fetch, datetime := tools[1], tools[2], tools[3]
	for _, st := range tools[1:] {
		if _, hasName := st["name"]; hasName {
			t.Fatalf("server tools must not carry a function name: %v", st)
		}
	}
	sp, _ := search["parameters"].(map[string]any)
	if sp["engine"] != "exa" || sp["max_results"] != float64(5) {
		t.Fatalf("unexpected web_search parameters: %v", search)
	}
	fp, _ := fetch["parameters"].(map[string]any)
	if fp["engine"] != "exa" || fp["max_content_tokens"] != float64(MaxWebFetchContentTokens) {
		t.Fatalf("unexpected web_fetch parameters: %v", fetch)
	}
	if _, has := datetime["parameters"]; has {
		t.Fatalf("datetime takes no parameters, got %v", datetime)
	}
	if body["max_tool_calls"] != float64(MaxServerToolCalls) || body["tool_choice"] != "auto" {
		t.Fatalf("expected max_tool_calls=%d and tool_choice auto, got %v / %v", MaxServerToolCalls, body["max_tool_calls"], body["tool_choice"])
	}

	// Function tools alone never send max_tool_calls.
	noServer := serverToolRequest()
	noServer.ServerTools = nil
	raw, _, err = buildResponsesPayload(noServer, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, body := payloadTools(t, raw); body["max_tool_calls"] != nil {
		t.Fatalf("max_tool_calls sent without server tools: %v", body["max_tool_calls"])
	}

	// DisableTools omits every tool, function and server.
	disabled := serverToolRequest()
	disabled.DisableTools = true
	raw, _, err = buildResponsesPayload(disabled, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if tools, body := payloadTools(t, raw); len(tools) != 0 || body["max_tool_calls"] != nil || body["tool_choice"] != nil {
		t.Fatalf("DisableTools still sent tools: %s", raw)
	}
}

func TestServerToolItemsParseAndReplayVerbatim(t *testing.T) {
	raw := json.RawMessage(`{"id":"st_tmp_1","type":"openrouter:web_fetch","status":"completed","url":"https://example.com","title":"Example Domain","content":"Example Domain\n\nbody","httpStatus":200}`)
	it, ok := parseOutputItemWithFallback(raw, "fallback")
	if !ok || it.Kind != session.KindServerTool || it.CallID != "st_tmp_1" || it.ToolName != session.ServerToolWebFetch || !bytes.Equal(it.RawItem, raw) {
		t.Fatalf("unexpected parsed server tool item: ok=%v %+v", ok, it)
	}
	raw[0] = ' ' // the parsed item must own its bytes
	if it.RawItem[0] != '{' {
		t.Fatal("parsed RawItem aliases the stream buffer")
	}

	noID, ok := parseOutputItemWithFallback(json.RawMessage(`{"type":"openrouter:datetime","status":"completed","datetime":"2026-12-19T12:00:00Z","timezone":"UTC"}`), "st_fb")
	if !ok || noID.CallID != "st_fb" {
		t.Fatalf("expected the fallback ID for a server tool item without one, got ok=%v %+v", ok, noID)
	}
	if _, ok := parseOutputItemWithFallback(json.RawMessage(`{"type":"web_search_call","id":"ws_1"}`), "x"); ok {
		t.Fatal("only openrouter:* items are server tool items")
	}

	replay := json.RawMessage(`{"id":"st_tmp_2","type":"openrouter:web_search","status":"completed","action":{"type":"search","query":"go 1.26","sources":[{"type":"url","url":"https://go.dev/doc/go1.26"}]}}`)
	out, _, err := encodeInputItems([]session.Item{
		{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "what changed?"}}},
		{Kind: session.KindServerTool, CallID: "st_tmp_2", ToolName: session.ServerToolWebSearch, RawItem: replay},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || !bytes.Equal(out[1], replay) {
		t.Fatalf("expected the server tool item replayed verbatim, got %s", out)
	}
	if _, _, err := encodeInputItems([]session.Item{{Kind: session.KindServerTool, CallID: "bad", RawItem: json.RawMessage(`{"type":`)}}, false); err == nil {
		t.Fatal("expected an error for a server tool item without a valid raw item")
	}
}

func TestStreamReportsServerToolStartAndFinishOnce(t *testing.T) {
	var generationHits atomic.Int32
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/generation") {
				generationHits.Add(1)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			item := `{"id":"st_1","type":"openrouter:web_search","status":"completed","action":{"type":"search","query":"gio ui","sources":[{"type":"url","url":"https://gioui.org"}]}}`
			for _, frame := range []string{
				`{"type":"response.created","response":{"id":"gen-1","status":"in_progress"}}`,
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"st_1","type":"openrouter:web_search","status":"in_progress"}}`,
				`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`,
				`{"type":"response.output_text.delta","delta":"Found it."}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Found it."}]}}`,
				`{"type":"response.completed","response":{"id":"gen-1","output":[` + item + `,{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Found it."}]}],"usage":{"input_tokens":900,"output_tokens":5,"total_tokens":905,"cost":0.012}}}`,
			} {
				_, _ = io.WriteString(w, "data: "+frame+"\n\n")
			}
		}))
	var late atomic.Int32
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		OnLateUsage: func(Usage) { late.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	client.costLookupDelays = []time.Duration{time.Millisecond}

	ch, err := client.StreamResponse(context.Background(), serverToolRequest())
	if err != nil {
		t.Fatal(err)
	}
	var started []StreamEvent
	var serverDone []session.Item
	var usage *Usage
	for ev := range ch {
		switch ev.Type {
		case EventServerToolStarted:
			started = append(started, ev)
		case EventItemDone:
			if ev.Item != nil && ev.Item.Kind == session.KindServerTool {
				serverDone = append(serverDone, *ev.Item)
			}
		case EventCompleted:
			usage = ev.Usage
		case EventFailed:
			t.Fatalf("unexpected failure: %v", ev.Err)
		}
	}
	if len(started) != 1 || started[0].CallID != "st_1" || started[0].ToolName != session.ServerToolWebSearch ||
		started[0].Item == nil || started[0].Item.Kind != session.KindServerTool || started[0].Item.CallID != "st_1" {
		t.Fatalf("expected one server_tool_started event for st_1, got %+v", started)
	}
	if len(serverDone) != 1 || serverDone[0].CallID != "st_1" {
		t.Fatalf("expected the finished server tool item exactly once (not again from response.completed), got %+v", serverDone)
	}
	if got := session.ParseServerToolCall(serverDone[0]); got.Query != "gio ui" || len(got.Sources) != 1 {
		t.Fatalf("unexpected parsed search call: %+v", got)
	}
	if usage == nil || usage.CostUSD != 0.012 {
		t.Fatalf("expected the reported usage, got %+v", usage)
	}
	time.Sleep(50 * time.Millisecond)
	if generationHits.Load() != 0 || late.Load() != 0 {
		t.Fatalf("a response that reported usage must not look its cost up (lookups=%d, callbacks=%d)", generationHits.Load(), late.Load())
	}
}

func TestServerToolPolicyBlockResendsWithoutTheToolForTheSession(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads [][]byte
	)
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			payloads = append(payloads, raw)
			mu.Unlock()
			if strings.Contains(string(raw), `"openrouter:web_search"`) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"message":"Tool 'openrouter:web_search' is blocked by this workspace's server tool policy. A workspace admin can allow it on the workspace's Server Tools page.","code":403}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}}`+"\n\n")
		}))
	var blocked []string
	var blockedMu sync.Mutex
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		MaxRetries: 3, BaseBackoff: time.Millisecond,
		OnServerToolBlocked: func(tool string) {
			blockedMu.Lock()
			blocked = append(blocked, tool)
			blockedMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		ch, err := client.StreamResponse(context.Background(), serverToolRequest())
		if err != nil {
			t.Fatal(err)
		}
		out := drainStream(t, ch, 10*time.Second)
		if out.failed != nil || out.retries != 0 {
			t.Fatalf("request %d: expected a silent resend without the blocked tool, got failed=%v retries=%d", i+1, out.failed, out.retries)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	// The first request is rejected and resent; the second already leaves the
	// blocked tool out.
	if len(payloads) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(payloads))
	}
	for i, raw := range payloads[1:] {
		tools, _ := payloadTools(t, raw)
		if got := strings.Join(toolTypes(tools), ","); got != "function,openrouter:web_fetch,openrouter:datetime" {
			t.Fatalf("request %d after the block sent tools %s", i+2, got)
		}
	}
	blockedMu.Lock()
	defer blockedMu.Unlock()
	if len(blocked) != 1 || blocked[0] != session.ServerToolWebSearch {
		t.Fatalf("expected one block notification for web_search, got %v", blocked)
	}
}

func TestServerToolPolicyBlockWithoutToolNameDropsAllServerTools(t *testing.T) {
	var hits atomic.Int32
	var lastPayload atomic.Value
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			lastPayload.Store(raw)
			if strings.Contains(string(raw), `"openrouter:`) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"message":"Blocked by this workspace's server tool policy.","code":403}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}}`+"\n\n")
		}))
	var notified atomic.Int32
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		OnServerToolBlocked: func(string) { notified.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := client.StreamResponse(context.Background(), serverToolRequest())
	if err != nil {
		t.Fatal(err)
	}
	if out := drainStream(t, ch, 10*time.Second); out.failed != nil {
		t.Fatalf("unexpected failure: %v", out.failed)
	}
	raw, _ := lastPayload.Load().([]byte)
	tools, body := payloadTools(t, raw)
	if hits.Load() != 2 || strings.Join(toolTypes(tools), ",") != "function" || body["max_tool_calls"] != nil {
		t.Fatalf("expected one resend with only the function tool, got hits=%d payload=%s", hits.Load(), raw)
	}
	if notified.Load() != 3 {
		t.Fatalf("expected each of the 3 server tools reported blocked, got %d", notified.Load())
	}
}

func TestForbiddenWithoutServerToolPolicyFails(t *testing.T) {
	var hits atomic.Int32
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"message":"Key is disabled.","code":403}}`)
		}))
	var notified atomic.Int32
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		MaxRetries: 3, BaseBackoff: time.Millisecond,
		OnServerToolBlocked: func(string) { notified.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := client.StreamResponse(context.Background(), serverToolRequest())
	if err != nil {
		t.Fatal(err)
	}
	out := drainStream(t, ch, 10*time.Second)
	if out.failed == nil || !strings.Contains(out.failed.Error(), "Key is disabled") || hits.Load() != 1 || notified.Load() != 0 {
		t.Fatalf("expected a plain 403 to fail once without blocking tools: failed=%v hits=%d notified=%d", out.failed, hits.Load(), notified.Load())
	}

	// A policy rejection that names a tool the request doesn't carry cannot
	// be fixed by resending, so it fails too.
	otherTool := &APIError{StatusCode: http.StatusForbidden, Message: "Tool 'openrouter:image_generation' is blocked by this workspace's server tool policy."}
	if client.blockServerToolsRejectedBy(otherTool, DefaultServerTools()) {
		t.Fatal("a block naming another tool must not match the request's tools")
	}
	if notified.Load() != 0 {
		t.Fatal("a block naming another tool must not be reported")
	}
}

func TestDisableToolsIgnoresServerToolPolicyError(t *testing.T) {
	var hits atomic.Int32
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"message":"Tool 'openrouter:web_search' is blocked by this workspace's server tool policy.","code":403}}`)
		}))
	var notified atomic.Int32
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		MaxRetries: 3, BaseBackoff: time.Millisecond,
		OnServerToolBlocked: func(string) { notified.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}

	req := serverToolRequest()
	req.DisableTools = true
	ch, err := client.StreamResponse(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	out := drainStream(t, ch, 10*time.Second)
	if out.failed == nil || !strings.Contains(out.failed.Error(), "server tool policy") {
		t.Fatalf("expected policy 403 to fail immediately when DisableTools is set, got %+v", out)
	}
	if hits.Load() != 1 || notified.Load() != 0 {
		t.Fatalf("expected 1 request and 0 blocked-tool notices when DisableTools is set, got hits=%d notified=%d", hits.Load(), notified.Load())
	}
}

func TestProbeKeepsServerToolsFromRunning(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []map[string]any
	)
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("probe payload is not JSON: %v", err)
			}
			mu.Lock()
			payloads = append(payloads, body)
			mu.Unlock()
			if strings.Contains(string(raw), `"openrouter:`) {
				// A model that rejects tool_choice "none".
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"tool_choice none is not supported"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":4321,"output_tokens":1,"total_tokens":4322}}}`+"\n\n")
		}))
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := client.ProbeInputTokens(context.Background(), serverToolRequest())
	if err != nil {
		t.Fatal(err)
	}
	if u.InputTokens != 4321 {
		t.Fatalf("unexpected probe usage: %+v", u)
	}

	mu.Lock()
	defer mu.Unlock()
	// Three probes with the server tools (none/16, minimal/1024, low/1024),
	// then one without them.
	if len(payloads) != 4 {
		t.Fatalf("expected 4 probe requests, got %d", len(payloads))
	}
	for i, body := range payloads {
		if body["stream"] != true {
			t.Fatalf("probe %d did not stream", i+1)
		}
		hasServer := strings.Contains(mustJSON(t, body["tools"]), `"openrouter:`)
		if i < 3 && (!hasServer || body["tool_choice"] != "none") {
			t.Fatalf("probe %d must send the server tools with tool_choice none: %v", i+1, body)
		}
		if i == 3 && (hasServer || body["tool_choice"] != "auto") {
			t.Fatalf("the last probe must leave the server tools out: %v", body)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestLateCostIsLookedUpWhenTheStreamEndsWithoutUsage(t *testing.T) {
	var (
		generationHits atomic.Int32
		lookupMu       sync.Mutex
		lookupIDs      []string
		lookupAuth     []string
	)
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/generation") {
				lookupMu.Lock()
				lookupIDs = append(lookupIDs, r.URL.Query().Get("id"))
				lookupAuth = append(lookupAuth, r.Header.Get("Authorization"))
				lookupMu.Unlock()
				if r.Method != http.MethodGet {
					t.Errorf("generation lookup used %s", r.Method)
				}
				// The stats appear shortly after the generation ends.
				if generationHits.Add(1) == 1 {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":{"id":"gen-abc","total_cost":0.0123}}`)
				return
			}
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"id":"gen-abc","status":"in_progress"}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"partial"}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.failed","response":{"error":{"code":"server_error","message":"upstream died"}}}`+"\n\n")
		}))
	costs := make(chan float64, 4)
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		OnLateUsage: func(u Usage) { costs <- u.CostUSD },
	})
	if err != nil {
		t.Fatal(err)
	}
	client.costLookupDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}

	ch, err := client.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	if out := drainStream(t, ch, 10*time.Second); out.failed == nil {
		t.Fatal("expected the stream to fail")
	}
	select {
	case cost := <-costs:
		if cost != 0.0123 {
			t.Fatalf("unexpected late cost %v", cost)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("late cost was never reported")
	}
	time.Sleep(50 * time.Millisecond)
	if n := generationHits.Load(); n != 2 {
		t.Fatalf("expected the lookup to stop once the stats appeared, got %d lookups", n)
	}
	select {
	case extra := <-costs:
		t.Fatalf("late cost reported twice (%v)", extra)
	default:
	}
	lookupMu.Lock()
	defer lookupMu.Unlock()
	for i := range lookupIDs {
		if lookupIDs[i] != "gen-abc" || lookupAuth[i] != "Bearer sk-test" {
			t.Fatalf("lookup %d used id=%q auth=%q", i+1, lookupIDs[i], lookupAuth[i])
		}
	}
}
