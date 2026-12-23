// Package dashboard serves the loopback Control Center HTML UI, SSE telemetry stream,
// and CSRF-protected live policy/control/settings endpoints.
package dashboard

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/clientcfg"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/piext"
)

//go:embed template.html
var dashboardHTML string

//go:embed styles.css
var dashboardCSS []byte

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

// JobLogRequest carries query parameters for /api/job/log.
type JobLogRequest struct {
	JobID     string
	Cursor    *int64
	TailLines int
}

// Data holds the initial SSR snapshot state for the Control Center shell.
type Data struct {
	Version, WorkspaceRoot, ExecutionMode, CDPURL, GPUState, Token string
	AllowGit, AllowNetwork, AllowGPU, HasActions           bool
	PiExtensionsEnabled, Stopped, Stopping, JobsStopFailed bool
	UptimeSec                                              int
	PiExt                                                  piext.Status
	Projects                                               []Project
	Jobs                                                   []Job
	Sections                                               []Section
	GPU                                                    []Metric
}

// Actions configures live control, telemetry, and settings endpoints on the dashboard.
type Actions struct {
	UpdatePolicy   func(allowNetwork, allowGPU, allowGit bool, cdpURL string, persist bool) error
	ReloadConfig   func() error
	JobControl     func(ctx context.Context, jobID, action string) (any, error)
	JobLog         func(ctx context.Context, jobID string) (any, error)
	JobLogEx       func(ctx context.Context, req JobLogRequest) (any, error)
	ProjectRefresh func(ctx context.Context, projectID string) (any, error)
	ProjectUpsert  func(ctx context.Context, payload map[string]any) (any, error)
	ProjectDelete  func(ctx context.Context, projectID string) (any, error)
	PiExtReload    func(ctx context.Context) (any, error)
	PiExtCompat    func(ctx context.Context, targetPath string) (any, error)
	LightState     func() map[string]any

	// Rich 6-page Control Center data providers.
	Overview    func(ctx context.Context) (any, error)
	Projects    func(ctx context.Context) (any, error)
	Jobs        func(ctx context.Context, statusFilter, projectID string, limit int) (any, error)
	Extensions  func(ctx context.Context) (any, error)
	Connections func(ctx context.Context) (any, error)

	// Canonical Settings management.
	SettingsSnapshot func() (config.SettingsSnapshot, error)
	SettingsPreview  func(revision string, patch map[string]any) (config.PatchResult, error)
	SettingsSave     func(revision string, patch map[string]any) (config.PatchResult, error)
	SettingsReset    func(revision string) (config.PatchResult, error)

	// Optional 7th tab: Team Board collaboration plane (RFC-0007).
	TeamBoard             func(ctx context.Context) (any, error)
	TeamBoardPost         func(ctx context.Context, payload map[string]any) (any, error)
	TeamBoardRevokeClaim  func(ctx context.Context, payload map[string]any) (any, error)
	TeamBoardRevokeMember func(ctx context.Context, payload map[string]any) (any, error)

	ClearEmergencyStop func(ctx context.Context) (any, error)

	BrowserBridge       http.Handler
	BrowserBridgeStatus func() any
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

// Token returns the per-instance CSRF token required by dashboard POST requests.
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
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")

	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(peer).IsLoopback() || r.Host != d.host || hasForwardingHeaders(r.Header) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if r.URL.Path == "/ws/browser-bridge" {
		if d.actions != nil && d.actions.BrowserBridge != nil {
			d.actions.BrowserBridge.ServeHTTP(w, r)
			return
		}
		http.Error(w, "Browser bridge unavailable", http.StatusServiceUnavailable)
		return
	}
	origins := r.Header.Values("Origin")
	sameOrigin := len(origins) == 1 && origins[0] == "http://"+d.host
	if len(origins) != 0 && !sameOrigin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	switch r.URL.Path {
	case "/", "/overview", "/projects", "/jobs", "/extensions", "/connections", "/settings", "/teamboard":
		if requireMethod(w, r, http.MethodGet) {
			d.show(w, r)
		}
	case "/styles.css":
		if requireMethod(w, r, http.MethodGet) {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = w.Write(dashboardCSS)
		}
	case "/app.js":
		if requireMethod(w, r, http.MethodGet) {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			_, _ = w.Write(dashboardJS)
		}
	case "/emergency-stop":
		d.handleEmergencyStop(w, r, sameOrigin)
	case "/api/emergency/clear":
		d.handleEmergencyClear(w, r, sameOrigin)
	case "/api/events":
		if requireMethod(w, r, http.MethodGet) {
			d.streamEvents(w, r)
		}
	case "/api/ui/ws":
		if requireMethod(w, r, http.MethodGet) {
			d.handleUIWebSocket(w, r, sameOrigin)
		}
	case "/api/browser-bridge":
		d.handleGET(w, r, func(_ context.Context) (any, error) {
			if d.actions != nil && d.actions.BrowserBridgeStatus != nil {
				return d.actions.BrowserBridgeStatus(), nil
			}
			return map[string]any{"connected": false}, nil
		})
	case "/api/overview":
		d.handleGET(w, r, func(ctx context.Context) (any, error) {
			if d.actions != nil && d.actions.Overview != nil {
				return d.actions.Overview(ctx)
			}
			return d.fallbackOverview(ctx), nil
		})
	case "/api/projects":
		d.handleGET(w, r, func(ctx context.Context) (any, error) {
			if d.actions != nil && d.actions.Projects != nil {
				return d.actions.Projects(ctx)
			}
			snap := d.snapshot(ctx)
			return map[string]any{"projects": snap.Projects}, nil
		})
	case "/api/projects/upsert":
		d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.ProjectUpsert == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "project management unavailable"}
			}
			res, err := d.actions.ProjectUpsert(ctx, body)
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "result": res}
		})
	case "/api/projects/delete":
		d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.ProjectDelete == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "project deletion unavailable"}
			}
			id, _ := body["project_id"].(string)
			res, err := d.actions.ProjectDelete(ctx, strings.TrimSpace(id))
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "result": res}
		})
	case "/api/projects/refresh":
		d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.ProjectRefresh == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "project refresh unavailable"}
			}
			id, _ := body["project_id"].(string)
			res, err := d.actions.ProjectRefresh(ctx, strings.TrimSpace(id))
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "result": res}
		})
	case "/api/jobs":
		d.handleGET(w, r, func(ctx context.Context) (any, error) {
			q := r.URL.Query()
			limit := 50
			if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
				if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
					limit = n
				}
			}
			if d.actions != nil && d.actions.Jobs != nil {
				return d.actions.Jobs(ctx, strings.TrimSpace(q.Get("status")), strings.TrimSpace(q.Get("project_id")), limit)
			}
			snap := d.snapshot(ctx)
			return map[string]any{"jobs": snap.Jobs}, nil
		})
	case "/api/job/log", "/api/jobs/output":
		d.handleJobLog(w, r)
	case "/api/jobs/control":
		d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.JobControl == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "job control unavailable"}
			}
			jobID, _ := body["job_id"].(string)
			action, _ := body["action"].(string)
			res, err := d.actions.JobControl(ctx, strings.TrimSpace(jobID), strings.TrimSpace(action))
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "result": res}
		})
	case "/api/extensions":
		d.handleGET(w, r, func(ctx context.Context) (any, error) {
			if d.actions != nil && d.actions.Extensions != nil {
				return d.actions.Extensions(ctx)
			}
			snap := d.snapshot(ctx)
			return map[string]any{"enabled": snap.PiExtensionsEnabled, "pi": snap.PiExt}, nil
		})
	case "/api/extensions/compat":
		d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.PiExtCompat == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "compatibility check unavailable"}
			}
			target, _ := body["path"].(string)
			res, err := d.actions.PiExtCompat(ctx, strings.TrimSpace(target))
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "result": res}
		})
	case "/api/extensions/reload":
		d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, _ map[string]any) (int, any) {
			if d.actions == nil || d.actions.PiExtReload == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "pi extensions reload unavailable"}
			}
			res, err := d.actions.PiExtReload(ctx)
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, res
		})
	case "/api/connections":
		d.handleGET(w, r, func(ctx context.Context) (any, error) {
			if d.actions != nil && d.actions.Connections != nil {
				return d.actions.Connections(ctx)
			}
			return map[string]any{"ok": true, "connections": []any{}}, nil
		})
	case "/api/connections/clients":
		d.handleGET(w, r, func(_ context.Context) (any, error) {
			return map[string]any{"ok": true, "clients": clientcfg.ListTargets()}, nil
		})
	case "/api/connections/client-snippet":
		d.handleClientSnippet(w, r)
	case "/api/settings":
		d.handleGET(w, r, func(_ context.Context) (any, error) {
			if d.actions == nil || d.actions.SettingsSnapshot == nil {
				return nil, errors.New("settings unavailable")
			}
			return d.actions.SettingsSnapshot()
		})
	case "/api/settings/preview":
		d.handleJSONPost(w, r, sameOrigin, func(_ context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.SettingsPreview == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "settings preview unavailable"}
			}
			rev, _ := body["revision"].(string)
			patch, _ := body["patch"].(map[string]any)
			if patch == nil {
				patch = map[string]any{}
			}
			res, err := d.actions.SettingsPreview(rev, patch)
			if errors.Is(err, config.ErrRevisionConflict) {
				return http.StatusConflict, map[string]any{"ok": false, "conflict": true, "error": err.Error()}
			}
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": res.Valid, "result": res}
		})
	case "/api/settings/save":
		d.handleJSONPost(w, r, sameOrigin, func(_ context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.SettingsSave == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "settings save unavailable"}
			}
			rev, _ := body["revision"].(string)
			patch, _ := body["patch"].(map[string]any)
			if patch == nil {
				patch = map[string]any{}
			}
			res, err := d.actions.SettingsSave(rev, patch)
			if errors.Is(err, config.ErrRevisionConflict) {
				return http.StatusConflict, map[string]any{"ok": false, "conflict": true, "error": err.Error()}
			}
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error(), "result": res}
			}
			if !res.Valid {
				return http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": res.Validation.Error().Error(), "result": res}
			}
			return http.StatusOK, map[string]any{"ok": true, "result": res}
		})
	case "/api/settings/reset":
		d.handleJSONPost(w, r, sameOrigin, func(_ context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.SettingsReset == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "settings reset unavailable"}
			}
			rev, _ := body["revision"].(string)
			res, err := d.actions.SettingsReset(rev)
			if errors.Is(err, config.ErrRevisionConflict) {
				return http.StatusConflict, map[string]any{"ok": false, "conflict": true, "error": err.Error()}
			}
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": res.Valid, "result": res}
		})
	case "/api/settings/reload":
		d.handleJSONPost(w, r, sameOrigin, func(_ context.Context, _ map[string]any) (int, any) {
			if d.actions == nil || d.actions.ReloadConfig == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "config reload unavailable"}
			}
			if err := d.actions.ReloadConfig(); err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			var snap any
			if d.actions.SettingsSnapshot != nil {
				if s, err := d.actions.SettingsSnapshot(); err == nil {
					snap = s
				}
			}
			return http.StatusOK, map[string]any{"ok": true, "snapshot": snap}
		})
	case "/api/teamboard":
		d.handleGET(w, r, func(ctx context.Context) (any, error) {
			if d.actions != nil && d.actions.TeamBoard != nil {
				return d.actions.TeamBoard(ctx)
			}
			return map[string]any{
				"enabled":      false,
				"boards":       []any{},
				"participants": []any{},
				"messages":     []any{},
				"claims":       []any{},
			}, nil
		})
	case "/api/teamboard/post":
		d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.TeamBoardPost == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "team board posting unavailable"}
			}
			res, err := d.actions.TeamBoardPost(ctx, body)
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "result": res}
		})
	case "/api/teamboard/revoke-claim":
		d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.TeamBoardRevokeClaim == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "team board claim revocation unavailable"}
			}
			res, err := d.actions.TeamBoardRevokeClaim(ctx, body)
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "result": res}
		})
	case "/api/teamboard/revoke-member":
		d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, body map[string]any) (int, any) {
			if d.actions == nil || d.actions.TeamBoardRevokeMember == nil {
				return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "team board member revocation unavailable"}
			}
			res, err := d.actions.TeamBoardRevokeMember(ctx, body)
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "result": res}
		})
	case "/action/policy", "/action/reload", "/action/job/control", "/action/project/refresh", "/action/piext/reload":
		d.handleAction(w, r, sameOrigin)
	default:
		http.NotFound(w, r)
	}
}

