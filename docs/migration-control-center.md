# Gemini Harness v0.3.1 Migration Guide

> [!NOTE]
> Historical guide for `v0.3.1`. In `v0.5.0`, the canonical schema has **40 keys (34 active, 7 live-reloadable)**, core operations are **35** (including `team_board` per `RFC-0007`), and `execution_mode` defaults to **`"sandbox"`** per `RFC-0008` (see [Sandbox Mode Migration Guide](migration-sandbox-mode.md)).

Gemini Harness v0.3.1 refines the Control Center UI, introduces schema-driven configuration management for all 29 TOML keys, and consolidates overlapping internal operations while preserving backward compatibility via hidden deprecated aliases.

## 1. Control Center Redesign (6-Page Layout)

The loopback Control Center (`http://127.0.0.1:8766` by default) now uses a centralized industrial light-only design system (`styles.css`, `template.html`, `app.js`) across six dedicated pages:

- **Overview**: Real host CPU cores, `/proc/loadavg`, RAM, disk, and NVIDIA GPU telemetry alongside recent jobs, projects, and actionable diagnostics. Duplicate job panels have been removed.
- **Projects**: Repository registration/removal, live Git branch/commit/dirty status, worktrees, and project-scoped job counts.
- **Jobs**: Unified execution history, status filter, split-pane **cursor-based live log streaming** (`/api/job/log?id=...&cursor=...&tail_lines=...`), metrics, exit codes, cancellation, and admission recovery (`resume_admission`).
  - *Bug fix*: Earlier versions failed to render job logs in the UI because `app.js` read `data.log_tail || data.output` instead of the server's `tail` / `tail_lines` fields and ignored HTTP errors.
- **Extensions**: Pi extension runtime status, registered tools/commands/hooks, workspace skills, reload control, and a standalone **Compatibility Checker** that works even when `enable_pi_extensions = false`.
- **Connections**: Live probes for MCP gateway, OAuth metadata & identity boundaries, loopback CDP `/json/version` reachability with measured latency, Desktop status, and active PTY/LSP counts.
- **Settings**: Complete schema-driven `config.toml` editor covering all 29 canonical TOML keys with search (`/`), provenance badges (`Default`, `File`, `Env`, `CLI`), live-vs-restart indicators, tri-state `enable_workflow_v2`, change diff preview, revision conflict detection (`409 Conflict`), atomic save preserving file mode, rollback on live-apply failure, and a separate read-only Launch/Tunnel/Hub Scope panel.

## 2. Configuration & Settings Precedence

- Precedence remains **CLI flags > `GEMINI_HARNESS_*` environment variables > `config.toml` > defaults**.
- Saving from the Settings UI patches only the explicitly changed persisted keys and **never inadvertently persists** environment or CLI overrides into `config.toml`.
- Live-reloadable keys (`allow_git`, `allow_network`, `allow_gpu`, and nonempty loopback `cdp_url`) apply immediately without restarting the daemon. All other keys are persisted to `config.toml` and flagged as requiring a manual daemon restart; the runtime never silently restarts.

## 3. Operation Catalog Consolidation

The compact MCP gateway preserves its six top-level tools: `inspect`, `act`, `describe`, `batch_read`, `batch`, and `code_run`.

Under the baseline configuration (`tool_mode = "compact"`, `disable_desktop = true`, `enable_pi_extensions = true`, `enable_workflow_v2 = false`), discoverable core operations are reduced from **41 to 35**:

| Deprecated Alias (Callable, Hidden) | Canonical Replacement | Notes |
| --- | --- | --- |
| `job_stop` | `job_control(action="stop")` | Unified job lifecycle control. |
| `job_progress` | `job_inspect(mode="progress")` | Compact progress mode preserving cursor logs, GPU metrics, and resource usage. |
| `multi_edit` | `file_edit(edits=[...])` | Shared edit engine supporting single-edit and multi-edit, `expected_sha256`, `dry_run`, diagnostics, atomic writes, and rollback reporting. |
| `symbol_search` | `file_search(mode="go"|"auto", kinds=...)` | Shared search interface preserving literal, regex, glob, extensions, case sensitivity, and Go symbol filtering. |
| `pi_compat` | `pi_extensions(action="compat")` | Remains callable even when `enable_pi_extensions = false`. |
| `skill_list` | `skill_manage(action="list")` | Read-only listing action on `skill_manage`. |

All six deprecated aliases remain callable during migration so existing prompts and scripts do not break, while being omitted from default `describe()` discovery and `legacy`/`antigravity` advertised tool lists.

## 4. Context & Discovery Improvements

- `describe()` now returns concise `{name, description, read_only, actions_read_only}` entries by default, dramatically reducing initial discovery context. Pass `include_schemas=true` for full argument maps.
- `describe(query="...")` uses ranked intent-based matching with synonym expansion.
- `describe(name="...", action="...")` returns action-scoped schemas for multiplexed operations (`job_control`, `file_edit`, `file_search`, `pi_extensions`, `skill_manage`, `project_manage`, `git_ops`, `browser_cdp`, `pty_session`, `lsp_query`, `semantic_nav`).

## Removed Operations
- **`account_continuation`** (and `internal/continuation`) has been removed, reducing baseline discoverable core operations from **35 → 34**. Use `session_handoff` for read-only workspace continuity across chats/accounts (and workflow tasks or repo notes for chat-only next steps). Any pre-existing `.harness/continuation/` files on disk are left untouched and can be deleted manually.
