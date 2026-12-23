# Frequently Asked Questions and Troubleshooting

Every entry below reflects an actual failure mode, protocol boundary, or deployment question observed in Gemini Harness.

---

## Team Board

### Why does `team_board` say it is disabled by default?

Local in-process Team Board defaults to `enable_team_board = false`. Two steps are required to enable it:

1. Append `enable_team_board = true` to `<workspace>/.harness/config.toml` (not inside a TOML `[section]` header).
2. Restart the running service (`systemctl --user restart gemini-harness.service` or restart `gemini-harness serve`). `config_reload` does not hot-reload `enable_team_board`.

Remote boards (calls passing `url` and `credential_profile`) work even when `enable_team_board = false`.

### If I enable `enable_team_board = true`, will it affect my remote Team Board?

No. Routing is per call:
- Calls with `url` / `credential_profile` (or an active remote `participant_id`) route to the remote HTTP server.
- Calls without `url` / `credential_profile` route to the local in-process store (`<workspace>/.harness/private/teamboard`).

Both modes run side-by-side inside one MCP server with separate storage and session tables.

### I enabled `enable_team_board = true` and restarted, why is nothing listening on port `8767` or `8768`?

`enable_team_board = true` runs `team_board` **in-process inside the MCP server** on port `8765` (`/mcp`) and adds a 7th Team Board tab to the Control Center on `:8766`. It does not open `:8767` or `:8768`.

Ports `:8767` (HTTP API) and `:8768` (Web UI) only listen when you run the standalone server:

```sh
gemini-harness teamboard serve --listen 127.0.0.1:8767 --ui-listen 127.0.0.1:8768 \
  --data-dir "$HOME/.local/share/gemini-harness/local-board"
```

### Can I run both in-process local `team_board` and standalone `teamboard serve` on the same `--data-dir`?

No. Each process caches `teamboard.json` in memory and rewrites the file on mutations. Running two processes against the same `--data-dir` causes lost writes. Always pass a separate `--data-dir` to `teamboard serve`, or route all clients through `http://127.0.0.1:8767`.

### How do 2+ Gemini Web chats on 1 account and 1 MCP collaborate on the same project?

1. Enable `enable_team_board = true` (no `member add` or `profile set` needed for in-process local boards).
2. Create one Git worktree per chat (`git worktree add ../proj-a -b feat-a` and `../proj-b -b feat-b`) so builds, tests, and commits never collide.
3. Give each chat the same `board` name and distinct `handle`s (`worker-a`, `worker-b`). Every message carries `sender_participant_id` and `sender_handle`, and `status` lists the full roster and active claims.
4. Poll with `inspect("team_board", {action:"read", board:"myproj", participant_id:"...", cursor:<last_seq>})` at turn boundaries. Because both chats share 1 OAuth `principal`, gateway piggyback pings (`DrainPings(principal)`) from Chat B can be drained by Chat A's next tool call.

### Why did `team_board` reject `wait_sec > 0` inside `batch_read`?

By design (`RFC-0007`): `batch_read` fans out parallel reads under a shared read concurrency pool, so blocking long-polls (`wait_sec > 0`) are rejected inside `batch_read` to prevent pool starvation. Call `inspect("team_board", {action:"read", ..., wait_sec: 15})` directly when waiting, or pass `wait_sec: 0` inside `batch_read`.

---

## Gemini Web and MCP Operations

### Why does Gemini Web return `unknown_tool` or `not-found` on follow-up turns?

Gemini Web can drop MCP tool bindings if a follow-up user message omits the `@<MCP>` mention. Include `@<YourMCPName>` in follow-up prompts whenever continuing an autonomous multi-turn workflow.

### Why did `job_inspect(wait_sec=50)` return early while my build was still running?

By default (`wait_for_exit = false`), `job_inspect(wait_sec=...)` returns as soon as new log lines flush or job state changes. To block until the job actually exits (bounded by `wait_sec`), pass `wait_for_exit: true`:

```json
{"name": "job_inspect", "args": {"job_id": "job_...", "wait_sec": 50, "wait_for_exit": true, "tail_lines": 40}}
```

### Why did my foreground command or script time out around 60 seconds?

