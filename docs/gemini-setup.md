# Set up Gemini Harness

[Install the release](#install-the-release) · [Build from source](#build-from-source) · [Launch locally](#launch-and-check) · [Connect Gemini](#connect-gemini)

## Before you install

Use a dedicated Linux workspace owned by the account running the harness. Install Git and a current Bubblewrap with unprivileged user namespaces, file-descriptor bind mounts, and `--json-status-fd` for detached jobs. Compute uses Bash and standard Linux utilities, including `prlimit` on hosts without user systemd scopes. Install interpreters for the workloads you plan to run. NVIDIA passthrough and telemetry require the host driver. [Workspace trust](../SECURITY.md#workspace-and-compute)

<a name="install-v011"></a>

## Install the release

The release ships one executable per architecture, `gemini-harness_linux_amd64` and `gemini-harness_linux_arm64`, plus `SHA256SUMS`, `install.sh`, and `LICENSE`. [Latest release assets](https://github.com/LazyGreed/gemini-harness/releases/latest)

The installer needs only `curl`, a SHA-256 tool, and POSIX shell utilities. It checks the executable against the release `SHA256SUMS` and installs to `${HOME}/.local/bin` by default.

```sh
curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
```

Add `export PATH="$HOME/.local/bin:$PATH"` to your shell profile for future terminals and run it in the current shell. To choose a different directory, pass `GEMINI_HARNESS_INSTALL_DIR` to the installer and add that directory to `PATH`.

For a manual install, use the GitHub CLI to download the latest executable and `SHA256SUMS` into an empty directory. Set `asset=gemini-harness_linux_arm64` on arm64.

```sh
asset=gemini-harness_linux_amd64
gh release download --repo LazyGreed/gemini-harness \
  --pattern "$asset" --pattern SHA256SUMS &&
  sha256sum --ignore-missing --check SHA256SUMS &&
  mkdir -p "$HOME/.local/bin" &&
  install -m 0755 "$asset" "$HOME/.local/bin/gemini-harness"
```

Update the installed executable with `gemini-harness update`. It verifies the latest release `SHA256SUMS` and atomically replaces the executable.

## Build from source

Install Go 1.25 or later, then build the CLI and add its directory to `PATH`.

```sh
git clone https://github.com/LazyGreed/gemini-harness.git &&
  cd gemini-harness &&
  go build -o .harness/gemini-harness ./cmd/gemini-harness &&
  export PATH="$PWD/.harness:$PATH"
```

## Initialize a workspace

Use `init` to create the workspace configuration and operator credentials. This example sets the OAuth issuer to the local MCP origin for a fresh workspace. If `.harness/config.toml` already exists, `init` preserves it.

```sh
workspace="$HOME/gemini-workspace"
mkdir -p -m 700 "$workspace" &&
  cd "$workspace" &&
  { [ -e .git ] || git init; } &&
  GEMINI_HARNESS_HOST=127.0.0.1 GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 \
    gemini-harness --workspace-root "$workspace" init
```

## Launch and check

In each terminal, make `gemini-harness` available on `PATH` and set `workspace="$HOME/gemini-workspace"`. The default MCP endpoint is `http://127.0.0.1:8765/mcp` and the operator dashboard is `http://127.0.0.1:8766/`.

> [!IMPORTANT]
> For local use, keep `host = "127.0.0.1"`, `trust_cloudflare = false`, and `public_url` set to the matching loopback origin in `.harness/config.toml`. Inspect inherited `GEMINI_HARNESS_*` overrides. `--local-only` controls tunnel launch. The configured host controls the listener. Edit the existing config directly to change the issuer or ports. [Configuration reference](../config.example.toml)

Workspace networking is off by default. To enable host IP networking for shell commands, code runs, detached jobs, and workflow commands, set `allow_network = true` in `.harness/config.toml` or use `GEMINI_HARNESS_ALLOW_NETWORK=true` in the server environment. Restart the server to apply the setting. It includes localhost and LAN addresses. Queued jobs use the setting in effect when they launch. Running detached jobs keep their original network namespace until they exit.

### Without the desktop

Use `--no-desktop` if you want to disable desktop tools and skip driver discovery. Start the installed app in one terminal. In another terminal, run the check against the running gateway.

```sh
GEMINI_HARNESS_HOST=127.0.0.1 gemini-harness --workspace-root "$workspace" serve --no-desktop
```

```sh
gemini-harness --workspace-root "$workspace" doctor --no-desktop
```

### With the isolated desktop

Install the [desktop dependencies](#desktop-dependencies). Start the foreground supervisor, then run `doctor` in another terminal.

```sh
GEMINI_HARNESS_HOST=127.0.0.1 \
  gemini-harness --workspace-root "$workspace" start --local-only
```

```sh
gemini-harness --workspace-root "$workspace" doctor
```

When Cua Driver is missing, startup skips the optional desktop and still serves MCP and the dashboard. Doctor reports the desktop as skipped when the local MCP checks pass. An invalid driver or a driver that fails to start is a desktop error. Press Ctrl+C in the foreground terminal to stop. Verify detached job status by ID separately if you need those jobs to stop. [Job lifecycle](../internal/jobs/README.md#shutdown-and-recovery)

## Use a local MCP client

Connect a Streamable HTTP MCP client to `http://127.0.0.1:8765/mcp`. Run this in a private terminal and use the `operator_bearer_token` as the Bearer token in the client's `Authorization` header.

```sh
gemini-harness --workspace-root "$workspace" auth show --reveal
```

The operator Bearer works on loopback requests. Keep the token and the rest of the command output out of chat, logs, and shell history. Once connected, call `inspect` with `name = "workspace_bootstrap"` to verify access. [Tool dispatch](architecture.md#tool-dispatch)

## Connect Gemini

Gemini Web links the app over HTTPS. The same Google account can use a linked app on Web and Mobile. Inference uses that account without a separate model API key or model API bill. [Gemini custom apps](https://support.google.com/gemini/answer/17209137)

> [!IMPORTANT]
> Google documents custom apps for US users aged 18 or older with a personal Google account, English, and Gemini History enabled. Native Gemini Web linking and calls, OAuth refresh, and Mobile reuse for this Go build are **NOT RUN**. [Client limitations](gemini-limitations.md) · [Acceptance checklist](go-migration.md#native-gemini-acceptance-prompt)

### Create or reuse a named tunnel

Use a locally managed Cloudflare Tunnel on a domain you control. Reuse an existing tunnel if its configuration, credentials, DNS, and local port match. For a new tunnel, install `cloudflared`, log in, and create a named tunnel. Note the UUID and generated credentials filename. [Cloudflare tunnel creation guide](https://developers.cloudflare.com/tunnel/features/locally-managed-tunnels/create-local-tunnel/)

```sh
cloudflared tunnel login
cloudflared tunnel create gemini-mcp
```

### Set ingress and the OAuth origin

Copy the generated credentials JSON to `.harness/private/cloudflared-credentials.json` inside the workspace with mode `0600`. Save the YAML below as `.harness/private/cloudflared-config.yml`, also with mode `0600`. Use your tunnel UUID, absolute workspace path, and hostname. Forward the MCP origin so OAuth discovery, consent, and token routes work. [Cloudflare ingress configuration](https://developers.cloudflare.com/tunnel/features/locally-managed-tunnels/configuration-file/)

```yaml
tunnel: <TUNNEL_UUID>
credentials-file: /absolute/path/to/workspace/.harness/private/cloudflared-credentials.json

ingress:
  - hostname: mcp.example.com
    service: http://127.0.0.1:8765
  - service: http_status:404
```

Validate the ingress and create the DNS route as the Cloudflare operator. Substitute your hostname.

```sh
cloudflared tunnel --config "$workspace/.harness/private/cloudflared-config.yml" ingress validate
cloudflared tunnel route dns gemini-mcp mcp.example.com
```

In `.harness/config.toml`, set `public_url` to your HTTPS origin without `/mcp`, keep `host = "127.0.0.1"`, and match `port` to the ingress service. You can set `trust_cloudflare = true` for per-visitor-IP limits on registration, authorization, and consent if the listener is reachable only by trusted local processes and this tunnel is the only remote route. The app requires a loopback bind and a nonlocal HTTPS issuer for this option. [Gateway header checks](../SECURITY.md#credentials-and-exposure)

> [!WARNING]
> Expose only the MCP origin through the tunnel. Keep the operator dashboard on loopback and keep `.harness/private/` out of shared or client-accessible paths.

### Start the gateway and tunnel

Stop the local instance first. With desktop dependencies installed, run the foreground supervisor with `--tunnel`. It starts `cloudflared` once the app is ready, using the existing YAML and credentials. Keep that session running while you link Gemini. The supervisor manages processes for the foreground session. Cloudflare commands manage the tunnel, credentials, and DNS.

```sh
GEMINI_HARNESS_HOST=127.0.0.1 \
  gemini-harness --workspace-root "$workspace" start --tunnel
```

In another terminal, check local readiness first, then check the public HTTPS route through Cloudflare.

```sh
gemini-harness --workspace-root "$workspace" doctor
gemini-harness --workspace-root "$workspace" doctor --public
```

For a desktop-free installation, keep the HTTPS `public_url` and follow [the desktop-free launch](#without-the-desktop). Run `cloudflared tunnel --config "$workspace/.harness/private/cloudflared-config.yml" run` in a separate terminal when the gateway is ready. Use `doctor --no-desktop --public` while both are running and stop both processes when finished.

### Link the custom app

1. In Gemini Web, open **Settings > Gemini Apps Developer Mode** or `https://gemini.google.com/devmode`, then choose **Create new**. Enter `https://mcp.example.com/mcp` with your real hostname. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)
2. Choose dynamic client registration in **Authentication**. Check the displayed client and Google redirect during consent. Run this command in a private terminal and enter only the `operator_passphrase` on the harness consent page. Keep the output out of chat, logs, and shell history. Reserve the operator Bearer for local requests.

   ```sh
   gemini-harness --workspace-root "$workspace" auth show --reveal
   ```

3. Save the app and choose **Tool Schemas > Sync schema**. `@`-mention the app and ask it to inspect `workspace_bootstrap`. Check the actual call in **Event Log**. Sync again each time you change catalog mode. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)
4. On Gemini Mobile, open the same account and exercise the linked app. Record Mobile use only after observing an actual tool call. [Acceptance checklist](go-migration.md#native-gemini-acceptance-prompt)

### Troubleshoot the connection

- **Cloudflare error 1033.** Cloudflare has no active connector for the tunnel. Check that `cloudflared` is running and that the credential JSON's `TunnelID` matches the `tunnel:` UUID in the YAML. To recover credentials as the Cloudflare operator, create a private directory with `mktemp -d`, then run `cloudflared tunnel token --cred-file "$tmp_dir/credentials.json" "$tunnel_uuid"` with that directory and the configured UUID. Check the new file's `TunnelID`, install it at `credentials-file` with mode `0600`, remove the temporary file, and restart the connector. Keep credentials out of terminal output and logs. [Cloudflare error 1033](https://developers.cloudflare.com/support/troubleshooting/http-status-codes/cloudflare-1xxx-errors/error-1033/)
- **403 after approving consent.** v0.1.2 addresses the browser consent failure that occurred when the browser posted `Origin: null`. Check your running version and retry consent on v0.1.2 or later once available. Use the native acceptance checklist to verify an actual tool call. [Acceptance checklist](go-migration.md#native-gemini-acceptance-prompt)

## Desktop dependencies

For Cua tools, use Linux with Bubblewrap and unprivileged user namespaces. Install Xvfb, xkbcomp, a D-Bus session daemon, `gdbus`, AT-SPI2, and a supported system browser. Desktop end-to-end testing currently covers Linux amd64. The manager recognizes Chromium at `/usr/lib/chromium/chromium` or `/usr/lib64/chromium-browser/chromium-browser`, and Chrome at `/opt/google/chrome/chrome`.

Install the official Cua Driver for your Linux architecture on the operator’s `PATH` before launching the harness. You can also copy the executable to `.harness/bin/cua-driver` inside the workspace to give it precedence. Keep the executable and its installation directories protected from group and world writes. The harness supports an installer symlink on `PATH` and a local override symlink into the protected `.harness/cua-driver/` installation tree. The driver must support the embedded CLI and Unix socket protocol used by the harness. The harness has been tested with Cua Driver 0.73.1; a driver with different tool schemas may start but fail at the first desktop tool call. Install desktop dependencies separately from the harness executable. [Cua releases](https://github.com/trycua/cua/releases)

Check desktop availability for the initialized workspace. Use `desktop start` to explicitly start the desktop after installing the driver.

```sh
gemini-harness --workspace-root "$workspace" desktop status
```

Stage fixture files such as `index.html` in `.harness/private/desktop-fixtures/` and navigate to `http://127.0.0.1:8766/` **inside the isolated browser**. The listener there serves fixtures read-only. On the host, port 8766 defaults to the operator dashboard. A self-contained `data:` page also works. [Desktop limitations](gemini-limitations.md#desktop-and-evidence)

## Resume job admission

> [!CAUTION]
> Before clearing an emergency stop, inspect the detached jobs in the local dashboard and confirm they have settled. A normal restart leaves admission paused after a latched stop.

Stop the current app or supervisor, then start the installed app directly as the workspace operator. Add `--no-desktop` if you used the desktop-free launch.

```sh
GEMINI_HARNESS_HOST=127.0.0.1 gemini-harness \
  --workspace-root "$workspace" serve --reset-job-stop
```

Confirm that admission resumed in the dashboard's **Jobs** section. The reset requires the emergency stop to be recorded successfully and job cancellation to finish. For tunnel mode, stop the foreground app before restarting the supervisor with `--tunnel`.

## Cut over an existing workspace

1. While the Python service owns its jobs, let them finish or stop them by ID and verify their terminal state. Go opens a separate job store.
2. Stop legacy writers and preserve protected copies of the configuration, OAuth files and SQLite database, project and task database, ledgers, job logs, artifacts, and desktop evidence. Keep the workspace context Markdown files. Inspect existing configuration and environment overrides before starting Go.
3. Install Go and start against the intended final origin. Unlink or reconnect the old Gemini app and complete fresh OAuth consent. Go uses a separate grant and client store. Use its operator Bearer for local clients. Re-register needed projects or tasks, retaining historical records for reference. [Migration checklist](go-migration.md)
