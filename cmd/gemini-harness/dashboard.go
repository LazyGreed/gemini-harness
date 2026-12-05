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
<title>Gemini Harness</title>
<style>
:root { color-scheme: light dark; font-family: system-ui, sans-serif; }
body { max-width: 52rem; margin: auto; padding: 1.25rem; line-height: 1.5; overflow-wrap: anywhere; }
h1, h2 { line-height: 1.2; }
h1 { margin: 0 0 .5rem; }
h2 { font-size: 1.15rem; margin: 0 0 .5rem; }
section { padding: 1rem 0; border-top: 1px solid GrayText; }
section p { margin: .5rem 0; }
header { padding: 1rem 0 1.5rem; }
button { color: #fff; background: #9b231b; border: 1px solid #b44e46; padding: .6rem .9rem; min-height: 44px; font: inherit; font-weight: 650; cursor: pointer; }
button:hover, button:active { background: #7d1c15; }
:focus-visible { outline: 3px solid Highlight; outline-offset: 3px; }
ul { margin: .5rem 0; padding-inline-start: 1.5rem; }
li + li { margin-top: .3rem; }
time { font-variant-numeric: tabular-nums; }
meter { display: block; width: min(100%, 16rem); height: 1.25rem; }
</style>
</head>
<body>
<header>
<h1>Gemini Harness</h1>
{{if .Stopped}}<p><strong>Emergency stop engaged.</strong> {{if .Stopping}}Stopping active operations. {{end}}Mutating tools stay disabled until restart. Job admission requires a separate reset.</p>
{{else}}<p>Cancel active operations and block further changes. Job admission stays paused across restarts.</p>
<form method="post" action="/emergency-stop"><input type="hidden" name="token" value="{{.Token}}"><button type="submit">Engage emergency stop</button></form>{{end}}
{{if .JobsStopFailed}}<p><strong>Job cancellation failed.</strong> One or more jobs may still be running.</p>{{end}}
</header>
<main>
{{range .Sections}}<section><h2>{{.Title}}</h2>{{if .State}}<p>{{.State}}</p>{{end}}
{{if .Rows}}<ul>{{range .Rows}}<li><strong>{{.Title}}</strong> {{.Detail}}</li>{{end}}</ul>{{end}}</section>{{end}}
<section><h2>GPU</h2>{{if .GPUState}}<p>{{.GPUState}}</p>{{end}}
{{range $i, $metric := .GPU}}<p><label for="gpu-{{$i}}">{{$metric.Name}} · {{$metric.Text}}</label>
<meter id="gpu-{{$i}}" min="0" max="{{$metric.Max}}" value="{{$metric.Value}}">{{$metric.Text}}</meter></p>{{end}}</section>
<section><h2>Tool audit</h2>{{if .AuditErr}}<p>Audit log unavailable.</p>{{else if not .Audit}}<p>No tool calls yet.</p>{{end}}
{{if .Audit}}<ul>{{range .Audit}}<li><time datetime="{{.At.Format "2006-01-02T15:04:05Z07:00"}}">{{clock .At}}</time> <strong>{{if .Tool}}{{.Tool}}{{else}}Unknown tool{{end}}</strong> · {{if .OK}}Succeeded{{else}}Failed{{end}} · {{.DurationMS}} ms</li>{{end}}</ul>{{end}}</section>
<section><h2>Runtime log</h2>{{if not .Events}}<p>No recent runtime events.</p>{{else}}<ul>{{range .Events}}
<li><time datetime="{{.At.Format "2006-01-02T15:04:05Z07:00"}}">{{clock .At}}</time> {{event .Event}}</li>
{{end}}</ul>{{end}}</section>
</main>
</body>
</html>`))
