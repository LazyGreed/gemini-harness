const DEFAULT_WS_URL = "ws://127.0.0.1:8766/ws/browser-bridge";
const EXT_VERSION = "0.3.2";

let ws = null;
let reconnectTimer = null;
let reconnectDelayMs = 1000;
let bridgeState = { connected: false, lastError: "", wsUrl: DEFAULT_WS_URL };

async function loadConfig() {
  const data = await browser.storage.local.get(["wsUrl", "token"]);
  return {
    wsUrl: (data.wsUrl || DEFAULT_WS_URL).trim(),
    token: (data.token || "").trim(),
  };
}

function isLoopbackWsUrl(raw) {
  try {
    const u = new URL(raw);
    if (u.protocol !== "ws:" && u.protocol !== "wss:") return false;
    const host = (u.hostname || "").toLowerCase();
    return host === "127.0.0.1" || host === "localhost" || host === "::1" || host === "[::1]";
  } catch (_) {
    return false;
  }
}

function updateBadge(connected) {
  try {
    browser.browserAction.setBadgeText({ text: connected ? "ON" : "" });
    browser.browserAction.setBadgeBackgroundColor({ color: connected ? "#22c55e" : "#ef4444" });
  } catch (_) {}
}

function scheduleReconnect() {
  if (reconnectTimer) return;
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    connect();
  }, reconnectDelayMs);
  reconnectDelayMs = Math.min(reconnectDelayMs * 1.5, 10000);
}

async function resolveTabId(params) {
  if (params && params.target_id !== undefined && params.target_id !== "") {
    const num = Number(params.target_id);
    if (!Number.isNaN(num) && num > 0) return num;
  }
  const active = await browser.tabs.query({ active: true, currentWindow: true });
  if (active.length > 0) return active[0].id;
  const all = await browser.tabs.query({});
  if (all.length > 0) return all[0].id;
  throw new Error("no open browser tabs");
}

async function execInTab(tabId, code) {
  const results = await browser.tabs.executeScript(tabId, { code });
  return results && results.length > 0 ? results[0] : null;
}

function buildCoordResolverJS(x, y, coordSpace) {
  const rawX = Number(x);
  const rawY = Number(y);
  if (!Number.isFinite(rawX) || !Number.isFinite(rawY)) {
    throw new Error("x and y coordinates must be finite numbers");
  }
  const space = String(coordSpace || "").trim().toLowerCase();
  const clampedX = space === "normalized" ? Math.max(0, Math.min(1000, rawX)) : rawX;
  const clampedY = space === "normalized" ? Math.max(0, Math.min(1000, rawY)) : rawY;
  return `(() => {
    const vw = window.innerWidth || document.documentElement.clientWidth || 1280;
    const vh = window.innerHeight || document.documentElement.clientHeight || 720;
    const rawX = ${clampedX};
    const rawY = ${clampedY};
    const space = ${JSON.stringify(space)};
    const px = space === "normalized" ? (rawX / 1000) * vw : rawX;
    const py = space === "normalized" ? (rawY / 1000) * vh : rawY;
    return { x: px, y: py };
  })()`;
}

function buildInsertTextJS(text) {
  return `((el, text) => {
    if ("value" in el && typeof el.value === "string") {
      const val = el.value;
      let start = val.length;
      let end = val.length;
      let hasSelection = false;
      try {
        if (typeof el.selectionStart === "number" && typeof el.selectionEnd === "number") {
          start = el.selectionStart;
          end = el.selectionEnd;
          hasSelection = true;
        }
      } catch (_) {}
      el.value = val.slice(0, start) + text + val.slice(end);
      if (hasSelection && typeof el.setSelectionRange === "function") {
        const caret = start + text.length;
        try {
          el.setSelectionRange(caret, caret);
        } catch (_) {}
      }
    } else if (el.isContentEditable) {
      const selection = typeof window.getSelection === "function" ? window.getSelection() : null;
      if (selection && selection.rangeCount > 0) {
        const range = selection.getRangeAt(0);
        if (el.contains(range.commonAncestorContainer)) {
          range.deleteContents();
          const node = document.createTextNode(text);
          range.insertNode(node);
          range.setStartAfter(node);
          range.collapse(true);
          selection.removeAllRanges();
          selection.addRange(range);
        } else {
          const node = document.createTextNode(text);
          el.appendChild(node);
          const rangeEnd = document.createRange();
          rangeEnd.setStartAfter(node);
          rangeEnd.collapse(true);
          selection.removeAllRanges();
          selection.addRange(rangeEnd);
        }
      } else {
        el.textContent = (el.textContent || "") + text;
      }
    } else {
      el.textContent = (el.textContent || "") + text;
    }
    el.dispatchEvent(new Event("input", { bubbles: true }));
    el.dispatchEvent(new Event("change", { bubbles: true }));
  })(el, ${JSON.stringify(text)})`;
}

