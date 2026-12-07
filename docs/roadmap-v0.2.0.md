# Gemini Harness v0.2.0 Roadmap

**Baseline:** `v0.1.9` (`LazyGreed/gemini-harness`, Go 1.25 single binary)  
**Target:** `v0.2.0` (single release built sequentially across gated milestones `M0`–`M5`)

## 1. Objective & Division of Labor

Replace terminal-based coding agents (Claude Code, Pi, OMP, Codex, agy) with **Gemini Web + MCP**, leveraging existing Gemini Web usage without separate LLM APIs or inference subscriptions.

| Layer | Responsibility |
| :--- | :--- |
| **Gemini Web** | Reasoning, memory, conversation, context, model selection |
| **MCP** | Communication, compact tool discovery, cancellation |
| **Go runtime** | Execution, isolation, security, scheduling, operational state |
| **Pi compatibility layer** | Isolated TypeScript host for Pi packages, extensions, skills, and tool hooks |
| **Control Center** | Live monitoring, permissions, policy configuration, and management |

**Core principle:** Gemini supplies intelligence. Gemini Harness supplies execution. Pi supplies extensibility.

## 2. Architectural Constraints

- Keep Go as the primary single-binary runtime (`go.mod` minimal dependencies); keep the TypeScript extension host strictly optional and isolated.
- No separate LLM inference, provider routing, or API key management.
- Remove conversational memory, persona files, and context compaction from the harness; preserve repo instructions (`AGENTS.md`, `GEMINI.md`) and machine operational state (`.harness/state/`, tasks, checkpoints, jobs, worktrees).
- No independent extension marketplace; consume Pi manifests, packages, and extensions directly without requiring Pi CLI or Pi inference.
- Make external agent CLIs (`swarm_manage`) opt-in/optional.
- Every milestone must clear its exit gate before advancing.

## 3. Milestones (v0.1.9 -> v0.2.0)

### M0 — v0.1.9 Cleanup & Surface Pruning

- **Strip conversational memory & persona bloat:** Remove `memory_manage`, `MEMORY.md`, `IDENTITY.md`, `PERSONALITY.md`, and `harness://workspace/{identity,personality,memory}` resources. Retain `AGENTS.md`/`GEMINI.md` and operational state in `workspace_bootstrap`.
- **Dynamic catalog pruning:** Filter disabled subsystems (`cua_*` when `disable_desktop = true`, `swarm_manage` when disabled, Pi extension ops when disabled) out of `describe` so default token overhead drops sharply.
- **Demote external agent CLIs:** Gate `swarm_manage` behind `enable_swarm = false` by default while preserving optional compatibility.
- **Exit gate:** `describe` payload shrinks >40% in default host/no-desktop mode; all Go unit and `-race` tests pass.

### M1 — P0: Reliability & Real Gemini Web Hardening

- **Cancellation propagation:** Wire MCP `notifications/cancelled` and HTTP disconnect context teardown into `shell_exec`, `codemode`, `pty_session`, and `job_start` process groups so cancelled turns leave zero orphan processes.
- **Reconnect & session recovery:** Support idempotent reattach for background jobs, PTYs, and Chrome CDP targets across Cloudflare Tunnel drops; harden OAuth 2.1 refresh rotation.
- **Schema & round-trip efficiency:** Tighten MCP schemas, trim redundant response payloads, and enforce bounded output defaults with cursor pagination.
- **Live Gemini Web validation:** Execute and pass every **NOT RUN** item in `docs/gemini-limitations.md` (native Gemini Web linking, OAuth refresh, confirmation behavior, multimodal images, Mobile reuse, and tool-call/quota ceiling measurements).
- **Exit gate:** Zero **NOT RUN** entries remain in `docs/gemini-limitations.md`; cancel/disconnect integration tests verify clean process-group teardown.

### M2 — P1 & P3: Execution Parity & Developer Experience

- **First-class Git operations:** Add structured read/write Git operations (`status`, `diff`, `log`, `branch`, `commit` guardrails) replacing ad-hoc shell strings.
- **Repo navigation & semantic search:** Add workspace symbol/semantic search and fast ripgrep/AST-aware navigation paired with `lsp_query`.
- **Dev surface hardening:** Improve `apply_patch` context resilience, post-edit `lsp_query` auto-diagnostics, `pty_session` scrollback/stability, and `browser_cdp` target/auth ergonomics.
- **Exit gate:** Full everyday coding loop (navigate -> edit -> diagnostics -> test -> git diff -> browser verify) runs end-to-end without raw shell workarounds or external agent CLIs.

