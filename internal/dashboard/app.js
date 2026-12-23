/* Gemini Harness v0.5.1 Control Center — Minimal Vanilla JS */
(function () {
  "use strict";

  const CSRF = document.body.dataset.csrf || "";
  const PAGES = ["overview", "projects", "jobs", "extensions", "connections", "settings", "teamboard"];

  const state = {
    page: "overview",
    lastSSE: Date.now(),
    sseConnected: false,
    stopped: document.body.dataset.stopped === "true",
    stopping: document.body.dataset.stopping === "true",
    selectedJobId: null,
    jobLogCursor: null,
    jobLogAutoTail: false,
    jobLogTimer: null,
    jobLogAbort: null,
    jobLogReqSeq: 0,
    jobLogHasNetworkError: false,
    jobsCache: [],
    jobsSearch: "",
    extSkills: [],
    extSkillsSearch: "",
    unloading: false,
    settingsSnapshot: null,
    settingsDraft: {},
    settingsErrors: {},
    settingsSearch: "",
    tbData: null,
    selectedBoardId: "",
    tbLastRefresh: 0,
    tbReplyTo: 0,
    tbParticipants: [],
    tbMaxSeqByBoard: {},
    tbSeenInit: false,
    tbMentionItems: [],
    tbMentionIdx: 0,
    tbMentionRange: null,
    lastKey: null,
    lastKeyAt: 0,
  };

  /* ---------------- Theme Switcher (System / Light / Dark) ---------------- */
  function applyTheme(mode) {
    const valid = mode === "light" || mode === "dark" ? mode : "system";
    if (valid === "system") {
      document.documentElement.removeAttribute("data-theme");
    } else {
      document.documentElement.setAttribute("data-theme", valid);
    }
    try { localStorage.setItem("gh_theme", valid); } catch (_) {}
    document.querySelectorAll("#theme-switch [data-theme-opt]").forEach((btn) => {
      btn.setAttribute("aria-pressed", btn.dataset.themeOpt === valid ? "true" : "false");
    });
  }

  function initTheme() {
    let saved = "system";
    try { saved = localStorage.getItem("gh_theme") || "system"; } catch (_) {}
    applyTheme(saved);
  }

  function $(id) { return document.getElementById(id); }

  function esc(val) {
    return String(val == null ? "" : val)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;")
      .replace(/'/g, "&#39;");
  }

  function fmtUptime(sec) {
    sec = Math.max(0, Math.floor(Number(sec) || 0));
    if (sec < 60) return sec + "s";
    if (sec < 3600) return Math.floor(sec / 60) + "m " + (sec % 60) + "s";
    return Math.floor(sec / 3600) + "h " + Math.floor((sec % 3600) / 60) + "m";
  }

  function statusPillClass(status) {
    const s = String(status || "").toLowerCase();
    if (["running", "succeeded", "completed", "ok", "connected", "ready", "listening", "clean"].includes(s)) return "pill-ok";
    if (["queued", "starting", "warning", "dirty", "pending", "stale", "reconnecting", "incompatible"].includes(s)) return "pill-warn";
    if (["failed", "error", "danger", "unreachable", "stopped", "cancelled", "canceled", "killed", "interrupted", "timed_out"].includes(s)) return "pill-danger";
    return "pill-muted";
  }

  function renderJobLabel(j) {
    const id = j.id || "";
    const name = j.name || "";
    if (name && name !== id) {
      return '<div><strong>' + esc(name) + '</strong></div><div class="mono muted">' + esc(id) + '</div>';
    }
    const cmd = String(j.command || "").trim();
    if (cmd) {
      return '<div class="mono"><strong>' + esc(id) + '</strong></div><div class="mono muted truncate" style="max-width:340px;" title="' + esc(cmd) + '">' + esc(cmd) + '</div>';
    }
    return '<div class="mono"><strong>' + esc(id) + '</strong></div>';
  }

  function isNetworkFetchError(err) {
    if (!err || err.name === "AbortError") return false;
    return err instanceof TypeError || /NetworkError|Failed to fetch|Load failed/i.test(String(err.message || ""));
  }

  async function apiGet(url, opts) {
    const signal = opts && opts.signal;
    const retries = opts && typeof opts.retries === "number" ? opts.retries : 2;
    let lastErr;
    for (let attempt = 0; attempt <= retries; attempt++) {
      try {
        const res = await fetch(url, {
          headers: { Accept: "application/json" },
          cache: "no-store",
          credentials: "same-origin",
          signal,
        });
        const data = await res.json().catch(() => ({}));
        if (!res.ok) {
          throw new Error(data.error || "Request failed (" + res.status + ")");
        }
        return data;
      } catch (err) {
        if ((signal && signal.aborted) || err.name === "AbortError" || state.unloading) {
          throw err;
        }
        lastErr = err;
        if (attempt < retries && isNetworkFetchError(err)) {
          await new Promise((r) => setTimeout(r, 250 * (attempt + 1)));
          continue;
        }
        throw err;
      }
    }
    throw lastErr;
  }

  async function apiPost(url, body) {
    const res = await fetch(url, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Accept: "application/json",
        "X-CSRF-Token": CSRF,
      },
      body: JSON.stringify(body || {}),
    });
    const data = await res.json().catch(() => ({}));
    return { ok: res.ok, status: res.status, data };
  }

  function showGlobalBanner(kind, html) {
    const el = $("global-banner");
    const txt = $("global-banner-text");
    if (!el || !txt) return;
    el.className = "banner banner-" + kind;
    txt.innerHTML = html;
  }

  function hideGlobalBanner() {
    const el = $("global-banner");
    if (el) el.classList.add("hidden");
  }

  /* ---------------- Navigation & Keyboard ---------------- */
  function pageFromLocation() {
    const hash = location.hash.replace(/^#/, "");
    if (PAGES.includes(hash)) return hash;
    const path = location.pathname.replace(/^\/+|\/+$/g, "");
    if (PAGES.includes(path)) return path;
    return "overview";
  }

  function setPage(page, pushHash) {
    if (!PAGES.includes(page)) page = "overview";
    if (state.page === "jobs" && page !== "jobs" && state.jobLogAutoTail) {
      toggleJobAutoTail(false);
    }
    state.page = page;
    for (const p of PAGES) {
      const sec = $("page-" + p);
      if (sec) sec.classList.toggle("active", p === page);
    }
    document.querySelectorAll(".nav-btn[data-nav]").forEach((btn) => {
      if (btn.dataset.nav === page) btn.setAttribute("aria-current", "page");
      else btn.removeAttribute("aria-current");
    });
    if (pushHash !== false) {
      if (location.pathname !== "/" && location.pathname !== "") {
        if (location.pathname !== "/" + page || location.hash) {
          history.replaceState(null, "", "/" + page);
        }
      } else if (location.hash !== "#" + page) {
        history.replaceState(null, "", "#" + page);
      }
    }
    loadPage(page);
  }

  function loadPage(page) {
    if (page === "overview") loadOverview();
    else if (page === "projects") loadProjects();
    else if (page === "jobs") loadJobs();
    else if (page === "extensions") loadExtensions();
    else if (page === "connections") loadConnections();
    else if (page === "settings") loadSettings();
    else if (page === "teamboard") loadTeamBoard(false);
  }

  /* ---------------- SSE & Runtime State ---------------- */
  function setSSEStatus(kind, label) {
    const pill = $("sse-pill");
    const dot = $("sse-dot");
    const lbl = $("sse-label");
    if (!pill || !dot || !lbl) return;
    pill.className = "pill " + (kind === "ok" ? "pill-ok" : kind === "danger" ? "pill-danger" : kind === "warn" ? "pill-warn" : "pill-muted");
    dot.className = "status-dot " + (kind === "ok" ? "" : kind);
    lbl.textContent = label;
  }

  function formatExecutionMode(mode) {
    return mode === "host" ? "Host CLI" : "Sandbox (bwrap)";
  }

  function updateSidebarPolicy(s) {
    const setBadge = (id, on) => {
      const el = $(id);
      if (!el) return;
      el.textContent = on ? "On" : "Off";
      el.className = "pill " + (on ? "pill-ok" : "pill-muted");
    };
    if (typeof s.execution_mode === "string" && s.execution_mode) {
      const isHost = s.execution_mode === "host";
      const modePill = $("mode-pill");
      if (modePill) {
        modePill.textContent = formatExecutionMode(s.execution_mode);
        modePill.className = "pill " + (isHost ? "pill-warn" : "pill-ok");
      }
      const sideMode = $("side-mode");
      if (sideMode) {
        sideMode.textContent = isHost ? "Host CLI" : "Sandbox";
        sideMode.className = "pill " + (isHost ? "pill-warn" : "pill-ok");
      }
    }
    if (typeof s.allow_git === "boolean") setBadge("side-git", s.allow_git);
    if (typeof s.allow_network === "boolean") setBadge("side-net", s.allow_network);
    if (typeof s.allow_gpu === "boolean") setBadge("side-gpu", s.allow_gpu);
  }

  function applySSEState(s) {
    const wasDisconnected = !state.sseConnected;
    state.lastSSE = Date.now();
    state.sseConnected = true;
    if (wasDisconnected && state.page === "jobs" && state.selectedJobId && state.jobLogHasNetworkError) {
      fetchJobLog(false);
    }
    const wasStopped = state.stopped || state.stopping;
    state.stopped = Boolean(s.stopped);
    state.stopping = Boolean(s.stopping);

    if ($("uptime-pill") && typeof s.uptime_sec === "number") {
      $("uptime-pill").textContent = "Up " + fmtUptime(s.uptime_sec);
    }
    if ($("nav-jobs-count") && typeof s.jobs_running === "number") {
      $("nav-jobs-count").textContent = String(s.jobs_running + (s.jobs_queued || 0));
    }
    if (state.page === "teamboard" && !document.hidden && Date.now() - state.tbLastRefresh >= 2000) {
      loadTeamBoard(true);
    }
    updateSidebarPolicy(s);

    const estopBtn = $("btn-emergency-stop");
    const clearBtn = $("btn-emergency-clear");
    if (state.stopping) {
      setSSEStatus("danger", "Stopping runtime…");
      if (estopBtn) { estopBtn.disabled = true; estopBtn.textContent = "Stopping…"; }
      if (clearBtn) { clearBtn.classList.add("hidden"); clearBtn.disabled = true; }
    } else if (state.stopped) {
      setSSEStatus("danger", "Emergency stopped");
      if (estopBtn) { estopBtn.disabled = true; estopBtn.textContent = "Stopped"; }
      if (clearBtn) { clearBtn.classList.remove("hidden"); clearBtn.disabled = false; }
      showGlobalBanner("danger", "<strong>Emergency stop active.</strong> Mutating operations and new jobs are halted. Click <strong>Clear emergency stop</strong> to recover locally, or restart with <code>gemini-harness serve --reset-job-stop</code>.");
    } else {
      setSSEStatus("ok", "Runtime online");
      if (estopBtn) { estopBtn.disabled = false; estopBtn.textContent = "Emergency stop"; }
      if (clearBtn) { clearBtn.classList.add("hidden"); clearBtn.disabled = false; }
      if (wasStopped) hideGlobalBanner();
    }
  }

  function connectSSE() {
    if (typeof EventSource === "undefined") {
      setSSEStatus("muted", "SSE unavailable");
      return;
    }
    const es = new EventSource("/api/events");
    es.addEventListener("state", (ev) => {
      try {
        applySSEState(JSON.parse(ev.data));
      } catch (_) {}
    });
    es.onerror = () => {
      state.sseConnected = false;
      if (es.readyState === EventSource.CLOSED) {
        setSSEStatus("danger", "Disconnected");
      } else {
        setSSEStatus("warn", "Reconnecting…");
      }
    };
    setInterval(() => {
      if (state.sseConnected && Date.now() - state.lastSSE > 10000) {
        setSSEStatus("warn", "Stale telemetry");
      }
    }, 4000);
  }

  /* ---------------- 1. OVERVIEW ---------------- */
  function renderMeter(label, value, max, text) {
    const pct = max > 0 ? Math.min(100, Math.max(0, (value / max) * 100)) : 0;
    const cls = pct >= 90 ? "danger" : pct >= 75 ? "warn" : "";
    return '<div class="meter-row">' +
      '<div class="meter-meta"><span>' + esc(label) + '</span><span class="mono">' + esc(text) + '</span></div>' +
      '<div class="meter-track"><div class="meter-fill ' + cls + '" style="width:' + pct.toFixed(1) + '%"></div></div>' +
      '</div>';
  }

  async function loadOverview() {
    try {
      const d = await apiGet("/api/overview");
      const jobs = Array.isArray(d.jobs) ? d.jobs : [];
      const projects = Array.isArray(d.projects) ? d.projects : [];
      const running = jobs.filter((j) => j.status === "running").length;
      const queued = jobs.filter((j) => j.status === "queued").length;
      if ($("nav-projects-count")) $("nav-projects-count").textContent = String(projects.length);
      if ($("nav-jobs-count")) $("nav-jobs-count").textContent = String(running + queued);

      const host = d.host || {};
      const memTotal = Number(host.mem_total_mb) || 0;
      const memAvail = Number(host.mem_available_mb != null ? host.mem_available_mb : host.mem_free_mb) || 0;
      const memUsed = Math.max(0, memTotal - memAvail);
      const loadStr = host.load_1m != null ? Number(host.load_1m).toFixed(2) + " / " + Number(host.load_5m).toFixed(2) : "—";

      const execMode = d.execution_mode || (d.health && d.health.execution_mode) || "sandbox";
      const kpis = $("overview-kpis");
      if (kpis) {
        kpis.innerHTML =
          '<div class="panel"><div class="kpi-label">Runtime</div><div class="kpi-value">' + (d.health && d.health.emergency_stop ? "Stopped" : "Online") + '</div><div class="kpi-sub">' + esc(formatExecutionMode(execMode)) + ' · Up ' + esc(fmtUptime(d.uptime_sec)) + '</div></div>' +
          '<div class="panel"><div class="kpi-label">Jobs</div><div class="kpi-value">' + running + ' running</div><div class="kpi-sub">' + queued + ' queued · ' + jobs.length + ' recent</div></div>' +
          '<div class="panel"><div class="kpi-label">Host CPU / RAM</div><div class="kpi-value">' + esc(host.cpu_count || "?") + ' cores</div><div class="kpi-sub">Load ' + esc(loadStr) + (memTotal ? ' · ' + Math.round(memUsed / 1024 * 10) / 10 + '/' + Math.round(memTotal / 1024 * 10) / 10 + ' GiB' : '') + '</div></div>' +
          '<div class="panel"><div class="kpi-label">Projects</div><div class="kpi-value">' + projects.length + '</div><div class="kpi-sub truncate" title="' + esc(d.workspace_root) + '">' + esc(d.workspace_root) + '</div></div>';
      }

      let telHTML = "";
      if (host.cpu_count) {
        telHTML += '<div class="muted" style="margin-bottom:6px;">CPU cores: <strong class="mono">' + esc(host.cpu_count) + '</strong> · Load avg (1m/5m/15m): <strong class="mono">' +
          (host.load_1m != null ? [host.load_1m, host.load_5m, host.load_15m].map((n) => Number(n).toFixed(2)).join(" / ") : "unavailable") + '</strong></div>';
      }
      if (memTotal > 0) {
        telHTML += renderMeter("Host RAM", memUsed, memTotal, (memUsed / 1024).toFixed(1) + " / " + (memTotal / 1024).toFixed(1) + " GiB");
      }
      if (host.disk_total_gb > 0) {
        telHTML += renderMeter("Workspace Disk", Number(host.disk_used_gb) || 0, Number(host.disk_total_gb), (Number(host.disk_used_gb) || 0).toFixed(1) + " / " + Number(host.disk_total_gb).toFixed(1) + " GB");
      }
      const gpuData = d.gpu || {};
      const gpus = Array.isArray(gpuData.gpus) ? gpuData.gpus : [];
      if (gpus.length > 0) {
        for (const g of gpus) {
          const name = g.name || "GPU";
          if (g.utilization_gpu_pct != null) {
            telHTML += renderMeter(name + " util", Number(g.utilization_gpu_pct), 100, g.utilization_gpu_pct + "%" + (g.temperature_c != null ? " · " + g.temperature_c + "°C" : ""));
          }
          if (g.memory_total_mb > 0 && g.memory_used_mb != null) {
            telHTML += renderMeter(name + " VRAM", Number(g.memory_used_mb), Number(g.memory_total_mb), g.memory_used_mb + " / " + g.memory_total_mb + " MiB");
          }
        }
        $("ov-tel-status").textContent = gpus.length + " GPU(s)";
        $("ov-tel-status").className = "pill pill-ok";
      } else {
        telHTML += '<p class="muted" style="margin-top:10px;">GPU: ' + esc(gpuData.gpu_error || "No NVIDIA GPU detected or GPU telemetry unavailable.") + '</p>';
        $("ov-tel-status").textContent = "Host only";
        $("ov-tel-status").className = "pill pill-muted";
      }
      $("overview-telemetry").innerHTML = telHTML || '<div class="empty-state">Telemetry unavailable.</div>';

      const diags = Array.isArray(d.diagnostics) ? d.diagnostics : [];
      $("overview-diagnostics").innerHTML = diags.map((item) => {
        const lvl = item.level || "ok";
        const btn = item.action ? '<button type="button" class="btn btn-sm" data-nav="' + esc(item.action) + '">Inspect</button>' : "";
        return '<div class="diag-item ' + esc(lvl) + '"><div><strong>' + esc(item.title) + '</strong><div class="muted">' + esc(item.detail) + '</div></div>' + btn + '</div>';
      }).join("") || '<div class="empty-state">No diagnostics reported.</div>';

      $("overview-jobs").innerHTML = jobs.length === 0
        ? '<div class="empty-state">No jobs recorded yet.</div>'
        : '<table class="data-table"><thead><tr><th>Job</th><th>Status</th><th>Exit</th></tr></thead><tbody>' +
          jobs.slice(0, 8).map((j) =>
            '<tr class="selectable" data-open-job="' + esc(j.id) + '"><td>' + renderJobLabel(j) + '</td>' +
            '<td><span class="pill ' + statusPillClass(j.status) + '">' + esc(j.status) + '</span></td>' +
            '<td class="mono">' + (j.exit_code != null ? esc(j.exit_code) : "—") + '</td></tr>'
          ).join("") + '</tbody></table>';

      if ($("overview-projects-count")) {
        $("overview-projects-count").textContent = projects.length > 8 ? ("8 of " + projects.length) : String(projects.length);
      }
      $("overview-projects").innerHTML = projects.length === 0
        ? '<div class="empty-state">No projects registered.</div>'
        : '<table class="data-table"><thead><tr><th>Project</th><th>Root</th></tr></thead><tbody>' +
          projects.slice(0, 8).map((p) =>
            '<tr><td><strong>' + esc(p.name || p.project_id) + '</strong></td><td class="mono truncate" title="' + esc(p.root_path) + '">' + esc(p.root_path) + '</td></tr>'
          ).join("") + '</tbody></table>';
    } catch (err) {
      $("overview-diagnostics").innerHTML = '<div class="diag-item danger"><div><strong>Failed to load overview</strong><div class="muted">' + esc(err.message) + '</div></div></div>';
    }
  }

  /* ---------------- 2. PROJECTS ---------------- */
  async function loadProjects() {
    const wrap = $("projects-list");
    try {
      const d = await apiGet("/api/projects");
      const projects = Array.isArray(d.projects) ? d.projects : [];
      if ($("projects-count-pill")) $("projects-count-pill").textContent = String(projects.length);
      if ($("nav-projects-count")) $("nav-projects-count").textContent = String(projects.length);

      if (projects.length === 0) {
        wrap.innerHTML = '<div class="empty-state">No repositories registered yet. Use the form above to register a workspace project.</div>';
        return;
      }
      wrap.innerHTML = '<table class="data-table"><thead><tr><th>Project</th><th>Git &amp; Branch</th><th>Worktrees</th><th>Jobs</th><th>Actions</th></tr></thead><tbody>' +
        projects.map((p) => {
          const g = p.git || {};
          const gitCell = g.is_git
            ? '<div><span class="mono">' + esc(g.branch || "HEAD") + '</span> <span class="muted mono">' + esc(g.commit || "") + '</span></div>' +
              '<div><span class="pill ' + (g.dirty ? "pill-warn" : "pill-ok") + '">' + (g.dirty ? (g.changed_files + " modified") : "clean") + '</span></div>'
            : '<span class="pill pill-muted">Non-Git</span>';
          const wts = Array.isArray(g.worktrees) ? g.worktrees : [];
          const wtCell = wts.length > 0
            ? '<span class="mono">' + wts.length + '</span> <span class="muted">' + esc(wts.map((w) => w.branch || "detached").slice(0, 3).join(", ")) + '</span>'
            : '<span class="muted">—</span>';
          const pJobs = Array.isArray(p.jobs) ? p.jobs : [];
          const running = pJobs.filter((j) => j.status === "running" || j.status === "queued" || j.status === "starting").length;
          const projTitle = p.name || p.project_id;
          const showRootSub = p.root_path && p.root_path !== projTitle;
          return '<tr>' +
            '<td><div><strong>' + esc(projTitle) + '</strong></div>' + (showRootSub ? '<div class="mono muted">' + esc(p.root_path) + '</div>' : '') + '</td>' +
            '<td>' + gitCell + '</td>' +
            '<td>' + wtCell + '</td>' +
            '<td class="mono">' + running + ' active / ' + pJobs.length + ' total</td>' +
            '<td><div class="toolbar">' +
              '<button type="button" class="btn btn-sm" data-proj-refresh="' + esc(p.project_id) + '">Refresh</button>' +
              '<button type="button" class="btn btn-danger btn-sm" data-proj-delete="' + esc(p.project_id) + '">Remove</button>' +
            '</div></td></tr>';
        }).join("") + '</tbody></table>';
    } catch (err) {
      wrap.innerHTML = '<div class="diag-item danger"><div><strong>Failed to load projects</strong><div class="muted">' + esc(err.message) + '</div></div></div>';
    }
  }

  /* ---------------- 3. JOBS & FIXED CURSOR LOGS ---------------- */
  function renderJobsTable() {
    const wrap = $("jobs-table-wrap");
    if (!wrap) return;
    const all = state.jobsCache || [];
    const q = (state.jobsSearch || "").trim().toLowerCase();
    const jobs = q
      ? all.filter((j) =>
          (String(j.id || "") + " " + String(j.name || "") + " " + String(j.command || "") + " " + String(j.status || ""))
            .toLowerCase()
            .includes(q)
        )
      : all;
    if ($("jobs-total-pill")) {
      $("jobs-total-pill").textContent = jobs.length === all.length ? String(all.length) : (jobs.length + " / " + all.length);
    }
    if (jobs.length === 0) {
      wrap.innerHTML = '<div class="empty-state">No jobs match the current filter.</div>';
      return;
    }
    wrap.innerHTML = '<table class="data-table"><thead><tr><th>Job</th><th>Status</th><th>PID</th><th>Exit</th></tr></thead><tbody>' +
      jobs.map((j) => {
        const sel = j.id === state.selectedJobId ? " selected" : "";
        return '<tr class="selectable' + sel + '" data-select-job="' + esc(j.id) + '" data-job-status="' + esc(j.status) + '">' +
          '<td>' + renderJobLabel(j) + '</td>' +
          '<td><span class="pill ' + statusPillClass(j.status) + '">' + esc(j.status) + '</span></td>' +
          '<td class="mono">' + (j.pid || "—") + '</td>' +
          '<td class="mono">' + (j.exit_code != null ? esc(j.exit_code) : "—") + '</td></tr>';
      }).join("") + '</tbody></table>';
  }

  async function loadJobs() {
    const wrap = $("jobs-table-wrap");
    const status = $("jobs-status-filter") ? $("jobs-status-filter").value : "all";
    try {
      const d = await apiGet("/api/jobs?status=" + encodeURIComponent(status) + "&limit=100");
      const jobs = Array.isArray(d.jobs) ? d.jobs : [];
      state.jobsCache = jobs;

      const adm = d.admission || {};
      const admBanner = $("jobs-admission-banner");
      if (admBanner) {
        if (adm.accepting === false) {
          admBanner.classList.remove("hidden");
          $("jobs-admission-text").textContent = "Job admission paused: " + (adm.error || "Inspect jobs and resume admission when ready.");
        } else {
          admBanner.classList.add("hidden");
        }
      }

      renderJobsTable();

      if (!state.selectedJobId && jobs.length > 0) {
        selectJob(jobs[0].id);
      }
    } catch (err) {
      wrap.innerHTML = '<div class="diag-item danger"><div><strong>Failed to load jobs</strong><div class="muted">' + esc(err.message) + '</div></div></div>';
    }
  }

  function selectJob(jobID) {
    state.selectedJobId = jobID;
    state.jobLogCursor = null;
    $("job-log-output").textContent = "Loading log for " + jobID + "…";
    $("job-log-error").classList.add("hidden");
    $("btn-job-log-refresh").disabled = false;
    $("btn-job-log-tail").disabled = false;
    document.querySelectorAll("tr[data-select-job]").forEach((tr) => {
      tr.classList.toggle("selected", tr.dataset.selectJob === jobID);
    });
    fetchJobLog(false);
  }

  async function fetchJobLog(incremental) {
    if (!state.selectedJobId || state.unloading) return;
    if (incremental && (state.page !== "jobs" || document.hidden)) return;
    const errBox = $("job-log-error");
    const outBox = $("job-log-output");
    if (state.jobLogAbort) {
      try { state.jobLogAbort.abort(); } catch (_) {}
    }
    const controller = typeof AbortController !== "undefined" ? new AbortController() : null;
    state.jobLogAbort = controller;
    const reqSeq = ++state.jobLogReqSeq;
    const requestedJobId = state.selectedJobId;
    let url = "/api/jobs/output?id=" + encodeURIComponent(requestedJobId) + "&tail_lines=200";
    if (incremental && state.jobLogCursor != null) {
      url += "&cursor=" + encodeURIComponent(String(state.jobLogCursor));
    }
    try {
      const d = await apiGet(url, { signal: controller ? controller.signal : undefined, retries: 2 });
      if (reqSeq !== state.jobLogReqSeq || requestedJobId !== state.selectedJobId) return;
      state.jobLogHasNetworkError = false;
      errBox.classList.add("hidden");
      const status = d.status || "unknown";
      $("job-log-title").textContent = (d.name || state.selectedJobId) + " (" + status + ")";
      const exitPart = d.exit_code != null ? " · exit " + d.exit_code : "";
      const sizePart = d.log_size != null ? " · " + d.log_size + " bytes" : "";
      const truncPart = d.truncated ? " · truncated" : "";
      $("job-log-meta").textContent = state.selectedJobId + exitPart + sizePart + truncPart;

      const active = status === "starting" || status === "running" || status === "queued";
      $("btn-job-stop").disabled = !active;

      const metricsEl = $("job-log-metrics");
      const m = d.metrics || {};
      const keys = Object.keys(m);
      metricsEl.innerHTML = keys.length > 0
        ? keys.slice(0, 8).map((k) => '<span class="pill mono" style="margin-right:6px;">' + esc(k) + "=" + esc(m[k]) + '</span>').join("")
        : "";

      const chunk = typeof d.tail === "string"
        ? d.tail
        : (Array.isArray(d.tail_lines) ? d.tail_lines.join("\n") : "");

      if (incremental && state.jobLogCursor != null) {
        if (chunk) {
          outBox.textContent = (outBox.textContent === "(no output yet)" ? "" : outBox.textContent + "\n") + chunk;
          outBox.scrollTop = outBox.scrollHeight;
        }
      } else {
        outBox.textContent = chunk || "(no output yet)";
        outBox.scrollTop = outBox.scrollHeight;
      }

      if (typeof d.next_cursor === "number") {
        state.jobLogCursor = d.next_cursor;
      }
      if (!active && state.jobLogAutoTail) {
        toggleJobAutoTail(false);
      }
    } catch (err) {
      if (state.unloading || reqSeq !== state.jobLogReqSeq || (err && err.name === "AbortError")) {
        return;
      }
      if (isNetworkFetchError(err)) {
        state.jobLogHasNetworkError = true;
      }
      errBox.textContent = "Log retrieval failed: " + err.message;
      errBox.classList.remove("hidden");
    }
  }

  function toggleJobAutoTail(force) {
    const next = typeof force === "boolean" ? force : !state.jobLogAutoTail;
    state.jobLogAutoTail = next;
    $("btn-job-log-tail").textContent = "Auto-tail: " + (next ? "On" : "Off");
    if (state.jobLogTimer) {
      clearInterval(state.jobLogTimer);
      state.jobLogTimer = null;
    }
    if (next) {
      state.jobLogTimer = setInterval(() => fetchJobLog(true), 2000);
    }
  }

  /* ---------------- 4. EXTENSIONS ---------------- */
  async function loadExtensions() {
    try {
      const d = await apiGet("/api/extensions");
      const pi = d.pi || {};
      const pill = $("ext-status-pill");
      pill.textContent = d.enabled ? "Enabled" : "Disabled";
      pill.className = "pill " + (d.enabled ? "pill-ok" : "pill-muted");
      $("btn-ext-reload").disabled = !d.enabled;

      const exts = Array.isArray(pi.extensions) ? pi.extensions : [];
      const errs = Array.isArray(pi.errors) ? pi.errors : [];
      let sumHTML = '<div class="muted" style="margin-bottom:8px;">Configured paths: <span class="mono">' +
        esc((d.config_paths || []).join(", ") || "(default discovery)") + '</span></div>';
      if (!d.enabled) {
        sumHTML += '<div class="empty-state">Pi extension runtime is disabled. Enable <code>enable_pi_extensions</code> in Settings and restart to load extensions. Compatibility checks remain available on the right.</div>';
      } else if (exts.length === 0) {
        sumHTML += '<div class="empty-state">Pi extension runtime is enabled, but no extensions were discovered.</div>';
      } else {
        sumHTML += '<table class="data-table"><thead><tr><th>Extension</th><th>Path</th></tr></thead><tbody>' +
          exts.map((e) => '<tr><td><strong>' + esc(e.name || e.id || "extension") + '</strong></td><td class="mono muted">' + esc(e.path || "") + '</td></tr>').join("") +
          '</tbody></table>';
      }
      if (errs.length > 0) {
        sumHTML += '<div class="diag-list" style="margin-top:10px;">' + errs.map((e) => '<div class="diag-item danger"><span class="mono">' + esc(e) + '</span></div>').join("") + '</div>';
      }
      $("ext-summary").innerHTML = sumHTML;

      const tools = Array.isArray(pi.tools) ? pi.tools : [];
      const cmds = Array.isArray(pi.commands) ? pi.commands : [];
      const hooks = Array.isArray(pi.hooks) ? pi.hooks : [];
      let capHTML = '<div style="margin-bottom:10px;"><span class="pill pill-muted">Tools: ' + tools.length + '</span> <span class="pill pill-muted">Commands: ' + cmds.length + '</span> <span class="pill pill-muted">Hooks: ' + hooks.length + '</span></div>';
      if (tools.length + cmds.length + hooks.length === 0) {
        capHTML += '<div class="empty-state">No registered Pi tools, commands, or hooks.</div>';
      } else {
        capHTML += '<table class="data-table"><thead><tr><th>Type</th><th>Name</th><th>Detail</th></tr></thead><tbody>' +
          tools.map((t) => '<tr><td><span class="pill pill-ok">Tool</span></td><td class="mono">pi:' + esc(t.name) + '</td><td class="muted">' + esc(t.description || "") + '</td></tr>').join("") +
          cmds.map((c) => '<tr><td><span class="pill pill-muted">Command</span></td><td class="mono">' + esc(c.name) + '</td><td class="muted">' + esc(c.description || "") + '</td></tr>').join("") +
          hooks.map((h) => '<tr><td><span class="pill pill-warn">Hook</span></td><td class="mono">' + esc(h.event || h.name || h) + '</td><td class="muted">' + esc(h.extension || "") + '</td></tr>').join("") +
          '</tbody></table>';
      }
      $("ext-capabilities").innerHTML = capHTML;

      const skillsObj = d.skills || {};
      const skills = Array.isArray(skillsObj.skills) ? skillsObj.skills : [];
      state.extSkills = skills;
      if (d.skills_error) {
        if ($("ext-skills-count")) $("ext-skills-count").textContent = "0";
        $("ext-skills").innerHTML = '<div class="diag-item warning"><div><strong>Skills unavailable</strong><div class="muted">' + esc(d.skills_error) + '</div></div></div>';
      } else {
        renderExtSkills();
      }
    } catch (err) {
      $("ext-summary").innerHTML = '<div class="diag-item danger"><div><strong>Failed to load extensions</strong><div class="muted">' + esc(err.message) + '</div></div></div>';
    }
  }

  function renderExtSkills() {
    const wrap = $("ext-skills");
    if (!wrap) return;
    const all = state.extSkills || [];
    const q = (state.extSkillsSearch || "").trim().toLowerCase();
    const filtered = q
      ? all.filter((s) =>
          (String(s.name || "") + " " + String(s.scope || s.source || "") + " " + String(s.description || ""))
            .toLowerCase()
            .includes(q)
        )
      : all;
    if ($("ext-skills-count")) {
      $("ext-skills-count").textContent = filtered.length === all.length ? String(all.length) : (filtered.length + " / " + all.length);
    }
    if (all.length === 0) {
      wrap.innerHTML = '<div class="empty-state">No workspace skills installed.</div>';
    } else if (filtered.length === 0) {
      wrap.innerHTML = '<div class="empty-state">No skills match "' + esc(state.extSkillsSearch) + '".</div>';
    } else {
      wrap.innerHTML = '<table class="data-table"><thead><tr><th>Skill</th><th>Scope</th><th>Description</th></tr></thead><tbody>' +
        filtered.map((s) => '<tr><td class="mono"><strong>' + esc(s.name) + '</strong></td><td><span class="pill pill-muted">' + esc(s.scope || s.source || "workspace") + '</span></td><td class="muted">' + esc(s.description || "") + '</td></tr>').join("") +
        '</tbody></table>';
    }
  }

  /* ---------------- 5. CONNECTIONS ---------------- */
  const clientSnippetState = {
    catalog: [],
    endpoint: "",
    currentSnippet: "",
    currentCLICommand: "",
  };

  async function loadClientCatalog() {
    const targetSel = $("client-snippet-target");
    if (!targetSel) return;
    if (clientSnippetState.catalog.length > 0) {
      await loadClientSnippet();
      return;
    }
    try {
      const d = await apiGet("/api/connections/clients");
      clientSnippetState.catalog = d.clients || [];
      targetSel.innerHTML = clientSnippetState.catalog
        .map((c) => '<option value="' + esc(c.target) + '">' + esc(c.display_name) + '</option>')
        .join("");
      syncClientSnippetSelectors();
      await loadClientSnippet();
    } catch (err) {
      const codeEl = $("client-snippet-code");
      if (codeEl) codeEl.textContent = "Failed to load client list: " + err.message;
    }
  }

  function syncClientSnippetSelectors() {
    const targetSel = $("client-snippet-target");
    const transportSel = $("client-snippet-transport");
    const scopeSel = $("client-snippet-scope");
    if (!targetSel || !transportSel || !scopeSel) return;
    const info = clientSnippetState.catalog.find((c) => c.target === targetSel.value);
    if (!info) return;

    const prevTransport = transportSel.value;
    const transports = info.transports || ["stdio"];
    transportSel.innerHTML = transports
      .map((t) => '<option value="' + esc(t) + '">' + esc(t) + '</option>')
      .join("");
    transportSel.value = transports.includes(prevTransport) ? prevTransport : (info.default_transport || transports[0]);

    const prevScope = scopeSel.value;
    const scopes = info.scopes || ["user"];
    scopeSel.innerHTML = scopes
      .map((s) => '<option value="' + esc(s) + '">' + esc(s) + '</option>')
      .join("");
    scopeSel.value = scopes.includes(prevScope) ? prevScope : (info.default_scope || scopes[0]);
  }

  async function loadClientSnippet() {
    const targetSel = $("client-snippet-target");
    const transportSel = $("client-snippet-transport");
    const scopeSel = $("client-snippet-scope");
    const codeEl = $("client-snippet-code");
    const metaEl = $("client-snippet-meta");
    const notesEl = $("client-snippet-notes");
    const cmdBtn = $("btn-client-copy-cmd");
    if (!targetSel || !codeEl) return;

    const params = new URLSearchParams();
    if (targetSel.value) params.set("target", targetSel.value);
    if (transportSel && transportSel.value) params.set("transport", transportSel.value);
    if (scopeSel && scopeSel.value) params.set("scope", scopeSel.value);
    if (clientSnippetState.endpoint) params.set("url", clientSnippetState.endpoint);

    try {
      const d = await apiGet("/api/connections/client-snippet?" + params.toString());
      const s = d.snippet || {};
      clientSnippetState.currentSnippet = s.snippet || "";
      clientSnippetState.currentCLICommand = s.cli_command || "";
      codeEl.textContent = clientSnippetState.currentSnippet || "(empty snippet)";

      const metaParts = [];
      if (s.config_path) metaParts.push('<span>Config path: <code class="mono">' + esc(s.config_path) + '</code></span>');
      if (s.cli_command) metaParts.push('<span>CLI: <code class="mono">' + esc(s.cli_command) + '</code></span>');
      if (metaEl) metaEl.innerHTML = metaParts.join(" · ");
      if (cmdBtn) cmdBtn.disabled = !clientSnippetState.currentCLICommand;

      const notes = s.notes || [];
      if (notesEl) {
        notesEl.innerHTML = notes.length > 0
          ? notes.map((n) => '<div>• ' + esc(n) + '</div>').join("")
          : "";
      }
    } catch (err) {
      clientSnippetState.currentSnippet = "";
      clientSnippetState.currentCLICommand = "";
      codeEl.textContent = "Failed to render snippet: " + err.message;
      if (cmdBtn) cmdBtn.disabled = true;
    }
  }

  async function copyClientText(text, label) {
    const statusEl = $("client-snippet-status");
    if (!text) return;
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(text);
      } else {
        const ta = document.createElement("textarea");
        ta.value = text;
        ta.style.position = "fixed";
        ta.style.opacity = "0";
        document.body.appendChild(ta);
        ta.select();
        document.execCommand("copy");
        ta.remove();
      }
      if (statusEl) {
        statusEl.textContent = label + " copied";
        setTimeout(() => { if (statusEl.textContent === label + " copied") statusEl.textContent = ""; }, 2000);
      }
    } catch (err) {
      if (statusEl) statusEl.textContent = "Copy failed: " + err.message;
    }
  }

  async function loadConnections() {
    const grid = $("connections-grid");
    try {
      const d = await apiGet("/api/connections");
      const mcp = d.mcp || {};
      const oauth = d.oauth || {};
      const cdp = d.cdp || {};
      const desk = d.desktop || {};
      const sess = d.sessions || {};
      if (mcp.endpoint && (mcp.endpoint.startsWith("http://") || mcp.endpoint.startsWith("https://"))) {
        clientSnippetState.endpoint = mcp.endpoint;
      }

      grid.innerHTML =
        '<div class="panel"><div class="panel-header"><h2>MCP Gateway</h2><span class="pill ' + statusPillClass(mcp.status) + '">' + esc(mcp.status || "unknown") + '</span></div>' +
          '<table class="data-table"><tbody>' +
          '<tr><td class="muted">Endpoint</td><td class="mono">' + esc(mcp.endpoint) + '</td></tr>' +
          '<tr><td class="muted">Bind</td><td class="mono">' + esc(mcp.bind) + '</td></tr>' +
          '<tr><td class="muted">Tool mode</td><td class="mono">' + esc(mcp.tool_mode) + ' (structured: ' + esc(mcp.structured_output) + ')</td></tr>' +
          '<tr><td class="muted">Cloudflare proxy</td><td class="mono">' + (mcp.trust_cloudflare ? "Trusted" : "Direct") + '</td></tr>' +
          '</tbody></table></div>' +

        '<div class="panel"><div class="panel-header"><h2>OAuth &amp; Identity</h2><span class="pill pill-ok">Required</span></div>' +
          '<p class="muted" style="margin:0 0 8px;">' + esc(oauth.identity_boundary || "") + '</p>' +
          '<table class="data-table"><tbody>' +
          '<tr><td class="muted">Redirect URIs</td><td class="mono">' + esc((oauth.static_redirect_uris || []).join(", ") || "(dynamic / default)") + '</td></tr>' +
          '<tr><td class="muted">Discovery</td><td class="mono">' + esc((oauth.metadata_paths || []).join(", ")) + '</td></tr>' +
          '</tbody></table></div>' +

        '<div class="panel"><div class="panel-header"><h2>Chrome DevTools (CDP)</h2><span class="pill ' + statusPillClass(cdp.status) + '">' + esc(cdp.status || "unknown") + '</span></div>' +
          '<table class="data-table"><tbody>' +
          '<tr><td class="muted">Loopback URL</td><td class="mono">' + esc(cdp.url || "(not configured)") + '</td></tr>' +
          '<tr><td class="muted">Probe</td><td class="mono">' + (cdp.reachable ? "Connected (" + cdp.latency_ms + "ms)" : esc(cdp.error || "Not reachable")) + '</td></tr>' +
          (cdp.browser ? '<tr><td class="muted">Browser</td><td class="mono">' + esc(cdp.browser) + '</td></tr>' : '') +
          '</tbody></table></div>' +

        '<div class="panel"><div class="panel-header"><h2>Desktop, PTY &amp; LSP</h2><span class="pill ' + statusPillClass(desk.status) + '">Desktop: ' + esc(desk.status) + '</span></div>' +
          '<table class="data-table"><tbody>' +
          '<tr><td class="muted">Desktop display</td><td class="mono">' + esc((desk.status === "disabled" || desk.status === "disabled_in_sandbox") ? "— (disabled)" : (desk.display || "—")) + '</td></tr>' +
          '<tr><td class="muted">Active PTY sessions</td><td class="mono">' + esc(sess.pty_active || 0) + '</td></tr>' +
          '<tr><td class="muted">Running LSP servers</td><td class="mono">' + esc(sess.lsp_running || 0) + '</td></tr>' +
          '</tbody></table></div>';
      await loadClientCatalog();
    } catch (err) {
      grid.innerHTML = '<div class="panel"><div class="diag-item danger"><div><strong>Failed to probe connections</strong><div class="muted">' + esc(err.message) + '</div></div></div></div>';
    }
  }

  /* ---------------- 6. SETTINGS (CANONICAL 40-KEY SCHEMA) ---------------- */
  function valuesEqual(a, b) {
    return JSON.stringify(a) === JSON.stringify(b);
  }

  function showSettingsBanner(kind, text) {
    const el = $("settings-banner");
    if (!el) return;
    el.className = "banner banner-" + kind;
    el.textContent = text;
  }

  function hideSettingsBanner() {
    const el = $("settings-banner");
    if (el) el.classList.add("hidden");
  }

  function updateSettingsToolbar() {
    const dirtyCount = Object.keys(state.settingsDraft).length;
    const pill = $("settings-dirty-pill");
    if (pill) {
      pill.textContent = dirtyCount === 0 ? "No unsaved changes" : dirtyCount + " unsaved change(s)";
      pill.className = "pill " + (dirtyCount === 0 ? "pill-muted" : "pill-warn");
    }
    $("btn-settings-discard").disabled = dirtyCount === 0;
    $("btn-settings-review").disabled = dirtyCount === 0;
  }

  function renderFieldInput(f, curVal) {
    const disabled = f.read_only ? " disabled" : "";
    const id = "cfg-" + f.key;
    if (f.type === "bool") {
      return '<label class="toggle-row" for="' + esc(id) + '"><input type="checkbox" id="' + esc(id) + '" data-cfg-key="' + esc(f.key) + '"' + (curVal ? " checked" : "") + disabled + '><span>' + (curVal ? "Enabled" : "Disabled") + '</span></label>';
    }
    if (f.type === "tri_bool") {
      const v = curVal === null || curVal === undefined ? "unset" : (curVal ? "true" : "false");
      return '<select id="' + esc(id) + '" class="select" data-cfg-key="' + esc(f.key) + '" data-cfg-type="tri_bool"' + disabled + '>' +
        '<option value="unset"' + (v === "unset" ? " selected" : "") + '>Default / Unset</option>' +
        '<option value="true"' + (v === "true" ? " selected" : "") + '>Enabled (true)</option>' +
        '<option value="false"' + (v === "false" ? " selected" : "") + '>Disabled (false)</option>' +
        '</select>';
    }
    if (f.type === "enum" && Array.isArray(f.options)) {
      return '<select id="' + esc(id) + '" class="select" data-cfg-key="' + esc(f.key) + '" data-cfg-type="enum"' + disabled + '>' +
        f.options.map((opt) => '<option value="' + esc(opt) + '"' + (String(curVal) === opt ? " selected" : "") + '>' + esc(opt) + '</option>').join("") +
        '</select>';
    }
    if (f.type === "string_list") {
      const text = Array.isArray(curVal) ? curVal.join("\n") : "";
      return '<textarea id="' + esc(id) + '" class="textarea mono" data-cfg-key="' + esc(f.key) + '" data-cfg-type="string_list" placeholder="' + esc(f.placeholder || "One entry per line") + '"' + disabled + '>' + esc(text) + '</textarea>';
    }
    if (f.type === "int") {
      const minAttr = f.min != null ? ' min="' + esc(f.min) + '"' : "";
      const maxAttr = f.max != null ? ' max="' + esc(f.max) + '"' : "";
      return '<input type="number" id="' + esc(id) + '" class="input mono" data-cfg-key="' + esc(f.key) + '" data-cfg-type="int" value="' + esc(curVal) + '"' + minAttr + maxAttr + disabled + '>';
    }
    return '<input type="text" id="' + esc(id) + '" class="input mono" data-cfg-key="' + esc(f.key) + '" data-cfg-type="string" value="' + esc(curVal == null ? "" : curVal) + '" placeholder="' + esc(f.placeholder || "") + '"' + disabled + '>';
  }

  function renderSettings() {
    const snap = state.settingsSnapshot;
    const container = $("settings-groups");
    if (!snap || !container) return;

    $("settings-rev-pill").textContent = "Rev " + (snap.revision || "absent");
    const q = state.settingsSearch.trim().toLowerCase();

    const byGroup = {};
    for (const f of snap.fields || []) {
      if (!byGroup[f.group]) byGroup[f.group] = [];
      byGroup[f.group].push(f);
    }

    let html = "";
    for (const g of snap.groups || []) {
      const fields = (byGroup[g.id] || []).filter((f) => {
        if (!q) return true;
        return (f.key + " " + f.label + " " + f.description + " " + (f.env_var || "")).toLowerCase().includes(q);
      });
      if (fields.length === 0) continue;
      html += '<section class="panel settings-group">' +
        '<div class="panel-header"><div><h2>' + esc(g.title) + '</h2><p class="muted" style="margin:2px 0 0;">' + esc(g.description) + '</p></div>' +
        (g.live ? '<span class="pill pill-ok">Live reloadable</span>' : '<span class="pill pill-muted">Restart required</span>') +
        '</div><div class="settings-fields">' +
        fields.map((f) => {
          const hasDraft = Object.prototype.hasOwnProperty.call(state.settingsDraft, f.key);
          const curVal = hasDraft ? state.settingsDraft[f.key] : f.persisted_value;
          const errMsg = state.settingsErrors[f.key] || "";
          const tags = [];
          tags.push('<span class="pill ' + (f.live_reloadable ? "pill-ok" : "pill-muted") + '">' + (f.live_reloadable ? "Live" : "Restart") + '</span>');
          if (f.overridden_by_cli) tags.push('<span class="pill pill-warn" title="CLI override active; saved value will not overwrite CLI flag">CLI: ' + esc(f.cli_flag) + '</span>');
          else if (f.overridden_by_env) tags.push('<span class="pill pill-warn" title="Environment override active; never inadvertently persisted">Env: ' + esc(f.env_var) + '</span>');
          else if (f.in_file) tags.push('<span class="pill pill-muted">File</span>');
          else tags.push('<span class="pill pill-muted">Default</span>');
          if (f.pending_restart) tags.push('<span class="pill pill-warn">Pending restart</span>');
          if (f.deprecated) tags.push('<span class="pill pill-danger">Deprecated · Read-only</span>');

          const effDiff = !valuesEqual(f.effective_value, f.persisted_value)
            ? '<div class="field-meta">Effective: ' + esc(JSON.stringify(f.effective_value)) + ' · Persisted: ' + esc(JSON.stringify(f.persisted_value)) + '</div>'
            : '<div class="field-meta">Key: ' + esc(f.key) + ' · Env: ' + esc(f.env_var) + ' · Default: ' + esc(JSON.stringify(f.default)) + '</div>';

          return '<div class="field-card' + (hasDraft ? " dirty" : "") + (errMsg ? " invalid" : "") + '" data-field-card="' + esc(f.key) + '">' +
            '<div class="field-top"><label class="field-label" for="cfg-' + esc(f.key) + '">' + esc(f.label) + '</label><div class="field-tags">' + tags.join("") + '</div></div>' +
            '<p class="field-desc">' + esc(f.description) + '</p>' +
            renderFieldInput(f, curVal) +
            effDiff +
            (errMsg ? '<div class="field-err">' + esc(errMsg) + '</div>' : '') +
            '</div>';
        }).join("") +
        '</div></section>';
    }
    container.innerHTML = html || '<div class="empty-state">No settings match "' + esc(state.settingsSearch) + '".</div>';

    const scope = snap.launch_scope || {};
    const scopeEl = $("settings-launch-scope");
    if (scopeEl) {
      scopeEl.innerHTML = '<table class="data-table"><tbody>' +
        Object.keys(scope).map((k) => '<tr><td class="mono muted">' + esc(k) + '</td><td class="mono">' + esc(scope[k] === "" ? "(unset)" : scope[k]) + '</td></tr>').join("") +
        '</tbody></table>';
    }
    updateSettingsToolbar();
  }

  async function loadSettings() {
    try {
      const snap = await apiGet("/api/settings");
      state.settingsSnapshot = snap;
      state.settingsDraft = {};
      state.settingsErrors = {};
      hideSettingsBanner();
      renderSettings();
    } catch (err) {
      showSettingsBanner("danger", "Failed to load settings: " + err.message);
    }
  }

  function onSettingsInput(ev) {
    const el = ev.target;
    const key = el.dataset && el.dataset.cfgKey;
    if (!key || !state.settingsSnapshot) return;
    const field = (state.settingsSnapshot.fields || []).find((f) => f.key === key);
    if (!field || field.read_only) return;

    let val;
    if (el.type === "checkbox") {
      val = el.checked;
      const span = el.parentElement && el.parentElement.querySelector("span");
      if (span) span.textContent = val ? "Enabled" : "Disabled";
    } else if (el.dataset.cfgType === "tri_bool") {
      val = el.value === "unset" ? null : el.value === "true";
    } else if (el.dataset.cfgType === "int") {
      val = el.value === "" ? "" : Number(el.value);
    } else if (el.dataset.cfgType === "string_list") {
      val = el.value.split("\n").map((s) => s.trim()).filter(Boolean);
    } else {
      val = el.value;
    }

    if (valuesEqual(val, field.persisted_value)) {
      delete state.settingsDraft[key];
    } else {
      state.settingsDraft[key] = val;
    }
    delete state.settingsErrors[key];
    const card = el.closest("[data-field-card]");
    if (card) {
      card.classList.toggle("dirty", Object.prototype.hasOwnProperty.call(state.settingsDraft, key));
      card.classList.remove("invalid");
    }
    updateSettingsToolbar();
  }

  async function openSettingsReview() {
    const modal = $("modal-settings-save");
    const body = $("modal-save-body");
    const confirmBtn = $("btn-confirm-settings-save");
    if (!modal || !state.settingsSnapshot) return;

    body.innerHTML = '<p class="muted">Validating changes against canonical schema…</p>';
    confirmBtn.disabled = true;
    modal.showModal();

    const resp = await apiPost("/api/settings/preview", {
      revision: state.settingsSnapshot.revision,
      patch: state.settingsDraft,
    });
    if (resp.status === 409) {
      body.innerHTML = '<div class="diag-item danger"><div><strong>Conflict detected</strong><div class="muted">' + esc(resp.data.error) + '</div></div></div>';
      return;
    }
    const res = resp.data.result || {};
    const val = res.validation || {};
    state.settingsErrors = val.field_errors || {};

    if (!res.valid) {
      renderSettings();
      let errHTML = '<div class="diag-item danger" style="margin-bottom:10px;"><div><strong>Validation failed</strong></div></div>';
      for (const [k, msg] of Object.entries(state.settingsErrors)) {
        errHTML += '<div class="diff-row"><strong class="mono">' + esc(k) + '</strong>: ' + esc(msg) + '</div>';
      }
      for (const ce of val.cross_errors || []) {
        errHTML += '<div class="diff-row">' + esc(ce) + '</div>';
      }
      body.innerHTML = errHTML;
      return;
    }

    const changes = res.changes || [];
    if (changes.length === 0) {
      body.innerHTML = '<p class="muted">No persisted value changes detected.</p>';
      return;
    }
    let html = "";
    if ((res.live_changed || []).length > 0) {
      html += '<div class="diag-item ok" style="margin-bottom:8px;"><div><strong>Applies live immediately:</strong> <span class="mono">' + esc(res.live_changed.join(", ")) + '</span></div></div>';
    }
    if ((res.restart_required || []).length > 0) {
      html += '<div class="diag-item warning" style="margin-bottom:8px;"><div><strong>Requires manual daemon restart:</strong> <span class="mono">' + esc(res.restart_required.join(", ")) + '</span> (runtime will never auto-restart)</div></div>';
    }
    html += '<div class="diff-list">' + changes.map((c) =>
      '<div class="diff-row"><div><strong class="mono">' + esc(c.key) + '</strong> ' +
      (c.live_reloadable ? '<span class="pill pill-ok">Live</span>' : '<span class="pill pill-muted">Restart</span>') +
      (c.masked_by_env ? ' <span class="pill pill-warn">Masked by Env</span>' : '') +
      (c.masked_by_cli ? ' <span class="pill pill-warn">Masked by CLI</span>' : '') +
      '</div><div class="mono muted" style="margin-top:4px;">' + esc(JSON.stringify(c.old_value)) + ' → <strong>' + esc(JSON.stringify(c.new_value)) + '</strong></div></div>'
    ).join("") + '</div>';
    body.innerHTML = html;
    confirmBtn.disabled = false;
  }

  async function confirmSettingsSave() {
    const modal = $("modal-settings-save");
    const confirmBtn = $("btn-confirm-settings-save");
    confirmBtn.disabled = true;
    const resp = await apiPost("/api/settings/save", {
      revision: state.settingsSnapshot.revision,
      patch: state.settingsDraft,
    });
    modal.close();
    if (!resp.ok) {
      showSettingsBanner("danger", "Save failed: " + (resp.data.error || "Unknown error"));
      if (resp.status === 409) loadSettings();
      return;
    }
    const res = resp.data.result || {};
    await loadSettings();
    const parts = ["Configuration saved atomically."];
    if ((res.live_changed || []).length) parts.push("Live applied: " + res.live_changed.join(", ") + ".");
    if ((res.restart_required || []).length) parts.push("Restart required for: " + res.restart_required.join(", ") + ".");
    showSettingsBanner((res.restart_required || []).length ? "warn" : "ok", parts.join(" "));
  }

  /* ---------------- 7. TEAM BOARD (RFC-0007) ---------------- */
  function tbBoardKey(b) {
    if (!b) return "";
    if (typeof b === "string") return b;
    return String(b.board || b.id || b.name || "");
  }

  function renderTeamBoard() {
    const d = state.tbData || {};
    const enabled = Boolean(d.enabled);
    const pill = $("tb-status-pill");
    const disEl = $("tb-disabled-state");
    const actEl = $("tb-active-content");
    const sel = $("tb-board-select");

    if (pill) {
      pill.textContent = enabled ? "Enabled" : "Disabled";
      pill.className = "pill " + (enabled ? "pill-ok" : "pill-muted");
    }
    if (!enabled) {
      if (disEl) disEl.classList.remove("hidden");
      if (actEl) actEl.classList.add("hidden");
      if (sel) sel.disabled = true;
      if ($("nav-teamboard-count")) $("nav-teamboard-count").textContent = "0";
      return;
    }
    if (disEl) disEl.classList.add("hidden");
    if (actEl) actEl.classList.remove("hidden");

    const boards = Array.isArray(d.boards) ? d.boards : [];
    const boardIds = boards.map(tbBoardKey).filter(Boolean);
    if (state.selectedBoardId && !boardIds.includes(state.selectedBoardId)) {
      state.selectedBoardId = boardIds[0] || "";
    } else if (!state.selectedBoardId && boardIds.length > 0) {
      state.selectedBoardId = boardIds[0];
    }

    if (sel) {
      sel.disabled = boardIds.length === 0;
      sel.innerHTML = boardIds.length === 0
        ? '<option value="">No boards</option>'
        : boardIds.map((id) => '<option value="' + esc(id) + '"' + (id === state.selectedBoardId ? " selected" : "") + '>' + esc(id) + '</option>').join("");
    }

    const activeBoardObj = boards.find((b) => tbBoardKey(b) === state.selectedBoardId) || null;
    const matchBoard = (item) => {
      if (!state.selectedBoardId || !item || !item.board) return true;
      return String(item.board) === state.selectedBoardId;
    };

    const participants = (Array.isArray(activeBoardObj && activeBoardObj.participants) ? activeBoardObj.participants : (Array.isArray(d.participants) ? d.participants.filter(matchBoard) : []));
    const claims = (Array.isArray(activeBoardObj && activeBoardObj.claims) ? activeBoardObj.claims : (Array.isArray(d.claims) ? d.claims.filter(matchBoard) : []));
    const messages = (Array.isArray(activeBoardObj && activeBoardObj.messages) ? activeBoardObj.messages : (Array.isArray(d.messages) ? d.messages.filter(matchBoard) : []));
    state.tbParticipants = participants;

    if ($("nav-teamboard-count")) $("nav-teamboard-count").textContent = String(participants.length);
    if ($("tb-feed-count")) $("tb-feed-count").textContent = String(messages.length);
    if ($("tb-claims-count")) $("tb-claims-count").textContent = String(claims.length);
    if ($("tb-participants-count")) $("tb-participants-count").textContent = String(participants.length);

    const summaryEl = $("tb-boards-summary");
    if (summaryEl) {
      summaryEl.innerHTML =
        '<div class="panel"><div class="kpi-label">Boards</div><div class="kpi-value">' + boards.length + '</div><div class="kpi-sub">' + esc(state.selectedBoardId || "No active board") + '</div></div>' +
        '<div class="panel"><div class="kpi-label">Participants</div><div class="kpi-value">' + participants.length + '</div><div class="kpi-sub">Active identities &amp; MCP instances</div></div>' +
        '<div class="panel"><div class="kpi-label">Active Claims</div><div class="kpi-value">' + claims.length + '</div><div class="kpi-sub">' + messages.length + ' message(s) in feed</div></div>';
    }

    const myHandle = (($("tb-post-sender") && $("tb-post-sender").value) || "operator").trim().toLowerCase();
    const fmtClock = (iso) => {
      if (!iso) return "";
      const dt = new Date(iso);
      if (isNaN(dt.getTime())) return String(iso);
      return dt.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
    };
    const fmtFull = (iso) => {
      if (!iso) return "";
      const dt = new Date(iso);
      if (isNaN(dt.getTime())) return String(iso);
      return dt.toLocaleString();
    };
    const isHumanTarget = (tok) => {
      const t = String(tok || "").replace(/^@+/, "").toLowerCase();
      return t === "human" || t === "operator" || t === "all" || t === "everyone" || (myHandle && t === myHandle);
    };
    const isPingMsg = (m) => {
      if (!m) return false;
      if (m.kind === "blocker") return true;
      if (m.to) {
        for (const tok of String(m.to).split(/[\s,;]+/)) {
          if (isHumanTarget(tok)) return true;
        }
      }
      const body = String(m.body || m.text || "");
      const re = /(?:^|[^A-Za-z0-9_.\-])@([A-Za-z0-9_.\-]+)/g;
      let match;
      while ((match = re.exec(body)) !== null) {
        if (isHumanTarget(match[1])) return true;
      }
      return false;
    };
    const renderRichBody = (text) => {
      const escaped = esc(text);
      return escaped.replace(/(^|[^A-Za-z0-9_.\-])@([A-Za-z0-9_.\-]+)/g, (_, lead, handle) => {
        const cls = isHumanTarget(handle) ? "tb-mention-chip me" : "tb-mention-chip";
        return lead + '<span class="' + cls + '">@' + handle + '</span>';
      });
    };

    const boardKey = state.selectedBoardId || "default";
    const prevMax = state.tbMaxSeqByBoard[boardKey] || 0;
    let curMax = prevMax;
    for (const m of messages) {
      const seq = Number(m.seq || 0);
      if (seq > curMax) curMax = seq;
      if (state.tbSeenInit && seq > prevMax && m.participant_id !== "human" && isPingMsg(m)) {
        showTBToast(m, boardKey);
      }
    }
    state.tbMaxSeqByBoard[boardKey] = curMax;
    state.tbSeenInit = true;

    const feedEl = $("tb-feed");
    if (feedEl) {
      if (messages.length === 0) {
        feedEl.innerHTML = '<div class="empty-state">No messages on this board yet.</div>';
      } else {
        feedEl.innerHTML = messages.map((m) => {
          const seq = Number(m.seq || 0);
          const sender = m.handle || m.sender || m.participant_id || "unknown";
          const principal = m.principal || m.bound_principal || "";
          const kind = m.kind || m.type || "message";
          const ts = m.created_at || m.timestamp || m.ts || "";
          const text = m.body || m.text || m.message || "";
          const refs = Array.isArray(m.refs) ? m.refs : [];
          const isHuman = m.participant_id === "human" || sender.toLowerCase() === myHandle;
          const ping = !isHuman && isPingMsg(m);

          const seenList = [];
          const seenMap = new Set();
          if (Array.isArray(m.seen_by)) {
            for (const s of m.seen_by) {
              if (!s || s.participant_id === m.participant_id) continue;
              const label = (s.handle || s.participant_id || "agent") + (s.seen_at ? " " + fmtClock(s.seen_at) : "");
              seenList.push({ label, title: (s.handle || s.participant_id) + (s.seen_at ? " at " + fmtFull(s.seen_at) : "") });
              seenMap.add(s.participant_id);
            }
          }
          for (const p of participants) {
            const pid = p.participant_id || p.id || "";
            if (!pid || pid === m.participant_id || seenMap.has(pid)) continue;
            if (seq > 0 && Number(p.last_seen_seq || 0) >= seq) {
              const seenTs = p.last_seen_seq_at || p.last_seen || "";
              const label = (p.handle || pid) + (seenTs ? " " + fmtClock(seenTs) : "");
              seenList.push({ label, title: (p.handle || pid) + (seenTs ? " at " + fmtFull(seenTs) : "") });
            }
          }
          const seenHtml = seenList.length > 0
            ? '<span class="tb-seen-pill" title="' + esc(seenList.map((x) => x.title).join("\n")) + '">✓✓ Seen: ' + esc(seenList.map((x) => x.label).join(", ")) + '</span>'
            : '<span class="muted">✓ Unseen</span>';

          const classes = ["tb-msg"];
          if (isHuman) classes.push("tb-msg-human");
          if (ping) classes.push("tb-msg-ping");
          if (kind === "blocker") classes.push("tb-msg-blocker");
          else if (kind === "decision") classes.push("tb-msg-decision");

          return '<div class="' + classes.join(" ") + '" data-tb-seq="' + seq + '">' +
            '<div class="tb-msg-head">' +
              '<div class="tb-msg-meta">' +
                (seq ? '<span class="mono muted">#' + seq + '</span>' : '') +
                '<strong>' + esc(sender) + '</strong>' +
                (principal ? '<span class="mono muted">(' + esc(principal) + ')</span>' : '') +
                '<span class="pill ' + (kind === "blocker" ? "pill-danger" : kind === "decision" ? "pill-warn" : "pill-muted") + '">' + esc(kind) + '</span>' +
                (m.to ? '<span class="pill pill-ok">→ ' + esc(m.to) + '</span>' : '') +
                (m.reply_to ? '<span class="pill pill-muted">↩ #' + esc(m.reply_to) + '</span>' : '') +
              '</div>' +
              (seq ? '<button type="button" class="btn btn-sm" data-tb-reply="' + seq + '" data-tb-reply-handle="' + esc(sender) + '">Reply</button>' : '') +
            '</div>' +
            '<div class="tb-msg-body">' + renderRichBody(text) + '</div>' +
            (refs.length ? '<div class="mono muted" style="margin-top:4px;">Refs: ' + esc(refs.join(", ")) + '</div>' : '') +
            '<div class="tb-msg-foot">' +
              '<div class="tb-msg-times">' +
                '<span title="' + esc(fmtFull(ts)) + '">Sent ' + esc(fmtClock(ts) || ts) + '</span>' +
                seenHtml +
              '</div>' +
            '</div>' +
          '</div>';
        }).join("");
      }
    }

    const claimsEl = $("tb-claims");
    if (claimsEl) {
      if (claims.length === 0) {
        claimsEl.innerHTML = '<div class="empty-state">No active work claims.</div>';
      } else {
        claimsEl.innerHTML = '<table class="data-table"><thead><tr><th>Scope</th><th>Owner</th><th>Lease</th><th>Action</th></tr></thead><tbody>' +
          claims.map((c) => {
            const scope = c.scope || c.key || c.id || "";
            const owner = c.handle || c.owner || c.participant_id || "unknown";
            const exp = c.expires_at || (c.ttl_sec != null ? c.ttl_sec + "s" : "—");
            const brd = c.board || state.selectedBoardId || "";
            return '<tr>' +
              '<td class="mono"><strong>' + esc(scope) + '</strong></td>' +
              '<td><div>' + esc(owner) + '</div>' + (c.participant_id ? '<div class="mono muted">' + esc(c.participant_id) + '</div>' : '') + '</td>' +
              '<td class="mono muted">' + esc(exp) + '</td>' +
              '<td><button type="button" class="btn btn-danger btn-sm" data-tb-revoke-claim="' + esc(scope) + '" data-tb-claim-id="' + esc(c.id || c.claim_id || "") + '" data-tb-board="' + esc(brd) + '">Revoke</button></td>' +
            '</tr>';
          }).join("") + '</tbody></table>';
      }
    }

    const partsEl = $("tb-participants");
    if (partsEl) {
      if (participants.length === 0) {
        partsEl.innerHTML = '<div class="empty-state">No active participants.</div>';
      } else {
        partsEl.innerHTML = '<table class="data-table"><thead><tr><th>Identity</th><th>MCP / Project</th><th>Status</th><th>Action</th></tr></thead><tbody>' +
          participants.map((p) => {
            const pid = p.participant_id || p.id || "";
            const handle = p.handle || p.display_name || pid || "participant";
            const principal = p.principal || p.bound_principal || "";
            const inst = [p.mcp_instance, p.machine, p.project].filter(Boolean).join(" · ") || "local";
            const status = p.status || (p.revoked ? "revoked" : "active");
            const brd = p.board || state.selectedBoardId || "";
            return '<tr>' +
              '<td><div><strong>' + esc(handle) + '</strong></div><div class="mono muted">' + esc(pid) + (principal ? ' · ' + esc(principal) : '') + '</div></td>' +
              '<td class="mono muted">' + esc(inst) + '</td>' +
              '<td><span class="pill ' + statusPillClass(status === "active" ? "ok" : status) + '">' + esc(status) + '</span></td>' +
              '<td><button type="button" class="btn btn-danger btn-sm" data-tb-revoke-member="' + esc(pid) + '" data-tb-principal="' + esc(principal) + '" data-tb-board="' + esc(brd) + '">Revoke</button></td>' +
            '</tr>';
          }).join("") + '</tbody></table>';
      }
    }
  }

  function showTBToast(msg, boardKey) {
    const stack = $("tb-toast-stack");
    if (!stack) return;
    const toast = document.createElement("div");
    toast.className = "tb-toast";
    const sender = msg.handle || msg.participant_id || "agent";
    const snippet = String(msg.body || "").slice(0, 120);
    toast.innerHTML =
      '<div class="tb-toast-head"><strong>' + esc(sender) + ' · #' + esc(boardKey) + '</strong><span class="pill pill-ok">' + esc(msg.kind || "message") + '</span></div>' +
      '<div>' + esc(snippet) + '</div>' +
      '<div class="tb-toast-actions">' +
        '<button type="button" class="btn btn-primary btn-sm" data-toast-jump="' + esc(msg.seq || 0) + '">View</button>' +
        '<button type="button" class="btn btn-sm" data-toast-dismiss="1">Dismiss</button>' +
      '</div>';
    toast.querySelector("[data-toast-jump]").addEventListener("click", () => {
      setPage("teamboard");
      const el = document.querySelector('[data-tb-seq="' + (Number(msg.seq) || 0) + '"]');
      if (el) el.scrollIntoView({ behavior: "smooth", block: "center" });
      toast.remove();
    });
    toast.querySelector("[data-toast-dismiss]").addEventListener("click", () => toast.remove());
    stack.appendChild(toast);
    setTimeout(() => { if (toast.parentNode) toast.remove(); }, 9000);
  }

  function setTBReply(seq, handle) {
    state.tbReplyTo = seq || 0;
    const bar = $("tb-reply-bar");
    const lbl = $("tb-reply-label");
    if (!bar || !lbl) return;
    if (state.tbReplyTo > 0) {
      lbl.textContent = "Replying to #" + state.tbReplyTo + (handle ? " (" + handle + ")" : "");
      bar.classList.remove("hidden");
      const bodyEl = $("tb-post-body");
      if (bodyEl) {
        if (handle && !bodyEl.value.includes("@" + handle)) {
          bodyEl.value = "@" + handle + " " + bodyEl.value;
        }
        bodyEl.focus();
      }
    } else {
      bar.classList.add("hidden");
    }
  }

  function closeTBMentionMenu() {
    state.tbMentionItems = [];
    state.tbMentionRange = null;
    const menu = $("tb-mention-menu");
    if (menu) menu.classList.add("hidden");
  }

  function updateTBMentionMenu() {
    const bodyEl = $("tb-post-body");
    const menu = $("tb-mention-menu");
    if (!bodyEl || !menu) return;
    const pos = bodyEl.selectionStart || 0;
    const before = bodyEl.value.slice(0, pos);
    const m = before.match(/(^|[\s,(])@([A-Za-z0-9_.\-]*)$/);
    if (!m) {
      closeTBMentionMenu();
      return;
    }
    const query = (m[2] || "").toLowerCase();
    const start = pos - m[2].length - 1;
    const seen = new Set();
    const candidates = [];
    for (const p of state.tbParticipants || []) {
      const h = (p.handle || "").trim();
      if (!h || seen.has(h.toLowerCase())) continue;
      seen.add(h.toLowerCase());
      candidates.push({ handle: h, meta: p.role || p.principal || "participant" });
    }
    for (const special of [{ handle: "all", meta: "broadcast to all" }, { handle: "everyone", meta: "broadcast to everyone" }]) {
      if (!seen.has(special.handle)) candidates.push(special);
    }
    const filtered = candidates.filter((c) => c.handle.toLowerCase().includes(query)).slice(0, 8);
    if (filtered.length === 0) {
      closeTBMentionMenu();
      return;
    }
    state.tbMentionItems = filtered;
    state.tbMentionIdx = Math.min(state.tbMentionIdx, filtered.length - 1);
    state.tbMentionRange = { start, end: pos };
    menu.innerHTML = filtered.map((c, idx) =>
      '<button type="button" class="tb-mention-item' + (idx === state.tbMentionIdx ? ' active' : '') + '" data-tb-mention-idx="' + idx + '">' +
        '<span><strong>@' + esc(c.handle) + '</strong></span>' +
        '<span class="mono muted">' + esc(c.meta) + '</span>' +
      '</button>'
    ).join("");
    menu.classList.remove("hidden");
  }

  function applyTBMention(idx) {
    const bodyEl = $("tb-post-body");
    const item = state.tbMentionItems[idx];
    const range = state.tbMentionRange;
    if (!bodyEl || !item || !range) return;
    const val = bodyEl.value;
    const inserted = "@" + item.handle + " ";
    bodyEl.value = val.slice(0, range.start) + inserted + val.slice(range.end);
    const nextPos = range.start + inserted.length;
    bodyEl.setSelectionRange(nextPos, nextPos);
    bodyEl.focus();
    closeTBMentionMenu();
  }

  function extractMentionsForTo(text) {
    const out = [];
    const seen = new Set();
    const re = /(?:^|[^A-Za-z0-9_.\-])@([A-Za-z0-9_.\-]+)/g;
    let m;
    while ((m = re.exec(text)) !== null) {
      const h = m[1];
      const key = h.toLowerCase();
      if (!seen.has(key)) {
        seen.add(key);
        out.push(h);
      }
    }
    return out.join(", ");
  }

  async function loadTeamBoard(quiet) {
    state.tbLastRefresh = Date.now();
    try {
      const d = await apiGet("/api/teamboard");
      state.tbData = d;
      renderTeamBoard();
    } catch (err) {
      if (!quiet && $("tb-feed")) {
        $("tb-feed").innerHTML = '<div class="diag-item danger"><div><strong>Failed to load Team Board</strong><div class="muted">' + esc(err.message) + '</div></div></div>';
      }
    }
  }

  /* ---------------- Event Wiring ---------------- */
  function bindEvents() {
    document.addEventListener("click", async (ev) => {
      const nav = ev.target.closest("[data-nav]");
      if (nav) {
        ev.preventDefault();
        setPage(nav.dataset.nav);
        return;
      }
      const closeModal = ev.target.closest("[data-close-modal]");
      if (closeModal) {
        const dlg = $(closeModal.dataset.closeModal);
        if (dlg) dlg.close();
        return;
      }
      const openJob = ev.target.closest("[data-open-job]");
      if (openJob) {
        state.selectedJobId = openJob.dataset.openJob;
        setPage("jobs");
        selectJob(state.selectedJobId);
        return;
      }
      const selJob = ev.target.closest("[data-select-job]");
      if (selJob) {
        selectJob(selJob.dataset.selectJob);
        return;
      }
      const projRef = ev.target.closest("[data-proj-refresh]");
      if (projRef) {
        projRef.disabled = true;
        await apiPost("/api/projects/refresh", { project_id: projRef.dataset.projRefresh });
        loadProjects();
        return;
      }
      const projDel = ev.target.closest("[data-proj-delete]");
      if (projDel) {
        if (!confirm("Remove project registration " + projDel.dataset.projDelete + "? (Files on disk are not deleted.)")) return;
        await apiPost("/api/projects/delete", { project_id: projDel.dataset.projDelete });
        loadProjects();
        return;
      }
      const revokeClaim = ev.target.closest("[data-tb-revoke-claim]");
      if (revokeClaim) {
        const scope = revokeClaim.dataset.tbRevokeClaim;
        if (!confirm("Revoke active work claim " + scope + "?")) return;
        revokeClaim.disabled = true;
        const r = await apiPost("/api/teamboard/revoke-claim", {
          board: revokeClaim.dataset.tbBoard || state.selectedBoardId,
          scope,
          claim_id: revokeClaim.dataset.tbClaimId || undefined,
        });
        if (!r.ok) showGlobalBanner("danger", "Claim revocation failed: " + esc(r.data.error || "unknown error"));
        loadTeamBoard(false);
        return;
      }
      const revokeMember = ev.target.closest("[data-tb-revoke-member]");
      if (revokeMember) {
        const pid = revokeMember.dataset.tbRevokeMember;
        if (!confirm("Revoke participant " + pid + "?")) return;
        revokeMember.disabled = true;
        const r = await apiPost("/api/teamboard/revoke-member", {
          board: revokeMember.dataset.tbBoard || state.selectedBoardId,
          participant_id: pid,
          principal: revokeMember.dataset.tbPrincipal || undefined,
        });
        if (!r.ok) showGlobalBanner("danger", "Member revocation failed: " + esc(r.data.error || "unknown error"));
        loadTeamBoard(false);
      }
    });

    $("global-banner-dismiss").addEventListener("click", hideGlobalBanner);
    $("btn-overview-refresh").addEventListener("click", loadOverview);
    $("btn-projects-refresh").addEventListener("click", loadProjects);
    $("btn-jobs-refresh").addEventListener("click", loadJobs);
    $("jobs-status-filter").addEventListener("change", loadJobs);
    if ($("jobs-search")) {
      $("jobs-search").addEventListener("input", (ev) => {
        state.jobsSearch = ev.target.value;
        renderJobsTable();
      });
    }
    $("btn-job-log-refresh").addEventListener("click", () => fetchJobLog(true));
    $("btn-job-log-tail").addEventListener("click", () => toggleJobAutoTail());
    $("btn-job-stop").addEventListener("click", async () => {
      if (!state.selectedJobId) return;
      await apiPost("/api/jobs/control", { job_id: state.selectedJobId, action: "stop" });
      loadJobs();
      fetchJobLog(false);
    });
    $("btn-resume-admission").addEventListener("click", async () => {
      const r = await apiPost("/api/jobs/control", { action: "resume_admission" });
      if (!r.ok) {
        showGlobalBanner("danger", esc(r.data.error || "Failed to resume admission"));
      } else if (state.stopped) {
        hideGlobalBanner();
        applySSEState({ stopped: false, stopping: false });
      }
      loadJobs();
    });

    $("form-project-upsert").addEventListener("submit", async (ev) => {
      ev.preventDefault();
      const msg = $("proj-form-msg");
      const fd = new FormData(ev.target);
      const payload = {
        name: fd.get("name"),
        root_path: fd.get("root_path"),
        repo_url: fd.get("repo_url"),
      };
      msg.textContent = "Registering…";
      const r = await apiPost("/api/projects/upsert", payload);
      if (!r.ok) {
        msg.textContent = "Error: " + (r.data.error || "failed");
        return;
      }
      msg.textContent = "Project registered.";
      ev.target.reset();
      loadProjects();
    });

    $("btn-ext-refresh").addEventListener("click", loadExtensions);
    if ($("ext-skills-search")) {
      $("ext-skills-search").addEventListener("input", (ev) => {
        state.extSkillsSearch = ev.target.value;
        renderExtSkills();
      });
    }
    $("btn-ext-reload").addEventListener("click", async () => {
      const r = await apiPost("/api/extensions/reload", {});
      if (!r.ok) showGlobalBanner("danger", "Reload failed: " + esc(r.data.error || "unknown error"));
      loadExtensions();
    });
    $("form-ext-compat").addEventListener("submit", async (ev) => {
      ev.preventDefault();
      const resEl = $("ext-compat-result");
      resEl.textContent = "Checking compatibility…";
      const r = await apiPost("/api/extensions/compat", { path: $("ext-compat-path").value });
      if (!r.ok) {
        resEl.innerHTML = '<div class="diag-item danger">' + esc(r.data.error || "Check failed") + '</div>';
        return;
      }
      resEl.innerHTML = '<pre class="log-box" style="min-height:120px; max-height:260px;">' + esc(JSON.stringify(r.data.result, null, 2)) + '</pre>';
    });

    $("btn-conn-refresh").addEventListener("click", loadConnections);
    if ($("client-snippet-target")) {
      $("client-snippet-target").addEventListener("change", () => {
        syncClientSnippetSelectors();
        loadClientSnippet();
      });
    }
    if ($("client-snippet-transport")) {
      $("client-snippet-transport").addEventListener("change", loadClientSnippet);
    }
    if ($("client-snippet-scope")) {
      $("client-snippet-scope").addEventListener("change", loadClientSnippet);
    }
    if ($("btn-client-copy")) {
      $("btn-client-copy").addEventListener("click", () => copyClientText(clientSnippetState.currentSnippet, "Snippet"));
    }
    if ($("btn-client-copy-cmd")) {
      $("btn-client-copy-cmd").addEventListener("click", () => copyClientText(clientSnippetState.currentCLICommand, "CLI command"));
    }

    document.querySelectorAll("#theme-switch [data-theme-opt]").forEach((btn) => {
      btn.addEventListener("click", () => applyTheme(btn.dataset.themeOpt));
    });
    if ($("btn-tb-refresh")) $("btn-tb-refresh").addEventListener("click", () => loadTeamBoard(false));
    if ($("tb-board-select")) {
      $("tb-board-select").addEventListener("change", (ev) => {
        state.selectedBoardId = ev.target.value;
        setTBReply(0, "");
        renderTeamBoard();
      });
    }
    if ($("tb-reply-cancel")) {
      $("tb-reply-cancel").addEventListener("click", () => setTBReply(0, ""));
    }
    if ($("tb-feed")) {
      $("tb-feed").addEventListener("click", (ev) => {
        const btn = ev.target.closest("[data-tb-reply]");
        if (!btn) return;
        setTBReply(Number(btn.dataset.tbReply || 0), btn.dataset.tbReplyHandle || "");
      });
    }
    if ($("tb-mention-menu")) {
      $("tb-mention-menu").addEventListener("mousedown", (ev) => {
        const item = ev.target.closest("[data-tb-mention-idx]");
        if (!item) return;
        ev.preventDefault();
        applyTBMention(Number(item.dataset.tbMentionIdx));
      });
    }
    if ($("tb-post-body")) {
      $("tb-post-body").addEventListener("input", () => updateTBMentionMenu());
      $("tb-post-body").addEventListener("keydown", (ev) => {
        if (state.tbMentionItems.length > 0) {
          if (ev.key === "ArrowDown") {
            ev.preventDefault();
            state.tbMentionIdx = (state.tbMentionIdx + 1) % state.tbMentionItems.length;
            updateTBMentionMenu();
            return;
          }
          if (ev.key === "ArrowUp") {
            ev.preventDefault();
            state.tbMentionIdx = (state.tbMentionIdx - 1 + state.tbMentionItems.length) % state.tbMentionItems.length;
            updateTBMentionMenu();
            return;
          }
          if (ev.key === "Enter" || ev.key === "Tab") {
            ev.preventDefault();
            applyTBMention(state.tbMentionIdx);
            return;
          }
          if (ev.key === "Escape") {
            ev.preventDefault();
            closeTBMentionMenu();
            return;
          }
        }
        if (ev.key === "Enter" && !ev.shiftKey) {
          ev.preventDefault();
          if ($("form-tb-post")) $("form-tb-post").requestSubmit();
        }
      });
    }
    if ($("form-tb-post")) {
      $("form-tb-post").addEventListener("submit", async (ev) => {
        ev.preventDefault();
        const msgEl = $("tb-post-msg");
        const bodyEl = $("tb-post-body");
        const text = (bodyEl.value || "").trim();
        if (!text) return;
        closeTBMentionMenu();
        msgEl.textContent = "Sending…";
        const toField = extractMentionsForTo(text);
        const r = await apiPost("/api/teamboard/post", {
          board: state.selectedBoardId || "default",
          handle: ($("tb-post-sender").value || "operator").trim(),
          kind: $("tb-post-kind").value || "message",
          to: toField,
          reply_to: state.tbReplyTo || 0,
          body: text,
        });
        if (!r.ok) {
          msgEl.textContent = "Error: " + (r.data.error || "failed to post");
          return;
        }
        bodyEl.value = "";
        setTBReply(0, "");
        msgEl.textContent = "Sent.";
        loadTeamBoard(false);
      });
    }

    $("settings-search").addEventListener("input", (ev) => {
      state.settingsSearch = ev.target.value;
      renderSettings();
    });
    $("settings-groups").addEventListener("input", onSettingsInput);
    $("settings-groups").addEventListener("change", onSettingsInput);
    $("btn-settings-reload").addEventListener("click", async () => {
      const r = await apiPost("/api/settings/reload", {});
      if (!r.ok) showSettingsBanner("danger", "Reload failed: " + (r.data.error || "unknown error"));
      else {
        await loadSettings();
        showSettingsBanner("ok", "Reloaded configuration from disk and re-applied live policy.");
      }
    });
    $("btn-settings-discard").addEventListener("click", () => {
      state.settingsDraft = {};
      state.settingsErrors = {};
      renderSettings();
    });
    $("btn-settings-reset").addEventListener("click", async () => {
      if (!state.settingsSnapshot) return;
      if (!confirm("Reset all editable settings (except workspace_root) to their canonical defaults?")) return;
      const r = await apiPost("/api/settings/reset", { revision: state.settingsSnapshot.revision });
      if (!r.ok) showSettingsBanner("danger", "Reset failed: " + (r.data.error || "unknown error"));
      else {
        await loadSettings();
        showSettingsBanner("ok", "Settings reset to defaults.");
      }
    });
    $("btn-settings-review").addEventListener("click", openSettingsReview);
    $("btn-confirm-settings-save").addEventListener("click", confirmSettingsSave);

    $("btn-emergency-stop").addEventListener("click", () => {
      $("modal-estop").showModal();
    });
    $("btn-confirm-estop").addEventListener("click", async () => {
      $("modal-estop").close();
      const r = await apiPost("/emergency-stop", {});
      if (r.ok) {
        applySSEState({ stopped: true, stopping: false });
      } else {
        showGlobalBanner("danger", "Emergency stop failed.");
      }
    });
    const clearBtn = $("btn-emergency-clear");
    if (clearBtn) {
      clearBtn.addEventListener("click", async () => {
        clearBtn.disabled = true;
        const r = await apiPost("/api/emergency/clear", {});
        if (r.ok) {
          hideGlobalBanner();
          applySSEState({ stopped: false, stopping: false });
          loadPage(state.page);
        } else {
          clearBtn.disabled = false;
          showGlobalBanner("danger", esc((r.data && r.data.error) || "Failed to clear emergency stop."));
        }
      });
    }

    document.addEventListener("keydown", (ev) => {
      const tag = (ev.target && ev.target.tagName || "").toLowerCase();
      const typing = tag === "input" || tag === "textarea" || tag === "select";
      if (ev.key === "/" && !typing && state.page === "settings") {
        ev.preventDefault();
        $("settings-search").focus();
        return;
      }
      if (typing) return;
      const now = Date.now();
      if (state.lastKey === "g" && now - state.lastKeyAt < 900) {
        const map = { o: "overview", p: "projects", j: "jobs", e: "extensions", c: "connections", s: "settings", t: "teamboard" };
        if (map[ev.key]) {
          ev.preventDefault();
          setPage(map[ev.key]);
        }
        state.lastKey = null;
        return;
      }
      if (ev.key === "g") {
        state.lastKey = "g";
        state.lastKeyAt = now;
      }
    });

    window.addEventListener("beforeunload", () => { state.unloading = true; });
    window.addEventListener("pagehide", () => { state.unloading = true; });
    const syncPageFromLocation = () => {
      const p = pageFromLocation();
      if (p !== state.page) setPage(p, false);
    };
    window.addEventListener("hashchange", syncPageFromLocation);
    window.addEventListener("popstate", syncPageFromLocation);
  }

  function init() {
    initTheme();
    bindEvents();
    connectSSE();
    setPage(pageFromLocation(), false);
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
