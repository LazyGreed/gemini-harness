# RFC-0011: Wayland Display Backend & Desktop Build-Tag Quarantine

- **Status**: Proposed
- **Relates to**: `RFC-0008` (preserves hard-disabled desktop/CUA in `sandbox` mode), `RFC-0001` (loopback-only & `.harness/private/` `0600` invariants), Roadmap §2 (Desktop / CUA Build-Tag Quarantine)
- **Applies to**: `internal/desktop`, `internal/cli`, `internal/dispatch`, `internal/harness`

## Summary

`internal/desktop` currently couples desktop supervision, window management, and CUA automation to X11/Xvfb (`wm.go`, `supervisor.go`, `runtime.go`) and compiles into every headless release binary. This RFC proposes:

1. **Build-tag quarantine (`//go:build desktop`)** with a minimal `!desktop` stub so default headless builds exclude desktop/CUA code while an optional `gemini-harness-desktop` build retains full support (Roadmap §2).
2. **A `DisplayBackend` interface** inside `internal/desktop` separating the existing X11/Xvfb backend from a future Wayland adapter.
3. **A minimal, hardened Wayland adapter contract** restricted strictly to `execution_mode = "host"` opt-in sessions, using standard portals/wlroots capture and safe input injection without fragile XShape/`tkinter` overlays or unauthenticated HTTP listeners.

## Non-Negotiable Invariants

1. **Build-tag quarantine (`//go:build desktop` + `!desktop` stub)**:
   - All X11/Xvfb, Wayland, AT-SPI2, and `cua-driver` implementation files in `internal/desktop` MUST carry `//go:build desktop`.
   - A minimal `//go:build !desktop` stub file MUST preserve the exported package surface (`Manager`, `Config`, `SupervisorSpec`, `RunInternal`, `New`, `PickEphemeralLoopbackPort`, `NormalizeDoctorReport`, `BuildX11ClientSetup`) returning an explicit disabled error (`desktop support not compiled in; build with -tags desktop`) and `RunInternal` returning `(false, nil)`.
   - Zero new third-party Go dependencies and zero CGO (`go.mod` remains stdlib-only for `internal/desktop`).

2. **`DisplayBackend` separation inside `internal/desktop`**:
   - Define a compact `DisplayBackend` interface inside `internal/desktop` covering lifecycle and capability checks:
     - `Name() string` (`"x11"` or `"wayland"`)
     - `Available() error` (binary/session preflight without side effects)
     - `Start(ctx context.Context, spec SupervisorSpec) error`
     - `Stop(ctx context.Context) error`
     - `Env() []string`
     - `Status() map[string]any`
   - **Existing X11/Xvfb backend (`x11`):** Wraps the current `supervisor.go` + `wm.go` + `runtime.go` flow verbatim:
     - `Xvfb` launched with `-nolisten tcp`, `-auth <private Xauthority>`, `+extension XTEST`, `+extension RANDR`, `+extension COMPOSITE`, `-extension GLX`.
     - Core X11 EWMH client in `wm.go` (`runWM`) authenticating via `MIT-MAGIC-COOKIE-1` over `/tmp/.X11-unix/X<n>`.
     - Embedded `cua-driver serve --embedded --socket <sock> --pid-file <pid> --no-overlay --grant existing-profile`.
     - Isolated `dbus-daemon` and `at-spi-bus-launcher`, private staged driver copy (`StageDriver`, mode `0500`), and `controlName` (`go-desktop-ctl.sock`) gated by a 32-byte token compared via `subtle.ConstantTimeCompare`.
   - **Wayland backend (`wayland`):** Selected only when explicitly requested in `host` mode; never auto-starts in headless or `sandbox` sessions.

