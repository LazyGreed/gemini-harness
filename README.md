<div align="center">

# Gemini Harness

**Single-binary Go MCP server that turns any Linux machine into a local coding workspace for Gemini Web.**

<p>
  <a href="https://github.com/LazyGreed/gemini-harness/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/LazyGreed/gemini-harness?style=flat-square&color=1d5c42"></a>
  <a href="go.mod"><img alt="Go 1.25+" src="https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&logo=go&logoColor=white"></a>
  <a href="docs/architecture.md"><img alt="MCP 2025-11-25" src="https://img.shields.io/badge/MCP-2025--11--25-5b46e5?style=flat-square"></a>
  <a href="docs/gemini-setup.md"><img alt="Linux amd64 | arm64" src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-333?style=flat-square&logo=linux"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/LazyGreed/gemini-harness?style=flat-square"></a>
</p>

[Quick Start](#quick-start) · [Capabilities](#capabilities) · [Host vs Sandbox](#host-vs-sandbox) · [Multi-User Hub](#multi-user-hub--tailscale) · [Docs](#documentation)

</div>

---

Gemini Harness exposes **6 compact MCP entrypoints** (`describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run`) over Streamable HTTP (`POST /mcp`, OAuth 2.1 + PKCE). Gemini Web provides the model; the Go binary handles execution, sandboxing, and local state.

```mermaid
flowchart LR
  G["Gemini Web / MCP Client"] -->|"Cloudflare Tunnel or Tailscale"| GW["Go MCP Gateway (:8765)<br/>OAuth 2.1 · PKCE · Audit"]
  GW --> FS["Code & Tests<br/>repo_map · multi_edit · apply_patch · test_run"]
  GW --> GIT["Git & Search<br/>git_ops · symbol_search (Go AST / rg)"]
  GW --> DEV["Dev Runtime<br/>PTY · LSP · Chrome CDP · monitor · Jobs · GPU"]
  GW --> PI["Pi Extensions (.pi)<br/>Node/Bun Sidecar · Tier 1 & 2 Hooks"]
  GW --> WF["Workflow v2 & Hooks<br/>Worktrees · Checkpoints · hooks.toml"]
  UI["Control Center (:8766)<br/>Loopback SSE Dashboard"] -.-> GW
```

## Quick Start

Requires **Linux (`amd64` or `arm64`)**, `git`, `curl`, and optionally `bubblewrap` (only needed for `sandbox` mode).

```sh
# 1. Install
curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"

# 2. Initialize a workspace and start
mkdir -p -m 700 "$HOME/gemini-workspace" && cd "$HOME/gemini-workspace"
GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 gemini-harness --workspace-root "$PWD" init
gemini-harness serve --no-desktop

# 3. Verify health in a second terminal
gemini-harness doctor --no-desktop
```

Open **`http://127.0.0.1:8766/`** for the local Control Center. To connect Gemini Web over HTTPS, run `gemini-harness start --tunnel` (Cloudflare) or `gemini-harness start --tailscale-funnel` (Tailscale).

## Capabilities

| Area | Operations | What it does |
| :--- | :--- | :--- |
| **Lean Discovery** | `describe`, `workspace_bootstrap`, `session_handoff` | Prunes disabled subsystems, supports `query` and `compact=true` filtering, defaults `workspace_bootstrap` to minimal summary (`full=true` opt-in), surfaces `.pi` skills/tools as `{name, description}`, and compacts execution receipts. |
| **Multi-Project** | `project_id` on file, Git, search, test, PTY, LSP, CDP, & job ops | Explicit per-call `project_id` routing across concurrent independent projects with no global active project and optional `.wt/` worktrees. |
| **Execution Reliability** | `idempotency_key` (`act`), `dedupe_key` (`job_start`) | TTL+LRU idempotency cache with in-flight coalescing prevents duplicate mutations on retry; active job deduplication prevents duplicate background runs. |
| **Code & Editing** | `repo_map`, `multi_edit`, `file_edit`, `apply_patch`, `test_run` | Multi-language codebase map (with custom `pattern`), multi-file edits with unpredictable temp files and rollback error reporting, inline LSP `diagnostics: true`, and sandboxed test execution (auto-detect or custom `command`). |
| **Git & Search** | `git_ops`, `symbol_search` | Structured `status`, `diff`, `log`, `branch`, `commit`, `fetch`, `pull`, `push` (blocks force-push), `tag`, and `stash` with nested `repo_path`; Go AST + ripgrep symbol search. |
| **Pi Extensions (`.pi`)** | `pi_extensions`, `pi:<tool>` | Installs, updates, lists, and removes npm, Git, and local packages in `.pi/packages/` with no Pi CLI required; runs isolated Node/Bun sidecars with live Tier 2 hooks, direct `pi:<tool>` dispatch, and hot `reload`. |
| **Declarative Hooks** | `.harness/hooks.toml` | Runs sandboxed `[[on_edit]]` (glob-filtered, automatic file rollback on `block_on_fail`) and `[[on_commit]]` shell gates without writing JS extensions. |
| **Dev Runtime** | `pty_session`, `lsp_query`, `browser_cdp`, `monitor`, `web_fetch`, `job_start` | Persistent `/dev/ptmx` terminals, stdio LSP for any installed server (`server_cmd` or defaults), per-project auto-launching headless Chrome CDP (`resize`, `close_project`, idle reaper), bounded condition waiter (`http`/`tcp`/`file`/`log`/`pid`), loopback-safe HTTP fetch, and priority GPU/CPU job queues. |
| **Live Policy** | `config_reload`, `checkpoint_manage`, Control Center | Hot-reload `.harness/config.toml` from chat or via `SIGHUP`, SHA-256 file rollback checkpoints, lean loopback Control Center, and instant Emergency Stop. |

## Host vs Sandbox

Switch modes in `.harness/config.toml`, via `config_reload`, `SIGHUP`, or the Control Center dashboard.

| Setting | `sandbox` (default) | `host` |
| :--- | :--- | :--- |
| **Process isolation** | Bubblewrap (`--unshare-all`, `--seccomp`, `--clearenv`) for shell, `test_run`, and hooks | Direct Linux user execution |
| **Path confinement** | Workspace root only (per-file symlink checks, `.harness` blocked) | Host paths allowed outside workspace (`.harness` still blocked) |
| **`$HOME`, SSH, `git`/`gh`** | Isolated temp home (`.git` opt-in via `allow_git`) | Inherited from your Linux user |
| **Network & GPU** | Opt-in (`allow_network`, `allow_gpu`) | Full host network and GPU |
| **Audit log & Emergency Stop** | Enforced | Enforced |
| **V2 scoped verification** | Always Bubblewrap | Always Bubblewrap |

```toml
# Recommended single-user developer config (.harness/config.toml)
execution_mode = "host"
allow_git = true
allow_network = true
allow_gpu = true
disable_desktop = true
enable_pi_extensions = true
```

## Multi-User Hub & Tailscale

Host **one port** (`127.0.0.1:8765`) for multiple Linux users with kernel-enforced isolation (`User=%i`, `ProtectHome=tmpfs`, `BindPaths=/home/%i`, `/home/%i/gemini-workspace`, `0660` Unix sockets, OAuth 2.1 + PKCE, idle worker reaping, and a loopback Admin Dashboard):

```sh
sudo groupadd --system gemini-harness-hub
sudo gemini-harness install-system --public-url https://mcp.example.com --allow-users alice,bob
sudo gemini-harness hub add-user alice
sudo systemctl daemon-reload && sudo systemctl enable --now gemini-harness-hub.service
sudo tailscale funnel --bg http://127.0.0.1:8765
```

Full setup, `hub` CLI commands (`add-user`, `rotate-token`, `revoke-user`), and clean removal steps: **[docs/multi-user-hub.md](docs/multi-user-hub.md)**.

## Updating & Building from Source

```sh
# Self-update from GitHub Releases (verifies SHA256SUMS)
gemini-harness update

# Or build locally (Go 1.25+, zero CGO)
git clone https://github.com/LazyGreed/gemini-harness.git && cd gemini-harness
go build -o "$HOME/.local/bin/gemini-harness" ./cmd/gemini-harness
```

## Documentation

| Guide | Covers |
| :--- | :--- |
| **[Features Guide](docs/features.md)** | Usage reference for `repo_map`, `multi_edit`, `test_run`, `monitor`, `web_fetch`, `git_ops`, `hooks.toml`, `pi_extensions`, PTY, LSP, CDP, and jobs. |
| **[Multi-User Hub & Tailscale](docs/multi-user-hub.md)** | Single-port admin hub, systemd isolation, `hub` CLI, Tailscale Serve/Funnel, and uninstall steps. |
| **[Setup & Tunnel Guide](docs/gemini-setup.md)** | Prerequisites, workspace init, Cloudflare Tunnel, and linking Gemini Web. |
| **[Architecture](docs/architecture.md)** | Request flow, execution boundaries, catalog modes, and persistent state paths. |
| **[Pi Compatibility Matrix](docs/pi-compatibility-matrix.md)** | Tier 1 to Tier 3 support contract for `.pi` packages, extensions, and hooks. |
| **[Security Policy](SECURITY.md)** | Trust model, OAuth 2.1/PKCE, CSRF/rate limiting, and Emergency Stop. |
| **[Configuration Reference](config.example.toml)** | All `.harness/config.toml` keys and `GEMINI_HARNESS_*` environment overrides. |
| **[Client Limitations & Benchmarks](docs/gemini-limitations.md)** | Gemini Web constraints and the [local benchmark driver](docs/bench.md). |

[License](LICENSE)
