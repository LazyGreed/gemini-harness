const DEFAULT_WS_URL = "ws://127.0.0.1:8766/ws/browser-bridge";
const EXT_VERSION = "0.3.1";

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
      if (params.new_tab) {
        const tab = await browser.tabs.create({ url, active: true });
        return { target_id: String(tab.id), url };
      }
      const tabId = await resolveTabId(params);
      await browser.tabs.update(tabId, { url });
      return { target_id: String(tabId), url };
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
      if (!sel) throw new Error("selector is required");
      const tabId = await resolveTabId(params);
      const code = `(() => { const el = document.querySelector(${JSON.stringify(sel)}); if (!el) return { err: "selector not found" }; el.scrollIntoView({block:"center"}); el.click(); return { ok: true }; })()`;
      const res = await execInTab(tabId, code);
      if (res && res.err) throw new Error(res.err + ": " + sel);
      return { target_id: String(tabId), selector: sel };
    }
    case "type": {
      const sel = String(params.selector || "").trim();
      const text = String(params.text || "");
      if (!sel) throw new Error("selector is required");
      const tabId = await resolveTabId(params);
      const code = `(() => {
        const el = document.querySelector(${JSON.stringify(sel)});
        if (!el) return { err: "selector not found" };
        el.focus();
        if ("value" in el) el.value = ${JSON.stringify(text)};
        else el.textContent = ${JSON.stringify(text)};
        el.dispatchEvent(new Event("input", { bubbles: true }));
        el.dispatchEvent(new Event("change", { bubbles: true }));
        return { ok: true };
      })()`;
      const res = await execInTab(tabId, code);
      if (res && res.err) throw new Error(res.err + ": " + sel);
      return { target_id: String(tabId), selector: sel };
    }
    case "screenshot": {
      const tabId = await resolveTabId(params);
      const tab = await browser.tabs.get(tabId);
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
    try { ws.close(); } catch (_) {}
    ws = null;
  }
  const cfg = await loadConfig();
  bridgeState.wsUrl = cfg.wsUrl;
  if (!cfg.token) {
    bridgeState.connected = false;
    bridgeState.lastError = "Set token from .harness/private/browser-bridge.token in popup";
    updateBadge(false);
    return;
  }
  const sep = cfg.wsUrl.includes("?") ? "&" : "?";
  const url = `${cfg.wsUrl}${sep}token=${encodeURIComponent(cfg.token)}`;
  try {
    ws = new WebSocket(url);
  } catch (err) {
    bridgeState.connected = false;
    bridgeState.lastError = String(err);
    updateBadge(false);
    scheduleReconnect();
    return;
  }

  ws.onopen = async () => {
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
    ws.send(JSON.stringify({
      type: "hello",
      browser: browserName,
      version: browserVersion,
      extension_version: EXT_VERSION,
    }));
  };

  ws.onmessage = async (ev) => {
    let msg;
    try { msg = JSON.parse(ev.data); } catch (_) { return; }
    if (!msg || !msg.id || !msg.method) return;
    try {
      const result = await handleRPC(msg.method, msg.params);
      ws.send(JSON.stringify({ id: msg.id, result }));
    } catch (err) {
      ws.send(JSON.stringify({ id: msg.id, error: String(err && err.message ? err.message : err) }));
    }
  };

  ws.onerror = () => {
    bridgeState.lastError = "WebSocket connection failed (check harness dashboard port & token)";
  };

  ws.onclose = () => {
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
