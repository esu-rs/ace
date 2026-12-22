package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/session"
)

const (
	// Hardcoded decimal token limits (k = 1000).
	AutoCompactThreshold = 400_000
	TargetMaxTokens      = 100_000
	MaxTrimRetries       = 3
)

// Plan is the declarative compaction specification authored by the model (or
// constructed from a preset default).
type Plan struct {
	Preset                 string                 `json:"preset,omitempty"`                   // "tier1_prune_tools" | "tier2_full" | ""
	DefaultAction          string                 `json:"default_action,omitempty"`           // "tier1_prune_tools" | "drop" | "keep" | ""
	KeepRecentTurns        int                    `json:"keep_recent_turns,omitempty"`        // leave the latest N turns untouched as native items
	DropPreviousCheckpoint bool                   `json:"drop_previous_checkpoint,omitempty"` // drop prior checkpoint items instead of carrying them forward
	IncludeTail            bool                   `json:"include_tail,omitempty"`             // also compact the newest model response and its tool results when keep_recent_turns==0
	Reason                 string                 `json:"reason,omitempty"`
	Ops                    []session.CompactionOp `json:"ops,omitempty"`
}

// Options supplies context needed to execute and verify compaction with the
// same pinned main model and zero local tokenizer heuristics.
type Options struct {
	Model        string
	Effort       string
	SystemPrompt string
	Tools        []provider.ToolDefinition
	// ServerTools are the main model's server tools. Compaction requests carry
	// them so the tool definitions, and with them the prompt cache, match the
	// main model's requests. Only a plan request could run one.
	ServerTools  []provider.ServerTool
	CurrentInput int    // exact input size of the active context, or 0 when unknown
	FocusHint    string // optional user focus hint for manual compaction
	TurnID       int
	StepID       string
	OnUsage      func(provider.Usage)
	// OnProgress, if set, receives each update of the running compaction. It
	// is called on the goroutine that runs the compaction.
	OnProgress func(Progress)
}

// Outcome describes a committed compaction checkpoint.
type Outcome struct {
	Checkpoint   session.CompactionCheckpoint
	TotalUsage   provider.Usage
	UsedFallback bool
}

// compactionPlanSchema is the strict output schema of a plan. It uses no
// numeric limits, which some providers reject in a strict schema;
// materializePlan checks the ranges.
var compactionPlanSchema = json.RawMessage(`{
	"type": "object",
	"additionalProperties": false,
	"required": ["preset", "default_action", "keep_recent_turns", "drop_previous_checkpoint", "include_tail", "reason", "ops"],
	"properties": {
		"preset": {
			"type": "string",
			"enum": ["", "tier1_prune_tools", "tier2_full"]
		},
		"default_action": {
			"type": "string",
			"enum": ["", "tier1_prune_tools", "drop", "keep"]
		},
		"keep_recent_turns": {
			"type": "integer",
			"description": "0 or more."
		},
		"drop_previous_checkpoint": {
			"type": "boolean",
			"description": "true replaces the previous checkpoint instead of carrying it forward."
		},
		"include_tail": {
			"type": "boolean",
			"description": "true only when your newest response and its tool results alone exceed the token target."
		},
		"reason": {
			"type": "string"
		},
		"ops": {
			"type": "array",
			"items": {
				"type": "object",
				"additionalProperties": false,
				"required": ["action", "from_seq", "to_seq", "note", "summary"],
				"properties": {
					"action": { "type": "string", "enum": ["keep", "drop", "summarize"] },
					"from_seq": { "type": "integer", "description": "1 or more." },
					"to_seq": { "type": "integer", "description": "from_seq or more." },
					"note": { "type": "string" },
					"summary": { "type": "string" }
				}
			}
		}
	}
}`)

// MaterializePlan deterministically builds protocol-safe replacement items for
// all active items up to the computed cutoff sequence, preserving verbatim
// bytes from store for kept items (except for imitated labels in tool output)
// and never leaving orphan tool_calls or broken encrypted reasoning bindings.
//
// Unless keep_recent_turns selects the cutoff, the newest model response and
// everything after it (its tool results, which the model has not answered
// yet) stay uncompacted; when that would leave nothing to compact, the cutoff
// falls back to the end of the active context.
func MaterializePlan(store *session.Store, plan Plan) (materialized []session.Item, upToSeq int64, err error) {
	materialized, _, upToSeq, err = materializePlan(store, plan, !plan.IncludeTail)
	return materialized, upToSeq, err
}

// lastResponseStart returns the index of the first item of the newest model
// response (its reasoning, message, and tool calls), or -1 if there is none.
func lastResponseStart(active []session.SequencedItem) int {
	i := len(active) - 1
	for i >= 0 && !isAssistantStepItem(active[i].Item) {
		i--
	}
	if i < 0 {
		return -1
	}
	for i > 0 && isAssistantStepItem(active[i-1].Item) {
		i--
	}
	return i
}

