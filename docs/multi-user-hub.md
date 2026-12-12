# Multi-User Admin Hub & Tailscale Guide (`v0.3.1`)

Run **one** admin-managed port (`127.0.0.1:8765`) for multiple Linux users while isolating each user to their own UID and `/home/<user>/gemini-workspace`.

## Architecture

```mermaid
flowchart TB
    G["Gemini Web (Alice / Bob)"] -->|"HTTPS /mcp (1 port)"| T["Tailscale Funnel / Cloudflare Tunnel / Reverse Proxy"]
    T -->|"127.0.0.1:8765"| H["gemini-harness-hub (OAuth 2.1 + PKCE + Router)"]

    H -->|"Verify OAuth / Bearer Token -> allow_users + uid >= 1000"| A{"Resolve Linux User"}
    H -.->|"Auto-wake if socket missing"| S["systemd: systemctl start gemini-harness@%i"]
    UI["Hub Admin Dashboard (:8766 loopback)"] -.-> H

    A -->|"alice"| SA["/run/gemini-harness/alice/mcp.sock (0660 alice:hub)"]
    A -->|"bob"| SB["/run/gemini-harness/bob/mcp.sock (0660 bob:hub)"]

    subgraph WA["gemini-harness@alice (User=alice, ProtectHome=tmpfs)"]
        DA["Worker (--workspace-root /home/alice/gemini-workspace)"]
    end

    subgraph WB["gemini-harness@bob (User=bob, ProtectHome=tmpfs)"]
        DB["Worker (--workspace-root /home/bob/gemini-workspace)"]
    end

    SA --> DA
    SB --> DB
```

### Security Invariants

- The hub never executes user code; workers never run as `root` (`min_uid = 1000` enforced; `root` rejected in `allow_users` and `[tokens]`).
- Each worker runs as `User=%i`, `Group=%i` with `ProtectHome=tmpfs`, `BindPaths=/home/%i`, `PrivateTmp=yes`, `NoNewPrivileges=yes`, and `--workspace-root /home/%i/gemini-workspace`.
- Per-user worker units use `RuntimeDirectoryMode=0700`, `UMask=0077`, no shared `gemini-harness-hub` supplementary group, `--no-desktop`, and disable the loopback Control Center in Hub/Unix-socket mode.
- `--trusted-proxy` is valid only with `--unix-socket` and is refused on TCP listeners.
- OAuth 2.1 consent uses single-use `SameSite=Strict` CSRF cookies and per-IP rate limiting.

## 1. Admin Installation

```bash
sudo groupadd --system gemini-harness-hub
sudo gemini-harness install-system \
  --listen 127.0.0.1:8765 \
  --public-url https://mcp.yourdomain.com \
  --allow-users alice,bob

# Generate per-user access secrets cleanly via CLI (no manual TOML editing)
sudo /usr/local/bin/gemini-harness hub add-user alice
sudo /usr/local/bin/gemini-harness hub add-user bob

sudo systemctl daemon-reload
sudo systemctl enable --now gemini-harness-hub.service
curl -sS http://127.0.0.1:8765/healthz
```

### Hub Admin CLI & Live Reload

```bash
sudo gemini-harness hub add-user <user>        # Add user + generate secret
sudo gemini-harness hub rotate-token <user>    # Replace secret + purge OAuth grants
sudo gemini-harness hub revoke-user <user>     # Remove user + purge OAuth grants
sudo systemctl kill -s HUP gemini-harness-hub  # Reload hub.toml live without disconnecting users
```

Optional `/etc/gemini-harness/hub.toml` settings:
- `idle_timeout_min = 30`: automatically stops idle `gemini-harness@<user>` workers when `pty_active == 0`.
- `dashboard_listen = "127.0.0.1:8766"` + `dashboard_token = "..."`: enables the authenticated loopback-only Hub Admin Dashboard (`/`, `/api/status`, one-click reload and stop; `dashboard_token` is required when `dashboard_listen` is set).
- `trusted_proxy_cidrs = [...]` / `trust_cloudflare = false`: optional reverse-proxy IP trust settings for per-client OAuth rate limiting.

### Per-User Configuration

Each user can place custom settings in `/home/<user>/gemini-workspace/.harness/config.toml` (`disable_desktop = true`, `enable_pi_extensions = true`, `allow_git = true`, `allow_network = true`, etc.) and reload from chat via `config_reload` or with `pkill -HUP -u "$USER" -f 'gemini-harness.*serve'`.

## 2. Tailscale Serve & Funnel

```bash
# Hub mode: public HTTPS for Gemini Web
sudo tailscale funnel --bg http://127.0.0.1:8765

# Single-user mode (supervised alongside serve)
gemini-harness start --tailscale-funnel   # Public HTTPS (Gemini Web)
gemini-harness start --tailscale          # Private tailnet HTTPS only
```

## 3. Removing the Hub

Leaves any user-managed `~/.config/systemd/user/gemini-harness.service` and `/home/<user>` files untouched:

```bash
sudo systemctl disable --now gemini-harness-hub.service
sudo systemctl stop 'gemini-harness@*.service'
sudo rm -f /etc/systemd/system/gemini-harness-hub.service \
           /etc/systemd/system/gemini-harness@.service
sudo rm -rf /etc/gemini-harness /run/gemini-harness /var/lib/gemini-harness
sudo systemctl daemon-reload

# Optional: remove system binary, group, and Tailscale Funnel rule
sudo rm -f /usr/local/bin/gemini-harness
sudo groupdel gemini-harness-hub 2>/dev/null || true
sudo tailscale funnel --https=443 off 2>/dev/null || true
```
