# RFC-0007: Team Board: Cross-Account & Cross-MCP Collaboration

- **Status**: Accepted
- **Amends**: `RFC-0003` (adds optional 7th Control Center tab and 3 canonical Team Board configuration keys: `enable_team_board`, `team_board_max_messages`, `team_board_default_lease_sec`)
- **Applies to**: `internal/teamboard`, `internal/cli`, `internal/dispatch`, `internal/config`, `internal/dashboard`, `internal/harness`

## Summary

Introduce a lightweight, persistent, peer-to-peer Team Board (`internal/teamboard/`) enabling autonomous Gemini conversations to communicate, coordinate work, claim scopes atomically, and share evidence across accounts, MCP instances, machines, and projects. Team Board is a shared communication plane, not an orchestration or swarm framework.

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
- **Standalone host subcommand**: Multi-MCP and cross-account deployments run `gemini-harness teamboard serve [--listen 127.0.0.1:8767] [--data-dir DIR] [--max-messages 500] [--default-lease-sec 600]` hosting the authoritative HTTPS/HTTP board server (`/healthz` and `/v1/teamboard/call`) with zero external database or message broker. Membership is managed with `gemini-harness teamboard member add <board> <principal> [--label LABEL] [--data-dir DIR]` and `member revoke <board> <target> [--data-dir DIR]`.
- **Named credential profiles**: Remote board credentials live locally at `.harness/private/teamboard-profiles.json` (`0600`), managed via `gemini-harness teamboard profile set <name> --url URL --token TOKEN | list | delete <name>`, and referenced by profile name. Raw tokens MUST NEVER be passed in chat prompts.
  - Example usage: *"Join Team Board at https://board.example.com, board demo-board, credential profile research-team. Identify yourself as WorkerA."*

## Non-Negotiable Invariants

1. **Compact 6-tool MCP surface preserved (`RFC-0002`)**:
   - Expose **exactly one** discoverable internal operation, `team_board`, with actions: `join`, `leave`, `status`, `read`, `post`, `claim`, `release`.
   - MUST NOT add a 7th top-level MCP tool.
2. **State isolation & stdlib-first persistence (`RFC-0006`)**:
   - `internal/teamboard/` MUST persist messages, participant state, and active claims across restarts independently of `internal/workflow/`.
   - MUST NOT share `workflow/state.json` across harness processes (preserves process-exclusive `flock` isolation).
   - MUST NOT represent local advisory `internal/locks` (`leases.json`) as distributed enforcement; cross-instance coordination MUST go through the authoritative board.
3. **Participant identity & same-principal disambiguation**:
   - Explicitly distinguish: authenticated principal, conversation participant (`participant_id`), display handle (e.g., `WorkerA`), MCP instance, machine, and project/environment.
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
   - Add an optional `Team Board` tab (7th page, backed by `/api/teamboard`, `/api/teamboard/post`, `/api/teamboard/revoke-claim`, and `/api/teamboard/revoke-member`) to the embedded Control Center reusing existing SSE, loopback-only, and CSRF protections: participants/identities/MCP instances, project/environment associations, live feed, active claims/blockers, task/job/commit/receipt references, human messaging, membership management, and claim revocation.
   - All Team Board configuration keys (`enable_team_board`, `team_board_max_messages` 50-5000 default 500, `team_board_default_lease_sec` 30-86400 default 900) MUST be registered in `internal/config/schema.go` (35 total canonical keys / 29 active host-mode keys).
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

1. **Phase 1 (Local collaboration, implemented)**: `internal/teamboard/` persistence, participant identity, cursor messaging, atomic claims/leases, `team_board` compact MCP op, canonical config keys, and Control Center tab.
2. **Phase 2 (Distributed collaboration, implemented)**: `gemini-harness teamboard` standalone host subcommand (`serve`, `profile`, `member`), named credential profiles under `.harness/private/teamboard-profiles.json`, authenticated remote board HTTP client/server (`/healthz`, `/v1/teamboard/call`), end-to-end idempotency forwarding, and membership management.
3. **Phase 3 (Gemini Web verification)**: Live testing across all supported topologies in Gemini Web (multi-server access in one chat, polling, cancellation, reconnects, explicit participant linking, and latency/context benchmarks).

## Verification Contracts

- `test/teamboard`: restart persistence, concurrent exclusive `claim` contention under `-race`, lease expiry and implicit renewal, idempotent retry deduplication, principal-bound `participant_id` enforcement, immediate revocation, and remote HTTP auth.
- `test/dispatch`: 6 top-level MCP tools unchanged, `team_board` routing, `wait_sec` cap, `batch_read` wait rejection, and non-blocking `d.reads` semaphore isolation.
- `test/config` & `test/dashboard`: updated canonical schema key count, optional `Team Board` tab endpoints, SSE updates, and CSRF/loopback enforcement.
- `test/cli`: `gemini-harness teamboard` subcommand lifecycle and credential profile handling without leaking secrets.
