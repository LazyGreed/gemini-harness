# CLI Reference

`gemini-harness` is a single static Linux binary (`amd64` and `arm64`). Every runtime mode, diagnostic check, multi-user hub, and Team Board server is invoked through subcommands on this binary.

## Global Invocation and Precedence

```sh
gemini-harness [--workspace-root DIR] [--config FILE] [--version] <command> [flags]
```

| Global Flag | Type | Default | Behavior |
| :--- | :--- | :--- | :--- |
| `--workspace-root` | string | Auto-detected | Overrides workspace root. Must appear **before** `<command>`. |
| `--config` | string | `<workspace>/.harness/config.toml` | Explicit TOML config file path. Must appear **before** `<command>`. |
| `--version` | bool | `false` | Prints `gemini-harness vX.Y.Z` (with optional commit hash) and exits `0`. |

### Workspace Resolution Order

When `--workspace-root` is omitted, `internal/config` resolves the workspace in this order:

1. `GEMINI_HARNESS_WORKSPACE_ROOT` environment variable.
2. Nearest ancestor directory from `$PWD` containing `.harness/config.toml`.
3. Nearest ancestor directory from `$PWD` containing `.git`.
4. Current working directory (`$PWD`).

### Exit Codes

| Code | Meaning |
| :--- | :--- |
| `0` | Success or `--help` printed. |
| `1` | Runtime, I/O, network, or validation error. |
| `2` | CLI syntax, unknown command/subcommand, or invalid flag usage. |

---

## Core Lifecycle Commands

### `init`

Initializes `<workspace>/.harness/config.toml` and creates `.harness/go-app` (`0700`). Preserves an existing config file unless `--overwrite-config` is passed.

```sh
gemini-harness [--workspace-root DIR] init [--overwrite-config]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--overwrite-config` | bool | `false` | Replace an existing `.harness/config.toml` with a freshly rendered default config. |

Example (local-only initialization):

```sh
mkdir -p -m 700 "$HOME/gemini-workspace"
GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 \
  gemini-harness --workspace-root "$HOME/gemini-workspace" init
```

---

### `serve`

Runs the MCP Streamable HTTP gateway (`GET`/`POST`/`DELETE /mcp`, OAuth 2.1 + PKCE) and the loopback Control Center dashboard directly in the foreground.

```sh
gemini-harness [--workspace-root DIR] [--config FILE] serve [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--host` | string | from config (`127.0.0.1`) | TCP bind host for the MCP gateway. |
| `--port` | int | from config (`8765`) | TCP bind port for the MCP gateway. |
| `--dashboard-port` | int | from config (`8766`) | Loopback Control Center port (`127.0.0.1`). Pass `0` to pick an ephemeral free port. |
| `--no-desktop` | bool | `false` | Disable isolated desktop (`desktop_manage`) operations regardless of config. |
| `--no-auth` | bool | `false` | Unsupported; returns exit code `2` (OAuth cannot be disabled in the native gateway). |
| `--log-level` | string | `info` | Startup log verbosity: `debug`, `info`, `warning`, `error`, `critical`. |
| `--ready-fd` | int | `-1` | Inherited FIFO pipe file descriptor (`>= 3`) used by `start` to detect startup readiness. |
| `--reset-job-stop` | bool | `false` | Clear a persisted Emergency Stop latch on startup so new background jobs can be admitted. |
| `--unix-socket` | string | `""` | Listen for MCP requests on a Unix domain socket (`0660`; parent directory created `0750`) instead of TCP (used by `hub` workers). |
| `--trusted-proxy` | bool | `false` | Trust `X-Harness-Principal` from a verified local Unix-socket hub (`ConnContext`) or matching `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN` (`X-Harness-Proxy-Token`). Requires `--unix-socket` or `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN`. Token-only TCP mode requires a loopback bind host (non-loopback exits `2`). Requires single `X-Harness-Proxy-Token` (when configured) and `X-Harness-Principal` headers, compares SHA-256 token digests in constant time, and enforces the `Host` allowlist on all `/mcp` methods including `OPTIONS` CORS preflight (`403 Forbidden` on spoofed `Host`). State-file `Lstat` runs only after auth (skipped for `--trusted-proxy` and `"operator"`). When both `--unix-socket` and token are set, the token is strictly required (`401 Unauthorized` without a single matching header; no Unix-socket fallback). **Breaking change (v0.5.3):** Enabled tokens must be `>= 32` ASCII bytes in `[A-Za-z0-9_-]` (`openssl rand -hex 32` or `openssl rand -base64 32 | tr '+/' '-_' | tr -d '='`); short, dotted, and custom tokens with `. , ; \` { } ] ) ( [ < > |`, quotes, or whitespace are rejected across `config.Load`, `config.LoadWithProvenance`, `cli`, `hub`, and `gateway`. Env-only (`toml:"-"`), restart-required, never persisted, disabled when unset or `""`. Outbound masking covers JSON-quoted keys, `4+`-char explicit env/header names (all-digit, dotted, quoted delimiters), and Go-map `[...]`. |

