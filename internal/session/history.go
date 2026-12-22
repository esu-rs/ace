package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	DefaultHistoryMaxBytes = 48_000
	DefaultHistoryLimit    = 50
)

// ActiveContext returns the deterministic wire-projectable items for the next
// model request: [system prompt item] + [latest compaction checkpoint items, if any]
// + [uncompacted items strictly after checkpoint.UpToSeq].
// Between compaction events, the prefix is byte-identical step to step.
func (s *Store) ActiveContext(systemPrompt string) []Item {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []Item
	if systemPrompt != "" {
		out = append(out, Item{
			Kind:  KindMessage,
			Role:  RoleSystem,
			Parts: []ContentPart{{Kind: PartText, Text: systemPrompt}},
		})
	}

	var cutoff int64
	if s.lastComp != nil {
		for _, it := range s.lastComp.MaterializedItems {
			out = append(out, it.Clone())
		}
		cutoff = s.lastComp.UpToSeq
	}

	for _, rec := range s.records {
		if rec.Kind != RecordItem || rec.Item == nil {
			continue
		}
		if rec.Seq <= cutoff {
			continue
		}
		// Stored system messages are never projected; systemPrompt is injected explicitly at index 0.
		if rec.Item.Kind == KindMessage && rec.Item.Role == RoleSystem {
			continue
		}
		out = append(out, rec.Item.Clone())
	}
	return out
}

// ActiveSequencedItems returns all uncompacted wire items (with their seq and turn IDs)
// strictly after the latest compaction checkpoint.
func (s *Store) ActiveSequencedItems() []SequencedItem {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var cutoff int64
	if s.lastComp != nil {
		cutoff = s.lastComp.UpToSeq
	}

	var out []SequencedItem
	for _, rec := range s.records {
		if rec.Kind != RecordItem || rec.Item == nil {
			continue
		}
		if rec.Seq <= cutoff {
			continue
		}
		if rec.Item.Kind == KindMessage && rec.Item.Role == RoleSystem {
			continue
		}
		out = append(out, SequencedItem{
			Seq:    rec.Seq,
			TurnID: rec.TurnID,
			StepID: rec.StepID,
			Item:   rec.Item.Clone(),
		})
	}
	return out
}

// ViaHarnessNote is the Via value of an entry that ace wrote itself. Its Text
// has no HarnessNotePrefix.
const ViaHarnessNote = "harness_note"

// ViaFinishedSummary is the Via value of an entry that holds the summary with
// which the agent closed a request. The user reads it like a message, but the
// agent sends it in an update_board call.
const ViaFinishedSummary = "finished_summary"

// TopLevelEntry represents one entry in the top-level user <-> agent transcript
// (excluding tool traffic and internal reasoning).
type TopLevelEntry struct {
	Seq    int64  `json:"seq"`
	TurnID int    `json:"turn_id"`
	StepID string `json:"step_id,omitempty"`
	Role   Role   `json:"role"`
	Phase  string `json:"phase,omitempty"`
	// Via names the harness control the human used (for example
	// "decision_prompt") when the entry is direct human input that was
	// recorded as a tool result rather than typed as a chat message. It is
	// ViaHarnessNote for an entry that is not the human's at all, and
	// ViaFinishedSummary for one of the agent's that was not a message.
	Via             string `json:"via,omitempty"`
	Text            string `json:"text"`
	AttachmentCount int    `json:"attachment_count,omitempty"`
}

// TopLevelTranscript extracts, from the lossless canonical log, all user ->
// agent and agent -> user messages (including intermediate narration and
// finished summaries) plus direct human input given through harness controls
// (tool results that carry HumanText) and ace's own notes, in log order.
func (s *Store) TopLevelTranscript() []TopLevelEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []TopLevelEntry
	for _, rec := range s.records {
		if e, ok := s.topLevelEntryLocked(rec); ok {
			out = append(out, e)
		}
	}
	return out
}

func (s *Store) topLevelEntryLocked(rec Record) (TopLevelEntry, bool) {
	if rec.Kind != RecordItem || rec.Item == nil {
		return TopLevelEntry{}, false
	}
	it := rec.Item
	switch {
	case it.Kind == KindMessage && (it.Role == RoleUser || it.Role == RoleAssistant):
		text := it.TextContent()
		att := it.AttachmentCount()
		if strings.TrimSpace(text) == "" && att == 0 {
			return TopLevelEntry{}, false
		}
		via := ""
		if it.HarnessNote {
			via = ViaHarnessNote
			text = strings.TrimPrefix(text, HarnessNotePrefix)
		}
		return TopLevelEntry{
			Seq:             rec.Seq,
			TurnID:          rec.TurnID,
			StepID:          rec.StepID,
			Role:            it.Role,
			Phase:           it.Phase,
			Via:             via,
			Text:            text,
			AttachmentCount: att,
		}, true
	case it.Kind == KindToolResult && strings.TrimSpace(it.HumanText) != "":
		// decision_prompt results carry the human's answers; any other tool
		// result with HumanText carries feedback from an approval prompt.
		via := "approval_prompt"
		if it.ToolName == "decision_prompt" {
			via = "decision_prompt"
		}
		return TopLevelEntry{
			Seq:    rec.Seq,
			TurnID: rec.TurnID,
			StepID: rec.StepID,
			Role:   RoleUser,
			Via:    via,
			Text:   it.HumanText,
		}, true
	case it.Kind == KindToolResult && it.ToolName == "update_board" && !it.IsError:
		// The entry takes the place of the result, not of the call. It thus
		// appears only once the update has succeeded, and the transcript only
		// ever grows at its end, which keeps the reviewer's prompt cache.
		text := s.finishedSummaryLocked(it.CallSeq)
		if text == "" {
			return TopLevelEntry{}, false
		}
		return TopLevelEntry{
			Seq:    rec.Seq,
			TurnID: rec.TurnID,
			StepID: rec.StepID,
			Role:   RoleAssistant,
			Via:    ViaFinishedSummary,
			Text:   text,
		}, true
	}
	return TopLevelEntry{}, false
}

