package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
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
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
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
	Language  string     `json:"language"`
	Binary    string     `json:"binary"`
	Path      string     `json:"path,omitempty"`
	Available bool       `json:"available"`
	Running   bool       `json:"running"`
	Root      string     `json:"root,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	OpenDocs  int        `json:"open_docs"`
}

// allowedLSPBinaries lists known-safe LSP server executables permitted via bare
// server_cmd names without an explicit configured override on Manager.
var allowedLSPBinaries = map[string]bool{
	"gopls":                           true,
	"ruff":                            true,
	"rust-analyzer":                   true,
	"typescript-language-server":      true,
	"clangd":                          true,
	"pyright-langserver":              true,
	"basedpyright-langserver":         true,
	"pylsp":                           true,
	"jedi-language-server":            true,
	"zls":                             true,
	"lua-language-server":             true,
	"nil":                             true,
	"nixd":                            true,
	"solargraph":                      true,
	"ruby-lsp":                        true,
	"jdtls":                           true,
	"kotlin-language-server":          true,
	"omnisharp":                       true,
	"csharp-ls":                       true,
	"sourcekit-lsp":                   true,
	"terraform-ls":                    true,
	"yaml-language-server":            true,
	"bash-language-server":            true,
	"dockerfile-language-server":      true,
	"marksman":                        true,
	"taplo":                           true,
	"vtsls":                           true,
	"svelte-language-server":          true,
	"vscode-eslint-language-server":   true,
	"vscode-html-language-server":     true,
	"vscode-css-language-server":      true,
	"vscode-json-language-server":     true,
	"haskell-language-server-wrapper": true,
	"elixir-ls":                       true,
	"ocamllsp":                        true,
	"erlang_ls":                       true,
	"intelephense":                    true,
	"phpactor":                        true,
	"tinymist":                        true,
	"texlab":                          true,
	"sqls":                            true,
	"helm_ls":                         true,
}

// Manager lazily spawns and reuses local LSP servers over JSON-RPC stdio.
type Manager struct {
	root              string
	lifeCtx           context.Context
	lifeCancel        context.CancelFunc
	hostMode          func() bool
	execGuard         func(binary string, args []string) error
	allowedServerCmds map[string]bool
	mu                sync.Mutex
	clients           map[string]*client // key: language + ":" + root
	closed            bool
}

// SetHostMode registers a dynamic check for execution_mode == "host".
func (m *Manager) SetHostMode(fn func() bool) {
	m.mu.Lock()
	m.hostMode = fn
	m.mu.Unlock()
}

// SetExecGuard registers an optional execution-policy check invoked before
// spawning any language server process (e.g. emergency stop or policy gate).
func (m *Manager) SetExecGuard(fn func(binary string, args []string) error) {
	m.mu.Lock()
	m.execGuard = fn
	m.mu.Unlock()
}

// SetAllowedServerCmds configures explicit additional LSP server binary names
// or absolute paths permitted for server_cmd overrides.
func (m *Manager) SetAllowedServerCmds(binaries []string) {
	allowed := make(map[string]bool, len(binaries))
	for _, raw := range binaries {
		b := strings.TrimSpace(raw)
		if b == "" || strings.ContainsRune(b, 0) {
			continue
		}
		if strings.ContainsAny(b, `/\`) {
			cleaned := filepath.Clean(b)
			allowed[cleaned] = true
			if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
				allowed[filepath.Clean(resolved)] = true
			}
		} else {
			allowed[b] = true
		}
	}
	m.mu.Lock()
	m.allowedServerCmds = allowed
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
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	return &Manager{
		root:       abs,
		lifeCtx:    lifeCtx,
		lifeCancel: lifeCancel,
		clients:    make(map[string]*client),
	}, nil
}

// Call dispatches lsp_query tool actions.
func (m *Manager) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "lsp_query" {
		return nil, fmt.Errorf("unknown lsp tool %q", name)
	}
	action := argutil.Str(args, "action", "servers")
	switch action {
	case "servers":
		return map[string]any{"ok": true, "servers": m.Snapshot()}, nil
	case "stop":
		lang := strings.ToLower(strings.TrimSpace(argutil.Str(args, "language", "")))
		stopped := m.StopLanguage(lang)
		return map[string]any{"ok": true, "stopped": stopped}, nil
	case "definition", "references", "hover", "symbols", "diagnostics", "rename", "format":
		return m.query(ctx, action, args)
	default:
		return nil, fmt.Errorf("unsupported lsp_query action %q", action)
	}
}

// ErrDiagnosticsTimeout indicates the language server did not publish fresh
// diagnostics before the bounded wait elapsed.
var ErrDiagnosticsTimeout = errors.New("lsp diagnostics timed out")

const defaultLSPResultLimit = 100

// FileDiagnostics is the result of a post-edit diagnostics fetch.
type FileDiagnostics struct {
	Path        string `json:"path"`
	URI         string `json:"uri"`
	Language    string `json:"language"`
	Diagnostics []any  `json:"diagnostics"`
	TimedOut    bool   `json:"timed_out,omitempty"`
	Indexing    bool   `json:"indexing,omitempty"`
}

// NormalizedLocation is a 1-indexed workspace-relative LSP location with optional source snippet.
type NormalizedLocation struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Col     int    `json:"col"`
	EndLine int    `json:"end_line,omitempty"`
	EndCol  int    `json:"end_col,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

