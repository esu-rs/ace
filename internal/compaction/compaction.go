package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// them (never running them) so the tool definitions, and with them the
	// prompt cache, match the main model's requests.
	ServerTools  []provider.ServerTool
	CurrentInput int    // exact input size of the active context, or 0 when unknown
	FocusHint    string // optional user focus hint for manual compaction
	TurnID       int
	StepID       string
	OnUsage      func(provider.Usage)
	OnProgress   func(Progress)
}

// Progress is a truthful compaction-pipeline update. Token measurements are
// present only after an exact provider probe; no percentage is inferred.
type Progress struct {
	Stage          string `json:"stage"`
	Detail         string `json:"detail"`
	Attempt        int    `json:"attempt,omitempty"`
	Attempts       int    `json:"attempts,omitempty"`
	ModelAuthored  bool   `json:"model_authored,omitempty"`
	Fallback       bool   `json:"fallback,omitempty"`
	MeasuredTokens int    `json:"measured_tokens,omitempty"`
	HasMeasurement bool   `json:"has_measurement,omitempty"`
	FitsTarget     bool   `json:"fits_target,omitempty"`
}

func reportProgress(opts Options, progress Progress) {
	if opts.OnProgress != nil {
		opts.OnProgress(progress)
	}
}

// Outcome describes a committed compaction checkpoint.
type Outcome struct {
	Checkpoint   session.CompactionCheckpoint
	TotalUsage   provider.Usage
	UsedFallback bool
}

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
			"minimum": 0
		},
		"drop_previous_checkpoint": {
			"type": "boolean",
			"description": "Set true to discard/replace previously compacted checkpoint items instead of carrying them forward."
		},
		"include_tail": {
			"type": "boolean",
			"description": "Set true only when the protected newest response and its tool results alone exceed the token target and must also be compacted."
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
					"from_seq": { "type": "integer", "minimum": 1 },
					"to_seq": { "type": "integer", "minimum": 1 },
					"note": { "type": "string" },
					"summary": { "type": "string" }
				}
			}
		}
	}
}`)

// MaterializePlan deterministically builds protocol-safe replacement items for
// all active items up to the computed cutoff sequence, preserving verbatim
// bytes from store for kept items and never leaving orphan tool_calls or
// broken encrypted reasoning bindings.
//
// Unless keep_recent_turns selects the cutoff, the newest model response and
// everything after it (its tool results, which the model has not answered
// yet) stay uncompacted; when that would leave nothing to compact, the cutoff
// falls back to the end of the active context.
func MaterializePlan(store *session.Store, plan Plan) (materialized []session.Item, upToSeq int64, err error) {
	return materializePlan(store, plan, !plan.IncludeTail)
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

func materializePlan(store *session.Store, plan Plan, protectTail bool) (materialized []session.Item, upToSeq int64, err error) {
	switch plan.Preset {
	case "", "tier1_prune_tools", "tier2_full":
	default:
		return nil, 0, fmt.Errorf("invalid compaction preset %q", plan.Preset)
	}
	switch plan.DefaultAction {
	case "", "tier1_prune_tools", "drop", "keep":
	default:
		return nil, 0, fmt.Errorf("invalid compaction default_action %q", plan.DefaultAction)
	}
	if plan.KeepRecentTurns < 0 {
		return nil, 0, fmt.Errorf("invalid negative keep_recent_turns %d", plan.KeepRecentTurns)
	}

	active := store.ActiveSequencedItems()
	prevCP, _ := store.LastCompaction()
	droppingPrev := prevCP != nil && (plan.Preset == "tier2_full" || plan.DropPreviousCheckpoint)

	if len(active) == 0 {
		return nil, 0, errors.New("no active items available to compact")
	}

	for _, op := range plan.Ops {
		if op.FromSeq <= 0 || op.ToSeq < op.FromSeq {
			return nil, 0, fmt.Errorf("invalid compaction op range %d..%d", op.FromSeq, op.ToSeq)
		}
		switch op.Action {
		case session.CompactKeep, session.CompactDrop, session.CompactSummarize:
		default:
			return nil, 0, fmt.Errorf("unknown compaction action %q", op.Action)
		}
	}

	cutoffIdx, upToSeq, err := computeCutoff(active, prevCP, plan, droppingPrev, protectTail)
	if err != nil {
		return nil, 0, err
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
			return nil, 0, fmt.Errorf("ops[%d] keeps seq %d..%d, but seq 1..%d belong to the previous checkpoint that this plan replaces and cannot be kept; summarize them, or leave drop_previous_checkpoint false to carry the checkpoint forward",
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
			return nil, 0, fmt.Errorf("ops[%d] (%s %d..%d) covers no item this compaction can change; %s", i, op.Action, op.FromSeq, op.ToSeq, describeCompactable())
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
				out = append(out, tombstone(sg.from, sg.to, "previously compacted context, replaced by this compaction; originals remain retrievable via session_history"))
				continue
			}
			op := ops[sg.op]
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
			return nil, 0, fmt.Errorf("unknown compaction action %q", op.Action)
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
	return out, upToSeq, nil
}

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
				return -1, 0, errors.New("unable to find a protocol-clean compaction boundary")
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
				return -1, 0, errors.New("unable to find a protocol-clean compaction boundary")
			}
		}
	}

	if cutoffIdx >= 0 {
		return cutoffIdx, active[cutoffIdx].Seq, nil
	}
	if droppingPrev {
		return -1, prevCP.UpToSeq, nil
	}
	return -1, 0, errors.New("unable to find a protocol-clean compaction boundary")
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
			Text: fmt.Sprintf("[Kept verbatim | turn %d seq %d | tool_result %s (%s)]\n%s", si.TurnID, si.Seq, it.ToolName, it.CallID, it.OutputText),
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
				Text: fmt.Sprintf("[Kept verbatim | turn %d seq %d | server tool %s]\n%s", si.TurnID, si.Seq, it.ToolName, session.ParseServerToolCall(it).Text(0)),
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

// isFatalCompactionErr reports errors that must end compaction at once:
// cancellation and TLS downgrades (which need the human).
func isFatalCompactionErr(ctx context.Context, err error) bool {
	var tlsErr *provider.TLSDowngradeError
	return ctx.Err() != nil || errors.As(err, &tlsErr)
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
	reportProgress(opts, Progress{Stage: "materializing", Detail: "Preparing the model-authored candidate", ModelAuthored: true})
	materialized, upToSeq, err := MaterializePlan(store, plan)
	if err != nil {
		return false, 0, provider.Usage{}, session.CompactionCheckpoint{}, err
	}
	candidate := buildCandidateContext(store, opts.SystemPrompt, materialized, upToSeq)

	reportProgress(opts, Progress{Stage: "token_probe", Detail: "Probing the candidate with the model's exact token counter", ModelAuthored: true})
	afterTokens, probeUsage, err = probeCandidate(ctx, client, opts, candidate)
	if opts.OnUsage != nil && probeUsage != (provider.Usage{}) {
		opts.OnUsage(probeUsage)
	}
	if err != nil {
		if provider.IsContextLengthError(err) && !isFatalCompactionErr(ctx, err) {
			reportProgress(opts, Progress{Stage: "probe_over_window", Detail: "The probe exceeded the model context window; no exact token count is available", ModelAuthored: true})
			// Still larger than the context window: signal over-window without
			// fabricating a token count.
			return false, -1, probeUsage, session.CompactionCheckpoint{}, nil
		}
		return false, 0, probeUsage, session.CompactionCheckpoint{}, err
	}
	reportProgress(opts, Progress{
		Stage: "measured", Detail: "Exact token probe completed", ModelAuthored: true,
		MeasuredTokens: afterTokens, HasMeasurement: true, FitsTarget: afterTokens <= TargetMaxTokens,
	})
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
	reportProgress(opts, Progress{Stage: "committing", Detail: "Writing the verified compaction checkpoint", ModelAuthored: true})
	if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
		return false, afterTokens, probeUsage, session.CompactionCheckpoint{}, err
	}
	return true, afterTokens, probeUsage, cp, nil
}

// RunAutoOrManual runs agent-authored compaction riding the warm active prefix
// cache using the pinned main model, verifies with ProbeInputTokens (zero
// heuristics), retries up to MaxTrimRetries (3) times if over 100k tokens, and
// falls back automatically to a Tier 2 full summary if still over budget.
//
// When the context is too large for any model call (the provider rejects
// the planning or summary call as longer than the context window), it falls
// back to model-free compaction instead: the Tier 1 default, then dropping
// everything compactable with tombstones, each verified by the token probe.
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
	reportProgress(opts, Progress{
		Stage: "planning", Detail: "Starting a model-authored compaction plan",
		Attempt: 1, Attempts: MaxTrimRetries + 1, ModelAuthored: true,
	})

	// Ride the warm active prefix cache!
	prevCP, _ := store.LastCompaction()
	compThread := store.ActiveContext(opts.SystemPrompt)
	compThread = append(compThread, session.Item{
		Kind:  session.KindMessage,
		Role:  session.RoleUser,
		Parts: []session.ContentPart{{Kind: session.PartText, Text: buildCompactionPrompt(manifest, prevCP, opts.CurrentInput, opts.FocusHint)}},
	})

	var totalUsage provider.Usage
	addUsage := func(u provider.Usage) {
		if u == (provider.Usage{}) {
			return
		}
		totalUsage = addProviderUsage(totalUsage, u)
		if opts.OnUsage != nil {
			opts.OnUsage(u)
		}
	}

	active := store.ActiveSequencedItems()
	lastSeq := int64(0)
	if len(active) > 0 {
		lastSeq = active[len(active)-1].Seq
	}
	attempts := 0
	cause := ""
	skipTailProtectedFallback := false
	for attempt := 0; attempt <= MaxTrimRetries; attempt++ {
		attempts = attempt + 1
		reportProgress(opts, Progress{
			Stage: "planning", Detail: "Requesting or revising the compaction plan",
			Attempt: attempts, Attempts: MaxTrimRetries + 1, ModelAuthored: true,
		})
		planText, u, err := callStructuredCompaction(ctx, client, opts.Model, opts.Effort, compThread, opts.Tools, opts.ServerTools, &provider.JSONSchemaFormat{
			Name:        "ace_compaction_plan",
			Description: "Declarative keep/drop/summarize compaction plan",
			Schema:      compactionPlanSchema,
			Strict:      true,
		})
		addUsage(u)
		if err != nil {
			if isFatalCompactionErr(ctx, err) {
				return Outcome{TotalUsage: totalUsage}, err
			}
			if provider.IsContextLengthError(err) {
				if attempt == 0 {
					return runModelFreeFallback(ctx, client, store, opts, &totalUsage, addUsage, attempt,
						"the context is too large for a model call to plan the compaction")
				}
				cause = "a compaction planning retry exceeded the model's context window"
				break
			}
			cause = fmt.Sprintf("the planning call failed: %v", err)
			break // Fall through to automatic Tier 2 full summary fallback.
		}
		reportProgress(opts, Progress{
			Stage: "plan_ready", Detail: "Model-authored plan received; preparing its candidate",
			Attempt: attempts, Attempts: MaxTrimRetries + 1, ModelAuthored: true,
		})

		// Append assistant plan reply to keep warm prefix cache on any trim retry.
		compThread = append(compThread, session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleAssistant,
			Parts: []session.ContentPart{{Kind: session.PartText, Text: planText}},
		})
		retry := func(format string, args ...any) {
			compThread = append(compThread, session.Item{
				Kind:  session.KindMessage,
				Role:  session.RoleUser,
				Parts: []session.ContentPart{{Kind: session.PartText, Text: fmt.Sprintf(format, args...)}},
			})
		}

		var plan Plan
		if err := json.Unmarshal([]byte(stripCodeFence(planText)), &plan); err != nil {
			cause = fmt.Sprintf("the plan was not valid JSON (%v)", err)
			if attempt < MaxTrimRetries {
				retry("Invalid JSON plan (%v). Return valid JSON matching the schema. Target: <= %d tokens.", err, TargetMaxTokens)
				continue
			}
			break
		}

		materialized, upToSeq, err := MaterializePlan(store, plan)
		if err != nil {
			cause = fmt.Sprintf("the plan could not be applied (%v)", err)
			if attempt < MaxTrimRetries {
				retry("Compaction plan could not be materialized (%v). Revise and return a valid plan targeting <= %d tokens.", err, TargetMaxTokens)
				continue
			}
			break
		}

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
		reportProgress(opts, Progress{
			Stage: "token_probe", Detail: "Probing this plan with the model's exact token counter",
			Attempt: attempts, Attempts: MaxTrimRetries + 1, ModelAuthored: true,
		})
		tokens, probeUsage, err := probeCandidate(ctx, client, opts, candidate)
		addUsage(probeUsage)
		if err != nil {
			if isFatalCompactionErr(ctx, err) {
				return Outcome{TotalUsage: totalUsage}, err
			}
			if provider.IsContextLengthError(err) {
				reportProgress(opts, Progress{
					Stage: "probe_over_window", Detail: "The exact probe exceeded the model context window; no token count is available",
					Attempt: attempts, Attempts: MaxTrimRetries + 1, ModelAuthored: true,
				})
			}
			if !provider.IsContextLengthError(err) {
				cause = fmt.Sprintf("the token probe failed: %v", err)
				break
			}
			cause = "the compacted context was still larger than the model's context window"
			if tailKept && droppedAllCompactable {
				skipTailProtectedFallback = true
				break
			}
			if attempt < MaxTrimRetries {
				tailHint := ""
				if tailKept {
					tailHint = fmt.Sprintf(" Note: seq %d..%d (the newest response and its tool results) stayed uncompacted; if that protected tail alone is too large, set include_tail=true.", firstUncompacted, lastSeq)
				}
				retry("The compacted context is still larger than the model's context window (retry %d of %d). Drop or summarize much more and return a revised JSON plan targeting <= %d tokens.%s", attempt+1, MaxTrimRetries, TargetMaxTokens, tailHint)
			}
			continue
		}
		reportProgress(opts, Progress{
			Stage: "measured", Detail: "Exact token probe completed",
			Attempt: attempts, Attempts: MaxTrimRetries + 1, ModelAuthored: true,
			MeasuredTokens: tokens, HasMeasurement: true, FitsTarget: tokens <= TargetMaxTokens,
		})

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
			reportProgress(opts, Progress{
				Stage: "committing", Detail: "Writing the verified compaction checkpoint",
				Attempt: attempts, Attempts: MaxTrimRetries + 1, ModelAuthored: true,
			})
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
				tailHint = fmt.Sprintf(" Note: seq %d..%d (the newest response and its tool results) stayed uncompacted; if that protected tail alone exceeds %d tokens, set include_tail=true.", firstUncompacted, lastSeq, TargetMaxTokens)
			}
			// Give only exact current and target — no per-span heuristic counts.
			retry("Compacted context measured %d tokens, exceeding the maximum target of %d tokens (retry %d of %d). Trim further (drop or summarize more spans) and return a revised JSON plan.%s",
				tokens, TargetMaxTokens, attempt+1, MaxTrimRetries, tailHint)
		}
	}

	// Automatic Tier 2 full summary fallback.
	return runFullSummaryFallback(ctx, client, store, opts, &totalUsage, addUsage, attempts-1, cause, skipTailProtectedFallback)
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
	totalUsage *provider.Usage,
	addUsage func(provider.Usage),
	retries int,
	cause string,
	skipTailProtected bool,
) (Outcome, error) {
	reportProgress(opts, Progress{
		Stage: "fallback_summary", Detail: "Switching to the model-authored full-summary fallback",
		ModelAuthored: true, Fallback: true,
	})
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
					"Automatic full-summary fallback: write one concise, self-contained handoff summary covering %s: the user's goals, hard constraints, user corrections, decisions made and why, files changed, verification status, open problems, and exact next steps. %s Keep it well under %d tokens. All verbatim history remains retrievable via session_history.",
					scopeDesc, tailNote, TargetMaxTokens,
				),
			}},
		})

		reportProgress(opts, Progress{
			Stage: "fallback_summary", Detail: "Asking the model to write a full-session handoff summary",
			Attempt: summaryAttempt + 1, Attempts: len(tailModes), ModelAuthored: true, Fallback: true,
		})
		summaryText, u, err := callStructuredCompaction(ctx, client, opts.Model, opts.Effort, fallbackThread, opts.Tools, opts.ServerTools, nil)
		addUsage(u)
		if err != nil {
			if !isFatalCompactionErr(ctx, err) && provider.IsContextLengthError(err) {
				return runModelFreeFallback(ctx, client, store, opts, totalUsage, addUsage, retries+1,
					"the context is too large for a model call to write a summary")
			}
			return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("automatic full-summary fallback failed: %w", err)
		}

		summaryText = strings.TrimSpace(summaryText)
		if summaryText == "" {
			summaryText = fmt.Sprintf("Session history seq %d..%d compacted; query exact records via session_history.", spanStart, upToSeq)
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
		reportProgress(opts, Progress{
			Stage: "token_probe", Detail: "Probing the full-summary candidate with the exact token counter",
			Attempt: summaryAttempt + 1, Attempts: len(tailModes), ModelAuthored: true, Fallback: true,
		})
		tokens, probeU, probeErr := probeCandidate(ctx, client, opts, candidate)
		addUsage(probeU)
		if probeErr != nil {
			if isFatalCompactionErr(ctx, probeErr) {
				return Outcome{TotalUsage: *totalUsage}, probeErr
			}
			if provider.IsContextLengthError(probeErr) {
				reportProgress(opts, Progress{
					Stage: "probe_over_window", Detail: "The summary probe exceeded the model context window; no token count is available",
					Attempt: summaryAttempt + 1, Attempts: len(tailModes), ModelAuthored: true, Fallback: true,
				})
				if protectTail && upToSeq < lastSeq {
					// The protected tail alone exceeded the context window; retry
					// full summary across the entire session including the tail.
					continue
				}
				return runModelFreeFallback(ctx, client, store, opts, totalUsage, addUsage, retries+1,
					"even the full summary left the context larger than the model's context window")
			}
			return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("verify full-summary compaction token budget: %w", probeErr)
		}
		reportProgress(opts, Progress{
			Stage: "measured", Detail: "Exact token probe completed",
			Attempt: summaryAttempt + 1, Attempts: len(tailModes), ModelAuthored: true, Fallback: true,
			MeasuredTokens: tokens, HasMeasurement: true, FitsTarget: tokens <= TargetMaxTokens,
		})
		if tokens > TargetMaxTokens {
			if protectTail && upToSeq < lastSeq {
				// The protected tail alone kept the compacted context over 100k;
				// retry full summary across the entire session including the tail.
				continue
			}
			return runModelFreeFallback(ctx, client, store, opts, totalUsage, addUsage, retries+1,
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
		reportProgress(opts, Progress{
			Stage: "committing", Detail: "Writing the verified full-summary checkpoint",
			Attempt: summaryAttempt + 1, Attempts: len(tailModes), ModelAuthored: true, Fallback: true,
		})
		if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
			return Outcome{TotalUsage: *totalUsage}, err
		}
		return Outcome{
			Checkpoint:   cp,
			TotalUsage:   *totalUsage,
			UsedFallback: true,
		}, nil
	}
	return runModelFreeFallback(ctx, client, store, opts, totalUsage, addUsage, retries+1, cause)
}

// runModelFreeFallback compacts without any model call, for a context too
// large for one. It tries, in order, until one fits TargetMaxTokens: the
// Tier 1 default (prune tool traffic and reasoning, keep messages), dropping
// everything compactable with tombstones, and the same without protecting
// the newest model response. Originals stay retrievable via session_history.
func runModelFreeFallback(
	ctx context.Context,
	client provider.Client,
	store *session.Store,
	opts Options,
	totalUsage *provider.Usage,
	addUsage func(provider.Usage),
	retries int,
	cause string,
) (Outcome, error) {
	reportProgress(opts, Progress{
		Stage: "fallback_model_free", Detail: "Starting model-free fallback candidates",
		Fallback: true,
	})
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
	for fallbackAttempt, st := range steps {
		reportProgress(opts, Progress{
			Stage: "fallback_model_free", Detail: "Preparing and probing candidate: " + st.desc,
			Attempt: fallbackAttempt + 1, Attempts: len(steps), Fallback: true,
		})
		materialized, upToSeq, err := materializePlan(store, st.plan, st.protectTail)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", st.desc, err))
			continue
		}
		candidate := buildCandidateContext(store, opts.SystemPrompt, materialized, upToSeq)
		reportProgress(opts, Progress{
			Stage: "token_probe", Detail: "Exact token probe for model-free candidate: " + st.desc,
			Attempt: fallbackAttempt + 1, Attempts: len(steps), Fallback: true,
		})
		tokens, u, err := probeCandidate(ctx, client, opts, candidate)
		addUsage(u)
		if err != nil {
			if isFatalCompactionErr(ctx, err) {
				return Outcome{TotalUsage: *totalUsage}, err
			}
			if provider.IsContextLengthError(err) {
				reportProgress(opts, Progress{
					Stage: "probe_over_window", Detail: "This candidate exceeded the model context window; no token count is available",
					Attempt: fallbackAttempt + 1, Attempts: len(steps), Fallback: true,
				})
				failures = append(failures, st.desc+": still larger than the context window")
				continue
			}
			return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("verify model-free compaction token budget: %w", err)
		}
		reportProgress(opts, Progress{
			Stage: "measured", Detail: "Exact token probe completed for " + st.desc,
			Attempt: fallbackAttempt + 1, Attempts: len(steps), Fallback: true,
			MeasuredTokens: tokens, HasMeasurement: true, FitsTarget: tokens <= TargetMaxTokens,
		})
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
		reportProgress(opts, Progress{
			Stage: "committing", Detail: "Writing the verified model-free checkpoint",
			Attempt: fallbackAttempt + 1, Attempts: len(steps), Fallback: true,
		})
		if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
			return Outcome{TotalUsage: *totalUsage}, err
		}
		return Outcome{Checkpoint: cp, TotalUsage: *totalUsage, UsedFallback: true}, nil
	}
	return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("model-free compaction failed (%s): %s", cause, strings.Join(failures, "; "))
}

func addProviderUsage(a, b provider.Usage) provider.Usage {
	return provider.Usage{
		InputTokens:      a.InputTokens + b.InputTokens,
		CachedTokens:     a.CachedTokens + b.CachedTokens,
		CacheWriteTokens: a.CacheWriteTokens + b.CacheWriteTokens,
		OutputTokens:     a.OutputTokens + b.OutputTokens,
		ReasoningTokens:  a.ReasoningTokens + b.ReasoningTokens,
		TotalTokens:      a.TotalTokens + b.TotalTokens,
		CostUSD:          a.CostUSD + b.CostUSD,
	}
}

func callStructuredCompaction(
	ctx context.Context,
	client provider.Client,
	model, effort string,
	input []session.Item,
	tools []provider.ToolDefinition,
	serverTools []provider.ServerTool,
	schema *provider.JSONSchemaFormat,
) (string, provider.Usage, error) {
	// Keep identical tool definitions (function and server tools) with
	// tool_choice="none" so upstream prompt caches over [tools + system +
	// active history] stay hot during compaction and no tool runs; fall back
	// to DisableTools only if a provider rejects tool_choice="none" (400).
	hasTools := len(tools) > 0 || len(serverTools) > 0
	runOnce := func(disableTools bool) (string, provider.Usage, error) {
		req := provider.Request{
			Model:        model,
			Effort:       effort,
			Input:        input,
			DisableTools: disableTools,
			JSONSchema:   schema,
		}
		if !disableTools && hasTools {
			req.Tools = tools
			req.ServerTools = serverTools
			req.ToolChoice = "none"
		}
		ch, err := client.StreamResponse(ctx, req)
		if err != nil {
			return "", provider.Usage{}, err
		}
		var (
			buf              strings.Builder
			finalText        string
			usage            provider.Usage
			completed        bool
			incomplete       bool
			incompleteReason string
			streamErr        error
		)
		for ev := range ch {
			switch ev.Type {
			case provider.EventTextDelta:
				buf.WriteString(ev.Delta)
			case provider.EventItemDone:
				if ev.Item != nil && ev.Item.Kind == session.KindMessage {
					if t := ev.Item.TextContent(); t != "" {
						finalText = t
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
		if streamErr != nil {
			return "", usage, streamErr
		}
		if ctx.Err() != nil {
			return "", usage, ctx.Err()
		}
		if incomplete {
			if incompleteReason == "" {
				incompleteReason = "incomplete"
			}
			return "", usage, fmt.Errorf("compaction response ended incomplete (%s)", incompleteReason)
		}
		if !completed {
			return "", usage, errors.New("compaction stream ended before response.completed")
		}
		text := strings.TrimSpace(finalText)
		if text == "" {
			text = strings.TrimSpace(buf.String())
		}
		return text, usage, nil
	}

	text, usage, err := runOnce(!hasTools)
	if err != nil && hasTools {
		var apiErr *provider.APIError
		// A 400 may mean the provider rejects tool_choice="none"; retry without
		// tools, unless the request was simply too long, which would fail again.
		if errors.As(err, &apiErr) && apiErr.StatusCode == 400 && !provider.IsContextLengthError(err) {
			text2, usage2, err2 := runOnce(true)
			return text2, addProviderUsage(usage, usage2), err2
		}
	}
	return text, usage, err
}

func buildCompactionPrompt(manifest []session.ManifestEntry, prevCP *session.CompactionCheckpoint, currentTokens int, focusHint string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Context compaction required.\n")
	if currentTokens > 0 {
		fmt.Fprintf(&b, "- Current measured input tokens: %d\n", currentTokens)
	}
	fmt.Fprintf(&b, "- Target maximum tokens after compaction: %d\n", TargetMaxTokens)
	if prevCP != nil {
		prevBytes := 0
		prevAttachments := 0
		for _, it := range prevCP.MaterializedItems {
			prevBytes += len(it.TextContent())
			for _, p := range it.Parts {
				if p.Kind != session.PartText {
					prevBytes += len(p.DataBase64)
					prevAttachments++
				}
			}
		}
		fmt.Fprintf(&b, "- Previous compaction checkpoint carried in context: up_to_seq=%d, %d item(s), %d bytes, %d attachment(s) (set drop_previous_checkpoint=true to fold/replace it instead of carrying it forward verbatim)\n",
			prevCP.UpToSeq, len(prevCP.MaterializedItems), prevBytes, prevAttachments)
	}
	if strings.TrimSpace(focusHint) != "" {
		fmt.Fprintf(&b, "- User focus hint: %s\n", strings.TrimSpace(focusHint))
	}
	b.WriteString(`
