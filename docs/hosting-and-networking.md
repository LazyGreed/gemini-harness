# Hosting, Networking, and Self-Update Guide

Gemini Harness separates every network boundary onto an explicit loopback port so you can expose only the endpoints a client needs over HTTPS while keeping dashboards and admin controls strictly local.

---

## Port Map and Security Boundaries

| Default Port | Service | Started by | Bind Default | Should Expose Publicly? |
| :--- | :--- | :--- | :--- | :--- |
| `8765` | MCP Streamable HTTP Gateway (`/mcp`, OAuth 2.1 + PKCE) | `gemini-harness serve` / `start` / `hub` | `127.0.0.1:8765` | **Yes** (only via HTTPS: Cloudflare Tunnel, Tailscale Funnel, or TLS reverse proxy) |
| `8766` | Control Center Dashboard (SSE, Emergency Stop, Settings) | `gemini-harness serve` / `start` | `127.0.0.1:8766` | **No** (keep loopback or SSH tunnel only) |
| `8767` | Standalone Team Board HTTP API (`/healthz`, `/v1/teamboard/call`) | `gemini-harness teamboard serve` | `127.0.0.1:8767` | **Optional** (via HTTPS when hosting cross-MCP remote boards; requires bearer tokens) |
| `8768` | Team Board Browser UI | `teamboard serve --ui-listen` or `teamboard ui` | `127.0.0.1:8768` | **No** (loopback enforced unless `--allow-non-loopback` is explicitly set) |
| `9222` | Chromium CDP / Firefox BiDi (external browser) | User browser process | `127.0.0.1:9222` | **No** (`cdp_url` rejects non-loopback addresses) |

---

## Hosting Mode 1: Single-User Local Only

Use this when connecting a local MCP client on the same Linux machine (no internet exposure).

```sh
mkdir -p -m 700 "$HOME/gemini-workspace"
GEMINI_HARNESS_PUBLIC_URL=http://127.0.0.1:8765 \
  GEMINI_HARNESS_TRUST_CLOUDFLARE=false \
  gemini-harness --workspace-root "$HOME/gemini-workspace" init

gemini-harness --workspace-root "$HOME/gemini-workspace" serve --no-desktop
```

Retrieve the local operator token in a private terminal:

```sh
gemini-harness --workspace-root "$HOME/gemini-workspace" auth show --reveal
```

Connect your local client to `http://127.0.0.1:8765/mcp` with `Authorization: Bearer <operator_bearer_token>`.

---

## Hosting Mode 2: Single-User + Cloudflare Tunnel (Recommended for Gemini Web)

Gemini Web requires a reachable HTTPS origin with a valid certificate matching `public_url` in `.harness/config.toml`.

### 1. Configure `.harness/config.toml`

```toml
workspace_root = "/home/you/gemini-workspace"
host = "127.0.0.1"
port = 8765
public_url = "https://mcp.example.com"
trust_cloudflare = true
dashboard_port = 8766
```

### 2. Route `cloudflared` Ingress (`~/.cloudflared/config.yml`)

```yaml
tunnel: <TUNNEL_UUID>
credentials-file: /home/you/.cloudflared/<TUNNEL_UUID>.json

ingress:
  - hostname: mcp.example.com
    service: http://127.0.0.1:8765
  # Optional: expose a standalone Team Board on a second subdomain
  - hostname: board.example.com
    service: http://127.0.0.1:8767
  - service: http_status:404
```

### 3. Run as a Persistent User `systemd` Service

Create `~/.config/systemd/user/gemini-harness.service`:

```ini
[Unit]
Description=Gemini Harness with Cloudflare Tunnel
After=network-online.target

[Service]
Type=simple
WorkingDirectory=%h/gemini-workspace
Environment="PATH=%h/.local/bin:%h/.cargo/bin:/usr/local/cuda/bin:/opt/cuda/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
ExecStart=%h/.local/bin/gemini-harness start --tunnel
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
```

Enable and verify:

```sh
systemctl --user daemon-reload
systemctl --user enable --now gemini-harness.service
gemini-harness --workspace-root "$HOME/gemini-workspace" doctor --public --no-desktop
```

---

## Hosting Mode 3: Single-User + Tailscale Serve / Funnel

- **Private Tailnet only (Tailscale Serve):**
  ```sh
  gemini-harness --workspace-root "$HOME/gemini-workspace" start --tailscale
  ```
- **Public HTTPS for Gemini Web (Tailscale Funnel):**
  Set `public_url = "https://<machine>.<tailnet>.ts.net"` and `trust_cloudflare = false` in `.harness/config.toml`, then run:
  ```sh
  gemini-harness --workspace-root "$HOME/gemini-workspace" start --tailscale-funnel
  ```

---

## Hosting Mode 4: Standalone Team Board Server (`systemd`)

To keep a remote Team Board running independently of any single MCP server restart, run `teamboard serve` in its own user service with a dedicated `--data-dir`:

```ini
[Unit]
Description=Gemini Harness Standalone Team Board
After=network-online.target

[Service]
Type=simple
ExecStart=%h/.local/bin/gemini-harness teamboard serve \
  --listen 127.0.0.1:8767 \
  --data-dir %h/.local/share/gemini-harness/teamboard-remote \
  --max-messages 500 \
  --default-lease-sec 900
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
```

Expose `http://127.0.0.1:8767` behind Cloudflare Tunnel, Tailscale Funnel, or Caddy (`reverse_proxy 127.0.0.1:8767`). Health probe: `GET /healthz` returns `200 OK`.

---

## Hosting Mode 5: Multi-User Hub (One Port, OS-User Isolation)

For shared Linux servers hosting multiple developers behind one HTTPS origin (`127.0.0.1:8765`), use `gemini-harness install-system` and `gemini-harness hub`. Each Linux user runs in an isolated systemd worker (`User=%i`, `ProtectHome=tmpfs`, `BindPaths=/home/%i`, `0660` Unix socket).

See the full runbook in [docs/multi-user-hub.md](multi-user-hub.md).

---

## Self-Update Architecture (`gemini-harness update`)

Running `gemini-harness update` replaces the installed Linux executable in place without restarting running services or modifying workspace state:

1. **Permission and symlink verification:** Refuses to update if the executable is a symlink, not owned by the current user, or if the binary or any ancestor directory is world-writable or writable by a shared group (single-user private groups under Linux UPG `0002` umask are permitted).
2. **Early SHA-256 short-circuit:** Downloads `SHA256SUMS` first (`<= 1 MiB`) and compares against the installed binary's SHA-256. If already current, exits immediately without downloading the binary.
3. **Compressed asset preference:** Prefers `gemini-harness_linux_<arch>.gz` (stripped with `-ldflags="-s -w"` and compressed with `gzip -9`, roughly 72% smaller on the wire than unstripped raw binaries) when listed in `SHA256SUMS`, verifying both compressed and decompressed SHA-256 digests.
4. **Parallel HTTP range downloads:** When the release CDN advertises `Accept-Ranges: bytes` and the asset is `>= 2 MiB`, `FetchHTTPS` splits the transfer into 4 concurrent range workers (`206 Partial Content`) with automatic fallback to single-stream HTTPS and a 5-minute timeout.
5. **Atomic replacement:** Writes verified bytes to a sibling temp file and renames atomically into place.

After updating, restart your running service so the new binary takes effect:

```sh
gemini-harness update
systemctl --user restart gemini-harness.service
```
