# Gemini Harness Roadmap

Architectural roadmap and completed milestones for Gemini Harness.

---

## 1. Monolith Decomposition & DDD Refactoring (Completed)

- Decomposed oversized runtime, CDP, benchmark, Git, LSP, and dashboard files into focused domain packages with inward-pointing DDD boundaries.
- Migrated all Go tests to top-level black-box `test/<package>/` suites using `test/testutil` with zero digits in filenames.
- Consolidated shared leaf primitives (`internal/argutil`, `internal/safefs`, `internal/hostpath`, `internal/netguard`).
- Hardened Pi package installation (`npm install --ignore-scripts`, `git -c core.hooksPath=/dev/null -c protocol.ext.allow=never`, `ext::` rejection) and added `resp_bytes` telemetry to `tool-audit.jsonl`.

---

## 2. v0.5.1 — Exhaustive Security, Concurrency & Reliability Hardening (Implemented)

- [x] **Pi & Quarantine trust boundary (`internal/piext`, `internal/quarantine`, `internal/cli`):** Stopped/disabled quarantined sidecars, blocked Tier 2 hooks (`InterceptToolCall`/`ProcessToolResultWithArgs`) for quarantined extensions, isolated `PIEXT_READY`/`PIEXT_INCOMPATIBLE` onto a dedicated blocking control channel, scrubbed package-install env with capped output + `GIT_TERMINAL_PROMPT=0`/`core.fsmonitor=false`, hardened `quarantine/store.go` (`O_NOFOLLOW`, `0600`, 8 MiB cap, `flock`), and removed implicit `$HOME/gemini-workspace` fallback on `quarantine approve`.
- [x] **Auth, Proxy, Masking & FS boundaries (`internal/hub`, `internal/gateway`, `internal/netguard`, `internal/oauth`, `internal/masking`, `internal/compute`, `internal/safefs`):** Full token-family revocation + rollback in `hub/oauth.go`, non-root hardened hub systemd unit + `HubGroup` validation, fail-closed `gateway.New` for `TrustedProxy` (requiring `UnixSocket` or `TrustedProxyToken`), blocked `Via`/`X-Forwarded-Proto|Port|Server` in `netguard`/`oauth`, added `ghub_`/`ghubr_`/`sk_live_`/`sk_test_`/`gsk_`/`xai-` + invisible-Unicode/Tags (`U+E0000–U+E007F`) masking, dirfd-anchored `safefs` `Renameat`/`RemoveFileNoFollow` + `O_NONBLOCK` in `patch_linux.go`, and prepended `GEMINI_COMPUTE_TREE` before user env.
- [x] **Browser, Desktop, Dashboard & Runtime (`internal/cdp`, `extensions/browser-bridge`, `internal/desktop`, `internal/dashboard`, `internal/dispatch`, `internal/adaptive`, `internal/harness`, `internal/receipts`, `internal/checkpoint`, `internal/codemode`, `internal/teamboard`, `internal/ops`):** Disabled redirects/proxy on `cdp.Client.http`, reset bridge metadata on reconnect, enforced `http`/`https`/`about:blank` allowlist + active-tab screenshot check in `browser-bridge`, bounded concurrent Unix-socket IPC in `desktop/supervisor.go` + `m.gate` in `WaitChild`, fixed `#btn-ext-reload` double-submit + `starting`/`interrupted` job states in dashboard, aligned `adaptive_plan` enum, attached lane context before `executeIdempotent`, held `settingsMu` in `ReloadConfig`, enforced `0700` state/receipts dirs + hash-suffixed receipt filenames, added SHA-256 + bounded reads on `checkpoint.Restore`, `UseNumber()` + `project_id` enforcement in `codemode`, error propagation + idempotency merge in `teamboard/store.go`, and error handling in `instance_lock_linux.go`.
- [x] **Test hygiene & privacy (`test/`):** Isolated `HOME` in `test/harness/helpers_test.go`, replaced `time.Sleep` in `test/jobs/epoch_fencing_test.go`, gated live LibreWolf smoke test behind `GEMINI_LIVE_BROWSER_TESTS=1`, and anonymized hardware GPU fixture names.
- [x] **v0.5.1 review follow-up fixes (`internal/desktop`, `internal/gateway`, `internal/harness`, `internal/config`, `internal/masking`, `internal/piext`, `internal/dispatch`):** Returned directly on `ctx.Done()` in `desktop/supervisor.go` to prevent semaphore drain/deadlock on closed connections; enforced per-request Unix-socket provenance (`gateway.ConnContext`) and initial `config`/`harness` `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN` wiring (completed across `hub`, `cli`, `gateway`, and `masking` in `v0.5.2` below); preserved legitimate ZWJ/ZWNJ/Khmer/Persian invisible runes via offset-mapped scanning in `masking/secrets.go`; marked fully quarantined extensions as `StatusError` in both `piext.Reload` and `restartSidecar`; and tracked `context.Canceled`/`DeadlineExceeded` explicitly for parallel `batch` `interrupted_at`.

