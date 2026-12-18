# RFC-0010: Extension & Skill Contract Quarantine

- **Status**: Accepted
- **Amends**: `RFC-0004` (adds deterministic SHA-256 contract pinning and rug-pull quarantine for Pi extension tools/commands and discovered skills; requires zero new `.harness/config.toml` keys under `RFC-0003`)
- **Applies to**: `internal/quarantine`, `internal/piext`, `internal/workflow`, `internal/harness`, `internal/dispatch`, `internal/cli`

## Summary

`gemini-harness` dynamically loads two classes of external or mutable agent instructions and tool contracts:

1. **Pi extension tools & commands (`internal/piext/`, `RFC-0004`)**: Third-party npm, git, or local packages whose `pi:<tool>` descriptions and JSON schemas are injected into `describe()` (`BuildPiDescribeExtra`) and whose handlers execute unsandboxed on the host (`RFC-0008` Invariant #6).
2. **Discovered skills (`internal/workflow/`, `internal/harness/`)**: `SKILL.md` files and their referenced assets discovered across project, workspace, and user roots and served via `workspace_bootstrap`, `skill_manage`, MCP `prompts/*`, and `harness://skill/{name}`.

Without cryptographic contract pinning, a routine `git pull` or `pkg_update` can silently alter a tool's description, JSON schema, or skill instructions—a classic "rug pull" and indirect prompt-injection vector. This RFC establishes deterministic, stdlib-only SHA-256 contract pinning and fail-closed diff quarantine for both surfaces, with operator approval strictly enforced on the host CLI.

## Non-Negotiable Invariants

1. **Stdlib-only SHA-256 contract pinning (`internal/quarantine/`)**:
   - `internal/quarantine/` MUST be implemented exclusively with the Go standard library (`crypto/sha256`, `encoding/json`, etc.) and zero third-party dependencies (`RFC-0006`).
   - Contract state MUST be modeled with typed domain values (`ContractKind`, `ApprovalState`: `approved` / `pending` / `changed`, `Policy`: auto-baseline default vs `PolicyPending` strict mode, and typed diff/pin records).
   - Every pinned contract MUST hash its canonical `(kind, name, description, schema/content)` representation deterministically:
     - **Pi extension tools & commands**: canonical SHA-256 over `(kind, extension/package, name, description, canonical JSON schema)`.
     - **Discovered skills**: canonical SHA-256 over `SKILL.md` (frontmatter + body) and every referenced file (deterministically sorted by relative path, size, and SHA-256 digest).
   - Quarantine diffs MUST be deterministic, rule-based field/line diffs between the pinned baseline and the newly observed contract—never LLM summarization or heuristic/ML scoring.

2. **Private pin store (`.harness/private/contract-pins.json`, `0600`)**:
   - Contract pins MUST be persisted atomically at `.harness/private/contract-pins.json` with `0600` permissions (inside `0700` `.harness/private/`) using `internal/safefs` (`RFC-0001` Invariant #2).
   - Because pins live under `.harness/private/`, workspace file tools cannot read or modify them, and Bubblewrap sandboxes mask them (`RFC-0008`).

3. **Silent mutation quarantine (`changed`) & fail-closed enforcement**:
   - First-seen local contracts auto-baseline to `approved` by default. Operators or callers configuring strict `PolicyPending` hold unseen contracts in `pending` until explicitly approved.
   - **Any** post-baseline hash mismatch MUST transition the contract to `changed` and quarantine it immediately:
     - **Pi extensions (`internal/piext/`)**: `changed` and `pending` tools MUST be hidden from `describe()` (`BuildPiDescribeExtra`), and `CallTool` / `CallCommand` MUST reject execution with an explicit quarantine error until explicitly approved.
     - **Skills (`internal/workflow/`, `internal/harness/`)**: `changed` and `pending` skills MUST be blocked from `skill_manage(action="read")`, MCP `GetPrompt`, and `harness://skill/{name}` resource reads until explicitly approved. Listing surfaces (`skill_manage(action="list")`, `workspace_bootstrap`) may report quarantine status metadata without exposing unapproved instructions.

4. **No LLM self-approval (read-only MCP inspection, host CLI approval only)**:
   - Preserves the 6-tool MCP surface (`RFC-0002`) and requires zero new `.harness/config.toml` keys (`RFC-0003`).
   - Existing MCP operations (`pi_extensions`, `skill_manage`) MUST expose **read-only** quarantine status and deterministic diff ONLY. MCP operations MUST NOT provide an `approve` action.
   - Approving a `pending` or `changed` contract is strictly a host operator CLI action (`gemini-harness quarantine approve ...`, alongside read-only `gemini-harness quarantine list` and `gemini-harness quarantine diff`), preventing prompt-injected agents from self-approving rug-pulled contracts.
   - Read-only CLI subcommands (`quarantine list`, `quarantine diff`) MUST be side-effect free (`RFC-0001` Invariant #3).

5. **Explicit Non-Goals**:
   - **No upstream MCP server proxying**: `gemini-harness` is a self-contained execution runtime with a compiled-in 35-op catalog, not a generic upstream MCP server aggregator/proxy.
   - **No third-party Docker scanners or heuristic TPA scanners**: External scanner containers (e.g., Snyk, Semgrep, Trivy) and probabilistic/LLM-based prompt-injection scanners are out of scope (`RFC-0006` stdlib-first and deterministic actionable-output invariant).
   - **No LLM API reverse-proxying or trace capture**: Intercepting provider wire protocols, raw prompts, assistant completions, token IDs, or logprobs belongs in multi-protocol LLM gateways—not an MCP tool server (`RFC-0002`, `RFC-0006`).

## Forbidden Regressions

- Adding an MCP action or unauthenticated endpoint that allows an LLM or agent to approve quarantined contracts.
- Exposing `changed` or `pending` Pi tool descriptions/schemas in `describe()` (`BuildPiDescribeExtra`) or allowing `CallTool`/`CallCommand` to execute them before operator approval.
- Returning `changed` or `pending` skill contents via `skill_manage(read)`, `GetPrompt`, or `harness://skill/{name}`.
- Persisting contract pins outside `.harness/private/`, writing them non-atomically, or creating them with permissions looser than `0600`.
- Mutating `.harness/` state during read-only `gemini-harness quarantine list` or `gemini-harness quarantine diff`.
- Adding external scanner dependencies, LLM inference for contract review, or new top-level MCP tools.

## Verification Contracts

- `test/quarantine`: Deterministic canonical SHA-256 hashing across Pi tools, Pi commands, and skills (`SKILL.md` + referenced files); auto-baseline vs `PolicyPending` transitions (`approved` -> `changed` on silent mutation, `pending`/`changed` -> `approved` on explicit approval); deterministic diff output; atomic `.harness/private/contract-pins.json` persistence with `0600` mode via `internal/safefs`.
- `test/piext`: Contract pinning during `Reload`, exclusion of `changed`/`pending` tools from `describe()` (`BuildPiDescribeExtra`), rejection of `CallTool`/`CallCommand` while quarantined, and re-enablement only after explicit approval.
- `test/workflow`: Skill contract pinning over `SKILL.md` and referenced files, auto-baseline of first-seen local skills, transition to `changed` on silent file mutation, and blocking of `skill_manage(read)`, `GetPrompt`, and `harness://skill/{name}` until approved.
- `test/dispatch`: Read-only quarantine status and diff actions on `pi_extensions` and `skill_manage`, enforcement that no MCP self-approval action exists, preservation of the 6-tool MCP surface (`RFC-0002`), and host CLI `gemini-harness quarantine list`/`diff`/`approve` verification (including zero side effects for read-only subcommands).
