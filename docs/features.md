# Features Guide (`v0.2.9`)

Usage reference for Gemini Harness operations. Call read-only operations through `inspect` (or `batch_read`) and mutating operations through `act` (or `batch`). Pass `idempotency_key` on `act` to prevent duplicate mutations on retries, and pass explicit `project_id` on file, Git, search, test, PTY, LSP, CDP, or job operations to route across concurrent independent projects.

---

## Lean Discovery & Continuity

- **`describe`:** Filter the catalog with `query` (e.g. `{"query": "git"}`) or set `compact: true` to return only `{name, description, read_only}`. Pass `name` for one operation's full JSON Schema, including loaded Pi tools (`{"name": "pi:<tool>"}`).
- **`workspace_bootstrap`:** Returns minimal project/workspace state by default (execution mode, active tasks, loaded `.pi` tools/commands/skills as `{name, description}`, and compact runtime counts). Pass `full: true` for verbose GPU/desktop/LSP/PTY/CDP snapshots and full `AGENTS.md`.
- **`session_handoff`:** Pass optional `repo_path` and `project_id` to get a single-call resume snapshot when starting a fresh Gemini Web chat.
- **`config_reload`:** Hot-reloads mutable policy flags (`execution_mode`, `allow_git`, `allow_network`, `allow_gpu`, `cdp_url`) from `.harness/config.toml` directly from chat.

## Code Navigation, Editing & Testing

- **`repo_map`:** Generates a compressed file tree with top-level signatures for Go (AST), Python, TypeScript/JavaScript, Rust, C/C++, Java, Kotlin, Ruby, PHP, Zig, and Shell, or pass a custom regex via `pattern` (`path`, `max_depth`, `max_files`, `max_chars`). In `sandbox` mode, per-file symlinks escaping the workspace are skipped.
- **`multi_edit`:** Applies up to 64 exact-text edits across multiple files using unpredictable temp files (`os.CreateTemp`), `Sync()` + `Rename()`, and best-effort rollback that reports any restoration error. Supports `dry_run: true` and inline LSP `diagnostics: true`.
- **`file_write` / `file_edit` / `apply_patch`:** Atomic edits with optional `expected_sha256` and inline LSP `diagnostics: true`. `apply_patch` supports multi-hunk fuzzy unified diffs and `dry_run: true`.
- **`test_run`:** Executes inside the active compute boundary (Bubblewrap in `sandbox` mode, host in `host` mode). Auto-detects `go`, `pytest`, `unittest` (automatic fallback when `pytest` is absent, honoring `target` and `filter`), `cargo`, and `npm`, or runs any arbitrary runner via `command` (`runner: "custom"`). Returns structured `passed`/`failed` counts, failing test names, and a bounded failure tail.
- **`monitor`:** Read-only bounded condition waiter (`inspect`, zero confirmation prompt) supporting five kinds: `http` (status code + regex, SSRF-checked), `tcp` (`host:port`), `file` (exists, `on_change`, or regex), `log` (tail or `from_start` with rotation handling and regex), and `pid` (exit or `invert: true`). Defaults to `timeout_sec: 20` and `interval_ms: 250` to stay safely under reverse-proxy timeouts.
- **`web_fetch`:** Performs a bounded HTTP(S) `GET` (`url`, `max_chars`, `timeout_sec`), stripping HTML to readable text or pretty-printing JSON. Allows loopback dev servers (`127.0.0.1`, `localhost`) and blocks cloud metadata/link-local IPs.

## First-Class Git & Symbol Search

- **`git_ops`:** Structured Git commands with optional `repo_path` for nested repositories:
  - Read: `status`, `diff` (`staged`, `stat`, `context`, `ref`, `paths`), `log` (`max_count`, `ref`, `paths`).
  - Write: `branch` (`list`/`create`/`delete`), `commit` (`message`, `paths`, refuses amending published commits), `fetch`, `pull` (`--ff-only` default or `rebase: true`), `push` (rejects force-push), `tag` (`list`/`create`/`delete`), and `stash` (`list`/`push`/`pop`/`apply`/`drop`).
