# Security Policy

A connected MCP client can read and modify files and execute commands inside the workspace you share. Use a dedicated workspace folder, review tool confirmations, and keep unrelated private data outside the workspace. [Google custom app risks](https://support.google.com/gemini/answer/17209137)

[Workspace & Compute](#workspace-and-compute) · [Codemode, Swarm, PTY, LSP & CDP](#local-agent-tools) · [Credentials & Exposure](#credentials-and-exposure) · [Emergency Stop](#stop-access-and-active-work)

## Report a vulnerability

Report security issues privately via [GitHub Security Advisories](https://github.com/LazyGreed/gemini-harness/security) or directly to a maintainer. Include affected components, reproduction steps, and observed impact with all credentials redacted.

## Workspace and compute

### Execution modes (`sandbox` vs `host`)

- **`sandbox` (default):** Compute commands (`shell_exec`, `code_run`, `test_run`, and `.harness/hooks.toml` hooks) run inside Linux Bubblewrap (`--unshare-all`, `--unshare-user`, `--disable-userns`, `--cap-drop ALL`, `--seccomp`, `--clearenv`), hiding `.harness`, `.wt`, and (by default) `.git`. Set `allow_git = true` to expose `.git` inside full-workspace sandboxes, and `allow_network = true` to enable host IP networking. Configure `/tmp` via `tmp_size` (default `1G`) or `tmp_host_path` (validated with `O_NOFOLLOW|O_DIRECTORY` and blocked from overlapping `/`, `$HOME`, system directories, or the workspace).
- **`host` (opt-in local CLI mode):** Intended for single-operator trusted workstations. Commands execute directly as the host user (inheriting `$HOME`, `git`/`gh` credentials, network, GPU, and Unix sockets), and `hostpath.Resolve` permits host paths outside the workspace while still blocking `.harness`, preserving process-group cancellation, audit logging, and emergency stop. Do **not** enable `host` mode for shared or untrusted workspaces.
- **Scoped V2 verification:** `v2_verify_stream` and `v2_verify_integration` always force `sandbox` mode (`allow_gpu = false`, `allow_git = false`), even when the workspace is configured for `host` mode.

### Files, patching, and checkpoints

- In `sandbox` mode, `file_read`, `file_search`, `file_tree`, `file_write`, `file_edit`, `multi_edit`, `apply_patch`, `repo_map`, `symbol_search`, `git_ops`, `monitor`, and `checkpoint_manage` stay confined to the workspace root, validate per-file symlinks, and block `.harness` escapes. In `host` mode, path-accepting file/dev tools allow host paths outside the workspace while still blocking `.harness` (`git_ops` always blocks force-push, forced branch deletion, and amending published commits; blocking `on_edit` hooks roll back modified files on failure).
- Public GitHub imports (`project_manage` `upsert`/`refresh`) run anonymously over HTTPS with credential helpers, hooks, prompts, and submodule recursion disabled, and require full-workspace compute/jobs to be idle.

### Resource limits

User `systemd-run` scopes enforce `memory_max`, `cpu_quota`, and `tasks_max` in `sandbox` mode when available, falling back to `prlimit`. Set `require_aggregate_limits = true` to refuse sandboxed compute without a systemd user scope.

## Local agent tools

- **Isolated Pi Extensions (`pi_extensions`, opt-in via `enable_pi_extensions = true`):** Sidecar processes run with an allowlisted environment (no inherited harness secrets), per-extension server-mapped bearer tokens (preventing cross-extension permission spoofing), `O_NOFOLLOW` single-fd read/write confinement, and `.harness`/`.git` tmpfs masking inside Bubblewrap sandboxes.
- **Codemode (`codemode`):** Each invocation spins up an ephemeral `127.0.0.1:0` HTTP RPC bridge authenticated by a fresh 256-bit random `X-Codemode-Token`. Nested `codemode` calls are blocked, tool invocations are capped (`max_tool_calls`), and every RPC call executes through the main dispatcher (subject to audit logging and emergency stop).
- **Subagents & `/swarm` (`swarm_manage`):** Confines working directories to the workspace, enforces read-only tool presets (`read,grep,find,ls`) on `vera`/`nora`/`iris` roles, runs in isolated process groups, and cancels all active subagents on emergency stop.
- **Interactive PTY (`pty_session`):** Confines `cwd` to the workspace (blocking `.harness`), bounds output buffers, and terminates all active sessions on emergency stop.
- **LSP (`lsp_query`):** Confines document sync, `rename`, and `format` edits strictly inside the workspace root.
- **Chrome CDP (`browser_cdp`):** Enforces loopback-only `cdp_url` (`127.0.0.1` / `::1` / `localhost`) to prevent SSRF to remote hosts. Only attach to a browser profile intended for development.

### Optional isolated desktop

When enabled (`disable_desktop = false`), the isolated browser runs in its own Bubblewrap mount and network namespace with no external network access and can read only `.harness/private/desktop-fixtures/`.

## Credentials and exposure

### Protect operator credentials

Keep `.harness/private/` owned by the operator with mode `0700`. It stores OAuth grants (SHA-256 digests of tokens/codes, PBKDF2-HMAC-SHA-256 passphrase hashes), local credentials, Cloudflare Tunnel config, swarm sessions, and checkpoints.

`gemini-harness update` verifies release `SHA256SUMS` before replacing the binary and refuses group- or world-writable install directories.

### Limit public exposure & Control Center hardening

- Bind the MCP gateway to `127.0.0.1` (`host = "127.0.0.1"`) and expose only `/mcp` + OAuth endpoints through your HTTPS tunnel.
- The Control Center dashboard (`127.0.0.1:8766`) rejects non-loopback peers, mismatched `Host` headers, and all proxy forwarding headers (`Forwarded`, `X-Forwarded-*`, `CF-Connecting-IP`, `Via`). Every mutating POST requires same-origin `Origin` plus a constant-time per-process CSRF token, and HTML responses enforce `Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'`.

## Stop access and active work

1. Click **Engage emergency stop** on `http://127.0.0.1:8766/` to immediately cancel active compute, PTY terminals, subagents, jobs, and desktop actions and latch all mutating tools off until restart.
2. Press **Ctrl+C** in the server terminal to stop the gateway and supervisor-managed tunnel.
3. After inspecting stopped or interrupted jobs, restart with `gemini-harness serve --reset-job-stop` to resume background job admission.