// finishedSummaryLocked returns the finished summary that the update_board call
// callSeq sent, or "" if it sent none.
func (s *Store) finishedSummaryLocked(callSeq int64) string {
	idx, ok := s.bySeq[callSeq]
	if !ok || s.records[idx].Item == nil {
		return ""
	}
	var args struct {
		FinishedSummary string `json:"finished_summary"`
	}
	if err := json.Unmarshal([]byte(s.records[idx].Item.Arguments), &args); err != nil {
		return ""
	}
	return strings.TrimSpace(args.FinishedSummary)
}

// ManifestEntry is a factual (zero-heuristic) descriptor of one item in the
// current active window, presented to the model during compaction.
type ManifestEntry struct {
	Seq     int64    `json:"seq"`
	TurnID  int      `json:"turn_id"`
	Kind    ItemKind `json:"kind"`
	Role    Role     `json:"role,omitempty"`
	Tool    string   `json:"tool,omitempty"`
	Bytes   int      `json:"bytes"`
	Lines   int      `json:"lines"`
	Preview string   `json:"preview"`
}

// BuildActiveManifest produces factual byte/line metadata for every uncompacted
// item so the model can budget compaction accurately without heuristic token guesses.
func (s *Store) BuildActiveManifest() []ManifestEntry {
	items := s.ActiveSequencedItems()
	entries := make([]ManifestEntry, 0, len(items))
	for _, si := range items {
		it := si.Item
		text := itemTextForMetrics(it)
		totalBytes := len(text) + itemAttachmentBytes(it)
		entries = append(entries, ManifestEntry{
			Seq:     si.Seq,
			TurnID:  si.TurnID,
			Kind:    it.Kind,
			Role:    it.Role,
			Tool:    it.ToolName,
			Bytes:   totalBytes,
			Lines:   countLines(text),
			Preview: previewLine(it, 100),
		})
	}
	return entries
}

func itemAttachmentBytes(it Item) int {
	n := 0
	for _, p := range it.Parts {
		if p.Kind != PartText {
			n += len(p.DataBase64)
		}
	}
	for _, p := range it.Attachments {
		if p.Kind != PartText {
			n += len(p.DataBase64)
		}
	}
	return n
}

func itemTextForMetrics(it Item) string {
	switch it.Kind {
	case KindMessage:
		return it.TextContent()
	case KindReasoning:
		if it.ReasoningText != "" {
			return it.ReasoningText
		}
		if len(it.Summary) > 0 {
			return strings.Join(it.Summary, "\n")
		}
		if it.EncryptedContent != "" {
			return it.EncryptedContent
		}
		return string(it.RawItem)
	case KindToolCall:
		return it.ToolName + "(" + it.Arguments + ")"
	case KindToolResult:
		return it.OutputText
	case KindServerTool:
		return ParseServerToolCall(it).Text(0)
	default:
		return ""
	}
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n") + 1
	if strings.HasSuffix(s, "\n") {
		n--
	}
	return n
}

func previewLine(it Item, maxRunes int) string {
	var raw string
	switch it.Kind {
	case KindMessage:
		raw = it.TextContent()
		if raw == "" && it.AttachmentCount() > 0 {
			raw = fmt.Sprintf("[%d attachment(s)]", it.AttachmentCount())
		}
	case KindReasoning:
		if len(it.Summary) > 0 {
			raw = it.Summary[0]
		} else if it.ReasoningText != "" {
			raw = it.ReasoningText
		} else {
			raw = "[encrypted reasoning]"
		}
	case KindToolCall:
		raw = fmt.Sprintf("%s %s", it.ToolName, it.Arguments)
	case KindToolResult:
		prefix := it.ToolName
		if it.IsError {
			prefix += " ERROR"
		}
		raw = fmt.Sprintf("%s: %s", prefix, it.OutputText)
	case KindServerTool:
		call := ParseServerToolCall(it)
		raw = call.Type + " " + call.Summary()
		if call.Failed() {
			raw += " ERROR"
		}
	}
	raw = strings.Join(strings.Fields(raw), " ")
	runes := []rune(raw)
	if len(runes) <= maxRunes {
		return raw
	}
	return string(runes[:maxRunes]) + "..."
}

// HistoryView enumerates supported views for the session_history tool.
type HistoryView string

