package provider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/esu-rs/ace/internal/session"
)

// memHalf is one buffered unidirectional channel behaving like a TCP kernel buffer
// so TLS 1.3 simultaneous Alert + NewSessionTicket writes never deadlock.
type memHalf struct {
	mu       sync.Mutex
	cond     *sync.Cond
	buf      []byte
	closed   bool
	deadline time.Time
}

func newMemHalf() *memHalf {
	h := &memHalf{}
	h.cond = sync.NewCond(&h.mu)
	return h
}

func (h *memHalf) write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, io.ErrClosedPipe
	}
	h.buf = append(h.buf, p...)
	h.cond.Broadcast()
	return len(p), nil
}

func (h *memHalf) read(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for len(h.buf) == 0 {
		if h.closed {
			return 0, io.EOF
		}
		if !h.deadline.IsZero() && time.Now().After(h.deadline) {
			return 0, os.ErrDeadlineExceeded
		}
		h.cond.Wait()
	}
	n := copy(p, h.buf)
	h.buf = h.buf[n:]
	return n, nil
}

func (h *memHalf) close() {
	h.mu.Lock()
	h.closed = true
	h.cond.Broadcast()
	h.mu.Unlock()
}

type memConn struct {
	r, w *memHalf
}

func newBufferedPipe() (net.Conn, net.Conn) {
	a := newMemHalf()
	b := newMemHalf()
	return &memConn{r: a, w: b}, &memConn{r: b, w: a}
}

func (c *memConn) Read(p []byte) (int, error)  { return c.r.read(p) }
func (c *memConn) Write(p []byte) (int, error) { return c.w.write(p) }
func (c *memConn) Close() error {
	c.r.close()
	c.w.close()
	return nil
}
func (c *memConn) LocalAddr() net.Addr  { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000} }
func (c *memConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443} }
func (c *memConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}
func (c *memConn) SetReadDeadline(t time.Time) error {
	c.r.mu.Lock()
	c.r.deadline = t
	c.r.cond.Broadcast()
	c.r.mu.Unlock()
	if !t.IsZero() {
		if d := time.Until(t); d > 0 {
			time.AfterFunc(d, func() {
				c.r.mu.Lock()
				c.r.cond.Broadcast()
				c.r.mu.Unlock()
			})
		}
	}
	return nil
}
func (c *memConn) SetWriteDeadline(t time.Time) error { return nil }

// pipeListener serves real TLS + HTTP traffic entirely in memory over buffered
// pipes, exercising genuine crypto/tls handshakes without host TCP sockets.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443} }

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	clientConn, serverConn := newBufferedPipe()
	select {
	case l.conns <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, ctx.Err()
	}
}

type inMemoryTLSServer struct {
	BaseURL     string
	Pool        *x509.CertPool
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newInMemoryTLSServer(t *testing.T, curves []tls.CurveID, minVer, maxVer uint16, h http.Handler) *inMemoryTLSServer {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "openrouter.test"},
		DNSNames:     []string{"openrouter.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	pl := newPipeListener()
	tlsCfg := &tls.Config{
		Certificates:     []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
		MinVersion:       minVer,
		MaxVersion:       maxVer,
		CurvePreferences: curves,
	}
	srv := &http.Server{Handler: h}
	go func() {
		_ = srv.Serve(tls.NewListener(pl, tlsCfg))
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = pl.Close()
	})

	return &inMemoryTLSServer{
		BaseURL:     "https://openrouter.test/api/v1",
		Pool:        pool,
		DialContext: pl.DialContext,
	}
}

