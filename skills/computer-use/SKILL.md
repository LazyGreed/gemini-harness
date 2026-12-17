---
name: computer-use
description: Verify browser and isolated desktop behavior using browser_cdp (sandbox default) or Cua accessibility snapshots (host mode) with archived evidence.
---

# Computer use

## Execution mode & tool selection (RFC-0008)

Use `describe` to check the current operation schemas. In compact mode use `inspect` for reads and `act` for mutations.

- **Default `execution_mode = "sandbox"` (RFC-0008):** `desktop_manage` and `cua_*` are hard-disabled. Use **`browser_cdp`** (`allow_browser_cdp = true`) as the sole browser automation path (Chromium CDP, LibreWolf/Firefox WebDriver BiDi, or WebExtension Bridge).
- **Explicit `execution_mode = "host"` (`disable_desktop = false`):** Enables isolated Linux desktop automation via `desktop_manage` and `cua_*` (Xvfb + EWMH WM + AT-SPI2). Call `desktop_manage` with `action = "status"` first and ask the operator to resolve missing desktop dependencies.

## Browser automation (`browser_cdp`)

1. Prefer semantic inspection first: use `accessibility_snapshot`, `dom_snapshot`, or `capture_dom_snapshot`/`dom_diff` before taking raw screenshots.
2. Core interaction actions: `navigate`, `click`, `type`, `hover`, `double_click`, `right_click`, `drag_and_drop`, `scroll`, `press_key`, `hotkey`, `go_back`, `go_forward`, `wait`, `resize`, and `run_steps` (bounded multi-step batches).
3. Target elements by CSS `selector` first. Fall back to coordinates (`x`, `y`, `end_x`, `end_y` with `coord_space = "normalized"` for `0–1000` viewport-scaled coordinates or `"pixel"`) only when no stable semantic or CSS target exists (for example canvas or WebGL widgets).
4. Pass `observe: true` (or `include_screenshot: true`) on mutating actions to capture updated page state in the same round-trip, and pass optional `intent` to record the step's purpose in audit logs.

## Isolated desktop (`desktop_manage` / `cua_*`, host mode only)

1. Open a self-contained `data:` page or an operator-provided fixture at `http://127.0.0.1:8766/` inside the isolated browser. The operator stages files in `.harness/private/desktop-fixtures/`. External egress, `cua_browser_set_input_files`, and `cua_browser_download` are unavailable.
2. Capture the accessibility tree or browser state and act on a semantic token from that snapshot. Use coordinates only when no semantic target is available. Pass optional `intent` on `cua_*` calls to record step intent in audit and desktop evidence logs.
3. Take a fresh snapshot after acting and report the observed change.

## Record evidence

For a desktop screenshot, save the evidence ID, path, and digest. Use `desktop_manage` with `action = "list_evidence"` to list captures. To attach a screenshot to a V2 verdict, pass the existing harness `task_id` when capturing and use its returned `screenshot_evidence_id` in `gui_evidence_ids_csv` for that task. Record whether the client rendered the image separately from the semantic result.
