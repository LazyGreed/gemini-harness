# Gemini Harness Architecture

A request from an MCP client travels through an optional HTTPS tunnel (or directly over loopback HTTP / `stdio`) to the Go MCP gateway on your Linux machine. As of **v0.5.0**, Gemini Harness enforces `RFC-0001` through `RFC-0010`: default **`execution_mode = "sandbox"`** via Bubblewrap (`bwrap`) + seccomp BPF (`RFC-0008`), multi-client OAuth 2.1 + PKCE `S256` and `stdio`/Streamable HTTP parity (`RFC-0009`), SHA-256 extension/skill contract quarantine (`RFC-0010`), deterministic output masking with temporal `context_mode` recall/compaction, and preemptive per-lane epochs. The operator Control Center listens separately on loopback `127.0.0.1:8766`. [Setup guide](gemini-setup.md) · [Feature guide](features.md)

[Gateway & Dispatch](#gateway-and-tool-dispatch) · [Deterministic Output Invariant](#deterministic-actionable-output-invariant) · [Package Boundaries](#package-boundaries-and-ddd-layering) · [Execution Boundaries](#execution-boundaries) · [Persistent State](#persistent-state)

```mermaid
flowchart TD
    A[Local MCP Client] --> G[Go MCP Gateway :8765]
    B[Gemini Web] --> T[Cloudflare Tunnel / Tailscale] --> G
    G --> OUT["Deterministic Output Pipeline<br/>masking · contextmode · artifacts · receipts"]
    G --> C["Compute & Files (RFC-0008)<br/>Default Sandbox (bwrap + seccomp) · Opt-In Host · safefs/hostpath"]
    G --> CM["Adaptive & Advanced Codemode<br/>Planner · Plans/Vars/Parallel · JS/Python (Host-Only)"]
    G --> SEM["Semantic Nav & Dev Tools<br/>semantic · PTY · LSP · browser_cdp · monitor · Jobs"]
    G --> RT["Multi-Machine & Collaboration<br/>local/SSH routing (opt-in) · team_board"]
    G --> PI["Pi Sidecar & Optional Host Desktop<br/>piext (unsandboxed sidecar) · Host-Only Xvfb/CUA"]
    UI["Control Center :8766 (SSE, 6 Core + Team Board)"] -.-> G
```

## Gateway and tool dispatch

- **`cmd/gemini-harness`** is a thin CLI composition root (`main.go` -> `internal/cli`), wired to `internal/harness` and `internal/dispatch` to serve stateless Streamable HTTP (`GET`/`POST`/`DELETE /mcp`, default `127.0.0.1:8765`) and native `stdio` (`RFC-0009`). It negotiates MCP `2025-11-25`, dynamically prunes disabled subsystems (`cua_*`/`desktop_manage`, `pi_extensions`) from `describe`, enforces `idempotency_key` deduplication, explicit `project_id` / `machine_id` routing (`internal/routing`), and `describe(compact=true) <= 16384` byte catalog budget gating (`test/dispatch/catalog_budget_test.go`). It tracks per-lane monotonic preemption epochs (`LaneRegistry` in `internal/dispatch/lane.go`, returning `interrupted_at`/`lane_epoch` on partial `batch` commits isolated from global `ErrEmergencyStop`), propagates MCP `notifications/cancelled` and HTTP disconnects into active process groups, and exposes `/healthz` (reporting `desktop_enabled`, `pi_extensions_enabled`, active PTYs, running LSPs, and uptime).
- **`internal/gateway`** (backed by shared OAuth and loopback/SSRF primitives in `internal/oauth` and `internal/netguard`) handles MCP initialization, discovery, resources, and OAuth 2.1 authorization-code grants with PKCE S256 across allowlisted clients (Google, ChatGPT, Claude, and RFC 8252 loopback DCR). Access tokens expire after 1 hour; refresh tokens rotate access tokens automatically.
- **Control Center (`internal/dashboard`)** binds strictly to `127.0.0.1:8766` (loopback-only, rejecting forwarding headers and non-same-origin requests) and serves 6 core pages (`Overview`, `Projects`, `Jobs`, `Extensions`, `Connections`, `Settings`) plus an optional 7th `Team Board` tab when `enable_team_board = true`. It exposes:
  - `GET /`, `GET /app.js` (under `script-src 'self'`), `GET /api/events` (SSE `state` stream), `GET /api/job/log?id=<job_id>`, and `GET /api/teamboard`.
  - CSRF-protected (`token` + same-origin + `application/x-www-form-urlencoded` or JSON API) `POST` endpoints: `/emergency-stop`, `/action/policy` (live `allow_network`, `allow_gpu`, `allow_git`, `cdp_url`, optional `persist`), `/action/reload` (`config.toml`), `/action/job/control`, `/action/project/refresh`, `/action/piext/reload`, `/api/settings/*`, `/api/teamboard/post`, `/api/teamboard/revoke-claim`, and `/api/teamboard/revoke-member`.
- **Live Reload (`SIGHUP`):** `serve` traps `SIGHUP` to reload live-reloadable policy (`allow_git`, `allow_network`, `allow_gpu`, `cdp_url`, `enable_secret_masking`, `allow_machine_route`, `allow_browser_cdp`) without restarting the daemon. `execution_mode` is strictly restart-required and is never hot-swapped (`RFC-0008`).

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

## Deterministic actionable-output invariant

Gemini Harness enforces a strict context-discipline contract across all tool responses:

1. **Actionable excerpts only:** Responses are post-processed deterministically via `internal/masking` (stripping ANSI escapes, resolving `\r` progress overwrites, collapsing consecutive duplicate lines, and dropping configured boilerplate) before reaching Gemini.
2. **Full output stays locally retrievable:** When tool outputs exceed configured byte thresholds (including `batch_read` items >= `MinBatchSpillBytes` = 1024 bytes when an envelope exceeds budget), `internal/contextmode` indexes the full raw payload locally into line-and-byte bounded chunks (`EntryID`) so Gemini can retrieve exact slices via `query` (with inclusive RFC3339 `since`/`until` filters), `recall` (evenly-spaced temporal sampling via `SampleEvenly`), or `read_range` on demand, and build deterministic rolling digests via `compact` (`CompactSequence`, keeping raw `.raw`/`.idx.json` immutable). Transient `monitor` probes can pass `ephemeral=true` to bypass `context_mode` indexing while retaining secret masking. Generated reports, screenshots, diffs, binaries, and logs are persisted atomically in `internal/artifacts` (`ArtifactID`). `workspace_bootstrap` omits empty `ContextDocument.Content` fields via `omitempty`.
3. **Zero extra inference:** There is **never** any model-based summarization, conversation compaction, or secondary LLM call in the harness.
4. **Verifiable receipts:** `internal/receipts` produces compact typed `ExecutionReceipt` records (`edit`, `test`, `command`, `batch`) with SHA-256 digests and references to ground-truth logs stored in `LogStore`.

## Package boundaries and DDD layering

The repository follows inward-pointing Domain-Driven Design boundaries with a separate black-box test tree and digit-free filenames:

- **Composition Root & Application Layer (`cmd/`, `internal/{cli,harness,dispatch,config,routing,hooks,audit,dashboard}`):**
  - `cmd/gemini-harness/`: thin `main()` entrypoint delegating to `internal/cli`.
  - `internal/cli`: CLI argument/flag parsing, build info injection, and subcommand execution.
  - `internal/harness`: application lifecycle, runtime assembly, output post-processing middleware, doctor checks, and subsystem orchestration.
  - `internal/dispatch`: MCP tool catalog (6 tools / 35 core ops), `config.LiveReloadableSummary()` SSOT descriptions, schema binding, preemptive `LaneRegistry` epochs (`lane.go`), and request dispatch.
  - `internal/config`: 40-key canonical TOML + environment configuration schema (34 active keys; legacy desktop keys hidden when desktop is disabled or in sandbox mode) and strict undecoded-key validation (`RFC-0003`, `RFC-0007`, `RFC-0008`).
  - `internal/routing`: multi-project `project_id` path routing, compact tool receipts, and typed multi-machine execution routing (`MachineRegistry`, `MachineExecutor` over `local` and non-interactive `ssh`).
  - `internal/hooks` & `internal/audit`: `.harness/hooks.toml` edit/commit middleware (backup, CAS-guarded rollback, LSP diagnostics) and `0600` JSONL audit logging with `resp_bytes` telemetry, length+CRC32C framing, commit-gated `WriteDurable` fsyncs, and idempotent startup torn-tail `Recover()`.
  - `internal/dashboard`: loopback Control Center HTTP/SSE UI (`127.0.0.1:8766`).
- **Core Domain Contexts:**
  - `internal/contextmode`: deterministic local output indexer, chunking, BM25/term-frequency `query` with temporal `since`/`until` bounds, evenly-spaced temporal `recall`, zero-LLM rolling digest `compact`, and bounded line-range retrieval (`EntryID`).
  - `internal/masking`: composable rule-based output filter (`strip_ansi`, `collapse_cr`, `collapse_duplicates`, `drop_line_regex`, `drop_line_prefix`, `replace_regex`).
  - `internal/artifacts`: typed artifact store (`report`, `screenshot`, `binary`, `log`, `diff`, `other`) with atomic `safefs` persistence and SHA-256 integrity (`ArtifactID`).
  - `internal/receipts`: verifiable execution receipts (`Outcome`, `ReceiptKind`, `ExecutionReceipt`, `Builder`, `LogStore`).
  - `internal/adaptive`: deterministic execution strategy planner (`Sync`, `Background`, `Batched`) driven by typed `Policy`, `Hint`, and `RequestProfile`.
  - `internal/codemode`: loopback JS/Python runner plus structured `Plan`/`RunPlan` execution with `$var`/`${var.path}` variable store, `When` conditions, bounded `ParallelReads`, and deterministic `SelectFields`.
  - `internal/semantic`: incremental repository symbol index (`Go` AST + TS/JS/Python extractors), reference tracking, forward/reverse dependency graphs, and affected-file analysis.
  - `internal/workflow`, `internal/jobs`, `internal/checkpoint`, `internal/idempotency`, `internal/locks`, `internal/quarantine`, `internal/teamboard`: projects, worktrees, tasks/streams, verification verdicts, recovery ledgers, job scheduling/telemetry with durable monotonic epoch fencing (`admission.epoch`, `birth_epoch`), SHA-256 file rollback checkpoints, bounded WAL/LRU deduplication, advisory leases, stdlib SHA-256 extension/skill contract pinning and rug-pull quarantine (`RFC-0010`), and persistent peer-to-peer Team Board collaboration.
- **Infrastructure ACLs & Shared Leaf Primitives:**
  - External-system ACLs: `internal/compute` (Bubblewrap+seccomp sandbox & native Linux process-group execution, confined file/patch ops), `internal/desktop` & `internal/cua` (host-only Xvfb/WM/AT-SPI2 & CUA schema/step validation), `internal/cdp` (loopback Chrome CDP, Firefox/LibreWolf BiDi, WebExtension Bridge & browser intelligence), `internal/gateway` / `internal/hub` / `internal/oauth` / `internal/clientcfg` (Streamable HTTP MCP, OAuth 2.1 + PKCE, multi-user admin router, client config generators), `internal/piext` (unsandboxed native Node/Bun Pi sidecar & universal compatibility verifier), `internal/gitops` (Git), `internal/devtools` (incl. `repo_map`, `monitor` with `ephemeral`, `web_fetch`, read-only telemetry), `internal/lsp`, `internal/pty`, `internal/search`, `internal/ops`, `internal/release`, and `internal/bench`.
  - Shared leaf primitives: `internal/argutil` (typed argument decoding including `json.Number`), `internal/safefs` (confined path checks, inode+SHA-256 CAS atomic writes with `SyncDir`, UTF-8/bounded output helpers), `internal/hostpath` (path resolution and `.harness` confinement), and `internal/netguard` (loopback and SSRF validation).
- **Test Layout (`test/`):** All Go tests live under top-level `test/<package>/` as black-box `package <pkg>_test` suites exercising exported contracts, sharing fixtures and polling helpers via `test/testutil/` (no colocated `*_test.go` files in `cmd/` or `internal/`).

## Execution boundaries

### Sandbox Mode (Default) vs. Host Mode (`RFC-0008`)

`gemini-harness` defaults to `execution_mode = "sandbox"` and supports explicit opt-in `execution_mode = "host"` (restart-required):

- **Sandbox mode (`execution_mode = "sandbox"`, default):**
  - **Bubblewrap + seccomp BPF:** `internal/compute` runs commands and background jobs inside Linux Bubblewrap (`bwrap`) with unshared namespaces (`--unshare-all --unshare-user --disable-userns --cap-drop ALL --new-session --clearenv`), a seccomp BPF filter blocking `AF_UNIX` and `io_uring`, workspace-only mounts (masking `.harness`/`.wt`, plus `.git` when `allow_git = false`), and `systemd-run --user --scope` / `prlimit` resource limits. Detached jobs (`internal/jobs`) track startup, child PID namespace, and exit codes via `bwrap --json-status-fd`.
  - **Workspace-root path confinement:** File, patch, search, semantic, job `cwd`, and `browser_cdp` screenshot operations resolve paths through `hostpath.Resolve(..., allowHost=false)`, rejecting `..` escapes and external paths.
  - **Desktop/CUA hard-disabled:** `desktop_manage` / `cua_*` and Xvfb/CUA startup are disabled even if `disable_desktop = false`. `browser_cdp` (`RFC-0005`) is the sole browser automation path in sandbox mode.
- **Host mode (`execution_mode = "host"`, opt-in):**
  - **Unconfined process groups:** Commands (`shell_exec`, `code_run`, `test_run`, `job_start`, declarative hooks) run directly on the Linux host in isolated process groups (`Setpgid: true`) with `Kill(-pgid)` teardown on timeout, cancellation, HTTP disconnect, or **Emergency Stop**, and host `GEMINI_JOB_EXIT_FD` job exit receipts.
  - **Unconfined host paths:** `hostpath.Resolve(..., allowHost=true)` allows operations outside `workspace_root` while still protecting `.harness/private/` (`0600`/`0700`), rejecting symlink escapes on confined operations, and performing atomic temp-file writes with pre-edit backups (`safefs.BackupSet`).
- **Multi-machine execution (`internal/routing`):** Fail-closed (`allow_machine_route = false` by default). Enabling `allow_machine_route = true` is an explicit host-trust opt-in that dispatches commands locally (`TransportLocal`) or to registered remote Linux hosts over non-interactive SSH (`TransportSSH` with `BatchMode=yes` and bounded `ConnectTimeout`) outside the Bubblewrap sandbox.

### Subsystems & ACLs

- **File tools, `apply_patch`, `git_ops` & `symbol_search`:** Use `internal/hostpath` and `internal/safefs` to confine paths to `workspace_root` in sandbox mode (unconfined in host mode), protect `.harness`, block force-pushes and amending published commits, and support `project_id` routing.
- **`internal/semantic`:** Incrementally indexes Go (`go/parser` + `go/ast`), TypeScript/JavaScript, and Python files using `ModTime` + `Size` + SHA-256 skip checks and atomic persistence, serving `symbols`, `references`, `dependencies`, and `affected_files` (confined to `workspace_root` in sandbox mode).
- **`internal/piext`:** Runs Pi packages and TypeScript/JS extensions in native Node/Bun sidecars communicating over authenticated loopback JSON-RPC (per-extension bearer tokens, allowlisted environment variables, `O_NOFOLLOW` file confinement). Allowed in sandbox mode as an unsandboxed host sidecar that explicitly reports `sandboxed: false` telemetry. Includes `VerifyPackageCompat` (`CompatReport`) to audit extension manifests and runtime APIs against supported Tier 1/2/3 surfaces and report unsupported capabilities explicitly.
- **`internal/devtools`:** `repo_map` (Go AST + multi-language/custom regex with 3-tier source priority and dynamic per-file signature caps), `multi_edit` (unpredictable temp files + rollback error reporting), `test_run` (auto-detect or custom `command`), read-only `monitor` (`http`/`tcp`/`file`/`log`/`pid`), and SSRF-hardened `web_fetch`.
- **`internal/teamboard`:** Persistent peer-to-peer boards, principal-bound `participant_id`, atomic scope leases with implicit renewal, bounded `wait_sec <= 15s` cursor polling isolated from `Dispatcher.reads`, `.harness/private/teamboard-profiles.json` (`0600`) credential profiles, and standalone HTTP server (`/healthz`, `/v1/teamboard/call`) with constant-time SHA-256 bearer auth.
- **`internal/hub`:** Single-port multi-user admin router isolating each Linux user via OS UID (`User=%i`, `ProtectHome=tmpfs`, `0660` Unix sockets) with OAuth 2.1 + PKCE, CSRF/rate limiting, `SIGHUP` live reload, idle worker reaping, `hub` CLI, and loopback Admin Dashboard.
- **`internal/hooks`:** Declarative `.harness/hooks.toml` (`[[on_edit]]` and `[[on_commit]]`) executed through `compute.Engine` with shared pre-edit backup, rollback on blocking `on_edit` failures, and LSP diagnostics middleware.
- **`internal/pty`:** Pure-Linux `/dev/ptmx` sessions with bounded 256 KiB output ring buffer, terminated on emergency stop.
- **`internal/lsp`:** JSON-RPC 2.0 stdio clients (auto-detecting `gopls`, `ruff server`, `rust-analyzer`, `typescript-language-server`, `clangd`, or arbitrary `server_cmd`), confined `rename`/`format` edits.
- **`internal/cdp`:** Sole browser automation path in sandbox mode (`RFC-0005`, `RFC-0008`, gated by `allow_browser_cdp`). Loopback-only (`127.0.0.1` / `localhost`) HTTP + RFC 6455 WebSocket client with per-project `BrowserContext` isolation, auto-launching headless Chromium, workspace-confined screenshot paths in sandbox mode, pruned accessibility snapshots (`accessibility_snapshot`), deterministic DOM diffs (`capture_dom_snapshot` / `dom_diff`), bounded 200-entry console/exception capture (`console_errors`), and multi-viewport checks (`responsive_verify`).
- **`internal/codemode`:** Host-only (`requires execution_mode = "host"`). Ephemeral loopback HTTP RPC server (`127.0.0.1:0`) with a per-call 256-bit bearer token, supporting both JS/Python scripts and declarative `Plan` graphs (`vars`, `when`, `parallel_read`, `select_fields`) with `max_tool_calls` and timeout caps.
- **`internal/idempotency`:** Bounded TTL+LRU cache with in-flight request coalescing for mutating `act` retries (`idempotency_key`).

### Optional Native Desktop (Host Mode Only)

Desktop/CUA is **hard-disabled in `sandbox` mode** even if `disable_desktop = false`. When `execution_mode = "host"` and `disable_desktop = false` (and `--no-desktop` is omitted), `internal/desktop` launches Xvfb, a Go EWMH window manager, private D-Bus/AT-SPI2, Cua Driver, and Chromium directly as native Linux processes with `0700` private state directories and process-group lifecycle cleanup. Use `browser_cdp` (`RFC-0005`) for browser automation in sandbox mode or when desktop is disabled.

## Persistent state

All paths are relative to the workspace root:

| State | Location |
| :--- | :--- |
| Operator configuration | `.harness/config.toml` |
| OAuth credentials and grants | `.harness/private/go-oauth/` |
| Job records, epoch fence (`admission.epoch`), exit receipts, and logs | `.harness/private/jobs-go/` |
| Context-mode local output index | `.harness/private/contextmode/` |
| Typed artifact store | `.harness/private/artifacts/` |
| Execution receipt log store | `.harness/private/receipts/` |
| Registered multi-machine specs | `.harness/private/routing/` |
| Incremental semantic index | `.harness/private/semantic/` |
| File rollback checkpoints | `.harness/private/checkpoints/` |
| Extension/skill contract pin store (`0600`, `RFC-0010`) | `.harness/private/contract-pins.json` |
| Team Board state & remote credential profiles (`0600`) | `.harness/private/teamboard/`, `.harness/private/teamboard-profiles.json` |
| Workflow, tasks, V2 evidence, and recovery ledger | `.harness/state/workflow-go-v1/state.json` |
| Tool audit log (`0600` CRC32C-framed JSONL with `resp_bytes` and torn-tail recovery) | `.harness/go-app/tool-audit.jsonl` |
| Desktop evidence & screenshots | `.harness/private/desktop-evidence/`, `.harness/evidence/screenshots/` |

> [!WARNING]
> Stopping the foreground server closes the gateway and tunnel, while detached jobs may continue running. Use **Emergency stop** on the dashboard to cancel active compute, PTYs, jobs, and desktop actions, and confirm terminal status for detached jobs by ID.