3. **Wayland adapter contract (host-mode opt-in only)**:
   - **Session detection:** Inspect `XDG_SESSION_TYPE` (must equal `"wayland"`) and `WAYLAND_DISPLAY` (non-empty socket name resolvable under `XDG_RUNTIME_DIR`). Fail closed with a clear diagnostic error when neither is present.
   - **Screen capture:** Primary path via `xdg-desktop-portal` `org.freedesktop.portal.ScreenCast` + PipeWire stream. On wlroots compositors without full portal ScreenCast support (e.g., Niri, Hyprland), allow a read-only `grim` CLI fallback scoped to single-shot frame capture.
   - **Input injection:** Primary path via `libei` (portal RemoteDesktop / Emulated Input). Where `libei` is unavailable, allow `ydotool` (pointer/key events via local daemon socket) and `wtype` (Wayland virtual keyboard).
   - **Clipboard & CJK paste safety:** Text/CJK paste MUST use daemon-safe `wl-copy` invocation with **explicitly closed `stdout` and `stderr` pipes** (`cmd.Stdout = nil`, `cmd.Stderr = nil` or `/dev/null` FDs) and bounded context timeout so the backgrounded Wayland clipboard offer holder cannot deadlock `os/exec` pipe reads.
   - **Explicit rejections:**
     - NO fragile XShape, `tkinter`, or transparent overlay windows (preserve `--no-overlay` discipline from `supervisor.go`).
     - NO unauthenticated HTTP listeners for capture, input, or clipboard control.

4. **`RFC-0008` & `RFC-0001` security boundary preservation**:
   - **Hard-disabled in `sandbox` mode:** In `execution_mode = "sandbox"`, both X11 and Wayland backends MUST remain hard-disabled regardless of `disable_desktop = false` (`RFC-0008` Invariant #5). Operations stay pruned from the catalog, rejected if invoked, and reported as `disabled_in_sandbox` in Control Center telemetry.
   - **Loopback & private Unix socket discipline:** Control IPC remains confined to `0600` Unix sockets under `.harness/private/` (subject to the `< 108`-byte Linux `sockaddr_un` limit enforced in `manager.go`). Ephemeral browser CDP ports stay bound to `127.0.0.1` and registered with `netguard.RegisterBlockedLoopbackPort` while running.
   - **Audit coverage:** Every desktop backend start, stop, capture, and input action MUST emit entries to `tool-audit.jsonl` (including `duration_ms`, `resp_bytes`, backend name, and error/denial status) without logging clipboard contents or control tokens.

## Forbidden Regressions

- Compiling `internal/desktop` X11/Xvfb/Wayland runtime code into default `!desktop` headless release binaries.
- Enabling Wayland or X11 desktop automation when `execution_mode = "sandbox"` or `disable_desktop = true`.
- Hanging `os/exec` on `wl-copy` by leaving `stdout`/`stderr` pipes open to the clipboard daemon child.
- Introducing XShape/`tkinter` overlays, unauthenticated HTTP endpoints, CGO dependencies, or third-party Go packages in `internal/desktop`.
- Weakening `MIT-MAGIC-COOKIE-1`, `subtle.ConstantTimeCompare` control-socket authentication, `.harness/private/` `0600` permissions, or `netguard` loopback port blocking.

## Verification Contracts

- **Headless build (`!desktop`):** `go build ./...` and `go test -race ./...` succeed without `-tags desktop`; stub `RunInternal` returns `(false, nil)` and `New` returns an explicit build-tag-disabled error.
- **Desktop build (`desktop`):** `go test -race -tags desktop ./test/desktop/...` preserves existing X11/Xvfb/supervisor/protocol/WM unit tests.
- **`DisplayBackend` & Wayland contract (table-driven, no live compositor required):**
  - Session detection matrix (`XDG_SESSION_TYPE` / `WAYLAND_DISPLAY` missing, X11, Wayland with missing socket, valid Wayland socket).
  - `wl-copy` helper verifies closed `stdout`/`stderr` descriptors and bounded timeout cancellation.
  - Capture/input backend fallback ordering (`xdg-desktop-portal`+PipeWire -> `grim`; `libei` -> `ydotool`/`wtype`).
- **`RFC-0008` enforcement:** Both X11 and Wayland backends are rejected in `execution_mode = "sandbox"` even when `disable_desktop = false`, and audit entries record backend name without leaking secrets or clipboard payloads.
