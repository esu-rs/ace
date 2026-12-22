package provider

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/session"
)

// replayedReasoning parses raw as a model's reasoning output item, encodes it
// for the next request followed by next, and returns the encoded items.
func replayedReasoning(t *testing.T, raw string, next ...session.Item) []json.RawMessage {
	t.Helper()
	it, ok := parseOutputItemWithFallback(json.RawMessage(raw), "")
	if !ok || it.Kind != session.KindReasoning {
		t.Fatalf("could not parse reasoning item %s", raw)
	}
	out, _, err := encodeInputItems(append([]session.Item{it}, next...), false)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReasoningIsReplayedUnchangedBeforeItsToolCall(t *testing.T) {
	call := session.Item{Kind: session.KindToolCall, CallID: "call_1", ToolName: "shell", Arguments: `{"command":"ls"}`}
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"plain text", `{"type":"reasoning","id":"rs_1","status":"completed","summary":[],"content":[{"type":"reasoning_text","text":"I need ls."}]}`, true},
		{"signed text", `{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"I need ls."}],"signature":"c2ln"}`, true},
		{"signature without text", `{"type":"reasoning","id":"rs_1","summary":[],"content":[],"signature":"c2ln"}`, true},
		{"encrypted", `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"Listing files."}],"encrypted_content":"ZW5j"}`, true},
		{"summary only", `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"Listing files."}],"encrypted_content":null,"signature":null}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := replayedReasoning(t, tc.raw, call)
			if !tc.want {
				if len(out) != 1 {
					t.Fatalf("expected the reasoning item to be left out, got %s", out)
				}
				return
			}
			if len(out) != 2 || string(out[0]) != tc.raw {
				t.Fatalf("expected the reasoning item unchanged before its tool call, got %s", out)
			}
		})
	}
}

func TestReasoningWithoutItsOutputIsNotReplayed(t *testing.T) {
	const (
		plain     = `{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"I was cut o"}]}`
		encrypted = `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"ZW5j"}`
	)
	user := session.Item{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Go on."}}}
	reply := session.Item{Kind: session.KindMessage, Role: session.RoleAssistant, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Done."}}}
	more := session.Item{Kind: session.KindReasoning, EncryptedContent: "bW9yZQ=="}
	for _, raw := range []string{plain, encrypted} {
		if out := replayedReasoning(t, raw); len(out) != 0 {
			t.Errorf("trailing reasoning must not be replayed, got %s", out)
		}
		if out := replayedReasoning(t, raw, user); len(out) != 1 {
			t.Errorf("reasoning cut off before the next user message must not be replayed, got %s", out)
		}
		if out := replayedReasoning(t, raw, more, user); len(out) != 1 {
			t.Errorf("a run of cut-off reasoning must not be replayed, got %s", out)
		}
		if out := replayedReasoning(t, raw, more, reply, user); len(out) != 4 {
			t.Errorf("reasoning that led to a reply must be replayed, got %s", out)
		}
	}
}

// Claude rejects a request that ends with a message of its own, so an empty
// reply must not be sent back when the model is asked again.
func TestBlankRepliesAreNotReplayed(t *testing.T) {
	message := func(role session.Role, texts ...string) session.Item {
		it := session.Item{Kind: session.KindMessage, Role: role}
		for _, text := range texts {
			it.Parts = append(it.Parts, session.ContentPart{Kind: session.PartText, Text: text})
		}
		return it
	}
	ask, reasoning := message(session.RoleUser, "Hello?"), session.Item{Kind: session.KindReasoning, ReasoningText: "Hmm."}
	for _, tc := range []struct {
		name  string
		items []session.Item
		want  int
	}{
		{"no text", []session.Item{ask, message(session.RoleAssistant)}, 1},
		{"white space", []session.Item{ask, message(session.RoleAssistant, " \n", "")}, 1},
		{"with its reasoning", []session.Item{ask, reasoning, message(session.RoleAssistant), ask}, 2},
		{"before a tool call", []session.Item{ask, reasoning, message(session.RoleAssistant), {Kind: session.KindToolCall, CallID: "c1", ToolName: "shell"}}, 3},
		{"some text", []session.Item{ask, reasoning, message(session.RoleAssistant, "", "Hi.")}, 3},
		{"an empty user message", []session.Item{message(session.RoleUser)}, 1},
	} {
		out, _, err := encodeInputItems(tc.items, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != tc.want {
			t.Errorf("%s: sent %d items, want %d: %s", tc.name, len(out), tc.want, out)
		}
	}
}

func TestStreamFailureUsesCanonicalErrorType(t *testing.T) {
	cases := []struct {
		errorType, code   string
		retryable, tooBig bool
	}{
		{"authentication", "server_error", false, false},
		{"provider_overloaded", "server_error", true, false},
		{"provider_unavailable", "server_error", true, false},
		{"timeout", "server_error", true, false},
		{"server", "server_error", true, false},
		{"rate_limit_exceeded", "rate_limit_exceeded", true, false},
		{"payment_required", "server_error", false, false},
		{"invalid_request", "invalid_prompt", false, false},
		{"context_length_exceeded", "invalid_prompt", false, true},
		{"payload_too_large", "server_error", false, true},
	}
	for _, tc := range cases {
		resp := json.RawMessage(`{"id":"resp_1","status":"failed","error":{"code":"` + tc.code + `","message":"It failed."},"error_type":"` + tc.errorType + `"}`)
		event := json.RawMessage(`{"type":"response.failed","response":` + string(resp) + `}`)
		apiErr := parseStreamFailure(nil, resp, event)
		if apiErr.ErrorType != tc.errorType || apiErr.ErrorCode != tc.code || apiErr.Message != "It failed." {
			t.Errorf("%s: unexpected error %+v", tc.errorType, apiErr)
		}
		if apiErr.Retryable != tc.retryable {
			t.Errorf("%s: Retryable = %v, want %v", tc.errorType, apiErr.Retryable, tc.retryable)
		}
		if got := IsContextLengthError(apiErr); got != tc.tooBig {
			t.Errorf("%s: IsContextLengthError = %v, want %v", tc.errorType, got, tc.tooBig)
		}
	}
	// Without a canonical type, the code decides.
	if e := parseStreamFailure(nil, json.RawMessage(`{"error":{"code":"server_error","message":"x"}}`)); !e.Retryable {
		t.Errorf("a bare server_error should be retried, got %+v", e)
	}
}

func TestHTTPErrorRetryability(t *testing.T) {
	inFlight := `{"error":{"code":402,"message":"Too many running requests.","metadata":{"reason":"in_flight_budget_exhausted","limit_source":"openrouter_in_flight_budget"}}}`
	noCredits := `{"error":{"code":402,"message":"Insufficient credits.","metadata":{"limit_source":"openrouter_credits"}}}`
	cases := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		want       bool
	}{
		{"request timeout", http.StatusRequestTimeout, "", `{"error":{"code":408,"message":"Your request timed out"}}`, true},
		{"cloudflare timeout", 524, "", `<html>A timeout occurred</html>`, true},
		{"in-flight budget", http.StatusPaymentRequired, "5", inFlight, true},
		{"in-flight budget without a wait", http.StatusPaymentRequired, "", inFlight, false},
		{"no credits", http.StatusPaymentRequired, "5", noCredits, false},
		{"unauthorized", http.StatusUnauthorized, "", `{"error":{"code":401,"message":"No auth"}}`, false},
	}
	for _, tc := range cases {
		h := http.Header{}
		if tc.retryAfter != "" {
			h.Set("Retry-After", tc.retryAfter)
		}
		if got := parseHTTPErrorBytes(tc.status, h, []byte(tc.body)); got.Retryable != tc.want {
			t.Errorf("%s: Retryable = %v, want %v (%+v)", tc.name, got.Retryable, tc.want, got)
		}
	}
	if e := parseHTTPErrorBytes(http.StatusBadRequest, http.Header{}, []byte(`{"error":{"code":400,"message":"Bad request"},"error_type":"context_length_exceeded"}`)); !IsContextLengthError(e) {
		t.Errorf("a top-level error_type must be read from an HTTP error, got %+v", e)
	}
}

func TestBackoffHonorsRetryAfter(t *testing.T) {
	c := &OpenRouterClient{baseBackoff: time.Millisecond}
	for _, tc := range []struct{ asked, want time.Duration }{
		{3 * time.Second, 3 * time.Second},
		{time.Minute, time.Minute},
		{time.Hour, maxServerRetryAfter},
	} {
		if got := c.computeBackoff(0, &APIError{StatusCode: http.StatusTooManyRequests, RetryAfter: tc.asked}); got != tc.want {
			t.Errorf("Retry-After %v: waits %v, want %v", tc.asked, got, tc.want)
		}
	}
	if got := c.computeBackoff(20, &APIError{StatusCode: http.StatusBadGateway}); got > defaultMaxBackoff {
		t.Errorf("backoff without Retry-After is %v, over %v", got, defaultMaxBackoff)
	}
}

// OpenRouter follows a server tool call with encrypted reasoning items that
// carry its result to the model; without them, the model cannot see it.
func TestServerToolStateIsReplayedAtTheEndOfAResponse(t *testing.T) {
	call := session.Item{Kind: session.KindToolCall, CallID: "call_1", ToolName: "note", Arguments: "{}"}
	date := session.Item{Kind: session.KindServerTool, CallID: "st_1", ToolName: session.ServerToolDatetime, RawItem: json.RawMessage(`{"type":"openrouter:datetime","id":"st_1","status":"completed"}`)}
	state := session.Item{Kind: session.KindReasoning, ReasoningID: "rs_server_tool_1", EncryptedContent: "c3RhdGU="}
	round := session.Item{Kind: session.KindReasoning, ReasoningID: "rs_server_tool_round_1", EncryptedContent: "cm91bmQ="}
	cut := session.Item{Kind: session.KindReasoning, ReasoningText: "I was cut o"}
	result := session.Item{Kind: session.KindToolResult, CallID: "call_1", ToolName: "note", OutputText: "saved"}
	user := session.Item{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "Go on."}}}
	for _, tc := range []struct {
		name  string
		items []session.Item
		want  int
	}{
		{"before a tool result", []session.Item{call, date, state, round, result}, 5},
		{"before the next user message", []session.Item{date, state, round, user}, 4},
		{"with cut-off reasoning", []session.Item{date, state, round, cut, user}, 4},
		{"in an earlier response", []session.Item{date, state, round, user, round, user}, 5},
	} {
		out, _, err := encodeInputItems(tc.items, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != tc.want {
			t.Errorf("%s: expected %d items, got %s", tc.name, tc.want, out)
		}
	}
}

func TestStreamOfOnlyKeepalivesIsReportedAsStalled(t *testing.T) {
	requests := 0
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			w.Header().Set("Content-Type", "text/event-stream")
			for r.Context().Err() == nil {
				_, _ = io.WriteString(w, ": OPENROUTER PROCESSING\n\n")
				w.(http.Flusher).Flush()
				time.Sleep(5 * time.Millisecond)
			}
		}))
	client, err := NewOpenRouterClient(Options{BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext, BaseBackoff: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	client.stallTimeout = 60 * time.Millisecond
	ch, err := client.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	if out := drainStream(t, ch, 10*time.Second); !errors.Is(out.failed, errStreamStalled) || requests != 1 {
		t.Fatalf("expected one request that ends as stalled, got %v after %d request(s)", out.failed, requests)
	}
}

func TestLateCostUsesTheGenerationIDHeader(t *testing.T) {
	ids := make(chan string, 4)
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/generation") {
				ids <- r.URL.Query().Get("id")
				_, _ = io.WriteString(w, `{"data":{"total_cost":0.5}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Generation-Id", "gen-header")
			_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp-body"}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.failed","response":{"error":{"code":"invalid_prompt","message":"no"}}}`+"\n\n")
		}))
	client, err := NewOpenRouterClient(Options{BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext, OnLateUsage: func(Usage) {}})
	if err != nil {
		t.Fatal(err)
	}
	client.costLookupDelays = []time.Duration{time.Millisecond}
	ch, err := client.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	drainStream(t, ch, 10*time.Second)
	select {
	case id := <-ids:
		if id != "gen-header" {
			t.Fatalf("looked up %q, want the header's generation ID", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the late cost was never looked up")
	}
}

func TestAcceptsImages(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       bool
		wantErr    bool
	}{
		{"images", `{"data":{"architecture":{"input_modalities":["text","image"]}}}`, 200, true, false},
		{"text only", `{"data":{"architecture":{"input_modalities":["text"]}}}`, 200, false, false},
		{"unknown model", `{"error":{"code":404,"message":"Not found"}}`, 404, false, true},
		{"nothing listed", `{"data":{}}`, 200, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var path, auth string
			srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					path, auth = r.URL.Path, r.Header.Get("Authorization")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
			client, err := NewOpenRouterClient(Options{BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext})
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.AcceptsImages(context.Background(), "maker/model:nitro")
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("got %v, %v", got, err)
			}
			if !strings.HasSuffix(path, "/models/maker/model:nitro/endpoints") || auth != "" {
				t.Fatalf("requested %q with authorization %q", path, auth)
			}
		})
	}
}