---

## 2a. v0.5.2 — Trusted-Proxy Wiring, Hardening & Masking (Implemented)

- [x] **Hub, CLI & config wiring (`internal/config`, `internal/cli`, `internal/hub`):** Loaded env-only (`toml:"-"`) restart-required `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN` in `cli.runHub` with an immutable `hub.Server` snapshot (`hub` does not forward env across `systemctl`; default `install-system` remains Unix-socket-only), updated `hub.workerIsIdle` to send `Host: 127.0.0.1` and require `200 OK`, allowed token-only TCP `--trusted-proxy` only on loopback binds (non-loopback exits `2` via `--host` or `trust_cloudflare = false`; `config.Load` exits `1` for config-file `host = "0.0.0.0"` with default `trust_cloudflare = true`), and rejected whitespace-only tokens while unset/`""` disables token mode.
- [x] **Gateway auth & host-header hardening (`internal/gateway`):** Enforced strict token precedence over Unix-socket provenance (`401` without a single matching `X-Harness-Proxy-Token` header; no fallback), rejected duplicate `X-Harness-Proxy-Token` and `X-Harness-Principal` headers, switched to constant-time SHA-256 digest comparison, rejected whitespace-only tokens in `gateway.New`, and narrowed the `Host` allowlist bypass to `/mcp` only.
- [x] **Proxy-token masking & docs (`internal/masking`, `docs/multi-user-hub.md`, `docs/cli-reference.md`):** Added `PROXY[_-]TOKEN` KV masking for `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN` and `X-Harness-Proxy-Token` (preserving existing `isLikelyRealSecret`/`example` exemptions) and aligned trusted-proxy, systemd `EnvironmentFile=`, cross-tenant shared-secret caveat, and `0660 %i:%i; dir 0700` documentation.

---

## 2b. v0.5.x — Durability, Storage & Protocol Hardening (Implemented)

