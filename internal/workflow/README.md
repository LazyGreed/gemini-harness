# Local Go workflow

Use this workflow to give each worker a separate Git checkout and a defined set of files to edit. The operator reviews and commits each worker's patch. Automated checks then record the exact Git revision and inputs they observed. [Architecture](../../docs/architecture.md#worktrees-and-verification)

[Register or unregister a project](#register-a-project) · [Run a worker](#run-and-verify-a-local-worker) · [Hand off to another chat](#external-chat-handoffs) · [Find records and recovery state](#persistence-and-context)

## Register a project

To register a folder already in the workspace, use `project_manage/upsert` with `root_path` and `name`.

On v0.1.3 or later, ask Gemini to register a public GitHub URL while workspace commands stay offline. To make the same request directly with the compact MCP catalog, call `act` with these arguments.

```json
{"name":"project_manage","args":{"action":"upsert","repo_url":"https://github.com/LazyGreed/gemini-harness"}}
```

The example clones to `<workspace>/gemini-harness` and defaults to the project name `gemini-harness`. Repeating the call reuses a full checkout with a matching origin and keeps its project ID. It changes metadata only when you supply new values. Let any full-workspace shell or code calls and queued or running jobs finish before you register a URL.

To manage linked worktrees for an imported repository, add its workspace-relative path to `repository_roots` in `.harness/config.toml` and restart after active sandboxes and jobs have finished. [Managed worktree setup](../../docs/go-migration.md#managed-worktrees)

### Unregister a project

On v0.1.3 or later, list the registered entries and copy the exact ID of the one you want to remove. Call compact `act` with `name` set to `project_manage` and the following argument object.

```json
{"name":"project_manage","args":{"action":"delete","project_id":"PROJECT_ID"}}
```

Replace `PROJECT_ID` with the exact ID from the list. The operation removes the registration and keeps the checkout, its files, and workspace task history. You can register the same URL again. [Unregister in Gemini Web](../../docs/gemini-setup.md#unregister-a-project)

## Run and verify a local worker

1. **Set the task root.** Register a project with `project_manage/upsert`, or give `task_manage/create` a workspace-relative `root_path`. Roots stay fixed after registration. Task records have a separate `session_id`.
2. **Create the checkout.** Call `worktree_manage/create` with primary `repo_path`, `task_id`, and `stream_id`. Use `kind` to select `stream`, `integration`, or a detached `review`. Create it before defining the stream.
3. **Define the stream.** Call `v2_stream_plan/define_stream` with the task and stream IDs, `base_ref` as `branch@commit`, and the `write_globs` array. Add `depends`, `read_depends`, and `read_globs` arrays for explicit dependencies. The `_csv` aliases remain accepted. A saved stream fixes the checkout, branch, starting ref, base, paths, and dependencies. Globs support `?`, `*`, and component-wide `**`. Forward references are allowed while defining the plan. All dependencies must exist at preflight and scheduling.
4. **Schedule the command.** Call `task_manage/schedule` with `task_id`, `stream_id`, the observed `expected_ref`, and a local shell `command`. Provision inputs yourself. Checks and commands share four runner slots, with at most 128 open worker sessions. `timeout_sec` defaults to 120 and maxes out at 900. A dependent command can queue early. At launch it receives the verified dependencies, which the scheduler checks again when the command returns. The scheduler leaves merges and dependency checkouts to the operator.
5. **Follow the session.** Call `task_manage/poll` with `cursor` starting at zero and pass the returned cursor back. It advances past scanned events, even filtered events. Filter with `task_id` or `session_id`, and use `limit` up to 200 (default 50). `latest_cursor`, `has_more`, and `history_truncated` describe the available window. Use `session` to fetch a record or `cancel` to request cancellation. `worker_manage` is an alias.
6. **Review, commit, and verify.** Review and commit the patch outside the sandbox. Call `v2_verify_stream` with `task_id`, `stream_id`, `worktree_path`, `base_ref`, the `write_globs` array, and `check_commands_json` (an array of commands). Pin the observed `branch@commit` with `expected_ref`. Then `v2_record_verdict` records `PASS` against the task, stream, ref, base, dependency revisions, snapshot, and returned `mechanical_evidence_id`. Dependent work needs this evidence even if the command exited successfully.

## External chat handoffs

Use `task_manage/handoff` with the task and stream IDs, `expected_ref`, and either explicit `handoff` text or structured brief fields (`goal`, optional `scope` defaulting to the stream's `write_globs`, `forbidden`, and up to 12 `acceptance_commands`) to reserve an external chat session. When structured brief fields are supplied without `handoff`, the harness renders a canonical brief into `handoff` and stores the structured `brief` on the session. The operator initiates the chat and returns through `complete_handoff` with `session_id`, a `summary` of up to 1,024 bytes, and `result` set to `reported_complete` or `reported_failed`. A completion also requires `expected_ref` matching the clean, inspected, committed worktree. Chat handoffs are operator reports. Native Gemini child-session automation is unavailable.

## Sandbox and verification

### Runner contract

`workflow.New(workspaceRoot, runner)` opens the workflow manager. `Call(ctx, tool, arguments)` takes decoded JSON arguments. `Stop()` cancels live commands, verification, and project clones, waits for active work, and records worker cancellation. `Close()` also releases the store and reports persistence errors. A runner must terminate its entire process tree on context cancellation and return an error on nonzero exit or cancellation.

The app supplies the Bubblewrap `Runner`. A command worker gets a writable mount for its selected checkout. Mount any other visible workspace files read-only. Hide control-plane and private directories and credentials. Keep linked Git admin and common directories read-only or hidden. Disable GPU access for this runner profile.

For verification (`readOnly=true`), mount every workspace path read-only and provide separate scratch space. On v0.1.3 or later, the workspace network setting applies to scheduled commands and stream and integration checks, with network access off by default. Run only operator-specified shell code. Git hooks, project memory, and skills supply no executable instructions to the runner. [Workspace network setting](../../docs/gemini-setup.md#workspace-network-access)

### Ownership and Git checks

The sandbox isolates the checkout as a whole. Write globs govern plan conflicts and are enforced against observable changed paths after a shell worker returns, then against each commit and the net patch during mechanical verification. They are not a filesystem write allowlist. Transient or ignored edits are outside the shell worker's path audit. The read-only check compares a repository snapshot before and after commands and checks the verification bindings again before recording evidence. The snapshot covers the clean checkout, index, HEAD/ref and bounded ignored content present in Git's enumeration. It cannot replace the read-only mount.

Host Git for workflow checks receives an allowlisted environment, disabled hooks and fsmonitor, and no network protocol or lazy fetch. Repositories with include directives, external filters, externally directed Git metadata, or alternate/partial object storage are rejected. The manager verifies the linked registration, pointer, admin backlink, common directory and current ref. The clean gate and worker audit check operation markers in the linked checkout’s Git admin directory and compare executable modes, symlink types, and contents with a private index rebuilt without cached stat data. Dirty worktrees, hidden index entries, populated submodules, non-linear stream history, and out-of-scope changes fail the appropriate gates. Nonforced removal is limited to unbound, clean, already-landed checkouts.

### Evidence and integration

`v2_stream_plan` supports `list`, `define_stream`, `preflight`, `ready`, `invalidate`, and `join_check`. Historical read-dependency checks consider both paths of copies and renames. Per-commit write ownership charges only changed paths. `v2_verify_integration` takes a task, the canonical integration checkout's `integration_ref`, and explicit read-only checks. The integration gate checks current stream PASS bindings, ancestry, the parents of extra merge commits, and the exact merged patch. The integration check supplies mechanical evidence. Public calls accept `self_review` and `mechanical_only` verdicts, each with `independent_verification=false`. `v2_record_verdict` can attach existing desktop captures through the `gui_evidence_ids` array (the `gui_evidence_ids_csv` alias remains accepted) when the desktop backend validates them for the same task. Keep independent operator and CI evidence separately. The operator controls merge, push, and landing. [Desktop evidence](../../docs/gemini-limitations.md#desktop-and-evidence)

## Persistence and context

- **State location.** The manager locks and atomically replaces the versioned JSON file at `.harness/state/workflow-go-v1/state.json`. `workspace_bootstrap` lists old Python SQLite and recovery state retained in place. Review the old records before registering the project entries, tasks, and evidence you still need in Go.
- **Size limit.** A normal write can use up to 32 MiB. An oversized write preserves the previous state. Inspection and polling remain available. Verification reserves room for evidence before running, and the store keeps extra space for workers to record their final state. Shrinking edits can free capacity after a terminal write.
- **Restart.** A clean shutdown records cancellation. After an unclean restart, the manager reports formerly running sessions as `interrupted` and checks queued refs and dependencies again before dispatch.

### Recovery ledger

`recovery_ledger` supports `status`, `init`, `baseline`, `begin`, `finish`, `reopen`, `strategy`, `assumption`, `replan`, `block`, and `unblock`. It is created on the first baseline or explicit initialization. The usual default is eight attempts with a pinned per-task limit and a threshold of two stagnant attempts. Reserve attempts before retrying and explicitly reconcile in-flight records after unclean shutdown. The ledger stores workflow transitions and reported evidence. It does not manufacture a failure or a recovery attempt from a command's exit status.

### Context, memory, and skills

Bootstrap reads bounded workspace and registered project instruction files (`AGENTS.md`, `GEMINI.md`), with project precedence. `skill_list` reads discovery metadata only. `skill_manage/read` reads `SKILL.md` and lists reference paths. `skill_manage/read_file` reads only the named skill-relative file. Local skill installation copies a bounded directory within the workspace and removal quarantines the skill. Remote installation and starter skill provisioning are unavailable. Bootstrap leaves GPU, desktop, and jobs to the corresponding app subsystems.