// NormalizedSymbol is a 1-indexed workspace-relative LSP symbol with human-readable kind.
type NormalizedSymbol struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	Col       int    `json:"col,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	EndCol    int    `json:"end_col,omitempty"`
	Container string `json:"container,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Snippet   string `json:"snippet,omitempty"`
}

// DiagnosticsForFile synchronizes one file with the appropriate language
// server and returns fresh diagnostics. Repeated calls without a content change
// return the cached result immediately; edits force a wait for the next publish.
func (m *Manager) DiagnosticsForFile(ctx context.Context, path string) (FileDiagnostics, error) {
	return m.diagnosticsForFile(ctx, path, 3*time.Second, 800*time.Millisecond)
}

func (m *Manager) diagnosticsForFile(ctx context.Context, relPath string, coldWait, warmWait time.Duration) (FileDiagnostics, error) {
	absFile, relOut, err := m.resolveFile(relPath)
	if err != nil {
		return FileDiagnostics{}, err
	}
	lang := detectLanguage(absFile)
	if lang == "" {
		return FileDiagnostics{}, fmt.Errorf("cannot detect language for %q; specify language explicitly", relPath)
	}
	projectRoot := m.detectProjectRoot(absFile)
	relRoot, err := filepath.Rel(m.root, projectRoot)
	if err != nil || relRoot == "" {
		relRoot = "."
	}
	c, err := m.clientFor(ctx, lang, projectRoot, relRoot)
	if err != nil {
		return FileDiagnostics{}, err
	}
	sync, err := c.syncDocument(absFile)
	if err != nil {
		return FileDiagnostics{}, err
	}
	if relOut == "" {
		relOut = relPath
	}
	wait := warmWait
	if sync.Since == 0 {
		wait = coldWait
	}
	diags, timedOut := c.diagnosticsAfter(ctx, sync, wait)
	return FileDiagnostics{
		Path:        relOut,
		URI:         sync.URI,
		Language:    lang,
		Diagnostics: diags,
		TimedOut:    timedOut,
		Indexing:    c.isIndexing(),
	}, nil
}

// Snapshot returns installed language servers plus every active per-root client.
// Multiple clients for one language are reported separately so nested project
// roots cannot mask each other.
func (m *Manager) Snapshot() []ServerStatus {
	installed := make(map[string]ServerStatus)
	for _, spec := range defaultSpecs {
		if prev, ok := installed[spec.Language]; ok && prev.Available {
			continue
		}
		path, err := exec.LookPath(spec.Binary)
		avail := err == nil && probeLSPBinary(path)
		installed[spec.Language] = ServerStatus{
			Language:  spec.Language,
			Binary:    spec.Binary,
			Path:      path,
			Available: avail,
		}
	}
	m.mu.Lock()
	running := make([]ServerStatus, 0, len(m.clients))
	active := make(map[string]bool, len(m.clients))
	for _, c := range m.clients {
		c.mu.Lock()
		closed := c.closed
		docs := len(c.docs)
		c.mu.Unlock()
		if closed {
			continue
		}
		var startedAt *time.Time
		if !c.startedAt.IsZero() {
			t := c.startedAt
			startedAt = &t
		}
		st := ServerStatus{
			Language:  c.spec.Language,
			Binary:    c.spec.Binary,
			Available: true,
			Running:   true,
			Root:      c.relRoot,
			StartedAt: startedAt,
			OpenDocs:  docs,
		}
		if base, ok := installed[c.spec.Language]; ok {
			st.Path = base.Path
		}
		running = append(running, st)
		active[c.spec.Language] = true
	}
	m.mu.Unlock()

	out := append(make([]ServerStatus, 0, len(running)+len(installed)), running...)
	for language, st := range installed {
		if !active[language] {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Language != out[j].Language {
			return out[i].Language < out[j].Language
		}
		return out[i].Root < out[j].Root
	})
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
	cancel := m.lifeCancel
	targets := make([]*client, 0, len(m.clients))
	for _, c := range m.clients {
		targets = append(targets, c)
	}
	m.clients = make(map[string]*client)
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, c := range targets {
		c.close()
	}
	return nil
}

