package session

import (
	"bufio"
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

// TopLevelEntry represents one entry in the top-level user <-> agent transcript
// (excluding tool traffic and internal reasoning).
type TopLevelEntry struct {
	Seq             int64  `json:"seq"`
	TurnID          int    `json:"turn_id"`
	StepID          string `json:"step_id,omitempty"`
	Role            Role   `json:"role"`
	Phase           string `json:"phase,omitempty"`
	Text            string `json:"text"`
	AttachmentCount int    `json:"attachment_count,omitempty"`
}

// TopLevelTranscript extracts all user -> agent and agent -> user messages
// (including intermediate narration) from the lossless canonical log.
func (s *Store) TopLevelTranscript() []TopLevelEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []TopLevelEntry
	for _, rec := range s.records {
		if rec.Kind != RecordItem || rec.Item == nil || rec.Item.Kind != KindMessage {
			continue
		}
		if rec.Item.Role != RoleUser && rec.Item.Role != RoleAssistant {
			continue
		}
		text := rec.Item.TextContent()
		att := rec.Item.AttachmentCount()
		if strings.TrimSpace(text) == "" && att == 0 {
			continue
		}
		out = append(out, TopLevelEntry{
			Seq:             rec.Seq,
			TurnID:          rec.TurnID,
			StepID:          rec.StepID,
			Role:            rec.Item.Role,
			Phase:           rec.Item.Phase,
			Text:            text,
			AttachmentCount: att,
		})
	}
	return out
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
	StartLine int         `json:"start_line,omitempty"` // 1-based line offset for ViewSpill
	MaxLines  int         `json:"max_lines,omitempty"`  // max lines for ViewSpill
	MaxBytes  int         `json:"max_bytes,omitempty"`
}

// HistoryEntry is one returned row in a session_history result.
type HistoryEntry struct {
	Seq        int64    `json:"seq,omitempty"`
	ResultSeq  int64    `json:"result_seq,omitempty"`
	TurnID     int      `json:"turn_id,omitempty"`
	StepID     string   `json:"step_id,omitempty"`
	Kind       ItemKind `json:"kind,omitempty"`
	Role       Role     `json:"role,omitempty"`
	Phase      string   `json:"phase,omitempty"`
	CallID     string   `json:"call_id,omitempty"`
	ToolName   string   `json:"tool_name,omitempty"`
	Arguments  string   `json:"arguments,omitempty"`
	Text       string   `json:"text,omitempty"`
	IsError    bool     `json:"is_error,omitempty"`
	Truncated  bool     `json:"truncated,omitempty"`
	HasSpill   bool     `json:"has_spill,omitempty"`
	TotalBytes int      `json:"total_bytes,omitempty"`
	TotalLines int      `json:"total_lines,omitempty"`
	Verdict    string   `json:"verdict,omitempty"`
	LineNumber int      `json:"line_number,omitempty"`
}

// HistoryResult is the paginated, bounded response returned by QueryHistory.
type HistoryResult struct {
	View       HistoryView    `json:"view"`
	TotalCount int            `json:"total_count"`
	Returned   int            `json:"returned"`
	HasMore    bool           `json:"has_more"`
	NextOffset int            `json:"next_offset,omitempty"`
	Entries    []HistoryEntry `json:"entries,omitempty"`
	SpillText  string         `json:"spill_text,omitempty"`
	StartLine  int            `json:"start_line,omitempty"`
	EndLine    int            `json:"end_line,omitempty"`
	TotalLines int            `json:"total_lines,omitempty"`
	TotalBytes int            `json:"total_bytes,omitempty"`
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
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultHistoryLimit
	}
	if q.Offset < 0 {
		q.Offset = 0
	}

	switch q.View {
	case ViewTopLevel:
		return s.queryMessages(q, false, re, limit, maxBytes), nil
	case ViewUserOnly:
		return s.queryMessages(q, true, re, limit, maxBytes), nil
	case ViewToolIndex:
		return s.queryToolIndex(q, re, limit, maxBytes), nil
	case ViewItem:
		return s.queryItems(q, re, limit, maxBytes)
	case ViewSpill:
		return s.querySpill(q, re, maxBytes)
	default:
		return HistoryResult{}, fmt.Errorf("unsupported session_history view %q", q.View)
	}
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
		if rec.Kind != RecordItem || rec.Item == nil || rec.Item.Kind != KindMessage {
			continue
		}
		if !matchesTurnAndSeq(rec, q) {
			continue
		}
		role := rec.Item.Role
		if userOnly {
			if role != RoleUser {
				continue
			}
		} else {
			if role != RoleUser && role != RoleAssistant {
				continue
			}
			if q.Role != "" && role != q.Role {
				continue
			}
		}
		text := rec.Item.TextContent()
		if re != nil && !re.MatchString(text) {
			continue
		}
		matched = append(matched, HistoryEntry{
			Seq:    rec.Seq,
			TurnID: rec.TurnID,
			StepID: rec.StepID,
			Kind:   KindMessage,
			Role:   role,
			Phase:  rec.Item.Phase,
			Text:   text,
		})
	}
	return paginateEntries(q.View, matched, q.Offset, limit, maxBytes)
}

