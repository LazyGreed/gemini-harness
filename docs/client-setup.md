# Multi-Client Setup Guide

`gemini-harness` exposes the exact same **6 compact MCP tools** (`describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run`) over both **Streamable HTTP** (`GET`/`POST`/`DELETE /mcp` with OAuth 2.1 + PKCE) and native **`stdio`** (`gemini-harness stdio`), governed by [RFC-0009](rfcs/RFC-0009-multi-client-mcp-transports-and-oauth.md).

Because all 35 core operations are multiplexed behind 6 top-level tools, `gemini-harness` fits comfortably inside tool-count-constrained clients (such as Cursor, Windsurf, and Claude Web) without bloating system prompts.

---

## Fast Track: `gemini-harness client` CLI

You can inspect, print, write, or verify client configurations directly from the CLI:

```sh
# List all supported targets
gemini-harness client list

# Preview a copy-paste snippet (read-only: creates zero .harness/ files)
gemini-harness client print <target> [--transport stdio|http] [--scope user|project] [--url URL]

# Preview planned file changes without writing
gemini-harness client setup <target> [--transport stdio|http] [--scope user|project] --dry-run

# Atomically merge into the client's config file
gemini-harness client setup <target> [--transport stdio|http] [--scope user|project]

# Verify local config syntax and endpoint/OAuth metadata reachability (read-only)
gemini-harness client check <target> [--url URL]
```

You can also copy ready-to-paste client snippets from the local Control Center **Connections** page (`http://127.0.0.1:8766/`).

### Choosing a Transport

| Transport | When to Use | Command / Endpoint |
| :--- | :--- | :--- |
| **`stdio` (default for local clients)** | Local CLI/IDE clients on the same Linux host. Zero port management; auto-proxies to a running `gemini-harness serve` daemon (sharing Control Center, background jobs, and Team Board) or runs in-process (`--direct`) if no daemon is running. | `gemini-harness stdio` (or `--direct` / `--connect http://127.0.0.1:8765/mcp`) |
| **Streamable HTTP (loopback)** | Local clients connecting to a running `gemini-harness serve` over HTTP using Bearer auth (`GEMINI_HARNESS_BEARER_TOKEN`) or RFC 8252 loopback OAuth 2.1 (`codex mcp login`, etc.). | `http://127.0.0.1:8765/mcp` |
| **Streamable HTTP (remote HTTPS)** | Web clients (Gemini Web, Claude Web, ChatGPT Web) over Cloudflare Tunnel or Tailscale Funnel with OAuth 2.1 + PKCE (`S256`) + DCR. | `https://<public-host>/mcp` |

> **Security & Secret Hygiene (`RFC-0009`):** Never commit raw `operator_bearer_token` values into repository-scoped config files (`.mcp.json`, `.agents/mcp_config.json`, `.codex/config.toml`, `.pi/mcp.json`, `.gemini/settings.json`, `.cursor/mcp.json`). For `--scope project`, always use `stdio` or environment-variable indirection (`GEMINI_HARNESS_BEARER_TOKEN`).

---

## Client Support Matrix

