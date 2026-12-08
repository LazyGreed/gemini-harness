package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/piext"
)

type dashboardRow struct{ Title, Detail string }

type dashboardSection struct {
	Title, State string
	Rows         []dashboardRow
}

type dashboardMetric struct {
	Name, Text string
	Value, Max float64
}

type dashboardProject struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	RootPath string `json:"root_path"`
	RepoURL  string `json:"repo_url,omitempty"`
}

type dashboardJob struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	PID    int    `json:"pid"`
}

type dashboardData struct {
	Version, WorkspaceRoot, ExecutionMode, CDPURL, GPUState, Token string
	AllowGit, AllowNetwork, AllowGPU, HasActions                   bool
	PiExtensionsEnabled, Stopped, Stopping, JobsStopFailed         bool
	UptimeSec                                                      int
	PiExt                                                          piext.Status
	Projects                                                       []dashboardProject
	Jobs                                                           []dashboardJob
	Sections                                                       []dashboardSection
	GPU                                                            []dashboardMetric
}

type dashboardActions struct {
	updatePolicy   func(executionMode string, allowNetwork, allowGPU, allowGit bool, cdpURL string, persist bool) error
	reloadConfig   func() error
	jobControl     func(ctx context.Context, jobID, action string) (any, error)
	jobLog         func(ctx context.Context, jobID string) (any, error)
	projectRefresh func(ctx context.Context, projectID string) (any, error)
	piextReload    func(ctx context.Context) (any, error)
	lightState     func() map[string]any
}

func newDashboard(host string, dispatch *dispatcher, snapshot func(context.Context) dashboardData) (http.Handler, error) {
	return newDashboardWithActions(host, dispatch, snapshot, nil)
}

func newDashboardWithActions(host string, dispatch *dispatcher, snapshot func(context.Context) dashboardData, actions *dashboardActions) (http.Handler, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return nil, err
	}
	return &dashboard{host: host, token: hex.EncodeToString(value), dispatch: dispatch, snapshot: snapshot, actions: actions}, nil
}

const maxSSEClients = 16

type dashboard struct {
	host, token string
	dispatch    *dispatcher
	snapshot    func(context.Context) dashboardData
	actions     *dashboardActions
	sseClients  atomic.Int32
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}

func (d *dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(peer).IsLoopback() || r.Host != d.host || hasForwardingHeaders(r.Header) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	origins := r.Header.Values("Origin")
	sameOrigin := len(origins) == 1 && origins[0] == "http://"+d.host
	if len(origins) != 0 && !sameOrigin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case "/":
		if requireMethod(w, r, http.MethodGet) {
			d.show(w, r)
		}
	case "/app.js":
		if requireMethod(w, r, http.MethodGet) {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			_, _ = w.Write([]byte(dashboardJS))
		}
	case "/emergency-stop":
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		if !sameOrigin || kind != "application/x-www-form-urlencoded" || r.ParseForm() != nil ||
			len(r.PostForm) != 1 || len(r.PostForm["token"]) != 1 ||
			subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		d.dispatch.emergencyStop()
		http.Redirect(w, r, "/", http.StatusSeeOther)
	case "/api/job/log":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		if d.actions == nil || d.actions.jobLog == nil {
			writeDashJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "jobs unavailable"})
			return
		}
		res, err := d.actions.jobLog(r.Context(), strings.TrimSpace(r.URL.Query().Get("id")))
		if err != nil {
			writeDashJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeDashJSON(w, http.StatusOK, res)
	case "/api/events":
		if requireMethod(w, r, http.MethodGet) {
			d.streamEvents(w, r)
		}
	case "/action/policy", "/action/reload", "/action/job/control", "/action/project/refresh", "/action/piext/reload":
		d.handleAction(w, r, sameOrigin)
	default:
		http.NotFound(w, r)
	}
}