func (d *Dashboard) handleEmergencyStop(w http.ResponseWriter, r *http.Request, sameOrigin bool) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind == "application/json" {
		if !sameOrigin || !d.validHeaderCSRF(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if d.controller != nil {
			d.controller.EmergencyStop()
		}
		writeDashJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"stopped": d.controller != nil && d.controller.IsStopped(),
		})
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
}

func (d *Dashboard) handleEmergencyClear(w http.ResponseWriter, r *http.Request, sameOrigin bool) {
	d.handleJSONPost(w, r, sameOrigin, func(ctx context.Context, _ map[string]any) (int, any) {
		if d.actions != nil && d.actions.ClearEmergencyStop != nil {
			res, err := d.actions.ClearEmergencyStop(ctx)
			if err != nil {
				return http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()}
			}
			return http.StatusOK, map[string]any{
				"ok":      true,
				"stopped": d.controller != nil && d.controller.IsStopped(),
				"result":  res,
			}
		}
		if clearer, ok := d.controller.(interface{ ClearEmergencyStop() }); ok {
			clearer.ClearEmergencyStop()
			return http.StatusOK, map[string]any{
				"ok":      true,
				"stopped": d.controller != nil && d.controller.IsStopped(),
			}
		}
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "emergency stop clear unavailable"}
	})
}

