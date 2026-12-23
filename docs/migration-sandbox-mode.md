# Gemini Harness v0.4.x Release & Migration Guide

## Breaking Change: Default `execution_mode` Changed to `"sandbox"` (RFC-0008)

Starting in **v0.4.3** (`4c69ae1`, `166fc36`, `a553c8a`) — and continuing as the default in **v0.5.0** — `config.Default()` and `ExecutionMode.Normalize()` default `execution_mode` to **`"sandbox"`** (Bubblewrap `bwrap` + seccomp BPF) instead of `"host"`.

### What Breaks Without Action

1. **Hosts without Bubblewrap (`bwrap`) or unprivileged user namespaces** (for example minimal containers, hardened kernels with `kernel.unprivileged_userns_clone=0`, or AppArmor-restricted userns environments) will fail sandboxed `shell_exec`, `code_run`, `test_run`, and `job_start` invocations.
2. **Capabilities hard-disabled in `"sandbox"` mode:**
   - `desktop_manage` and all `cua_*` operations are pruned from the catalog and rejected even if `disable_desktop = false`. (`browser_cdp` remains available when `allow_browser_cdp = true`.)
   - `codemode` is rejected unless `execution_mode = "host"` is configured.
3. **Workspace-root path confinement:** File, patch, `semantic_nav`, `pi_extensions(compat)`, and job `cwd` operations reject paths outside `workspace_root` (including symlinks resolving outside `workspace_root`).

### How to Restore Previous Host Behavior

Explicitly opt into unconfined host execution in `<workspace>/.harness/config.toml`:

```toml
execution_mode = "host"
```

Or via environment variable:

```sh
export GEMINI_HARNESS_EXECUTION_MODE=host
```

Then **restart** `gemini-harness serve` (or `systemctl --user restart gemini-harness.service`). `execution_mode` is restart-only and is never hot-reloaded by `config_reload` or `SIGHUP`.

### Verifying Your Mode

Run `gemini-harness doctor --no-desktop` or inspect the Control Center Overview/Settings tabs (`http://127.0.0.1:8766`) to confirm the active `execution_mode`.
