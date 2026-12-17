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
	CurrentInput int    // exact usage.input_tokens from the preceding API response
	FocusHint    string // optional user focus hint for manual compaction
	TurnID       int
	StepID       string
	OnUsage      func(provider.Usage)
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
	"required": ["preset", "default_action", "keep_recent_turns", "drop_previous_checkpoint", "reason", "ops"],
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
func MaterializePlan(store *session.Store, plan Plan) (materialized []session.Item, upToSeq int64, err error) {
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

	cutoffIdx := len(active) - 1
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
			return nil, 0, fmt.Errorf(
				"keep_recent_turns=%d leaves 0 of %d active turn(s) eligible for compaction; set keep_recent_turns between 0 and %d",
				plan.KeepRecentTurns, len(turnSet), len(turnSet)-1,
			)
		} else {
			cutoffIdx = -1
		}
	}

	var target []session.SequencedItem
	if cutoffIdx >= 0 {
		// Ensure cutoff never splits an assistant response or separates a function_call from its function_call_output.
		cutoffIdx = adjustCutoffToCleanBoundary(active, cutoffIdx)
		if cutoffIdx < 0 && !droppingPrev {
			return nil, 0, errors.New("unable to find a protocol-clean compaction boundary")
		}
	}

	if cutoffIdx >= 0 {
		target = active[:cutoffIdx+1]
		upToSeq = target[len(target)-1].Seq
	} else if droppingPrev {
		upToSeq = prevCP.UpToSeq
	} else {
		return nil, 0, errors.New("unable to find a protocol-clean compaction boundary")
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

	var out []session.Item
	if prevCP != nil && !droppingPrev {
		for _, item := range prevCP.MaterializedItems {
			out = append(out, item.Clone())
		}
	} else if droppingPrev && prevCP != nil {
		// Emit any explicit summarize/drop ops targeting the discarded prior
		// checkpoint range (1..prevCP.UpToSeq) that do not overlap target.
		type indexedOp struct {
			idx int
			op  session.CompactionOp
		}
		var priorOps []indexedOp
		priorCeiling := prevCP.UpToSeq
		if len(target) > 0 && target[0].Seq-1 < priorCeiling {
			priorCeiling = target[0].Seq - 1
		}
		for idx, op := range ops {
			if op.FromSeq <= priorCeiling && (len(target) == 0 || op.ToSeq < target[0].Seq) {
				priorOps = append(priorOps, indexedOp{idx: idx, op: op})
			}
		}
		sort.SliceStable(priorOps, func(i, j int) bool {
			return priorOps[i].op.FromSeq < priorOps[j].op.FromSeq
		})
		for _, po := range priorOps {
			summaryEmitted[po.idx] = true
			spanFrom := po.op.FromSeq
			if spanFrom < 1 {
				spanFrom = 1
			}
			spanTo := po.op.ToSeq
			if spanTo > priorCeiling {
				spanTo = priorCeiling
			}
			switch po.op.Action {
			case session.CompactSummarize:
				body := strings.TrimSpace(po.op.Summary)
				if body == "" {
					body = "(summary omitted; inspect originals via session_history)"
				}
				out = append(out, session.Item{
					Kind: session.KindMessage,
					Role: session.RoleUser,
					Parts: []session.ContentPart{{
						Kind: session.PartText,
						Text: fmt.Sprintf("[Summary of seq %d..%d]\n%s", spanFrom, spanTo, body),
					}},
				})
			case session.CompactDrop:
				note := strings.TrimSpace(po.op.Note)
				if note == "" {
					note = "compacted out; original content remains retrievable via session_history"
				}
				out = append(out, session.Item{
					Kind: session.KindMessage,
					Role: session.RoleUser,
					Parts: []session.ContentPart{{
						Kind: session.PartText,
						Text: fmt.Sprintf("[Dropped seq %d..%d: %s]", spanFrom, spanTo, note),
					}},
				})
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
		note := strings.TrimSpace(dropNote)
		if note == "" {
			note = "compacted out; original content remains retrievable via session_history"
		}
		var label string
		if dropStart == dropEnd {
			label = fmt.Sprintf("[Dropped seq %d: %s]", dropStart, note)
		} else {
			label = fmt.Sprintf("[Dropped seq %d..%d: %s]", dropStart, dropEnd, note)
		}
		out = append(out, session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleUser,
			Parts: []session.ContentPart{{Kind: session.PartText, Text: label}},
		})
		dropStart, dropEnd, dropNote = 0, 0, ""
	}

	minSpanSeq := int64(1)
	if len(target) > 0 && !droppingPrev {
		minSpanSeq = target[0].Seq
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
			body := strings.TrimSpace(op.Summary)
			if body == "" {
				body = "(summary omitted; inspect originals via session_history)"
			}
			spanFrom := op.FromSeq
			if spanFrom < minSpanSeq {
				spanFrom = minSpanSeq
			}
			spanTo := op.ToSeq
			if spanTo > upToSeq {
				spanTo = upToSeq
			}
			out = append(out, session.Item{
				Kind: session.KindMessage,
				Role: session.RoleUser,
				Parts: []session.ContentPart{{
					Kind: session.PartText,
					Text: fmt.Sprintf("[Summary of seq %d..%d]\n%s", spanFrom, spanTo, body),
				}},
			})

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

func isAssistantStepItem(it session.Item) bool {
	return it.Kind == session.KindReasoning ||
		it.Kind == session.KindToolCall ||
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

// VerifyAndCommitAgentPlan materializes and exact-probes a plan submitted via
// the agent's compact_context tool. If it fits within TargetMaxTokens (100k),
// it commits the checkpoint immediately; otherwise it returns exact measured
// input_tokens so the agent can trim further.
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
	materialized, upToSeq, err := MaterializePlan(store, plan)
	if err != nil {
		return false, 0, provider.Usage{}, session.CompactionCheckpoint{}, err
	}
	candidate := buildCandidateContext(store, opts.SystemPrompt, materialized, upToSeq)

	probeUsage, err = client.ProbeInputTokens(ctx, provider.Request{
		Model:  opts.Model,
		Effort: opts.Effort,
		Input:  candidate,
		Tools:  opts.Tools,
	})
	if err != nil {
		return false, 0, provider.Usage{}, session.CompactionCheckpoint{}, err
	}
	if opts.OnUsage != nil {
		opts.OnUsage(probeUsage)
	}
	afterTokens = probeUsage.InputTokens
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
	if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
		return false, afterTokens, probeUsage, session.CompactionCheckpoint{}, err
	}
	return true, afterTokens, probeUsage, cp, nil
}

// RunAutoOrManual runs agent-authored compaction riding the warm active prefix
// cache using the pinned main model, verifies with ProbeInputTokens (zero
// heuristics), retries up to MaxTrimRetries (3) times if over 100k tokens, and
// falls back automatically to a Tier 2 full summary if still over budget.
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
		totalUsage.InputTokens += u.InputTokens
		totalUsage.CachedTokens += u.CachedTokens
		totalUsage.CacheWriteTokens += u.CacheWriteTokens
		totalUsage.OutputTokens += u.OutputTokens
		totalUsage.ReasoningTokens += u.ReasoningTokens
		totalUsage.TotalTokens += u.TotalTokens
		totalUsage.CostUSD += u.CostUSD
		if opts.OnUsage != nil {
			opts.OnUsage(u)
		}
	}

	for attempt := 0; attempt <= MaxTrimRetries; attempt++ {
		planText, u, err := callStructuredCompaction(ctx, client, opts.Model, opts.Effort, compThread, opts.Tools, &provider.JSONSchemaFormat{
			Name:        "ace_compaction_plan",
			Description: "Declarative keep/drop/summarize compaction plan",
			Schema:      compactionPlanSchema,
			Strict:      true,
		})
		addUsage(u)
		if err != nil {
			var tlsErr *provider.TLSDowngradeError
			if errors.As(err, &tlsErr) || ctx.Err() != nil {
				return Outcome{TotalUsage: totalUsage}, err
			}
			break // Fall through to automatic Tier 2 full summary fallback.
		}

		// Append assistant plan reply to keep warm prefix cache on any trim retry.
		compThread = append(compThread, session.Item{
			Kind:  session.KindMessage,
			Role:  session.RoleAssistant,
			Parts: []session.ContentPart{{Kind: session.PartText, Text: planText}},
		})

		var plan Plan
		if err := json.Unmarshal([]byte(stripCodeFence(planText)), &plan); err != nil {
			if attempt < MaxTrimRetries {
				compThread = append(compThread, session.Item{
					Kind:  session.KindMessage,
					Role:  session.RoleUser,
					Parts: []session.ContentPart{{Kind: session.PartText, Text: fmt.Sprintf("Invalid JSON plan (%v). Return valid JSON matching the schema. Target: <= %d tokens.", err, TargetMaxTokens)}},
				})
				continue
			}
			break
		}

		materialized, upToSeq, err := MaterializePlan(store, plan)
		if err != nil {
			if attempt < MaxTrimRetries {
				compThread = append(compThread, session.Item{
					Kind:  session.KindMessage,
					Role:  session.RoleUser,
					Parts: []session.ContentPart{{Kind: session.PartText, Text: fmt.Sprintf("Compaction plan could not be materialized (%v). Revise and return a valid plan targeting <= %d tokens.", err, TargetMaxTokens)}},
				})
				continue
			}
			break
		}

		candidate := buildCandidateContext(store, opts.SystemPrompt, materialized, upToSeq)
		probeUsage, err := client.ProbeInputTokens(ctx, provider.Request{
			Model:  opts.Model,
			Effort: opts.Effort,
			Input:  candidate,
			Tools:  opts.Tools,
		})
		addUsage(probeUsage)
		if err != nil {
			var tlsErr *provider.TLSDowngradeError
			if errors.As(err, &tlsErr) || ctx.Err() != nil {
				return Outcome{TotalUsage: totalUsage}, err
			}
			break
		}

		if probeUsage.InputTokens <= TargetMaxTokens {
			tier := plan.Preset
			if tier == "" {
				tier = "agent_plan"
			}
			cp := session.CompactionCheckpoint{
				UpToSeq:           upToSeq,
				Tier:              tier,
				Reason:            plan.Reason,
				BeforeTokens:      opts.CurrentInput,
				AfterTokens:       probeUsage.InputTokens,
				Retries:           attempt,
				Ops:               append([]session.CompactionOp(nil), plan.Ops...),
				MaterializedItems: materialized,
			}.Clone()
			if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
				return Outcome{TotalUsage: totalUsage}, err
			}
			return Outcome{Checkpoint: cp, TotalUsage: totalUsage}, nil
		}

		if attempt < MaxTrimRetries {
			// Give only exact current and target — no per-span heuristic counts.
			compThread = append(compThread, session.Item{
				Kind: session.KindMessage,
				Role: session.RoleUser,
				Parts: []session.ContentPart{{
					Kind: session.PartText,
					Text: fmt.Sprintf(
						"Compacted context measured %d tokens, exceeding the maximum target of %d tokens (retry %d of %d). Trim further (drop or summarize more spans) and return a revised JSON plan.",
						probeUsage.InputTokens,
						TargetMaxTokens,
						attempt+1,
						MaxTrimRetries,
					),
				}},
			})
		}
	}

	// Automatic Tier 2 full summary fallback after failed trim retries.
	return runFullSummaryFallback(ctx, client, store, opts, &totalUsage, addUsage)
}

