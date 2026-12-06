# Security policy

A connected app can read and change files and run commands in the folder you share. Use a dedicated workspace, review tool confirmations, and leave your personal files and credentials elsewhere. If several clients use the same workspace, they share its access to files. [Google custom app risks](https://support.google.com/gemini/answer/17209137)

[Workspace access](#workspace-and-compute) · [Credentials and tunnel exposure](#credentials-and-exposure) · [Emergency stop](#stop-access-and-active-work)

## Report a vulnerability

Report it privately through GitHub Security Advisories or directly to a maintainer. Include the affected components, steps to reproduce the problem, and the impact you observed. Remove credentials and unrelated private data. [Repository security page](https://github.com/LazyGreed/gemini-harness/security)

## Workspace and compute

### Files and processes

- Share only files you want the app to use. Keep secrets, mounts that expose sensitive folders on the Linux host, and aliases to private data outside the workspace. Give mutually untrusted users separate workspaces.
- File tools stay inside the workspace and exclude `.harness` and `.git`. Shell commands can change project files in their mounted workspace. They always run in Bubblewrap, a Linux sandbox that clears the environment and hides harness state and existing Git metadata, including linked-worktree `.git` files. Host binaries and libraries may be visible read-only. GPU passthrough exposes host device and driver interfaces when enabled.
- For workflow commands, the selected checkout is the writable folder. Write globs audit changed paths after the worker exits and validate commits during verification. The operator inspects and commits patches on the host. Review any changes from connected clients before building from a shared source checkout. [Execution boundaries](docs/architecture.md#execution-boundaries)

### Network access for commands

In v0.1.3 and later, one workspace setting controls networking for shell commands, code runs, background jobs, and workflow checks. Access to the host IP network is off by default. Setting `allow_network = true` gives new compute commands IPv4 and IPv6 access to the host network, including localhost and local network services. Restart to apply a change. Jobs already running keep the network namespace they started with. In network-enabled mode the host resolver and hosts files are mounted read-only. The socket policy continues to block new Unix sockets and `io_uring`. [Change the workspace network setting](docs/gemini-setup.md#workspace-network-access)

### Public GitHub imports

In v0.1.3 and later, the harness can use host Git to clone a public repository from `github.com` over HTTPS while workspace commands stay offline. It clones anonymously in an isolated Git environment with redirects, proxies, credential helpers, prompts, hooks, and submodule recursion disabled.

The harness stages the clone under protected workflow state. Before publishing it to an unused path, it saves the Git metadata location so full-workspace sandboxes can hide it on launch. Imports require the full workspace to be idle. An active shell or code call, any queued, starting, or running job, or an unavailable job tracker blocks the import. The harness also blocks new full-workspace commands and job starts while an import is in progress. [Register a public GitHub project](docs/gemini-setup.md#register-a-public-github-project)

### Resource limits

User systemd scopes apply memory, CPU, and task limits when available. The `prlimit` fallback keeps Bubblewrap and caps address space. CPU and task caps depend on the scope. Set `require_aggregate_limits = true` to refuse compute if the host lacks user scopes. The operator manages disk capacity for job output and evidence. [Configuration reference](config.example.toml)

### Isolated desktop

The optional browser has its own profile and driver socket and runs in a separate Bubblewrap mount and network namespace. Chromium's own sandbox is disabled inside it. External sites are unreachable. The browser can read files staged in `.harness/private/desktop-fixtures/`. Stage only files for that session and keep personal accounts and browser profiles out of it.

Supply Cua Driver through a protected workspace override or a protected absolute install on `PATH` outside the workspace. The harness checks directory ownership and write permissions, copies the selected executable to private state, and runs it inside Bubblewrap. [Desktop setup](docs/gemini-setup.md#desktop-dependencies)

## Credentials and exposure

### Protect operator credentials

Keep `.harness/private/` owned by the operator with permissions `0700` (only the owner has access). It holds the OAuth store and any local Cloudflare Tunnel credentials. The operator credentials file contains the passphrase and the local Bearer token in plain text. Protect that file and its backups. Reveal credentials only in a private terminal and enter the passphrase only on the harness approval page. [Connect Gemini](docs/gemini-setup.md#link-the-custom-app)

OAuth uses authorization-code grants with PKCE S256 and registered redirects. The grant store keeps SHA-256 digests of issued access and refresh tokens and authorization codes. Passphrase validation uses PBKDF2-HMAC-SHA-256. The gateway checks Host and Origin and accepts the operator Bearer only on loopback requests. Registration, authorization, and consent rate limits use the direct TCP peer by default. Clients behind the same local proxy share that address.

Keep the install directory writable only by the operator. `gemini-harness update` checks the release `SHA256SUMS` and replaces the executable in place. It refuses a target or directory writable by group or other users. [Update checklist](docs/gemini-setup.md#update-checklist)

### Limit public exposure

Set `host = "127.0.0.1"` to keep the listener on the harness computer and check for `GEMINI_HARNESS_HOST` overrides. For private use, run `gemini-harness serve --no-desktop` or `gemini-harness start --local-only` from the workspace. For public access, forward only the harness MCP origin through your tunnel. Keep the dashboard on loopback. [Tunnel setup](docs/gemini-setup.md#create-or-reuse-a-named-tunnel)

<details>
<summary>Cloudflare visitor IP and rate limits</summary>

`trust_cloudflare` defaults to `false`. Enable it only if your tunnel is the sole remote route and only trusted local processes can access the listener. The app requires a loopback bind and a nonlocal HTTPS `public_url`.

For `/register`, `/authorize`, and `/oauth/consent` rate limits, the gateway accepts the visitor IP from a loopback peer whose Host matches that HTTPS authority. It requires exactly one of each header below.

| Header | Required value |
| --- | --- |
| `X-Forwarded-Proto` | `https` |
| `CF-Ray` | 16 hex digits, a hyphen, and three uppercase letters |
| `CF-Connecting-IP` | Nonprivate global unicast IP without a zone |

If any check fails, the gateway uses the direct TCP peer. Limit local access because local senders can supply those headers.

</details>

## Stop access and active work

1. If you need to stop work now, use **Emergency stop** on the local dashboard. This requests cancellation and prevents new jobs. Check each job by ID until it finishes or stops.
2. To stop the foreground harness, press **Ctrl+C** in its terminal. This stops a tunnel started by the supervisor. A separately started connector and detached jobs have their own lifecycles. [Stop the harness](docs/gemini-setup.md#stop-the-harness)
3. When ready to allow jobs again, follow the local reset procedure. A normal restart leaves jobs paused after emergency stop. [Resume job admission](docs/gemini-setup.md#resume-job-admission)