func (m *Manager) query(ctx context.Context, action string, args map[string]any) (any, error) {
	relPath := strings.TrimSpace(argutil.Str(args, "path", ""))
	lang := strings.ToLower(strings.TrimSpace(argutil.Str(args, "language", "")))
	serverCmd := strings.TrimSpace(argutil.Str(args, "server_cmd", ""))
	limit := argutil.Int(args, "limit", defaultLSPResultLimit, 1, 10000)
	if action == "symbols" && relPath == "" {
		query := argutil.Str(args, "query", "")
		if lang == "" && serverCmd == "" {
			return nil, errors.New("path, language, or server_cmd is required for symbols")
		}
		if lang == "" {
			lang = "custom"
		}
		rootDir, relRoot, err := m.resolveDir(argutil.Str(args, "root", "."))
		if err != nil {
			return nil, err
		}
		c, err := m.clientForCmd(ctx, lang, serverCmd, rootDir, relRoot)
		if err != nil {
			return nil, err
		}
		var raw json.RawMessage
		if err := c.call(ctx, "workspace/symbol", map[string]any{"query": query}, &raw); err != nil {
			return nil, err
		}
		syms, total, truncated := m.normalizeSymbols(raw, "", "", limit)
		out := map[string]any{"ok": true, "language": c.spec.Language, "symbols": syms, "total": total}
		if truncated {
			out["truncated"] = true
		}
		return out, nil
	}

	absFile, relOut, err := m.resolveFile(relPath)
	if err != nil {
		return nil, err
	}
	if relOut == "" {
		relOut = filepath.ToSlash(relPath)
	} else {
		relOut = filepath.ToSlash(relOut)
	}
	if lang == "" {
		lang = detectLanguage(absFile)
	}
	if lang == "" && serverCmd != "" {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(absFile)), ".")
		if ext != "" {
			lang = ext
		} else {
			lang = "custom"
		}
	}
	if lang == "" {
		return nil, fmt.Errorf("cannot detect language for %q; specify language or server_cmd explicitly", relPath)
	}
	projectRoot := m.detectProjectRoot(absFile)
	relRoot, _ := filepath.Rel(m.root, projectRoot)
	if relRoot == "" {
		relRoot = "."
	}
	c, err := m.clientForCmd(ctx, lang, serverCmd, projectRoot, relRoot)
	if err != nil {
		return nil, err
	}
	sync, err := c.syncDocument(absFile)
	if err != nil {
		return nil, err
	}
	uri := sync.URI

	line := argutil.Int(args, "line", 1, 1, 1<<24) - 1 // 1-indexed input -> 0-indexed LSP
	char := argutil.Int(args, "character", 1, 1, 1<<16) - 1
	pos := map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     map[string]any{"line": line, "character": char},
	}

	switch action {
	case "definition":
		var raw json.RawMessage
		if err := c.call(ctx, "textDocument/definition", pos, &raw); err != nil {
			return nil, err
		}
		locs, total, truncated := m.normalizeLocations(raw, limit)
		out := map[string]any{"ok": true, "language": c.spec.Language, "result": locs, "total": total}
		if truncated {
			out["truncated"] = true
		}
		return out, nil
	case "references":
		pos["context"] = map[string]any{"includeDeclaration": true}
		var raw json.RawMessage
		if err := c.call(ctx, "textDocument/references", pos, &raw); err != nil {
			return nil, err
		}
		locs, total, truncated := m.normalizeLocations(raw, limit)
		out := map[string]any{"ok": true, "language": c.spec.Language, "result": locs, "total": total}
		if truncated {
			out["truncated"] = true
		}
		return out, nil
	case "hover":
		var res any
		if err := c.call(ctx, "textDocument/hover", pos, &res); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "language": c.spec.Language, "result": res}, nil
	case "symbols":
		var raw json.RawMessage
		if err := c.call(ctx, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": uri}}, &raw); err != nil {
			return nil, err
		}
		syms, total, truncated := m.normalizeSymbols(raw, relOut, absFile, limit)
		out := map[string]any{"ok": true, "language": c.spec.Language, "symbols": syms, "total": total}
		if truncated {
			out["truncated"] = true
		}
		return out, nil
	case "diagnostics":
		wait := 1500 * time.Millisecond
		if sync.Since == 0 {
			wait = 5 * time.Second
		}
		diags, timedOut := c.diagnosticsAfter(ctx, sync, wait)
		res := map[string]any{"ok": true, "language": c.spec.Language, "uri": uri, "diagnostics": diags}
		if timedOut {
			res["timed_out"] = true
		}
		if c.isIndexing() {
			res["indexing"] = true
		}
		return res, nil
	case "rename":
		newName := strings.TrimSpace(argutil.Str(args, "new_name", ""))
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
		m.mu.Lock()
		isHost := m.hostMode != nil && m.hostMode()
		m.mu.Unlock()
		if !isHost {
			confined, err := safefs.ResolveConfined(m.root, absFile)
			if err != nil {
				return nil, fmt.Errorf("format rejected for %s: %w", absFile, err)
			}
			absFile = confined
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
	m.mu.Lock()
	isHost := m.hostMode != nil && m.hostMode()
	m.mu.Unlock()

	type resolvedEdit struct {
		abs   string
		edits []lspTextEdit
	}
	var plans []resolvedEdit
	var snapshotPaths []string
	for u, edits := range byURI {
		parsed, err := url.Parse(u)
		if err != nil || parsed.Scheme != "file" {
			return nil, fmt.Errorf("unsupported edit URI %q", u)
		}
		target := filepath.Clean(parsed.Path)
		if !isHost {
			rel, err := filepath.Rel(m.root, target)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("workspace edit escapes workspace: %s", u)
			}
			target = rel
		}
		resolved, err := hostpath.Resolve(m.root, target, isHost)
		if err != nil {
			return nil, fmt.Errorf("workspace edit rejected for %s: %w", u, err)
		}
		plans = append(plans, resolvedEdit{abs: resolved, edits: edits})
		snapshotPaths = append(snapshotPaths, resolved)
	}
	backups := safefs.NewBackupSet()
	if err := backups.Snapshot(snapshotPaths...); err != nil {
		return nil, fmt.Errorf("workspace edit snapshot failed: %w", err)
	}
	var changed []string
	for _, p := range plans {
		if err := applyFileTextEdits(p.abs, p.edits); err != nil {
			if rbErr := backups.Restore(); rbErr != nil {
				return nil, fmt.Errorf("workspace edit failed (%w); rollback failed: %w", err, rbErr)
			}
			return nil, err
		}
		if isHost {
			changed = append(changed, p.abs)
		} else {
			rel, err := filepath.Rel(m.root, p.abs)
			if err != nil {
				rel = p.abs
			}
			changed = append(changed, rel)
		}
	}
	sort.Strings(changed)
	return changed, nil
}