func TestTLSPQCEnforcementBlocksBeforeSendingCredentials(t *testing.T) {
	var handlerHit atomic.Bool
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519}, // Classical TLS 1.3 only (no PQC)
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handlerHit.Store(true)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1,\"total_tokens\":6}}}\n\n")
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-secret-must-not-leak",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
		MaxRetries:  1,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "deepseek/deepseek-v4.1-flash",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotErr error
	for ev := range ch {
		if ev.Type == EventFailed {
			gotErr = ev.Err
		}
	}
	var downgrade *TLSDowngradeError
	if !errors.As(gotErr, &downgrade) {
		t.Fatalf("expected *TLSDowngradeError, got %v", gotErr)
	}
	if handlerHit.Load() {
		t.Fatal("HTTP handler was invoked despite TLS PQC failure — API key would have leaked!")
	}
	if downgrade.Observed.CurveID != tls.X25519 || downgrade.Observed.PQCVerified {
		t.Fatalf("unexpected observed TLS downgrade status: %+v", downgrade.Observed)
	}

	// After explicit user downgrade approval, the connection succeeds and records DowngradeApproved.
	client.SetTLSDowngradePolicy(TLSDowngradePolicy{AllowNonPQC: true})
	ch2, err := client.StreamResponse(context.Background(), Request{
		Model: "deepseek/deepseek-v4.1-flash",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	completed := false
	for ev := range ch2 {
		if ev.Type == EventCompleted {
			completed = true
		}
	}
	if !completed || !handlerHit.Load() {
		t.Fatal("expected request to succeed after explicit downgrade approval")
	}
	st := client.LastTLSStatus()
	if !st.DowngradeApproved || st.PQCVerified {
		t.Fatalf("unexpected TLS status after approval: %+v", st)
	}
}

func TestOpenRouterWireContractPQCStreamingAndHeaders(t *testing.T) {
	var (
		capturedHeaders http.Header
		capturedBody    map[string]any
		mu              sync.Mutex
	)

	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/responses" {
				t.Errorf("unexpected path: %s", r.URL.Path)
			}
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			capturedHeaders = r.Header.Clone()
			_ = json.Unmarshal(raw, &capturedBody)
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)

			chunks := []string{
				": OPENROUTER PROCESSING\n\n",
				`data: {"type":"response.reasoning_summary_text.delta","delta":"Thinking..."}` + "\n\n",
				`data: {"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","encrypted_content":"enc_xyz","summary":[{"type":"summary_text","text":"Thinking..."}]}}` + "\n\n",
				`data: {"type":"response.output_text.delta","delta":"Running shell."}` + "\n\n",
				`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Running shell."}]}}` + "\n\n",
				`data: {"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_42","name":"shell"}}` + "\n\n",
				`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"command\":\"echo hi\"}"}` + "\n\n",
				`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_42","name":"shell","arguments":"{\"command\":\"echo hi\"}"}}` + "\n\n",
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":1200,"output_tokens":55,"total_tokens":1255,"cost":0.0042,"input_tokens_details":{"cached_tokens":900,"cache_write_tokens":100},"output_tokens_details":{"reasoning_tokens":30}}}}` + "\n\n",
			}
			for _, c := range chunks {
				_, _ = io.WriteString(w, c)
				if flusher != nil {
					flusher.Flush()
				}
			}
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-or-valid",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
		IdleTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model:                     "deepseek/deepseek-v4.1-flash",
		Effort:                    "high",
		IncludeEncryptedReasoning: true,
		Input: []session.Item{
			{Kind: session.KindMessage, Role: session.RoleSystem, Parts: []session.ContentPart{{Kind: session.PartText, Text: "system"}}},
			{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hello"}}},
		},
		Tools: []ToolDefinition{{Name: "shell", Description: "run", Parameters: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var (
		gotText      strings.Builder
		gotReasoning strings.Builder
		items        []session.Item
		finalUsage   *Usage
	)
	for ev := range ch {
		switch ev.Type {
		case EventTextDelta:
			gotText.WriteString(ev.Delta)
		case EventReasoningDelta:
			gotReasoning.WriteString(ev.Delta)
		case EventItemDone:
			items = append(items, *ev.Item)
		case EventCompleted:
			finalUsage = ev.Usage
		case EventFailed:
			t.Fatalf("unexpected failure: %v", ev.Err)
		}
	}

	st := client.LastTLSStatus()
	if !st.PQCVerified || st.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("expected PQC X25519MLKEM768 verified, got %+v", st)
	}

	mu.Lock()
	defer mu.Unlock()
	if capturedHeaders.Get("Authorization") != "Bearer sk-or-valid" {
		t.Fatalf("unexpected Authorization header: %q", capturedHeaders.Get("Authorization"))
	}
	for _, forbidden := range []string{"HTTP-Referer", "X-Title", "X-OpenRouter-Title", "X-OpenRouter-Cache", "X-OpenRouter-Categories"} {
		if capturedHeaders.Get(forbidden) != "" {
			t.Fatalf("forbidden header %s was sent", forbidden)
		}
	}

	prov, _ := capturedBody["provider"].(map[string]any)
	if prov["zdr"] != true || prov["data_collection"] != "deny" || prov["allow_fallbacks"] != true || prov["require_parameters"] != false {
		t.Fatalf("unexpected provider routing block: %+v", prov)
	}
	cc, _ := capturedBody["cache_control"].(map[string]any)
	if cc["type"] != "ephemeral" {
		t.Fatalf("expected cache_control ephemeral, got %+v", cc)
	}
	rs, _ := capturedBody["reasoning"].(map[string]any)
	if rs["effort"] != "high" || rs["summary"] != "auto" {
		t.Fatalf("unexpected reasoning config: %+v", rs)
	}
	if _, hasStore := capturedBody["store"]; hasStore {
		t.Fatal("store must be omitted for OpenRouter stateless Responses")
	}

	if gotText.String() != "Running shell." || gotReasoning.String() != "Thinking..." {
		t.Fatalf("unexpected deltas: text=%q reasoning=%q", gotText.String(), gotReasoning.String())
	}
	if len(items) != 3 || items[0].EncryptedContent != "enc_xyz" || items[2].CallID != "call_42" {
		t.Fatalf("unexpected items: %+v", items)
	}
	if finalUsage == nil || finalUsage.InputTokens != 1200 || finalUsage.CachedTokens != 900 || finalUsage.CostUSD != 0.0042 {
		t.Fatalf("unexpected usage: %+v", finalUsage)
	}
}

func TestMultimodalToolOutputAutomaticFallback(t *testing.T) {
	var attempts atomic.Int32
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			raw, _ := io.ReadAll(r.Body)
			if n == 1 {
				if !strings.Contains(string(raw), `"type":"input_image"`) {
					t.Errorf("attempt 1 missing input_image")
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"type":"invalid_prompt","message":"multimodal tool output unsupported"}}`)
				return
			}
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			input, _ := body["input"].([]any)
			if len(input) < 2 {
				t.Errorf("expected fallback user message appended after function_call_output, got %d items", len(input))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":50,"output_tokens":5,"total_tokens":55}}}`+"\n\n")
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-test",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{
			{
				Kind:       session.KindToolResult,
				CallID:     "call_img",
				ToolName:   "view_attachment",
				OutputText: "Loaded image.png",
				Attachments: []session.ContentPart{
					{Kind: session.PartImage, MIMEType: "image/png", DataBase64: "AAAA", Filename: "image.png"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	completed := false
	for ev := range ch {
		if ev.Type == EventCompleted {
			completed = true
		}
		if ev.Type == EventFailed {
			t.Fatalf("unexpected failure: %v", ev.Err)
		}
	}
	if !completed || attempts.Load() != 2 {
		t.Fatalf("expected fallback completion on attempt 2, completed=%v attempts=%d", completed, attempts.Load())
	}
}

func TestProbeInputTokensRetryAndThinkingFallback(t *testing.T) {
	var attempts atomic.Int32
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			raw, _ := io.ReadAll(r.Body)
			// Probes stream like every other request, so a large context
			// never runs into the response-header timeout.
			if !strings.Contains(string(raw), `"stream":true`) {
				t.Errorf("probe %d did not stream: %s", n, raw)
			}
			if n == 1 {
				if !strings.Contains(string(raw), `"max_output_tokens":16`) {
					t.Errorf("expected initial probe max_output_tokens=16, got %s", string(raw))
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"thinking model requires min 1024 output tokens"}}`)
				return
			}
			if !strings.Contains(string(raw), `"max_output_tokens":1024`) || !strings.Contains(string(raw), `"effort":"minimal"`) {
				t.Errorf("expected the fallback probe to use max_output_tokens=1024 and effort minimal, got %s", raw)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":87420,"output_tokens":12,"total_tokens":87432,"cost":0.011}}}`+"\n\n")
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-test",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}

	usage, err := client.ProbeInputTokens(context.Background(), Request{
		Model:  "anthropic/claude-thinking",
		Effort: "high",
		Input:  []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "compacted"}}}},
	})
	if err != nil {
		t.Fatalf("ProbeInputTokens failed: %v", err)
	}
	if usage.InputTokens != 87420 || attempts.Load() != 2 {
		t.Fatalf("unexpected probe result: usage=%+v attempts=%d", usage, attempts.Load())
	}
}