| Client | Target ID | Recommended Transport | Auth | Config Path / Entrypoint |
| :--- | :--- | :--- | :--- | :--- |
| **Gemini Web** | *(web)* | Streamable HTTP (HTTPS) | OAuth 2.1 + PKCE + DCR / static | Gemini Web Connected Apps (`<public_url>/mcp`) |
| **Claude Web** | `claude-web` | Streamable HTTP (HTTPS) | OAuth 2.1 + PKCE (`S256`) + DCR | `claude.ai` / `claude.com` Connectors (`<public_url>/mcp`) |
| **ChatGPT Web** | `chatgpt` | Streamable HTTP (HTTPS) | OAuth 2.1 + PKCE + DCR | `chatgpt.com` Connector UI (`<public_url>/mcp`) |
| **Claude Code** | `claude-code` | `stdio` or Streamable HTTP | `stdio`, Bearer, or loopback OAuth DCR | `~/.claude.json` (user), `.mcp.json` (project), `claude mcp add` |
| **Claude Desktop** | `claude-desktop` | `stdio` (local) or `claude.ai` (remote) | `stdio` or OAuth 2.1 | `~/.config/Claude/claude_desktop_config.json` (Linux) |
| **Antigravity CLI & Desktop** | `antigravity` | `stdio` or Streamable HTTP (`serverUrl`) | `stdio` or loopback Bearer | `~/.gemini/config/mcp_config.json` (user), `.agents/mcp_config.json` (project), `agy mcp add` |
| **OpenAI Codex (CLI / App)** | `codex` | `stdio` or Streamable HTTP (TOML) | `stdio`, `bearer_token_env_var`, or `codex mcp login` | `~/.codex/config.toml` (user), `.codex/config.toml` (project), `codex mcp add` |
| **Pi (CLI / SDK)** | `pi` | `stdio` or Streamable HTTP (`pi-mcp-adapter`) | `stdio`, Bearer, or loopback OAuth DCR | `~/.pi/agent/mcp.json` (user), `.pi/mcp.json` (project) |
| **Gemini CLI** | `gemini-cli` | `stdio` or Streamable HTTP | `stdio`, Bearer, or loopback OAuth DCR | `~/.gemini/settings.json` (user), `.gemini/settings.json` (project) |
| **Cursor** | `cursor` | `stdio` or Streamable HTTP | `stdio`, Bearer, or loopback OAuth DCR | `~/.cursor/mcp.json` (user), `.cursor/mcp.json` (project) |
| **Windsurf** | `windsurf` | `stdio` or Streamable HTTP | `stdio`, Bearer, or loopback OAuth DCR | `~/.codeium/windsurf/mcp_config.json` |
| **VS Code / Copilot** | `vscode` | `stdio` or Streamable HTTP | `stdio`, Bearer, or loopback OAuth DCR | `~/.copilot/mcp-config.json` (user), `.mcp.json` (workspace), `.vscode/mcp.json` (legacy) |

---

## Remote Web Clients

All remote web clients require exposing port `8765` over HTTPS via Cloudflare Tunnel (`gemini-harness start --tunnel`) or Tailscale Funnel (`gemini-harness start --tailscale-funnel`) with `public_url` set to your exact HTTPS origin in `.harness/config.toml`. See [Hosting & Networking](hosting-and-networking.md) for tunnel setup.

### 1. Claude Web (`claude.ai` / `claude.com`)

`gemini-harness` allowlists `https://claude.ai/api/mcp/auth_callback` and `https://claude.com/api/mcp/auth_callback` (plus origins `https://claude.ai` and `https://claude.com`), supports `GET`/`POST`/`DELETE /mcp`, defaults `refresh_token` for public (`none`) PKCE `S256` clients, and serves both `/.well-known/oauth-authorization-server` and `/.well-known/oauth-authorization-server/mcp`.

1. Print and verify your endpoint:
   ```sh
   gemini-harness client print claude-web --url https://mcp.example.com/mcp
   gemini-harness client check claude-web --url https://mcp.example.com/mcp
   ```
2. In **claude.ai → Settings → Connectors → Add custom connector**:
   - **Name:** `gemini-harness`
   - **Remote MCP server URL:** `https://mcp.example.com/mcp`
   - Leave static client ID/secret empty (Claude uses OAuth 2.1 Dynamic Client Registration + PKCE `S256`).
3. Click **Connect** and approve the OAuth consent prompt.

> **Cloudflare Bot Fight Mode Caveat:** If you front `gemini-harness` with a Cloudflare Tunnel on a zone where **Bot Fight Mode** or **Super Bot Fight Mode** is enabled, Cloudflare may challenge or block Anthropic's server-side OAuth discovery, DCR, token exchange, or `/mcp` requests with `403 Forbidden` or an HTML challenge page.
> - **Fix (Cloudflare):** Disable Bot Fight Mode for the MCP hostname, or add a WAF Skip rule for paths `/.well-known/*`, `/oauth/*`, and `/mcp` (note: free-tier Bot Fight Mode cannot always be bypassed by WAF custom rules—use a dedicated zone or disable it).
> - **Alternative:** Use Tailscale Funnel (`gemini-harness start --tailscale-funnel`), which does not inject bot challenges.

