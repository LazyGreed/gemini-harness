# Features & Power-User Guide

This guide covers every local-agent capability in Gemini Harness (`v0.2.3`) with concrete examples.

[Host CLI Mode & Live Reload](#host-cli-mode--live-reload) · [First-Class Git & Symbol Search](#first-class-git--symbol-search) · [Isolated Pi Extensions](#isolated-pi-extensions) · [Priority & Multi-Project Jobs](#priority--multi-project-jobs) · [Codemode](#pi-style-codemode) · [/swarm & Subagents](#swarm--subagents) · [Interactive PTY](#interactive-pty-terminals) · [Semantic LSP](#headless-semantic-lsp) · [Chrome CDP](#persistent-host-chrome-cdp) · [Patch & Checkpoints](#multi-file-apply_patch--checkpoints)

---

## Host CLI Mode & Live Reload

By default, compute tools (`shell_exec`, `code_run`, `job_start`) run inside Bubblewrap (`execution_mode = "sandbox"`). For single-user local development — where you want your real `$HOME`, `git`/`gh` keyring credentials, language caches, Unix sockets, and GPU — switch to `host` mode:

```toml
# .harness/config.toml
execution_mode = "host"
allow_git = true
allow_network = true
allow_gpu = true
disable_desktop = true
cdp_url = "http://127.0.0.1:9222"
```

### Hot-Reload Without Restarting

- **From the terminal:** send `SIGHUP` to the running `gemini-harness serve` process (`pkill -HUP -f "gemini-harness serve"`).
- **From the browser:** open `http://127.0.0.1:8766/`, flip **Execution Mode** (`host` ↔ `sandbox`) or flags in the **Live Execution Policy** bar, and click **Apply Live** (tick **Save to `config.toml`** to persist across restarts).

> Scoped V2 workflow verification (`v2_verify_stream`, `v2_verify_integration`) always remains locked to Bubblewrap `sandbox` mode for deterministic, isolated checks.

---

## First-Class Git & Symbol Search

- **`git_ops`:** Structured, workspace-confined Git operations (supporting nested `repo_path`) without brittle shell escaping:
  - Read actions: `status`, `diff` (`staged`, `stat`, `context`, `ref`, `paths`), `log` (`max_count`, `ref`, `paths`).
  - Write actions: `branch` (`list`/`create`/`delete`), `commit` (`message`, `paths`, `amend` blocked on published commits), `fetch`, `pull` (`--ff-only` / `--rebase`), `push` (force-push always rejected), `tag` (`list`/`create`/`delete`), and `stash` (`list`/`push`/`pop`/`apply`/`drop`).
- **`symbol_search`:** Fast workspace symbol & text search (`query`, `path`, `mode`: `auto`/`go`/`text`, `kinds`, `extensions`, `regex`, `case_sensitive`, `max_results`). Indexes Go files via `go/ast` (`engine: "go-ast"`) and falls back to ripgrep or a bounded native walker for other languages.
- **Inline post-edit diagnostics & `session_handoff`:** Pass `diagnostics: true` on `file_write`, `file_edit`, or `apply_patch` to return LSP diagnostics in the same call. Call `session_handoff` (`repo_path`, `project_id`) for a compact one-shot resume snapshot in fresh chats.
- **On-demand `browser_cdp`:** Use `action: "launch"` to spawn headless Chromium on demand and `action: "close"` for clean process-group teardown.
- **Multi-user Hub & Tailscale:** See [docs/multi-user-hub.md](multi-user-hub.md) for `gemini-harness install-system`, `gemini-harness hub`, `start --tailscale` / `--tailscale-funnel`, and hub removal.

---

## Isolated Pi Extensions

Enable Pi packages and TypeScript/JS extensions without requiring the Pi CLI or Pi inference:

```toml
# .harness/config.toml
enable_pi_extensions = true
# pi_extension_paths = ["/path/to/extra/extensions"]
```

- Auto-discovers `~/.pi/agent/extensions/`, `.pi/extensions/`, configured paths, and `package.json` manifests (`"pi": {"extensions": [...]}` / `"extensions": [...]`).
- Actions on `pi_extensions`: `status` (read-only), `reload` (hot-reload), `call_tool`, and `call_command`.
- See [Pi Compatibility Matrix](pi-compatibility-matrix.md) for Tier 1 (tools/commands/skills), Tier 2 (tool-call/result hooks), and Tier 3 (unsupported TUI/inference hooks).

---

## Priority & Multi-Project Jobs

- `job_start` accepts optional `priority` (higher integer runs first within queued GPU and CPU lanes) and `project_id` (scopes jobs per project).
- `job_inspect` accepts `project_id` to filter jobs by project and returns persisted artifact paths, checkpoint paths, and latest parsed metrics across gateway restarts.

---

## Pi-Style Codemode

Inspired by [Pi Codemode](https://docs.pi.dev/latest/codemode), `codemode` lets an agent write a single JavaScript (`node`, default) or Python (`python3`) script that calls multiple harness tools in loops or parallel — filtering large raw payloads locally before returning a concise result.

Every call flows through an ephemeral `127.0.0.1:0` HTTP RPC bridge protected by a per-invocation 256-bit bearer token and routed through the main dispatcher (preserving audit logging, emergency stop, and confinement).

### Built-in Globals (JavaScript)

- `await tools.<operation>(args)` — invoke any harness tool (`file_read`, `file_search`, `lsp_query`, `browser_cdp`, `shell_exec`, `swarm_manage`, etc.)
- `await searchTools(query)` / `await describeTool(name)` / `ALL_TOOLS`
- `text(value)` — append text or JSON to the returned output (or simply `return value`)
- `await agent(spec)` / `await parallel(specs, group_id)` / `await pipeline(steps)` — first-class subagent orchestration DSL

### Example

```json
{
  "name": "codemode",
  "args": {
    "language": "js",
    "code": "const [arch, review] = await parallel([\n  { role: 'nora', prompt: 'Summarize auth middleware in internal/gateway' },\n  { role: 'vera', prompt: 'Audit recent diff in internal/cdp' }\n]);\nreturn { arch: arch.results[0].output, review: review.results[0].output };"
  }
}
```

---

## `/swarm` & Subagents (Optional)

Set `enable_swarm = true` in `.harness/config.toml` to enable `swarm_manage` (disabled by default in `v0.2.0` so Gemini Web handles native subagents without extra catalog overhead). When enabled, `swarm_manage` turns Gemini Harness into a multi-agent coordinator backed by your local `pi` CLI (with automatic fallback to `claude` or `codex`).

### Role Discovery

Roles are loaded automatically from:
1. Built-in Quintet defaults (`felix`, `vera`, `nora`, `iris`)
2. `~/.pi/agent/agents/*.md` (global Pi roles)
3. `.harness/agents/*.md` (workspace overrides)

Read-only roles (`vera`, `nora`, `iris`, `reviewer`, `scout`, `explore`) automatically launch `pi` with `--tools read,grep,find,ls`.

### Actions

| Action | Read-only | Purpose |
| :--- | :---: | :--- |
| `roles` | yes | Show detected CLI runner (`pi`/`claude`/`codex`) and discovered role files. |
| `fleet` / `status` | yes | List all agents (or inspect one `agent_id` with full stdout/stderr) and recent mailbox messages. |
| `spawn` | no | Spawn one subagent (`role`, `prompt`, `cwd`, `model`, `isolate_worktree`, `task_id`, `stream_id`, `wait`). |
| `swarm` | no | Fan out up to 16 parallel subagents (`agents: [...]`, `group_id`, `isolate_worktree`, `task_id`, `wait`). |
| `wait` | no | Block until an `agent_id` or `group_id` completes (`wait_sec`). |
| `steer` / `resume` | no | Send a follow-up prompt to an existing agent's persistent session (`pi -p -c --session-dir ...`). |
| `send_message` / `read_mailbox` | no / yes | Quintet v2 peer mailbox (`from`, `to`, `subject`, `body`, `group_id`) for `Felix ↔ Vera` handoffs. |
| `stop` | no | Cancel one `agent_id`, a `group_id`, or all running agents. |

### Worktree Isolation

Pass `isolate_worktree: true`:
- **With `task_id`:** delegates directly to `worktree_manage`, creating a V2 linked worktree under `<repo>/.wt/<task_id>/<stream_id>` ready for `v2_verify_stream`.
- **Without `task_id`:** creates an ad-hoc detached worktree under `<repo>/.wt/swarm/<group_id>/<name>`.

---

## Interactive PTY Terminals

`pty_session` provides persistent Linux `/dev/ptmx` terminals for dev servers, interactive CLIs, and REPLs — confined to the workspace directory.

- `open`: start `/bin/bash` or any command (`cwd`, `cols`, `rows`, `name`)
- `write`: send input (`input`, `append_newline: true`) or control signals (`SIGINT`, `EOF`, `SIGTERM`, `SIGKILL`)
- `read`: incremental cursor reads with ANSI stripping, `expect_regex` (wait until pattern matches), and `settle_ms` (wait until output quiets)
- `resize`, `list`, `close`

---

## Headless Semantic LSP

`lsp_query` lazily spawns and reuses installed language servers over JSON-RPC 2.0 stdio:

| Language | Server Binary | Extensions |
| :--- | :--- | :--- |
| Go | `gopls` | `.go` |
| Python | `ruff server` | `.py`, `.pyi` |
| Rust | `rust-analyzer` | `.rs` |
| TypeScript / JS | `typescript-language-server --stdio` | `.ts`, `.tsx`, `.js`, `.jsx` |
| C / C++ | `clangd` | `.c`, `.h`, `.cc`, `.cpp`, `.hpp` |

Supported actions: `servers`, `definition`, `references`, `hover`, `symbols`, `diagnostics`, `rename` (`new_name` — applies workspace-confined `WorkspaceEdit`), `format`, and `stop`.

---

## Persistent Host Chrome CDP

Start Chrome or Chromium with remote debugging on loopback:

```sh
google-chrome --remote-debugging-port=9222
```

`browser_cdp` maintains persistent per-target WebSocket sessions that passively record `Runtime.consoleAPICalled`, `Runtime.exceptionThrown`, `Network.responseReceived`, and `Network.loadingFailed` (200-event ring buffers):

- **Read actions:** `targets`, `dom_snapshot` (structured headings/links/controls/text), `console` (`limit`, `clear`), `network` (`limit`, `errors_only`, `clear`)
- **Write actions:** `navigate`, `eval`, `click` (`selector`), `type` (`selector`, `text`), `screenshot` (`path`)

---

## Multi-File `apply_patch` & Checkpoints

- **`apply_patch`:** apply multi-file, multi-hunk unified diffs atomically with ±50-line fuzzy context matching and `dry_run: true` preview. Rejects `.harness`, `.git`, and path traversal.
- **`checkpoint_manage`:** `create` (`label`, `paths`), `list`, `restore` (`checkpoint_id`), and `delete`. Snapshots live in `.harness/private/checkpoints/` with SHA-256 manifests and appear in the Control Center dashboard for one-click rollback.
