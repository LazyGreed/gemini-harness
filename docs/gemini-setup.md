# Set up Gemini Harness

[Download v0.1.0](#download-and-verify-v010) · [Build from source](#build-from-source) · [Connect Gemini](#connect-gemini)

## Before you install

Use a dedicated Linux workspace owned by the account running the harness. Install Git and a current Bubblewrap with unprivileged user namespaces, file-descriptor bind mounts, and `--json-status-fd` for detached jobs. Compute uses Bash and standard Linux utilities, including `prlimit` on hosts without user systemd scopes. Install interpreters for the workloads you plan to run. NVIDIA passthrough and telemetry require the host driver. [Workspace trust](../SECURITY.md#workspace-and-compute)

## Download and verify v0.1.0

The Linux amd64 and arm64 archives contain `gemini-harness`, `harness-ops`, `harness-bench`, `LICENSE`, and bundled `SHA256SUMS`. The separate release `SHA256SUMS` covers the archives. Download the matching archive and that checksum file into an empty directory. [Release assets](https://github.com/LazyGreed/gemini-harness/releases/tag/v0.1.0)

### Verify both checksum files

Set `archive` to the filename for your host. On arm64, use `gemini-harness_0.1.0_linux_arm64.tar.gz`. If you downloaded from the release page, set the variable and skip the `gh` command.

```sh
archive=gemini-harness_0.1.0_linux_amd64.tar.gz
gh release download v0.1.0 --repo LazyGreed/gemini-harness \
  --pattern "$archive" --pattern SHA256SUMS
```

Check the archive before extracting it, then check the bundled files.

```sh
sha256sum --ignore-missing --check SHA256SUMS &&
  tar -xzf "$archive" &&
  cd "${archive%.tar.gz}" &&
  sha256sum --check SHA256SUMS
```

### Install into a workspace

Continue from the extracted directory after the archive and bundled files pass verification. For a fresh local installation, set the loopback bind and issuer while installing.

```sh
workspace="$HOME/gemini-workspace"
mkdir -p -m 700 "$workspace" &&
  GEMINI_HARNESS_HOST=127.0.0.1 \
  GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 \
  ./harness-ops --workspace-root "$workspace" install \
    --package ./gemini-harness \
    --sha256 "$(sha256sum ./gemini-harness | cut -d ' ' -f 1)"
harness_ops="$PWD/harness-ops"
```

The installer initializes `.harness/config.toml` if absent and places the server at `.harness/private/bin/gemini-harness` inside the workspace. Keep the verified `harness-ops` and `harness-bench` executables in the extracted directory or another trusted location.

## Build from source

Install Go 1.25 or later. Clone the repository and build the operator CLI. It builds and installs the server from that checkout into your dedicated workspace.

```sh
git clone https://github.com/LazyGreed/gemini-harness.git
cd gemini-harness
workspace="$HOME/gemini-workspace"
harness_ops="$PWD/.harness/harness-ops"
mkdir -p .harness && mkdir -p -m 700 "$workspace" &&
  go build -o "$harness_ops" ./cmd/harness-ops &&
  GEMINI_HARNESS_HOST=127.0.0.1 \
  GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 \
  "$harness_ops" --workspace-root "$workspace" install --source-root .
```

## Launch and check

Use the absolute `workspace` and `harness_ops` paths from installation. Set those variables again in each new terminal. The default MCP endpoint is `http://127.0.0.1:8765/mcp` and the operator dashboard is `http://127.0.0.1:8766/`.

> [!IMPORTANT]
> For local use, keep `host = "127.0.0.1"`, `trust_cloudflare = false`, and `public_url` set to the matching loopback origin in `.harness/config.toml`. Inspect inherited `GEMINI_HARNESS_*` overrides. `--local-only` controls tunnel launch. The configured host controls the listener. Edit the existing config directly to change the issuer or ports. [Configuration reference](../config.example.toml)

### Without the desktop

Use this path for arm64 or whenever you only need MCP tools and jobs. Start the installed app in one terminal. In another terminal, run the check against the running gateway.

```sh
app="$workspace/.harness/private/bin/gemini-harness"
GEMINI_HARNESS_HOST=127.0.0.1 "$app" --workspace-root "$workspace" serve --no-desktop
```

```sh
app="$workspace/.harness/private/bin/gemini-harness"
"$app" --workspace-root "$workspace" doctor --no-desktop
```

### With the isolated desktop

Install the Linux amd64 [desktop dependencies](#desktop-dependencies). Start the foreground supervisor, then run `doctor` in another terminal.

```sh
GEMINI_HARNESS_HOST=127.0.0.1 \
  "$harness_ops" --workspace-root "$workspace" start --local-only
```

```sh
"$harness_ops" --workspace-root "$workspace" doctor
```

Press Ctrl+C in the foreground terminal to stop. Verify detached job status by ID separately if you need those jobs to stop. [Job lifecycle](../internal/jobs/README.md#shutdown-and-recovery)

## Use a local MCP client

Connect a Streamable HTTP MCP client to `http://127.0.0.1:8765/mcp`. Run this in a private terminal and use the `operator_bearer_token` as the Bearer token in the client's `Authorization` header.

```sh
"$workspace/.harness/private/bin/gemini-harness" \
  --workspace-root "$workspace" auth show --reveal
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
  "$harness_ops" --workspace-root "$workspace" start --tunnel
```

In another terminal, check the running local and public endpoints.

```sh
"$harness_ops" --workspace-root "$workspace" doctor
"$workspace/.harness/private/bin/gemini-harness" \
  --workspace-root "$workspace" doctor --public
```

For a desktop-free installation, keep the HTTPS `public_url` and follow [the desktop-free launch](#without-the-desktop). Run `cloudflared tunnel --config "$workspace/.harness/private/cloudflared-config.yml" run` in a separate terminal when the gateway is ready. Use `doctor --no-desktop --public` while both are running and stop both processes when finished.

### Link the custom app

1. In Gemini Web, open **Settings > Gemini Apps Developer Mode** or `https://gemini.google.com/devmode`, then choose **Create new**. Enter `https://mcp.example.com/mcp` with your real hostname. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)
2. Choose dynamic client registration in **Authentication**. Check the displayed client and Google redirect during consent. Run this command in a private terminal and enter only the `operator_passphrase` on the harness consent page. Keep the output out of chat, logs, and shell history. Reserve the operator Bearer for local requests.

   ```sh
   "$workspace/.harness/private/bin/gemini-harness" --workspace-root "$workspace" auth show --reveal
   ```

3. Save the app and choose **Tool Schemas > Sync schema**. `@`-mention the app and ask it to inspect `workspace_bootstrap`. Check the actual call in **Event Log**. Sync again each time you change catalog mode. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)
4. On Gemini Mobile, open the same account and exercise the linked app. Record Mobile use only after observing an actual tool call. [Acceptance checklist](go-migration.md#native-gemini-acceptance-prompt)

## Desktop dependencies

For Cua tools on Linux amd64, install Xvfb, xkbcomp, a D-Bus session daemon, `gdbus`, AT-SPI2, and a supported system browser. The manager recognizes Chromium at `/usr/lib/chromium/chromium` or `/usr/lib64/chromium-browser/chromium-browser`, and Chrome at `/opt/google/chrome/chrome`.

Extract the Linux x86-64 Cua Driver v0.73.1 release and place the executable at `.harness/bin/cua-driver` inside your workspace. The desktop launcher verifies the executable's pinned SHA-256. Install desktop dependencies separately from the harness archive. [Cua Driver v0.73.1 release](https://github.com/trycua/cua/releases/tag/cua-driver-rs-v0.73.1)

Check desktop availability from the workspace you installed.

```sh
"$workspace/.harness/private/bin/gemini-harness" --workspace-root "$workspace" desktop status
```

Stage fixture files such as `index.html` in `.harness/private/desktop-fixtures/` and navigate to `http://127.0.0.1:8766/` **inside the isolated browser**. The listener there serves fixtures read-only. On the host, port 8766 defaults to the operator dashboard. A self-contained `data:` page also works. [Desktop limitations](gemini-limitations.md#desktop-and-evidence)

## Resume job admission

> [!CAUTION]
> Before clearing an emergency stop, inspect the detached jobs in the local dashboard and confirm they have settled. A normal restart leaves admission paused after a latched stop.

Stop the current app or supervisor, then start the installed app directly as the workspace operator. Add `--no-desktop` if you used the desktop-free launch.

```sh
GEMINI_HARNESS_HOST=127.0.0.1 "$workspace/.harness/private/bin/gemini-harness" \
  --workspace-root "$workspace" serve --reset-job-stop
```

Confirm that admission resumed in the dashboard's **Jobs** section. The reset requires the emergency stop to be recorded successfully and job cancellation to finish. For tunnel mode, stop the foreground app before restarting the supervisor with `--tunnel`.

## Cut over an existing workspace

1. While the Python service owns its jobs, let them finish or stop them by ID and verify their terminal state. Go opens a separate job store.
2. Stop legacy writers and preserve protected copies of the configuration, OAuth files and SQLite database, project and task database, ledgers, job logs, artifacts, and desktop evidence. Keep the workspace context Markdown files. Inspect existing configuration and environment overrides before starting Go.
3. Install Go and start against the intended final origin. Unlink or reconnect the old Gemini app and complete fresh OAuth consent. Go uses a separate grant and client store. Use its operator Bearer for local clients. Re-register needed projects or tasks, retaining historical records for reference. [Migration checklist](go-migration.md)
