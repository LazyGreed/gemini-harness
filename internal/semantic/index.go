package semantic

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	defaultMaxFileBytes = 2 << 20 // 2 MiB
	stateSchemaVersion  = 1
)

var defaultExcludedDirs = map[string]bool{
	".git":         true,
	".harness":     true,
	".wt":          true,
	"node_modules": true,
	"vendor":       true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	"dist":         true,
	"build":        true,
}

type persistedState struct {
	Version    int                  `json:"version"`
	ModulePath string               `json:"module_path,omitempty"`
	Files      map[string]*FileNode `json:"files"`
}

// Index maintains an incremental semantic index of a repository.
type Index struct {
	root         string
	statePath    string
	excludedDirs map[string]bool
	maxFileBytes int64

	mu         sync.RWMutex
	modulePath string
	files      map[string]*FileNode
	graph      *graphIndex
}

// NewIndex creates a semantic Index rooted at opts.Root.
// If opts.StatePath is set and already exists on disk, its persisted state is loaded.
func NewIndex(opts IndexOptions) (*Index, error) {
	if strings.TrimSpace(opts.Root) == "" {
		return nil, fmt.Errorf("semantic index: root directory is required")
	}
	absRoot, err := filepath.Abs(filepath.Clean(opts.Root))
	if err != nil {
		return nil, fmt.Errorf("semantic index: resolve root: %w", err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("semantic index: stat root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("semantic index: root %q is not a directory", absRoot)
	}

	excluded := make(map[string]bool, len(defaultExcludedDirs)+len(opts.ExcludeDirs))
	for k, v := range defaultExcludedDirs {
		excluded[k] = v
	}
	for _, d := range opts.ExcludeDirs {
		if trimmed := strings.TrimSpace(d); trimmed != "" {
			excluded[trimmed] = true
		}
	}

	maxBytes := opts.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxFileBytes
	}

	idx := &Index{
		root:         absRoot,
		statePath:    strings.TrimSpace(opts.StatePath),
		excludedDirs: excluded,
		maxFileBytes: maxBytes,
		modulePath:   detectGoModulePath(absRoot),
		files:        make(map[string]*FileNode),
	}
	idx.graph = buildGraphIndex(idx.files, idx.modulePath)

	if idx.statePath != "" {
		if err := idx.loadState(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("semantic index: load state %q: %w", idx.statePath, err)
		}
	}
	return idx, nil
}

// Refresh incrementally scans the repository, re-indexing only changed or new files
// and pruning removed files. If a StatePath was configured, the updated index is persisted atomically.
func (idx *Index) Refresh(ctx context.Context) (IndexStats, error) {
	if err := ctx.Err(); err != nil {
		return IndexStats{}, err
	}
	start := time.Now()

	idx.mu.RLock()
	existing := make(map[string]*FileNode, len(idx.files))
	for k, v := range idx.files {
		existing[k] = v
	}
	idx.mu.RUnlock()

	modPath := detectGoModulePath(idx.root)
	nextFiles := make(map[string]*FileNode, len(existing))
	var stats IndexStats

	walkErr := filepath.WalkDir(idx.root, func(fullPath string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return nil
		}
		if fullPath == idx.root {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if idx.excludedDirs[name] {
				return filepath.SkipDir
			}
			return nil
		}
		// Skip symlinks to avoid escaping the workspace root or infinite loops.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}

		lang, ok := detectLanguage(name)
		if !ok {
			return nil
		}
		relOS, err := filepath.Rel(idx.root, fullPath)
		if err != nil {
			return nil
		}
		rel := filepath.ToSlash(relOS)
		if _, protected := safefs.HasProtectedSegment(relOS); protected {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Size() > idx.maxFileBytes {
			return nil
		}

		modNano := info.ModTime().UnixNano()
		size := info.Size()

		if prev, ok := existing[rel]; ok && prev.ModTimeUnixNano == modNano && prev.Size == size {
			nextFiles[rel] = prev
			stats.SkippedFiles++
			return nil
		}

		data, err := os.ReadFile(fullPath)
		if err != nil {
			return fmt.Errorf("read %s: %w", rel, err)
		}
		sum := sha256.Sum256(data)
		hashHex := hex.EncodeToString(sum[:])

		if prev, ok := existing[rel]; ok && prev.SHA256 == hashHex {
			cloned := cloneFileNode(prev)
			cloned.ModTimeUnixNano = modNano
			cloned.Size = size
			nextFiles[rel] = cloned
			stats.SkippedFiles++
			return nil
		}

		node, err := parseFileNode(rel, lang, modNano, size, hashHex, data)
		if err != nil {
			return err
		}
		nextFiles[rel] = node
		stats.IndexedFiles++
		return nil
	})
	if walkErr != nil {
		return IndexStats{}, fmt.Errorf("semantic index refresh: %w", walkErr)
	}

	for rel := range existing {
		if _, stillPresent := nextFiles[rel]; !stillPresent {
			stats.RemovedFiles++
		}
	}

	graph := buildGraphIndex(nextFiles, modPath)

	for _, node := range nextFiles {
		stats.TotalFiles++
		stats.TotalSymbols += len(node.Symbols)
		stats.TotalReferences += len(node.References)
	}

	idx.mu.Lock()
	idx.modulePath = modPath
	idx.files = nextFiles
	idx.graph = graph
	idx.mu.Unlock()

	if idx.statePath != "" {
		if err := idx.saveState(); err != nil {
			return stats, fmt.Errorf("semantic index save state: %w", err)
		}
	}

	stats.Duration = time.Since(start)
	return stats, nil
}

// Symbols returns symbols matching query (case-insensitive substring/prefix/exact)
// and optional kind filter, ranked deterministically and capped at limit (if limit > 0).
func (idx *Index) Symbols(query string, kind SymbolKind, limit int) []Symbol {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	q := strings.ToLower(strings.TrimSpace(query))
	type scoredSymbol struct {
		sym   Symbol
		score int // 0=exact, 1=prefix, 2=substring, 3=all
	}

	matches := make([]scoredSymbol, 0)
	for _, node := range idx.files {
		for _, sym := range node.Symbols {
			if kind != "" && sym.Kind != kind {
				continue
			}
			if q == "" {
				matches = append(matches, scoredSymbol{sym: sym, score: 3})
				continue
			}
			lowerName := strings.ToLower(sym.Name)
			qualified := lowerName
			if sym.Receiver != "" {
				qualified = strings.ToLower(strings.TrimPrefix(sym.Receiver, "*")) + "." + lowerName
			}
			switch {
			case lowerName == q || qualified == q:
				matches = append(matches, scoredSymbol{sym: sym, score: 0})
			case strings.HasPrefix(lowerName, q) || strings.HasPrefix(qualified, q):
				matches = append(matches, scoredSymbol{sym: sym, score: 1})
			case strings.Contains(lowerName, q) || strings.Contains(qualified, q):
				matches = append(matches, scoredSymbol{sym: sym, score: 2})
			}
		}
	}

	slices.SortFunc(matches, func(a, b scoredSymbol) int {
		if a.score != b.score {
			return a.score - b.score
		}
		if c := strings.Compare(a.sym.File, b.sym.File); c != 0 {
			return c
		}
		if a.sym.Line != b.sym.Line {
			return a.sym.Line - b.sym.Line
		}
		return strings.Compare(a.sym.Name, b.sym.Name)
	})

	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]Symbol, len(matches))
	for i, m := range matches {
		out[i] = m.sym
	}
	return out
}

