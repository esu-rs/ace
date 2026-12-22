package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/esu-rs/ace/internal/session"
)

// ToolDefinition describes a function tool offered to the model.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict,omitempty"`
}

// JSONSchemaFormat requests strict structured JSON output (used by the reviewer).
type JSONSchemaFormat struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema"`
	Strict      bool            `json:"strict"`
}

// ServerTool is an OpenRouter server tool: OpenRouter runs it on its own
// servers while generating a response, and the call and its result come back
// as one output item (a session.KindServerTool item).
type ServerTool struct {
	Type       string          // such as session.ServerToolWebSearch
	Parameters json.RawMessage // optional tool configuration
}

// DefaultServerTools returns the server tools that ace offers the main model:
// web search and web fetch, both through Exa, and the current date and time
// in UTC (which does not reveal the user's time zone).
func DefaultServerTools() []ServerTool {
	return []ServerTool{
		{Type: session.ServerToolWebSearch, Parameters: json.RawMessage(`{"engine":"exa","max_results":5}`)},
		{Type: session.ServerToolWebFetch, Parameters: json.RawMessage(fmt.Sprintf(`{"engine":"exa","max_content_tokens":%d}`, MaxWebFetchContentTokens))},
		{Type: session.ServerToolDatetime},
	}
}

const (
	// MaxWebFetchContentTokens caps the page text one web fetch returns. The
	// page stays in context (and is resent with every request) until
	// compaction removes it.
	MaxWebFetchContentTokens = 20_000
	// MaxServerToolCalls caps the server-tool calls OpenRouter runs within one
	// response (the request's max_tool_calls); OpenRouter's own default and
	// maximum is 30.
	MaxServerToolCalls = 10
)

// Request represents one stateless Responses API generation call.
type Request struct {
	Model       string
	Effort      string // "none", "minimal", "low", "medium", "high", "xhigh", "max"
	Input       []session.Item
	Tools       []ToolDefinition
	ServerTools []ServerTool // OpenRouter server tools; the client omits any the workspace blocks
	// ToolChoice is optional and defaults to "auto" when tools are enabled
	// ("none" keeps the tool definitions, and so the prompt cache, while
	// preventing tool calls, as compaction does).
	ToolChoice                string
	JSONSchema                *JSONSchemaFormat
	IncludeEncryptedReasoning bool
	MaxOutputTokens           int
	DisableTools              bool // omit all tools, function and server
}

// Usage captures upstream-reported token accounting and USD cost.
type Usage struct {
	InputTokens      int     `json:"input_tokens"`
	CachedTokens     int     `json:"cached_tokens"`
	CacheWriteTokens int     `json:"cache_write_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	ReasoningTokens  int     `json:"reasoning_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

// Add returns the sum of u and v.
func (u Usage) Add(v Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens + v.InputTokens,
		CachedTokens:     u.CachedTokens + v.CachedTokens,
		CacheWriteTokens: u.CacheWriteTokens + v.CacheWriteTokens,
		OutputTokens:     u.OutputTokens + v.OutputTokens,
		ReasoningTokens:  u.ReasoningTokens + v.ReasoningTokens,
		TotalTokens:      u.TotalTokens + v.TotalTokens,
		CostUSD:          u.CostUSD + v.CostUSD,
	}
}

// StreamEventType classifies normalized Responses SSE lifecycle events.
type StreamEventType string

const (
	EventTextDelta      StreamEventType = "text_delta"
	EventReasoningDelta StreamEventType = "reasoning_delta"
	EventToolCallDelta  StreamEventType = "tool_call_delta"
	// EventServerToolStarted reports that OpenRouter started running a server
	// tool: CallID is the output item's ID, ToolName its type, and Item a
	// KindServerTool item holding whatever the started item already reports.
	// The finished call arrives later as an EventItemDone with the same CallID.
	EventServerToolStarted StreamEventType = "server_tool_started"
	EventItemDone          StreamEventType = "item_done"
	EventRetrying          StreamEventType = "retrying"
	EventCompleted         StreamEventType = "completed"
	EventIncomplete        StreamEventType = "incomplete"
	EventFailed            StreamEventType = "failed"
)

// StreamEvent is emitted by Client.StreamResponse in causal stream order.
type StreamEvent struct {
	Type             StreamEventType
	Delta            string
	CallID           string
	ToolName         string
	Item             *session.Item
	Usage            *Usage
	IncompleteReason string
	Attempt          int
	RetryAfter       time.Duration
	Err              error
}

// APIError captures structured HTTP or mid-stream provider errors.
type APIError struct {
	StatusCode  int
	ErrorType   string
	ErrorCode   string
	Message     string
	UpstreamRaw string
	Retryable   bool
	RetryAfter  time.Duration
}

func (e *APIError) Error() string {
	switch {
	case e.ErrorType != "" && e.ErrorCode != "" && !strings.EqualFold(e.ErrorType, e.ErrorCode):
		return fmt.Sprintf("provider error (status %d, type %s, code %s): %s", e.StatusCode, e.ErrorType, e.ErrorCode, e.Message)
	case e.ErrorType != "":
		return fmt.Sprintf("provider error (status %d, type %s): %s", e.StatusCode, e.ErrorType, e.Message)
	case e.ErrorCode != "":
		return fmt.Sprintf("provider error (status %d, code %s): %s", e.StatusCode, e.ErrorCode, e.Message)
	default:
		return fmt.Sprintf("provider error (status %d): %s", e.StatusCode, e.Message)
	}
}

// Client is the minimal provider abstraction consumed by the core engine,
// automated reviewer, and compaction subsystem.
type Client interface {
	StreamResponse(ctx context.Context, req Request) (<-chan StreamEvent, error)
	ProbeInputTokens(ctx context.Context, req Request) (Usage, error)
	LastTLSStatus() TLSStatus
}
