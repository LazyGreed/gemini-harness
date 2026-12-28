package workflow

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/quarantine"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	maxNestedGuidanceDepth      = 6
	maxNestedGuidanceDirs       = 256
	maxNestedGuidanceFiles      = 32
	maxNestedGuidanceTotalBytes = 256 << 10
	maxNestedGuidanceDirEntries = 512
)

var guidanceFilenames = []string{"AGENTS.md", "GEMINI.md", "CLAUDE.md"}

var ignoredGuidanceDirs = map[string]bool{
	"node_modules": true,
	"vendor":       true,
	"target":       true,
	"__pycache__":  true,
	"venv":         true,
	"dist":         true,
	"build":        true,
	"out":          true,
}

func (ws workspaceService) loadEffectiveContext(root string) (EffectiveContext, error) {
	order := slices.Clone(guidanceFilenames)
	docs := map[string]ContextDocument{}
	for _, name := range order {
		s, exists, err := ws.contextFile(name)
		if err != nil {
			return EffectiveContext{}, fmt.Errorf("read workspace %s: %w", name, err)
		}
		if exists {
			docs[name] = ContextDocument{Source: "root", Content: s}
		}
		if root == "." {
			continue
		}
		s, exists, err = ws.contextFile(filepath.Join(root, name))
		if err != nil {
			return EffectiveContext{}, fmt.Errorf("read project %s: %w", name, err)
		}
		if exists {
			docs[name] = ContextDocument{Source: "project", Content: s}
		}
	}
	var mergedParts []string
	for _, name := range order {
		doc, ok := docs[name]
		if !ok {
			continue
		}
		if trimmed := strings.TrimSpace(doc.Content); trimmed != "" {
			mergedParts = append(mergedParts, fmt.Sprintf("<!-- %s (%s) -->\n%s", name, doc.Source, trimmed))
		}
	}
	mergedContent := strings.Join(mergedParts, "\n\n")
	if mergedContent != "" {
		for name, doc := range docs {
			doc.Content = ""
			docs[name] = doc
		}
	}
	return EffectiveContext{
		PrecedenceOrder: order,
		Documents:       docs,
		MergedContent:   mergedContent,
	}, nil
}

func (ws workspaceService) registeredProjectRoots(excludeRoot string) map[string]bool {
	skip := map[string]bool{}
	for _, p := range ws.m.store.state.Projects {
		if p == nil || p.Root == "" || p.Root == "." || p.Root == excludeRoot {
			continue
		}
		skip[filepath.Clean(p.Root)] = true
	}
	return skip
}

