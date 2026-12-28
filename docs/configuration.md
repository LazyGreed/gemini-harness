# Configuration Reference

Gemini Harness uses a single strict TOML configuration file per workspace (`<workspace>/.harness/config.toml`). Unknown keys fail validation on startup rather than being silently ignored.

## Precedence Rules

Configuration values resolve from highest to lowest priority:

1. **CLI flags** on `serve` (`--workspace-root`, `--host`, `--port`, `--dashboard-port`, `--no-desktop`).
2. **Environment variables** prefixed with `GEMINI_HARNESS_` + uppercase TOML key (for example `GEMINI_HARNESS_ENABLE_TEAM_BOARD=true`).
3. **TOML file** at `--config FILE` or `<workspace>/.harness/config.toml`.
4. **Built-in defaults** from `internal/config/config.go` (`config.Default()`).

Boolean environment variables accept `1`, `true`, `yes`, `on` (true) and `0`, `false`, `no`, `off` (false). String-slice environment variables are comma-separated (`a,b,c`).

---

## Complete Configuration Key Table

All 40 canonical keys accepted by `config.Config` (`internal/config/config.go`, `internal/config/schema.go`). **34 keys** are active in Control Center Settings by default; the 6 legacy desktop keys (`desktop_display`, `desktop_resolution`, `cua_image_mode`, `cua_jpeg_quality`, `cua_max_image_width`, `cua_socket_path`) are hidden whenever `disable_desktop = true` or `execution_mode = "sandbox"` (unless customized/overridden).

### Gateway, Network, and OAuth

| TOML Key | Env Override | Type | Default | Validation / Notes |
| :--- | :--- | :--- | :--- | :--- |
| `workspace_root` | `GEMINI_HARNESS_WORKSPACE_ROOT` | string | Auto-detected | Primary workspace root; symlinks resolved on load. File/patch/semantic/job tools are confined to this root in `sandbox` mode and unconfined in `host` mode. |
| `host` | `GEMINI_HARNESS_HOST` | string | `"127.0.0.1"` | Hostname or IP address for MCP listener. |
| `port` | `GEMINI_HARNESS_PORT` | int | `8765` | `1` to `65535`. |
| `public_url` | `GEMINI_HARNESS_PUBLIC_URL` | string | `"https://sub.domain.com"` | Must be an `https://` origin or a loopback `http://` origin (`127.0.0.1`/`localhost`) with no path, query, fragment, or userinfo. |
| `static_redirect_uris` | `GEMINI_HARNESS_STATIC_REDIRECT_URIS` | []string | `[]` | Optional extra OAuth redirect URIs allowed during authorization. |
| `trust_cloudflare` | `GEMINI_HARNESS_TRUST_CLOUDFLARE` | bool | `true` | Trust `CF-Connecting-IP` headers when behind Cloudflare Tunnel. Set `false` for pure local setups. |
| `tunnel_name` | `GEMINI_HARNESS_TUNNEL_NAME` | string | `""` | Optional named Cloudflare Tunnel identifier used by `start --tunnel`. |
| `dashboard_port` | `GEMINI_HARNESS_DASHBOARD_PORT` | int | `8766` | Loopback Control Center port (`0` to `65535`; `0` picks an ephemeral port). |

### MCP Surface and Output Limits

