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

// Request represents one stateless Responses API generation call.
type Request struct {
	Model                     string
	Effort                    string // "none", "minimal", "low", "medium", "high", "xhigh", "max"
	Input                     []session.Item
	Tools                     []ToolDefinition
	ToolChoice                string // optional: defaults to "auto" when tools enabled (e.g. "none" for cache-preserving compaction)
	JSONSchema                *JSONSchemaFormat
	IncludeEncryptedReasoning bool
	MaxOutputTokens           int
	DisableTools              bool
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

// StreamEventType classifies normalized Responses SSE lifecycle events.
type StreamEventType string

const (
	EventTextDelta      StreamEventType = "text_delta"
	EventReasoningDelta StreamEventType = "reasoning_delta"
	EventToolCallDelta  StreamEventType = "tool_call_delta"
	EventItemDone       StreamEventType = "item_done"
	EventRetrying       StreamEventType = "retrying"
	EventCompleted      StreamEventType = "completed"
	EventIncomplete     StreamEventType = "incomplete"
	EventFailed         StreamEventType = "failed"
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
	SetTLSDowngradePolicy(policy TLSDowngradePolicy)
	LastTLSStatus() TLSStatus
}
