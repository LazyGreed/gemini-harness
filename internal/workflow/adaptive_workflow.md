# Quintet Workflow v2 (Adaptive Low-Ceremony)

Source: `https://github.com/LazyGreed/quintet` (`workflows/v2.md`, ADR-0008).

Scale verification ceremony to the task graph without dropping revision-bound provenance (`REF`, `BASE`), ownership checks, or recovery limits.

## Roles & Reporting
- **Coordinator:** defines acceptance, assigns disjoint write ownership, verifies evidence, retains landing authority. Final message starts with `DONE`, `PARTIAL`, or `BLOCKED`.
- **Nora (read-only):** researches contracts and root causes.
- **Felix (owned paths):** implements changes and runs focused checks.
- **Vera (read-only):** independently reviews diffs and evidence.
- **Iris (read-only):** checks acceptance and smoke behavior.

## Adaptive Paths
1. **Single-stream fast path (`single_stream_fast`):** one stream in an isolated worktree (`.wt/<task-id>/<stream-id>`). Run `v2_verify_stream` with pinned `base_ref` (`branch@sha`) and `write_globs`, record verdict (`v2_record_verdict`), then revalidate immediately before landing with `expected_ref` and `landing: true`. Skips DAG gates and integration branch; initialize `recovery_ledger` lazily on failure only.
2. **Independent parallel path (`independent_parallel`):** `>=2` disjoint streams with no `depends`/`read_depends`. Run `v2_stream_plan(action: "preflight")` and whole-plan `ready` (omit `stream_id`), `v2_verify_stream` + `v2_record_verdict` per stream, whole-plan `invalidate` before landing, then `v2_verify_integration` + `join_check`.
3. **Promoted DAG path (`promoted_dag`):** streams with `depends` or `read_depends`. Use full `v2_stream_plan` (`preflight`, `ready`, `invalidate`, `join_check`). `invalidate` preserves speculative `read_depends` `PASS` verdicts when upstream changes are disjoint from `read_globs`.

## Lazy Recovery (`recovery_ledger`)
- Never initialize on clean happy-path runs (`status` returns `initialized: false`).
- On first failure or stale-binding invalidation, `baseline` creates the ledger (default `limit: 8`).
- Reserve attempts with `begin` (`edit`|`recheck`), record `finish` (`pass`|`fail`|`abandoned`), escalate on stagnation (`2`) with `strategy`, and handle broken assumptions with `assumption` + `replan`.
