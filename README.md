<div align="center">

# Gemini Harness

**Single-binary Linux agent execution runtime — Bubblewrap + seccomp sandboxing by default, `codemode`, multi-backend `browser_cdp`/CUA, and SHA-256 extension/skill contract quarantine, exposed over 6 compact MCP tools.**

<p>
  <a href="https://github.com/LazyGreed/gemini-harness/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/LazyGreed/gemini-harness?style=flat-square&color=1d5c42"></a>
  <a href="go.mod"><img alt="Go 1.26+" src="https://img.shields.io/badge/Go-1.26%2B-00ADD8?style=flat-square&logo=go&logoColor=white"></a>
  <a href="docs/architecture.md"><img alt="MCP 2025-11-25" src="https://img.shields.io/badge/MCP-2025--11--25-5b46e5?style=flat-square"></a>
  <a href="docs/gemini-setup.md"><img alt="Linux amd64 | arm64" src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-333?style=flat-square&logo=linux"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/LazyGreed/gemini-harness?style=flat-square"></a>
  <a href="https://m8ven.ai/mcp/lazygreed-gemini-harness-c9pwt8?s=readme"><img alt="M8ven Score" src="https://m8ven.ai/badge/mcp/lazygreed-gemini-harness-c9pwt8?v=ade3aada9d39d67bdae379414d035b26"></a>
</p>

