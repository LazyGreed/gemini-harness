package cdp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// BridgeStatus summarizes the live WebExtension browser bridge state.
type BridgeStatus struct {
	Connected    bool   `json:"connected"`
	Browser      string `json:"browser,omitempty"`
	Version      string `json:"version,omitempty"`
	ExtensionVer string `json:"extension_version,omitempty"`
	WSPath       string `json:"ws_path"`
	TokenPath    string `json:"token_path"`
	ConnectedAt  string `json:"connected_at,omitempty"`
}

type bridgeResponse struct {
	Result json.RawMessage
	Err    error
}

// BridgeHub accepts a loopback WebSocket connection from the LibreWolf/Firefox/Chromium
// browser-bridge WebExtension so an already-running browser session can be controlled
// without relaunching with --remote-debugging-port.
type BridgeHub struct {
	workspaceRoot string
	tokenPath     string
	token         string

	nextID atomic.Int64

	mu           sync.Mutex
	ws           *wsConn
	browser      string
	version      string
	extensionVer string
	connectedAt  time.Time
	pending      map[int64]chan bridgeResponse
}

func newBridgeHub(workspaceRoot string) *BridgeHub {
	tokenPath := filepath.Join(workspaceRoot, ".harness", "private", "browser-bridge.token")
	tok, err := loadOrCreateBridgeToken(tokenPath)
	if err != nil {
		log.Printf("cdp: failed to load/create browser bridge token at %q (auth will fail closed): %v", tokenPath, err)
	}
	return &BridgeHub{
		workspaceRoot: workspaceRoot,
		tokenPath:     tokenPath,
		token:         tok,
		pending:       make(map[int64]chan bridgeResponse),
	}
}

func loadOrCreateBridgeToken(path string) (string, error) {
	if raw, err := os.ReadFile(path); err == nil {
		if s := strings.TrimSpace(string(raw)); len(s) >= 16 {
			if chErr := os.Chmod(path, 0o600); chErr != nil {
				log.Printf("cdp: failed to tighten permissions on %q: %v", path, chErr)
			}
			return s, nil
		}
	}
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate bridge token: %w", err)
	}
	tok := hex.EncodeToString(b[:])
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create bridge token dir: %w", err)
	}
	if err := safefs.WriteFileAtomic(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write bridge token: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", fmt.Errorf("chmod bridge token: %w", err)
	}
	return tok, nil
}

// Token returns the loopback authentication token for the browser bridge.
func (h *BridgeHub) Token() string {
	return h.token
}

// Connected reports whether a browser extension is actively attached.
func (h *BridgeHub) Connected() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ws != nil
}

// Status returns a snapshot of the WebExtension bridge connection.
func (h *BridgeHub) Status() BridgeStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := BridgeStatus{
		Connected:    h.ws != nil,
		Browser:      h.browser,
		Version:      h.version,
		ExtensionVer: h.extensionVer,
		WSPath:       "/ws/browser-bridge",
		TokenPath:    h.tokenPath,
	}
	if !h.connectedAt.IsZero() && h.ws != nil {
		st.ConnectedAt = h.connectedAt.UTC().Format(time.RFC3339)
	}
	return st
}

// Close disconnects any attached WebExtension client.
func (h *BridgeHub) Close() {
	h.mu.Lock()
	ws := h.ws
	h.ws = nil
	for id, ch := range h.pending {
		ch <- bridgeResponse{Err: errors.New("browser bridge closed")}
		delete(h.pending, id)
	}
	h.mu.Unlock()
	if ws != nil {
		ws.close()
	}
}

// IsAllowedBridgeOrigin reports whether an HTTP Origin header is permitted to connect to the loopback browser bridge.
func IsAllowedBridgeOrigin(origin string) bool {
	return isAllowedBridgeOrigin(origin)
}

func isAllowedBridgeOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(origin, "?#") {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "moz-extension", "chrome-extension":
		return u.Hostname() != "" && u.Port() == ""
	case "http":
		if _, ok := netguard.ParseOrigin(strings.ToLower(origin)); !ok {
			return false
		}
		host := strings.ToLower(u.Hostname())
		return host == "127.0.0.1" || host == "localhost" || host == "::1"
	default:
		return false
	}
}

// ServeHTTP handles loopback WebSocket upgrades from the browser-bridge extension.
func (h *BridgeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(peer).IsLoopback() {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); !isAllowedBridgeOrigin(origin) {
		http.Error(w, "Forbidden Origin", http.StatusForbidden)
		return
	}
	provided := strings.TrimSpace(r.URL.Query().Get("token"))
	if provided == "" {
		provided = strings.TrimSpace(r.Header.Get("X-Bridge-Token"))
	}
	if h.token == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(h.token)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	ws, err := acceptWS(w, r)
	if err != nil {
		return
	}

	h.mu.Lock()
	if h.ws != nil {
		for id, ch := range h.pending {
			ch <- bridgeResponse{Err: errors.New("browser extension reconnected")}
			delete(h.pending, id)
		}
		h.ws.close()
	}
	h.ws = ws
	h.connectedAt = time.Now()
	h.browser = "webextension"
	h.version = ""
	h.extensionVer = ""
	h.mu.Unlock()

	h.readLoop(ws)
}