---

### 2. ChatGPT Web (`chatgpt.com`)

`gemini-harness` allowlists `https://chatgpt.com/connector_platform_oauth_redirect`, `https://chatgpt.com/connector/oauth/<callback_id>`, and origin `https://chatgpt.com`, with full `GET`/`POST`/`DELETE /mcp` and `Mcp-Session-Id` CORS headers.

1. Print and verify your endpoint:
   ```sh
   gemini-harness client print chatgpt --url https://mcp.example.com/mcp
   gemini-harness client check chatgpt --url https://mcp.example.com/mcp
   ```
2. In **ChatGPT → Settings → Connectors (or Apps / Developer Mode) → Create**:
   - **MCP Server URL:** `https://mcp.example.com/mcp`
   - **Authentication:** OAuth 2.1 (PKCE + DCR).
3. Complete the OAuth flow when prompted.

---

### 3. Gemini Web (`gemini.google.com`)

Gemini Web is the reference Streamable HTTP client for `gemini-harness`.

1. Start your gateway with Cloudflare Tunnel or Tailscale Funnel and set `public_url = "https://mcp.example.com"` in `.harness/config.toml`.
2. In Gemini Web, add `<public_url>/mcp` as a Connected App / MCP server and complete OAuth 2.1 + PKCE sign-in.
3. For detailed first-time walkthroughs, static vs DCR client options, and tunnel diagnostics, see [Setup & Tunnel Guide](gemini-setup.md).

---

## Local CLI, Desktop & IDE Clients

For all local clients below, ensure `gemini-harness` is on your `PATH` (or replace `"gemini-harness"` with an absolute path such as `"/home/<user>/.local/bin/gemini-harness"`).

If you use Streamable HTTP over loopback instead of `stdio`, retrieve your operator bearer token safely into an environment variable (never paste it into committed files):

```sh
export GEMINI_HARNESS_BEARER_TOKEN="$(gemini-harness auth show --reveal | awk '/operator_bearer_token/ {print $NF}')"
```

---

### 4. Claude Code

**Automatic setup:**
```sh
gemini-harness client setup claude-code --transport stdio --scope user
```

**CLI (`claude mcp add`):**
```sh
# Recommended: native stdio (auto-proxies to running daemon or starts in-process)
claude mcp add --transport stdio gemini-harness -- gemini-harness stdio

# Alternative: Streamable HTTP with loopback Bearer header (user scope)
claude mcp add --transport http gemini-harness http://127.0.0.1:8765/mcp \
  --header "Authorization: Bearer ${GEMINI_HARNESS_BEARER_TOKEN}"
```

**Project-scoped `.mcp.json` (safe to commit — zero secrets):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "type": "stdio",
      "command": "gemini-harness",
      "args": ["stdio"]
    }
  }
}
```

**User-scoped `~/.claude.json` (HTTP example):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "type": "http",
      "url": "http://127.0.0.1:8765/mcp"
    }
  }
}
```
*(When omitting a static `Authorization` header on loopback HTTP, Claude Code can authenticate via RFC 8252 loopback OAuth 2.1 DCR with PKCE `S256`.)*

---

### 5. Claude Desktop

**Automatic setup (Linux):**
```sh
gemini-harness client setup claude-desktop --transport stdio --scope user
```

**Config path:**
- Linux: `~/.config/Claude/claude_desktop_config.json`
- macOS: `~/Library/Application Support/Claude/claude_desktop_config.json`

**Local `stdio` configuration:**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "command": "/home/<user>/.local/bin/gemini-harness",
      "args": ["--workspace-root", "/home/<user>/gemini-workspace", "stdio"]
    }
  }
}
```

For remote Linux hosts, connect Claude Desktop through **claude.ai Connectors** using the [Claude Web](#1-claude-web-claudeai--claudecom) instructions above.

---

### 6. Antigravity CLI (`agy`) & Antigravity Desktop

Antigravity CLI and Antigravity Desktop share `~/.gemini/config/mcp_config.json` (user scope) and support `.agents/mcp_config.json` (project scope). Note that Antigravity uses **`"serverUrl"`** (not `"url"`) and **`"timeoutSeconds"`** for Streamable HTTP servers.

**Automatic setup:**
```sh
# Recommended: zero-daemon stdio
gemini-harness client setup antigravity --transport stdio --scope user

