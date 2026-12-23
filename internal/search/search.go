// Package search provides fast, workspace-confined symbol and text search.
//
// Go sources are indexed with the standard library AST for structured symbol
// results. Non-Go sources (and Go text searches that find no symbols) use
// ripgrep when available and fall back to a bounded native regexp walker.
package search

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	// ModeAuto searches Go symbols first, then text.
	ModeAuto = "auto"
	// ModeGo searches Go symbols only.
	ModeGo = "go"
	// ModeText searches file contents only.
	ModeText = "text"

	// OutputModeMatches returns individual match entries with snippets and optional context.
	OutputModeMatches = "matches"
	// OutputModeFiles returns unique matching file paths only.
	OutputModeFiles = "files"
	// OutputModeCount returns per-file match counts.
	OutputModeCount = "count"

	defaultMaxResults  = 100
	maxResultsLimit    = 1000
	maxContextLines    = 10
	defaultMaxFileSize = 4 << 20
	defaultMaxFiles    = 20000
)

var (
	errStopWalk = errors.New("search limit reached")

	// ignoredDirNames is the unified set of directory names excluded by both
	// native/AST walkers and ripgrep.
	ignoredDirNames = []string{
		".git",
		".harness",
		".wt",
		"node_modules",
		"dist",
		"target",
		"vendor",
		"build",
		"__pycache__",
	}
	ignoredDirSet = func() map[string]bool {
		m := make(map[string]bool, len(ignoredDirNames))
		for _, name := range ignoredDirNames {
			m[name] = true
		}
		return m
	}()
)

const ignoredDirPrefix = ".venv"

// Options tunes a Searcher. Zero values select safe defaults.
type Options struct {
	RipgrepPath    string
	DisableRipgrep bool
	MaxResults     int
	MaxFileBytes   int64
	MaxFiles       int
}

// Query describes a symbol or text search.
type Query struct {
	Text          string
	Regex         bool
	CaseSensitive bool
	Mode          string
	Kinds         []string
	Extensions    []string
	Glob          string
	Path          string
	MaxResults    int
	ContextLines  int
	OutputMode    string
}

// Match is one structured result.
type Match struct {
	Path          string   `json:"path"`
	Kind          string   `json:"kind"`
	Symbol        string   `json:"symbol,omitempty"`
	Line          int      `json:"line"`
	Column        int      `json:"column"`
	Snippet       string   `json:"snippet,omitempty"`
	Signature     string   `json:"signature,omitempty"`
	ContextBefore []string `json:"context_before,omitempty"`
	ContextAfter  []string `json:"context_after,omitempty"`
}

// FileCount records the number of matches in one file for OutputModeCount.
type FileCount struct {
	Path  string `json:"path"`
	Count int    `json:"count"`
}

// Result contains bounded matches, file paths, or per-file counts and the engine that produced them.
// Count equals len(Matches) in matches mode, len(Files) in files mode, and the sum of
// FileCounts[i].Count in count mode.
type Result struct {
	Matches    []Match     `json:"matches,omitempty"`
	Files      []string    `json:"files,omitempty"`
	FileCounts []FileCount `json:"file_counts,omitempty"`
	OutputMode string      `json:"output_mode,omitempty"`
	Count      int         `json:"count"`
	Truncated  bool        `json:"truncated"`
	Engine     string      `json:"engine"`
}

// Searcher searches one workspace root.
type Searcher struct {
	root         string
	rgPath       string
	maxResults   int
	maxFileBytes int64
	maxFiles     int
	hostMode     func() bool
}

// SetHostMode registers a dynamic check for execution_mode == "host".
func (s *Searcher) SetHostMode(fn func() bool) {
	s.hostMode = fn
}

func (s *Searcher) isHostMode() bool {
	return s.hostMode != nil && s.hostMode()
}

// New creates a Searcher rooted at workspaceRoot.
func New(workspaceRoot string) (*Searcher, error) {
	return NewWithOptions(workspaceRoot, Options{})
}