// References returns deterministic usage sites of symbolName across the indexed repository.
func (idx *Index) References(symbolName string, limit int) []Reference {
	target := strings.TrimSpace(symbolName)
	if target == "" {
		return []Reference{}
	}

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	refs := make([]Reference, 0)
	for _, node := range idx.files {
		for _, ref := range node.References {
			if ref.Symbol == target {
				refs = append(refs, ref)
			}
		}
	}

	slices.SortFunc(refs, func(a, b Reference) int {
		if c := strings.Compare(a.File, b.File); c != 0 {
			return c
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return a.Column - b.Column
	})

	if limit > 0 && len(refs) > limit {
		refs = refs[:limit]
	}
	return refs
}

// Dependencies returns the sorted forward imports/dependencies and reverse dependents
// for a repo-relative file path or Go package path.
func (idx *Index) Dependencies(fileOrPkg string) ([]string, []string) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if idx.graph == nil {
		return nil, nil
	}
	return idx.graph.dependencies(fileOrPkg, idx.files)
}

// AffectedFiles computes the direct and transitive reverse-dependency impact
// of the provided changed repo-relative paths.
func (idx *Index) AffectedFiles(changedPaths []string) AffectedResult {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if idx.graph == nil {
		return AffectedResult{}
	}
	return idx.graph.affectedFiles(changedPaths, idx.files)
}

