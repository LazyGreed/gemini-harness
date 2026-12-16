# Autonomous Agent Setup Guide

Deterministic procedure for installing, initializing, and verifying `gemini-harness` on Linux (`amd64` or `arm64`).

## 1. Prerequisites
- Linux (`amd64` or `arm64`), `git`, `curl`
- `bwrap` (Bubblewrap) for default `execution_mode = "sandbox"` (optional if operator explicitly sets `execution_mode = "host"`)

## 2. Install Binary (SHA-256 Verified)
```sh
curl -fsSL https://github.com/LazyGreed/gemini-harness/releases/latest/download/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
gemini-harness version
```

## 3. Initialize Confined Workspace
```sh
mkdir -p -m 700 "$HOME/gemini-workspace"
cd "$HOME/gemini-workspace"
GEMINI_HARNESS_PUBLIC_URL="http://127.0.0.1:8765" gemini-harness --workspace-root "$PWD" init
```
Verify `.harness/private/` has mode `0700` and `.harness/config.toml` uses `execution_mode = "sandbox"`.

## 4. Start Gateway
- **Local only:** `gemini-harness serve --no-desktop`
- **Cloudflare Tunnel:** configure `.harness/private/cloudflared-config.yml` and `public_url` in `.harness/config.toml`, then run `gemini-harness start --tunnel`
- **Tailscale Funnel:** `gemini-harness start --tailscale-funnel`

## 5. Verify Health
```sh
gemini-harness doctor --no-desktop
```
Confirm exit code `0`, Control Center reachable on `http://127.0.0.1:8766/`, and zero permission warnings.