# Or Streamable HTTP
gemini-harness client setup antigravity --transport http --scope user
```

**CLI (`agy mcp add`):**
```sh
agy mcp add gemini-harness -- gemini-harness stdio
```

**`~/.gemini/config/mcp_config.json` or `.agents/mcp_config.json` (`stdio`, safe for project scope):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "command": "gemini-harness",
      "args": ["stdio"]
    }
  }
}
```

**`~/.gemini/config/mcp_config.json` (Streamable HTTP, user scope):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "serverUrl": "http://127.0.0.1:8765/mcp",
      "timeoutSeconds": 120,
      "headers": {
        "Authorization": "Bearer <operator_bearer_token>"
      }
    }
  }
}
```

In **Antigravity Desktop**, you can also open `/mcp` (MCP Manager) after saving `~/.gemini/config/mcp_config.json` to reload and inspect the 6 tools.

---

### 7. OpenAI Codex (CLI & App)

Codex reads TOML configuration from `~/.codex/config.toml` (user) and `.codex/config.toml` (project).

**Automatic setup:**
```sh
# Recommended: stdio
gemini-harness client setup codex --transport stdio --scope user

# Or Streamable HTTP (uses bearer_token_env_var — never embeds raw secrets)
gemini-harness client setup codex --transport http --scope user
```

**CLI (`codex mcp add` / `codex mcp login`):**
```sh
# Option A: stdio
codex mcp add gemini-harness -- gemini-harness stdio

# Option B: Streamable HTTP + RFC 8252 loopback OAuth 2.1 DCR
codex mcp add gemini-harness --url http://127.0.0.1:8765/mcp
codex mcp login gemini-harness
```

**`~/.codex/config.toml` or `.codex/config.toml` (`stdio`):**
```toml
[mcp_servers.gemini-harness]
command = "gemini-harness"
args = ["stdio"]
```

**`~/.codex/config.toml` or `.codex/config.toml` (Streamable HTTP with env-var token, safe for project scope):**
```toml
[mcp_servers.gemini-harness]
url = "http://127.0.0.1:8765/mcp"
bearer_token_env_var = "GEMINI_HARNESS_BEARER_TOKEN"
```

---

### 8. Pi (CLI / SDK / Extensions)

`gemini-harness` has bidirectional Pi support: it hosts `.pi` packages natively ([RFC-0004](rfcs/RFC-0004-general-pi-extension-and-skills-compatibility.md)), and Pi can connect to `gemini-harness` as an MCP client via [`pi-mcp-adapter`](https://github.com/nicobailon/pi-mcp-adapter).

> **Important (`directTools`):** Because `gemini-harness` already compacts 35 operations into 6 tools, always set `"directTools": ["describe", "inspect", "act", "batch_read", "batch", "code_run"]` in `pi-mcp-adapter` so Pi calls the 6 tools directly instead of double-wrapping them behind a second meta-proxy.

**Automatic setup:**
```sh
gemini-harness client setup pi --transport stdio --scope user
# Or project scope (.pi/mcp.json):
gemini-harness client setup pi --transport stdio --scope project
```

**`~/.pi/agent/mcp.json` or `.pi/mcp.json` (`stdio`):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "command": "gemini-harness",
      "args": ["stdio"],
      "directTools": [
        "describe",
        "inspect",
        "act",
        "batch_read",
        "batch",
        "code_run"
      ]
    }
  }
}
```

