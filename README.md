# Gemini Harness

A Go MCP server for an operator-owned Linux workspace. Connect a local client or a personal Gemini custom app to read and edit files, run sandboxed commands, monitor detached jobs, and verify work in isolated Git checkouts.

**[Latest release](https://github.com/LazyGreed/gemini-harness/releases/latest)** · **[Setup guide](docs/gemini-setup.md)** · **[Connect Gemini](docs/gemini-setup.md#connect-gemini)**

## Quick start

On Linux amd64 or arm64, install Git, curl, and Bubblewrap, and enable unprivileged user namespaces. The installer verifies the release checksum and puts `gemini-harness` in `$HOME/.local/bin` by default. Add the export to your shell profile to keep the directory on `PATH` in new terminals. [Installation options](docs/gemini-setup.md#install-the-release)

```sh
curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
```

Create a dedicated workspace, initialize its local configuration and credentials, and start the server in the foreground. Press Ctrl+C to stop it.

```sh
mkdir -p -m 700 "$HOME/gemini-workspace" &&
  cd "$HOME/gemini-workspace" &&
  { [ -e .git ] || git init; } &&
  GEMINI_HARNESS_HOST=127.0.0.1 GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 \
    gemini-harness --workspace-root "$PWD" init &&
  GEMINI_HARNESS_HOST=127.0.0.1 gemini-harness --workspace-root "$PWD" serve --no-desktop
```

- **MCP** uses Streamable HTTP at `http://127.0.0.1:8765/mcp`. [Local client credentials](docs/gemini-setup.md#use-a-local-mcp-client)
- **Dashboard** opens at [http://127.0.0.1:8766/](http://127.0.0.1:8766/).
- **Isolated desktop** uses Cua Driver and additional Linux dependencies. [Desktop setup](docs/gemini-setup.md#with-the-isolated-desktop)

Keep the executable current with `gemini-harness update`, which verifies the latest `SHA256SUMS` and atomically replaces the running executable.

Call `inspect` with `name = "workspace_bootstrap"` to read workspace context. Use `describe` for an operation's current arguments. Keep the ID returned by `job_start` and check that same ID with `job_inspect` after a reconnect or stop request.

Workspace networking is off by default. Set `allow_network = true` in `.harness/config.toml` and restart the server to give all compute commands host IP access, including localhost and LAN addresses. [Security policy](SECURITY.md#workspace-and-compute)

## Connect Gemini

Expose the MCP endpoint over HTTPS with a named Cloudflare Tunnel, then link it in Gemini Web Developer Mode. An eligible personal Gemini account supplies inference without a separate Gemini API key or model API bill. Hosting and optional compute costs depend on your setup. [Connect Gemini](docs/gemini-setup.md#connect-gemini) · [Client limitations](docs/gemini-limitations.md) · [Acceptance checklist](docs/go-migration.md#native-gemini-acceptance-prompt)

> [!IMPORTANT]
> Google documents custom apps for US users aged 18 or older with a personal Google account, English, and Gemini History enabled. Native Web and Mobile tool calls and OAuth refresh for this Go build are **NOT RUN**. Local MCP clients can connect over loopback. [Google account requirements](https://support.google.com/gemini/answer/17209137)

## Operator dashboard

![Local Gemini Harness dashboard showing the emergency stop control, a pending demo task, and a completed fixture job](docs/assets/dashboard.png)

[Open the local dashboard](docs/gemini-setup.md#launch-and-check)

## Guides

- Follow a request from the gateway to file tools, Bubblewrap compute, detached jobs, V2 verification, or the isolated desktop. [Architecture](docs/architecture.md)
- Check workspace permissions, credentials, and tunnel exposure before authorizing a client. [Security policy](SECURITY.md) · [Configuration reference](config.example.toml)
- Compile the CLI locally with Go 1.25 or later. [Build from source](docs/gemini-setup.md#build-from-source)
- Rehearse a Python-to-Go cutover and review the historical benchmark and acceptance evidence. [Migration checklist](docs/go-migration.md) · [Benchmark driver](docs/bench.md)

[License](LICENSE)
