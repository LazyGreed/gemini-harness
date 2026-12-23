(() => {
  if (window.__geminiHarnessConsoleHooked) return;
  window.__geminiHarnessConsoleHooked = true;
  const maxEvents = 150;
  const events = [];
  window.__geminiHarnessConsoleEvents = events;

  const pushText = (level, text) => {
    events.push({
      at: new Date().toISOString(),
      level: String(level || "log"),
      text: String(text == null ? "" : text).slice(0, 2000),
    });
    if (events.length > maxEvents) events.shift();
  };

  const push = (level, args) => {
    const text = args.map((a) => {
      if (typeof a === "string") return a;
      try { return JSON.stringify(a); } catch (_) { return String(a); }
    }).join(" ");
    pushText(level, text);
  };

  // Per-page secret channel token so arbitrary frames cannot spoof console events.
  const tokenBytes = new Uint8Array(16);
  crypto.getRandomValues(tokenBytes);
  const token = "gh-console-" + Array.from(tokenBytes, (b) => b.toString(16).padStart(2, "0")).join("");

  window.addEventListener("message", (ev) => {
    if (ev.source !== window) return;
    const data = ev.data;
    if (!data || data.__geminiHarnessConsole !== token) return;
    pushText(data.level, data.text);
  });

  // Inject main-world hook so page-script console.* calls are relayed to this isolated world.
  try {
    const script = document.createElement("script");
    script.textContent = `(() => {
      if (window.__geminiHarnessPageConsoleHooked) return;
      window.__geminiHarnessPageConsoleHooked = true;
      const TOKEN = ${JSON.stringify(token)};
      const relay = (level, args) => {
        try {
          const text = Array.prototype.map.call(args, (a) => {
            if (typeof a === "string") return a;
            try { return JSON.stringify(a); } catch (_) { return String(a); }
          }).join(" ").slice(0, 2000);
          window.postMessage({ __geminiHarnessConsole: TOKEN, level, text }, "*");
        } catch (_) {}
      };
      for (const level of ["log", "info", "warn", "error"]) {
        const orig = console[level];
        if (typeof orig === "function") {
          console[level] = function (...args) {
            relay(level, args);
            return orig.apply(this, args);
          };
        }
      }
      window.addEventListener("error", (ev) => {
        relay("error", [ev && ev.message ? ev.message : "Uncaught error"]);
      });
      window.addEventListener("unhandledrejection", (ev) => {
        relay("error", ["Unhandled rejection:", ev && ev.reason ? String(ev.reason) : "unknown"]);
      });
    })();`;
    (document.documentElement || document.head || document).appendChild(script);
    script.remove();
  } catch (_) {}

  // Also capture errors/console calls originating from content scripts.
  for (const level of ["log", "info", "warn", "error"]) {
    const orig = console[level];
    if (typeof orig === "function") {
      console[level] = function (...args) {
        push(level, args);
        return orig.apply(this, args);
      };
    }
  }
  window.addEventListener("error", (ev) => {
    push("error", [ev.message || "Uncaught error"]);
  });
  window.addEventListener("unhandledrejection", (ev) => {
    push("error", ["Unhandled rejection:", ev.reason ? String(ev.reason) : "unknown"]);
  });
})();