// NewWithOptions creates a Searcher with explicit limits.
func NewWithOptions(workspaceRoot string, opts Options) (*Searcher, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, errors.New("workspace root is required")
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("workspace root must be a directory")
	}
	s := &Searcher{
		root:         root,
		maxResults:   opts.MaxResults,
		maxFileBytes: opts.MaxFileBytes,
		maxFiles:     opts.MaxFiles,
	}
	if s.maxResults <= 0 {
		s.maxResults = defaultMaxResults
	}
	if s.maxResults > maxResultsLimit {
		s.maxResults = maxResultsLimit
	}
	if s.maxFileBytes <= 0 {
		s.maxFileBytes = defaultMaxFileSize
	}
	if s.maxFiles <= 0 {
		s.maxFiles = defaultMaxFiles
	}
	if !opts.DisableRipgrep {
		if opts.RipgrepPath != "" {
			s.rgPath = opts.RipgrepPath
		} else if path, err := exec.LookPath("rg"); err == nil {
			s.rgPath = path
		}
	}
	return s, nil
}

// Root returns the canonical workspace root.
func (s *Searcher) Root() string { return s.root }

// Call dispatches symbol_search and consolidated file_search queries.
func (s *Searcher) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "symbol_search" && name != "file_search" {
		return nil, fmt.Errorf("unknown search tool %q", name)
	}
	text := argutil.Str(args, "query", argutil.Str(args, "pattern", argutil.Str(args, "text", "")))
	defaultMode := ModeAuto
	defaultCase := false
	if name == "file_search" && argutil.Str(args, "query", "") == "" && len(stringList(args["kinds"])) == 0 {
		defaultMode = ModeText
		defaultCase = true
	}
	caseSensitive := defaultCase
	if _, hasCS := args["case_sensitive"]; hasCS {
		caseSensitive = argutil.Bool(args, "case_sensitive", defaultCase)
	}
	outputMode := argutil.Str(args, "output_mode", OutputModeMatches)
	query := Query{
		Text:          text,
		Regex:         argutil.Bool(args, "regex", false),
		CaseSensitive: caseSensitive,
		Mode:          argutil.Str(args, "mode", defaultMode),
		Kinds:         stringList(args["kinds"]),
		Extensions:    stringList(args["extensions"]),
		Glob:          argutil.Str(args, "glob", ""),
		Path:          argutil.Str(args, "path", ""),
		MaxResults:    argutil.Int(args, "max_results", 0, 0, maxResultsLimit),
		ContextLines:  argutil.Int(args, "context_lines", 0, 0, maxContextLines),
		OutputMode:    outputMode,
	}
	res, err := s.SymbolSearch(ctx, query)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"ok":          true,
		"output_mode": res.OutputMode,
		"count":       res.Count,
		"truncated":   res.Truncated,
		"engine":      res.Engine,
	}
	switch res.OutputMode {
	case OutputModeFiles:
		out["files"] = res.Files
	case OutputModeCount:
		out["file_counts"] = res.FileCounts
	default:
		out["matches"] = res.Matches
	}
	return out, nil
}

func stringList(raw any) []string {
	if s, ok := raw.(string); ok {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		parts := strings.Split(s, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	list := argutil.StrSlice(map[string]any{"v": raw}, "v")
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if strings.TrimSpace(item) != "" {
			out = append(out, item)
		}
	}
	return out
}

func normalizeOutputMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return OutputModeMatches, nil
	}
	switch mode {
	case OutputModeMatches, OutputModeFiles, OutputModeCount:
		return mode, nil
	default:
		return "", fmt.Errorf("unsupported output_mode %q (want matches, files, or count)", raw)
	}
}

func clampContextLines(n int) int {
	if n <= 0 {
		return 0
	}
	if n > maxContextLines {
		return maxContextLines
	}
	return n
}