func TestStreamFallbackWhenOutputItemDoneOmitted(t *testing.T) {
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// Provider streams text deltas and puts final items inside response.completed.response.output
			// without emitting separate response.output_item.done events.
			_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"Done!"}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done!"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`+"\n\n")
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-test",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var items []session.Item
	for ev := range ch {
		if ev.Type == EventItemDone && ev.Item != nil {
			items = append(items, *ev.Item)
		}
		if ev.Type == EventFailed {
			t.Fatalf("unexpected failure: %v", ev.Err)
		}
	}
	if len(items) != 1 || items[0].TextContent() != "Done!" {
		t.Fatalf("expected fallback item extracted from response.completed, got %+v", items)
	}
}

func TestTLS12DowngradeBlocksBeforeCredentialsAndAllowsExplicitApproval(t *testing.T) {
	var handlerHit atomic.Bool
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519},
		tls.VersionTLS12,
		tls.VersionTLS12, // TLS 1.2 only server
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handlerHit.Store(true)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}}`+"\n\n")
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-secret-tls12",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
		MaxRetries:  1,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for ev := range ch {
		if ev.Type == EventFailed {
			gotErr = ev.Err
		}
	}
	var downgrade *TLSDowngradeError
	if !errors.As(gotErr, &downgrade) {
		t.Fatalf("expected typed *TLSDowngradeError on TLS 1.2 peer, got %v", gotErr)
	}
	if handlerHit.Load() {
		t.Fatal("HTTP handler executed despite TLS 1.2 downgrade — credentials leaked!")
	}
	if downgrade.Observed.Version != tls.VersionTLS12 || downgrade.Observed.VersionName != "TLS 1.2" {
		t.Fatalf("unexpected observed TLS 1.2 status: %+v", downgrade.Observed)
	}

	// Approving AllowTLS12 must allow the connection cleanly.
	client.SetTLSDowngradePolicy(TLSDowngradePolicy{AllowNonPQC: true, AllowTLS12: true})
	ch2, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	completed := false
	for ev := range ch2 {
		if ev.Type == EventCompleted {
			completed = true
		}
		if ev.Type == EventFailed {
			t.Fatalf("unexpected failure after TLS 1.2 approval: %v", ev.Err)
		}
	}
	if !completed || !handlerHit.Load() {
		t.Fatal("expected completion after explicit TLS 1.2 approval")
	}
	st12 := client.LastTLSStatus()
	if st12.Version != tls.VersionTLS12 || st12.CurveID != tls.X25519 || st12.CurveName != "X25519" || !st12.DowngradeApproved {
		t.Fatalf("expected completed TLS 1.2 status to capture negotiated X25519 curve, got %+v", st12)
	}

	// Revoking downgrade policy must close pooled connections and block immediately.
	handlerHit.Store(false)
	client.SetTLSDowngradePolicy(TLSDowngradePolicy{})
	ch3, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var revokeErr error
	for ev := range ch3 {
		if ev.Type == EventFailed {
			revokeErr = ev.Err
		}
	}
	if !errors.As(revokeErr, &downgrade) || handlerHit.Load() {
		t.Fatalf("expected revoked policy to block fresh handshake without reusing pooled TLS 1.2 conn, err=%v hit=%v", revokeErr, handlerHit.Load())
	}
}

func TestStreamFallbackWhenReasoningDoneEmittedButMessageDoneOmitted(t *testing.T) {
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// Provider emits output_item.done for reasoning, then streams text without message output_item.done.
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","encrypted_content":"enc"}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"Partial fallback works."}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"output":[{"type":"reasoning","id":"rs_1","encrypted_content":"enc"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Partial fallback works."}]}],"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14}}}`+"\n\n")
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-test",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var items []session.Item
	for ev := range ch {
		if ev.Type == EventItemDone && ev.Item != nil {
			items = append(items, *ev.Item)
		}
	}
	if len(items) != 2 || items[0].Kind != session.KindReasoning || items[1].Kind != session.KindMessage || items[1].TextContent() != "Partial fallback works." {
		t.Fatalf("expected reasoning + fallback message without duplicates, got %+v", items)
	}
}