func (d *Dashboard) handleJobLog(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if d.actions == nil || (d.actions.JobLog == nil && d.actions.JobLogEx == nil) {
		writeDashJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "jobs unavailable"})
		return
	}
	q := r.URL.Query()
	jobID := strings.TrimSpace(q.Get("id"))
	if jobID == "" {
		writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "job id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var (
		res any
		err error
	)
	if d.actions.JobLogEx != nil {
		req := JobLogRequest{JobID: jobID, TailLines: 200}
		if rawTail := strings.TrimSpace(q.Get("tail_lines")); rawTail != "" {
			n, convErr := strconv.Atoi(rawTail)
			if convErr != nil || n < 0 || n > 200 {
				writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "tail_lines must be between 0 and 200"})
				return
			}
			req.TailLines = n
		}
		if rawCursor := strings.TrimSpace(q.Get("cursor")); rawCursor != "" {
			c, convErr := strconv.ParseInt(rawCursor, 10, 64)
			if convErr != nil || c < 0 {
				writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "cursor must be a non-negative integer"})
				return
			}
			req.Cursor = &c
		}
		res, err = d.actions.JobLogEx(ctx, req)
	} else {
		res, err = d.actions.JobLog(ctx, jobID)
	}
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(strings.ToLower(err.Error()), "not found") || strings.Contains(strings.ToLower(err.Error()), "unknown job") {
			status = http.StatusNotFound
		}
		writeDashJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeDashJSON(w, http.StatusOK, res)
}

