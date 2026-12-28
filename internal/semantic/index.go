package semantic

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	defaultMaxFileBytes = 2 << 20 // 2 MiB
	stateSchemaVersion  = 1
	defaultSaveDebounce = 2 * time.Second
)

var errEmptyState = errors.New("empty semantic index state")

var defaultExcludedDirs = map[string]bool{
	".git":         true,
	".harness":     true,
	".wt":          true,
	"node_modules": true,
	"vendor":       true,
	"target":       true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	"dist":         true,
	"build":        true,
}

type persistedState struct {
	Version    int                  `json:"version"`
	ModulePath string               `json:"module_path,omitempty"`
	Modules    map[string]string    `json:"modules,omitempty"`
	Files      map[string]*FileNode `json:"files"`
}

// Index maintains an incremental semantic index of a repository.
type Index struct {
	root         string
	statePath    string
	excludedDirs map[string]bool
	maxFileBytes int64
	saveDebounce time.Duration

	mu         sync.RWMutex
	modulePath string
	modules    map[string]string // repo-relative modRoot -> modulePath
	files      map[string]*FileNode
	graph      *graphIndex
	symIdx     *symbolIndex

	refreshMu sync.Mutex // serializes concurrent Refresh/RefreshPaths calls
	writeMu   sync.Mutex // serializes statePath writes
	saveMu    sync.Mutex // guards dirty, saveTimer, closed, logf
	logf      func(format string, args ...any)
	dirty     bool
	saveTimer *time.Timer
	saveWG    sync.WaitGroup
	closed    bool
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

	rootMod := detectGoModulePath(absRoot)
	modules := make(map[string]string)
	if rootMod != "" {
		modules["."] = rootMod
	}

	saveDebounce := opts.SaveDebounce
	if saveDebounce <= 0 {
		saveDebounce = defaultSaveDebounce
	}

	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}

	idx := &Index{
		root:         absRoot,
		statePath:    strings.TrimSpace(opts.StatePath),
		excludedDirs: excluded,
		maxFileBytes: maxBytes,
		saveDebounce: saveDebounce,
		modulePath:   rootMod,
		modules:      modules,
		files:        make(map[string]*FileNode),
		logf:         logf,
	}
	idx.graph = buildGraphIndex(idx.files, idx.modules)
	idx.symIdx = buildSymbolIndex(idx.files)

	if idx.statePath != "" {
		if err := idx.loadState(); err != nil && !errors.Is(err, os.ErrNotExist) {
			var syntaxErr *json.SyntaxError
			var typeErr *json.UnmarshalTypeError
			if errors.Is(err, errEmptyState) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
				if idx.logf != nil {
					idx.logf("semantic index state %q discarded for rebuild: %v", idx.statePath, err)
				}
			} else {
				return nil, fmt.Errorf("semantic index: load state %q: %w", idx.statePath, err)
			}
		}
	}
	return idx, nil
}

func (idx *Index) isExcludedDir(name string) bool {
	return idx.excludedDirs[name] || strings.HasPrefix(name, ".venv")
}

type fileCandidate struct {
	fullPath string
	rel      string
	lang     Language
	modNano  int64
	size     int64
}

type parseResult struct {
	rel     string
	node    *FileNode
	skipped bool
	err     error
}

func semanticWorkers(n int) int {
	if n <= 1 {
		return 1
	}
	workers := min(runtime.NumCPU(), 6)
	if workers < 1 {
		return 1
	}
	return min(workers, n)
}

func (idx *Index) parseCandidate(existing map[string]*FileNode, cand fileCandidate) parseResult {
	data, err := safefs.ReadFileNoFollow(cand.fullPath, idx.maxFileBytes)
	if err != nil {
		return parseResult{rel: cand.rel, err: fmt.Errorf("read %s: %w", cand.rel, err)}
	}
	sum := sha256.Sum256(data)
	hashHex := hex.EncodeToString(sum[:])

	if prev, ok := existing[cand.rel]; ok && prev.SHA256 == hashHex {
		cloned := cloneFileNode(prev)
		cloned.ModTimeUnixNano = cand.modNano
		cloned.Size = cand.size
		return parseResult{rel: cand.rel, node: cloned, skipped: true}
	}

	node, err := parseFileNode(cand.rel, cand.lang, cand.modNano, cand.size, hashHex, data)
	if err != nil {
		return parseResult{rel: cand.rel, err: err}
	}
	return parseResult{rel: cand.rel, node: node}
}

