# RFC-0009: Multi-Client MCP Transports, OAuth 2.1 Interoperability & Client Onboarding

- **Status**: Accepted
- **Amends**: None (fully compatible with `RFC-0001` through `RFC-0008`; requires zero new `.harness/config.toml` keys)
- **Applies to**: `internal/oauth`, `internal/gateway`, `internal/hub`, `internal/clientcfg`, `internal/cli`, `internal/dashboard`

## Summary

`gemini-harness` extends its single-binary MCP server from a Gemini Web–first gateway to a first-class multi-client MCP runtime supporting remote web clients (Gemini Web, ChatGPT Web, Claude Web) and local CLI/IDE/agent clients (Claude Code, Claude Desktop, Antigravity CLI & Desktop, OpenAI Codex, Pi via `pi-mcp-adapter`, Gemini CLI, Cursor, Windsurf, and VS Code / Copilot). This RFC defines the non-negotiable invariants for:

1. Multi-client OAuth 2.1 allowlists, RFC 8252 loopback Dynamic Client Registration (DCR) with mandatory PKCE `S256`, and RFC 8414 path-inserted discovery metadata.
2. Full Streamable HTTP (`GET`/`POST`/`DELETE /mcp`) and native `stdio` (`--direct` and `--connect`/auto-proxy) transport parity.
3. Read-only CLI invariants and secret hygiene in `gemini-harness client` and the Control Center `Connections` page.
4. Strict preservation of `RFC-0001` through `RFC-0008` (including the 6-tool MCP surface, 39/33 canonical config schema at acceptance — currently 40/34, and default `execution_mode = "sandbox"`).

## Non-Negotiable Invariants

1. **Multi-client OAuth 2.1 allowlist, loopback DCR & metadata discovery**:
   - `internal/oauth` MUST restrict remote web OAuth callback redirect URIs (`TrustedRedirect`) and CORS origins (`IsTrustedOrigin`, `gateway/server.go:allowedOrigin`) to explicitly allowlisted client families:
     - **Google (Gemini Web / AI Studio)**: `https://oauth-redirect.googleusercontent.com/r/...`, `.../a/...` (plus `-sandbox` and `-test` hosts); origins `https://gemini.google.com`, `https://aistudio.google.com`, and Google redirect hosts.
     - **ChatGPT Web**: `https://chatgpt.com/connector_platform_oauth_redirect` and `https://chatgpt.com/connector/oauth/<callback_id>`; origin `https://chatgpt.com`.
     - **Claude Web (`claude.ai` / `claude.com`)**: `https://claude.ai/api/mcp/auth_callback` and `https://claude.com/api/mcp/auth_callback` (`ClaudeRedirect`); origins `https://claude.ai` and `https://claude.com` (`IsClaudeOrigin`), also included in `gateway.New` default `StaticRedirectURIs`.
   - **RFC 8252 loopback DCR with mandatory PKCE `S256`**: Both `internal/gateway/oauth.go` and `internal/hub/oauth.go` MUST permit loopback redirect URIs (`http://127.0.0.1:<port>/...`, `http://localhost:<port>/...`, `http://[::1]:<port>/...`) during Dynamic Client Registration (`DCR`) strictly when PKCE `S256` (`VerifyPKCE`) is enforced on authorization/token exchange. Non-loopback arbitrary redirect URIs MUST continue to be rejected.
   - **Public client refresh grants**: Public PKCE clients (`token_endpoint_auth_method: "none"`) registered via `internal/gateway/oauth.go` MUST default to permitting `refresh_token` alongside `authorization_code` so long-lived sessions do not fail silently on token refresh.
   - **RFC 8414 path-inserted discovery alias**: Both `internal/gateway` and `internal/hub` MUST serve OAuth Authorization Server Metadata at `/.well-known/oauth-authorization-server/mcp` in addition to `/.well-known/oauth-authorization-server` (and `/.well-known/oauth-protected-resource`).
   - **Client-specific scope compatibility**: OAuth authorization/token handlers MUST advertise `mcp` and handle client-specific optional scopes gracefully without weakening strict authorization checks or silently granting unauthenticated access.

