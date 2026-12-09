# Gemini Harness v0.2.11+ Roadmap

Grounded in the v0.2.10 (`95ef551`) codebase audit and late-2026 coding agent harness realities (HarnessTax cost discipline, monolith hygiene, supply-chain hardening, and blind trace-driven verification).

## 0. Landed in v0.2.11 Prep (Verified)

- **Fixed 3 broken `main` tests**:
  - `internal/locks/manager_test.go`: injected deterministic clock via `newWithClock` so reload persistence tests do not fail after `2026-12-08`.
  - `cmd/gemini-harness/tool_schema_test.go`: updated `file_read` valid-arg hint assertion for `project_id`.
  - `cmd/gemini-harness/v0.20_integration_test.go` (`v020_integration_test.go`): registered project `alpha` via `project_manage` before project-scoped `job_start`/`job_inspect`.
- **Pi package manager supply-chain hardening (`internal/piext/packages.go`)**:
  - Added `--ignore-scripts` to `npm install` to block arbitrary `preinstall`/`postinstall` execution on host.
  - Added `-c core.hooksPath=/dev/null -c protocol.ext.allow=never` to `git clone`/`git pull` and rejected `ext::` URLs (with regression test).
- **HarnessTax byte-burn telemetry (`cmd/gemini-harness/audit.go`, `dispatch.go`)**:
  - Added `resp_bytes` to every `tool_request` and `operation` entry in `tool-audit.jsonl` so payload bloat is measurable per tool without lossy summaries.

---

## 1. Monolith & God-File Decomposition (Priority: P0)

Current non-test Go source is 38,156 LOC across 6 oversized hotspots:

| File | Size | LOC | Split Plan |
| :--- | ---: | ---: | :--- |
| `cmd/gemini-harness/runtime.go` | 46.3 KB | 1,437 | Split into `runtime_init.go`, `runtime_handlers.go`, `runtime_policy.go`, `runtime_serve.go`. |
| `internal/cdp/client.go` | 41.9 KB | 1,568 | Split into `client.go`, `ws.go` (RFC 6455 transport), `reaper.go` (idle lifecycle), `actions.go`. |
| `internal/bench/bench.go` | 41.8 KB | 1,328 | Split into `bench.go` (CLI/runner), `mcp_client.go`, `metrics.go`, `fixtures.go`. |
| `internal/gitops/gitops.go` | 29.9 KB | 1,032 | Separate read-only inspection (`status`/`diff`/`log`) from mutating ops (`commit`/`branch`/`push`/`stash`). |
| `internal/lsp/manager.go` | 26.7 KB | 1,030 | Separate JSON-RPC transport from server lifecycle/language detection. |
| `cmd/gemini-harness/catalog.go` + `dashboard.go` + `operator.go` | 73.1 KB | 1,600+ | Move static dashboard HTML/JS to `//go:embed` asset file; separate catalog registry from policy/operator commands. |

**Acceptance gate**: No single non-test `.go` file > 650 LOC; zero behavior regressions under `go test -race ./...`.

---

## 2. Desktop / CUA Build-Tag Quarantine (Priority: P0)

`internal/desktop/` + `cmd/gemini-harness/cua_*` currently account for **4,658 LOC** (plus 25 KB `cua_catalog.json`) compiled into every headless server binary even when `disable_desktop = true`.

- Gate `internal/desktop` and `cmd/gemini-harness/cua_*.go` behind `//go:build desktop` with a tiny `desktop_stub.go` (`//go:build !desktop`) returning a clear build-tag error if desktop mode is requested.
- Default `go build ./cmd/gemini-harness` and release binaries ship headless; publish optional `gemini-harness-desktop` release artifact or `-tags desktop` build flag.
- Remove `cua_catalog.json` from default binary `//go:embed`.

---

## 3. Context Discipline & HarnessTax Controls (Priority: P1)

Berkeley HarnessTax showed identical models swing 1.33x–5.1x in cost purely from schema bloat, re-billed context, and uncapped tool outputs.

- **Hard output byte budgets**: Enforce configurable per-op max payload caps (default 32 KB for `shell_exec`, `file_search`, `web_fetch`, `file_read`) with structured `{truncated: true, total_bytes, head, tail}` receipts instead of dumping giant blobs into context.
- **Audit cost CLI**: Add `gemini-harness audit-stats` reading `tool-audit.jsonl` to report top tools by cumulative `resp_bytes`, p50/p95 `duration_ms`, and error/retry rate.
- **Schema budget CI gate**: Add a unit test asserting total `describe(compact=true)` byte size stays under a strict ceiling (e.g., < 12 KB) so new tools cannot silently re-introduce MCP schema bloat.

---

## 4. Security & Concurrency Battle-Hardening (Priority: P1)

Close edge-case gaps from rapid v0.2.3–v0.2.10 shipping:

- **Pi packages (`internal/piext/packages.go`)**: Record resolved Git commit SHA or npm tarball integrity hash in `.manifest.json`; optionally run `npm`/`git` inside Bubblewrap when `execution_mode = "sandbox"`.
- **CDP lifecycle (`internal/cdp/`)**: Add stress tests for concurrent `CloseProject` + idle reaper fire + immediate re-launch under `-race`.
- **Advisory locks (`internal/locks/`)**: Add concurrent acquire/renew/release contention tests and atomic `O_EXCL`/lockfile guard if multiple processes ever share a workspace root.
- **OAuth 2.1 / Hub (`internal/gateway/oauth.go`, `internal/hub/oauth.go`)**: Add soak tests covering token rotation, revocation mid-session, PKCE replay rejection, and expired refresh cleanup.
- **CI enforcement (`.github/workflows/ci.yml`)**: Run `go test -race -count=1 ./...` on every push/PR so broken tests cannot land on `main`.

---

## 5. Immutable Blind Verifier & Trace-Driven Eval Loop (Priority: P2)

Instead of reviving an in-repo `internal/eval` that a self-modifying agent can peek at or reward-hack, build a strictly isolated external verification loop modeled on Meta-Harness / Modular Self-Repair:

- **Strict isolation**: Keep the benchmark suite, held-out tasks, and grading scripts in a **separate repository/directory outside `gemini-harness`** (read-only mount or separate OS user). The proposer never reads held-out test definitions or scoring code.
- **Raw trace filesystem (zero lossy summaries)**: Capture full per-run artifacts—`tool-audit.jsonl` (including `resp_bytes`), raw MCP JSON-RPC transcripts, exit codes, and `git diff`—in an append-only archive (`~/.local/share/gemini-harness-eval/runs/<run_id>/`) that the proposer can `grep`/`cat` directly.
- **Multi-objective acceptance gate**: Score every candidate harness patch on `(pass_rate, median_resp_bytes, tool_call_count, wall_time)`. Automatically reject patches that gain < 2% pass rate while increasing total `resp_bytes` or tool calls by > 15% (blocking retry-spam and bloat reward-hacking).
- **Sandbox boundary**: Run candidate harness builds inside Bubblewrap/systemd-run with read-only access to the verifier harness and zero ability to alter permissions, hooks, or scoring scripts.

---

## 6. v0.3.0 Implementation Plan

Architectural direction for v0.3.0: pivot to a native Linux runtime (`Gemini Web -> MCP -> native Linux runtime`) with deterministic, zero-inference context discipline and clean DDD package boundaries (typed domain ports, explicit infrastructure ACLs, digit-free filenames, and black-box `test/` suites).

### Core Runtime & Output Invariant

- **Completely remove sandbox mode, not merely disable it (Neon runtime direction):** Eliminate Bubblewrap/seccomp sandbox execution paths and `sandbox` vs `host` mode branching in favor of a single direct `Gemini Web -> MCP -> native Linux runtime` architecture while preserving path confinement (`internal/safefs`, `internal/hostpath`), process-group cancellation, emergency stop, and audit logging.
- **Deterministic actionable-output invariant:** Gemini receives only actionable information; full output remains locally retrievable; no model-based summarization, conversation compaction, or additional inference.

### Context & Output Discipline

- **Context mode ([`mksglu/context-mode`](https://github.com/mksglu/context-mode)):** Index large tool outputs locally and retrieve relevant excerpts on demand through bounded, queryable local storage rather than streaming raw blobs into the MCP response.
- **Rule-based masking:** Remove redundant logs, repetitive results, and boilerplate deterministically via explicit pattern/filter rules before responses reach Gemini.
- **Artifact management:** Persist generated reports, screenshots, binaries, and logs under typed artifact records and retrieve them on demand by ID/handle.

### Execution, Orchestration & Receipts

- **Adaptive execution:** Automatically select synchronous, background (`internal/jobs`), or batched execution behind typed dispatcher policies based on expected runtime and caller constraints.
- **Execution receipts:** Return compact, verifiable typed evidence structs covering edits, tests, failures, and uncertain execution outcomes without losing local ground-truth logs.
- **Advanced Code Mode:** Extend `internal/codemode` with conditional execution, parallel reads, intermediate variables, and selective output filtering while enforcing timeout and call-count budgets.

### Semantic Code & Browser Intelligence

- **Semantic repository navigation:** Maintain an incremental symbol index, dependency graph, references, and affected-file analysis (`internal/search`, `internal/lsp`, `internal/devtools`) behind typed query contracts.
- **Browser intelligence:** Extend the `internal/cdp` ACL with CDP accessibility snapshots, DOM diffs, console errors, and responsive viewport verification.

### Compatibility, Multi-Machine Routing & Continuation

- **Universal package compatibility:** Test Pi packages (`internal/piext`) against actual supported runtime APIs and report unsupported capabilities explicitly instead of failing silently.
- **Multi-machine execution:** Extend `internal/routing` with explicit typed routing to registered local or remote Linux machines.
- **Cross-account continuation:** Support explicit handoff between authorized Gemini accounts via typed continuation state/artifacts without conversation history transfer.