Signals:
- `SIGINT` / `SIGTERM`: Graceful HTTP shutdown and process-group cleanup.
- `SIGHUP`: Hot-reloads all 7 live-reloadable policy flags (`allow_browser_cdp`, `allow_git`, `allow_gpu`, `allow_machine_route`, `allow_network`, `cdp_url`, `enable_secret_masking`) from `.harness/config.toml`. `execution_mode` (`RFC-0008`) and `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN` are strictly restart-required.

---

### `start`

Supervises `gemini-harness serve` alongside an optional HTTPS tunnel or Tailscale exposure.

```sh
gemini-harness [--workspace-root DIR] [--config FILE] start [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--local-only` | bool | `false` | Run only `serve` without any tunnel (default when no exposure flag is set). |
| `--tunnel` | bool | `false` | Launch `cloudflared` alongside `serve` using existing Cloudflare Tunnel config. |
| `--tailscale` | bool | `false` | Expose the gateway over private Tailscale Serve HTTPS (tailnet-only). |
| `--tailscale-funnel` | bool | `false` | Expose the gateway publicly over Tailscale Funnel HTTPS (for Gemini Web). |
| `--harness-binary` | string | current executable | Explicit `gemini-harness` binary path to supervise. |
| `--workspace-root` | string | global flag | Workspace directory override. |
| `--config` | string | global flag | TOML configuration file override. |

---

### `stdio`

Serves the MCP server over newline-delimited JSON-RPC 2.0 on `stdin`/`stdout` for local CLI, desktop, and IDE clients (`RFC-0009`). All diagnostics and startup logs are written strictly to `stderr` so `stdout` carries only JSON-RPC frames.

```sh
gemini-harness [--workspace-root DIR] [--config FILE] stdio [--direct | --connect URL]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--direct` | bool | `false` | Run the harness in-process as authenticated principal `"operator"` with zero listening network ports (enforces default `execution_mode = "sandbox"` per `RFC-0008`). |
| `--connect` | string | `""` | Proxy `stdin`/`stdout` JSON-RPC frames to an already-running loopback `/mcp` endpoint (e.g. `http://127.0.0.1:8765/mcp`) using `GEMINI_HARNESS_BEARER_TOKEN` or `.harness/private/credentials.json`. Validated via `internal/netguard` loopback/SSRF checks. |

Behavior when neither `--direct` nor `--connect` is passed:
1. Checks `.harness/private/credentials.json` and probes the local daemon's `/healthz` endpoint on loopback.
2. If a healthy local daemon is running, proxies to it so multiple local clients share one daemon, Control Center (`:8766`), background jobs, and Team Board (`RFC-0007`).
3. Otherwise falls back automatically to `--direct` in-process mode.

---

### `doctor`

Runs read-only health checks against the workspace, running MCP gateway, dashboard, optional public HTTPS endpoint, desktop driver, or Pi extensions.

```sh
gemini-harness [--workspace-root DIR] doctor [--public] [--no-desktop] [--pi]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--public` | bool | `false` | Probe `public_url` over HTTPS without sending credentials. |
| `--no-desktop` | bool | `false` | Skip isolated desktop availability checks. |
| `--pi` | bool | `false` | Run Pi extension and package compatibility pre-flight checks (`VerifyPackageCompat`). |

---

### `auth show`

Displays local OAuth client metadata and (with `--reveal`) the loopback `operator_bearer_token` for connecting local MCP clients.

