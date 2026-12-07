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

	"github.com/LazyGreed/gemini-harness/internal/cdp"
	"github.com/LazyGreed/gemini-harness/internal/checkpoint"
	"github.com/LazyGreed/gemini-harness/internal/lsp"
	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/internal/pty"
	"github.com/LazyGreed/gemini-harness/internal/swarm"
)

type dashboardRow struct {
	Title  string
	Detail string
}

type dashboardSection struct {
	Title string
	State string
	Rows  []dashboardRow
}

type dashboardMetric struct {
	Name  string
	Value float64
	Max   float64
	Text  string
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
	Version             string
	WorkspaceRoot       string
	ExecutionMode       string
	AllowGit            bool
	AllowNetwork        bool
	AllowGPU            bool
	CDPURL              string
	UptimeSec           int
	HasActions          bool
	PTYSessions         []pty.SessionInfo
	LSPServers          []lsp.ServerStatus
	CDP                 cdp.Snapshot
	Checkpoints         []checkpoint.Manifest
	SwarmAgents         []swarm.AgentInfo
	SwarmMailbox        []swarm.MailMessage
	PiExtensionsEnabled bool
	PiExt               piext.Status
	Projects            []dashboardProject
	Jobs                []dashboardJob
	Sections            []dashboardSection
	GPU                 []dashboardMetric
	GPUState            string
	Audit               []auditEntry
	Events              []auditEntry
	AuditErr            bool
	Stopped             bool
	Stopping            bool
	JobsStopFailed      bool
	Token               string
}

type dashboardActions struct {
	updatePolicy      func(executionMode string, allowNetwork, allowGPU, allowGit bool, cdpURL string, persist bool) error
	reloadConfig      func() error
	ptyOpen           func(ctx context.Context, command, cwd, name string) (any, error)
	ptyWrite          func(ctx context.Context, id, input, signal string, newline bool) (any, error)
	ptyTail           func(id string) (string, any, error)
	ptyClose          func(ctx context.Context, id string) (any, error)
	lspStop           func(lang string) int
	cdpNavigate       func(ctx context.Context, targetID, targetURL string) (any, error)
	jobControl        func(ctx context.Context, jobID, action string) (any, error)
	jobLog            func(ctx context.Context, jobID string) (any, error)
	checkpointRestore func(ctx context.Context, id string) (any, error)
	checkpointDelete  func(ctx context.Context, id string) (any, error)
	swarmSpawn        func(ctx context.Context, role, prompt, cwd string) (any, error)
	swarmOutput       func(id string) (any, error)
	swarmStop         func(ctx context.Context, id string) (any, error)
	projectRefresh    func(ctx context.Context, projectID string) (any, error)
	piextReload       func(ctx context.Context) (any, error)
	lightState        func() map[string]any
}

func newDashboard(host string, dispatch *dispatcher, snapshot func(context.Context) dashboardData) (http.Handler, error) {
	return newDashboardWithActions(host, dispatch, snapshot, nil)
}

func newDashboardWithActions(host string, dispatch *dispatcher, snapshot func(context.Context) dashboardData, actions *dashboardActions) (http.Handler, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return nil, err
	}
	d := &dashboard{host: host, token: hex.EncodeToString(value), dispatch: dispatch, snapshot: snapshot, actions: actions}
	return d, nil
}

const maxSSEClients = 16

type dashboard struct {
	host       string
	token      string
	dispatch   *dispatcher
	snapshot   func(context.Context) dashboardData
	actions    *dashboardActions
	sseClients atomic.Int32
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
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		d.show(w, r)
	case "/app.js":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = w.Write([]byte(dashboardJS))
	case "/emergency-stop":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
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
	case "/api/pty/tail":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if d.actions == nil || d.actions.ptyTail == nil {
			writeDashJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "pty unavailable"})
			return
		}
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		text, info, err := d.actions.ptyTail(id)
		if err != nil {
			writeDashJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeDashJSON(w, http.StatusOK, map[string]any{"ok": true, "output": text, "session": info})
	case "/api/job/log":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if d.actions == nil || d.actions.jobLog == nil {
			writeDashJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "jobs unavailable"})
			return
		}
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		res, err := d.actions.jobLog(r.Context(), id)
		if err != nil {
			writeDashJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeDashJSON(w, http.StatusOK, res)
	case "/api/swarm/output":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if d.actions == nil || d.actions.swarmOutput == nil {
			writeDashJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "swarm unavailable"})
			return
		}
		res, err := d.actions.swarmOutput(strings.TrimSpace(r.URL.Query().Get("id")))
		if err != nil {
			writeDashJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeDashJSON(w, http.StatusOK, res)
	case "/api/events":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		d.streamEvents(w, r)
	case "/action/policy", "/action/reload", "/action/pty/open", "/action/pty/write", "/action/pty/close",
		"/action/lsp/stop", "/action/cdp/navigate", "/action/job/control", "/action/project/refresh",
		"/action/checkpoint/restore", "/action/checkpoint/delete",
		"/action/swarm/spawn", "/action/swarm/stop", "/action/piext/reload":
		d.handleAction(w, r, sameOrigin)
	default:
		http.NotFound(w, r)
	}
}

