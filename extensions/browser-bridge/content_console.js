(() => {
  if (window.__geminiHarnessConsoleHooked) return;
  window.__geminiHarnessConsoleHooked = true;
  const maxEvents = 150;
  const events = [];
  window.__geminiHarnessConsoleEvents = events;

  const push = (level, args) => {
    const text = args.map((a) => {
      if (typeof a === "string") return a;
      try { return JSON.stringify(a); } catch (_) { return String(a); }
    }).join(" ");
    events.push({ at: new Date().toISOString(), level, text: text.slice(0, 2000) });
    if (events.length > maxEvents) events.shift();
  };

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
