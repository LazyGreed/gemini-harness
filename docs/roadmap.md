# Gemini Harness Roadmap

Architectural roadmap and completed milestones for Gemini Harness.

---

## 1. Monolith Decomposition & DDD Refactoring (Completed)

- Decomposed oversized runtime, CDP, benchmark, Git, LSP, and dashboard files into focused domain packages with inward-pointing DDD boundaries.
- Migrated all Go tests to top-level black-box `test/<package>/` suites using `test/testutil` with zero digits in filenames.
- Consolidated shared leaf primitives (`internal/argutil`, `internal/safefs`, `internal/hostpath`, `internal/netguard`).
- Hardened Pi package installation (`npm install --ignore-scripts`, `git -c core.hooksPath=/dev/null -c protocol.ext.allow=never`, `ext::` rejection) and added `resp_bytes` telemetry to `tool-audit.jsonl`.

---

## 2. Desktop / CUA Build-Tag Quarantine (Planned)

- Gate `internal/desktop` and CUA handlers behind `//go:build desktop` with a small `!desktop` stub so headless release binaries ship minimal footprints by default.
- Publish an optional `gemini-harness-desktop` build artifact alongside the default headless binary.

---

## 3. Audit Cost CLI & Schema Budget CI Gate (Planned)

- **Audit cost CLI:** Add `gemini-harness audit-stats` reading `tool-audit.jsonl` to report top tools by cumulative `resp_bytes`, p50/p95 `duration_ms`, and error/retry rate.
- **Schema budget CI gate:** Assert total `describe(compact=true)` byte size stays under a strict ceiling so new tools cannot silently re-introduce MCP schema bloat.

---

## 4. Concurrency & Soak Testing (Planned)

- **Pi packages (`internal/piext`):** Record resolved Git commit SHA or npm tarball integrity hash in `.manifest.json`.
- **CDP lifecycle (`internal/cdp`):** Stress-test concurrent `CloseProject` + idle reaper fire + immediate re-launch under `-race`.
- **Advisory locks (`internal/locks`):** Concurrent acquire/renew/release contention tests and atomic `O_EXCL` lockfile guards.
- **OAuth 2.1 / Hub (`internal/gateway`, `internal/hub`):** Soak tests covering token rotation, revocation mid-session, PKCE replay rejection, and expired refresh cleanup.

---

## 5. Immutable Blind Verifier & Trace-Driven Eval Loop (Planned)

- **Strict isolation:** Keep the benchmark suite, held-out tasks, and grading scripts outside `gemini-harness` (read-only mount or separate OS user).
- **Raw trace filesystem (zero lossy summaries):** Capture full per-run artifacts (`tool-audit.jsonl` including `resp_bytes`, raw MCP JSON-RPC transcripts, exit codes, and `git diff`) in an append-only archive.
- **Multi-objective acceptance gate:** Score candidate harness patches on `(pass_rate, median_resp_bytes, tool_call_count, wall_time)` and reject bloat or retry-spam regressions.

---

## 6. v0.3.0 Implementation Plan: Implemented in `v0.3.0`

All 13 capabilities from the v0.3.0 Neon Native Linux Runtime & Deterministic Context Discipline plan are implemented and verified with black-box `test/` suites:

### Core Runtime & Output Invariant

- [x] **Neon native Linux runtime (`internal/compute`, `internal/desktop`, `internal/config`, `internal/harness`, `internal/piext`):** Completely removed Bubblewrap/seccomp sandbox execution and `sandbox` vs `host` branching in favor of a single direct `Gemini Web -> MCP -> native Linux runtime` architecture while preserving path confinement (`internal/safefs`, `internal/hostpath`), process-group cancellation (`Setpgid`/`Kill(-pgid)`), emergency stop, and `0600` JSONL audit logging.
- [x] **Deterministic actionable-output invariant (`internal/harness`, `internal/masking`, `internal/contextmode`):** Gemini receives only deterministic, masked, actionable excerpts; full outputs remain locally retrievable on disk; zero model-based summarization, conversation compaction, or additional inference.

### Context & Output Discipline

- [x] **Context mode (`internal/contextmode`):** Local output indexer, chunked storage, ranked term-frequency `query`, and bounded 1-based `read_range` retrieval by `EntryID`.
- [x] **Rule-based masking (`internal/masking`):** Deterministic rule pipeline (`strip_ansi`, `collapse_cr`, `collapse_duplicates`, `drop_line_regex`, `drop_line_prefix`, `replace_regex`) stripping noise and boilerplate before responses reach Gemini.
- [x] **Artifact management (`internal/artifacts`):** Atomic `safefs`-backed typed artifact store (`report`, `screenshot`, `binary`, `log`, `diff`, `other`) with SHA-256 digests and on-demand retrieval by `ArtifactID`.

### Execution, Orchestration & Receipts

- [x] **Adaptive execution (`internal/adaptive`):** Deterministic `Planner` selecting `sync`, `background`, or `batched` execution from typed `Policy`, `Hint`, and `RequestProfile` contracts with caller overrides and fallbacks.
- [x] **Execution receipts (`internal/receipts`):** Compact, SHA-256 verifiable `ExecutionReceipt` records (`edit`, `test`, `command`, `batch`) covering `success`, `failed`, `uncertain`, `timeout`, and `cancelled` outcomes backed by `LogStore`.
- [x] **Advanced Code Mode (`internal/codemode`):** Structured `Plan`/`RunPlan` execution plus JS/Python helpers supporting `$var`/`${var.path}` variable stores, `when` conditions, bounded `parallel_read`, and deterministic `select_fields` under timeout and `max_tool_calls` caps.

