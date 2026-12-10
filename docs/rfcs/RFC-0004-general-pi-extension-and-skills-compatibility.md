# RFC-0004: General Pi Extension & Skills Compatibility

- **Status**: Accepted
- **Applies to**: `internal/piext`, `internal/workflow/workspace.go`

## Summary

Pi package compatibility and skills discovery MUST be implemented generically against standard Pi SDK contracts and filesystem conventions—never via brittle special-cases for individual third-party packages.

## Non-Negotiable Invariants

1. **General Pi SDK shim only**:
   - `internal/piext/harness.go` MUST implement general Pi SDK APIs (`SessionManager` lifecycle/entry methods, headless UI component stubs like `Theme`/`BorderedLoader`/`ToolExecutionComponent`, `ui.notify` output capture, tool/command/hook registration, and `pi.exec`).
   - Command dispatch (`invokeCommand`) MUST support both Pi-standard string arguments `(args: string, ctx)` and structured object arguments gracefully (falling back to string normalization on `TypeError`).
   - Runtime code MUST NOT branch on specific third-party package names (e.g., no `if pkg == "pi-blackhole"` hacks).
2. **Unified skills discovery**:
   - `workspace_bootstrap` and `skill_manage(action="list")` MUST share the same discovery pipeline so `~/.agents/skills/`, `~/.pi/agent/skills/`, and project-local `.pi/skills/` are always surfaced consistently on session start.
3. **Isolated sidecar & permission enforcement**:
   - Pi extensions run in a managed sidecar with explicit capability permissions (`fs`, `exec`, `network`, `tool_override`) and zero privilege escalation across overrides.

## Forbidden Regressions

- Package-name-specific patches inside `internal/piext`.
- Divergent skill directory lists between `workspace_bootstrap` and `skill_manage`.
- Breaking structured-arg or string-arg command handlers in `invokeCommand`.

## Verification Contracts

- `test/piext`: Tier-1 tools/commands/exec, manifest discovery, sidecar lifecycle, permission non-escalation.
- `test/workflow`: `workspace_bootstrap` returns discovered skills matching `skill_manage`.

## Scope Narrowing Update: Skills + Stateless Tools & Auto-Skip Policy

With Gemini Web as the sole model, Gemini Harness narrows default Pi extension loading to **Skills (`SKILL.md`)** and **stateless Tool / Command packages**:

1. **Automatic classification & skip (`internal/piext/classify.go`):** Packages identified as `agent_loop`, `tui`, or `subagent` are recorded with `status: "skipped"`, `category`, and `skip_reason` instead of spawning sidecars and advertising non-functional tools.
2. **Non-null headless `ctx.ui` stub (`internal/piext/harness.go`):** All tool invocations receive a non-null headless `ctx.ui` proxy returning safe headless defaults or a typed `UNSUPPORTED_IN_HEADLESS` error rather than throwing uncaught `TypeError` exceptions.
3. **Compact catalog descriptions (`internal/dispatch/catalog.go`, `dispatch.go`):** Pi tool summaries are capped at `<= 160` characters in `describe()` and `describe(compact=true)`, reserving full tool documentation for `describe(name="pi:<tool>")`.
