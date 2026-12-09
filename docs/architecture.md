# Gemini Harness Architecture

A request from Gemini travels through an optional HTTPS tunnel (or directly over loopback) to the Go MCP gateway on your Linux machine. The gateway verifies OAuth 2.1 / PKCE authorization, validates arguments, dispatches to the requested backend, and logs every call to the audit trail. The operator Control Center listens separately on loopback `127.0.0.1:8766`. [Setup guide](gemini-setup.md) · [Feature guide](features.md)

[Gateway & Dispatch](#gateway-and-tool-dispatch) · [Package Boundaries](#package-boundaries-and-ddd-layering) · [Execution Boundaries](#execution-boundaries) · [Persistent State](#persistent-state)

```mermaid
flowchart TD
    A[Local MCP Client] --> G[Go MCP Gateway :8765]
    B[Gemini Web] --> T[Cloudflare HTTPS Tunnel] --> G
    G --> C["Compute & Files<br/>host CLI or Bubblewrap · apply_patch"]
    G --> CM["Codemode<br/>Loopback RPC · JS/Python"]
    G --> DEV["Dev Tools<br/>PTY · LSP · Chrome CDP · monitor · Jobs"]
    G --> WF["Quintet Workflow v2<br/>Worktrees · Adaptive Gates · Recovery"]
    G --> D["Optional Isolated Desktop<br/>Xvfb · Cua Driver"]
    UI["Control Center :8766 (SSE)"] -.-> G
```

## Gateway and tool dispatch

- **`cmd/gemini-harness`** is a thin CLI composition root (`main.go` -> `internal/cli`), wired to `internal/harness` and `internal/dispatch` to serve stateless Streamable HTTP at `POST /mcp` (default `127.0.0.1:8765`). It negotiates MCP `2025-11-25`, dynamically prunes disabled subsystems (`cua_*`/`desktop_manage`, `pi_extensions`) from `describe`, enforces `idempotency_key` deduplication and explicit `project_id` routing (`internal/routing`), propagates MCP `notifications/cancelled` and HTTP disconnects into active process groups, and exposes `/healthz` (reporting `execution_mode`, `desktop_enabled`, `pi_extensions_enabled`, active PTYs, running LSPs, sandbox readiness, and uptime).
- **`internal/gateway`** (backed by shared OAuth and loopback/SSRF primitives in `internal/oauth` and `internal/netguard`) handles MCP initialization, discovery, resources, and OAuth 2.1 authorization-code grants with PKCE S256. Access tokens expire after 1 hour; refresh tokens rotate access tokens automatically.
- **Control Center (`internal/dashboard`)** binds strictly to `127.0.0.1:8766` (loopback-only, rejecting forwarding headers and non-same-origin requests) and exposes:
  - `GET /`, `GET /app.js` (under `script-src 'self'`), `GET /api/events` (SSE `state` stream), and `GET /api/job/log?id=<job_id>`.
  - CSRF-protected (`token` + same-origin + `application/x-www-form-urlencoded`) `POST` endpoints: `/emergency-stop`, `/action/policy` (live `execution_mode`, `allow_network`, `allow_gpu`, `allow_git`, `cdp_url`, optional `persist`), `/action/reload` (`config.toml`), `/action/job/control`, `/action/project/refresh`, and `/action/piext/reload`.
- **Live Reload (`SIGHUP`):** `serve` traps `SIGHUP` to reload mutable policy (`execution_mode`, `allow_git`, `allow_network`, `allow_gpu`, `cdp_url`) live via `compute.Engine.SetPolicy` without restarting the daemon.

| Catalog mode | Advertised tools |
| :--- | :--- |
| `compact` (default) | `describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run` |
| `legacy` | Direct operation names |
| `antigravity` | Compact catalog plus `read_file` |

### MCP Resources

| Resource URI | Content |
| :--- | :--- |
| `harness://workspace/agents` | `AGENTS.md` |
| `harness://workflow/v2` | Embedded Quintet Workflow v2 adaptive contract (`internal/workflow`) |
| `harness://tasks` | Bounded JSON snapshot of projects, tasks, and jobs |

## Package boundaries and DDD layering

The repository follows inward-pointing Domain-Driven Design boundaries with a separate black-box test tree and digit-free filenames:

- **Composition Root & Application Layer (`cmd/`, `internal/{cli,harness,dispatch,config,routing,hooks,audit,dashboard}`):**
  - `cmd/gemini-harness/`: thin `main()` entrypoint delegating to `internal/cli`.
  - `internal/cli`: CLI argument/flag parsing, build info injection, and subcommand execution.
  - `internal/harness`: application lifecycle, runtime assembly, doctor checks, and subsystem orchestration.
  - `internal/dispatch`: MCP tool catalog, schema binding, and request dispatch.
  - `internal/config`: TOML + environment configuration loading and strict undecoded-key validation.
  - `internal/routing`: multi-project `project_id` path routing and compact tool receipts.
  - `internal/hooks` & `internal/audit`: `.harness/hooks.toml` edit/commit middleware (backup, rollback, LSP diagnostics) and `0600` JSONL audit logging.
  - `internal/dashboard`: loopback Control Center HTTP/SSE UI (`127.0.0.1:8766`).
- **Core Domain Contexts:** `internal/workflow` (projects, worktrees, tasks/streams, verification verdicts, recovery ledgers), `internal/jobs` (scheduling, admission control, job lifecycle, telemetry), `internal/checkpoint` (file rollback snapshots), `internal/idempotency` (bounded WAL/LRU deduplication), `internal/locks` (advisory leases), and `internal/codemode` (loopback JS/Python runner).
- **Infrastructure ACLs & Shared Leaf Primitives:**
  - External-system ACLs: `internal/compute` (Bubblewrap/seccomp & host CLI), `internal/desktop` & `internal/cua` (Xvfb/WM/AT-SPI2 & CUA schema/step validation), `internal/cdp` (loopback Chrome CDP + WebSocket), `internal/gateway` / `internal/hub` / `internal/oauth` (Streamable HTTP MCP, OAuth 2.1 + PKCE, multi-user admin router), `internal/gitops` (Git), `internal/devtools`, `internal/hostpath`, `internal/lsp`, `internal/pty`, `internal/piext`, `internal/search`, `internal/ops`, `internal/release`, and `internal/bench`.
  - Shared leaf primitives: `internal/argutil` (typed argument decoding including `json.Number`), `internal/safefs` (confined path checks, atomic writes, UTF-8/bounded output helpers), and `internal/netguard` (loopback and SSRF validation).
- **Test Layout (`test/`):** All Go tests live under top-level `test/<package>/` as black-box `package <pkg>_test` suites exercising exported contracts, sharing fixtures and polling helpers via `test/testutil/` (no colocated `*_test.go` files in `cmd/` or `internal/`).

## Execution boundaries

### Compute (`sandbox` vs `host`)

- **`sandbox` mode (default):** runs commands inside Bubblewrap (`--unshare-all`, `--unshare-user`, `--disable-userns`, `--cap-drop ALL`, `--new-session`, `--clearenv`, `--seccomp`). `/tmp` uses a configurable tmpfs (`tmp_size`, default `1G`) or an operator-validated host bind (`tmp_host_path` via `--bind-fd` with `O_NOFOLLOW|O_DIRECTORY`). `.harness` is always masked; `.git` is masked by default and opt-in via `allow_git = true`. Networking is opt-in via `allow_network = true`.
- **`host` mode:** executes `shell_exec`, `code_run`, `test_run`, `job_start`, and declarative hooks directly on the host, and allows host paths outside the workspace (while still blocking `.harness`, system safety guards, and preserving process-group cancellation `Setpgid: true`, timeouts, emergency stop, and audit logging).
- **Scoped V2 checks (`compute.NewScoped`):** always hard-locked to `sandbox` mode with `allow_gpu = false` and `allow_git = false`, regardless of workspace `execution_mode`.

### Files, Patching, PTY, LSP, CDP, & Codemode

- **File tools, `apply_patch`, `git_ops` & `symbol_search`:** in `sandbox` mode, strictly confined to workspace root via `internal/hostpath` (rejecting `.harness` and symlink escapes); in `host` mode, `hostpath.Resolve` permits host paths outside the workspace while still rejecting `.harness`, force-pushes, and amending published commits.
- **`internal/piext`:** isolated Node/Bun sidecar host for Pi packages and TypeScript/JS extensions (loopback RPC in `host` mode, private Unix socket + Bubblewrap with `.harness`/`.git` masked in `sandbox` mode), authenticated by per-extension server-mapped bearer tokens with allowlisted environment variables and `O_NOFOLLOW` file confinement.
- **`internal/devtools`:** `repo_map` (Go AST + multi-language/custom regex, per-file symlink checks in `sandbox` mode), `multi_edit` (unpredictable temp files + rollback error reporting), sandboxed `test_run` (auto-detect or custom `command`), read-only `monitor` (`http`/`tcp`/`file`/`log`/`pid`), and SSRF-hardened `web_fetch`.
- **`internal/hub`:** single-port multi-user admin router with OAuth 2.1 + PKCE, CSRF/rate limiting, `SIGHUP` live reload, idle worker reaping, `hub` CLI (`add-user`/`rotate-token`/`revoke-user`), and loopback Admin Dashboard.
- **`internal/hooks`:** declarative `.harness/hooks.toml` (`[[on_edit]]` and `[[on_commit]]`) executed through `compute.Engine` with shared pre-edit backup, rollback on blocking `on_edit` failures, and LSP diagnostics middleware.
- **`internal/pty`:** pure-Linux `/dev/ptmx` sessions confined to workspace `cwd` in `sandbox` mode (excluding `.harness`), bounded 256 KiB output ring buffer, terminated on emergency stop.
- **`internal/lsp`:** JSON-RPC 2.0 stdio clients (auto-detecting `gopls`, `ruff server`, `rust-analyzer`, `typescript-language-server`, `clangd`, or arbitrary `server_cmd`), confined `rename`/`format` edits.
- **`internal/cdp`:** loopback-only (`127.0.0.1` / `localhost`) HTTP + RFC 6455 WebSocket client with persistent per-target console/network capture and auto-launching headless Chromium on mutating actions.
- **`internal/codemode`:** ephemeral loopback HTTP RPC server (`127.0.0.1:0`) with a per-call 256-bit bearer token, routing every `tools.*` call through the main dispatcher with `max_tool_calls` and timeout caps.
- **`internal/idempotency`:** bounded TTL+LRU cache with in-flight request coalescing for mutating `act` retries (`idempotency_key`).

### Optional Isolated Desktop

When `disable_desktop = false` (and `--no-desktop` is omitted), a separate Bubblewrap session runs Xvfb, a Go window manager, private D-Bus/AT-SPI2, Cua Driver, and Chromium with no external network access. Set `disable_desktop = true` in `config.toml` when using host Chrome CDP (`browser_cdp`) exclusively.

## Persistent state

All paths are relative to the workspace root:

| State | Location |
| :--- | :--- |
| Operator configuration | `.harness/config.toml` |
| OAuth credentials and grants | `.harness/private/go-oauth/` |
| Job records, exit receipts, and logs | `.harness/private/jobs-go/` |
| File rollback checkpoints | `.harness/private/checkpoints/` |
| Workflow, tasks, V2 evidence, and recovery ledger | `.harness/state/workflow-go-v1/state.json` |
| Tool audit log | `.harness/go-app/tool-audit.jsonl` |
| Desktop evidence & screenshots | `.harness/private/desktop-evidence/`, `.harness/evidence/screenshots/` |

> [!WARNING]
> Stopping the foreground server closes the gateway and tunnel, while detached jobs may continue running. Use **Emergency stop** on the dashboard to cancel active compute, PTYs, jobs, and desktop actions, and confirm terminal status for detached jobs by ID.
