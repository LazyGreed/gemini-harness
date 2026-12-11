# Gemini Harness Architectural RFCs

These RFCs define the **non-negotiable architectural invariants** of `gemini-harness`. Any PR, refactor, or feature that touches an RFC-governed subsystem **must** comply with the active RFCs—or explicitly propose and accept a superseding RFC before changing behavior.

## Active RFC Index

| RFC | Title | Status | Scope |
|---|---|---|---|
| [RFC-0001](./RFC-0001-pure-host-execution-and-security-boundary.md) | Pure Host Execution & Security Boundary | Accepted | Host mode, no path confinement, `.harness/private`, read-only CLI, default rule-based secret masking |
| [RFC-0002](./RFC-0002-compact-mcp-gateway-and-operation-catalog.md) | Compact MCP Gateway & Operation Catalog | Accepted | 6-tool MCP surface, lean ~34-op catalog, `project_id` scoping, removed subsystems |
| [RFC-0003](./RFC-0003-canonical-configuration-and-control-center.md) | Canonical Configuration & Embedded Control Center | Accepted | 26-key Go config schema, provenance, atomic live/restart updates, 6-page embedded UI |
| [RFC-0004](./RFC-0004-general-pi-extension-and-skills-compatibility.md) | General Pi Extension & Skills Compatibility | Accepted | Generic Pi SDK shim (no package-specific hacks), unified skills discovery |
| [RFC-0005](./RFC-0005-multi-backend-browser-automation.md) | Multi-Backend Browser Automation | Accepted | Unified `browser_cdp` across Chromium CDP, LibreWolf/Firefox BiDi, and WebExtension Bridge |
| [RFC-0006](./RFC-0006-zero-bloat-dependencies-and-reliability.md) | Zero-Bloat Dependencies & Runtime Reliability | Accepted | Stdlib-first Go runtime, process-group jobs, LSP probing, idempotency |
| [RFC-0007](./RFC-0007-team-board-collaboration.md) | Team Board — Cross-Account & Cross-MCP Collaboration | Proposed | Peer-to-peer `team_board` op, standalone `teamboard` host subcommand, credential profiles, atomic claims, optional Control Center tab |

## Governance Rules

1. **No silent invariant drift**: Code changes violating a `MUST` / `MUST NOT` rule in an `Accepted` RFC are bugs by definition.
2. **Superseding an RFC**: To reverse an invariant, create a new RFC (e.g., `RFC-0007-...`) marking the old RFC `Superseded by RFC-0007` and update this index.
3. **Verification first**: Every RFC lists concrete **Verification Contracts** (unit/integration tests or invariants) that must stay green in CI and local `go test ./...`.