**`~/.pi/agent/mcp.json` (Streamable HTTP):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "url": "http://127.0.0.1:8765/mcp",
      "directTools": [
        "describe",
        "inspect",
        "act",
        "batch_read",
        "batch",
        "code_run"
      ]
    }
  }
}
```

---

### 9. Gemini CLI

Gemini CLI reads `mcpServers` from `~/.gemini/settings.json` (user) and `.gemini/settings.json` (project).

**Automatic setup:**
```sh
gemini-harness client setup gemini-cli --transport stdio --scope user
```

**`~/.gemini/settings.json` or `.gemini/settings.json` (`stdio`):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "command": "gemini-harness",
      "args": ["stdio"]
    }
  }
}
```

**`~/.gemini/settings.json` (Streamable HTTP):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "httpUrl": "http://127.0.0.1:8765/mcp",
      "headers": {
        "Authorization": "Bearer ${GEMINI_HARNESS_BEARER_TOKEN}"
      }
    }
  }
}
```

---

### 10. Cursor

Cursor reads `~/.cursor/mcp.json` (user) and `.cursor/mcp.json` (project). `gemini-harness` registers only 6 tools, staying well within Cursor's 40-tool budget.

**Automatic setup:**
```sh
gemini-harness client setup cursor --transport stdio --scope user
```

**`~/.cursor/mcp.json` or `.cursor/mcp.json` (`stdio`):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "command": "gemini-harness",
      "args": ["stdio"]
    }
  }
}
```

**`~/.cursor/mcp.json` (Streamable HTTP):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "url": "http://127.0.0.1:8765/mcp"
    }
  }
}
```

---

### 11. Windsurf

Windsurf reads `~/.codeium/windsurf/mcp_config.json`.

**Automatic setup:**
```sh
gemini-harness client setup windsurf --transport stdio --scope user
```

**`~/.codeium/windsurf/mcp_config.json` (`stdio`):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "command": "gemini-harness",
      "args": ["stdio"]
    }
  }
}
```

**`~/.codeium/windsurf/mcp_config.json` (Streamable HTTP):**
```json
{
  "mcpServers": {
    "gemini-harness": {
      "serverUrl": "http://127.0.0.1:8765/mcp"
    }
  }
}
```

---

### 12. VS Code / GitHub Copilot

VS Code / Copilot reads `~/.copilot/mcp-config.json` (user), `.mcp.json` (workspace), and legacy `.vscode/mcp.json`.

**Automatic setup:**
```sh
gemini-harness client setup vscode --transport stdio --scope user
# Or workspace scope (.mcp.json):
gemini-harness client setup vscode --transport stdio --scope project
```

**`.mcp.json` (workspace, `stdio`):**
```json
{
  "servers": {
    "gemini-harness": {
      "type": "stdio",
      "command": "gemini-harness",
      "args": ["stdio"]
    }
  }
}
```

**`.mcp.json` (workspace, Streamable HTTP — no raw token embedded):**
```json
{
  "servers": {
    "gemini-harness": {
      "type": "http",
      "url": "http://127.0.0.1:8765/mcp"
    }
  }
}
```

---

## Verification & Troubleshooting

1. **Validate a client configuration and endpoint:**
   ```sh
   gemini-harness client check <target>
   gemini-harness client check claude-web --url https://mcp.example.com/mcp
   ```
2. **Test `stdio` directly from the shell:**
   ```sh
   printf '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"smoke","version":"1.0"}}}\n' \
     | gemini-harness stdio --direct
   ```
   You should receive a single-line JSON-RPC `result` on `stdout` (any diagnostics go strictly to `stderr`).
3. **Share one daemon across multiple local clients:** Start `gemini-harness serve --no-desktop` once. Any local client running `gemini-harness stdio` (without `--direct`) auto-detects the healthy loopback daemon and proxies to it, sharing Control Center (`http://127.0.0.1:8766/`), background jobs, and Team Board.
4. **Sandbox default (`RFC-0008`):** Both HTTP and `stdio` enforce `execution_mode = "sandbox"` (Bubblewrap + seccomp) by default. If your host lacks `bwrap` or you need unconfined host access, set `execution_mode = "host"` in `.harness/config.toml` and restart.
5. **General health check:** Run `gemini-harness doctor --no-desktop` (or `--public` for remote HTTPS endpoints).
