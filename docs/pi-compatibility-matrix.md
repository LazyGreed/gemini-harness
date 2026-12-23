# Pi Compatibility Matrix

The Gemini Harness Pi compatibility layer consumes Pi packages, extensions, and
skills without requiring the Pi CLI, Pi inference, or provider credentials. This
document is the authoritative support contract for `internal/piext`.

## Summary

| Tier | Promise | Behavior |
| :--- | :--- | :--- |
| **Tier 1** | Full support | Registered tools, commands, skills, and CLI/MCP-backed extensions work through the harness dispatcher. |
| **Tier 2** | Shimmed | Tool-pipeline hooks, lifecycle hooks, `pi.exec`, `pi.events`, and `AbortSignal` are bridged to the Go runtime with per-extension permissions. |
| **Tier 3** | Explicitly unsupported / gated | Agent-loop, inference, compaction, custom TUI, and interactive UI APIs fail cleanly or are routed through Control Center policy. |

## Tier 1: Full support

| Pi surface | Harness behavior | Notes |
| :--- | :--- | :--- |
| `pi.registerTool(spec)` | Tool metadata is exposed to the harness catalog; `execute` runs in the isolated extension host. | JSON Schema / TypeBox parameter objects are passed through as declared. Tool results are returned as the extension produced them. |
| `pi.registerCommand(spec)` / `pi.registerCommand("name", spec)` | Command is exposed as a callable harness operation. | Handlers receive parsed arguments plus a context containing `signal`, `cwd`, and `pi`. |
| Skills (`~/.pi/agent/skills/`, `.pi/skills/`) | Discovered and reported in `Status()`; skill content remains available through the existing harness skill tooling. | No inference or Pi runtime is required. |
| CLI-backed extensions | Extensions may call `pi.exec()` when the `exec` permission is granted. | Runs natively on Linux under process-group lifecycle management and bounded output. |
| MCP-backed extensions | MCP calls flow through the harness MCP bridge; extensions do not receive provider credentials. | Standard harness MCP policy applies. |
| Package manifests | `package.json` with `"pi": {"extensions": [...]}` or top-level `"extensions": [...]`. | Entries are resolved relative to the package directory and must remain inside it. |

Discovery locations:

- `~/.pi/agent/extensions/` (global)
- `.pi/extensions/` (project-local)
- `config.toml` / `Config.ExtensionPaths` entries (files, directories, or package manifests)
- `~/.pi/agent/packages/*/package.json` and `.pi/packages/*/package.json` manifests

## Tier 2: Shimmed

| Pi surface | Harness behavior | Permission gate |
| :--- | :--- | :--- |
| `pi.on("tool_execution_start", handler)` | Emitted before a harness tool runs. | `tool_override` |
| `pi.on("tool_call", handler)` | May return `{block: true, reason}` to stop a call, or `{args: {...}}` to mutate arguments. | `tool_override` |
| `pi.on("tool_execution_update", handler)` | Receives streaming updates from extension tools that call `onUpdate`. | `tool_override` |
| `pi.on("tool_result", handler)` | May return `{result: ...}` to replace a result or `{redact: true}` to redact it. | `tool_override` |
| `pi.on("tool_execution_end", handler)` | Emitted after execution completes. | `tool_override` |
| `pi.on("session_start" / "session_shutdown", handler)` | Bridged lifecycle hooks. | none |
| `pi.exec(command, args?, options?)` | Authenticated loopback RPC to the Go runtime; output is bounded. | `exec` |
| `pi.events` (`on`, `once`, `off`, `emit`) | In-process extension emitter; harness events can be pushed into it. | none |
| `AbortSignal` | Every tool and hook invocation receives a signal tied to the request/cancellation context. | none |

Tier 2 semantics:

- Hooks run in deterministic discovery order across extensions.
- `tool_call` decisions compose: the first `block` wins; argument mutations are applied sequentially.
- A failing hook produces a warning and does not crash other extensions.
- Hook failures do not silently bypass a deliberate `block` from an earlier extension.

## Tier 3: Explicitly unsupported / gated

| Pi surface | Behavior |
| :--- | :--- |
| `pi.on("context")`, `pi.on("context_with_system")` | Registration is rejected with a Tier 3 warning; `RunHook` returns `ErrTier3`. Extensions stay loaded. |
| `pi.on("before_provider_headers")`, `pi.on("model_select")`, `pi.on("compaction")` | Same clean rejection. |
| Custom TUI components, entry renderers, message renderers, themes | Registration methods warn and return without registering. |
| Interactive `ctx.ui` dialogs (`confirm`, `select`, `input`) | Reject with a Tier 3 error; non-interactive `notify` is forwarded to the Control Center/log channel. |
| Pi CLI session/runtime APIs | Unavailable. There is no Pi CLI or Pi inference dependency. |