function hasCoords(params) {
  return params && params.x !== undefined && params.x !== null && params.y !== undefined && params.y !== null;
}

async function handleRPC(method, params) {
  params = params || {};
  switch (method) {
    case "targets": {
      const tabs = await browser.tabs.query({});
      const targets = tabs.map((t) => ({
        id: String(t.id),
        type: "page",
        title: t.title || "",
        url: t.url || "",
        active: Boolean(t.active),
        window_id: t.windowId,
      }));
      return { targets, count: targets.length };
    }
    case "navigate": {
      const url = String(params.url || "").trim();
      if (!url) throw new Error("url is required");
      if (url !== "about:blank") {
        let parsed;
        try {
          parsed = new URL(url);
        } catch {
          throw new Error("invalid navigate url");
        }
        if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
          throw new Error(`disallowed navigate scheme: ${parsed.protocol}`);
        }
      }
      if (params.new_tab) {
        const tab = await browser.tabs.create({ url, active: true });
        return { target_id: String(tab.id), url };
      }
      const tabId = await resolveTabId(params);
      await browser.tabs.update(tabId, { url });
      return { target_id: String(tabId), url };
    }
    case "go_back": {
      const tabId = await resolveTabId(params);
      if (browser.tabs.goBack) {
        await browser.tabs.goBack(tabId);
      } else {
        await execInTab(tabId, `(() => { window.history.back(); return true; })()`);
      }
      return { target_id: String(tabId), navigated: "back" };
    }
    case "go_forward": {
      const tabId = await resolveTabId(params);
      if (browser.tabs.goForward) {
        await browser.tabs.goForward(tabId);
      } else {
        await execInTab(tabId, `(() => { window.history.forward(); return true; })()`);
      }
      return { target_id: String(tabId), navigated: "forward" };
    }
    case "close_tab": {
      const tabId = await resolveTabId(params);
      await browser.tabs.remove(tabId);
      return { target_id: String(tabId), closed: true };
    }
    case "eval": {
      const expr = String(params.expression || params.script || "").trim();
      if (!expr) throw new Error("expression is required");
      const tabId = await resolveTabId(params);
      const wrapped = `(() => { try { return { ok: true, value: (${expr}) }; } catch (e) { return { ok: false, error: String(e) }; } })()`;
      const res = await execInTab(tabId, wrapped);
      if (res && res.ok === false) throw new Error(res.error || "eval failed");
      return { target_id: String(tabId), value: res ? res.value : null };
    }
    case "dom_snapshot": {
      const tabId = await resolveTabId(params);
      const sel = String(params.selector || "").trim();
      const rawMax = Number(params.max_chars);
      const maxChars = Number.isFinite(rawMax) && rawMax > 0
        ? Math.min(32000, Math.max(500, Math.trunc(rawMax)))
        : 8000;
      const code = `(() => {
        const clip = (s, n) => String(s == null ? '' : s).replace(/\\s+/g, ' ').trim().slice(0, n);
        const sel = ${JSON.stringify(sel)};
        const title = String(document.title || '');
        const url = String((typeof location !== 'undefined' && location && location.href) ? location.href : '');
        const root = sel ? document.querySelector(sel) : document;
        if (!root) {
          return { title, url, text: '', controls: [], headings: [], links: [] };
        }
        const headings = [...root.querySelectorAll('h1,h2,h3')].slice(0, 20).map(e => ({
          tag: String(e.tagName || ''),
          text: clip(e.innerText || e.textContent, 120)
        }));
        const links = [...root.querySelectorAll('a[href]')].slice(0, 30).map(e => ({
          text: clip(e.innerText || e.textContent, 80),
          href: String(e.getAttribute('href') || '')
        }));
        const controls = [...root.querySelectorAll('button,input,select,textarea')].slice(0, 30).map(e => ({
          tag: String(e.tagName || ''),
          type: String(e.type || ''),
          name: String(e.name || ''),
          id: String(e.id || ''),
          text: clip(e.innerText || e.textContent || e.placeholder || e.value, 80)
        }));
        const textRoot = sel ? root : (document.body || document.documentElement);
        const text = clip(textRoot ? (textRoot.innerText || textRoot.textContent) : '', ${maxChars});
        return { title, url, text, controls, headings, links };
      })()`;
      const raw = await execInTab(tabId, code);
      const snapshot = {
        title: raw && typeof raw.title === "string" ? raw.title : "",
        url: raw && typeof raw.url === "string" ? raw.url : "",
        text: raw && typeof raw.text === "string" ? raw.text : "",
        controls: raw && Array.isArray(raw.controls) ? raw.controls : [],
        headings: raw && Array.isArray(raw.headings) ? raw.headings : [],
        links: raw && Array.isArray(raw.links) ? raw.links : [],
      };
      return { target_id: String(tabId), snapshot };
    }
    case "accessibility_snapshot": {
      const tabId = await resolveTabId(params);
      const code = `(() => {
        const els = Array.from(document.querySelectorAll('a,button,input,select,textarea,[role],[tabindex],[contenteditable="true"]'));
        return els.slice(0, 150).map((el, i) => {
          const r = el.getBoundingClientRect();
          const name = (el.getAttribute('aria-label') || el.innerText || el.value || el.placeholder || el.title || '').trim().slice(0, 120);
          return {
            index: i,
            tag: el.tagName.toLowerCase(),
            role: el.getAttribute('role') || el.tagName.toLowerCase(),
            name,
            id: el.id || '',
            href: el.getAttribute('href') || '',
            visible: r.width > 0 && r.height > 0
          };
        });
      })()`;
      const nodes = await execInTab(tabId, code);
      return { target_id: String(tabId), nodes: nodes || [] };
    }
    case "click": {
      const sel = String(params.selector || "").trim();
      const tabId = await resolveTabId(params);
      if (sel) {
        const code = `(() => { const el = document.querySelector(${JSON.stringify(sel)}); if (!el) return { err: "selector not found" }; el.scrollIntoView({block:"center"}); el.click(); return { ok: true, tag: el.tagName }; })()`;
        const res = await execInTab(tabId, code);
        if (res && res.err) throw new Error(res.err + ": " + sel);
        return { target_id: String(tabId), selector: sel };
      }
      if (!hasCoords(params)) throw new Error("selector or x/y coordinates are required");
      const code = `(() => {
        const pt = ${buildCoordResolverJS(params.x, params.y, params.coord_space)};
        const el = document.elementFromPoint(pt.x, pt.y);
        if (!el) return { err: "no element at coordinates" };
        for (const type of ["pointerdown", "mousedown", "pointerup", "mouseup", "click"]) {
          el.dispatchEvent(new MouseEvent(type, { bubbles: true, cancelable: true, clientX: pt.x, clientY: pt.y, button: 0 }));
        }
        return { ok: true, x: pt.x, y: pt.y, tag: el.tagName };
      })()`;
      const res = await execInTab(tabId, code);
      if (res && res.err) throw new Error(res.err);
      return { target_id: String(tabId), x: res.x, y: res.y, tag: res.tag };
    }
    case "double_click": {
      const sel = String(params.selector || "").trim();
      const tabId = await resolveTabId(params);
      const code = sel
        ? `(() => {
            const el = document.querySelector(${JSON.stringify(sel)});
            if (!el) return { err: "selector not found" };
            el.scrollIntoView({block:"center"});
            const r = el.getBoundingClientRect();
            const x = r.left + r.width / 2, y = r.top + r.height / 2;
            for (const type of ["mousedown", "mouseup", "click", "mousedown", "mouseup", "click", "dblclick"]) {
              el.dispatchEvent(new MouseEvent(type, { bubbles: true, cancelable: true, clientX: x, clientY: y, detail: type === "dblclick" ? 2 : 1, button: 0 }));
            }
            return { ok: true, x, y, tag: el.tagName };
          })()`
        : !hasCoords(params)
          ? (() => { throw new Error("selector or x/y coordinates are required"); })()
          : `(() => {
              const pt = ${buildCoordResolverJS(params.x, params.y, params.coord_space)};
              const el = document.elementFromPoint(pt.x, pt.y);
              if (!el) return { err: "no element at coordinates" };
              for (const type of ["mousedown", "mouseup", "click", "mousedown", "mouseup", "click", "dblclick"]) {
                el.dispatchEvent(new MouseEvent(type, { bubbles: true, cancelable: true, clientX: pt.x, clientY: pt.y, detail: type === "dblclick" ? 2 : 1, button: 0 }));
              }
              return { ok: true, x: pt.x, y: pt.y, tag: el.tagName };
            })()`;
      const res = await execInTab(tabId, code);
      if (res && res.err) throw new Error(res.err);
      return { target_id: String(tabId), x: res.x, y: res.y, tag: res.tag };
    }
    case "right_click": {
      const sel = String(params.selector || "").trim();
      const tabId = await resolveTabId(params);
      const code = sel
        ? `(() => {
            const el = document.querySelector(${JSON.stringify(sel)});
            if (!el) return { err: "selector not found" };
            el.scrollIntoView({block:"center"});
            const r = el.getBoundingClientRect();
            const x = r.left + r.width / 2, y = r.top + r.height / 2;
            for (const type of ["mousedown", "mouseup", "contextmenu"]) {
              el.dispatchEvent(new MouseEvent(type, { bubbles: true, cancelable: true, clientX: x, clientY: y, button: 2, buttons: 2 }));
            }
            return { ok: true, x, y, tag: el.tagName };
          })()`
        : !hasCoords(params)
          ? (() => { throw new Error("selector or x/y coordinates are required"); })()
          : `(() => {
              const pt = ${buildCoordResolverJS(params.x, params.y, params.coord_space)};
              const el = document.elementFromPoint(pt.x, pt.y);
              if (!el) return { err: "no element at coordinates" };
              for (const type of ["mousedown", "mouseup", "contextmenu"]) {
                el.dispatchEvent(new MouseEvent(type, { bubbles: true, cancelable: true, clientX: pt.x, clientY: pt.y, button: 2, buttons: 2 }));
              }
              return { ok: true, x: pt.x, y: pt.y, tag: el.tagName };
            })()`;
      const res = await execInTab(tabId, code);
      if (res && res.err) throw new Error(res.err);
      return { target_id: String(tabId), x: res.x, y: res.y, tag: res.tag };
    }
    case "hover": {
      const sel = String(params.selector || "").trim();
      const tabId = await resolveTabId(params);
      const code = sel
        ? `(() => {
            const el = document.querySelector(${JSON.stringify(sel)});
            if (!el) return { err: "selector not found" };
            el.scrollIntoView({block:"center"});
            const r = el.getBoundingClientRect();
            const x = r.left + r.width / 2, y = r.top + r.height / 2;
            for (const type of ["pointerover", "mouseover", "mouseenter", "mousemove"]) {
              el.dispatchEvent(new MouseEvent(type, { bubbles: type !== "mouseenter", cancelable: true, clientX: x, clientY: y }));
            }
            return { ok: true, x, y, tag: el.tagName };
          })()`
        : !hasCoords(params)
          ? (() => { throw new Error("selector or x/y coordinates are required"); })()
          : `(() => {
              const pt = ${buildCoordResolverJS(params.x, params.y, params.coord_space)};
              const el = document.elementFromPoint(pt.x, pt.y);
              if (!el) return { err: "no element at coordinates" };
              for (const type of ["pointerover", "mouseover", "mouseenter", "mousemove"]) {
                el.dispatchEvent(new MouseEvent(type, { bubbles: type !== "mouseenter", cancelable: true, clientX: pt.x, clientY: pt.y }));
              }
              return { ok: true, x: pt.x, y: pt.y, tag: el.tagName };
            })()`;
      const res = await execInTab(tabId, code);
      if (res && res.err) throw new Error(res.err);
      return { target_id: String(tabId), x: res.x, y: res.y, tag: res.tag };
    }
    case "drag_and_drop": {
      if (!hasCoords(params) || params.end_x === undefined || params.end_y === undefined) {
        throw new Error("x, y, end_x, and end_y are required for drag_and_drop");
      }
      const tabId = await resolveTabId(params);
      const code = `(() => {
        const start = ${buildCoordResolverJS(params.x, params.y, params.coord_space)};
        const end = ${buildCoordResolverJS(params.end_x, params.end_y, params.coord_space)};
        const src = document.elementFromPoint(start.x, start.y) || document.body;
        const dst = document.elementFromPoint(end.x, end.y) || document.body;
        src.dispatchEvent(new MouseEvent("mousedown", { bubbles: true, cancelable: true, clientX: start.x, clientY: start.y, button: 0, buttons: 1 }));
        document.dispatchEvent(new MouseEvent("mousemove", { bubbles: true, cancelable: true, clientX: end.x, clientY: end.y, button: 0, buttons: 1 }));
        dst.dispatchEvent(new MouseEvent("mouseup", { bubbles: true, cancelable: true, clientX: end.x, clientY: end.y, button: 0, buttons: 0 }));
        return { ok: true, x: start.x, y: start.y, end_x: end.x, end_y: end.y };
      })()`;
      const res = await execInTab(tabId, code);
      return { target_id: String(tabId), ...res };
    }
    case "scroll": {
      const tabId = await resolveTabId(params);
      const sel = String(params.selector || "").trim();
      const dx = Number(params.delta_x || 0);
      const dy = Number(params.delta_y || 0);
      const code = `(() => {
        const sel = ${JSON.stringify(sel)};
        const dx = ${Number.isFinite(dx) ? dx : 0};
        const dy = ${Number.isFinite(dy) ? dy : 0};
        if (sel) {
          const el = document.querySelector(sel);
          if (!el) return { err: "selector not found" };
          el.scrollBy(dx, dy);
          return { ok: true, scroll_x: el.scrollLeft, scroll_y: el.scrollTop };
        }
        window.scrollBy(dx, dy);
        return { ok: true, scroll_x: window.scrollX, scroll_y: window.scrollY };
      })()`;
      const res = await execInTab(tabId, code);
      if (res && res.err) throw new Error(res.err);
      return { target_id: String(tabId), delta_x: dx, delta_y: dy, scroll_x: res.scroll_x, scroll_y: res.scroll_y };
    }
    case "press_key": {
      const key = String(params.key || "").trim();
      if (!key) throw new Error("key is required");
      const tabId = await resolveTabId(params);
      const code = `(() => {
        const target = document.activeElement || document.body || document.documentElement;
        const init = { key: ${JSON.stringify(key)}, bubbles: true, cancelable: true };
        target.dispatchEvent(new KeyboardEvent("keydown", init));
        target.dispatchEvent(new KeyboardEvent("keypress", init));
        target.dispatchEvent(new KeyboardEvent("keyup", init));
        return { ok: true };
      })()`;
      await execInTab(tabId, code);
      return { target_id: String(tabId), key };
    }
    case "hotkey": {
      const keys = Array.isArray(params.keys) ? params.keys.map((k) => String(k || "").trim()).filter(Boolean) : [];
      if (keys.length === 0) throw new Error("keys is required");
      const tabId = await resolveTabId(params);
      const code = `(() => {
        const keys = ${JSON.stringify(keys)};
        const target = document.activeElement || document.body || document.documentElement;
        const mods = { ctrlKey: false, altKey: false, shiftKey: false, metaKey: false };
        let mainKey = keys[keys.length - 1];
        for (const k of keys) {
          const low = k.toLowerCase();
          if (low === "control" || low === "ctrl") mods.ctrlKey = true;
          else if (low === "alt" || low === "option") mods.altKey = true;
          else if (low === "shift") mods.shiftKey = true;
          else if (low === "meta" || low === "command" || low === "cmd" || low === "super") mods.metaKey = true;
          else mainKey = k;
        }
        const init = { key: mainKey, bubbles: true, cancelable: true, ...mods };
        target.dispatchEvent(new KeyboardEvent("keydown", init));
        target.dispatchEvent(new KeyboardEvent("keyup", init));
        return { ok: true };
      })()`;
      await execInTab(tabId, code);
      return { target_id: String(tabId), keys };
    }
    case "type": {
      const sel = String(params.selector || "").trim();
      const text = String(params.text || "");
      const tabId = await resolveTabId(params);
      const insertJS = buildInsertTextJS(text);
      if (sel) {
        const code = `(() => {
          const el = document.querySelector(${JSON.stringify(sel)});
          if (!el) return { err: "selector not found" };
          el.focus();
          ${insertJS};
          return { ok: true };
        })()`;
        const res = await execInTab(tabId, code);
        if (res && res.err) throw new Error(res.err + ": " + sel);
        return { target_id: String(tabId), selector: sel };
      }
      const code = hasCoords(params)
        ? `(() => {
            const pt = ${buildCoordResolverJS(params.x, params.y, params.coord_space)};
            const el = document.elementFromPoint(pt.x, pt.y);
            if (!el) return { err: "no element at coordinates" };
            el.focus();
            ${insertJS};
            return { ok: true, x: pt.x, y: pt.y };
          })()`
        : `(() => {
            const el = document.activeElement;
            if (!el) return { err: "no active element" };
            ${insertJS};
            return { ok: true };
          })()`;
      const res = await execInTab(tabId, code);
      if (res && res.err) throw new Error(res.err);
      return { target_id: String(tabId), typed: true };
    }
    case "screenshot": {
      const tabId = await resolveTabId(params);
      const tab = await browser.tabs.get(tabId);
      if (!tab.active) {
        if (params.activate === true) {
          await browser.tabs.update(tabId, { active: true });
        } else {
          throw new Error(`tab ${tabId} is not active; pass activate=true to focus before screenshot`);
        }
      }
      const dataUrl = await browser.tabs.captureVisibleTab(tab.windowId, { format: "png" });
      return { target_id: String(tabId), data_url: dataUrl };
    }
    case "console":
    case "console_errors": {
      const tabId = await resolveTabId(params);
      const events = (await execInTab(tabId, `window.__geminiHarnessConsoleEvents || []`)) || [];
      const filtered = method === "console_errors"
        ? events.filter((e) => e.level === "error" || e.level === "warn")
        : events;
      return { target_id: String(tabId), events: filtered, count: filtered.length };
    }
    default:
      throw new Error(`unsupported bridge method: ${method}`);
  }
}

