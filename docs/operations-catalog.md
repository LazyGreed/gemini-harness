# Operations Catalog

Complete reference for the 6 top-level MCP tools, all 35 core operations, optional gated operations, and hidden deprecated aliases exposed by `gemini-harness`.

Every operation name, action enum, argument type, default, and read-only classification in this document matches `internal/dispatch/catalog.go`. You can also query live schemas from any connected MCP client with `describe(name="<op>")` or `describe(query="<intent>")`.

## Top-Level MCP Tools (`tool_mode = "compact"`)

By default, `gemini-harness` exposes 6 MCP tools instead of registering 35+ top-level tool schemas into the model context window.

| Tool | Classification | Purpose | Key Arguments |
| :--- | :--- | :--- | :--- |
| `describe` | Read-only | Discover operations and fetch argument schemas | `name?`, `action?`, `query?`, `compact=false`, `include_schemas=false` |
| `inspect` | Read-only | Invoke any read-only operation or read-only action | `name`*, `args?` or `args_json?` |
| `act` | Mutating | Invoke any mutating operation or mutating action | `name`*, `args?` or `args_json?`, `idempotency_key?` |
| `batch_read` | Read-only | Run 1 to 16 independent read-only calls in parallel | `calls[]` or `calls_json?` |
| `batch` | Mutating | Run 1 to 16 calls in order (or parallel if all read-only) | `calls[]`*, `parallel=false`, `stop_on_error=true` |
| `code_run` | Mutating | Run a standalone script or launch a background job (sandboxed via `bwrap` by default; `host` when opted in) | `code`*, `language="python"`, `cwd="."`, `project_id?`, `stdin?`, `timeout_sec?`, `max_output_chars?`, `background=false` |

### Dispatch Rules and Limits

- **Read vs write enforcement:** Calling a mutating operation or mutating action through `inspect` or `batch_read` fails immediately. Calling a read-only operation through `act` is rejected or routed according to policy; always use `inspect` for reads to avoid confirmation prompts in Gemini Web.
- **`idempotency_key` on `act`:** Pass a caller-chosen string to safely deduplicate retries on network drops or client timeouts.
- **`batch_read` output spilling:** Individual results of `>= 1024` bytes (`MinBatchSpillBytes`) are spilled automatically to `context_mode` when the combined response envelope exceeds the response budget, returning a compact excerpt and `entry_id`.
- **`batch_read` blocking guard:** `team_board` calls with `wait_sec > 0` are rejected inside `batch_read`. Call `inspect(name="team_board", ...)` directly when long-polling.
- **`code_run` limits:** Maximum script size is 96 KiB (`maxCommand`). Supported languages: `python`, `sh`, `bash`, `js`/`javascript`, `ruby`, `perl`, `lua` (when installed on the host). Set `background: true` for commands expected to exceed 45 seconds so the call returns a `job_id` immediately before HTTP/tunnel timeouts. Passing an explicit `timeout_sec > 45` without `stdin` automatically promotes `code_run` to a background job (`auto_promoted: true`) unless `background: false` is explicitly passed, so MCP clients do not hit the ~60s transport deadline.
- **Multi-project routing:** Pass `project_id` (or alias `project`) on file, Git, search, test, PTY, LSP, CDP, or job calls to target a specific registered project concurrently without changing global state.

---

## 1. Discovery and Workspace

### `workspace_bootstrap`
- **Access:** Read-only (`inspect`)
- **Purpose:** Returns a single-call snapshot of the workspace: active projects, effective instruction files (`AGENTS.md`, `GEMINI.md`, `CLAUDE.md`, plus path-scoped nested instructions), runtime flags, and Pi extension status.
- **Arguments:**
  - `project_id` (alias `project`, string): Target project ID.
  - `path` (string): Optional relative path to include nested instruction files.
  - `full` (bool, default `false`): Include verbose runtime telemetry and full Pi tool descriptions.

### `session_handoff`
- **Access:** Read-only (`inspect`)
- **Purpose:** Single-call resume snapshot combining Git status, recent commits, active jobs, open tasks, and workspace state for resuming work in a new chat.
- **Arguments:**
  - `repo_path` (alias `path`, string): Repository path relative to workspace or project root.
  - `project_id` (alias `project`, string): Target project ID.
  - `full` (bool, default `false`): Include expanded details.

### `project_manage`
- **Access:** Read-only (`list`, `get`); Mutating (`upsert`, `delete`, `refresh`)
- **Purpose:** Register, inspect, refresh, or remove project workspaces. Registering a public GitHub repository with `repo_url` clones and indexes it inside the workspace.
- **Arguments:**
  - `action` (string, default `"list"`): `list | get | upsert | delete | refresh`
  - `project_id` (string): Unique project identifier.
  - `name` (string): Human-readable project name.
  - `root_path` (alias `path`, string): Local directory path inside the workspace.
  - `repo_url` (string): Public Git repository URL to clone on `upsert`.
  - `description` (string): Optional project description.

