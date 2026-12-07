<div align="center">

# Gemini Harness

**Turn any Linux machine into a full local AI coding environment for Gemini Web — with Bubblewrap/Host execution, first-class Git, Go AST + ripgrep symbol search, isolated Pi extensions, Codemode, LSP, PTY, Chrome CDP, priority GPU/CPU jobs, and a live Control Center.**

<a href="https://github.com/LazyGreed/gemini-harness/releases/latest"><img alt="Latest Release" src="https://img.shields.io/github/v/release/LazyGreed/gemini-harness?style=flat-square&color=1d5c42"></a>
<a href="go.mod"><img alt="Go 1.25+" src="https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&logo=go&logoColor=white"></a>
<a href="docs/architecture.md"><img alt="MCP 2025-11-25" src="https://img.shields.io/badge/MCP-2025--11--25-blueviolet?style=flat-square"></a>
<a href="docs/gemini-setup.md"><img alt="Linux amd64 | arm64" src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-333?style=flat-square&logo=linux"></a>
<a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/LazyGreed/gemini-harness?style=flat-square"></a>

[Quick Start](#quick-start) · [Host vs Sandbox](#host-mode-vs-sandbox-mode) · [Features](#features) · [Control Center](#control-center-dashboard) · [Docs](#documentation)

</div>

---

Gemini Harness is a single-binary, zero-bloat Go MCP server (`POST /mcp` with OAuth 2.1 + PKCE) that bridges **Gemini Web** (via Cloudflare Tunnel or Tailscale Funnel) or any **local MCP client** directly to your Linux workstation — single-user or multi-user on one port.

Out of the box, it exposes **6 compact MCP entrypoints** (`describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run`) to keep prompt token overhead minimal while unlocking a complete local engineering toolkit:

```mermaid
flowchart LR
  Client["Gemini Web / Local MCP Client"] -->|HTTPS Tunnel or Loopback| GW["Go MCP Gateway<br/>OAuth 2.1 · PKCE · Audit"]
  GW --> Exec["Compute & Files<br/>host CLI or Bubblewrap<br/>apply_patch · checkpoints"]
  GW --> CM["Codemode<br/>JS / Python RPC Orchestrator<br/>agent() · parallel() · pipeline()"]
  GW --> SW["/swarm & Subagents<br/>Pi · Claude · Codex<br/>Quintet Roles · Mailbox"]
  GW --> Dev["Dev Surface<br/>PTY · LSP (ruff/gopls/...)<br/>Chrome CDP · Jobs · GPU"]
  GW --> V2["Quintet Workflow v2<br/>Worktrees · Adaptive Gates<br/>Lazy Recovery Ledger"]
  UI["Loopback Control Center<br/>http://127.0.0.1:8766 (SSE)"] -.-> GW
```

---

## Quick Start

Supported on **Linux `amd64` and `arm64`**. Prerequisites: `git`, `curl`, and `bubblewrap` (`bwrap` is optional if running in `host` mode).

### 1. Install the binary

```sh
curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
```

### 2. Initialize a workspace & start the server

```sh
mkdir -p -m 700 "$HOME/gemini-workspace" && cd "$HOME/gemini-workspace"
GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 gemini-harness --workspace-root "$PWD" init
gemini-harness serve --no-desktop
```

### 3. Open the Control Center & verify health

- Open **[http://127.0.0.1:8766/](http://127.0.0.1:8766/)** in your browser for the live Control Center dashboard.
- Verify from a second terminal (expects `"ok": true`):

```sh
cd "$HOME/gemini-workspace" && gemini-harness doctor --no-desktop
```

> **Connecting Gemini Web?** Expose `127.0.0.1:8765` over HTTPS via a Cloudflare Tunnel while keeping the dashboard strictly on loopback `127.0.0.1:8766`. See the [Setup & Tunnel Guide](docs/gemini-setup.md#connect-gemini).

---

## Host Mode vs Sandbox Mode

Switch between strict isolation and full local CLI ergonomics at any time in `.harness/config.toml`, via `SIGHUP`, or live in the Control Center dashboard (no restart required):

| Capability | `execution_mode = "sandbox"` (default) | `execution_mode = "host"` (Antigravity CLI style) |
| :--- | :--- | :--- |
| **Isolation** | Bubblewrap (`--unshare-all`, `--seccomp`, `--clearenv`) | Direct host execution (workspace `cwd` confined) |
| **`$HOME`, `git`, `gh`, SSH, caches** | Isolated (`/tmp/compute-home`); `.git` opt-in via `allow_git` | Inherited natively from your Linux user |
| **Network & GPU** | Opt-in (`allow_network`, `allow_gpu`) | Full host network & GPU access |
| **Unix sockets & `/tmp`** | Configurable `tmp_size` / `tmp_host_path` | Native host `/tmp` & Unix sockets |
| **Audit log, Jobs, Emergency Stop** | Enforced | Enforced |
| **Scoped V2 workflow checks** | Bubblewrap (always) | Bubblewrap (always) |

**Recommended local developer `.harness/config.toml` snippet:**

```toml
execution_mode = "host"
allow_git = true
allow_network = true
allow_gpu = true
disable_desktop = true          # Skip Xvfb and prune ~35 cua_* ops from describe
enable_pi_extensions = true     # Enable isolated Pi extensions (~/.pi/agent/extensions, .pi/extensions)
enable_swarm = false            # Opt-in external agent CLI orchestration (swarm_manage)
cdp_url = "http://127.0.0.1:9222"
```

---

## Features

| Feature | Tool / Endpoint | What it gives you |
| :--- | :--- | :--- |
| **Dynamic Catalog Pruning & Cancellation** | `describe`, `POST /mcp` | Automatically hides disabled subsystems (`cua_*`/`desktop_manage`, `swarm_manage`, `pi_extensions`) from `describe` (>40% payload reduction) and propagates MCP `notifications/cancelled` + HTTP disconnects directly into active process groups. |
| **First-Class Git & Symbol Search** | `git_ops`, `symbol_search` | Workspace-confined `status`, `diff`, `log`, `branch`, `commit`, `fetch`, `pull`, `push` (no force-push), `tag`, and `stash` with nested `repo_path` support, plus Go AST + ripgrep symbol/code search. |
| **Isolated Pi Extensions** | `pi_extensions` | Load Pi packages & TypeScript/JS extensions (`~/.pi/agent/extensions/`, `.pi/extensions/`, `package.json` manifests) in an isolated Node/Bun sidecar with live Tier 2 `tool_call`/`tool_result` hooks, auto-surfacing in `describe` & `workspace_bootstrap`, and hot `reload` — zero Pi CLI or inference required. See [Pi Compatibility Matrix](docs/pi-compatibility-matrix.md). |
| **Fresh-Chat Continuity & Inline LSP** | `session_handoff`, `file_edit`, `apply_patch` | One-shot `session_handoff` snapshot (projects, tasks, git status/diff/log, jobs, PTYs, checkpoints, Pi extensions, LSP, CDP) plus optional `diagnostics: true` inline LSP checks after edits. |
| **Multi-User Hub & Tailscale** | `hub`, `install-system`, `start --tailscale-funnel` | Single-port admin hub routing per-user bearer tokens over `0660` Unix sockets to isolated `gemini-harness@%i` systemd workers (`ProtectHome=tmpfs`, `BindPaths=/home/%i`), plus built-in Tailscale Serve/Funnel support. See [Multi-User Hub & Tailscale Guide](docs/multi-user-hub.md). |
| **Pi-Style Codemode** | `codemode` | Run top-level `await` JavaScript (`node`) or Python scripts that compose multiple harness tools (`tools.<name>(args)`, `searchTools()`, `describeTool()`, `agent()`, `parallel()`, `pipeline()`) over an ephemeral authenticated loopback RPC bridge. |
| **Optional `/swarm` & Subagents** | `swarm_manage` | Opt-in (`enable_swarm = true`) multi-agent coordinator backed by local `pi`/`claude`/`codex` CLIs with Quintet roles, worktree isolation, and peer mailbox. |
| **Interactive PTY Terminals** | `pty_session` | Pure-Linux `/dev/ptmx` persistent shells, REPLs, and dev servers with idempotent reattach, `expect_regex`/`settle_ms`, resize, and signals. |
| **Headless Semantic LSP** | `lsp_query` | Lazy JSON-RPC stdio bridge over installed `gopls`, `ruff server`, `rust-analyzer`, `typescript-language-server`, and `clangd` — `definition`, `references`, `hover`, `symbols`, `diagnostics`, `rename`, and `format`. |
| **Persistent Chrome CDP** | `browser_cdp` | Connect directly to local Chrome (`--remote-debugging-port=9222`) without Xvfb, with idempotent target reattach and persistent console/network capture. |
| **Fuzzy Patching & Checkpoints** | `apply_patch`, `checkpoint_manage` | Atomic multi-file/multi-hunk unified-diff patching with bounded fuzzy context matching and `dry_run`, plus SHA-256 workspace rollback checkpoints. |
| **Priority Jobs & GPU Telemetry** | `job_start`, `job_inspect`, `gpu_status` | Detached `Setsid` jobs with GPU vs CPU priority queues (`priority`), `project_id` filtering, durable artifact/checkpoint/metric indexing, and `nvidia-smi` + host telemetry. |
| **Quintet Workflow v2** | `v2_stream_plan`, `v2_verify_stream`, `recovery_ledger` | Adaptive low-ceremony V2 workflow (`single_stream_fast`, `independent_parallel`, `promoted_dag`), lazy recovery ledger, and embedded contract at `harness://workflow/v2`. |

See **[docs/features.md](docs/features.md)** for full usage examples and parameters.

---

## Control Center Dashboard

Listening strictly on loopback **`http://127.0.0.1:8766/`** (protected by Host/Origin checks, proxy-header rejection, constant-time CSRF tokens, and `script-src 'self'` CSP):

- **Live SSE Telemetry (`/api/events`):** real-time status pills for active subagents, jobs, PTYs, Chrome CDP tabs, mode, and uptime.
- **Live Execution Policy Bar:** hot-swap `host` ↔ `sandbox`, `allow_git`, `allow_network`, `allow_gpu`, and `cdp_url` with an optional **Save to `config.toml`** checkbox and one-click **Reload `config.toml`** (`SIGHUP`).
- **Interactive PTY Console:** open shells, stream live output, send commands, and fire `Ctrl-C` / `Ctrl-D` right from the browser.
- **Subagent FleetView & Peer Mailbox:** spawn Quintet workers, inspect output drawers, stop runaway agents, and watch `Felix ↔ Vera` handoffs.
- **LSP, Chrome CDP, Pi Extensions, Projects, Jobs & Checkpoints:** view installed/running language servers, inspect and hot-reload Pi extensions, navigate open Chrome tabs, one-click `Refresh` GitHub projects, stream background job logs, restore/delete checkpoints, inspect GPU meters, and live-filter the Tool Audit log.
- **Emergency Stop:** immediately cancels active compute, PTY terminals, subagents, jobs, and desktop actions while latching mutations off until restart.

<details>
<summary>Screenshot (legacy overview)</summary>

![Local Gemini Harness dashboard](docs/assets/dashboard.png)

</details>

---

## Updating & Building from Source

```sh
# Self-update from the latest GitHub Release (verifies SHA256SUMS)
gemini-harness update

# Or build directly from source (requires Go 1.25+, zero CGO)
git clone https://github.com/LazyGreed/gemini-harness.git
cd gemini-harness
go build -o "$HOME/.local/bin/gemini-harness" ./cmd/gemini-harness
```

---

## Documentation

| Guide | What's inside |
| :--- | :--- |
| **[Feature & Tool Guide](docs/features.md)** | Copy-paste examples for `git_ops`, `symbol_search`, `pi_extensions`, Codemode, `/swarm`, PTY, LSP, Chrome CDP, `apply_patch`, priority jobs, & live reload. |
| **[Pi Compatibility Matrix](docs/pi-compatibility-matrix.md)** | Tier 1–3 compatibility matrix for Pi packages, `ExtensionAPI` tools, commands, and hooks without Pi inference. |
| **[v0.2.0 Roadmap](docs/roadmap-v0.2.0.md)** | Milestone architecture and exit criteria from `v0.1.9` to `v0.2.0`. |
| **[Multi-User Hub & Tailscale Guide](docs/multi-user-hub.md)** | Single-port admin hub (`install-system`, `hub.toml`, `gemini-harness@%i`), Tailscale Serve/Funnel, and clean uninstall steps. |
| **[Setup & Tunnel Guide](docs/gemini-setup.md)** | First-time setup checklist, Cloudflare Tunnel + OAuth linking with Gemini Web, local MCP clients, and update checklist. |
| **[Architecture](docs/architecture.md)** | Request flow, execution boundaries, catalog modes, persistent state paths, and Quintet v2 integration. |
| **[Security Policy](SECURITY.md)** | Host vs Sandbox trust model, OAuth 2.1/PKCE, CSRF/CSP dashboard hardening, and emergency stop recovery. |
| **[Configuration Reference](config.example.toml)** | Every `config.toml` setting and `GEMINI_HARNESS_*` environment override. |
| **[Quintet Workflow v2](internal/workflow/quintet_v2.md)** | Adaptive verification paths, role contracts, and lazy recovery ledger rules. |
| **[Client Limitations & Benchmarks](docs/gemini-limitations.md)** | Known Gemini Web / MCP constraints and [benchmark driver](docs/bench.md). |

[License](LICENSE)
