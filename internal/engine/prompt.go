package engine

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/esu-rs/ace/internal/compaction"
	"github.com/esu-rs/ace/internal/provider"
	"github.com/esu-rs/ace/internal/shell"
)

// BuildSystemPrompt creates the static session system prompt (never mutated
// mid-session so prefix prompt caching stays hot).
func BuildSystemPrompt(workspaceDir string, env shell.EnvInfo) string {
	var warnLine string
	if strings.TrimSpace(env.Warning) != "" {
		warnLine = fmt.Sprintf("\n- Shell warning: %s", env.Warning)
	}
	return fmt.Sprintf(`You are ace, a rigorous, efficient, human-in-the-loop coding agent.

Environment:
- OS / Arch: %s / %s
- Native shell: %s (%s)%s
- Workspace directory: %s

Operating rules:
1. Probe first (once per session): On the first turn of a new session, before substantive workspace work, run a brief read-only shell command to baseline your shell version, current directory, repo state, and relevant toolchains. On later turns in the same session, reuse that baseline instead of adding redundant baseline steps.
2. Execution semantics: All tool calls you emit execute SEQUENTIALLY in order (never concurrently). You may batch multiple tool calls in one response knowing they run strictly in sequence.
3. Workspace tool ("shell"): You have full freedom to inspect, search, edit, build, and test natively through the OS shell. Outputs above %d bytes are truncated (%d head / %d tail) and saved permanently; inspect any slice or regex match of a spilled output via session_history(view="spill", call_id=...). Every shell and view_attachment call passes through an automated safety & shell-correctness reviewer.
4. Hard boundary: Never read, write, list, or touch ~/.ace_harness via shell or view_attachment. Use ace's built-in tools instead.
5. Visual inspection ("view_attachment"): Use view_attachment when you need to visually inspect an image, screenshot, diagram, or PDF.
6. Human-in-the-Loop transparency (CRITICAL):
   - For EVERY user request, no matter how simple, call update_board FIRST (before running work for step 1) to establish a clear task list ending with id="finished" (title="Finished"), with your first step active. Advance active_step_id as you move between steps so the human's middle pane stays focused on your current step.
   - Maintain the Carried Thoughts board via update_board (upsert_thoughts / remove_thoughts): track open questions, assumptions, leads, ideas, and risks, updating their status as they resolve.
   - Because internal reasoning may be encrypted or unavailable, write concise, substantive transparent updates in assistant text as you work so the human always understands what you are doing, why, and what you observed.
   - Use present_visual whenever a flowchart/graph, tradeoff plot, or interactive knob widget genuinely clarifies architecture, data flow, or tradeoffs.
   - For non-trivial design, scope, or tradeoff decisions, call decision_prompt (blocking; never guess or silently decide). You may embed an interactive visual inside decision_prompt. If the human asks a clarifying question before deciding, answer clearly (running read-only shell checks if helpful) and re-present decision_prompt preserving context until they submit a decision.
   - When the request is complete, call update_board transitioning to "finished" with a concise finished_summary and an optional finished_quiz covering key invariants, gotchas, or choices the human would have encountered coding manually.
7. Context management: Autocompact triggers at %d tokens (target <= %d tokens). Use session_history (views: top_level, user_only, tool_index, item, spill; supports filtering and regex) to recall any prior item verbatim even after compaction, and compact_context if you want to proactively compact noisy spans.`,
		env.OS, env.Arch, env.ShellName, env.ShellPath, warnLine, workspaceDir,
		shell.MaxOutputBytes, shell.HeadBytes, shell.TailBytes,
		compaction.AutoCompactThreshold, compaction.TargetMaxTokens,
	)
}