func (idx *Index) parseCandidates(ctx context.Context, existing map[string]*FileNode, toParse []fileCandidate) ([]parseResult, error) {
	results := make([]parseResult, len(toParse))
	if len(toParse) == 0 {
		return results, nil
	}

	workers := semanticWorkers(len(toParse))
	if workers == 1 {
		for i, cand := range toParse {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			res := idx.parseCandidate(existing, cand)
			if res.err != nil {
				return nil, res.err
			}
			results[i] = res
		}
		return results, nil
	}

	parseCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if parseCtx.Err() != nil {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(toParse) {
					return
				}
				res := idx.parseCandidate(existing, toParse[i])
				results[i] = res
				if res.err != nil {
					cancel()
					return
				}
			}
		}()
	}
	wg.Wait()

	for i := range results {
		if results[i].err != nil {
			return nil, results[i].err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// Refresh incrementally scans the repository, re-indexing only changed or new files
// and pruning removed files. If a StatePath was configured, the updated index is persisted atomically.
func (idx *Index) Refresh(ctx context.Context) (IndexStats, error) {
	if err := ctx.Err(); err != nil {
		return IndexStats{}, err
	}
	idx.refreshMu.Lock()
	defer idx.refreshMu.Unlock()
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
	var toParse []fileCandidate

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
			if idx.isExcludedDir(name) {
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

		toParse = append(toParse, fileCandidate{
			fullPath: fullPath,
			rel:      rel,
			lang:     lang,
			modNano:  modNano,
			size:     size,
		})
		return nil
	})
	if walkErr != nil {
		return IndexStats{}, fmt.Errorf("semantic index refresh: %w", walkErr)
	}

	slices.SortFunc(toParse, func(a, b fileCandidate) int {
		return strings.Compare(a.rel, b.rel)
	})
	results, parseErr := idx.parseCandidates(ctx, existing, toParse)
	if parseErr != nil {
		return IndexStats{}, fmt.Errorf("semantic index refresh: %w", parseErr)
	}
	for _, res := range results {
		nextFiles[res.rel] = res.node
		if res.skipped {
			stats.SkippedFiles++
		} else {
			stats.IndexedFiles++
		}
	}

	for rel := range existing {
		if _, stillPresent := nextFiles[rel]; !stillPresent {
			stats.RemovedFiles++
		}
	}

	modules := discoverGoModules(idx.root, nextFiles)
	if modPath != "" && modules["."] == "" {
		modules["."] = modPath
	}
	graph := buildGraphIndex(nextFiles, modules)
	symIdx := buildSymbolIndex(nextFiles)

	for _, node := range nextFiles {
		stats.TotalFiles++
		stats.TotalSymbols += len(node.Symbols)
		stats.TotalReferences += len(node.References)
	}

	idx.mu.Lock()
	idx.modulePath = modPath
	idx.modules = modules
	idx.files = nextFiles
	idx.graph = graph
	idx.symIdx = symIdx
	idx.mu.Unlock()

	if idx.statePath != "" {
		idx.cancelPendingSave()
		if err := idx.saveState(); err != nil {
			return stats, fmt.Errorf("semantic index save state: %w", err)
		}
	}

	stats.Duration = time.Since(start)
	return stats, nil
}

// RefreshPaths incrementally re-indexes only the specified file paths (repo-relative
// or absolute paths within the index root), pruning deleted files and rebuilding the
// dependency graph without scanning the full repository.
func (idx *Index) RefreshPaths(ctx context.Context, paths []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(paths) == 0 {
		return nil
	}
	idx.refreshMu.Lock()
	defer idx.refreshMu.Unlock()

	idx.mu.RLock()
	nextFiles := make(map[string]*FileNode, len(idx.files))
	for k, v := range idx.files {
		nextFiles[k] = v
	}
	idx.mu.RUnlock()

	changed := false
	for _, raw := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		fullPath, err := safefs.ResolveConfined(idx.root, trimmed)
		if err != nil {
			continue
		}
		relOS, err := filepath.Rel(idx.root, fullPath)
		if err != nil || relOS == ".." || strings.HasPrefix(relOS, ".."+string(filepath.Separator)) || relOS == "." {
			continue
		}
		if _, protected := safefs.HasProtectedSegment(relOS); protected {
			continue
		}
		rel := filepath.ToSlash(relOS)
		if idx.hasExcludedSegment(rel) {
			continue
		}

		// If go.mod changed, force module rediscovery and graph rebuild.
		if filepath.Base(fullPath) == "go.mod" {
			changed = true
			continue
		}

		info, statErr := os.Lstat(fullPath)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				if _, existed := nextFiles[rel]; existed {
					delete(nextFiles, rel)
					changed = true
				}
				continue
			}
			return fmt.Errorf("semantic index refresh path %s: %w", rel, statErr)
		}
		if info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Size() > idx.maxFileBytes {
			if _, existed := nextFiles[rel]; existed {
				delete(nextFiles, rel)
				changed = true
			}
			continue
		}

		lang, ok := detectLanguage(info.Name())
		if !ok {
			if _, existed := nextFiles[rel]; existed {
				delete(nextFiles, rel)
				changed = true
			}
			continue
		}

		modNano := info.ModTime().UnixNano()
		size := info.Size()
		if prev, ok := nextFiles[rel]; ok && prev.ModTimeUnixNano == modNano && prev.Size == size {
			continue
		}

		data, err := safefs.ReadFileNoFollow(fullPath, idx.maxFileBytes)
		if err != nil {
			return fmt.Errorf("semantic index read %s: %w", rel, err)
		}
		sum := sha256.Sum256(data)
		hashHex := hex.EncodeToString(sum[:])

		if prev, ok := nextFiles[rel]; ok && prev.SHA256 == hashHex {
			cloned := cloneFileNode(prev)
			cloned.ModTimeUnixNano = modNano
			cloned.Size = size
			nextFiles[rel] = cloned
			changed = true
			continue
		}

		node, err := parseFileNode(rel, lang, modNano, size, hashHex, data)
		if err != nil {
			return fmt.Errorf("semantic index parse %s: %w", rel, err)
		}
		nextFiles[rel] = node
		changed = true
	}

	if !changed {
		return nil
	}

	modPath := detectGoModulePath(idx.root)
	modules := discoverGoModules(idx.root, nextFiles)
	if modPath != "" && modules["."] == "" {
		modules["."] = modPath
	}
	graph := buildGraphIndex(nextFiles, modules)
	symIdx := buildSymbolIndex(nextFiles)

	idx.mu.Lock()
	idx.modulePath = modPath
	idx.modules = modules
	idx.files = nextFiles
	idx.graph = graph
	idx.symIdx = symIdx
	idx.mu.Unlock()

	idx.scheduleSave()
	return nil
}

