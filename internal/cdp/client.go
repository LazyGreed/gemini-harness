package cdp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
	"golang.org/x/sys/unix"
)

// ScreenshotResult carries a captured PNG screenshot and implements gateway's
// MCPToolResponse interface so MCP clients receive both JSON metadata and a
// native MCP image content block.
type ScreenshotResult struct {
	OK        bool   `json:"ok"`
	Protocol  string `json:"protocol,omitempty"`
	TargetID  any    `json:"target_id,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
	Path      string `json:"path,omitempty"`
	Bytes     int    `json:"bytes"`
	MIMEType  string `json:"mime_type"`
	Data      string `json:"-"`
}

// MCPToolResponse converts ScreenshotResult into an MCP gateway.ToolResponse
// containing a JSON metadata text block and a native image content block.
func (r ScreenshotResult) MCPToolResponse() gateway.ToolResponse {
	mimeType := r.MIMEType
	if mimeType == "" {
		mimeType = "image/png"
	}
	meta := map[string]any{
		"ok":        r.OK,
		"bytes":     r.Bytes,
		"mime_type": mimeType,
	}
	if r.Path != "" {
		meta["path"] = r.Path
	}
	if r.Protocol != "" {
		meta["protocol"] = r.Protocol
	}
	if r.TargetID != nil && r.TargetID != "" {
		meta["target_id"] = r.TargetID
	}
	if r.ProjectID != "" {
		meta["project_id"] = r.ProjectID
	}
	encoded, _ := json.Marshal(meta)
	content := []map[string]any{
		{"type": "text", "text": string(encoded)},
	}
	if r.Data != "" {
		content = append(content, map[string]any{
			"type":     "image",
			"data":     r.Data,
			"mimeType": mimeType,
		})
	}
	return gateway.ToolResponse{
		Content:           content,
		StructuredContent: meta,
		IsError:           !r.OK,
	}
}

const (
	defaultCDPURL       = "http://127.0.0.1:9222"
	maxCapturedEvents   = 200
	maxNetworkBodyBytes = 64 << 10 // 64 KiB
	defaultIdleTimeout  = 10 * time.Minute
)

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
	At        time.Time `json:"at"`
	RequestID string    `json:"request_id,omitempty"`
	Status    int       `json:"status"`
	Method    string    `json:"method,omitempty"`
	URL       string    `json:"url"`
	Type      string    `json:"type,omitempty"`
	Error     string    `json:"error,omitempty"`
}

// Snapshot summarizes live Chrome CDP availability for the dashboard.
type Snapshot struct {
	URL       string   `json:"url"`
	Connected bool     `json:"connected"`
	Browser   string   `json:"browser,omitempty"`
	Protocol  string        `json:"protocol,omitempty"`
	Targets   []Target      `json:"targets,omitempty"`
	Bridge    *BridgeStatus `json:"bridge,omitempty"`
	Error     string        `json:"error,omitempty"`
}

// Client connects to a loopback Chrome/Chromium remote debugging endpoint and
// maintains persistent per-target sessions for console/network event capture.
type Client struct {
	root            string
	mu              sync.RWMutex
	launchMu        sync.Mutex
	projectMu       sync.Mutex
	cdpURL          string
	hostMode        func() bool
	http            *http.Client
	sessions        map[string]*targetSession
	browserSess     *targetSession
	projectContexts map[string]string // project_id -> browserContextId
	projectTargets  map[string]string // project_id -> targetId
	managedCmd      *exec.Cmd
	managedDir      string
	closed          bool
	lastUsed        time.Time
	idleTimeout     time.Duration
	reaperStop      chan struct{}
	reaperDone      chan struct{}
	reaperWG        sync.WaitGroup
	bidi            *bidiSession
	bidiCmd         *exec.Cmd
	bidiProfileDir  string
	bidiPrevURL     string
	bridge          *BridgeHub
}

// SetHostMode registers a dynamic check for execution_mode == "host".
func (c *Client) SetHostMode(fn func() bool) {
	c.mu.Lock()
	c.hostMode = fn
	c.mu.Unlock()
}

func (c *Client) isHostMode() bool {
	c.mu.RLock()
	fn := c.hostMode
	c.mu.RUnlock()
	return fn != nil && fn()
}

func checkScreenshotTarget(dirFD *os.File, base, cleaned string) error {
	var st unix.Stat_t
	err := unix.Fstatat(int(dirFD.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return &os.PathError{Op: "fstatat", Path: cleaned, Err: err}
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return fmt.Errorf("refusing to write screenshot through symlink %q: %w", cleaned, syscall.ELOOP)
	case unix.S_IFREG:
		return nil
	default:
		return fmt.Errorf("refusing to write screenshot to non-regular file %q", cleaned)
	}
}

// WriteScreenshotFile atomically writes screenshot bytes to fullPath while refusing symlinks and workspace escapes.
func (c *Client) WriteScreenshotFile(fullPath string, data []byte) error {
	return c.writeScreenshotFile(fullPath, data)
}

func (c *Client) writeScreenshotFile(fullPath string, data []byte) error {
	cleaned := filepath.Clean(fullPath)
	if fi, err := os.Lstat(cleaned); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write screenshot through symlink %q: %w", cleaned, syscall.ELOOP)
	}
	dirPath := filepath.Dir(cleaned)
	base := filepath.Base(cleaned)
	var dirFD *os.File
	if c.root != "" {
		rawRoot := filepath.Clean(c.root)
		openRoot := ""
		relDir := ""
		if rel, err := filepath.Rel(rawRoot, dirPath); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			openRoot = rawRoot
			relDir = rel
		} else if resolvedRoot, err := filepath.EvalSymlinks(rawRoot); err == nil && resolvedRoot != rawRoot {
			if rel, err := filepath.Rel(resolvedRoot, dirPath); err == nil && (rel == "." || filepath.IsLocal(rel)) {
				openRoot = resolvedRoot
				relDir = rel
			}
		}
		if openRoot != "" {
			rootFD, err := os.Open(openRoot)
			if err != nil {
				return err
			}
			defer rootFD.Close()
			dirFD, err = safefs.OpenDirUnder(rootFD, relDir, true, 0o755)
			if err != nil {
				return err
			}
		}
	}
	if dirFD == nil {
		if fi, err := os.Lstat(dirPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write screenshot through symlink %q: %w", dirPath, syscall.ELOOP)
		}
		if err := os.MkdirAll(dirPath, 0o755); err != nil {
			return err
		}
		var err error
		dirFD, err = os.OpenFile(dirPath, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
	}
	defer dirFD.Close()

	if err := checkScreenshotTarget(dirFD, base, cleaned); err != nil {
		return err
	}

	var (
		tmpName string
		f       *os.File
	)
	for range 16 {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return err
		}
		cand := fmt.Sprintf(".screenshot-%x.tmp", rnd)
		opened, err := safefs.OpenAtNoFollow(dirFD, cand, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		tmpName = cand
		f = opened
		break
	}
	if f == nil {
		return errors.New("failed to create temporary screenshot file")
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = unix.Unlinkat(int(dirFD.Fd()), tmpName, 0)
		}
	}()

	if fi, err := f.Stat(); err != nil {
		_ = f.Close()
		return err
	} else if !fi.Mode().IsRegular() {
		_ = f.Close()
		return fmt.Errorf("refusing to write screenshot to non-regular file %q", cleaned)
	}
	if n, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	} else if n != len(data) {
		_ = f.Close()
		return io.ErrShortWrite
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := checkScreenshotTarget(dirFD, base, cleaned); err != nil {
		return err
	}
	if err := unix.Renameat(int(dirFD.Fd()), tmpName, int(dirFD.Fd()), base); err != nil {
		return &os.PathError{Op: "renameat", Path: cleaned, Err: err}
	}
	cleanup = false
	return dirFD.Sync()
}

func (c *Client) rejectSymlinkScreenshotPath(rawPath string, isHost bool) error {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return nil
	}
	if isHost && (p == "~" || strings.HasPrefix(p, "~/")) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return errors.New("cannot resolve home directory")
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	}
	candidate := p
	if !filepath.IsAbs(candidate) && c.root != "" {
		candidate = filepath.Join(filepath.Clean(c.root), candidate)
	}
	candidate = filepath.Clean(candidate)

	if fi, err := os.Lstat(candidate); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write screenshot through symlink %q: %w", candidate, syscall.ELOOP)
	}

	if c.root != "" {
		cleanRoot := filepath.Clean(c.root)
		if rel, err := filepath.Rel(cleanRoot, candidate); err == nil && filepath.IsLocal(rel) {
			cur := cleanRoot
			for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
				if part == "" || part == "." {
					continue
				}
				cur = filepath.Join(cur, part)
				fi, lerr := os.Lstat(cur)
				if errors.Is(lerr, os.ErrNotExist) {
					break
				}
				if lerr != nil {
					return lerr
				}
				if fi.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("refusing to write screenshot through symlink %q: %w", cur, syscall.ELOOP)
				}
			}
			return nil
		}
	}

	// Host-mode path outside workspace root: reject symlinked parent components
	// while permitting standard system temp/root symlinks (e.g. /tmp, /var).
	for cur := filepath.Dir(candidate); cur != filepath.Dir(cur); cur = filepath.Dir(cur) {
		if cur == "/tmp" || cur == "/var" {
			break
		}
		fi, lerr := os.Lstat(cur)
		if errors.Is(lerr, os.ErrNotExist) {
			continue
		}
		if lerr != nil {
			break
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write screenshot through symlink %q: %w", cur, syscall.ELOOP)
		}
	}
	return nil
}

// ResolveScreenshotPath resolves and validates a screenshot output path against workspace confinement and symlink rules.
func (c *Client) ResolveScreenshotPath(rawPath string) (fullPath, displayPath string, err error) {
	return c.resolveScreenshotPath(rawPath)
}

func (c *Client) resolveScreenshotPath(rawPath string) (fullPath, displayPath string, err error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return "", "", nil
	}
	isHost := c.isHostMode()
	resolved, err := hostpath.Resolve(c.root, rawPath, isHost)
	if err != nil {
		return "", "", err
	}
	if err := c.rejectSymlinkScreenshotPath(rawPath, isHost); err != nil {
		return "", "", err
	}
	if fi, lerr := os.Lstat(resolved); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", "", fmt.Errorf("refusing to write screenshot through symlink %q: %w", resolved, syscall.ELOOP)
	}
	if isHost {
		return resolved, resolved, nil
	}
	return resolved, filepath.Clean(rawPath), nil
}

// BridgeHandler returns the loopback WebSocket handler for the browser-bridge extension.
func (c *Client) BridgeHandler() http.Handler {
	return c.bridge
}

// BridgeStatus returns the current WebExtension bridge status.
func (c *Client) BridgeStatus() BridgeStatus {
	if c.bridge == nil {
		return BridgeStatus{WSPath: "/ws/browser-bridge"}
	}
	return c.bridge.Status()
}

// New creates a CDP client targeting cdpURL (defaults to http://127.0.0.1:9222).
func New(workspaceRoot, cdpURL string) (*Client, error) {
	if strings.TrimSpace(cdpURL) == "" {
		cdpURL = defaultCDPURL
	}
	if err := ValidateLoopbackURL(cdpURL); err != nil {
		return nil, err
	}
	return &Client{
		root:            workspaceRoot,
		cdpURL:          strings.TrimRight(cdpURL, "/"),
		http: &http.Client{
			Timeout:   4 * time.Second,
			Transport: &http.Transport{Proxy: nil},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		sessions:        make(map[string]*targetSession),
		projectContexts: make(map[string]string),
		projectTargets:  make(map[string]string),
		lastUsed:        time.Now(),
		idleTimeout:     defaultIdleTimeout,
		bridge:          newBridgeHub(workspaceRoot),
	}, nil
}

// Close closes all persistent target WebSocket sessions and stops any managed browser.
func (c *Client) Close() error {
	return c.closeInternal(true)
}

// SetURL updates the target CDP endpoint live (must remain loopback).
func (c *Client) SetURL(cdpURL string) error {
	if strings.TrimSpace(cdpURL) == "" {
		cdpURL = defaultCDPURL
	}
	if err := ValidateLoopbackURL(cdpURL); err != nil {
		return err
	}
	normalized := strings.TrimRight(cdpURL, "/")
	var toClose map[string]*targetSession
	var browserToClose *targetSession
	c.mu.Lock()
	if c.cdpURL == normalized {
		c.mu.Unlock()
		return nil
	}
	toClose = c.sessions
	c.sessions = make(map[string]*targetSession)
	browserToClose = c.browserSess
	c.browserSess = nil
	c.projectContexts = make(map[string]string)
	c.projectTargets = make(map[string]string)
	c.cdpURL = normalized
	c.mu.Unlock()
	for _, s := range toClose {
		s.close()
	}
	if browserToClose != nil {
		browserToClose.close()
	}
	c.closeBiDi()
	if c.bridge != nil {
		c.bridge.Close()
	}
	return nil
}

// URL returns the configured CDP base URL.
func (c *Client) URL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cdpURL
}

// ValidateLoopbackURL verifies that raw is a valid loopback http(s) URL.
func ValidateLoopbackURL(raw string) error {
	return netguard.ValidateLoopbackURL(raw)
}

// Snapshot queries /json/version and /json/list without failing on an offline browser.
func (c *Client) Snapshot(ctx context.Context) Snapshot {
	base := c.URL()
	snap := Snapshot{URL: base}
	if c.bridge != nil {
		bs := c.bridge.Status()
		snap.Bridge = &bs
	}
	ver, err := c.fetchVersion(ctx, base)
	if err != nil {
		c.mu.RLock()
		activeBiDi := c.bidi
		c.mu.RUnlock()
		if activeBiDi != nil && !activeBiDi.isClosed() {
			snap.Connected = true
			snap.Protocol = "bidi"
			snap.Browser = strings.TrimSpace(activeBiDi.browserName + " " + activeBiDi.browserVersion)
			if targets, tErr := activeBiDi.listTargets(ctx); tErr == nil {
				snap.Targets = targets
			}
			return snap
		}
		if c.bridge != nil && c.bridge.Connected() {
			snap.Connected = true
			snap.Protocol = "bridge"
			bs := c.bridge.Status()
			snap.Browser = strings.TrimSpace(bs.Browser + " " + bs.Version)
			return snap
		}
		snap.Error = err.Error()
		return snap
	}
	base = c.URL()
	snap.URL = base
	snap.Connected = true
	snap.Protocol = "cdp"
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
	c.touch()
	action := argutil.Str(args, "action", "targets")
	projectID := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	targetID := strings.TrimSpace(argutil.Str(args, "target_id", ""))
	backend := strings.ToLower(strings.TrimSpace(argutil.Str(args, "backend", "auto")))

	if action == "bridge_status" {
		st := c.BridgeStatus()
		return map[string]any{
			"ok":            true,
			"bridge":        st,
			"extension_dir": resolveExtensionDir(c.root),
			"hint":          "Load extensions/browser-bridge as a temporary add-on in LibreWolf (about:debugging#/runtime/this-firefox) and paste the token from token_path.",
		}, nil
	}
	if action == "wait" {
		res, err := c.callWait(ctx, args)
		if err != nil {
			return nil, err
		}
		if argutil.Bool(args, "observe", false) || argutil.Bool(args, "include_screenshot", false) {
			return c.attachObservation(ctx, backend, targetID, projectID, res, argutil.Bool(args, "include_screenshot", false))
		}
		return res, nil
	}
	if action == "run_steps" {
		return c.callRunSteps(ctx, targetID, projectID, backend, args)
	}

	res, resolvedBackend, err := c.dispatchAction(ctx, action, targetID, projectID, backend, args)
	if err != nil {
		return nil, err
	}
	if isMutatingAction(action) && (argutil.Bool(args, "observe", false) || argutil.Bool(args, "include_screenshot", false)) {
		return c.attachObservation(ctx, resolvedBackend, targetID, projectID, res, argutil.Bool(args, "include_screenshot", false))
	}
	return res, nil
}

func (c *Client) dispatchAction(ctx context.Context, action, targetID, projectID, backend string, args map[string]any) (any, string, error) {
	if action == "launch" {
		browserPref := strings.ToLower(strings.TrimSpace(argutil.Str(args, "browser", "")))
		if browserPref == "librewolf" || browserPref == "firefox" || backend == "bidi" {
			headless := argutil.Bool(args, "headless", true)
			res, err := c.launchBiDiBrowser(ctx, browserPref, headless)
			return res, "bidi", err
		}
	}

	if backend == "bridge" || action == "close_tab" {
		res, err := c.callBridge(ctx, action, targetID, args)
		return res, "bridge", err
	}
	if backend == "bidi" {
		res, err := c.callBiDi(ctx, action, targetID, args)
		return res, "bidi", err
	}
	if backend == "auto" && action != "launch" && action != "dom_diff" && action != "capture_dom_snapshot" && action != "responsive_verify" {
		c.mu.RLock()
		activeBiDi := c.bidi
		curURL := c.cdpURL
		c.mu.RUnlock()
		if activeBiDi != nil && !activeBiDi.isClosed() {
			res, err := c.callBiDi(ctx, action, targetID, args)
			return res, "bidi", err
		}
		if strings.HasSuffix(curURL, "/session") {
			res, err := c.callBiDi(ctx, action, targetID, args)
			return res, "bidi", err
		}
		if curURL != "" {
			probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			_, cdpErr := c.fetchVersion(probeCtx, curURL)
			cancel()
			if cdpErr != nil {
				if c.bridge != nil && c.bridge.Connected() {
					res, err := c.callBridge(ctx, action, targetID, args)
					return res, "bridge", err
				}
				bidiCtx, bCancel := context.WithTimeout(ctx, 800*time.Millisecond)
				sess, bErr := c.ensureBiDiSession(bidiCtx)
				bCancel()
				if bErr == nil && sess != nil {
					res, err := c.callBiDi(ctx, action, targetID, args)
					return res, "bidi", err
				}
			}
		} else if c.bridge != nil && c.bridge.Connected() {
			res, err := c.callBridge(ctx, action, targetID, args)
			return res, "bridge", err
		}
	}
	var (
		res any
		err error
	)
	switch action {
	case "targets":
		res, err = c.callTargets(ctx, projectID)
	case "console":
		res, err = c.callConsole(ctx, targetID, projectID, args)
	case "console_errors":
		res, err = c.callConsoleErrors(ctx, targetID, projectID, args)
	case "network":
		res, err = c.callNetwork(ctx, targetID, projectID, args)
	case "network_body":
		res, err = c.callNetworkBody(ctx, targetID, projectID, args)
	case "navigate":
		res, err = c.callNavigate(ctx, targetID, projectID, args)
	case "eval":
		res, err = c.callEval(ctx, targetID, projectID, args)
	case "dom_snapshot":
		res, err = c.callDOMSnapshot(ctx, targetID, projectID, args)
	case "capture_dom_snapshot":
		res, err = c.callCaptureDOMSnapshot(ctx, targetID, projectID, args)
	case "dom_diff":
		res, err = c.callDOMDiff(ctx, targetID, projectID, args)
	case "accessibility_snapshot":
		res, err = c.callAccessibilitySnapshot(ctx, targetID, projectID, args)
	case "responsive_verify":
		res, err = c.callResponsiveVerify(ctx, targetID, projectID, args)
	case "click":
		res, err = c.callClick(ctx, targetID, projectID, args)
	case "type":
		res, err = c.callType(ctx, targetID, projectID, args)
	case "scroll":
		res, err = c.callScroll(ctx, targetID, projectID, args)
	case "press_key":
		res, err = c.callPressKey(ctx, targetID, projectID, args)
	case "hotkey":
		res, err = c.callHotkey(ctx, targetID, projectID, args)
	case "go_back":
		res, err = c.callHistoryStep(ctx, targetID, projectID, -1)
	case "go_forward":
		res, err = c.callHistoryStep(ctx, targetID, projectID, 1)
	case "hover":
		res, err = c.callHover(ctx, targetID, projectID, args)
	case "double_click":
		res, err = c.callDoubleClick(ctx, targetID, projectID, args)
	case "right_click":
		res, err = c.callRightClick(ctx, targetID, projectID, args)
	case "drag_and_drop":
		res, err = c.callDragAndDrop(ctx, targetID, projectID, args)
	case "screenshot":
		res, err = c.callScreenshot(ctx, targetID, projectID, args)
	case "resize":
		res, err = c.callResize(ctx, targetID, projectID, args)
	case "launch":
		res, err = c.launchBrowser(ctx)
	case "close_project":
		if projectID == "" {
			res, err = c.closeBrowser()
		} else {
			res, err = c.closeProject(ctx, projectID)
		}
	case "close":
		if projectID != "" {
			res, err = c.closeProject(ctx, projectID)
		} else {
			res, err = c.closeBrowser()
		}
	default:
		return nil, "cdp", fmt.Errorf("unsupported browser_cdp action %q", action)
	}
	return res, "cdp", err
}

func (c *Client) callTargets(ctx context.Context, projectID string) (any, error) {
	snap := c.Snapshot(ctx)
	if !snap.Connected {
		return map[string]any{
			"ok":        false,
			"url":       snap.URL,
			"connected": false,
			"error":     snap.Error,
			"hint":      "CDP endpoint offline; call browser_cdp with action: \"launch\" (or navigate/eval/click/type/screenshot/resize, which auto-launch headless Chromium).",
		}, nil
	}
	if projectID != "" {
		tid, err := c.ensureProjectTarget(ctx, projectID)
		if err != nil {
			return nil, err
		}
		targets, err := c.listTargets(ctx, snap.URL)
		if err != nil {
			return nil, err
		}
		filtered := make([]Target, 0, 1)
		for _, t := range targets {
			if t.ID == tid {
				filtered = append(filtered, t)
				break
			}
		}
		out := map[string]any{
			"ok":         true,
			"url":        snap.URL,
			"connected":  true,
			"browser":    snap.Browser,
			"project_id": projectID,
			"target_id":  tid,
			"targets":    filtered,
		}
		if ctxID := c.projectContextID(projectID); ctxID != "" {
			out["browser_context_id"] = ctxID
		}
		return out, nil
	}
	return map[string]any{"ok": true, "url": snap.URL, "connected": true, "browser": snap.Browser, "targets": snap.Targets}, nil
}

func (c *Client) callConsole(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	sess, target, err := c.sessionFor(ctx, tid)
	if err != nil {
		return nil, err
	}
	limit := argutil.Int(args, "limit", 50, 1, maxCapturedEvents)
	clear := argutil.Bool(args, "clear", false)
	events := sess.readConsole(limit, clear)
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "events": events, "count": len(events)}, projectID), nil
}

func (c *Client) callNetwork(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	sess, target, err := c.sessionFor(ctx, tid)
	if err != nil {
		return nil, err
	}
	limit := argutil.Int(args, "limit", 50, 1, maxCapturedEvents)
	clear := argutil.Bool(args, "clear", false)
	errorsOnly := argutil.Bool(args, "errors_only", false)
	events := sess.readNetwork(limit, clear, errorsOnly)
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "events": events, "count": len(events)}, projectID), nil
}

func (c *Client) callNetworkBody(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	requestID := strings.TrimSpace(argutil.Str(args, "request_id", ""))
	if requestID == "" {
		return nil, errors.New("request_id is required for network_body")
	}
	maxBytes := argutil.Int(args, "max_bytes", maxNetworkBodyBytes, 1, maxNetworkBodyBytes)
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	res, target, err := c.callSession(ctx, tid, "Network.getResponseBody", map[string]any{
		"requestId": requestID,
	})
	if err != nil {
		return nil, err
	}
	body, _ := res["body"].(string)
	base64Encoded, _ := res["base64Encoded"].(bool)
	totalBytes := len(body)
	truncated := false
	if len(body) > maxBytes {
		truncated = true
		if !base64Encoded {
			body = truncateUTF8(body, maxBytes)
		} else {
			body = body[:maxBytes]
		}
	}
	return withProjectID(map[string]any{
		"ok":            true,
		"target_id":     target.ID,
		"request_id":    requestID,
		"body":          body,
		"base64Encoded": base64Encoded,
		"bytes":         len(body),
		"total_bytes":   totalBytes,
		"truncated":     truncated,
	}, projectID), nil
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (c *Client) callNavigate(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	targetURL := strings.TrimSpace(argutil.Str(args, "url", ""))
	if targetURL == "" {
		return nil, errors.New("url is required for navigate")
	}
	if targetURL != "about:blank" {
		u, err := url.Parse(targetURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("unsupported navigate URL scheme %q (allowed: http, https, about:blank)", targetURL)
		}
	}
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	res, target, err := c.callSession(ctx, tid, "Page.navigate", map[string]any{"url": targetURL})
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "url": targetURL, "result": res}, projectID), nil
}

func (c *Client) callEval(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	expr := argutil.Str(args, "expression", "")
	if strings.TrimSpace(expr) == "" {
		return nil, errors.New("expression is required for eval")
	}
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	res, target, err := c.callSession(ctx, tid, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "result": res}, projectID), nil
}

func (c *Client) callDOMSnapshot(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	maxChars := domSnapshotMaxChars(args)
	sel := strings.TrimSpace(argutil.Str(args, "selector", ""))
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	script := buildDOMSnapshotScript(sel, maxChars)
	res, target, err := c.callSession(ctx, tid, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
	if err != nil {
		return nil, err
	}
	return buildDOMSnapshotResponse("cdp", target.ID, projectID, extractValue(res)), nil
}

func (c *Client) callClick(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	sel := strings.TrimSpace(argutil.Str(args, "selector", ""))
	_, _, hasXY := hasCoordArgs(args)
	if sel == "" && !hasXY {
		return nil, errors.New("selector or x/y coordinates are required for click")
	}
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	if sel != "" {
		selJSON, _ := json.Marshal(sel)
		script := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return {clicked: false, error: 'not found'}; el.click(); return {clicked: true, tag: el.tagName}; })()`, string(selJSON))
		res, target, err := c.callSession(ctx, tid, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return nil, err
		}
		return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "result": extractValue(res)}, projectID), nil
	}
	px, py, err := c.cdpResolvePoint(ctx, tid, args)
	if err != nil {
		return nil, err
	}
	target, err := c.cdpDispatchMouseClick(ctx, tid, px, py, "left", 1)
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "x": px, "y": py}, projectID), nil
}

