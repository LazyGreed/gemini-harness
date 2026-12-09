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
	"node_modules": true,
	"vendor":       true,
	"target":       true,
	"dist":         true,
	"build":        true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
}

var sigRegexByExt = map[string]*regexp.Regexp{
	".py":   regexp.MustCompile(`^(?:async\s+)?(?:def|class)\s+[A-Za-z0-9_]+[^\n]*`),
	".ts":   regexp.MustCompile(`^(?:export\s+)?(?:async\s+)?(?:function|class|interface|type)\s+[A-Za-z0-9_]+[^\n{]*`),
	".tsx":  regexp.MustCompile(`^(?:export\s+)?(?:async\s+)?(?:function|class|interface|type)\s+[A-Za-z0-9_]+[^\n{]*`),
	".js":   regexp.MustCompile(`^(?:export\s+)?(?:async\s+)?(?:function|class)\s+[A-Za-z0-9_]+[^\n{]*`),
	".mjs":  regexp.MustCompile(`^(?:export\s+)?(?:async\s+)?(?:function|class)\s+[A-Za-z0-9_]+[^\n{]*`),
	".rs":   regexp.MustCompile(`^(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:fn|struct|enum|trait|impl)\s+[A-Za-z0-9_<>: ]+`),
	".c":    regexp.MustCompile(`^(?:static\s+|inline\s+|extern\s+)?(?:struct|enum|typedef|[A-Za-z_][A-Za-z0-9_* ]+\s+[A-Za-z_][A-Za-z0-9_]*\s*\([^;]*\))`),
	".h":    regexp.MustCompile(`^(?:static\s+|inline\s+|extern\s+)?(?:struct|enum|typedef|[A-Za-z_][A-Za-z0-9_* ]+\s+[A-Za-z_][A-Za-z0-9_]*\s*\([^;]*\))`),
	".cc":   regexp.MustCompile(`^(?:template\s*<[^>]+>\s*)?(?:class|struct|enum|namespace|virtual\s+[A-Za-z0-9_:<> *&]+)\s+[A-Za-z0-9_:]+[^\n{]*`),
	".cpp":  regexp.MustCompile(`^(?:template\s*<[^>]+>\s*)?(?:class|struct|enum|namespace|virtual\s+[A-Za-z0-9_:<> *&]+)\s+[A-Za-z0-9_:]+[^\n{]*`),
	".hpp":  regexp.MustCompile(`^(?:template\s*<[^>]+>\s*)?(?:class|struct|enum|namespace|virtual\s+[A-Za-z0-9_:<> *&]+)\s+[A-Za-z0-9_:]+[^\n{]*`),
	".java": regexp.MustCompile(`^(?:public|private|protected)?\s*(?:static\s+|final\s+|abstract\s+)?(?:class|interface|enum|record|[A-Za-z0-9_<>[\]]+\s+[A-Za-z0-9_]+\s*\([^;]*\))`),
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

	var files []string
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
			if rel != "." && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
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
		if !opts.HostMode && !isPathWithinRoot(p, wsCanon) {
			return nil
		}
		if len(files) >= maxFiles {
			truncated = true
			return fs.SkipAll
		}
		files = append(files, p)
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return RepoMapResult{}, fmt.Errorf("repo_map: walk %s: %w", relPath, walkErr)
	}
	sort.Strings(files)

	var sb strings.Builder
	for _, f := range files {
		rel, _ := filepath.Rel(root, f)
		rel = filepath.ToSlash(rel)
		entry := rel + "\n"
		sigs := extractSignatures(f, customRe)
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
		Files:     len(files),
		Truncated: truncated,
		Map:       strings.TrimRight(sb.String(), "\n"),
	}, nil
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

func extractSignatures(path string, customRe *regexp.Regexp) []string {
	if customRe != nil {
		return extractRegexSignatures(path, customRe)
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".go" {
		return extractGoSignatures(path)
	}
	re, ok := sigRegexByExt[ext]
	if !ok {
		return nil
	}
	return extractRegexSignatures(path, re)
}

func extractRegexSignatures(path string, re *regexp.Regexp) []string {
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
			if len(out) >= 20 {
				break
			}
		}
	}
	return out
}

func extractGoSignatures(path string) []string {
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
		if len(out) >= 25 {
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