2. **Streamable HTTP (`GET`/`POST`/`DELETE /mcp`) & CORS interoperability**:
   - The `/mcp` endpoint MUST support:
     - `POST /mcp`: Authenticated JSON-RPC 2.0 request/response dispatch (with optional SSE streaming when the client accepts `text/event-stream`).
     - `GET /mcp`: Authenticated keepalive SSE stream when the client sends `Accept: text/event-stream` (returning `405 Method Not Allowed` when `text/event-stream` is not accepted).
     - `DELETE /mcp`: Authenticated stateless-compatible session teardown returning `204 No Content`.
     - `OPTIONS /mcp`: CORS preflight for allowlisted origins.
   - **Relaxed `Accept` validation**: `POST /mcp` MUST accept clients sending `Accept: application/json` OR `Accept: text/event-stream` (not requiring both simultaneously), while continuing to require `text/event-stream` before upgrading a response to SSE.
   - **MCP CORS headers**: `ApplyCORS` (`internal/oauth/http.go`, `internal/hub/oauth.go`) MUST include `Mcp-Session-Id` and `Last-Event-ID` in `Access-Control-Allow-Headers`, `Mcp-Session-Id` in `Access-Control-Expose-Headers`, and `DELETE` in `Access-Control-Allow-Methods`.
   - **Protocol version compatibility**: `MCP-Protocol-Version` header validation MUST accept the current MCP protocol version (`2025-11-25`) as well as `2024-11-05` fallback while negotiating the current version during `initialize`.

3. **Native `stdio` transport parity (`gemini-harness stdio`)**:
   - `internal/gateway/stdio.go` MUST implement newline-delimited JSON-RPC 2.0 transport parity over `stdin`/`stdout` with zero third-party dependencies (`RFC-0006`):
     - `ServeStdio(ctx, srv, r, w)`: Dispatches `initialize`, `notifications/initialized`, `tools/list`, `tools/call`, `ping`, and single/batch requests directly through `*gateway.Server` as authenticated principal `"operator"` without binding any network port.
     - `StdioProxy(ctx, endpoint, bearerToken, r, w)`: Thin loopback stdio-to-Streamable-HTTP bridge that forwards newline-delimited JSON-RPC requests to a running local `gemini-harness` daemon (`Authorization: Bearer <token>`, `Content-Type: application/json`, `Accept: application/json, text/event-stream`), unwrapping JSON or SSE `data:` frames back to single-line JSON-RPC on `stdout`. MUST validate the target endpoint through `internal/netguard` loopback/SSRF checks.
   - `gemini-harness stdio [--direct | --connect URL]` (`internal/cli/stdio.go`):
     - `--direct`: Starts `harness.New` in-process and serves via `ServeStdio`.
     - `--connect URL`: Proxies to the specified loopback `/mcp` URL using `GEMINI_HARNESS_BEARER_TOKEN` or `.harness/private/credentials.json` via `StdioProxy`.
     - Default (neither flag): Auto-detects a healthy local daemon via `.harness/private/credentials.json` + `/healthz` and proxies to it (sharing Control Center `:8766`, background jobs, and Team Board); falls back to `--direct` if no local daemon is running.
   - **Strict `stdout` purity**: In `stdio` mode, `stdout` is exclusively reserved for newline-delimited JSON-RPC 2.0 frames. All startup notices, warnings, and diagnostic logs MUST write strictly to `stderr`.
   - **Identical security & sandbox posture**: Both `--direct` and `--connect` MUST enforce default `execution_mode = "sandbox"` (`RFC-0008`), default `enable_secret_masking = true` (`RFC-0001`), and the exact 6-tool surface (`RFC-0002`).