### `skill_manage`
- **Access:** Read-only (`list`, `read`, `read_file`, `quarantine_status`, `quarantine_diff`); Mutating (`install_local`, `remove`)
- **Purpose:** Discover, read, inspect contract quarantine status/diffs (`RFC-0010`), install, or remove local agent skills (`SKILL.md` bundles) under workspace and user skill directories.
- **Arguments:**
  - `action` (string, default `"read"`): `list | read | read_file | quarantine_status | quarantine_diff | install_local | remove`
  - `name` (string): Skill name.
  - `source` (string): Local path for `install_local`.
  - `project_id` (string): Optional project scope.
  - `path` (string): Relative file path inside a skill bundle for `read_file`.
  - `query` (string): Filter string for `list`.
  - `scope` (string): Optional scope filter.
  - `compact` (bool, default `false`): Return compact listing.
  - `only_quarantined` (bool, default `false`): Filter `quarantine_status` to quarantined skills only.

### `config_reload`
- **Access:** Mutating (`act`)
- **Purpose:** Hot-reloads mutable runtime policy flags (`allow_git`, `allow_network`, `allow_gpu`, `allow_machine_route`, `allow_browser_cdp`, `enable_secret_masking`, `cdp_url`) from `.harness/config.toml` without restarting the daemon.
- **Arguments:** None.

---

## 2. Files, Search, Semantic Navigation, and Editing

### `file_read`
- **Access:** Read-only (`inspect`)
- **Purpose:** Read a bounded line range from a file (or directory listing if given a directory). Returns SHA-256 hash for safe conditional writes.
- **Arguments:**
  - `path`* (string, required): File path relative to workspace or project root.
  - `project_id` (alias `project`, string): Target project ID.
  - `start_line` (int, default `1`): 1-based starting line.
  - `end_line` (int): 1-based inclusive ending line.
  - `max_lines` (int, default `400`): Maximum lines to return.
  - `max_entries` (int): Maximum entries if `path` is a directory.

### `file_tree`
- **Access:** Read-only (`inspect`)
- **Purpose:** Bounded directory tree respecting `.gitignore` by default.
- **Arguments:**
  - `path` (string, default `"."`): Root directory to walk.
  - `project_id` (alias `project`, string): Target project ID.
  - `max_depth` (int, default `3`): Maximum recursion depth.
  - `max_entries` (int, default `200`): Maximum files and directories returned.
  - `include_ignored` (bool, default `false`): Include gitignored files and directories.
  - `format` (string, default `"tree"`): `tree | both | json`

### `file_search`
- **Access:** Read-only (`inspect`)
- **Purpose:** Fast literal, regex, glob, or Go AST symbol search across a directory.
- **Arguments:**
  - `pattern` (string): Search string or regex pattern.
  - `query` (string): Alias or semantic query string.
  - `path` (string, default `"."`): Subtree to search.
  - `project_id` (alias `project`, string): Target project ID.
  - `mode` (string, default `"text"`): `text | auto | go` (`go` uses `go/ast` symbol matching; `auto` picks AST for Go and text otherwise).
  - `regex` (bool, default `false`): Treat `pattern` as regular expression.
  - `case_sensitive` (bool): Force case sensitivity.
  - `glob` (string): File path glob filter (for example `*.go`).
  - `kinds` (string[]): Symbol kinds when using `mode="go"` or `"auto"`.
  - `extensions` (string[]): File extensions to include.
  - `context_lines` (int, default `0`): Lines of context before and after each match.
  - `output_mode` (string, default `"matches"`): `matches | files | count`
  - `max_results` (int, default `50`): Cap on returned matches.

### `repo_map`
- **Access:** Read-only (`inspect`)
- **Purpose:** Compressed repository outline combining directory structure with top-level code signatures (Go AST, Python, TypeScript/JavaScript, Rust, C/C++, Java, Kotlin, Ruby, PHP, Zig, Shell, or custom regex). Ranks source files ahead of tests/docs before applying `max_files`.
- **Arguments:**
  - `path` (string, default `"."`): Root directory.
  - `project_id` (alias `project`, string): Target project ID.
  - `max_depth` (int, default `5`): Maximum directory depth.
  - `max_files` (int, default `200`): Maximum files to summarize.
  - `max_chars` (int, default `12000`): Output character budget.
  - `pattern` (string): Optional custom regex for extracting signatures.

### `semantic_nav`
- **Access:** Read-only (`symbols`, `references`, `dependencies`, `affected_files`); Mutating (`refresh`)
- **Purpose:** Incremental local symbol index (`go/ast` for Go; deterministic extractors for TypeScript, JavaScript, Python) with dependency graphs and change-impact analysis.
- **Arguments:**
  - `action` (string, default `"symbols"`): `symbols | references | dependencies | affected_files | refresh`
  - `project_id` (alias `project`, string): Target project ID.
  - `query` (string): Substring filter for symbol names.
  - `kind` (string): `func | method | type | struct | interface | class | const | var | import | package`
  - `symbol` (string): Exact symbol name for `references`.
  - `path` (string): File or package path filter.
  - `changed_paths` (string[]): Modified file paths for `affected_files`.
  - `limit` (int, default `50`): Maximum results.

