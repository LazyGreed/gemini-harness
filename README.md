# Gemini Harness

Gemini Harness lets you share a folder on your Linux computer with Gemini. You can ask Gemini to read a file, edit a project, or run a command and check its output. The folder you share is called the **workspace**. Use a dedicated folder with files you intend to share. A linked app can read and change those files and run commands there. [What sharing allows](SECURITY.md#workspace-and-compute)

- **First time?** Follow the [first-time setup checklist](docs/gemini-setup.md#first-time-setup-checklist) or try the local quick start below.
- **Already connected?** Follow the [update checklist](docs/gemini-setup.md#update-checklist) and keep your current Gemini app.
- **Ready to use Gemini?** [Connect Gemini](docs/gemini-setup.md#connect-gemini), then [try a read-only prompt](docs/gemini-setup.md#try-your-first-prompt).

## Quick start

Run these commands in a terminal on the Linux computer that will hold your workspace. The release supports Linux x86-64 (`amd64`) and ARM64 (`arm64`). Install Git, curl, and Bubblewrap first. [Install those tools](docs/gemini-setup.md#before-you-install)

1. Install the latest published release and make it available in this terminal.

   ```sh
   curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
   export PATH="$HOME/.local/bin:$PATH"
   ```

2. Create a folder in your home directory. Initialize it for local use and start the harness. Leave this terminal open.

   ```sh
   mkdir -p -m 700 "$HOME/gemini-workspace" &&
     cd "$HOME/gemini-workspace" &&
     GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 gemini-harness --workspace-root "$PWD" init &&
     gemini-harness serve --no-desktop
   ```

3. On that same computer, open [http://127.0.0.1:8766/](http://127.0.0.1:8766/) in your browser. When the dashboard opens, the harness is running. For a terminal check, run the command below in a second terminal. It uses the default install path and should print `"ok": true`. [Launch and check](docs/gemini-setup.md#launch-and-check)

   ```sh
   cd "$HOME/gemini-workspace" && "$HOME/.local/bin/gemini-harness" doctor --no-desktop
   ```

Press **Ctrl+C** in the terminal running the harness to stop it. If you started background jobs, check them by ID after shutdown. [Stop access and active work](SECURITY.md#stop-access-and-active-work)

## Connect Gemini

MCP is the interface a connected app uses to ask the harness to use its tools. A local MCP client connects to `http://127.0.0.1:8765/mcp`. Gemini Web needs an address it can reach over HTTPS. A Cloudflare Tunnel gives your harness that address while the dashboard stays on your Linux computer. Check your Google account eligibility before setting up the tunnel. [Local client setup](docs/gemini-setup.md#use-a-local-mcp-client) · [Connect Gemini](docs/gemini-setup.md#connect-gemini)

## Operator dashboard

<details>
<summary>See the dashboard</summary>

![Local Gemini Harness dashboard showing the emergency stop control, a pending demo task, and a completed fixture job](docs/assets/dashboard.png)

</details>

The dashboard lets you inspect jobs and request an emergency stop. Browser automation uses a separate, optional isolated desktop. [Desktop setup](docs/gemini-setup.md#with-the-isolated-desktop)

## Guides

| I want to… | Guide |
| --- | --- |
| Download, update, or build the app | [Latest release](https://github.com/LazyGreed/gemini-harness/releases/latest) · [Update checklist](docs/gemini-setup.md#update-checklist) · [Build from source](docs/gemini-setup.md#build-from-source) |
| Share a public GitHub project or enable internet access for commands | [Register a public GitHub project](docs/gemini-setup.md#register-a-public-github-project) · [Workspace network setting](docs/gemini-setup.md#workspace-network-access) |
| Understand who can access my files | [Security policy](SECURITY.md) · [Configuration reference](config.example.toml) |
| See how clients, jobs, and worktrees fit together | [Client limitations](docs/gemini-limitations.md) · [Architecture](docs/architecture.md) |
| Check a release or move from the old Python harness | [Native Gemini checklist](docs/go-migration.md#native-gemini-acceptance-prompt) · [Migration and historical results](docs/go-migration.md) · [Benchmark driver](docs/bench.md) |

[License](LICENSE)
