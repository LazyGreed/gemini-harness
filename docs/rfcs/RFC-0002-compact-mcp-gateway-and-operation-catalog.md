# RFC-0002: Compact MCP Gateway & Operation Catalog

- **Status**: Accepted
- **Applies to**: `internal/dispatch`, `internal/gateway`, `internal/routing`, `internal/codemode`, `internal/gitops`, `internal/harness`

## Summary

Keep the model-facing MCP tool surface ultra-compact so context budgets stay clean, while enforcing strict `project_id` scoping across every project-aware internal operation.

## Non-Negotiable Invariants

1. **Six top-level MCP tools only**:
   - The MCP gateway MUST expose **exactly six** top-level tools: `inspect`, `act`, `describe`, `batch_read`, `batch`, and `code_run`.
   - New capabilities MUST be added as actions on existing internal operations (or lean internal ops under `inspect`/`act`), NEVER as new top-level MCP tools.
2. **Lean internal catalog & query-scoped `describe`**:
   - Maintain a consolidated internal catalog (~34 core ops) with action-scoped `describe(name=..., action=...)` and ranked intent `describe(query=...)`.
   - `describe(query=...)` MUST omit `pi_extensions` extra metadata unless `query` is empty or explicitly relates to Pi/extensions/commands/plugins/skills/packages.
   - Keep hidden deprecated aliases working without polluting default catalog listings.
3. **End-to-end `project_id` scoping**:
   - Every project-aware operation MUST honor `project_id` with zero cross-project leakage:
     - `file_edit(edits=[...])` MUST rewrite every nested `edits[].path` under the resolved project root.
     - `codemode` MUST retain `project_id` and propagate it as the default `project_id` to inner `tools.<name>(...)` RPC bridge calls unless explicitly overridden.
     - `semantic_nav` MUST accept `project_id`, route `path` to the project root, and enforce `path` prefix filtering on returned symbols.
4. **Git merge safety**:
   - `git_ops(action="commit")` MUST detect `MERGE_HEAD` and omit partial `-- <paths>` arguments during merge commits so conflict resolution never fails with `fatal: cannot do a partial commit during a merge`.
5. **Permanently removed subsystems**:
   - `account_continuation`, swarm orchestration, and mandatory CUA/desktop subsystems are permanently removed and MUST NOT be reintroduced into active catalogs or user-facing config.

## Forbidden Regressions

- Adding a 7th top-level MCP tool.
- Stripping or ignoring `project_id` in multi-file edits, Codemode RPCs, or symbol queries.
- Dumping Pi extension catalogs on unrelated `describe(query=...)` calls.
- Re-adding `account_continuation`.

## Verification Contracts

- `test/dispatch`: 6 top-level tools, compact catalog count, query-scoped `describe`.
- `test/routing/project_routing_test.go`: `file_edit(edits[])`, `semantic_nav`, and `codemode` `project_id` routing.
- `test/gitops`: merge commit with `MERGE_HEAD`.