func utf16ColToByteOffset(line string, utf16Col int) int {
	if utf16Col <= 0 {
		return 0
	}
	units := 0
	for i, r := range line {
		if units >= utf16Col {
			return i
		}
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return len(line)
}

const maxLSPFileBytes int64 = 16 << 20

func applyFileTextEdits(absPath string, edits []lspTextEdit) error {
	info, err := os.Lstat(absPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to edit non-regular file %q", absPath)
	}
	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	stamp, err := safefs.StampFile(absPath, maxLSPFileBytes)
	if err != nil {
		return err
	}
	raw, err := safefs.ReadFileNoFollow(absPath, maxLSPFileBytes)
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
		lineStart := starts[p.Line]
		lineEnd := len(text)
		if p.Line+1 < len(starts) {
			lineEnd = starts[p.Line+1] - 1
		}
		return lineStart + utf16ColToByteOffset(text[lineStart:lineEnd], p.Character)
	}
	// Sort edits in reverse document order so offsets remain valid.
	sorted := append([]lspTextEdit(nil), edits...)
	sort.SliceStable(sorted, func(i, j int) bool {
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
	return safefs.WriteFileAtomicCAS(absPath, []byte(text), perm, &stamp)
}

func (m *Manager) resolveFile(rel string) (string, string, error) {
	if strings.TrimSpace(rel) == "" {
		return "", "", errors.New("path is required")
	}
	m.mu.Lock()
	isHost := m.hostMode != nil && m.hostMode()
	m.mu.Unlock()
	resolved, err := hostpath.Resolve(m.root, rel, isHost)
	if err != nil {
		return "", "", err
	}
	if _, err := os.Stat(resolved); err != nil {
		return "", "", err
	}
	if isHost {
		return resolved, resolved, nil
	}
	relOut, err := filepath.Rel(m.root, resolved)
	if err != nil || relOut == "" {
		relOut = "."
	}
	return resolved, relOut, nil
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
	return m.clientForCmd(ctx, language, "", projectRoot, relRoot)
}

func (m *Manager) resolveCustomSpec(language, serverCmd string) (serverSpec, string, error) {
	if strings.ContainsAny(serverCmd, "\x00\r\n") {
		return serverSpec{}, "", errors.New("server_cmd contains invalid control characters")
	}
	fields := strings.Fields(serverCmd)
	if len(fields) == 0 {
		return serverSpec{}, "", errors.New("server_cmd must be non-empty")
	}
	bin := fields[0]
	args := fields[1:]

	m.mu.Lock()
	configured := m.allowedServerCmds
	m.mu.Unlock()

	explicitlyAllowed := false
	if len(configured) > 0 {
		if strings.ContainsAny(bin, `/\`) {
			cleaned := filepath.Clean(bin)
			if configured[cleaned] {
				explicitlyAllowed = true
			} else if resolved, err := filepath.EvalSymlinks(cleaned); err == nil && configured[filepath.Clean(resolved)] {
				explicitlyAllowed = true
			}
		} else if configured[bin] {
			explicitlyAllowed = true
		}
	}

	if !explicitlyAllowed {
		if strings.ContainsAny(bin, `/\`) || filepath.Base(bin) != bin {
			return serverSpec{}, "", fmt.Errorf("server_cmd binary %q is not allowed: path-based executables require an explicit configured override", bin)
		}
		if !allowedLSPBinaries[bin] {
			return serverSpec{}, "", fmt.Errorf("server_cmd binary %q is not an allowlisted language server", bin)
		}
		if bin == "ruff" && (len(args) == 0 || args[0] != "server") {
			return serverSpec{}, "", errors.New("server_cmd \"ruff\" requires the \"server\" subcommand")
		}
	}

	binPath, err := exec.LookPath(bin)
	if err != nil {
		return serverSpec{}, "", fmt.Errorf("language server binary %q not found in PATH: %w", bin, err)
	}
	if !explicitlyAllowed {
		absBin, absErr := filepath.Abs(binPath)
		if absErr == nil {
			if resolvedBin, evalErr := filepath.EvalSymlinks(absBin); evalErr == nil {
				absBin = resolvedBin
			}
			if rel, relErr := filepath.Rel(m.root, absBin); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return serverSpec{}, "", fmt.Errorf("server_cmd binary %q resolved inside workspace (%s) without an explicit configured override", bin, rel)
			}
		}
	}
	return serverSpec{
		Language: language,
		Binary:   bin,
		Args:     args,
	}, binPath, nil
}

func (m *Manager) clientForCmd(ctx context.Context, language, serverCmd, projectRoot, relRoot string) (*client, error) {
	key := language + ":" + projectRoot
	if serverCmd != "" {
		key = language + ":" + serverCmd + ":" + projectRoot
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("lsp manager is closed")
	}
	execGuard := m.execGuard
	procCtx := m.lifeCtx
	if procCtx == nil {
		procCtx = context.Background()
	}
	if c, ok := m.clients[key]; ok {
		if !c.isClosed() {
			m.mu.Unlock()
			return c, nil
		}
		delete(m.clients, key)
	}
	m.mu.Unlock()

	var (
		spec    serverSpec
		binPath string
		err     error
	)
	if serverCmd != "" {
		spec, binPath, err = m.resolveCustomSpec(language, serverCmd)
	} else {
		spec, binPath, err = resolveSpec(language)
	}
	if err != nil {
		return nil, err
	}
	if execGuard != nil {
		if err := execGuard(binPath, spec.Args); err != nil {
			return nil, fmt.Errorf("language server execution blocked by policy: %w", err)
		}
	}
	onExit := func(dead *client) {
		m.mu.Lock()
		if cur, ok := m.clients[key]; ok && cur == dead {
			delete(m.clients, key)
		}
		m.mu.Unlock()
	}
	c, err := startClientWithExit(procCtx, ctx, spec, binPath, projectRoot, relRoot, onExit)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		c.close()
		return nil, errors.New("lsp manager is closed")
	}
	if existing, ok := m.clients[key]; ok && !existing.isClosed() {
		m.mu.Unlock()
		c.close()
		return existing, nil
	}
	if c.isClosed() {
		m.mu.Unlock()
		if tail := c.stderrTail(); tail != "" {
			return nil, fmt.Errorf("language server %s exited during startup (stderr: %s)", spec.Binary, tail)
		}
		return nil, fmt.Errorf("language server %s exited during startup", spec.Binary)
	}
	m.clients[key] = c
	m.mu.Unlock()
	return c, nil
}

const maxStderrRingBytes = 4 << 10

type stderrRing struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newStderrRing(max int) *stderrRing {
	return &stderrRing{max: max}
}

func (r *stderrRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.max <= 0 {
		return len(p), nil
	}
	if len(p) >= r.max {
		r.buf = append(r.buf[:0], p[len(p)-r.max:]...)
		return len(p), nil
	}
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		excess := len(r.buf) - r.max
		copy(r.buf, r.buf[excess:])
		r.buf = r.buf[:r.max]
	}
	return len(p), nil
}

func (r *stderrRing) Tail() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(string(r.buf))
}

type client struct {
	spec      serverSpec
	root      string
	relRoot   string
	startedAt time.Time
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stderr    *stderrRing
	writeMu   sync.Mutex
	syncMu    sync.Mutex
	onExit    func(*client)

	nextID   atomic.Int64
	mu       sync.Mutex
	pend     map[int64]chan rpcResponse
	docs     map[string]int
	docHash  map[string]uint64
	diags      map[string][]any
	diagSeq    map[string]uint64
	diagCh     chan struct{}
	diagClosed bool
	progress   map[string]bool
	closed     bool
	readDone   chan struct{}
	waitOnce   sync.Once
}

func (c *client) isIndexing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.progress) > 0
}

func (c *client) stderrTail() string {
	if c == nil {
		return ""
	}
	return c.stderr.Tail()
}

func (c *client) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *client) reap() {
	c.waitOnce.Do(func() {
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Wait()
		}
	})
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
	return startClientWithExit(ctx, ctx, spec, binPath, root, relRoot, nil)
}

func startClientWithExit(procCtx, initCtx context.Context, spec serverSpec, binPath, root, relRoot string, onExit func(*client)) (*client, error) {
	if procCtx == nil {
		procCtx = context.Background()
	}
	if initCtx == nil {
		initCtx = procCtx
	}
	cmd := exec.CommandContext(procCtx, binPath, spec.Args...)
	cmd.Dir = root
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stdout = stdoutW
	stderrBuf := newStderrRing(maxStderrRingBytes)
	cmd.Stderr = stderrBuf
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdoutW.Close()
		_ = stdoutR.Close()
		if tail := stderrBuf.Tail(); tail != "" {
			return nil, fmt.Errorf("start %s: %w (stderr: %s)", spec.Binary, err, tail)
		}
		return nil, fmt.Errorf("start %s: %w", spec.Binary, err)
	}
	_ = stdoutW.Close()
	c := &client{
		spec:      spec,
		root:      root,
		relRoot:   relRoot,
		startedAt: time.Now().UTC(),
		cmd:       cmd,
		stdin:     stdin,
		stderr:    stderrBuf,
		onExit:    onExit,
		pend:      make(map[int64]chan rpcResponse),
		docs:      make(map[string]int),
		docHash:   make(map[string]uint64),
		diags:     make(map[string][]any),
		diagSeq:   make(map[string]uint64),
		diagCh:    make(chan struct{}),
		progress:  make(map[string]bool),
		readDone:  make(chan struct{}),
	}
	go c.readLoop(stdoutR)

	initRPC, cancel := context.WithTimeout(initCtx, 10*time.Second)
	defer cancel()
	var initRes any
	if err := c.call(initRPC, "initialize", map[string]any{
		"processId": os.Getpid(),
		"rootUri":   fileURI(root),
		"capabilities": map[string]any{
			"window": map[string]any{
				"workDoneProgress": true,
			},
			"textDocument": map[string]any{
				"publishDiagnostics": map[string]any{},
			},
		},
	}, &initRes); err != nil {
		c.close()
		if tail := c.stderrTail(); tail != "" {
			return nil, fmt.Errorf("initialize %s: %w (stderr: %s)", spec.Binary, err, tail)
		}
		return nil, fmt.Errorf("initialize %s: %w", spec.Binary, err)
	}
	_ = c.notify("initialized", map[string]any{})
	return c, nil
}

func (c *client) readLoop(r io.ReadCloser) {
	defer func() {
		_ = r.Close()
		c.failAll()
		close(c.readDone)
		c.reap()
		if c.onExit != nil {
			c.onExit(c)
		}
	}()
	br := bufio.NewReader(r)
	for {
		length := 0
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				val := strings.TrimSpace(line[len("content-length:"):])
				if n, convErr := strconv.Atoi(val); convErr == nil {
					length = n
				}
			}
		}
		if length <= 0 {
			continue
		}
		if length > 32<<20 {
			if _, err := io.CopyN(io.Discard, br, int64(length)); err != nil {
				return
			}
			continue
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(br, body); err != nil {
			return
		}
		var env struct {
			ID     json.RawMessage `json:"id,omitempty"`
			Method string          `json:"method,omitempty"`
			Params json.RawMessage `json:"params,omitempty"`
			Result json.RawMessage `json:"result,omitempty"`
			Error  *rpcError       `json:"error,omitempty"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			continue
		}
		hasID := len(env.ID) > 0 && string(env.ID) != "null"
		if hasID && env.Method == "" {
			var id int64
			if json.Unmarshal(env.ID, &id) == nil {
				c.mu.Lock()
				ch, ok := c.pend[id]
				delete(c.pend, id)
				c.mu.Unlock()
				if ok {
					ch <- rpcResponse{Result: env.Result, Error: env.Error}
				}
			}
			continue
		}
		if hasID && env.Method != "" {
			c.handleServerRequest(env.ID, env.Method, env.Params)
			continue
		}
		switch env.Method {
		case "textDocument/publishDiagnostics":
			var p struct {
				URI         string `json:"uri"`
				Diagnostics []any  `json:"diagnostics"`
			}
			if json.Unmarshal(env.Params, &p) == nil && p.URI != "" {
				c.mu.Lock()
				c.diags[p.URI] = p.Diagnostics
				c.diagSeq[p.URI]++
				var ch chan struct{}
				if !c.diagClosed {
					ch = c.diagCh
					c.diagCh = make(chan struct{})
				}
				c.mu.Unlock()
				if ch != nil {
					close(ch)
				}
			}
		case "$/progress":
			var p struct {
				Token json.RawMessage `json:"token"`
				Value struct {
					Kind string `json:"kind"`
				} `json:"value"`
			}
			if json.Unmarshal(env.Params, &p) == nil && len(p.Token) > 0 {
				tok := strings.TrimSpace(string(p.Token))
				c.mu.Lock()
				switch p.Value.Kind {
				case "begin":
					c.progress[tok] = true
				case "end":
					delete(c.progress, tok)
				}
				c.mu.Unlock()
			}
		}
	}
}

func (c *client) handleServerRequest(rawID json.RawMessage, method string, params json.RawMessage) {
	idCopy := append(json.RawMessage(nil), rawID...)
	var result any
	switch method {
	case "window/workDoneProgress/create":
		result = nil
	case "workspace/configuration":
		var p struct {
			Items []json.RawMessage `json:"items"`
		}
		if json.Unmarshal(params, &p) == nil {
			result = make([]any, len(p.Items))
		} else {
			result = []any{}
		}
	default:
		result = nil
	}
	go func() {
		_ = c.send(map[string]any{
			"jsonrpc": "2.0",
			"id":      idCopy,
			"result":  result,
		})
	}()
}

func (c *client) failAll() {
	msg := "language server exited"
	if tail := c.stderrTail(); tail != "" {
		msg += ": " + tail
	}
	c.mu.Lock()
	c.closed = true
	for id, ch := range c.pend {
		ch <- rpcResponse{Error: &rpcError{Code: -32000, Message: msg}}
		delete(c.pend, id)
	}
	var diagCh chan struct{}
	if !c.diagClosed && c.diagCh != nil {
		c.diagClosed = true
		diagCh = c.diagCh
	}
	c.mu.Unlock()
	if diagCh != nil {
		close(diagCh)
	}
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
		if tail := c.stderrTail(); tail != "" {
			return fmt.Errorf("language server is closed (stderr: %s)", tail)
		}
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

// docSync describes the document state sent to a language server.
type docSync struct {
	URI     string
	Changed bool
	Since   uint64
}

func (c *client) syncDocument(absPath string) (docSync, error) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	data, err := safefs.ReadFileNoFollow(absPath, maxLSPFileBytes)
	if err != nil {
		return docSync{}, err
	}
	uri := fileURI(absPath)
	h := fnv.New64a()
	_, _ = h.Write(data)
	digest := h.Sum64()

	c.mu.Lock()
	prevVer := c.docs[uri]
	if prevVer > 0 && c.docHash[uri] == digest {
		c.mu.Unlock()
		return docSync{URI: uri}, nil
	}
	ver := prevVer + 1
	c.docs[uri] = ver
	c.docHash[uri] = digest
	since := c.diagSeq[uri]
	delete(c.diags, uri)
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
	if err != nil {
		return docSync{}, err
	}
	return docSync{URI: uri, Changed: true, Since: since}, nil
}

func (c *client) diagnosticsAfter(ctx context.Context, sync docSync, wait time.Duration) ([]any, bool) {
	if !sync.Changed {
		c.mu.Lock()
		d, ok := c.diags[sync.URI]
		c.mu.Unlock()
		if ok {
			if d == nil {
				return []any{}, false
			}
			return d, false
		}
		return c.waitDiagnostics(ctx, sync.URI, 0, wait)
	}
	return c.waitDiagnostics(ctx, sync.URI, sync.Since, wait)
}

func (c *client) waitDiagnostics(ctx context.Context, uri string, since uint64, wait time.Duration) ([]any, bool) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		c.mu.Lock()
		d, ok := c.diags[uri]
		seq := c.diagSeq[uri]
		ch := c.diagCh
		closed := c.closed
		c.mu.Unlock()
		if ok && seq > since {
			if d == nil {
				return []any{}, false
			}
			return d, false
		}
		if closed {
			return []any{}, true
		}
		select {
		case <-ch:
		case <-timer.C:
			return []any{}, true
		case <-ctx.Done():
			return []any{}, true
		}
	}
}