[Quick Start](#quick-start) · [How It Works](#how-it-works) · [Multi-Client Support](#multi-client-support) · [Which Mode Do I Need?](#which-mode-do-i-need) · [Team Board](#team-board-collaboration) · [Documentation](#documentation)

</div>

---

Gemini Harness is a local Linux execution runtime built for coding agents: commands and jobs run inside a Bubblewrap (`bwrap`) + seccomp sandbox by default (`RFC-0008`), opt-in host mode unlocks `codemode` and desktop/CUA, `browser_cdp` automates Chromium/Firefox/WebExtension browsers (`RFC-0005`), and SHA-256 contract quarantine blocks silently mutated Pi extensions and skills (`RFC-0010`). It connects to Gemini Web, Claude, ChatGPT, Codex, and local CLI/IDE clients over OAuth 2.1 + PKCE or `stdio` (`RFC-0009`) without containers, VMs, or cloud middleboxes—exposing **6 compact MCP entrypoints** (`describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run`) backed by **35 core operations** and a deterministic output pipeline that masks noise, indexes oversized logs on disk, and returns bounded, verifiable excerpts.

## How It Works

Every request follows a single, auditable path on the host:

```mermaid
flowchart LR
  G["Gemini Web / MCP Client"] -->|"HTTPS (Cloudflare Tunnel / Tailscale)"| GW["MCP Gateway (:8765)\nOAuth 2.1 · PKCE · Audit"]
  GW --> DISP["6 Compact Tools -> 35 Core Ops\ndescribe · inspect · act · batch_read · batch · code_run"]
  DISP --> RT["Linux Runtime (RFC-0008)\nDefault Sandbox (bwrap+seccomp) · Opt-In Host · PTY · LSP · Jobs · Git"]
  DISP --> OUT["Deterministic Output Pipeline\nmasking · context_mode · artifacts · receipts"]
  DISP --> WEB["Browser & Extensions\nCDP / BiDi / Bridge · pi_extensions"]
  DISP -.->|"Optional Remote/Standalone"| TB["Team Board Server (:8767)\n/v1/teamboard/call"]
  UI["Control Center (:8766)\nLoopback SSE UI"] -.-> GW
  TBUI["Team Board UI (:8768)\nLoopback Dashboard"] -.-> TB
```

Three architectural invariants govern every call:

1. **Deterministic actionable output (zero extra inference):** Raw outputs pass through rule-based masking (`internal/masking`: ANSI stripping, carriage-return collapse, duplicate-line folding) and local chunk indexing (`internal/contextmode`). Gemini sees bounded excerpts and SHA-256 verifiable receipts; full ground-truth logs stay on disk and are queried on demand.
2. **Sandbox-by-default & path confinement (`RFC-0008`):** By default (`execution_mode = "sandbox"`), commands and jobs run inside Linux Bubblewrap (`bwrap`) with seccomp BPF blocking `AF_UNIX`/`io_uring`, file/patch/semantic tools are confined to `workspace_root`, and desktop/CUA is hard-disabled (`browser_cdp` is the sole browser automation path). Operators who need unconfined host access, desktop/CUA, or host `codemode` can explicitly opt into `execution_mode = "host"` (restart-required), where child processes run in isolated process groups (`Setpgid: true`, `Kill(-pgid)` on cancellation or **Emergency Stop**). In both modes, `internal/safefs` and `internal/hostpath` protect `.harness/private/` (`0600`/`0700`) and default in-memory secret masking stays active.
3. **Explicit read/write separation:** Read-only operations route through `inspect` or parallel `batch_read` (no confirmation prompts in Gemini Web). State-changing operations route through `act` (with optional `idempotency_key`), `batch`, or `code_run`, and are logged to `.harness/go-app/tool-audit.jsonl` (`0600`).

## Multi-Client Support

`gemini-harness` works with both **remote web clients** over Streamable HTTP (`GET`/`POST`/`DELETE /mcp`, OAuth 2.1 + PKCE `S256` + DCR) and **local CLI/desktop/IDE clients** over native `stdio` (`gemini-harness stdio`) or loopback HTTP — exposing the exact same 6 compact tools (`describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run`) everywhere ([RFC-0009](docs/rfcs/RFC-0009-multi-client-mcp-transports-and-oauth.md)):

- **Remote Web:** Gemini Web, Claude Web (`claude.ai` / `claude.com`), ChatGPT Web.
- **Local CLI, Desktop & IDE:** Claude Code, Claude Desktop, Antigravity CLI (`agy`) & Desktop, OpenAI Codex (`codex mcp add` / `codex mcp login`), Pi (`pi-mcp-adapter` with `directTools`), Gemini CLI, Cursor, Windsurf, and VS Code / Copilot.

```sh
# Inspect, preview, configure, or verify any client
gemini-harness client list
gemini-harness client print claude-code --transport stdio
gemini-harness client setup codex --transport stdio --scope user
gemini-harness client check claude-web --url https://mcp.example.com/mcp
```

Copy-paste configs for every client (including Cloudflare Bot Fight Mode notes for Claude Web and `directTools` for Pi): **[Multi-Client Setup Guide](docs/client-setup.md)**.

## Which Mode Do I Need?

Pick the deployment topology that matches how you run Gemini:

| Scenario | Command / Mode | Ports Used | Guide |
| :--- | :--- | :--- | :--- |
| **Local testing or local MCP client** | `gemini-harness serve --no-desktop` | `127.0.0.1:8765` (MCP), `127.0.0.1:8766` (UI) | [CLI Reference](docs/cli-reference.md) |
| **Single user on Gemini Web (Cloudflare)** | `gemini-harness start --tunnel` | `:8765`, `:8766` + Cloudflare Tunnel | [Hosting & Networking](docs/hosting-and-networking.md) |
| **Single user on Gemini Web (Tailscale)** | `gemini-harness start --tailscale-funnel` | `:8765`, `:8766` + Tailscale Funnel | [Hosting & Networking](docs/hosting-and-networking.md) |
| **Multiple Gemini chats on 1 machine** | `enable_team_board = true` in `.harness/config.toml` | Same `:8765` / `:8766` (7th UI tab) | [Team Board Guide](docs/teamboard-guide.md) |
| **Multiple accounts or multiple MCP hosts sharing a board** | `gemini-harness teamboard serve` | `127.0.0.1:8767` (HTTP), `127.0.0.1:8768` (UI) | [Team Board Guide](docs/teamboard-guide.md) |
| **Multiple Linux users on 1 server** | `gemini-harness install-system` + `gemini-harness hub` | Single `127.0.0.1:8765` hub + per-user Unix sockets | [Multi-User Hub](docs/multi-user-hub.md) |

## Quick Start

> **Sandbox default (`RFC-0008`, v0.4.3+):** `execution_mode` defaults to `"sandbox"` (Bubblewrap + seccomp), which requires `bwrap` with unprivileged user namespaces and disables `desktop_manage`, `cua_*`, and `codemode`. Upgrading from v0.4.2 or earlier on hosts without `bwrap` or needing host/desktop/codemode? Set `execution_mode = "host"` and restart — see the **[Sandbox Mode Migration Guide](docs/migration-sandbox-mode.md)**.

Requires **Linux (`amd64` or `arm64`)**, `git`, `curl`, and `bwrap` (Bubblewrap) for the default `execution_mode = "sandbox"` (or set `execution_mode = "host"` for explicit opt-in unconfined host execution). No Docker or container daemon is needed.

```sh
# 1. Install the latest release binary to ~/.local/bin
curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"

# 2. Initialize a workspace (mode 0700)
mkdir -p -m 700 "$HOME/gemini-workspace" && cd "$HOME/gemini-workspace"
GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 gemini-harness --workspace-root "$PWD" init

# 3. Start the gateway and Control Center
gemini-harness serve --no-desktop

# 4. Verify health in a second terminal
gemini-harness doctor --no-desktop
```

Open `http://127.0.0.1:8766/` for the local Control Center (Overview, Projects, Jobs, Extensions, Connections, Settings, plus Team Board when `enable_team_board = true`).

To connect Gemini Web over HTTPS, expose port `8765` with either Cloudflare Tunnel (`gemini-harness start --tunnel`) or Tailscale Funnel (`gemini-harness start --tailscale-funnel`), set `public_url` to the HTTPS origin, and link `<public_url>/mcp` in Gemini Web. Full walkthrough: [Setup & Tunnel Guide](docs/gemini-setup.md) and [Hosting & Networking](docs/hosting-and-networking.md).

## Core Capabilities

| Domain | Operations | Key Mechanisms |
| :--- | :--- | :--- |
| **Workspace & Context** | `workspace_bootstrap`, `session_handoff`, `project_manage`, `skill_manage`, `config_reload` | Multi-project `project_id` isolation, effective `AGENTS.md`/`GEMINI.md`/`CLAUDE.md` loading, `SIGHUP`/chat policy hot-reload. |
| **Code Navigation & Editing** | `file_read`, `file_tree`, `file_search`, `repo_map`, `semantic_nav`, `file_write`, `file_edit`, `apply_patch`, `checkpoint_manage` | Go AST + TS/JS/Python symbol index and impact analysis, atomic multi-file `edits[]` with rollback, SHA-256 optimistic locking, declarative `.harness/hooks.toml` gates. |
| **Execution, Jobs & Dev Runtime** | `shell_exec`, `code_run`, `codemode`, `job_start`, `job_inspect`, `job_control`, `gpu_status`, `test_run`, `pty_session`, `lsp_query`, `monitor`, `adaptive_plan`, `machine_route` | `Setpgid` process groups, priority CPU/GPU background queues with `wait_for_exit`, persistent `/dev/ptmx` PTYs, lazy stdio LSP clients, bounded read-only `monitor`, local/SSH `machine_route`. |
| **Output Discipline & Storage** | `context_mode`, `artifact_manage`, `web_fetch` | Deterministic ANSI/CR/duplicate masking, local line/byte chunk indexing (`query` with `since`/`until`, `recall`, `compact`, `read_range`), SHA-256 artifact store, SSRF-checked HTTP fetch. |
| **Browser & Pi Extensions** | `browser_cdp`, `pi_extensions` | Multi-backend automation (Chromium CDP, LibreWolf/Firefox BiDi, WebExtension Bridge) with `dom_snapshot`, `accessibility_snapshot`, `dom_diff`, `responsive_verify`; native Node/Bun `.pi` sidecar with compatibility auditing and SHA-256 contract quarantine (`RFC-0010`). |
| **Git, Tasks & Collaboration** | `git_ops`, `task_manage`, `team_board`, `resource_lock` | Force-push and published-amend guards, persistent task checkpoints, peer-to-peer Team Board with atomic scope leases, advisory TTL resource locks. |

See [Operations Catalog](docs/operations-catalog.md) for every argument, default, and enum across all 35 core operations and optional Workflow v2 operations.

## Team Board Collaboration

Team Board (`RFC-0007`) lets multiple autonomous Gemini chats coordinate on shared work with persistent message threads, `@handle` mentions, and exclusive file/scope leases (`claim` / `release`).

- **In-process local board (1 host, 1 MCP server):** Set `enable_team_board = true` in `.harness/config.toml` and restart `gemini-harness`. Multiple Gemini chats connected to that MCP server join with distinct `handle` values (`Worker-A`, `Worker-B`) and omit `url`.
- **Standalone server (cross-account or multi-MCP):** Run `gemini-harness teamboard serve --listen 127.0.0.1:8767`, issue per-member tokens (`teamboard member add`), and save credentials locally on each client (`teamboard profile set`). In Gemini Web, reference only the profile name and never paste raw tokens in chat.
- **Process ownership rule:** Never point both `gemini-harness serve` and `gemini-harness teamboard serve` at the same `--data-dir`. Each process must own its own board storage directory.

Full architecture, 1-account vs multi-account caveats, worktree coordination, and merge-conflict protocol: **[Team Board Guide](docs/teamboard-guide.md)**.

## Multi-User Hub and Tailscale

Host one HTTPS port (`127.0.0.1:8765`) for multiple Linux users with kernel-enforced OS-user isolation (`User=%i`, `ProtectHome=tmpfs`, `BindPaths=/home/%i`, `0660` Unix sockets, idle worker reaping, and a loopback Admin Dashboard):

```sh
sudo groupadd --system gemini-harness-hub
sudo gemini-harness install-system --public-url https://mcp.example.com --allow-users alice,bob
sudo gemini-harness hub add-user alice
sudo systemctl daemon-reload && sudo systemctl enable --now gemini-harness-hub.service
sudo tailscale funnel --bg http://127.0.0.1:8765
```

Full setup, `hub` CLI commands (`add-user`, `rotate-token`, `revoke-user`), and clean removal steps: **[Multi-User Hub & Tailscale](docs/multi-user-hub.md)**.

## Updating and Building from Source

```sh
# Self-update from GitHub Releases (checks SHA-256 first, downloads .gz with parallel ranges)
gemini-harness update

# Or build locally (Go 1.26+, zero CGO)
git clone https://github.com/LazyGreed/gemini-harness.git && cd gemini-harness
go build -o "$HOME/.local/bin/gemini-harness" ./cmd/gemini-harness
```

## Documentation

### Core Reference
| Guide | Covers |
| :--- | :--- |
| **[CLI Reference](docs/cli-reference.md)** | Every command, subcommand, flag, default, workspace-root resolution order, and exit code (`serve`, `start`, `stdio`, `client`, `quarantine`, `init`, `doctor`, `update`, `teamboard`, `hub`, `install-system`, `bench`, `ops`). |
| **[Multi-Client Setup Guide](docs/client-setup.md)** | Copy-paste setup for Gemini Web, Claude Web/Code/Desktop, ChatGPT Web, Antigravity CLI/Desktop, OpenAI Codex, Pi (`pi-mcp-adapter`), Gemini CLI, Cursor, Windsurf, and VS Code / Copilot. |
| **[Configuration Reference](docs/configuration.md)** | Precedence rules, all 40 canonical `.harness/config.toml` keys (34 active), `GEMINI_HARNESS_*` env vars, hot-reload vs restart table, `.harness/hooks.toml`, and workspace directory layout. |
| **[Operations Catalog](docs/operations-catalog.md)** | All 6 top-level MCP tools, all 35 core operations with exact read/write actions and arguments, optional Workflow v2 / desktop ops, and deprecated aliases. |
| **[Team Board Guide](docs/teamboard-guide.md)** | In-process local, standalone local (`:8767`/`:8768`), and remote cross-account topologies, `--data-dir` ownership rule, Git worktree coordination, 1-account ping caveat, and reconnect resilience. |
| **[Hosting & Networking](docs/hosting-and-networking.md)** | Port map (`8765`/`8766`/`8767`/`8768`/`9222`), Cloudflare Tunnel + systemd, Tailscale Serve/Funnel, standalone Team Board hosting, OAuth `public_url` rules, and `gemini-harness update` internals. |
| **[FAQ & Troubleshooting](docs/faq.md)** | Direct answers for real failure modes: Team Board port/profile errors, Gemini Web `@<MCP>` drops, `job_inspect` `wait_for_exit`, 60s timeout/`background=true`, Emergency Stop recovery, `chmod go-w`, Cloudflare `530`, and OAuth mismatch. |

### Guides, Architecture, and Policies
| Guide | Covers |
| :--- | :--- |
| **[Features Guide](docs/features.md)** | Narrative tour of all major subsystems (`v0.5.0`). |
| **[Setup & Tunnel Guide](docs/gemini-setup.md)** | Step-by-step first-time setup and Gemini Web linking. |
| **[Multi-User Hub & Tailscale](docs/multi-user-hub.md)** | Single-port multi-user Linux hub, systemd isolation, `hub` CLI, and uninstall steps. |
| **[Architecture](docs/architecture.md)** | Native Linux runtime, output pipeline, DDD package boundaries, Control Center endpoints, and state paths. |
| **[Architecture RFCs](docs/rfcs/README.md)** | Accepted & proposed architectural invariants (`RFC-0001` through `RFC-0011`). |
| **[Pi Compatibility Matrix](docs/pi-compatibility-matrix.md)** | Tier 1 to Tier 3 support contract and compatibility verifier for `.pi` packages. |
| **[Sandbox Mode Migration Guide](docs/migration-sandbox-mode.md)** | Default `execution_mode = "sandbox"` (Bubblewrap + seccomp), disabled host/desktop/codemode ops, and `execution_mode = "host"` opt-in. |
| **[Control Center Migration Guide](docs/migration-control-center.md)** | Historical `v0.3.1` guide: 6-page redesign, schema-driven Settings, and deprecated alias consolidation. |
| **[Local Benchmarks](docs/bench.md)** | Local MCP latency, payload-size, and throughput benchmark driver (`gemini-harness bench`). |
| **[Roadmap](docs/roadmap.md)** | Completed milestones and planned engineering priorities. |
| **[Configuration Template](config.example.toml)** | Starter `.harness/config.toml` template. |
| **[Security Policy](SECURITY.md)** | Trust model, OAuth 2.1/PKCE, CSRF/rate limiting, and Emergency Stop. |

[License](LICENSE)