// materializePlan is MaterializePlan with an explicit choice of whether the
// newest model response stays uncompacted. It also returns what the plan does
// to each part of the context up to upToSeq.
func materializePlan(store *session.Store, plan Plan, protectTail bool) (materialized []session.Item, spans []Span, upToSeq int64, err error) {
	switch plan.Preset {
	case "", "tier1_prune_tools", "tier2_full":
	default:
		return nil, nil, 0, fmt.Errorf("invalid preset %q (expected tier1_prune_tools, tier2_full, or empty)", plan.Preset)
	}
	switch plan.DefaultAction {
	case "", "tier1_prune_tools", "drop", "keep":
	default:
		return nil, nil, 0, fmt.Errorf("invalid default_action %q (expected tier1_prune_tools, drop, keep, or empty)", plan.DefaultAction)
	}
	if plan.KeepRecentTurns < 0 {
		return nil, nil, 0, fmt.Errorf("keep_recent_turns must be 0 or more, not %d", plan.KeepRecentTurns)
	}

	active := store.ActiveSequencedItems()
	prevCP, _ := store.LastCompaction()
	droppingPrev := prevCP != nil && (plan.Preset == "tier2_full" || plan.DropPreviousCheckpoint)

	if len(active) == 0 {
		return nil, nil, 0, errors.New("no active items available to compact")
	}

	for _, op := range plan.Ops {
		if op.FromSeq <= 0 || op.ToSeq < op.FromSeq {
			return nil, nil, 0, fmt.Errorf("invalid span %d..%d in ops (from_seq must be 1 or more, and to_seq at least from_seq)", op.FromSeq, op.ToSeq)
		}
		switch op.Action {
		case session.CompactKeep, session.CompactDrop, session.CompactSummarize:
		default:
			return nil, nil, 0, fmt.Errorf("unknown action %q in ops (expected keep, drop, or summarize)", op.Action)
		}
	}

	cutoffIdx, upToSeq, err := computeCutoff(active, prevCP, plan, droppingPrev, protectTail)
	if err != nil {
		return nil, nil, 0, err
	}

	var target []session.SequencedItem
	if cutoffIdx >= 0 {
		target = active[:cutoffIdx+1]
	}

	// Reject ops that would silently do nothing, and keep ops on the replaced
	// previous checkpoint, whose originals are not part of the active context.
	var priorCeiling int64
	if droppingPrev {
		priorCeiling = prevCP.UpToSeq
	}
	describeCompactable := func() string {
		var parts []string
		if droppingPrev {
			parts = append(parts, fmt.Sprintf("seq 1..%d (the previous checkpoint, which this plan replaces)", priorCeiling))
		}
		if len(target) > 0 {
			parts = append(parts, fmt.Sprintf("seq %d..%d", target[0].Seq, upToSeq))
		}
		desc := "compactable items are " + strings.Join(parts, " and ")
		if prevCP != nil && !droppingPrev {
			desc += fmt.Sprintf("; seq 1..%d are already in the previous checkpoint (set drop_previous_checkpoint=true to replace it)", prevCP.UpToSeq)
		}
		if len(active) > 0 && upToSeq < active[len(active)-1].Seq {
			firstProtected := upToSeq + 1
			if len(target) < len(active) {
				firstProtected = active[len(target)].Seq
			}
			desc += fmt.Sprintf("; seq %d onward stays uncompacted", firstProtected)
		}
		return desc
	}
	for i, op := range plan.Ops {
		if droppingPrev && op.Action == session.CompactKeep && op.FromSeq <= priorCeiling {
			return nil, nil, 0, fmt.Errorf("ops[%d] keeps seq %d..%d, but seq 1..%d belong to the previous checkpoint that this plan replaces and cannot be kept; summarize them, or leave drop_previous_checkpoint false to carry the checkpoint forward",
				i, op.FromSeq, op.ToSeq, priorCeiling)
		}
		covers := droppingPrev && op.FromSeq <= priorCeiling
		for _, si := range target {
			if si.Seq >= op.FromSeq && si.Seq <= op.ToSeq {
				covers = true
				break
			}
		}
		if !covers {
			return nil, nil, 0, fmt.Errorf("ops[%d] (%s %d..%d) covers no item this compaction can change; %s", i, op.Action, op.FromSeq, op.ToSeq, describeCompactable())
		}
	}

	// Sort wider spans before narrower spans (preserving plan.Ops order on ties)
	// so specific single-seq or sub-span overrides always win over broader spans,
	// including when both share the same FromSeq.
	ops := append([]session.CompactionOp(nil), plan.Ops...)
	sort.SliceStable(ops, func(i, j int) bool {
		wi := ops[i].ToSeq - ops[i].FromSeq
		wj := ops[j].ToSeq - ops[j].FromSeq
		return wi > wj
	})

	opForSeq := make(map[int64]session.CompactionOp)
	summaryEmitted := make(map[int]bool)
	opIndexForSeq := make(map[int64]int)
	for idx, op := range ops {
		for _, si := range target {
			if si.Seq >= op.FromSeq && si.Seq <= op.ToSeq {
				opForSeq[si.Seq] = op
				opIndexForSeq[si.Seq] = idx
			}
		}
	}

	defaultMode := plan.DefaultAction
	if defaultMode == "" {
		if plan.Preset == "tier2_full" {
			defaultMode = "drop"
		} else {
			defaultMode = "tier1_prune_tools"
		}
	}

	summaryItem := func(op session.CompactionOp) session.Item {
		body := strings.TrimSpace(op.Summary)
		if body == "" {
			body = "(summary omitted; inspect originals via session_history)"
		}
		spanFrom := op.FromSeq
		if !droppingPrev && len(target) > 0 && spanFrom < target[0].Seq {
			spanFrom = target[0].Seq
		}
		if spanFrom < 1 {
			spanFrom = 1
		}
		spanTo := op.ToSeq
		if spanTo > upToSeq {
			spanTo = upToSeq
		}
		return session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleUser,
			Parts: []session.ContentPart{{Kind: session.PartText, Text: fmt.Sprintf("[Summary of seq %d..%d]\n%s", spanFrom, spanTo, body)}},
		}
	}
	tombstone := func(from, to int64, note string) session.Item {
		note = strings.TrimSpace(note)
		if note == "" {
			note = "compacted out; original content remains retrievable via session_history"
		}
		label := fmt.Sprintf("[Dropped seq %d..%d: %s]", from, to, note)
		if from == to {
			label = fmt.Sprintf("[Dropped seq %d: %s]", from, note)
		}
		return session.Item{Kind: session.KindMessage, Role: session.RoleUser, Parts: []session.ContentPart{{Kind: session.PartText, Text: label}}}
	}

	var out []session.Item
	if prevCP != nil && !droppingPrev {
		for _, item := range prevCP.MaterializedItems {
			out = append(out, item.Clone())
		}
		spans = appendSpan(spans, 1, prevCP.UpToSeq, session.CompactionOp{Action: session.CompactKeep, Note: "previous checkpoint, carried forward"})
	} else if droppingPrev {
		// Replace the previous checkpoint (seq 1..priorCeiling) in seq order:
		// each part covered by an op becomes that op's summary or tombstone,
		// and every uncovered part gets a tombstone, so nothing disappears
		// without a trace. The narrowest covering op wins, as for active items.
		bounds := map[int64]bool{1: true, priorCeiling + 1: true}
		for _, op := range ops {
			if op.FromSeq <= priorCeiling {
				bounds[max(op.FromSeq, 1)] = true
				bounds[min(op.ToSeq, priorCeiling)+1] = true
			}
		}
		points := make([]int64, 0, len(bounds))
		for b := range bounds {
			points = append(points, b)
		}
		sort.Slice(points, func(i, j int) bool { return points[i] < points[j] })
		type segment struct {
			from, to int64
			op       int // index into ops, or -1 when no op covers it
		}
		var segs []segment
		for i := 0; i+1 < len(points); i++ {
			from, to := points[i], points[i+1]-1
			winner := -1
			for idx, op := range ops {
				if op.FromSeq <= from && from <= op.ToSeq {
					winner = idx
				}
			}
			if n := len(segs); n > 0 && segs[n-1].op == winner && segs[n-1].to+1 == from {
				segs[n-1].to = to
				continue
			}
			segs = append(segs, segment{from: from, to: to, op: winner})
		}
		for _, sg := range segs {
			if sg.op < 0 {
				const note = "previously compacted context, replaced by this compaction; originals remain retrievable via session_history"
				out = append(out, tombstone(sg.from, sg.to, note))
				spans = appendSpan(spans, sg.from, sg.to, session.CompactionOp{Action: session.CompactDrop, Note: note})
				continue
			}
			op := ops[sg.op]
			spans = appendSpan(spans, sg.from, sg.to, op)
			switch op.Action {
			case session.CompactSummarize:
				if !summaryEmitted[sg.op] {
					summaryEmitted[sg.op] = true
					out = append(out, summaryItem(op))
				}
			case session.CompactDrop:
				out = append(out, tombstone(sg.from, sg.to, op.Note))
			}
		}
	}

	var (
		dropStart int64
		dropEnd   int64
		dropNote  string
	)
	flushDrop := func() {
		if dropStart == 0 {
			return
		}
		out = append(out, tombstone(dropStart, dropEnd, dropNote))
		dropStart, dropEnd, dropNote = 0, 0, ""
	}

	for _, si := range target {
		op, hasExplicit := opForSeq[si.Seq]
		if !hasExplicit {
			// Apply default tier semantics.
			switch defaultMode {
			case "keep":
				op = session.CompactionOp{Action: session.CompactKeep, FromSeq: si.Seq, ToSeq: si.Seq}
			case "drop":
				op = session.CompactionOp{Action: session.CompactDrop, FromSeq: si.Seq, ToSeq: si.Seq, Note: "omitted during compaction"}
			default: // tier1_prune_tools: preserve top-level user/assistant verbatim, prune tool traffic & reasoning
				if si.Item.Kind == session.KindMessage && (si.Item.Role == session.RoleUser || si.Item.Role == session.RoleAssistant) {
					op = session.CompactionOp{Action: session.CompactKeep, FromSeq: si.Seq, ToSeq: si.Seq}
				} else {
					op = session.CompactionOp{Action: session.CompactDrop, FromSeq: si.Seq, ToSeq: si.Seq, Note: "tool/reasoning traffic pruned (Tier 1)"}
				}
			}
		}

		spans = appendSpan(spans, si.Seq, si.Seq, op)
		switch op.Action {
		case session.CompactDrop:
			if dropStart == 0 {
				dropStart, dropEnd, dropNote = si.Seq, si.Seq, op.Note
			} else if op.Note == dropNote {
				dropEnd = si.Seq
			} else {
				flushDrop()
				dropStart, dropEnd, dropNote = si.Seq, si.Seq, op.Note
			}

		case session.CompactSummarize:
			flushDrop()
			if hasExplicit {
				opIdx := opIndexForSeq[si.Seq]
				if summaryEmitted[opIdx] {
					continue
				}
				summaryEmitted[opIdx] = true
			}
			out = append(out, summaryItem(op))

		case session.CompactKeep:
			flushDrop()
			out = append(out, materializeKeptItem(si))

		default:
			return nil, nil, 0, fmt.Errorf("unknown compaction action %q", op.Action)
		}
	}
	flushDrop()

	if len(out) == 0 {
		out = append(out, session.Item{
			Kind: session.KindMessage,
			Role: session.RoleUser,
			Parts: []session.ContentPart{{
				Kind: session.PartText,
				Text: fmt.Sprintf("[Compacted seq 1..%d; original records remain available via session_history]", upToSeq),
			}},
		})
	}
	return out, spans, upToSeq, nil
}

