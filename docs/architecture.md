# Gemini Harness architecture

A request from Gemini travels through an optional HTTPS tunnel to the harness on your Linux computer. The harness checks who is asking, runs the requested tool in the shared folder, and returns a result. The operator dashboard listens locally on its own address. [Setup guide](gemini-setup.md)

[Follow a request](#gateway-and-supervisor) · [See what a command can access](#execution-boundaries) · [Find settings and records](#persistent-state)

```mermaid
flowchart TD
    A[Local MCP client] --> G[Go gateway]
    B[Gemini custom app] --> T[HTTPS tunnel] --> G
    G --> W["Workspace tools<br/>Files, compute, jobs, V2"]
    G --> D["Desktop<br/>Isolated fixtures"]
```

## Gateway and supervisor

The gateway handles the MCP connection, tool requests, and OAuth (the approval and sign-in flow). A local client can reach it directly. Gemini Web reaches it through the tunnel. The supervisor can start both the gateway and a locally managed tunnel.

<details>
<summary>Endpoints, command entry points, and token behavior</summary>

- `cmd/gemini-harness` serves stateless Streamable HTTP at `POST /mcp` (default `127.0.0.1:8765`), negotiates MCP `2025-11-25`, and exposes `/healthz`. Clients poll for background work. The dashboard defaults to `127.0.0.1:8766`.
- `install` puts the executable in the workspace. `start` runs a foreground supervisor. `--local-only` skips the tunnel. `serve` runs the gateway directly. Other commands include `doctor`, `auth`, `init`, `desktop`, `bench`, `update`, and `version`.
- `internal/gateway` handles MCP initialization, discovery, resources, and calls. OAuth uses authorization code grants with PKCE S256. Access tokens expire after one hour. Refresh issues a new access token, returns the same refresh token, and extends its server-side expiry. Native Gemini refresh remains an acceptance check. [Acceptance checklist](go-migration.md#native-gemini-acceptance-prompt)

</details>

## Tool dispatch

The harness validates arguments before dispatch. `tools/list` advertises input and output schemas. Results include object-shaped `structuredContent` alongside the existing text or image content. Scalar and array payloads appear under `result`. When the desktop driver supplies only content, a single JSON object in a text block becomes the structured payload. Other text appears under `result`, and image-only replies carry an empty structured object.

`cua_click`, `cua_drag`, `cua_hotkey`, `cua_press_key`, `cua_scroll`, and `cua_type_text` accept `target` with `kind: "window"`, `pid`, and `window_id`, or `kind: "desktop"` and `display_id`. `cua_double_click`, `cua_right_click`, and `cua_set_value` support window targets. A coordinate click requires a target and both `x` and `y`. A drag requires a target and all four endpoints. `cua_set_value` requires a snapshot element token and a value, with an optional window target. The other actions can use a snapshot element token in place of a target. Legacy callers can still supply the flat selectors supported by the operation.

| Catalog mode | Advertised tools |
| --- | --- |
| `compact` (default) | `describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run` |
| `legacy` | Direct operation names |
| `antigravity` | Compact catalog plus `read_file` |

- On v0.1.3 or later, `describe` without a name lists argument summaries. Set `include_schemas: true` to get full schemas in their place. Pass `name` to get one operation's input schema. `inspect` and `act` take `{name, args}`, with `args` as an object. `batch_read` and `batch` take `{calls}`, an array of `{name, args}` entries. The packed `args_json` and `calls_json` forms still work.
- `inspect` and `batch_read` run read-only operations. `act` and `batch` can change state. `code_run` is advertised once as a standalone tool. Existing inner `code_run` calls still work.
- `workspace_bootstrap` reads a bounded summary of workspace and project context. Resources at `harness://workspace/` expose `IDENTITY.md`, `PERSONALITY.md`, `AGENTS.md`, and `MEMORY.md`. `harness://tasks` provides a bounded snapshot of project, task, and job records.

## Execution boundaries

### Files and compute

File tools stay in the workspace, skip `.harness` and `.git`, and check symlinks and mount boundaries. Shell calls and jobs can change the files they see in the workspace. The harness refuses commands if Bubblewrap cannot start.

Bubblewrap clears the command environment, mounts selected host runtime paths read-only, and hides harness state, reserved `.wt` paths, and Git metadata. `code_run` disables GPU and credential profiles. On v0.1.3 or later, `allow_network = true` gives shell, code, job, and workflow commands host IP access, including localhost and the local network. With the default setting, compute uses an isolated network namespace. [Security policy](../SECURITY.md#workspace-and-compute)

### Worktrees and verification

A linked checkout gives a scheduled task its own copy of the files to edit. Commands run there with Git metadata hidden. Write globs audit changes after the command returns and validate commits at verification. The operator reviews and commits the patch on the host.

Checks run against a read-only workspace and record which revisions, checkouts, and dependency results they saw. Public verdicts report self-review or mechanical checks. The task record can track a handoff to another chat opened by the operator. The operator controls merging and publishing. [Workflow behavior](../internal/workflow/README.md)

### Desktop

The optional desktop opens a separate browser for operator-supplied test pages. Inside that browser, `http://127.0.0.1:8766/` serves the test files read-only. A separate Bubblewrap session runs Xvfb, a Go window manager, private D-Bus and AT-SPI2, Cua Driver, and Chromium or Chrome. It uses dedicated state, a Unix driver socket, and a network namespace with no external access. [Desktop setup](gemini-setup.md#desktop-dependencies)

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
