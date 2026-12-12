package cdp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

type bidiResponse struct {
	Result json.RawMessage
	Err    error
}

// bidiSession manages a persistent W3C WebDriver BiDi WebSocket session
// (supported by LibreWolf, Firefox, and Chromium with --remote-debugging-port).
type bidiSession struct {
	ws             *wsConn
	endpoint       string
	sessionID      string
	browserName    string
	browserVersion string

	nextID atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan bidiResponse
	console []ConsoleEvent
	network []NetworkEvent
	closed  bool
	done    chan struct{}
}

func normalizeBiDiWSURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty BiDi endpoint URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported BiDi URL scheme %q", u.Scheme)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/session"
	}
	wsURL := u.String()
	if err := ValidateLoopbackWSURL(wsURL); err != nil {
		return "", err
	}
	return wsURL, nil
}

func connectBiDi(ctx context.Context, rawURL string) (*bidiSession, error) {
	wsURL, err := normalizeBiDiWSURL(rawURL)
	if err != nil {
		return nil, err
	}
	ws, err := dialWS(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	s := &bidiSession{
		ws:       ws,
		endpoint: wsURL,
		pending:  make(map[int64]chan bidiResponse),
		done:     make(chan struct{}),
	}
	go s.readLoop()

	var newRes struct {
		SessionID    string `json:"sessionId"`
		Capabilities struct {
			BrowserName    string `json:"browserName"`
			BrowserVersion string `json:"browserVersion"`
		} `json:"capabilities"`
	}
	if err := s.call(ctx, "session.new", map[string]any{"capabilities": map[string]any{}}, &newRes); err != nil {
		s.close()
		return nil, fmt.Errorf("bidi session.new failed: %w", err)
	}
	s.sessionID = newRes.SessionID
	s.browserName = newRes.Capabilities.BrowserName
	s.browserVersion = newRes.Capabilities.BrowserVersion
	if s.browserName == "" {
		s.browserName = "webdriver-bidi"
	}
	// Subscribe to console logs and network responses (best-effort; some builds may restrict events).
	_ = s.call(ctx, "session.subscribe", map[string]any{
		"events": []string{"log.entryAdded", "network.responseCompleted", "network.fetchError"},
	}, nil)
	return s, nil
}

func (s *bidiSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *bidiSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	for id, ch := range s.pending {
		ch <- bidiResponse{Err: errors.New("bidi session closed")}
		delete(s.pending, id)
	}
	s.mu.Unlock()
	if s.ws != nil {
		s.ws.close()
	}
}

func (s *bidiSession) readLoop() {
	defer func() {
		s.close()
		close(s.done)
	}()
	for {
		msg, err := s.ws.readText()
		if err != nil {
			return
		}
		var env struct {
			Type    string          `json:"type"`
			ID      int64           `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
			Result  json.RawMessage `json:"result"`
			Error   string          `json:"error"`
			Message string          `json:"message"`
		}
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.ID != 0 {
			s.mu.Lock()
			ch := s.pending[env.ID]
			delete(s.pending, env.ID)
			s.mu.Unlock()
			if ch != nil {
				if env.Type == "error" || env.Error != "" {
					errMsg := env.Message
					if errMsg == "" {
						errMsg = env.Error
					}
					ch <- bidiResponse{Err: fmt.Errorf("bidi %s: %s", env.Error, errMsg)}
				} else {
					ch <- bidiResponse{Result: env.Result}
				}
			}
			continue
		}
		if env.Type == "event" {
			s.handleEvent(env.Method, env.Params)
		}
	}
}

func (s *bidiSession) handleEvent(method string, params json.RawMessage) {
	switch method {
	case "log.entryAdded":
		var p struct {
			Level string `json:"level"`
			Text  string `json:"text"`
		}
		if err := json.Unmarshal(params, &p); err == nil {
			level := strings.ToLower(strings.TrimSpace(p.Level))
			if level == "" {
				level = "log"
			}
			s.mu.Lock()
			s.console = append(s.console, ConsoleEvent{At: time.Now(), Level: level, Text: p.Text})
			if len(s.console) > maxCapturedEvents {
				s.console = s.console[len(s.console)-maxCapturedEvents:]
			}
			s.mu.Unlock()
		}
	case "network.responseCompleted":
		var p struct {
			Request struct {
				URL    string `json:"url"`
				Method string `json:"method"`
			} `json:"request"`
			Response struct {
				Status   int    `json:"status"`
				MimeType string `json:"mimeType"`
			} `json:"response"`
		}
		if err := json.Unmarshal(params, &p); err == nil {
			s.mu.Lock()
			s.network = append(s.network, NetworkEvent{
				At:     time.Now(),
				Status: p.Response.Status,
				Method: p.Request.Method,
				URL:    p.Request.URL,
				Type:   p.Response.MimeType,
			})
			if len(s.network) > maxCapturedEvents {
				s.network = s.network[len(s.network)-maxCapturedEvents:]
			}
			s.mu.Unlock()
		}
	case "network.fetchError":
		var p struct {
			Request struct {
				URL    string `json:"url"`
				Method string `json:"method"`
			} `json:"request"`
			ErrorText string `json:"errorText"`
		}
		if err := json.Unmarshal(params, &p); err == nil {
			s.mu.Lock()
			s.network = append(s.network, NetworkEvent{
				At:     time.Now(),
				Status: 0,
				Method: p.Request.Method,
				URL:    p.Request.URL,
				Error:  p.ErrorText,
			})
			if len(s.network) > maxCapturedEvents {
				s.network = s.network[len(s.network)-maxCapturedEvents:]
			}
			s.mu.Unlock()
		}
	}
}

func (s *bidiSession) call(ctx context.Context, method string, params map[string]any, out any) error {
	id := s.nextID.Add(1)
	if params == nil {
		params = map[string]any{}
	}
	payload, err := json.Marshal(map[string]any{
		"id":     id,
		"method": method,
		"params": params,
	})
	if err != nil {
		return err
	}
	ch := make(chan bidiResponse, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("bidi session closed")
	}
	s.pending[id] = ch
	s.mu.Unlock()

	if err := s.ws.writeText(payload); err != nil {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return err
	}

	select {
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return ctx.Err()
	case resp := <-ch:
		if resp.Err != nil {
			return resp.Err
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	}
}

func decodeBiDiValue(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var node struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(raw, &node); err != nil {
		return string(raw)
	}
	switch node.Type {
	case "undefined", "null":
		return nil
	case "string":
		var v string
		if err := json.Unmarshal(node.Value, &v); err == nil {
			return v
		}
	case "number":
		var f float64
		if err := json.Unmarshal(node.Value, &f); err == nil {
			return f
		}
		var s string
		if err := json.Unmarshal(node.Value, &s); err == nil {
			return s
		}
	case "boolean":
		var b bool
		if err := json.Unmarshal(node.Value, &b); err == nil {
			return b
		}
	case "array":
		var elems []json.RawMessage
		if err := json.Unmarshal(node.Value, &elems); err == nil {
			out := make([]any, 0, len(elems))
			for _, e := range elems {
				out = append(out, decodeBiDiValue(e))
			}
			return out
		}
	case "object":
		var pairs [][]json.RawMessage
		if err := json.Unmarshal(node.Value, &pairs); err == nil {
			out := make(map[string]any, len(pairs))
			for _, pair := range pairs {
				if len(pair) != 2 {
					continue
				}
				var k string
				if err := json.Unmarshal(pair[0], &k); err != nil {
					k = fmt.Sprint(decodeBiDiValue(pair[0]))
				}
				out[k] = decodeBiDiValue(pair[1])
			}
			return out
		}
	}
	var fallback any
	_ = json.Unmarshal(raw, &fallback)
	return fallback
}

func (s *bidiSession) eval(ctx context.Context, contextID, expr string) (any, error) {
	var res struct {
		Type             string          `json:"type"`
		Result           json.RawMessage `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	err := s.call(ctx, "script.evaluate", map[string]any{
		"expression":      expr,
		"target":          map[string]any{"context": contextID},
		"awaitPromise":    true,
		"resultOwnership": "none",
	}, &res)
	if err != nil {
		return nil, err
	}
	if res.ExceptionDetails != nil {
		return nil, fmt.Errorf("js exception: %s", res.ExceptionDetails.Text)
	}
	return decodeBiDiValue(res.Result), nil
}

func (s *bidiSession) listTargets(ctx context.Context) ([]Target, error) {
	var tree struct {
		Contexts []struct {
			Context string `json:"context"`
			URL     string `json:"url"`
		} `json:"contexts"`
	}
	if err := s.call(ctx, "browsingContext.getTree", map[string]any{}, &tree); err != nil {
		return nil, err
	}
	targets := make([]Target, 0, len(tree.Contexts))
	for _, c := range tree.Contexts {
		title := ""
		if v, err := s.eval(ctx, c.Context, "document.title || ''"); err == nil {
			if str, ok := v.(string); ok {
				title = str
			}
		}
		targets = append(targets, Target{
			ID:    c.Context,
			Type:  "page",
			Title: title,
			URL:   c.URL,
		})
	}
	return targets, nil
}

func (s *bidiSession) ensureContext(ctx context.Context, targetID string) (string, error) {
	if targetID != "" {
		return targetID, nil
	}
	targets, err := s.listTargets(ctx)
	if err != nil {
		return "", err
	}
	if len(targets) > 0 {
		return targets[0].ID, nil
	}
	var created struct {
		Context string `json:"context"`
	}
	if err := s.call(ctx, "browsingContext.create", map[string]any{"type": "tab"}, &created); err != nil {
		return "", err
	}
	return created.Context, nil
}

func findBiDiBinary(preferred string) (string, string, error) {
	var candidates []string
	switch strings.ToLower(strings.TrimSpace(preferred)) {
	case "librewolf":
		candidates = []string{"librewolf", "/usr/bin/librewolf", "/usr/lib/librewolf/librewolf"}
	case "firefox":
		candidates = []string{"firefox", "/usr/bin/firefox"}
	default:
		candidates = []string{"librewolf", "firefox"}
	}
	for _, cand := range candidates {
		if p, err := exec.LookPath(cand); err == nil {
			return p, filepath.Base(p), nil
		}
	}
	return "", "", fmt.Errorf("no LibreWolf/Firefox binary found for WebDriver BiDi")
}

func (c *Client) ensureBiDiSession(ctx context.Context) (*bidiSession, error) {
	c.mu.Lock()
	existing := c.bidi
	rawURL := c.cdpURL
	c.mu.Unlock()
	if existing != nil && !existing.isClosed() {
		return existing, nil
	}
	if rawURL == "" {
		return nil, errors.New("no BiDi endpoint configured; launch with browser='librewolf' or set cdp_url")
	}
	sess, err := connectBiDi(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.bidi != nil && !c.bidi.isClosed() {
		c.bidi.close()
	}
	c.bidi = sess
	c.mu.Unlock()
	return sess, nil
}

const (
	defaultBiDiLaunchTimeout  = 30 * time.Second
	minBiDiLaunchTimeout      = 1 * time.Second
	maxBiDiLaunchTimeout      = 180 * time.Second
	bidiLaunchTimeoutEnv      = "GEMINI_HARNESS_BIDI_LAUNCH_TIMEOUT_SEC"
	bidiPollInterval          = 250 * time.Millisecond
	bidiConnectAttemptTimeout = 2 * time.Second
)

func bidiLaunchTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(bidiLaunchTimeoutEnv))
	if raw == "" {
		return defaultBiDiLaunchTimeout
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return defaultBiDiLaunchTimeout
	}
	d := time.Duration(secs) * time.Second
	if d < minBiDiLaunchTimeout {
		return minBiDiLaunchTimeout
	}
	if d > maxBiDiLaunchTimeout {
		return maxBiDiLaunchTimeout
	}
	return d
}

func bidiLaunchEnv(baseEnv []string) []string {
	out := make([]string, 0, len(baseEnv)+1)
	for _, kv := range baseEnv {
		if strings.HasPrefix(kv, "MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=1")
}

func (c *Client) launchBiDiBrowser(ctx context.Context, browserPref string, headless bool) (map[string]any, error) {
	binPath, binName, err := findBiDiBinary(browserPref)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("allocate BiDi port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	profileDir, err := os.MkdirTemp("", "gemini-harness-bidi-*")
	if err != nil {
		return nil, fmt.Errorf("create temp BiDi profile: %w", err)
	}
	args := []string{
		"--no-remote",
		"--profile", profileDir,
		fmt.Sprintf("--remote-debugging-port=%d", port),
	}
	if headless {
		args = append(args, "--headless")
	}
	cmd := exec.Command(binPath, args...)
	cmd.Env = bidiLaunchEnv(os.Environ())
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, fmt.Errorf("start %s: %w", binName, err)
	}

	wsEndpoint := fmt.Sprintf("ws://127.0.0.1:%d/session", port)
	launchTimeout := bidiLaunchTimeout()
	deadline := time.Now().Add(launchTimeout)
	var sess *bidiSession
	var lastErr error
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		if ctx.Err() != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			_ = os.RemoveAll(profileDir)
			return nil, ctx.Err()
		}
		attemptTimeout := bidiConnectAttemptTimeout
		if remaining < attemptTimeout {
			attemptTimeout = remaining
		}
		tryCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		sess, lastErr = connectBiDi(tryCtx, wsEndpoint)
		cancel()
		if lastErr == nil && sess != nil {
			break
		}
		sleepFor := bidiPollInterval
		if rem := time.Until(deadline); rem <= 0 {
			break
		} else if rem < sleepFor {
			sleepFor = rem
		}
		timer := time.NewTimer(sleepFor)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			_ = os.RemoveAll(profileDir)
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if sess == nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		_ = os.RemoveAll(profileDir)
		return nil, fmt.Errorf("%s started (pid %d) but WebDriver BiDi endpoint %s did not become ready within %s: %v", binName, cmd.Process.Pid, wsEndpoint, launchTimeout, lastErr)
	}

	c.mu.Lock()
	if c.bidi != nil {
		c.bidi.close()
	}
	if c.bidiCmd != nil && c.bidiCmd.Process != nil {
		_ = c.bidiCmd.Process.Kill()
	}
	if c.bidiProfileDir != "" {
		_ = os.RemoveAll(c.bidiProfileDir)
	}
	if c.bidiPrevURL == "" {
		c.bidiPrevURL = c.cdpURL
	}
	c.bidi = sess
	c.bidiCmd = cmd
	c.bidiProfileDir = profileDir
	c.cdpURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	c.mu.Unlock()

	return map[string]any{
		"ok":       true,
		"protocol": "bidi",
		"browser":  sess.browserName,
		"version":  sess.browserVersion,
		"endpoint": wsEndpoint,
		"pid":      cmd.Process.Pid,
		"headless": headless,
	}, nil
}

func (c *Client) callBiDi(ctx context.Context, action, targetID string, args map[string]any) (any, error) {
	sess, err := c.ensureBiDiSession(ctx)
	if err != nil {
		return nil, err
	}
	switch action {
	case "targets":
		targets, err := sess.listTargets(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":       true,
			"protocol": "bidi",
			"browser":  sess.browserName,
			"targets":  targets,
			"count":    len(targets),
		}, nil
	case "navigate":
		rawURL := strings.TrimSpace(argutil.Str(args, "url", ""))
		if rawURL == "" {
			return nil, errors.New("url is required for navigate")
		}
		ctxID, err := sess.ensureContext(ctx, targetID)
		if err != nil {
			return nil, err
		}
		var navRes map[string]any
		if err := sess.call(ctx, "browsingContext.navigate", map[string]any{
			"context": ctxID,
			"url":     rawURL,
			"wait":    "complete",
		}, &navRes); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "protocol": "bidi", "target_id": ctxID, "url": rawURL, "navigation": navRes}, nil
	case "eval":
		expr := argutil.Str(args, "expression", "")
		if strings.TrimSpace(expr) == "" {
			expr = argutil.Str(args, "script", "")
		}
		if strings.TrimSpace(expr) == "" {
			return nil, errors.New("expression is required for eval")
		}
		ctxID, err := sess.ensureContext(ctx, targetID)
		if err != nil {
			return nil, err
		}
		val, err := sess.eval(ctx, ctxID, expr)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "protocol": "bidi", "target_id": ctxID, "value": val}, nil
	case "dom_snapshot":
		ctxID, err := sess.ensureContext(ctx, targetID)
		if err != nil {
			return nil, err
		}
		sel := strings.TrimSpace(argutil.Str(args, "selector", ""))
		maxChars := domSnapshotMaxChars(args)
		val, err := sess.eval(ctx, ctxID, buildDOMSnapshotScript(sel, maxChars))
		if err != nil {
			return nil, err
		}
		return buildDOMSnapshotResponse("bidi", ctxID, "", val), nil
	case "accessibility_snapshot":
		ctxID, err := sess.ensureContext(ctx, targetID)
		if err != nil {
			return nil, err
		}
		expr := `(() => {
			const els = Array.from(document.querySelectorAll('a,button,input,select,textarea,[role],[tabindex],[contenteditable="true"]'));
			return els.slice(0, 150).map((el, i) => {
				const r = el.getBoundingClientRect();
				const name = (el.getAttribute('aria-label') || el.innerText || el.value || el.placeholder || el.title || '').trim().slice(0, 120);
				return {
					index: i,
					tag: el.tagName.toLowerCase(),
					role: el.getAttribute('role') || el.tagName.toLowerCase(),
					name,
					id: el.id || '',
					href: el.getAttribute('href') || '',
					visible: r.width > 0 && r.height > 0,
				};
			});
		})()`
		val, err := sess.eval(ctx, ctxID, expr)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "protocol": "bidi", "target_id": ctxID, "nodes": val}, nil
	case "click":
		sel := strings.TrimSpace(argutil.Str(args, "selector", ""))
		if sel == "" {
			return nil, errors.New("selector is required for click")
		}
		ctxID, err := sess.ensureContext(ctx, targetID)
		if err != nil {
			return nil, err
		}
		selJSON, _ := json.Marshal(sel)
		expr := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) throw new Error('selector not found: ' + %s); el.scrollIntoView({block:'center'}); el.click(); return true; })()`, string(selJSON), string(selJSON))
		if _, err := sess.eval(ctx, ctxID, expr); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "protocol": "bidi", "target_id": ctxID, "selector": sel}, nil
	case "type":
		sel := strings.TrimSpace(argutil.Str(args, "selector", ""))
		text := argutil.Str(args, "text", "")
		if sel == "" {
			return nil, errors.New("selector is required for type")
		}
		ctxID, err := sess.ensureContext(ctx, targetID)
		if err != nil {
			return nil, err
		}
		selJSON, _ := json.Marshal(sel)
		txtJSON, _ := json.Marshal(text)
		expr := fmt.Sprintf(`(() => {
			const el = document.querySelector(%s);
			if (!el) throw new Error('selector not found: ' + %s);
			el.focus();
			if ('value' in el) { el.value = %s; } else { el.textContent = %s; }
			el.dispatchEvent(new Event('input', {bubbles:true}));
			el.dispatchEvent(new Event('change', {bubbles:true}));
			return true;
		})()`, string(selJSON), string(selJSON), string(txtJSON), string(txtJSON))
		if _, err := sess.eval(ctx, ctxID, expr); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "protocol": "bidi", "target_id": ctxID, "selector": sel}, nil
	case "screenshot":
		rawPath := strings.TrimSpace(argutil.Str(args, "path", ""))
		inlineImage := argutil.Bool(args, "inline_image", false)
		var outPath, displayPath string
		if rawPath == "" {
			outPath = filepath.Join(c.root, ".harness", "screenshots", fmt.Sprintf("bidi-%d.png", time.Now().UnixNano()))
			displayPath = outPath
		} else {
			var err error
			outPath, displayPath, err = c.resolveScreenshotPath(rawPath)
			if err != nil {
				return nil, err
			}
		}
		ctxID, err := sess.ensureContext(ctx, targetID)
		if err != nil {
			return nil, err
		}
		var shot struct {
			Data string `json:"data"`
		}
		if err := sess.call(ctx, "browsingContext.captureScreenshot", map[string]any{"context": ctxID}, &shot); err != nil {
			return nil, err
		}
		rawBytes, err := base64.StdEncoding.DecodeString(shot.Data)
		if err != nil {
			return nil, fmt.Errorf("decode screenshot: %w", err)
		}
		if err := c.writeScreenshotFile(outPath, rawBytes); err != nil {
			return nil, err
		}
		if inlineImage || rawPath == "" {
			return ScreenshotResult{
				OK:       true,
				Protocol: "bidi",
				TargetID: ctxID,
				Path:     displayPath,
				Bytes:    len(rawBytes),
				MIMEType: "image/png",
				Data:     base64.StdEncoding.EncodeToString(rawBytes),
			}, nil
		}
		return map[string]any{"ok": true, "protocol": "bidi", "target_id": ctxID, "path": displayPath, "bytes": len(rawBytes)}, nil
	case "resize":
		ctxID, err := sess.ensureContext(ctx, targetID)
		if err != nil {
			return nil, err
		}
		w := argutil.Int(args, "width", 1280, 100, 7680)
		h := argutil.Int(args, "height", 800, 100, 4320)
		if err := sess.call(ctx, "browsingContext.setViewport", map[string]any{
			"context":  ctxID,
			"viewport": map[string]any{"width": w, "height": h},
		}, nil); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "protocol": "bidi", "target_id": ctxID, "width": w, "height": h}, nil
	case "console", "console_errors":
		sess.mu.Lock()
		events := append([]ConsoleEvent(nil), sess.console...)
		sess.mu.Unlock()
		if action == "console_errors" {
			filtered := make([]ConsoleEvent, 0, len(events))
			for _, e := range events {
				if e.Level == "error" || e.Level == "warn" || e.Level == "warning" {
					filtered = append(filtered, e)
				}
			}
			events = filtered
		}
		return map[string]any{"ok": true, "protocol": "bidi", "events": events, "count": len(events)}, nil
	case "network":
		sess.mu.Lock()
		events := append([]NetworkEvent(nil), sess.network...)
		sess.mu.Unlock()
		return map[string]any{"ok": true, "protocol": "bidi", "events": events, "count": len(events)}, nil
	case "close_project":
		c.closeBiDi()
		return map[string]any{"ok": true, "protocol": "bidi", "closed": true}, nil
	default:
		return nil, fmt.Errorf("action %q not supported on WebDriver BiDi backend", action)
	}
}

func (c *Client) closeBiDi() {
	c.mu.Lock()
	sess := c.bidi
	cmd := c.bidiCmd
	prof := c.bidiProfileDir
	prevURL := c.bidiPrevURL
	c.bidi = nil
	c.bidiCmd = nil
	c.bidiProfileDir = ""
	c.bidiPrevURL = ""
	if prevURL != "" {
		c.cdpURL = prevURL
	}
	c.mu.Unlock()
	if sess != nil {
		sess.close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
	if prof != "" {
		for i := 0; i < 6; i++ {
			if err := os.RemoveAll(prof); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}