| TOML Key | Env Override | Type | Default | Validation / Notes |
| :--- | :--- | :--- | :--- | :--- |
| `tool_mode` | `GEMINI_HARNESS_TOOL_MODE` | string | `"compact"` | Must be `compact` (6 tools, recommended), `legacy`, or `antigravity`. |
| `tool_profile` | `GEMINI_HARNESS_TOOL_PROFILE` | string | `"standard"` | Catalog surface exposed in `describe`: `lean`, `standard`, or `full`. |
| `structured_output` | `GEMINI_HARNESS_STRUCTURED_OUTPUT` | bool | `false` | Opt into structured JSON output schemas alongside text content. |
| `default_timeout_sec` | `GEMINI_HARNESS_DEFAULT_TIMEOUT_SEC` | int | `60` | Positive integer; default foreground command timeout. |
| `max_timeout_sec` | `GEMINI_HARNESS_MAX_TIMEOUT_SEC` | int | `14400` | Must be `>= default_timeout_sec` (default 4 hours). |
| `max_output_chars` | `GEMINI_HARNESS_MAX_OUTPUT_CHARS` | int | `12000` | Positive integer; output truncation/indexing threshold per tool response. |
| `repository_roots` | `GEMINI_HARNESS_REPOSITORY_ROOTS` | []string | `[]` | Workspace-relative subdirectories registered as repository roots (`filepath.IsLocal`). |
| `audit_max_bytes` | `GEMINI_HARNESS_AUDIT_MAX_BYTES` | int | `10485760` (10 MiB) | Positive integer; rotation size for `.harness/go-app/tool-audit.jsonl`. |
| `enable_secret_masking` | `GEMINI_HARNESS_ENABLE_SECRET_MASKING` | bool | `true` | Redact detected secret patterns before returning tool output (see [Secret Masking](#secret-masking)). **Hot-reloadable**. |

### Execution Mode, Runtime Capabilities, and Job Queue

> **Breaking change (v0.4.3+):** `execution_mode` defaults to `"sandbox"` (Bubblewrap + seccomp), breaking hosts without `bwrap`/user namespaces and disabling `desktop_manage`, `cua_*`, and `codemode` unless `execution_mode = "host"` is explicitly configured and the daemon is restarted. See [Sandbox Mode Migration Guide](migration-sandbox-mode.md).

| TOML Key | Env Override | Type | Default | Validation / Notes |
| :--- | :--- | :--- | :--- | :--- |
| `execution_mode` | `GEMINI_HARNESS_EXECUTION_MODE` | string | `"sandbox"` | Must be `sandbox` (Bubblewrap `bwrap` + seccomp BPF blocking `AF_UNIX`/`io_uring`, workspace-root confinement) or `host` (explicit opt-in unconfined host execution). **Restart-required** (`RFC-0008`). |
| `allow_gpu` | `GEMINI_HARNESS_ALLOW_GPU` | bool | `true` | Allow GPU access in commands and jobs. **Hot-reloadable** via `config_reload` / `SIGHUP`. |
| `allow_network` | `GEMINI_HARNESS_ALLOW_NETWORK` | bool | `true` | Allow outbound network access in commands and jobs (`--share-net` in sandbox mode). **Hot-reloadable**. |
| `allow_git` | `GEMINI_HARNESS_ALLOW_GIT` | bool | `true` | Enable `git_ops` mutations and repository operations (masks `.git` in sandbox when `false`). **Hot-reloadable**. |
| `allow_machine_route` | `GEMINI_HARNESS_ALLOW_MACHINE_ROUTE` | bool | `false` | Fail-closed opt-in for `machine_route` local/SSH execution. Explicit host-trust opt-in because transports execute outside the sandbox. **Hot-reloadable**. |
| `max_running_jobs` | `GEMINI_HARNESS_MAX_RUNNING_JOBS` | int | `16` | Maximum concurrently executing background jobs. |
| `max_queued_jobs` | `GEMINI_HARNESS_MAX_QUEUED_JOBS` | int | `64` | Maximum queued background jobs waiting for a slot. |
| `auto_resume_unclean` | `GEMINI_HARNESS_AUTO_RESUME_UNCLEAN` | bool | `true` | Automatically clear unclean-shutdown job-admission pause on daemon boot (with a `jobs_unclean_auto_recovered` audit log entry) when zero recovered jobs remain running. Never clears an explicit `emergency.stop` or persistence error. Set `false` to fail closed. **Restart-required**. |
| `enable_workflow_v2` | `GEMINI_HARNESS_ENABLE_WORKFLOW_V2` | *bool | `nil` (`false`) | Exposes the 6 Quintet Workflow v2 operations (`v2_stream_plan`, `v2_verify_stream`, `v2_verify_integration`, `v2_record_verdict`, `recovery_ledger`, `worktree_manage`). |

### Team Board Collaboration (RFC-0007)

| TOML Key | Env Override | Type | Default | Validation / Notes |
| :--- | :--- | :--- | :--- | :--- |
| `enable_team_board` | `GEMINI_HARNESS_ENABLE_TEAM_BOARD` | bool | `false` | Enables the **in-process local** Team Board and the 7th Control Center tab. Does **not** open ports `8767`/`8768` and does **not** affect remote boards (`url` + `credential_profile`). |
| `team_board_max_messages` | `GEMINI_HARNESS_TEAM_BOARD_MAX_MESSAGES` | int | `500` | `50` to `5000`. Ring cap per local board. |
| `team_board_default_lease_sec` | `GEMINI_HARNESS_TEAM_BOARD_DEFAULT_LEASE_SEC` | int | `900` | `30` to `86400`. Default TTL for exclusive `claim` leases. |

### Browser Automation, Desktop, and Pi Extensions

| TOML Key | Env Override | Type | Default | Validation / Notes |
| :--- | :--- | :--- | :--- | :--- |
| `allow_browser_cdp` | `GEMINI_HARNESS_ALLOW_BROWSER_CDP` | bool | `false` | Fail-closed opt-in for `browser_cdp` automation (Chromium CDP, Firefox/LibreWolf BiDi, WebExtension Bridge). Sole browser automation path in `sandbox` mode (`RFC-0005`, `RFC-0008`). **Hot-reloadable**. |
| `cdp_url` | `GEMINI_HARNESS_CDP_URL` | string | `"http://127.0.0.1:9222"` | Loopback HTTP URL for Chromium CDP / Firefox BiDi. **Hot-reloadable**. |
| `enable_pi_extensions` | `GEMINI_HARNESS_ENABLE_PI_EXTENSIONS` | bool | `true` | Enable native Node/Bun Pi extension sidecars and package install/invocation. Allowed in `sandbox` mode as an unsandboxed host sidecar reporting `sandboxed: false` telemetry. When `false`, `pi_extensions` retains read-only `status` and `compat`. |
| `pi_extension_paths` | `GEMINI_HARNESS_PI_EXTENSION_PATHS` | []string | `[]` | Additional directories to scan for Pi extensions/skills beyond default `.pi/` paths. |
| `disable_desktop` | `GEMINI_HARNESS_DISABLE_DESKTOP` | bool | `true` | Prunes `desktop_manage` from the catalog and skips Xvfb/CUA startup. In `sandbox` mode, desktop/CUA is **hard-disabled** even if `disable_desktop = false` (`RFC-0008`). |
| `desktop_display` | `GEMINI_HARNESS_DESKTOP_DISPLAY` | string | `":99"` | X11 display identifier when desktop mode is enabled. |
| `desktop_resolution` | `GEMINI_HARNESS_DESKTOP_RESOLUTION` | string | `"1280x800"` | Virtual framebuffer resolution (`WxH`). |
| `cua_image_mode` | `GEMINI_HARNESS_CUA_IMAGE_MODE` | string | `"multimodal"` | Must be `multimodal` or `text_only`. |
| `cua_jpeg_quality` | `GEMINI_HARNESS_CUA_JPEG_QUALITY` | int | `75` | `1` to `100`. |
| `cua_max_image_width` | `GEMINI_HARNESS_CUA_MAX_IMAGE_WIDTH` | int | `1280` | Positive integer (pixels). |
| `cua_socket_path` | `GEMINI_HARNESS_CUA_SOCKET_PATH` | string | `""` | Optional Unix socket path for the CUA desktop driver (relative paths resolve against `workspace_root`). |

---

## Hot Reloading vs. Restart

Calling `act(name="config_reload")`, sending `SIGHUP` to `gemini-harness serve`, or saving live-reloadable fields via Control Center Settings applies only live-reloadable policy fields without restart:
- `allow_git`
- `allow_network`
- `allow_gpu`
- `cdp_url`
- `enable_secret_masking`
- `allow_machine_route`
- `allow_browser_cdp`

All other keys — including **`execution_mode`**, `enable_team_board`, `port`, `public_url`, `tool_mode`, `tool_profile`, `enable_workflow_v2`, and `enable_pi_extensions` — require restarting `gemini-harness serve` (or `systemctl --user restart gemini-harness.service`). `execution_mode` is never hot-swapped on a running process.

---

## Declarative Hooks (`.harness/hooks.toml`)

Hooks execute deterministically through the native compute engine on file edits and Git commits.

```toml
[[on_edit]]
name = "gofmt"
glob = "*.go"
command = "gofmt -w {{path}}"
timeout_sec = 15
block_on_fail = false

[[on_commit]]
name = "unit-tests"
command = "go test ./..."
timeout_sec = 60
block_on_fail = true
```

- `[[on_edit]]`: Matches edited file paths against `glob`. When `block_on_fail = true` and the hook exits non-zero, the file edit is automatically rolled back.
- `[[on_commit]]`: Runs before `git_ops(action="commit")` finalizes. Non-zero exit with `block_on_fail = true` aborts the commit.

---

## Secret Masking

When `enable_secret_masking = true` (default; live-reloadable via Settings or `GEMINI_HARNESS_ENABLE_SECRET_MASKING`), `internal/masking` replaces high-confidence secrets in outbound tool results with deterministic per-process `{{KIND_xxxxxxxx}}` placeholders and transparently unmasks those placeholders on inbound tool arguments. Mappings live strictly in process memory with a per-process random HMAC salt and are never persisted to disk.

Detected patterns include vendor API keys (AWS `AKIA`/`ASIA`, OpenAI `sk-proj-`, GitHub `ghp_`/`github_pat_`, GitLab `glpat-`, Slack `xox*`, Hugging Face `hf_`, etc.), PEM private keys, JWTs, `Bearer` tokens, database URL passwords, key-value secret assignments (including JSON-quoted keys at `8+` chars), and Luhn-validated payment cards. Dedicated rules also redact `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN`, `X-Harness-Proxy-Token`, `TRUSTED_PROXY_TOKEN`, and `PROXY_TOKEN` across Go-map `KEY:[...]` syntax and quoted JSON/KV values (`4+` chars, escaped quotes), plus explicit unquoted `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN` / `X-Harness-Proxy-Token` values (`4+` chars, covering all-digit and dotted values).

### Dummy & AWS Example-Key Exemption

To avoid false-positive redaction in documentation, configs, and test fixtures, API-key and secret validators (`isLikelyRealAPIKey`) intentionally skip values that:
- Contain common placeholder substrings (case-insensitive): `example`, `changeme`, `placeholder`, `your_`, `your-`, `replace_me`, `redacted`, `dummy`, `test_secret`, `xxxxxxxx`.
- Consist of low-entropy or repeated character runs (6+ identical consecutive characters or `<= 2` unique characters after the prefix).
- Appear as source-code syntax rather than a real secret value on generic `KEY[:=]VALUE` assignments (e.g., generics/angle brackets `<...>`, union pipes `|`, leading references `&`, or low-entropy unquoted identifiers/types like `pub worker_secret: Option<String>`). Quoted string literals and high-entropy unquoted tokens remain masked.

Dedicated proxy-token rules (`isLikelyRealProxyToken`) skip those same placeholder substrings plus literal `none`, `disabled`, `null`, and `unset`.

As a result, AWS's official documentation example key `AKIAIOSFODNN7EXAMPLE` is **intentionally not masked** (because it contains `EXAMPLE`), while non-example AWS access keys matching `(?:AKIA|ASIA)[0-9A-Z]{16}` and real-looking keys such as `ghp_...` or `sk-proj-...` are masked normally.

---

## Contract Quarantine & Cross-Carrier Posture (RFC-0010)

Gemini Harness applies deterministic, zero-LLM contract pinning and provenance tagging across extension, skill, guidance, and hook carriers. It does **not** include LLM scanners, Tool-Guard planners, or MCP-exposed contract approval.

- **First-seen policy (`quarantine.PolicyPending`):** Default store behavior auto-baselines newly discovered contracts so existing workspaces work out of the box. For untrusted repositories, callers can opt into `quarantine.PolicyPending` (`"pending"`) so unseen contracts start quarantined until explicitly approved via host CLI `gemini-harness quarantine approve`.
- **`piext` unsandboxed boundary (`sandboxed: false`):** Even when `execution_mode = "sandbox"`, Node/Bun Pi extension sidecars run unsandboxed on the host. `rpc_permissions` gate only extension-to-harness RPC callbacks — they do **not** restrict OS-level filesystem, network, or subprocess access.
- **Opt-in guidance and hook pins:** `quarantine.KindGuidance` (`"guidance"`) and `quarantine.KindHook` (`"hook"`) provide deterministic snapshot helpers (`workflow.BuildGuidanceSnapshot`, `workflow.EvaluateGuidanceContract`, `workflow.EvaluateWorkspaceGuidance`, `hooks.BuildContractSnapshot`) without changing default guidance or hook loading.
- **Quarantined skill redaction:** `listSkills` replaces quarantined skill `Description` with `"[redacted: quarantined]"`, clears `Frontmatter`, and excludes quarantined descriptions from search `query` matching.
- **Handler file hashing & package provenance:** Pi tool and command contract snapshots include symlink-safe SHA-256 hashes of `.js`/`.mjs`/`.cjs`/`.ts`/`.mts`/`.cts` handler files (`1 MiB`/file, `8 MiB`/extension, `128` files, depth `4`, `512` directory entries) via `quarantine.HashExtensionFiles` / `HashExtensionFilesInDir`. Installed packages record resolved `commit_sha` (Git) or `integrity` (npm) in `.pi/packages/.manifest.json`.
- **Deterministic carrier provenance:** Outputs carry explicit `carrier` and `untrusted_source` metadata without altering text via LLM framing: `NestedGuidanceDocument` (`"guidance"`, non-root documents untrusted), `SkillDetail` (`"skill"`, `user`/`package` scopes untrusted), `piext.ToolResultEnvelope` / `CallToolEnvelope` (`"pi_extension"`, always untrusted), and `contextmode.CarrierMetadataKey` / `EntryCarrier`.
- **Co-activation inspection (read-only):** Run `gemini-harness quarantine coactivation [--json] [--audit-log PATH]` to summarize verified carrier counts and co-activation pairs per scope from `tool-audit.jsonl` (see [CLI Reference](cli-reference.md#contract-quarantine-commands-quarantine)).

---

## Workspace On-Disk State Layout

`internal/safefs` and `internal/hostpath` protect `.harness/` from direct agent file edits or reads:

| Path | Mode | Purpose |
| :--- | :--- | :--- |
| `<workspace>/.harness/config.toml` | `0600` | Workspace configuration (40 canonical keys). |
| `<workspace>/.harness/hooks.toml` | `0600` | Optional declarative edit/commit hooks. |
| `<workspace>/.harness/go-app/` | `0700` | Runtime audit directory containing `tool-audit.jsonl` (`0600`, CRC32C-framed JSONL with `resp_bytes` and torn-tail recovery). |
| `<workspace>/.harness/private/` | `0700` | Private state root: `go-oauth/` (credentials and grants), `jobs-go/` (`admission.epoch`, job records, logs), `contextmode/`, `artifacts/`, `receipts/`, `routing/`, `semantic/`, `checkpoints/`. |
| `<workspace>/.harness/private/contract-pins.json` | `0600` | SHA-256 extension and skill contract pins (`RFC-0010`). |
| `<workspace>/.harness/private/teamboard/` | `0700` | Local in-process Team Board JSON state and member token hashes. |
| `<workspace>/.harness/private/teamboard-profiles.json` | `0600` | Named remote Team Board credential profiles (`url`, `token`, `board`, `role`). |
