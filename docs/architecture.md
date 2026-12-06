# Gemini Harness architecture

The gateway serves stateless MCP Streamable HTTP and OAuth for a single Linux workspace. The operator dashboard has its own loopback listener. The optional named Cloudflare Tunnel forwards HTTPS to the MCP origin. [Operator setup](gemini-setup.md)

```mermaid
flowchart TD
    A[Local MCP client] --> G[Go gateway]
    B[Gemini custom app] --> T[HTTPS tunnel] --> G
    G --> W["Workspace tools<br/>Files, compute, jobs, V2"]
    G --> D["Desktop<br/>Isolated fixtures"]
```

## Gateway and supervisor

- `cmd/gemini-harness` serves `POST /mcp` over the configured host and port (default `127.0.0.1:8765`) and exposes `/healthz`. It negotiates MCP `2025-11-25`. Clients poll for background work.
- `cmd/gemini-harness` is the single executable. It serves the gateway, installs and supervises the app, runs the benchmark driver, and updates itself: `start`, `install`, `serve`, `doctor`, `auth`, `init`, `desktop`, `bench`, `update`, and `version`. `install` publishes the executable into the workspace; `start` runs the foreground app, and `--local-only` skips the tunnel. The dashboard defaults to `127.0.0.1:8766`.
- `internal/gateway` handles MCP initialization, discovery, resources, and tool calls. OAuth uses authorization code grants with PKCE S256. Access tokens expire after one hour. A successful refresh issues a new access token, returns the same refresh token, and extends its server-side expiry. Live Gemini refresh remains an acceptance check.

## Tool dispatch

The app validates arguments before dispatch. Tool results normally carry JSON as MCP text. Multimodal Cua results can also include typed `image/jpeg` content.

| Catalog mode | Advertised tools |
| --- | --- |
| `compact` (default) | `describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run` |
| `legacy` | Direct operation names |
| `antigravity` | Compact catalog plus `read_file` |

Use the running build's schemas. `inspect` and `batch_read` accept read-only operations. `act` invokes a mutating operation. `workspace_bootstrap` reads bounded workspace and project context. The `harness://workspace/` resources expose `IDENTITY.md`, `PERSONALITY.md`, `AGENTS.md`, and `MEMORY.md`. `harness://tasks` provides a bounded project, task, and job snapshot.

## Execution boundaries

### Files and compute

Structured file tools stay within the workspace, exclude `.harness` and `.git`, and check symlinks and mount boundaries. Bubblewrap masks harness state, reserved `.wt` paths, and Git metadata. Compute clears the environment and mounts selected host runtime paths read-only. Commands use an isolated network namespace by default. The workspace setting `allow_network = true` gives shell, code, job, and workflow commands the host IP network, including localhost and LAN services. Shell calls and jobs can modify the mounted workspace. `code_run` disables GPU and credential profiles. The command fails if the required sandbox cannot start. [Security policy](../SECURITY.md)

### Worktrees and verification

Scheduled commands write inside the selected linked checkout with Git metadata masked. Write globs audit observable changes on return and validate commits at verification. A trusted operator inspects and commits worker changes on the host. Verification mounts the workspace read-only, then binds evidence to revisions, checkouts, and dependency observations. Public verdicts are self-review or mechanical only. Task sessions can track operator-provided chat handoffs. The operator controls landing. [Workflow behavior](../internal/workflow/README.md)

### Desktop

A separate Bubblewrap session runs Xvfb, a Go window manager, private D-Bus and AT-SPI2, Cua Driver, and Chromium or Chrome. It has dedicated state, a Unix driver socket, and a separate network namespace without external egress. The fixture listener at `http://127.0.0.1:8766/` inside that namespace serves operator-staged files read-only. [Desktop setup](gemini-setup.md#desktop-dependencies)

## Persistent state

Paths are relative to the workspace.

| State | Location |
| --- | --- |
| Operator configuration | `.harness/config.toml` |
| OAuth credentials and grants | `.harness/private/go-oauth/` (`credentials.json` and `grants.json`) |
| Job records, exit receipts, and output | `.harness/private/jobs-go/` |
| Workflow, tasks, V2 evidence, and recovery | `.harness/state/workflow-go-v1/state.json` |
| Tool audit | `.harness/go-app/tool-audit.jsonl` |
| Desktop evidence | `.harness/private/desktop-evidence/` |
| Archived JPEGs | `.harness/evidence/screenshots/` |

> [!WARNING]
> Stopping the foreground supervisor closes the gateway and its tunnel. Detached jobs may keep running. The dashboard's emergency stop blocks new mutations and requests cancellation. Confirm terminal status for each job by ID.

Job records use a verified process identity and an exit receipt. A process that disappears without an observed exit or receipt can be reported as `interrupted` without an exit code. A successful stop request can precede terminal status. [Job behavior](../internal/jobs/README.md)

During cutover, retain the legacy SQLite records and logs. Go uses separate state, starts with its own job store, and requires fresh OAuth linking. [Migration checklist](go-migration.md)