func (idx *Index) cancelPendingSave() {
	idx.saveMu.Lock()
	if idx.saveTimer != nil {
		idx.saveTimer.Stop()
		idx.saveTimer = nil
	}
	idx.dirty = false
	idx.saveMu.Unlock()
}

func (idx *Index) scheduleSave() {
	if idx.statePath == "" {
		return
	}
	idx.saveMu.Lock()
	defer idx.saveMu.Unlock()
	if idx.closed {
		return
	}
	idx.dirty = true
	if idx.saveTimer != nil {
		idx.saveTimer.Reset(idx.saveDebounce)
		return
	}
	idx.saveTimer = time.AfterFunc(idx.saveDebounce, idx.runScheduledSave)
}

// WithLogger overrides the logger used to surface async persistence errors.
func (idx *Index) WithLogger(logf func(format string, args ...any)) *Index {
	if idx == nil || logf == nil {
		return idx
	}
	idx.saveMu.Lock()
	idx.logf = logf
	idx.saveMu.Unlock()
	return idx
}

func (idx *Index) runScheduledSave() {
	idx.saveMu.Lock()
	if idx.closed || !idx.dirty {
		idx.saveMu.Unlock()
		return
	}
	idx.dirty = false
	idx.saveTimer = nil
	idx.saveWG.Add(1)
	logf := idx.logf
	idx.saveMu.Unlock()

	defer idx.saveWG.Done()
	if err := idx.saveState(); err != nil {
		idx.saveMu.Lock()
		idx.dirty = true
		idx.saveMu.Unlock()
		if logf != nil {
			logf("semantic index async save failed (%s): %v", idx.statePath, err)
		}
	}
}

