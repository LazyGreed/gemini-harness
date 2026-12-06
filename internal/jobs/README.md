# Background jobs

Submit work with `job_start`, save the returned ID, and poll it through `job_inspect`. A job has a persistent queue record before launch. The same ID tracks it across reconnects.

## MCP job tools

| Tool | Use it to |
| --- | --- |
| `job_start` | Queue a CPU or GPU job |
| `job_inspect` | Read status, metrics, logs, and artifact availability |
| `job_control` | Wait for or cancel a job |
| `gpu_status` | Check local GPU and host capacity |

### Submit a job

`job_start` requires `command`. You can set `cwd` to a workspace-relative path or an absolute path under the workspace. Optional arguments include `name`, `task_id`, `allow_gpu`, `env_profile` (also `credential_profile`), `timeout_sec`, `metric_regex`, `artifact_paths`, `checkpoint_paths`, and `checkpoint_path`. Jobs use the server’s workspace networking setting. They default to offline. With `allow_network = true` in the workspace config, they use host IPv4 and IPv6 routing, including localhost and LAN addresses. After a server restart, queued jobs use the current setting and running jobs retain their launch namespace. A timeout of zero leaves the job without a deadline. A positive timeout starts when the payload is released.

### Inspect or control a job

- `job_inspect` without `job_id` returns the 30 newest jobs visible to the caller. With an ID it includes state, `/proc` stats, log tail, JSONL or regex metrics, and declared artifact and checkpoint availability. `tail_lines` defaults to 80 (0–200). Pass `next_cursor` back as `cursor` for the next log page. With a cursor, `wait_sec` waits up to 30 seconds for output or terminal state.
- `job_control` takes `job_id`, `action` (`wait`, `stop`, or `kill`), and `wait_sec` (0–30 seconds, default 5). `stop` requests SIGTERM, then escalates to SIGKILL at the grace deadline. `kill` requests SIGKILL immediately. Both cancel queued jobs. A cancellation request may return while the job is still active. Confirm terminal state by ID.
- `gpu_status` returns NVIDIA utilization, memory, temperature, and power when available, plus local CPU, memory, and disk statistics. An unavailable NVIDIA query returns an error and an empty `gpus` list.

## Service integration

`jobs.New(root, build)` accepts CPU jobs and uses a local GPU query when the trusted executable exists. Use `NewWithOptions` to pass the service's GPU permission. `Options` also sets `MaxRunning`, `MaxQueued` and `MaxGPU`, which default to 4, 32 and 1 per workspace. `NvidiaSMI` defaults to `/usr/bin/nvidia-smi`. An override must be the canonical absolute path to a root-owned `nvidia-smi` with protected parent directories. `DisableGPUTelemetry` turns off that query. `AllowNetwork` defaults to false for library callers and enables per-job requests. The harness sets `ManageNetwork` to apply its workspace setting to all new and restored queued jobs.

### Job ownership

The gateway must bind its authenticated principal with `jobs.WithOwner(ctx, principal)` for remote calls. Submission takes the owner from that binding. List, inspect and control are scoped to the same principal. An unbound context is reserved for trusted local operations, including the dashboard, and can see jobs from every owner and preexisting jobs without an owner. An explicitly empty principal is rejected.

Remote `task_id` references require `Options.AuthorizeTask` to confirm that the task belongs to the caller. With no checker, remote callers can submit jobs without task references. The manager stores the authorized reference alongside the owner.

### Logs, metrics, and output paths

Artifact and checkpoint declarations support up to 16 paths each. Paths are workspace-relative and may refer to regular files or directories. Inspection checks presence without traversing symlinks or reading file contents. Creating checkpoints and copying artifacts remain the payload's responsibility.

Log pages read at most 256 KiB, with a 16 KiB limit per line. The default view reads the latest window. Cursor pages retain complete lines within their line and byte limits. Active partial lines are held until completed, and oversized lines can be skipped with `log_truncated` set. `total_lines` is available when the entire log was scanned. Metrics apply to the returned window or page, with up to 128 recent entries in `metric_history`. `metric_regex` uses Go's RE2 syntax. Named groups become metric keys. With two unnamed captures the first is the key and the second is the value. JSON object lines take precedence.

