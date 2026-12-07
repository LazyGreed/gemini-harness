# Multi-User Admin Hub & Tailscale Guide (`v0.2.3`)

Run **one** admin-managed Gemini Harness port (`127.0.0.1:8765`) for multiple Linux users while strictly isolating every user to their own `/home/<user>` directory and UID.

## Architecture

Instead of running one monolithic root worker, `gemini-harness` uses privilege separation:

```mermaid
flowchart TB
    G["Gemini Web (Alice / Bob)"] -->|"HTTPS /mcp (1 port)"| T["Tailscale Funnel / Cloudflare Tunnel / Reverse Proxy"]
    T -->|"127.0.0.1:8765"| H["gemini-harness-hub (Auth + Router)"]

    H -->|"Verify Bearer Token -> allow_users + uid >= 1000"| A{"Resolve Linux User"}
    H -.->|"Auto-wake if socket missing"| S["systemd: systemctl start gemini-harness@%i"]

    A -->|"token -> alice"| SA["/run/gemini-harness/alice/mcp.sock (0660 alice:hub)"]
    A -->|"token -> bob"| SB["/run/gemini-harness/bob/mcp.sock (0660 bob:hub)"]

    subgraph WA["gemini-harness@alice (User=alice, ProtectHome=tmpfs)"]
        DA["Worker (--workspace-root /home/alice/gemini-workspace)"] --> FA["/home/alice/gemini-workspace ONLY"]
    end

    subgraph WB["gemini-harness@bob (User=bob, ProtectHome=tmpfs)"]
        DB["Worker (--workspace-root /home/bob/gemini-workspace)"] --> FB["/home/bob/gemini-workspace ONLY"]
    end

    SA --> DA
    SB --> DB
```

### Security Invariants

- The hub never executes user code; workers never run as `root` (`min_uid = 1000` enforced, `root` forbidden in `allow_users` and `[tokens]`).
- Each worker runs under its own Linux user (`User=%i`, `Group=%i`) with systemd confinement (`ProtectHome=tmpfs`, `BindPaths=/home/%i`, `PrivateTmp=yes`, `NoNewPrivileges=yes`).
- Per-user runtime directories are `0750 <user>:gemini-harness-hub` and Unix sockets are `0660`, preventing cross-user socket access.
- `--trusted-proxy` is only permitted with `--unix-socket` and is rejected on TCP listeners.

---

## 1. Admin Installation

```bash
# Create the shared hub group
sudo groupadd --system gemini-harness-hub

# Install /usr/local/bin/gemini-harness, /etc/gemini-harness/hub.toml,
# /etc/systemd/system/gemini-harness-hub.service, and
# /etc/systemd/system/gemini-harness@.service
sudo /home/k/.local/bin/gemini-harness install-system \
  --listen 127.0.0.1:8765 \
  --public-url https://mcp.yourdomain.com \
  --allow-users alice,bob
```

Edit `/etc/gemini-harness/hub.toml` (`0600`) to bind each user's bearer token to their Linux username:

```toml
listen = "127.0.0.1:8765"
public_url = "https://mcp.yourdomain.com"
socket_dir = "/run/gemini-harness"
min_uid = 1000
wake_timeout_sec = 5
allow_users = ["alice", "bob"]

[tokens]
"alice-long-random-token" = "alice"
"bob-long-random-token" = "bob"
```

Reload systemd and start the hub:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now gemini-harness-hub.service
curl -sS http://127.0.0.1:8765/healthz
```

On the first authenticated request for `alice`, the hub automatically starts `gemini-harness@alice.service`, waits for `/run/gemini-harness/alice/mcp.sock`, and streams HTTP/SSE traffic over the Unix socket.

---

## 2. Exposing via Tailscale (Serve or Funnel)

Gemini Harness supports both **Tailscale Funnel** (public HTTPS for Gemini Web) and **Tailscale Serve** (private tailnet HTTPS) as first-class alternatives to Cloudflare Tunnel.

### Hub Mode

```bash
# Public HTTPS (for Gemini Web):
sudo tailscale funnel --bg http://127.0.0.1:8765

# Or private tailnet HTTPS only:
sudo tailscale serve --bg http://127.0.0.1:8765
```

### Single-User Mode

```bash
# Public HTTPS via Tailscale Funnel (supervised alongside serve):
gemini-harness start --tailscale-funnel

# Private tailnet HTTPS via Tailscale Serve:
gemini-harness start --tailscale
```

---

## 3. Removing the Hub

To completely remove the system-wide hub while leaving any user-managed `~/.config/systemd/user/gemini-harness.service` and `/home/<user>` data untouched:

```bash
# 1. Stop and disable the hub and any running per-user workers
sudo systemctl disable --now gemini-harness-hub.service
sudo systemctl stop 'gemini-harness@*.service'

# 2. Remove systemd units, hub config, and runtime sockets
sudo rm -f /etc/systemd/system/gemini-harness-hub.service \
           /etc/systemd/system/gemini-harness@.service
sudo rm -rf /etc/gemini-harness /run/gemini-harness
sudo systemctl daemon-reload

# 3. Optional: remove system binary, hub group, and Tailscale Funnel rule
sudo rm -f /usr/local/bin/gemini-harness
sudo groupdel gemini-harness-hub 2>/dev/null || true
sudo tailscale funnel --https=443 off 2>/dev/null || true
```