// errNoCleanCutoff reports that every possible cutoff would split a response
// or part a tool call from its result.
var errNoCleanCutoff = errors.New("nothing can be compacted yet without splitting a response from its tool results")

func computeCutoff(active []session.SequencedItem, prevCP *session.CompactionCheckpoint, plan Plan, droppingPrev, protectTail bool) (cutoffIdx int, upToSeq int64, err error) {
	if plan.KeepRecentTurns > 0 {
		// Identify distinct turn IDs in ascending order and leave the last N turns uncompacted.
		turnSet := make([]int, 0)
		seenTurn := make(map[int]bool)
		for _, si := range active {
			if !seenTurn[si.TurnID] {
				seenTurn[si.TurnID] = true
				turnSet = append(turnSet, si.TurnID)
			}
		}
		if plan.KeepRecentTurns < len(turnSet) {
			keepFromTurn := turnSet[len(turnSet)-plan.KeepRecentTurns]
			cutoffIdx = -1
			for i, si := range active {
				if si.TurnID < keepFromTurn {
					cutoffIdx = i
				} else {
					break
				}
			}
		} else if !droppingPrev {
			return -1, 0, fmt.Errorf(
				"keep_recent_turns=%d leaves 0 of %d active turn(s) eligible for compaction; set keep_recent_turns between 0 and %d",
				plan.KeepRecentTurns, len(turnSet), len(turnSet)-1,
			)
		} else {
			cutoffIdx = -1
		}
		if cutoffIdx >= 0 {
			// Ensure cutoff never splits an assistant response or separates a function_call from its function_call_output.
			cutoffIdx = adjustCutoffToCleanBoundary(active, cutoffIdx)
			if cutoffIdx < 0 && !droppingPrev {
				return -1, 0, errNoCleanCutoff
			}
		}
	} else {
		protected := -1
		if protectTail {
			if start := lastResponseStart(active); start > 0 {
				protected = adjustCutoffToCleanBoundary(active, start-1)
			}
		}
		switch {
		case protected >= 0:
			cutoffIdx = protected
		case protectTail && droppingPrev:
			// Only the previous checkpoint is compactable without touching the
			// newest response or an unanswered post-checkpoint request; replace just that.
			cutoffIdx = -1
		default:
			cutoffIdx = adjustCutoffToCleanBoundary(active, len(active)-1)
			if cutoffIdx < 0 && !droppingPrev {
				return -1, 0, errNoCleanCutoff
			}
		}
	}

	if cutoffIdx >= 0 {
		return cutoffIdx, active[cutoffIdx].Seq, nil
	}
	if droppingPrev {
		return -1, prevCP.UpToSeq, nil
	}
	return -1, 0, errNoCleanCutoff
}

func isAssistantStepItem(it session.Item) bool {
	return it.Kind == session.KindReasoning ||
		it.Kind == session.KindToolCall ||
		it.Kind == session.KindServerTool ||
		(it.Kind == session.KindMessage && it.Role == session.RoleAssistant)
}

func adjustCutoffToCleanBoundary(active []session.SequencedItem, idx int) int {
	// Ensure:
	// 1. No trailing KindReasoning item ends the compacted prefix without its output.
	// 2. An assistant response [KindReasoning, KindMessage(assistant), KindToolCall...]
	//    is never split mid-response across the compaction boundary.
	// 3. Reference-counted CallIDs balance cleanly in both 0..idx and idx+1..end,
	//    including when upstream providers reuse short call IDs.
	for idx >= 0 {
		if active[idx].Item.Kind == session.KindReasoning {
			idx--
			continue
		}
		if idx+1 < len(active) && isAssistantStepItem(active[idx].Item) && isAssistantStepItem(active[idx+1].Item) {
			idx--
			continue
		}

		prefixOpen := make(map[string]int)
		for i := 0; i <= idx; i++ {
			it := active[i].Item
			switch it.Kind {
			case session.KindToolCall:
				prefixOpen[it.CallID]++
			case session.KindToolResult:
				if prefixOpen[it.CallID] > 0 {
					prefixOpen[it.CallID]--
				}
			}
		}
		clean := true
		for _, count := range prefixOpen {
			if count != 0 {
				clean = false
				break
			}
		}
		if clean {
			suffixOpen := make(map[string]int)
			for i := idx + 1; i < len(active); i++ {
				it := active[i].Item
				switch it.Kind {
				case session.KindToolCall:
					suffixOpen[it.CallID]++
				case session.KindToolResult:
					if suffixOpen[it.CallID] == 0 {
						clean = false
					} else {
						suffixOpen[it.CallID]--
					}
				}
				if !clean {
					break
				}
			}
		}
		if clean {
			return idx
		}
		idx--
	}
	return -1
}

// imitatedLabel matches text that begins like one of the labels by which the
// model tells ace's messages, and what stands for compacted context, from the
// user's words. The match goes up to the closing bracket, if the line has one.
var imitatedLabel = regexp.MustCompile(`(?i)\[\s*(?:harness\s+note|summary\s+of\s+seq|full\s+compaction\s+summary|(?:dropped|kept|compacted)\s+seq|kept\s+verbatim)\b(?:[^\]\r\n]*\])?`)

// withoutImitatedLabels returns tool output with a note in place of every text
// that imitates one of ace's labels. Kept output is sent in the user's role, so
// a file or web page could otherwise pass its words off as the user's. That
// goes for a label anywhere in a line, because models believe one even after a
// prefix that marks it as quoted.
func withoutImitatedLabels(output string) string {
	return imitatedLabel.ReplaceAllLiteralString(output, "[ace removed text here that imitated one of its labels. What follows is still the same tool output.]")
}

