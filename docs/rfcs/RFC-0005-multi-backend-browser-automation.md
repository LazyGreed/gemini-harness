# RFC-0005: Multi-Backend Browser Automation

- **Status**: Accepted
- **Applies to**: `internal/cdp`, `internal/dashboard`, `extensions/browser-bridge`

## Summary

Browser automation is exposed through a single lean operation (`browser_cdp`) backed by three pure-Go, zero-dependency loopback transports so both Chromium and LibreWolf/Firefox (headless or already-running live sessions) work seamlessly.

## Non-Negotiable Invariants

1. **Three first-class loopback backends behind `browser_cdp`**:
   - **Chromium CDP**: Persistent per-target WebSocket sessions, per-project isolation (`project_id`), accessibility snapshot pruning, DOM diffing, responsive verification, and headless Chromium auto-launch.
   - **LibreWolf / Firefox WebDriver BiDi (`internal/cdp/bidi.go`)**: Pure-Go RFC 6455 WebSocket speaking W3C WebDriver BiDi (`/session`, `session.new`, `session.subscribe`, `browsingContext.*`, `script.evaluate`, `captureScreenshot`, `setViewport`, `log.entryAdded`, `network.*`). Supports auto-detection, unified `dom_snapshot`, and isolated `launch(browser="librewolf"|"firefox", headless=true|false)` with `MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=1`.
   - **WebExtension Bridge (`internal/cdp/bridge.go` + `extensions/browser-bridge/`)**: Loopback-only RFC 6455 WS server mounted at `/ws/browser-bridge` (+ `/api/browser-bridge` and `action="bridge_status"`) enabling live tab control of an already-running LibreWolf/Firefox session with zero relaunch flags.
2. **Auto-routing (`backend="auto"`) & explicit override (`backend="cdp"|"bidi"|"bridge"`)**:
   - Default `auto` mode prefers an active BiDi session or `/session` URL, then reachable CDP, then a connected WebExtension bridge, then BiDi auto-probe, and finally existing headless Chromium auto-launch.
3. **Bridge security boundary**:
   - `/ws/browser-bridge` MUST reject non-loopback peers, reject origins outside `moz-extension://`, `chrome-extension://`, and loopback `http://`, and require constant-time comparison against the per-workspace token stored at `.harness/private/browser-bridge.token` (`0600`).
4. **Zero-build extension & clean teardown**:
   - `extensions/browser-bridge/` MUST stay pure vanilla JS/HTML Manifest V2 with zero build step.
   - `close_project` and `Client.Close()` MUST terminate managed browser processes and delete temporary profiles with zero orphan processes.

## Forbidden Regressions

- Adding Selenium, Playwright, Puppeteer, or external WebSocket libraries as Go/runtime dependencies.
- Weakening `/ws/browser-bridge` token or origin validation.
- Leaving orphaned Chromium/LibreWolf processes after `close_project` or shutdown.

## Verification Contracts

- `test/cdp/bidi_and_bridge_test.go`: mock BiDi end-to-end, WebExtension bridge 401/403/101 + RPC auto-routing, live headless LibreWolf BiDi smoke test.
- `test/cdp`: existing CDP project isolation, AX pruning, DOM diff, responsive verify, idle reaper tests.
