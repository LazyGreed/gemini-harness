// Package devtools provides high-efficiency coding primitives for Gemini Web:
// repo_map, multi_edit, test_run, web_fetch, and monitor.
package devtools

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

var skipDirs = map[string]bool{
	".git":         true,
	".harness":     true,
	".wt":          true,
	"node_modules": true,
	"vendor":       true,
	"target":       true,
	"dist":         true,
	"build":        true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
}

var skipFileExts = map[string]bool{
	".png":   true,
	".jpg":   true,
	".jpeg":  true,
	".gif":   true,
	".webp":  true,
	".svg":   true,
	".ico":   true,
	".woff":  true,
	".woff2": true,
	".ttf":   true,
	".eot":   true,
	".pdf":   true,
	".zip":   true,
	".tar":   true,
	".gz":    true,
	".pyc":   true,
	".wasm":  true,
	".css":   true,
	".map":   true,
}

var skipFileNames = map[string]bool{
	"package-lock.json": true,
	"Cargo.lock":        true,
	"uv.lock":           true,
	"go.sum":            true,
}

var jsSigRegex = regexp.MustCompile(`^(?:export\s+)?(?:async\s+)?(?:function|class)\s+[A-Za-z0-9_]+[^\n{]*`)

var sigRegexByExt = map[string]*regexp.Regexp{
	".py":   regexp.MustCompile(`^(?:async\s+)?(?:def|class)\s+[A-Za-z0-9_]+[^\n]*`),
	".ts":   regexp.MustCompile(`^(?:export\s+)?(?:async\s+)?(?:function|class|interface|type)\s+[A-Za-z0-9_]+[^\n{]*`),
	".tsx":  regexp.MustCompile(`^(?:export\s+)?(?:async\s+)?(?:function|class|interface|type)\s+[A-Za-z0-9_]+[^\n{]*`),
	".js":   jsSigRegex,
	".jsx":  jsSigRegex,
	".mjs":  jsSigRegex,
	".cjs":  jsSigRegex,
	".rs":   regexp.MustCompile(`^(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:fn|struct|enum|trait|impl)\s+[A-Za-z0-9_<>: ]+`),
	".c":    regexp.MustCompile(`^(?:static\s+|inline\s+|extern\s+)?(?:struct|enum|typedef|[A-Za-z_][A-Za-z0-9_* ]+\s+[A-Za-z_][A-Za-z0-9_]*\s*\([^;]*\))`),
	".h":    regexp.MustCompile(`^(?:static\s+|inline\s+|extern\s+)?(?:struct|enum|typedef|[A-Za-z_][A-Za-z0-9_* ]+\s+[A-Za-z_][A-Za-z0-9_]*\s*\([^;]*\))`),
	".cc":   regexp.MustCompile(`^(?:template\s*<[^>]+>\s*)?(?:class|struct|enum|namespace|virtual\s+[A-Za-z0-9_:<> *&]+)\s+[A-Za-z0-9_:]+[^\n{]*`),
	".cpp":  regexp.MustCompile(`^(?:template\s*<[^>]+>\s*)?(?:class|struct|enum|namespace|virtual\s+[A-Za-z0-9_:<> *&]+)\s+[A-Za-z0-9_:]+[^\n{]*`),
	".hpp":  regexp.MustCompile(`^(?:template\s*<[^>]+>\s*)?(?:class|struct|enum|namespace|virtual\s+[A-Za-z0-9_:<> *&]+)\s+[A-Za-z0-9_:]+[^\n{]*`),
	".java": regexp.MustCompile(`^(?:public|private|protected)?\s*(?:static\s+|final\s+|abstract\s+)?(?:class|interface|enum|record|[A-Za-z0-9_<>\[\]]+\s+[A-Za-z0-9_]+\s*\([^;]*\))`),
	".kt":   regexp.MustCompile(`^(?:public|private|internal|open|data|sealed|suspend)?\s*(?:fun|class|interface|object)\s+[A-Za-z0-9_<>]+[^\n{]*`),
	".rb":   regexp.MustCompile(`^(?:def|class|module)\s+[A-Za-z0-9_.:!?=]+[^\n]*`),
	".php":  regexp.MustCompile(`^(?:public|private|protected)?\s*(?:static\s+)?(?:function|class|interface|trait)\s+[A-Za-z0-9_]+[^\n{]*`),
	".zig":  regexp.MustCompile(`^(?:pub\s+)?(?:fn|const\s+[A-Za-z0-9_]+\s*=\s*(?:struct|enum|union))\s*[^\n{]*`),
	".sh":   regexp.MustCompile(`^(?:function\s+)?[A-Za-z_][A-Za-z0-9_]*\s*\(\)`),
}