const (
	ViewTopLevel  HistoryView = "top_level"
	ViewUserOnly  HistoryView = "user_only"
	ViewToolIndex HistoryView = "tool_index"
	ViewItem      HistoryView = "item"
	ViewSpill     HistoryView = "spill"
)

// MinHistoryMaxBytes is the smallest max_bytes QueryHistory honors; smaller
// requests are raised to it so a result always has room for a capped entry.
const MinHistoryMaxBytes = 1000

// HistoryQuery defines filtering, slicing, and regex options for session_history.
type HistoryQuery struct {
	View      HistoryView `json:"view"`
	FromTurn  int         `json:"from_turn,omitempty"`
	ToTurn    int         `json:"to_turn,omitempty"`
	FromSeq   int64       `json:"from_seq,omitempty"`
	ToSeq     int64       `json:"to_seq,omitempty"`
	Seq       int64       `json:"seq,omitempty"`
	CallID    string      `json:"call_id,omitempty"`
	Role      Role        `json:"role,omitempty"`
	ToolName  string      `json:"tool_name,omitempty"`
	Regex     string      `json:"regex,omitempty"`
	Offset    int         `json:"offset,omitempty"`
	Limit     int         `json:"limit,omitempty"`
	StartLine int         `json:"start_line,omitempty"` // ViewSpill: 1-based first line
	StartByte int         `json:"start_byte,omitempty"` // ViewSpill: byte offset into StartLine, to resume a long line
	MaxLines  int         `json:"max_lines,omitempty"`  // ViewSpill: maximum lines returned
	MaxBytes  int         `json:"max_bytes,omitempty"`
}

// HistoryEntry is one returned row in a session_history result.
type HistoryEntry struct {
	Seq             int64    `json:"seq,omitempty"`
	CallSeq         int64    `json:"call_seq,omitempty"`   // tool results: seq of the paired tool call
	ResultSeq       int64    `json:"result_seq,omitempty"` // tool_index: seq of the paired tool result
	TurnID          int      `json:"turn_id,omitempty"`
	StepID          string   `json:"step_id,omitempty"`
	Kind            ItemKind `json:"kind,omitempty"`
	Role            Role     `json:"role,omitempty"`
	Phase           string   `json:"phase,omitempty"`
	Via             string   `json:"via,omitempty"`
	CallID          string   `json:"call_id,omitempty"`
	ToolName        string   `json:"tool_name,omitempty"`
	Arguments       string   `json:"arguments,omitempty"`
	Text            string   `json:"text,omitempty"`
	AttachmentCount int      `json:"attachment_count,omitempty"`
	IsError         bool     `json:"is_error,omitempty"`
	Truncated       bool     `json:"truncated,omitempty"` // the tool output was truncated when it was recorded
	HasSpill        bool     `json:"has_spill,omitempty"`
	TotalBytes      int      `json:"total_bytes,omitempty"`
	TotalLines      int      `json:"total_lines,omitempty"`
	Verdict         string   `json:"verdict,omitempty"`
	LineNumber      int      `json:"line_number,omitempty"`
	Capped          bool     `json:"capped,omitempty"` // this entry's text fields were shortened to fit max_bytes

	spillPath string // candidate spill file; HasSpill is set only after a containment check
}

// HistoryResult is the paginated, bounded response returned by QueryHistory.
type HistoryResult struct {
	View          HistoryView    `json:"view"`
	TotalCount    int            `json:"total_count"`
	Returned      int            `json:"returned"`
	HasMore       bool           `json:"has_more"`
	NextOffset    int            `json:"next_offset,omitempty"`
	Entries       []HistoryEntry `json:"entries,omitempty"`
	SpillText     string         `json:"spill_text,omitempty"`
	StartLine     int            `json:"start_line,omitempty"`
	EndLine       int            `json:"end_line,omitempty"`
	NextStartLine int            `json:"next_start_line,omitempty"`
	NextStartByte int            `json:"next_start_byte,omitempty"`
	TotalLines    int            `json:"total_lines,omitempty"`
	TotalBytes    int            `json:"total_bytes,omitempty"`
}

// EncodeJSON is json.Marshal for text that the model reads: it leaves <, >,
// and & as they are instead of escaping them for HTML (as \u003c, and so on),
// which would garble code.
func EncodeJSON(v any) ([]byte, error) {
	return encodeJSON(v, "")
}

