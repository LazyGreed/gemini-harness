# Operational Contract

1. **Tool priority**: Use structured file/search tools (`file_read`, `file_write`, `file_edit`, `file_search`, `file_tree`) and sandboxed `shell_exec` before GUI interaction.
2. **Semantic GUI first**: For desktop/browser verification, inspect accessibility trees and act via semantic element tokens (`cua_*`) before resorting to pixel coordinates.
3. **V2 worktrees & ownership**: Isolate parallel or consequential edits in `.wt/<task-id>/<stream-id>` with explicit disjoint `write_globs`, linear non-merge commits, and clean worktree verification.
4. **Recovery ledger rules**: Never store ledgers inside worker worktrees. Keep ledgers lazy until needed; reserve each retry via `begin` before editing, respect `stagnation_limit=2` and `limit=8`, and escalate on `failure_recurred_after_replan`.
5. **Epistemic honesty**: Self-review and mechanical-only checks (`reviewer_kind="self_review"` or `"mechanical_only"`) ALWAYS record `independent_verification=False`. Never claim unrun checks, extrapolated results, or external verification without `external_human` or `external_ci`.

# DDD & Pragmatic Programming

1. **Ubiquitous language**: Use consistent domain terminology (`ProjectID`, `ExecutionMode`, `Session`, `Checkpoint`, `Job`, `Task`, `Stream`) across CLI flags, `docs/`, and `internal/` packages. Avoid ad-hoc synonyms or milestone/version-prefixed names.
2. **Bounded contexts & inward dependencies**: Keep `cmd/gemini-harness/` as a thin composition root (`main()` delegating to `internal/cli`). Separate application wiring (`internal/harness`, `internal/dispatch`, `internal/config`, `internal/routing`, `internal/hooks`, `internal/audit`, `internal/dashboard`), core domain contexts (`workflow`, `jobs`, `checkpoint`, `idempotency`, `locks`, `codemode`), and infrastructure adapters. Dependencies point inward toward domain contracts and leaf utilities; never embed MCP dispatch or workflow/task rules inside infra adapters or `cmd/`.
3. **Typed domain models (no primitive obsession)**: Model domain entities, value objects, commands, and results with typed Go structs and enums (e.g., `ExecutionMode`, typed `*Options`/`*Result` structs) rather than untyped `map[string]any` bags, raw `bool` mode flags, or unchecked string IDs.
4. **Anti-corruption layers (ACLs)**: Isolate external protocols and OS boundaries behind explicit ACL packages: `internal/cdp` (Chrome CDP/WebSocket), `internal/compute` (Linux Bubblewrap/seccomp), `internal/desktop` & `internal/cua` (Xvfb/WM/AT-SPI2/CUA), `internal/gateway` / `internal/hub` / `internal/oauth` (HTTP/MCP/OAuth 2.1), and `internal/gitops` (Git).
5. **DRY & shared leaf primitives**: Reuse `internal/argutil` (typed arg decoding including `json.Number`), `internal/safefs` (confined symlink-safe FS ops, atomic writes, UTF-8/bounded writers), `internal/netguard` (loopback and SSRF validation), and `test/testutil` instead of duplicating logic across packages.
6. **Orthogonality & clean boundaries**: Communicate through narrow exported interfaces/ports and DTOs; never couple packages to positional indices (such as magic `ExtraFiles` offsets) or unexported sibling internals.
7. **Explicit validation & error wrapping**: Validate inputs and configuration early (including `toml.MetaData.Undecoded()` and `filepath.Match` globs). Always wrap propagated errors with `%w`; never silently swallow errors (`_ = err`) or fall back silently (e.g., degraded persistence or failed hooks) without explicit error propagation or structured logging.
8. **Small single-purpose functions & resource lifecycle**: Keep functions focused with shallow nesting and early returns. Always pair acquired resources (file descriptors, advisory locks, child process groups, tickers, SSE streams) with `defer` cleanup and `context.Context` cancellation.

# Naming & Test Layout

1. **No digits in filenames**: Filenames across the repository (`cmd/`, `internal/`, `test/`, `docs/`) MUST NOT start with or contain digits (no milestone/version tags such as `v029_*`, `m0_*`, `bucket3_*`, or `roadmap-v*`). Use domain-driven names.
2. **Top-level black-box `test/` layout**: All Go tests MUST live under `test/<package>/` as black-box `package <pkg>_test` suites (zero colocated `*_test.go` files in `cmd/` or `internal/`). Tests MUST target exported contracts and use `test/testutil` polling/barriers instead of fixed-duration `time.Sleep` waits.