// SymbolSearch runs a bounded symbol or text search.
func (s *Searcher) SymbolSearch(ctx context.Context, q Query) (Result, error) {
	if strings.TrimSpace(q.Text) == "" {
		return Result{}, errors.New("query is required")
	}
	mode := strings.ToLower(strings.TrimSpace(q.Mode))
	if mode == "" {
		mode = ModeAuto
	}
	if mode != ModeAuto && mode != ModeGo && mode != ModeText {
		return Result{}, fmt.Errorf("unsupported search mode %q", mode)
	}
	outputMode, err := normalizeOutputMode(q.OutputMode)
	if err != nil {
		return Result{}, err
	}
	q.OutputMode = outputMode
	q.ContextLines = clampContextLines(q.ContextLines)

	limit := q.MaxResults
	if limit <= 0 {
		limit = s.maxResults
	}
	if limit > maxResultsLimit {
		limit = maxResultsLimit
	}
	q.Extensions = normalizeExtensions(q.Extensions)

	searchRoot, relPath, err := s.resolveSearchPath(q.Path)
	if err != nil {
		return Result{}, err
	}
	matcher, re, err := buildMatcher(q)
	if err != nil {
		return Result{}, err
	}

	if mode == ModeAuto || mode == ModeGo {
		if len(q.Extensions) == 0 || containsString(q.Extensions, ".go") {
			res, err := s.goSymbols(ctx, q, matcher, searchRoot, relPath, limit)
			if err != nil {
				return Result{}, err
			}
			finalizeResult(&res, outputMode)
			if res.Count > 0 || mode == ModeGo {
				res.Engine = "go-ast"
				return res, nil
			}
		}
	}

	res, err := s.textSearch(ctx, q, re, searchRoot, relPath, limit)
	if err != nil {
		return Result{}, err
	}
	finalizeResult(&res, outputMode)
	return res, nil
}

func finalizeResult(res *Result, outputMode string) {
	res.OutputMode = outputMode
	switch outputMode {
	case OutputModeFiles:
		if res.Files == nil {
			res.Files = []string{}
		}
		sort.Strings(res.Files)
		res.Matches = nil
		res.FileCounts = nil
		res.Count = len(res.Files)
	case OutputModeCount:
		if res.FileCounts == nil {
			res.FileCounts = []FileCount{}
		}
		sort.SliceStable(res.FileCounts, func(i, j int) bool {
			return res.FileCounts[i].Path < res.FileCounts[j].Path
		})
		total := 0
		for _, fc := range res.FileCounts {
			total += fc.Count
		}
		res.Matches = nil
		res.Files = nil
		res.Count = total
	default:
		if res.Matches == nil {
			res.Matches = []Match{}
		}
		sortMatches(res.Matches)
		res.Files = nil
		res.FileCounts = nil
		res.Count = len(res.Matches)
	}
}

func (s *Searcher) resolveSearchPath(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "." {
		return s.root, ".", nil
	}
	isHost := s.isHostMode()
	resolved, err := hostpath.Resolve(s.root, raw, isHost)
	if err != nil {
		return "", "", fmt.Errorf("path %q: %w", raw, err)
	}
	if isHost {
		if rel, rErr := filepath.Rel(s.root, resolved); rErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return resolved, rel, nil
		}
		return resolved, resolved, nil
	}
	rel, err := filepath.Rel(s.root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q escapes workspace root", raw)
	}
	return resolved, rel, nil
}

