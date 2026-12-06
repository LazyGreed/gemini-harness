# Local Go workflow

Quintet V2 binds a task to linked checkouts, owned paths, and Git revisions. A command runs in its assigned checkout. The operator reviews and commits the patch, then mechanical checks bind evidence to that revision. [Architecture](../../docs/architecture.md#worktrees-and-verification)

## Register a project

Ask Gemini “Register https://github.com/LazyGreed/gemini-harness” or call the compact MCP tool `act` with these arguments.

```json
{"name":"project_manage","args_json":"{\"action\":\"upsert\",\"repo_url\":\"https://github.com/LazyGreed/gemini-harness\"}"}
```

This clones the public repository into `<workspace>/gemini-harness` and uses `gemini-harness` as the default project name. A repeat call reuses a full checkout with a matching origin, keeps its project ID, and updates metadata only when supplied. URL registration requires full-workspace shell and code calls and detached jobs to be idle. Retry once active calls and queued jobs have finished. For an existing local directory, use `project_manage/upsert` with `root_path` and `name`. To create managed linked worktrees for an imported repository, drain full-workspace sandboxes and detached jobs, add the repository’s workspace-relative path to `repository_roots` in `.harness/config.toml`, then restart the harness. [Managed worktree setup](../../docs/go-migration.md#managed-worktrees)

## Run and verify a local worker

1. Register an existing project directory with `project_manage/upsert`, or supply a workspace-relative `root_path` to `task_manage/create`. Task records have a distinct persisted `session_id`. Project and task roots are fixed after registration.
2. Use `worktree_manage/create` with the primary `repo_path`, `task_id`, and `stream_id`. `kind` selects `stream`, `integration`, or detached `review`. Create each checkout before defining its stream.
3. Call `v2_stream_plan/define_stream` with the task and stream IDs, full `base_ref` in `branch@commit` format, and `write_globs_csv`. Supply `depends_csv`, `read_depends_csv`, and `read_globs_csv` for explicit edges. The linked checkout, branch, starting ref, base, scopes, and edges are immutable plan bindings. Forward references may be declared while defining the graph. Preflight and scheduling require all dependencies to exist. Globs support `?`, `*`, and component-wide `**`.
4. Call `task_manage/schedule` with `task_id`, `stream_id`, the observed `expected_ref`, and an explicit local shell `command`. Optional `timeout_sec` defaults to 120 and is capped at 900. There are four concurrent runner slots shared by commands and verification, and at most 128 open worker sessions. A dependent command can queue before its prerequisites pass. It receives the currently verified dependency revisions at launch and checks those same revisions upon return. Provision any required upstream inputs before writing the command. The scheduler performs no merge or dependency checkout mutation.
5. Call `task_manage/poll` with `cursor` (start at zero), optional `task_id` or `session_id`, and optional `limit` (default 50, maximum 200). Feed the returned `cursor` into subsequent calls. The cursor advances over events scanned, including filtered events. `latest_cursor`, `has_more`, and `history_truncated` identify the available window. `session` returns the current durable record for one session, and `cancel` requests cancellation. `worker_manage` is an alias for the same manager surface.
6. A successful command may leave scoped edits in the worktree. The operator or coordinator inspects and commits the patch outside the worker sandbox, then calls `v2_verify_stream` with `task_id`, `stream_id`, `worktree_path`, `base_ref`, `write_globs_csv`, and `check_commands_json` (a JSON array of commands). Pass the observed `branch@commit` as `expected_ref` to pin the check. `v2_record_verdict` binds a local `PASS` to the task, stream, current ref, base, dependency revisions, snapshot, and returned `mechanical_evidence_id`. Without that evidence, command exit success does not release dependent work.

## External chat handoffs

Use `task_manage/handoff` with the task and stream IDs, `expected_ref`, and explicit `handoff` text to reserve an external chat session. The operator initiates the chat and returns through `complete_handoff` with `session_id`, a `summary` of up to 1,024 bytes, and `result` set to `reported_complete` or `reported_failed`. A completion also requires `expected_ref` matching the clean, inspected, committed worktree. Chat handoffs are operator reports. Native Gemini child-session automation is unavailable.

## Sandbox and verification

### Runner contract

`workflow.New(workspaceRoot, runner)` opens the workflow manager. `Call(ctx, tool, arguments)` takes decoded JSON arguments. `Stop()` cancels live commands, verification, and project clones, waits for active work, and records worker cancellation. `Close()` also releases the store and reports persistence errors. A runner must terminate its entire process tree on context cancellation and return an error on nonzero exit or cancellation.

The app supplies the bwrap `Runner`. For command workers, bind only the selected checkout as writable. If the app makes other workspace files visible, mount them read-only. Hide control-plane and private directories and any credential material. Keep the linked Git admin and common directories read-only or absent. Disable GPU exposure for this runner profile. The workspace networking setting applies to scheduled commands and stream and integration checks. It defaults to offline. For a verification call (`readOnly=true`), pin every workspace mount read-only and provide scratch space separately. The command and check interfaces accept operator-specified shell code. They never execute commands inferred from Git hooks, project memory, or skill content.

### Ownership and Git checks

The sandbox isolates the checkout as a whole. Write globs govern plan conflicts and are enforced against observable changed paths after a shell worker returns, then against each commit and the net patch during mechanical verification. They are not a filesystem write allowlist. Transient or ignored edits are outside the shell worker's path audit. The read-only check compares a repository snapshot before and after commands and checks the verification bindings again before recording evidence. The snapshot covers the clean checkout, index, HEAD/ref and bounded ignored content present in Git's enumeration. It cannot replace the read-only mount.

Host Git for workflow checks receives an allowlisted environment, disabled hooks and fsmonitor, and no network protocol or lazy fetch. Repositories with include directives, external filters, externally directed Git metadata, or alternate/partial object storage are rejected. The manager verifies the linked registration, pointer, admin backlink, common directory and current ref. The clean gate and worker audit check operation markers in the linked checkout’s Git admin directory and compare executable modes, symlink types, and contents with a private index rebuilt without cached stat data. Dirty worktrees, hidden index entries, populated submodules, non-linear stream history, and out-of-scope changes fail the appropriate gates. Nonforced removal is limited to unbound, clean, already-landed checkouts.

### Evidence and integration

`v2_stream_plan` supports `list`, `define_stream`, `preflight`, `ready`, `invalidate`, and `join_check`. Historical read-dependency checks consider both paths of copies and renames. Per-commit write ownership charges only changed paths. `v2_verify_integration` takes a task, the canonical integration checkout's `integration_ref`, and explicit read-only checks. The integration gate checks current stream PASS bindings, ancestry, the parents of extra merge commits, and the exact merged patch. The integration check supplies mechanical evidence. Public calls accept `self_review` and `mechanical_only` verdicts, each with `independent_verification=false`. `v2_record_verdict` can attach existing desktop captures through `gui_evidence_ids_csv` when the desktop backend validates them for the same task. Keep independent operator and CI evidence separately. The operator controls merge, push, and landing. [Desktop evidence](../../docs/gemini-limitations.md#desktop-and-evidence)

## Persistence and context

The single-writer store uses a locked and atomically replaced, versioned JSON file at `.harness/state/workflow-go-v1/state.json`. It is intentionally separate from Python SQLite and recovery files. Existing Python state is quarantined in place and listed by `workspace_bootstrap`. Re-register any Go projects, tasks, and evidence after inspecting the old records. Normal writes have a 32 MiB state budget. An oversized prospective write preserves the previous state, and inspection and polling remain available. Verification reserves space for its evidence before running, and the store has additional headroom for terminal worker transitions. Shrinking edits can free capacity after a terminal write. Normal shutdown persists cancellation. An unclean restart marks formerly running sessions `interrupted` and revalidates queued refs and dependencies before dispatch.

### Recovery ledger

`recovery_ledger` supports `status`, `init`, `baseline`, `begin`, `finish`, `reopen`, `strategy`, `assumption`, `replan`, `block`, and `unblock`. It is created on the first baseline or explicit initialization. The usual default is eight attempts with a pinned per-task limit and a threshold of two stagnant attempts. Reserve attempts before retrying and explicitly reconcile in-flight records after unclean shutdown. The ledger stores workflow transitions and reported evidence. It does not manufacture a failure or a recovery attempt from a command's exit status.

### Context, memory, and skills

Bootstrap reads bounded workspace and registered project context files, with project precedence. `memory_manage` provides `read`, `search`, `append`, and `replace_section`; optionally pass `expected_sha256` for a write. `skill_list` reads discovery metadata only. `skill_manage/read` reads `SKILL.md` and lists reference paths. `skill_manage/read_file` reads only the named skill-relative file. Local skill installation copies a bounded directory within the workspace and removal quarantines the skill. Remote installation and starter skill provisioning are unavailable. Bootstrap leaves GPU, desktop, and jobs to the corresponding app subsystems.
