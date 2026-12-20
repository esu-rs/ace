package provider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/session"
)

func fixesRequest() Request {
	return Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	}
}

type streamOutcome struct {
	retries int
	failed  error
}

func drainStream(t *testing.T, ch <-chan StreamEvent, limit time.Duration) streamOutcome {
	t.Helper()
	var out streamOutcome
	deadline := time.After(limit)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			switch ev.Type {
			case EventRetrying:
				out.retries++
			case EventFailed:
				out.failed = ev.Err
			}
		case <-deadline:
			t.Fatalf("stream did not finish within %v", limit)
		}
	}
}

func TestRedirectIsNotRetried(t *testing.T) {
	var hits atomic.Int32
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Redirect(w, r, "https://openrouter.test/elsewhere", http.StatusFound)
		}))
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		MaxRetries: 3, BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	out := drainStream(t, ch, 10*time.Second)
	if out.failed == nil || !strings.Contains(out.failed.Error(), "refuses HTTP redirects") {
		t.Fatalf("expected a redirect-refusal failure, got %v", out.failed)
	}
	if out.retries != 0 || hits.Load() != 1 {
		t.Fatalf("redirect refusal must not be retried: retries=%d hits=%d", out.retries, hits.Load())
	}

	if _, err := client.ProbeInputTokens(context.Background(), fixesRequest()); err == nil || !strings.Contains(err.Error(), "refuses HTTP redirects") {
		t.Fatalf("expected probe to fail with redirect refusal, got %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("probe must not retry a refused redirect: hits=%d", hits.Load())
	}
}

func TestUntrustedCertificateIsNotRetried(t *testing.T) {
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("handler must not run when the certificate is untrusted")
		}))
	var dials atomic.Int32
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test",
		RootCAs: x509.NewCertPool(), // trusts nothing
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			return srv.DialContext(ctx, network, addr)
		},
		MaxRetries: 3, BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	out := drainStream(t, ch, 10*time.Second)
	if out.failed == nil || !strings.Contains(out.failed.Error(), "not retried") {
		t.Fatalf("expected a non-retried certificate failure, got %v", out.failed)
	}
	if out.retries != 0 || dials.Load() != 1 {
		t.Fatalf("certificate failure must not be retried: retries=%d dials=%d", out.retries, dials.Load())
	}
}

func TestStalledErrorBodyHitsIdleTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"partial`)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-release
		}))
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		IdleTimeout: 150 * time.Millisecond, MaxRetries: -1, BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	out := drainStream(t, ch, 5*time.Second)
	if out.failed == nil {
		t.Fatal("expected the stalled error response to fail the stream")
	}
	var apiErr *APIError
	if !errors.As(out.failed, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected the HTTP 400 to be reported, got %v", out.failed)
	}
}

func TestUntypedErrorFrameFailsStream(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"error":{"code":400,"message":"upstream rejected the request"}}`+"\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-release
		}))
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		IdleTimeout: 5 * time.Second, MaxRetries: -1, BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out := drainStream(t, ch, 4*time.Second)
	if out.failed == nil || !strings.Contains(out.failed.Error(), "upstream rejected the request") {
		t.Fatalf("expected the untyped error frame to fail the stream, got %v", out.failed)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("untyped error frame should fail immediately, not after the idle timeout (took %v)", time.Since(start))
	}
}

func TestUntypedFrameWithoutErrorIsIgnored(t *testing.T) {
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"note":"keepalive"}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}`+"\n\n")
		}))
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		MaxRetries: -1, BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := client.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	completed := false
	for ev := range ch {
		if ev.Type == EventFailed {
			t.Fatalf("unexpected failure: %v", ev.Err)
		}
		if ev.Type == EventCompleted {
			completed = true
		}
	}
	if !completed {
		t.Fatal("expected the stream to complete")
	}
}

func TestParseHTTPErrorExtractsMetadataRawAndCodeForContextLength(t *testing.T) {
	// OpenRouter wrapping upstream Anthropic/Gemini/OpenAI errors inside metadata.raw.
	cases := []struct {
		name   string
		status int
		body   string
		wantCL bool
	}{
		{
			name:   "openrouter metadata.raw anthropic prompt too long",
			status: 400,
			body:   `{"error":{"code":400,"message":"Provider returned error","metadata":{"raw":"{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"prompt is too long: 210000 tokens > 200000 maximum\"}}"}}}`,
			wantCL: true,
		},
		{
			name:   "openai error.code context_length_exceeded with generic type",
			status: 400,
			body:   `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"request failed"}}`,
			wantCL: true,
		},
		{
			name:   "gemini exceeds maximum number of tokens",
			status: 400,
			body:   `{"error":{"message":"Provider returned error","metadata":{"raw":"{\"error\":{\"message\":\"The input token count exceeds the maximum number of tokens allowed\"}}"}}}`,
			wantCL: true,
		},
		{
			name:   "http 413 payload too large",
			status: 413,
			body:   `{"error":{"message":"Request entity too large"}}`,
			wantCL: true,
		},
		{
			name:   "429 rate limit mentioning context window must not trigger compaction",
			status: 429,
			body:   `{"error":{"message":"Rate limit exceeded for context window tier"}}`,
			wantCL: false,
		},
		{
			name:   "401 auth error mentioning context window must not trigger compaction",
			status: 401,
			body:   `{"error":{"message":"API key cannot access large context window"}}`,
			wantCL: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apiErr := parseHTTPErrorBytes(tc.status, http.Header{}, []byte(tc.body))
			if got := IsContextLengthError(apiErr); got != tc.wantCL {
				t.Fatalf("IsContextLengthError(%+v) = %v, want %v", apiErr, got, tc.wantCL)
			}
		})
	}

	// Stream failure preserving string error.code alongside generic type.
	sf := parseStreamFailure(json.RawMessage(`{"type":"invalid_request_error","code":"context_length_exceeded","message":"too many tokens"}`))
	if !IsContextLengthError(sf) || sf.ErrorCode != "context_length_exceeded" {
		t.Fatalf("expected stream failure context_length_exceeded detected, got %+v", sf)
	}
}