func normalizeExtensions(exts []string) []string {
	out := make([]string, 0, len(exts))
	for _, ext := range exts {
		ext = strings.ToLower(strings.TrimSpace(ext))
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		out = append(out, ext)
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func buildMatcher(q Query) (func(string) bool, *regexp.Regexp, error) {
	if q.Regex {
		pattern := q.Text
		if !q.CaseSensitive {
			pattern = "(?i)" + pattern
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid search pattern: %w", err)
		}
		return re.MatchString, re, nil
	}
	if q.CaseSensitive {
		return func(name string) bool { return strings.Contains(name, q.Text) }, nil, nil
	}
	lower := strings.ToLower(q.Text)
	return func(name string) bool { return strings.Contains(strings.ToLower(name), lower) }, nil, nil
}

func matchesKind(kind string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, want := range allowed {
		want = strings.ToLower(strings.TrimSpace(want))
		if want == kind {
			return true
		}
		if want == "type" && (kind == "struct" || kind == "interface") {
			return true
		}
		if want == "function" && kind == "func" {
			return true
		}
	}
	return false
}

func matchesExtension(path string, exts []string) bool {
	if len(exts) == 0 {
		return true
	}
	return containsString(exts, strings.ToLower(filepath.Ext(path)))
}

func skipDir(name string) bool {
	if ignoredDirSet[name] {
		return true
	}
	return strings.HasPrefix(name, ignoredDirPrefix)
}

func ripgrepExcludeGlobs() []string {
	globs := make([]string, 0, (len(ignoredDirNames)+1)*2)
	for _, dir := range ignoredDirNames {
		globs = append(globs, "--glob", "!"+dir+"/**")
	}
	globs = append(globs, "--glob", "!"+ignoredDirPrefix+"*/**")
	return globs
}

func (s *Searcher) goSymbols(ctx context.Context, q Query, match func(string) bool, searchRoot, relPath string, limit int) (Result, error) {
	fset := token.NewFileSet()
	result := Result{
		Matches:    make([]Match, 0, min(limit, 32)),
		OutputMode: q.OutputMode,
	}
	files := 0
	walkErr := filepath.WalkDir(searchRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == searchRoot {
				return err
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if path != searchRoot && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !strings.EqualFold(filepath.Ext(path), ".go") || !matchesExtension(path, q.Extensions) || !matchesGlob(path, s.root, q.Glob) {
			return nil
		}
		files++
		if files > s.maxFiles {
			result.Truncated = true
			return errStopWalk
		}
		info, err := d.Info()
		if err != nil || info.Size() > s.maxFileBytes {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		file, err := parser.ParseFile(fset, path, data, parser.SkipObjectResolution)
		if err != nil || file == nil {
			return nil
		}
		resultPath, ok := s.formatResultPath(path)
		if !ok {
			return nil
		}
		lines := strings.Split(string(data), "\n")
		fileMatchCount := 0
		stopFile := false
		add := func(name, kind string, pos token.Position, signature string) bool {
			if !match(name) || !matchesKind(kind, q.Kinds) {
				return true
			}
			switch q.OutputMode {
			case OutputModeFiles:
				if len(result.Files) >= limit {
					result.Truncated = true
					return false
				}
				result.Files = append(result.Files, resultPath)
				stopFile = true
				return true
			case OutputModeCount:
				fileMatchCount++
				return true
			default:
				m := Match{
					Path:      resultPath,
					Kind:      kind,
					Symbol:    name,
					Line:      pos.Line,
					Column:    pos.Column,
					Snippet:   snippetAt(lines, pos.Line),
					Signature: signature,
				}
				if q.ContextLines > 0 {
					m.ContextBefore, m.ContextAfter = extractContext(lines, pos.Line, q.ContextLines)
				}
				result.Matches = append(result.Matches, m)
				if len(result.Matches) >= limit {
					result.Truncated = true
					return false
				}
				return true
			}
		}
		for _, decl := range file.Decls {
			if stopFile {
				break
			}
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				kind := "func"
				name := decl.Name.Name
				if decl.Recv != nil {
					kind = "method"
					if recv := receiverName(decl.Recv); recv != "" {
						name = recv + "." + name
					}
				}
				if !add(name, kind, fset.Position(decl.Name.Pos()), firstLine(lines, fset.Position(decl.Pos()).Line)) {
					return errStopWalk
				}
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					if stopFile {
						break
					}
					switch spec := spec.(type) {
					case *ast.TypeSpec:
						kind := "type"
						switch spec.Type.(type) {
						case *ast.StructType:
							kind = "struct"
						case *ast.InterfaceType:
							kind = "interface"
						}
						if !add(spec.Name.Name, kind, fset.Position(spec.Name.Pos()), firstLine(lines, fset.Position(spec.Pos()).Line)) {
							return errStopWalk
						}
					case *ast.ValueSpec:
						kind := "var"
						if decl.Tok == token.CONST {
							kind = "const"
						}
						for _, ident := range spec.Names {
							if stopFile {
								break
							}
							if !add(ident.Name, kind, fset.Position(ident.Pos()), firstLine(lines, fset.Position(spec.Pos()).Line)) {
								return errStopWalk
							}
						}
					}
				}
			}
		}
		if q.OutputMode == OutputModeCount && fileMatchCount > 0 {
			if len(result.FileCounts) >= limit {
				result.Truncated = true
				return errStopWalk
			}
			result.FileCounts = append(result.FileCounts, FileCount{
				Path:  resultPath,
				Count: fileMatchCount,
			})
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errStopWalk) && !errors.Is(walkErr, context.Canceled) && !errors.Is(walkErr, context.DeadlineExceeded) {
		return Result{}, walkErr
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	_ = relPath
	return result, nil
}

func receiverName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	switch typ := recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if ident, ok := typ.X.(*ast.Ident); ok {
			return ident.Name
		}
	case *ast.Ident:
		return typ.Name
	case *ast.IndexExpr:
		if ident, ok := typ.X.(*ast.Ident); ok {
			return ident.Name
		}
	case *ast.IndexListExpr:
		if ident, ok := typ.X.(*ast.Ident); ok {
			return ident.Name
		}
	}
	return ""
}

func firstLine(lines []string, line int) string {
	if line < 1 || line > len(lines) {
		return ""
	}
	return clip(strings.TrimSpace(strings.TrimSuffix(lines[line-1], "\r")), 300)
}

func snippetAt(lines []string, line int) string {
	return firstLine(lines, line)
}

func extractContext(lines []string, lineNum, n int) ([]string, []string) {
	if n <= 0 || lineNum < 1 || lineNum > len(lines) {
		return nil, nil
	}
	start := max(0, lineNum-1-n)
	end := lineNum - 1
	var before []string
	if start < end {
		before = make([]string, 0, end-start)
		for i := start; i < end; i++ {
			before = append(before, clip(strings.TrimSuffix(lines[i], "\r"), 300))
		}
	}
	afterStart := lineNum
	afterEnd := min(len(lines), lineNum+n)
	var after []string
	if afterStart < afterEnd {
		after = make([]string, 0, afterEnd-afterStart)
		for i := afterStart; i < afterEnd; i++ {
			after = append(after, clip(strings.TrimSuffix(lines[i], "\r"), 300))
		}
	}
	return before, after
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return safefs.TruncateUTF8(s, max) + "..."
}

func (s *Searcher) textSearch(ctx context.Context, q Query, re *regexp.Regexp, searchRoot, relPath string, limit int) (Result, error) {
	if s.rgPath != "" {
		res, err := s.ripgrepSearch(ctx, q, re, relPath, limit)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
	}
	return s.nativeSearch(ctx, q, re, searchRoot, limit)
}

func (s *Searcher) ripgrepSearch(ctx context.Context, q Query, _ *regexp.Regexp, relPath string, limit int) (Result, error) {
	args := []string{
		"--no-config",
		"--color", "never",
		"--no-messages",
		"--max-filesize", fmt.Sprintf("%d", s.maxFileBytes),
	}
	switch q.OutputMode {
	case OutputModeFiles:
		args = append(args, "--files-with-matches", "--with-filename")
	case OutputModeCount:
		args = append(args, "--count-matches", "--with-filename")
	default:
		args = append(args, "--json", "--max-count", fmt.Sprintf("%d", limit+1))
	}
	args = append(args, ripgrepExcludeGlobs()...)
	if !q.Regex {
		args = append(args, "-F")
	}
	if q.CaseSensitive {
		args = append(args, "-s")
	} else {
		args = append(args, "-i")
	}
	for _, ext := range q.Extensions {
		args = append(args, "--glob", "*"+ext)
	}
	if strings.TrimSpace(q.Glob) != "" {
		args = append(args, "--glob", strings.TrimSpace(q.Glob))
	}
	args = append(args, "-e", q.Text, "--")
	if relPath == "" || relPath == "." {
		args = append(args, ".")
	} else {
		args = append(args, relPath)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	cmd := exec.CommandContext(runCtx, s.rgPath, args...)
	cmd.Dir = s.root
	baseEnv := os.Environ()
	filteredEnv := make([]string, 0, len(baseEnv))
	for _, entry := range baseEnv {
		if strings.HasPrefix(entry, "RIPGREP_CONFIG_PATH=") {
			continue
		}
		filteredEnv = append(filteredEnv, entry)
	}
	cmd.Env = filteredEnv
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, fmt.Errorf("ripgrep stdout pipe: %w", err)
	}
	stderr := safefs.NewLimitedBuffer(64 << 10)
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("ripgrep start: %w", err)
	}

	res := Result{
		Engine:     "ripgrep",
		OutputMode: q.OutputMode,
	}
	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)

	earlyStop := false
	switch q.OutputMode {
	case OutputModeFiles:
		res.Files = make([]string, 0, min(limit, 32))
		seen := make(map[string]bool)
		for scanner.Scan() {
			rawPath := strings.TrimSpace(scanner.Text())
			if rawPath == "" {
				continue
			}
			formatted, ok := s.formatResultPath(rawPath)
			if !ok || seen[formatted] {
				continue
			}
			if len(res.Files) >= limit {
				res.Truncated = true
				earlyStop = true
				cancelRun()
				break
			}
			seen[formatted] = true
			res.Files = append(res.Files, formatted)
		}
	case OutputModeCount:
		res.FileCounts = make([]FileCount, 0, min(limit, 32))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			idx := strings.LastIndexByte(line, ':')
			if idx <= 0 || idx+1 >= len(line) {
				continue
			}
			n, convErr := strconv.Atoi(line[idx+1:])
			if convErr != nil || n <= 0 {
				continue
			}
			formatted, ok := s.formatResultPath(line[:idx])
			if !ok {
				continue
			}
			if len(res.FileCounts) >= limit {
				res.Truncated = true
				earlyStop = true
				cancelRun()
				break
			}
			res.FileCounts = append(res.FileCounts, FileCount{
				Path:  formatted,
				Count: n,
			})
		}
	default:
		res.Matches = make([]Match, 0, min(limit, 32))
		var lineCache map[string][]string
		if q.ContextLines > 0 {
			lineCache = make(map[string][]string)
		}
		for scanner.Scan() {
			raw := scanner.Bytes()
			var event struct {
				Type string `json:"type"`
				Data struct {
					Path struct {
						Text string `json:"text"`
					} `json:"path"`
					Lines struct {
						Text string `json:"text"`
					} `json:"lines"`
					LineNumber int `json:"line_number"`
					Submatches []struct {
						Start int `json:"start"`
						Match struct {
							Text string `json:"text"`
						} `json:"match"`
					} `json:"submatches"`
				} `json:"data"`
			}
			if json.Unmarshal(raw, &event) != nil || event.Type != "match" {
				continue
			}
			formatted, ok := s.formatResultPath(event.Data.Path.Text)
			if !ok {
				continue
			}
			text := strings.TrimSuffix(event.Data.Lines.Text, "\n")
			text = strings.TrimSuffix(text, "\r")
			submatches := event.Data.Submatches
			if len(submatches) == 0 {
				submatches = append(submatches, struct {
					Start int `json:"start"`
					Match struct {
						Text string `json:"text"`
					} `json:"match"`
				}{})
			}
			var fileLines []string
			if q.ContextLines > 0 {
				fileLines = s.loadCachedLines(lineCache, event.Data.Path.Text)
			}
			for _, sub := range submatches {
				if len(res.Matches) >= limit {
					res.Truncated = true
					earlyStop = true
					cancelRun()
					break
				}
				column := 1
				if sub.Start > 0 && sub.Start <= len(text) {
					column = utf8.RuneCountInString(text[:sub.Start]) + 1
				}
				m := Match{
					Path:    formatted,
					Kind:    "text",
					Symbol:  sub.Match.Text,
					Line:    event.Data.LineNumber,
					Column:  column,
					Snippet: clip(strings.TrimSpace(text), 300),
				}
				if q.ContextLines > 0 && len(fileLines) > 0 {
					m.ContextBefore, m.ContextAfter = extractContext(fileLines, event.Data.LineNumber, q.ContextLines)
				}
				res.Matches = append(res.Matches, m)
			}
			if earlyStop {
				break
			}
		}
	}

	scanErr := scanner.Err()
	if earlyStop {
		_ = stdoutPipe.Close()
	}
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	if earlyStop {
		return res, nil
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 1 {
			return res, nil
		}
		return Result{}, fmt.Errorf("ripgrep: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	if scanErr != nil && len(res.Matches) == 0 && len(res.Files) == 0 && len(res.FileCounts) == 0 {
		return Result{}, scanErr
	}
	return res, nil
}