- [x] **Durability policy split (`internal/safefs`, `internal/contextmode`):** Added `safefs.WriteFileAtomicNoSync` for rebuildable `contextmode` raw/index cache writes while keeping crash-critical metadata/credential stores (`WriteFileAtomic` / `WriteFileAtomicCAS`) fully synced (`fsync` + parent `dirsync`, preserving `RFC-0001`). (`semantic.Index.saveState()` `NoSync` follow-up shipped in `v0.5.3`, §2c; optional `XDG_RUNTIME_DIR` cache placement remains open without changing the `RFC-0003` 40-key schema.)
- [x] **CAS locking & cross-mount atomicity (`internal/safefs`, `internal/compute`):** Serialized check-then-rename CAS writes in-process with refcounted keyed `safefs.LockPath` (zero stray `.lock` files in user repos) and staged `compute.Engine.atomicWrite` temp files in the target's pinned parent directory (`EXDEV`-safe) with full `O_NOFOLLOW`/symlink/`.wt` confinement.
- [x] **Streaming & forward-compatible audit recovery (`internal/audit`):** Replaced unbounded `io.ReadAll` in `Recover()` with bounded streaming `bufio.Reader` scans (1 MiB max line cap) and verified `frame_len`/`crc32c` against raw JSON payload bytes (stripping only top-level frame fields) so unknown future fields survive recovery.
- [x] **Indexed `read_range` I/O (`internal/contextmode`):** Updated `ReadRangeBounded` to use `LineOffsets` with `io.NewSectionReader` (`ReadAt`) capped to `maxBytes+1` (or `8 MiB`), with bounded sequential `bufio.Reader` fallback when `LineOffsets` is missing or short.
- [x] **HTTP timeout parity & SSE safety (`internal/hub`, `internal/piext`):** Non-streaming servers (`hub/dashboard.go`, `piext/manager.go`) set `ReadHeaderTimeout: 5s`, `ReadTimeout: 15s`, `IdleTimeout: 1m`, and `MaxHeaderBytes: 16 << 10`; the streaming/SSE reverse-proxy server (`hub/hub.go`) sets header/idle limits and omits `ReadTimeout` to keep SSE connections open.
- [x] **Audit cost CLI & lane snapshot API (`internal/cli`, `internal/dispatch`):** Implemented read-only `gemini-harness audit-stats [--json] [--audit-log PATH]` (shipped in `v0.5.3`, §2c) and added sorted read-only `Dispatcher.LaneSnapshots()` / `LaneRegistry.Snapshot()` alongside existing `PreemptLane`/`LaneEpoch`. Remote daemon IPC for `PreemptLane` remains deferred because no live lane-preempt control endpoint exists in `internal/dashboard`, `internal/harness`, or `internal/hub`.
- [x] **Schema budget CI gate (Implemented in `v0.5.0`):** `test/dispatch/catalog_budget_test.go` asserts `describe(compact=true) <= 16384` bytes so new tools cannot silently re-introduce MCP schema bloat.
- [x] **CI & static analysis (`.github/workflows/ci.yml`, `go.mod`):** Bumped `go.mod` to `go 1.26.0` and added `govulncheck` to CI (advisory `staticcheck` with `continue-on-error: true` added in `v0.5.3`, §2c).
- [x] **Lifecycle, merge, lane, recall & DoH hardening (`internal/lsp`, `internal/teamboard`, `internal/dispatch`, `internal/contextmode`, `internal/ops`, `internal/audit`):** Bound shared LSP process lifetime to manager-owned context canceled in `Close()`, prevented revoked claim resurrection and sorted merged messages by `Seq` in `teamboard`, propagated `Interrupted`/`InterruptedAt` in parallel `batch` with bounded LRU eviction for idle `LaneRegistry` entries, aligned `RecallWindow` multi-term AND/fallback matching, applied `netguard.NewSafeHTTPTransport` for nil-transport `ResolveDoH` clients, and removed dead `io.EOF` branch in `audit.Log.Recover`.

---

## 2c. v0.5.3 — Trusted-Proxy Hardening, Masking & Cross-Carrier Defense (Implemented)

Threat-model motivation: `arXiv:2612.41397` motivates deterministic, zero-LLM defenses across extension, skill, guidance, and hook carriers. Explicit non-goals: no LLM scanners, no Tool-Guard planners, and no MCP-exposed contract approval (`RFC-0010`).

