# Features Guide

Narrative overview of the 35 core Gemini Harness operations (`v0.5.1`, 6 top-level MCP tools: `describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run`). For exhaustive argument tables, see [Operations Catalog](operations-catalog.md). For CLI flags, config keys, hosting, and troubleshooting, see [CLI Reference](cli-reference.md), [Configuration Reference](configuration.md), [Hosting & Networking](hosting-and-networking.md), and [FAQ & Troubleshooting](faq.md).

Call read-only operations through `inspect` (or `batch_read`, which spills individual results >= `MinBatchSpillBytes` = 1024 bytes to `context_mode` when envelopes exceed budget) and mutating operations through `act` (or `batch`). Pass `idempotency_key` on `act` to prevent duplicate mutations on retries, and pass explicit `project_id` on file, Git, search, test, PTY, LSP, CDP, or job operations to route across concurrent independent projects.

---

## Context Mode, Masking & Artifacts (Deterministic Output Discipline)

Gemini Harness enforces the deterministic actionable-output invariant: Gemini receives concise, masked, actionable output while full outputs stay locally retrievable on disk, with zero LLM summarization, conversation compaction, or extra inference.

- **`context_mode` (`internal/contextmode`):** Indexes large tool outputs locally into line-and-byte bounded chunks (`EntryID`) for on-demand retrieval without streaming raw blobs into chat.
  - Actions: `index`, `query` (ranked BM25/term-frequency search with inclusive RFC3339 `since`/`until` bounds), `recall` (evenly-spaced temporal window sampling via `since_expr`, `max_samples`, `max_excerpt_bytes`), `compact` (zero-LLM deterministic rolling digest keeping `keep_recent` and leaving raw `.raw`/`.idx.json` immutable), `read_range` (exact 1-based line ranges), `list`, `get`, and `delete`.
- **Rule-based masking (`internal/masking`):** Deterministic post-processing rules applied automatically before responses return to Gemini: `strip_ansi` (CSI/OSC/ESC removal), `collapse_cr` (resolves progress-bar/spinner overwrites), `collapse_duplicates` (collapses consecutive identical lines with `[repeated N times]`), `drop_line_regex`, `drop_line_prefix`, and `replace_regex`.
- **`artifact_manage` (`internal/artifacts`):** Persists generated files and blobs atomically under typed records (`ArtifactKind`: `report`, `screenshot`, `binary`, `log`, `diff`, `other`) with SHA-256 digests and labels, retrievable on demand by `ArtifactID`.
  - Actions: `put`, `get`, `read`, `list`, and `delete`.

## Adaptive Execution, Receipts & Advanced Code Mode

- **Adaptive execution (`internal/adaptive`):** Deterministic `Planner` that selects `sync`, `background` (via `internal/jobs`), or `batched` execution based on typed `Policy` thresholds, `RequestProfile`, and caller `Hint` (`interactive`, `long_running`, `server`, `bulk_read`, `bulk_check`) with explicit override and fallback support.
- **Execution receipts (`internal/receipts`):** Compact, verifiable typed `ExecutionReceipt` records (`KindEdit`, `KindTest`, `KindCommand`, `KindBatch`) classifying outcomes (`success`, `failed`, `uncertain`, `timeout`, `cancelled`) with SHA-256 digests (`ComputeDigest`/`VerifyDigest`) and pointers to full local ground-truth logs in `LogStore`.
- **Advanced Code Mode (`codemode` / `code_run` / `internal/codemode`):** Host-only (`requires execution_mode = "host"` per `RFC-0008`). Run either a JavaScript (`node`/`bun`) / Python script over an ephemeral authenticated loopback RPC bridge, or a structured declarative `Plan` supporting:
  - Intermediate variables (`$var` and `${var.path}` via `VarStore`).
  - Conditional steps (`when` predicates).
  - Bounded `parallel_read` fan-out.
  - Deterministic `select_fields` output projection.
  - Strict `max_tool_calls` and timeout budgets enforced across every step.