func (d *dashboard) handleAction(w http.ResponseWriter, r *http.Request, sameOrigin bool) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if d.actions == nil {
		http.Error(w, "Actions unavailable", http.StatusServiceUnavailable)
		return
	}
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if !sameOrigin || kind != "application/x-www-form-urlencoded" || r.ParseForm() != nil ||
		len(r.PostForm["token"]) != 1 ||
		subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	wantJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var (
		res any
		err error
	)
	switch r.URL.Path {
	case "/action/policy":
		if d.actions.updatePolicy == nil {
			err = fmt.Errorf("policy update unavailable")
		} else {
			mode := r.PostForm.Get("execution_mode")
			on := func(k string) bool { v := r.PostForm.Get(k); return v == "1" || v == "on" }
			persist := on("persist")
			err = d.actions.updatePolicy(mode, on("allow_network"), on("allow_gpu"), on("allow_git"), strings.TrimSpace(r.PostForm.Get("cdp_url")), persist)
			res = map[string]any{"ok": err == nil, "execution_mode": mode, "persisted": persist}
		}
	case "/action/reload":
		if d.actions.reloadConfig == nil {
			err = fmt.Errorf("config reload unavailable")
		} else {
			err = d.actions.reloadConfig()
			res = map[string]any{"ok": err == nil}
		}
	case "/action/job/control":
		if d.actions.jobControl == nil {
			err = fmt.Errorf("job control unavailable")
		} else {
			res, err = d.actions.jobControl(ctx, r.PostForm.Get("job_id"), r.PostForm.Get("action"))
		}
	case "/action/project/refresh":
		if d.actions.projectRefresh == nil {
			err = fmt.Errorf("project refresh unavailable")
		} else {
			res, err = d.actions.projectRefresh(ctx, r.PostForm.Get("project_id"))
		}
	case "/action/piext/reload":
		if d.actions.piextReload == nil {
			err = fmt.Errorf("pi extensions reload unavailable")
		} else {
			res, err = d.actions.piextReload(ctx)
		}
	}

	if wantJSON {
		if err != nil {
			writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeDashJSON(w, http.StatusOK, res)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (d *dashboard) streamEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}
	if d.sseClients.Add(1) > maxSSEClients {
		d.sseClients.Add(-1)
		http.Error(w, "Too many SSE clients", http.StatusServiceUnavailable)
		return
	}
	defer d.sseClients.Add(-1)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Connection", "keep-alive")
	send := func() bool {
		var state map[string]any
		if d.actions != nil && d.actions.lightState != nil {
			state = d.actions.lightState()
		} else {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			snap := d.snapshot(ctx)
			cancel()
			runningJobs := 0
			for _, j := range snap.Jobs {
				if j.Status == "running" {
					runningJobs++
				}
			}
			state = map[string]any{
				"execution_mode": snap.ExecutionMode,
				"uptime_sec":     snap.UptimeSec,
				"jobs_running":   runningJobs,
				"stopped":        d.dispatch != nil && d.dispatch.latch.Err() != nil,
			}
		}
		payload, err := json.Marshal(state)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: state\ndata: %s\n\n", payload); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if !send() {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if !send() {
				return
			}
		}
	}
}

func writeDashJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func hasForwardingHeaders(headers http.Header) bool {
	for name := range headers {
		name = strings.ToLower(name)
		if name == "forwarded" || name == "via" || name == "cf-connecting-ip" || strings.HasPrefix(name, "x-forwarded-") {
			return true
		}
	}
	return false
}

