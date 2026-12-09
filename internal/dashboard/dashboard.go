// Package dashboard serves the loopback Control Center HTML UI, SSE telemetry stream,
// and CSRF-protected live policy/control actions.
package dashboard

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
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

//go:embed template.html
var dashboardHTML string

//go:embed app.js
var dashboardJS []byte

// Row is a single key/detail line in a dashboard section.
type Row struct {
	Title, Detail string
}

// Section renders a titled panel on the dashboard.
type Section struct {
	Title, State string
	Rows         []Row
}

// Metric renders a meter bar in the telemetry panel.
type Metric struct {
	Name, Text string
	Value, Max float64
}

// Project summarizes a registered workspace project for the dashboard.
type Project struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	RootPath string `json:"root_path"`
	RepoURL  string `json:"repo_url,omitempty"`
}

// Job summarizes a background job for the dashboard.
type Job struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	PID    int    `json:"pid"`
}

// Data holds the rendered snapshot state for the Control Center page.
type Data struct {
	Version, WorkspaceRoot, ExecutionMode, CDPURL, GPUState, Token string
	AllowGit, AllowNetwork, AllowGPU, HasActions                   bool
	PiExtensionsEnabled, Stopped, Stopping, JobsStopFailed         bool
	UptimeSec                                                      int
	PiExt                                                          piext.Status
	Projects                                                       []Project
	Jobs                                                           []Job
	Sections                                                       []Section
	GPU                                                            []Metric
}

// Actions configures optional live control endpoints on the dashboard.
type Actions struct {
	UpdatePolicy   func(executionMode string, allowNetwork, allowGPU, allowGit bool, cdpURL string, persist bool) error
	ReloadConfig   func() error
	JobControl     func(ctx context.Context, jobID, action string) (any, error)
	JobLog         func(ctx context.Context, jobID string) (any, error)
	ProjectRefresh func(ctx context.Context, projectID string) (any, error)
	PiExtReload    func(ctx context.Context) (any, error)
	LightState     func() map[string]any
}

// Controller decouples the dashboard emergency-stop UI from dispatcher internals.
type Controller interface {
	EmergencyStop()
	IsStopped() bool
	StoppedChan() <-chan struct{}
}

// Dashboard serves the loopback Control Center HTTP handler.
type Dashboard struct {
	host, token string
	controller  Controller
	snapshot    func(context.Context) Data
	actions     *Actions
	sseClients  atomic.Int32
}

// New creates a read-only + emergency-stop dashboard bound to host.
func New(host string, controller Controller, snapshot func(context.Context) Data) (*Dashboard, error) {
	return NewWithActions(host, controller, snapshot, nil)
}

// NewWithActions creates a dashboard with optional live policy/control actions.
func NewWithActions(host string, controller Controller, snapshot func(context.Context) Data, actions *Actions) (*Dashboard, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return nil, err
	}
	return &Dashboard{
		host:       host,
		token:      hex.EncodeToString(value),
		controller: controller,
		snapshot:   snapshot,
		actions:    actions,
	}, nil
}

// Token returns the per-instance CSRF token required by dashboard POST forms.
func (d *Dashboard) Token() string {
	return d.token
}

const maxSSEClients = 16

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}

// ServeHTTP enforces loopback/same-origin/CSRF checks and routes dashboard endpoints.
func (d *Dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
			_, _ = w.Write(dashboardJS)
		}
	case "/emergency-stop":
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		if !d.validCSRF(w, r, sameOrigin, 1024, true) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if d.controller != nil {
			d.controller.EmergencyStop()
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	case "/api/job/log":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		if d.actions == nil || d.actions.JobLog == nil {
			writeDashJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "jobs unavailable"})
			return
		}
		res, err := d.actions.JobLog(r.Context(), strings.TrimSpace(r.URL.Query().Get("id")))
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

func (d *Dashboard) validCSRF(w http.ResponseWriter, r *http.Request, sameOrigin bool, maxBytes int64, exclusive bool) bool {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if !sameOrigin || kind != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		return false
	}
	if exclusive && len(r.PostForm) != 1 {
		return false
	}
	if len(r.PostForm["token"]) != 1 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) == 1
}

func (d *Dashboard) handleAction(w http.ResponseWriter, r *http.Request, sameOrigin bool) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if d.actions == nil {
		http.Error(w, "Actions unavailable", http.StatusServiceUnavailable)
		return
	}
	if !d.validCSRF(w, r, sameOrigin, 32<<10, false) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	wantJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	res, err := d.dispatchAction(ctx, r)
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

func (d *Dashboard) dispatchAction(ctx context.Context, r *http.Request) (any, error) {
	switch r.URL.Path {
	case "/action/policy":
		if d.actions.UpdatePolicy == nil {
			return nil, fmt.Errorf("policy update unavailable")
		}
		mode := r.PostForm.Get("execution_mode")
		on := func(k string) bool { v := r.PostForm.Get(k); return v == "1" || v == "on" }
		persist := on("persist")
		err := d.actions.UpdatePolicy(mode, on("allow_network"), on("allow_gpu"), on("allow_git"), strings.TrimSpace(r.PostForm.Get("cdp_url")), persist)
		return map[string]any{"ok": err == nil, "execution_mode": mode, "persisted": persist}, err
	case "/action/reload":
		if d.actions.ReloadConfig == nil {
			return nil, fmt.Errorf("config reload unavailable")
		}
		err := d.actions.ReloadConfig()
		return map[string]any{"ok": err == nil}, err
	case "/action/job/control":
		if d.actions.JobControl == nil {
			return nil, fmt.Errorf("job control unavailable")
		}
		return d.actions.JobControl(ctx, r.PostForm.Get("job_id"), r.PostForm.Get("action"))
	case "/action/project/refresh":
		if d.actions.ProjectRefresh == nil {
			return nil, fmt.Errorf("project refresh unavailable")
		}
		return d.actions.ProjectRefresh(ctx, r.PostForm.Get("project_id"))
	case "/action/piext/reload":
		if d.actions.PiExtReload == nil {
			return nil, fmt.Errorf("pi extensions reload unavailable")
		}
		return d.actions.PiExtReload(ctx)
	default:
		return nil, fmt.Errorf("unknown action")
	}
}

func (d *Dashboard) streamEvents(w http.ResponseWriter, r *http.Request) {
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
		if d.actions != nil && d.actions.LightState != nil {
			state = d.actions.LightState()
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
				"stopped":        d.controller != nil && d.controller.IsStopped(),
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

func (d *Dashboard) show(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	data := d.snapshot(ctx)
	data.HasActions = d.actions != nil
	if d.controller != nil {
		data.Stopped = d.controller.IsStopped()
		if data.Stopped {
			select {
			case <-d.controller.StoppedChan():
			default:
				data.Stopping = true
			}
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
}).Parse(dashboardHTML))