async function connect() {
  if (ws) {
    const prev = ws;
    ws = null;
    prev.onopen = null;
    prev.onmessage = null;
    prev.onerror = null;
    prev.onclose = null;
    try { prev.close(); } catch (_) {}
  }
  const cfg = await loadConfig();
  bridgeState.wsUrl = cfg.wsUrl;
  if (!isLoopbackWsUrl(cfg.wsUrl)) {
    bridgeState.connected = false;
    bridgeState.lastError = "Refusing non-loopback wsUrl (must use 127.0.0.1, localhost, or [::1])";
    updateBadge(false);
    return;
  }
  if (!cfg.token) {
    bridgeState.connected = false;
    bridgeState.lastError = "Set token from .harness/private/browser-bridge.token in popup";
    updateBadge(false);
    return;
  }
  const sep = cfg.wsUrl.includes("?") ? "&" : "?";
  const url = `${cfg.wsUrl}${sep}token=${encodeURIComponent(cfg.token)}`;
  let sock;
  try {
    sock = new WebSocket(url);
    ws = sock;
  } catch (err) {
    bridgeState.connected = false;
    bridgeState.lastError = String(err);
    updateBadge(false);
    scheduleReconnect();
    return;
  }

  sock.onopen = async () => {
    if (ws !== sock) return;
    reconnectDelayMs = 1000;
    bridgeState.connected = true;
    bridgeState.lastError = "";
    updateBadge(true);
    let browserName = "LibreWolf/Firefox";
    let browserVersion = "";
    try {
      if (browser.runtime.getBrowserInfo) {
        const info = await browser.runtime.getBrowserInfo();
        browserName = info.name || browserName;
        browserVersion = info.version || "";
      }
    } catch (_) {}
    if (ws !== sock || sock.readyState !== WebSocket.OPEN) return;
    sock.send(JSON.stringify({
      type: "hello",
      browser: browserName,
      version: browserVersion,
      extension_version: EXT_VERSION,
    }));
  };

  sock.onmessage = async (ev) => {
    if (ws !== sock) return;
    let msg;
    try { msg = JSON.parse(ev.data); } catch (_) { return; }
    if (!msg || !msg.id || !msg.method) return;
    try {
      const result = await handleRPC(msg.method, msg.params);
      if (ws !== sock || sock.readyState !== WebSocket.OPEN) return;
      sock.send(JSON.stringify({ id: msg.id, result }));
    } catch (err) {
      if (ws !== sock || sock.readyState !== WebSocket.OPEN) return;
      sock.send(JSON.stringify({ id: msg.id, error: String(err && err.message ? err.message : err) }));
    }
  };

  sock.onerror = () => {
    if (ws !== sock) return;
    bridgeState.lastError = "WebSocket connection failed (check harness dashboard port & token)";
  };

  sock.onclose = () => {
    if (ws !== sock) return;
    bridgeState.connected = false;
    updateBadge(false);
    ws = null;
    scheduleReconnect();
  };
}

browser.runtime.onMessage.addListener((msg) => {
  if (msg && msg.type === "get_state") {
    return Promise.resolve(bridgeState);
  }
  if (msg && msg.type === "reconnect") {
    reconnectDelayMs = 1000;
    return connect().then(() => bridgeState);
  }
});

connect();