Gemini Web and reverse proxies enforce ~60-second per-HTTP-request timeouts. For any compile, benchmark, or training run exceeding ~40 seconds, launch it in the background with `code_run(code="...", language="bash", background=true)` or `act("job_start", ...)`, then poll with `job_inspect(..., wait_for_exit=true, wait_sec=45)`. If you pass an explicit `timeout_sec > 45` to `code_run` without `stdin`, the harness automatically promotes it to a managed background job (`auto_promoted: true`) and returns a `job_id` immediately.

### Why does `git_ops(action="commit")` or `git_ops(action="push")` fail?

- `allow_git` is `false` in `.harness/config.toml` (enable it and run `config_reload`; `config_reload` refreshes all 7 live-reloadable policy flags: `allow_browser_cdp`, `allow_git`, `allow_gpu`, `allow_machine_route`, `allow_network`, `cdp_url`, `enable_secret_masking`).
- `git_ops(action="push")` refuses force-pushes by policy.
- `git_ops(action="commit")` refuses amending commits that already exist on a remote, and requires Git `user.name` and `user.email` to be configured in the repo or global `~/.gitconfig`.
- A failing `[[on_commit]]` hook with `block_on_fail = true` in `.harness/hooks.toml` aborts the commit.

### How do I resume background jobs after clicking Emergency Stop?

Emergency Stop terminates active process groups (`Kill(-pgid)`), latches mutating tools off, and persists a job-admission stop latch. Remote MCP callers cannot clear it (`resume_admission` is reserved for local operators). Recover locally either by:

1. Inspecting active state and clicking **Clear emergency stop** in the local Control Center (`http://127.0.0.1:8766/`), which calls `POST /api/emergency/clear` (loopback, same-origin `Origin`, and CSRF-protected) to clear both the mutating-tool kill switch and durable job-admission stop.
2. Restarting `serve` with `--reset-job-stop` after inspecting stopped or interrupted jobs.

If job admission paused only because of an unclean daemon shutdown (power loss or `SIGKILL`, not Emergency Stop), `auto_resume_unclean` defaults to `true` so the daemon automatically recovers on boot (recording a `jobs_unclean_auto_recovered` audit log entry) whenever zero recovered jobs remain running—it never clears an explicit `emergency.stop` or persistence error. Set `auto_resume_unclean = false` in `.harness/config.toml` to keep strict fail-closed behavior.

---

## Installation, Updates, and Networking

### Why did `gemini-harness update` take over a minute before `v0.3.5`?

Versions prior to `v0.3.5` downloaded the full unstripped ~22.6 MB raw binary over a single HTTP stream before comparing its SHA-256 against the local file. On CDN paths throttled to ~240 KB/s per stream, even an already-current binary took ~90 seconds.

In `v0.3.5+`, `gemini-harness update`:
1. Checks `fileDigest(target)` against `SHA256SUMS` first (exits in < 1 second if already up to date).
2. Downloads the stripped `.gz` asset (~6.3 MB) over 4 parallel HTTP range connections (~4 seconds end to end on the same link).

### Why does `gemini-harness update` say `must not be writable by group or other (use chmod go-w)` or `it is a symlink`?

Self-update refuses to overwrite symlinks or binaries inside group-writable (shared group) or world-writable directories so another local user cannot swap the executable during atomic rename. Fix directory permissions with:

```sh
chmod go-w "$HOME/.local/bin" "$HOME/.local/bin/gemini-harness"
```

### Why did I get HTTP `530` from my Cloudflare Tunnel URL?

Cloudflare returns `530` when `cloudflared` cannot reach `127.0.0.1:8765` (typically during a 3 to 5 second `systemctl --user restart gemini-harness.service` window, or if `gemini-harness.service` crashed). Check logs with:

```sh
systemctl --user status gemini-harness.service
journalctl --user -u gemini-harness.service -n 50 --no-pager
```

### Why does Gemini Web OAuth linking fail with redirect or metadata errors?

`public_url` in `.harness/config.toml` must match the exact HTTPS origin you enter in Gemini Web (for example `https://mcp.example.com`, with no trailing path or slash), and `gemini-harness doctor --public --no-desktop` must return `"ok": true`.