- [x] **Trusted-proxy token validation, provenance parity & `/mcp` host checks (`internal/proxyauth`, `internal/config`, `internal/cli`, `internal/gateway`, `internal/hub`):** Added shared `proxyauth.ValidateTrustedProxyToken` requiring enabled tokens to be `>= 32` ASCII bytes in `[A-Za-z0-9_-]` (`openssl rand -hex 32` or `openssl rand -base64 32 | tr '+/' '-_' | tr -d '='`; breaking change for short/dotted/custom tokens). Wired `applyTrustedProxyTokenEnv` into `config.LoadWithProvenance` for parity with `config.Load`. Removed the `/mcp` `Host` allowlist bypass so every `/mcp` method (including `OPTIONS` CORS preflight) requires an allowed `Host` (`403 Forbidden` on spoofed `Host`). Deferred `s.store.root.Lstat(stateFile)` until after `mcpPrincipal` auth and skipped grant-file checks when `TrustedProxy` is enabled or principal is `"operator"`.
- [x] **Proxy-token & JSON KV masking (`internal/masking`):** Added redaction rules for Go-map `KEY:[...]`, quoted JSON/KV values (`>= 4` chars, escaped quotes), and explicit unquoted `GEMINI_HARNESS_TRUSTED_PROXY_TOKEN` / `X-Harness-Proxy-Token` values (`>= 4` chars, covering all-digit and dotted tokens); allowed an optional closing quote on generic JSON-quoted secret keys (`>= 8` chars); skipped dummy placeholders plus `none`/`disabled`/`null`/`unset` via `isLikelyRealProxyToken`.
- [x] **Cross-carrier quarantine, handler hashing & provenance (`internal/quarantine`, `internal/workflow`, `internal/hooks`, `internal/piext`):** Redacted quarantined skill `Description` (`"[redacted: quarantined]"`) and `Frontmatter` in `listSkills` and excluded quarantined descriptions from query matching. Added `quarantine.PolicyPending` (`"pending"`) for opt-in untrusted-repo baselining and opt-in `KindGuidance` / `KindHook` contract helpers (`workflow.BuildGuidanceSnapshot`, `workflow.EvaluateGuidanceContract`, `workflow.EvaluateWorkspaceGuidance`, `hooks.BuildContractSnapshot`) without changing default auto-baseline loading. Tagged deterministic `carrier` / `untrusted_source` provenance on `NestedGuidanceDocument` (`"guidance"`, non-root untrusted), `SkillDetail` (`"skill"`, `user`/`package` untrusted), and `piext.ToolResultEnvelope` / `CallToolEnvelope` (`"pi_extension"`, always untrusted). Added symlink-safe JS/TS handler hashing (`quarantine.HashExtensionFiles` / `HashExtensionFilesInDir`: `.js`/`.mjs`/`.cjs`/`.ts`/`.mts`/`.cts`, `1 MiB`/file, `8 MiB`/ext, `128` files, depth `4`, `512` entries) and recorded `commit_sha` / `integrity` in `.pi/packages/.manifest.json`.
- [x] **Co-activation telemetry, semantic `NoSync` cache & advisory CI (`internal/contextmode`, `internal/audit`, `internal/cli`, `internal/semantic`, `.github/workflows/ci.yml`):** Normalized carrier metadata (`contextmode.CarrierMetadataKey` / `EntryCarrier`), added verified `audit.SummarizeCoactivationFile` and read-only `gemini-harness quarantine coactivation [--json] [--audit-log PATH]`, switched `semantic.Index.saveState()` to `safefs.WriteFileAtomicNoSync` with corrupt/empty JSON rebuild recovery in `NewIndex`, and added advisory `staticcheck` (`continue-on-error: true`) in CI.
- [x] **Audit stats, lane snapshots, `piext` envelope propagation & OAuth `loadWithInfo` (`internal/cli`, `internal/dispatch`, `internal/harness`, `internal/gateway`, `62571ed`):** Added read-only `gemini-harness audit-stats [--json] [--audit-log PATH]` (`O_RDONLY|O_NOFOLLOW|O_NONBLOCK`, `0600`/regular-file check, zero dirs on missing files, `.1` + active `tool-audit.jsonl`, `1 MiB` line cap, `audit.VerifyLine`, sorted `ops[]`, and `carrier_summary`). Added `LaneSnapshot` plus sorted `LaneRegistry.Snapshot()` / `Dispatcher.LaneSnapshots()` without changing the 6-tool / 35-op MCP surface (remote daemon IPC for `PreemptLane` stays deferred without a live control endpoint). Switched `callPiExtDirect` to `CallToolEnvelope` so `carrier` (`"pi_extension"`) and `untrusted_source` (`true`) propagate to callers. Added `store.loadWithInfo()` returning the opened file's `os.FileInfo` (or cached `FileInfo`) and threaded it through `authenticated` -> `mcpPrincipal` -> `mcp` -> `grantsChanged(before os.FileInfo)` with `nil` and `Mode()` checks, closing the OAuth `grantsChanged` TOCTOU window.
- [x] **Oversized audit-frame drain fix (`internal/audit`, `f0f37b8`):** Avoided draining the next valid line after a newline-terminated oversized frame in `readBoundedAuditLine`/`readVerifiedAuditFile`, returning immediately on non-EOF read errors and breaking on `io.EOF` during drain.

