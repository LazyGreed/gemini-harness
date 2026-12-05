# Gemini client and harness limitations

## Choose a client

A loopback Streamable HTTP client works without a public endpoint. Native Gemini adds the app in Gemini Web over reachable HTTPS and can reuse it on Web and Mobile with the same account. [Client setup](gemini-setup.md) · [Google custom apps](https://support.google.com/gemini/answer/17209137)

> [!IMPORTANT]
> Google documents custom connected apps for US users aged 18 or older using English, a personal Google account, and Gemini History. Live Go linking, tool calls, OAuth refresh, and Mobile reuse are **NOT RUN**. [Acceptance checklist](go-migration.md#native-gemini-acceptance-prompt)

Use the server as a personal self-hosted custom app. Google's public Connected Apps Registry rules restrict generic command dispatch and operation discovery. Leave Gemini confirmations enabled and review write and execution requests. [Connected Apps policy](https://developers.google.com/connected-apps/connected-apps-policy)

## Tool schemas and transport

- Use **Tool Schemas > Sync schema** after a catalog mode or operation change. Restart for catalog mode changes, then check the active schema and **Event Log** against the running catalog. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)
- Go advertises compact wrappers by default. Set `tool_mode = "legacy"` for direct tool names. Some Python and Go arguments and results differ. Check `describe` before reusing a script or prompt. [Tool dispatch](architecture.md#tool-dispatch)
- Standard results are MCP text containing JSON. With `cua_image_mode = "multimodal"`, Cua results can also carry typed MCP `image/jpeg` content. Read-only annotations describe the tool's capacity to change state. Google controls confirmation prompts.
- `GET /mcp` provides no server-push stream. Keep synchronous calls short and poll background jobs. Local clients use the operator Bearer from `auth show --reveal`. The Python `auth create-bearer` command is unavailable in Go. [Local authentication](gemini-setup.md#use-a-local-mcp-client)

## Jobs and task IDs

Poll `job_inspect` by the ID returned from `job_start` for exit status and log cursors. Look up that ID after reconnecting before starting another job. Omit `task_id` in MCP job submissions because the app has no job-to-task authorization hook. Set resource caps in trusted operator configuration. The Go store has its own IDs and status records, separate from Python jobs and exit-code sidecars. [Job behavior](../internal/jobs/README.md)

Harness task IDs track local workflow state. The operator initiates any external chat handoff. The server cannot launch a separate Gemini consumer chat or schedule a Gemini Task. [Workflow handoffs](../internal/workflow/README.md#external-chat-handoffs)

## Desktop and evidence

### Where the browser can go

Use an operator-provided fixture from `http://127.0.0.1:8766/` inside the isolated browser. That listener reads `.harness/private/desktop-fixtures/`. Host loopback services and external sites are unreachable from the desktop namespace. The desktop requires a Linux driver compatible with the embedded CLI and Unix socket protocol. Desktop end-to-end testing currently covers amd64. `cua_browser_set_input_files` and `cua_browser_download` are disabled. Check `desktop_manage` with `action = "status"` for runtime availability. [Desktop dependencies](gemini-setup.md#desktop-dependencies)

### How to record a check

1. Read a fresh accessibility snapshot, use its semantic token, and take another snapshot to confirm the result.
2. For a screenshot, supply the `task_id` of an existing harness task. Save the returned `screenshot_evidence_id`, path, and digest. Attach it to a verdict for the same task using `gui_evidence_ids_csv` in `v2_record_verdict`.
3. Record archived evidence separately from client rendering. `cua_image_mode = "text_only"` keeps the archive while suppressing image data. Native Gemini image handling is **NOT RUN**. [Desktop evidence skill](../skills/computer-use/SKILL.md)