func (s *Searcher) loadCachedLines(cache map[string][]string, rawPath string) []string {
	if lines, ok := cache[rawPath]; ok {
		return lines
	}
	full, err := safefs.ResolveConfined(s.root, rawPath)
	if err != nil {
		cache[rawPath] = nil
		return nil
	}
	data, err := safefs.ReadFileNoFollow(full, s.maxFileBytes)
	if err != nil {
		cache[rawPath] = nil
		return nil
	}
	lines := strings.Split(string(data), "\n")
	cache[rawPath] = lines
	return lines
}

func (s *Searcher) formatResultPath(raw string) (string, bool) {
	cleaned := filepath.Clean(filepath.FromSlash(strings.TrimPrefix(raw, "./")))
	if cleaned == "" || cleaned == "." {
		return "", false
	}
	abs := cleaned
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(s.root, cleaned)
	}
	abs = filepath.Clean(abs)
	checkAbs := abs
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		checkAbs = filepath.Clean(resolved)
	}
	harnessDir := filepath.Join(s.root, ".harness")
	if resolvedHarness, err := filepath.EvalSymlinks(harnessDir); err == nil {
		harnessDir = filepath.Clean(resolvedHarness)
	}
	if checkAbs == harnessDir || strings.HasPrefix(checkAbs, harnessDir+string(filepath.Separator)) {
		return "", false
	}
	if rel, err := filepath.Rel(s.root, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		if rel == "." {
			return "", false
		}
		return filepath.ToSlash(rel), true
	}
	if !s.isHostMode() {
		return "", false
	}
	return filepath.ToSlash(abs), true
}