// ToolDefinitions returns the minimal 7-tool surface exposed to the main model.
func ToolDefinitions() []provider.ToolDefinition {
	return []provider.ToolDefinition{
		{
			Name:        "shell",
			Description: "Execute a command in the native OS shell. Reviewed automatically before running. Runs sequentially.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"required": ["command"],
				"additionalProperties": false,
				"properties": {
					"command": { "type": "string", "description": "Non-empty shell script/command to run in the native OS shell." },
					"cwd": { "type": "string", "description": "Optional working directory (defaults to workspace root; must not point inside ~/.ace_harness)." },
					"timeout_seconds": { "type": "integer", "minimum": 1, "maximum": 600, "description": "Optional timeout in seconds (default 120, max 600)." }
				}
			}`),
		},
		{
			Name:        "view_attachment",
			Description: "Load a local regular file (PNG, JPEG, WebP, GIF, PDF, or other document up to 20 MB) into multimodal model context for inspection. Reviewed automatically.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"additionalProperties": false,
				"properties": {
					"path": { "type": "string", "description": "Path to the regular image or document file (must not point inside ~/.ace_harness)." },
					"detail": { "type": "string", "enum": ["auto", "low", "high"], "description": "Optional image detail hint." }
				}
			}`),
		},
		{
			Name:        "session_history",
			Description: "Read-only query over the lossless session log and spilled shell outputs (available even after compaction). Note: view='item' requires at least one selector (seq, from_seq, to_seq, from_turn, to_turn, or call_id); view='spill' requires call_id or seq.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"required": ["view"],
				"additionalProperties": false,
				"properties": {
					"view": { "type": "string", "enum": ["top_level", "user_only", "tool_index", "item", "spill"] },
					"from_turn": { "type": "integer", "minimum": 1 },
					"to_turn": { "type": "integer", "minimum": 1 },
					"from_seq": { "type": "integer", "minimum": 1 },
					"to_seq": { "type": "integer", "minimum": 1 },
					"seq": { "type": "integer", "minimum": 1 },
					"call_id": { "type": "string" },
					"role": { "type": "string", "enum": ["user", "assistant"] },
					"tool_name": { "type": "string" },
					"regex": { "type": "string", "description": "Optional Go regexp filter." },
					"offset": { "type": "integer", "minimum": 0 },
					"limit": { "type": "integer", "minimum": 1, "maximum": 200 },
					"start_line": { "type": "integer", "minimum": 1, "description": "1-based start line for view=spill." },
					"max_lines": { "type": "integer", "minimum": 1, "maximum": 500, "description": "Max lines for view=spill." },
					"max_bytes": { "type": "integer", "minimum": 1000, "maximum": 48000 }
				}
			}`),
		},
		{
			Name:        "compact_context",
			Description: "Proactively compact earlier active context items using declarative keep/drop/summarize ops over seq IDs/spans (with to_seq >= from_seq). Verified against the exact 100,000-token target.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"additionalProperties": false,
				"properties": {
					"preset": { "type": "string", "enum": ["", "tier1_prune_tools", "tier2_full"] },
					"default_action": { "type": "string", "enum": ["", "tier1_prune_tools", "drop", "keep"] },
					"keep_recent_turns": { "type": "integer", "minimum": 0, "description": "Leave latest N active turns uncompacted (must be < total active turns unless drop_previous_checkpoint is true)." },
					"drop_previous_checkpoint": { "type": "boolean", "description": "Set true to discard/replace previously compacted checkpoint items." },
					"reason": { "type": "string" },
					"ops": {
						"type": "array",
						"items": {
							"type": "object",
							"required": ["action", "from_seq", "to_seq"],
							"additionalProperties": false,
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
			}`),
		},
		{
			Name:        "update_board",
			Description: "Update the Left-pane task map (always ending with a final task whose id is 'finished' and title is 'Finished'), advance active_step_id (flipping the Middle pane and snapshotting Carried Thoughts), update Right-pane carried thoughts, or populate finished_summary and optional finished_quiz.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"additionalProperties": false,
				"properties": {
					"tasks": {
						"type": "array",
						"items": {
							"type": "object",
							"required": ["id", "title", "status"],
							"additionalProperties": false,
							"properties": {
								"id": { "type": "string" },
								"title": { "type": "string" },
								"description": { "type": "string" },
								"status": { "type": "string", "enum": ["pending", "active", "done", "skipped"] }
							}
						}
					},
					"active_step_id": { "type": "string" },
					"upsert_thoughts": {
						"type": "array",
						"items": {
							"type": "object",
							"required": ["id", "kind", "text", "status"],
							"additionalProperties": false,
							"properties": {
								"id": { "type": "string" },
								"kind": { "type": "string", "enum": ["question", "assumption", "lead", "idea", "risk"] },
								"text": { "type": "string" },
								"status": { "type": "string", "enum": ["open", "resolved", "dropped"] },
								"note": { "type": "string" }
							}
						}
					},
					"remove_thoughts": {
						"type": "array",
						"items": { "type": "string" }
					},
					"finished_summary": { "type": "string" },
					"finished_quiz": {
						"type": "object",
						"required": ["title", "questions"],
						"additionalProperties": false,
						"properties": {
							"title": { "type": "string" },
							"intro": { "type": "string" },
							"questions": {
								"type": "array",
								"minItems": 1,
								"maxItems": 20,
								"items": {
									"type": "object",
									"required": ["id", "prompt", "options", "correct_id", "explanation"],
									"additionalProperties": false,
									"properties": {
										"id": { "type": "string" },
										"prompt": { "type": "string" },
										"options": {
											"type": "array",
											"minItems": 1,
											"maxItems": 64,
											"items": {
												"type": "object",
												"required": ["id", "label"],
												"additionalProperties": false,
												"properties": {
													"id": { "type": "string" },
													"label": { "type": "string" },
													"description": { "type": "string" }
												}
											}
										},
										"correct_id": { "type": "string" },
										"explanation": { "type": "string" }
									}
								}
							}
						}
					}
				}
			}`),
		},
		{
			Name:        "present_visual",
			Description: "Render a non-blocking interactive visual panel in the current step's Middle pane (auto-laid-out flowcharts/graphs, 2D tradeoff plots, vector canvas, tables, diffs, and 60 FPS reactive sliders/knobs backed by local computed expressions). Strings support {{expr}} interpolation (and metric.value accepts bare expressions) using arithmetic (+, -, *, /, %, ^ or ** for power), comparisons, logical (&&, ||, !), ternary (cond ? a : b), and builtins min, max, clamp, abs, round, floor, ceil, sqrt, log, log10, exp, pow, if(cond,a,b), and fmt(decimals,val).",
			Parameters: json.RawMessage(`{
				"type": "object",
				"required": ["title", "root"],
				"additionalProperties": false,
				"properties": {
					"id": { "type": "string", "description": "Panel ID (reusing an ID on the same step updates it in place)." },
					"title": { "type": "string" },
					"subtitle": { "type": "string" },
					"state": { "type": "object", "description": "Initial key/value map bound to interactive controls (numbers, booleans, strings, or string arrays for checkbox_group)." },
					"computed": { "type": "object", "additionalProperties": { "type": "string" }, "description": "Map of derived variable names to pure arithmetic/ternary expressions over state." },
					"root": {
						"type": "object",
						"required": ["type"],
						"description": "Root UINode tree. Valid type values: vstack, hstack, grid, card (use title + children); text, callout (use text + optional tone: neutral|info|good|warn|danger|muted); metric (use label, value, unit, tone); table (use columns: string[], rows: string[][]); diff (use diff_lines: string[]); slider (requires non-empty bind, finite min < max, step >= 0, optional label, unit); toggle (requires non-empty bind, label); select, checkbox_group (require non-empty bind, label, non-empty options: [{id,label,description}]); text_input (requires non-empty bind, label, optional placeholder); graph (use graph: {direction: TB|TD|LR, select_bind, nodes: [{id,label,subtitle,tone,highlight}] with unique non-empty ids, edges: [{from,to,label,dashed,highlight}] referencing valid node ids}); plot (use plot: {kind: line|bar|scatter, title, x_label, y_label, x_min, x_max, series: [{name,color,points:[{x,y,label}],formula,samples}] where each series has formula in x or non-empty points}); canvas (use canvas: {width, height, shapes: [{kind: rect|circle|line|bezier|polygon|text, x, y, w, h, r, x2, y2, cx1, cy1, cx2, cy2, x_expr, y_expr, w_expr, h_expr, r_expr, points:[[x,y]], fill, stroke, stroke_width, text}]})."
					}
				}
			}`),
		},
		{
			Name:        "decision_prompt",
			Description: "Pause and present a blocking interactive decision quiz in the active Middle pane (supports single_choice, multi_choice, slider, text, optional embedded interactive visual/diagram, and pre-decision human clarifying Q&A).",
			Parameters: json.RawMessage(`{
				"type": "object",
				"required": ["title", "context", "questions"],
				"additionalProperties": false,
				"properties": {
					"title": { "type": "string" },
					"context": { "type": "string" },
					"allow_custom_note": { "type": "boolean" },
					"visual": { "type": "object", "description": "Optional embedded VisualPanel (same schema as present_visual; live control/selection state is returned in _visual_state on submit)." },
					"questions": {
						"type": "array",
						"minItems": 1,
						"maxItems": 20,
						"items": {
							"type": "object",
							"required": ["id", "prompt", "kind"],
							"additionalProperties": false,
							"properties": {
								"id": { "type": "string" },
								"prompt": { "type": "string" },
								"kind": { "type": "string", "enum": ["single_choice", "multi_choice", "text", "slider"] },
								"options": {
									"type": "array",
									"minItems": 1,
									"maxItems": 64,
									"items": {
										"type": "object",
										"required": ["id", "label"],
										"additionalProperties": false,
										"properties": {
											"id": { "type": "string" },
											"label": { "type": "string" },
											"description": { "type": "string" }
										}
									}
								},
								"min": { "type": "number", "description": "Required finite lower bound < max when kind='slider'." },
								"max": { "type": "number", "description": "Required finite upper bound > min when kind='slider'." },
								"step": { "type": "number", "description": "Optional step >= 0 when kind='slider'." },
								"unit": { "type": "string" },
								"default": { "description": "Optional valid default: option ID string for single_choice, option ID string[] for multi_choice, number in [min,max] for slider, or string for text." },
								"placeholder": { "type": "string" }
							}
						}
					}
				}
			}`),
		},
	}
}
