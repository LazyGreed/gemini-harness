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
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Target represents an inspectable Chrome DevTools Protocol target (tab/page).
type Target struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl,omitempty"`
}

// Snapshot summarizes live Chrome CDP availability for the dashboard.
type Snapshot struct {
	URL       string   `json:"url"`
	Connected bool     `json:"connected"`
	Browser   string   `json:"browser,omitempty"`
	Targets   []Target `json:"targets,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// Client connects to a loopback Chrome/Chromium remote debugging endpoint.
type Client struct {
	root   string
	mu     sync.RWMutex
	cdpURL string
	http   *http.Client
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
		root:   workspaceRoot,
		cdpURL: strings.TrimRight(cdpURL, "/"),
		http:   &http.Client{Timeout: 4 * time.Second},
	}, nil
}

// SetURL updates the target CDP endpoint live (must remain loopback).
func (c *Client) SetURL(cdpURL string) error {
	if strings.TrimSpace(cdpURL) == "" {
		cdpURL = "http://127.0.0.1:9222"
	}
	if err := validateLoopbackURL(cdpURL); err != nil {
		return err
	}
	c.mu.Lock()
	c.cdpURL = strings.TrimRight(cdpURL, "/")
	c.mu.Unlock()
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
	action := strArg(args, "action", "targets")
	switch action {
	case "targets":
		snap := c.Snapshot(ctx)
		if !snap.Connected {
			return map[string]any{"ok": false, "url": snap.URL, "connected": false, "error": snap.Error}, nil
		}
		return map[string]any{"ok": true, "url": snap.URL, "connected": true, "browser": snap.Browser, "targets": snap.Targets}, nil
	case "navigate":
		targetURL := strings.TrimSpace(strArg(args, "url", ""))
		if targetURL == "" {
			return nil, errors.New("url is required for navigate")
		}
		ws, target, err := c.dialTarget(ctx, strArg(args, "target_id", ""))
		if err != nil {
			return nil, err
		}
		defer ws.close()
		res, err := ws.call(ctx, "Page.navigate", map[string]any{"url": targetURL})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "url": targetURL, "result": res}, nil
	case "eval":
		expr := strArg(args, "expression", "")
		if strings.TrimSpace(expr) == "" {
			return nil, errors.New("expression is required for eval")
		}
		ws, target, err := c.dialTarget(ctx, strArg(args, "target_id", ""))
		if err != nil {
			return nil, err
		}
		defer ws.close()
		res, err := ws.call(ctx, "Runtime.evaluate", map[string]any{
			"expression":    expr,
			"returnByValue": true,
			"awaitPromise":  true,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "result": res}, nil
	case "dom_snapshot":
		maxChars := intArg(args, "max_chars", 8000, 500, 32000)
		ws, target, err := c.dialTarget(ctx, strArg(args, "target_id", ""))
		if err != nil {
			return nil, err
		}
		defer ws.close()
		script := fmt.Sprintf(`(() => {
  const clip = (s, n) => (s || '').replace(/\s+/g, ' ').trim().slice(0, n);
  const headings = [...document.querySelectorAll('h1,h2,h3')].slice(0, 20).map(e => ({tag: e.tagName, text: clip(e.innerText, 120)}));
  const links = [...document.querySelectorAll('a[href]')].slice(0, 30).map(e => ({text: clip(e.innerText, 80), href: e.getAttribute('href')}));
  const controls = [...document.querySelectorAll('button,input,select,textarea')].slice(0, 30).map(e => ({
    tag: e.tagName, type: e.type || '', name: e.name || '', id: e.id || '', text: clip(e.innerText || e.placeholder || e.value, 80)
  }));
  return {title: document.title, url: location.href, headings, links, controls, text: clip(document.body ? document.body.innerText : '', %d)};
})()`, maxChars)
		res, err := ws.call(ctx, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "snapshot": extractValue(res)}, nil
	case "click":
		sel := strArg(args, "selector", "")
		if strings.TrimSpace(sel) == "" {
			return nil, errors.New("selector is required for click")
		}
		ws, target, err := c.dialTarget(ctx, strArg(args, "target_id", ""))
		if err != nil {
			return nil, err
		}
		defer ws.close()
		selJSON, _ := json.Marshal(sel)
		script := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return {clicked: false, error: 'not found'}; el.click(); return {clicked: true, tag: el.tagName}; })()`, string(selJSON))
		res, err := ws.call(ctx, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "result": extractValue(res)}, nil
	case "type":
		sel := strArg(args, "selector", "")
		text := strArg(args, "text", "")
		if strings.TrimSpace(sel) == "" {
			return nil, errors.New("selector is required for type")
		}
		ws, target, err := c.dialTarget(ctx, strArg(args, "target_id", ""))
		if err != nil {
			return nil, err
		}
		defer ws.close()
		selJSON, _ := json.Marshal(sel)
		txtJSON, _ := json.Marshal(text)
		script := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return {typed: false, error: 'not found'}; el.focus(); el.value = %s; el.dispatchEvent(new Event('input', {bubbles:true})); el.dispatchEvent(new Event('change', {bubbles:true})); return {typed: true}; })()`, string(selJSON), string(txtJSON))
		res, err := ws.call(ctx, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "target_id": target.ID, "result": extractValue(res)}, nil
	case "screenshot":
		ws, target, err := c.dialTarget(ctx, strArg(args, "target_id", ""))
		if err != nil {
			return nil, err
		}
		defer ws.close()
		res, err := ws.call(ctx, "Page.captureScreenshot", map[string]any{"format": "png"})
		if err != nil {
			return nil, err
		}
		b64, _ := res["data"].(string)
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, err
		}
		outPath := strings.TrimSpace(strArg(args, "path", ""))
		if outPath != "" && c.root != "" {
			if filepath.IsAbs(outPath) || strings.HasPrefix(filepath.Clean(outPath), "..") {
				return nil, errors.New("screenshot path must be relative inside workspace")
			}
			full := filepath.Join(c.root, filepath.Clean(outPath))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(full, raw, 0o644); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "target_id": target.ID, "path": filepath.Clean(outPath), "bytes": len(raw)}, nil
		}
		return map[string]any{"ok": true, "target_id": target.ID, "bytes": len(raw)}, nil
	default:
		return nil, fmt.Errorf("unsupported browser_cdp action %q", action)
	}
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

func (c *Client) dialTarget(ctx context.Context, targetID string) (*wsConn, Target, error) {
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
	ws, err := dialWS(ctx, chosen.WebSocketDebuggerURL)
	if err != nil {
		return nil, Target{}, err
	}
	return ws, chosen, nil
}

// Minimal RFC 6455 client WebSocket over stdlib net.Dial (zero external deps).
type wsConn struct {
	conn   net.Conn
	br     *bufio.Reader
	nextID atomic.Int64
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
	return &wsConn{conn: conn, br: br}, nil
}

func (w *wsConn) close() { _ = w.conn.Close() }

func (w *wsConn) call(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = w.conn.SetDeadline(dl)
	} else {
		_ = w.conn.SetDeadline(time.Now().Add(8 * time.Second))
	}
	id := w.nextID.Add(1)
	raw, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := w.writeText(raw); err != nil {
		return nil, err
	}
	for {
		msg, err := w.readText()
		if err != nil {
			return nil, err
		}
		var env struct {
			ID     int64          `json:"id"`
			Result map[string]any `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error,omitempty"`
		}
		if json.Unmarshal(msg, &env) != nil {
			continue
		}
		if env.ID != id {
			continue
		}
		if env.Error != nil {
			return nil, fmt.Errorf("cdp %s error %d: %s", method, env.Error.Code, env.Error.Message)
		}
		return env.Result, nil
	}
}

func (w *wsConn) writeText(payload []byte) error {
	var header []byte
	header = append(header, 0x81) // FIN + text frame
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, byte(0x80|n))
	case n < 65536:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = append(header, 0x80|127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		header = append(header, b[:]...)
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	header = append(header, mask[:]...)
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := w.conn.Write(header); err != nil {
		return err
	}
	_, err := w.conn.Write(masked)
	return err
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
		if opcode == 0x9 || opcode == 0xA {
			continue
		}
		full = append(full, buf...)
		if fin {
			return full, nil
		}
	}
}

func strArg(args map[string]any, key, def string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return def
}

func intArg(args map[string]any, key string, def, lo, hi int) int {
	v := def
	switch n := args[key].(type) {
	case int:
		v = n
	case int64:
		v = int(n)
	case float64:
		v = int(n)
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