func runFullSummaryFallback(
	ctx context.Context,
	client provider.Client,
	store *session.Store,
	opts Options,
	totalUsage *provider.Usage,
	addUsage func(provider.Usage),
) (Outcome, error) {
	active := store.ActiveSequencedItems()
	if len(active) == 0 {
		return Outcome{TotalUsage: *totalUsage}, errors.New("no active items available for full-summary fallback")
	}
	cutoffIdx := adjustCutoffToCleanBoundary(active, len(active)-1)
	if cutoffIdx < 0 {
		return Outcome{TotalUsage: *totalUsage}, errors.New("unable to find protocol-clean boundary for full-summary fallback")
	}
	upToSeq := active[cutoffIdx].Seq
	firstSeq := active[0].Seq
	spanStart := firstSeq
	scopeDesc := fmt.Sprintf("seq %d..%d", firstSeq, upToSeq)
	if prevCP, _ := store.LastCompaction(); prevCP != nil {
		spanStart = 1
		scopeDesc = fmt.Sprintf("the entire session through seq %d (incorporating the prior compacted checkpoint context up to seq %d plus seq %d..%d)", upToSeq, prevCP.UpToSeq, firstSeq, upToSeq)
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
				"Automatic full-summary fallback: write one concise, self-contained handoff summary covering %s (goals, hard constraints, user corrections, architectural decisions, files modified, verification status, and exact next steps). Keep it well under %d tokens. All verbatim history remains retrievable via session_history.",
				scopeDesc, TargetMaxTokens,
			),
		}},
	})

	summaryText, u, err := callStructuredCompaction(ctx, client, opts.Model, opts.Effort, fallbackThread, opts.Tools, nil)
	addUsage(u)
	if err != nil {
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
	probeU, probeErr := client.ProbeInputTokens(ctx, provider.Request{
		Model:  opts.Model,
		Effort: opts.Effort,
		Input:  candidate,
		Tools:  opts.Tools,
	})
	addUsage(probeU)
	if probeErr != nil {
		var tlsErr *provider.TLSDowngradeError
		if errors.As(probeErr, &tlsErr) || ctx.Err() != nil {
			return Outcome{TotalUsage: *totalUsage}, probeErr
		}
		return Outcome{TotalUsage: *totalUsage}, fmt.Errorf("verify full-summary compaction token budget: %w", probeErr)
	}
	if probeU.InputTokens > TargetMaxTokens {
		return Outcome{TotalUsage: *totalUsage}, fmt.Errorf(
			"full-summary fallback context measured %d tokens, exceeding maximum target of %d tokens",
			probeU.InputTokens, TargetMaxTokens,
		)
	}

	cp := session.CompactionCheckpoint{
		UpToSeq:           upToSeq,
		Tier:              "tier2_full",
		Reason:            "automatic full summary fallback after trim retries",
		BeforeTokens:      opts.CurrentInput,
		AfterTokens:       probeU.InputTokens,
		Retries:           MaxTrimRetries,
		MaterializedItems: materialized,
	}.Clone()
	if _, err := store.AppendCompaction(opts.TurnID, opts.StepID, cp); err != nil {
		return Outcome{TotalUsage: *totalUsage}, err
	}
	return Outcome{
		Checkpoint:   cp,
		TotalUsage:   *totalUsage,
		UsedFallback: true,
	}, nil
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
	schema *provider.JSONSchemaFormat,
) (string, provider.Usage, error) {
	// Keep identical tool definitions with tool_choice="none" so upstream prompt
	// caches over [tools + system + active history] stay hot during compaction;
	// fall back to DisableTools only if a provider rejects tool_choice="none" (400).
	runOnce := func(disableTools bool) (string, provider.Usage, error) {
		req := provider.Request{
			Model:        model,
			Effort:       effort,
			Input:        input,
			DisableTools: disableTools,
			JSONSchema:   schema,
		}
		if !disableTools && len(tools) > 0 {
			req.Tools = tools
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
		text := strings.TrimSpace(finalText)
		if text == "" {
			text = strings.TrimSpace(buf.String())
		}
		return text, usage, nil
	}

	text, usage, err := runOnce(len(tools) == 0)
	if err != nil && len(tools) > 0 {
		var apiErr *provider.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == 400 {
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
- Default Tier 1 ("tier1_prune_tools") keeps user/assistant messages verbatim and prunes tool/reasoning traffic.
- Default Tier 2 ("tier2_full") drops uncovered items (and the prior checkpoint) so your summary ops replace them concisely.
- Set drop_previous_checkpoint=true if you want to discard/re-summarize a previously compacted checkpoint instead of carrying it forward.
- You may override any individual seq or span (from_seq..to_seq) with:
  * "keep": preserve exact original bytes verbatim (no need to re-type text)
  * "drop": remove with a short tombstone "note"
  * "summarize": replace the span with your concise "summary"
- Every original item (including dropped/summarized spans) remains permanently stored and retrievable via session_history.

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
			rest = rest[idx+1:]
		} else if braceIdx := strings.IndexByte(rest, '{'); braceIdx >= 0 {
			rest = rest[braceIdx:]
		}
		return strings.TrimSpace(rest)
	}
	return s
}
