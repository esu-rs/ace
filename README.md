# ace

An opinionated, native-GUI agentic coding harness written in Go and [Gio](https://gioui.org) (pinned to `e415f0533582`), designed around three pillars: **minimalism and reliability**, **efficient context management**, and **human understanding**.

---

## Core Pillars

### 1. Minimalism and Reliability
- **One workspace tool (`shell`):** Instead of maintaining dozens of overlapping file, search, and git wrappers, `ace` gives the model direct access to the native OS shell (PowerShell 7 `pwsh` on Windows, falling back to Windows PowerShell 5.1 with a warning; `bash` / `sh` on Linux; and `zsh` / `bash` on macOS). Commands run non-interactively (empty stdin; pagers, editors, and credential prompts disabled) with OS process-tree cleanup: Windows Job Objects that child processes cannot break away from (checked by a startup self-test that warns if containment is unavailable), and Unix sessions and process groups.
- **Automated safety and shell-correctness review:** No brittle regex allowlists. Every `shell` and `view_attachment` call goes through a separate structured-output reviewer model that checks both safety and shell pitfalls (quoting, newlines, encoding, and flags), returning a 3-way verdict (`allow`, `reject` back to the agent with a suggested fix, or `ask_human`). It fails closed to `ask_human` on any error, and a third consecutive reject goes to you instead of back to the agent.
- **Strict protocol and operational-security invariants:** Sequential tool execution (a batch stops at the first call that is rejected, denied, fails with a tool error, or asks for a decision; a nonzero exit code does not stop it), guaranteed `call_id` pairing across cancellations and rejections (including providers that reuse call IDs across turns), zero third-party LLM SDKs, mandatory OpenRouter Zero Data Retention (`zdr: true`, `data_collection: "deny"`), and **TLS 1.3+ with post-quantum hybrid key exchange** (`X25519MLKEM768`, `SecP256r1MLKEM768`, or `SecP384r1MLKEM1024`) verified *before* any HTTP headers or API key bytes leave the wire.

### 2. Efficient Context Management
- **Lossless truth vs. immutable working view:** Every item, audit record, board snapshot, and spilled shell log is stored permanently and append-only under `~/.ace_harness/sessions/<session_id>/`. Between compactions, the wire prefix sent to the model never mutates, keeping upstream prompt caches hot (for both the main model and the reviewer).
- **Hardcoded, zero-heuristic compaction (`400k` / `100k`, `k = 1000`):** Large shell outputs cap once at ingestion (`48,000` bytes: `16,000` head / `32,000` tail) with full logs saved permanently (output beyond `64 MB` keeps its first and last parts, with the gap marked). Autocompact triggers at `400,000` real upstream input tokens and targets `<= 100,000` tokens, verified directly against upstream usage counts rather than local tokenizer heuristics. `ace` assumes a main model with a context window of at least 1M tokens; it does not check this at startup. If a request still exceeds the model's window, `ace` compacts and retries once.
- **Agent-editable fidelity and retrospective recall:** During automatic or manual compaction, the model rides the warm prefix cache and chooses per `seq` ID or span to `keep` verbatim, `drop` with a tombstone note, or `summarize`—retrying up to 3 times if over `100k` before falling back automatically to a full summary (proactive `compact_context` calls validate a single plan and return a tool error if over budget). The newest model response and its tool results stay uncompacted by default. If even the compaction request is too large for the model, a model-free fallback prunes tool traffic or drops older history (each step leaves tombstones). Any original item, top-level message, or spilled shell log remains retrievable anytime via `session_history` with slicing and regex filtering.

### 3. Human Understanding (Human-in-the-Loop)
- **4-panel, step-scoped, time-traveling Gio GUI:** Replaces endless scrolling chat walls with a focused workspace:
	- **Left (Task Map):** Every user request produces a live task list that always terminates in `Finished`. Clicking any earlier step time-travels both the Middle and Right panes to that step's snapshot without yanking you away while live work continues.
	- **Middle (Largest — Active Step):** Bound to the selected step, showing its title, description, chronologically interleaved reasoning traces, native Markdown narration (local images load, remote images never load, and `http`, `https`, and `mailto` links open in your default handler), and compact expandable tool/reviewer cards (with inline `view_attachment` image previews and paged spill viewing). Also renders dynamic visuals, blocking approval and decision cards (with invisible and bidirectional-control characters escaped visibly), smooth bottom auto-follow scrolling, and the prompt/steering composer. Attached PNG, JPEG, GIF, and WebP images up to `20 MB` are sent inline; larger images and any other non-empty file (including PDFs) are sent as path references for the agent to open with its tools.
	- **Right (Carried Thoughts):** Live list of the agent's open, resolved, and dropped `question`, `assumption`, `lead`, `idea`, and `risk` items, cleared per new request while remaining snapshotted historically on every past step.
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
| **Multimodal** | `view_attachment` | Yes | Load a local PNG, JPEG, GIF, or WebP image (header-verified, `<= 20 MB`) into context; render PDFs to PNG via `shell` first (`~/.ace_harness` strictly blocked) |
| **Context** | `session_history` | No | Paginated read-only recall (`top_level`, `user_only`, `tool_index`, `item`, `spill`) with regex |
| **Context** | `compact_context` | No | Proactive agent-authored `keep`/`drop`/`summarize` compaction verified at `<= 100k` |
| **HITL** | `update_board` | No | Update Left task map, advance active step, mutate Right carried thoughts, set `Finished` summary/quiz |
| **HITL** | `present_visual` | No | Render non-blocking interactive Gio diagrams, tradeoff plots, canvases, and reactive knobs |
| **HITL** | `decision_prompt` | No | Blocking decision quiz in the Middle pane with optional embedded visual and pre-decision Q&A |

---

## Operational Security and Wire Contract

- **Configuration and storage (`~/.ace_harness`):** `ace` only writes its own state inside `~/.ace_harness`. On first run it creates the directory with owner-only access, and it refuses to start while the directory or `config.json` is accessible to other accounts (on Linux and macOS, a group or other permission bit or another owner; on Windows, an access entry for anyone but you, `SYSTEM`, and `Administrators`), printing the commands that fix it. `~/.ace_harness/config.json` stores only `api_key` and `base_url` (validated to `https://openrouter.ai/api/v1`). API keys are never read from environment variables, models and efforts are never persisted, and one main model is pinned per session. Both the reviewer policy and hard path, symlink, and hardlink guards across workspace startup (`--dir`), `shell` `cwd`, `view_attachment`, and the GUI attachment picker prohibit access to `~/.ace_harness`.
- **Transport security:** `crypto/tls` `VerifyConnection` enforces TLS 1.3+ and a PQC hybrid key exchange (`X25519MLKEM768`, `SecP256r1MLKEM768`, or `SecP384r1MLKEM1024`) prior to transmitting any HTTP request bytes. Any downgrade aborts the handshake and requires explicit user approval in the GUI before reconnecting. If `HTTPS_PROXY` points to a plain `http://` proxy, the `CONNECT openrouter.ai:443` request to that proxy is sent before the check (the API key and prompts are not); an `https://` proxy's own handshake is held to the same TLS rule, so a non-PQC proxy shows up as a downgrade prompt.
- **Hardcoded OpenRouter `/api/v1/responses` contract:**
	- Strictly stateless (no `store` or `previous_response_id`), using only `system`, `user`, and `assistant` message roles plus Responses `reasoning`, `function_call`, and `function_call_output` items.
	- Always sends `provider: {"zdr": true, "data_collection": "deny", "allow_fallbacks": true, "require_parameters": false}` and `cache_control: {"type": "ephemeral"}`; sends `include: ["reasoning.encrypted_content"]` on main turns, `reasoning.summary: "auto"` whenever reasoning effort is not `"none"`, and `parallel_tool_calls: true` whenever tools are enabled.
	- Omits attribution and edge-caching headers (`HTTP-Referer`, `X-Title`, `X-OpenRouter-Title`, `X-OpenRouter-Cache`) and OpenRouter plugins.
- **Reviewer isolation:** The automated reviewer sees only its static policy/rubric, the append-only **top-level transcript** (user ↔ assistant messages plus your answers to approval and decision prompts, treating yours as authoritative intent, text you pasted as data, and `assistant` as lower-trust narrative), and the proposed tool call—never raw shell output or workspace files directly (the assistant's own messages may quote them).

---

## Setup, Build, and Usage

### Prerequisites
- **Go 1.26+**
- **Windows:** Pure Go (`CGO_ENABLED=0` works natively—no C compiler required).
- **macOS:** Xcode Command Line Tools (`xcode-select --install`) for Gio's Cocoa/Metal bindings (note: the native GUI file picker is not yet implemented on macOS; attach files via drag-and-drop).
- **Linux:** `gcc`, `pkg-config`, and Wayland/X11/EGL/Vulkan development headers (per [Gio's Linux install guide](https://gioui.org/doc/install)).

### Configuration

Create `~/.ace_harness/config.json`, readable only by you (on Linux and macOS, `chmod 600 ~/.ace_harness/config.json`; on Windows, files in your profile are private by default). If the permissions are too broad, `ace` refuses to start and prints the exact commands to fix them.

```json
{
	"api_key": "<your-openrouter-api-key>",
	"base_url": "https://openrouter.ai/api/v1"
}
```

### Build and Test

```text
go test ./...                    # works with CGO_ENABLED=0 on Windows
go test -race ./...              # requires cgo and a C compiler
go build -o ace ./cmd/ace        # Windows: go build -o ace.exe ./cmd/ace
```

### Run

`ace` launches strictly from a terminal with mandatory model and effort flags, opens the Gio GUI window, and stays attached to the foreground terminal (Ctrl+C cancels active work cleanly and exits with status 130):

```text
ace \
	--model <openrouter-main-model-slug> \
	--effort <none|minimal|low|medium|high|xhigh|max> \
	--reviewer-model <openrouter-reviewer-model-slug> \
	--reviewer-effort <none|minimal|low|medium|high|xhigh|max> \
	[--dir <workspace-directory>]
```

`--dir` defaults to the current working directory.

**Project instructions:** The only project instruction file `ace` supports is `AGENTS.md` in the workspace directory itself. When it exists, the system prompt tells the agent to read all of it at the start of each session and follow it. This is an instruction to the model, not something `ace` enforces. The prompt doesn't mention agent-specific files such as `CLAUDE.md`, `GEMINI.md`, or `.github/copilot-instructions.md`, or `AGENTS.md` files in subdirectories; the agent may still read them on its own, like any other file.

---

## License

GNU General Public License v3.0 — see [LICENSE](LICENSE). Embedded IBM Plex Sans and IBM Plex Mono font files under `internal/ui/fonts/` are licensed under the SIL Open Font License 1.1 — see [internal/ui/fonts/LICENSE.txt](internal/ui/fonts/LICENSE.txt).
