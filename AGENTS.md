# Operational Contract

1. **Tool priority**: Use structured file/search tools (`file_read`, `file_write`, `file_edit`, `file_search`, `file_tree`) and sandboxed `shell_exec` before GUI interaction.
2. **Semantic GUI first**: For desktop/browser verification, inspect accessibility trees and act via semantic element tokens (`cua_*`) before resorting to pixel coordinates.
3. **V2 worktrees & ownership**: Isolate parallel or consequential edits in `.wt/<task-id>/<stream-id>` with explicit disjoint `write_globs`, linear non-merge commits, and clean worktree verification.
4. **Recovery ledger rules**: Never store ledgers inside worker worktrees. Keep ledgers lazy until needed; reserve each retry via `begin` before editing, respect `stagnation_limit=2` and `limit=8`, and escalate on `failure_recurred_after_replan`.
5. **Epistemic honesty**: Self-review and mechanical-only checks (`reviewer_kind="self_review"` or `"mechanical_only"`) ALWAYS record `independent_verification=False`. Never claim unrun checks, extrapolated results, or external verification without `external_human` or `external_ci`.