// Graph returns a defensive copy of the current file-level DependencyGraph.
func (idx *Index) Graph() DependencyGraph {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if idx.graph == nil {
		return DependencyGraph{
			Forward: map[string][]string{},
			Reverse: map[string][]string{},
		}
	}
	return idx.graph.snapshot()
}

// File returns a defensive copy of the indexed FileNode for relPath.
func (idx *Index) File(relPath string) (FileNode, bool) {
	key := normalizeRelPath(relPath)
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	node, ok := idx.files[key]
	if !ok {
		return FileNode{}, false
	}
	return *cloneFileNode(node), true
}

func (idx *Index) saveState() error {
	idx.mu.RLock()
	state := persistedState{
		Version:    stateSchemaVersion,
		ModulePath: idx.modulePath,
		Files:      idx.files,
	}
	data, err := json.Marshal(state)
	idx.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("marshal semantic index: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(idx.statePath), 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	if err := safefs.WriteFileAtomic(idx.statePath, data, 0o600); err != nil {
		return fmt.Errorf("write state atomically: %w", err)
	}
	return nil
}

func (idx *Index) loadState() error {
	data, err := os.ReadFile(idx.statePath)
	if err != nil {
		return err
	}
	var state persistedState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("unmarshal semantic index state: %w", err)
	}
	if state.Version != stateSchemaVersion {
		return fmt.Errorf("unsupported semantic index state version %d", state.Version)
	}
	if state.Files == nil {
		state.Files = make(map[string]*FileNode)
	}
	modPath := state.ModulePath
	if modPath == "" {
		modPath = detectGoModulePath(idx.root)
	}
	idx.mu.Lock()
	idx.modulePath = modPath
	idx.files = state.Files
	idx.graph = buildGraphIndex(idx.files, idx.modulePath)
	idx.mu.Unlock()
	return nil
}

func parseFileNode(rel string, lang Language, modNano, size int64, sha string, src []byte) (*FileNode, error) {
	var ext extractedFile
	var err error
	switch lang {
	case LangGo:
		ext, err = extractGo(rel, src)
		if err != nil {
			return nil, err
		}
	case LangTypeScript, LangJavaScript:
		ext = extractScript(rel, src)
	case LangPython:
		ext = extractPython(rel, src)
	default:
		return nil, fmt.Errorf("unsupported language %q for %s", lang, rel)
	}
	return &FileNode{
		Path:            rel,
		Language:        lang,
		Package:         ext.Package,
		ModTimeUnixNano: modNano,
		Size:            size,
		SHA256:          sha,
		Imports:         ext.Imports,
		Symbols:         ext.Symbols,
		References:      ext.References,
	}, nil
}

func detectLanguage(fileName string) (Language, bool) {
	ext := strings.ToLower(filepath.Ext(fileName))
	switch ext {
	case ".go":
		return LangGo, true
	case ".ts", ".tsx", ".mts", ".cts":
		return LangTypeScript, true
	case ".js", ".jsx", ".mjs", ".cjs":
		return LangJavaScript, true
	case ".py":
		return LangPython, true
	default:
		return "", false
	}
}

func detectGoModulePath(root string) string {
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "module ") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				return strings.Trim(fields[1], `"`)
			}
		}
	}
	return ""
}

func cloneFileNode(n *FileNode) *FileNode {
	if n == nil {
		return nil
	}
	cp := *n
	cp.Imports = slices.Clone(n.Imports)
	cp.Symbols = slices.Clone(n.Symbols)
	cp.References = slices.Clone(n.References)
	return &cp
}
