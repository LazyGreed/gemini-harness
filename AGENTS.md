# Operational Contract

1. **Tool priority**: Use structured file/search tools (`file_read`, `file_write`, `file_edit`, `file_search`, `file_tree`, `semantic_nav`) and native `shell_exec` before GUI interaction.
2. **Semantic GUI first**: For desktop/browser verification, inspect accessibility trees (`browser_cdp` `accessibility_snapshot` or `cua_*`) and act via semantic element tokens before resorting to pixel coordinates.
3. **Deterministic actionable-output invariant**: Return only deterministic, actionable excerpts to Gemini via rule-based masking (`internal/masking`) and locally indexed retrieval (`internal/contextmode`, `internal/artifacts`). Full outputs remain locally retrievable; never use LLM summarization, conversation compaction, or additional model inference.
4. **V2 worktrees & ownership**: Isolate parallel or consequential edits in `.wt/<task-id>/<stream-id>` with explicit disjoint `write_globs`, linear non-merge commits, and clean worktree verification.
5. **Recovery ledger rules**: Never store ledgers inside worker worktrees. Keep ledgers lazy until needed; reserve each retry via `begin` before editing, respect `stagnation_limit=2` and `limit=8`, and escalate on `failure_recurred_after_replan`.
6. **Epistemic honesty**: Self-review and mechanical-only checks (`reviewer_kind="self_review"` or `"mechanical_only"`) always record `independent_verification=False`. Never claim unrun checks, extrapolated results, or external verification without `external_human` or `external_ci`.

# DDD & Pragmatic Programming

1. **Ubiquitous language**: Use consistent domain terminology (`ProjectID`, `MachineID`, `Session`, `Checkpoint`, `Job`, `Task`, `Stream`, `ArtifactID`, `EntryID`, `ExecutionReceipt`) across CLI flags, `docs/`, and `internal/` packages. Avoid ad-hoc synonyms or milestone/version-prefixed names.
2. **Bounded contexts & inward dependencies**: Keep `cmd/gemini-harness/` as a thin composition root (`main()` delegating to `internal/cli`). Separate application wiring (`internal/harness`, `internal/dispatch`, `internal/config`, `internal/routing`, `internal/hooks`, `internal/audit`, `internal/dashboard`), core domain contexts (`workflow`, `jobs`, `checkpoint`, `idempotency`, `locks`, `teamboard`, `codemode`, `contextmode`, `masking`, `artifacts`, `receipts`, `adaptive`, `semantic`), and infrastructure adapters. Dependencies point inward toward domain contracts and leaf utilities; never embed MCP dispatch or workflow/task rules inside infra adapters or `cmd/`.
3. **Typed domain models (no primitive obsession)**: Model domain entities, value objects, commands, and results with typed Go structs and enums (e.g., `Strategy`, `Outcome`, `ArtifactKind`, `MachineTransport`, typed `*Options`/`*Result` structs) rather than untyped `map[string]any` bags, raw `bool` mode flags, or unchecked string IDs.
4. **Anti-corruption layers (ACLs)**: Isolate external protocols and OS boundaries behind explicit ACL packages: `internal/cdp` (Chrome CDP/WebSocket & browser intelligence), `internal/compute` (native Linux process-group execution & confined file/patch ops), `internal/desktop` & `internal/cua` (native Xvfb/WM/AT-SPI2/CUA), `internal/gateway` / `internal/hub` / `internal/oauth` (HTTP/MCP/OAuth 2.1), `internal/piext` (native Node/Bun Pi sidecar & compatibility verifier), and `internal/gitops` (Git).
5. **DRY & shared leaf primitives**: Reuse `internal/argutil` (typed arg decoding including `json.Number`), `internal/safefs` (confined symlink-safe FS ops, atomic writes, UTF-8/bounded writers), `internal/hostpath` (path resolution and `.harness` confinement), `internal/netguard` (loopback and SSRF validation), and `test/testutil` instead of duplicating logic across packages.
6. **Orthogonality & clean boundaries**: Communicate through narrow exported interfaces/ports and DTOs; never couple packages to positional indices (such as magic `ExtraFiles` offsets) or unexported sibling internals.
7. **Explicit validation & error wrapping**: Validate inputs and configuration early (including `toml.MetaData.Undecoded()` and `filepath.Match` globs). Always wrap propagated errors with `%w`; never silently swallow errors (`_ = err`) or fall back silently (e.g., degraded persistence or failed hooks) without explicit error propagation or structured logging.
8. **Small single-purpose functions & resource lifecycle**: Keep functions focused with shallow nesting and early returns. Always pair acquired resources (file descriptors, advisory locks, child process groups, tickers, SSE streams) with `defer` cleanup and `context.Context` cancellation.

# Naming & Test Layout

1. **No digits in filenames**: Filenames across the repository (`cmd/`, `internal/`, `test/`, `docs/`) MUST NOT start with or contain digits (no milestone/version tags such as `v029_*`, `m0_*`, `bucket3_*`, or `roadmap-v*`). Use domain-driven names.
2. **Top-level black-box `test/` layout**: All Go tests MUST live under `test/<package>/` as black-box `package <pkg>_test` suites (zero colocated `*_test.go` files in `cmd/` or `internal/`). Tests MUST target exported contracts and use `test/testutil` polling/barriers instead of fixed-duration `time.Sleep` waits.

# Architectural RFC Governance

- All changes MUST comply with the accepted RFCs in `docs/rfcs/README.md` (`RFC-0001` through `RFC-0007`):
  - **RFC-0001**: Pure host execution (no sandbox / no `..` path confinement), read-only `auth show`, default rule-based in-memory secret masking (`enable_secret_masking`).
  - **RFC-0002**: 6 top-level MCP tools, 35-op core catalog (including `team_board`), strict `project_id` scoping (`file_edit(edits[])`, `codemode`, `semantic_nav`), `MERGE_HEAD` commit handling, no re-adding `account_continuation`.
  - **RFC-0003**: 35-key canonical Go config schema (29 active host-mode keys, amended by `RFC-0007`) in `internal/config/schema.go` driving the embedded Control Center (6 core pages + optional 7th `Team Board` tab; no UI drift, no env/CLI persistence, no silent restarts).
  - **RFC-0004**: General Pi SDK shim (no package-specific hacks) and unified skills discovery in `workspace_bootstrap`.
  - **RFC-0005**: Unified `browser_cdp` across Chromium CDP, LibreWolf/Firefox WebDriver BiDi, and loopback WebExtension Bridge (`extensions/browser-bridge/`).
  - **RFC-0006**: Stdlib-first single binary, `Setpgid` job teardown, `--version` LSP probing.
  - **RFC-0007**: Peer-to-peer `team_board` op (preserving the 6-tool MCP surface), standalone `gemini-harness teamboard` host subcommand, `.harness/private/teamboard-profiles.json` (`0600`) credential profiles, atomic claims/leases, bounded `wait_sec <= 15s` outside `Dispatcher.reads`, and optional 7th Control Center tab.
- Any change that intentionally reverses an accepted RFC invariant MUST add a superseding RFC in `docs/rfcs/` first.