## Semantic Navigation, Code Editing & Testing

- **`semantic_nav` (`internal/semantic`):** Incremental stdlib repository intelligence engine (`go/parser` + `go/ast` for Go, deterministic extractors for TypeScript, JavaScript, and Python) with `ModTime` + `Size` + SHA-256 skip checks and atomic `safefs` persistence.
  - Actions: `refresh`, `symbols` (filter by name/kind/file/exported), `references`, `dependencies` (forward/reverse file and package graphs), and `affected_files` (impact analysis from changed files).
- **`file_tree`:** Lists files and directories in a bounded tree (`path`, `max_depth`, `max_entries`, `include_ignored`). Defaults to `format="tree"` (also supports `"both"` and `"json"`).
- **`repo_map`:** Generates a compressed file tree with top-level signatures for Go (AST), Python, TypeScript/JavaScript, Rust, C/C++, Java, Kotlin, Ruby, PHP, Zig, and Shell, or a custom regex via `pattern` (`path`, `max_depth`, `max_files`, `max_chars`). Ranks files in 3 priority tiers before applying `max_files` (tier 0: primary source files with a signature extractor; tier 1: deprioritized test/doc paths such as `test/`, `tests/`, `__tests__/`, `docs/`, `doc/`, `*_test.*`, `*.test.*`, `*.spec.*`, `test_*`; tier 2: files without an extractor when no custom `pattern` is set) and scales per-file signature caps dynamically (`>100` files -> 8, `>50` files -> 12).
- **`file_write` / `file_edit` / `apply_patch`:** Atomic edits with optional `expected_sha256`, `dry_run: true`, and inline LSP `diagnostics: true`. `file_edit` handles both single edits and multi-file `edits[]` batches (up to 64 edits with rollback; `multi_edit` remains callable as a hidden deprecated alias). `apply_patch` supports multi-hunk fuzzy unified diffs.
- **`test_run`:** Executes natively on Linux under process-group lifecycle control (`Setpgid`). Auto-detects `go`, `pytest`, `unittest`, `cargo`, and `npm`, or runs any arbitrary runner via `command` (`runner: "custom"`). Returns structured `passed`/`failed` counts, failing test names, and a bounded failure tail.
- **`monitor`:** Read-only bounded condition waiter (`inspect`, zero confirmation prompt) supporting five kinds: `http` (status code + regex, SSRF-checked), `tcp` (`host:port`), `file` (exists, `on_change`, or regex), `log` (tail or `from_start` with rotation handling and regex), and `pid` (exit or `invert: true`). Pass `ephemeral: true` to skip `context_mode` indexing while retaining secret masking.
- **`web_fetch`:** Performs a bounded HTTP(S) `GET` (`url`, `max_chars`, `timeout_sec`), stripping HTML to readable text or pretty-printing JSON. Allows loopback dev servers (`127.0.0.1`, `localhost`) and blocks cloud metadata/link-local IPs.

## Browser Intelligence (`browser_cdp` / `internal/cdp`)

Multi-backend loopback browser automation (`backend="auto"|"cdp"|"bidi"|"bridge"`) supporting Chromium CDP (with per-project `BrowserContext` isolation and idle headless cleanup), LibreWolf/Firefox WebDriver BiDi (`launch(browser="librewolf"|"firefox")` with `MOZ_REMOTE_ALLOW_SYSTEM_ACCESS` stripped), and the live WebExtension Bridge (`extensions/browser-bridge`, `bridge_status`):

