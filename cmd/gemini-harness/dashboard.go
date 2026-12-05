package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"html/template"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"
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

type dashboardData struct {
	Sections       []dashboardSection
	GPU            []dashboardMetric
	GPUState       string
	Audit          []auditEntry
	Events         []auditEntry
	AuditErr       bool
	Stopped        bool
	Stopping       bool
	JobsStopFailed bool
	Token          string
}

func newDashboard(host string, dispatch *dispatcher, snapshot func(context.Context) dashboardData) (http.Handler, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return nil, err
	}
	d := &dashboard{host: host, token: hex.EncodeToString(value), dispatch: dispatch, snapshot: snapshot}
	return d, nil
}

type dashboard struct {
	host     string
	token    string
	dispatch *dispatcher
	snapshot func(context.Context) dashboardData
}

func (d *dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	// The HTML page permits same-origin referrers so native form POSTs send
	// their Origin. Other responses suppress referrers entirely.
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
	default:
		http.NotFound(w, r)
	}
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
	data.Stopped = d.dispatch.latch.Err() != nil
	if data.Stopped {
		select {
		case <-d.dispatch.stopped:
		default:
			data.Stopping = true
		}
	} else {
		data.Token = d.token
	}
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
<title>Workspace overview · Gemini Harness</title>
<style>
:root {
  color-scheme: light dark;
  font-family: system-ui, sans-serif;
  --mono: ui-monospace, monospace;
  --canvas: #f6f4ee;
  --panel: #fffefa;
  --subtle: #efeee6;
  --ink: #202822;
  --secondary: #4a564d;
  --rule: #dbddd3;
  --control-rule: #818a7f;
  --accent: #235840;
  --accent-wash: #e7eee6;
  --meter-track: #e3e8e0;
  --danger: #8d2d28;
  --danger-wash: #fbebe7;
  --danger-button: #8d2d28;
  --danger-button-ink: #fffefa;
  --danger-hover: #76251f;
  --danger-active: #631c17;
  --gutter: clamp(1rem, 3.5vw, 2.5rem);
  --gap: clamp(.875rem, 2vw, 1.375rem);
  --panel-pad: clamp(.875rem, 2vw, 1.125rem);
}
@media (prefers-color-scheme: dark) {
  :root {
    --canvas: #171d19;
    --panel: #202923;
    --subtle: #27322b;
    --ink: #f1f1e8;
    --secondary: #bfc9bd;
    --rule: #3c4940;
    --control-rule: #7a8e80;
    --accent: #a8d8b8;
    --accent-wash: #293d30;
    --meter-track: #3c4b40;
    --danger: #f2a79f;
    --danger-wash: #382825;
    --danger-button: #f2a79f;
    --danger-button-ink: #2d1715;
    --danger-hover: #ffd0ca;
    --danger-active: #ef9287;
  }
}
*, *::before, *::after { box-sizing: border-box; }
body {
  margin: 0;
  background: var(--canvas);
  color: var(--ink);
  line-height: 1.5;
  overflow-wrap: anywhere;
}
h1, h2, p, ul, dl, dd { margin: 0; }
h1, h2 { line-height: 1.2; }
h1 {
  font-size: clamp(1.875rem, 4.25vw, 3rem);
  font-weight: 700;
  letter-spacing: -.04em;
}
h2 { font-size: 1.0625rem; font-weight: 680; }
code, time, .numeric, .metric-value { font-family: var(--mono); }
:focus-visible { outline: 3px solid var(--accent); outline-offset: 3px; }
a[href], button { cursor: pointer; }
.frame { max-inline-size: 77rem; margin-inline: auto; padding-inline: var(--gutter); }
.masthead {
  background: var(--panel);
  border-block-start: 3px solid var(--accent);
  border-block-end: 1px solid var(--rule);
}
.brand {
  padding-block: .875rem;
  color: var(--accent);
  font-weight: 720;
  letter-spacing: -.02em;
}
main { padding-block: clamp(1.5rem, 4vw, 2.75rem) clamp(2rem, 6vw, 4rem); }
.overview {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: .75rem 1rem;
  margin-block-end: var(--gap);
}
.control {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-block-size: 2.75rem;
  max-inline-size: 100%;
  padding: .5rem .875rem;
  border: 1px solid;
  border-radius: .375rem;
  font: inherit;
  font-size: .875rem;
  font-weight: 650;
  text-align: center;
}
.refresh {
  border-color: var(--control-rule);
  background: var(--panel);
  color: var(--accent);
  text-decoration: none;
}
.refresh:hover { background: var(--accent-wash); text-decoration: underline; }
.refresh:active { background: var(--subtle); }
.stop-strip {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: .875rem 1.5rem;
  padding: var(--panel-pad);
  background: var(--panel);
  border: 1px solid var(--rule);
  border-inline-start: 3px solid var(--danger);
  border-radius: .5rem;
}
.stop-strip.is-stopped { background: var(--danger-wash); }
.stop-strip h2 { color: var(--danger); }
.stop-copy { flex: 1 1 29rem; min-inline-size: 0; }
.stop-copy p { margin-block-start: .375rem; color: var(--secondary); font-size: .9375rem; }
.stop-copy .failure { color: var(--danger); }
.stop-button {
  background: var(--danger-button);
  border-color: var(--danger-button);
  color: var(--danger-button-ink);
}
.stop-button:hover { background: var(--danger-hover); }
.stop-button:active { background: var(--danger-active); }
.status-grid, .logs-grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  align-items: start;
  gap: var(--gap);
  margin-block-start: var(--gap);
}
.panel {
  min-inline-size: 0;
  border: 1px solid var(--rule);
  border-radius: .5rem;
  background: var(--panel);
  font-size: .9375rem;
}
.panel-heading {
  padding: .875rem var(--panel-pad);
  border-block-end: 1px solid var(--rule);
}
.panel-note { padding: .75rem var(--panel-pad); color: var(--secondary); }
.panel-note + ul, .panel-note + dl, .panel-note + .table-scroll { border-block-start: 1px solid var(--rule); }
.rows { padding: 0; list-style: none; }
.rows > * {
  display: grid;
  gap: .25rem .875rem;
  padding: .625rem var(--panel-pad);
}
.rows > * + * { border-block-start: 1px solid var(--rule); }
.item-row { grid-template-columns: minmax(0, 1fr) fit-content(42%); }
.item-name, .permissions dt { font-weight: 620; }
.item-status { color: var(--secondary); text-align: end; }
.permission-row { grid-template-columns: min(5.5rem, 35%) minmax(0, 1fr); }
.permission-row dd { color: var(--secondary); }
.metric-label {
  display: flex;
  align-items: baseline;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: .125rem .875rem;
}
.metric-value { color: var(--accent); font-size: .875rem; }
.metric-row { gap: .375rem; padding-block: .75rem; }
meter { display: block; inline-size: 100%; block-size: .75rem; }
@media (forced-colors: none) {
  meter { appearance: none; background: var(--meter-track); border-radius: .25rem; }
  meter::-webkit-meter-bar { block-size: 100%; background: var(--meter-track); border: 0; }
  meter::-webkit-meter-optimum-value { background: var(--accent); border-radius: .25rem; }
  meter::-moz-meter-bar { background: var(--accent); border-radius: .25rem; }
}
.table-scroll { overflow-x: auto; }
.table-scroll:focus-visible { outline-offset: -3px; }
table { border-collapse: collapse; inline-size: 100%; min-inline-size: 25rem; }
th, td { padding: .625rem .625rem; text-align: start; vertical-align: top; }
tr > :first-child { padding-inline-start: var(--panel-pad); }
tr > :last-child { padding-inline-end: var(--panel-pad); }
thead th {
  background: var(--subtle);
  color: var(--secondary);
  font-size: .8125rem;
  font-weight: 675;
  white-space: nowrap;
}
tbody tr { border-block-start: 1px solid var(--rule); }
tbody th { font-weight: 620; }
.event-detail { display: block; color: var(--secondary); font-size: .8125rem; font-weight: 400; }
.elapsed { text-align: end; }
.numeric, time { white-space: nowrap; color: var(--secondary); font-size: .875rem; }
.result { font-weight: 620; white-space: nowrap; }
.success { color: var(--accent); }
.failure { color: var(--danger); }
.runtime-row { grid-template-columns: max-content minmax(0, 1fr); }
@media (min-width: 43rem) {
  .status-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .jobs { grid-column: 1 / -1; }
}
@media (min-width: 59rem) {
  .status-grid { grid-template-columns: repeat(6, minmax(0, 1fr)); }
  .status-grid > .panel { grid-column: span 2; }
  .status-grid > :is(.permissions, .gpu) { grid-column: span 3; }
  .logs-grid { grid-template-columns: minmax(0, 2fr) minmax(0, 1fr); }
}
</style>
</head>
<body>
<header class="masthead"><p class="frame brand">Gemini Harness</p></header>
<main class="frame">
  <div class="overview">
    <h1>Workspace overview</h1>
    <a class="control refresh" href="/">Refresh</a>
  </div>
  <section class="stop-strip{{if .Stopped}} is-stopped{{end}}" aria-labelledby="emergency-stop-heading">
    <div class="stop-copy">
      <h2 id="emergency-stop-heading">{{if .Stopped}}Emergency stop engaged{{else}}Emergency stop{{end}}</h2>
      <p id="stop-effect">{{if .Stopped}}{{if .Stopping}}Stopping active operations. {{end}}Mutating tools stay disabled until restart. Job admission requires a separate reset.{{else}}Cancel active operations and block further changes. Job admission stays paused across restarts.{{end}}</p>
      {{if .JobsStopFailed}}<p class="failure"><strong>Job cancellation failed.</strong> One or more jobs may still be running.</p>{{end}}
    </div>
    {{if not .Stopped}}
    <form method="post" action="/emergency-stop">
      <input type="hidden" name="token" value="{{.Token}}">
      <button class="control stop-button" type="submit" aria-describedby="stop-effect">Engage emergency stop</button>
    </form>
    {{end}}
  </section>

  <div class="status-grid">
    {{range .Sections}}
    <section class="panel{{if eq .Title "Jobs"}} jobs{{else if eq .Title "Permissions"}} permissions{{end}}">
      <h2 class="panel-heading">{{.Title}}</h2>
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
      <h2 class="panel-heading">GPU</h2>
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
      <h2 class="panel-heading" id="tool-audit-heading">Tool audit</h2>
      {{if .AuditErr}}<p class="panel-note">Audit log unavailable.</p>{{else if not .Audit}}<p class="panel-note">No tool calls yet.</p>{{end}}
      {{if .Audit}}
      <div class="table-scroll" role="region" tabindex="0" aria-labelledby="tool-audit-heading">
        <table aria-labelledby="tool-audit-heading">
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
      <h2 class="panel-heading">Runtime log</h2>
      {{if .Events}}
      <ul class="rows" role="list">
        {{range .Events}}
        <li class="runtime-row">
          <time datetime="{{.At.Format "2006-01-02T15:04:05Z07:00"}}">{{clock .At}}</time>
          <span{{if or (eq .Event "desktop_unavailable") (eq .Event "stop_error") (eq .Event "job_stop_error")}} class="failure"{{end}}>{{event .Event}}</span>
        </li>
        {{end}}
      </ul>
      {{else}}<p class="panel-note">No recent runtime events.</p>{{end}}
    </section>
  </div>
</main>
</body>
</html>`))
