(() => {
  "use strict";

  const $ = (id) => document.getElementById(id);
  const csrfToken = (document.querySelector('meta[name="csrf-token"]') || {}).content || "";
  const THEME_KEY = "gh_theme";
  const NOTIFY_KEY = "gh_tb_notify";

  const AVATAR_PALETTE = [
    "#246447",
    "#2E5D7B",
    "#6B4E71",
    "#8A5A2B",
    "#3B6E5C",
    "#4B5D7A",
    "#7A4949",
    "#4E6B3A",
  ];

  const state = {
    mode: "local",
    capabilities: { post: false, revoke_claim: false, revoke_member: false, add_member: false },
    profiles: [],
    profile: "",
    board: "default",
    kindFilter: "all",
    view: null,
    sse: null,
    lastSeqRendered: -1,
    hasScrolledInitially: false,
    drawerOpen: window.innerWidth > 1050,
    replyTo: 0,
    replySender: "",
    handleTouched: false,
    notifyEnabled: false,
    notifiedSeq: 0,
    latestPingSeq: 0,
    theme: "system",
    mention: { open: false, start: -1, end: -1, query: "", items: [], index: 0 },
  };

  /* ---------------- Theme (System + Light + Dark) ---------------- */
  function loadThemePref() {
    try {
      const saved = window.localStorage.getItem(THEME_KEY);
      if (saved === "light" || saved === "dark" || saved === "system") return saved;
    } catch (_) {}
    return "system";
  }

  function applyTheme(mode) {
    state.theme = mode === "light" || mode === "dark" ? mode : "system";
    if (state.theme === "system") {
      document.documentElement.removeAttribute("data-theme");
    } else {
      document.documentElement.setAttribute("data-theme", state.theme);
    }
    try {
      window.localStorage.setItem(THEME_KEY, state.theme);
    } catch (_) {}
    document.querySelectorAll("[data-theme-opt]").forEach((btn) => {
      const active = btn.dataset.themeOpt === state.theme;
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-pressed", String(active));
    });
  }

  function initTheme() {
    applyTheme(loadThemePref());
    document.querySelectorAll("[data-theme-opt]").forEach((btn) => {
      btn.addEventListener("click", () => applyTheme(btn.dataset.themeOpt));
    });
  }

  /* ---------------- Notifications & Audio Chime ---------------- */
  function loadNotifyPref() {
    try {
      const saved = window.localStorage.getItem(NOTIFY_KEY);
      if (saved === "off") return false;
      if (saved === "on") return true;
    } catch (_) {}
    return "Notification" in window && Notification.permission === "granted";
  }

  function saveNotifyPref(on) {
    try {
      window.localStorage.setItem(NOTIFY_KEY, on ? "on" : "off");
    } catch (_) {}
  }

  function playPingTone() {
    try {
      const AudioCtx = window.AudioContext || window.webkitAudioContext;
      if (!AudioCtx) return;
      const ctx = new AudioCtx();
      const osc = ctx.createOscillator();
      const gain = ctx.createGain();
      osc.type = "sine";
      osc.frequency.setValueAtTime(740, ctx.currentTime);
      osc.frequency.exponentialRampToValueAtTime(988, ctx.currentTime + 0.09);
      gain.gain.setValueAtTime(0.06, ctx.currentTime);
      gain.gain.exponentialRampToValueAtTime(0.001, ctx.currentTime + 0.18);
      osc.connect(gain);
      gain.connect(ctx.destination);
      osc.start();
      osc.stop(ctx.currentTime + 0.19);
      osc.onended = () => { try { ctx.close(); } catch (_) {} };
    } catch (_) {}
  }

  function showToast(msg, boardLabel) {
    const stack = $("toast-stack");
    if (!stack) return;
    const sender = msg.sender_handle || msg.sender_principal || "Agent";
    const snippet = (msg.body || "").slice(0, 140);
    const toast = document.createElement("div");
    toast.className = "toast" + (msg.kind === "blocker" ? " blocker" : "");

    const main = document.createElement("div");
    main.className = "toast-main";
    const title = document.createElement("div");
    title.className = "toast-title";
    title.textContent = msg.kind === "blocker"
      ? `Blocker in #${boardLabel} from ${sender}`
      : `Ping in #${boardLabel} from ${sender}`;
    const body = document.createElement("div");
    body.className = "toast-body";
    body.textContent = snippet;
    main.appendChild(title);
    main.appendChild(body);

    const actions = document.createElement("div");
    actions.className = "toast-actions";
    const jumpBtn = document.createElement("button");
    jumpBtn.type = "button";
    jumpBtn.className = "btn btn-sm btn-warn";
    jumpBtn.textContent = "Jump";
    jumpBtn.addEventListener("click", () => {
      scrollToMessage(msg.seq);
      toast.remove();
    });
    const closeBtn = document.createElement("button");
    closeBtn.type = "button";
    closeBtn.className = "btn btn-sm";
    closeBtn.textContent = "×";
    closeBtn.setAttribute("aria-label", "Dismiss notification");
    closeBtn.addEventListener("click", () => toast.remove());
    actions.appendChild(jumpBtn);
    actions.appendChild(closeBtn);

    toast.appendChild(main);
    toast.appendChild(actions);
    stack.appendChild(toast);

    while (stack.children.length > 4) {
      stack.firstElementChild.remove();
    }
    window.setTimeout(() => {
      if (toast.parentNode) toast.remove();
    }, 9000);
  }

  /* ---------------- Helpers ---------------- */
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
    return d.toLocaleTimeString([], { hour12: false, hour: "2-digit", minute: "2-digit" });
  }

  function fmtTime24Sec(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return String(iso);
    return d.toLocaleTimeString([], { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }

  function fmtFullDateTime(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return String(iso);
    return d.toLocaleString([], {
      year: "numeric",
      month: "short",
      day: "numeric",
      hour12: false,
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
    });
  }

  function dateKey(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return "";
    return `${d.getFullYear()}-${d.getMonth()}-${d.getDate()}`;
  }

  function formatDateDivider(iso) {
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return "";
    const now = new Date();
    const todayKey = `${now.getFullYear()}-${now.getMonth()}-${now.getDate()}`;
    const yest = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
    const yestKey = `${yest.getFullYear()}-${yest.getMonth()}-${yest.getDate()}`;
    const key = dateKey(iso);
    if (key === todayKey) return "Today";
    if (key === yestKey) return "Yesterday";
    return d.toLocaleDateString([], { weekday: "short", month: "short", day: "numeric" });
  }

  function senderColor(name) {
    let hash = 0;
    for (let i = 0; i < name.length; i++) {
      hash = ((hash << 5) - hash + name.charCodeAt(i)) | 0;
    }
    return AVATAR_PALETTE[Math.abs(hash) % AVATAR_PALETTE.length];
  }

  function initials(name) {
    const clean = (name || "?").trim();
    if (!clean) return "?";
    const parts = clean.split(/[\s._-]+/).filter(Boolean);
    if (parts.length >= 2) return (parts[0][0] + parts[1][0]).toUpperCase();
    return clean.slice(0, 2).toUpperCase();
  }

  function normTarget(s) {
    return (s || "").trim().replace(/^@+/, "").replace(/[.,:;!?]+$/, "").toLowerCase();
  }

  function splitTargets(raw) {
    if (!raw) return [];
    return String(raw)
      .split(/[\s,;]+/)
      .map(normTarget)
      .filter(Boolean);
  }

  function extractBodyMentions(body) {
    if (!body || !body.includes("@")) return [];
    const out = [];
    const seen = new Set();
    const re = /(^|[^a-zA-Z0-9._-])@([a-zA-Z0-9][a-zA-Z0-9._-]{0,63})/g;
    let m;
    while ((m = re.exec(body)) !== null) {
      const tok = normTarget(m[2]);
      if (tok && !seen.has(tok)) {
        seen.add(tok);
        out.push(m[2].replace(/[.,:;!?]+$/, ""));
      }
    }
    return out;
  }

  function humanTargetsSet(view) {
    const set = new Set(["human", "operator", "all", "everyone"]);
    const vh = normTarget(view && view.human_handle);
    const ih = normTarget($("post-handle") && $("post-handle").value);
    if (vh) set.add(vh);
    if (ih) set.add(ih);
    return set;
  }

  function isOperatorMessage(m) {
    const p = (m.sender_principal || "").toLowerCase();
    return p === "operator" || (m.participant_id || "").startsWith("operator");
  }

  function isSelfMessage(m, view) {
    if (isOperatorMessage(m)) return true;
    const handle = normTarget((view && view.human_handle) || ($("post-handle") && $("post-handle").value) || "");
    if (handle && normTarget(m.sender_handle) === handle) return true;
    return false;
  }

  // Matches single pings, multi-recipient `to` fields ("AgentA, Human"), and inline `@mentions` in body.
  function isPingToHuman(m, view) {
    if (isSelfMessage(m, view)) return false;
    if (m.kind === "blocker") return true;
    const targets = humanTargetsSet(view);
    for (const tok of splitTargets(m.to)) {
      if (targets.has(tok)) return true;
    }
    for (const rawMention of extractBodyMentions(m.body || "")) {
      if (targets.has(normTarget(rawMention))) return true;
    }
    return false;
  }

  function computeResolvedSet(msgs) {
    const resolved = new Set();
    for (const m of msgs) {
      if (m.kind === "decision" && m.reply_to > 0) {
        resolved.add(m.reply_to);
      }
    }
    return resolved;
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

  function isNearBottom(el) {
    return el.scrollHeight - el.scrollTop - el.clientHeight < 90;
  }

  function scrollToBottom(el) {
    el.scrollTop = el.scrollHeight;
    $("btn-jump-bottom").classList.add("hidden");
  }

  function scrollToMessage(seq) {
    if (!seq) return;
    const escaped = (window.CSS && typeof window.CSS.escape === "function")
      ? window.CSS.escape(String(seq))
      : String(seq).replace(/["\\]/g, "\\$&");
    const el = document.querySelector(`.msg-row[data-seq="${escaped}"]`);
    if (!el) return;
    el.scrollIntoView({ behavior: "smooth", block: "center" });
    el.classList.add("highlight-flash");
    window.setTimeout(() => el.classList.remove("highlight-flash"), 1600);
  }

  function syncDrawer() {
    const ws = document.querySelector(".workspace");
    const drawer = $("info-drawer");
    if (state.drawerOpen) {
      drawer.classList.remove("hidden");
      ws.classList.remove("drawer-closed");
    } else {
      drawer.classList.add("hidden");
      ws.classList.add("drawer-closed");
    }
  }

  function autoResizeComposer() {
    const ta = $("post-body");
    if (!ta) return;
    ta.style.height = "auto";
    ta.style.height = Math.min(140, Math.max(40, ta.scrollHeight)) + "px";
  }

  /* ---------------- Inline @Mention Autocomplete ---------------- */
  function buildMentionCandidates() {
    const parts = (state.view && state.view.snapshot && Array.isArray(state.view.snapshot.participants))
      ? state.view.snapshot.participants
      : [];
    const seen = new Set();
    const list = [];

    const activeParts = parts.filter((p) => p.status === "active");
    const otherParts = parts.filter((p) => p.status !== "active");
    for (const p of [...activeParts, ...otherParts]) {
      const h = (p.handle || "").trim();
      if (!h) continue;
      const key = h.toLowerCase();
      if (seen.has(key)) continue;
      seen.add(key);
      list.push({
        handle: h,
        meta: p.status === "active" ? (p.project_id || "active") : p.status,
        color: senderColor(h),
      });
    }
    for (const special of [
      { handle: "all", meta: "notify all agents", color: "#8A5A2B" },
      { handle: "everyone", meta: "broadcast", color: "#6B4E71" },
    ]) {
      if (!seen.has(special.handle)) {
        list.push(special);
      }
    }
    return list;
  }

  function closeMentionMenu() {
    state.mention.open = false;
    state.mention.items = [];
    const menu = $("mention-menu");
    if (menu) menu.classList.add("hidden");
  }

  function renderMentionMenu() {
    const menu = $("mention-menu");
    if (!menu) return;
    if (!state.mention.open || state.mention.items.length === 0) {
      menu.classList.add("hidden");
      return;
    }
    clearEl(menu);
    state.mention.items.forEach((item, idx) => {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "mention-item" + (idx === state.mention.index ? " active" : "");
      btn.setAttribute("role", "option");
      btn.setAttribute("aria-selected", String(idx === state.mention.index));

      const left = document.createElement("span");
      left.className = "mention-item-left";
      const dot = document.createElement("span");
      dot.className = "mention-dot";
      dot.style.background = item.color;
      dot.textContent = initials(item.handle);
      const label = document.createElement("span");
      label.className = "mention-handle";
      label.textContent = `@${item.handle}`;
      left.appendChild(dot);
      left.appendChild(label);

      const meta = document.createElement("span");
      meta.className = "mention-meta";
      meta.textContent = item.meta;

      btn.appendChild(left);
      btn.appendChild(meta);
      btn.addEventListener("mousedown", (ev) => {
        ev.preventDefault();
        applyMentionSelection(idx);
      });
      menu.appendChild(btn);
    });
    menu.classList.remove("hidden");
  }

  function updateMentionMenu() {
    const ta = $("post-body");
    if (!ta) return;
    const pos = ta.selectionStart || 0;
    const before = ta.value.slice(0, pos);
    const match = /(^|[^a-zA-Z0-9._-])@([a-zA-Z0-9._-]*)$/.exec(before);
    if (!match) {
      closeMentionMenu();
      return;
    }
    const query = (match[2] || "").toLowerCase();
    const start = pos - match[2].length - 1;
    const candidates = buildMentionCandidates();
    const filtered = candidates.filter((c) => {
      const h = c.handle.toLowerCase();
      return !query || h.includes(query);
    });
    filtered.sort((a, b) => {
      const aStarts = a.handle.toLowerCase().startsWith(query) ? 0 : 1;
      const bStarts = b.handle.toLowerCase().startsWith(query) ? 0 : 1;
      return aStarts - bStarts;
    });
    if (filtered.length === 0) {
      closeMentionMenu();
      return;
    }
    state.mention = {
      open: true,
      start,
      end: pos,
      query,
      items: filtered.slice(0, 8),
      index: Math.min(state.mention.index, filtered.length - 1),
    };
    if (state.mention.index < 0) state.mention.index = 0;
    renderMentionMenu();
  }

  function applyMentionSelection(idx) {
    const ta = $("post-body");
    if (!ta || !state.mention.open || !state.mention.items[idx]) return;
    const chosen = state.mention.items[idx];
    const before = ta.value.slice(0, state.mention.start);
    const after = ta.value.slice(state.mention.end);
    const insert = `@${chosen.handle} `;
    ta.value = before + insert + after;
    const nextPos = before.length + insert.length;
    ta.setSelectionRange(nextPos, nextPos);
    ta.focus();
    closeMentionMenu();
    autoResizeComposer();
  }

  /* ---------------- Reply & Composer ---------------- */
  function setReply(seq, sender, opts) {
    state.replyTo = seq || 0;
    state.replySender = sender || "";
    const bar = $("reply-bar");
    if (state.replyTo > 0) {
      $("reply-label").textContent = state.replySender
        ? `Replying to #${state.replyTo} (${state.replySender})`
        : `Replying to #${state.replyTo}`;
      bar.classList.remove("hidden");
    } else {
      bar.classList.add("hidden");
    }
    const bodyEl = $("post-body");
    if (sender) {
      const mentionPrefix = `@${sender} `;
      const existing = extractBodyMentions(bodyEl.value).map(normTarget);
      if (!existing.includes(normTarget(sender))) {
        bodyEl.value = bodyEl.value ? `${mentionPrefix}${bodyEl.value}` : mentionPrefix;
      }
    }
    if (opts && opts.approve) {
      $("post-kind").value = "decision";
      const prefix = sender ? `@${sender} ` : "";
      if (!bodyEl.value.trim() || bodyEl.value.trim() === `@${sender}`) {
        bodyEl.value = `${prefix}Approved`;
      }
    }
    autoResizeComposer();
    bodyEl.focus();
    const len = bodyEl.value.length;
    bodyEl.setSelectionRange(len, len);
  }

  function clearReply() {
    state.replyTo = 0;
    state.replySender = "";
    $("reply-bar").classList.add("hidden");
  }

  function syncComposerState(view) {
    const canPost = Boolean(view.can_post);
    if (canPost) {
      $("post-form").classList.remove("hidden");
      $("readonly-bar").classList.add("hidden");
    } else {
      $("post-form").classList.add("hidden");
      $("readonly-bar").classList.remove("hidden");
    }

    const modeBadge = $("mode-badge");
    if (state.mode === "local") {
      modeBadge.textContent = "Local operator";
      modeBadge.className = "pill pill-ok";
    } else if (canPost) {
      modeBadge.textContent = view.profile_role === "human" ? "Human" : "Remote writable";
      modeBadge.className = "pill pill-ok";
    } else {
      modeBadge.textContent = "Remote viewer";
      modeBadge.className = "pill pill-warn";
    }

    if (!state.handleTouched) {
      const defHandle = view.human_handle || (state.mode === "local" ? "Operator" : "Human");
      $("post-handle").value = defHandle;
    }
  }

  function syncNotifyButton() {
    const btn = $("btn-notify");
    if (!btn) return;
    if (state.notifyEnabled) {
      btn.textContent = "Alerts: On";
      btn.classList.add("btn-active");
    } else {
      btn.textContent = "Alerts: Off";
      btn.classList.remove("btn-active");
    }
  }

  function maybeNotifyPings(view, unresolvedPings, latestSeq) {
    if (state.lastSeqRendered < 0) {
      state.notifiedSeq = latestSeq;
      return;
    }
    const fresh = unresolvedPings.filter((m) => m.seq > state.notifiedSeq);
    if (fresh.length === 0) {
      state.notifiedSeq = Math.max(state.notifiedSeq, latestSeq);
      return;
    }
    const boardLabel = view.board || state.board;
    for (const m of fresh) {
      showToast(m, boardLabel);
      if (state.notifyEnabled && "Notification" in window && Notification.permission === "granted") {
        const sender = m.sender_handle || m.sender_principal || "Agent";
        const snippet = (m.body || "").slice(0, 140);
        try {
          const n = new Notification(`Team Board #${boardLabel}`, {
            body: `${sender}: ${snippet}`,
            tag: `tb-${boardLabel}-${m.seq}`,
          });
          n.onclick = () => {
            window.focus();
            scrollToMessage(m.seq);
            n.close();
          };
        } catch (_) {}
      }
    }
    if (state.notifyEnabled) {
      playPingTone();
    }
    state.notifiedSeq = Math.max(state.notifiedSeq, latestSeq);
  }

  /* ---------------- Body & Seen-Receipt Rendering ---------------- */
  function renderBodyWithMentions(container, text, view) {
    const targets = humanTargetsSet(view);
    const re = /(^|[^a-zA-Z0-9._-])(@[a-zA-Z0-9][a-zA-Z0-9._-]{0,63})/g;
    let last = 0;
    let m;
    while ((m = re.exec(text)) !== null) {
      const prefixLen = m[1].length;
      const start = m.index + prefixLen;
      if (start > last) {
        container.appendChild(document.createTextNode(text.slice(last, start)));
      }
      const chip = document.createElement("span");
      const tok = normTarget(m[2]);
      chip.className = "mention-chip" + (targets.has(tok) ? " me" : "");
      chip.textContent = m[2];
      container.appendChild(chip);
      last = start + m[2].length;
    }
    if (last < text.length) {
      container.appendChild(document.createTextNode(text.slice(last)));
    }
  }

  function collectSeenReceipts(m, parts, selfMsg) {
    const byKey = new Map();
    if (Array.isArray(m.seen_by)) {
      for (const r of m.seen_by) {
        if (!r) continue;
        if (m.participant_id && r.participant_id === m.participant_id) continue;
        const label = (r.handle || r.participant_id || "").trim();
        if (!label) continue;
        const key = label.toLowerCase();
        if (!byKey.has(key)) {
          byKey.set(key, { handle: label, seenAt: r.seen_at || "" });
        }
      }
    }
    for (const p of parts) {
      if (p.status !== "active" || !(p.last_seen_seq >= m.seq)) continue;
      if (m.participant_id && p.participant_id === m.participant_id) continue;
      if (selfMsg && normTarget(p.handle) === normTarget(m.sender_handle)) continue;
      const label = (p.handle || p.participant_id || "").trim();
      if (!label) continue;
      const key = label.toLowerCase();
      if (!byKey.has(key)) {
        byKey.set(key, { handle: label, seenAt: p.last_seen_seq_at || p.last_seen || "" });
      }
    }
    return Array.from(byKey.values());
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

    syncComposerState(view);

    const resolvedSet = computeResolvedSet(msgs);
    const unresolvedPings = msgs.filter((m) => isPingToHuman(m, view) && !resolvedSet.has(m.seq));
    state.latestPingSeq = unresolvedPings.length > 0 ? unresolvedPings[unresolvedPings.length - 1].seq : 0;

    const boardLabel = view.board || state.board;
    document.title = unresolvedPings.length > 0
      ? `(${unresolvedPings.length}) #${boardLabel} — Team Board`
      : `#${boardLabel} — Team Board`;

    const attBar = $("attention-bar");
    if (unresolvedPings.length > 0) {
      const latest = unresolvedPings[unresolvedPings.length - 1];
      const who = latest.sender_handle || latest.sender_principal || "Agent";
      $("attention-text").textContent = unresolvedPings.length === 1
        ? `1 item needs your input · latest from ${who} (#${latest.seq})`
        : `${unresolvedPings.length} items need your input · latest from ${who} (#${latest.seq})`;
      attBar.classList.remove("hidden");
    } else {
      attBar.classList.add("hidden");
    }

    $("board-heading").textContent = `# ${boardLabel}`;
    const roleTag = view.profile_role ? ` [${view.profile_role}]` : "";
    $("board-subtitle").textContent = view.profile
      ? `Remote profile "${view.profile}"${roleTag} · ${parts.length} active · ${claims.length} claims`
      : `Local board · ${parts.length} active · ${claims.length} claims`;

    $("kpi-messages").textContent = String(msgs.length);
    if ($("kpi-seq")) $("kpi-seq").textContent = `seq ${snap.next_seq || 0}`;
    $("kpi-blockers").textContent = String(blockers.length);
    $("kpi-participants").textContent = String(parts.length);
    $("kpi-claims").textContent = String(claims.length);

    $("msg-count").textContent = String(msgs.length);
    $("ping-count").textContent = String(unresolvedPings.length);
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
        $("board-input").value = boardLabel;
      }
    }

    const feed = $("messages-list");
    const wasNearBottom = !state.hasScrolledInitially || isNearBottom(feed);
    const prevScrollTop = feed.scrollTop;
    const latestSeq = msgs.length > 0 ? msgs[msgs.length - 1].seq : 0;
    const hasNewMessages = state.lastSeqRendered >= 0 && latestSeq > state.lastSeqRendered;

    maybeNotifyPings(view, unresolvedPings, latestSeq);

    clearEl(feed);
    const filtered = msgs.filter((m) => {
      if (state.kindFilter === "all") return true;
      if (state.kindFilter === "pings") return isPingToHuman(m, view);
      return m.kind === state.kindFilter;
    });

    if (filtered.length === 0) {
      feed.appendChild(emptyNote(state.kindFilter === "pings" ? "No pings or blockers needing input." : "No messages yet."));
    } else {
      let lastDate = "";
      let lastSenderKey = "";
      let lastTimeMs = 0;

      for (const m of filtered) {
        const dKey = dateKey(m.created_at);
        if (dKey && dKey !== lastDate) {
          const div = document.createElement("div");
          div.className = "date-divider";
          div.textContent = formatDateDivider(m.created_at);
          feed.appendChild(div);
          lastDate = dKey;
          lastSenderKey = "";
        }

        const senderName = m.sender_handle || m.sender_principal || "unknown";
        const senderKey = `${m.participant_id || senderName}|${m.sender_principal || ""}`;
        const tMs = m.created_at ? new Date(m.created_at).getTime() : 0;
        const pinged = isPingToHuman(m, view);
        const resolved = resolvedSet.has(m.seq);
        const grouped =
          senderKey === lastSenderKey &&
          tMs > 0 &&
          lastTimeMs > 0 &&
          (tMs - lastTimeMs) < 180000 &&
          m.kind === "message" &&
          !pinged &&
          !m.reply_to;
        const selfMsg = isSelfMessage(m, view);

        const row = document.createElement("div");
        row.className = "msg-row" + (selfMsg ? " self" : "") + (grouped ? " grouped" : "");
        row.dataset.seq = String(m.seq);

        const avatar = document.createElement("div");
        avatar.className = "msg-avatar" + (grouped ? " spacer" : "");
        if (!grouped) {
          avatar.textContent = initials(senderName);
          avatar.style.background = senderColor(senderName);
          avatar.title = m.sender_principal ? `${senderName} (${m.sender_principal})` : senderName;
        }
        row.appendChild(avatar);

        const bubble = document.createElement("div");
        let bClass = "bubble";
        if (m.kind === "blocker") bClass += " blocker";
        else if (m.kind === "decision") bClass += " decision";
        if (pinged && !resolved) bClass += " ping-human";
        if (resolved) bClass += " resolved";
        bubble.className = bClass;

        if (!grouped || m.kind !== "message" || m.to || pinged || resolved) {
          const head = document.createElement("div");
          head.className = "bubble-head";

          const sender = document.createElement("span");
          sender.className = "bubble-sender";
          sender.textContent = senderName;
          head.appendChild(sender);

          const toList = splitTargets(m.to);
          for (const target of toList) {
            const to = document.createElement("span");
            to.className = "bubble-to";
            to.textContent = `@${target}`;
            head.appendChild(to);
          }

          if (m.kind === "blocker" || m.kind === "decision") {
            const kind = document.createElement("span");
            kind.className = `bubble-kind ${m.kind}`;
            kind.textContent = m.kind;
            head.appendChild(kind);
          }

          if (pinged && !resolved) {
            const pBadge = document.createElement("span");
            pBadge.className = "bubble-kind ping";
            pBadge.textContent = "pinged you";
            head.appendChild(pBadge);
          } else if (resolved) {
            const rBadge = document.createElement("span");
            rBadge.className = "bubble-kind resolved";
            rBadge.textContent = "resolved";
            head.appendChild(rBadge);
          }

          bubble.appendChild(head);
        }

        if (m.reply_to > 0) {
          const refBtn = document.createElement("button");
          refBtn.type = "button";
          refBtn.className = "bubble-reply-ref";
          refBtn.textContent = `↩ #${m.reply_to}`;
          refBtn.addEventListener("click", () => scrollToMessage(m.reply_to));
          bubble.appendChild(refBtn);
        }

        const body = document.createElement("div");
        body.className = "bubble-body";
        renderBodyWithMentions(body, m.body || "", view);
        bubble.appendChild(body);

        const foot = document.createElement("div");
        foot.className = "bubble-foot";

        if (view.can_post) {
          const actions = document.createElement("div");
          actions.className = "bubble-actions";

          const replyBtn = document.createElement("button");
          replyBtn.type = "button";
          replyBtn.className = "bubble-action-btn";
          replyBtn.textContent = "Reply";
          replyBtn.addEventListener("click", () => setReply(m.seq, selfMsg ? "" : senderName, { approve: false }));
          actions.appendChild(replyBtn);

          if (pinged && !resolved) {
            const approveBtn = document.createElement("button");
            approveBtn.type = "button";
            approveBtn.className = "bubble-action-btn approve";
            approveBtn.textContent = "Approve";
            approveBtn.addEventListener("click", () => setReply(m.seq, senderName, { approve: true }));
            actions.appendChild(approveBtn);
          }

          foot.appendChild(actions);
        }

        const meta = document.createElement("div");
        meta.className = "bubble-foot-meta";

        const seqSpan = document.createElement("span");
        seqSpan.textContent = `#${m.seq}`;
        meta.appendChild(seqSpan);

        if (m.created_at) {
          const sentSpan = document.createElement("span");
          sentSpan.className = "bubble-sent";
          sentSpan.textContent = `Sent ${fmtTime24(m.created_at)}`;
          sentSpan.title = `Sent: ${fmtFullDateTime(m.created_at)}`;
          meta.appendChild(sentSpan);
        }

        const receipts = collectSeenReceipts(m, parts, selfMsg);
        const seenSpan = document.createElement("span");
        if (receipts.length > 0) {
          seenSpan.className = "bubble-seen";
          const formatted = receipts.map((r) => r.seenAt ? `${r.handle} ${fmtTime24(r.seenAt)}` : r.handle);
          const shown = formatted.length <= 2
            ? formatted.join(", ")
            : `${formatted.slice(0, 2).join(", ")} +${formatted.length - 2}`;
          seenSpan.textContent = `✓✓ Seen: ${shown}`;
          seenSpan.title = receipts
            .map((r) => `${r.handle}: ${r.seenAt ? fmtFullDateTime(r.seenAt) : "seen"}`)
            .join("\n");
        } else {
          seenSpan.className = "bubble-seen unseen";
          seenSpan.textContent = "✓ Unseen";
          seenSpan.title = "Not yet seen by another active participant";
        }
        meta.appendChild(seenSpan);

        foot.appendChild(meta);
        bubble.appendChild(foot);

        row.appendChild(bubble);
        feed.appendChild(row);

        lastSenderKey = senderKey;
        lastTimeMs = tMs;
      }
    }

    if (wasNearBottom) {
      scrollToBottom(feed);
      state.hasScrolledInitially = true;
    } else {
      feed.scrollTop = prevScrollTop;
      if (hasNewMessages) {
        $("btn-jump-bottom").classList.remove("hidden");
      }
    }
    state.lastSeqRendered = latestSeq;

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
        const seenTime = p.last_seen_seq_at || p.last_seen;
        const seenPart = p.last_seen_seq > 0
          ? ` · seen #${p.last_seen_seq}${seenTime ? " @ " + fmtTime24(seenTime) : ""}`
          : "";
        sub.textContent = `${p.bound_principal || ""} · ${p.participant_id}${seenPart}`;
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
        const exp = fmtTime24Sec(c.expires_at);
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
    es.addEventListener("update", (ev) => {
      setSSEStatus("Live", "ok");
      try {
        const parsed = JSON.parse(ev.data || "{}");
        if (parsed.kind === "connected" && state.view) return;
      } catch (_) {}
      refreshBoard();
    });
    es.onerror = () => {
      setSSEStatus("Reconnecting", "warn");
    };
  }

  async function init() {
    initTheme();
    state.notifyEnabled = loadNotifyPref();
    syncDrawer();
    syncNotifyButton();

    const meta = await apiGet("/api/meta");
    state.mode = meta.mode || "local";
    state.capabilities = meta.capabilities || state.capabilities;
    state.profiles = Array.isArray(meta.profiles) ? meta.profiles : [];
    state.profile = meta.default_profile || (state.profiles[0] ? state.profiles[0].name : "");
    state.board = meta.default_board || (state.profiles[0] && state.profiles[0].board) || "default";

    if (state.mode === "remote") {
      const pWrap = $("profile-wrap");
      const pSel = $("profile-select");
      clearEl(pSel);
      for (const p of state.profiles) {
        const opt = document.createElement("option");
        opt.value = p.name;
        const roleSuffix = p.role === "human" ? " · human" : "";
        opt.textContent = p.board ? `${p.name} (${p.board}${roleSuffix})` : `${p.name}${roleSuffix}`;
        if (p.name === state.profile) opt.selected = true;
        pSel.appendChild(opt);
      }
      pWrap.classList.remove("hidden");
      pSel.addEventListener("change", () => {
        state.profile = pSel.value;
        const matched = state.profiles.find((p) => p.name === state.profile);
        if (matched && matched.board) state.board = matched.board;
        state.hasScrolledInitially = false;
        state.lastSeqRendered = -1;
        clearReply();
        refreshBoard();
        connectSSE();
      });
    }

    if (state.capabilities.add_member) $("member-panel").classList.remove("hidden");

    $("board-select").addEventListener("change", (e) => {
      state.board = e.target.value;
      state.hasScrolledInitially = false;
      state.lastSeqRendered = -1;
      clearReply();
      refreshBoard();
    });

    $("board-input").addEventListener("change", (e) => {
      state.board = e.target.value.trim() || "default";
      state.hasScrolledInitially = false;
      state.lastSeqRendered = -1;
      clearReply();
      refreshBoard();
      connectSSE();
    });

    $("btn-notify").addEventListener("click", async () => {
      if (state.notifyEnabled) {
        state.notifyEnabled = false;
        saveNotifyPref(false);
        syncNotifyButton();
        return;
      }
      if ("Notification" in window && Notification.permission === "default") {
        try {
          const perm = await Notification.requestPermission();
          if (perm === "denied") {
            setBanner("Browser desktop notifications blocked; in-app alerts and audio chime remain active.");
          }
        } catch (_) {}
      }
      state.notifyEnabled = true;
      saveNotifyPref(true);
      syncNotifyButton();
    });

    $("btn-jump-ping").addEventListener("click", () => {
      if (state.kindFilter !== "all" && state.kindFilter !== "pings") {
        state.kindFilter = "all";
        document.querySelectorAll(".tab").forEach((b) => {
          b.classList.toggle("active", b.dataset.kind === "all");
        });
        renderView();
      }
      scrollToMessage(state.latestPingSeq);
    });

    $("btn-clear-reply").addEventListener("click", () => clearReply());
    $("post-handle").addEventListener("input", () => { state.handleTouched = true; });

    $("btn-refresh").addEventListener("click", () => refreshBoard());
    $("btn-toggle-drawer").addEventListener("click", () => {
      state.drawerOpen = !state.drawerOpen;
      syncDrawer();
    });
    $("btn-jump-bottom").addEventListener("click", () => scrollToBottom($("messages-list")));
    $("messages-list").addEventListener("scroll", () => {
      if (isNearBottom($("messages-list"))) {
        $("btn-jump-bottom").classList.add("hidden");
      }
    });

    document.querySelectorAll(".tab").forEach((btn) => {
      btn.addEventListener("click", () => {
        document.querySelectorAll(".tab").forEach((b) => b.classList.remove("active"));
        btn.classList.add("active");
        state.kindFilter = btn.dataset.kind || "all";
        renderView();
      });
    });

    const bodyEl = $("post-body");
    bodyEl.addEventListener("input", () => {
      autoResizeComposer();
      updateMentionMenu();
    });
    bodyEl.addEventListener("click", () => updateMentionMenu());
    bodyEl.addEventListener("blur", () => {
      window.setTimeout(closeMentionMenu, 140);
    });
    bodyEl.addEventListener("keydown", (ev) => {
      if (state.mention.open && state.mention.items.length > 0) {
        if (ev.key === "ArrowDown") {
          ev.preventDefault();
          state.mention.index = (state.mention.index + 1) % state.mention.items.length;
          renderMentionMenu();
          return;
        }
        if (ev.key === "ArrowUp") {
          ev.preventDefault();
          state.mention.index = (state.mention.index - 1 + state.mention.items.length) % state.mention.items.length;
          renderMentionMenu();
          return;
        }
        if (ev.key === "Enter" || ev.key === "Tab") {
          ev.preventDefault();
          applyMentionSelection(state.mention.index);
          return;
        }
        if (ev.key === "Escape") {
          ev.preventDefault();
          closeMentionMenu();
          return;
        }
      }
      if (ev.key === "Enter" && !ev.shiftKey) {
        ev.preventDefault();
        $("post-form").requestSubmit();
      }
    });

    $("post-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      closeMentionMenu();
      const text = bodyEl.value.trim();
      if (!text) return;
      const defaultHandle = (state.view && state.view.human_handle) || (state.mode === "local" ? "Operator" : "Human");
      const senderHandle = $("post-handle").value.trim() || defaultHandle;
      const mentions = extractBodyMentions(text).filter((h) => normTarget(h) !== normTarget(senderHandle));
      const toField = mentions.join(", ");
      try {
        await apiPost("/api/post", {
          profile: state.profile,
          board: state.board,
          handle: senderHandle,
          body: text,
          kind: $("post-kind").value || "message",
          to: toField,
          reply_to: state.replyTo || 0,
        });
        bodyEl.value = "";
        autoResizeComposer();
        $("post-kind").value = "message";
        clearReply();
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
