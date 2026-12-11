<div align="center">

# Gemini Harness

**Single-binary Go MCP server that turns any Linux machine into a native local coding workspace for Gemini Web.**

<p>
  <a href="https://github.com/LazyGreed/gemini-harness/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/LazyGreed/gemini-harness?style=flat-square&color=1d5c42"></a>
  <a href="go.mod"><img alt="Go 1.25+" src="https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&logo=go&logoColor=white"></a>
  <a href="docs/architecture.md"><img alt="MCP 2025-11-25" src="https://img.shields.io/badge/MCP-2025--11--25-5b46e5?style=flat-square"></a>
  <a href="docs/gemini-setup.md"><img alt="Linux amd64 | arm64" src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-333?style=flat-square&logo=linux"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/LazyGreed/gemini-harness?style=flat-square"></a>
  <a href="https://m8ven.ai/mcp/lazygreed-gemini-harness-c9pwt8?s=readme"><img alt="M8ven Score" src="https://m8ven.ai/badge/mcp/lazygreed-gemini-harness-c9pwt8?v=ade3aada9d39d67bdae379414d035b26"></a>
</p>

[Quick Start](#quick-start) · [Capabilities](#capabilities) · [Native Linux Runtime](#native-linux-runtime--output-discipline) · [Multi-User Hub](#multi-user-hub--tailscale) · [Docs](#documentation)

</div>

---

Gemini Harness exposes 6 compact MCP entrypoints (`describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run`) over Streamable HTTP (`POST /mcp`, OAuth 2.1 + PKCE) backed by 35 core operations and 35 canonical configuration keys (29 active in host mode). It runs a direct `Gemini Web -> MCP -> native Linux runtime` architecture with deterministic, zero-inference context discipline: Gemini receives actionable, masked excerpts and compact receipts while full outputs stay locally retrievable.

```mermaid
flowchart LR
  G["Gemini Web / MCP Client"] -->|"Cloudflare Tunnel or Tailscale"| GW["Go MCP Gateway (:8765)<br/>OAuth 2.1 · PKCE · Audit"]
  GW --> CTX["Context & Output Discipline<br/>context_mode · masking · artifacts · receipts"]
  GW --> CODE["Code & Semantic Nav<br/>semantic_nav · repo_map · multi_edit · apply_patch · test_run"]
  GW --> EXEC["Native Linux Runtime & Routing<br/>adaptive · code_run · PTY · LSP · Jobs · machine_route"]
  GW --> WEB["Browser & Pi Compat<br/>browser_cdp (AX/DOM/Responsive) · pi_extensions"]
  GW --> WF["Workflow, Git & Collaboration<br/>git_ops · Worktrees · Checkpoints · team_board · session_handoff"]
  UI["Control Center (:8766)<br/>Loopback SSE Dashboard (6 Core + Team Board)"] -.-> GW
```

## Quick Start

Requires **Linux (`amd64` or `arm64`)**, `git`, and `curl` (no container runtime required).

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

Open `http://127.0.0.1:8766/` for the local Control Center (6 core pages: Overview, Projects, Jobs, Extensions, Connections, Settings, plus an optional 7th Team Board tab when `enable_team_board = true`). To connect Gemini Web over HTTPS, run `gemini-harness start --tunnel` (Cloudflare) or `gemini-harness start --tailscale-funnel` (Tailscale).

## Capabilities

| Area | Operations / Packages | What it does |
| :--- | :--- | :--- |
| **Native Linux Runtime** | `internal/compute`, `internal/desktop`, `internal/safefs`, `internal/hostpath` | Direct native Linux execution (`Setpgid` process-group cancellation, emergency stop, path confinement protecting `.harness`, atomic writes, and `0600` JSONL audit logging) under a unified native Linux runtime. |
| **Context Mode & Masking** | `context_mode`, `internal/contextmode`, `internal/masking` | Indexes large tool outputs locally into bounded, queryable chunks (`index`, `query`, `read_range`, `list`, `get`, `delete`) and strips ANSI codes, progress-bar noise, duplicates, and boilerplate deterministically with zero LLM inference. |
| **Artifact Store** | `artifact_manage`, `internal/artifacts` | Persists typed artifacts (`report`, `screenshot`, `binary`, `log`, `diff`, `other`) atomically with SHA-256 integrity and retrieves them on demand by `ArtifactID`. |
| **Adaptive Exec & Receipts** | `internal/adaptive`, `internal/receipts` | Deterministically selects `sync`, `background`, or `batched` execution from typed policies, and emits compact, SHA-256 verifiable execution receipts (`edit`, `test`, `command`, `batch`) backed by local ground-truth logs. |
| **Advanced Code Mode** | `code_run`, `internal/codemode` | Runs structured plans or JS/Python scripts with `$var`/`${var.path}` variable stores, `when` conditions, bounded `parallel_read`, and deterministic `select_fields` under strict timeout and `max_tool_calls` budgets. |
| **Semantic Code Nav** | `semantic_nav`, `internal/semantic`, `repo_map` | Incremental symbol index (`Go` AST + TS/JS/Python extractors), reference lookup, forward/reverse dependency graphs, and `affected_files` impact analysis persisted atomically via `safefs`. |
| **Browser Intelligence** | `browser_cdp`, `internal/cdp`, `extensions/browser-bridge` | Multi-backend browser automation (Chromium CDP, LibreWolf/Firefox WebDriver BiDi with `MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=1`, and WebExtension Bridge) with unified `dom_snapshot`, pruned `accessibility_snapshot`, deterministic DOM diffs (`capture_dom_snapshot`, `dom_diff`), `console_errors`, and `responsive_verify`. |
| **Code Editing & Testing** | `file_edit`, `apply_patch`, `test_run`, `git_ops` | Atomic single- and multi-file edits (`edits[]`) with rollback and inline LSP diagnostics, auto-detected or custom `test_run`, and structured Git operations with force-push protection. |
| **Team Board Collaboration** | `team_board`, `internal/teamboard` | Persistent peer-to-peer board (`join`, `leave`, `status`, `read`, `post`, `claim`, `release`) with atomic scope leases, bounded cursor polling (`wait_sec <= 15s`), named `.harness/private/teamboard-profiles.json` credentials, standalone `teamboard` server, and optional Control Center tab. |
| **Universal Pi Compat** | `pi_extensions`, `internal/piext` | Runs Pi packages/extensions in native Node/Bun sidecars with Tier 1 & 2 hooks, package management (`pkg_install`/`pkg_update`/`pkg_remove`), and explicit capability compatibility auditing (`VerifyPackageCompat`). |
| **Multi-Machine Routing** | `machine_route`, `internal/routing` | Explicit typed routing to registered local or remote Linux machines (`local` native or non-interactive `ssh` with `BatchMode=yes` and `ConnectTimeout`), plus per-call `project_id` isolation. |
| **Dev Runtime & Hooks** | `pty_session`, `lsp_query`, `monitor`, `web_fetch`, `job_start`, `hooks.toml` | Persistent `/dev/ptmx` terminals, stdio LSP clients, bounded condition waiter, SSRF-hardened fetch, priority GPU/CPU job queues, declarative edit/commit hooks, checkpoints, and `SIGHUP`/`config_reload` live policy updates. |

## Native Linux Runtime & Output Discipline

### Direct Native Linux Architecture (Neon)

v0.3.1 runs every command, test runner, hook, desktop process, and Pi sidecar directly on the Linux host under a single unified native runtime:

- **Path confinement:** `internal/safefs` and `internal/hostpath` enforce symlink-safe operations, atomic writes, and strict `.harness` protection.
- **Process-group lifecycle:** Child processes run in dedicated process groups (`Setpgid: true`) so timeouts, MCP cancellation (`notifications/cancelled`), HTTP disconnects, and Control Center **Emergency Stop** terminate entire process trees (`Kill(-pgid)`).
- **Audit & reliability:** Every call is logged to `.harness/go-app/tool-audit.jsonl` (`0600`) with `resp_bytes`; mutating calls support `idempotency_key` coalescing and `checkpoint_manage` SHA-256 rollback snapshots.

### Deterministic Actionable-Output Invariant

Gemini receives only actionable information; full output remains locally retrievable; there is **zero** model-based summarization, conversation compaction, or additional inference:

1. **Rule-based masking (`internal/masking`)** strips ANSI sequences, progress-bar `\r` overwrites, consecutive duplicates, and configured boilerplate deterministically.
2. **Local indexing (`internal/contextmode`)** stores oversized outputs locally in line/byte-bounded chunks and returns a compact excerpt plus an `EntryID` handle for on-demand `query` or `read_range` retrieval.
3. **Typed artifacts & receipts (`internal/artifacts`, `internal/receipts`)** keep large blobs and full logs on disk while surfacing compact, SHA-256 verifiable evidence.

```toml
# Recommended single-user developer config (.harness/config.toml)
allow_git = true
allow_network = true
allow_gpu = true
disable_desktop = true
enable_pi_extensions = true
```

## Team Board Collaboration

Enable `enable_team_board = true` in `.harness/config.toml` for local boards, or host a standalone board server for cross-account and multi-MCP collaboration:

```sh
# Start standalone Team Board HTTP server (/healthz and /v1/teamboard/call)
gemini-harness teamboard serve --listen 127.0.0.1:8767 --max-messages 500 --default-lease-sec 900

# Issue or revoke per-member bearer tokens
gemini-harness teamboard member add fintech-ocr alice --label "Alice"
gemini-harness teamboard member revoke fintech-ocr alice

# Save a remote credential profile locally under .harness/private/teamboard-profiles.json (0600)
gemini-harness teamboard profile set research-team --url https://board.example.com --token tb_...
gemini-harness teamboard profile list
gemini-harness teamboard profile delete research-team
```

In Gemini Web, reference only the profile name (never paste raw tokens in chat):

> Join Team Board at `https://board.example.com`, board `fintech-ocr`, credential profile `research-team`. Identify yourself as Denia.

## Multi-User Hub & Tailscale

Host **one port** (`127.0.0.1:8765`) for multiple Linux users with kernel-enforced OS-user isolation (`User=%i`, `ProtectHome=tmpfs`, `BindPaths=/home/%i`, `/home/%i/gemini-workspace`, `0660` Unix sockets, OAuth 2.1 + PKCE, idle worker reaping, and a loopback Admin Dashboard):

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
| **[Features Guide](docs/features.md)** | Usage reference for all 35 core operations: `team_board`, `context_mode`, `artifact_manage`, `semantic_nav`, `file_tree`, `repo_map`, `browser_cdp` (CDP/BiDi/Bridge), `machine_route`, `session_handoff`, `code_run`, `pi_extensions`, PTY, LSP, hooks, and jobs. |
| **[v0.3.1 Migration Guide](docs/migration-v0.3.1.md)** | Control Center 6-page redesign, schema-driven Settings, and deprecated alias consolidation. |
| **[Architecture RFCs](docs/rfcs/README.md)** | Accepted architectural invariants (`RFC-0001` through `RFC-0007`). |
| **[Architecture](docs/architecture.md)** | Direct native Linux runtime, deterministic actionable-output pipeline, DDD package boundaries, catalog modes, Control Center endpoints, and persistent state paths. |
| **[Roadmap](docs/roadmap.md)** | Completed milestones (including Team Board / RFC-0007) and planned engineering priorities. |
| **[Multi-User Hub & Tailscale](docs/multi-user-hub.md)** | Single-port admin hub, systemd isolation, `hub` CLI, Tailscale Serve/Funnel, and uninstall steps. |
| **[Setup & Tunnel Guide](docs/gemini-setup.md)** | Prerequisites, workspace init, Cloudflare Tunnel, Team Board setup, and linking Gemini Web. |
| **[Pi Compatibility Matrix](docs/pi-compatibility-matrix.md)** | Tier 1 to Tier 3 support contract and automated compatibility checks for `.pi` packages and extensions. |
| **[Security Policy](SECURITY.md)** | Trust model, OAuth 2.1/PKCE, CSRF/rate limiting, and Emergency Stop. |
| **[Configuration Template](config.example.toml)** | Host-first `.harness/config.toml` starter template (35 canonical keys / 29 active in host mode, plus `GEMINI_HARNESS_*` overrides editable in Control Center Settings). |
| **[Local Benchmarks](docs/bench.md)** | Local MCP latency, payload-size, and throughput benchmark driver (`gemini-harness bench`). |

[License](LICENSE)