func (s *Searcher) nativeSearch(ctx context.Context, q Query, re *regexp.Regexp, searchRoot string, limit int) (Result, error) {
	res := Result{
		Matches:    make([]Match, 0, min(limit, 32)),
		Engine:     "native",
		OutputMode: q.OutputMode,
	}
	files := 0
	lowerNeedle := strings.ToLower(q.Text)
	var ciFallbackRe *regexp.Regexp
	if !q.Regex && !q.CaseSensitive {
		ciFallbackRe, _ = regexp.Compile("(?i)" + regexp.QuoteMeta(q.Text))
	}
	walkErr := filepath.WalkDir(searchRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == searchRoot {
				return err
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if path != searchRoot && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !matchesExtension(path, q.Extensions) || !matchesGlob(path, s.root, q.Glob) {
			return nil
		}
		files++
		if files > s.maxFiles {
			res.Truncated = true
			return errStopWalk
		}
		info, err := d.Info()
		if err != nil || info.Size() > s.maxFileBytes {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		if bytes.IndexByte(data[:min(len(data), 8192)], 0) >= 0 {
			return nil
		}
		resultPath, ok := s.formatResultPath(path)
		if !ok {
			return nil
		}
		lines := strings.Split(string(data), "\n")
		fileMatchCount := 0
		for i, line := range lines {
			line = strings.TrimSuffix(line, "\r")
			var starts []int
			if q.Regex {
				for _, loc := range re.FindAllStringIndex(line, -1) {
					starts = append(starts, loc[0])
					if q.OutputMode == OutputModeMatches && len(starts) >= limit {
						break
					}
				}
			} else {
				if !q.CaseSensitive && ciFallbackRe != nil && len(strings.ToLower(line)) != len(line) {
					for _, loc := range ciFallbackRe.FindAllStringIndex(line, -1) {
						starts = append(starts, loc[0])
						if q.OutputMode == OutputModeMatches && len(starts) >= limit {
							break
						}
					}
				} else {
					searchIn := line
					needle := q.Text
					if !q.CaseSensitive {
						searchIn = strings.ToLower(line)
						needle = lowerNeedle
					}
					offset := 0
					for {
						idx := strings.Index(searchIn[offset:], needle)
						if idx < 0 {
							break
						}
						idx += offset
						starts = append(starts, idx)
						offset = idx + max(1, len(needle))
						if q.OutputMode == OutputModeMatches && len(starts) >= limit {
							break
						}
					}
				}
			}
			if len(starts) == 0 {
				continue
			}
			switch q.OutputMode {
			case OutputModeFiles:
				if len(res.Files) >= limit {
					res.Truncated = true
					return errStopWalk
				}
				res.Files = append(res.Files, resultPath)
				return nil
			case OutputModeCount:
				fileMatchCount += len(starts)
			default:
				for _, start := range starts {
					if start < 0 || start > len(line) || (start < len(line) && !utf8.RuneStart(line[start])) {
						continue
					}
					if len(res.Matches) >= limit {
						res.Truncated = true
						return errStopWalk
					}
					m := Match{
						Path:    resultPath,
						Kind:    "text",
						Symbol:  q.Text,
						Line:    i + 1,
						Column:  utf8.RuneCountInString(line[:start]) + 1,
						Snippet: clip(strings.TrimSpace(line), 300),
					}
					if q.ContextLines > 0 {
						m.ContextBefore, m.ContextAfter = extractContext(lines, i+1, q.ContextLines)
					}
					res.Matches = append(res.Matches, m)
				}
			}
		}
		if q.OutputMode == OutputModeCount && fileMatchCount > 0 {
			if len(res.FileCounts) >= limit {
				res.Truncated = true
				return errStopWalk
			}
			res.FileCounts = append(res.FileCounts, FileCount{
				Path:  resultPath,
				Count: fileMatchCount,
			})
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errStopWalk) && !errors.Is(walkErr, context.Canceled) && !errors.Is(walkErr, context.DeadlineExceeded) {
		return Result{}, walkErr
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return res, nil
}

func sortMatches(matches []Match) {
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].Path != matches[j].Path {
			return matches[i].Path < matches[j].Path
		}
		if matches[i].Line != matches[j].Line {
			return matches[i].Line < matches[j].Line
		}
		if matches[i].Column != matches[j].Column {
			return matches[i].Column < matches[j].Column
		}
		return matches[i].Symbol < matches[j].Symbol
	})
}

func matchesGlob(absPath, root, glob string) bool {
	glob = strings.TrimSpace(glob)
	if glob == "" {
		return true
	}
	rel := absPath
	if r, err := filepath.Rel(root, absPath); err == nil {
		rel = filepath.ToSlash(r)
	}
	if !strings.ContainsRune(glob, '/') {
		ok, _ := filepath.Match(glob, filepath.Base(rel))
		return ok
	}
	parts := strings.Split(rel, "/")
	positions := make([]bool, len(parts)+1)
	positions[0] = true
	for pattern := range strings.SplitSeq(filepath.ToSlash(glob), "/") {
		if pattern == "**" {
			for i := 1; i < len(positions); i++ {
				positions[i] = positions[i] || positions[i-1]
			}
			continue
		}
		for i := len(parts); i > 0; i-- {
			matched, _ := filepath.Match(pattern, parts[i-1])
			positions[i] = positions[i-1] && matched
		}
		positions[0] = false
	}
	return positions[len(parts)]
}