- **Core actions:** `launch`, `close`, `targets`, `navigate`, `eval`, `click`, `type`, `screenshot`, `resize` (`width`, `height`, `device_scale_factor`, `mobile`), `close_project`, `bridge_status`.
- **`dom_snapshot`:** Unified cross-backend (`cdp`, `bidi`, `bridge`) page snapshot returning normalized `{title, url, text, controls, headings, links}` with optional `selector` and `max_chars`.
- **`accessibility_snapshot`:** Captures a pruned, depth- and node-bounded accessibility tree for semantic inspection.
- **`capture_dom_snapshot` / `dom_diff`:** Captures structured DOM snapshots and computes deterministic added/removed node, attribute, and text diffs.
- **`console_errors`:** Reads a bounded 200-entry per-session ring buffer capturing `Runtime.consoleAPICalled` errors/warnings, `Runtime.exceptionThrown`, and `Log.entryAdded`.
- **`responsive_verify`:** Exercises mobile, tablet, and desktop viewport presets via `Emulation.setDeviceMetricsOverride`, reporting horizontal overflow, clipped elements, and per-viewport console errors.

## Universal Pi Compatibility (`.pi` / `internal/piext`)

Enabled by default (`enable_pi_extensions = true` in `.harness/config.toml`; set `false` to disable). Runs natively with `node` or `bun` (no Pi CLI or container runtime required). Allowed in `sandbox` mode as an unsandboxed host sidecar reporting `sandboxed: false` telemetry (`RFC-0008`).

- Discovers `~/.pi/agent/extensions/`, `.pi/extensions/`, `~/.pi/agent/skills/`, `.pi/skills/`, and `.pi/packages/` (including scoped `@scope/pkg` directories).
- Actions on `pi_extensions`: `status`, `reload`, `call_tool`, `call_command`, `pkg_install` (npm with `--ignore-scripts`, Git URL with hooks disabled, or local path), `pkg_list`, `pkg_update`, `pkg_remove`, `compat`, `quarantine_status`, and `quarantine_diff` (`RFC-0010` SHA-256 contract pinning; approval via host CLI `gemini-harness quarantine approve` only).
- **Universal compatibility verifier (`VerifyPackageCompat`):** Inspects Pi packages against actual supported Tier 1/2/3 harness APIs and returns a structured `CompatReport` (`CapabilityStatus`, `CapabilityCheck`) reporting unsupported capabilities explicitly instead of failing silently.
- Direct dispatch: invoke loaded Pi tools directly via `act` with `name: "pi:<tool>"` or inspect schemas via `describe(name: "pi:<tool>")`. See [Pi Compatibility Matrix](pi-compatibility-matrix.md).

## Multi-Machine Routing

- **`machine_route` (`internal/routing`):** Fail-closed by default (`allow_machine_route = false`). Explicit typed routing across registered local or remote Linux machines (`MachineID`, `MachineSpec`, `MachineRegistry` with atomic `safefs` persistence) executing outside the Bubblewrap sandbox (`RFC-0008`).
  - Actions: `register`, `unregister`, `list`, and `exec`.
  - Supports native `local` execution (`TransportLocal`) and non-interactive `ssh` (`TransportSSH` with `BatchMode=yes` and `ConnectTimeout`).

## Team Board Collaboration (`team_board` / `internal/teamboard`)

Persistent peer-to-peer collaboration plane for autonomous Gemini conversations across accounts, MCP instances, machines, and projects (`RFC-0007`). Enable with `enable_team_board = true` in `.harness/config.toml` (defaults: `team_board_max_messages = 500`, `team_board_default_lease_sec = 900`). See **[Team Board Guide](teamboard-guide.md)** for full topologies, process ownership rules, and multi-chat Git worktree workflows.

- **MCP operation (`team_board`):**
  - Read actions (`inspect`): `status`, `read` (cursor-based incremental retrieval with bounded `wait_sec <= 15s`; `wait_sec > 0` is rejected inside `batch_read` and does not hold `Dispatcher.reads`).
  - Mutating actions (`act`, supporting `idempotency_key`): `join`, `leave`, `post` (`kind`: `message`, `blocker`, `decision`), `claim` (atomic exclusive scope lease with implicit renewal on caller activity), and `release`.
  - Resilience: piggybacked unread pings on ordinary tool responses, restart-resilient re-registration, and explicit `participant_id` scoping.
