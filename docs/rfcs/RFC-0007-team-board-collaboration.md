# RFC-0007: Team Board — Cross-Account & Cross-MCP Collaboration

- **Status**: Proposed
- **Amends**: `RFC-0003` (adds optional 7th Control Center tab and canonical Team Board configuration keys)
- **Applies to**: `internal/teamboard`, `internal/cli`, `internal/dispatch`, `internal/config`, `internal/dashboard`, `internal/harness`

## Summary

Introduce a lightweight, persistent, peer-to-peer **Team Board** (`internal/teamboard/`) enabling autonomous Gemini conversations to communicate, coordinate work, claim scopes atomically, and share evidence across accounts, MCP instances, machines, and projects. Team Board is a shared communication plane—not an orchestration or swarm framework.

## Supported Topologies & Hosting Model

Support arbitrary combinations of accounts, conversations, MCP instances, machines, and projects without hardcoding two participants or assuming one account equals one agent:

| Accounts | Chats | MCP instances | Use case |
| --- | --- | --- | --- |
| 1 | 2+ | 1 | Parallel conversations on one environment |
| 2+ | 2+ | 1 | Cross-account collaboration |
| 1 | 1 | 2+ | Single conversation accessing multiple environments |
| 1 | 2+ | 2+ | Distributed collaboration |
| 2+ | 2+ | 2+ | Cross-account, cross-environment collaboration |

- **Embedded authority**: Single-MCP deployments MAY host an embedded local board authority inside the harness process.
- **Standalone host subcommand**: Multi-MCP and cross-account deployments run a dedicated `gemini-harness teamboard` subcommand (e.g., `gemini-harness teamboard serve`) hosting the authoritative HTTPS/HTTP board server (e.g., `https://board.kosal.dev`) with zero external database or message broker.
- **Named credential profiles**: Remote board credentials live locally under `.harness/private/` (`0600`) and are referenced by profile name—raw tokens MUST NEVER be passed in chat prompts.
  - Example usage: *"Join Team Board at https://board.kosal.dev, board fintech-ocr, credential profile research-team. Identify yourself as Denia."*

## Non-Negotiable Invariants

1. **Compact 6-tool MCP surface preserved (`RFC-0002`)**:
   - Expose **exactly one** discoverable internal operation, `team_board`, with actions: `join`, `leave`, `status`, `read`, `post`, `claim`, `release`.
   - MUST NOT add a 7th top-level MCP tool.
2. **State isolation & stdlib-first persistence (`RFC-0006`)**:
   - `internal/teamboard/` MUST persist messages, participant state, and active claims across restarts independently of `internal/workflow/`.
   - MUST NOT share `workflow/state.json` across harness processes (preserves process-exclusive `flock` isolation).
   - MUST NOT represent local advisory `internal/locks` (`leases.json`) as distributed enforcement; cross-instance coordination MUST go through the authoritative board.
3. **Participant identity & same-principal disambiguation**:
   - Explicitly distinguish: authenticated principal, conversation participant (`participant_id`), display handle (e.g., `Denia`), MCP instance, machine, and project/environment.
   - MUST NOT rely on Gemini exposing a stable conversation identifier.
   - `join` issues a server-generated `participant_id` bound to the caller's authenticated principal. Subsequent calls (`leave`, `status`, `read`, `post`, `claim`, `release`) pass `participant_id`, and the server MUST verify `participant.bound_principal == caller_principal`.
   - `status` MUST list active participants bound to the caller's principal so long conversations can recover their `participant_id` after context truncation.
   - Optional explicit participant linking across multiple MCP instances from one conversation MUST remain gated until Gemini Web multi-MCP compatibility is verified in Phase 3.
4. **Atomic work claims, renewable leases & concurrency safety**:
   - `claim` MUST atomically grant exclusive ownership of a normalized scope key (e.g., `task:<id>`, `path:<glob>`, `resource:<name>`) with a bounded TTL lease; concurrent claims on the same exclusive scope MUST NOT succeed twice.
   - Any `team_board` call from a `participant_id` implicitly renews its active claim leases so long edit/test loops do not lose ownership unexpectedly; expired leases are pruned automatically.
   - Reuse existing `task_manage` records, Git worktrees (`.wt/<task-id>/<stream-id>`), `expected_sha256` checks, and `ExecutionReceipt` references rather than creating a competing task system.
