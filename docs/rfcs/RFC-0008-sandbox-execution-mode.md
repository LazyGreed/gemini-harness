# RFC-0008: Sandbox Execution Mode by Default

- **Status**: Accepted
- **Supersedes**: `RFC-0001` Invariant #1 ("Pure host execution (no workspace confinement)") and Forbidden Regression #1
- **Amends**: `RFC-0003` (registers `execution_mode`, reconciles canonical schema counts to 39 total TOML keys / 33 active at acceptance — currently 40 total / 34 active in `internal/config/schema.go`, hides legacy desktop keys in sandbox mode)
- **Applies to**: `internal/compute`, `internal/jobs`, `internal/config`, `internal/harness`, `internal/dispatch`, `internal/dashboard`, `internal/hostpath`, `internal/cdp`, `internal/codemode`, `internal/piext`, `internal/routing`, `internal/semantic`

## Summary

`gemini-harness` defaults to **sandbox execution mode** (`execution_mode = "sandbox"`), running commands and background jobs inside a Linux Bubblewrap (`bwrap`) + seccomp BPF sandbox with strict workspace-root path confinement. Explicit opt-in **host execution mode** (`execution_mode = "host"`) remains supported for developers who require unconfined host filesystem access, desktop/CUA automation, or host `codemode` execution. All credential isolation, read-only CLI, in-memory secret masking, and loopback-only invariants from `RFC-0001` remain enforced in both modes.

## Non-Negotiable Invariants

1. **Default `execution_mode = "sandbox"` (Bubblewrap + seccomp BPF)**:
   - `config.Default().ExecutionMode` MUST default to `"sandbox"`. Valid values are `"sandbox"` and `"host"`.
   - In `"sandbox"` mode, `internal/compute` MUST execute commands inside Bubblewrap (`bwrap`) with isolated namespaces (`--unshare-all --unshare-user --disable-userns --cap-drop ALL --new-session --clearenv`), a seccomp BPF filter blocking `AF_UNIX` and `io_uring`, workspace-only bind mounts with `.harness`/`.wt` (and `.git` when `allow_git = false`) masked, and resource limits (`systemd-run --user --scope` / `prlimit`).
   - Detached background jobs (`internal/jobs`) MUST track sandbox startup, child PID namespace, and exit codes via `bwrap --json-status-fd` (without attaching host `GEMINI_JOB_EXIT_FD` pipes that `--clearenv` strips).
   - If `bwrap` or unprivileged user namespaces are unavailable in `"sandbox"` mode, the compute engine MUST fail fast with an actionable error instructing the operator to install `bwrap` or opt into `execution_mode = "host"`.
   - `"host"` mode remains an explicit operator opt-in for unconfined host execution using `Setpgid: true` process-group teardown (`RFC-0006`) and host `GEMINI_JOB_EXIT_FD` exit receipts.
