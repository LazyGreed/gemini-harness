# RFC-0006: Zero-Bloat Dependencies & Runtime Reliability

- **Status**: Accepted
- **Applies to**: `go.mod`, `internal/jobs`, `internal/lsp`, `internal/idempotency`, `internal/locks`

## Summary

`gemini-harness` ships as a single fast, self-contained Go binary with minimal external dependencies, deterministic process cleanup, and honest runtime health probing.

## Non-Negotiable Invariants

1. **Stdlib-first, single-binary discipline**:
   - Prefer Go stdlib (e.g., RFC 6455 WebSocket in `internal/cdp/ws.go`, embedded Control Center assets, in-memory masking) over third-party frameworks.
   - Never require an external database, message broker, or separate sidecar web service for core harness operation.
2. **Process-group job isolation (`Setpgid`)**:
   - Background jobs MUST run in dedicated process groups so cancellation/emergency-stop kills the entire process tree with zero orphaned child processes.
3. **Honest runtime probing**:
   - External binary checks (such as `lsp_query(action="servers")`) MUST probe actual executability (`--version` with bounded timeout and caching) rather than trusting `exec.LookPath` alone (which false-positives on broken shims/proxies like uninstalled `rustup` components).
4. **Idempotent mutations & bounded memory**:
   - Mutating operations support idempotency keys; in-memory event ring buffers (console, network, logs) MUST remain strictly bounded.

## Forbidden Regressions

- Adding heavy external dependencies when stdlib suffices.
- Spawning background jobs without process-group teardown.
- Reporting broken shim binaries as healthy available servers.

## Verification Contracts

- `test/jobs`: `Setpgid` cancellation leaves zero orphan descendants.
- `test/lsp`: binary availability probing.
- `test/idempotency` & `test/locks`: idempotency and advisory lock enforcement.