func (c *client) close() {
	c.mu.Lock()
	already := c.closed
	c.closed = true
	c.mu.Unlock()
	if !already {
		_ = c.stdin.Close()
		if c.cmd != nil && c.cmd.Process != nil {
			pid := c.cmd.Process.Pid
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				_ = c.cmd.Process.Kill()
			}
		}
	}
	c.failAll()
	if c.readDone != nil {
		<-c.readDone
	}
	c.reap()
}

func fileURI(abs string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	return u.String()
}

func (m *Manager) uriToRelPath(rawURI string) (string, string) {
	rawURI = strings.TrimSpace(rawURI)
	if rawURI == "" {
		return "", ""
	}
	parsed, err := url.Parse(rawURI)
	if err != nil || parsed.Scheme != "file" {
		return rawURI, ""
	}
	if parsed.Host != "" && parsed.Host != "localhost" {
		return rawURI, ""
	}
	abs := filepath.Clean(parsed.Path)
	confined, err := safefs.ResolveConfined(m.root, abs, ".wt")
	if err != nil {
		// Unconfined or protected path (.harness, .git, .wt, or symlink escape):
		// never return a readable absPath for snippet extraction.
		if rel, relErr := filepath.Rel(m.root, abs); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel), ""
		}
		return filepath.ToSlash(abs), ""
	}
	rel, err := filepath.Rel(m.root, confined)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel), confined
	}
	return filepath.ToSlash(confined), ""
}