### `file_write`
- **Access:** Mutating (`act`)
- **Purpose:** Atomically write full file contents with symlink-safe path confinement and optional optimistic locking (`expected_sha256`).
- **Arguments:**
  - `path`* (string, required): Target file path.
  - `content`* (string, required): Full file text.
  - `project_id` (string): Target project ID.
  - `expected_sha256` (string): Abort if existing file SHA-256 does not match.
  - `create_parents` (bool, default `true`): Create missing parent directories.
  - `diagnostics` (bool, default `false`): Return inline LSP diagnostics after write.

### `file_edit`
- **Access:** Mutating (`act`)
- **Purpose:** Atomic single-file or multi-file exact-string replacement with rollback on failure. Supports up to 64 batched edits in `edits[]`.
- **Arguments:**
  - `path` (string): Target file path (for single-edit mode).
  - `old_text` (string): Exact substring to replace.
  - `new_text` (string): Replacement text.
  - `edits` (array, 0 to 64 objects): Multi-edit list of `{path, old_text, new_text, replace_all?}`.
  - `project_id` (alias `project`, string): Target project ID.
  - `replace_all` (bool, default `false`): Replace all occurrences instead of requiring a unique match.
  - `expected_sha256` (string): Optimistic lock check before editing.
  - `dry_run` (bool, default `false`): Validate and preview diff without writing.
  - `diagnostics` (bool, default `false`): Run LSP diagnostics after edit.

### `apply_patch`
- **Access:** Mutating (`act`)
- **Purpose:** Apply a multi-file, multi-hunk unified diff atomically with fuzzy line-offset matching.
- **Arguments:**
  - `patch`* (string, required): Unified diff text.
  - `project_id` (string): Target project ID.
  - `dry_run` (bool, default `false`): Check patch applicability without writing.
  - `diagnostics` (bool, default `false`): Run LSP diagnostics after patching.

### `checkpoint_manage`
- **Access:** Read-only (`list`); Mutating (`create`, `restore`, `delete`)
- **Purpose:** Create and restore SHA-256 verified file snapshots before risky edits or refactors.
- **Arguments:**
  - `action` (string, default `"list"`): `list | create | restore | delete`
  - `project_id` (string): Target project ID.
  - `checkpoint_id` (string): Snapshot identifier for `restore` or `delete`.
  - `label` (string): Human label for `create`.
  - `paths` (string[]): Workspace-confined regular files to snapshot (relative or in-workspace absolute paths; directories, symlinks, `.git`/`.harness`/`.wt`, and outside-workspace paths are rejected even in `host` mode; auto-checkpoints are skipped for out-of-workspace edits in `host` mode).

---

## 3. Execution, Jobs, PTY, LSP, Testing, and Routing

### `shell_exec`
- **Access:** Mutating (`act`)
- **Purpose:** Execute a shell command synchronously inside the Bubblewrap + seccomp sandbox (`execution_mode = "sandbox"`, default) or directly on the native Linux host (`execution_mode = "host"`, opt-in) under process-group lifecycle control (`Setpgid: true`).
- **Arguments:**
  - `command`* (string, required): Shell command string.
  - `cwd` (alias `path`, string, default `"."`): Working directory.
  - `project_id` (alias `project`, string): Target project ID.
  - `timeout_sec` (int): Command timeout in seconds.
  - `read_only` (bool, default `false`): Mark intent as read-only for audit metadata.
  - `allow_gpu` (bool, default `true`): Expose GPU devices when `allow_gpu = true` in config.
  - `login_shell` (bool, default `false`): Run via login shell (`-l`).
  - `stdin` (string): Standard input payload.
  - `max_output_chars` (int): Override returned output cap.
  - `merge_stderr` (bool, default `false`): Combine stderr into stdout stream.
  - `credential_profile` (string): Inject environment variables from a named local credential profile.

### `job_start`
- **Access:** Mutating (`act`)
- **Purpose:** Launch a detached background job with priority queuing, deduplication, metric extraction, and GPU/CPU tracking. Command cap is 96 KiB.
- **Arguments:**
  - `command`* (string, required): Command to run.
  - `cwd` (alias `path`, string, default `"."`): Working directory.
  - `name` (string): Display name in Control Center Jobs tab.
  - `dedupe_key` (string): Prevent launching duplicate active jobs with the same key.
  - `allow_gpu` (bool, default `false`): Request GPU scheduling slot.
  - `timeout_sec` (int): Hard runtime limit.
  - `metric_regex` (string): Regex to extract live scalar metrics from job output.
  - `task_id` (string): Associate job with a `task_manage` task.
  - `credential_profile` (alias `env_profile`, string): Named credential profile.
  - `artifact_paths` (string[]): Paths to register as artifacts on completion.
  - `checkpoint_paths` (string[]) / `checkpoint_path` (string): Checkpoint paths tracked by the job.
  - `cancel_active` (bool): Cancel an existing active job sharing `dedupe_key`.
  - `priority` (int): Queue priority.
  - `project_id` (alias `project`, string): Target project ID.

