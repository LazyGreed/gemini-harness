# Set up Gemini Harness

Set up the harness on the Linux computer that holds your files. Start with a local check, then connect Gemini Web if you want to use it from a chat. Already connected? Jump to the [update checklist](#update-checklist).

## First-time setup checklist

- [ ] Install [the Linux prerequisites](#before-you-install) and [the harness](#install-the-release).
- [ ] [Create a workspace](#initialize-a-workspace) and put only files you want to share in it.
- [ ] [Start the harness and open the local dashboard](#launch-and-check).
- [ ] To use Gemini Web, [set up an HTTPS tunnel and link the app](#connect-gemini).
- [ ] In Gemini Web, [try the read-only prompt and check the Event Log](#try-your-first-prompt).

## Before you install

Use Linux on an x86-64 (`amd64`) or ARM64 (`arm64`) computer. Install Git, curl, Bash, and Bubblewrap through your Linux package manager. For example, on Debian or Ubuntu, run this in the Linux terminal.

```sh
sudo apt update && sudo apt install git curl bash bubblewrap
```

Bubblewrap runs commands inside a restricted environment. Your Linux host needs to allow unprivileged user namespaces. If commands fail to start, check your distribution's Bubblewrap and namespace settings. For detached jobs, use a Bubblewrap build with `--json-status-fd` and file-descriptor bind mounts. On systems without user systemd scopes, compute also needs `prlimit` (from `util-linux`). Install any interpreters your project uses. NVIDIA jobs and metrics need the host NVIDIA driver. [Workspace and compute policy](../SECURITY.md#workspace-and-compute)

<a name="install-v011"></a>

## Install the release

Run this in your Linux terminal. The installer checks the download against the published checksum before putting the executable in `$HOME/.local/bin`. `$HOME` means your Linux home directory. The `export` line lets this terminal find the program. Add it to your shell settings if you want it in every new terminal.

```sh
curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
gemini-harness version
```

You should see a version number. If a new terminal says `command not found`, run the `export` line there too. The installer uses curl, a SHA-256 tool, and standard shell utilities. Set `GEMINI_HARNESS_INSTALL_DIR` for a different install location and add that directory to `PATH`. [Published versions and downloads](https://github.com/LazyGreed/gemini-harness/releases/latest)

<details>
<summary>Install manually with the GitHub CLI</summary>

Run this in an empty directory with `gh` and `sha256sum` available. On ARM64, use `asset=gemini-harness_linux_arm64`.

```sh
asset=gemini-harness_linux_amd64
gh release download --repo LazyGreed/gemini-harness \
  --pattern "$asset" --pattern SHA256SUMS &&
  sha256sum --ignore-missing --check SHA256SUMS &&
  mkdir -p "$HOME/.local/bin" &&
  install -m 0755 "$asset" "$HOME/.local/bin/gemini-harness"
```

</details>

## Initialize a workspace

A workspace is the folder you share. Pick a new folder with no personal files or secrets. A linked client can read files, make changes, and run commands there. Give each group of users you trust separately its own workspace. [What clients can access](../SECURITY.md#workspace-and-compute)

In the Linux terminal, create the workspace and its settings. This example uses `gemini-workspace` in your home directory.

```sh
mkdir -p -m 700 "$HOME/gemini-workspace" &&
  cd "$HOME/gemini-workspace" &&
  GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 gemini-harness --workspace-root "$PWD" init
```

Look for `"ok": true`. Your settings are in `$HOME/gemini-workspace/.harness/config.toml`. File browsers usually hide names that begin with a dot. Turn on **Show Hidden Files** to see `.harness`. `init` keeps an existing config. Use a text editor to change settings in that file. Nonempty `GEMINI_HARNESS_*` environment variables override matching settings. [Configuration example](../config.example.toml)

## Launch and check

In each new terminal that runs `gemini-harness`, run `export PATH="$HOME/.local/bin:$PATH"` first unless your shell already finds it. If you installed elsewhere, use that directory.

For local use, keep `host = "127.0.0.1"`, `public_url = "http://127.0.0.1:8765"`, and `trust_cloudflare = false`. The default addresses below are reachable from the harness computer. The dashboard stays local when you connect Gemini.

| What you want to open | Default address |
| --- | --- |
| Dashboard for viewing jobs and using emergency stop | [http://127.0.0.1:8766/](http://127.0.0.1:8766/) in a browser on the Linux computer |
| MCP connection for a local tool client | `http://127.0.0.1:8765/mcp` in the client settings |

### Without the desktop

On the Linux computer, start the harness in a terminal and leave it open.

```sh
cd "$HOME/gemini-workspace" && gemini-harness serve --no-desktop
```

Open the dashboard in a browser on that computer. For a terminal check, open a second terminal and run the following. Look for `"ok": true`.

```sh
cd "$HOME/gemini-workspace" && gemini-harness doctor --no-desktop
```

### With the isolated desktop

Install the [desktop dependencies](#desktop-dependencies), then run the following in a terminal on the harness computer. The `--local-only` flag skips tunnel startup. The config sets the listening address.

```sh
cd "$HOME/gemini-workspace" && gemini-harness start --local-only
```

In a second terminal, run `gemini-harness doctor` from the same folder. When Cua Driver is missing, the harness starts MCP and the dashboard and reports the desktop as skipped. A broken or incompatible driver can cause a desktop error.

### Stop the harness

Press **Ctrl+C** in the terminal running the harness. If you started `cloudflared` by hand for this session, press **Ctrl+C** in its terminal too. A dashboard-managed connector can continue running independently. Detached jobs can keep running after shutdown. If you started jobs, use the dashboard or look up their saved IDs and confirm each job has finished or stopped. [Job lifecycle](../internal/jobs/README.md#shutdown-and-recovery)

## Use a local MCP client

Choose Streamable HTTP in the client and enter `http://127.0.0.1:8765/mcp`. Get the local connection token by running the command below in a private terminal on the harness computer.

```sh
cd "$HOME/gemini-workspace" && gemini-harness auth show --reveal
```

In your client, use `operator_bearer_token` as the Bearer token in the `Authorization` header. This token works only for local requests. Keep the command output out of chat, logs, and shell history. To check the connection, call `inspect` with `{"name":"workspace_bootstrap","args":{}}` on v0.1.3 or later. On older builds, use `{"name":"workspace_bootstrap","args_json":"{}"}`. [Tool dispatch](architecture.md#tool-dispatch)

## Connect Gemini

Gemini Web needs an HTTPS address it can reach. A Cloudflare Tunnel gives Gemini that public address and forwards requests to the harness. The same Google account can use the linked app on Web and Mobile. Gemini inference uses your account without a separate Gemini API key or model API bill. Hosting and optional compute costs depend on your setup.

Google lists these requirements for custom apps: US location, age 18 or older, a personal Google account, English, and Gemini History enabled. Check that the account shows **Gemini Apps Developer Mode** before setting up an address. The repository records native Web and Mobile acceptance and OAuth refresh as **NOT RUN**. [Google account eligibility](https://support.google.com/gemini/answer/17209137) · [Native acceptance checklist](go-migration.md#native-gemini-acceptance-prompt)

### Create or reuse a named tunnel

Use a hostname on a domain you control in Cloudflare. In these examples, `mcp.example.com` stands for that hostname. Replace it everywhere with your real one. Choose the instructions that match how you run Cloudflare.

| Your tunnel | What to follow |
| --- | --- |
| A connector is already running on the harness computer and you manage it in Cloudflare Dashboard | [Use a dashboard-managed connector](#use-a-dashboard-managed-connector) |
| You want a new tunnel managed by local `cloudflared` config, or you already have one | [Set up a locally managed tunnel](#set-up-a-locally-managed-tunnel) |

### Use a dashboard-managed connector

1. In Cloudflare Dashboard, go to **Networking > Tunnels > your tunnel > Routes > Add route > Published application**. Choose your real hostname. In **Service URL**, enter `http://127.0.0.1:8765`. This assumes the connector runs on the harness computer and the harness uses the default MCP port.
2. [Set the harness public address](#set-ingress-and-the-oauth-origin). Keep your existing connector running. Its dashboard route needs no local credentials JSON or YAML.
3. Stop any instance of the harness you started earlier. Start just the harness using [the desktop-free command](#without-the-desktop) or [the local command with desktop](#with-the-isolated-desktop). Then [check the public address](#start-the-gateway-and-tunnel). [Cloudflare Dashboard tunnel guide](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/get-started/create-remote-tunnel/)

### Set up a locally managed tunnel

Install `cloudflared` on the harness computer. For a **new** tunnel, sign in to the account that owns the domain and create a tunnel from the Linux terminal. Record the tunnel UUID (its long identifier) and the path to the credentials JSON shown by `cloudflared`. [Cloudflare local tunnel guide](https://developers.cloudflare.com/tunnel/features/locally-managed-tunnels/create-local-tunnel/)

```sh
cloudflared tunnel login
cloudflared tunnel create gemini-mcp
```

For an **existing** locally managed tunnel, reuse its UUID, credentials JSON, and DNS route. The JSON and UUID must belong to the same tunnel. If you lost that file, [recover it before continuing](#recover-local-tunnel-credentials).

In your initialized workspace, put the credentials JSON at `.harness/private/cloudflared-credentials.json` with file permissions `0600`. Save the following as `.harness/private/cloudflared-config.yml`, also with permissions `0600`. Replace `<TUNNEL_UUID>` with your tunnel UUID, `/absolute/path/to/workspace` with the full folder path (run `pwd` inside it), and `mcp.example.com` with your real hostname.

```yaml
tunnel: <TUNNEL_UUID>
credentials-file: /absolute/path/to/workspace/.harness/private/cloudflared-credentials.json

ingress:
  - hostname: mcp.example.com
    service: http://127.0.0.1:8765
  - service: http_status:404
```

In your Linux terminal, validate the saved file. Create the DNS route only if the hostname has no route to this tunnel yet. Replace `gemini-mcp` with the name you used and `mcp.example.com` with your hostname. [Cloudflare ingress configuration](https://developers.cloudflare.com/tunnel/features/locally-managed-tunnels/configuration-file/)

```sh
cd "$HOME/gemini-workspace" &&
  cloudflared tunnel --config .harness/private/cloudflared-config.yml ingress validate
cloudflared tunnel route dns gemini-mcp mcp.example.com
```

### Set ingress and the OAuth origin

In the workspace's `.harness/config.toml`, edit these settings in place. Replace `mcp.example.com` with your real hostname. Use the HTTPS address without `/mcp` in this file. If you changed `port`, use the same port in the tunnel's service URL.

```toml
host = "127.0.0.1"
port = 8765
public_url = "https://mcp.example.com"
```

Forward port `8765` only. The entire origin needs to reach the harness so Gemini can discover it and open the approval page. Keep dashboard port `8766` local and keep the files under `.harness/private/` private. Leave `trust_cloudflare = false` unless your tunnel is the only remote route and only trusted processes can reach the local listener. [When to trust Cloudflare headers](../SECURITY.md#limit-public-exposure)

### Start the gateway and tunnel

For the dashboard-managed path, keep your connector running and start just the harness as described above. For a locally managed tunnel, stop the earlier local harness with **Ctrl+C** before choosing one of these options.

- **Without the desktop.** Start the harness using [the desktop-free command](#without-the-desktop). Once the local dashboard opens, start the tunnel in a second terminal.

  ```sh
  cd "$HOME/gemini-workspace" &&
    cloudflared tunnel --config .harness/private/cloudflared-config.yml run
  ```

- **With the isolated desktop.** With the desktop dependencies installed, let the supervisor start the local harness and `cloudflared` together.

  ```sh
  cd "$HOME/gemini-workspace" && gemini-harness start --tunnel
  ```

Leave the running terminals open while you link Gemini. In a separate terminal, check the HTTPS route before opening Gemini. If you use the desktop, omit `--no-desktop`. Look for `"ok": true` and successful `public_http` checks.

```sh
cd "$HOME/gemini-workspace" && gemini-harness doctor --no-desktop --public
```

### Link the custom app

1. **In Gemini Web**, open **Settings > Gemini Apps Developer Mode**, or go directly to `https://gemini.google.com/devmode`. Choose **Create new** and enter `https://mcp.example.com/mcp` using your real hostname. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)
2. Under **Authentication**, choose dynamic client registration. Check that the approval page is on your real tunnel hostname and shows the expected Google redirect. **In a private Linux terminal**, run this command. Enter only `operator_passphrase` on the harness approval page in your browser. Keep the output out of chat, logs, and shell history.

   ```sh
   cd "$HOME/gemini-workspace" && gemini-harness auth show --reveal
   ```

3. **In Gemini Web**, save the app and choose **Tool Schemas > Sync schema**. Leave Gemini's tool confirmations enabled. Continue with the first prompt below.

### Try your first prompt

In a new **Gemini Web chat**, `@`-mention the app you linked, then paste this prompt. You can use an empty workspace.

> Use the connected app to read its workspace summary (`workspace_bootstrap`). Tell me whether the read succeeded. Do not edit files or run commands.

Approve the read if Gemini asks. In Developer Mode, open the same app's **Event Log** and look for a successful tool call, usually `inspect` in the default catalog. The Event Log confirms whether Gemini used the harness. To check Mobile, use the same Google account and record it only after seeing an actual Mobile tool call. [Tool schemas and Event Log](https://developers.google.com/connected-apps/mcp/dev-mode/usage) · [Native acceptance checklist](go-migration.md#native-gemini-acceptance-prompt)

### Troubleshoot the connection

- **Cloudflare error 1033** means Cloudflare has no active connector for this tunnel. In Cloudflare Dashboard, check the tunnel's status and that its connector is running. For a locally managed tunnel, check the terminal running `cloudflared` and verify that the JSON's `TunnelID` matches `tunnel:` in the YAML. [Cloudflare error 1033](https://developers.cloudflare.com/support/troubleshooting/http-status-codes/cloudflare-1xxx-errors/error-1033/)
- **403 after approving consent on an older harness.** v0.1.2 fixed a consent failure when the browser sent `Origin: null`. Check `gemini-harness version`, [update the binary and restart](#update-checklist) if you are on an older build, then retry approval. Check the Event Log with [the first prompt](#try-your-first-prompt).
- **The app connects but its tools look stale.** In Gemini Web, open the app and choose **Tool Schemas > Sync schema**. Use this after an update or a change to `tool_mode`. [Gemini Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode/usage)

#### Recover local tunnel credentials

Use `cloudflared` 2022.3.0 or later and sign in to the Cloudflare account that owns the existing tunnel. The command below writes credentials for the same tunnel without rotating them. It refuses to overwrite an existing file. In a private terminal, replace `TUNNEL_UUID` with the UUID already in your YAML and choose a fresh filename under `.harness/private/`.

```sh
cd "$HOME/gemini-workspace" &&
  tunnel_uuid='TUNNEL_UUID' &&
  credentials="$PWD/.harness/private/cloudflared-recovered.json" &&
  (umask 077 && cloudflared tunnel token --cred-file "$credentials" "$tunnel_uuid")
```

Check privately that the new file's `TunnelID` matches the YAML. Set `credentials-file` to its absolute path, keep permissions `0600`, and restart the connector. Keep the JSON and its secret out of terminal output, chat, and logs. [Cloudflared credential command source](https://github.com/cloudflare/cloudflared/blob/master/cmd/cloudflared/tunnel/subcommands.go)

## Update checklist

Use this for an existing Go harness when the workspace and MCP URL stay the same. You can keep the same tunnel and Gemini app without reinstalling or linking again. For the older Python harness, follow the [cutover steps](#cut-over-an-existing-workspace).

- [ ] On the Linux computer, let any active jobs finish or save their IDs and stop them. Press **Ctrl+C** in the terminal running the harness. This also stops a tunnel started by `start --tunnel`. Leave a separate dashboard-managed connector running.
- [ ] In the Linux terminal, make sure your install directory is on `PATH`. For the default install, run `export PATH="$HOME/.local/bin:$PATH"`. Run `gemini-harness update`, then `gemini-harness version`. The updater can install only the latest published release. Check that the version you need is [published](https://github.com/LazyGreed/gemini-harness/releases/latest) before counting on a new feature. The updater checks the release checksum and replaces the executable in place. Install in a protected directory you own, such as `$HOME/.local/bin`.
- [ ] Restart with the same workspace, `public_url`, and launch command. If you used a separately started local connector and stopped it, start it again. [Launch options](#launch-and-check) · [Tunnel launch](#start-the-gateway-and-tunnel)
- [ ] **In Gemini Web**, open the existing app and choose **Tool Schemas > Sync schema**.
- [ ] `@`-mention that app, [try the read-only prompt](#try-your-first-prompt), and confirm the call in **Event Log**. If you saved a job ID, look up that same ID before starting a replacement job.

## Workspace network access

On v0.1.3 or later, shell commands, code runs, background jobs, and workflow checks share one workspace setting. They run without host IP network access by default. Some tools need the internet to download dependencies or data. Enable host networking only if you also want commands to reach services on the harness computer (`localhost`) and its local network.

To opt in, edit `.harness/config.toml` in the workspace. Set `allow_network = true` and restart the harness. Set it back to `false` and restart to turn it off. The launch environment can override it with `GEMINI_HARNESS_ALLOW_NETWORK`. Queued jobs use the setting when they launch. Running jobs keep the setting they started with until they exit. The isolated desktop keeps its own network restrictions. [Network access details](../SECURITY.md#workspace-and-compute)

## Register a public GitHub project

On v0.1.3 or later, you can register a public GitHub project while workspace commands stay offline. In Gemini Web, `@`-mention the connected app and paste this example using the URL of the public project you want to share.

> Register https://github.com/LazyGreed/gemini-harness as a workspace project. Tell me the folder path and project ID.

Approve the request if Gemini asks. The harness downloads the public repository into a new folder named after it. Repeating the same request for the matching checkout returns the same project ID. If shell commands, code runs, or background jobs are active or queued in the full workspace, wait for them to finish before retrying. Use an `https://github.com/OWNER/REPO` address. Private repositories require a separate local checkout. [Project registration details](../internal/workflow/README.md#register-a-project)

### Unregister a project

On v0.1.3 or later, you can remove a project from the harness list while keeping the checkout, its files, and the existing task history. You can register the same URL again later.

- [ ] In Gemini Web, `@`-mention the app and ask: “List my registered project entries and show their exact project IDs.”
- [ ] Find the entry you want to remove. Ask: “Unregister project ID `PROJECT_ID`,” replacing `PROJECT_ID` with that exact ID. Use the ID shown by the app. Approve the request if Gemini asks.
- [ ] Ask Gemini to list the registered entries again and check that the entry is gone.

## Build from source

Install Go 1.25 or later. From a Linux terminal, run these commands in a directory where you want to keep the source copy.

```sh
git clone https://github.com/LazyGreed/gemini-harness.git &&
  cd gemini-harness &&
  go build -o .harness/gemini-harness ./cmd/gemini-harness &&
  export PATH="$PWD/.harness:$PATH"
```

## Desktop dependencies

The optional desktop opens a separate browser for test pages. On Linux, install Xvfb, xkbcomp, a D-Bus session daemon, `gdbus`, AT-SPI2, and a supported browser. Desktop end-to-end testing currently covers Linux x86-64. The driver looks for Chromium at `/usr/lib/chromium/chromium` or `/usr/lib64/chromium-browser/chromium-browser`, and Chrome at `/opt/google/chrome/chrome`.

Install Cua Driver for your Linux architecture on your `PATH`, or put it at `.harness/bin/cua-driver` in the workspace to give it precedence. Protect the executable and its parent directories from group and world writes. Launcher symlinks can resolve to a protected install on `PATH` or to the protected `.harness/cua-driver/` workspace tree. The harness has been tested with Cua Driver 0.73.1. A driver with different embedded CLI schemas or Unix socket protocol can fail when first called. [Cua Driver releases](https://github.com/trycua/cua/releases)

Check `gemini-harness desktop status` from the workspace. Use `gemini-harness desktop start` to explicitly start the desktop after installing the driver. Put a fixture such as `index.html` in `.harness/private/desktop-fixtures/`. Open `http://127.0.0.1:8766/` **inside the isolated browser** to see the fixtures served read-only. A self-contained `data:` page also works. In your regular browser on the Linux computer, that same address opens the dashboard. [Desktop and evidence limits](gemini-limitations.md#desktop-and-evidence)

## Resume job admission

After an emergency stop or an unclean shutdown, a normal restart can leave new jobs paused. Review the **Jobs** section of the local dashboard before resetting. If you used emergency stop, confirm that the stop was saved and cancellation finished. An unclean shutdown can pause jobs even without a saved emergency stop.

1. Press **Ctrl+C** in the terminal running the harness. If you normally use `start --tunnel`, stop that supervisor and wait for it to exit.
2. In your Linux terminal, use the same workspace to run the reset. This starts the gateway and local dashboard without starting a tunnel. If you normally run `serve` with the isolated desktop, omit `--no-desktop`.

   ```sh
   cd "$HOME/gemini-workspace" && gemini-harness serve --reset-job-stop --no-desktop
   ```

3. In the dashboard's **Jobs** section, confirm that new jobs are accepted again.
4. To return to `start --tunnel`, press **Ctrl+C** to stop the temporary gateway. Wait for it to exit, then run `gemini-harness start --tunnel` from the same workspace. In a second terminal, run `gemini-harness doctor --public` from that workspace and confirm that `public_http` checks pass. For a desktop-free setup with a separately running connector, use `gemini-harness doctor --no-desktop --public`.

## Cut over an existing workspace

1. While the Python service still manages its jobs, let them finish or stop them by ID. Verify their final states. The Go harness opens a separate job store.
2. Stop legacy writers. Keep protected backups of the configuration, OAuth files and SQLite database, project and task database, ledgers, job logs, artifacts, and desktop evidence. Keep the workspace context Markdown files. Review old settings and `GEMINI_HARNESS_*` overrides before starting the Go harness.
3. Start the Go harness on the final intended origin. Reconnect the old Gemini app or link a Go test app and complete fresh OAuth approval. Go uses its own grants and client registrations. Use the Go operator Bearer for local clients. Re-register the repository entries and tasks you still need and keep the old records for reference. [Cutover rehearsal](go-migration.md#before-testing-or-switching-runtimes)