func (c *Client) callType(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	sel := strings.TrimSpace(argutil.Str(args, "selector", ""))
	text := argutil.Str(args, "text", "")
	_, _, hasXY := hasCoordArgs(args)
	if sel == "" && !hasXY && text == "" {
		return nil, errors.New("selector, x/y coordinates, or text is required for type")
	}
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	if sel != "" {
		selJSON, _ := json.Marshal(sel)
		txtJSON, _ := json.Marshal(text)
		script := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return {typed: false, error: 'not found'}; el.focus(); el.value = %s; el.dispatchEvent(new Event('input', {bubbles:true})); el.dispatchEvent(new Event('change', {bubbles:true})); return {typed: true}; })()`, string(selJSON), string(txtJSON))
		res, target, err := c.callSession(ctx, tid, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return nil, err
		}
		return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "result": extractValue(res)}, projectID), nil
	}
	out := map[string]any{"ok": true, "typed": true}
	if hasXY {
		px, py, err := c.cdpResolvePoint(ctx, tid, args)
		if err != nil {
			return nil, err
		}
		if _, err := c.cdpDispatchMouseClick(ctx, tid, px, py, "left", 1); err != nil {
			return nil, err
		}
		out["x"] = px
		out["y"] = py
	}
	_, target, err := c.callSession(ctx, tid, "Input.insertText", map[string]any{"text": text})
	if err != nil {
		return nil, err
	}
	out["target_id"] = target.ID
	return withProjectID(out, projectID), nil
}

func (c *Client) callScreenshot(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	outPath := strings.TrimSpace(argutil.Str(args, "path", ""))
	inlineImage := argutil.Bool(args, "inline_image", false)
	var fullPath, displayPath string
	if outPath != "" {
		if c.root == "" {
			return nil, errors.New("screenshot output path requires a configured workspace root")
		}
		var err error
		fullPath, displayPath, err = c.resolveScreenshotPath(outPath)
		if err != nil {
			return nil, err
		}
	}
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	res, target, err := c.callSession(ctx, tid, "Page.captureScreenshot", map[string]any{"format": "png"})
	if err != nil {
		return nil, err
	}
	b64, _ := res["data"].(string)
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	if fullPath != "" {
		if err := c.writeScreenshotFile(fullPath, raw); err != nil {
			return nil, err
		}
	}
	if inlineImage || outPath == "" {
		return ScreenshotResult{
			OK:        true,
			TargetID:  target.ID,
			ProjectID: projectID,
			Path:      displayPath,
			Bytes:     len(raw),
			MIMEType:  "image/png",
			Data:      base64.StdEncoding.EncodeToString(raw),
		}, nil
	}
	if fullPath != "" {
		return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "path": displayPath, "bytes": len(raw)}, projectID), nil
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "bytes": len(raw)}, projectID), nil
}

func (c *Client) callResize(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	width := argutil.Int(args, "width", 1280, 1, 16384)
	height := argutil.Int(args, "height", 720, 1, 16384)
	dsf := argutil.Float64(args, "device_scale_factor", 1)
	if dsf <= 0 {
		dsf = 1
	}
	mobile := argutil.Bool(args, "mobile", false)
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	_, target, err := c.callSession(ctx, tid, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             width,
		"height":            height,
		"deviceScaleFactor": dsf,
		"mobile":            mobile,
	})
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{
		"ok":                  true,
		"target_id":           target.ID,
		"width":               width,
		"height":              height,
		"device_scale_factor": dsf,
		"mobile":              mobile,
	}, projectID), nil
}

func withProjectID(m map[string]any, projectID string) map[string]any {
	if projectID != "" {
		m["project_id"] = projectID
	}
	return m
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

// DefaultDevToolsActivePortPaths returns standard Linux Chromium/Chrome/Brave
// DevToolsActivePort file locations under the user's home directory.
func DefaultDevToolsActivePortPaths() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return []string{
		filepath.Join(home, ".config", "chromium", "Default", "DevToolsActivePort"),
		filepath.Join(home, ".config", "chromium", "DevToolsActivePort"),
		filepath.Join(home, ".config", "google-chrome", "Default", "DevToolsActivePort"),
		filepath.Join(home, ".config", "google-chrome", "DevToolsActivePort"),
		filepath.Join(home, ".config", "google-chrome-beta", "Default", "DevToolsActivePort"),
		filepath.Join(home, ".config", "google-chrome-beta", "DevToolsActivePort"),
		filepath.Join(home, ".config", "BraveSoftware", "Brave-Browser", "Default", "DevToolsActivePort"),
		filepath.Join(home, ".config", "BraveSoftware", "Brave-Browser", "DevToolsActivePort"),
	}
}

// ParseDevToolsActivePort reads a Chromium DevToolsActivePort file and returns
// the corresponding loopback HTTP base URL and optional WebSocket debugger URL.
func ParseDevToolsActivePort(path string) (httpURL, wsURL string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4<<10))
	if err != nil {
		return "", "", err
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return "", "", fmt.Errorf("empty DevToolsActivePort file %q", path)
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || port < 1 || port > 65535 {
		return "", "", fmt.Errorf("invalid port in DevToolsActivePort %q: %q", path, strings.TrimSpace(lines[0]))
	}
	httpURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	if err := ValidateLoopbackURL(httpURL); err != nil {
		return "", "", err
	}
	if len(lines) >= 2 {
		wsPath := strings.TrimSpace(lines[1])
		if strings.HasPrefix(wsPath, "/") {
			candWS := fmt.Sprintf("ws://127.0.0.1:%d%s", port, wsPath)
			if ValidateLoopbackWSURL(candWS) == nil {
				wsURL = candWS
			}
		}
	}
	return httpURL, wsURL, nil
}

func isConnRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "connection refused")
}

func (c *Client) discoverActivePort(ctx context.Context) (string, bool) {
	for _, path := range DefaultDevToolsActivePortPaths() {
		httpURL, _, err := ParseDevToolsActivePort(path)
		if err != nil || httpURL == defaultCDPURL {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		_, probeErr := c.fetchVersionDirect(probeCtx, httpURL)
		cancel()
		if probeErr == nil {
			c.mu.Lock()
			if c.cdpURL == defaultCDPURL {
				c.cdpURL = httpURL
			}
			c.mu.Unlock()
			return httpURL, true
		}
	}
	return "", false
}

func (c *Client) fetchVersion(ctx context.Context, base string) (map[string]string, error) {
	ver, err := c.fetchVersionDirect(ctx, base)
	if err != nil && base == defaultCDPURL && isConnRefused(err) {
		if discovered, ok := c.discoverActivePort(ctx); ok {
			return c.fetchVersionDirect(ctx, discovered)
		}
	}
	return ver, err
}

func (c *Client) fetchVersionDirect(ctx context.Context, base string) (map[string]string, error) {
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
	targets, err := c.listTargetsDirect(ctx, base)
	if err != nil && base == defaultCDPURL && isConnRefused(err) {
		if discovered, ok := c.discoverActivePort(ctx); ok {
			return c.listTargetsDirect(ctx, discovered)
		}
	}
	return targets, err
}

func (c *Client) listTargetsDirect(ctx context.Context, base string) ([]Target, error) {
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

	// Enable passive Runtime, Log & Network capture (best-effort so mock/minimal targets still work).
	enCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	_, _ = sess.call(enCtx, "Runtime.enable", nil)
	_, _ = sess.call(enCtx, "Log.enable", nil)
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

func resolveExtensionDir(workspaceRoot string) string {
	candidates := []string{
		filepath.Join(workspaceRoot, "extensions", "browser-bridge"),
		filepath.Join(workspaceRoot, "gemini-harness", "extensions", "browser-bridge"),
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "extensions", "browser-bridge"),
			filepath.Join(filepath.Dir(dir), "extensions", "browser-bridge"),
		)
	}
	for _, cand := range candidates {
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	return candidates[0]
}