// materializeKeptItem turns any kept canonical item into a protocol-safe
// MessageItem so post-compaction payloads never carry orphan call_ids or
// signature-bound encrypted reasoning items.
func materializeKeptItem(si session.SequencedItem) session.Item {
	it := si.Item
	switch it.Kind {
	case session.KindMessage:
		role := it.Role
		if role != session.RoleUser && role != session.RoleAssistant {
			role = session.RoleUser
		}
		parts := make([]session.ContentPart, 0, len(it.Parts)+1)
		header := fmt.Sprintf("[Kept verbatim | turn %d seq %d]", si.TurnID, si.Seq)
		if len(it.Parts) == 1 && it.Parts[0].Kind == session.PartText {
			parts = append(parts, session.ContentPart{
				Kind: session.PartText,
				Text: header + "\n" + it.Parts[0].Text,
			})
		} else {
			parts = append(parts, session.ContentPart{Kind: session.PartText, Text: header})
			parts = append(parts, it.Parts...)
		}
		return session.Item{Kind: session.KindMessage, Role: role, Parts: parts}

	case session.KindToolCall:
		return session.Item{
			Kind: session.KindMessage,
			Role: session.RoleUser,
			Parts: []session.ContentPart{{
				Kind: session.PartText,
				Text: fmt.Sprintf("[Kept verbatim | turn %d seq %d | tool_call %s (%s)]\n%s", si.TurnID, si.Seq, it.ToolName, it.CallID, it.Arguments),
			}},
		}

	case session.KindToolResult:
		parts := make([]session.ContentPart, 0, len(it.Attachments)+1)
		parts = append(parts, session.ContentPart{
			Kind: session.PartText,
			Text: fmt.Sprintf("[Kept verbatim | turn %d seq %d | tool_result %s (%s)]\n%s", si.TurnID, si.Seq, it.ToolName, it.CallID, withoutImitatedLabels(it.OutputText)),
		})
		parts = append(parts, it.Attachments...)
		return session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleUser,
			Parts: parts,
		}

	case session.KindReasoning:
		body := "[encrypted/unavailable]"
		if it.ReasoningText != "" {
			body = it.ReasoningText
		} else if len(it.Summary) > 0 {
			body = strings.Join(it.Summary, "\n\n")
		}
		return session.Item{
			Kind: session.KindMessage,
			Role: session.RoleUser,
			Parts: []session.ContentPart{{
				Kind: session.PartText,
				Text: fmt.Sprintf("[Kept verbatim | turn %d seq %d | reasoning]\n%s", si.TurnID, si.Seq, body),
			}},
		}

	case session.KindServerTool:
		return session.Item{
			Kind: session.KindMessage,
			Role: session.RoleUser,
			Parts: []session.ContentPart{{
				Kind: session.PartText,
				Text: fmt.Sprintf("[Kept verbatim | turn %d seq %d | server tool %s]\n%s", si.TurnID, si.Seq, it.ToolName, withoutImitatedLabels(session.ParseServerToolCall(it).Text(0))),
			}},
		}

	default:
		return session.Item{
			Kind: session.KindMessage,
			Role: session.RoleUser,
			Parts: []session.ContentPart{{
				Kind: session.PartText,
				Text: fmt.Sprintf("[Kept seq %d]", si.Seq),
			}},
		}
	}
}

// buildCandidateContext previews the exact wire input that would exist if
// materialized + upToSeq were committed. If any trailing in-flight tool call
// (such as compact_context itself) does not yet have its paired tool result in
// store, a synthetic probe-only tool result is appended so ProbeInputTokens
// never sends an unpaired function_call to the Responses endpoint.
func buildCandidateContext(store *session.Store, systemPrompt string, materialized []session.Item, upToSeq int64) []session.Item {
	var out []session.Item
	if systemPrompt != "" {
		out = append(out, session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleSystem,
			Parts: []session.ContentPart{{Kind: session.PartText, Text: systemPrompt}},
		})
	}
	out = append(out, materialized...)

	var openTailCalls []session.Item
	for _, si := range store.ActiveSequencedItems() {
		if si.Seq <= upToSeq {
			continue
		}
		out = append(out, si.Item)
		switch si.Item.Kind {
		case session.KindToolCall:
			openTailCalls = append(openTailCalls, si.Item)
		case session.KindToolResult:
			for i, tc := range openTailCalls {
				if tc.CallID == si.Item.CallID {
					openTailCalls = append(openTailCalls[:i], openTailCalls[i+1:]...)
					break
				}
			}
		}
	}
	for _, tc := range openTailCalls {
		out = append(out, session.Item{
			Kind:       session.KindToolResult,
			CallID:     tc.CallID,
			ToolName:   tc.ToolName,
			OutputText: "[pending tool result]",
		})
	}
	return out
}

// errZeroProbe reports a token probe that measured nothing, which would
// otherwise pass every budget check unverified.
var errZeroProbe = errors.New("the token probe reported 0 input tokens, so the compacted size cannot be verified")

// probeCandidate measures candidate with the provider's exact token count.
func probeCandidate(ctx context.Context, client provider.Client, opts Options, candidate []session.Item) (int, provider.Usage, error) {
	u, err := client.ProbeInputTokens(ctx, provider.Request{
		Model:       opts.Model,
		Effort:      opts.Effort,
		Input:       candidate,
		Tools:       opts.Tools,
		ServerTools: opts.ServerTools,
	})
	if err != nil {
		return 0, u, err
	}
	if u.InputTokens <= 0 {
		return 0, u, errZeroProbe
	}
	return u.InputTokens, u, nil
}

// VerifyAndCommitAgentPlan materializes and exact-probes a plan submitted via
// the agent's compact_context tool. If it fits within TargetMaxTokens (100k),
// it commits the checkpoint immediately; otherwise it returns committed=false
// with the exact measured input_tokens (> TargetMaxTokens), or afterTokens=-1
// if the candidate still exceeded the model's context window so no exact count
// could be measured.
func VerifyAndCommitAgentPlan(
	ctx context.Context,
	client provider.Client,
	store *session.Store,
	opts Options,
	plan Plan,
) (committed bool, afterTokens int, probeUsage provider.Usage, cp session.CompactionCheckpoint, err error) {
	if err := ctx.Err(); err != nil {
		return false, 0, provider.Usage{}, session.CompactionCheckpoint{}, err
	}
	track := newTracker(opts, store)
	track.begin(StageApply, MethodAgent, 1, 1, "This applies the plan that the agent wrote.")
	materialized, spans, upToSeq, err := materializePlan(store, plan, !plan.IncludeTail)
	if err != nil {
		return false, 0, provider.Usage{}, session.CompactionCheckpoint{}, err
	}
	track.spans(spans, upToSeq)
	candidate := buildCandidateContext(store, opts.SystemPrompt, materialized, upToSeq)

	track.stage(StageMeasure)
	afterTokens, probeUsage, err = probeCandidate(ctx, client, opts, candidate)
	if opts.OnUsage != nil && probeUsage != (provider.Usage{}) {
		opts.OnUsage(probeUsage)
	}
	if err != nil {
		if provider.IsContextLengthError(err) && ctx.Err() == nil {
			track.overWindow()
			// Still larger than the context window: signal over-window without
			// fabricating a token count.
			return false, -1, probeUsage, session.CompactionCheckpoint{}, nil
		}
		return false, 0, probeUsage, session.CompactionCheckpoint{}, err
	}
	track.measured(afterTokens)
	if afterTokens > TargetMaxTokens {
		return false, afterTokens, probeUsage, session.CompactionCheckpoint{}, nil
	}

	tier := plan.Preset
	if tier == "" {
		tier = "agent_plan"
	}
	cp = session.CompactionCheckpoint{
		UpToSeq:           upToSeq,
		Tier:              tier,
		Reason:            plan.Reason,
		BeforeTokens:      opts.CurrentInput,
		AfterTokens:       afterTokens,
		Ops:               append([]session.CompactionOp(nil), plan.Ops...),
		MaterializedItems: materialized,
	}.Clone()
	track.stage(StageCommit)
	if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
		return false, afterTokens, probeUsage, session.CompactionCheckpoint{}, err
	}
	return true, afterTokens, probeUsage, cp, nil
}