Return a JSON compaction plan over the active sequence items below.
- Default Tier 1 ("tier1_prune_tools") keeps user and assistant messages verbatim and prunes tool and reasoning traffic.
- Tier 2 ("tier2_full") drops every item no op covers, and replaces the previous checkpoint, so your summarize ops carry what matters.
- Set drop_previous_checkpoint=true to replace a previous checkpoint instead of carrying it forward verbatim. Ops over its seq range may summarize or drop parts of it (not keep them); parts no op covers become tombstones.
- Override any seq or span (from_seq..to_seq) with:
  * "keep": preserve the original item verbatim (no need to re-type it)
  * "drop": remove it, leaving a tombstone with your short "note"
  * "summarize": replace the span with your concise "summary"
  When spans overlap, the narrowest one wins.
- What to preserve in your keep/summarize ops: the user's goals, hard constraints, user corrections, decisions made and why, relevant file paths and edits, verification status, open errors or blockers, and unfinished work.
- What can be compacted: with keep_recent_turns=0 and include_tail=false (the default), everything except the newest model response and its tool results; with keep_recent_turns=N, everything before the latest N turns. Set include_tail=true only if the protected tail alone exceeds the token target. An op that covers no compactable item is rejected.
- The result is measured with the real model and must fit the target. An invalid or oversized plan is sent back for revision up to 3 times; after that, an automatic full summary is used instead.
- Every original item, including dropped and summarized spans, stays permanently stored and retrievable via session_history.

Active item manifest (factual byte/line counts):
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
