package cdp

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

const maxCapturedEvents = 200

var errSessionClosed = errors.New("cdp session closed")

// Target represents an inspectable Chrome DevTools Protocol target (tab/page).
type Target struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl,omitempty"`
}

// ConsoleEvent captures Runtime.consoleAPICalled or Runtime.exceptionThrown.
type ConsoleEvent struct {
	At    time.Time `json:"at"`
	Level string    `json:"level"`
	Text  string    `json:"text"`
}

// NetworkEvent captures Network.responseReceived / Network.loadingFailed.
type NetworkEvent struct {
	At     time.Time `json:"at"`
	Status int       `json:"status"`
	Method string    `json:"method,omitempty"`
	URL    string    `json:"url"`
	Type   string    `json:"type,omitempty"`
	Error  string    `json:"error,omitempty"`
}

// Snapshot summarizes live Chrome CDP availability for the dashboard.
type Snapshot struct {
	URL       string   `json:"url"`
	Connected bool     `json:"connected"`
	Browser   string   `json:"browser,omitempty"`
	Targets   []Target `json:"targets,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// Client connects to a loopback Chrome/Chromium remote debugging endpoint and
// maintains persistent per-target sessions for console/network event capture.
type Client struct {
	root       string
	mu         sync.RWMutex
	launchMu   sync.Mutex
	cdpURL     string
	hostMode   func() bool
	http       *http.Client
	sessions   map[string]*targetSession
	managedCmd *exec.Cmd
	managedDir string
}

// SetHostMode registers a dynamic check for execution_mode == "host".
func (c *Client) SetHostMode(fn func() bool) {
	c.mu.Lock()
	c.hostMode = fn
	c.mu.Unlock()
}

// New creates a CDP client targeting cdpURL (defaults to http://127.0.0.1:9222).
func New(workspaceRoot, cdpURL string) (*Client, error) {
	if strings.TrimSpace(cdpURL) == "" {
		cdpURL = "http://127.0.0.1:9222"
	}
	if err := validateLoopbackURL(cdpURL); err != nil {
		return nil, err
	}
	return &Client{
		root:     workspaceRoot,
		cdpURL:   strings.TrimRight(cdpURL, "/"),
		http:     &http.Client{Timeout: 4 * time.Second},
		sessions: make(map[string]*targetSession),
	}, nil
}

// Close closes all persistent target WebSocket sessions and stops any managed browser.
func (c *Client) Close() error {
	c.mu.Lock()
	sessions := c.sessions
	c.sessions = make(map[string]*targetSession)
	cmd := c.managedCmd
	dir := c.managedDir
	c.managedCmd = nil
	c.managedDir = ""
	c.mu.Unlock()
	for _, s := range sessions {
		s.close()
	}
	stopManagedBrowser(cmd, dir)
	return nil
}

// SetURL updates the target CDP endpoint live (must remain loopback).
func (c *Client) SetURL(cdpURL string) error {
	if strings.TrimSpace(cdpURL) == "" {
		cdpURL = "http://127.0.0.1:9222"
	}
	if err := validateLoopbackURL(cdpURL); err != nil {
		return err
	}
	var toClose map[string]*targetSession
	c.mu.Lock()
	if c.cdpURL != strings.TrimRight(cdpURL, "/") {
		toClose = c.sessions
		c.sessions = make(map[string]*targetSession)
	}
	c.cdpURL = strings.TrimRight(cdpURL, "/")
	c.mu.Unlock()
	for _, s := range toClose {
		s.close()
	}
	return nil
}

// URL returns the configured CDP base URL.
func (c *Client) URL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cdpURL
}

func validateLoopbackURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("cdp_url must be a valid http(s) URL")
	}
	host := u.Hostname()
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("cdp_url host %q must be loopback", host)
	}
	return nil
}

// Snapshot queries /json/version and /json/list without failing on an offline browser.
func (c *Client) Snapshot(ctx context.Context) Snapshot {
	base := c.URL()
	snap := Snapshot{URL: base}
	ver, err := c.fetchVersion(ctx, base)
	if err != nil {
		snap.Error = err.Error()
		return snap
	}
	snap.Connected = true
	snap.Browser = ver["Browser"]
	targets, err := c.listTargets(ctx, base)
	if err != nil {
		snap.Error = err.Error()
		return snap
	}
	snap.Targets = targets
	return snap
}

// Call dispatches browser_cdp tool actions.
func (c *Client) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "browser_cdp" {
		return nil, fmt.Errorf("unknown cdp tool %q", name)
	}
	action := argutil.Str(args, "action", "targets")
	switch action {
	case "targets":
		snap := c.Snapshot(ctx)
		if !snap.Connected {
			return map[string]any{
				"ok":        false,
				"url":       snap.URL,
				"connected": false,
				"error":     snap.Error,
				"hint":      "CDP endpoint offline; call browser_cdp with action: \"launch\" (or navigate/eval/click/type/screenshot, which auto-launch headless Chromium).",
			}, nil
		}
		return map[string]any{"ok": true, "url": snap.URL, "connected": true, "browser": snap.Browser, "targets": snap.Targets}, nil
	case "console":
		sess, target, err := c.sessionFor(ctx, argutil.Str(args, "target_id", ""))
		if err != nil {
			return nil, err
		}
		limit := argutil.Int(args, "limit", 50, 1, maxCapturedEvents)
		clear := argutil.Bool(args, "clear", false)
		events := sess.readConsole(limit, clear)
		return map[string]any{"ok": true, "target_id": target.ID, "events": events, "count": len(events)}, nil
	case "network":
		sess, target, err := c.sessionFor(ctx, argutil.Str(args, "target_id", ""))
		if err != nil {
			return nil, err
		}
		limit := argutil.Int(args, "limit", 50, 1, maxCapturedEvents)
		clear := argutil.Bool(args, "clear", false)
		errorsOnly := argutil.Bool(args, "errors_only", false)
		events := sess.readNetwork(limit, clear, errorsOnly)
		return map[string]any{"ok": true, "target_id": target.ID, "events": events, "count": len(events)}, nil
	case "navigate":
		targetURL := strings.TrimSpace(argutil.Str(args, "url", ""))
		if targetURL == "" {
			return nil, errors.New("url is required for navigate")
		}
		if err := c.ensureConnected(ctx); err != nil {
			return nil, err
		}
		res, target, err := c.callSession(ctx, argutil.Str(args, "target_id", ""), "Page.navigate", map[string]any{"url": targetURL})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "url": targetURL, "result": res}, nil
	case "eval":
		expr := argutil.Str(args, "expression", "")
		if strings.TrimSpace(expr) == "" {
			return nil, errors.New("expression is required for eval")
		}
		if err := c.ensureConnected(ctx); err != nil {
			return nil, err
		}
		res, target, err := c.callSession(ctx, argutil.Str(args, "target_id", ""), "Runtime.evaluate", map[string]any{
			"expression":    expr,
			"returnByValue": true,
			"awaitPromise":  true,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "result": res}, nil
	case "dom_snapshot":
		maxChars := argutil.Int(args, "max_chars", 8000, 500, 32000)
		script := fmt.Sprintf(`(() => {
  const clip = (s, n) => (s || '').replace(/\s+/g, ' ').trim().slice(0, n);
  const headings = [...document.querySelectorAll('h1,h2,h3')].slice(0, 20).map(e => ({tag: e.tagName, text: clip(e.innerText, 120)}));
  const links = [...document.querySelectorAll('a[href]')].slice(0, 30).map(e => ({text: clip(e.innerText, 80), href: e.getAttribute('href')}));
  const controls = [...document.querySelectorAll('button,input,select,textarea')].slice(0, 30).map(e => ({
    tag: e.tagName, type: e.type || '', name: e.name || '', id: e.id || '', text: clip(e.innerText || e.placeholder || e.value, 80)
  }));
  return {title: document.title, url: location.href, headings, links, controls, text: clip(document.body ? document.body.innerText : '', %d)};
})()`, maxChars)
		res, target, err := c.callSession(ctx, argutil.Str(args, "target_id", ""), "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "snapshot": extractValue(res)}, nil
	case "click":
		sel := argutil.Str(args, "selector", "")
		if strings.TrimSpace(sel) == "" {
			return nil, errors.New("selector is required for click")
		}
		if err := c.ensureConnected(ctx); err != nil {
			return nil, err
		}
		selJSON, _ := json.Marshal(sel)
		script := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return {clicked: false, error: 'not found'}; el.click(); return {clicked: true, tag: el.tagName}; })()`, string(selJSON))
		res, target, err := c.callSession(ctx, argutil.Str(args, "target_id", ""), "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "result": extractValue(res)}, nil
	case "type":
		sel := argutil.Str(args, "selector", "")
		text := argutil.Str(args, "text", "")
		if strings.TrimSpace(sel) == "" {
			return nil, errors.New("selector is required for type")
		}
		if err := c.ensureConnected(ctx); err != nil {
			return nil, err
		}
		selJSON, _ := json.Marshal(sel)
		txtJSON, _ := json.Marshal(text)
		script := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return {typed: false, error: 'not found'}; el.focus(); el.value = %s; el.dispatchEvent(new Event('input', {bubbles:true})); el.dispatchEvent(new Event('change', {bubbles:true})); return {typed: true}; })()`, string(selJSON), string(txtJSON))
		res, target, err := c.callSession(ctx, argutil.Str(args, "target_id", ""), "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "result": extractValue(res)}, nil
	case "screenshot":
		outPath := strings.TrimSpace(argutil.Str(args, "path", ""))
		var fullPath, displayPath string
		if outPath != "" && c.root != "" {
			c.mu.RLock()
			isHost := c.hostMode != nil && c.hostMode()
			c.mu.RUnlock()
			resolved, err := hostpath.Resolve(c.root, outPath, isHost)
			if err != nil {
				return nil, err
			}
			fullPath = resolved
			if isHost {
				displayPath = resolved
			} else {
				displayPath = filepath.Clean(outPath)
			}
		}
		if err := c.ensureConnected(ctx); err != nil {
			return nil, err
		}
		res, target, err := c.callSession(ctx, argutil.Str(args, "target_id", ""), "Page.captureScreenshot", map[string]any{"format": "png"})
		if err != nil {
			return nil, err
		}
		b64, _ := res["data"].(string)
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, err
		}
		if fullPath != "" {
			if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(fullPath, raw, 0o644); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "target_id": target.ID, "path": displayPath, "bytes": len(raw)}, nil
		}
		return map[string]any{"ok": true, "target_id": target.ID, "bytes": len(raw)}, nil
	case "launch":
		return c.launchBrowser(ctx)
	case "close":
		return c.closeBrowser()
	default:
		return nil, fmt.Errorf("unsupported browser_cdp action %q", action)
	}
}

func findChromiumBinary() (string, error) {
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errors.New("no Chrome/Chromium binary found in PATH (tried chromium, chromium-browser, google-chrome, google-chrome-stable)")
}

func stopManagedBrowser(cmd *exec.Cmd, dir string) {
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		done := make(chan struct{})
		go func() {
			_, _ = cmd.Process.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func (c *Client) ensureConnected(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := c.listTargets(ctx, c.URL()); err == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := c.launchBrowser(ctx)
	return err
}

func (c *Client) launchBrowser(ctx context.Context) (any, error) {
	c.launchMu.Lock()
	defer c.launchMu.Unlock()
	if snap := c.Snapshot(ctx); snap.Connected {
		return map[string]any{
			"ok":              true,
			"launched":        false,
			"already_running": true,
			"url":             snap.URL,
			"browser":         snap.Browser,
			"targets":         snap.Targets,
		}, nil
	}
	bin, err := findChromiumBinary()
	if err != nil {
		return nil, err
	}
	base := c.URL()
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = "9222"
	}
	userDataDir, err := os.MkdirTemp("", "gemini-cdp-*")
	if err != nil {
		return nil, fmt.Errorf("cdp: create profile dir: %w", err)
	}
	cmd := exec.Command(bin,
		"--headless=new",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port="+port,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-gpu",
		"--user-data-dir="+userDataDir,
		"about:blank",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(userDataDir)
		return nil, fmt.Errorf("cdp: launch %s: %w", bin, err)
	}
	c.mu.Lock()
	oldCmd, oldDir := c.managedCmd, c.managedDir
	c.managedCmd = cmd
	c.managedDir = userDataDir
	c.mu.Unlock()
	if oldCmd != nil || oldDir != "" {
		stopManagedBrowser(oldCmd, oldDir)
	}

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			_ = c.Close()
			return nil, ctx.Err()
		}
		if snap := c.Snapshot(ctx); snap.Connected {
			return map[string]any{
				"ok":       true,
				"launched": true,
				"pid":      cmd.Process.Pid,
				"binary":   bin,
				"url":      snap.URL,
				"browser":  snap.Browser,
				"targets":  snap.Targets,
			}, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	_ = c.Close()
	return nil, fmt.Errorf("cdp: browser did not become ready on %s within 8s", base)
}

func (c *Client) closeBrowser() (any, error) {
	c.mu.Lock()
	hadManaged := c.managedCmd != nil
	c.mu.Unlock()
	_ = c.Close()
	return map[string]any{"ok": true, "closed": true, "stopped_managed": hadManaged}, nil
}

func extractValue(res map[string]any) any {
	if r, ok := res["result"].(map[string]any); ok {
		if v, ok := r["value"]; ok {
			return v
		}
		return r
	}
	return res
}

func (c *Client) fetchVersion(ctx context.Context, base string) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/json/version", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdp /json/version returned %d", resp.StatusCode)
	}
	var out map[string]string
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) listTargets(ctx context.Context, base string) ([]Target, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/json/list", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdp /json/list returned %d", resp.StatusCode)
	}
	var all []Target
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512<<10)).Decode(&all); err != nil {
		return nil, err
	}
	pages := make([]Target, 0, len(all))
	for _, t := range all {
		if t.Type == "page" && t.WebSocketDebuggerURL != "" {
			pages = append(pages, t)
		}
	}
	return pages, nil
}

func (c *Client) sessionFor(ctx context.Context, targetID string) (*targetSession, Target, error) {
	if err := ctx.Err(); err != nil {
		return nil, Target{}, err
	}
	targets, err := c.listTargets(ctx, c.URL())
	if err != nil {
		return nil, Target{}, err
	}
	if len(targets) == 0 {
		return nil, Target{}, errors.New("no inspectable Chrome page targets found")
	}
	chosen := targets[0]
	if targetID != "" {
		found := false
		for _, t := range targets {
			if t.ID == targetID {
				chosen = t
				found = true
				break
			}
		}
		if !found {
			return nil, Target{}, fmt.Errorf("target %q not found", targetID)
		}
	}

	c.mu.RLock()
	existing := c.sessions[chosen.ID]
	c.mu.RUnlock()
	if existing != nil && !existing.isClosed() {
		return existing, chosen, nil
	}

	ws, err := dialWS(ctx, chosen.WebSocketDebuggerURL)
	if err != nil {
		return nil, Target{}, err
	}
	targetIDKey := chosen.ID
	sess := newTargetSession(ws, func(closed *targetSession) {
		c.evictSession(targetIDKey, closed)
	})
	c.mu.Lock()
	if prev := c.sessions[chosen.ID]; prev != nil && !prev.isClosed() {
		c.mu.Unlock()
		sess.close()
		return prev, chosen, nil
	}
	c.sessions[chosen.ID] = sess
	c.mu.Unlock()

	// Enable passive Runtime & Network capture (best-effort so mock/minimal targets still work).
	enCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	_, _ = sess.call(enCtx, "Runtime.enable", nil)
	_, _ = sess.call(enCtx, "Network.enable", nil)
	cancel()
	return sess, chosen, nil
}

func (c *Client) evictSession(targetID string, s *targetSession) {
	c.mu.Lock()
	if c.sessions[targetID] == s {
		delete(c.sessions, targetID)
	}
	c.mu.Unlock()
}

func (c *Client) callSession(ctx context.Context, targetID, method string, params map[string]any) (map[string]any, Target, error) {
	if err := ctx.Err(); err != nil {
		return nil, Target{}, err
	}
	sess, target, err := c.sessionFor(ctx, targetID)
	if err != nil {
		return nil, Target{}, err
	}
	res, err := sess.call(ctx, method, params)
	if err != nil && isRetryableSessionErr(ctx, err) {
		c.evictSession(target.ID, sess)
		sess.close()
		sess, target, err = c.sessionFor(ctx, targetID)
		if err != nil {
			return nil, Target{}, err
		}
		res, err = sess.call(ctx, method, params)
	}
	return res, target, err
}

func isRetryableSessionErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, errSessionClosed) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "broken pipe") || strings.Contains(msg, "connection reset") || strings.Contains(msg, "use of closed")
}

type cdpResp struct {
	Result map[string]any
	Err    error
}

type targetSession struct {
	ws      *wsConn
	writeMu sync.Mutex
	nextID  atomic.Int64

	mu      sync.Mutex
	pend    map[int64]chan cdpResp
	console []ConsoleEvent
	network []NetworkEvent
	closed  bool
	onClose func(*targetSession)
}

func newTargetSession(ws *wsConn, onClose func(*targetSession)) *targetSession {
	s := &targetSession{
		ws:      ws,
		pend:    make(map[int64]chan cdpResp),
		onClose: onClose,
	}
	go s.readLoop()
	return s
}

func (s *targetSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *targetSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	for id, ch := range s.pend {
		ch <- cdpResp{Err: io.EOF}
		delete(s.pend, id)
	}
	onClose := s.onClose
	s.onClose = nil
	s.mu.Unlock()
	s.ws.close()
	if onClose != nil {
		onClose(s)
	}
}

func (s *targetSession) readLoop() {
	for {
		msg, err := s.ws.readText()
		if err != nil {
			s.close()
			return
		}
		var env struct {
			ID     *int64          `json:"id,omitempty"`
			Method string          `json:"method,omitempty"`
			Params json.RawMessage `json:"params,omitempty"`
			Result map[string]any  `json:"result,omitempty"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error,omitempty"`
		}
		if json.Unmarshal(msg, &env) != nil {
			continue
		}
		if env.ID != nil {
			s.mu.Lock()
			ch, ok := s.pend[*env.ID]
			delete(s.pend, *env.ID)
			s.mu.Unlock()
			if ok {
				if env.Error != nil {
					ch <- cdpResp{Err: fmt.Errorf("cdp error %d: %s", env.Error.Code, env.Error.Message)}
				} else {
					ch <- cdpResp{Result: env.Result}
				}
			}
			continue
		}
		s.handleEvent(env.Method, env.Params)
	}
}