// Flush waits for any in-flight async save and immediately persists pending dirty state.
func (idx *Index) Flush() error {
	if idx.statePath == "" {
		return nil
	}
	idx.saveMu.Lock()
	if idx.saveTimer != nil {
		idx.saveTimer.Stop()
		idx.saveTimer = nil
	}
	idx.saveMu.Unlock()

	idx.saveWG.Wait()

	idx.saveMu.Lock()
	needSave := idx.dirty
	idx.dirty = false
	idx.saveMu.Unlock()

	if needSave {
		if err := idx.saveState(); err != nil {
			idx.saveMu.Lock()
			idx.dirty = true
			idx.saveMu.Unlock()
			return err
		}
	}
	return nil
}

// Close stops future debounced persistence, waits for any in-flight save, and flushes dirty state.
func (idx *Index) Close() error {
	idx.saveMu.Lock()
	if idx.closed {
		idx.saveMu.Unlock()
		return nil
	}
	idx.closed = true
	if idx.saveTimer != nil {
		idx.saveTimer.Stop()
		idx.saveTimer = nil
	}
	idx.saveMu.Unlock()

	idx.saveWG.Wait()

	idx.saveMu.Lock()
	needSave := idx.dirty
	idx.dirty = false
	idx.saveMu.Unlock()

	if needSave && idx.statePath != "" {
		if err := idx.saveState(); err != nil {
			idx.saveMu.Lock()
			idx.dirty = true
			idx.saveMu.Unlock()
			return err
		}
	}
	return nil
}

func (idx *Index) hasExcludedSegment(rel string) bool {
	parts := strings.Split(rel, "/")
	for i := 0; i < len(parts)-1; i++ {
		if idx.isExcludedDir(parts[i]) {
			return true
		}
	}
	return false
}

type indexedSymbol struct {
	sym       Symbol
	lowerName string
	qualified string
	generated bool
}

type symbolIndex struct {
	// entries is pre-sorted by (generated, File, Line, Name) for deterministic zero-sort query results.
	entries      []indexedSymbol
	refsBySymbol map[string][]Reference
}

func buildSymbolIndex(files map[string]*FileNode) *symbolIndex {
	totalSyms := 0
	totalRefs := 0
	for _, node := range files {
		totalSyms += len(node.Symbols)
		totalRefs += len(node.References)
	}

	entries := make([]indexedSymbol, 0, totalSyms)
	refsBySymbol := make(map[string][]Reference, min(totalRefs, 1024))

	for _, node := range files {
		for _, sym := range node.Symbols {
			lowerName := strings.ToLower(sym.Name)
			qualified := lowerName
			if sym.Receiver != "" {
				qualified = strings.ToLower(strings.TrimPrefix(sym.Receiver, "*")) + "." + lowerName
			}
			entries = append(entries, indexedSymbol{
				sym:       sym,
				lowerName: lowerName,
				qualified: qualified,
				generated: hostpath.IsGeneratedPath(sym.File),
			})
		}
		for _, ref := range node.References {
			refsBySymbol[ref.Symbol] = append(refsBySymbol[ref.Symbol], ref)
		}
	}

	slices.SortFunc(entries, func(a, b indexedSymbol) int {
		if a.generated != b.generated {
			if a.generated {
				return 1
			}
			return -1
		}
		if c := strings.Compare(a.sym.File, b.sym.File); c != 0 {
			return c
		}
		if a.sym.Line != b.sym.Line {
			return a.sym.Line - b.sym.Line
		}
		return strings.Compare(a.sym.Name, b.sym.Name)
	})

	for symName, refs := range refsBySymbol {
		if len(refs) > 1 {
			slices.SortFunc(refs, func(a, b Reference) int {
				if c := strings.Compare(a.File, b.File); c != 0 {
					return c
				}
				if a.Line != b.Line {
					return a.Line - b.Line
				}
				return a.Column - b.Column
			})
			refsBySymbol[symName] = refs
		}
	}

	return &symbolIndex{
		entries:      entries,
		refsBySymbol: refsBySymbol,
	}
}

