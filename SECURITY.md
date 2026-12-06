# Security policy

## Report a vulnerability

Send the affected components, reproduction steps, and observed impact privately through GitHub Security Advisories or directly to a maintainer. Remove credentials and unrelated private data from the report. [Repository security page](https://github.com/LazyGreed/gemini-harness/security)

## Workspace and compute

> [!WARNING]
> Linked clients can read or modify files and execute commands within their permitted workspace. Use a dedicated trusted workspace. Keep secrets, sensitive host submounts, and aliases to private data outside it. Clients linked to the same workspace share its authority. [Gemini custom app risks](https://support.google.com/gemini/answer/17209137)

### Files and processes

- Structured file operations stay within the workspace and exclude `.harness` and `.git`. Shell calls can modify project files in their mounted workspace.
- Compute starts only in Bubblewrap. It clears the environment and masks harness state and existing Git metadata, including linked-worktree `.git` files. Host binaries and libraries may be visible read-only. GPU passthrough exposes host device and driver interfaces when enabled.
- Compute uses an isolated network namespace by default. Workspace configuration `allow_network = true` gives all new compute commands the host network namespace for IPv4 and IPv6, including localhost and LAN services. Changes take effect on server restart. Detached jobs already running keep their launch namespace. Host resolver and hosts files are mounted read-only in that mode. The socket policy continues to block new Unix sockets and `io_uring`.
- `project_manage/upsert` with `repo_url` uses host Git for anonymous HTTPS clones from `github.com`. The clone uses an isolated Git environment with redirects, proxies, credential helpers, prompts, hooks, and submodule recursion disabled. It stages the checkout under protected workflow state and records its Git metadata path in the persistent sandbox mask inventory before publishing it without replacing an existing path. Full-workspace sandboxes mask Git metadata at startup. The harness rejects URL imports while a full-workspace shell or code call is active, a detached job is queued, starting, or running, or job tracking cannot confirm the workspace is idle. While an import is in progress, the harness rejects new full-workspace shell, code, and job starts.
- The sandbox relies on the host kernel and a trusted operator. Use separate workspaces for mutually untrusted users. Workflow commands can write within the selected checkout. Write globs audit observable changed paths after a worker exits and validate commits during mechanical verification. The checkout mount determines what workers can write while commands run.
- A trusted operator reviews and commits worker patches on the host. Build from trusted source. If connected clients can write to the checkout, review their changes before building again. Keep the install directory writable only by the operator: `gemini-harness update` replaces the running executable in place after checking it against the release `SHA256SUMS`, and refuses a target or directory writable by group or other. [Execution boundaries](docs/architecture.md#execution-boundaries)

### Resource limits

User systemd scopes apply configured memory, CPU, and task limits when available. The `prlimit` fallback still runs Bubblewrap and caps address space. CPU and task caps depend on the scope. Set `require_aggregate_limits = true` to refuse compute when user scopes are unavailable. The operator manages disk capacity for job output and evidence. [Configuration reference](config.example.toml)

### Isolated desktop

The browser runs in a separate Bubblewrap mount and network namespace with its own profile and driver socket. Chromium's own sandbox runs disabled inside that namespace. The browser has no external egress. The fixture listener serves `.harness/private/desktop-fixtures/` through a read-only mount. Stage only files intended for that session. Keep personal profiles and accounts outside the desktop. The operator supplies the executable through a protected workspace override or an absolute installation on `PATH` outside the workspace. The harness checks directory ownership and write permissions, copies the selected binary to private state, and runs it inside Bubblewrap. [Desktop setup](docs/gemini-setup.md#desktop-dependencies)

## Credentials and exposure

### Protect operator credentials

Keep `.harness/private/` owned by the operator with mode `0700`. It holds the Go OAuth store and any Cloudflare Tunnel credentials. The grant store uses SHA-256 digests for issued access and refresh tokens and authorization codes. The private operator credentials file stores plaintext values for retrieval, including the passphrase and local Bearer. Passphrase validation uses PBKDF2-HMAC-SHA-256. Protect both files and their backups. Reveal credentials only in a private terminal.

OAuth authorization-code grants use PKCE S256 and registered redirects. The gateway checks Host and Origin. The operator Bearer is accepted only on loopback requests. Registration, authorization, and consent use the direct TCP peer for per-address limits by default. Clients behind the same local proxy share that address.

### Limit public exposure

For private use, set `host = "127.0.0.1"`, inspect `GEMINI_HARNESS_HOST`, and launch with `gemini-harness start --local-only` to skip `cloudflared`. With a tunnel, keep the same loopback bind and forward only the MCP origin through the operator's named HTTPS tunnel. The dashboard stays off the tunnel. [Tunnel setup](docs/gemini-setup.md#create-or-reuse-a-named-tunnel)

`trust_cloudflare` defaults to `false`. Enable it only when your tunnel is the sole remote route to the listener and other local processes with access are trusted. The app requires a loopback bind and a nonlocal HTTPS `public_url`. For per-address limits on `/register`, `/authorize`, and `/oauth/consent`, the gateway accepts the visitor IP from a loopback peer with a Host matching that HTTPS authority. It requires exactly one of each header below.

| Header | Required value |
| --- | --- |
| `X-Forwarded-Proto` | `https` |
| `CF-Ray` | 16 hex digits, a hyphen, and three uppercase letters |
| `CF-Connecting-IP` | Nonprivate global unicast IP without a zone |

If any check fails, the gateway uses the direct TCP peer. Limit local access because local senders can supply those headers.

## Stop access and active work

> [!CAUTION]
> Stopping the supervisor closes the gateway and tunnel it launched. Detached jobs have a separate lifecycle. Check each job by ID before treating shutdown as complete.

The loopback dashboard lets the operator latch an emergency stop and request cancellation. A normal restart leaves job admission paused after a latched stop. Once jobs have settled, use the local `gemini-harness serve --reset-job-stop` procedure to resume admission. [Resume job admission](docs/gemini-setup.md#resume-job-admission)