func (d *Dashboard) handleGET(w http.ResponseWriter, r *http.Request, fn func(context.Context) (any, error)) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := fn(ctx)
	if err != nil {
		writeDashJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeDashJSON(w, http.StatusOK, res)
}

func (d *Dashboard) handleJSONPost(w http.ResponseWriter, r *http.Request, sameOrigin bool, fn func(context.Context, map[string]any) (int, any)) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if !sameOrigin || !d.validHeaderCSRF(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind != "application/json" && kind != "" {
		writeDashJSON(w, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "error": "Content-Type must be application/json"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "failed to read request body"})
		return
	}
	body := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&body); err != nil {
			writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON payload"})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	status, payload := fn(ctx, body)
	writeDashJSON(w, status, payload)
}

func (d *Dashboard) validHeaderCSRF(r *http.Request) bool {
	tok := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if tok == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(d.token)) == 1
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
		on := func(k string) bool { v := r.PostForm.Get(k); return v == "1" || v == "on" || v == "true" }
		persist := on("persist")
		err := d.actions.UpdatePolicy(on("allow_network"), on("allow_gpu"), on("allow_git"), strings.TrimSpace(r.PostForm.Get("cdp_url")), persist)
		return map[string]any{"ok": err == nil, "runtime": "native", "persisted": persist}, err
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