- **`symbol_search`:** Go AST indexing (`engine: "go-ast"`) with ripgrep/native fallback (`query`, `path`, `mode`, `kinds`, `extensions`, `regex`, `case_sensitive`, `max_results`).

## Declarative Boundary Hooks (`.harness/hooks.toml`)

Run deterministic checks on edits and commits inside the active execution boundary (Bubblewrap in `sandbox` mode, host in `host` mode) without writing an extension:

```toml
[[on_edit]]
name = "gofmt"
glob = "*.go"
command = "gofmt -w {{path}}"
timeout_sec = 15
block_on_fail = false

[[on_commit]]
name = "unit-tests"
command = "go test ./..."
timeout_sec = 60
block_on_fail = true
```

`on_edit` runs after `file_write`, `file_edit`, `multi_edit`, and `apply_patch` (skipped on `dry_run`). When `block_on_fail = true` fails, modified files are rolled back to their pre-edit snapshots before returning the error. `on_commit` runs before `git_ops commit` and blocks the commit on non-zero exit by default.

## Isolated Pi Extensions & Package Manager (`.pi`)

Enable with `enable_pi_extensions = true` in `.harness/config.toml`. Requires `node` or `bun` (no Pi CLI required).

- Discovers `~/.pi/agent/extensions/`, `.pi/extensions/`, `~/.pi/agent/skills/`, `.pi/skills/`, and `.pi/packages/` (including scoped `@scope/pkg` directories).
- Actions on `pi_extensions`: `status`, `reload`, `call_tool`, `call_command`, `pkg_install` (npm, Git URL, or local path via `source` + optional `name`), `pkg_list`, `pkg_update`, and `pkg_remove`.
- Direct dispatch: invoke loaded Pi tools directly via `act` with `name: "pi:<tool>"` or inspect schemas via `describe(name: "pi:<tool>")`.
- Live Tier 2 `tool_call` (block/mutate) and `tool_result` (redact/replace) hooks execute in the main dispatcher. See [Pi Compatibility Matrix](pi-compatibility-matrix.md).

## Dev Runtime: PTY, LSP, CDP, Jobs & Codemode

- **`pty_session`:** Persistent Linux `/dev/ptmx` terminals (`open`, `write`, `read`, `resize`, `close`, `list`) with `project_id`, `expect_regex`, and `settle_ms`.
- **`lsp_query`:** Lazy stdio LSP clients auto-detecting `gopls`, `ruff`, `rust-analyzer`, `typescript-language-server`, and `clangd`, or pass `server_cmd` (e.g. `"basedpyright-langserver --stdio"`, `"zls"`, `"jdtls"`) to run any installed language server (`servers`, `definition`, `references`, `hover`, `symbols`, `diagnostics`, `rename`, `format`, `stop`).
- **`browser_cdp`:** Persistent Chrome DevTools Protocol client with per-project `BrowserContext` isolation (`project_id`, `close_project`), responsive viewport `resize` (`width`, `height`, `device_scale_factor`, `mobile`), automatic idle headless Chromium cleanup (`10m` default), and auto-launch on mutating actions (`navigate`, `eval`, `click`, `type`, `screenshot`, `resize`). `targets` remains read-only and returns a launch hint when offline.
- **`job_start` / `job_inspect` / `job_control` / `job_stop`:** Detached background jobs with `dedupe_key` (prevents duplicate active runs), `priority` queuing, `project_id` routing and filtering, `metric_regex` extraction, and `gpu_status` telemetry.
- **`codemode`:** Run a single JavaScript (`node`) or Python script orchestrating `tools.<op>(args)` over an ephemeral authenticated loopback RPC bridge.
- **`checkpoint_manage`:** Create, list, restore, or delete SHA-256 file rollback checkpoints (supports `project_id`).

## Multi-User Hub & Tailscale

See **[docs/multi-user-hub.md](multi-user-hub.md)** for `gemini-harness install-system`, `gemini-harness hub` (OAuth 2.1 + PKCE, idle reaper, `SIGHUP` reload, `add-user`/`rotate-token`/`revoke-user`, loopback Admin Dashboard), `start --tailscale` / `--tailscale-funnel`, and hub removal.
