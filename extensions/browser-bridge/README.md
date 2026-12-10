# Gemini Harness Browser Bridge (LibreWolf / Firefox)

Controls your **already-running** LibreWolf or Firefox tabs (DOM, JS eval, clicks, typing, screenshots, console logs) over loopback WebSocket without relaunching with debug flags.

## Quick Setup in LibreWolf / Firefox
1. Open `about:debugging#/runtime/this-firefox`
2. Click **Load Temporary Add-on…** and select `extensions/browser-bridge/manifest.json`
3. Click the extension toolbar icon, paste the token from `<workspace>/.harness/private/browser-bridge.token`, and click **Save & Connect** (default URL: `ws://127.0.0.1:8766/ws/browser-bridge`)

## Alternative: WebDriver BiDi (Headless or Relaunched LibreWolf)
- Launch directly via `browser_cdp(action="launch", browser="librewolf")` (auto-starts isolated LibreWolf with `--remote-debugging-port`), or
- Start LibreWolf with `librewolf --remote-debugging-port=9222` and `browser_cdp` will auto-detect WebDriver BiDi.