func encodeJSON(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// RenderHistoryResult returns the exact text the session_history tool hands to
// the model. QueryHistory sizes every result against this rendering, so
// len(RenderHistoryResult(res)) <= max_bytes whenever that is achievable.
func RenderHistoryResult(res HistoryResult) string {
	raw, err := encodeJSON(res, "  ")
	if err != nil {
		return fmt.Sprintf("{\"error\": %q}", "render session_history result: "+err.Error())
	}
	return string(raw)
}

func historyRenderSize(res HistoryResult) int {
	return len(RenderHistoryResult(res))
}

// QueryHistory executes a read-only query against the lossless session log
// and permanent spilled tool outputs.
func (s *Store) QueryHistory(q HistoryQuery) (HistoryResult, error) {
	var re *regexp.Regexp
	if q.Regex != "" {
		var err error
		re, err = regexp.Compile(q.Regex)
		if err != nil {
			return HistoryResult{}, fmt.Errorf("invalid regex %q: %w", q.Regex, err)
		}
	}
	maxBytes := q.MaxBytes
	if maxBytes <= 0 || maxBytes > DefaultHistoryMaxBytes {
		maxBytes = DefaultHistoryMaxBytes
	}
	if maxBytes < MinHistoryMaxBytes {
		maxBytes = MinHistoryMaxBytes
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultHistoryLimit
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	if q.StartByte < 0 {
		q.StartByte = 0
	}

	var (
		res HistoryResult
		err error
	)
	switch q.View {
	case ViewTopLevel:
		res = s.queryMessages(q, false, re, limit, maxBytes)
	case ViewUserOnly:
		res = s.queryMessages(q, true, re, limit, maxBytes)
	case ViewToolIndex:
		res = s.queryToolIndex(q, re, limit, maxBytes)
	case ViewItem:
		res, err = s.queryItems(q, re, limit, maxBytes)
	case ViewSpill:
		return s.querySpill(q, re, maxBytes)
	default:
		return HistoryResult{}, fmt.Errorf("unsupported session_history view %q (expected top_level, user_only, tool_index, item, or spill)", q.View)
	}
	if err != nil {
		return HistoryResult{}, err
	}
	s.resolveSpillFlags(res.Entries)
	return fitHistoryResult(res, maxBytes), nil
}

func matchesTurnAndSeq(rec Record, q HistoryQuery) bool {
	if q.Seq > 0 && rec.Seq != q.Seq {
		return false
	}
	if q.FromTurn > 0 && rec.TurnID < q.FromTurn {
		return false
	}
	if q.ToTurn > 0 && rec.TurnID > q.ToTurn {
		return false
	}
	if q.FromSeq > 0 && rec.Seq < q.FromSeq {
		return false
	}
	if q.ToSeq > 0 && rec.Seq > q.ToSeq {
		return false
	}
	return true
}

func (s *Store) queryMessages(q HistoryQuery, userOnly bool, re *regexp.Regexp, limit, maxBytes int) HistoryResult {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var matched []HistoryEntry
	for _, rec := range s.records {
		if !matchesTurnAndSeq(rec, q) {
			continue
		}
		top, ok := s.topLevelEntryLocked(rec)
		if !ok {
			continue
		}
		if userOnly {
			if top.Role != RoleUser || top.Via == ViaHarnessNote {
				continue
			}
		} else if q.Role != "" && top.Role != q.Role {
			continue
		}
		if re != nil && !re.MatchString(top.Text) {
			continue
		}
		kind := KindMessage
		if top.Via != "" && top.Via != ViaHarnessNote {
			kind = KindToolResult
		}
		matched = append(matched, HistoryEntry{
			Seq:             top.Seq,
			TurnID:          top.TurnID,
			StepID:          top.StepID,
			Kind:            kind,
			Role:            top.Role,
			Phase:           top.Phase,
			Via:             top.Via,
			Text:            top.Text,
			AttachmentCount: top.AttachmentCount,
		})
	}
	return paginateEntries(q.View, matched, q.Offset, limit, maxBytes)
}

func (s *Store) queryToolIndex(q HistoryQuery, re *regexp.Regexp, limit, maxBytes int) HistoryResult {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Reviewer verdicts keyed by the tool-call seq they judged (latest wins).
	verdicts := make(map[int64]string)
	for _, rec := range s.records {
		if rec.Kind == RecordAudit && rec.Audit != nil && rec.Audit.Kind == AuditReviewer && rec.Audit.CallSeq > 0 {
			verdicts[rec.Audit.CallSeq] = rec.Audit.Summary
		}
	}

	var matched []HistoryEntry
	for _, rec := range s.records {
		if rec.Kind != RecordItem || rec.Item == nil || (rec.Item.Kind != KindToolCall && rec.Item.Kind != KindServerTool) {
			continue
		}
		if !matchesTurnAndSeq(rec, q) {
			continue
		}
		if q.ToolName != "" && rec.Item.ToolName != q.ToolName {
			continue
		}
		if q.CallID != "" && rec.Item.CallID != q.CallID {
			continue
		}
		if rec.Item.Kind == KindServerTool {
			// A server tool's call and result are one item, with no reviewer
			// verdict.
			call := ParseServerToolCall(*rec.Item)
			entry := HistoryEntry{
				Seq:       rec.Seq,
				TurnID:    rec.TurnID,
				StepID:    rec.StepID,
				Kind:      KindServerTool,
				CallID:    rec.Item.CallID,
				ToolName:  rec.Item.ToolName,
				Arguments: call.Arguments(),
				IsError:   call.Failed(),
			}
			if re != nil && !re.MatchString(entry.ToolName) && !re.MatchString(entry.Arguments) {
				continue
			}
			matched = append(matched, entry)
			continue
		}
		entry := HistoryEntry{
			Seq:       rec.Seq,
			TurnID:    rec.TurnID,
			StepID:    rec.StepID,
			Kind:      KindToolCall,
			CallID:    rec.Item.CallID,
			ToolName:  rec.Item.ToolName,
			Arguments: rec.Item.Arguments,
			Verdict:   verdicts[rec.Seq],
		}
		if resSeq, ok := s.resultByCall[rec.Seq]; ok {
			if idx, ok := s.bySeq[resSeq]; ok && s.records[idx].Item != nil {
				res := s.records[idx].Item
				entry.ResultSeq = resSeq
				entry.IsError = res.IsError
				entry.Truncated = res.Truncated
				entry.TotalBytes = res.TotalBytes
				entry.TotalLines = res.TotalLines
				entry.spillPath = res.SpillPath
			}
		}
		if re != nil && !re.MatchString(entry.ToolName) && !re.MatchString(entry.Arguments) && (entry.Verdict == "" || !re.MatchString(entry.Verdict)) {
			continue
		}
		matched = append(matched, entry)
	}
	return paginateEntries(ViewToolIndex, matched, q.Offset, limit, maxBytes)
}

func (s *Store) queryItems(q HistoryQuery, re *regexp.Regexp, limit, maxBytes int) (HistoryResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if q.Seq == 0 && q.FromSeq == 0 && q.ToSeq == 0 && q.FromTurn == 0 && q.ToTurn == 0 && q.CallID == "" {
		return HistoryResult{}, errors.New("item view requires seq, from_seq/to_seq, from_turn/to_turn, or call_id")
	}

	var matched []HistoryEntry
	for _, rec := range s.records {
		if rec.Kind != RecordItem || rec.Item == nil {
			continue
		}
		if !matchesTurnAndSeq(rec, q) {
			continue
		}
		if q.CallID != "" && rec.Item.CallID != q.CallID {
			continue
		}
		if q.Role != "" && rec.Item.Role != q.Role {
			continue
		}
		if q.ToolName != "" && rec.Item.ToolName != q.ToolName {
			continue
		}

		it := rec.Item
		entry := HistoryEntry{
			Seq:      rec.Seq,
			TurnID:   rec.TurnID,
			StepID:   rec.StepID,
			Kind:     it.Kind,
			Role:     it.Role,
			Phase:    it.Phase,
			CallID:   it.CallID,
			ToolName: it.ToolName,
		}
		switch it.Kind {
		case KindMessage:
			entry.Text = it.TextContent()
			entry.AttachmentCount = it.AttachmentCount()
		case KindReasoning:
			switch {
			case it.ReasoningText != "":
				entry.Text = it.ReasoningText
			case len(it.Summary) > 0:
				entry.Text = strings.Join(it.Summary, "\n\n")
			default:
				entry.Text = "[encrypted/unavailable]"
			}
		case KindToolCall:
			// The call's JSON arguments are the whole payload; Text stays empty
			// so they are not returned twice.
			entry.Arguments = it.Arguments
		case KindToolResult:
			entry.CallSeq = it.CallSeq
			entry.Text = it.OutputText
			entry.AttachmentCount = len(it.Attachments)
			entry.IsError = it.IsError
			entry.Truncated = it.Truncated
			entry.TotalBytes = it.TotalBytes
			entry.TotalLines = it.TotalLines
			entry.spillPath = it.SpillPath
		case KindServerTool:
			call := ParseServerToolCall(*it)
			entry.Arguments = call.Arguments()
			entry.Text = call.Text(0)
			entry.IsError = call.Failed()
		}
		if re != nil && !re.MatchString(entry.Text) && (entry.Arguments == "" || !re.MatchString(entry.Arguments)) && (entry.ToolName == "" || !re.MatchString(entry.ToolName)) {
			continue
		}
		matched = append(matched, entry)
	}
	return paginateEntries(ViewItem, matched, q.Offset, limit, maxBytes), nil
}

// spillCandidateLocked finds the spill file for a ViewSpill query. A seq may
// name either the tool call or its tool result. A call_id is accepted only
// while it is unambiguous: providers reuse IDs such as "call_0" across turns.
func (s *Store) spillCandidateLocked(q HistoryQuery) (string, error) {
	if q.Seq > 0 {
		idx, ok := s.bySeq[q.Seq]
		if !ok {
			return "", fmt.Errorf("no session record has seq %d", q.Seq)
		}
		rec := s.records[idx]
		if rec.Kind != RecordItem || rec.Item == nil {
			return "", fmt.Errorf("seq %d is a %s record, not a tool call or tool result", q.Seq, rec.Kind)
		}
		it := rec.Item
		switch it.Kind {
		case KindToolResult:
			if it.SpillPath == "" {
				return "", fmt.Errorf("tool result seq %d has no spilled output (it was not truncated)", q.Seq)
			}
			return it.SpillPath, nil
		case KindToolCall:
			if resSeq, ok := s.resultByCall[q.Seq]; ok {
				if ridx, ok := s.bySeq[resSeq]; ok && s.records[ridx].Item != nil {
					if p := s.records[ridx].Item.SpillPath; p != "" {
						return p, nil
					}
				}
				return "", fmt.Errorf("tool call seq %d (result seq %d) has no spilled output (it was not truncated)", q.Seq, resSeq)
			}
			// The call is still running: its spill is readable once written, as
			// long as it is the only unanswered call with this ID.
			if open := s.openCalls[it.CallID]; len(open) == 1 && open[0] == q.Seq {
				if pend := s.pendingSpill[it.CallID]; len(pend) == 1 {
					return pend[0], nil
				}
			}
			return "", fmt.Errorf("tool call seq %d has no spilled output yet", q.Seq)
		default:
			return "", fmt.Errorf("seq %d is a %s item, not a tool call or tool result", q.Seq, it.Kind)
		}
	}
	if q.CallID == "" {
		return "", errors.New("spill view requires seq (preferred) or call_id")
	}
	results := s.spillResults[q.CallID]
	pending := s.pendingSpill[q.CallID]
	switch n := len(results) + len(pending); {
	case n == 0:
		return "", fmt.Errorf("no spilled output found for call_id %q", q.CallID)
	case n > 1:
		var seqs []string
		for _, rs := range results {
			if ridx, ok := s.bySeq[rs]; ok && s.records[ridx].Item != nil && s.records[ridx].Item.CallSeq > 0 {
				seqs = append(seqs, fmt.Sprintf("%d", s.records[ridx].Item.CallSeq))
			} else {
				seqs = append(seqs, fmt.Sprintf("%d (result)", rs))
			}
		}
		msg := fmt.Sprintf("call_id %q was reused and matches %d spilled outputs; query by seq instead", q.CallID, n)
		if len(seqs) > 0 {
			msg += " (tool-call seqs: " + strings.Join(seqs, ", ") + ")"
		}
		if len(pending) > 0 {
			msg += fmt.Sprintf("; %d belong to a call that is still running", len(pending))
		}
		return "", errors.New(msg)
	}
	if len(results) == 1 {
		if ridx, ok := s.bySeq[results[0]]; ok && s.records[ridx].Item != nil {
			return s.records[ridx].Item.SpillPath, nil
		}
	}
	return pending[0], nil
}

func (s *Store) querySpill(q HistoryQuery, re *regexp.Regexp, maxBytes int) (HistoryResult, error) {
	s.mu.RLock()
	candidatePath, err := s.spillCandidateLocked(q)
	s.mu.RUnlock()
	if err != nil {
		return HistoryResult{}, err
	}
	spillPath, err := s.resolveContainedSpillPath(candidatePath)
	if err != nil {
		return HistoryResult{}, err
	}

	f, err := os.Open(spillPath)
	if err != nil {
		return HistoryResult{}, fmt.Errorf("open spilled output: %w", err)
	}
	defer f.Close()

	st, statErr := f.Stat()
	if statErr != nil {
		return HistoryResult{}, fmt.Errorf("stat spilled output: %w", statErr)
	}
	if !st.Mode().IsRegular() {
		return HistoryResult{}, errors.New("spilled output target is not a regular file")
	}
	totalBytes := int(st.Size())

	reader := bufio.NewReaderSize(f, 64*1024)
	if re != nil {
		return querySpillRegex(reader, q, re, maxBytes, totalBytes)
	}
	return querySpillLines(reader, q, maxBytes, totalBytes)
}

// forEachLine calls fn with each line (without its trailing CR/LF) and returns
// the number of lines read.
func forEachLine(r *bufio.Reader, fn func(lineNo int, line []byte)) (int, error) {
	n := 0
	for {
		raw, err := r.ReadBytes('\n')
		if len(raw) > 0 {
			n++
			fn(n, bytes.TrimRight(raw, "\r\n"))
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return n, nil
			}
			return n, fmt.Errorf("read spilled output: %w", err)
		}
	}
}

func querySpillRegex(reader *bufio.Reader, q HistoryQuery, re *regexp.Regexp, maxBytes, totalBytes int) (HistoryResult, error) {
	limit := q.MaxLines
	if limit <= 0 {
		limit = q.Limit
	}
	if limit <= 0 {
		limit = 200
	}
	var (
		entries    []HistoryEntry
		totalMatch int
		usedBytes  int
		full       bool
	)
	totalLines, err := forEachLine(reader, func(lineNo int, line []byte) {
		if q.StartLine > 0 && lineNo < q.StartLine {
			return
		}
		if !re.Match(line) {
			return
		}
		totalMatch++
		if totalMatch <= q.Offset || full {
			return
		}
		entry := HistoryEntry{LineNumber: lineNo, Text: string(line)}
		enc, _ := EncodeJSON(entry)
		if len(entries) >= limit || (len(entries) > 0 && usedBytes+len(enc) > maxBytes) {
			full = true
			return
		}
		usedBytes += len(enc)
		entries = append(entries, entry)
	})
	if err != nil {
		return HistoryResult{}, err
	}
	nextOffset := q.Offset + len(entries)
	return fitHistoryResult(HistoryResult{
		View:       ViewSpill,
		TotalCount: totalMatch,
		Returned:   len(entries),
		HasMore:    nextOffset < totalMatch,
		NextOffset: nextOffset,
		Entries:    entries,
		TotalLines: totalLines,
		TotalBytes: totalBytes,
	}, maxBytes), nil
}

// spillSegment is one rendered piece of a spill file: a whole line, or a
// byte range of a line that is too long to return at once.
type spillSegment struct {
	line      int
	startByte int
	text      string
	partial   bool // the line continues after this segment
}

func (sg spillSegment) render(b *strings.Builder) {
	if sg.startByte > 0 {
		fmt.Fprintf(b, "%d (from byte %d): ", sg.line, sg.startByte)
	} else {
		fmt.Fprintf(b, "%d: ", sg.line)
	}
	b.WriteString(sg.text)
	if sg.partial {
		fmt.Fprintf(b, " [line continues at byte %d]", sg.startByte+len(sg.text))
	}
	b.WriteByte('\n')
}

func (sg spillSegment) renderedLen() int {
	var b strings.Builder
	sg.render(&b)
	return b.Len()
}

// shortenTo cuts the segment's text to at most keep bytes on a UTF-8 boundary,
// always keeping at least one rune so paging makes progress.
func (sg spillSegment) shortenTo(keep int) spillSegment {
	orig := sg.text
	cut := truncateUTF8Bytes(orig, keep)
	if cut == "" && orig != "" {
		_, size := utf8.DecodeRuneInString(orig)
		cut = orig[:size]
	}
	if len(cut) < len(orig) {
		sg.text = cut
		sg.partial = true
	}
	return sg
}

// skipLinesBefore advances r past the first startLine-1 lines without
// allocating per line. It returns the number of lines skipped and whether EOF
// was reached before startLine.
func skipLinesBefore(r *bufio.Reader, startLine int) (int, bool, error) {
	skipped := 0
	for skipped+1 < startLine {
		continued := false
		for {
			slice, err := r.ReadSlice('\n')
			if err == nil {
				skipped++
				break
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continued = true
				continue
			}
			if errors.Is(err, io.EOF) {
				if len(slice) > 0 || continued {
					skipped++
				}
				return skipped, true, nil
			}
			return skipped, false, fmt.Errorf("read spilled output: %w", err)
		}
	}
	return skipped, false, nil
}

// countRemainingLines counts lines remaining in r using a single fixed buffer
// (matching forEachLine's exact line count semantics without per-line allocations).
func countRemainingLines(r *bufio.Reader) (int, error) {
	buf := make([]byte, 32*1024)
	lines := 0
	sawAny := false
	var lastByte byte
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			lines += bytes.Count(chunk, []byte{'\n'})
			sawAny = true
			lastByte = chunk[n-1]
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if sawAny && lastByte != '\n' {
					lines++
				}
				return lines, nil
			}
			return lines, fmt.Errorf("read spilled output: %w", err)
		}
	}
}

