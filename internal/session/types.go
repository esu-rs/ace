package session

import (
	"encoding/json"
	"time"
)

// Role is restricted to the three universal Responses message roles.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// ItemKind distinguishes canonical wire-projectable conversation items.
type ItemKind string

const (
	KindMessage    ItemKind = "message"
	KindReasoning  ItemKind = "reasoning"
	KindToolCall   ItemKind = "tool_call"
	KindToolResult ItemKind = "tool_result"
	// KindServerTool is a call that OpenRouter ran on its own servers during a
	// response (such as a web search), together with its result. RawItem holds
	// the provider's output item verbatim and is replayed as-is; ToolName holds
	// its type (for example "openrouter:web_search") and CallID its item ID.
	KindServerTool ItemKind = "server_tool"
)

// PartKind identifies a typed segment inside a message or multimodal tool result.
type PartKind string

const (
	PartText  PartKind = "text"
	PartImage PartKind = "image"
)

// The MIME types of an image part.
const (
	MIMEPNG  = "image/png"
	MIMEJPEG = "image/jpeg"
)

// ContentPart represents a text or image block.
type ContentPart struct {
	Kind       PartKind `json:"kind"`
	Text       string   `json:"text,omitempty"`
	MIMEType   string   `json:"mime_type,omitempty"`
	DataBase64 string   `json:"data_base64,omitempty"`
	Filename   string   `json:"filename,omitempty"`
	Detail     string   `json:"detail,omitempty"`
}

// Item is a canonical, wire-projectable transcript element.
type Item struct {
	Kind ItemKind `json:"kind"`

	// Message fields (KindMessage)
	Role  Role          `json:"role,omitempty"`
	Parts []ContentPart `json:"parts,omitempty"`
	Phase string        `json:"phase,omitempty"` // optional "commentary" | "final_answer"
	// HarnessNote marks a message that ace wrote itself (see NewHarnessNote).
	HarnessNote bool `json:"harness_note,omitempty"`
	// CacheBreakpoint asks the provider to cache the request up to the end of
	// this system or user message. It belongs to one request and is never saved.
	CacheBreakpoint bool `json:"-"`

	// Reasoning fields (KindReasoning); RawItem also holds KindServerTool items.
	ReasoningID      string          `json:"reasoning_id,omitempty"`
	Summary          []string        `json:"summary,omitempty"`
	ReasoningText    string          `json:"reasoning_text,omitempty"`
	EncryptedContent string          `json:"encrypted_content,omitempty"`
	RawItem          json.RawMessage `json:"raw_item,omitempty"`

	// Tool call / result fields (KindToolCall, KindToolResult; KindServerTool
	// uses CallID and ToolName too)
	CallID string `json:"call_id,omitempty"`
	// CallSeq (KindToolResult only) is the seq of the KindToolCall record this
	// result answers. Providers may reuse call IDs across turns (e.g. "call_0"),
	// so the harness pairs calls and results by CallSeq, never by CallID alone.
	// Store.Append assigns it when it is zero. It is never sent to the provider.
	CallSeq     int64         `json:"call_seq,omitempty"`
	ToolName    string        `json:"tool_name,omitempty"`
	Arguments   string        `json:"arguments,omitempty"`
	OutputText  string        `json:"output_text,omitempty"`
	Attachments []ContentPart `json:"attachments,omitempty"`
	IsError     bool          `json:"is_error,omitempty"`
	Truncated   bool          `json:"truncated,omitempty"`
	SpillPath   string        `json:"spill_path,omitempty"`
	TotalBytes  int           `json:"total_bytes,omitempty"`
	TotalLines  int           `json:"total_lines,omitempty"`
	// HumanText (KindToolResult only) is a readable rendering of input the
	// human typed or selected directly (decision_prompt answers, clarifying
	// questions, approval-denial feedback). TopLevelTranscript surfaces it as
	// human intent for the reviewer. It is never sent to the provider.
	HumanText string `json:"human_text,omitempty"`
}

// HarnessNotePrefix opens the text of every message that ace wrote itself, so
// that no model takes it for the user's words.
const HarnessNotePrefix = "[Harness note] "

// NewHarnessNote returns a message from ace itself to the model. It has the
// user role because the wire format has no better one.
func NewHarnessNote(text string) Item {
	return Item{
		Kind:        KindMessage,
		Role:        RoleUser,
		Parts:       []ContentPart{{Kind: PartText, Text: HarnessNotePrefix + text}},
		HarnessNote: true,
	}
}

// TextContent returns concatenated text parts of a message item.
func (it Item) TextContent() string {
	if it.Kind == KindToolResult {
		return it.OutputText
	}
	if len(it.Parts) == 0 {
		return ""
	}
	if len(it.Parts) == 1 && it.Parts[0].Kind == PartText {
		return it.Parts[0].Text
	}
	var out []byte
	for _, p := range it.Parts {
		if p.Kind != PartText || p.Text == "" {
			continue
		}
		if len(out) > 0 {
			out = append(out, '\n')
		}
		out = append(out, p.Text...)
	}
	return string(out)
}

// AttachmentCount returns the number of images on the item.
func (it Item) AttachmentCount() int {
	n := 0
	for _, p := range it.Parts {
		if p.Kind != PartText {
			n++
		}
	}
	n += len(it.Attachments)
	return n
}