### `job_inspect`
- **Access:** Read-only (`inspect`)
- **Purpose:** Inspect status, logs, metrics, GPU usage, or incrementally poll a background job.
- **Arguments:**
  - `job_id` (string): Target job ID (omit to list jobs).
  - `mode` (string, default `"full"`): `full | progress`
  - `tail_lines` (int): Return last N lines of output.
  - `tail_chars` (int): Return last N characters of output.
  - `cursor` (int): Byte/line cursor for incremental log reading.
  - `limit` (int): Maximum jobs returned when listing.
  - `strip_ansi` (bool, default `true`): Strip ANSI escape sequences.
  - `pattern` (string): Filter log lines by pattern.
  - `wait_sec` (float/int): Bounded long-poll duration in seconds.
  - `wait_for_exit` (bool, default `false`): When `true`, `wait_sec` waits until the job finishes (or `wait_sec` expires) instead of returning early on the first log line.
  - `include_command` (bool): Include full command text in response.
  - `include_gpu` (bool, default `true`): Include GPU telemetry snapshot.
  - `project_id` (alias `project`, string): Filter by project ID.

### `job_control`
- **Access:** Read-only (`wait`); Mutating (`stop`, `kill`, `resume_admission`)
- **Purpose:** Wait for, gracefully stop (`SIGTERM`), forcefully kill (`SIGKILL`), or resume job admission after an Emergency Stop or unclean shutdown (unclean shutdowns with zero surviving jobs auto-recover by default when `auto_resume_unclean = true`).
- **Arguments:**
  - `job_id` (string): Target job ID (not required for `resume_admission`).
  - `action` (string, default `"stop"`): `wait | stop | kill | resume_admission`
  - `wait_sec` (float, default `5.0`): Seconds to wait for `wait`, `stop` (graceful shutdown), or `kill` (process exit after `SIGKILL`).

### `gpu_status`
- **Access:** Read-only (`inspect`)
- **Purpose:** Query NVIDIA/ROCm GPU utilization, memory, temperature, and running compute processes.
- **Arguments:** None.

### `test_run`
- **Access:** Mutating (`act`)
- **Purpose:** Run unit or integration tests natively and return structured `passed`/`failed` counts, failing test names, and a bounded failure tail.
- **Arguments:**
  - `repo_path` (alias `path`, string, default `"."`): Directory containing tests.
  - `project_id` (alias `project`, string): Target project ID.
  - `runner` (string, default `"auto"`): `auto | go | pytest | unittest | cargo | npm | vitest | jest | bun | custom`
  - `command` (string): Explicit command when `runner="custom"`.
  - `target` (string): Specific file, directory, or test target.
  - `package` (string): Package selector (for example `./internal/teamboard/...`).
  - `filter` (string): Test name regex or substring filter (`-run`, `-k`).
  - `verbose` (bool, default `false`): Enable verbose runner output.
  - `timeout_sec` (int, default `120`): Execution timeout in seconds.

### `pty_session`
- **Access:** Read-only (`list`, `read`, `attach`); Mutating (`open`, `write`, `exec`, `resize`, `close`)
- **Purpose:** Manage persistent Linux `/dev/ptmx` pseudo-terminals for interactive CLIs, REPLs, TUI tools, or long-lived shells. Requires `execution_mode = "host"` per RFC-0008 (hidden and rejected in default `"sandbox"` mode).
- **Arguments:**
  - `action` (string, default `"list"`): `list | open | write | read | exec | attach | resize | close`
  - `session_id` (string): Target PTY session ID.
  - `name` (string): Label for `open`.
  - `command` (string): Initial shell or program for `open`, or command for `exec`.
  - `data` / `input` (string): Raw bytes or text to send to stdin.
  - `cwd` (alias `path`, string, default `"."`): Working directory.
  - `project_id` (alias `project`, string): Target project ID.
  - `env` (object): Extra environment variables.
  - `append_newline` (bool, default `false`): Append `\n` to `data`/`input`.
  - `signal` (string): Signal name (for example `SIGINT`) to send.
  - `cursor` (int): Incremental read offset.
  - `max_bytes` (int, default `16384`): Maximum bytes returned per read.
  - `strip_ansi` (bool, default `true`): Strip terminal escape codes.
  - `wait_ms` (int, default `200`): Wait window after write/exec.
  - `settle_ms` (int, default `0`): Quiet window before returning output.
  - `expect_regex` (string): Return early once output matches regex.
  - `cols` (int, default `120`), `rows` (int, default `36`): Terminal dimensions.

