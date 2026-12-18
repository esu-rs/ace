package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/esu-rs/ace/internal/session"
)

const (
	defaultIdleTimeout    = 90 * time.Second
	defaultDialTimeout    = 15 * time.Second
	defaultMaxRetries     = 4
	defaultBaseBackoff    = 750 * time.Millisecond
	defaultMaxBackoff     = 12 * time.Second
	maxProbeResponseBytes = 4 * 1024 * 1024
	maxRawErrorMsgBytes   = 1024
)

var errSSEStop = errors.New("sse terminal event processed")

// Options configures OpenRouterClient.
type Options struct {
	BaseURL       string
	APIKey        string
	IdleTimeout   time.Duration
	MaxRetries    int // 0 uses default (4); < 0 disables retries (0 retries)
	BaseBackoff   time.Duration
	RootCAs       *x509.CertPool // optional; primarily for TLS tests
	DialContext   func(ctx context.Context, network, addr string) (net.Conn, error)
	OnTLSVerified func(TLSStatus)
}

// OpenRouterClient implements Client against OpenRouter's stateless
// POST /api/v1/responses endpoint with strict TLS 1.3 + PQC enforcement and
// hardcoded ZDR / privacy defaults.
type OpenRouterClient struct {
	baseURL     string
	targetHost  string
	apiKey      string
	idleTimeout time.Duration
	maxRetries  int
	baseBackoff time.Duration
	tlsGuard    *tlsPolicyGuard
	rootCAs     *x509.CertPool
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	streamSeq   atomic.Uint64

	httpMu     sync.RWMutex
	httpClient *http.Client
}

// NewOpenRouterClient constructs a new stateless OpenRouter Responses client.
func NewOpenRouterClient(opts Options) (*OpenRouterClient, error) {
	base := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if base == "" {
		return nil, errors.New("provider base URL must not be empty")
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("invalid provider base URL %q: %w", base, err)
	}
	if !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("provider base URL %q must use https:// with a valid host", base)
	}
	if u.User != nil {
		return nil, errors.New("provider base URL must not embed credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("provider base URL must not contain query parameters or fragments")
	}
	if strings.TrimSpace(opts.APIKey) == "" {
		return nil, errors.New("provider API key must not be empty")
	}
	idle := opts.IdleTimeout
	if idle <= 0 {
		idle = defaultIdleTimeout
	}
	maxRetries := opts.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	if opts.MaxRetries == 0 {
		maxRetries = defaultMaxRetries
	}
	backoff := opts.BaseBackoff
	if backoff <= 0 {
		backoff = defaultBaseBackoff
	}

	guard := &tlsPolicyGuard{onVerified: opts.OnTLSVerified}
	c := &OpenRouterClient{
		baseURL:     base,
		targetHost:  u.Hostname(),
		apiKey:      opts.APIKey,
		idleTimeout: idle,
		maxRetries:  maxRetries,
		baseBackoff: backoff,
		tlsGuard:    guard,
		rootCAs:     opts.RootCAs,
		dialContext: opts.DialContext,
	}
	c.rebuildHTTPClient()
	return c, nil
}

func (c *OpenRouterClient) rebuildHTTPClient() {
	dialFn := c.dialContext
	if dialFn == nil {
		dialFn = (&net.Dialer{
			Timeout:   defaultDialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialFn,
		TLSClientConfig:       c.tlsGuard.buildTLSConfig(c.rootCAs, c.targetHost),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: c.idleTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
	c.httpMu.Lock()
	old := c.httpClient
	c.httpClient = &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errRedirectRefused
		},
	}
	c.httpMu.Unlock()
	if old != nil {
		if oldTr, ok := old.Transport.(*http.Transport); ok {
			oldTr.CloseIdleConnections()
		}
	}
}

func (c *OpenRouterClient) client() *http.Client {
	c.httpMu.RLock()
	defer c.httpMu.RUnlock()
	return c.httpClient
}

// SetTLSDowngradePolicy updates explicit user downgrade approval and rebuilds
// the transport so fresh handshakes honor the updated policy.
func (c *OpenRouterClient) SetTLSDowngradePolicy(policy TLSDowngradePolicy) {
	c.tlsGuard.setPolicy(policy)
	c.rebuildHTTPClient()
}

// LastTLSStatus returns the most recently verified TLS connection state.
func (c *OpenRouterClient) LastTLSStatus() TLSStatus {
	return c.tlsGuard.last()
}

// --- Hardcoded OpenRouter wire payload types ---

type openRouterProviderCfg struct {
	ZDR               bool   `json:"zdr"`
	DataCollection    string `json:"data_collection"`
	AllowFallbacks    bool   `json:"allow_fallbacks"`
	RequireParameters bool   `json:"require_parameters"`
}

type openRouterCacheControl struct {
	Type string `json:"type"`
}

type openRouterReasoningCfg struct {
	Effort  string `json:"effort"`
	Summary string `json:"summary,omitempty"`
}

type openRouterTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      bool            `json:"strict,omitempty"`
}

type openRouterTextCfg struct {
	Format *openRouterTextFormat `json:"format,omitempty"`
}

type openRouterTextFormat struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema"`
	Strict      bool            `json:"strict"`
}

