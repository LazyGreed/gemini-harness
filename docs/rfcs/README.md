# Gemini Harness Architectural RFCs

These RFCs define the architectural invariants of `gemini-harness`. Any PR, refactor, or feature that touches an RFC-governed subsystem must comply with the active RFCs, or propose and accept a superseding RFC before changing behavior.

## Active RFC Index

| RFC | Title | Status | Scope |
|---|---|---|---|
| [RFC-0001](./RFC-0001-pure-host-execution-and-security-boundary.md) | Pure Host Execution & Security Boundary | Partially Superseded by RFC-0008 | Invariants #2–#5 active (`.harness/private`, read-only CLI, default secret masking, loopback-only); Invariant #1 superseded by RFC-0008 |
| [RFC-0002](./RFC-0002-compact-mcp-gateway-and-operation-catalog.md) | Compact MCP Gateway & Operation Catalog | Accepted | 6-tool MCP surface, 35-op core catalog, `project_id` scoping, removed subsystems |
| [RFC-0003](./RFC-0003-canonical-configuration-and-control-center.md) | Canonical Configuration & Embedded Control Center | Accepted (Amended by RFC-0007, RFC-0008) | 40-key Go config schema (34 active keys; legacy desktop keys hidden when desktop disabled or in sandbox mode), provenance, atomic live/restart updates, 6 core Control Center pages + optional Team Board tab |
| [RFC-0004](./RFC-0004-general-pi-extension-and-skills-compatibility.md) | General Pi Extension & Skills Compatibility | Accepted (Amended by RFC-0010) | Generic Pi SDK shim (no package-specific hacks), unified skills discovery, SHA-256 contract pinning & quarantine (RFC-0010) |
| [RFC-0005](./RFC-0005-multi-backend-browser-automation.md) | Multi-Backend Browser Automation | Accepted | Unified `browser_cdp` across Chromium CDP, LibreWolf/Firefox BiDi, and WebExtension Bridge |
| [RFC-0006](./RFC-0006-zero-bloat-dependencies-and-reliability.md) | Zero-Bloat Dependencies & Runtime Reliability | Accepted | Stdlib-first Go runtime, process-group jobs, LSP probing, idempotency |
| [RFC-0007](./RFC-0007-team-board-collaboration.md) | Team Board: Cross-Account & Cross-MCP Collaboration | Accepted | Peer-to-peer `team_board` op, standalone `teamboard` host subcommand, credential profiles, atomic claims, optional 7th Control Center tab |
| [RFC-0008](./RFC-0008-sandbox-execution-mode.md) | Sandbox Execution Mode by Default | Accepted | Default `execution_mode = "sandbox"` (Bubblewrap + seccomp, workspace confinement), opt-in `"host"`, restart-only mode, desktop hard-disabled in sandbox, sibling policies (`piext`, `codemode`, `machine_route`) |
| [RFC-0009](./RFC-0009-multi-client-mcp-transports-and-oauth.md) | Multi-Client MCP Transports, OAuth 2.1 Interoperability & Client Onboarding | Accepted | Multi-client OAuth 2.1 allowlist (Google, ChatGPT, Claude, RFC 8252 loopback DCR with PKCE `S256`, `/.well-known/oauth-authorization-server/mcp`), Streamable HTTP (`GET`/`POST`/`DELETE /mcp`) + `stdio` transport parity, `client` CLI read-only & secret-hygiene invariants |
| [RFC-0010](./RFC-0010-extension-and-skill-contract-quarantine.md) | Extension & Skill Contract Quarantine | Accepted | Stdlib-only SHA-256 contract pinning (`.harness/private/contract-pins.json`, `0600`) and rug-pull diff quarantine for Pi extensions (`internal/piext`) and discovered skills (`internal/workflow`), read-only MCP diff/status, host CLI approval only (amends RFC-0004) |
| [RFC-0011](./RFC-0011-wayland-display-backend-and-desktop-quarantine.md) | Wayland Display Backend & Desktop Build-Tag Quarantine | Proposed | `DisplayBackend` abstraction (X11/Wayland/Portal), `//go:build desktop` headless default quarantine, explicit `RFC-0008` sandbox hard-disable preservation |

## Governance Rules

1. **No silent invariant drift**: Code changes violating a `MUST` / `MUST NOT` rule in an `Accepted` RFC are bugs by definition.
2. **Superseding an RFC**: To reverse an invariant, create a new RFC (e.g., `RFC-0008-...`) marking the old RFC `Superseded by RFC-0008` and update this index.
3. **Verification first**: Every RFC lists concrete verification contracts (unit/integration tests or invariants) that must stay green in CI and local `go test ./...`.