// RunAutoOrManual asks the pinned main model for a plan, as a compact_context
// call or as JSON text, on top of the active context, so the request reuses
// its prompt cache. It verifies the plan with ProbeInputTokens (zero
// heuristics), sends an unusable or oversized one back up to MaxTrimRetries (3)
// times, and then falls back to a Tier 2 full summary.
//
// When the provider rejects every model call on the context (because it is
// longer than the context window, or holds something that the model does not
// accept, such as an image), or the model's summary is empty, cut off, or
// blocked, it falls back to model-free compaction instead: the Tier 1 default,
// then dropping everything compactable with tombstones, each verified by the
// token probe.
func RunAutoOrManual(
	ctx context.Context,
	client provider.Client,
	store *session.Store,
	opts Options,
) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}
	manifest := store.BuildActiveManifest()
	if len(manifest) == 0 {
		return Outcome{}, errors.New("nothing to compact")
	}
	track := newTracker(opts, store)

	active := store.ActiveSequencedItems()
	prevCP, _ := store.LastCompaction()
	// The last seq that a plan with default settings can change; 0 if there is
	// none, which the reply to such a plan then explains.
	_, defaultUpTo, err := computeCutoff(active, prevCP, Plan{}, false, true)
	if err != nil {
		defaultUpTo = 0
	}

	// Ride the warm active prefix cache!
	compThread := store.ActiveContext(opts.SystemPrompt)
	compThread = append(compThread, session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleUser,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: buildCompactionPrompt(manifest, prevCP, defaultUpTo, opts.CurrentInput, opts.FocusHint)}},
	})

	var totalUsage provider.Usage
	addUsage := func(u provider.Usage) {
		if u == (provider.Usage{}) {
			return
		}
		totalUsage = totalUsage.Add(u)
		if opts.OnUsage != nil {
			opts.OnUsage(u)
		}
	}

	lastSeq := int64(0)
	if len(active) > 0 {
		lastSeq = active[len(active)-1].Seq
	}
	attempts := 0
	cause := ""
	skipTailProtectedFallback := false
	for attempt := 0; attempt <= MaxTrimRetries; attempt++ {
		attempts = attempt + 1
		detail := "The model writes a plan of what to keep, summarize, and drop."
		if attempt > 0 {
			detail = retryDetail("The model revises its plan", cause)
		}
		track.begin(StageWrite, MethodPlan, attempts, MaxTrimRetries+1, detail)
		reply, u, err := callPlan(ctx, client, opts, compThread, track.stream)
		addUsage(u)
		if err != nil {
			if ctx.Err() != nil {
				return Outcome{TotalUsage: totalUsage}, err
			}
			if provider.IsContextLengthError(err) {
				if attempt == 0 {
					return runModelFreeFallback(ctx, client, store, opts, track, &totalUsage, addUsage, attempt,
						"the context is too large for a model call to plan the compaction")
				}
				cause = "a compaction planning retry exceeded the model's context window"
				break
			}
			cause = fmt.Sprintf("the planning call failed: %v", err)
			break // Fall through to automatic Tier 2 full summary fallback.
		}
		track.stage(StageApply)

		// Append the model's reply to keep the prefix cache warm on any retry,
		// which answers each tool call with a result, as the protocol requires.
		calls := reply.toolCalls()
		planText, replyErr := reply.plan()
		switch {
		case len(calls) > 0:
			compThread = append(compThread, reply.items...)
		case planText != "":
			// An empty reply is left out: providers can reject an empty message.
			compThread = append(compThread, session.Item{
				Kind:  session.KindMessage,
				Role:  session.RoleAssistant,
				Parts: []session.ContentPart{{Kind: session.PartText, Text: planText}},
			})
		}
		retry := func(format string, args ...any) {
			text := fmt.Sprintf(format, args...)
			if len(calls) == 0 {
				compThread = append(compThread, session.Item{
					Kind:  session.KindMessage,
					Role:  session.RoleUser,
					Parts: []session.ContentPart{{Kind: session.PartText, Text: text}},
				})
				return
			}
			for _, call := range calls {
				compThread = append(compThread, session.Item{
					Kind:       session.KindToolResult,
					CallID:     call.CallID,
					ToolName:   call.ToolName,
					OutputText: text,
					IsError:    true,
				})
			}
		}

		if replyErr != nil {
			cause = replyErr.Error()
			if attempt < MaxTrimRetries {
				retry("Not applied: %v. Call compact_context once, and no other tool, with a plan that brings the context to %d tokens or fewer.", replyErr, TargetMaxTokens)
				continue
			}
			break
		}
		var plan Plan
		if err := json.Unmarshal([]byte(stripCodeFence(planText)), &plan); err != nil {
			cause = fmt.Sprintf("the plan was not valid JSON (%v)", err)
			if attempt < MaxTrimRetries {
				retry("Not applied: the plan is not valid JSON for the schema (%v). Correct it and send the whole plan again. It must bring the context to %d tokens or fewer.", err, TargetMaxTokens)
				continue
			}
			break
		}

		materialized, spans, upToSeq, err := materializePlan(store, plan, !plan.IncludeTail)
		if err != nil {
			cause = fmt.Sprintf("the plan could not be applied (%v)", err)
			if attempt < MaxTrimRetries {
				retry("Not applied: %v. Correct that and send the whole plan again. It must bring the context to %d tokens or fewer.", err, TargetMaxTokens)
				continue
			}
			break
		}
		track.spans(spans, upToSeq)

		tailKept := plan.KeepRecentTurns == 0 && !plan.IncludeTail && upToSeq < lastSeq
		firstUncompacted := upToSeq + 1
		if tailKept {
			for _, si := range active {
				if si.Seq > upToSeq {
					firstUncompacted = si.Seq
					break
				}
			}
		}
		defaultMode := plan.DefaultAction
		if defaultMode == "" && plan.Preset == "tier2_full" {
			defaultMode = "drop"
		}
		droppingPrev := prevCP != nil && (plan.Preset == "tier2_full" || plan.DropPreviousCheckpoint)
		droppedAllCompactable := plan.KeepRecentTurns == 0 && len(plan.Ops) == 0 &&
			defaultMode == "drop" && (prevCP == nil || droppingPrev)

		candidate := buildCandidateContext(store, opts.SystemPrompt, materialized, upToSeq)
		track.stage(StageMeasure)
		tokens, probeUsage, err := probeCandidate(ctx, client, opts, candidate)
		addUsage(probeUsage)
		if err != nil {
			if ctx.Err() != nil {
				return Outcome{TotalUsage: totalUsage}, err
			}
			if !provider.IsContextLengthError(err) {
				cause = fmt.Sprintf("the token probe failed: %v", err)
				break
			}
			track.overWindow()
			cause = "the compacted context was still larger than the model's context window"
			if tailKept && droppedAllCompactable {
				skipTailProtectedFallback = true
				break
			}
			if attempt < MaxTrimRetries {
				tailHint := ""
				if tailKept {
					tailHint = fmt.Sprintf(" Your newest response and its tool results (seq %d..%d) stayed as they are; if they alone are too large, set include_tail=true.", firstUncompacted, lastSeq)
				}
				retry("Not applied: the compacted context would still be larger than the model's context window (retry %d of %d). Drop or summarize much more, and send the whole revised plan. It must bring the context to %d tokens or fewer.%s", attempt+1, MaxTrimRetries, TargetMaxTokens, tailHint)
			}
			continue
		}
		track.measured(tokens)

		if tokens <= TargetMaxTokens {
			tier := plan.Preset
			if tier == "" {
				tier = "agent_plan"
			}
			cp := session.CompactionCheckpoint{
				UpToSeq:           upToSeq,
				Tier:              tier,
				Reason:            plan.Reason,
				BeforeTokens:      opts.CurrentInput,
				AfterTokens:       tokens,
				Retries:           attempt,
				Ops:               append([]session.CompactionOp(nil), plan.Ops...),
				MaterializedItems: materialized,
			}.Clone()
			track.stage(StageCommit)
			if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
				return Outcome{TotalUsage: totalUsage}, err
			}
			return Outcome{Checkpoint: cp, TotalUsage: totalUsage}, nil
		}

		cause = fmt.Sprintf("no plan fit the %d-token target (the last measured %d tokens)", TargetMaxTokens, tokens)
		if tailKept && droppedAllCompactable {
			skipTailProtectedFallback = true
			break
		}
		if attempt < MaxTrimRetries {
			tailHint := ""
			if tailKept {
				tailHint = fmt.Sprintf(" Your newest response and its tool results (seq %d..%d) stayed as they are; if they alone exceed %d tokens, set include_tail=true.", firstUncompacted, lastSeq, TargetMaxTokens)
			}
			// Give only exact current and target — no per-span heuristic counts.
			retry("Not applied: the compacted context would be %d tokens, over the limit of %d (retry %d of %d). Drop or summarize more, starting with what is large and least needed, and send the whole revised plan.%s",
				tokens, TargetMaxTokens, attempt+1, MaxTrimRetries, tailHint)
		}
	}

	// Automatic Tier 2 full summary fallback.
	return runFullSummaryFallback(ctx, client, store, opts, track, &totalUsage, addUsage, attempts-1, cause, skipTailProtectedFallback)
}