2. **Partial supersession of `RFC-0001` (preserving invariants #2–#5)**:
   - This RFC supersedes `RFC-0001` Invariant #1 ("Pure host execution (no workspace confinement)") and Forbidden Regression #1.
   - `RFC-0001` Invariants #2–#5 MUST remain strictly enforced in both `"sandbox"` and `"host"` modes:
     - `.harness/private/` files stay mode `0600`/`0700` and blocked from workspace reads/exports.
     - Read-only CLI commands (e.g., `gemini-harness auth show`) stay side-effect free.
     - `enable_secret_masking = true` remains the default in-memory reversible secret masking layer.
     - Control Center, CDP/BiDi, and WebExtension bridge endpoints stay loopback-only (`127.0.0.1` / `localhost` / `::1`).
3. **Restart-required `execution_mode` & canonical config schema reconciliation (amends `RFC-0003`)**:
   - `execution_mode` MUST be registered in `internal/config/schema.go` with `Type: "enum"`, `Options: ["sandbox", "host"]`, default `"sandbox"`, `LiveReloadable: false`, and `EnvVar: "GEMINI_HARNESS_EXECUTION_MODE"`.
   - Changing `execution_mode` MUST require restarting `gemini-harness serve`. `POST /api/settings/save`, `/action/policy`, `config_reload`, `SIGHUP`, and `compute.Engine.SetPolicy` MUST NOT hot-swap `execution_mode` on a running process (only live-reloadable capability flags such as `allow_network`, `allow_gpu`, `allow_git`, `cdp_url`, `enable_secret_masking`, `allow_machine_route`, and `allow_browser_cdp` apply live).
   - Canonical schema counts in `internal/config/schema.go` are reconciled to **39 total TOML keys / 33 active** (incorporating `execution_mode` along with `tool_profile`, `allow_machine_route`, and `allow_browser_cdp`; subsequently **40 total / 34 active**). The 6 legacy desktop keys (`desktop_display`, `desktop_resolution`, `cua_image_mode`, `cua_jpeg_quality`, `cua_max_image_width`, `cua_socket_path`) MUST be hidden in Control Center Settings whenever `disable_desktop = true` or `execution_mode = "sandbox"` (unless customized/overridden).
4. **Workspace-root path confinement in sandbox mode**:
   - In `"sandbox"` mode, all file, patch, search, semantic, job `cwd`, and browser screenshot operations (`file_*`, `apply_patch`, `multi_edit`, `semantic_nav`, `job_start`, `browser_cdp` screenshot output) MUST confine paths to `workspace_root` via `hostpath.Resolve(root, raw, allowHost=false)`, rejecting `..` escapes and external paths.
   - In `"host"` mode, `hostpath.Resolve(root, raw, allowHost=true)` permits unconfined host paths while continuing to protect `.harness/` private state.
5. **Desktop/CUA hard-disabled in sandbox mode; `browser_cdp` is the sole browser path (`RFC-0005`)**:
   - In `"sandbox"` mode, desktop/CUA (`desktop_manage`, `cua_*`, Xvfb/WM/AT-SPI2 startup) MUST be hard-disabled regardless of `disable_desktop = false`. Desktop operations MUST be pruned from the catalog, rejected with an explicit error if invoked, and reported as `disabled_in_sandbox` in Control Center telemetry.
   - `browser_cdp` (`RFC-0005`: Chromium CDP, LibreWolf/Firefox WebDriver BiDi, and loopback WebExtension Bridge) is the sole browser automation path in `"sandbox"` mode (gated by `allow_browser_cdp`, loopback-only, with workspace-confined screenshot paths).
6. **Explicit policy for sibling subsystems**:
   - **`piext` (`RFC-0004`)**: Allowed in `"sandbox"` mode (when `enable_pi_extensions = true`) as an unsandboxed host Node/Bun sidecar communicating over authenticated loopback JSON-RPC. `piext` MUST report honest `sandboxed: false` telemetry in its status output rather than misrepresenting sidecar isolation.
   - **`codemode`**: Host-only. Because `codemode` executes host `node`/`python3` directly against an ephemeral loopback RPC bridge, it MUST reject calls in `"sandbox"` mode with an explicit error (`requires execution_mode = "host"`).
   - **`machine_route`**: Fail-closed (`allow_machine_route = false` by default). Enabling `allow_machine_route = true` is an explicit host-trust opt-in because `local` and `ssh` transports execute outside the Bubblewrap sandbox.
7. **Compact 6-tool MCP surface preserved (`RFC-0002`)**:
   - The 6 top-level MCP tools (`describe`, `inspect`, `act`, `batch_read`, `batch`, `code_run`) remain unchanged. Operation descriptions and `/healthz` accurately report the active `execution_mode`.

## Forbidden Regressions

- Hot-reloading or changing `execution_mode` in-place without a process restart.
- Allowing outside-workspace paths in file, patch, semantic, job `cwd`, or screenshot operations while `execution_mode = "sandbox"`.
- Starting Xvfb/CUA or exposing `desktop_manage` in `"sandbox"` mode even when `disable_desktop = false`.
- Reporting `piext` sidecars as `sandboxed: true` or silently permitting `codemode` execution in `"sandbox"` mode.
- Weakening `RFC-0001` invariants #2–#5 (`.harness/private` permissions, read-only CLI, default secret masking, loopback-only discipline).

## Verification Contracts

- `test/compute`: Bubblewrap filesystem confinement, `.harness`/`.git`/`.wt` masking, seccomp `AF_UNIX`/`io_uring` denial, `allow_network`/`allow_gpu`/`allow_git` enforcement, `SetPolicy` rejecting live `execution_mode` mutation, and workspace-root confinement in sandbox mode vs unconfined paths in host mode.
- `test/jobs`: `bwrap --json-status-fd` startup/exit tracking, PID namespace signaling, `ReleaseCommandFiles` cleanup in sandbox mode; host `.exit` receipts and `SetHostMode(false)` outside-workspace `cwd` rejection.
- `test/config` & `test/dashboard`: default `execution_mode = "sandbox"`, 39 total / 33 active canonical schema keys (currently 40 total / 34 active), `LiveReloadable: false` / `PendingRestart` handling, and hiding legacy desktop keys in sandbox mode.
- `test/harness`, `test/dispatch`, & `test/piext`: desktop/CUA hard-disabled in sandbox mode, `browser_cdp` operational when `allow_browser_cdp = true`, `codemode` rejected in sandbox mode, `piext` reporting `sandboxed: false`, and `ReloadConfig` preserving running `execution_mode`.