func (h *BridgeHub) readLoop(ws *wsConn) {
	defer func() {
		h.mu.Lock()
		if h.ws == ws {
			h.ws = nil
			for id, ch := range h.pending {
				ch <- bridgeResponse{Err: errors.New("browser extension disconnected")}
				delete(h.pending, id)
			}
		}
		h.mu.Unlock()
		ws.close()
	}()
	for {
		msg, err := ws.readText()
		if err != nil {
			return
		}
		var env struct {
			Type         string          `json:"type"`
			ID           int64           `json:"id"`
			Browser      string          `json:"browser"`
			Version      string          `json:"version"`
			ExtensionVer string          `json:"extension_version"`
			Result       json.RawMessage `json:"result"`
			Error        string          `json:"error"`
		}
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.Type == "hello" {
			h.mu.Lock()
			if env.Browser != "" {
				h.browser = env.Browser
			}
			if env.Version != "" {
				h.version = env.Version
			}
			if env.ExtensionVer != "" {
				h.extensionVer = env.ExtensionVer
			}
			h.mu.Unlock()
			continue
		}
		if env.ID != 0 {
			h.mu.Lock()
			ch := h.pending[env.ID]
			delete(h.pending, env.ID)
			h.mu.Unlock()
			if ch != nil {
				if env.Error != "" {
					ch <- bridgeResponse{Err: errors.New(env.Error)}
				} else {
					ch <- bridgeResponse{Result: env.Result}
				}
			}
		}
	}
}

// Call invokes an RPC method on the connected browser extension.
func (h *BridgeHub) Call(ctx context.Context, method string, params map[string]any, out any) error {
	h.mu.Lock()
	ws := h.ws
	if ws == nil {
		h.mu.Unlock()
		return errors.New("browser extension bridge is not connected; load extensions/browser-bridge in LibreWolf/Firefox")
	}
	id := h.nextID.Add(1)
	ch := make(chan bridgeResponse, 1)
	h.pending[id] = ch
	h.mu.Unlock()

	if params == nil {
		params = map[string]any{}
	}
	payload, err := json.Marshal(map[string]any{
		"id":     id,
		"method": method,
		"params": params,
	})
	if err != nil {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return err
	}
	if err := ws.writeText(payload); err != nil {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return err
	}
	select {
	case <-ctx.Done():
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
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

func (c *Client) callBridge(ctx context.Context, action, targetID string, args map[string]any) (any, error) {
	if c.bridge == nil {
		return nil, errors.New("browser extension bridge unavailable")
	}
	params := map[string]any{}
	for k, v := range args {
		params[k] = v
	}
	if targetID != "" {
		params["target_id"] = targetID
	}
	if action == "scroll" {
		dx, dy, err := resolveScrollDeltas(args)
		if err != nil {
			return nil, err
		}
		params["delta_x"] = dx
		params["delta_y"] = dy
	}
	if action == "hotkey" {
		keys, err := parseHotkeyList(args)
		if err != nil {
			return nil, err
		}
		params["keys"] = keys
	}

	if action == "screenshot" {
		rawPath := strings.TrimSpace(argutil.Str(args, "path", ""))
		inlineImage := argutil.Bool(args, "inline_image", false)
		var outPath, displayPath string
		if rawPath == "" {
			outPath = filepath.Join(c.root, ".harness", "screenshots", fmt.Sprintf("bridge-%d.png", time.Now().UnixNano()))
			displayPath = outPath
		} else {
			var err error
			outPath, displayPath, err = c.resolveScreenshotPath(rawPath)
			if err != nil {
				return nil, err
			}
		}
		var shot struct {
			DataURL string `json:"data_url"`
			TabID   any    `json:"target_id"`
		}
		if err := c.bridge.Call(ctx, "screenshot", params, &shot); err != nil {
			return nil, err
		}
		b64 := strings.TrimSpace(shot.DataURL)
		if idx := strings.Index(b64, ","); idx >= 0 {
			b64 = strings.TrimSpace(b64[idx+1:])
		}
		if b64 == "" {
			return nil, errors.New("bridge screenshot returned empty image data")
		}
		rawBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("decode bridge screenshot: %w", err)
		}
		if len(rawBytes) == 0 {
			return nil, errors.New("bridge screenshot decoded to 0 bytes")
		}
		if err := c.writeScreenshotFile(outPath, rawBytes); err != nil {
			return nil, err
		}
		if inlineImage || rawPath == "" {
			return ScreenshotResult{
				OK:       true,
				Protocol: "bridge",
				TargetID: shot.TabID,
				Path:     displayPath,
				Bytes:    len(rawBytes),
				MIMEType: "image/png",
				Data:     base64.StdEncoding.EncodeToString(rawBytes),
			}, nil
		}
		return map[string]any{"ok": true, "protocol": "bridge", "target_id": shot.TabID, "path": displayPath, "bytes": len(rawBytes)}, nil
	}

	if action == "dom_snapshot" {
		params["max_chars"] = domSnapshotMaxChars(args)
		var res map[string]any
		if err := c.bridge.Call(ctx, action, params, &res); err != nil {
			return nil, err
		}
		resolvedTargetID := targetID
		if res != nil {
			if tid := strings.TrimSpace(snapshotString(res["target_id"])); tid != "" {
				resolvedTargetID = tid
			}
		}
		var rawSnap any
		if res != nil {
			if s, ok := res["snapshot"]; ok && s != nil {
				rawSnap = s
			} else if _, hasTitle := res["title"]; hasTitle {
				rawSnap = res
			} else if _, hasText := res["text"]; hasText {
				rawSnap = res
			}
		}
		return buildDOMSnapshotResponse("bridge", resolvedTargetID, "", rawSnap), nil
	}

	var res map[string]any
	if err := c.bridge.Call(ctx, action, params, &res); err != nil {
		return nil, err
	}
	if res == nil {
		res = map[string]any{}
	}
	if action == "accessibility_snapshot" {
		res["content_trust"] = InspectUntrustedText("accessibility_snapshot", collectRawAXNodeTexts(res["nodes"])...)
	}
	res["ok"] = true
	res["protocol"] = "bridge"
	return res, nil
}