### `lsp_query`
- **Access:** Read-only (`servers`, `definition`, `references`, `hover`, `symbols`, `diagnostics`); Mutating (`rename`, `format`, `stop`)
- **Purpose:** Query lazy stdio Language Server Protocol clients (`gopls`, `ruff`, `rust-analyzer`, `typescript-language-server`, `clangd`, or custom `server_cmd`).
- **Arguments:**
  - `action` (string, default `"servers"`): `servers | definition | references | hover | symbols | diagnostics | rename | format | stop`
  - `path` (string): File path for position-based queries.
  - `project_id` (string): Target project ID.
  - `language` (string): Explicit language ID.
  - `server_cmd` (string): Custom LSP server command.
  - `root` (string): Workspace root override for the LSP server.
  - `query` (string): Symbol query for workspace `symbols`.
  - `new_name` (string): Replacement identifier for `rename`.
  - `line` (int, default `1`), `character` (int, default `1`): 1-based cursor position.
  - `limit` (int): Maximum results.

### `codemode`
- **Access:** Mutating (`act`)
- **Purpose:** Orchestrate multi-step tool calls inside a single MCP round-trip using either a JS/Python script over an ephemeral loopback RPC bridge or a declarative JSON `plan`. Host-only: requires `execution_mode = "host"` per `RFC-0008`.
- **Script Helpers:**
  - **JS:** `tools.<name>(args)`, `vars` (`await vars.set/get/all()`), `parallelRead()`, `selectFields()` (alias `select()`), `when()`, `parallel()`, `text()`, `listTools()`, `searchTools()`, `describeTool()`.
  - **Python:** `tools.<name>(args)`, `vars` (`dict` subclass with `set/get/all()`), `parallel_read()`, `select_fields()` (alias `select()`), `when()`, `parallel()`, `text()`, `list_tools()`, `search_tools()`, `describe_tool()`.
- **Arguments:**
  - `project_id` (string): Target project ID.
  - `code` (string): Script source (`language="js"` or `"python"`).
  - `plan` (object): Declarative multi-step plan supporting `$var`, `${var.path}`, `when` predicates, `parallel_read`, and `select_fields`.
  - `vars` (object): Initial variables.
  - `select` (string[]): Output field projection.
  - `language` (string, default `"js"`): Script runtime.
  - `timeout_sec` (int, default `60`): Total execution budget.
  - `max_tool_calls` (int, default `64`): Maximum sub-calls permitted.
  - `max_output_chars` (int, default `16000`, range `1`..`64000`): Returned output budget.

### `adaptive_plan`
- **Access:** Read-only (`inspect`)
- **Purpose:** Deterministic execution planner that recommends `sync`, `background`, `batch`, or `codemode` based on estimated runtime, item count, and caller hints.
- **Arguments:**
  - `tool_name`* (string, required): Intended operation name.
  - `command` (string): Optional command string.
  - `estimated_ms` (int): Expected duration in milliseconds.
  - `item_count` (int): Number of items to process.
  - `caller_preference` (string): `sync | background | batch | codemode`
  - `background_allowed` (bool, default `true`): Whether detached execution is acceptable.
  - `batchable` (bool, default `false`): Whether calls can be batched.
  - `hints` (string[]): Advisory hints (`interactive`, `long_running`, `server`, `bulk_read`, `bulk_check`).

### `machine_route`
- **Access:** Read-only (`list`); Mutating (`register`, `unregister`, `exec`)
- **Purpose:** Register and execute commands on named local or remote Linux machines via native local execution or non-interactive SSH (`BatchMode=yes`). Fail-closed by default (`allow_machine_route = false`); executes outside the Bubblewrap sandbox (`RFC-0008`).
- **Arguments:**
  - `action` (string, default `"list"`): `list | register | unregister | exec`
  - `machine_id` (string): Machine identifier.
  - `label` (string): Human label.
  - `transport` (string): `local | ssh`
  - `host`, `user`, `port` (string/int): SSH target details.
  - `workspace_root` (string): Default remote working directory.
  - `tags` (string[]) / `tag` (string): Capability tags (for example `gpu`, `arm64`).
  - `enabled` (bool, default `true`): Enable or disable routing to this machine.
  - `command` (string), `args` (string[]), `work_dir` (string), `env` (string[]), `stdin` (string), `timeout_sec` (int): Execution parameters for `exec`.

### `monitor`
- **Access:** Read-only (`inspect`)
- **Purpose:** Bounded condition waiter that blocks until an HTTP endpoint, TCP port, file, log line, or PID meets a condition (or `timeout_sec` elapses). Runs read-only with zero confirmation prompts.
- **Arguments:**
  - `kind`* (string, required): `http | tcp | file | log | pid`
  - `target` (string): URL, `host:port`, file path, or PID string.
  - `job_id` / `session_id` (string): Optional job or PTY log source for `kind="log"`.
  - `project_id` (string): Target project ID.
  - `pattern` (string): Regex to match in HTTP body, file, or log.
  - `status_code` (int, default `0`): Expected HTTP status code (`0` accepts any `2xx`).
  - `invert` (bool, default `false`): Wait until condition becomes false (for example PID exits or port closes).
  - `from_start` (bool, default `false`): Scan log from beginning instead of tail.
  - `on_change` (bool, default `false`): Trigger when file mtime/size changes.
  - `timeout_sec` (int, default `20`): Maximum wait time.
  - `interval_ms` (int, default `250`): Poll interval.
  - `ephemeral` (bool, default `false`): Skip `context_mode` output indexing/spilling for transient monitor probes (secret masking still applies).