// RepoMapOptions controls compressed codebase outline generation.
type RepoMapOptions struct {
	Path     string
	MaxDepth int
	MaxFiles int
	MaxChars int
	Pattern  string // optional custom signature regex overriding extension defaults
	HostMode bool
}

// RepoMapResult holds the bounded repository map.
type RepoMapResult struct {
	OK        bool   `json:"ok"`
	Root      string `json:"root"`
	Files     int    `json:"files"`
	Truncated bool   `json:"truncated"`
	Map       string `json:"map"`
}

type repoMapEntry struct {
	absPath  string
	relPath  string
	priority int
}

// BuildRepoMap walks a directory and emits file paths + top-level signatures.
// In sandbox mode (!HostMode), per-file symlinks escaping workspaceRoot are skipped.
func BuildRepoMap(workspaceRoot string, opts RepoMapOptions) (RepoMapResult, error) {
	relPath := strings.TrimSpace(opts.Path)
	if relPath == "" {
		relPath = "."
	}
	root, err := hostpath.Resolve(workspaceRoot, relPath, opts.HostMode)
	if err != nil {
		return RepoMapResult{}, err
	}
	var customRe *regexp.Regexp
	if strings.TrimSpace(opts.Pattern) != "" {
		compiled, err := regexp.Compile(opts.Pattern)
		if err != nil {
			return RepoMapResult{}, fmt.Errorf("repo_map: invalid pattern regex: %w", err)
		}
		customRe = compiled
	}
	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 5
	}
	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = 200
	}
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = 12000
	}

	wsCanon, _ := filepath.EvalSymlinks(workspaceRoot)
	if wsCanon == "" {
		wsCanon, _ = filepath.Abs(workspaceRoot)
	}

	// Collect beyond maxFiles before sorting by priority so tests/docs cannot
	// exhaust the budget before primary source directories (src/, internal/).
	walkCap := max(maxFiles*10, 5000)
	var entries []repoMapEntry
	truncated := false
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == root {
				return walkErr
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if rel != "." && isSkippedRepoDir(d.Name()) {
				return filepath.SkipDir
			}
			depth := 0
			if rel != "." {
				depth = strings.Count(filepath.ToSlash(rel), "/") + 1
			}
			if depth > maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if isSkippedRepoFile(d.Name()) {
			return nil
		}
		if !opts.HostMode && !isPathWithinRoot(p, wsCanon) {
			return nil
		}
		if len(entries) >= walkCap {
			truncated = true
			return fs.SkipAll
		}
		slashRel := filepath.ToSlash(rel)
		entries = append(entries, repoMapEntry{
			absPath:  p,
			relPath:  slashRel,
			priority: repoMapPriority(slashRel, customRe != nil),
		})
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return RepoMapResult{}, fmt.Errorf("repo_map: walk %s: %w", relPath, walkErr)
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].priority != entries[j].priority {
			return entries[i].priority < entries[j].priority
		}
		return entries[i].relPath < entries[j].relPath
	})

	if len(entries) > maxFiles {
		entries = entries[:maxFiles]
		truncated = true
	}

	maxSigs := dynamicSigCap(len(entries))

	var sb strings.Builder
	for _, e := range entries {
		entry := e.relPath + "\n"
		sigs := extractSignatures(e.absPath, customRe, maxSigs)
		for _, s := range sigs {
			entry += "  " + s + "\n"
		}
		if sb.Len()+len(entry) > maxChars {
			truncated = true
			break
		}
		sb.WriteString(entry)
	}
	return RepoMapResult{
		OK:        true,
		Root:      relPath,
		Files:     len(entries),
		Truncated: truncated,
		Map:       strings.TrimRight(sb.String(), "\n"),
	}, nil
}