func TestParseStreamFailureNumericRetryableCode(t *testing.T) {
	err := parseStreamFailure(nil, json.RawMessage(`{"error":{"code":502,"message":"Provider returned error"}}`))
	if !err.Retryable || err.StatusCode != 502 {
		t.Fatalf("expected numeric 502 mid-stream error to be retryable, got %+v", err)
	}
}

func TestStreamFallbackPreservesMultipleMessagesAndInterleavedReasoning(t *testing.T) {
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.added","item":{"id":"fc_only_id","type":"function_call","name":"shell"}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.function_call_arguments.delta","item_id":"fc_only_id","delta":"{}"}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"output":[{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"First update."}]},{"id":"rs_2","type":"reasoning","encrypted_content":"enc_2"},{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Second update."}]},{"id":"fc_only_id","type":"function_call","name":"shell","arguments":"{}"}],"usage":{"input_tokens":12,"output_tokens":8,"total_tokens":20}}}`+"\n\n")
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-test",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var items []session.Item
	var deltaCallID, deltaTool string
	for ev := range ch {
		if ev.Type == EventToolCallDelta {
			deltaCallID = ev.CallID
			deltaTool = ev.ToolName
		}
		if ev.Type == EventItemDone && ev.Item != nil {
			items = append(items, *ev.Item)
		}
	}
	if deltaCallID != "fc_only_id" || deltaTool != "shell" {
		t.Fatalf("expected delta call_id/tool fallback to item id, got call_id=%q tool=%q", deltaCallID, deltaTool)
	}
	if len(items) != 4 || items[0].TextContent() != "First update." || items[1].Kind != session.KindReasoning || items[2].TextContent() != "Second update." || items[3].CallID != "fc_only_id" {
		t.Fatalf("expected all 4 output items preserved in fallback, got %+v", items)
	}
}