type responsesRequestBody struct {
	Model             string                  `json:"model"`
	Input             []json.RawMessage       `json:"input"`
	Stream            bool                    `json:"stream"`
	Provider          openRouterProviderCfg   `json:"provider"`
	CacheControl      *openRouterCacheControl `json:"cache_control,omitempty"`
	Include           []string                `json:"include,omitempty"`
	Reasoning         *openRouterReasoningCfg `json:"reasoning,omitempty"`
	Tools             []openRouterTool        `json:"tools,omitempty"`
	ToolChoice        string                  `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool                   `json:"parallel_tool_calls,omitempty"`
	Text              *openRouterTextCfg      `json:"text,omitempty"`
	MaxOutputTokens   int                     `json:"max_output_tokens,omitempty"`
}

func buildResponsesPayload(req Request, stream bool, fallbackMultimodalToolOutput bool) ([]byte, bool, error) {
	inputItems, hasMultimodalToolOut, err := encodeInputItems(req.Input, fallbackMultimodalToolOutput)
	if err != nil {
		return nil, false, err
	}

	body := responsesRequestBody{
		Model:  req.Model,
		Input:  inputItems,
		Stream: stream,
		// Non-negotiable hardcoded OpenRouter privacy and routing flags.
		Provider: openRouterProviderCfg{
			ZDR:               true,
			DataCollection:    "deny",
			AllowFallbacks:    true,
			RequireParameters: false,
		},
		CacheControl: &openRouterCacheControl{Type: "ephemeral"},
	}

	if req.IncludeEncryptedReasoning {
		body.Include = []string{"reasoning.encrypted_content"}
	}
	if eff := strings.TrimSpace(req.Effort); eff != "" {
		rc := &openRouterReasoningCfg{Effort: eff}
		if eff != "none" {
			rc.Summary = "auto"
		}
		body.Reasoning = rc
	}
	if !req.DisableTools && len(req.Tools) > 0 {
		tools := make([]openRouterTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if len(bytes.TrimSpace(params)) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, openRouterTool{
				Type:        "function",
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
				Strict:      t.Strict,
			})
		}
		body.Tools = tools
		choice := strings.TrimSpace(req.ToolChoice)
		if choice == "" {
			choice = "auto"
		}
		body.ToolChoice = choice
		ptc := true
		body.ParallelToolCalls = &ptc
	}
	if req.JSONSchema != nil {
		body.Text = &openRouterTextCfg{
			Format: &openRouterTextFormat{
				Type:        "json_schema",
				Name:        req.JSONSchema.Name,
				Description: req.JSONSchema.Description,
				Schema:      req.JSONSchema.Schema,
				Strict:      req.JSONSchema.Strict,
			},
		}
	}
	if req.MaxOutputTokens > 0 {
		body.MaxOutputTokens = req.MaxOutputTokens
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, false, fmt.Errorf("marshal responses request: %w", err)
	}
	return raw, hasMultimodalToolOut, nil
}

func encodeInputItems(items []session.Item, fallbackMultimodalToolOutput bool) ([]json.RawMessage, bool, error) {
	out := make([]json.RawMessage, 0, len(items))
	hasMultimodalToolOut := false
	var pendingFallbackUserParts []map[string]any

	flushPendingFallback := func() error {
		if len(pendingFallbackUserParts) == 0 {
			return nil
		}
		rawUser, err := json.Marshal(map[string]any{
			"type":    "message",
			"role":    string(session.RoleUser),
			"content": pendingFallbackUserParts,
		})
		if err != nil {
			return err
		}
		out = append(out, rawUser)
		pendingFallbackUserParts = nil
		return nil
	}

	for _, it := range items {
		if it.Kind != session.KindToolResult {
			if err := flushPendingFallback(); err != nil {
				return nil, false, err
			}
		}

		switch it.Kind {
		case session.KindMessage:
			raw, err := encodeMessageItem(it)
			if err != nil {
				return nil, false, err
			}
			out = append(out, raw)

		case session.KindReasoning:
			raw, err := encodeReasoningItem(it)
			if err != nil {
				return nil, false, err
			}
			if len(raw) > 0 {
				out = append(out, raw)
			}

		case session.KindToolCall:
			args := it.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			raw, err := json.Marshal(map[string]any{
				"type":      "function_call",
				"call_id":   it.CallID,
				"name":      it.ToolName,
				"arguments": args,
			})
			if err != nil {
				return nil, false, err
			}
			out = append(out, raw)

		case session.KindToolResult:
			if len(it.Attachments) == 0 {
				raw, err := json.Marshal(map[string]any{
					"type":    "function_call_output",
					"call_id": it.CallID,
					"output":  it.OutputText,
				})
				if err != nil {
					return nil, false, err
				}
				out = append(out, raw)
				continue
			}

			hasMultimodalToolOut = true
			if !fallbackMultimodalToolOutput {
				parts := make([]map[string]any, 0, len(it.Attachments)+1)
				if it.OutputText != "" {
					parts = append(parts, map[string]any{
						"type": "input_text",
						"text": it.OutputText,
					})
				}
				for _, att := range it.Attachments {
					parts = append(parts, encodeAttachmentPart(att))
				}
				raw, err := json.Marshal(map[string]any{
					"type":    "function_call_output",
					"call_id": it.CallID,
					"output":  parts,
				})
				if err != nil {
					return nil, false, err
				}
				out = append(out, raw)
			} else {
				// Fallback for upstream providers that reject multimodal arrays inside
				// function_call_output: send text in function_call_output and flush all
				// attachments immediately after the contiguous function_call_output batch
				// so parallel tool results are never split by an interleaved user turn.
				note := it.OutputText
				if note != "" {
					note += "\n"
				}
				note += "[Attachment(s) provided in the immediately following user message.]"
				rawTool, err := json.Marshal(map[string]any{
					"type":    "function_call_output",
					"call_id": it.CallID,
					"output":  note,
				})
				if err != nil {
					return nil, false, err
				}
				out = append(out, rawTool)

				pendingFallbackUserParts = append(pendingFallbackUserParts, map[string]any{
					"type": "input_text",
					"text": fmt.Sprintf("[Attachment(s) returned by tool call %s]", it.CallID),
				})
				for _, att := range it.Attachments {
					pendingFallbackUserParts = append(pendingFallbackUserParts, encodeAttachmentPart(att))
				}
			}

		default:
			return nil, false, fmt.Errorf("unsupported session item kind %q", it.Kind)
		}
	}
	if err := flushPendingFallback(); err != nil {
		return nil, false, err
	}
	return out, hasMultimodalToolOut, nil
}

func encodeMessageItem(it session.Item) (json.RawMessage, error) {
	role := it.Role
	if role != session.RoleSystem && role != session.RoleUser && role != session.RoleAssistant {
		return nil, fmt.Errorf("unsupported message role %q (only system, user, assistant permitted)", role)
	}
	if len(it.Parts) == 0 {
		msg := map[string]any{
			"type":    "message",
			"role":    string(role),
			"content": "",
		}
		if role == session.RoleAssistant && it.Phase != "" {
			msg["phase"] = it.Phase
		}
		return json.Marshal(msg)
	}
	if len(it.Parts) == 1 && it.Parts[0].Kind == session.PartText {
		msg := map[string]any{
			"type":    "message",
			"role":    string(role),
			"content": it.Parts[0].Text,
		}
		if role == session.RoleAssistant && it.Phase != "" {
			msg["phase"] = it.Phase
		}
		return json.Marshal(msg)
	}

	textType := "input_text"
	if role == session.RoleAssistant {
		textType = "output_text"
	}
	parts := make([]map[string]any, 0, len(it.Parts))
	for _, p := range it.Parts {
		if p.Kind == session.PartText {
			parts = append(parts, map[string]any{
				"type": textType,
				"text": p.Text,
			})
		} else {
			parts = append(parts, encodeAttachmentPart(p))
		}
	}
	msg := map[string]any{
		"type":    "message",
		"role":    string(role),
		"content": parts,
	}
	if role == session.RoleAssistant && it.Phase != "" {
		msg["phase"] = it.Phase
	}
	return json.Marshal(msg)
}

func encodeAttachmentPart(p session.ContentPart) map[string]any {
	mime := strings.TrimSpace(p.MIMEType)
	if semi := strings.IndexByte(mime, ';'); semi >= 0 {
		mime = strings.TrimSpace(mime[:semi])
	}
	if mime == "" {
		if p.Kind == session.PartImage {
			mime = "image/png"
		} else {
			mime = "application/octet-stream"
		}
	}
	dataURI := fmt.Sprintf("data:%s;base64,%s", mime, p.DataBase64)
	if p.Kind == session.PartImage {
		obj := map[string]any{
			"type":      "input_image",
			"image_url": dataURI,
		}
		if p.Detail != "" {
			obj["detail"] = p.Detail
		}
		return obj
	}
	filename := strings.TrimSpace(p.Filename)
	if filename == "" {
		if strings.EqualFold(mime, "application/pdf") {
			filename = "attachment.pdf"
		} else {
			filename = "attachment.bin"
		}
	}
	return map[string]any{
		"type":      "input_file",
		"file_data": dataURI,
		"filename":  filename,
	}
}

func encodeReasoningItem(it session.Item) (json.RawMessage, error) {
	// Under stateless ZDR Responses, replaying an unencrypted reasoning item ID
	// triggers HTTP 400 ("Item 'rs_...' of type 'reasoning' was not found").
	if strings.TrimSpace(it.EncryptedContent) == "" {
		return nil, nil
	}
	if len(it.RawItem) > 0 {
		var m map[string]any
		if json.Unmarshal(it.RawItem, &m) == nil && m != nil {
			if _, hasSummary := m["summary"]; !hasSummary || m["summary"] == nil {
				m["summary"] = []any{}
				return json.Marshal(m)
			}
		}
		return it.RawItem, nil
	}
	summaries := make([]map[string]any, 0, len(it.Summary))
	for _, s := range it.Summary {
		summaries = append(summaries, map[string]any{
			"type": "summary_text",
			"text": s,
		})
	}
	obj := map[string]any{
		"type":              "reasoning",
		"encrypted_content": it.EncryptedContent,
		"summary":           summaries,
	}
	if it.ReasoningID != "" {
		obj["id"] = it.ReasoningID
	}
	if it.ReasoningText != "" {
		obj["content"] = []map[string]any{
			{"type": "reasoning_text", "text": it.ReasoningText},
		}
	}
	return json.Marshal(obj)
}

// StreamResponse executes a stateless streaming Responses call with bounded
// retries on transient failures and automatic multimodal tool-output fallback.
func (c *OpenRouterClient) StreamResponse(ctx context.Context, req Request) (<-chan StreamEvent, error) {
	payload, hasMultimodalToolOut, err := buildResponsesPayload(req, true, false)
	if err != nil {
		return nil, err
	}

	ch := make(chan StreamEvent, 64)
	go func() {
		defer close(ch)

		useFallback := false
		curPayload := payload

		for attempt := 0; ; attempt++ {
			completed, retryableErr, tryMultimodalFallback := c.runSingleStream(ctx, curPayload, hasMultimodalToolOut && !useFallback, ch)
			if completed {
				return
			}
			if tryMultimodalFallback && !useFallback {
				fbPayload, _, fbErr := buildResponsesPayload(req, true, true)
				if fbErr == nil {
					useFallback = true
					curPayload = fbPayload
					attempt = -1
					continue
				}
				errToReport := retryableErr
				if errToReport == nil {
					errToReport = fbErr
				}
				sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: errToReport})
				return
			}
			if retryableErr == nil {
				return
			}

			// Never retry TLS downgrade errors or context cancellations.
			var tlsErr *TLSDowngradeError
			if errors.As(retryableErr, &tlsErr) || ctx.Err() != nil {
				sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: retryableErr})
				return
			}

			if attempt >= c.maxRetries {
				sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: retryableErr})
				return
			}

			wait := c.computeBackoff(attempt, retryableErr)
			sendEvent(ctx, ch, StreamEvent{
				Type:       EventRetrying,
				Attempt:    attempt + 1,
				RetryAfter: wait,
				Err:        retryableErr,
			})
			if !sleepCtx(ctx, wait) {
				sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: ctx.Err()})
				return
			}
		}
	}()

	return ch, nil
}

// errRedirectRefused is returned for any HTTP redirect from the provider.
var errRedirectRefused = errors.New("provider client refuses HTTP redirects")

// isPermanentTransportError reports transport failures that retrying cannot
// fix: a refused redirect, a certificate that fails verification, or a
// request the HTTP client rejects as malformed (such as an invalid header).
func isPermanentTransportError(err error) bool {
	if errors.Is(err, errRedirectRefused) {
		return true
	}
	var (
		unknownAuth x509.UnknownAuthorityError
		certInvalid x509.CertificateInvalidError
		hostname    x509.HostnameError
		verifyErr   *tls.CertificateVerificationError
	)
	if errors.As(err, &unknownAuth) || errors.As(err, &certInvalid) || errors.As(err, &hostname) || errors.As(err, &verifyErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "invalid header field") || strings.Contains(msg, "unsupported protocol scheme")
}

func syntheticCallID(streamID uint64, idx int) string {
	return fmt.Sprintf("call_auto_%d_%d", streamID, idx)
}

func isContextLengthError(apiErr *APIError) bool {
	if apiErr == nil || apiErr.Retryable {
		return false
	}
	switch apiErr.StatusCode {
	case 0, http.StatusOK, http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
	default:
		return false
	}
	if apiErr.StatusCode == http.StatusRequestEntityTooLarge {
		return true
	}
	combined := strings.ToLower(apiErr.ErrorType + " " + apiErr.ErrorCode + " " + apiErr.Message + " " + apiErr.UpstreamRaw)
	for _, marker := range []string{
		"context_length",                       // OpenAI-style code: context_length_exceeded
		"maximum context length",               // OpenRouter/OpenAI message text
		"context window",                       // "exceeds the context window"
		"prompt is too long",                   // Anthropic message text
		"input is too long",                    // Bedrock/Anthropic message text
		"too many tokens",                      // Generic/upstream token overflow text
		"exceeds the maximum number of tokens", // Gemini message text
		"maximum token limit",                  // Upstream token limit text
		"token count exceeds",                  // Gemini/Vertex message text
		"request_too_large",                    // Anthropic/OpenRouter oversized request type
		"payload too large",                    // HTTP 413-style upstream text
	} {
		if strings.Contains(combined, marker) {
			return true
		}
	}
	return false
}

// IsContextLengthError reports whether err (or an error it wraps) is the
// provider rejecting a request because its input exceeds the model's
// context window.
func IsContextLengthError(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && isContextLengthError(apiErr)
}

func (c *OpenRouterClient) runSingleStream(
	ctx context.Context,
	payload []byte,
	canMultimodalFallback bool,
	ch chan<- StreamEvent,
) (completed bool, retryErr error, triggerFallback bool) {
	streamID := c.streamSeq.Add(1)
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+"/responses", bytes.NewReader(payload))
	if err != nil {
		sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: fmt.Errorf("build request: %w", err)})
		return true, nil, false
	}
	// Strictly minimal OpSec headers (no HTTP-Referer, X-Title, or X-OpenRouter-Cache).
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := c.client().Do(httpReq)
	if err != nil {
		var tlsErr *TLSDowngradeError
		if errors.As(err, &tlsErr) {
			return false, tlsErr, false
		}
		if ctx.Err() != nil {
			sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: ctx.Err()})
			return true, nil, false
		}
		if isPermanentTransportError(err) {
			sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: fmt.Errorf("request transport failure (not retried): %w", err)})
			return true, nil, false
		}
		return false, fmt.Errorf("request transport failure: %w", err), false
	}
	defer resp.Body.Close()
	c.tlsGuard.recordCompletedHandshake(resp.TLS, c.targetHost)

	if resp.StatusCode != http.StatusOK {
		// The error body gets the same idle timeout as a stream, so a server
		// that sends an error status and then stalls cannot hang the turn.
		ir, stopIdle := newIdleTimeoutReader(ctx, resp.Body, c.idleTimeout, cancelReq)
		apiErr := parseHTTPErrorFrom(resp.StatusCode, resp.Header, ir)
		stopIdle()
		if ctx.Err() != nil {
			sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: ctx.Err()})
			return true, nil, false
		}
		if resp.StatusCode == http.StatusBadRequest && canMultimodalFallback && !isContextLengthError(apiErr) {
			return false, apiErr, true
		}
		if apiErr.Retryable {
			return false, apiErr, false
		}
		sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: apiErr})
		return true, nil, false
	}

	var (
		gotTerminal           bool
		emittedAny            bool
		nextAddedIdx          int
		nextDoneIdx           int
		emittedMsgCount       int
		emittedReasoningCount int
		emittedToolCount      int
		emittedIndices        = make(map[int]bool)
		emittedItemIDs        = make(map[string]bool)
		emittedCallIDs        = make(map[string]bool)
		accumText             strings.Builder
		callNames             = make(map[string]string) // call_id -> tool name
		itemCallIDs           = make(map[string]string) // item_id -> call_id
		indexCallIDs          = make(map[int]string)    // output_index -> call_id
	)

	emitTerminalFallbacks := func(respRaw json.RawMessage) {
		var env struct {
			Output []json.RawMessage `json:"output"`
		}
		if len(respRaw) > 0 && json.Unmarshal(respRaw, &env) == nil && len(env.Output) > 0 {
			type parsedCandidate struct {
				idx     int
				item    session.Item
				itemID  string
				matched bool
			}
			candidates := make([]parsedCandidate, 0, len(env.Output))
			var matchedMsgs, matchedReasonings, matchedTools int

			for idx, rawItem := range env.Output {
				fbCID := indexCallIDs[idx]
				if fbCID == "" {
					fbCID = syntheticCallID(streamID, idx)
				}
				item, ok := parseOutputItemWithFallback(rawItem, fbCID)
				if !ok {
					continue
				}
				itemID := extractRawItemID(rawItem)
				matched := emittedIndices[idx] ||
					(itemID != "" && emittedItemIDs[itemID]) ||
					(item.Kind == session.KindToolCall && item.CallID != "" && emittedCallIDs[item.CallID])
				if matched {
					switch item.Kind {
					case session.KindMessage:
						matchedMsgs++
					case session.KindReasoning:
						matchedReasonings++
					case session.KindToolCall:
						matchedTools++
					}
				}
				candidates = append(candidates, parsedCandidate{
					idx:     idx,
					item:    item,
					itemID:  itemID,
					matched: matched,
				})
			}

			unmatchedMsgs := emittedMsgCount - matchedMsgs
			if unmatchedMsgs < 0 {
				unmatchedMsgs = 0
			}
			unmatchedReasonings := emittedReasoningCount - matchedReasonings
			if unmatchedReasonings < 0 {
				unmatchedReasonings = 0
			}
			unmatchedTools := emittedToolCount - matchedTools
			if unmatchedTools < 0 {
				unmatchedTools = 0
			}

			for _, cand := range candidates {
				if cand.matched {
					continue
				}
				switch cand.item.Kind {
				case session.KindReasoning:
					if unmatchedReasonings > 0 {
						unmatchedReasonings--
						continue
					}
					emittedReasoningCount++
				case session.KindMessage:
					if unmatchedMsgs > 0 {
						unmatchedMsgs--
						continue
					}
					emittedMsgCount++
					accumText.Reset()
				case session.KindToolCall:
					if unmatchedTools > 0 {
						unmatchedTools--
						continue
					}
					emittedToolCount++
					if cand.item.CallID != "" {
						emittedCallIDs[cand.item.CallID] = true
					}
				}
				emittedIndices[cand.idx] = true
				if cand.itemID != "" {
					emittedItemIDs[cand.itemID] = true
				}
				emittedAny = true
				itemCopy := cand.item
				sendEvent(ctx, ch, StreamEvent{Type: EventItemDone, Item: &itemCopy})
			}
		}
		if txt := accumText.String(); txt != "" {
			item := session.Item{
				Kind:  session.KindMessage,
				Role:  session.RoleAssistant,
				Parts: []session.ContentPart{{Kind: session.PartText, Text: txt}},
			}
			emittedMsgCount++
			accumText.Reset()
			sendEvent(ctx, ch, StreamEvent{Type: EventItemDone, Item: &item})
		}
	}

	sseErr := readSSEWithAbort(ctx, resp.Body, c.idleTimeout, cancelReq, func(msg sseMessage) error {
		if msg.Data == "[DONE]" {
			return errSSEStop
		}
		var env struct {
			Type             string          `json:"type"`
			Delta            string          `json:"delta"`
			OutputIndex      *int            `json:"output_index"`
			ItemID           string          `json:"item_id"`
			CallID           string          `json:"call_id"`
			Item             json.RawMessage `json:"item"`
			Response         json.RawMessage `json:"response"`
			Error            json.RawMessage `json:"error"`
			IncompleteDetail json.RawMessage `json:"incomplete_details"`
		}
		if err := json.Unmarshal([]byte(msg.Data), &env); err != nil {
			if msg.Event == "error" || msg.Event == "response.failed" {
				gotTerminal = true
				apiErr := &APIError{
					StatusCode: http.StatusOK,
					ErrorType:  msg.Event,
					Message:    truncateUTF8Bytes(strings.TrimSpace(msg.Data), maxRawErrorMsgBytes),
				}
				if apiErr.Message == "" {
					apiErr.Message = "stream failed"
				}
				sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: apiErr})
				return errSSEStop
			}
			return nil
		}
		evType := env.Type
		if evType == "" {
			evType = msg.Event
		}
		if msg.Event == "error" || msg.Event == "response.failed" {
			evType = msg.Event
		}

		switch evType {
		case "response.output_item.added":
			idx := nextAddedIdx
			nextAddedIdx++
			if env.OutputIndex != nil {
				idx = *env.OutputIndex
			}
			var meta struct {
				ID     string `json:"id"`
				Type   string `json:"type"`
				CallID string `json:"call_id"`
				Name   string `json:"name"`
			}
			if json.Unmarshal(env.Item, &meta) == nil && meta.Type == "function_call" {
				cid := strings.TrimSpace(meta.CallID)
				if cid == "" {
					cid = strings.TrimSpace(meta.ID)
				}
				if cid == "" {
					cid = strings.TrimSpace(env.ItemID)
				}
				if cid == "" {
					cid = syntheticCallID(streamID, idx)
				}
				if meta.ID != "" {
					itemCallIDs[meta.ID] = cid
				}
				if env.ItemID != "" {
					itemCallIDs[env.ItemID] = cid
				}
				indexCallIDs[idx] = cid
				if meta.Name != "" {
					callNames[cid] = meta.Name
				}
			}

		case "response.output_text.delta", "response.refusal.delta":
			if env.Delta != "" {
				emittedAny = true
				accumText.WriteString(env.Delta)
				sendEvent(ctx, ch, StreamEvent{Type: EventTextDelta, Delta: env.Delta})
			}

		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if env.Delta != "" {
				emittedAny = true
				sendEvent(ctx, ch, StreamEvent{Type: EventReasoningDelta, Delta: env.Delta})
			}

		case "response.function_call_arguments.delta":
			if env.Delta != "" {
				emittedAny = true
				cid := strings.TrimSpace(env.CallID)
				if cid == "" && env.ItemID != "" {
					cid = itemCallIDs[env.ItemID]
				}
				if cid == "" && env.OutputIndex != nil {
					cid = indexCallIDs[*env.OutputIndex]
				}
				if cid == "" && env.ItemID != "" {
					cid = strings.TrimSpace(env.ItemID)
				}
				sendEvent(ctx, ch, StreamEvent{
					Type:     EventToolCallDelta,
					CallID:   cid,
					ToolName: callNames[cid],
					Delta:    env.Delta,
				})
			}

		case "response.output_item.done":
			idx := nextDoneIdx
			nextDoneIdx++
			if env.OutputIndex != nil {
				idx = *env.OutputIndex
			}
			fbCID := indexCallIDs[idx]
			if fbCID == "" && env.ItemID != "" {
				fbCID = itemCallIDs[env.ItemID]
			}
			if fbCID == "" {
				fbCID = strings.TrimSpace(env.ItemID)
			}
			if fbCID == "" {
				fbCID = syntheticCallID(streamID, idx)
			}
			item, ok := parseOutputItemWithFallback(env.Item, fbCID)
			if ok {
				emittedAny = true
				if env.OutputIndex != nil {
					emittedIndices[*env.OutputIndex] = true
				}
				itemID := extractRawItemID(env.Item)
				if itemID == "" {
					itemID = strings.TrimSpace(env.ItemID)
				}
				if itemID != "" {
					emittedItemIDs[itemID] = true
				}
				switch item.Kind {
				case session.KindMessage:
					emittedMsgCount++
					accumText.Reset()
				case session.KindReasoning:
					emittedReasoningCount++
				case session.KindToolCall:
					emittedToolCount++
					if item.CallID != "" {
						emittedCallIDs[item.CallID] = true
					}
				}
				sendEvent(ctx, ch, StreamEvent{Type: EventItemDone, Item: &item})
			}

		case "response.completed":
			gotTerminal = true
			emitTerminalFallbacks(env.Response)
			u := extractUsageFromResponse(env.Response)
			sendEvent(ctx, ch, StreamEvent{Type: EventCompleted, Usage: u})
			return errSSEStop

		case "response.incomplete":
			gotTerminal = true
			emitTerminalFallbacks(env.Response)
			u := extractUsageFromResponse(env.Response)
			reason := extractIncompleteReason(env.Response, env.IncompleteDetail)
			sendEvent(ctx, ch, StreamEvent{
				Type:             EventIncomplete,
				Usage:            u,
				IncompleteReason: reason,
			})
			return errSSEStop

		case "", "message", "response.failed", "error":
			// Some upstreams send a bare {"error": {...}} frame with no type
			// (or the default SSE event name); treat it as a failure. Untyped
			// frames without a substantive error payload are ignored.
			if (evType == "" || evType == "message") && !hasSubstantiveJSONError(env.Error) {
				return nil
			}
			gotTerminal = true
			apiErr := parseStreamFailure(env.Error, env.Response, json.RawMessage(msg.Data))
			if apiErr.Retryable && !emittedAny {
				return apiErr
			}
			sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: apiErr})
			return errSSEStop
		}
		return nil
	})

	if errors.Is(sseErr, errSSEStop) {
		sseErr = nil
	}
	if sseErr != nil {
		if ctx.Err() != nil {
			sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: ctx.Err()})
			return true, nil, false
		}
		var apiErr *APIError
		if errors.As(sseErr, &apiErr) && apiErr.Retryable && !emittedAny {
			return false, apiErr, false
		}
		if !emittedAny {
			return false, fmt.Errorf("stream interrupted: %w", sseErr), false
		}
		sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: fmt.Errorf("stream interrupted mid-response: %w", sseErr)})
		return true, nil, false
	}

	if !gotTerminal {
		if ctx.Err() != nil {
			sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: ctx.Err()})
			return true, nil, false
		}
		err := errors.New("stream ended unexpectedly before response.completed")
		if !emittedAny {
			return false, err, false
		}
		sendEvent(ctx, ch, StreamEvent{Type: EventFailed, Err: err})
		return true, nil, false
	}

	return true, nil, false
}

// ProbeInputTokens measures exact upstream input_tokens for req with zero local
// tokenizer heuristics by issuing a minimal-output non-streaming probe (which
// also pre-warms the upstream prompt cache when the payload is accepted).
func (c *OpenRouterClient) ProbeInputTokens(ctx context.Context, req Request) (Usage, error) {
	probeInput := make([]session.Item, len(req.Input), len(req.Input)+1)
	copy(probeInput, req.Input)
	probeInput = append(probeInput, session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleUser,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: "Reply with OK."}},
	})

	tryProbe := func(maxOut int, effort string, fallbackMM bool) (Usage, bool, error) {
		pReq := Request{
			Model:                     req.Model,
			Effort:                    effort,
			Input:                     probeInput,
			Tools:                     req.Tools,
			ToolChoice:                req.ToolChoice,
			JSONSchema:                req.JSONSchema,
			DisableTools:              req.DisableTools,
			IncludeEncryptedReasoning: false,
			MaxOutputTokens:           maxOut,
		}
		payload, hasMM, err := buildResponsesPayload(pReq, false, fallbackMM)
		if err != nil {
			return Usage{}, false, err
		}
		u, err := c.executeNonStreamingUsage(ctx, payload)
		return u, hasMM, err
	}

	// Responses API enforces a minimum max_output_tokens of 16.
	u, hasMM, err := tryProbe(16, "none", false)
	if err == nil {
		return u, nil
	}

	isRetryableProbe400 := func(e error) bool {
		var ae *APIError
		return errors.As(e, &ae) && ae.StatusCode == http.StatusBadRequest && !isContextLengthError(ae)
	}

	if isRetryableProbe400(err) {
		useFallbackMM := false
		// If the payload includes multimodal tool outputs, retry with the user-message attachment fallback.
		if hasMM {
			if u2, _, err2 := tryProbe(16, "none", true); err2 == nil {
				return u2, nil
			} else {
				if !isRetryableProbe400(err2) {
					return Usage{}, err2
				}
				useFallbackMM = true
			}
		}
		// Thinking-always models may reject effort="none" or small max_output_tokens
		// with HTTP 400. Cap probe effort to "minimal" (then "low" if rejected)
		// rather than forwarding high/xhigh/max, which can violate max_output_tokens=1024
		// or stall a non-streaming probe against ResponseHeaderTimeout.
		fallbackEffort := "minimal"
		if req.Effort == "low" {
			fallbackEffort = "low"
		}
		u3, _, err3 := tryProbe(1024, fallbackEffort, useFallbackMM)
		if err3 == nil {
			return u3, nil
		}
		if fallbackEffort == "minimal" && isRetryableProbe400(err3) {
			u3, _, err3 = tryProbe(1024, "low", useFallbackMM)
			if err3 == nil {
				return u3, nil
			}
		}
		if useFallbackMM && isRetryableProbe400(err3) {
			u4, _, err4 := tryProbe(1024, "low", false)
			if err4 == nil {
				return u4, nil
			}
			if !isRetryableProbe400(err4) {
				return Usage{}, err4
			}
		}
		return Usage{}, err3
	}
	return Usage{}, err
}

func (c *OpenRouterClient) executeNonStreamingUsage(ctx context.Context, payload []byte) (Usage, error) {
	for attempt := 0; ; attempt++ {
		reqCtx, cancelReq := context.WithCancel(ctx)
		httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+"/responses", bytes.NewReader(payload))
		if err != nil {
			cancelReq()
			return Usage{}, err
		}
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
		httpReq.Header.Set("Content-Type", "application/json")

		resp, err := c.client().Do(httpReq)
		if err != nil {
			cancelReq()
			var tlsErr *TLSDowngradeError
			if errors.As(err, &tlsErr) || ctx.Err() != nil || attempt >= c.maxRetries || isPermanentTransportError(err) {
				return Usage{}, err
			}
			if !sleepCtx(ctx, c.computeBackoff(attempt, err)) {
				return Usage{}, ctx.Err()
			}
			continue
		}
		c.tlsGuard.recordCompletedHandshake(resp.TLS, c.targetHost)

		ir, cleanup := newIdleTimeoutReader(ctx, resp.Body, c.idleTimeout, cancelReq)
		body, readErr := io.ReadAll(io.LimitReader(ir, maxProbeResponseBytes+1))
		cleanup()
		_ = resp.Body.Close()
		cancelReq()
		if ctx.Err() != nil {
			return Usage{}, ctx.Err()
		}
		if resp.StatusCode != http.StatusOK {
			apiErr := parseHTTPErrorBytes(resp.StatusCode, resp.Header, body)
			if apiErr.Retryable && attempt < c.maxRetries {
				if !sleepCtx(ctx, c.computeBackoff(attempt, apiErr)) {
					return Usage{}, ctx.Err()
				}
				continue
			}
			return Usage{}, apiErr
		}
		if readErr != nil {
			if attempt >= c.maxRetries {
				return Usage{}, readErr
			}
			if !sleepCtx(ctx, c.computeBackoff(attempt, readErr)) {
				return Usage{}, ctx.Err()
			}
			continue
		}
		if len(body) > maxProbeResponseBytes {
			return Usage{}, fmt.Errorf("probe response exceeded %d-byte limit", maxProbeResponseBytes)
		}

		u := extractUsageFromResponse(body)
		if u == nil {
			return Usage{}, errors.New("probe response omitted usage block")
		}
		return *u, nil
	}
}

func extractRawItemID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var meta struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return ""
	}
	return strings.TrimSpace(meta.ID)
}

func parseOutputItemWithFallback(raw json.RawMessage, fallbackCallID string) (session.Item, bool) {
	if len(raw) == 0 {
		return session.Item{}, false
	}
	var base struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &base); err != nil {
		return session.Item{}, false
	}

	switch base.Type {
	case "message":
		var msg struct {
			Phase   string          `json:"phase"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			return session.Item{}, false
		}
		var parts []session.ContentPart
		if len(msg.Content) > 0 {
			var strContent string
			if err := json.Unmarshal(msg.Content, &strContent); err == nil {
				if strContent != "" {
					parts = append(parts, session.ContentPart{Kind: session.PartText, Text: strContent})
				}
			} else {
				var arrContent []struct {
					Type    string `json:"type"`
					Text    string `json:"text"`
					Refusal string `json:"refusal"`
				}
				if err := json.Unmarshal(msg.Content, &arrContent); err != nil {
					return session.Item{}, false
				}
				for _, c := range arrContent {
					txt := c.Text
					if txt == "" {
						txt = c.Refusal
					}
					if txt != "" {
						parts = append(parts, session.ContentPart{Kind: session.PartText, Text: txt})
					}
				}
			}
		}
		// Unconditionally enforce RoleAssistant on upstream output messages so
		// provider role quirks cannot break Store validation or spoof RoleUser
		// into the automated safety reviewer's transcript.
		return session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleAssistant,
			Phase: msg.Phase,
			Parts: parts,
		}, true

	case "reasoning":
		var rs struct {
			ID               string `json:"id"`
			EncryptedContent string `json:"encrypted_content"`
			Summary          []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"summary"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &rs); err != nil {
			return session.Item{}, false
		}
		var summaries []string
		for _, s := range rs.Summary {
			if s.Text != "" {
				summaries = append(summaries, s.Text)
			}
		}
		var textParts []string
		for _, c := range rs.Content {
			if c.Text != "" {
				textParts = append(textParts, c.Text)
			}
		}
		rawCopy := make(json.RawMessage, len(raw))
		copy(rawCopy, raw)
		return session.Item{
			Kind:             session.KindReasoning,
			ReasoningID:      rs.ID,
			Summary:          summaries,
			ReasoningText:    strings.Join(textParts, "\n"),
			EncryptedContent: rs.EncryptedContent,
			RawItem:          rawCopy,
		}, true

	case "function_call":
		var fc struct {
			ID        string `json:"id"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if err := json.Unmarshal(raw, &fc); err != nil {
			return session.Item{}, false
		}
		callID := strings.TrimSpace(fc.CallID)
		if callID == "" {
			callID = strings.TrimSpace(fc.ID)
		}
		if callID == "" {
			callID = fallbackCallID
		}
		if callID == "" {
			callID = "call_auto_0"
		}
		return session.Item{
			Kind:      session.KindToolCall,
			CallID:    callID,
			ToolName:  fc.Name,
			Arguments: fc.Arguments,
		}, true

	default:
		return session.Item{}, false
	}
}

func extractUsageFromResponse(raw json.RawMessage) *Usage {
	if len(raw) == 0 {
		return nil
	}
	var env struct {
		Usage *struct {
			InputTokens        int     `json:"input_tokens"`
			OutputTokens       int     `json:"output_tokens"`
			TotalTokens        int     `json:"total_tokens"`
			Cost               float64 `json:"cost"`
			InputTokensDetails struct {
				CachedTokens     int `json:"cached_tokens"`
				CacheWriteTokens int `json:"cache_write_tokens"`
			} `json:"input_tokens_details"`
			OutputTokensDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Usage == nil {
		return nil
	}
	return &Usage{
		InputTokens:      env.Usage.InputTokens,
		CachedTokens:     env.Usage.InputTokensDetails.CachedTokens,
		CacheWriteTokens: env.Usage.InputTokensDetails.CacheWriteTokens,
		OutputTokens:     env.Usage.OutputTokens,
		ReasoningTokens:  env.Usage.OutputTokensDetails.ReasoningTokens,
		TotalTokens:      env.Usage.TotalTokens,
		CostUSD:          env.Usage.Cost,
	}
}

func extractIncompleteReason(respRaw, detailRaw json.RawMessage) string {
	for _, candidate := range []json.RawMessage{detailRaw, respRaw} {
		if len(candidate) == 0 {
			continue
		}
		var d struct {
			Reason            string `json:"reason"`
			IncompleteDetails struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
		}
		if json.Unmarshal(candidate, &d) == nil {
			if d.Reason != "" {
				return d.Reason
			}
			if d.IncompleteDetails.Reason != "" {
				return d.IncompleteDetails.Reason
			}
		}
	}
	return "incomplete"
}

// parseHTTPErrorFrom reads at most 256 KiB of an error response body from r.
func parseHTTPErrorFrom(status int, headers http.Header, r io.Reader) *APIError {
	body, _ := io.ReadAll(io.LimitReader(r, 256*1024))
	return parseHTTPErrorBytes(status, headers, body)
}

func hasSubstantiveJSONError(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("false")) {
		return false
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return strings.TrimSpace(s) != ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) == nil {
		return len(obj) > 0
	}
	return true
}

func decodeMetadataRaw(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return strings.TrimSpace(s)
	}
	return string(trimmed)
}

func extractUpstreamErrorDetail(rawText string) (errType, errCode, msg string) {
	trimmed := strings.TrimSpace(rawText)
	if trimmed == "" {
		return "", "", ""
	}
	var env struct {
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Message string `json:"message"`
		Error   *struct {
			Type    string `json:"type"`
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(trimmed), &env) == nil {
		if env.Error != nil {
			errType = strings.TrimSpace(env.Error.Type)
			if cs, ok := env.Error.Code.(string); ok {
				errCode = strings.TrimSpace(cs)
			}
			msg = strings.TrimSpace(env.Error.Message)
		} else {
			errType = strings.TrimSpace(env.Type)
			if cs, ok := env.Code.(string); ok {
				errCode = strings.TrimSpace(cs)
			}
			msg = strings.TrimSpace(env.Message)
		}
	}
	if msg == "" {
		msg = trimmed
	}
	return errType, errCode, msg
}

func parseHTTPErrorBytes(status int, headers http.Header, body []byte) *APIError {
	apiErr := &APIError{
		StatusCode: status,
		Retryable:  isRetryableStatus(status),
		RetryAfter: parseRetryAfter(headers.Get("Retry-After")),
	}
	var env struct {
		Error struct {
			Code     any    `json:"code"`
			Type     string `json:"type"`
			Message  string `json:"message"`
			Metadata struct {
				ErrorType string          `json:"error_type"`
				Raw       json.RawMessage `json:"raw"`
			} `json:"metadata"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && (env.Error.Message != "" || len(bytes.TrimSpace(env.Error.Metadata.Raw)) > 0) {
		apiErr.Message = strings.TrimSpace(env.Error.Message)
		if cs, ok := env.Error.Code.(string); ok {
			apiErr.ErrorCode = strings.TrimSpace(cs)
		}
		if env.Error.Metadata.ErrorType != "" {
			apiErr.ErrorType = strings.TrimSpace(env.Error.Metadata.ErrorType)
		} else {
			apiErr.ErrorType = strings.TrimSpace(env.Error.Type)
		}
		if raw := decodeMetadataRaw(env.Error.Metadata.Raw); raw != "" {
			apiErr.UpstreamRaw = truncateUTF8Bytes(raw, maxRawErrorMsgBytes)
			rawType, rawCode, rawMsg := extractUpstreamErrorDetail(raw)
			if apiErr.ErrorType == "" {
				apiErr.ErrorType = rawType
			}
			if apiErr.ErrorCode == "" {
				apiErr.ErrorCode = rawCode
			}
			if rawMsg != "" && !strings.Contains(apiErr.Message, rawMsg) {
				if apiErr.Message == "" {
					apiErr.Message = truncateUTF8Bytes(rawMsg, maxRawErrorMsgBytes)
				} else {
					apiErr.Message = truncateUTF8Bytes(apiErr.Message+": "+rawMsg, maxRawErrorMsgBytes)
				}
			}
		}
		if apiErr.Message == "" {
			apiErr.Message = http.StatusText(status)
		}
	} else {
		msg := truncateUTF8Bytes(strings.TrimSpace(string(body)), maxRawErrorMsgBytes)
		if msg == "" {
			msg = http.StatusText(status)
		}
		apiErr.Message = msg
	}
	return apiErr
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "..."
}