// Clone returns a deep copy of Item with independent slice backing arrays.
func (it Item) Clone() Item {
	cp := it
	if it.Parts != nil {
		cp.Parts = make([]ContentPart, len(it.Parts))
		copy(cp.Parts, it.Parts)
	}
	if it.Summary != nil {
		cp.Summary = make([]string, len(it.Summary))
		copy(cp.Summary, it.Summary)
	}
	if it.RawItem != nil {
		cp.RawItem = make(json.RawMessage, len(it.RawItem))
		copy(cp.RawItem, it.RawItem)
	}
	if it.Attachments != nil {
		cp.Attachments = make([]ContentPart, len(it.Attachments))
		copy(cp.Attachments, it.Attachments)
	}
	return cp
}

// RecordKind distinguishes entries persisted to events.jsonl.
type RecordKind string

const (
	RecordItem          RecordKind = "item"
	RecordAudit         RecordKind = "audit"
	RecordCompaction    RecordKind = "compaction"
	RecordBoardSnapshot RecordKind = "board_snapshot"
)

// AuditKind categorizes non-wire harness records preserved for HITL inspection.
type AuditKind string

const (
	AuditSessionStart  AuditKind = "session_start"
	AuditReviewer      AuditKind = "reviewer"
	AuditHumanApproval AuditKind = "human_approval"
	AuditUsage         AuditKind = "usage"
	AuditError         AuditKind = "error"
	AuditRetry         AuditKind = "retry"
	AuditCancel        AuditKind = "cancel"
	AuditVisual        AuditKind = "visual"
	AuditDecision      AuditKind = "decision"
)

// AuditRecord captures structured non-wire events.
type AuditRecord struct {
	Kind   AuditKind `json:"kind"`
	CallID string    `json:"call_id,omitempty"`
	// CallSeq is the seq of the tool-call record this audit refers to. Store.Append
	// assigns it from the oldest still-unanswered call with the same CallID.
	CallSeq int64           `json:"call_seq,omitempty"`
	Summary string          `json:"summary,omitempty"`
	Detail  json.RawMessage `json:"detail,omitempty"`
}

// Clone returns a deep copy of AuditRecord.
func (a AuditRecord) Clone() AuditRecord {
	cp := a
	if a.Detail != nil {
		cp.Detail = make(json.RawMessage, len(a.Detail))
		copy(cp.Detail, a.Detail)
	}
	return cp
}

// CompactionAction defines how the agent or fallback transformed an item/span.
type CompactionAction string

const (
	CompactKeep      CompactionAction = "keep"
	CompactDrop      CompactionAction = "drop"
	CompactSummarize CompactionAction = "summarize"
)

// CompactionOp records a single declarative operation over seq IDs/spans.
type CompactionOp struct {
	Action  CompactionAction `json:"action"`
	FromSeq int64            `json:"from_seq"`
	ToSeq   int64            `json:"to_seq"`
	Note    string           `json:"note,omitempty"`
	Summary string           `json:"summary,omitempty"`
}

// CompactionCheckpoint records an immutable compaction boundary and its
// protocol-safe materialized replacement items.
type CompactionCheckpoint struct {
	UpToSeq           int64          `json:"up_to_seq"`
	Tier              string         `json:"tier"` // "agent_plan" | "tier1_prune_tools" | "tier2_full"
	Reason            string         `json:"reason,omitempty"`
	BeforeTokens      int            `json:"before_tokens"`
	AfterTokens       int            `json:"after_tokens"`
	Retries           int            `json:"retries"`
	Ops               []CompactionOp `json:"ops,omitempty"`
	MaterializedItems []Item         `json:"materialized_items"`
}

// Clone returns a deep copy of CompactionCheckpoint.
func (c CompactionCheckpoint) Clone() CompactionCheckpoint {
	cp := c
	if c.Ops != nil {
		cp.Ops = make([]CompactionOp, len(c.Ops))
		copy(cp.Ops, c.Ops)
	}
	if c.MaterializedItems != nil {
		cp.MaterializedItems = make([]Item, len(c.MaterializedItems))
		for i, it := range c.MaterializedItems {
			cp.MaterializedItems[i] = it.Clone()
		}
	}
	return cp
}

// Record is one immutable JSONL line in the lossless session log.
type Record struct {
	Seq        int64                 `json:"seq"`
	TurnID     int                   `json:"turn_id"`
	StepID     string                `json:"step_id,omitempty"`
	Timestamp  time.Time             `json:"timestamp"`
	Kind       RecordKind            `json:"kind"`
	Item       *Item                 `json:"item,omitempty"`
	Audit      *AuditRecord          `json:"audit,omitempty"`
	Compaction *CompactionCheckpoint `json:"compaction,omitempty"`
	BoardSnap  json.RawMessage       `json:"board_snapshot,omitempty"`
}

// Clone returns a deep copy of Record with isolated pointers and byte slices.
func (r Record) Clone() Record {
	cp := r
	if r.Item != nil {
		it := r.Item.Clone()
		cp.Item = &it
	}
	if r.Audit != nil {
		au := r.Audit.Clone()
		cp.Audit = &au
	}
	if r.Compaction != nil {
		cc := r.Compaction.Clone()
		cp.Compaction = &cc
	}
	if r.BoardSnap != nil {
		cp.BoardSnap = make(json.RawMessage, len(r.BoardSnap))
		copy(cp.BoardSnap, r.BoardSnap)
	}
	return cp
}

// SequencedItem pairs a wire-projectable item with its canonical sequence and turn.
type SequencedItem struct {
	Seq    int64
	TurnID int
	StepID string
	Item   Item
}