---

## 4. Git, Tasks, Team Board, and Resource Locks

### `git_ops`
- **Access:** Read-only (`status`, `diff`, `log`, `show`, `blame`); Mutating (`branch`, `commit`, `fetch`, `pull`, `push`, `tag`, `stash`)
- **Purpose:** Structured Git interface with safety guards (blocks force-push and refuses amending commits already pushed to a remote). Requires `allow_git = true` for mutating actions.
- **Arguments:**
  - `action` (string, default `"status"`): `status | diff | log | show | blame | branch | commit | fetch | pull | push | tag | stash`
  - `repo_path` (alias `path`, string, default `"."`): Repository path.
  - `project_id` (alias `project`, string): Target project ID.
  - `paths` (string[]): Path filter for `diff`, `log`, `commit`, `blame`.
  - `staged` (bool): Show staged diff (`--cached`).
  - `ref` (string): Commit, branch, or range for `diff`, `log`, `show`, `blame`.
  - `context` (int, default `3`): Diff context lines.
  - `stat` (bool): Diffstat summary only.
  - `max_count` (int): Maximum commits for `log`.
  - `grep`, `author`, `since`, `until` (string): Log filters.
  - `include_remote` (bool): Include remote branches in `branch` list.
  - `start_line`, `end_line` (int): Line range for `blame`.
  - `branch_action` (`list | create | delete`), `name`, `start` (string): Branch management.
  - `message` (string), `amend` (bool), `allow_empty` (bool), `no_verify` (bool): Commit options.
  - `remote` (string), `refspecs` (string[]), `set_upstream` (bool), `prune` (bool), `tags` (bool), `rebase` (bool): Remote sync options.
  - `tag_action` (`list | create | delete`), `stash_action` (`list | push | pop | apply | drop`), `include_untracked` (bool), `stash_ref` (string).

### `task_manage`
- **Access:** Read-only (`list`, `get`, `list_checkpoints`, `poll`, `session`); Mutating (`create`, `update`, `checkpoint`, `schedule`, `handoff`, `cancel`, `complete_handoff`)
- **Purpose:** Persistent multi-turn task state, checkpoints, and session handoffs stored under `.harness/go-app/`.
- **Arguments:**
  - `action` (string, default `"list"`): Read and write actions listed above.
  - `task_id`, `project_id`, `title`, `status`, `goal`, `label`, `git_ref`, `state` / `state_json`, `root_path`, `stream_id`, `session_id`, `expected_ref`, `command`, `handoff`, `timeout_sec`, `cursor`, `limit`, `result`, `summary`.

### `team_board`
- **Access:** Read-only (`status`, `read` [alias `poll`]); Mutating (`join`, `leave`, `post`, `claim`, `release`)
- **Purpose:** Persistent peer-to-peer collaboration plane for coordinating multiple Gemini conversations across the same host, standalone local boards, or remote cross-account servers. Requires `enable_team_board = true` for local boards. See [Team Board Guide](teamboard-guide.md) for topologies and workflows.
- **Arguments:**
  - `action` (string, default `"status"`): `status | read | poll | join | leave | post | claim | release`
  - `board` (string, default `"default"`): Board slug.
  - `participant_id` (string): Stable identity returned by `join`. Pass on every subsequent call so claims, mentions, and cursor state stay scoped to the calling conversation.
  - `handle` (alias `name`, string): Display name on `join` (for example `Worker-A`, `Worker-B`).
  - `url` (alias `board_url`, string): Remote or standalone board URL (for example `http://127.0.0.1:8767` or `https://board.example.com`). Omit for in-process local board.
  - `credential_profile` (string): Named profile from `.harness/private/teamboard-profiles.json` (never pass raw bearer tokens in chat).
  - `body` (alias `message`, string): Message text for `post`. Supports `@handle` mentions.
  - `to` (string): Optional direct recipient handle.
  - `reply_to` (string): Optional parent message ID.
  - `kind` (string, default `"message"`): `message | blocker | decision`
  - `refs` (string[]): Optional file paths, commit SHAs, or URLs attached to a post.
  - `scope` (string): Exclusive lease scope for `claim` or `release` (for example `internal/cli/` or `task:docs`).
  - `scopes` (string[], 0 to 32 items): Multiple exclusive lease scopes for batch `claim` or `release`.
  - `ttl_sec` (int): Lease duration override (default `900s` in-process from `team_board_default_lease_sec`, `600s` standalone `teamboard serve`).
  - `note` (string): Human-readable claim note.
  - `cursor` (int): Message sequence cursor for incremental `read`.
  - `limit` (int, default `50`): Maximum messages returned per `read`.
  - `wait_sec` (int, default `0`): Long-poll duration up to 15 seconds (rejected inside `batch_read`).
  - `project_id` (alias `project`), `machine_id`, `mcp_instance` (string): Optional participant metadata on `join`.