- **Standalone CLI (`gemini-harness teamboard`):**
  - `gemini-harness teamboard serve [--listen 127.0.0.1:8767] [--ui-listen 127.0.0.1:8768] [--data-dir DIR] [--max-messages 500] [--default-lease-sec 600]` (serves `/healthz`, `/v1/teamboard/call`, and loopback UI; in-process config defaults to `team_board_default_lease_sec = 900`).
  - `gemini-harness teamboard profile set <name> --url URL --token TOKEN | list | delete <name>` (stored in `.harness/private/teamboard-profiles.json`, mode `0600`).
  - `gemini-harness teamboard member add <board> <principal> [--label LABEL] [--data-dir DIR] | revoke <board> <target> [--data-dir DIR]`.
- **Control Center:** Adds an optional 7th `Team Board` tab when `enable_team_board = true` for inspecting participants, live feed, active claims, human posting, and claim/member revocation.

## First-Class Git, Hooks & Discovery

- **`git_ops`:** Structured Git commands with optional `repo_path` for nested repositories (`status`, `diff`, `log`, `show`, `blame`, `branch`, `commit` refusing amending published commits, `fetch`, `pull`, `push` rejecting force-push, `tag`, `stash`).
- **`file_search`:** Literal, regex, glob, and Go AST symbol search (`mode="go"|"auto"`, `kinds`); `symbol_search` remains callable as a hidden deprecated alias.
- **Declarative hooks (`.harness/hooks.toml`):** Runs deterministic `[[on_edit]]` (with automatic file rollback on `block_on_fail = true`) and `[[on_commit]]` shell gates directly through `compute.Engine`:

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

- **Lean Discovery & Live Policy:**
  - `describe`: filter with `query`, `compact: true`, or `name` (including `pi:<tool>`).
  - `workspace_bootstrap`: lean summary including `AGENTS.md`/`GEMINI.md`/`CLAUDE.md` effective context (omitting empty `ContextDocument.Content` via `omitempty`) and nested/path-scoped guidance (`path`) by default (`full: true` adds verbose runtime telemetry and full Pi descriptions).
  - `session_handoff`: single-call resume snapshot with optional `repo_path` and `project_id`.
  - `config_reload`: hot-reloads all 7 live-reloadable policy flags (`allow_browser_cdp`, `allow_git`, `allow_gpu`, `allow_machine_route`, `allow_network`, `cdp_url`, `enable_secret_masking`) from `.harness/config.toml` directly from chat.

## Dev Runtime: PTY, LSP, Jobs & Checkpoints

- **`pty_session`:** Persistent Linux `/dev/ptmx` terminals (`open`, `write`, `read`, `exec`, `attach`, `resize`, `close`, `list`) with `project_id`, `expect_regex`, and `settle_ms`.
- **`lsp_query`:** Lazy stdio LSP clients auto-detecting `gopls`, `ruff`, `rust-analyzer`, `typescript-language-server`, and `clangd`, or arbitrary `server_cmd`.
- **`job_start` / `job_inspect` / `job_control`:** Detached background jobs with `dedupe_key`, `priority` queuing, `project_id` routing and filtering, `wait_for_exit` long-polling, `metric_regex` extraction, and `gpu_status` telemetry (`job_stop` and `job_progress` remain callable as hidden deprecated aliases for `job_control(action="stop")` and `job_inspect(mode="progress")`).
- **`checkpoint_manage`:** Create, list, restore, or delete SHA-256 file rollback checkpoints (supports `project_id`).

## Multi-User Hub & Tailscale

See **[docs/multi-user-hub.md](multi-user-hub.md)** for `gemini-harness install-system`, `gemini-harness hub`, `start --tailscale` / `--tailscale-funnel`, and hub removal.