func (s *Store) queryToolIndex(q HistoryQuery, re *regexp.Regexp, limit, maxBytes int) HistoryResult {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Collect reviewer verdicts and tool results in chronological order per call_id
	// so providers that reuse short call IDs across turns (e.g. "call_0") stay paired accurately.
	verdicts := make(map[string][]string)
	type resInfo struct {
		seq  int64
		item Item
	}
	results := make(map[string][]resInfo)
	for _, rec := range s.records {
		if rec.Kind == RecordAudit && rec.Audit != nil && rec.Audit.Kind == AuditReviewer && rec.Audit.CallID != "" {
			verdicts[rec.Audit.CallID] = append(verdicts[rec.Audit.CallID], rec.Audit.Summary)
		}
		if rec.Kind == RecordItem && rec.Item != nil && rec.Item.Kind == KindToolResult && rec.Item.CallID != "" {
			results[rec.Item.CallID] = append(results[rec.Item.CallID], resInfo{seq: rec.Seq, item: *rec.Item})
		}
	}

	var matched []HistoryEntry
	for _, rec := range s.records {
		if rec.Kind != RecordItem || rec.Item == nil || rec.Item.Kind != KindToolCall {
			continue
		}
		var res resInfo
		if qList := results[rec.Item.CallID]; len(qList) > 0 {
			res = qList[0]
			results[rec.Item.CallID] = qList[1:]
		}
		var verdict string
		if vList := verdicts[rec.Item.CallID]; len(vList) > 0 {
			verdict = vList[0]
			verdicts[rec.Item.CallID] = vList[1:]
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
		_, hasContainedSpill := s.resolveContainedSpillPath(res.item.SpillPath)
		entry := HistoryEntry{
			Seq:        rec.Seq,
			ResultSeq:  res.seq,
			TurnID:     rec.TurnID,
			StepID:     rec.StepID,
			Kind:       KindToolCall,
			CallID:     rec.Item.CallID,
			ToolName:   rec.Item.ToolName,
			Arguments:  rec.Item.Arguments,
			IsError:    res.item.IsError,
			Truncated:  res.item.Truncated,
			HasSpill:   hasContainedSpill == nil,
			TotalBytes: res.item.TotalBytes,
			TotalLines: res.item.TotalLines,
			Verdict:    verdict,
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

		it := *rec.Item
		_, hasContainedSpill := s.resolveContainedSpillPath(it.SpillPath)
		entry := HistoryEntry{
			Seq:        rec.Seq,
			TurnID:     rec.TurnID,
			StepID:     rec.StepID,
			Kind:       it.Kind,
			Role:       it.Role,
			Phase:      it.Phase,
			CallID:     it.CallID,
			ToolName:   it.ToolName,
			Arguments:  it.Arguments,
			IsError:    it.IsError,
			Truncated:  it.Truncated,
			HasSpill:   hasContainedSpill == nil,
			TotalBytes: it.TotalBytes,
			TotalLines: it.TotalLines,
		}
		switch it.Kind {
		case KindMessage:
			entry.Text = it.TextContent()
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
			entry.Text = it.Arguments
		case KindToolResult:
			entry.Text = it.OutputText
		}
		if re != nil && !re.MatchString(entry.Text) && (entry.Arguments == "" || !re.MatchString(entry.Arguments)) && (entry.ToolName == "" || !re.MatchString(entry.ToolName)) {
			continue
		}
		matched = append(matched, entry)
	}
	return paginateEntries(ViewItem, matched, q.Offset, limit, maxBytes), nil
}

func (s *Store) querySpill(q HistoryQuery, re *regexp.Regexp, maxBytes int) (HistoryResult, error) {
	s.mu.RLock()
	var candidatePath string
	if q.Seq > 0 {
		if idx, ok := s.bySeq[q.Seq]; ok {
			rec := s.records[idx]
			if rec.Kind == RecordItem && rec.Item != nil {
				if rec.Item.SpillPath != "" {
					candidatePath = rec.Item.SpillPath
				} else if rec.Item.CallID != "" {
					candidatePath = s.byCallSpill[rec.Item.CallID]
				}
			}
		}
	} else if q.CallID != "" {
		candidatePath = s.byCallSpill[q.CallID]
	}
	s.mu.RUnlock()

	if candidatePath == "" {
		return HistoryResult{}, errors.New("no spilled output found for the requested call_id or seq")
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
		limit := q.MaxLines
		if limit <= 0 {
			limit = q.Limit
		}
		if limit <= 0 {
			limit = 200
		}
		entryBudget := effectiveEntryBudget(maxBytes)
		var (
			entries    []HistoryEntry
			totalMatch int
			totalLines int
			usedBytes  int
			matchDone  bool
		)
		for {
			lineBytes, readErr := reader.ReadBytes('\n')
			if len(lineBytes) > 0 {
				totalLines++
				if q.StartLine > 0 && totalLines < q.StartLine {
					if readErr != nil {
						if errors.Is(readErr, io.EOF) {
							break
						}
						return HistoryResult{}, fmt.Errorf("read spilled output: %w", readErr)
					}
					continue
				}
				line := strings.TrimRight(string(lineBytes), "\r\n")
				if re.MatchString(line) {
					totalMatch++
					if totalMatch > q.Offset && !matchDone {
						entry := HistoryEntry{
							LineNumber: totalLines,
							Text:       line,
						}
						enc, _ := json.Marshal(entry)
						if len(entries) == 0 && len(enc)+perEntryIndentReserve > entryBudget {
							entry = capHistoryEntryToBudget(entry, max(64, entryBudget-perEntryIndentReserve))
							enc, _ = json.Marshal(entry)
						}
						cost := len(enc) + perEntryIndentReserve
						if len(entries) >= limit || (len(entries) > 0 && usedBytes+cost > entryBudget) {
							matchDone = true
						} else {
							usedBytes += cost
							entries = append(entries, entry)
						}
					}
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					break
				}
				return HistoryResult{}, fmt.Errorf("read spilled output: %w", readErr)
			}
		}
		nextOffset := q.Offset + len(entries)
		return HistoryResult{
			View:       ViewSpill,
			TotalCount: totalMatch,
			Returned:   len(entries),
			HasMore:    nextOffset < totalMatch,
			NextOffset: nextOffset,
			Entries:    entries,
			TotalLines: totalLines,
			TotalBytes: totalBytes,
		}, nil
	}

	startLine := q.StartLine
	if startLine <= 0 {
		startLine = 1
	}
	maxLines := q.MaxLines
	if maxLines <= 0 {
		maxLines = 200
	}

	textBudget := effectiveEntryBudget(maxBytes)
	var (
		b          strings.Builder
		totalLines int
		endLine    = startLine - 1
		capped     bool
	)
	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			totalLines++
			if totalLines >= startLine && !capped {
				if (totalLines - startLine) >= maxLines {
					capped = true
				} else {
					line := strings.TrimRight(string(lineBytes), "\r\n")
					lineWithNL := fmt.Sprintf("%d: %s\n", totalLines, line)
					if b.Len()+len(lineWithNL) > textBudget {
						if b.Len() == 0 {
							const lineTruncSuffix = "... [line truncated to max_bytes]\n"
							if textBudget > len(lineTruncSuffix)+16 {
								prefix := truncateUTF8Bytes(lineWithNL, textBudget-len(lineTruncSuffix))
								b.WriteString(prefix)
								b.WriteString(lineTruncSuffix)
							} else {
								b.WriteString(truncateUTF8Bytes(lineWithNL, textBudget))
							}
							endLine = totalLines
						}
						capped = true
					} else {
						b.WriteString(lineWithNL)
						endLine = totalLines
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return HistoryResult{}, fmt.Errorf("read spilled output: %w", readErr)
		}
	}

	if startLine > totalLines {
		return HistoryResult{
			View:       ViewSpill,
			TotalLines: totalLines,
			TotalBytes: totalBytes,
			StartLine:  startLine,
			EndLine:    totalLines,
		}, nil
	}

	return HistoryResult{
		View:       ViewSpill,
		TotalLines: totalLines,
		TotalBytes: totalBytes,
		StartLine:  startLine,
		EndLine:    endLine,
		Returned:   endLine - startLine + 1,
		HasMore:    endLine < totalLines,
		SpillText:  b.String(),
	}, nil
}

const perEntryIndentReserve = 96

func effectiveEntryBudget(maxBytes int) int {
	reserve := 512
	if maxBytes/4 < reserve {
		reserve = maxBytes / 4
	}
	budget := maxBytes - reserve
	if budget < 64 {
		budget = maxBytes
	}
	if budget < 32 {
		budget = 32
	}
	return budget
}

func paginateEntries(view HistoryView, all []HistoryEntry, offset, limit, maxBytes int) HistoryResult {
	total := len(all)
	if offset >= total {
		return HistoryResult{
			View:       view,
			TotalCount: total,
		}
	}
	entryBudget := effectiveEntryBudget(maxBytes)
	var out []HistoryEntry
	usedBytes := 0
	for i := offset; i < total && len(out) < limit; i++ {
		item := all[i]
		enc, _ := json.Marshal(item)
		if len(out) == 0 && len(enc)+perEntryIndentReserve > entryBudget {
			item = capHistoryEntryToBudget(item, max(64, entryBudget-perEntryIndentReserve))
			enc, _ = json.Marshal(item)
		}
		cost := len(enc) + perEntryIndentReserve
		if len(out) > 0 && usedBytes+cost > entryBudget {
			break
		}
		usedBytes += cost
		out = append(out, item)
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

func capHistoryEntryToBudget(e HistoryEntry, targetBytes int) HistoryEntry {
	suffix := "... [truncated to max_bytes]"
	if targetBytes < 160 {
		suffix = "..."
	}
	e.Truncated = true

	// Initial coarse trim before iterative exact JSON-encoded measurement.
	if len(e.Arguments) > targetBytes {
		e.Arguments = truncateUTF8Bytes(e.Arguments, max(0, targetBytes/2)) + suffix
	}
	if len(e.Text) > targetBytes {
		e.Text = truncateUTF8Bytes(e.Text, max(0, targetBytes)) + suffix
	}

	for step := 0; step < 12; step++ {
		enc, _ := json.Marshal(e)
		if len(enc) <= targetBytes || (e.Arguments == "" && e.Text == "") {
			break
		}
		// Scale proportionally by observed JSON expansion ratio (1x..6x) so high-escape
		// inputs retain maximum text within targetBytes rather than collapsing to empty.
		shrinkField := func(cur string) string {
			raw := strings.TrimSuffix(cur, suffix)
			if len(raw) == 0 {
				return ""
			}
			avail := targetBytes - len(suffix) - 64
			if avail <= 0 {
				return ""
			}
			scaled := int(float64(len(raw)) * float64(avail) / float64(len(enc)) * 0.9)
			if scaled >= len(raw) {
				scaled = len(raw) - 1
			}
			if scaled <= 0 {
				return ""
			}
			trimmed := truncateUTF8Bytes(raw, scaled)
			if trimmed == "" {
				return ""
			}
			return trimmed + suffix
		}
		if len(e.Arguments) >= len(e.Text) && e.Arguments != "" {
			e.Arguments = shrinkField(e.Arguments)
		} else if e.Text != "" {
			e.Text = shrinkField(e.Text)
		} else {
			e.Arguments = ""
			e.Text = ""
			break
		}
	}
	return e
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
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