func isSkippedRepoDir(name string) bool {
	return skipDirs[name] || strings.HasPrefix(name, ".venv") || strings.HasPrefix(name, ".")
}

func isSkippedRepoFile(name string) bool {
	if skipFileNames[name] {
		return true
	}
	ext := strings.ToLower(filepath.Ext(name))
	return skipFileExts[ext]
}

func hasSignatureExtractor(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".go" {
		return true
	}
	_, ok := sigRegexByExt[ext]
	return ok
}

func repoMapPriority(slashRel string, hasCustomPattern bool) int {
	if hostpath.IsGeneratedPath(slashRel) {
		return 3
	}
	if !hasCustomPattern && !hasSignatureExtractor(slashRel) {
		return 2
	}
	if isDeprioritizedPath(slashRel) {
		return 1
	}
	return 0
}

func isDeprioritizedPath(slashRel string) bool {
	if hostpath.IsGeneratedPath(slashRel) {
		return true
	}
	parts := strings.Split(slashRel, "/")
	for i := 0; i < len(parts)-1; i++ {
		switch strings.ToLower(parts[i]) {
		case "tests", "test", "__tests__", "docs", "doc":
			return true
		}
	}
	base := strings.ToLower(parts[len(parts)-1])
	if strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || strings.HasPrefix(base, "test_") {
		return true
	}
	return false
}

// dynamicSigCap scales per-file signature caps down as repository breadth grows so
// max_chars doesn't exhaust on the first few letters of the alphabet.
func dynamicSigCap(fileCount int) int {
	switch {
	case fileCount > 100:
		return 8
	case fileCount > 50:
		return 12
	default:
		return 0 // use per-extractor default (25 Go, 20 regex)
	}
}

func isPathWithinRoot(path, canonRoot string) bool {
	if canonRoot == "" {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(canonRoot, resolved)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	if rel == ".harness" || strings.HasPrefix(rel, ".harness"+string(filepath.Separator)) {
		return false
	}
	return true
}

func extractSignatures(path string, customRe *regexp.Regexp, maxSigs int) []string {
	if customRe != nil {
		return extractRegexSignatures(path, customRe, maxSigs)
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".go" {
		return extractGoSignatures(path, maxSigs)
	}
	re, ok := sigRegexByExt[ext]
	if !ok {
		return nil
	}
	return extractRegexSignatures(path, re, maxSigs)
}

func extractRegexSignatures(path string, re *regexp.Regexp, maxSigs int) []string {
	capLimit := 20
	if maxSigs > 0 {
		capLimit = maxSigs
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > 256<<10 {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if m := re.FindString(trimmed); m != "" {
			if len(m) > 100 {
				m = safefs.TruncateUTF8(m, 100) + "..."
			}
			out = append(out, strings.TrimSpace(m))
			if len(out) >= capLimit {
				break
			}
		}
	}
	return out
}

func extractGoSignatures(path string, maxSigs int) []string {
	capLimit := 25
	if maxSigs > 0 {
		capLimit = maxSigs
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil
	}
	var out []string
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			recv := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recv = fmt.Sprintf("(%s) ", exprString(d.Recv.List[0].Type))
			}
			out = append(out, fmt.Sprintf("func %s%s()", recv, d.Name.Name))
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					out = append(out, "type "+ts.Name.Name)
				}
			}
		}
		if len(out) >= capLimit {
			break
		}
	}
	return out
}

func exprString(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + exprString(t.X)
	case *ast.IndexExpr:
		return exprString(t.X) + "[...]"
	default:
		return "T"
	}
}