func (d *Dashboard) fallbackOverview(ctx context.Context) map[string]any {
	snap := d.snapshot(ctx)
	mode := string(config.ExecutionMode(snap.ExecutionMode).Normalize())
	return map[string]any{
		"version":               snap.Version,
		"runtime":               "native",
		"execution_mode":        mode,
		"workspace_root":        snap.WorkspaceRoot,
		"uptime_sec":            snap.UptimeSec,
		"stopped":               d.controller != nil && d.controller.IsStopped(),
		"jobs_stop_failed":      snap.JobsStopFailed,
		"allow_git":             snap.AllowGit,
		"allow_network":         snap.AllowNetwork,
		"allow_gpu":             snap.AllowGPU,
		"cdp_url":               snap.CDPURL,
		"pi_extensions_enabled": snap.PiExtensionsEnabled,
		"projects":              snap.Projects,
		"jobs":                  snap.Jobs,
		"gpu":                   snap.GPU,
		"gpu_state":             snap.GPUState,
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
				if j.Status == "running" || j.Status == "starting" {
					runningJobs++
				}
			}
			state = map[string]any{
				"runtime":        "native",
				"execution_mode": string(config.ExecutionMode(snap.ExecutionMode).Normalize()),
				"version":        snap.Version,
				"uptime_sec":     snap.UptimeSec,
				"jobs_running":   runningJobs,
				"stopped":        d.controller != nil && d.controller.IsStopped(),
			}
		}
		state["ts"] = time.Now().UTC().Format(time.RFC3339)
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
	body, err := json.Marshal(payload)
	if err != nil {
		body = []byte(`{"ok":false,"error":"internal JSON encoding error"}`)
		status = http.StatusInternalServerError
	}
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (d *Dashboard) handleClientSnippet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeDashJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	targetRaw := strings.TrimSpace(q.Get("target"))
	if targetRaw == "" {
		targetRaw = string(clientcfg.TargetAntigravity)
	}
	target, err := clientcfg.ParseTarget(targetRaw)
	if err != nil {
		writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var transport clientcfg.TransportKind
	if raw := strings.TrimSpace(q.Get("transport")); raw != "" {
		transport, err = clientcfg.ParseTransport(raw)
		if err != nil {
			writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	var scope clientcfg.Scope
	if raw := strings.TrimSpace(q.Get("scope")); raw != "" {
		scope, err = clientcfg.ParseScope(raw)
		if err != nil {
			writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	snap := d.snapshot(ctx)
	res, err := clientcfg.Render(clientcfg.RenderOptions{
		Target:        target,
		Transport:     transport,
		Scope:         scope,
		EndpointURL:   strings.TrimSpace(q.Get("url")),
		WorkspaceRoot: snap.WorkspaceRoot,
	})
	if err != nil {
		writeDashJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeDashJSON(w, http.StatusOK, map[string]any{"ok": true, "snippet": res})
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