func TestSSEEventErrorWithDifferentJSONTypeAndFalsyErrorField(t *testing.T) {
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"invalid_request_error\",\"code\":\"context_length_exceeded\",\"message\":\"over limit\"}\n\n")
		}))
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
		MaxRetries: -1, BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := client.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	out := drainStream(t, ch, 5*time.Second)
	if !IsContextLengthError(out.failed) {
		t.Fatalf("expected event: error with non-matching JSON type to fail with context-length error, got %v", out.failed)
	}

	// Untyped frame with falsy/empty "error": false / "" / {} must not fail the stream.
	srv2 := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"error\":false}\n\ndata: {\"error\":\"\"}\n\ndata: {\"error\":{}}\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}`+"\n\n")
		}))
	client2, err := NewOpenRouterClient(Options{
		BaseURL: srv2.BaseURL, APIKey: "sk-test", RootCAs: srv2.Pool, DialContext: srv2.DialContext,
		MaxRetries: -1, BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ch2, err := client2.StreamResponse(context.Background(), fixesRequest())
	if err != nil {
		t.Fatal(err)
	}
	out2 := drainStream(t, ch2, 5*time.Second)
	if out2.failed != nil {
		t.Fatalf("falsy/empty error fields should be ignored, got %v", out2.failed)
	}
}

func TestMatchesTargetServerNameRejectsIPProxyForHostnameTarget(t *testing.T) {
	cases := []struct {
		serverName string
		targetHost string
		want       bool
	}{
		{"", "openrouter.ai", false},
		{"", "127.0.0.1", true},
		{"", "::1", true},
		{"", "", true},
		{"openrouter.ai", "openrouter.ai", true},
		{"OPENROUTER.AI", "openrouter.ai", true},
		{"proxy.corp.local", "openrouter.ai", false},
	}
	for _, tc := range cases {
		if got := matchesTargetServerName(tc.serverName, tc.targetHost); got != tc.want {
			t.Errorf("matchesTargetServerName(%q, %q) = %v, want %v", tc.serverName, tc.targetHost, got, tc.want)
		}
	}
}

func TestProbeInputTokensCapsThinkingEffortAndPreservesMMFallback(t *testing.T) {
	var efforts []string
	var payloads []string
	srv := newInMemoryTLSServer(t, []tls.CurveID{tls.X25519MLKEM768}, tls.VersionTLS13, tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			payloads = append(payloads, string(raw))
			var body struct {
				Reasoning struct {
					Effort string `json:"effort"`
				} `json:"reasoning"`
			}
			_ = json.Unmarshal(raw, &body)
			efforts = append(efforts, body.Reasoning.Effort)
			// Reject effort="none" and "minimal"; accept "low" only with user-message MM fallback.
			if body.Reasoning.Effort == "none" || body.Reasoning.Effort == "minimal" || !strings.Contains(string(raw), "[Attachment(s) returned by tool call c1]") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"unsupported probe parameter"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":55000,"output_tokens":8,"total_tokens":55008}}}`+"\n\n")
		}))
	client, err := NewOpenRouterClient(Options{
		BaseURL: srv.BaseURL, APIKey: "sk-test", RootCAs: srv.Pool, DialContext: srv.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := client.ProbeInputTokens(context.Background(), Request{
		Model:  "test/thinking-vision",
		Effort: "max",
		Input: []session.Item{
			{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "see"}}},
			{Kind: session.KindToolCall, CallID: "c1", ToolName: "view_attachment", Arguments: `{"path":"a.png"}`},
			{
				Kind: session.KindToolResult, CallID: "c1", ToolName: "view_attachment", OutputText: "ok",
				Attachments: []session.ContentPart{{Kind: session.PartImage, MIMEType: "image/png", DataBase64: "AAAA", Filename: "a.png"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("ProbeInputTokens failed: %v", err)
	}
	if u.InputTokens != 55000 {
		t.Fatalf("expected 55000 input tokens, got %+v", u)
	}
	for _, eff := range efforts {
		if eff == "max" || eff == "high" || eff == "xhigh" {
			t.Fatalf("probe forwarded heavy reasoning effort %q (efforts=%v)", eff, efforts)
		}
	}
	// Attempt 3 should have preserved fallbackMM=true instead of resetting to
	// native MM tool output: none (native), none (fallback), minimal, low.
	if len(payloads) != 4 || !strings.Contains(payloads[2], "[Attachment(s) returned by tool call c1]") {
		t.Fatalf("expected attempt 3 to keep fallbackMM=true (attempts=%d, efforts=%v)", len(payloads), efforts)
	}
}