func matchesPathPrefix(filePath, prefix, prefixSlash string) bool {
	if prefix == "" {
		return true
	}
	return filePath == prefix || strings.HasPrefix(filePath, prefixSlash)
}

// Symbols returns symbols matching query (case-insensitive substring/prefix/exact)
// and optional kind filter, ranked deterministically and capped at limit (if limit > 0).
func (idx *Index) Symbols(query string, kind SymbolKind, limit int) []Symbol {
	return idx.SymbolsInPath(query, "", kind, limit)
}

// SymbolsInPath returns symbols matching query and optional kind filter scoped to files
// matching pathPrefix (exact file match or directory prefix). Empty or "." matches all files.
func (idx *Index) SymbolsInPath(query, pathPrefix string, kind SymbolKind, limit int) []Symbol {
	prefix := normalizeRelPath(pathPrefix)
	if prefix == "." {
		prefix = ""
	}
	prefixSlash := ""
	if prefix != "" {
		prefixSlash = prefix + "/"
	}

	idx.mu.RLock()
	symIdx := idx.symIdx
	idx.mu.RUnlock()

	if symIdx == nil || len(symIdx.entries) == 0 {
		return []Symbol{}
	}

	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		capHint := len(symIdx.entries)
		if limit > 0 && limit < capHint {
			capHint = limit
		}
		out := make([]Symbol, 0, capHint)
		for i := range symIdx.entries {
			e := &symIdx.entries[i]
			if kind != "" && e.sym.Kind != kind {
				continue
			}
			if !matchesPathPrefix(e.sym.File, prefix, prefixSlash) {
				continue
			}
			out = append(out, e.sym)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
		return out
	}

	// symIdx.entries is pre-sorted by (generated, File, Line, Name), so each
	// score bucket preserves exact deterministic order with generated stubs last.
	var exact, pref, substr []Symbol
	var genExact, genPref, genSubstr []Symbol
	for i := range symIdx.entries {
		e := &symIdx.entries[i]
		if kind != "" && e.sym.Kind != kind {
			continue
		}
		if !matchesPathPrefix(e.sym.File, prefix, prefixSlash) {
			continue
		}
		switch {
		case e.lowerName == q || e.qualified == q:
			if e.generated {
				genExact = append(genExact, e.sym)
			} else {
				exact = append(exact, e.sym)
				if limit > 0 && len(exact) >= limit {
					return exact[:limit]
				}
			}
		case strings.HasPrefix(e.lowerName, q) || strings.HasPrefix(e.qualified, q):
			if e.generated {
				genPref = append(genPref, e.sym)
			} else if limit <= 0 || len(exact)+len(pref) < limit {
				pref = append(pref, e.sym)
			}
		case strings.Contains(e.lowerName, q) || strings.Contains(e.qualified, q):
			if e.generated {
				genSubstr = append(genSubstr, e.sym)
			} else if limit <= 0 || len(exact)+len(pref)+len(substr) < limit {
				substr = append(substr, e.sym)
			}
		}
	}

	total := len(exact) + len(pref) + len(substr) + len(genExact) + len(genPref) + len(genSubstr)
	if limit > 0 && total > limit {
		total = limit
	}
	out := make([]Symbol, 0, total)
	for _, bucket := range [][]Symbol{exact, pref, substr, genExact, genPref, genSubstr} {
		if len(out) >= total {
			break
		}
		need := total - len(out)
		if len(bucket) > need {
			bucket = bucket[:need]
		}
		out = append(out, bucket...)
	}
	return out
}

// References returns deterministic usage sites of symbolName across the indexed repository.
func (idx *Index) References(symbolName string, limit int) []Reference {
	return idx.ReferencesInPath(symbolName, "", limit)
}