func querySpillLines(reader *bufio.Reader, q HistoryQuery, maxBytes, totalBytes int) (HistoryResult, error) {
	startLine := q.StartLine
	if startLine <= 0 {
		startLine = 1
	}
	maxLines := q.MaxLines
	if maxLines <= 0 {
		maxLines = 200
	}

	lineNo, hitEOF, err := skipLinesBefore(reader, startLine)
	if err != nil {
		return HistoryResult{}, err
	}

	var (
		segs []spillSegment
		used int
		full bool
	)
	for !hitEOF && !full {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) > 0 {
			lineNo++
			line := bytes.TrimRight(raw, "\r\n")
			if len(segs) >= maxLines {
				full = true
			} else {
				sb := 0
				if lineNo == startLine && q.StartByte > 0 {
					sb = min(q.StartByte, len(line))
					for skipped := 0; skipped < utf8.UTFMax-1 && sb < len(line) && !utf8.RuneStart(line[sb]); skipped++ {
						sb++
					}
				}
				seg := spillSegment{line: lineNo, startByte: sb, text: string(line[sb:])}
				cost := seg.renderedLen()
				if used+cost > maxBytes {
					if len(segs) == 0 {
						// A single line longer than the whole budget: return its first
						// chunk and report where it continues.
						segs = append(segs, seg.shortenTo(maxBytes-128))
					}
					full = true
				} else {
					used += cost
					segs = append(segs, seg)
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				hitEOF = true
				break
			}
			return HistoryResult{}, fmt.Errorf("read spilled output: %w", readErr)
		}
	}

	totalLines := lineNo
	if !hitEOF {
		rem, remErr := countRemainingLines(reader)
		if remErr != nil {
			return HistoryResult{}, remErr
		}
		totalLines += rem
	}

	build := func(segs []spillSegment) HistoryResult {
		r := HistoryResult{
			View:       ViewSpill,
			TotalLines: totalLines,
			TotalBytes: totalBytes,
			StartLine:  startLine,
		}
		if len(segs) == 0 {
			r.EndLine = totalLines
			return r
		}
		var b strings.Builder
		for _, sg := range segs {
			sg.render(&b)
		}
		last := segs[len(segs)-1]
		r.SpillText = b.String()
		r.EndLine = last.line
		r.Returned = len(segs)
		if last.partial {
			r.NextStartLine = last.line
			r.NextStartByte = last.startByte + len(last.text)
		} else if last.line < totalLines {
			r.NextStartLine = last.line + 1
		}
		r.HasMore = r.NextStartLine > 0
		return r
	}

	res := build(segs)
	if historyRenderSize(res) > maxBytes && len(segs) > 1 {
		keep := 1
		lo, hi := 1, len(segs)-1
		for lo <= hi {
			mid := (lo + hi) / 2
			if historyRenderSize(build(segs[:mid])) <= maxBytes {
				keep = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		segs = segs[:keep]
		res = build(segs)
	}
	if historyRenderSize(res) > maxBytes && len(segs) == 1 && len(segs[0].text) > 1 {
		sg := segs[0]
		best := sg.shortenTo(1)
		lo, hi := 1, len(sg.text)-1
		for lo <= hi {
			mid := (lo + hi) / 2
			cand := sg.shortenTo(mid)
			if historyRenderSize(build([]spillSegment{cand})) <= maxBytes {
				best = cand
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		res = build([]spillSegment{best})
	}
	return res, nil
}

func jsonEncodedLen(s string) int {
	if s == "" {
		return 0
	}
	enc, _ := EncodeJSON(s)
	return len(enc)
}

func (s *Store) resolveSpillFlags(entries []HistoryEntry) {
	for i := range entries {
		if entries[i].spillPath == "" {
			continue
		}
		_, err := s.resolveContainedSpillPath(entries[i].spillPath)
		entries[i].HasSpill = err == nil
	}
}

// paginateEntries pre-selects the page starting at offset: up to limit entries
// whose compact JSON fits maxBytes (at least one). fitHistoryResult then makes
// the indented rendering fit exactly.
func paginateEntries(view HistoryView, all []HistoryEntry, offset, limit, maxBytes int) HistoryResult {
	total := len(all)
	if offset >= total {
		return HistoryResult{
			View:       view,
			TotalCount: total,
		}
	}
	var out []HistoryEntry
	usedBytes := 0
	for i := offset; i < total && len(out) < limit; i++ {
		enc, _ := EncodeJSON(all[i])
		if len(out) > 0 && usedBytes+len(enc) > maxBytes {
			break
		}
		usedBytes += len(enc)
		out = append(out, all[i])
	}
	nextOffset := offset + len(out)
	return HistoryResult{
		View:       view,
		TotalCount: total,
		Returned:   len(out),
		HasMore:    nextOffset < total,
		NextOffset: nextOffset,
		Entries:    out,
	}
}

// fitHistoryResult makes the rendered result fit maxBytes exactly: it first
// drops trailing entries (keeping at least one and moving next_offset back),
// then shortens the remaining entry's largest text fields, marking it capped.
func fitHistoryResult(res HistoryResult, maxBytes int) HistoryResult {
	if historyRenderSize(res) <= maxBytes {
		return res
	}
	if len(res.Entries) > 1 {
		keep := 1
		lo, hi := 1, len(res.Entries)-1
		for lo <= hi {
			mid := (lo + hi) / 2
			if historyRenderSize(keepEntries(res, mid)) <= maxBytes {
				keep = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		res = keepEntries(res, keep)
	}
	if len(res.Entries) == 1 {
		res.Entries = []HistoryEntry{res.Entries[0]}
		for historyRenderSize(res) > maxBytes {
			if !shrinkLargestFieldToFit(&res, maxBytes) {
				break
			}
		}
	}
	return res
}

func keepEntries(res HistoryResult, keep int) HistoryResult {
	if keep >= len(res.Entries) {
		return res
	}
	dropped := len(res.Entries) - keep
	out := res
	out.Entries = res.Entries[:keep:keep]
	out.Returned = keep
	out.NextOffset = res.NextOffset - dropped
	out.HasMore = true
	return out
}

const capSuffix = "... [capped to fit max_bytes]"

// shrinkLargestFieldToFit shortens the entry's largest JSON-encoded string
// field via binary search until res renders within maxBytes (or empties that
// field so the caller can proceed to the next field). It reports false when no
// non-empty string field remains.
func shrinkLargestFieldToFit(res *HistoryResult, maxBytes int) bool {
	e := &res.Entries[0]
	fields := []*string{&e.Text, &e.Arguments, &e.Verdict, &e.ToolName, &e.CallID, &e.StepID, &e.Phase, &e.Via}
	var big *string
	bigLen := 0
	for _, f := range fields {
		if *f == "" {
			continue
		}
		if encLen := jsonEncodedLen(*f); encLen > bigLen {
			big = f
			bigLen = encLen
		}
	}
	if big == nil {
		return false
	}
	e.Capped = true
	raw := strings.TrimSuffix(*big, capSuffix)
	*big = ""
	if historyRenderSize(*res) > maxBytes {
		// Even clearing this entire field is not enough; leave it empty and let
		// the outer loop shrink the next largest field.
		return true
	}
	best := ""
	lo, hi := 0, len(raw)
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := truncateUTF8Bytes(raw, mid) + capSuffix
		*big = cand
		if historyRenderSize(*res) <= maxBytes {
			best = cand
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	*big = best
	return true
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	for skipped := 0; skipped < utf8.UTFMax-1 && maxBytes > 0 && !utf8.RuneStart(s[maxBytes]); skipped++ {
		maxBytes--
	}
	// Also trim any incomplete trailing multi-byte starter byte on binary/corrupt inputs.
	for i := 1; i <= 3 && maxBytes >= i; i++ {
		idx := maxBytes - i
		if utf8.RuneStart(s[idx]) {
			if !utf8.FullRuneInString(s[idx:maxBytes]) {
				return s[:idx]
			}
			break
		}
	}
	return s[:maxBytes]
}
