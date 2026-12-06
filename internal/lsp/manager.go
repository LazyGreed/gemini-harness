package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type serverSpec struct {
	Language string
	Binary   string
	Args     []string
	Exts     []string
}

var defaultSpecs = []serverSpec{
	{Language: "go", Binary: "gopls", Args: nil, Exts: []string{".go"}},
	{Language: "python", Binary: "ruff", Args: []string{"server"}, Exts: []string{".py", ".pyi"}},
	{Language: "rust", Binary: "rust-analyzer", Args: nil, Exts: []string{".rs"}},
	{Language: "typescript", Binary: "typescript-language-server", Args: []string{"--stdio"}, Exts: []string{".ts", ".tsx", ".js", ".jsx"}},
	{Language: "cpp", Binary: "clangd", Args: nil, Exts: []string{".c", ".h", ".cc", ".cpp", ".hpp"}},
}

// ServerStatus describes an installed or running language server for MCP and dashboard views.
type ServerStatus struct {
	Language  string    `json:"language"`
	Binary    string    `json:"binary"`
	Path      string    `json:"path,omitempty"`
	Available bool      `json:"available"`
	Running   bool      `json:"running"`
	Root      string    `json:"root,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	OpenDocs  int       `json:"open_docs"`
}

// Manager lazily spawns and reuses local LSP servers over JSON-RPC stdio.
type Manager struct {
	root     string
	hostMode func() bool
	mu       sync.Mutex
	clients  map[string]*client // key: language + ":" + root
	closed   bool
}

// SetHostMode registers a dynamic check for execution_mode == "host".
func (m *Manager) SetHostMode(fn func() bool) {
	m.mu.Lock()
	m.hostMode = fn
	m.mu.Unlock()
}

// New creates an LSP manager confined to workspaceRoot.
func New(workspaceRoot string) (*Manager, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, errors.New("workspace root is required")
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return &Manager{
		root:    abs,
		clients: make(map[string]*client),
	}, nil
}

// Call dispatches lsp_query tool actions.
func (m *Manager) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "lsp_query" {
		return nil, fmt.Errorf("unknown lsp tool %q", name)
	}
	action := strArg(args, "action", "servers")
	switch action {
	case "servers":
		return map[string]any{"ok": true, "servers": m.Snapshot()}, nil
	case "stop":
		lang := strings.ToLower(strings.TrimSpace(strArg(args, "language", "")))
		stopped := m.StopLanguage(lang)
		return map[string]any{"ok": true, "stopped": stopped}, nil
	case "definition", "references", "hover", "symbols", "diagnostics", "rename", "format":
		return m.query(ctx, action, args)
	default:
		return nil, fmt.Errorf("unsupported lsp_query action %q", action)
	}
}

// Snapshot returns installed and active language servers.
func (m *Manager) Snapshot() []ServerStatus {
	seenLang := make(map[string]ServerStatus)
	for _, spec := range defaultSpecs {
		if prev, ok := seenLang[spec.Language]; ok && prev.Available {
			continue
		}
		path, err := exec.LookPath(spec.Binary)
		seenLang[spec.Language] = ServerStatus{
			Language:  spec.Language,
			Binary:    spec.Binary,
			Path:      path,
			Available: err == nil,
		}
	}
	m.mu.Lock()
	for _, c := range m.clients {
		c.mu.Lock()
		docs := len(c.docs)
		c.mu.Unlock()
		st := seenLang[c.spec.Language]
		st.Language = c.spec.Language
		st.Binary = c.spec.Binary
		st.Available = true
		st.Running = true
		st.Root = c.relRoot
		st.StartedAt = c.startedAt
		st.OpenDocs = docs
		seenLang[c.spec.Language] = st
	}
	m.mu.Unlock()

	out := make([]ServerStatus, 0, len(seenLang))
	for _, st := range seenLang {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Language < out[j].Language })
	return out
}

// StopLanguage shuts down running servers for a specific language (or all if empty).
func (m *Manager) StopLanguage(language string) int {
	m.mu.Lock()
	var targets []*client
	for k, c := range m.clients {
		if language == "" || c.spec.Language == language {
			targets = append(targets, c)
			delete(m.clients, k)
		}
	}
	m.mu.Unlock()
	for _, c := range targets {
		c.close()
	}
	return len(targets)
}

// Close shuts down all active language servers.
func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	targets := make([]*client, 0, len(m.clients))
	for _, c := range m.clients {
		targets = append(targets, c)
	}
	m.clients = make(map[string]*client)
	m.mu.Unlock()
	for _, c := range targets {
		c.close()
	}
	return nil
}

func (m *Manager) query(ctx context.Context, action string, args map[string]any) (any, error) {
	relPath := strings.TrimSpace(strArg(args, "path", ""))
	lang := strings.ToLower(strings.TrimSpace(strArg(args, "language", "")))
	if action == "symbols" && relPath == "" {
		query := strArg(args, "query", "")
		if lang == "" {
			return nil, errors.New("path or language is required for symbols")
		}
		rootDir, relRoot, err := m.resolveDir(strArg(args, "root", "."))
		if err != nil {
			return nil, err
		}
		c, err := m.clientFor(ctx, lang, rootDir, relRoot)
		if err != nil {
			return nil, err
		}
		var res any
		if err := c.call(ctx, "workspace/symbol", map[string]any{"query": query}, &res); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "language": c.spec.Language, "symbols": res}, nil
	}

	absFile, _, err := m.resolveFile(relPath)
	if err != nil {
		return nil, err
	}
	if lang == "" {
		lang = detectLanguage(absFile)
	}
	if lang == "" {
		return nil, fmt.Errorf("cannot detect language for %q; specify language explicitly", relPath)
	}
	projectRoot := m.detectProjectRoot(absFile)
	relRoot, _ := filepath.Rel(m.root, projectRoot)
	if relRoot == "" {
		relRoot = "."
	}
	c, err := m.clientFor(ctx, lang, projectRoot, relRoot)
	if err != nil {
		return nil, err
	}
	uri, err := c.syncDocument(absFile)
	if err != nil {
		return nil, err
	}

	line := intArg(args, "line", 1, 1, 1<<24) - 1 // 1-indexed input -> 0-indexed LSP
	char := intArg(args, "character", 1, 1, 1<<16) - 1
	pos := map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     map[string]any{"line": line, "character": char},
	}

	switch action {
	case "definition":
		var res any
		if err := c.call(ctx, "textDocument/definition", pos, &res); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "language": c.spec.Language, "result": res}, nil
	case "references":
		pos["context"] = map[string]any{"includeDeclaration": true}
		var res any
		if err := c.call(ctx, "textDocument/references", pos, &res); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "language": c.spec.Language, "result": res}, nil
	case "hover":
		var res any
		if err := c.call(ctx, "textDocument/hover", pos, &res); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "language": c.spec.Language, "result": res}, nil
	case "symbols":
		var res any
		if err := c.call(ctx, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": uri}}, &res); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "language": c.spec.Language, "symbols": res}, nil
	case "diagnostics":
		diags := c.waitDiagnostics(ctx, uri, 600*time.Millisecond)
		return map[string]any{"ok": true, "language": c.spec.Language, "uri": uri, "diagnostics": diags}, nil
	case "rename":
		newName := strings.TrimSpace(strArg(args, "new_name", ""))
		if newName == "" {
			return nil, errors.New("new_name is required for rename")
		}
		pos["newName"] = newName
		var edit lspWorkspaceEdit
		if err := c.call(ctx, "textDocument/rename", pos, &edit); err != nil {
			return nil, err
		}
		changed, err := m.applyWorkspaceEdit(edit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "language": c.spec.Language, "files_changed": changed}, nil
	case "format":
		var edits []lspTextEdit
		if err := c.call(ctx, "textDocument/formatting", map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"options":      map[string]any{"tabSize": 4, "insertSpaces": true},
		}, &edits); err != nil {
			return nil, err
		}
		if len(edits) == 0 {
			return map[string]any{"ok": true, "language": c.spec.Language, "edits": 0, "changed": false}, nil
		}
		if err := applyFileTextEdits(absFile, edits); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "language": c.spec.Language, "edits": len(edits), "changed": true}, nil
	default:
		return nil, fmt.Errorf("unsupported action %q", action)
	}
}

type lspPosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start lspPosition `json:"start"`
	End   lspPosition `json:"end"`
}

type lspTextEdit struct {
	Range   lspRange `json:"range"`
	NewText string   `json:"newText"`
}

type lspDocumentChange struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	Edits []lspTextEdit `json:"edits"`
}

type lspWorkspaceEdit struct {
	Changes         map[string][]lspTextEdit `json:"changes"`
	DocumentChanges []lspDocumentChange      `json:"documentChanges"`
}

func (m *Manager) applyWorkspaceEdit(edit lspWorkspaceEdit) ([]string, error) {
	byURI := make(map[string][]lspTextEdit)
	for u, edits := range edit.Changes {
		byURI[u] = append(byURI[u], edits...)
	}
	for _, dc := range edit.DocumentChanges {
		if dc.TextDocument.URI != "" && len(dc.Edits) > 0 {
			byURI[dc.TextDocument.URI] = append(byURI[dc.TextDocument.URI], dc.Edits...)
		}
	}
	var changed []string
	for u, edits := range byURI {
		parsed, err := url.Parse(u)
		if err != nil || parsed.Scheme != "file" {
			return nil, fmt.Errorf("unsupported edit URI %q", u)
		}
		abs := filepath.Clean(parsed.Path)
		rel, err := filepath.Rel(m.root, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("workspace edit escapes workspace: %s", u)
		}
		if err := applyFileTextEdits(abs, edits); err != nil {
			return nil, err
		}
		changed = append(changed, rel)
	}
	sort.Strings(changed)
	return changed, nil
}

func applyFileTextEdits(absPath string, edits []lspTextEdit) error {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return err
	}
	text := string(raw)
	// Build line start byte offsets.
	starts := []int{0}
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	offsetOf := func(p lspPosition) int {
		if p.Line < 0 {
			return 0
		}
		if p.Line >= len(starts) {
			return len(text)
		}
		off := starts[p.Line] + p.Character
		if off > len(text) {
			return len(text)
		}
		return off
	}
	// Sort edits in reverse document order so offsets remain valid.
	sorted := append([]lspTextEdit(nil), edits...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Range.Start.Line != sorted[j].Range.Start.Line {
			return sorted[i].Range.Start.Line > sorted[j].Range.Start.Line
		}
		return sorted[i].Range.Start.Character > sorted[j].Range.Start.Character
	})
	for _, e := range sorted {
		s, en := offsetOf(e.Range.Start), offsetOf(e.Range.End)
		if s < 0 || en < s || en > len(text) {
			return errors.New("invalid LSP text edit range")
		}
		text = text[:s] + e.NewText + text[en:]
	}
	return os.WriteFile(absPath, []byte(text), 0o644)
}

func (m *Manager) resolveFile(rel string) (string, string, error) {
	if rel == "" {
		return "", "", errors.New("path is required")
	}
	m.mu.Lock()
	isHost := m.hostMode != nil && m.hostMode()
	m.mu.Unlock()
	if isHost {
		p := rel
		if p == "~" || strings.HasPrefix(p, "~/") {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				if p == "~" {
					p = home
				} else {
					p = filepath.Join(home, p[2:])
				}
			}
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(m.root, p)
		}
		p = filepath.Clean(p)
		harnessDir := filepath.Join(m.root, ".harness")
		if p == harnessDir || strings.HasPrefix(p, harnessDir+string(filepath.Separator)) {
			return "", "", errors.New("path cannot access protected .harness directory")
		}
		resolved, err := filepath.EvalSymlinks(p)
		if err != nil {
			return "", "", err
		}
		return resolved, resolved, nil
	}
	if filepath.IsAbs(rel) {
		return "", "", errors.New("path must be relative to the workspace root")
	}
	cleaned := filepath.Clean(rel)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", errors.New("path escapes workspace root")
	}
	full := filepath.Join(m.root, cleaned)
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", "", err
	}
	relCheck, err := filepath.Rel(m.root, resolved)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", "", errors.New("path symlink escapes workspace root")
	}
	return resolved, cleaned, nil
}

func (m *Manager) resolveDir(rel string) (string, string, error) {
	if strings.TrimSpace(rel) == "" {
		return m.root, ".", nil
	}
	return m.resolveFile(rel)
}

func (m *Manager) detectProjectRoot(absFile string) string {
	dir := filepath.Dir(absFile)
	markers := []string{"go.mod", "Cargo.toml", "pyproject.toml", "package.json", "tsconfig.json", "compile_commands.json", ".git"}
	for cur := dir; ; cur = filepath.Dir(cur) {
		for _, mk := range markers {
			if _, err := os.Stat(filepath.Join(cur, mk)); err == nil {
				return cur
			}
		}
		if cur == m.root || filepath.Dir(cur) == cur {
			return m.root
		}
	}
}

func detectLanguage(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	for _, spec := range defaultSpecs {
		for _, e := range spec.Exts {
			if e == ext {
				return spec.Language
			}
		}
	}
	return ""
}

func resolveSpec(language string) (serverSpec, string, error) {
	for _, spec := range defaultSpecs {
		if spec.Language != language {
			continue
		}
		if path, err := exec.LookPath(spec.Binary); err == nil {
			return spec, path, nil
		}
	}
	return serverSpec{}, "", fmt.Errorf("no installed language server found for %q", language)
}

func (m *Manager) clientFor(ctx context.Context, language, projectRoot, relRoot string) (*client, error) {
	key := language + ":" + projectRoot
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("lsp manager is closed")
	}
	if c, ok := m.clients[key]; ok {
		m.mu.Unlock()
		return c, nil
	}
	m.mu.Unlock()

	spec, binPath, err := resolveSpec(language)
	if err != nil {
		return nil, err
	}
	c, err := startClient(ctx, spec, binPath, projectRoot, relRoot)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if existing, ok := m.clients[key]; ok {
		m.mu.Unlock()
		c.close()
		return existing, nil
	}
	m.clients[key] = c
	m.mu.Unlock()
	return c, nil
}

type client struct {
	spec      serverSpec
	root      string
	relRoot   string
	startedAt time.Time
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	writeMu   sync.Mutex

	nextID atomic.Int64
	mu     sync.Mutex
	pend   map[int64]chan rpcResponse
	docs   map[string]int
	diags  map[string][]any
	diagCh chan struct{}
	closed bool
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func startClient(ctx context.Context, spec serverSpec, binPath, root, relRoot string) (*client, error) {
	cmd := exec.Command(binPath, spec.Args...)
	cmd.Dir = root
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return nil, fmt.Errorf("start %s: %w", spec.Binary, err)
	}
	c := &client{
		spec:      spec,
		root:      root,
		relRoot:   relRoot,
		startedAt: time.Now().UTC(),
		cmd:       cmd,
		stdin:     stdin,
		pend:      make(map[int64]chan rpcResponse),
		docs:      make(map[string]int),
		diags:     make(map[string][]any),
		diagCh:    make(chan struct{}),
	}
	go c.readLoop(stdout)

	initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var initRes any
	if err := c.call(initCtx, "initialize", map[string]any{
		"processId": os.Getpid(),
		"rootUri":   fileURI(root),
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"publishDiagnostics": map[string]any{},
			},
		},
	}, &initRes); err != nil {
		c.close()
		return nil, fmt.Errorf("initialize %s: %w", spec.Binary, err)
	}
	_ = c.notify("initialized", map[string]any{})
	return c, nil
}

func (c *client) readLoop(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		length := 0
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				c.failAll()
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				val := strings.TrimSpace(line[len("content-length:"):])
				length, _ = strconv.Atoi(val)
			}
		}
		if length <= 0 || length > 32<<20 {
			continue
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(br, body); err != nil {
			c.failAll()
			return
		}
		var env struct {
			ID     *int64          `json:"id,omitempty"`
			Method string          `json:"method,omitempty"`
			Params json.RawMessage `json:"params,omitempty"`
			Result json.RawMessage `json:"result,omitempty"`
			Error  *rpcError       `json:"error,omitempty"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			continue
		}
		if env.ID != nil && env.Method == "" {
			c.mu.Lock()
			ch, ok := c.pend[*env.ID]
			delete(c.pend, *env.ID)
			c.mu.Unlock()
			if ok {
				ch <- rpcResponse{Result: env.Result, Error: env.Error}
			}
			continue
		}
		if env.Method == "textDocument/publishDiagnostics" {
			var p struct {
				URI         string `json:"uri"`
				Diagnostics []any  `json:"diagnostics"`
			}
			if json.Unmarshal(env.Params, &p) == nil && p.URI != "" {
				c.mu.Lock()
				c.diags[p.URI] = p.Diagnostics
				ch := c.diagCh
				c.diagCh = make(chan struct{})
				c.mu.Unlock()
				close(ch)
			}
		}
	}
}

