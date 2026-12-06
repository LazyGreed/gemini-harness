<div align="center">

# Gemini Harness

**Turn any Linux machine into a full local AI coding environment for Gemini — with Antigravity-style host CLI execution, Bubblewrap sandboxing, Pi-style Codemode, `/swarm` subagents, LSP, PTY, Chrome CDP, and a live Control Center.**

<a href="https://github.com/LazyGreed/gemini-harness/releases/latest"><img alt="Latest Release" src="https://img.shields.io/github/v/release/LazyGreed/gemini-harness?style=flat-square&color=1d5c42"></a>
<a href="go.mod"><img alt="Go 1.25+" src="https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&logo=go&logoColor=white"></a>
<a href="docs/architecture.md"><img alt="MCP 2025-11-25" src="https://img.shields.io/badge/MCP-2025--11--25-blueviolet?style=flat-square"></a>
<a href="docs/gemini-setup.md"><img alt="Linux amd64 | arm64" src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-333?style=flat-square&logo=linux"></a>
<a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/LazyGreed/gemini-harness?style=flat-square"></a>

[Quick Start](#quick-start) · [Host vs Sandbox](#host-mode-vs-sandbox-mode) · [Features](#features) · [Control Center](#control-center-dashboard) · [Docs](#documentation)

</div>

---

Gemini Harness is a single-binary, zero-bloat Go MCP server (`POST /mcp` with OAuth 2.1 + PKCE) that bridges **Gemini Web** (via Cloudflare Tunnel) or any **local MCP client** directly to your Linux workstation.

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
disable_desktop = true          # Skip Xvfb when using host Chrome CDP
cdp_url = "http://127.0.0.1:9222"
```

---

## Features

| Feature | Tool / Endpoint | What it gives you |
| :--- | :--- | :--- |
| **Pi-Style Codemode** | `codemode` | Run top-level `await` JavaScript (`node`) or Python scripts that compose multiple harness tools (`tools.<name>(args)`, `searchTools()`, `describeTool()`, `agent()`, `parallel()`, `pipeline()`) over an ephemeral authenticated loopback RPC bridge — filtering 80 KB of raw output down to a compact answer in one turn. |
| **`/swarm` & Subagents** | `swarm_manage` | Spawn, steer (`pi -p -c`), wait on, or stop parallel subagents using your local `pi` (or `claude`/`codex`) CLI. Auto-discovers Quintet roles from `~/.pi/agent/agents/*.md`, enforces read-only presets on `vera`/`nora`/`iris`, supports `isolate_worktree` (delegating to V2 `worktree_manage` when `task_id` is set), and provides a peer mailbox for `Felix ↔ Vera` handoffs. |
| **Interactive PTY Terminals** | `pty_session` | Pure-Linux `/dev/ptmx` persistent shells, REPLs, and dev servers (`open`, `write`, `read` with `expect_regex`/`settle_ms`, `resize`, `SIGINT`/`EOF`, `close`). |
| **Headless Semantic LSP** | `lsp_query` | Lazy JSON-RPC stdio bridge over installed `gopls`, `ruff server` (Python), `rust-analyzer`, `typescript-language-server`, and `clangd` — `definition`, `references`, `hover`, `symbols`, `diagnostics`, `rename`, and `format`. |
| **Persistent Chrome CDP** | `browser_cdp` | Connect directly to local Chrome (`--remote-debugging-port=9222`) without Xvfb. Persistent per-target WebSocket sessions capture `console` logs/exceptions and `network` responses alongside `dom_snapshot`, `navigate`, `eval`, `click`, `type`, and `screenshot`. |
| **Multi-File Patching & Checkpoints** | `apply_patch`, `checkpoint_manage` | Atomic multi-file/multi-hunk unified-diff patching with `dry_run`, plus lightweight workspace file snapshots under `.harness/private/checkpoints/` for one-click rollback. |
| **Quintet Workflow v2** | `v2_stream_plan`, `v2_verify_stream`, `recovery_ledger` | Adaptive low-ceremony V2 workflow (`single_stream_fast` with `landing: true`, `independent_parallel`, `promoted_dag`), lazy recovery ledger, and embedded contract at `harness://workflow/v2`. |
| **Background Jobs & GPU Telemetry** | `job_start`, `job_inspect`, `gpu_status` | Detached `Setsid` jobs with `pidfd` process-group signaling, log tailing, and coalesced singleflight `nvidia-smi` + host CPU/RAM/disk telemetry. |

See **[docs/features.md](docs/features.md)** for full usage examples and parameters.

---

## Control Center Dashboard

Listening strictly on loopback **`http://127.0.0.1:8766/`** (protected by Host/Origin checks, proxy-header rejection, constant-time CSRF tokens, and `script-src 'self'` CSP):

- **Live SSE Telemetry (`/api/events`):** real-time status pills for active subagents, jobs, PTYs, Chrome CDP tabs, mode, and uptime.
- **Live Execution Policy Bar:** hot-swap `host` ↔ `sandbox`, `allow_git`, `allow_network`, `allow_gpu`, and `cdp_url` with an optional **Save to `config.toml`** checkbox and one-click **Reload `config.toml`** (`SIGHUP`).
- **Interactive PTY Console:** open shells, stream live output, send commands, and fire `Ctrl-C` / `Ctrl-D` right from the browser.
- **Subagent FleetView & Peer Mailbox:** spawn Quintet workers, inspect output drawers, stop runaway agents, and watch `Felix ↔ Vera` handoffs.
- **LSP, Chrome CDP, Projects, Jobs & Checkpoints:** view installed/running language servers, navigate open Chrome tabs, one-click `Refresh` GitHub projects, stream background job logs, restore/delete checkpoints, inspect GPU meters, and live-filter the Tool Audit log.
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
| **[Feature & Tool Guide](docs/features.md)** | Copy-paste examples for Codemode, `/swarm`, PTY, Ruff/Go/Rust/TS LSP, Chrome CDP, `apply_patch`, checkpoints, & live reload. |
| **[Setup & Tunnel Guide](docs/gemini-setup.md)** | First-time setup checklist, Cloudflare Tunnel + OAuth linking with Gemini Web, local MCP clients, and update checklist. |
| **[Architecture](docs/architecture.md)** | Request flow, execution boundaries, catalog modes, persistent state paths, and Quintet v2 integration. |
| **[Security Policy](SECURITY.md)** | Host vs Sandbox trust model, OAuth 2.1/PKCE, CSRF/CSP dashboard hardening, and emergency stop recovery. |
| **[Configuration Reference](config.example.toml)** | Every `config.toml` setting and `GEMINI_HARNESS_*` environment override. |
| **[Quintet Workflow v2](internal/workflow/quintet_v2.md)** | Adaptive verification paths, role contracts, and lazy recovery ledger rules. |
| **[Client Limitations & Benchmarks](docs/gemini-limitations.md)** | Known Gemini Web / MCP constraints and [benchmark driver](docs/bench.md). |

[License](LICENSE)
