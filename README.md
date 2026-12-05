# Gemini Harness

A Go MCP server for an operator-owned Linux workspace. Connect a local client or a personal Gemini custom app to read and edit files, run sandboxed commands, monitor detached jobs, and verify work in isolated Git checkouts.

**[Download v0.1.1](https://github.com/LazyGreed/gemini-harness/releases/tag/v0.1.1)** · **[Launch on Linux](docs/gemini-setup.md#launch-and-check)** · **[Connect Gemini](docs/gemini-setup.md#connect-gemini)**

## Run locally

One Linux executable per architecture, **[x86-64 / amd64](https://github.com/LazyGreed/gemini-harness/releases/download/v0.1.1/gemini-harness_linux_amd64)** or **[arm64](https://github.com/LazyGreed/gemini-harness/releases/download/v0.1.1/gemini-harness_linux_arm64)**, covers the MCP server, workspace setup, benchmark driver, and updater. Install Git and Bubblewrap on a host that allows unprivileged user namespaces.

```sh
curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
```

The installer verifies the release SHA-256 and writes `gemini-harness` to `${HOME}/.local/bin`; set `GEMINI_HARNESS_INSTALL_DIR` to choose another directory.

1. [Install the release and a workspace](docs/gemini-setup.md#install-v011), or [build from source](docs/gemini-setup.md#build-from-source) with Go 1.25 or later.
2. [Start and check the local gateway](docs/gemini-setup.md#launch-and-check). The optional isolated desktop uses a compatible Cua Driver and [additional Linux dependencies](docs/gemini-setup.md#desktop-dependencies). Desktop end-to-end testing currently covers amd64.
3. [Connect a local MCP client](docs/gemini-setup.md#use-a-local-mcp-client) to `http://127.0.0.1:8765/mcp`. The operator dashboard defaults to `http://127.0.0.1:8766/`.

Keep the executable current with `gemini-harness update`, which verifies the latest `SHA256SUMS` and atomically replaces the running executable.

Call `inspect` with `name = "workspace_bootstrap"` to read workspace context. Use `describe` for an operation's current arguments. Keep the ID returned by `job_start` and check that same ID with `job_inspect` after a reconnect or stop request.

## Connect Gemini

An eligible personal Gemini account supplies inference through its custom connected app, without a separate Gemini API key or model API bill. The app connects through a reachable HTTPS MCP endpoint. Hosting and optional compute costs depend on your setup. [Connect Gemini](docs/gemini-setup.md#connect-gemini) · [Client limitations](docs/gemini-limitations.md)

> [!IMPORTANT]
> Google documents custom apps for US users aged 18 or older with a personal Google account, English, and Gemini History enabled. Native Web and Mobile tool calls and OAuth refresh for this Go build are **NOT RUN**. Local MCP clients can connect over loopback. [Google account requirements](https://support.google.com/gemini/answer/17209137)

## Operator dashboard

![Local Gemini Harness dashboard showing the emergency stop control, a pending demo task, and a completed fixture job](docs/assets/dashboard.png)

[Open the local dashboard](docs/gemini-setup.md#launch-and-check)

## Guides

- Follow a request from the gateway to file tools, Bubblewrap compute, detached jobs, V2 verification, or the isolated desktop. [Architecture](docs/architecture.md)
- Check workspace permissions, credentials, and tunnel exposure before authorizing a client. [Security policy](SECURITY.md) · [Configuration reference](config.example.toml)
- Rehearse a Python-to-Go cutover and review the historical benchmark and acceptance evidence. [Migration checklist](docs/go-migration.md) · [Benchmark driver](docs/bench.md)

[License](LICENSE)