type snippetReader struct {
	root  string
	lines map[string][]string
}

func newSnippetReader(root string) *snippetReader {
	return &snippetReader{
		root:  root,
		lines: make(map[string][]string),
	}
}

func (sr *snippetReader) lineAt(absPath string, line1 int) string {
	if absPath == "" || line1 <= 0 || strings.TrimSpace(sr.root) == "" {
		return ""
	}
	confined, err := safefs.ResolveConfined(sr.root, absPath, ".wt")
	if err != nil {
		return ""
	}
	ls, cached := sr.lines[confined]
	if !cached {
		raw, err := os.ReadFile(confined)
		if err != nil {
			sr.lines[confined] = nil
			return ""
		}
		ls = strings.Split(string(raw), "\n")
		sr.lines[confined] = ls
	}
	if line1 > len(ls) {
		return ""
	}
	s := strings.TrimSpace(ls[line1-1])
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func lspSymbolKindName(kind int) string {
	switch kind {
	case 1:
		return "file"
	case 2:
		return "module"
	case 3:
		return "namespace"
	case 4:
		return "package"
	case 5:
		return "class"
	case 6:
		return "method"
	case 7:
		return "property"
	case 8:
		return "field"
	case 9:
		return "constructor"
	case 10:
		return "enum"
	case 11:
		return "interface"
	case 12:
		return "function"
	case 13:
		return "variable"
	case 14:
		return "constant"
	case 15:
		return "string"
	case 16:
		return "number"
	case 17:
		return "boolean"
	case 18:
		return "array"
	case 19:
		return "object"
	case 20:
		return "key"
	case 21:
		return "null"
	case 22:
		return "enum_member"
	case 23:
		return "struct"
	case 24:
		return "event"
	case 25:
		return "operator"
	case 26:
		return "type_parameter"
	default:
		return "unknown"
	}
}

type rawLSPLocation struct {
	URI                  string    `json:"uri"`
	Range                *lspRange `json:"range"`
	TargetURI            string    `json:"targetUri"`
	TargetRange          *lspRange `json:"targetRange"`
	TargetSelectionRange *lspRange `json:"targetSelectionRange"`
}

func (m *Manager) normalizeLocations(raw json.RawMessage, limit int) ([]NormalizedLocation, int, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return []NormalizedLocation{}, 0, false
	}
	var items []rawLSPLocation
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal(raw, &items); err != nil {
			return []NormalizedLocation{}, 0, false
		}
	} else {
		var single rawLSPLocation
		if err := json.Unmarshal(raw, &single); err != nil {
			return []NormalizedLocation{}, 0, false
		}
		items = []rawLSPLocation{single}
	}

	type pendingLoc struct {
		loc     NormalizedLocation
		absPath string
	}
	all := make([]pendingLoc, 0, len(items))
	for _, it := range items {
		uri := it.URI
		rng := it.Range
		if uri == "" && it.TargetURI != "" {
			uri = it.TargetURI
			if it.TargetSelectionRange != nil {
				rng = it.TargetSelectionRange
			} else {
				rng = it.TargetRange
			}
		}
		if uri == "" && rng == nil {
			continue
		}
		rel, abs := m.uriToRelPath(uri)
		loc := NormalizedLocation{Path: rel}
		if rng != nil {
			loc.Line = rng.Start.Line + 1
			loc.Col = rng.Start.Character + 1
			loc.EndLine = rng.End.Line + 1
			loc.EndCol = rng.End.Character + 1
		}
		all = append(all, pendingLoc{loc: loc, absPath: abs})
	}

	total := len(all)
	truncated := false
	if limit > 0 && len(all) > limit {
		all = all[:limit]
		truncated = true
	}
	sr := newSnippetReader(m.root)
	out := make([]NormalizedLocation, len(all))
	for i, item := range all {
		item.loc.Snippet = sr.lineAt(item.absPath, item.loc.Line)
		out[i] = item.loc
	}
	return out, total, truncated
}