// runFullSummaryFallback asks the model for one handoff summary that
// replaces everything compactable. retries is the number of plan retries made
// before it, and cause says why the plan path failed; both are recorded in
// the checkpoint. If keeping the newest response verbatim still exceeds
// TargetMaxTokens, it retries summarizing the entire session without tail
// protection before falling back to model-free compaction so a huge tail
// cannot permanently wedge the session.
func runFullSummaryFallback(
	ctx context.Context,
	client provider.Client,
	store *session.Store,
	opts Options,
	track *tracker,
	totalUsage *provider.Usage,
	addUsage func(provider.Usage),
	retries int,
	cause string,
	skipTailProtected bool,
) (Outcome, error) {
	if cause == "" {
		cause = "the compaction plan failed"
	}
	active := store.ActiveSequencedItems()
	if len(active) == 0 {
		return Outcome{TotalUsage: *totalUsage}, errors.New("full-summary fallback: nothing to compact")
	}
	lastSeq := active[len(active)-1].Seq
	prevCP, _ := store.LastCompaction()

	tailModes := []bool{true, false}
	if skipTailProtected {
		tailModes = []bool{false}
	}
	for summaryAttempt, protectTail := range tailModes {
		_, upToSeq, err := computeCutoff(active, prevCP, Plan{Preset: "tier2_full", DefaultAction: "drop"}, prevCP != nil, protectTail)
		if err != nil {
			if protectTail {
				continue
			}
			return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("full-summary fallback: %w", err)
		}
		firstSeq := active[0].Seq
		spanStart := firstSeq
		var scopeDesc string
		switch {
		case prevCP != nil && upToSeq <= prevCP.UpToSeq:
			spanStart = 1
			scopeDesc = fmt.Sprintf("the prior compacted checkpoint through seq %d", upToSeq)
		case prevCP != nil:
			spanStart = 1
			scopeDesc = fmt.Sprintf("the entire session through seq %d (incorporating the prior compacted checkpoint context up to seq %d plus seq %d..%d)", upToSeq, prevCP.UpToSeq, firstSeq, upToSeq)
		default:
			scopeDesc = fmt.Sprintf("seq %d..%d", firstSeq, upToSeq)
		}

		tailNote := fmt.Sprintf("Do not summarize anything after seq %d; it stays in context verbatim.", upToSeq)
		if upToSeq >= lastSeq {
			tailNote = "This replaces the entire active context, including the newest response and its tool results, because keeping the tail verbatim still exceeded the token target."
		}

		// Build directly from the clean active prefix (without failed JSON plan retry
		// messages) so prompt cache stays warm without risking context overflow.
		fallbackThread := store.ActiveContext(opts.SystemPrompt)
		fallbackThread = append(fallbackThread, session.Item{
			Kind: session.KindMessage,
			Role: session.RoleUser,
			Parts: []session.ContentPart{{
				Kind: session.PartText,
				Text: fmt.Sprintf(
					"No compaction plan worked, so ace needs one summary to continue from instead. Write a self-contained summary of %s. %s %s Keep it concise and well under %d tokens; the original history stays available word for word through session_history. Tools are turned off for this reply, so write the summary as text.",
					scopeDesc, tailNote, handoffGuidance, TargetMaxTokens,
				),
			}},
		})

		detail := retryDetail("The model writes one summary of the whole context instead", cause)
		if summaryAttempt > 0 {
			detail = "The model writes a summary that also covers its newest response, because the context stayed too large with that response kept."
		}
		track.begin(StageWrite, MethodSummary, summaryAttempt+1, len(tailModes), detail)
		track.spans([]Span{{FromSeq: spanStart, ToSeq: upToSeq, Action: session.CompactSummarize}}, upToSeq)
		summaryText, u, err := callStructuredCompaction(ctx, client, opts.Model, opts.Effort, fallbackThread, opts.Tools, opts.ServerTools, nil, track.stream)
		addUsage(u)
		if err != nil {
			if ctx.Err() == nil {
				switch {
				case provider.IsContextLengthError(err):
					return runModelFreeFallback(ctx, client, store, opts, track, totalUsage, addUsage, retries+1,
						"the context is too large for a model call to write a summary")
				case provider.IsRequestRejectedError(err):
					return runModelFreeFallback(ctx, client, store, opts, track, totalUsage, addUsage, retries+1,
						fmt.Sprintf("the provider rejects the context (%v)", err))
				case errors.Is(err, errIncomplete):
					return runModelFreeFallback(ctx, client, store, opts, track, totalUsage, addUsage, retries+1,
						fmt.Sprintf("the summary was cut off or blocked (%v)", err))
				}
			}
			return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("automatic full-summary fallback failed: %w", err)
		}

		summaryText = strings.TrimSpace(summaryText)
		if summaryText == "" {
			// Committing an empty summary would silently drop the context.
			return runModelFreeFallback(ctx, client, store, opts, track, totalUsage, addUsage, retries+1,
				"the model returned an empty summary")
		}

		materialized := []session.Item{
			{
				Kind: session.KindMessage,
				Role: session.RoleUser,
				Parts: []session.ContentPart{{
					Kind: session.PartText,
					Text: fmt.Sprintf("[Full Compaction Summary | seq %d..%d | all originals available via session_history]\n%s", spanStart, upToSeq, summaryText),
				}},
			},
		}

		candidate := buildCandidateContext(store, opts.SystemPrompt, materialized, upToSeq)
		track.stage(StageMeasure)
		tokens, probeU, probeErr := probeCandidate(ctx, client, opts, candidate)
		addUsage(probeU)
		if probeErr != nil {
			if ctx.Err() != nil {
				return Outcome{TotalUsage: *totalUsage}, probeErr
			}
			if provider.IsContextLengthError(probeErr) {
				track.overWindow()
				if protectTail && upToSeq < lastSeq {
					// The protected tail alone exceeded the context window; retry
					// full summary across the entire session including the tail.
					continue
				}
				return runModelFreeFallback(ctx, client, store, opts, track, totalUsage, addUsage, retries+1,
					"even the full summary left the context larger than the model's context window")
			}
			return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("verify full-summary compaction token budget: %w", probeErr)
		}
		track.measured(tokens)
		if tokens > TargetMaxTokens {
			if protectTail && upToSeq < lastSeq {
				// The protected tail alone kept the compacted context over 100k;
				// retry full summary across the entire session including the tail.
				continue
			}
			return runModelFreeFallback(ctx, client, store, opts, track, totalUsage, addUsage, retries+1,
				fmt.Sprintf("full-summary fallback measured %d tokens, over the %d-token target", tokens, TargetMaxTokens))
		}

		cp := session.CompactionCheckpoint{
			UpToSeq:           upToSeq,
			Tier:              "tier2_full",
			Reason:            "automatic full-summary fallback because " + cause,
			BeforeTokens:      opts.CurrentInput,
			AfterTokens:       tokens,
			Retries:           retries,
			MaterializedItems: materialized,
		}.Clone()
		track.stage(StageCommit)
		if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
			return Outcome{TotalUsage: *totalUsage}, err
		}
		return Outcome{
			Checkpoint:   cp,
			TotalUsage:   *totalUsage,
			UsedFallback: true,
		}, nil
	}
	return runModelFreeFallback(ctx, client, store, opts, track, totalUsage, addUsage, retries+1, cause)
}