type streamErrorObj struct {
	Code     any    `json:"code"`
	Type     string `json:"type"`
	Message  string `json:"message"`
	Metadata struct {
		ErrorType string          `json:"error_type"`
		Raw       json.RawMessage `json:"raw"`
	} `json:"metadata"`
}

func applyStreamErrorObj(apiErr *APIError, obj *streamErrorObj) bool {
	if obj == nil {
		return false
	}
	raw := decodeMetadataRaw(obj.Metadata.Raw)
	if strings.TrimSpace(obj.Message) == "" && raw == "" && strings.TrimSpace(obj.Type) == "" && obj.Code == nil {
		return false
	}
	if msg := strings.TrimSpace(obj.Message); msg != "" {
		apiErr.Message = msg
	}
	if obj.Metadata.ErrorType != "" {
		apiErr.ErrorType = strings.TrimSpace(obj.Metadata.ErrorType)
	} else if t := strings.TrimSpace(obj.Type); t != "" {
		apiErr.ErrorType = t
	}
	if code := parseNumericCode(obj.Code); code > 0 {
		apiErr.StatusCode = code
	} else if cs, ok := obj.Code.(string); ok {
		apiErr.ErrorCode = strings.TrimSpace(cs)
	}
	if raw != "" {
		apiErr.UpstreamRaw = truncateUTF8Bytes(raw, maxRawErrorMsgBytes)
		rawType, rawCode, rawMsg := extractUpstreamErrorDetail(raw)
		if apiErr.ErrorType == "" {
			apiErr.ErrorType = rawType
		}
		if apiErr.ErrorCode == "" {
			apiErr.ErrorCode = rawCode
		}
		if rawMsg != "" && !strings.Contains(apiErr.Message, rawMsg) {
			if apiErr.Message == "" || apiErr.Message == "stream failed" {
				apiErr.Message = truncateUTF8Bytes(rawMsg, maxRawErrorMsgBytes)
			} else {
				apiErr.Message = truncateUTF8Bytes(apiErr.Message+": "+rawMsg, maxRawErrorMsgBytes)
			}
		}
	}
	return true
}