func (c *client) failAll() {
	c.mu.Lock()
	c.closed = true
	for id, ch := range c.pend {
		ch <- rpcResponse{Error: &rpcError{Code: -32000, Message: "language server exited"}}
		delete(c.pend, id)
	}
	c.mu.Unlock()
}

func (c *client) send(payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(raw))
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := io.WriteString(c.stdin, header); err != nil {
		return err
	}
	_, err = c.stdin.Write(raw)
	return err
}

func (c *client) notify(method string, params any) error {
	return c.send(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (c *client) call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	ch := make(chan rpcResponse, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("language server is closed")
	}
	c.pend[id] = ch
	c.mu.Unlock()

	if err := c.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		c.mu.Lock()
		delete(c.pend, id)
		c.mu.Unlock()
		return err
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return fmt.Errorf("lsp %s error %d: %s", method, resp.Error.Code, resp.Error.Message)
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pend, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *client) syncDocument(absPath string) (string, error) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return "", err
	}
	uri := fileURI(absPath)
	c.mu.Lock()
	ver := c.docs[uri] + 1
	c.docs[uri] = ver
	c.mu.Unlock()
	if ver == 1 {
		err = c.notify("textDocument/didOpen", map[string]any{
			"textDocument": map[string]any{
				"uri":        uri,
				"languageId": c.spec.Language,
				"version":    ver,
				"text":       string(data),
			},
		})
	} else {
		err = c.notify("textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": ver},
			"contentChanges": []map[string]any{{"text": string(data)}},
		})
	}
	return uri, err
}

func (c *client) waitDiagnostics(ctx context.Context, uri string, wait time.Duration) []any {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		c.mu.Lock()
		d, ok := c.diags[uri]
		ch := c.diagCh
		c.mu.Unlock()
		if ok {
			if d == nil {
				return []any{}
			}
			return d
		}
		select {
		case <-ch:
		case <-timer.C:
			return []any{}
		case <-ctx.Done():
			return []any{}
		}
	}
}

func (c *client) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	_ = c.stdin.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	}
}

func fileURI(abs string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	return u.String()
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