func (ws workspaceService) discoverNestedGuidance(root string, skipDirs map[string]bool, includeContent bool) []NestedGuidanceDocument {
	scope := "root"
	if root != "." {
		scope = "project"
	}
	var found []NestedGuidanceDocument
	dirsVisited := 0
	totalBytes := 0

	var walk func(relDir string, depth int)
	walk = func(relDir string, depth int) {
		if depth > maxNestedGuidanceDepth || dirsVisited >= maxNestedGuidanceDirs || len(found) >= maxNestedGuidanceFiles {
			return
		}
		wsDir := root
		if relDir != "." {
			wsDir = filepath.Join(root, relDir)
		}
		entries, err := ws.readDirBounded(wsDir, maxNestedGuidanceDirEntries)
		if err != nil {
			return
		}
		dirsVisited++

		if depth > 0 {
			for _, name := range guidanceFilenames {
				if len(found) >= maxNestedGuidanceFiles || totalBytes >= maxNestedGuidanceTotalBytes {
					break
				}
				wsPath := filepath.Join(wsDir, name)
				content, exists, err := ws.contextFile(wsPath)
				if err != nil || !exists {
					continue
				}
				if totalBytes+len(content) > maxNestedGuidanceTotalBytes {
					continue
				}
				totalBytes += len(content)
				doc := NestedGuidanceDocument{
					Dir:             filepath.ToSlash(relDir),
					Name:            name,
					Path:            filepath.ToSlash(wsPath),
					Scope:           scope,
					Carrier:         "guidance",
					UntrustedSource: true,
					SizeBytes:       len(content),
				}
				if includeContent {
					doc.Content = content
				}
				found = append(found, doc)
			}
		}

		if depth == maxNestedGuidanceDepth {
			return
		}
		for _, entry := range entries {
			if dirsVisited >= maxNestedGuidanceDirs || len(found) >= maxNestedGuidanceFiles {
				break
			}
			name := entry.Name()
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
				continue
			}
			if strings.HasPrefix(name, ".") || ignoredGuidanceDirs[name] {
				continue
			}
			childRel := name
			if relDir != "." {
				childRel = filepath.Join(relDir, name)
			}
			childWS := filepath.Join(root, childRel)
			if skipDirs[filepath.Clean(childWS)] {
				continue
			}
			walk(childRel, depth+1)
		}
	}

	walk(".", 0)
	slices.SortFunc(found, func(a, b NestedGuidanceDocument) int {
		if c := strings.Compare(a.Dir, b.Dir); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return found
}

func (ws workspaceService) readDirBounded(path string, limit int) ([]os.DirEntry, error) {
	if err := ws.m.store.noSymlinks(path); err != nil {
		return nil, err
	}
	var (
		f   *os.File
		err error
	)
	if filepath.IsAbs(path) {
		f, err = openAbsDirNoFollow(path)
	} else {
		f, err = ws.m.store.files.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	items, err := f.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(items) > limit {
		items = items[:limit]
	}
	slices.SortFunc(items, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return items, nil
}

func (ws workspaceService) guidanceForPath(root, targetPath string) ([]NestedGuidanceDocument, error) {
	raw := strings.TrimSpace(targetPath)
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") {
		return nil, errors.New("invalid guidance target path")
	}
	rel, wsPath, err := ws.resolveTargetUnderRoot(root, raw)
	if err != nil {
		return nil, err
	}
	if _, restricted := safefs.HasProtectedSegment(wsPath, ".wt"); restricted {
		return nil, fmt.Errorf("restricted guidance path: %q", targetPath)
	}
	fullTarget := wsPath
	if !filepath.IsAbs(wsPath) {
		fullTarget = filepath.Join(ws.m.store.root, wsPath)
	}
	if resolved, rErr := evalDeepestAncestor(fullTarget); rErr == nil {
		if hasPrivateHarnessPath(resolved) {
			return nil, fmt.Errorf("access denied to private harness path: %q", targetPath)
		}
		if !filepath.IsAbs(wsPath) {
			relResolved, relErr := filepath.Rel(ws.m.store.root, resolved)
			if relErr != nil || (relResolved != "." && !filepath.IsLocal(relResolved)) {
				return nil, fmt.Errorf("guidance path outside workspace: %q", targetPath)
			}
			if _, restricted := safefs.HasProtectedSegment(relResolved, ".wt"); restricted {
				return nil, fmt.Errorf("restricted guidance path: %q", targetPath)
			}
		} else if _, restricted := safefs.HasProtectedSegment(resolved, ".wt"); restricted {
			return nil, fmt.Errorf("restricted guidance path: %q", targetPath)
		}
	}
	if err := ws.m.store.noSymlinks(wsPath); err != nil {
		return nil, fmt.Errorf("guidance path symlink check: %w", err)
	}

	targetDir := rel
	var (
		fi      os.FileInfo
		statErr error
	)
	if filepath.IsAbs(wsPath) {
		fi, statErr = os.Lstat(wsPath)
	} else {
		fi, statErr = ws.m.store.files.Lstat(wsPath)
	}
	if statErr == nil {
		if !fi.IsDir() {
			targetDir = filepath.Dir(rel)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect guidance target %q: %w", targetPath, statErr)
	} else if filepath.Ext(rel) != "" {
		targetDir = filepath.Dir(rel)
	}

	scope := "root"
	if root != "." {
		scope = "project"
	}
	ancestors := ancestorDirs(targetDir)
	docs := make([]NestedGuidanceDocument, 0, len(ancestors))
	for _, dir := range ancestors {
		wsDir := root
		if dir != "." {
			wsDir = filepath.Join(root, dir)
		}
		for _, name := range guidanceFilenames {
			filePath := filepath.Join(wsDir, name)
			content, exists, err := ws.contextFile(filePath)
			if err != nil {
				return nil, fmt.Errorf("read guidance %s: %w", filePath, err)
			}
			if !exists {
				continue
			}
			docs = append(docs, NestedGuidanceDocument{
				Dir:             filepath.ToSlash(dir),
				Name:            name,
				Path:            filepath.ToSlash(filePath),
				Scope:           scope,
				Carrier:         "guidance",
				UntrustedSource: dir != ".",
				SizeBytes:       len(content),
				Content:         content,
			})
		}
	}
	return docs, nil
}

func deduplicateRootPathGuidance(docs []NestedGuidanceDocument, effective EffectiveContext) []NestedGuidanceDocument {
	if len(docs) == 0 || effective.MergedContent == "" || len(effective.Documents) == 0 {
		return docs
	}
	out := make([]NestedGuidanceDocument, len(docs))
	copy(out, docs)
	for i := range out {
		if out[i].Dir != "." {
			continue
		}
		if _, ok := effective.Documents[out[i].Name]; ok {
			out[i].Content = ""
		}
	}
	return out
}

func (ws workspaceService) resolveTargetUnderRoot(root, raw string) (string, string, error) {
	candidate := raw
	if filepath.IsAbs(candidate) {
		wsRel, err := ws.m.store.relative(candidate)
		if err != nil {
			return "", "", fmt.Errorf("resolve guidance path: %w", err)
		}
		candidate = wsRel
	} else {
		candidate = filepath.Clean(candidate)
	}
	if root == "." {
		if !filepath.IsLocal(candidate) {
			return "", "", fmt.Errorf("guidance path outside workspace: %q", raw)
		}
		return candidate, candidate, nil
	}
	// Accept either a workspace-relative path already prefixed with root or a root-relative path.
	cleanRoot := filepath.Clean(root)
	if candidate == cleanRoot {
		return ".", cleanRoot, nil
	}
	if strings.HasPrefix(candidate, cleanRoot+string(filepath.Separator)) {
		rel := strings.TrimPrefix(candidate, cleanRoot+string(filepath.Separator))
		if !filepath.IsLocal(rel) {
			return "", "", fmt.Errorf("guidance path outside project: %q", raw)
		}
		return rel, filepath.Join(cleanRoot, rel), nil
	}
	if !filepath.IsLocal(candidate) {
		return "", "", fmt.Errorf("guidance path outside project: %q", raw)
	}
	return candidate, filepath.Join(cleanRoot, candidate), nil
}

func ancestorDirs(relDir string) []string {
	clean := filepath.Clean(relDir)
	if clean == "" || clean == "." {
		return []string{"."}
	}
	parts := strings.Split(clean, string(filepath.Separator))
	out := make([]string, 0, len(parts)+1)
	out = append(out, ".")
	var prefix string
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		prefix = filepath.Join(prefix, p)
		out = append(out, prefix)
	}
	return out
}

// BuildGuidanceSnapshot builds a deterministic RFC-0010 ContractSnapshot for a
// standing guidance file (AGENTS.md, GEMINI.md, or CLAUDE.md) under
// workspaceRoot without changing default guidance loading behavior.
func BuildGuidanceSnapshot(workspaceRoot, relPath, key, source string) (quarantine.ContractSnapshot, error) {
	if strings.TrimSpace(workspaceRoot) == "" || strings.ContainsRune(workspaceRoot, 0) {
		return quarantine.ContractSnapshot{}, fmt.Errorf("%w: workspace root is required", safefs.ErrInvalidPath)
	}
	rawRel := strings.TrimSpace(relPath)
	if rawRel == "" || strings.ContainsRune(rawRel, 0) {
		return quarantine.ContractSnapshot{}, fmt.Errorf("%w: guidance path is required", safefs.ErrInvalidPath)
	}
	cleaned := filepath.Clean(rawRel)
	if !filepath.IsLocal(cleaned) {
		return quarantine.ContractSnapshot{}, fmt.Errorf("guidance path must be local to workspace root: %q", relPath)
	}
	if seg, restricted := safefs.HasProtectedSegment(cleaned, ".wt"); restricted {
		return quarantine.ContractSnapshot{}, fmt.Errorf("restricted guidance path segment %q: %q", seg, relPath)
	}
	base := filepath.Base(cleaned)
	if !slices.Contains(guidanceFilenames, base) {
		return quarantine.ContractSnapshot{}, fmt.Errorf("unsupported guidance filename %q (expected AGENTS.md, GEMINI.md, or CLAUDE.md)", base)
	}

	rootFS, err := safefs.OpenRoot(workspaceRoot)
	if err != nil {
		return quarantine.ContractSnapshot{}, fmt.Errorf("open workspace root %q: %w", workspaceRoot, err)
	}
	defer rootFS.Close()

	if err := noSymlinksInRoot(rootFS, cleaned); err != nil {
		return quarantine.ContractSnapshot{}, fmt.Errorf("guidance path symlink check %q: %w", relPath, err)
	}
	raw, err := readFileNoFollowInRoot(rootFS, cleaned, maxContextFile)
	if err != nil {
		return quarantine.ContractSnapshot{}, fmt.Errorf("read guidance contract %s: %w", cleaned, err)
	}
	if !utf8.Valid(raw) {
		return quarantine.ContractSnapshot{}, fmt.Errorf("expected UTF-8 text: %s", cleaned)
	}

	normRel := filepath.ToSlash(cleaned)
	snapKey := strings.TrimSpace(key)
	if snapKey == "" {
		snapKey = normRel
	}
	normSource := normRel
	if trimmed := strings.TrimSpace(source); trimmed != "" {
		normSource = filepath.ToSlash(filepath.Clean(trimmed))
	}
	return quarantine.ContractSnapshot{
		Kind:    quarantine.KindGuidance,
		Key:     snapKey,
		Source:  normSource,
		Name:    base,
		Content: string(raw),
	}, nil
}

// EvaluateGuidanceContract builds a canonical contract snapshot for relPath
// under workspaceRoot and evaluates it against store. This helper is opt-in and
// does not alter default guidance loading.
func EvaluateGuidanceContract(store *quarantine.Store, workspaceRoot, relPath, key, source string) (quarantine.ContractPin, error) {
	if store == nil {
		return quarantine.ContractPin{}, errors.New("quarantine store is required")
	}
	snap, err := BuildGuidanceSnapshot(workspaceRoot, relPath, key, source)
	if err != nil {
		return quarantine.ContractPin{}, err
	}
	return store.Evaluate(snap)
}

// EvaluateWorkspaceGuidance evaluates existing root-level standing guidance
// files (AGENTS.md, GEMINI.md, CLAUDE.md) under workspaceRoot against store in
// deterministic precedence order. This helper is opt-in and skips missing files.
func EvaluateWorkspaceGuidance(store *quarantine.Store, workspaceRoot string) ([]quarantine.ContractPin, error) {
	if store == nil {
		return nil, errors.New("quarantine store is required")
	}
	var pins []quarantine.ContractPin
	for _, name := range guidanceFilenames {
		pin, err := EvaluateGuidanceContract(store, workspaceRoot, name, name, name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pins = append(pins, pin)
	}
	return pins, nil
}
