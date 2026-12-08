<a name="gemini-client-and-harness-limitations"></a>

# What Gemini and the harness can do

## Choose a client

| If you want to… | Use… |
| --- | --- |
| Connect a client on the Linux computer | A local Streamable HTTP MCP client. Use the operator token and `http://127.0.0.1:8765/mcp`. [Local client setup](gemini-setup.md#use-a-local-mcp-client) |
| Ask Gemini to use the tools in a chat | A personal custom app in Gemini Web and a reachable HTTPS endpoint. Link in Web before trying the same app on Mobile with the same account. [Eligibility and setup](gemini-setup.md#connect-gemini) |

Verify native Gemini Web linking, tool calls, OAuth refresh, and Mobile reuse against your live daemon using the checklist below. For a personal app, leave Gemini's confirmations enabled so you can review requests to write or run commands. Google's public Connected Apps Registry restricts generic command dispatch and operation discovery. [Connected Apps policy](https://developers.google.com/connected-apps/connected-apps-policy)

## v0.2.9 Live Gemini Web Acceptance Checklist

Run these checks in a live Gemini Web chat connected to your `v0.2.9` MCP app:

1. **Version & Health:** Confirm `gemini-harness version` returns `v0.2.9` and `GET /healthz` reports `ok: true` with `execution_mode`, `desktop_enabled`, and `pi_extensions_enabled` (and no `swarm_enabled`).
2. **Six Entrypoints & Lean Discovery:** Confirm `describe(compact: true)` excludes `swarm_manage`, `memory_manage`, and disabled `cua_*`/`desktop_manage`; confirm default `workspace_bootstrap` returns lean `runtime` counts without full telemetry bloat.
3. **Multi-Project Isolation:** Register 2+ projects via `project_manage` and run `file_write` + `repo_map` with explicit `project_id`; confirm zero cross-project leakage and unknown `project_id` rejection.
4. **Idempotency & Job Deduplication:** Call `act` with the same `idempotency_key` twice and confirm the second returns `replayed: true` without re-mutating; call `job_start` twice with the same `dedupe_key` while active and confirm `deduplicated: true`.
5. **Pi Package Runtime:** Run `pi_extensions` with `pkg_install` (local/git/npm), `pkg_list`, `pkg_update`, and `pkg_remove`, confirming hot reload without Pi CLI installed.
6. **Per-Project CDP & Responsive Resize:** Run `browser_cdp` with `project_id`, `resize` (e.g. `390x844`, `mobile: true`), `navigate`/`eval`, `screenshot`, and `close_project`.
7. **Cancellation, Reconnect & OAuth Refresh:** Cancel a long-running command mid-flight and confirm zero orphan processes; verify detached jobs survive reconnect and OAuth refreshes automatically after 1 hour.

## Tool schemas and transport

A tool schema lists the inputs a tool accepts. If you update the harness or switch catalog modes, restart the service, then use **Tool Schemas > Sync schema**. Check the active schema and actual call in **Event Log**. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)

<details>
<summary>Tool names, authentication, and response formats</summary>

- The harness advertises compact tools by default. Set `tool_mode = "legacy"` to expose direct operation names. Python and Go inputs and results can differ. Use `describe` before reusing an old script or prompt. Starting with v0.1.3, it lists argument summaries without a name. Pass `include_schemas: true` for full schemas. [Tool dispatch](architecture.md#tool-dispatch)
- Standard results contain JSON in an MCP text item. With `cua_image_mode = "multimodal"`, desktop results can also include typed `image/jpeg` content. Read-only annotations indicate whether an operation can change state. Google controls when the user sees a confirmation.
- The `GET /mcp` route provides no server-push stream. Keep synchronous calls short and poll longer jobs. For a local token, use `auth show --reveal`. The Python `auth create-bearer` command is unavailable in Go. [Local authentication](gemini-setup.md#use-a-local-mcp-client)

</details>

## Jobs and task IDs

- **Background work.** Save the job ID from `job_start`. Use `job_inspect` with that ID to see whether it finished, find its exit status, or resume reading its log. After a reconnect, look up that same ID before starting another job. Go has its own job store and IDs. Omit `task_id` in MCP job submissions because the app has no job-to-task authorization hook. The operator sets resource limits in trusted configuration. [Job behavior](../internal/jobs/README.md)
- **Workflow tasks.** A harness task ID tracks a local workflow. The operator opens any separate Gemini chat and pastes an assignment manually. The harness has no tool to open a Gemini chat or schedule a Gemini Task. [Workflow handoffs](../internal/workflow/README.md#external-chat-handoffs)

## Desktop and evidence

### Where the browser can go

The isolated browser opens test pages you supply. Place them in `.harness/private/desktop-fixtures/` and open `http://127.0.0.1:8766/` **inside that browser**. Websites outside the sandbox and services on the host's loopback are unreachable. The desktop requires a compatible Linux driver. End-to-end testing currently covers Linux x86-64. Check `desktop_manage` with `action = "status"` for availability. File upload via `cua_browser_set_input_files` and downloads via `cua_browser_download` are disabled. [Desktop dependencies](gemini-setup.md#desktop-dependencies)

### How to record a check

1. On v0.1.3 or later, prefer `cua_get_browser_state` for browser reads. Read the current accessibility snapshot and use a token from that snapshot to act. Take a fresh snapshot to confirm what changed.
2. For a screenshot tied to a task, pass an existing harness `task_id`. Save the returned `screenshot_evidence_id`, path, and digest. Use the `gui_evidence_ids` array in `v2_record_verdict` (the `gui_evidence_ids_csv` alias remains accepted) to attach it to that same task.
3. Record whether the file was archived and whether the client displayed it. `cua_image_mode = "text_only"` keeps the archived image and returns text to the client. Native Gemini image handling is **NOT RUN**. [Desktop evidence skill](../skills/computer-use/SKILL.md)