### M3 — P2: Pi Packages & Extensions Compatibility Layer

- **Step 1 — Compatibility matrix (before implementation):** Audit real Pi packages and standalone extensions (referencing [Pi Extensions API](https://docs.pi.dev/latest/extensions) and [Pi extension patterns](https://github.com/badlogic/pi-mono/blob/main/packages/coding-agent/examples/extensions/README.md)) across three tiers:
  - **Tier 1 (Full support):** `pi.registerTool()` custom tools (TypeBox -> JSON Schema 2020-12), `pi.registerCommand()` exposed as callable harness ops, skills (`~/.pi/agent/skills/`, `.pi/skills/`), and CLI/MCP-backed extensions.
  - **Tier 2 (Shimmed hooks & helpers):** Tool-pipeline hooks (`tool_execution_start`, `tool_call` block/mutate input, `tool_execution_update`, `tool_result` modify/redact, `tool_execution_end`), `session_start`/`session_shutdown`, `pi.exec()`, `pi.events`, and `AbortSignal` wired to M1 cancellation.
  - **Tier 3 (Explicitly unsupported / gated):** Agent-loop and inference hooks (`context`, `context_with_system`, `before_provider_headers`, `model_select`, compaction), custom TUI components/entry renderers, and interactive `ctx.ui` dialogs (fail cleanly or bridge `confirm`/`notify` to Control Center policy).
- **Step 2 — Isolated TypeScript extension host:** Run a Bubblewrap-confined Node/Bun sidecar (`jiti` loader supporting extension-local `package.json` dependencies) reusing/unifying `internal/codemode`'s authenticated loopback RPC bridge so there is no duplicate RPC stack. Provide an `@earendil-works/pi-coding-agent` `ExtensionAPI` shim (with optional legacy `@mariozechner/pi-coding-agent` alias for older [Pi packages](https://pi.dev/packages/agent-comms?name=Skill&type=extension)) without requiring Pi CLI or Pi inference.
- **Step 3 — Discovery, hot-reload & permissions:** Auto-discover extensions from `~/.pi/agent/extensions/` (global), `.pi/extensions/` (project-local), `config.toml` paths, and Pi package manifests (`"extensions": [...]`). Expose `extension_reload` (Pi `/reload` equivalent) and extension API docs so Gemini Web can author and hot-reload `.pi/extensions/*.ts` live. Enforce per-extension filesystem/network/exec/tool-override permissions.
- **Exit gate:** Published Pi compatibility matrix + integration tests proving Tier 1 tools/commands, Tier 2 `tool_call`/`tool_result` interceptors, hot-reload, and Tier 3 graceful rejection all pass without Pi CLI or inference installed.

### M4 — P4: Research Workflows & Control Center

- **Job & GPU scheduling:** Add priority queues for GPU (`MaxGPU`) vs CPU (`MaxRunning`) lanes, structured metric parsing, artifact/checkpoint indexing, and crash-safe resume hooks.
- **Multi-project execution:** Support per-project env/credential profiles, isolated worktree/cwd routing, and clean cross-project job filtering.
- **Control Center (`:8766`):** Add live panels for Pi extension status and permissions, active cancellations, job metrics/artifacts, and pruned subsystem toggles.
- **Exit gate:** Multi-hour GPU + CPU jobs survive gateway restart/reconnect with intact logs, metrics, and artifacts visible in Control Center.

### M5 — P5: Benchmarking, Security Audit & v0.2.0 Release Gate

- **Dual benchmark suite:** Keep `internal/bench` for local MCP transport/latency/token-byte regressions; add a separate **E2E Agent Eval Suite** comparing Gemini Web + Harness v0.2.0 against Claude Code, Pi, OMP, Codex, and agy on real coding, debugging, browser, and research tasks (pass rate, turns, tool calls, wall time, resource use, and Gemini Web usage consumption).
- **Security boundary audit:** Verify host vs sandbox boundaries, TS extension sidecar containment, symlink/path escape protection, OAuth/CSRF/CSP, and emergency-stop latching across all new surfaces.
- **Release cut:** Tag `v0.2.0`, publish `amd64`/`arm64` binaries + `install.sh` + `SHA256SUMS`, and update `README.md`, `docs/architecture.md`, and the Pi compatibility matrix.
- **Exit gate:** Security audit clean, E2E benchmark report published, and CI + Release workflows green.

## 4. Success Criteria

Users can migrate everyday coding, debugging, research, browser automation, and system administration workflows entirely to Gemini Web + Gemini Harness v0.2.0 with zero duplicated inference infrastructure and verified Pi package/extension extensibility.