### `resource_lock`
- **Access:** Read-only (`status`, `list`); Mutating (`acquire`, `renew`, `release`)
- **Purpose:** Advisory exclusive leases on named workspace resources (such as a GPU, port, or build directory) with TTL expiration.
- **Arguments:**
  - `action` (string, default `"status"`): `status | list | acquire | renew | release`
  - `resource` (string): Lock name.
  - `holder` (string): Caller identifier.
  - `owner_job_id` (string): Optional background job tied to the lease.
  - `ttl_sec` (int, default `600`): Lease duration in seconds.
  - `note` (string): Description of why the lock is held.
  - `force` (bool, default `false`): Force-release a lock held by another holder.
  - `project_id` (string): Target project ID.

---

## 5. Output Discipline, Web, Browser, and Extensions

### `context_mode`
- **Access:** Read-only (`query`, `recall`, `read_range`, `list`, `get`); Mutating (`index`, `compact`, `delete`)
- **Purpose:** Local indexed store for oversized command logs and tool responses. Lets Gemini search (`query`), evenly sample temporal windows (`recall`), read exact line windows (`read_range`), or build deterministic zero-LLM rolling digests (`compact`) without pulling megabytes into chat context.
- **Arguments:**
  - `action` (string, default `"list"`): `list | get | query | recall | read_range | index | compact | delete`
  - `entry_id` (string): Target entry ID.
  - `source` (string), `content` (string), `metadata` (object): Inputs for `index`.
  - `query` (string): Search string or regex for `query`.
  - `entry_ids` (string[]), `source_prefix` (string): Scope filters for `query`, `recall`, and `compact`.
  - `since`, `until` (string): Inclusive RFC3339 timestamps for `query` and `recall`.
  - `since_expr` (string): Relative or RFC3339 lower bound for `recall` (for example `last 5m`, `120s`).
  - `max_samples` (int), `max_excerpt_bytes` (int): Sampling bounds for `recall`.
  - `keep_recent` (int), `max_summary_bytes` (int), `digest_source` (string): Deterministic compaction bounds and target source label for `compact`.
  - `max_hits` (int), `max_bytes` (int), `max_output_chars` (int), `context_lines` (int): Result bounds (`read_range` and `query` default to `max_output_chars` from config; `read_range` truncates cleanly at line boundaries and returns `next_start_line`).
  - `regex` (bool, default `false`): Regex mode for `query`.
  - `line_numbers` (bool, default `true`): Prefix lines with 1-based numbers.
  - `start_line`, `end_line` (int): Exact slice for `read_range`.

### `artifact_manage`
- **Access:** Read-only (`get`, `read`, `list`); Mutating (`put`, `delete`)
- **Purpose:** Persist and retrieve typed binary or text artifacts (screenshots, reports, diffs, logs) with SHA-256 digests.
- **Arguments:**
  - `action` (string, default `"list"`): `list | get | read | put | delete`
  - `artifact_id` (string): Target artifact ID.
  - `name` (string): Artifact filename or label.
  - `kind` (string): `report | screenshot | binary | log | diff | other`
  - `mime_type` (string): Content MIME type.
  - `content` (string) or `content_base64` (string): Payload for `put`.
  - `labels` (object): Key-value tags.
  - `session_id` (string), `name_prefix` (string), `max_bytes` (int), `limit` (int): Filter and read bounds.

### `web_fetch`
- **Access:** Read-only (`inspect`)
- **Purpose:** Bounded HTTP(S) `GET` that strips HTML to readable text or pretty-prints JSON. Allows loopback dev servers (`127.0.0.1`, `localhost`) while blocking link-local and cloud metadata IPs. Requires `allow_network = true` for external hosts.
- **Arguments:**
  - `url`* (string, required): Target HTTP or HTTPS URL.
  - `max_chars` (int, default `12000`): Output character limit.
  - `timeout_sec` (int, default `15`): Request timeout.

