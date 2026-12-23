# Security Policy

A connected MCP client can read and modify files and execute commands directly on the Linux host inside your workspace. Use a dedicated workspace folder, review tool confirmations, and keep unrelated private data outside the workspace. [Google custom app risks](https://support.google.com/gemini/answer/17209137)

[Trust Model & Compute](#native-linux-trust-model) · [Local Agent Tools & SSRF](#local-agent-tools-and-ssrf-protection) · [Credentials, OAuth & Control Center](#credentials-oauth-and-control-center) · [Emergency Stop](#stop-access-and-active-work)

## Report a vulnerability

Report security issues privately via [GitHub Security Advisories](https://github.com/LazyGreed/gemini-harness/security) or directly to a maintainer. Include affected components, reproduction steps, and observed impact with all credentials redacted.

## Native Linux trust model

### Sandbox default & opt-in native Linux host mode

Gemini Harness defaults to **`execution_mode = "sandbox"`** (Bubblewrap `bwrap` + seccomp BPF blocking `AF_UNIX`/`io_uring`, workspace-root path confinement, desktop/CUA and `codemode` disabled). Operators who explicitly opt into **`execution_mode = "host"`** execute commands (`shell_exec`, `code_run`, `test_run`, `job_start`, and `.harness/hooks.toml` hooks) directly as the host OS user, inheriting host toolchains, network, GPU, and user credentials.

- **Single-operator trust boundary:** Intended for trusted single-operator workstations, or multi-user deployments where each user runs an isolated daemon under their own Linux UID (see `docs/multi-user-hub.md`). Do **not** share one Linux user account across untrusted tenants.
- **Process-group lifecycle & cancellation:** Every foreground and background command runs in its own process group (`Setpgid: true`). Timeouts, MCP cancellation (`notifications/cancelled`), HTTP disconnects, and Control Center **Emergency Stop** terminate the entire process tree (`Kill(-pgid)`).
- **Path confinement & workspace safety:** `internal/safefs` and `internal/hostpath` protect `.harness` state directories, reject symlink escapes on confined operations, perform inode+SHA-256 compare-and-swap atomic writes (`safefs.WriteFileAtomicCAS`) with parent-directory fsync and pre-edit backups (`safefs.BackupSet`), and support SHA-256 rollback checkpoints (`checkpoint_manage`). `git_ops` blocks force-push, forced branch deletion, and amending published commits, and blocking `on_edit` hooks roll back modified files on failure without clobbering concurrent external writes.
- **Job admission & epoch fencing:** `internal/jobs` persists a monotonic epoch counter (`.harness/private/jobs-go/admission.epoch`) incremented on restart, `Stop()`, and `ResetStop()`. Every job launch is stamped with `birth_epoch` and fenced before process start and startup-gate release so stale in-flight launches cannot execute across stop/reset boundaries.
- **Public GitHub imports (`project_manage`):** `upsert` and `refresh` run anonymously over HTTPS with credential helpers, hooks, prompts, and submodule recursion disabled, and require active full-workspace compute/jobs to be idle.
- **Audit logging:** Tool invocations are logged to `.harness/go-app/tool-audit.jsonl` (`0600`) with secret redaction, response byte sizing, length+CRC32C per-line framing (`frame_len`, `crc32c`), commit-gated fsync (`WriteDurable`) for lifecycle transitions, and idempotent startup torn-tail recovery (`Recover()`).

## Local agent tools and SSRF protection

- **SSRF protection (`internal/netguard` & `web_fetch`):** `web_fetch` and `netguard` HTTP clients block cloud metadata hosts/IPs (`169.254.169.254`, `fd00:ec2::254`, `metadata.google.internal`, `instance-data`), CGNAT (`100.64.0.0/10`), link-local, multicast, and unspecified addresses at both URL validation and `net.Dialer.Control` (`connect()` time, defending against DNS rebinding), and reject redirects to disallowed schemes or targets. `DefaultFetchPolicy` permits loopback dev servers while blocking harness loopback ports (`8765` MCP gateway, `8766` Control Center, and live ports registered via `netguard.RegisterBlockedLoopbackPort`).
- **Pi Extensions (`pi_extensions`, enabled by default via `enable_pi_extensions = true`):** Native Node/Bun sidecar processes run with an allowlisted environment (no inherited harness secrets), per-extension server-mapped bearer tokens (preventing cross-extension permission spoofing), `O_NOFOLLOW` single-fd read/write confinement that also blocks writes into the extension's own directory, and SHA-256 contract pinning/quarantine (`RFC-0010`). Allowed in `sandbox` mode as an unsandboxed host sidecar reporting `sandboxed: false` telemetry.
- **Contract pinning & rug-pull quarantine (`RFC-0010`):** Discovered Pi tools/commands (`internal/piext`) and skills (`internal/workflow`) are SHA-256 pinned in `.harness/private/contract-pins.json` (`0600`). Mutated contracts are quarantined automatically; MCP callers have read-only `quarantine_status` and `quarantine_diff` inspection only. Re-approval is restricted strictly to the host CLI (`gemini-harness quarantine approve`).
- **Codemode (`codemode`, host mode only):** Each invocation starts an ephemeral `127.0.0.1:0` HTTP RPC bridge authenticated by a fresh 256-bit random `X-Codemode-Token`, strips sensitive secret/loader environment variables before spawning the child process, blocks nested `codemode` calls, caps tool invocations (`max_tool_calls`), and routes every RPC call through the main dispatcher with audit logging and emergency stop.
- **Multi-machine routing (`machine_route`):** Fail-closed (`allow_machine_route = false` by default). Enabling it is an explicit host-trust opt-in because local and non-interactive SSH transports execute outside the Bubblewrap sandbox.
- **Interactive PTY (`pty_session`):** Confines `cwd` while protecting `.harness`, bounds output buffers, and terminates all active sessions on emergency stop.
- **LSP (`lsp_query`):** Confines document sync, `rename`, and `format` edits inside the workspace root.
- **Browser automation (`browser_cdp` — CDP, BiDi, Bridge):** Enforces loopback-only `cdp_url` and WebSocket endpoints (`127.0.0.1` / `::1` / `localhost`) via `netguard` to prevent SSRF to remote hosts; WebExtension Bridge (`/ws/browser-bridge`) requires a `0600` per-workspace token. Attach only to a browser profile intended for development.
- **Optional native desktop (`disable_desktop = false`):** Launches native Xvfb, the Go EWMH window manager, and AT-SPI2 on the configured display (no container isolation). Set `disable_desktop = true` or pass `--no-desktop` when using host Chrome CDP exclusively.

## Credentials, OAuth and Control Center

### OAuth 2.1 + PKCE, transports, and secret hygiene (`RFC-0009`)

- Streamable HTTP MCP (`GET`/`POST`/`DELETE /mcp`) is authenticated via **OAuth 2.1 + PKCE (`S256`)** with a multi-client redirect allowlist (Google/Gemini Web, ChatGPT Web, Claude Web, and RFC 8252 loopback DCR).
- Local `stdio` transport (`gemini-harness stdio`) provides identical 6-tool parity over `stdin`/`stdout` (proxying to a running loopback daemon or running in-process via `--direct`).
- Read-only `client` subcommands (`list`, `print`, `check`) create zero `.harness/` files, and project-scoped configs (`--scope project`) never embed raw `operator_bearer_token` secrets.
- **Default rule-based secret masking (`RFC-0001`):** `enable_secret_masking = true` by default (live-reloadable). Outbound tool outputs mask high-confidence secrets (vendor API keys, PEM keys, JWTs, bearer tokens, DB URL passwords, Luhn-validated payment cards) with deterministic in-memory `{{KIND_hash}}` placeholders using a per-process random HMAC salt; mappings are never written to disk.
- Keep `.harness/private/` owned by the operator with mode `0700`. Private `0600` files include OAuth grants and credentials (`.harness/private/go-oauth/`, SHA-256 digests of tokens/codes, PBKDF2-HMAC-SHA-256 passphrase hashes), `contract-pins.json` (`RFC-0010`), `teamboard-profiles.json` (`RFC-0007`), Cloudflare Tunnel config, and checkpoints.
- `gemini-harness update` verifies release `SHA256SUMS` before replacing the binary and refuses symlinks or group-/world-writable install directories.

### Limit public exposure & Control Center hardening

- Bind the MCP gateway to `127.0.0.1` (`host = "127.0.0.1"`) and expose only `/mcp` + OAuth endpoints through your HTTPS tunnel (Cloudflare Tunnel or Tailscale).
- The Control Center dashboard (`127.0.0.1:8766`) rejects non-loopback peers, mismatched `Host` headers, and all proxy forwarding headers (`Forwarded`, `X-Forwarded-*`, `CF-Connecting-IP`, `Via`). Every mutating POST requires same-origin `Origin` plus a constant-time per-process CSRF token, and HTML responses enforce `Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'`.

## Stop access and active work

1. Click **Engage emergency stop** on `http://127.0.0.1:8766/` to immediately cancel active compute, PTY terminals, subagents, jobs, and desktop actions and latch all mutating tools and new job admission off until cleared.
2. To recover locally without restarting, inspect active state and click **Clear emergency stop** on `http://127.0.0.1:8766/` (`POST /api/emergency/clear`, restricted to loopback with same-origin `Origin` and CSRF validation; remote MCP principals are rejected). This clears both the in-process mutating-tool kill switch and durable job-admission stop.
3. Alternatively, press **Ctrl+C** in the server terminal to stop the gateway and supervisor-managed tunnel, then restart with `gemini-harness serve --reset-job-stop` after inspecting stopped or interrupted jobs to resume background job admission.