### Semantic Code & Browser Intelligence

- [x] **Semantic repository navigation (`internal/semantic`):** Incremental stdlib symbol index (`Go` AST + TS/JS/Python extractors), reference tracking, forward/reverse dependency graphs, and `affected_files` impact analysis with atomic `safefs` persistence.
- [x] **Browser intelligence (`internal/cdp`):** Extended `internal/cdp` ACL with `accessibility_snapshot` (pruned AX tree), `capture_dom_snapshot` + deterministic `dom_diff`, 200-entry `console_errors` ring buffer, and multi-viewport `responsive_verify`.

### Compatibility & Multi-Machine Routing

- [x] **Universal package compatibility (`internal/piext`):** `VerifyPackageCompat` / `CompatReport` auditing Pi packages against supported runtime APIs and reporting unsupported capabilities explicitly instead of failing silently.
- [x] **Multi-machine execution (`internal/routing`):** Typed `MachineRegistry` and `MachineExecutor` routing to registered local (`TransportLocal`) or remote Linux machines over non-interactive SSH (`TransportSSH`, `BatchMode=yes`, `ConnectTimeout`).

## 7. v0.3.1 Release: Implemented in `v0.3.1`

- [x] **Control Center 6-page redesign & schema-driven Settings (`internal/dashboard`, `internal/config`):** Schema-driven `config.toml` editor with provenance badges, diff preview, live vs. restart indicators, and cursor-based job log streaming.
- [x] **Multi-backend browser automation (`internal/cdp`, `extensions/browser-bridge`):** Added pure-Go WebDriver BiDi backend (LibreWolf/Firefox with `MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=1`), loopback WebExtension Bridge, and unified cross-backend `dom_snapshot`.
- [x] **Default secret masking & catalog consolidation (`internal/masking`, `internal/dispatch`):** Rule-based + Luhn secret masking enabled by default (`enable_secret_masking = true`), `account_continuation` removed, and overlapping ops consolidated behind hidden deprecated aliases.
- [x] **Architecture RFCs (`docs/rfcs/`):** Formalized `RFC-0001` through `RFC-0006` architectural invariants.

## 8. Team Board Collaboration (RFC-0007) & Context Refinements (Implemented)

- [x] **Peer-to-peer Team Board (`internal/teamboard`, `internal/cli`, `internal/dispatch`):** Added the `team_board` operation (35 core ops total, preserving the 6 top-level MCP tools), standalone `gemini-harness teamboard <serve|profile|member>` CLI, `.harness/private/teamboard-profiles.json` (`0600`) credential profiles, `/healthz` and `/v1/teamboard/call` HTTP endpoints, atomic scope leases, and bounded `wait_sec <= 15s` polling isolated from `Dispatcher.reads`.
- [x] **Canonical config & Control Center tab (`internal/config`, `internal/dashboard`):** Expanded canonical schema to 35 total keys (29 active in host mode) with `enable_team_board`, `team_board_max_messages`, and `team_board_default_lease_sec`, plus the optional 7th `Team Board` Control Center tab (`RFC-0007` accepted).
- [x] **Context efficiency refinements (`internal/compute`, `internal/devtools`, `internal/dispatch`, `internal/workflow`):** Defaulted `file_tree` to `format="tree"`, added 3-tier source priority and dynamic signature caps to `repo_map`, added `MinBatchSpillBytes = 1024` envelope spilling in `batch_read`, and added `omitempty` on `ContextDocument.Content`.

## 9. v0.5.0 Temporal Context, Preemptive Lanes & Foundations (Implemented)

- [x] **Temporal & deterministic context discipline (`internal/contextmode`, `internal/harness`):** Added inclusive `since`/`until` temporal filtering to `context_mode` `query`, evenly-spaced temporal window sampling (`recall` with `since_expr`, `max_samples`, `max_excerpt_bytes`), and zero-LLM deterministic rolling digest compaction (`compact` preserving immutable raw `.raw`/`.idx.json` artifacts).
- [x] **Preemptive per-lane cancellation & ephemeral monitors (`internal/dispatch`, `internal/devtools`, `internal/harness`):** Added `LaneRegistry` monotonic preemption epochs (`PreemptLane`, `LaneEpoch`) with lossless partial `batch` commit (`interrupted`, `interrupted_at`, `lane_epoch`) isolated from global `ErrEmergencyStop`, plus `monitor` `ephemeral = true` to bypass `context_mode` indexing while retaining secret masking.
- [x] **Config SSOT, schema budget gate & Wayland RFC (`internal/config`, `internal/dispatch`, `docs/rfcs`):** Derived `config_reload` catalog description directly from `config.LiveReloadableSummary()`, added a `describe(compact=true) <= 16384` byte schema budget CI test, and authored `RFC-0011` (`Proposed`) specifying Wayland display backend interfaces and `//go:build desktop` quarantine.