Tier 3 calls never throw during extension activation. Rejections are recorded in
`Status()` so the Control Center can show exactly what a package expected.

## Permissions

Every extension receives an explicit permission set:

| Permission | Controls |
| :--- | :--- |
| `fs` | `fs_read`, `fs_write`, and `fs_list` RPC actions. Paths stay inside the workspace or the extension directory. |
| `network` | Whether the extension is permitted network capability in policy checks. Off by default. |
| `exec` | `pi.exec` and harness exec RPC actions. |
| `tool_override` | Tier 2 tool-pipeline hooks that can block, mutate, or redact. |

Permissions can be supplied by a package manifest:

```json
{
  "name": "example-extension",
  "pi": {
    "extensions": ["dist/index.js"],
    "permissions": {
      "fs": true,
      "exec": false,
      "network": false,
      "tool_override": true
    }
  }
}
```

Harness configuration (`Config.PermissionOverrides`) takes precedence over
manifest permissions, which take precedence over the defaults.

## Runtime & Isolation Model

- **Native Linux sidecar (`RFC-0008`):** Extension processes run natively with the workspace as their working directory, an allowlisted environment, `O_NOFOLLOW` file confinement, and authenticated loopback JSON-RPC (per-extension bearer token, per-request extension identity). Allowed in `sandbox` mode as an unsandboxed host sidecar reporting `sandboxed: false` telemetry.
- **Contract pinning & quarantine (`RFC-0010`):** Discovered Pi tools/commands (`internal/piext`) and skills (`internal/workflow`) are SHA-256 pinned in `.harness/private/contract-pins.json` (`0600`). Mutated contracts are quarantined automatically; MCP callers have read-only `quarantine_status` and `quarantine_diff` inspection only, and re-approval is restricted to the host CLI (`gemini-harness quarantine approve`).
- **Universal compatibility verification (`VerifyPackageCompat`):** `internal/piext` audits package manifests and runtime APIs against supported Tier 1/2/3 surfaces and returns a typed `CompatReport` (`CapabilityStatus`, `CapabilityCheck`) reporting unsupported capabilities explicitly rather than failing silently.

## Extension API shim

`internal/piext` embeds a JavaScript/TypeScript `ExtensionAPI` shim compatible
with both module aliases:

- `@earendil-works/pi-coding-agent`
- `@mariozechner/pi-coding-agent` (legacy)

Supported entry shapes:

```js
export default function activate(pi) { /* ... */ }
// or
export async function activate(pi) { /* ... */ }
// or CommonJS:
module.exports = { activate(pi) { /* ... */ } };
```

TypeScript entries are stripped with Node's built-in
`module.stripTypeScriptTypes` when available, with a bounded fallback stripper
for older runtimes. Extension-local bare imports are resolved from the extension
directory, giving a lightweight `jiti`-style loader without adding Go
dependencies.

## Verification

- Operator pre-flight check: run `gemini-harness doctor --pi` (with optional `--workspace-root DIR`) to inspect discovered Pi packages and extensions, selected JS runtime (`bun`/`node`), sidecar load status, and Tier 1/2/3 compatibility diagnostics without starting the MCP server.
- Black-box unit and integration coverage lives in `test/piext/`, `test/harness/`, and `test/cli/`.
- Tests prove Tier 1 tool/command execution, Tier 2 `tool_call` block/mutate and
  `tool_result` redaction, hot reload, `VerifyPackageCompat` capability audits,
  and Tier 3 graceful rejection with no Pi CLI or inference installed.
- Local checks: `go vet ./internal/piext/... ./test/piext/...` and `go test -race ./test/piext/...`.

## Focused Pi Support Policy (Gemini Web Sole-Model Scope)

Because Gemini Web is the sole orchestrating model in Gemini Harness, Pi package support is deliberately focused on **Skills (`SKILL.md`)** and **stateless Tool / Command packages**:

- **Auto-skipped by default (`status: "skipped"`):** Agent-loop, TUI-only, and subagent packages (for example packages registering `Agent` / `subagent` loops or interactive TUI widget/editor components) are automatically classified and skipped during reload instead of loading and advertising broken tools.
- **Explicit opt-in:** Set `AllowUnsupportedPackages: true` or list specific package names in `AllowAutoSkipped` to force-load a skipped package for debugging.
- **Headless `ctx.ui` guard:** Tool execution always injects a non-null headless `ctx.ui` stub returning safe defaults or a typed `UNSUPPORTED_IN_HEADLESS` error so tools never throw an uncaught `TypeError` when touching `ctx.ui`.
- **Catalog description cap:** `describe()` and `describe(compact=true)` truncate Pi tool summaries to `<= 160` characters so multi-package catalogs remain compact (`< 10 KB`); full tool documentation is returned on `describe(name="pi:<tool>")`.