---

## 2d. v0.5.4 — Quarantine Fail-Closed, Provenance & Audit Scan Hardening (Pending main merge)

- [x] **Fail-closed skill quarantine on evaluation error (`internal/workflow`, `test/workflow`, `test/harness`):** Set `item.QuarantineState = quarantine.StateChanged` on `evalErr` in `listSkills` so unverified `Description` and `Frontmatter` stay redacted, excluded from `query`, and omitted by MCP `ListPrompts` (`RFC-0010`), with black-box `workflow` and `harness` regression tests.
- [x] **Immutable `piext` envelope carrier (`internal/piext`, `test/piext`):** Decoded sidecar `invoke_tool` output into a private `Result`/`Updates` struct in `CallToolEnvelope` and constructed `Carrier: CarrierPiExtension`, `UntrustedSource: true` unconditionally so unsandboxed sidecars cannot spoof trust fields (`RFC-0008`).
- [x] **Deep package-root handler hashing (`internal/piext`, `test/piext`):** Aligned `findPackageDirForExt` walk depth to `depth < quarantine.MaxExtensionHashDepth` (`4`, matching `walkExtensionFilesInRoot`) so deep layouts (`src/features/tool/index.js`) detect tampering in shared/sibling modules (`RFC-0010`).
- [x] **Shared verified audit-file scanner (`internal/audit`, `internal/cli`, `test/audit`, `test/cli`):** Exported `audit.ScanVerifiedFile` and `audit.ScanVerifiedReader` and removed the duplicated bounded-line/drain loop from `audit_stats.go`, fixing non-EOF read-error return and `io.EOF`-during-drain `break` while preserving raw-line `tokens` extraction.
- [x] **Roadmap SHA & doc hygiene (`docs/roadmap.md`):** Replaced the dangling commit citation with reachable `62571ed` in `§2c`, recorded `f0f37b8` in `§2c`, updated `§2b` heading from `(Planned)` to `(Implemented)` (retaining inline deferrals), and corrected the `§9` cross-reference from `§2` to `§2b`.
- [ ] **Post-`v0.5.4` hardening follow-ups:** Track `DiscoveredExtension.PackageDir` propagation and boundary/walk-past fixes (`internal/piext`), `CallPiExt` (`action="call_tool"`) envelope provenance / `warnings` / `Updates` bounds (`internal/harness`, `internal/piext`), and `workspace_bootstrap` warning propagation plus quarantined frontmatter `item.Name` / `bootstrapLeanRuntimeSnapshot` policy (`internal/workflow`, `internal/harness`).

---

## 3. v0.6 — Concurrency, Performance & Desktop Quarantine (Planned)

- [x] **Bounded parallel semantic indexing (`internal/semantic`):** Parallelized file parsing in `Refresh` behind a bounded worker pool (`min(runtime.NumCPU(), 6)`) with deterministic merge order and defensive `cloneFileNode` snapshots in `saveState()`.
- [ ] **Toolchain, PGO & JSONv2 benchmarks:** Maintain repeatable `benchstat` baselines comparing Go 1.25 vs 1.26/1.27 (Green Tea GC and modern vector paths), release-build `-pgo=default.pgo`, `GOEXPERIMENT=jsonv2`, and runtime `GOMEMLIMIT` behavior under sustained workloads.
- [ ] **Optional stdlib HTTP compression (`internal/gateway`):** Benchmark opt-in `compress/gzip` (stdlib-only per `RFC-0006`) on non-SSE Streamable HTTP JSON responses; preserve unflushed SSE semantics (`RFC-0009`).
- [ ] **Dynamic-dispatch boundaries & worktree reuse (`internal/semantic`):** Report unresolved dynamic dispatch honestly (preserving byte offsets with comment/string blanking) and reuse existing linked-worktree `git-common-dir` detection where applicable.
- [ ] **Desktop / CUA build-tag quarantine & Wayland (`RFC-0011`, `Proposed`):** Gate `internal/desktop` and CUA handlers behind `//go:build desktop` with a minimal headless default, `DisplayBackend` abstraction (X11 / Wayland / Portal), safe `wl-copy` handling, and optional `gemini-harness-desktop` artifact while keeping desktop hard-disabled in sandbox mode (`RFC-0008`).