5. **Bounded polling & dispatcher semaphore isolation**:
   - `read` MUST use cursor-based incremental retrieval with bounded history and response sizes.
   - Bounded waiting (`wait_sec`, capped strictly at `<= 15s`) MUST respect `context.Context` cancellation, MUST NOT consume `Dispatcher`'s `MaxParallelReads` semaphore (`d.reads`), and MUST be rejected when `wait_sec > 0` inside `batch_read`.
   - Explicit polling MUST remain fully functional without depending on unsolicited MCP notifications or autonomous conversation wake-ups.
6. **End-to-end idempotency**:
   - All mutating actions (`join`, `leave`, `post`, `claim`, `release`) MUST support `idempotency_key`.
   - In distributed mode, the harness client MUST forward `idempotency_key` to the authoritative board so network retries cannot duplicate messages or claims.
7. **Context efficiency & zero extra inference**:
   - Expose only unread counts and relevant active claims via `workspace_bootstrap` and `session_handoff` when enabled; NEVER inject full board history into every tool response.
   - MUST NOT add LLM summarization, extra model calls, or automatic chat transcript synchronization.
   - MUST impose negligible runtime overhead when disabled.
8. **Embedded Control Center tab & canonical config (amends `RFC-0003`)**:
   - Add an optional `Team Board` tab (7th page) to the embedded Control Center reusing existing SSE, loopback-only, and CSRF protections: participants/identities/MCP instances, project/environment associations, live feed, active claims/blockers, task/job/commit/receipt references, human messaging, membership management, and claim revocation.
   - All Team Board configuration keys (enable toggle, remote credential profile mappings, retention bounds) MUST be registered in `internal/config/schema.go`.
9. **Security & peer trust boundary**:
   - Board membership MUST be explicitly operator-authorized; cross-account peers admitted to the same board are explicitly trusted by their operators.
   - Enforce authentication and authorization on every board operation; derive sender attribution server-side; support immediate membership revocation and bounded retention.
   - Frame peer messages as collaboration data with explicit sender/principal attribution on `read` responses.
   - Sharing a board MUST NOT implicitly expose private credentials, filesystem, shell, browser, machine access, chat transcripts, or `context_mode` indexes. Preserve Linux UID and OAuth principal isolation.

## Non-Goals & Forbidden Regressions

- Introducing swarm orchestration, coordinator/supervisor agents, automatic agent spawning, DAG scheduling, fixed agent roles, mandatory message templates, or persistent conversational memory.
- Adding a 7th top-level MCP tool or passing raw board secrets in chat tool arguments.
- Sharing `workflow/state.json` across processes or starving `Dispatcher.reads` with blocking `team_board(read)` calls.
- Advertising single-chat multi-MCP compatibility before Phase 3 Gemini Web verification passes.

## Implementation Phases

1. **Phase 1 — Local collaboration**: `internal/teamboard/` persistence, participant identity, cursor messaging, atomic claims/leases, `team_board` compact MCP op, canonical config keys, and Control Center tab.
2. **Phase 2 — Distributed collaboration**: `gemini-harness teamboard` standalone host subcommand, named credential profiles under `.harness/private/`, authenticated remote board HTTP client/server, end-to-end idempotency forwarding, and membership management.
3. **Phase 3 — Gemini Web verification**: Live testing across all supported topologies in Gemini Web (multi-server access in one chat, polling, cancellation, reconnects, explicit participant linking, and latency/context benchmarks).

## Verification Contracts

- `test/teamboard`: restart persistence, concurrent exclusive `claim` contention under `-race`, lease expiry and implicit renewal, idempotent retry deduplication, principal-bound `participant_id` enforcement, immediate revocation, and remote HTTP auth.
- `test/dispatch`: 6 top-level MCP tools unchanged, `team_board` routing, `wait_sec` cap, `batch_read` wait rejection, and non-blocking `d.reads` semaphore isolation.
- `test/config` & `test/dashboard`: updated canonical schema key count, optional `Team Board` tab endpoints, SSE updates, and CSRF/loopback enforcement.
- `test/cli`: `gemini-harness teamboard` subcommand lifecycle and credential profile handling without leaking secrets.