func (d *dashboard) show(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	data := d.snapshot(ctx)
	data.HasActions = d.actions != nil
	data.Stopped = d.dispatch.latch.Err() != nil
	if data.Stopped {
		select {
		case <-d.dispatch.stopped:
		default:
			data.Stopping = true
		}
	}
	data.Token = d.token
	var out bytes.Buffer
	if err := dashboardPage.Execute(&out, data); err != nil {
		http.Error(w, "Dashboard unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(out.Bytes())
}

var dashboardPage = template.Must(template.New("dashboard").Funcs(template.FuncMap{
	"uptime": func(sec int) string {
		if sec < 60 {
			return fmt.Sprintf("%ds", sec)
		}
		if sec < 3600 {
			return fmt.Sprintf("%dm %ds", sec/60, sec%60)
		}
		return fmt.Sprintf("%dh %dm", sec/3600, (sec%3600)/60)
	},
}).Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="same-origin"><meta name="color-scheme" content="light dark">
<title>Control Center · Gemini Harness</title>
<style>
:root{color-scheme:light dark;font-family:system-ui,-apple-system,sans-serif;--mono:ui-monospace,SFMono-Regular,Menlo,monospace;--bg:#f5f5f0;--panel:#fff;--sub:#eef0ea;--ink:#1a211c;--muted:#4e5b52;--rule:#d8ddd5;--ctrl:#7e8a80;--ok:#1d5c42;--ok-bg:#e5f1eb;--warn:#9a5b13;--warn-bg:#fdf3e4;--bad:#9a2b25;--bad-bg:#fbeae7;--bad-ink:#fff;--term-bg:#111613;--term-ink:#dce8de;--gap:1rem;--pad:.85rem}
@media(prefers-color-scheme:dark){:root{--bg:#121714;--panel:#1a211d;--sub:#222c26;--ink:#edf0ea;--muted:#aebbb0;--rule:#313d35;--ctrl:#66796b;--ok:#7fd4a4;--ok-bg:#1f3328;--warn:#f0b868;--warn-bg:#332717;--bad:#f29d94;--bad-bg:#382220;--bad-ink:#271210;--term-bg:#0b0f0d;--term-ink:#d5e6d8}}
*,*::before,*::after{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--ink);line-height:1.45;overflow-wrap:anywhere}
h1,h2,p,ul,dl,dd,pre{margin:0}h1{font-size:1.55rem;font-weight:720}h2{font-size:.94rem;font-weight:680}code,pre,.mv{font-family:var(--mono)}a[href],button{cursor:pointer}
.frame{max-inline-size:78rem;margin-inline:auto;padding-inline:clamp(1rem,3vw,2rem)}.top{background:var(--panel);border-block-start:3px solid var(--ok);border-block-end:1px solid var(--rule)}
.top-in,.ov,.head{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:.55rem}.top-in{padding-block:.65rem}
.brand{color:var(--ok);font-weight:740;display:flex;align-items:center;gap:.45rem}.pills,.btns,.checks{display:flex;flex-wrap:wrap;align-items:center;gap:.45rem}
.pill{padding:.16rem .52rem;border-radius:999px;font-size:.75rem;font-weight:650;border:1px solid var(--rule);background:var(--sub);color:var(--muted)}
.pill.ok{border-color:var(--ok);background:var(--ok-bg);color:var(--ok)}.pill.warn{border-color:var(--warn);background:var(--warn-bg);color:var(--warn)}.pill.bad{border-color:var(--bad);background:var(--bad-bg);color:var(--bad)}
main{padding-block:1rem 2.25rem}.ov{margin-block-end:var(--gap)}.meta,.note,.sub{color:var(--muted);font-size:.82rem}.sub{display:block;font-size:.75rem}
.btn{display:inline-flex;align-items:center;justify-content:center;min-block-size:2rem;padding:.25rem .7rem;border:1px solid var(--ctrl);border-radius:.35rem;background:var(--panel);color:var(--ink);font:inherit;font-size:.8rem;font-weight:620;text-decoration:none}
.btn:hover{background:var(--ok-bg);border-color:var(--ok);color:var(--ok)}.btn.pri{background:var(--ok);border-color:var(--ok);color:var(--panel)}.btn.sm{min-block-size:1.7rem;padding:.15rem .48rem;font-size:.75rem}
.btn.bad{border-color:var(--bad);color:var(--bad)}.btn.bad:hover{background:var(--bad-bg)}.btn.stop{background:var(--bad);border-color:var(--bad);color:var(--bad-ink)}
.stop-bar{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:.75rem;padding:var(--pad);background:var(--panel);border:1px solid var(--rule);border-inline-start:4px solid var(--bad);border-radius:.45rem}
.stop-bar.on{background:var(--bad-bg)}.stop-bar h2,.fail{color:var(--bad)}
.g2{display:grid;grid-template-columns:minmax(0,1fr);align-items:start;gap:var(--gap);margin-block-start:var(--gap)}
.panel{min-inline-size:0;border:1px solid var(--rule);border-radius:.45rem;background:var(--panel);font-size:.86rem;overflow:hidden}
.head{padding:.6rem var(--pad);border-block-end:1px solid var(--rule);background:var(--sub)}.body{padding:var(--pad)}.note{padding:.6rem var(--pad)}
.rows{padding:0;list-style:none}.rows>*{display:grid;gap:.2rem .65rem;padding:.5rem var(--pad);align-items:center}.rows>*+*{border-block-start:1px solid var(--rule)}
.row{grid-template-columns:minmax(0,1fr) auto}.name,.perm dt{font-weight:620}.stat{color:var(--muted);font-size:.8rem;display:flex;align-items:center;gap:.35rem;justify-content:flex-end}
.perm{grid-template-columns:min(6rem,32%) minmax(0,1fr)}.perm dd{color:var(--muted);font-size:.82rem}
.pform{display:flex;flex-wrap:wrap;gap:.65rem .9rem;align-items:flex-end}.fld{display:flex;flex-direction:column;gap:.2rem;font-size:.76rem;color:var(--muted)}
.fld input[type="text"],.fld select{padding:.35rem .55rem;border:1px solid var(--ctrl);border-radius:.3rem;background:var(--bg);color:var(--ink);font:inherit;font-size:.82rem}
.checks label{display:inline-flex;align-items:center;gap:.3rem;font-size:.82rem;font-weight:560;cursor:pointer}
.term{background:var(--term-bg);color:var(--term-ink);padding:.65rem;border-radius:.35rem;font-size:.76rem;line-height:1.4;max-block-size:15rem;min-block-size:5rem;overflow:auto;white-space:pre-wrap;word-break:break-word}
.ml{display:flex;justify-content:space-between;gap:.5rem}.mv{color:var(--ok);font-size:.8rem}meter{display:block;inline-size:100%;block-size:.55rem}
@media(min-width:52rem){.g2{grid-template-columns:repeat(2,minmax(0,1fr))}}
</style>
</head>
<body data-token="{{.Token}}">
<header class="top"><div class="frame top-in">
  <div class="brand"><span>Gemini Harness</span>{{if .Version}}<span class="pill">v{{.Version}}</span>{{end}}</div>
  <div class="pills">
    {{if eq .ExecutionMode "host"}}<span class="pill warn">MODE: HOST CLI</span>{{else}}<span class="pill ok">MODE: SANDBOX</span>{{end}}
    {{if .AllowGit}}<span class="pill ok">GIT: ON</span>{{end}}{{if .AllowNetwork}}<span class="pill ok">NET: ON</span>{{end}}{{if .AllowGPU}}<span class="pill ok">GPU: ON</span>{{end}}
    {{if .CDPURL}}<span class="pill">CDP: {{.CDPURL}}</span>{{end}}
    {{if .UptimeSec}}<span class="pill" id="pill-uptime">UP: {{uptime .UptimeSec}}</span>{{end}}
    <span class="pill" id="sse-pill">SSE: connecting</span>
    {{if .Stopped}}<span class="pill bad">STOPPED</span>{{end}}
  </div>
</div></header>

<main class="frame">
  <div class="ov">
    <div><h1>Control Center</h1>{{if .WorkspaceRoot}}<p class="meta"><code>{{.WorkspaceRoot}}</code></p>{{end}}</div>
    <div class="btns">
      {{if .HasActions}}<form method="post" action="/action/reload"><input type="hidden" name="token" value="{{.Token}}"><button class="btn" type="submit">Reload config.toml</button></form>{{end}}
      <a class="btn" href="/">Refresh</a>
    </div>
  </div>

  <section class="stop-bar{{if .Stopped}} on{{end}}" aria-labelledby="es-h">
    <div>
      <h2 id="es-h">{{if .Stopped}}Emergency stop engaged{{else}}Emergency stop{{end}}</h2>
      <p class="meta">{{if .Stopped}}{{if .Stopping}}Stopping active operations. {{end}}Mutating tools stay disabled until restart.{{else}}Cancel active compute, PTY terminals, jobs, and desktop actions immediately.{{end}}</p>
      {{if .JobsStopFailed}}<p class="fail"><strong>Job cancellation failed.</strong> One or more jobs may still be running.</p>{{end}}
    </div>
    {{if not .Stopped}}<form method="post" action="/emergency-stop"><input type="hidden" name="token" value="{{.Token}}"><button class="btn stop" type="submit">Engage emergency stop</button></form>{{end}}
  </section>

  {{if .HasActions}}
  <section class="panel" style="margin-block-start:var(--gap)">
    <div class="head"><h2>Live Execution Policy (Hot-Reload — No Restart)</h2><span class="pill">SIGHUP supported</span></div>
    <div class="body"><form class="pform" method="post" action="/action/policy">
      <input type="hidden" name="token" value="{{.Token}}">
      <label class="fld"><span>Execution Mode</span><select name="execution_mode">
        <option value="sandbox"{{if ne .ExecutionMode "host"}} selected{{end}}>sandbox (Bubblewrap)</option>
        <option value="host"{{if eq .ExecutionMode "host"}} selected{{end}}>host (local CLI)</option>
      </select></label>
      <label class="fld" style="flex:1 1 13rem"><span>Chrome CDP URL (loopback)</span><input type="text" name="cdp_url" value="{{.CDPURL}}" placeholder="http://127.0.0.1:9222"></label>
      <div class="checks">
        <label><input type="checkbox" name="allow_git" value="1"{{if .AllowGit}} checked{{end}}> Allow Git</label>
        <label><input type="checkbox" name="allow_network" value="1"{{if .AllowNetwork}} checked{{end}}> Allow Network</label>
        <label><input type="checkbox" name="allow_gpu" value="1"{{if .AllowGPU}} checked{{end}}> Allow GPU</label>
        <label><input type="checkbox" name="persist" value="1"> Save to config.toml</label>
      </div>
      <button class="btn pri" type="submit">Apply Live</button>
    </form></div>
  </section>
  {{end}}

  {{if .PiExtensionsEnabled}}
  <section class="panel" style="margin-block-start:var(--gap)">
    <div class="head">
      <h2>Pi Extensions ({{len .PiExt.Extensions}})</h2>
      <div class="btns">
        <span class="pill">{{.PiExt.ExecutionMode}} · {{.PiExt.Runtime}}</span>
        {{if .HasActions}}<form method="post" action="/action/piext/reload"><input type="hidden" name="token" value="{{.Token}}"><button class="btn sm" type="submit">Reload</button></form>{{end}}
      </div>
    </div>
    {{if .PiExt.Extensions}}<ul class="rows" role="list">{{range .PiExt.Extensions}}
      <li class="row">
        <div><span class="name">{{.Name}}</span><span class="sub">{{.Source}} · {{len .Tools}} tool(s) · {{len .Commands}} cmd(s){{if .Hooks}} · {{len .Hooks}} hook(s){{end}}</span></div>
        <div class="stat"><span class="pill{{if eq .Status "loaded"}} ok{{else}} bad{{end}}">{{.Status}}</span></div>
      </li>
    {{end}}</ul>{{else}}<p class="note">No Pi extensions loaded.</p>{{end}}
    {{if .PiExt.Warnings}}<p class="note">{{len .PiExt.Warnings}} warning(s) from discovery or registration.</p>{{end}}
  </section>
  {{end}}

  <div class="g2">
    <section class="panel">
      <div class="head"><h2>Active Projects ({{len .Projects}})</h2></div>
      {{if .Projects}}<ul class="rows" role="list">{{range .Projects}}
        <li class="row">
          <div><span class="name">{{.Name}}</span><span class="sub"><code>{{.RootPath}}</code>{{if .RepoURL}} · {{.RepoURL}}{{end}}</span></div>
          <div class="stat">{{if and $.HasActions .RepoURL}}<form method="post" action="/action/project/refresh"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="project_id" value="{{.ID}}"><button class="btn sm" type="submit">Refresh</button></form>{{end}}</div>
        </li>
      {{end}}</ul>{{else}}<p class="note">No registered projects.</p>{{end}}
    </section>

    <section class="panel">
      <div class="head"><h2>Jobs ({{len .Jobs}})</h2></div>
      {{if .Jobs}}<ul class="rows" role="list">{{range .Jobs}}
        <li class="row">
          <div><span class="name">{{if .Name}}{{.Name}}{{else}}<code>{{.ID}}</code>{{end}}</span><span class="sub"><code>{{.ID}}</code>{{if .PID}} · PID {{.PID}}{{end}}</span></div>
          <div class="stat">
            <span class="pill{{if eq .Status "running"}} ok{{end}}">{{.Status}}</span>
            {{if $.HasActions}}<button class="btn sm js-job-log" type="button" data-id="{{.ID}}">Log</button>{{end}}
            {{if and $.HasActions (eq .Status "running")}}<form method="post" action="/action/job/control" style="display:inline"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="job_id" value="{{.ID}}"><input type="hidden" name="action" value="stop"><button class="btn sm bad" type="submit">Stop</button></form>{{end}}
          </div>
        </li>
      {{end}}</ul>
      {{if .HasActions}}<div class="body" id="job-log-drawer" style="display:none;border-block-start:1px solid var(--rule)">
        <div class="head" style="padding:0 0 .4rem;background:none;border:0"><strong id="job-log-title" style="font-size:.82rem">Job Log</strong><button class="btn sm" id="job-log-close" type="button">Close</button></div>
        <pre id="job-log-output" class="term"></pre>
      </div>{{end}}
      {{else}}<p class="note">No background jobs.</p>{{end}}
    </section>
  </div>

  <div class="g2">
    <section class="panel">
      <div class="head"><h2>Resources &amp; GPU Telemetry</h2></div>
      {{if .GPUState}}<p class="note">{{.GPUState}}</p>{{end}}
      {{if .GPU}}<ul class="rows" role="list">{{range $i, $m := .GPU}}
        <li><div class="ml"><label for="gpu-{{$i}}">{{$m.Name}}</label><span class="mv">{{$m.Text}}</span></div><meter id="gpu-{{$i}}" min="0" max="{{$m.Max}}" value="{{$m.Value}}" aria-valuetext="{{$m.Text}}">{{$m.Text}}</meter></li>
      {{end}}</ul>{{end}}
    </section>

    {{range .Sections}}
    <section class="panel">
      <div class="head"><h2>{{.Title}}</h2></div>
      {{if .State}}<p class="note">{{.State}}</p>{{end}}
      {{if .Rows}}{{if eq .Title "Permissions"}}<dl class="rows">{{range .Rows}}<div class="perm"><dt>{{.Title}}</dt><dd>{{.Detail}}</dd></div>{{end}}</dl>{{else}}<ul class="rows" role="list">{{range .Rows}}<li class="row"><span class="name">{{.Title}}</span>{{if .Detail}}<span class="stat">{{.Detail}}</span>{{end}}</li>{{end}}</ul>{{end}}{{end}}
    </section>
    {{end}}
  </div>
</main>
<script src="/app.js" defer></script>
</body>
</html>`))

const dashboardJS = `(function() {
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
`