---

## 4. v0.7 — Blind Verifier, Retrieval Evals & Soak Testing (Planned)

- [ ] **Immutable blind verifier & retrieval eval loop:** Keep the benchmark suite, held-out tasks, and grading scripts outside `gemini-harness` (read-only mount or separate OS user). Capture raw per-run traces (`tool-audit.jsonl` with `resp_bytes`, raw MCP JSON-RPC transcripts, exit codes, `git diff`) and score `(pass_rate, median_resp_bytes, tool_call_count, wall_time)` alongside retrieval metrics (`recall`, `MRR`, `edgeDensity`).
- [ ] **Concurrency & supply-chain soak suites (`internal/piext`, `internal/cdp`, `internal/locks`, `internal/hub`):**
  - [x] Record resolved Git commit SHA (`commit_sha`) or npm tarball integrity hash (`integrity`) in Pi `.manifest.json` (implemented in `v0.5.3`, §2c).
  - Stress-test concurrent `CloseProject` + idle reaper fire + immediate re-launch under `-race`.
  - Run concurrent acquire/renew/release lock contention tests and atomic `O_EXCL` lockfile guards.
  - Run OAuth 2.1 / Hub soak tests covering token rotation, revocation mid-session, PKCE replay rejection, and expired refresh cleanup.
- [ ] **Recoverable discovery error contract & preflight hints:** Scope opt-in `isError: false` guidance for pure discovery misses (keeping `isError: true` strict for security refusals/failures) and concise one-line preflight remediation hints in `doctor` / sandbox startup.

---

## 5. v0.3.0 Implementation Plan (Historical Snapshot — Partially Superseded by `RFC-0008`)

> [!NOTE]
> Historical record of the `v0.3.0` release. The Bubblewrap/seccomp removal bullet below was **superseded in `v0.4.3+` by [`RFC-0008`](rfcs/RFC-0008-sandbox-execution-mode.md)**, which restored `execution_mode = "sandbox"` (Bubblewrap + seccomp) as the default with explicit opt-in `"host"`.

All 13 capabilities from the v0.3.0 Neon Native Linux Runtime & Deterministic Context Discipline plan were implemented and verified with black-box `test/` suites:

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

## 6. v0.3.1 Release: Implemented in `v0.3.1`

- [x] **Control Center 6-page redesign & schema-driven Settings (`internal/dashboard`, `internal/config`):** Schema-driven `config.toml` editor with provenance badges, diff preview, live vs. restart indicators, and cursor-based job log streaming.
- [x] **Multi-backend browser automation (`internal/cdp`, `extensions/browser-bridge`):** Added pure-Go WebDriver BiDi backend (LibreWolf/Firefox with `MOZ_REMOTE_ALLOW_SYSTEM_ACCESS` stripped), loopback WebExtension Bridge, and unified cross-backend `dom_snapshot`.
- [x] **Default secret masking & catalog consolidation (`internal/masking`, `internal/dispatch`):** Rule-based + Luhn secret masking enabled by default (`enable_secret_masking = true`), `account_continuation` removed, and overlapping ops consolidated behind hidden deprecated aliases.
- [x] **Architecture RFCs (`docs/rfcs/`):** Formalized `RFC-0001` through `RFC-0006` architectural invariants.

## 7. Team Board Collaboration (`RFC-0007`) & Context Refinements (Historical Snapshot)

> [!NOTE]
> Historical record. The "35 total keys (29 active)" count below was **superseded by [`RFC-0008`](rfcs/RFC-0008-sandbox-execution-mode.md) and [`RFC-0009`](rfcs/RFC-0009-multi-client-mcp-transports-and-oauth.md)**; the current canonical schema has **40 keys (34 active, 7 live-reloadable)**.