func (d *dashboard) handleAction(w http.ResponseWriter, r *http.Request, sameOrigin bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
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
		mode := r.PostForm.Get("execution_mode")
		allowNet := r.PostForm.Get("allow_network") == "1" || r.PostForm.Get("allow_network") == "on"
		allowGPU := r.PostForm.Get("allow_gpu") == "1" || r.PostForm.Get("allow_gpu") == "on"
		allowGit := r.PostForm.Get("allow_git") == "1" || r.PostForm.Get("allow_git") == "on"
		persist := r.PostForm.Get("persist") == "1" || r.PostForm.Get("persist") == "on"
		cdpURL := strings.TrimSpace(r.PostForm.Get("cdp_url"))
		err = d.actions.updatePolicy(mode, allowNet, allowGPU, allowGit, cdpURL, persist)
		res = map[string]any{"ok": err == nil, "execution_mode": mode, "persisted": persist}
	case "/action/checkpoint/restore":
		res, err = d.actions.checkpointRestore(ctx, r.PostForm.Get("checkpoint_id"))
	case "/action/checkpoint/delete":
		res, err = d.actions.checkpointDelete(ctx, r.PostForm.Get("checkpoint_id"))
	case "/action/swarm/spawn":
		res, err = d.actions.swarmSpawn(ctx, r.PostForm.Get("role"), r.PostForm.Get("prompt"), r.PostForm.Get("cwd"))
	case "/action/swarm/stop":
		res, err = d.actions.swarmStop(ctx, r.PostForm.Get("agent_id"))
	case "/action/reload":
		err = d.actions.reloadConfig()
		res = map[string]any{"ok": err == nil}
	case "/action/pty/open":
		res, err = d.actions.ptyOpen(ctx, r.PostForm.Get("command"), r.PostForm.Get("cwd"), r.PostForm.Get("name"))
	case "/action/pty/write":
		newline := r.PostForm.Get("newline") != "0"
		res, err = d.actions.ptyWrite(ctx, r.PostForm.Get("session_id"), r.PostForm.Get("input"), r.PostForm.Get("signal"), newline)
	case "/action/pty/close":
		res, err = d.actions.ptyClose(ctx, r.PostForm.Get("session_id"))
	case "/action/lsp/stop":
		stopped := d.actions.lspStop(r.PostForm.Get("language"))
		res = map[string]any{"ok": true, "stopped": stopped}
	case "/action/cdp/navigate":
		res, err = d.actions.cdpNavigate(ctx, r.PostForm.Get("target_id"), r.PostForm.Get("url"))
	case "/action/job/control":
		res, err = d.actions.jobControl(ctx, r.PostForm.Get("job_id"), r.PostForm.Get("action"))
	case "/action/project/refresh":
		res, err = d.actions.projectRefresh(ctx, r.PostForm.Get("project_id"))
	case "/action/piext/reload":
		res, err = d.actions.piextReload(ctx)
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
			runningSwarm := 0
			for _, a := range snap.SwarmAgents {
				if a.Status == "running" || a.Status == "queued" {
					runningSwarm++
				}
			}
			state = map[string]any{
				"execution_mode": snap.ExecutionMode,
				"uptime_sec":     snap.UptimeSec,
				"pty_count":      len(snap.PTYSessions),
				"jobs_running":   runningJobs,
				"swarm_running":  runningSwarm,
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
	"clock": func(t time.Time) string { return t.Local().Format("15:04:05") },
	"uptime": func(sec int) string {
		if sec < 60 {
			return fmt.Sprintf("%ds", sec)
		}
		if sec < 3600 {
			return fmt.Sprintf("%dm %ds", sec/60, sec%60)
		}
		return fmt.Sprintf("%dh %dm", sec/3600, (sec%3600)/60)
	},
	"event": func(event string) string {
		switch event {
		case "server_start":
			return "Gateway started"
		case "server_shutdown":
			return "Gateway shutdown"
		case "desktop_unavailable":
			return "Desktop startup failed"
		case "emergency_stop":
			return "Emergency stop engaged"
		case "stop_error":
			return "Desktop stop failed"
		case "job_stop_error":
			return "Job cancellation failed"
		case "config_reload":
			return "Config reloaded live"
		case "config_reload_error":
			return "Config reload failed"
		case "policy_update":
			return "Execution policy updated live"
		default:
			return "Runtime event"
		}
	},
}).Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="same-origin">
<meta name="color-scheme" content="light dark">
<title>Control Center · Gemini Harness</title>
<style>
:root {
  color-scheme: light dark;
  font-family: system-ui, -apple-system, sans-serif;
  --mono: ui-monospace, SFMono-Regular, Menlo, monospace;
  --canvas: #f5f5f0;
  --panel: #ffffff;
  --subtle: #eef0ea;
  --ink: #1a211c;
  --secondary: #4e5b52;
  --rule: #d8ddd5;
  --control-rule: #7e8a80;
  --accent: #1d5c42;
  --accent-wash: #e5f1eb;
  --warn: #9a5b13;
  --warn-wash: #fdf3e4;
  --meter-track: #e1e6df;
  --danger: #9a2b25;
  --danger-wash: #fbeae7;
  --danger-button: #9a2b25;
  --danger-button-ink: #ffffff;
  --term-bg: #111613;
  --term-ink: #dce8de;
  --gutter: clamp(1rem, 3vw, 2.25rem);
  --gap: clamp(.875rem, 1.8vw, 1.25rem);
  --panel-pad: clamp(.875rem, 1.8vw, 1.125rem);
}
@media (prefers-color-scheme: dark) {
  :root {
    --canvas: #121714;
    --panel: #1a211d;
    --subtle: #222c26;
    --ink: #edf0ea;
    --secondary: #aebbb0;
    --rule: #313d35;
    --control-rule: #66796b;
    --accent: #7fd4a4;
    --accent-wash: #1f3328;
    --warn: #f0b868;
    --warn-wash: #332717;
    --meter-track: #2e3b33;
    --danger: #f29d94;
    --danger-wash: #382220;
    --danger-button: #f29d94;
    --danger-button-ink: #271210;
    --term-bg: #0b0f0d;
    --term-ink: #d5e6d8;
  }
}
*, *::before, *::after { box-sizing: border-box; }
body { margin: 0; background: var(--canvas); color: var(--ink); line-height: 1.5; overflow-wrap: anywhere; }
h1, h2, h3, p, ul, dl, dd, pre { margin: 0; }
h1 { font-size: clamp(1.5rem, 3.2vw, 2.25rem); font-weight: 740; letter-spacing: -.03em; }
h2 { font-size: 1rem; font-weight: 680; }
code, time, .numeric, .metric-value, pre { font-family: var(--mono); }
a[href], button { cursor: pointer; }
.frame { max-inline-size: 86rem; margin-inline: auto; padding-inline: var(--gutter); }
.masthead { background: var(--panel); border-block-start: 3px solid var(--accent); border-block-end: 1px solid var(--rule); }
.masthead-inner { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: .75rem; padding-block: .75rem; }
.brand { color: var(--accent); font-weight: 740; letter-spacing: -.02em; display: flex; align-items: center; gap: .5rem; }
.pills { display: flex; flex-wrap: wrap; align-items: center; gap: .45rem; }
.pill { display: inline-flex; align-items: center; gap: .35rem; padding: .2rem .6rem; border-radius: 999px; font-size: .78rem; font-weight: 650; border: 1px solid var(--rule); background: var(--subtle); color: var(--secondary); }
.pill.ok { border-color: var(--accent); background: var(--accent-wash); color: var(--accent); }
.pill.warn { border-color: var(--warn); background: var(--warn-wash); color: var(--warn); }
.pill.danger { border-color: var(--danger); background: var(--danger-wash); color: var(--danger); }
main { padding-block: 1.25rem 3rem; }
.overview { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: .75rem 1rem; margin-block-end: var(--gap); }
.overview-meta { color: var(--secondary); font-size: .85rem; }
.btn-group { display: flex; flex-wrap: wrap; gap: .5rem; align-items: center; }
.control { display: inline-flex; align-items: center; justify-content: center; gap: .35rem; min-block-size: 2.25rem; padding: .35rem .8rem; border: 1px solid var(--control-rule); border-radius: .375rem; background: var(--panel); color: var(--ink); font: inherit; font-size: .84rem; font-weight: 620; text-decoration: none; }
.control:hover { background: var(--accent-wash); border-color: var(--accent); color: var(--accent); }
.control.primary { background: var(--accent); border-color: var(--accent); color: var(--panel); }
.control.primary:hover { filter: brightness(1.08); color: var(--panel); }
.control.sm { min-block-size: 1.85rem; padding: .2rem .55rem; font-size: .78rem; }
.control.danger { border-color: var(--danger); color: var(--danger); }
.control.danger:hover { background: var(--danger-wash); }
.stop-strip { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: .875rem 1.5rem; padding: var(--panel-pad); background: var(--panel); border: 1px solid var(--rule); border-inline-start: 4px solid var(--danger); border-radius: .5rem; }
.stop-strip.is-stopped { background: var(--danger-wash); }
.stop-strip h2 { color: var(--danger); }
.stop-copy { flex: 1 1 26rem; min-inline-size: 0; }
.stop-copy p { margin-block-start: .25rem; color: var(--secondary); font-size: .88rem; }
.stop-button { background: var(--danger-button); border-color: var(--danger-button); color: var(--danger-button-ink); }
.stop-button:hover { filter: brightness(1.08); color: var(--danger-button-ink); }
.grid-2, .status-grid, .logs-grid { display: grid; grid-template-columns: minmax(0, 1fr); align-items: start; gap: var(--gap); margin-block-start: var(--gap); }
.panel { min-inline-size: 0; border: 1px solid var(--rule); border-radius: .5rem; background: var(--panel); font-size: .9rem; overflow: hidden; }
.panel-head { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: .5rem; padding: .75rem var(--panel-pad); border-block-end: 1px solid var(--rule); background: var(--subtle); }
.panel-body { padding: var(--panel-pad); }
.panel-note { padding: .75rem var(--panel-pad); color: var(--secondary); font-size: .86rem; }
.rows { padding: 0; list-style: none; }
.rows > * { display: grid; gap: .3rem .75rem; padding: .6rem var(--panel-pad); align-items: center; }
.rows > * + * { border-block-start: 1px solid var(--rule); }
.item-row { grid-template-columns: minmax(0, 1fr) auto; }
.item-name, .permissions dt { font-weight: 620; }
.item-sub { display: block; font-size: .78rem; color: var(--secondary); font-weight: 400; }
.item-status { color: var(--secondary); text-align: end; font-size: .84rem; display: flex; align-items: center; gap: .4rem; justify-content: flex-end; }
.permission-row { grid-template-columns: min(6rem, 32%) minmax(0, 1fr); }
.permission-row dd { color: var(--secondary); font-size: .86rem; }
.policy-form { display: flex; flex-wrap: wrap; gap: .75rem 1rem; align-items: flex-end; }
.field { display: flex; flex-direction: column; gap: .25rem; font-size: .8rem; color: var(--secondary); }
.field input[type="text"], .field select { padding: .4rem .6rem; border: 1px solid var(--control-rule); border-radius: .35rem; background: var(--canvas); color: var(--ink); font: inherit; font-size: .85rem; }
.checks { display: flex; flex-wrap: wrap; gap: .75rem; align-items: center; padding-block: .4rem; }
.checks label { display: inline-flex; align-items: center; gap: .35rem; font-size: .85rem; font-weight: 560; cursor: pointer; }
.term-box { background: var(--term-bg); color: var(--term-ink); padding: .75rem; border-radius: .375rem; font-size: .8rem; line-height: 1.4; max-block-size: 18rem; min-block-size: 8rem; overflow: auto; white-space: pre-wrap; word-break: break-word; }
.inline-form { display: flex; flex-wrap: wrap; gap: .45rem; margin-block-start: .6rem; }
.inline-form input[type="text"] { flex: 1 1 12rem; padding: .4rem .6rem; border: 1px solid var(--control-rule); border-radius: .35rem; background: var(--canvas); color: var(--ink); font-family: var(--mono); font-size: .83rem; }
.metric-label { display: flex; align-items: baseline; flex-wrap: wrap; justify-content: space-between; gap: .125rem .875rem; }
.metric-value { color: var(--accent); font-size: .84rem; }
.metric-row { gap: .35rem; padding-block: .65rem; }
meter { display: block; inline-size: 100%; block-size: .65rem; }
.table-scroll { overflow-x: auto; }
table { border-collapse: collapse; inline-size: 100%; min-inline-size: 24rem; }
th, td { padding: .55rem .6rem; text-align: start; vertical-align: top; }
tr > :first-child { padding-inline-start: var(--panel-pad); }
tr > :last-child { padding-inline-end: var(--panel-pad); }
thead th { background: var(--subtle); color: var(--secondary); font-size: .78rem; font-weight: 675; white-space: nowrap; }
tbody tr { border-block-start: 1px solid var(--rule); }
tbody th { font-weight: 620; }
.event-detail { display: block; color: var(--secondary); font-size: .78rem; font-weight: 400; }
.elapsed { text-align: end; }
.numeric, time { white-space: nowrap; color: var(--secondary); font-size: .82rem; }
.result { font-weight: 620; white-space: nowrap; }
.success { color: var(--accent); }
.failure { color: var(--danger); }
.runtime-row { grid-template-columns: max-content minmax(0, 1fr); }
.filter-input { padding: .28rem .55rem; border: 1px solid var(--control-rule); border-radius: .3rem; background: var(--panel); color: var(--ink); font-size: .8rem; }
@media (min-width: 52rem) {
  .grid-2 { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .status-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .logs-grid { grid-template-columns: minmax(0, 2fr) minmax(0, 1fr); }
}
@media (min-width: 72rem) {
  .status-grid { grid-template-columns: repeat(6, minmax(0, 1fr)); }
  .status-grid > .panel { grid-column: span 2; }
  .status-grid > :is(.permissions, .gpu) { grid-column: span 3; }
}
</style>
</head>
<body data-token="{{.Token}}">
<header class="masthead">
  <div class="frame masthead-inner">
    <div class="brand">
      <span>Gemini Harness</span>
      {{if .Version}}<span class="pill">v{{.Version}}</span>{{end}}
    </div>
    <div class="pills">
      {{if eq .ExecutionMode "host"}}<span class="pill warn">MODE: HOST CLI</span>{{else}}<span class="pill ok">MODE: SANDBOX</span>{{end}}
      {{if .AllowGit}}<span class="pill ok">GIT: ON</span>{{end}}
      {{if .CDP.Connected}}<span class="pill ok">CDP: LIVE ({{len .CDP.Targets}} tabs)</span>{{else if .CDPURL}}<span class="pill">CDP: OFFLINE</span>{{end}}
      {{if .UptimeSec}}<span class="pill" id="pill-uptime">UP: {{uptime .UptimeSec}}</span>{{end}}
      <span class="pill" id="sse-pill">SSE: connecting</span>
      {{if .Stopped}}<span class="pill danger">STOPPED</span>{{end}}
    </div>
  </div>
</header>

<main class="frame">
  <div class="overview">
    <div>
      <h1>Workspace Control Center</h1>
      {{if .WorkspaceRoot}}<p class="overview-meta"><code>{{.WorkspaceRoot}}</code></p>{{end}}
    </div>
    <div class="btn-group">
      {{if .HasActions}}
      <form method="post" action="/action/reload">
        <input type="hidden" name="token" value="{{.Token}}">
        <button class="control" type="submit">Reload config.toml</button>
      </form>
      {{end}}
      <a class="control" href="/">Refresh</a>
    </div>
  </div>

  <section class="stop-strip{{if .Stopped}} is-stopped{{end}}" aria-labelledby="emergency-stop-heading">
    <div class="stop-copy">
      <h2 id="emergency-stop-heading">{{if .Stopped}}Emergency stop engaged{{else}}Emergency stop{{end}}</h2>
      <p id="stop-effect">{{if .Stopped}}{{if .Stopping}}Stopping active operations. {{end}}Mutating tools stay disabled until restart. Job admission requires a separate reset.{{else}}Cancel active compute, PTY terminals, jobs, and desktop actions immediately.{{end}}</p>
      {{if .JobsStopFailed}}<p class="failure"><strong>Job cancellation failed.</strong> One or more jobs may still be running.</p>{{end}}
    </div>
    {{if not .Stopped}}
    <form method="post" action="/emergency-stop">
      <input type="hidden" name="token" value="{{.Token}}">
      <button class="control stop-button" type="submit" aria-describedby="stop-effect">Engage emergency stop</button>
    </form>
    {{end}}
  </section>

  {{if .HasActions}}
  <section class="panel" style="margin-block-start: var(--gap);">
    <div class="panel-head">
      <h2>Live Execution Policy (Hot-Reload — No Restart)</h2>
      <span class="pill">SIGHUP supported</span>
    </div>
    <div class="panel-body">
      <form class="policy-form" method="post" action="/action/policy">
        <input type="hidden" name="token" value="{{.Token}}">
        <label class="field">
          <span>Execution Mode</span>
          <select name="execution_mode">
            <option value="sandbox"{{if ne .ExecutionMode "host"}} selected{{end}}>sandbox (Bubblewrap)</option>
            <option value="host"{{if eq .ExecutionMode "host"}} selected{{end}}>host (Antigravity-style local CLI)</option>
          </select>
        </label>
        <label class="field" style="flex:1 1 14rem;">
          <span>Chrome CDP URL (loopback)</span>
          <input type="text" name="cdp_url" value="{{.CDPURL}}" placeholder="http://127.0.0.1:9222">
        </label>
        <div class="checks">
          <label><input type="checkbox" name="allow_git" value="1"{{if .AllowGit}} checked{{end}}> Allow Git</label>
          <label><input type="checkbox" name="allow_network" value="1"{{if .AllowNetwork}} checked{{end}}> Allow Network</label>
          <label><input type="checkbox" name="allow_gpu" value="1"{{if .AllowGPU}} checked{{end}}> Allow GPU</label>
          <label><input type="checkbox" name="persist" value="1"> Save to config.toml</label>
        </div>
        <button class="control primary" type="submit">Apply Live</button>
      </form>
    </div>
  </section>

  {{if .PiExtensionsEnabled}}
  <section class="panel" style="margin-block-start: var(--gap);">
    <div class="panel-head">
      <h2>Pi Extensions ({{len .PiExt.Extensions}})</h2>
      <div class="btn-group">
        <span class="pill">{{.PiExt.ExecutionMode}} · {{.PiExt.Runtime}}</span>
        {{if .HasActions}}
        <form method="post" action="/action/piext/reload">
          <input type="hidden" name="token" value="{{.Token}}">
          <button class="control sm" type="submit">Reload</button>
        </form>
        {{end}}
      </div>
    </div>
    {{if .PiExt.Extensions}}
    <ul class="rows" role="list">
      {{range .PiExt.Extensions}}
      <li class="item-row">
        <div>
          <span class="item-name">{{.Name}} <span class="item-sub">{{.Source}}</span></span>
          <span class="item-sub">{{len .Tools}} tool(s) · {{len .Commands}} command(s){{if .Hooks}} · {{len .Hooks}} hook(s){{end}}</span>
        </div>
        <div class="item-status"><span class="pill{{if eq .Status "loaded"}} ok{{else}} danger{{end}}">{{.Status}}</span></div>
      </li>
      {{end}}
    </ul>
    {{else}}
    <p class="panel-note">No Pi extensions discovered. Enable <code>enable_pi_extensions</code> and add paths under <code>pi_extension_paths</code>.</p>
    {{end}}
    {{if .PiExt.Warnings}}<p class="panel-note">{{len .PiExt.Warnings}} warning(s) from discovery or registration.</p>{{end}}
  </section>
  {{end}}

  <div class="grid-2">
    <section class="panel">
      <div class="panel-head">
        <h2>Interactive PTY Terminals ({{len .PTYSessions}})</h2>
        <span class="pill">Live Shell / REPL</span>
      </div>
      <div class="panel-body">
        <form class="inline-form" style="margin-block-start:0;" method="post" action="/action/pty/open">
          <input type="hidden" name="token" value="{{.Token}}">
          <input type="text" name="command" placeholder="Command (default: /bin/bash)">
          <input type="text" name="cwd" value="." style="flex:0 1 7rem;" placeholder="cwd">
          <button class="control primary sm" type="submit">Open PTY</button>
        </form>
      </div>
      {{if .PTYSessions}}
      <ul class="rows" role="list">
        {{range .PTYSessions}}
        <li class="item-row">
          <div>
            <span class="item-name"><code>{{.ID}}</code> {{if .Name}}· {{.Name}}{{end}}</span>
            <span class="item-sub"><code>{{.Command}}</code> in <code>{{.CWD}}</code> (PID {{.PID}})</span>
          </div>
          <div class="item-status">
            {{if .Running}}<span class="pill ok">running</span>{{else}}<span class="pill">exited</span>{{end}}
            <button class="control sm js-pty-watch" type="button" data-id="{{.ID}}">View</button>
            <form method="post" action="/action/pty/close" style="display:inline;">
              <input type="hidden" name="token" value="{{$.Token}}">
              <input type="hidden" name="session_id" value="{{.ID}}">
              <button class="control sm danger" type="submit">Close</button>
            </form>
          </div>
        </li>
        {{end}}
      </ul>
      <div class="panel-body" style="border-block-start:1px solid var(--rule);">
        <div style="display:flex;justify-content:space-between;align-items:center;margin-block-end:.4rem;">
          <strong id="pty-active-label" style="font-size:.82rem;">Select a PTY session above to stream output</strong>
          <div class="btn-group">
            <button class="control sm js-pty-sig" type="button" data-sig="SIGINT">Ctrl-C</button>
            <button class="control sm js-pty-sig" type="button" data-sig="EOF">Ctrl-D</button>
          </div>
        </div>
        <pre id="pty-output" class="term-box">(no session selected)</pre>
        <form id="pty-send-form" class="inline-form">
          <input id="pty-send-input" type="text" placeholder="Type command and press Enter...">
          <button class="control primary sm" type="submit">Send</button>
        </form>
      </div>
      {{else}}
      <p class="panel-note">No active PTY sessions. Open one above or via <code>pty_session</code>.</p>
      {{end}}
    </section>

    <section class="panel">
      <div class="panel-head">
        <h2>Semantic LSP &amp; Chrome CDP</h2>
        <span class="pill">Antigravity Toolkit</span>
      </div>
      <ul class="rows" role="list">
        {{range .LSPServers}}
        <li class="item-row">
          <div>
            <span class="item-name">{{.Language}} <code>{{.Binary}}</code></span>
            {{if .Running}}<span class="item-sub">root: <code>{{.Root}}</code> · {{.OpenDocs}} open docs</span>{{else if .Available}}<span class="item-sub">installed (lazy start)</span>{{else}}<span class="item-sub">not installed</span>{{end}}
          </div>
          <div class="item-status">
            {{if .Running}}
              <span class="pill ok">running</span>
              <form method="post" action="/action/lsp/stop" style="display:inline;">
                <input type="hidden" name="token" value="{{$.Token}}">
                <input type="hidden" name="language" value="{{.Language}}">
                <button class="control sm danger" type="submit">Stop</button>
              </form>
            {{else if .Available}}
              <span class="pill">ready</span>
            {{else}}
              <span class="pill">missing</span>
            {{end}}
          </div>
        </li>
        {{end}}
      </ul>
      <div class="panel-head" style="border-block-start:1px solid var(--rule);">
        <h3>Chrome CDP ({{.CDP.URL}})</h3>
        {{if .CDP.Connected}}<span class="pill ok">{{.CDP.Browser}}</span>{{else}}<span class="pill">Offline</span>{{end}}
      </div>
      {{if .CDP.Connected}}
      <ul class="rows" role="list">
        {{range .CDP.Targets}}
        <li class="item-row">
          <div>
            <span class="item-name">{{if .Title}}{{.Title}}{{else}}(untitled tab){{end}}</span>
            <span class="item-sub"><code>{{.URL}}</code></span>
          </div>
          <span class="item-status"><code>{{.ID}}</code></span>
        </li>
        {{else}}
        <li class="panel-note">Connected to Chrome, no open page tabs.</li>
        {{end}}
      </ul>
      <div class="panel-body" style="border-block-start:1px solid var(--rule);">
        <form class="inline-form" style="margin-block-start:0;" method="post" action="/action/cdp/navigate">
          <input type="hidden" name="token" value="{{.Token}}">
          <input type="text" name="url" placeholder="Navigate active tab (e.g. http://localhost:3000)">
          <button class="control primary sm" type="submit">Go</button>
        </form>
      </div>
      {{else}}
      <p class="panel-note">Start Chrome with <code>--remote-debugging-port=9222</code> to enable live CDP DOM/eval/debugging.</p>
      {{end}}
    </section>
  </div>
  {{end}}

  {{if or .Projects .Jobs}}
  <div class="grid-2">
    <section class="panel">
      <div class="panel-head">
        <h2>Projects ({{len .Projects}})</h2>
      </div>
      {{if .Projects}}
      <ul class="rows" role="list">
        {{range .Projects}}
        <li class="item-row">
          <div>
            <span class="item-name">{{.Name}}</span>
            <span class="item-sub"><code>{{.RootPath}}</code>{{if .RepoURL}} · {{.RepoURL}}{{end}}</span>
          </div>
          <div class="item-status">
            {{if and $.HasActions .RepoURL}}
            <form method="post" action="/action/project/refresh">
              <input type="hidden" name="token" value="{{$.Token}}">
              <input type="hidden" name="project_id" value="{{.ID}}">
              <button class="control sm" type="submit">Refresh</button>
            </form>
            {{end}}
          </div>
        </li>
        {{end}}
      </ul>
      {{else}}
      <p class="panel-note">No registered projects yet.</p>
      {{end}}
    </section>

    <section class="panel">
      <div class="panel-head">
        <h2>Background Jobs ({{len .Jobs}})</h2>
      </div>
      {{if .Jobs}}
      <ul class="rows" role="list">
        {{range .Jobs}}
        <li class="item-row">
          <div>
            <span class="item-name">{{if .Name}}{{.Name}}{{else}}<code>{{.ID}}</code>{{end}}</span>
            <span class="item-sub"><code>{{.ID}}</code>{{if .PID}} · PID {{.PID}}{{end}}</span>
          </div>
          <div class="item-status">
            <span class="pill{{if eq .Status "running"}} ok{{end}}">{{.Status}}</span>
            {{if $.HasActions}}<button class="control sm js-job-log" type="button" data-id="{{.ID}}">Log</button>{{end}}
            {{if and $.HasActions (eq .Status "running")}}
            <form method="post" action="/action/job/control" style="display:inline;">
              <input type="hidden" name="token" value="{{$.Token}}">
              <input type="hidden" name="job_id" value="{{.ID}}">
              <input type="hidden" name="action" value="stop">
              <button class="control sm danger" type="submit">Stop</button>
            </form>
            {{end}}
          </div>
        </li>
        {{end}}
      </ul>
      {{if .HasActions}}
      <div class="panel-body" id="job-log-drawer" style="display:none;border-block-start:1px solid var(--rule);">
        <div style="display:flex;justify-content:space-between;align-items:center;margin-block-end:.4rem;">
          <strong id="job-log-title" style="font-size:.82rem;">Job Log</strong>
          <button class="control sm" id="job-log-close" type="button">Close</button>
        </div>
        <pre id="job-log-output" class="term-box"></pre>
      </div>
      {{end}}
      {{else}}
      <p class="panel-note">No background jobs yet.</p>
      {{end}}
    </section>
  </div>
  {{end}}

  {{if .HasActions}}
  <section class="panel" style="margin-block-start: var(--gap);">
    <div class="panel-head">
      <h2>Subagent Fleet &amp; /swarm ({{len .SwarmAgents}})</h2>
      <span class="pill">Quintet · Pi Runner</span>
    </div>
    <div class="panel-body">
      <form class="inline-form" style="margin-block-start:0;" method="post" action="/action/swarm/spawn">
        <input type="hidden" name="token" value="{{.Token}}">
        <select name="role" style="padding:.4rem .6rem;border:1px solid var(--control-rule);border-radius:.35rem;background:var(--canvas);color:var(--ink);">
          <option value="felix">felix (impl)</option>
          <option value="vera">vera (review · RO)</option>
          <option value="nora">nora (research · RO)</option>
          <option value="iris">iris (acceptance · RO)</option>
        </select>
        <input type="text" name="prompt" placeholder="Subagent task prompt..." required>
        <input type="text" name="cwd" value="." style="flex:0 1 7rem;" placeholder="cwd">
        <button class="control primary sm" type="submit">Spawn Agent</button>
      </form>
    </div>
    {{if .SwarmAgents}}
    <ul class="rows" role="list">
      {{range .SwarmAgents}}
      <li class="item-row">
        <div>
          <span class="item-name"><span class="pill{{if not .ReadOnly}} warn{{else}} ok{{end}}">{{.Role}}</span> <code>{{.ID}}</code>{{if .GroupID}} · <code>{{.GroupID}}</code>{{end}}</span>
          <span class="item-sub"><code>{{.Runner}}</code> in <code>{{.CWD}}</code>{{if .Model}} · {{.Model}}{{end}}</span>
        </div>
        <div class="item-status">
          <span class="pill{{if eq .Status "running"}} ok{{else if eq .Status "failed"}} danger{{end}}">{{.Status}}</span>
          <button class="control sm js-swarm-out" type="button" data-id="{{.ID}}">Output</button>
          {{if or (eq .Status "running") (eq .Status "queued")}}
          <form method="post" action="/action/swarm/stop" style="display:inline;">
            <input type="hidden" name="token" value="{{$.Token}}">
            <input type="hidden" name="agent_id" value="{{.ID}}">
            <button class="control sm danger" type="submit">Stop</button>
          </form>
          {{end}}
        </div>
      </li>
      {{end}}
    </ul>
    <div class="panel-body" id="swarm-out-drawer" style="display:none;border-block-start:1px solid var(--rule);">
      <div style="display:flex;justify-content:space-between;align-items:center;margin-block-end:.4rem;">
        <strong id="swarm-out-title" style="font-size:.82rem;">Subagent Output</strong>
        <button class="control sm" id="swarm-out-close" type="button">Close</button>
      </div>
      <pre id="swarm-out-pre" class="term-box"></pre>
    </div>
    {{else}}
    <p class="panel-note">No subagents spawned yet. Launch a Quintet worker above or via <code>swarm_manage</code> / <code>codemode</code> <code>parallel()</code>.</p>
    {{end}}
    {{if .SwarmMailbox}}
    <div class="panel-head" style="border-block-start:1px solid var(--rule);">
      <h3>Peer Mailbox ({{len .SwarmMailbox}})</h3>
    </div>
    <ul class="rows" role="list">
      {{range .SwarmMailbox}}
      <li class="item-row">
        <div>
          <span class="item-name">{{.From}} &rarr; {{.To}}{{if .Subject}} · {{.Subject}}{{end}}</span>
          <span class="item-sub">{{.Body}}</span>
        </div>
        <time>{{clock .CreatedAt}}</time>
      </li>
      {{end}}
    </ul>
    {{end}}
  </section>
  {{end}}

  {{if .Checkpoints}}
  <section class="panel" style="margin-block-start: var(--gap);">
    <div class="panel-head">
      <h2>Workspace Checkpoints ({{len .Checkpoints}})</h2>
      <span class="pill">Safe Rollback</span>
    </div>
    <ul class="rows" role="list">
      {{range .Checkpoints}}
      <li class="item-row">
        <div>
          <span class="item-name"><code>{{.ID}}</code> {{if .Label}}· {{.Label}}{{end}}</span>
          <span class="item-sub">{{len .Files}} file(s) · {{clock .CreatedAt}}</span>
        </div>
        <div class="item-status">
          {{if $.HasActions}}
          <form method="post" action="/action/checkpoint/restore" style="display:inline;">
            <input type="hidden" name="token" value="{{$.Token}}">
            <input type="hidden" name="checkpoint_id" value="{{.ID}}">
            <button class="control sm primary" type="submit">Restore</button>
          </form>
          <form method="post" action="/action/checkpoint/delete" style="display:inline;">
            <input type="hidden" name="token" value="{{$.Token}}">
            <input type="hidden" name="checkpoint_id" value="{{.ID}}">
            <button class="control sm danger" type="submit">Delete</button>
          </form>
          {{end}}
        </div>
      </li>
      {{end}}
    </ul>
  </section>
  {{end}}

  <div class="status-grid">
    {{range .Sections}}
    <section class="panel{{if eq .Title "Jobs"}} jobs{{else if eq .Title "Permissions"}} permissions{{end}}">
      <div class="panel-head"><h2>{{.Title}}</h2></div>
      {{if .State}}<p class="panel-note">{{.State}}</p>{{end}}
      {{if .Rows}}
        {{if eq .Title "Permissions"}}
        <dl class="rows">
          {{range .Rows}}<div class="permission-row"><dt>{{.Title}}</dt><dd>{{.Detail}}</dd></div>{{end}}
        </dl>
        {{else}}
        {{$sessions := eq .Title "Sessions"}}
        <ul class="rows" role="list">
          {{range .Rows}}
          <li class="item-row">
            <span class="item-name">{{if $sessions}}<code>{{.Title}}</code>{{else}}{{.Title}}{{end}}</span>
            {{if .Detail}}<span class="item-status">{{.Detail}}</span>{{end}}
          </li>
          {{end}}
        </ul>
        {{end}}
      {{end}}
    </section>
    {{end}}
    <section class="panel gpu">
      <div class="panel-head"><h2>GPU Telemetry</h2></div>
      {{if .GPUState}}<p class="panel-note">{{.GPUState}}</p>{{end}}
      {{if .GPU}}
      <ul class="rows" role="list">
        {{range $i, $metric := .GPU}}
        <li class="metric-row">
          <div class="metric-label">
            <label for="gpu-{{$i}}">{{$metric.Name}}</label>
            <span class="metric-value">{{$metric.Text}}</span>
          </div>
          <meter id="gpu-{{$i}}" min="0" max="{{$metric.Max}}" value="{{$metric.Value}}" aria-valuetext="{{$metric.Text}}">{{$metric.Text}}</meter>
        </li>
        {{end}}
      </ul>
      {{end}}
    </section>
  </div>

  <div class="logs-grid">
    <section class="panel">
      <div class="panel-head">
        <h2 id="tool-audit-heading">Tool Audit</h2>
        <input id="audit-filter" class="filter-input" type="search" placeholder="Filter tools...">
      </div>
      {{if .AuditErr}}<p class="panel-note">Audit log unavailable.</p>{{else if not .Audit}}<p class="panel-note">No tool calls yet.</p>{{end}}
      {{if .Audit}}
      <div class="table-scroll" role="region" tabindex="0" aria-labelledby="tool-audit-heading">
        <table id="audit-table" aria-labelledby="tool-audit-heading">
          <thead><tr>
            <th scope="col">Time</th>
            <th scope="col">Tool</th>
            <th scope="col">Result</th>
            <th scope="col" class="elapsed">Duration</th>
          </tr></thead>
          <tbody>
            {{range .Audit}}
            <tr>
              <td><time datetime="{{.At.Format "2006-01-02T15:04:05Z07:00"}}">{{clock .At}}</time></td>
              <th scope="row">
                {{if .Tool}}<code>{{.Tool}}</code>{{else}}Unknown tool{{end}}
                {{if eq .Event "tool_request"}}<span class="event-detail">Tool request</span>{{else if eq .Event "operation"}}<span class="event-detail">Operation</span>{{end}}
              </th>
              <td class="result {{if .OK}}success{{else}}failure{{end}}">{{if .OK}}Succeeded{{else}}Failed{{end}}</td>
              <td class="numeric elapsed">{{.DurationMS}} ms</td>
            </tr>
            {{end}}
          </tbody>
        </table>
      </div>
      {{end}}
    </section>
    <section class="panel">
      <div class="panel-head"><h2>Runtime Log</h2></div>
      {{if .Events}}
      <ul class="rows" role="list">
        {{range .Events}}
        <li class="runtime-row">
          <time datetime="{{.At.Format "2006-01-02T15:04:05Z07:00"}}">{{clock .At}}</time>
          <span{{if or (eq .Event "desktop_unavailable") (eq .Event "stop_error") (eq .Event "job_stop_error") (eq .Event "config_reload_error")}} class="failure"{{end}}>{{event .Event}}</span>
        </li>
        {{end}}
      </ul>
      {{else}}<p class="panel-note">No recent runtime events.</p>{{end}}
    </section>
  </div>
</main>
<script src="/app.js" defer></script>
</body>
</html>`))

const dashboardJS = `(function() {
  const token = document.body.dataset.token || "";
  let activePTY = "";
  let ptyTimer = null;

  const ptyOut = document.getElementById("pty-output");
  const ptyLabel = document.getElementById("pty-active-label");
  const ptyForm = document.getElementById("pty-send-form");
  const ptyInput = document.getElementById("pty-send-input");

  async function pollPTY() {
    if (!activePTY || !ptyOut) return;
    try {
      const res = await fetch("/api/pty/tail?id=" + encodeURIComponent(activePTY), { credentials: "same-origin" });
      if (!res.ok) return;
      const data = await res.json();
      if (data && data.ok) {
        ptyOut.textContent = data.output || "(no output yet)";
        ptyOut.scrollTop = ptyOut.scrollHeight;
        if (ptyLabel && data.session) {
          ptyLabel.textContent = data.session.session_id + " · " + (data.session.running ? "running" : "exited");
        }
      }
    } catch (_) {}
  }

  function watchPTY(id) {
    activePTY = id;
    if (ptyLabel) ptyLabel.textContent = "Streaming " + id + "...";
    if (ptyTimer) clearInterval(ptyTimer);
    pollPTY();
    ptyTimer = setInterval(pollPTY, 1000);
  }

  document.querySelectorAll(".js-pty-watch").forEach(btn => {
    btn.addEventListener("click", () => watchPTY(btn.dataset.id));
  });
  const firstWatch = document.querySelector(".js-pty-watch");
  if (firstWatch) watchPTY(firstWatch.dataset.id);

  async function sendPTY(params) {
    if (!activePTY) return;
    const body = new URLSearchParams({ token, session_id: activePTY, ...params });
    await fetch("/action/pty/write", {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json" },
      body: body.toString(),
    });
    setTimeout(pollPTY, 120);
  }

  if (ptyForm && ptyInput) {
    ptyForm.addEventListener("submit", async (e) => {
      e.preventDefault();
      const val = ptyInput.value;
      ptyInput.value = "";
      await sendPTY({ input: val, newline: "1" });
    });
  }
  document.querySelectorAll(".js-pty-sig").forEach(btn => {
    btn.addEventListener("click", () => sendPTY({ signal: btn.dataset.sig }));
  });

  const auditFilter = document.getElementById("audit-filter");
  const auditTable = document.getElementById("audit-table");
  if (auditFilter && auditTable) {
    auditFilter.addEventListener("input", () => {
      const q = auditFilter.value.trim().toLowerCase();
      auditTable.querySelectorAll("tbody tr").forEach(tr => {
        tr.style.display = !q || tr.textContent.toLowerCase().includes(q) ? "" : "none";
      });
    });
  }

  // Job log drawer
  const jobDrawer = document.getElementById("job-log-drawer");
  const jobTitle = document.getElementById("job-log-title");
  const jobOut = document.getElementById("job-log-output");
  const jobClose = document.getElementById("job-log-close");
  if (jobClose && jobDrawer) {
    jobClose.addEventListener("click", () => { jobDrawer.style.display = "none"; });
  }
  document.querySelectorAll(".js-job-log").forEach(btn => {
    btn.addEventListener("click", async () => {
      if (!jobDrawer || !jobOut) return;
      const id = btn.dataset.id;
      jobDrawer.style.display = "";
      if (jobTitle) jobTitle.textContent = "Job Log · " + id;
      jobOut.textContent = "Loading...";
      try {
        const res = await fetch("/api/job/log?id=" + encodeURIComponent(id), { credentials: "same-origin" });
        const data = await res.json();
        const tail = data.log_tail || data.output || JSON.stringify(data, null, 2);
        jobOut.textContent = typeof tail === "string" ? tail : JSON.stringify(tail, null, 2);
        jobOut.scrollTop = jobOut.scrollHeight;
      } catch (err) {
        jobOut.textContent = "Failed to load log: " + err;
      }
    });
  });

  // Swarm output drawer
  const swarmDrawer = document.getElementById("swarm-out-drawer");
  const swarmTitle = document.getElementById("swarm-out-title");
  const swarmPre = document.getElementById("swarm-out-pre");
  const swarmClose = document.getElementById("swarm-out-close");
  if (swarmClose && swarmDrawer) {
    swarmClose.addEventListener("click", () => { swarmDrawer.style.display = "none"; });
  }
  document.querySelectorAll(".js-swarm-out").forEach(btn => {
    btn.addEventListener("click", async () => {
      if (!swarmDrawer || !swarmPre) return;
      const id = btn.dataset.id;
      swarmDrawer.style.display = "";
      if (swarmTitle) swarmTitle.textContent = "Subagent Output · " + id;
      swarmPre.textContent = "Loading...";
      try {
        const res = await fetch("/api/swarm/output?id=" + encodeURIComponent(id), { credentials: "same-origin" });
        const data = await res.json();
        swarmPre.textContent = (data.output || "") + (data.stderr ? "\n[stderr]\n" + data.stderr : "") || "(no output yet)";
        swarmPre.scrollTop = swarmPre.scrollHeight;
      } catch (err) {
        swarmPre.textContent = "Failed to load output: " + err;
      }
    });
  });

  // Live SSE stream for header pills
  const ssePill = document.getElementById("sse-pill");
  const upPill = document.getElementById("pill-uptime");
  if (window.EventSource && ssePill) {
    const es = new EventSource("/api/events");
    es.addEventListener("state", (e) => {
      try {
        const s = JSON.parse(e.data);
        ssePill.textContent = "LIVE · " + s.swarm_running + " agents · " + s.jobs_running + " jobs · " + s.pty_count + " pty";
        ssePill.className = "pill ok";
        if (upPill && typeof s.uptime_sec === "number") {
          const sec = s.uptime_sec;
          upPill.textContent = sec < 60 ? "UP: " + sec + "s" : sec < 3600 ? "UP: " + Math.floor(sec/60) + "m " + (sec%60) + "s" : "UP: " + Math.floor(sec/3600) + "h " + Math.floor((sec%3600)/60) + "m";
        }
      } catch (_) {}
    });
    es.onerror = () => {
      ssePill.textContent = "SSE: reconnecting";
      ssePill.className = "pill warn";
    };
  }
})();
`