## Builder contract

The adapter receives `command`, `cwd`, `env_profile`, `allow_gpu`, `allow_network`, `timeout_sec` and `detached: true`. The supplied command starts with a shell startup handshake and requires the returned command to preserve stdin. The supplied Bubblewrap builder must mask `.harness` from the payload, use an isolated PID namespace and `--new-session`, leave out `--die-with-parent` for detached jobs, and preserve service-configured resource limits. The jobs manager persists its deadline and enforces it while running, including after reopening. If the deadline must be enforced while the daemon is offline, the builder should also enforce a timer inside the sandbox. The builder must report the sandbox timeout convention if the API needs to distinguish it from an ordinary nonzero exit.

`Cmd` must start Bubblewrap directly or through the configured `prlimit` or `systemd-run` resource wrapper. The manager preserves the builder's `ExtraFiles` through `Cmd.Start` and adds Bubblewrap's `--json-status-fd` before the sandbox options. Use a Bubblewrap version with that option. The app sets `Options.ReleaseCommandFiles` to `compute.ReleaseCommandFiles` (`func(*exec.Cmd)`). The callback receives the original descriptor slice after `Start` returns or when launch is abandoned. The jobs manager closes its own status descriptor separately.

Linux pidfds bind signals to the verified process. SIGKILL targets the sandbox PID namespace init to terminate the tree. On kernels supporting pidfd group signals, SIGTERM targets the sandbox process group. Older kernels deliver SIGTERM to the verified namespace init, which may defer termination until escalation. The manager journals the process identity and release intent before opening the startup gate. It also journals each signal intent before delivery. If a job ends with release or signal delivery unconfirmed, the manager reports `interrupted` with a null `exit_code`. An available sandbox exit receipt appears separately as `observed_exit_code`.

## Shutdown and recovery

Job metadata, exit receipts and output live in `.harness/private/jobs-go`. The store rejects symlinks and is locked against concurrent managers. Normal `Close` leaves released jobs and queued jobs for a reopened manager. The service supervisor must also permit those processes to survive, for example by running them in independent scopes. Log files grow with job output, so storage quotas or retention belong to the deployment. Request cancellation affects polling and submission before acceptance. Accepted jobs keep their independent lifetime.

### Emergency stop

`Stop() error` persists an emergency stop before canceling queued launches and requesting termination of active jobs. The application should report the returned error to the operator. Restart retains the stop and retries unfinished cancellation. The operator's `job_inspect` listing includes the admission state and any persistence error.

A daemon exit without a clean close leaves admission paused, including if writing the emergency marker failed. The next manager can inspect and control recovered jobs while admission is paused. An operator can call `ResetStop()` after investigating. If an emergency stop was recorded, reset also requires cancellation to finish. This method is a local service API and has no remote tool route.

## Migrating from Python

Python job records in SQLite and their old logs stay in place. The Go manager does not adopt legacy PIDs because legacy records lack a boot and process identity. Manage pre-upgrade Python processes with the legacy daemon until they finish. Per-call `memory_max`, `cpu_quota` and `tasks_max` overrides are rejected; set those limits in trusted compute configuration. Separate Python audit rows and `exit_code_path` sidecars have no direct equivalent in this package. Use `job_inspect` or `job_control` for persisted status and the application's audit layer for tool events.

## Remote GPU execution

Local device passthrough and `nvidia-smi` are host-specific. A separate GPU host should run its own job manager beside the GPU under the same sandbox and admission policy. Keep provider job IDs, status receipts and log cursors on that host. A future authenticated adapter can poll those receipts and retrieve declared artifacts through a bounded interface. For a pre-existing Slurm installation, Slurm can own submission, job identity, cancellation and accounting, while an adapter maps its job ID and output stream into the same tool shape. Either approach needs an explicit remote execution policy and deployed credentials. The current manager requires no network for its job-control or telemetry functions. Remote discovery, connections, and provider actions are **NOT RUN**.
