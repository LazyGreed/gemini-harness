# Features & Power-User Guide

This guide covers every local-agent capability added in Gemini Harness (`v0.1.5`–`v0.1.6`) with concrete examples.

[Host CLI Mode & Live Reload](#host-cli-mode--live-reload) · [Codemode](#pi-style-codemode) · [/swarm & Subagents](#swarm--subagents) · [Interactive PTY](#interactive-pty-terminals) · [Semantic LSP](#headless-semantic-lsp) · [Chrome CDP](#persistent-host-chrome-cdp) · [Patch & Checkpoints](#multi-file-apply_patch--checkpoints)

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

## `/swarm` & Subagents

`swarm_manage` turns Gemini Harness into a multi-agent coordinator backed by your local `pi` CLI (with automatic fallback to `claude` or `codex`).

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
