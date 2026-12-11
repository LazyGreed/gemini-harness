(() => {
  "use strict";

  const $ = (id) => document.getElementById(id);
  const csrfToken = (document.querySelector('meta[name="csrf-token"]') || {}).content || "";

  const state = {
    mode: "local",
    capabilities: { post: false, revoke_claim: false, revoke_member: false, add_member: false },
    profiles: [],
    profile: "",
    board: "default",
    kindFilter: "all",
    view: null,
    sse: null,
  };

  function setBanner(msg) {
    const el = $("status-banner");
    if (!msg) {
      el.classList.add("hidden");
      el.textContent = "";
      return;
    }
    el.textContent = msg;
    el.classList.remove("hidden");
  }

  function setSSEStatus(label, variant) {
    const pill = $("sse-badge");
    const dot = $("sse-dot");
    const text = $("sse-text");
    pill.className = "pill " + (variant === "ok" ? "pill-ok" : variant === "warn" ? "pill-warn" : "pill-muted");
    dot.className = "status-dot " + (variant === "ok" ? "" : variant === "warn" ? "warn" : "muted");
    text.textContent = label;
  }

  async function apiGet(path) {
    const res = await fetch(path, { credentials: "same-origin" });
    const data = await res.json().catch(() => ({ ok: false, error: res.statusText }));
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    return data;
  }

  async function apiPost(path, payload) {
    const res = await fetch(path, {
      method: "POST",
      credentials: "same-origin",
      headers: {
        "Content-Type": "application/json",
        "X-CSRF-Token": csrfToken,
      },
      body: JSON.stringify(payload),
    });
    const data = await res.json().catch(() => ({ ok: false, error: res.statusText }));
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    return data;
  }

  function fmtTime24(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return String(iso);
    return d.toLocaleTimeString([], { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }

  function clearEl(el) {
    while (el.firstChild) el.removeChild(el.firstChild);
  }

  function emptyNote(text) {
    const d = document.createElement("div");
    d.className = "empty-state";
    d.textContent = text;
    return d;
  }

  function renderView() {
    const view = state.view;
    if (!view || !view.snapshot) return;
    const snap = view.snapshot;
    const msgs = Array.isArray(snap.messages) ? snap.messages : [];
    const blockers = Array.isArray(view.blockers) ? view.blockers : [];
    const parts = Array.isArray(snap.participants) ? snap.participants : [];
    const claims = Array.isArray(snap.claims) ? snap.claims : [];
    const members = Array.isArray(snap.members) ? snap.members : [];

    $("board-heading").textContent = `Team Board · ${view.board || state.board}`;
    $("board-subtitle").textContent = view.profile
      ? `Remote board via profile "${view.profile}" (read-only).`
      : "Local operator board with live SSE stream and controls.";

    $("kpi-messages").textContent = String(msgs.length);
    $("kpi-seq").textContent = `seq ${snap.next_seq || 0}`;
    $("kpi-blockers").textContent = String(blockers.length);
    $("kpi-participants").textContent = String(parts.length);
    $("kpi-claims").textContent = String(claims.length);

    $("msg-count").textContent = String(msgs.length);
    $("blocker-count").textContent = String(blockers.length);
    $("part-count").textContent = String(parts.length);
    $("claim-count").textContent = String(claims.length);
    $("member-count").textContent = String(members.length);

    if (state.mode === "local" && Array.isArray(view.boards) && view.boards.length > 0) {
      const sel = $("board-select");
      clearEl(sel);
      for (const name of view.boards) {
        const opt = document.createElement("option");
        opt.value = name;
        opt.textContent = name;
        if (name === view.board) opt.selected = true;
        sel.appendChild(opt);
      }
      sel.classList.remove("hidden");
      $("board-input").classList.add("hidden");
    } else {
      $("board-select").classList.add("hidden");
      $("board-input").classList.remove("hidden");
      if (document.activeElement !== $("board-input")) {
        $("board-input").value = view.board || state.board;
      }
    }

    const feed = $("messages-list");
    clearEl(feed);
    const filtered = msgs.filter((m) => state.kindFilter === "all" || m.kind === state.kindFilter);
    if (filtered.length === 0) {
      feed.appendChild(emptyNote("No messages."));
    } else {
      for (const m of filtered) {
        const card = document.createElement("div");
        card.className = "tb-msg" + (m.kind === "blocker" ? " blocker" : m.kind === "decision" ? " decision" : "");

        const head = document.createElement("div");
        head.className = "tb-msg-head";

        const sender = document.createElement("span");
        sender.className = "tb-msg-sender";
        sender.textContent = m.sender_handle || m.sender_principal || "unknown";
        head.appendChild(sender);

        const meta = document.createElement("div");
        meta.className = "tb-msg-meta";

        const kindPill = document.createElement("span");
        kindPill.className = "pill " + (m.kind === "blocker" ? "pill-danger" : m.kind === "decision" ? "pill-ok" : "pill-muted");
        kindPill.textContent = m.kind || "message";
        meta.appendChild(kindPill);

        const seq = document.createElement("span");
        seq.textContent = `#${m.seq}`;
        meta.appendChild(seq);

        if (m.to) {
          const to = document.createElement("span");
          to.textContent = `-> ${m.to}`;
          meta.appendChild(to);
        }
        if (m.created_at) {
          const ts = document.createElement("span");
          ts.textContent = fmtTime24(m.created_at);
          meta.appendChild(ts);
        }
        head.appendChild(meta);

        const body = document.createElement("div");
        body.className = "tb-msg-body";
        body.textContent = m.body || "";

        card.appendChild(head);
        card.appendChild(body);
        feed.appendChild(card);
      }
    }

    const pList = $("participants-list");
    clearEl(pList);
    if (parts.length === 0) {
      pList.appendChild(emptyNote("No active participants."));
    } else {
      for (const p of parts) {
        const row = document.createElement("div");
        row.className = "diag-item";
        const left = document.createElement("div");
        const title = document.createElement("div");
        title.className = "row-title";
        title.textContent = `${p.handle || p.participant_id} (${p.status})`;
        const sub = document.createElement("div");
        sub.className = "row-sub";
        sub.textContent = `${p.bound_principal || ""} · ${p.participant_id}`;
        left.appendChild(title);
        left.appendChild(sub);
        row.appendChild(left);

        if (state.capabilities.revoke_member && p.status === "active") {
          const btn = document.createElement("button");
          btn.type = "button";
          btn.className = "btn btn-danger btn-sm";
          btn.textContent = "Revoke";
          btn.addEventListener("click", async () => {
            try {
              await apiPost("/api/revoke-member", { board: view.board, target: p.participant_id });
              await refreshBoard();
            } catch (err) {
              setBanner(err.message);
            }
          });
          row.appendChild(btn);
        }
        pList.appendChild(row);
      }
    }

    const cList = $("claims-list");
    clearEl(cList);
    if (claims.length === 0) {
      cList.appendChild(emptyNote("No active work claims."));
    } else {
      for (const c of claims) {
        const row = document.createElement("div");
        row.className = "diag-item";
        const left = document.createElement("div");
        const title = document.createElement("div");
        title.className = "row-title";
        title.textContent = c.scope;
        const sub = document.createElement("div");
        sub.className = "row-sub";
        const exp = fmtTime24(c.expires_at);
        sub.textContent = `${c.holder_handle || c.holder_principal}${c.note ? " · " + c.note : ""}${exp ? " · exp " + exp : ""}`;
        left.appendChild(title);
        left.appendChild(sub);
        row.appendChild(left);

        if (state.capabilities.revoke_claim) {
          const btn = document.createElement("button");
          btn.type = "button";
          btn.className = "btn btn-danger btn-sm";
          btn.textContent = "Revoke";
          btn.addEventListener("click", async () => {
            try {
              await apiPost("/api/revoke-claim", { board: view.board, scope: c.scope });
              await refreshBoard();
            } catch (err) {
              setBanner(err.message);
            }
          });
          row.appendChild(btn);
        }
        cList.appendChild(row);
      }
    }

    if (state.capabilities.add_member) {
      const mList = $("members-list");
      clearEl(mList);
      if (members.length === 0) {
        mList.appendChild(emptyNote("No members registered on this board."));
      } else {
        for (const m of members) {
          const row = document.createElement("div");
          row.className = "diag-item";
          const left = document.createElement("div");
          const title = document.createElement("div");
          title.className = "row-title";
          title.textContent = m.principal + (m.revoked ? " [REVOKED]" : "");
          const sub = document.createElement("div");
          sub.className = "row-sub";
          sub.textContent = m.label || "member";
          left.appendChild(title);
          left.appendChild(sub);
          row.appendChild(left);

          if (!m.revoked && state.capabilities.revoke_member) {
            const btn = document.createElement("button");
            btn.type = "button";
            btn.className = "btn btn-danger btn-sm";
            btn.textContent = "Revoke";
            btn.addEventListener("click", async () => {
              try {
                await apiPost("/api/revoke-member", { board: view.board, target: m.principal });
                await refreshBoard();
              } catch (err) {
                setBanner(err.message);
              }
            });
            row.appendChild(btn);
          }
          mList.appendChild(row);
        }
      }
    }
  }

  function boardQuery() {
    const params = new URLSearchParams();
    if (state.profile) params.set("profile", state.profile);
    if (state.board) params.set("board", state.board);
    return params.toString();
  }

  async function refreshBoard() {
    try {
      setBanner("");
      const data = await apiGet(`/api/board?${boardQuery()}`);
      state.view = data;
      state.board = data.board || state.board;
      renderView();
    } catch (err) {
      setBanner(err.message);
    }
  }

  function connectSSE() {
    if (state.sse) {
      state.sse.close();
      state.sse = null;
    }
    const es = new EventSource(`/api/events?${boardQuery()}`);
    state.sse = es;
    es.addEventListener("update", () => {
      setSSEStatus("Live", "ok");
      refreshBoard();
    });
    es.onerror = () => {
      setSSEStatus("Reconnecting", "warn");
    };
  }

  async function init() {
    const meta = await apiGet("/api/meta");
    state.mode = meta.mode || "local";
    state.capabilities = meta.capabilities || state.capabilities;
    state.profiles = Array.isArray(meta.profiles) ? meta.profiles : [];
    state.profile = meta.default_profile || (state.profiles[0] ? state.profiles[0].name : "");
    state.board = meta.default_board || (state.profiles[0] && state.profiles[0].board) || "default";

    const modeBadge = $("mode-badge");
    modeBadge.textContent = state.mode === "remote" ? "Remote viewer" : "Local operator";
    modeBadge.className = state.mode === "remote" ? "pill pill-warn" : "pill pill-ok";

    if (state.mode === "remote") {
      const pWrap = $("profile-wrap");
      const pSel = $("profile-select");
      clearEl(pSel);
      for (const p of state.profiles) {
        const opt = document.createElement("option");
        opt.value = p.name;
        opt.textContent = p.board ? `${p.name} (${p.board})` : p.name;
        if (p.name === state.profile) opt.selected = true;
        pSel.appendChild(opt);
      }
      pWrap.classList.remove("hidden");
      pSel.addEventListener("change", () => {
        state.profile = pSel.value;
        const matched = state.profiles.find((p) => p.name === state.profile);
        if (matched && matched.board) state.board = matched.board;
        refreshBoard();
        connectSSE();
      });
    }

    if (state.capabilities.post) $("post-form").classList.remove("hidden");
    if (state.capabilities.add_member) $("member-panel").classList.remove("hidden");

    $("board-select").addEventListener("change", (e) => {
      state.board = e.target.value;
      refreshBoard();
    });

    $("board-input").addEventListener("change", (e) => {
      state.board = e.target.value.trim() || "default";
      refreshBoard();
      connectSSE();
    });

    $("btn-refresh").addEventListener("click", () => refreshBoard());

    document.querySelectorAll(".tab").forEach((btn) => {
      btn.addEventListener("click", () => {
        document.querySelectorAll(".tab").forEach((b) => b.classList.remove("active"));
        btn.classList.add("active");
        state.kindFilter = btn.dataset.kind || "all";
        renderView();
      });
    });

    $("post-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      const bodyEl = $("post-body");
      const text = bodyEl.value.trim();
      if (!text) return;
      try {
        await apiPost("/api/post", {
          board: state.board,
          handle: $("post-handle").value.trim() || "Operator",
          body: text,
        });
        bodyEl.value = "";
        await refreshBoard();
      } catch (err) {
        setBanner(err.message);
      }
    });

    $("member-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      const principal = $("member-principal").value.trim();
      const label = $("member-label").value.trim();
      if (!principal) return;
      try {
        const res = await apiPost("/api/member/add", {
          board: state.board,
          principal,
          label,
        });
        $("member-principal").value = "";
        $("member-label").value = "";
        const box = $("token-box");
        box.textContent = `Token for ${res.principal} on ${res.board} (shown once): ${res.token}`;
        box.classList.remove("hidden");
        await refreshBoard();
      } catch (err) {
        setBanner(err.message);
      }
    });

    await refreshBoard();
    connectSSE();
  }

  init().catch((err) => setBanner(err.message));
})();
