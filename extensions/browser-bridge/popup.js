const statusEl = document.getElementById("status");
const wsUrlEl = document.getElementById("wsUrl");
const tokenEl = document.getElementById("token");
const errEl = document.getElementById("err");
const saveBtn = document.getElementById("save");

function renderState(st) {
  if (!st) return;
  statusEl.textContent = st.connected ? "LIVE" : "OFFLINE";
  statusEl.className = "pill " + (st.connected ? "on" : "off");
  errEl.textContent = st.lastError || "";
}

async function init() {
  const cfg = await browser.storage.local.get(["wsUrl", "token"]);
  wsUrlEl.value = cfg.wsUrl || "ws://127.0.0.1:8766/ws/browser-bridge";
  tokenEl.value = cfg.token || "";
  const st = await browser.runtime.sendMessage({ type: "get_state" });
  renderState(st);
}

saveBtn.addEventListener("click", async () => {
  await browser.storage.local.set({
    wsUrl: wsUrlEl.value.trim(),
    token: tokenEl.value.trim(),
  });
  const st = await browser.runtime.sendMessage({ type: "reconnect" });
  setTimeout(async () => {
    const latest = await browser.runtime.sendMessage({ type: "get_state" });
    renderState(latest || st);
  }, 400);
});

init();
