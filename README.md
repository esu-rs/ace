# ace

An opinionated, native-GUI agentic coding harness written in Go and [Gio](https://gioui.org) (pinned to `e415f0533582`), designed around three pillars: **minimalism and reliability**, **efficient context management**, and **human understanding**.

---

## Core Pillars

### 1. Minimalism and Reliability
- **One workspace tool (`shell`):** Instead of maintaining dozens of overlapping file, search, and git wrappers, `ace` gives the model direct access to the native OS shell (`pwsh` / `powershell.exe` on Windows, `bash` / `sh` on Linux, and `zsh` / `bash` on macOS) with OS process-tree cleanup (Windows Job Objects and Unix process groups).
- **Automated safety and shell-correctness review:** No brittle regex allowlists. Every `shell` and `view_attachment` call goes through a separate structured-output reviewer model that checks both safety and shell pitfalls (quoting, newlines, encoding, and flags), returning a 3-way verdict (`allow`, `reject` back to the agent with a suggested fix, or `ask_human`), failing closed on any error and escalating after 3 consecutive auto-rejects.
- **Strict protocol and operational-security invariants:** Sequential tool execution, guaranteed `call_id` pairing across cancellations and rejections, zero third-party LLM SDKs, mandatory OpenRouter Zero Data Retention (`zdr: true`, `data_collection: "deny"`), and **TLS 1.3+ with post-quantum hybrid key exchange** (`X25519MLKEM768`, `SecP256r1MLKEM768`, or `SecP384r1MLKEM1024`) verified *before* any HTTP headers or API key bytes leave the wire.

### 2. Efficient Context Management
- **Lossless truth vs. immutable working view:** Every item, audit record, board snapshot, and spilled shell log is stored permanently and append-only under `~/.ace_harness/sessions/<session_id>/`. Between compactions, the wire prefix sent to the model never mutates, keeping upstream prompt caches hot (for both the main model and the reviewer).
- **Hardcoded, zero-heuristic compaction (`400k` / `100k`, `k = 1000`):** Large shell outputs cap once at ingestion (`48,000` bytes: `16,000` head / `32,000` tail) with full logs saved permanently. Autocompact triggers at `400,000` real upstream input tokens and targets `<= 100,000` tokens, verified directly against upstream usage counts rather than local tokenizer heuristics.
- **Agent-editable fidelity and retrospective recall:** During compaction (manual, automatic, or via `compact_context`), the model rides the warm prefix cache and can choose per `seq` ID or span to `keep` verbatim, `drop` with a tombstone note, or `summarize`—retrying up to 3 times if over `100k` before falling back automatically to a full summary. Any original item, top-level message, or spilled shell log remains retrievable anytime via `session_history` with slicing and regex filtering.

### 3. Human Understanding (Human-in-the-Loop)
- **4-panel, step-scoped, time-traveling Gio GUI:** Replaces endless scrolling chat walls with a focused workspace:
	- **Left (Task Map):** Every user request produces a live task list that always terminates in `Finished`. Clicking any earlier step time-travels both the Middle and Right panes to that step's snapshot without yanking you away while live work continues.
	- **Middle (Largest — Active Step):** Bound to the selected step, displaying its title, description, chronologically interleaved reasoning traces, native Markdown narration, compact expandable tool/reviewer cards (with automatic inline image previews for `view_attachment`), dynamic visuals, blocking approval/decision cards, smooth bottom auto-follow scrolling, and the prompt/steering composer.
	- **Right (Carried Thoughts):** Live list of the agent's open and resolved `question`, `assumption`, `lead`, `idea`, and `risk` items, cleared per new request while remaining snapshotted historically on every past step.
	- **Bottom (Full-Width Bar):** Displays ZDR status, live verified TLS/PQC badge, main and reviewer model slugs and efforts, rolling main-model generation throughput (`TPS`), exact context usage (`input / 400k`), cumulative USD cost, **Model time** (main + reviewer), **Wall-clock time** (strictly excluding time blocked waiting on the human), and Cancel/Compact controls.
- **Interactive decisions with pre-decision Q&A:** Blocking `decision_prompt` cards support single-choice, multi-choice, sliders, freeform text, and embedded interactive visuals—plus an inline **"Ask First"** loop so you can ask clarifying questions (and let the agent verify facts) *before* committing a decision.
- **Agent-authored dynamic GPU visuals:** Through `present_visual` (and inside `decision_prompt`), the agent can author auto-laid-out pan/zoom/clickable flowcharts (`graph`), formula-driven tradeoff charts (`plot`), 2D vector scenes (`canvas`), diffs, tables, and interactive sliders/knobs powered by a sandboxed pure expression evaluator running locally at 60 FPS with zero LLM round-trips.
- **Optional post-task comprehension check:** Completing a request transitions to `Finished` with a summary and an optional interactive quiz covering key invariants, edge cases, and design tradeoffs encountered during the work.

---

## Architecture

`ace` maintains a strict boundary between its headless pure-Go core (zero GUI imports) and its Gio frontend:

```text
cmd/ace/               Foreground CLI entrypoint (console binary, never backgrounds)
internal/config/       ~/.ace_harness/config.json loader, OpenRouter URL allowlist, path guards
internal/provider/     Pure-Go OpenRouter Stateless Responses HTTP/SSE client + TLS 1.3/PQC guard
internal/session/      Lossless append-only JSONL store, prefix projection, session_history queries
internal/shell/        Native OS shell execution, Windows Job Objects / Unix PGIDs, 48k cap + spills
internal/reviewer/     Structured 3-way automated safety and shell-correctness reviewer
internal/compaction/   400k/100k agent-editable compaction, exact probe verification, Tier 2 fallback
internal/hitl/         Board state + step snapshots, visual/decision schema, expr engine, DAG layout
internal/engine/       Core turn-loop actor (commands in, typed events out), timing, tool registry
internal/ui/           Standard Gio 4-panel interface, native Markdown & GPU vector renderers, embedded IBM Plex fonts
```

---

## Tool Surface

| Category | Tool | Reviewed? | Purpose |
| :--- | :--- | :---: | :--- |
| **Workspace** | `shell` | Yes | Native OS shell execution (sequential, `48k` ingestion cap + permanent spill) |
| **Multimodal** | `view_attachment` | Yes | Load local images/PDFs into multimodal context (`~/.ace_harness` strictly blocked) |
| **Context** | `session_history` | No | Paginated read-only recall (`top_level`, `user_only`, `tool_index`, `item`, `spill`) with regex |
| **Context** | `compact_context` | No | Proactive agent-authored `keep`/`drop`/`summarize` compaction verified at `<= 100k` |
| **HITL** | `update_board` | No | Update Left task map, advance active step, mutate Right carried thoughts, set `Finished` summary/quiz |
| **HITL** | `present_visual` | No | Render non-blocking interactive Gio diagrams, tradeoff plots, canvases, and reactive knobs |
| **HITL** | `decision_prompt` | No | Blocking decision quiz in the Middle pane with optional embedded visual and pre-decision Q&A |

---

## Operational Security and Wire Contract

- **Configuration and storage (`~/.ace_harness`):** `ace` only writes its own state inside `~/.ace_harness`. `~/.ace_harness/config.json` stores only `api_key` and `base_url` (validated to `https://openrouter.ai/api/v1`). API keys are never read from environment variables, models and efforts are never persisted, and one main model is pinned per session. Both the reviewer policy and hard path, symlink, and hardlink guards across workspace startup (`--dir`), `shell` `cwd`, `view_attachment`, and the GUI attachment picker prohibit access to `~/.ace_harness`.
- **Transport security:** `crypto/tls` `VerifyConnection` enforces TLS 1.3+ and a PQC hybrid key exchange (`X25519MLKEM768`, `SecP256r1MLKEM768`, or `SecP384r1MLKEM1024`) prior to transmitting any HTTP request bytes. Any downgrade aborts the handshake and requires explicit user approval in the GUI before reconnecting.
- **Hardcoded OpenRouter `/api/v1/responses` contract:**
	- Strictly stateless (no `store` or `previous_response_id`), using only `system`, `user`, and `assistant` message roles plus Responses `reasoning`, `function_call`, and `function_call_output` items.
	- Always sends `provider: {"zdr": true, "data_collection": "deny", "allow_fallbacks": true, "require_parameters": false}` and `cache_control: {"type": "ephemeral"}`; sends `include: ["reasoning.encrypted_content"]` on main turns, `reasoning.summary: "auto"` whenever reasoning effort is not `"none"`, and `parallel_tool_calls: true` whenever tools are enabled.
	- Omits attribution and edge-caching headers (`HTTP-Referer`, `X-Title`, `X-OpenRouter-Title`, `X-OpenRouter-Cache`) and OpenRouter plugins.
- **Reviewer isolation:** The automated reviewer sees only its static policy/rubric, the append-only **top-level transcript** (user ↔ assistant messages, treating `user` as authoritative intent and `assistant` as lower-trust narrative), and the proposed tool call—never raw untrusted shell stdout or workspace files.

---

## Setup, Build, and Usage

### Prerequisites
- **Go 1.26+**
- **Windows:** Pure Go (`CGO_ENABLED=0` works natively—no C compiler required).
- **macOS:** Xcode Command Line Tools (`xcode-select --install`) for Gio's Cocoa/Metal bindings.
- **Linux:** `gcc`, `pkg-config`, and Wayland/X11/EGL/Vulkan development headers (per [Gio's Linux install guide](https://gioui.org/doc/install)).

### Configuration

Create `~/.ace_harness/config.json` with owner-only permissions:

```json
{
	"api_key": "<your-openrouter-api-key>",
	"base_url": "https://openrouter.ai/api/v1"
}
```

### Build and Test

```text
go test -race ./...
go build -o ace ./cmd/ace        # Windows: go build -o ace.exe ./cmd/ace
```

### Run

`ace` launches strictly from a terminal with mandatory model and effort flags, opens the Gio GUI window, and stays attached to the foreground terminal (Ctrl+C cancels active work cleanly):

```text
ace \
	--model <openrouter-main-model-slug> \
	--effort <none|minimal|low|medium|high|xhigh|max> \
	--reviewer-model <openrouter-reviewer-model-slug> \
	--reviewer-effort <none|minimal|low|medium|high|xhigh|max> \
	[--dir <workspace-directory>]
```

`--dir` defaults to the current working directory.

---

## License

GNU General Public License v3.0 — see [LICENSE](LICENSE). Embedded IBM Plex Sans and IBM Plex Mono font files under `internal/ui/fonts/` are licensed under the SIL Open Font License 1.1 — see [internal/ui/fonts/LICENSE.txt](internal/ui/fonts/LICENSE.txt).