// runModelFreeFallback compacts without any model call, for a context that is
// too large for one, that the provider rejects, or that the model returned no
// complete summary of. It tries, in order, until one fits TargetMaxTokens: the
// Tier 1 default (prune tool traffic and reasoning, keep messages), dropping
// everything compactable with tombstones, and the same without protecting the
// newest model response. Originals stay retrievable via session_history.
func runModelFreeFallback(
	ctx context.Context,
	client provider.Client,
	store *session.Store,
	opts Options,
	track *tracker,
	totalUsage *provider.Usage,
	addUsage func(provider.Usage),
	retries int,
	cause string,
) (Outcome, error) {
	steps := []struct {
		plan        Plan
		protectTail bool
		desc        string
	}{
		{Plan{Preset: "tier1_prune_tools"}, true, "pruning tool output and reasoning"},
		{Plan{Preset: "tier2_full", DefaultAction: "drop"}, true, "dropping all older context"},
		{Plan{Preset: "tier2_full", DefaultAction: "drop"}, false, "dropping all context, including the newest response"},
	}
	var failures []string
	for i, st := range steps {
		track.begin(StageApply, MethodModelFree, i+1, len(steps), retryDetail("This works without the model, by "+st.desc, cause))
		materialized, spans, upToSeq, err := materializePlan(store, st.plan, st.protectTail)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", st.desc, err))
			continue
		}
		track.spans(spans, upToSeq)
		candidate := buildCandidateContext(store, opts.SystemPrompt, materialized, upToSeq)
		track.stage(StageMeasure)
		tokens, u, err := probeCandidate(ctx, client, opts, candidate)
		addUsage(u)
		if err != nil {
			if ctx.Err() != nil {
				return Outcome{TotalUsage: *totalUsage}, err
			}
			if provider.IsContextLengthError(err) {
				track.overWindow()
				failures = append(failures, st.desc+": still larger than the context window")
				continue
			}
			if provider.IsRequestRejectedError(err) {
				// What the provider rejects is still in the context.
				failures = append(failures, fmt.Sprintf("%s: %v", st.desc, err))
				continue
			}
			return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("verify model-free compaction token budget: %w", err)
		}
		track.measured(tokens)
		if tokens > TargetMaxTokens {
			failures = append(failures, fmt.Sprintf("%s: %d tokens, over the %d-token target", st.desc, tokens, TargetMaxTokens))
			continue
		}
		cp := session.CompactionCheckpoint{
			UpToSeq:           upToSeq,
			Tier:              st.plan.Preset,
			Reason:            fmt.Sprintf("model-free fallback (%s) because %s", st.desc, cause),
			BeforeTokens:      opts.CurrentInput,
			AfterTokens:       tokens,
			Retries:           retries,
			MaterializedItems: materialized,
		}.Clone()
		track.stage(StageCommit)
		if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
			return Outcome{TotalUsage: *totalUsage}, err
		}
		return Outcome{Checkpoint: cp, TotalUsage: *totalUsage, UsedFallback: true}, nil
	}
	return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("model-free compaction failed (%s): %s", cause, strings.Join(failures, "; "))
}

// errIncomplete reports a compaction response that ended early, for example at
// the output limit or because the provider's content filter blocked it.
var errIncomplete = errors.New("compaction response ended incomplete")

// planTool is the tool whose arguments are a compaction plan. The model writes
// a requested plan as a call to it, as it does for a compaction of its own.
const planTool = "compact_context"

// compactionReply is the model's reply to a compaction request.
type compactionReply struct {
	text  string         // its final text
	items []session.Item // its finished items, in order
}

func (r compactionReply) toolCalls() []session.Item {
	var calls []session.Item
	for _, it := range r.items {
		if it.Kind == session.KindToolCall {
			calls = append(calls, it)
		}
	}
	return calls
}

// plan returns the JSON plan in r: the arguments of its compact_context call,
// or else its text, which is how a model without tools (or one that prefers
// to write the plan out) replies.
func (r compactionReply) plan() (string, error) {
	calls := r.toolCalls()
	for _, call := range calls {
		if call.ToolName == planTool {
			return call.Arguments, nil
		}
	}
	switch {
	case len(calls) > 0:
		return "", fmt.Errorf("the model called %s instead of %s", calls[0].ToolName, planTool)
	case r.text == "":
		return "", errors.New("the model returned an empty reply")
	default:
		return r.text, nil
	}
}

// callPlan asks the model for a compaction plan, which comes back as a
// compact_context call or as text. The request offers the tools exactly as a
// normal step does, so it reuses the prompt cache of tools, system prompt, and
// history. Forbidding tool calls instead costs some models that cache, and
// others then reply with nothing, because they still try to call the tool.
// onStream receives the number of reasoning bytes and the plan streamed so
// far, each time more arrives.
func callPlan(ctx context.Context, client provider.Client, opts Options, input []session.Item, onStream func(reasoningBytes int, text string)) (compactionReply, provider.Usage, error) {
	schema := &provider.JSONSchemaFormat{
		Name:        "ace_compaction_plan",
		Description: "Declarative keep/drop/summarize compaction plan",
		Schema:      compactionPlanSchema,
		Strict:      true,
	}
	if !slices.ContainsFunc(opts.Tools, func(t provider.ToolDefinition) bool { return t.Name == planTool }) {
		text, usage, err := callStructuredCompaction(ctx, client, opts.Model, opts.Effort, input, opts.Tools, opts.ServerTools, schema, onStream)
		return compactionReply{text: text}, usage, err
	}
	reply, usage, err := streamCompaction(ctx, client, provider.Request{
		Model:       opts.Model,
		Effort:      opts.Effort,
		Input:       input,
		Tools:       opts.Tools,
		ServerTools: opts.ServerTools,
		// A retry replays this reply, and a tool call needs its reasoning.
		IncludeEncryptedReasoning: true,
	}, onStream)
	if isBadRequest(err) {
		// Ask for plain JSON, without any tools, in case the tools are at fault.
		text, usage2, err2 := callStructuredCompaction(ctx, client, opts.Model, opts.Effort, input, nil, nil, schema, onStream)
		return compactionReply{text: text}, usage.Add(usage2), err2
	}
	return reply, usage, err
}

// isBadRequest reports whether err is an HTTP 400 other than for a request
// that is too long, which would fail again in any form.
func isBadRequest(err error) bool {
	var apiErr *provider.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == 400 && !provider.IsContextLengthError(err)
}

// callStructuredCompaction asks the model for a summary, or for a plan as
// text, and returns its text. onStream receives the number of reasoning bytes
// and the answer streamed so far, each time more arrives.
func callStructuredCompaction(
	ctx context.Context,
	client provider.Client,
	model, effort string,
	input []session.Item,
	tools []provider.ToolDefinition,
	serverTools []provider.ServerTool,
	schema *provider.JSONSchemaFormat,
	onStream func(reasoningBytes int, text string),
) (string, provider.Usage, error) {
	// Keep the same tool definitions (function and server tools), with
	// tool_choice="none" so that no tool runs: many providers then still reuse
	// the prompt cache of tools, system prompt, and history. Leave the tools
	// out only if a provider rejects tool_choice="none" (400).
	hasTools := len(tools) > 0 || len(serverTools) > 0
	req := provider.Request{Model: model, Effort: effort, Input: input, JSONSchema: schema}
	if hasTools {
		withTools := req
		withTools.Tools, withTools.ServerTools, withTools.ToolChoice = tools, serverTools, "none"
		reply, usage, err := streamCompaction(ctx, client, withTools, onStream)
		if !isBadRequest(err) {
			return reply.text, usage, err
		}
		req.DisableTools = true
		reply, usage2, err := streamCompaction(ctx, client, req, onStream)
		return reply.text, usage.Add(usage2), err
	}
	req.DisableTools = true
	reply, usage, err := streamCompaction(ctx, client, req, onStream)
	return reply.text, usage, err
}