func (s *targetSession) handleEvent(method string, params json.RawMessage) {
	switch method {
	case "Runtime.consoleAPICalled":
		var p struct {
			Type string `json:"type"`
			Args []struct {
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"args"`
		}
		if json.Unmarshal(params, &p) == nil {
			parts := make([]string, 0, len(p.Args))
			for _, a := range p.Args {
				if a.Description != "" {
					parts = append(parts, a.Description)
				} else if a.Value != nil {
					parts = append(parts, fmt.Sprint(a.Value))
				}
			}
			s.appendConsole(ConsoleEvent{At: time.Now().UTC(), Level: p.Type, Text: strings.Join(parts, " ")})
		}
	case "Runtime.exceptionThrown":
		var p struct {
			ExceptionDetails struct {
				Text      string `json:"text"`
				Exception struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(params, &p) == nil {
			msg := p.ExceptionDetails.Exception.Description
			if msg == "" {
				msg = p.ExceptionDetails.Text
			}
			s.appendConsole(ConsoleEvent{At: time.Now().UTC(), Level: "exception", Text: msg})
		}
	case "Network.responseReceived":
		var p struct {
			Type     string `json:"type"`
			Response struct {
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &p) == nil && p.Response.URL != "" {
			s.appendNetwork(NetworkEvent{At: time.Now().UTC(), Status: p.Response.Status, URL: p.Response.URL, Type: p.Type})
		}
	case "Network.loadingFailed":
		var p struct {
			Type      string `json:"type"`
			ErrorText string `json:"errorText"`
		}
		if json.Unmarshal(params, &p) == nil {
			s.appendNetwork(NetworkEvent{At: time.Now().UTC(), Status: 0, Type: p.Type, Error: p.ErrorText})
		}
	}
}

func (s *targetSession) appendConsole(ev ConsoleEvent) {
	s.mu.Lock()
	s.console = append(s.console, ev)
	if len(s.console) > maxCapturedEvents {
		s.console = s.console[len(s.console)-maxCapturedEvents:]
	}
	s.mu.Unlock()
}

func (s *targetSession) appendNetwork(ev NetworkEvent) {
	s.mu.Lock()
	s.network = append(s.network, ev)
	if len(s.network) > maxCapturedEvents {
		s.network = s.network[len(s.network)-maxCapturedEvents:]
	}
	s.mu.Unlock()
}

func (s *targetSession) readConsole(limit int, clear bool) []ConsoleEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.console
	if len(src) > limit {
		src = src[len(src)-limit:]
	}
	out := append([]ConsoleEvent(nil), src...)
	if clear {
		s.console = nil
	}
	if out == nil {
		out = []ConsoleEvent{}
	}
	return out
}

func (s *targetSession) readNetwork(limit int, clear, errorsOnly bool) []NetworkEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]NetworkEvent, 0, len(s.network))
	for _, ev := range s.network {
		if errorsOnly && ev.Error == "" && ev.Status < 400 {
			continue
		}
		out = append(out, ev)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	if clear {
		s.network = nil
	}
	return out
}

func (s *targetSession) call(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := s.nextID.Add(1)
	ch := make(chan cdpResp, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errSessionClosed
	}
	s.pend[id] = ch
	s.mu.Unlock()

	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		s.mu.Lock()
		delete(s.pend, id)
		s.mu.Unlock()
		return nil, err
	}
	s.writeMu.Lock()
	err = s.ws.writeText(raw)
	s.writeMu.Unlock()
	if err != nil {
		s.mu.Lock()
		delete(s.pend, id)
		s.mu.Unlock()
		return nil, err
	}
	select {
	case resp := <-ch:
		return resp.Result, resp.Err
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pend, id)
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Minimal RFC 6455 client WebSocket over stdlib net.Dial (zero external deps).
type wsConn struct {
	conn    net.Conn
	br      *bufio.Reader
	writeMu sync.Mutex
}

func dialWS(ctx context.Context, wsURL string) (*wsConn, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	// Abort the handshake promptly when the caller is cancelled or the turn is
	// disconnected, and bound it by any context deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])
	path := u.RequestURI()
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", path, u.Host, key)
	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		conn.Close()
		return nil, fmt.Errorf("websocket handshake failed: %s", strings.TrimSpace(status))
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			conn.Close()
			return nil, err
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, br: br}, nil
}

func (w *wsConn) close() { _ = w.conn.Close() }

func (w *wsConn) writeFrame(finOpcode byte, payload []byte) error {
	n := len(payload)
	frame := make([]byte, 0, 14+n)
	frame = append(frame, finOpcode)
	switch {
	case n < 126:
		frame = append(frame, byte(0x80|n))
	case n < 65536:
		frame = append(frame, 0x80|126, byte(n>>8), byte(n))
	default:
		frame = append(frame, 0x80|127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		frame = append(frame, b[:]...)
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	frame = append(frame, mask[:]...)
	for i := 0; i < n; i++ {
		frame = append(frame, payload[i]^mask[i%4])
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := w.conn.Write(frame)
	return err
}

func (w *wsConn) writeText(payload []byte) error {
	return w.writeFrame(0x81, payload) // FIN + text frame
}

func (w *wsConn) writePong(payload []byte) error {
	return w.writeFrame(0x8A, payload) // FIN + pong frame
}

func (w *wsConn) readText() ([]byte, error) {
	var full []byte
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := hdr[0]&0x80 != 0
		opcode := hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7F)
		if length == 126 {
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		} else if length == 127 {
			var ext [8]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, mask[:]); err != nil {
				return nil, err
			}
		}
		if length > 32<<20 {
			return nil, errors.New("websocket frame too large")
		}
		buf := make([]byte, length)
		if _, err := io.ReadFull(w.br, buf); err != nil {
			return nil, err
		}
		if masked {
			for i := range buf {
				buf[i] ^= mask[i%4]
			}
		}
		if opcode == 0x8 {
			return nil, io.EOF
		}
		if opcode == 0x9 {
			_ = w.writePong(buf)
			continue
		}
		if opcode == 0xA {
			continue
		}
		full = append(full, buf...)
		if fin {
			return full, nil
		}
	}
}