```sh
gemini-harness [--workspace-root DIR] auth show [--reveal]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--reveal` | bool | `false` | Print raw operator secrets. Keep output out of logs, chat, and shell history. |

If `--workspace-root`, `--config`, and `GEMINI_HARNESS_WORKSPACE_ROOT` are all unset and `$PWD` has no credentials, `auth show` automatically checks `$HOME/gemini-workspace`.

---

### `update`

Downloads the latest Linux release from GitHub Releases, verifies SHA-256 integrity, and atomically replaces the running executable without restarting active services.

```sh
gemini-harness update
```

Current execution pipeline:
1. Validates that the running executable is a regular file (not a symlink) owned by the current user, and that neither the file nor any ancestor directory is group-writable (outside a single-user private group) or world-writable.
2. Downloads `SHA256SUMS` (`<= 1 MiB`) over HTTPS.
3. Computes the local executable's SHA-256 **before** downloading any binary. If it matches `SHA256SUMS`, prints `already up to date` and exits immediately.
4. Prefers `gemini-harness_linux_<arch>.gz` when listed in `SHA256SUMS` (verifying both compressed and decompressed digests under a `256 MiB` limit), falling back to raw `gemini-harness_linux_<arch>`.
5. Uses 4-way parallel HTTP `Range` downloads (`206 Partial Content`) when the server advertises `Accept-Ranges: bytes` and payload size is `>= 2 MiB`, with single-stream HTTPS fallback and a 5-minute timeout.
6. Writes the verified binary to a temporary sibling file and atomically renames it into place (`safefs.WriteFileAtomic`).

---

### `version`

Prints the binary version string.

```sh
gemini-harness version
```

---

## Client Configuration Commands (`client`)

Generates, applies, and validates MCP client configurations across all supported remote web and local CLI/IDE clients (`RFC-0009`). See [docs/client-setup.md](client-setup.md) for copy-paste recipes.

```sh
gemini-harness [--workspace-root DIR] client list [--json]
gemini-harness [--workspace-root DIR] client print <target> [--transport stdio|http] [--scope user|project] [--url URL] [--json]
gemini-harness [--workspace-root DIR] client setup <target> [--transport stdio|http] [--scope user|project] [--url URL] [--dry-run] [--json]
gemini-harness [--workspace-root DIR] client check <target> [--transport stdio|http] [--scope user|project] [--url URL] [--json]
```

Supported `<target>` values: `claude-web`, `claude-code`, `claude-desktop`, `antigravity`, `codex`, `pi`, `gemini-cli`, `cursor`, `windsurf`, `vscode`, `chatgpt`.

| Subcommand | Mode | Description |
| :--- | :--- | :--- |
| `list` | Read-only | Lists all supported client targets, default transports, and config paths. Creates zero `.harness/` files. |
| `print` | Read-only | Prints the exact JSON/TOML snippet or CLI setup command for `<target>`. Creates zero `.harness/` files. |
| `setup` | Write (atomic) | Atomically merges the `gemini-harness` MCP entry into the client's JSON/TOML config file via `internal/safefs`. Supports `--dry-run`. |
| `check` | Read-only | Validates local client config syntax and (when `--url` is provided or configured) probes `/mcp` and `/.well-known/oauth-authorization-server` reachability. Creates zero `.harness/` files. |

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--transport` | string | Target default (`stdio` for local, `http` for web) | Transport to render/configure: `stdio` or `http`. |
| `--scope` | string | `user` | Configuration scope: `user` (home config) or `project` (repo-local config). |
| `--url` | string | `http://127.0.0.1:8765/mcp` (or `public_url` for web targets) | MCP endpoint URL for `http` transport or `check`. |
| `--dry-run` | bool | `false` | For `setup`: show planned config path and merged diff without writing to disk. |
| `--json` | bool | `false` | Emit machine-readable JSON output. |