type rawLSPSymbol struct {
	Name           string          `json:"name"`
	Detail         string          `json:"detail"`
	Kind           int             `json:"kind"`
	ContainerName  string          `json:"containerName"`
	Range          *lspRange       `json:"range"`
	SelectionRange *lspRange       `json:"selectionRange"`
	Location       *rawLSPLocation `json:"location"`
	Children       []rawLSPSymbol  `json:"children"`
}

func (m *Manager) normalizeSymbols(raw json.RawMessage, defaultRelPath, defaultAbsPath string, limit int) ([]NormalizedSymbol, int, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return []NormalizedSymbol{}, 0, false
	}
	var items []rawLSPSymbol
	if err := json.Unmarshal(raw, &items); err != nil {
		return []NormalizedSymbol{}, 0, false
	}

	type pendingSym struct {
		sym     NormalizedSymbol
		absPath string
	}
	all := make([]pendingSym, 0, len(items))
	var walk func(list []rawLSPSymbol, parentContainer string)
	walk = func(list []rawLSPSymbol, parentContainer string) {
		for _, it := range list {
			relPath := defaultRelPath
			absPath := defaultAbsPath
			var startRng, endRng *lspRange
			if it.Location != nil {
				if it.Location.URI != "" {
					relPath, absPath = m.uriToRelPath(it.Location.URI)
				}
				startRng = it.Location.Range
				endRng = it.Location.Range
			} else {
				if it.SelectionRange != nil {
					startRng = it.SelectionRange
				} else {
					startRng = it.Range
				}
				if it.Range != nil {
					endRng = it.Range
				} else {
					endRng = it.SelectionRange
				}
			}
			container := it.ContainerName
			if container == "" {
				container = parentContainer
			}
			sym := NormalizedSymbol{
				Name:      it.Name,
				Kind:      lspSymbolKindName(it.Kind),
				Path:      relPath,
				Container: container,
				Detail:    it.Detail,
			}
			if startRng != nil {
				sym.Line = startRng.Start.Line + 1
				sym.Col = startRng.Start.Character + 1
			}
			if endRng != nil {
				sym.EndLine = endRng.End.Line + 1
				sym.EndCol = endRng.End.Character + 1
			}
			all = append(all, pendingSym{sym: sym, absPath: absPath})
			if len(it.Children) > 0 {
				walk(it.Children, it.Name)
			}
		}
	}
	walk(items, "")

	total := len(all)
	truncated := false
	if limit > 0 && len(all) > limit {
		all = all[:limit]
		truncated = true
	}
	sr := newSnippetReader(m.root)
	out := make([]NormalizedSymbol, len(all))
	for i, item := range all {
		item.sym.Snippet = sr.lineAt(item.absPath, item.sym.Line)
		out[i] = item.sym
	}
	return out, total, truncated
}

var lspProbeCache sync.Map

func probeLSPBinary(path string) bool {
	if path == "" {
		return false
	}
	if cached, ok := lspProbeCache.Load(path); ok {
		return cached.(bool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	out, err := cmd.CombinedOutput()
	ok := err == nil
	if !ok {
		lower := strings.ToLower(string(out))
		if !strings.Contains(lower, "unknown binary") && !strings.Contains(lower, "not installed") && !strings.Contains(lower, "rustup component add") && len(out) > 0 {
			ok = true
		}
	}
	lspProbeCache.Store(path, ok)
	return ok
}