func TestBaseURLValidationAndRedirectRefusal(t *testing.T) {
	badURLs := []string{
		"",
		"http://openrouter.ai/api/v1",
		"https://user:pass@openrouter.ai/api/v1",
		"https://openrouter.ai/api/v1?foo=bar",
		"https://openrouter.ai/api/v1#frag",
	}
	for _, u := range badURLs {
		if _, err := NewOpenRouterClient(Options{BaseURL: u, APIKey: "sk-test"}); err == nil {
			t.Fatalf("expected invalid BaseURL %q to be rejected", u)
		}
	}

	var redirectFollowed atomic.Bool
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				redirectFollowed.Store(true)
				w.WriteHeader(http.StatusOK)
				return
			}
			// Attempt 307 redirect downgrading to http:// on the same host.
			w.Header().Set("Location", "http://openrouter.test/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-secret-no-redirect",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
		MaxRetries:  -1,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for ev := range ch {
		if ev.Type == EventFailed {
			gotErr = ev.Err
		}
	}
	if gotErr == nil || redirectFollowed.Load() {
		t.Fatalf("expected HTTP redirect to be refused without following, err=%v followed=%v", gotErr, redirectFollowed.Load())
	}
}

func TestReadSSEFramingBOMStandaloneCRIdleTimeoutAndUncommittedEOF(t *testing.T) {
	// 1. BOM + standalone \r\r dispatch while pipe stays open + uncommitted EOF discard.
	pr, pw := io.Pipe()
	msgCh := make(chan sseMessage, 4)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- readSSE(context.Background(), pr, 80*time.Millisecond, func(msg sseMessage) error {
			// Hold callback longer than idleTimeout to verify consumer backpressure does not trip idle read timeout.
			time.Sleep(110 * time.Millisecond)
			msgCh <- msg
			return nil
		})
	}()

	// Leading UTF-8 BOM + standalone \r\r frame while keeping pipe open.
	_, _ = io.WriteString(pw, "\xEF\xBB\xBFevent: custom\rdata: line1\rdata\rdata: line3\r\r")
	select {
	case m := <-msgCh:
		if m.Event != "custom" || m.Data != "line1\n\nline3" {
			t.Fatalf("unexpected BOM/CR SSE message: %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("standalone \\r\\r SSE event did not dispatch immediately while stream stayed open")
	}

	// Uncommitted partial line at EOF (no blank line) must be discarded.
	_, _ = io.WriteString(pw, "data: partial_without_blank_line\n")
	_ = pw.Close()
	if err := <-doneCh; err != nil {
		t.Fatalf("unexpected readSSE error on clean EOF: %v", err)
	}
	if len(msgCh) != 0 {
		t.Fatalf("expected uncommitted trailing SSE frame to be discarded at EOF, got %d extra messages", len(msgCh))
	}

	// 2. Stalled stream must trigger errStreamIdleTimeout promptly.
	pr2, pw2 := io.Pipe()
	defer pw2.Close()
	err2 := readSSE(context.Background(), pr2, 40*time.Millisecond, func(sseMessage) error { return nil })
	if !errors.Is(err2, errStreamIdleTimeout) {
		t.Fatalf("expected errStreamIdleTimeout on stalled stream, got %v", err2)
	}
}

func TestNoDuplicateItemsWhenDoneOmitsIDAndCompletedIncludesIDAndEmptyCallID(t *testing.T) {
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.SecP256r1MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// output_item.done omits "id" and "call_id", while response.completed populates canonical IDs on reasoning/message and leaves tool call IDs empty.
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"enc_1","summary":[{"type":"summary_text","text":"Plan"}]}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello once."}]}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","name":"shell","arguments":"{\"command\":\"pwd\"}"}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"output":[{"id":"rs_99","type":"reasoning","encrypted_content":"enc_1","summary":[{"type":"summary_text","text":"Plan"}]},{"id":"msg_99","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello once."}]},{"type":"function_call","name":"shell","arguments":"{\"command\":\"pwd\"}"}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`+"\n\n")
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-test",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var items []session.Item
	for ev := range ch {
		if ev.Type == EventItemDone && ev.Item != nil {
			items = append(items, *ev.Item)
		}
		if ev.Type == EventFailed {
			t.Fatalf("unexpected failure: %v", ev.Err)
		}
	}
	if len(items) != 3 {
		t.Fatalf("expected exactly 3 deduplicated items (reasoning, message, tool_call), got %d: %+v", len(items), items)
	}
	if items[2].Kind != session.KindToolCall || strings.TrimSpace(items[2].CallID) == "" {
		t.Fatalf("expected non-empty synthesized CallID on ID-less function_call, got %+v", items[2])
	}
	if !client.LastTLSStatus().PQCVerified || client.LastTLSStatus().CurveID != tls.SecP256r1MLKEM768 {
		t.Fatalf("expected SecP256r1MLKEM768 PQC verified, got %+v", client.LastTLSStatus())
	}
}

func TestRoleSpoofingBlockedRefusalParsedFlatSSEErrorRetriedAndOpenStreamStopsAtCompleted(t *testing.T) {
	var attempts atomic.Int32
	handlerRelease := make(chan struct{})
	defer close(handlerRelease)

	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			if n == 1 {
				// Flat Responses API SSE error payload with string code="rate_limit_exceeded".
				_, _ = io.WriteString(w, `event: error`+"\n"+`data: {"type":"error","code":"rate_limit_exceeded","message":"Upstream rate limited"}`+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
				return
			}
			// Upstream attempts to spoof role="user" and returns a refusal block, then keeps TCP stream open!
			_, _ = io.WriteString(w, `data: {"type":"response.refusal.delta","delta":"Cannot comply."}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"message","role":"user","content":[{"type":"refusal","refusal":"Cannot comply."}]}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":8,"output_tokens":3,"total_tokens":11}}}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			<-handlerRelease
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-test",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
		IdleTimeout: 120 * time.Millisecond,
		MaxRetries:  2,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := client.StreamResponse(context.Background(), Request{
		Model: "test/model",
		Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var (
		sawRetry    bool
		retryErrMsg string
		items       []session.Item
		completed   bool
	)
	for ev := range ch {
		switch ev.Type {
		case EventRetrying:
			sawRetry = true
			if ev.Err != nil {
				retryErrMsg = ev.Err.Error()
			}
		case EventItemDone:
			if ev.Item != nil {
				items = append(items, *ev.Item)
			}
		case EventCompleted:
			completed = true
		case EventFailed:
			t.Fatalf("unexpected EventFailed after response.completed: %v", ev.Err)
		}
	}
	if !sawRetry || !strings.Contains(retryErrMsg, "Upstream rate limited") {
		t.Fatalf("expected flat SSE error to preserve message and trigger retry, sawRetry=%v err=%q", sawRetry, retryErrMsg)
	}
	if !completed || len(items) != 1 {
		t.Fatalf("expected stream to stop cleanly at response.completed, completed=%v items=%+v", completed, items)
	}
	if items[0].Role != session.RoleAssistant {
		t.Fatalf("expected spoofed upstream role='user' to be forced to RoleAssistant, got %q", items[0].Role)
	}
	if items[0].TextContent() != "Cannot comply." {
		t.Fatalf("expected refusal block text preserved, got %q", items[0].TextContent())
	}
}

func TestParallelMultimodalFallbackKeepsToolOutputsContiguousAndStatelessReasoning(t *testing.T) {
	items := []session.Item{
		{Kind: session.KindReasoning, ReasoningID: "rs_unenc", Summary: []string{"plain thought"}}, // unencrypted -> must be omitted
		{Kind: session.KindReasoning, ReasoningID: "rs_enc", EncryptedContent: "blob_enc"},         // encrypted with empty summary -> must include "summary":[]
		{Kind: session.KindToolCall, CallID: "call_1", ToolName: "view_attachment", Arguments: `{"path":"doc.pdf"}`},
		{Kind: session.KindToolCall, CallID: "call_2", ToolName: "shell", Arguments: `{"command":"ls"}`},
		{
			Kind:       session.KindToolResult,
			CallID:     "call_1",
			ToolName:   "view_attachment",
			OutputText: "Loaded doc.pdf",
			Attachments: []session.ContentPart{
				{Kind: session.PartFile, MIMEType: "application/pdf", DataBase64: "JVBERi0="}, // empty Filename -> must default to "attachment.pdf"
			},
		},
		{
			Kind:       session.KindToolResult,
			CallID:     "call_2",
			ToolName:   "shell",
			OutputText: "exit_code: 0",
		},
	}

	encoded, hasMM, err := encodeInputItems(items, true)
	if err != nil {
		t.Fatalf("encodeInputItems failed: %v", err)
	}
	if !hasMM {
		t.Fatal("expected hasMultimodalToolOut=true")
	}
	// Expected order:
	// 0: reasoning (rs_enc only; rs_unenc omitted)
	// 1: function_call (call_1)
	// 2: function_call (call_2)
	// 3: function_call_output (call_1)
	// 4: function_call_output (call_2)  <-- contiguous! NOT split by user message!
	// 5: message (role=user, with input_file filename="attachment.pdf")
	if len(encoded) != 6 {
		t.Fatalf("expected 6 encoded wire items, got %d", len(encoded))
	}
	var types []string
	for _, raw := range encoded {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		types = append(types, fmt.Sprint(m["type"]))
	}
	wantTypes := []string{"reasoning", "function_call", "function_call", "function_call_output", "function_call_output", "message"}
	if strings.Join(types, ",") != strings.Join(wantTypes, ",") {
		t.Fatalf("expected contiguous parallel tool outputs %v, got %v", wantTypes, types)
	}
	if !strings.Contains(string(encoded[0]), `"summary":[]`) {
		t.Fatalf("expected empty summary array on encrypted reasoning item, got %s", string(encoded[0]))
	}
	if !strings.Contains(string(encoded[5]), `"filename":"attachment.pdf"`) {
		t.Fatalf("expected default filename attachment.pdf on input_file, got %s", string(encoded[5]))
	}
}

func TestContextCancelReliablyDeliversEventFailed(t *testing.T) {
	srv := newInMemoryTLSServer(
		t,
		[]tls.CurveID{tls.X25519MLKEM768},
		tls.VersionTLS13,
		tls.VersionTLS13,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"partial"}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		}),
	)

	client, err := NewOpenRouterClient(Options{
		BaseURL:     srv.BaseURL,
		APIKey:      "sk-test",
		RootCAs:     srv.Pool,
		DialContext: srv.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 10; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := client.StreamResponse(ctx, Request{
			Model: "test/model",
			Input: []session.Item{{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: "hi"}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		gotFailed := false
		for ev := range ch {
			if ev.Type == EventTextDelta {
				cancel()
			}
			if ev.Type == EventFailed {
				gotFailed = true
			}
		}
		cancel()
		if !gotFailed {
			t.Fatalf("iteration %d: expected EventFailed on mid-stream context cancellation, but channel closed without EventFailed", i)
		}
	}
}

func TestBuildResponsesPayloadEncodesMaxReasoningEffort(t *testing.T) {
	raw, _, err := buildResponsesPayload(Request{
		Model:  "anthropic/claude-opus-4.6",
		Effort: "max",
		Input: []session.Item{{
			Kind:  session.KindMessage,
			Role:  session.RoleUser,
			Parts: []session.ContentPart{{Kind: session.PartText, Text: "ping"}},
		}},
	}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	reasoning, _ := decoded["reasoning"].(map[string]any)
	if reasoning["effort"] != "max" || reasoning["summary"] != "auto" {
		t.Fatalf("expected reasoning={effort:max, summary:auto}, got %#v", decoded["reasoning"])
	}
}