func parseStreamFailure(candidates ...json.RawMessage) *APIError {
	apiErr := &APIError{StatusCode: http.StatusOK, Message: "stream failed"}
	for _, candidate := range candidates {
		trimmed := bytes.TrimSpace(candidate)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var strMsg string
		if json.Unmarshal(trimmed, &strMsg) == nil && strings.TrimSpace(strMsg) != "" {
			apiErr.Message = truncateUTF8Bytes(strings.TrimSpace(strMsg), maxRawErrorMsgBytes)
			break
		}
		var direct struct {
			streamErrorObj
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(trimmed, &direct) == nil {
			if len(bytes.TrimSpace(direct.Error)) > 0 && !bytes.Equal(bytes.TrimSpace(direct.Error), []byte("null")) {
				var nestedStr string
				if json.Unmarshal(direct.Error, &nestedStr) == nil && strings.TrimSpace(nestedStr) != "" {
					apiErr.Message = truncateUTF8Bytes(strings.TrimSpace(nestedStr), maxRawErrorMsgBytes)
					break
				}
				var nested streamErrorObj
				if json.Unmarshal(direct.Error, &nested) == nil && applyStreamErrorObj(apiErr, &nested) {
					break
				}
			}
			if applyStreamErrorObj(apiErr, &direct.streamErrorObj) {
				break
			}
		}
	}
	if apiErr.ErrorCode != "" && (apiErr.ErrorType == "" || apiErr.ErrorType == "error" || apiErr.ErrorType == "response.failed") {
		apiErr.ErrorType = apiErr.ErrorCode
	}
	if isRetryableErrorType(apiErr.ErrorType) || isRetryableErrorType(apiErr.ErrorCode) || isRetryableStatus(apiErr.StatusCode) {
		apiErr.Retryable = true
	}
	return apiErr
}

func isRetryableErrorType(t string) bool {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "rate_limit_exceeded", "server_error", "overloaded", "overloaded_error":
		return true
	default:
		return false
	}
}

func parseNumericCode(v any) int {
	switch c := v.(type) {
	case float64:
		return int(c)
	case int:
		return c
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(c))
		if err == nil {
			return n
		}
	}
	return 0
}

func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		529:
		return true
	default:
		return false
	}
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func (c *OpenRouterClient) computeBackoff(attempt int, err error) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		if apiErr.RetryAfter > defaultMaxBackoff {
			return defaultMaxBackoff
		}
		return apiErr.RetryAfter
	}
	d := c.baseBackoff
	if d <= 0 {
		d = defaultBaseBackoff
	}
	for i := 0; i < attempt && d < defaultMaxBackoff; i++ {
		if d > defaultMaxBackoff/2 {
			d = defaultMaxBackoff
			break
		}
		d *= 2
	}
	if d > defaultMaxBackoff {
		d = defaultMaxBackoff
	}
	// Apply 50%–100% jitter.
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

func sendEvent(ctx context.Context, ch chan<- StreamEvent, ev StreamEvent) {
	select {
	case ch <- ev:
		return
	default:
	}
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
