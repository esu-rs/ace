# ace

https://github.com/user-attachments/assets/8359e32f-d4e6-42ed-9e33-aded58181b6c

> [!WARNING]
> `ace` is pre-alpha, experimental software. Use it with caution, and don't use it in production yet.

An opinionated, native-GUI agentic coding harness written in Go and [Gio](https://gioui.org) (pinned to `e415f0533582`), designed around three pillars: **minimalism and reliability**, **efficient context management**, and **human understanding**.

---

## Core Pillars

### 1. Minimalism and Reliability
- **One workspace tool (`shell`):** Instead of maintaining dozens of overlapping file, search, and git wrappers, `ace` gives the model direct access to the native OS shell (PowerShell 7 `pwsh` on Windows, falling back to Windows PowerShell 5.1 with a warning; `bash` / `sh` on Linux; and `zsh` / `bash` on macOS). Commands run non-interactively (empty stdin; pagers, editors, and credential prompts disabled) with OS process-tree cleanup: Windows Job Objects that child processes cannot break away from (checked by a startup self-test that warns if containment is unavailable), and Unix sessions and process groups.
- **Automated safety and shell-correctness review:** No brittle regex allowlists. Every `shell` and `view_attachment` call goes through a separate structured-output reviewer model that checks both safety and shell pitfalls (quoting, newlines, encoding, and flags), returning a 3-way verdict (`allow`, `reject` back to the agent with a suggested fix, or `ask_human`). Its rubric describes the agent's tools, limits `reject` to problems the agent can fix on its own (shell mistakes and `~/.ace_harness` access), and sends any call that might conflict with your instructions to you. It sees the whole conversation between you and the agent. Only if its model rejects that as too long does `ace` shorten it for the rest of the session: the agent's oldest messages go first, yours only if they alone exceed the budget (about 256 KB of text), and a note says what was left out. A review may take up to 64,000 output tokens; one that runs past that without a verdict is asked for once more. It fails closed to `ask_human` on any error. There is no limit on rejects: each one goes back to the agent, and the system prompt tells the agent to realign with you first if repeated rejects leave it without a substantive way forward.
- **Careful by default:** Unless you ask for the specific thing, the system prompt tells the agent not to change system settings, install software, start a web browser (not even a headless one) or open files in their default apps, commit or otherwise change the state of your Git repository, or send your data anywhere. The reviewer sends calls that do any of this to you.
- **Strict protocol and operational-security invariants:** Sequential tool execution (a batch stops at the first call that is rejected, denied, fails with a tool error, or asks for a decision; a nonzero exit code does not stop it), guaranteed `call_id` pairing across cancellations and rejections (including providers that reuse call IDs across turns), zero third-party LLM SDKs, mandatory OpenRouter Zero Data Retention for model inference (`zdr: true`, `data_collection: "deny"`), and **exactly TLS 1.3 with post-quantum key exchange (`X25519MLKEM768`) and AES-256-GCM**, with no fallback, verified *before* any HTTP headers or API key bytes leave the wire.

### 2. Efficient Context Management
- **Lossless truth vs. immutable working view:** Every item, audit record, board snapshot, and spilled shell log is stored permanently and append-only under `~/.ace_harness/sessions/<session_id>/`. Between compactions, the wire prefix sent to the model never mutates, keeping upstream prompt caches hot (for both the main model and the reviewer).
- **Interrupted responses stay in context:** When you press **Cancel**, or an error cuts a response off, the model keeps what it had written so far, along with its finished web searches and tool calls (any call that had not run is marked as such). Only unfinished reasoning is lost. A note from `ace`, marked as not yours, tells the model what happened, so you can simply say "continue" or change course.
- **Hardcoded, zero-heuristic compaction (`400k` / `100k`, `k = 1000`):** Large shell outputs cap once at ingestion (`48,000` bytes: `16,000` head / `32,000` tail) with full logs saved permanently (output beyond `64 MB` keeps its first and last parts, with the gap marked). Autocompact triggers at `400,000` real upstream input tokens and targets `<= 100,000` tokens, verified directly against upstream usage counts rather than local tokenizer heuristics. When a response ran server tools, its reported input count adds up the input of every inner step, so `ace` treats it as an upper bound and measures the exact context with a separate probe before autocompacting. `ace` assumes a main model with a context window of at least 1M tokens; it does not check this at startup. If a request still exceeds the model's window, `ace` compacts and retries once.
- **Agent-editable fidelity and retrospective recall:** During automatic or manual compaction, the model rides the warm prefix cache and writes a plan, as a `compact_context` call, that chooses per `seq` ID or span to `keep` verbatim, `drop` with a tombstone note, or `summarize`—retrying up to 3 times if over `100k` before falling back automatically to a full summary (proactive `compact_context` calls validate a single plan and return a tool error if over budget). The newest model response and its tool results stay uncompacted by default. Kept tool output is sent in the user's role, so `ace` takes out any text in it that imitates `ace`'s own labels, which could otherwise make a file or web page look like your words. If the provider rejects even the compaction request (because the context is too large for the model, or holds something that the model does not accept, such as an image), or the model's summary is empty, cut off, or blocked, a model-free fallback prunes tool traffic or drops older history (each step leaves tombstones). Any original item, top-level message, or spilled shell log remains retrievable anytime via `session_history` with slicing and regex filtering.

### 3. Human Understanding (Human-in-the-Loop)
- **4-panel, step-scoped, time-traveling Gio GUI:** Replaces endless scrolling chat walls with a focused workspace (on Windows 11, the native title bar matches it):
	- **Left (Task Map):** Every user request produces a live task list that always terminates in `Finished`. Clicking any earlier step time-travels both the Middle and Right panes to that step's snapshot without yanking you away while live work continues.
	- **Middle (Largest — Active Step):** Bound to the selected step, showing its title, description, your request (on the request's first step), chronologically interleaved reasoning traces (a trace shows its newest lines in a fixed-height box while the model is still thinking, then collapses), native Markdown narration (local PNG and JPEG images load, remote images never load, and `http`, `https`, and `mailto` links open in your default handler, with the site they lead to shown when the link's text doesn't name it), and compact expandable tool cards whose sections show the full command or arguments, the reviewer's verdict, the exit code and duration, and the raw output (with inline `view_attachment` image previews and paged spill viewing). Commands, output, and code blocks have line numbers, so a wrapped line is easy to tell from a new one. While the context is being compacted, a live card shows the plan as the model writes it, what is kept, summarized, and dropped, and each measured result. An expanded card or trace keeps its header pinned to the top of the pane while you scroll through it, so you can collapse it from anywhere. Also renders dynamic visuals, blocking approval and decision cards (with invisible and bidirectional-control characters escaped visibly), and the prompt/steering composer: pressing Enter or **Steer** during a turn sends your message to the agent after the tool calls it is running, before its next response. You can attach PNG and JPEG images up to `20 MB` and 64 megapixels, and nothing else: choose them, drop them on the message box, or copy an image and paste it with Ctrl+V (Cmd+V on macOS; if the clipboard also holds text, the text is pasted). For any other file, put its path in your message, and the agent opens it with its tools. Each image is recognized by its content, must decode in full, and is sent without metadata (such as location data, comments, and thumbnails). Large ones are first scaled down to at most 3,000 pixels per side, and compressed (PNG, or JPEG at quality 90 where that saves much), and photos are turned upright.
	- **Right (Carried Thoughts):** Live list of the agent's open, resolved, and dropped `question`, `assumption`, `lead`, `idea`, `risk`, and `finding` items, rendered as Markdown, cleared per new request while remaining snapshotted historically on every past step.
	- **Scrolling:** The Left, Middle, and Right panes scroll smoothly and follow new content while they are at the bottom. Scrolling up stops the following; scrolling back down to the end, or clicking the down-arrow button, resumes it.
	- **Bottom (Full-Width Bar):** Displays ZDR status, live verified TLS/PQC badge, main and reviewer model slugs and efforts, rolling main-model generation throughput (`TPS`), context usage (`input / 400k`; exact, except that it reads `≤ input` after a response that ran server tools), cumulative USD cost as billed by OpenRouter (including server-tool fees, and looked up afterward for a request that ends without reporting usage, such as a canceled one), main and reviewer inference time (`main inf` and `rev inf`), wall-clock time (`wall`, strictly excluding time blocked waiting on the human), and Cancel/Compact controls. While `ace` works, the Cancel button says what it is doing; while the model writes a tool call, that includes how large the call is so far.
- **Interactive decisions with pre-decision Q&A:** Blocking `decision_prompt` cards support single-choice, multi-choice, sliders, freeform text, and embedded interactive visuals—plus an inline **"Ask First"** loop so you can ask clarifying questions (and let the agent verify facts) *before* committing a decision.
- **Agent-authored dynamic GPU visuals:** Through `present_visual` (and inside `decision_prompt`), the agent can author auto-laid-out pan/zoom/clickable flowcharts (`graph`), formula-driven tradeoff charts (`plot`), 2D vector scenes (`canvas`), diffs, tables, and interactive sliders/knobs powered by a sandboxed pure expression evaluator running locally at 60 FPS with zero LLM round-trips.
- **Optional post-task comprehension check:** Completing a request transitions to `Finished` with a summary and an optional interactive quiz covering key invariants, edge cases, and design tradeoffs encountered during the work.

---

## Architecture

`ace` maintains a strict boundary between its headless pure-Go core (zero GUI imports) and its Gio frontend:

```text
cmd/ace/               Foreground CLI entrypoint (console binary, never backgrounds)
internal/config/       ~/.ace_harness/config.json loader, OpenRouter URL allowlist, path guards
internal/provider/     Pure-Go OpenRouter Stateless Responses HTTP/SSE client + fixed TLS 1.3/PQC configuration
internal/session/      Lossless append-only JSONL store, prefix projection, session_history queries
internal/shell/        Native OS shell execution, Windows Job Objects / Unix PGIDs, 48k cap + spills
internal/reviewer/     Structured 3-way automated safety and shell-correctness reviewer
internal/compaction/   400k/100k agent-editable compaction, exact probe verification, Tier 2 fallback
internal/hitl/         Board state + step snapshots, visual/decision schema, expr engine, DAG layout
internal/engine/       Core turn-loop actor (commands in, typed events out), timing, tool registry
internal/appicon/      Application icon artwork, deterministic per-size renders, Windows icon resource generator
internal/ui/           Standard Gio 4-panel interface, native Markdown & GPU vector renderers, embedded IBM Plex fonts
```

---

## Tool Surface

| Category | Tool | Reviewed? | Purpose |
| :--- | :--- | :---: | :--- |
| **Workspace** | `shell` | Yes | Native OS shell execution (sequential, `48k` ingestion cap + permanent spill) |
| **Multimodal** | `view_attachment` | Yes | Load a local PNG or JPEG image into context, with the same checks, limits, and metadata removal as attachments; anything else, such as a PDF page or a slide, is rendered to PNG via `shell` first (`~/.ace_harness` strictly blocked) |
| **Context** | `session_history` | No | Paginated read-only recall (`top_level`, `user_only`, `tool_index`, `item`, `spill`) with regex |
| **Context** | `compact_context` | No | Proactive agent-authored `keep`/`drop`/`summarize` compaction verified at `<= 100k` |
| **HITL** | `update_board` | No | Update Left task map, advance active step, mutate Right carried thoughts, set `Finished` summary/quiz |
| **HITL** | `present_visual` | No | Render non-blocking interactive Gio diagrams, tradeoff plots, canvases, and reactive knobs |
| **HITL** | `decision_prompt` | No | Blocking decision quiz in the Middle pane with optional embedded visual and pre-decision Q&A |
| **Web** | `web_search` | No | OpenRouter server tool: search the web through Exa (up to 5 results per search) |
| **Web** | `web_fetch` | No | OpenRouter server tool: fetch a URL's content through Exa (up to `20,000` tokens per page) |
| **Time** | `datetime` | No | OpenRouter server tool: the current date and time in UTC |

The three server tools are always on. OpenRouter runs them in the middle of a model response, so they appear in the Middle pane as tool cards but never go through the reviewer: a search query or fetched URL can carry anything in the model's context to Exa. The system prompt tells the agent never to put secrets, credentials, private code, or personal data in them, but `ace` doesn't enforce that. **Zero Data Retention applies to model inference, not necessarily to web searches and fetches, which go through Exa under its own retention policies.** One response can make at most `10` server-tool calls. If your OpenRouter workspace's server-tool policy blocks a tool, `ace` says so in the GUI and continues without that tool for the rest of the session.

---

## Operational Security and Wire Contract

- **Configuration and storage (`~/.ace_harness`):** `ace` only writes its own state inside `~/.ace_harness`. On first run it creates the directory with owner-only access, and it refuses to start while the directory or `config.json` is accessible to other accounts (on Linux and macOS, a group or other permission bit or another owner; on Windows, an access entry for anyone but you, `SYSTEM`, and `Administrators`), printing the commands that fix it. `~/.ace_harness/config.json` stores only `api_key` and `base_url` (validated to `https://openrouter.ai/api/v1`). API keys are never read from environment variables, models and efforts are never persisted, and one main model is pinned per session. Both the reviewer policy and hard path, symlink, and hardlink guards across workspace startup (`--dir`), `shell` `cwd`, `view_attachment`, and the GUI attachment picker prohibit access to `~/.ace_harness`.
- **Transport security:** Every connection that `ace` itself makes uses exactly TLS 1.3, the post-quantum hybrid key exchange `X25519MLKEM768`, and the cipher suite `TLS_AES_256_GCM_SHA384`. It offers nothing else, and `crypto/tls` `VerifyConnection` checks what was negotiated before any HTTP request bytes are sent. There is no fallback and no way to approve one: a server or proxy without all three fails with an error that says so. `crypto/tls` has no setting for TLS 1.3 cipher suites, so `internal/provider/tls.go` overrides its internal list through `go:linkname`; if a Go release ever ignored that, connections would fail rather than use another cipher suite. If `HTTPS_PROXY` points to a plain `http://` proxy, the `CONNECT openrouter.ai:443` request to that proxy is sent before the check (the API key and prompts are not); an `https://` proxy's own handshake is held to the same TLS rule.
- **Hardcoded OpenRouter `/api/v1/responses` contract:**
	- Strictly stateless (no `store` or `previous_response_id`), using only `system`, `user`, and `assistant` message roles plus Responses `reasoning`, `function_call`, and `function_call_output` items and OpenRouter server-tool items (`openrouter:web_search`, `openrouter:web_fetch`, and `openrouter:datetime`), which are replayed verbatim.
	- Always sends `provider: {"zdr": true, "data_collection": "deny", "allow_fallbacks": true, "require_parameters": true}` (so a provider that would ignore a setting `ace` sends is never used) and `cache_control: {"type": "ephemeral"}` (plus, for a Claude reviewer, a `prompt_cache_breakpoint` after the parts that the next review repeats, because Claude caches only what a request marks); sends `include: ["reasoning.encrypted_content"]` on main turns and compaction plans, and `reasoning.summary: "auto"` whenever reasoning effort is not `"none"`. It leaves `parallel_tool_calls` at its default (`true`), because naming it would rule out providers that don't list it, including all of Claude's.
	- Whenever tools are enabled, also sends the three server tools (`openrouter:web_search` and `openrouter:web_fetch` with `engine: "exa"`, and `openrouter:datetime`) with `max_tool_calls: 10`. Token probes and full-summary requests send them with `tool_choice: "none"`, so they never run there. A compaction-plan request offers every tool as a normal step does, to reuse its prompt cache, but `ace` runs none of the calls in the reply.
	- Sends a random ID, new for each run of `ace`, as `X-Session-Id`, so OpenRouter tries to keep each model on one provider, even after a compaction, which helps its prompt cache stay warm.
	- Calls `GET /api/v1/generation` only to look up the cost of a response that ended without reporting usage, and `GET /api/v1/models/<model>/endpoints` (without your API key) once per session, before the first image, to check that the main model accepts images.
	- Omits attribution and edge-caching headers (`HTTP-Referer`, `X-Title`, `X-OpenRouter-Title`, `X-OpenRouter-Cache`) and OpenRouter plugins.
- **Reviewer isolation:** The automated reviewer sees only its static policy/rubric, the append-only **top-level transcript** (user ↔ assistant messages, the summaries with which the agent closes requests, your answers to approval and decision prompts, and `ace`'s own notes, treating yours as authoritative intent, text you pasted as data, and `assistant` as lower-trust narrative), and the proposed tool call—never raw shell output or workspace files directly (the assistant's own messages may quote them).

---

## Setup, Build, and Usage

### Prerequisites
- **Go 1.26.12+** (Go 1.21 and later downloads it by itself if yours is older, unless `GOTOOLCHAIN=local` is set)
- **Windows:** Pure Go (`CGO_ENABLED=0` works natively—no C compiler required).
- **macOS:** Xcode Command Line Tools (`xcode-select --install`) for Gio's Cocoa/Metal bindings.
- **Linux:** `gcc`, `pkg-config`, and Wayland/X11/EGL/Vulkan development headers (per [Gio's Linux install guide](https://gioui.org/doc/install)).

> [!NOTE]
> Windows is the first-class supported platform; macOS and Linux are supported but secondary.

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