- [x] **Peer-to-peer Team Board (`internal/teamboard`, `internal/cli`, `internal/dispatch`):** Added the `team_board` operation (35 core ops total, preserving the 6 top-level MCP tools), standalone `gemini-harness teamboard <serve|profile|member>` CLI, `.harness/private/teamboard-profiles.json` (`0600`) credential profiles, `/healthz` and `/v1/teamboard/call` HTTP endpoints, atomic scope leases, and bounded `wait_sec <= 15s` polling isolated from `Dispatcher.reads`.
- [x] **Canonical config & Control Center tab (`internal/config`, `internal/dashboard`):** Expanded canonical schema to 35 total keys (29 active in host mode at the time; now 40 total / 34 active) with `enable_team_board`, `team_board_max_messages`, and `team_board_default_lease_sec`, plus the optional 7th `Team Board` Control Center tab (`RFC-0007` accepted).
- [x] **Context efficiency refinements (`internal/compute`, `internal/devtools`, `internal/dispatch`, `internal/workflow`):** Defaulted `file_tree` to `format="tree"`, added 3-tier source priority and dynamic signature caps to `repo_map`, added `MinBatchSpillBytes = 1024` envelope spilling in `batch_read`, and added `omitempty` on `ContextDocument.Content`.

## 8. v0.4.x Hardening, Sandbox Default & Multi-Client Parity (Implemented)

- [x] **Sandbox default (`RFC-0008`, `v0.4.3+`):** Defaulted `execution_mode = "sandbox"` (Bubblewrap `bwrap` + seccomp BPF blocking `AF_UNIX`/`io_uring`, workspace-root path confinement), hard-disabled desktop/CUA in sandbox (`browser_cdp` sole browser path), kept `piext` as unsandboxed host sidecar (`sandboxed: false`), `codemode` host-only, and `machine_route` fail-closed.
- [x] **Multi-client transports & OAuth 2.1 (`RFC-0009`):** Added `gemini-harness stdio`, `gemini-harness client <list|print|setup|check>`, Streamable HTTP `GET`/`POST`/`DELETE /mcp`, and multi-client OAuth 2.1 allowlist (Google, ChatGPT, Claude, RFC 8252 loopback DCR with PKCE `S256`).
- [x] **Contract quarantine (`RFC-0010`):** Added stdlib SHA-256 pinning (`.harness/private/contract-pins.json`, `0600`), rug-pull quarantine across `internal/piext` and `internal/workflow`, read-only MCP `quarantine_status`/`quarantine_diff`, and host-only `gemini-harness quarantine <list|diff|approve>`.
- [x] **Crash safety & audit WAL durability:** Added inode+SHA-256 CAS writes (`safefs.WriteFileAtomicCAS`), durable monotonic job epoch fencing (`admission.epoch`, `birth_epoch`), and CRC32C length-framed `tool-audit.jsonl` with `WriteDurable` and torn-tail `Recover()`.

## 9. v0.5.0 Temporal Context, Preemptive Lanes & Foundations (Implemented)

- [x] **Temporal & deterministic context discipline (`internal/contextmode`, `internal/harness`):** Added inclusive `since`/`until` temporal filtering to `context_mode` `query`, evenly-spaced temporal window sampling (`recall` with `since_expr`, `max_samples`, `max_excerpt_bytes`), and zero-LLM deterministic rolling digest compaction (`compact` preserving immutable raw `.raw`/`.idx.json` artifacts).
- [x] **Preemptive per-lane cancellation & ephemeral monitors (`internal/dispatch`, `internal/devtools`, `internal/harness`):** Added `LaneRegistry` monotonic preemption epochs (`PreemptLane`, `LaneEpoch`) with lossless partial `batch` commit (`interrupted`, `interrupted_at`, `lane_epoch`) isolated from global `ErrEmergencyStop`, plus `monitor` `ephemeral = true` to bypass `context_mode` indexing while retaining secret masking.
- [x] **Config SSOT, schema budget gate & Wayland RFC (`internal/config`, `internal/dispatch`, `docs/rfcs`):** Derived `config_reload` catalog description directly from `config.LiveReloadableSummary()`, added a `describe(compact=true) <= 16384` byte schema budget CI test, and authored `RFC-0011` (`Proposed`) specifying Wayland display backend interfaces and `//go:build desktop` quarantine.
- [ ] **Open follow-ups:** See §2b (`v0.5.x`), §2d (`v0.5.4`), §3 (`v0.6`), and §4 (`v0.7`) above.