// ReferencesInPath returns deterministic usage sites of symbolName scoped to files
// matching pathPrefix (exact file match or directory prefix). Empty or "." matches all files.
func (idx *Index) ReferencesInPath(symbolName, pathPrefix string, limit int) []Reference {
	target := strings.TrimSpace(symbolName)
	if target == "" {
		return []Reference{}
	}
	prefix := normalizeRelPath(pathPrefix)
	if prefix == "." {
		prefix = ""
	}
	prefixSlash := ""
	if prefix != "" {
		prefixSlash = prefix + "/"
	}

	idx.mu.RLock()
	symIdx := idx.symIdx
	idx.mu.RUnlock()

	if symIdx == nil {
		return []Reference{}
	}
	allRefs := symIdx.refsBySymbol[target]
	if len(allRefs) == 0 {
		return []Reference{}
	}

	if prefix == "" {
		n := len(allRefs)
		if limit > 0 && n > limit {
			n = limit
		}
		out := make([]Reference, n)
		copy(out, allRefs[:n])
		return out
	}

	capHint := len(allRefs)
	if limit > 0 && limit < capHint {
		capHint = limit
	}
	refs := make([]Reference, 0, capHint)
	for _, ref := range allRefs {
		if !matchesPathPrefix(ref.File, prefix, prefixSlash) {
			continue
		}
		refs = append(refs, ref)
		if limit > 0 && len(refs) >= limit {
			break
		}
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
	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	idx.mu.RLock()
	modulesCopy := make(map[string]string, len(idx.modules))
	for k, v := range idx.modules {
		modulesCopy[k] = v
	}
	filesCopy := make(map[string]*FileNode, len(idx.files))
	for k, v := range idx.files {
		filesCopy[k] = cloneFileNode(v)
	}
	state := persistedState{
		Version:    stateSchemaVersion,
		ModulePath: idx.modulePath,
		Modules:    modulesCopy,
		Files:      filesCopy,
	}
	idx.mu.RUnlock()

	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal semantic index: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(idx.statePath), 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	if err := safefs.WriteFileAtomicNoSync(idx.statePath, data, 0o600); err != nil {
		return fmt.Errorf("write state atomically: %w", err)
	}
	return nil
}

func (idx *Index) loadState() error {
	data, err := os.ReadFile(idx.statePath)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return errEmptyState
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
	modules := state.Modules
	if len(modules) == 0 {
		modules = discoverGoModules(idx.root, state.Files)
		if modPath != "" && modules["."] == "" {
			modules["."] = modPath
		}
	}
	idx.mu.Lock()
	idx.modulePath = modPath
	idx.modules = modules
	idx.files = state.Files
	idx.graph = buildGraphIndex(idx.files, idx.modules)
	idx.symIdx = buildSymbolIndex(idx.files)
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
	case LangRust:
		ext = extractRust(rel, src)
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
	case ".rs":
		return LangRust, true
	default:
		return "", false
	}
}

// discoverGoModules walks up from each indexed Go file's directory (cached per directory)
// to find its nearest enclosing go.mod within root, returning a map of repo-relative
// module root ("." or "sub/mod") to module path.
func discoverGoModules(root string, files map[string]*FileNode) map[string]string {
	modules := make(map[string]string)
	// dirCache caches whether a repo-relative directory directly has a go.mod ("" if none).
	dirChecked := make(map[string]bool)
	dirResolved := make(map[string]goModuleInfo)

	var findForDir func(dir string) goModuleInfo
	findForDir = func(dir string) goModuleInfo {
		if mod, ok := dirResolved[dir]; ok {
			return mod
		}
		if !dirChecked[dir] {
			dirChecked[dir] = true
			absDir := root
			if dir != "." {
				absDir = filepath.Join(root, filepath.FromSlash(dir))
			}
			if mp := detectGoModulePath(absDir); mp != "" {
				mod := goModuleInfo{Root: dir, Path: mp}
				dirResolved[dir] = mod
				modules[dir] = mp
				return mod
			}
		}
		if dir == "." || dir == "/" || dir == "" {
			dirResolved[dir] = goModuleInfo{}
			return goModuleInfo{}
		}
		parent := normalizeDir(path.Dir(dir))
		if parent == dir {
			dirResolved[dir] = goModuleInfo{}
			return goModuleInfo{}
		}
		mod := findForDir(parent)
		dirResolved[dir] = mod
		return mod
	}

	for relPath, node := range files {
		if node.Language != LangGo {
			continue
		}
		dir := normalizeDir(path.Dir(relPath))
		findForDir(dir)
	}
	return modules
}

func detectGoModulePath(dir string) string {
	f, err := os.Open(filepath.Join(dir, "go.mod"))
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