### `browser_cdp`
- **Access:** Read-only (`targets`, `dom_snapshot`, `capture_dom_snapshot`, `dom_diff`, `accessibility_snapshot`, `console`, `console_errors`, `network`, `network_body`, `bridge_status`, `wait`); Mutating (`launch`, `close`, `close_project`, `close_tab`, `resize`, `navigate`, `eval`, `click`, `double_click`, `right_click`, `hover`, `drag_and_drop`, `type`, `scroll`, `press_key`, `hotkey`, `go_back`, `go_forward`, `run_steps`, `screenshot`, `responsive_verify`)
- **Purpose:** Multi-backend browser automation and inspection across Chromium CDP, LibreWolf/Firefox WebDriver BiDi, and the live WebExtension Bridge. Available in both `"sandbox"` and `"host"` execution modes when `allow_browser_cdp = true` (default `false`; sole browser automation path in default RFC-0008 sandbox mode).
- **Arguments:**
  - `action` (string, default `"targets"`): Any read or write action listed above.
  - `project_id`, `target_id` (string): Browser context and tab targeting.
  - `backend` (string, default `"auto"`): `auto | cdp | bidi | bridge`
  - `browser` (string): Browser binary preference (`chromium`, `chrome`, `librewolf`, `firefox`).
  - `headless` (bool, default `true`), `new_tab` (bool, default `false`).
  - `url`, `expression`, `selector`, `text`, `path` (string): Navigation, JS evaluation, interaction, and screenshot output path.
  - `x`, `y`, `end_x`, `end_y` (float/int): Optional coordinate fallback for `click`, `type`, `hover`, `double_click`, `right_click`, `scroll`, and `drag_and_drop` when no CSS selector is available.
  - `coord_space` (string, default `"pixel"`): `"normalized"` (`0–1000` scaled to viewport) or `"pixel"`.
  - `delta_x`, `delta_y` (float/int): Scroll deltas for `scroll`.
  - `key` (string), `keys` (string[]): Key name for `press_key` or chord sequence for `hotkey`.
  - `wait_ms` (int): Bounded sleep duration in milliseconds for `wait`.
  - `steps` (array): Ordered list of sub-actions for `run_steps`.
  - `observe` (bool, default `false`), `include_screenshot` (bool, default `false`): Optionally return updated page metadata (`url`, `title`) and/or an inline screenshot on mutating actions in the same round-trip.
  - `intent` (string): Optional human-readable explanation of the action's purpose, recorded in audit metadata.
  - `inline_image` (bool, default `false`): Return screenshot bytes inline instead of saving as file/artifact only.
  - `width` (int, default `1280`), `height` (int, default `720`), `device_scale_factor` (float), `mobile` (bool, default `false`).
  - `max_chars` (int, default `8000`), `limit` (int, default `50`), `clear` (bool, default `false`), `errors_only` (bool, default `false`), `request_id` (string), `max_bytes`, `max_depth`, `max_nodes` (int), `interactive_only` (bool, default `false`), `include_warnings` (bool, default `true`), `before`, `after` (objects for `dom_diff`), `viewports` (array for `responsive_verify`).

### `pi_extensions`
- **Access:** Read-only (`status`, `pkg_list`, `compat`, `quarantine_status`, `quarantine_diff`); Mutating (`reload`, `call_tool`, `call_command`, `pkg_install`, `pkg_remove`, `pkg_update`)
- **Purpose:** Manage and invoke `.pi` packages and extensions inside native Node or Bun sidecars (unsandboxed host sidecar reporting `sandboxed: false` telemetry per `RFC-0008`), and inspect SHA-256 contract quarantine status/diffs (`RFC-0010`). Enabled when `enable_pi_extensions = true` (default). Loaded Pi tools are also directly callable via `act(name="pi:<tool>", args={...})` and inspectable via `describe(name="pi:<tool>")`. See [Pi Compatibility Matrix](pi-compatibility-matrix.md).
- **Arguments:**
  - `action` (string, default `"status"`): Read and write actions listed above.
  - `name` (string): Tool, command, or package name.
  - `kind` (string): Optional contract kind for `quarantine_diff`: `pi_tool | pi_command`.
  - `key` (string): Optional contract key for `quarantine_diff` (falls back to `name`).
  - `source` (string): npm spec, Git URL, or local directory for `pkg_install`.
  - `path` (string): Optional path filter.
  - `args` / `args_json`: Arguments forwarded to `call_tool` or `call_command`.

---

## 6. Optional Gated Operations

These operations appear in `describe` only when their corresponding config flag is enabled in `.harness/config.toml`:

| Operation | Config Gate | Purpose |
| :--- | :--- | :--- |
| `desktop_manage` / `cua_*` | `execution_mode = "host"` and `disable_desktop = false` | Isolated Linux desktop session control and CUA accessibility/GUI automation (Xvfb/AT-SPI2). Hard-disabled in default `"sandbox"` mode per RFC-0008; `cua_*` actions also accept optional `intent` audit/evidence metadata. |
| `v2_stream_plan` | `enable_workflow_v2 = true` | Register a multi-stream execution plan for parallel workstreams. |
| `v2_verify_stream` | `enable_workflow_v2 = true` | Run verification gates for a single workstream. |
| `v2_verify_integration` | `enable_workflow_v2 = true` | Run cross-stream integration verification. |
| `v2_record_verdict` | `enable_workflow_v2 = true` | Record a structured pass/fail verdict on a stream or integration check. |
| `recovery_ledger` | `enable_workflow_v2 = true` | Inspect or record recovery steps for interrupted multi-stream runs. |
| `worktree_manage` | `enable_workflow_v2 = true` | Create, list, and clean up isolated Git worktrees for parallel branches. |

---

## 7. Hidden Deprecated Aliases

Legacy operation names remain callable for backwards compatibility with older prompts and scripts, but are omitted from default `describe` listings:

| Deprecated Alias | Canonical Replacement |
| :--- | :--- |
| `multi_edit` | `file_edit` with `edits: [...]` |
| `job_progress` | `job_inspect` with `mode: "progress"` |
| `job_stop` | `job_control` with `action: "stop"` |
| `skill_list` | `skill_manage` with `action: "list"` |
| `symbol_search` | `file_search` with `mode: "go"` or `"auto"` |
| `pi_compat` | `pi_extensions` with `action: "compat"` |
