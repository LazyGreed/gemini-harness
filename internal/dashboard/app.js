(function() {
  const drawer = document.getElementById("job-log-drawer"), title = document.getElementById("job-log-title"), out = document.getElementById("job-log-output"), closeBtn = document.getElementById("job-log-close");
  if (closeBtn && drawer) closeBtn.addEventListener("click", () => { drawer.style.display = "none"; });
  document.querySelectorAll(".js-job-log").forEach(btn => btn.addEventListener("click", async () => {
    if (!drawer || !out) return;
    const id = btn.dataset.id;
    drawer.style.display = "";
    if (title) title.textContent = "Job Log · " + id;
    out.textContent = "Loading...";
    try {
      const res = await fetch("/api/job/log?id=" + encodeURIComponent(id), { credentials: "same-origin" });
      const data = await res.json();
      const tail = data.log_tail || data.output || JSON.stringify(data, null, 2);
      out.textContent = typeof tail === "string" ? tail : JSON.stringify(tail, null, 2);
      out.scrollTop = out.scrollHeight;
    } catch (err) { out.textContent = "Failed to load log: " + err; }
  }));

  const sse = document.getElementById("sse-pill"), up = document.getElementById("pill-uptime");
  if (window.EventSource && sse) {
    const es = new EventSource("/api/events");
    es.addEventListener("state", (e) => {
      try {
        const s = JSON.parse(e.data);
        sse.textContent = "LIVE · " + (s.jobs_running || 0) + " jobs";
        sse.className = "pill ok";
        if (up && typeof s.uptime_sec === "number") {
          const t = s.uptime_sec;
          up.textContent = t < 60 ? "UP: " + t + "s" : t < 3600 ? "UP: " + Math.floor(t/60) + "m " + (t%60) + "s" : "UP: " + Math.floor(t/3600) + "h " + Math.floor((t%3600)/60) + "m";
        }
      } catch (_) {}
    });
    es.onerror = () => { sse.textContent = "SSE: reconnecting"; sse.className = "pill warn"; };
  }
})();