Security & read-only invariants (`RFC-0001` Invariant #3, `RFC-0009`):
- `client list`, `client print`, and `client check` MUST NOT create `.harness/` directories or files.
- `client print` and `client setup` NEVER write raw `operator_bearer_token` secrets into project-scoped configs (`--scope project`); project configs use `stdio` or environment-variable references (`GEMINI_HARNESS_BEARER_TOKEN`).

---

## Contract Quarantine Commands (`quarantine`)

Inspects, diffs, and approves SHA-256 pinned contracts for Pi extensions (`pi_tool`, `pi_command`) and discovered skills (`skill`) stored in `.harness/private/contract-pins.json` (`0600`) per [`RFC-0010`](rfcs/RFC-0010-extension-and-skill-contract-quarantine.md). Contract approval is restricted strictly to this host CLI and is never exposed over MCP.

```sh
gemini-harness [--workspace-root DIR] [--config FILE] quarantine list [--kind pi_tool|pi_command|skill] [--all] [--json] [--store PATH]
gemini-harness [--workspace-root DIR] [--config FILE] quarantine diff [--json] [--store PATH] (--kind KIND --key KEY | <kind> <key>)
gemini-harness [--workspace-root DIR] [--config FILE] quarantine approve [--json] [--store PATH] (--kind KIND --key KEY | <kind> <key> | --all [--kind KIND])
gemini-harness [--workspace-root DIR] [--config FILE] quarantine coactivation [--json] [--audit-log PATH]
```

| Subcommand | Mode | Description |
| :--- | :--- | :--- |
| `list` | Read-only | Lists quarantined contracts (or all pinned contracts with `--all`). |
| `diff` | Read-only | Prints field-level diffs between the approved and current contract snapshots. |
| `approve` | Write (atomic) | Approves a single contract (`--kind`/`--key` or positional `<kind> <key>`) or all pending/changed contracts (`--all`, optionally scoped by `--kind`). |
| `coactivation` | Read-only | Summarizes verified carrier counts and co-activation pairs per scope from `tool-audit.jsonl` (zero writes; skips malformed lines and counts them in `skipped_malformed`). |

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--kind` | string | `""` | Contract kind (CLI usage lists `pi_tool`, `pi_command`, `skill`; `quarantine.ContractKind.Valid` also accepts opt-in `guidance` and `hook`). |
| `--key` | string | `""` | Contract key (required for `diff`, and for `approve` without `--all`). |
| `--all` | bool | `false` | For `list`: include approved contracts. For `approve`: approve all quarantined contracts (cannot combine with `--key`). |
| `--store` | string | `<workspace>/.harness/private/contract-pins.json` | Optional custom pin store path. |
| `--audit-log` | string | `<state_dir>/tool-audit.jsonl` | For `coactivation`: optional override path for the audit log to inspect. |
| `--json` | bool | `false` | Emit machine-readable JSON output. |

See [Contract Quarantine & Cross-Carrier Posture](configuration.md#contract-quarantine--cross-carrier-posture-rfc-0010) for `PolicyPending` opt-in, handler file hashing, redacted skill listings, `piext` unsandboxed boundaries, and carrier provenance framing.

---

## Team Board Commands (`teamboard`)

Manages the standalone Team Board HTTP API server, standalone remote Web UI viewer, local credential profiles, and board member bearer tokens.

```sh
gemini-harness [--workspace-root DIR] teamboard <serve|ui|profile|member> [flags]
```

### `teamboard serve`

Starts a standalone Team Board HTTP API server (`/healthz` and `/v1/teamboard/call`) and an optional local Web UI server.

```sh
gemini-harness [--workspace-root DIR] teamboard serve [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--listen` | string | `127.0.0.1:8767` | Listen address for the Team Board HTTP API. |
| `--ui-listen` | string | `""` (disabled) | Optional separate listen address for the Team Board Web UI (e.g. `127.0.0.1:8768`). |
| `--ui-allow-non-loopback` | bool | `false` | Allow binding `--ui-listen` to a non-loopback address (requires `--ui-auth-token` or `TEAMBOARD_UI_AUTH_TOKEN`). |
| `--ui-auth-token` | string | `""` (`$TEAMBOARD_UI_AUTH_TOKEN`) | Bearer/Basic operator auth token required when `--ui-allow-non-loopback` is enabled. |
| `--data-dir` | string | `<workspace>/.harness/private/teamboard` | Data directory for board JSON state and member hashes. |
| `--max-messages` | int | `500` | Maximum retained messages per board. |
| `--default-lease-sec` | int | `600` | Default TTL in seconds for exclusive scope claims. |

Warning: Do not point both `gemini-harness serve` (with `enable_team_board = true`) and a standalone `teamboard serve` process at the exact same `--data-dir` while writing to both. Each process caches board state in memory. Use a separate `--data-dir` for standalone servers.

---

### `teamboard ui`

Starts a standalone loopback browser viewer/composer connected to one or more remote Team Board servers using saved credential profiles.

```sh
gemini-harness [--workspace-root DIR] teamboard ui [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--listen` | string | `127.0.0.1:8768` | Listen address for the browser UI. |
| `--profile` | string | `""` | Default credential profile name to select on load. |
| `--board` | string | `""` | Default board name overriding the profile's saved board. |
| `--profiles-file` | string | `<workspace>/.harness/private/teamboard-profiles.json` | Optional isolated profiles JSON path (for example `~/.config/gemini-harness/human-profiles.json`). |
| `--writable` | bool | `false` | Enable the chat composer even for `viewer` profiles. Profiles with `--role human` enable the composer automatically. |
| `--handle` | string | `Human` | Default display handle when posting as a human from the UI. |
| `--poll-sec` | int | `3` | Remote refresh interval in seconds (`>= 1`). |
| `--allow-non-loopback` | bool | `false` | Allow binding `--listen` to a non-loopback address (requires `--auth-token` or `TEAMBOARD_UI_AUTH_TOKEN`). |
| `--auth-token` | string | `""` (`$TEAMBOARD_UI_AUTH_TOKEN`) | Bearer/Basic operator auth token required when `--allow-non-loopback` is enabled. |

---

### `teamboard profile`

Stores, lists, or deletes named remote credential profiles (`0600` JSON file) so agents reference a profile name instead of pasting raw bearer tokens in chat.

```sh
gemini-harness [--workspace-root DIR] teamboard profile set <name> --url URL --token TOKEN [--board BOARD] [--role viewer|human] [--profiles-file PATH]
gemini-harness [--workspace-root DIR] teamboard profile list [--profiles-file PATH]
gemini-harness [--workspace-root DIR] teamboard profile delete <name> [--profiles-file PATH]
```

| Subcommand | Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `set` | `--url` | string | required | Remote Team Board base URL (`https://...` or loopback `http://127.0.0.1:8767`). |
| `set` | `--token` | string | required | Bearer token (`tb_...`) issued by `teamboard member add`. |
| `set` | `--board` | string | `""` | Optional default board name for this profile. |
| `set` | `--role` | string | `""` | Optional UI role: `viewer` (read-only) or `human` (composer enabled). |
| `set`/`list`/`delete` | `--profiles-file` | string | `<workspace>/.harness/private/teamboard-profiles.json` | Custom profiles JSON path. |

---

### `teamboard member`

Issues or revokes per-member bearer tokens (`tb_<64 hex chars>`) on a Team Board server's data directory. Tokens are hashed on disk; the raw token is printed once at creation.

```sh
gemini-harness [--workspace-root DIR] teamboard member add <board> <principal> [--label LABEL] [--data-dir DIR]
gemini-harness [--workspace-root DIR] teamboard member revoke <board> <target> [--data-dir DIR]
```

| Subcommand | Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `add` | `--label` | string | `""` | Optional human-readable label for UI display. |
| `add`/`revoke` | `--data-dir` | string | `<workspace>/.harness/private/teamboard` | Target Team Board data directory. |

---

## Multi-User Hub Commands (`install-system`, `hub`)

See [docs/multi-user-hub.md](multi-user-hub.md) for the full operational runbook.

### `install-system`

Generates systemd unit files and `/etc/gemini-harness/hub.toml` for single-port multi-user hosting with per-user OS isolation.

```sh
sudo gemini-harness install-system [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--prefix` | string | `/` | Root filesystem prefix for generated files (useful for staging or tests). |
| `--listen` | string | `127.0.0.1:8765` | Hub bind address. |
| `--public-url` | string | `https://mcp.example.com` | Public HTTPS origin exposed via Tailscale Funnel or reverse proxy. |
| `--allow-users` | string | `""` | Comma-separated Linux usernames permitted to connect. |
| `--dry-run` | bool | `false` | Print planned file paths without writing to disk. |

---

### `hub`

Runs the multi-user reverse-proxy hub or manages per-user tokens.

```sh
gemini-harness hub [--config /etc/gemini-harness/hub.toml]
gemini-harness hub add-user [--config /etc/gemini-harness/hub.toml] <username>
gemini-harness hub rotate-token [--config /etc/gemini-harness/hub.toml] <username>
gemini-harness hub revoke-user [--config /etc/gemini-harness/hub.toml] <username>
```

`hub` reads `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN` as an env-only (`toml:"-"`), restart-required secret validated by `internal/proxyauth.ValidateTrustedProxyToken` (unset or `""` disables token mode; enabled tokens must be `>= 32` ASCII bytes in `[A-Za-z0-9_-]`, e.g. `openssl rand -hex 32` or `openssl rand -base64 32 | tr '+/' '-_' | tr -d '='`; never persisted in `hub.toml`). It does not spawn workers directly or forward environment variables across `systemctl start|stop`; see [docs/multi-user-hub.md](multi-user-hub.md) for breaking-change details, systemd `EnvironmentFile=`, and shared-secret caveats.

---

## Operations, Desktop, and Benchmark Commands

### `install`

Installs a local prebuilt binary (with optional SHA-256 check) or builds from a local Go source checkout.

```sh
gemini-harness install [--source-root DIR] [--package FILE] [--sha256 HEX] [--workspace-root DIR] [--config FILE]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--source-root` | string | `""` | Local Go source checkout directory to build from. |
| `--package` | string | `""` | Path to a prebuilt `gemini-harness` executable. |
| `--sha256` | string | `""` | Expected hex SHA-256 digest of `--package`. |

---

### `desktop`

Manages the optional isolated Xvfb/CUA desktop session.

```sh
gemini-harness [--workspace-root DIR] desktop <status|start|stop|restart|launch-browser> [--url URL]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--url` | string | `about:blank` | Target URL when running `desktop launch-browser`. |

---

### `bench`

Runs local MCP latency, payload-size, and concurrency benchmarks against a running harness. See [docs/bench.md](bench.md) for methodology.

```sh
gemini-harness bench --url http://127.0.0.1:8765/mcp [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--url` | string | required | Local MCP endpoint URL. |
| `--token-file` | string | `""` | Private regular file containing only the bearer token (alternative to `GEMINI_HARNESS_BENCH_TOKEN`). |
| `--profile` | string | `auto` | Tool profile: `auto`, `direct`, `compact`, `agy`. |
| `--agy-workspace` | string | `""` | Absolute server-side fixture directory for the `agy` read alias. |
| `--fixture-dir` | string | `""` | Local workspace directory for temporary `.bench_fixture/` files (auto-cleaned on exit). |
| `--iterations` | int | `10` | Samples per operation per concurrency level. |
| `--concurrency` | int | `4` | Worker count for concurrent pass (`1` runs sequential only). |
| `--timeout` | duration | `5s` | Per-HTTP-request timeout including response parsing. |
| `--shell` | bool | `false` | Include a fixed short foreground shell command. |
| `--jobs` | bool | `false` | Include a fixed short detached background job with completion polling. |
| `--poll-attempts` | int | `40` | Maximum job status requests per sample. |
| `--poll-interval` | duration | `25ms` | Delay between job status requests. |
| `--pid` | int | `0` | Local server PID for before/after Linux `/proc` memory/FD snapshots. |

---

### `audit-stats`

Summarizes `<state_dir>/tool-audit.jsonl.1` and `<state_dir>/tool-audit.jsonl` deterministically with zero LLM inference and zero side effects.

```sh
gemini-harness [--workspace-root DIR] [--config FILE] audit-stats [--json] [--audit-log PATH]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--audit-log` | string | `<state_dir>/tool-audit.jsonl` | Optional audit log path override (reads `<path>.1` and `<path>` when present). |
| `--json` | bool | `false` | Emit machine-readable JSON output. |

Behavior:
- Strictly read-only; creates zero directories or files when the audit log is missing.
- Opens each file with `O_RDONLY|O_NOFOLLOW|O_NONBLOCK`, rejecting symlinks, non-regular files, and permissions other than `0600`.
- Validates entries with `audit.VerifyLine` under a `1 MiB` line cap and counts invalid entries in `skipped_malformed`.
- Reports total calls, errors, `resp_bytes`, optional `tokens`, p50/p95/max latency (`ms`), UTC window bounds, sorted per-op breakdown (`ops[]`), and `carrier_summary` via `audit.SummarizeCoactivation`.