// streamCompaction sends one compaction request and collects the reply.
func streamCompaction(ctx context.Context, client provider.Client, req provider.Request, onStream func(reasoningBytes int, text string)) (compactionReply, provider.Usage, error) {
	ch, err := client.StreamResponse(ctx, req)
	if err != nil {
		return compactionReply{}, provider.Usage{}, err
	}
	var (
		reply            compactionReply
		buf, planBuf     strings.Builder
		reasoningBytes   int
		usage            provider.Usage
		completed        bool
		incomplete       bool
		incompleteReason string
		streamErr        error
	)
	for ev := range ch {
		switch ev.Type {
		case provider.EventReasoningDelta:
			reasoningBytes += len(ev.Delta)
			onStream(reasoningBytes, buf.String())
		case provider.EventTextDelta:
			buf.WriteString(ev.Delta)
			onStream(reasoningBytes, buf.String())
		case provider.EventToolCallDelta:
			if ev.ToolName == planTool {
				planBuf.WriteString(ev.Delta)
				onStream(reasoningBytes, planBuf.String())
			}
		case provider.EventItemDone:
			if ev.Item != nil {
				reply.items = append(reply.items, *ev.Item)
				if ev.Item.Kind == session.KindMessage {
					if t := strings.TrimSpace(ev.Item.TextContent()); t != "" {
						reply.text = t
					}
				}
			}
		case provider.EventCompleted:
			completed = true
			if ev.Usage != nil {
				usage = *ev.Usage
			}
		case provider.EventIncomplete:
			incomplete = true
			incompleteReason = ev.IncompleteReason
			if ev.Usage != nil {
				usage = *ev.Usage
			}
		case provider.EventFailed:
			streamErr = ev.Err
		}
	}
	switch {
	case streamErr != nil:
		return compactionReply{}, usage, streamErr
	case ctx.Err() != nil:
		return compactionReply{}, usage, ctx.Err()
	case incomplete:
		if incompleteReason == "" {
			incompleteReason = "incomplete"
		}
		return compactionReply{}, usage, fmt.Errorf("%w (%s)", errIncomplete, incompleteReason)
	case !completed:
		return compactionReply{}, usage, errors.New("compaction stream ended before response.completed")
	}
	if reply.text == "" {
		reply.text = strings.TrimSpace(buf.String())
	}
	return reply, usage, nil
}

// handoffGuidance tells the model what a summary has to carry, and that it
// must not make the work look better than it is.
const handoffGuidance = "You will continue from the summary as if it were the history, so keep what that takes: what the user asked for, every limit and correction they gave (in their own words where the wording matters), what they approved or denied, decisions and why, relevant files and edits, what was verified and how, what failed or is still open, the task list with its step IDs, the open Carried Thoughts with theirs, the next steps, and anything else you would miss. Describe the work exactly as it stands: an attempt is not a success, a guess is not a fact, something you didn't check is unverified, and nothing the user ruled out or left undecided becomes allowed."

// buildCompactionPrompt asks the model for a compaction plan. defaultUpTo is
// the last seq that a plan with default settings can change, or 0 when unknown.
func buildCompactionPrompt(manifest []session.ManifestEntry, prevCP *session.CompactionCheckpoint, defaultUpTo int64, currentTokens int, focusHint string) string {
	var b strings.Builder
	b.WriteString("This is a request from ace, not from the user: compact the context now, before any other work.\n")
	if currentTokens > 0 {
		fmt.Fprintf(&b, "- Current measured input tokens: %d\n", currentTokens)
	}
	fmt.Fprintf(&b, "- Target maximum tokens after compaction: %d\n", TargetMaxTokens)
	if prevCP != nil {
		prevBytes, prevAttachments := checkpointSize(prevCP)
		fmt.Fprintf(&b, "- Previous compaction checkpoint carried in context: up_to_seq=%d, %d item(s), %d bytes, %d attachment(s) (set drop_previous_checkpoint=true to replace it instead of carrying it forward as it is)\n",
			prevCP.UpToSeq, len(prevCP.MaterializedItems), prevBytes, prevAttachments)
	}
	if defaultUpTo > 0 {
		fmt.Fprintf(&b, "- With the default settings, ops can cover seq %d..%d", manifest[0].Seq, defaultUpTo)
		if last := manifest[len(manifest)-1].Seq; last > defaultUpTo {
			fmt.Fprintf(&b, "; what follows (your newest response and its tool results, up to seq %d) stays as it is, so leave it out", last)
		}
		b.WriteString(".\n")
	}
	if strings.TrimSpace(focusHint) != "" {
		fmt.Fprintf(&b, "- The user asked to focus on: %s\n", strings.TrimSpace(focusHint))
	}
	b.WriteString(`
Call compact_context once, and no other tool, with a plan for the items listed below. (If you have no tools now, reply with the plan as JSON instead.)
- Ops act on one seq or a span (from_seq..to_seq); where they overlap, the narrowest wins:
  * "keep" leaves the item word for word, without you retyping it.
  * "drop" removes it and leaves your short "note" in its place.
  * "summarize" replaces the span with your "summary".
- Items that no op covers follow the preset. "tier1_prune_tools" (the default) keeps user and assistant messages and drops tool calls, tool results, and reasoning. "tier2_full" drops everything else and replaces the previous checkpoint, so your summaries must carry all that matters.
- drop_previous_checkpoint=true replaces a previous checkpoint instead of carrying it forward. Ops over its seq range can summarize or drop parts of it, but not keep them.
- With keep_recent_turns=N, only what comes before the latest N turns can be compacted. An op that covers nothing that can be compacted is rejected.
- Tool results are usually the largest and least needed items. Keep word for word what you still have to work from exactly; summarize what you only need to know.
- For summaries: ` + handoffGuidance + `
- The result is measured with the real model and must fit the target. A plan that is invalid or too large comes back to you up to 3 times, and then one full summary is used instead.
- Every original item stays available through session_history, including what you drop or summarize.

Items (sizes are exact):
`)
	for _, m := range manifest {
		fmt.Fprintf(&b, "seq=%d turn=%d kind=%s", m.Seq, m.TurnID, m.Kind)
		if m.Role != "" {
			fmt.Fprintf(&b, " role=%s", m.Role)
		}
		if m.Tool != "" {
			fmt.Fprintf(&b, " tool=%s", m.Tool)
		}
		fmt.Fprintf(&b, " bytes=%d lines=%d | %s\n", m.Bytes, m.Lines, m.Preview)
	}
	return b.String()
}

func isFenceInfoString(tag string) bool {
	for _, r := range tag {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func stripCodeFence(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	ticks := 0
	for ticks < len(s) && s[ticks] == '`' {
		ticks++
	}
	fence := s[:ticks]
	rest := s[ticks:]
	if strings.HasSuffix(rest, fence) {
		rest = rest[:len(rest)-ticks]
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			if !isFenceInfoString(strings.TrimSpace(rest[:idx])) {
				return s
			}
			rest = rest[idx+1:]
		} else if braceIdx := strings.IndexByte(rest, '{'); braceIdx >= 0 {
			if isFenceInfoString(strings.TrimSpace(rest[:braceIdx])) {
				rest = rest[braceIdx:]
			}
		}
		return strings.TrimSpace(rest)
	}
	return s
}