4. **`gemini-harness client` CLI read-only invariants & secret hygiene**:
   - `internal/clientcfg/` MUST model client onboarding with typed domain contracts (`ClientTarget`, `TransportKind`, `Scope`, `RenderOptions`/`RenderResult`, `ApplyOptions`/`ApplyResult`, `CheckOptions`/`CheckResult`) covering `claude-web`, `claude-code`, `claude-desktop`, `antigravity`, `codex`, `pi`, `gemini-cli`, `cursor`, `windsurf`, `vscode`, and `chatgpt`.
   - **Read-only side-effect invariance (`RFC-0001` Invariant #3)**: `gemini-harness client list`, `gemini-harness client print`, and `gemini-harness client check` MUST be strictly read-only and MUST create zero `.harness/` directories or files.
   - **Atomic config updates & dry-run**: `gemini-harness client setup` MUST merge changes into existing JSON/TOML client configuration files atomically via `internal/safefs` (preserving unrelated servers and settings) and MUST support `--dry-run`.
   - **No raw bearer tokens in project-scoped configs**: `client print` and `client setup` MUST NEVER write raw `operator_bearer_token` secrets into project-scoped configuration files (`--scope project`, e.g., `.mcp.json`, `.agents/mcp_config.json`, `.codex/config.toml`, `.pi/mcp.json`, `.gemini/settings.json`, `.cursor/mcp.json`). Project-scoped configs MUST use `stdio` transport or environment-variable indirection (such as `bearer_token_env_var = "GEMINI_HARNESS_BEARER_TOKEN"` for Codex).

5. **Full compatibility with `RFC-0001` through `RFC-0008`**:
   - **`RFC-0001` (Security Boundary)**: `.harness/private/` (`0600`/`0700`), read-only CLI commands, default in-memory secret masking, and loopback-only Control Center/CDP/BiDi/WebExtension bridge remain unchanged.
   - **`RFC-0002` (Compact 6-Tool Surface)**: Every client and transport exposes the exact same 6 top-level MCP tools (`describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run`) backed by the 35-op core catalog. No client-specific top-level tools are added.
   - **`RFC-0003` (Canonical Configuration & Control Center)**: Multi-client OAuth allowlists, loopback DCR, Streamable HTTP methods, and `stdio` require **zero new `.harness/config.toml` keys** (the canonical schema stayed at 39 total / 33 active keys at acceptance; currently 40 total / 34 active). Copyable client configuration snippets are integrated into the existing Control Center `Connections` page without adding a new tab.
   - **`RFC-0004` (Pi Compatibility)**: Hosting `.pi` extensions in `gemini-harness` is unchanged. When Pi connects to `gemini-harness` as a client via `pi-mcp-adapter`, configurations MUST set `directTools: ["describe","inspect","act","batch_read","batch","code_run"]` so `pi-mcp-adapter` exposes the 6 compact tools directly rather than double-wrapping discovery behind another meta-proxy.
   - **`RFC-0005` / `RFC-0006` / `RFC-0007` / `RFC-0008`**: `browser_cdp` behavior is unchanged; all new transport and client-config code remains stdlib-first; multiple local clients using proxy `stdio` or HTTP share one daemon's Team Board; and `execution_mode = "sandbox"` remains the default across every transport.

## Forbidden Regressions

- Allowing arbitrary non-loopback OAuth redirect URIs or wildcard CORS origins (`*`) on `/mcp` or OAuth endpoints.
- Allowing RFC 8252 loopback DCR without mandatory PKCE `S256` verification.
- Writing logs, banners, or non-JSON-RPC bytes to `stdout` in `gemini-harness stdio`.
- Allowing `StdioProxy` to forward requests to non-loopback or SSRF-blocked destinations without `internal/netguard` validation.
- Creating `.harness/` files or mutating workspace state during `gemini-harness client list`, `client print`, or `client check`.
- Embedding raw bearer tokens into project-scoped client config files (`--scope project`).
- Adding new top-level MCP tools, adding unscheduled Control Center tabs, or adding new `config.toml` keys without amending `RFC-0003`.

## Verification Contracts

- `test/oauth` & `test/hub`: Claude redirect URI and origin allowlist (`claude.ai`, `claude.com`), Google/ChatGPT regression checks, CORS headers (`Mcp-Session-Id`, `Last-Event-ID`, `DELETE`), and rejection of untrusted origins/redirects.
- `test/gateway`: Streamable HTTP `GET /mcp` (SSE vs `405`), `DELETE /mcp` (`204`), relaxed `Accept` header handling, `/.well-known/oauth-authorization-server/mcp` discovery alias, RFC 8252 loopback DCR with mandatory PKCE `S256`, `refresh_token` default for public PKCE clients, `ServeStdio` dispatch and `stdout` purity, and `StdioProxy` loopback forwarding + SSRF rejection.
- `test/clientcfg` & `test/cli`: Typed config rendering and atomic merge for all 11 targets (including Antigravity `serverUrl`, Codex TOML `bearer_token_env_var`, Pi `directTools`), `--dry-run` safety, strict zero-`.harness/` side effects for `client list`/`print`/`check`, refusal to write raw bearer tokens into project-scoped configs, and `gemini-harness stdio` `--direct`/`--connect`/auto-proxy modes.
- `test/dashboard`: Control Center `Connections` page client selector and snippet rendering while preserving the 6 core tabs (`RFC-0003`) and clean JS syntax (`node --check`).
