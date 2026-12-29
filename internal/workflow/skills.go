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

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/internal/quarantine"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	maxCompactSkillDescriptionRunes      = 220
	maxTightCompactSkillDescriptionRunes = 80
	quarantinedSkillDescription          = "[redacted: quarantined]"
)

func compactSkillDescription(desc string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(desc), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(collapsed) <= maxRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	cut := maxRunes - 3
	// Prefer breaking cleanly on a space near the end of the window.
	for i := cut; i > cut-32 && i > 0; i-- {
		if runes[i] == ' ' {
			cut = i
			break
		}
	}
	return strings.TrimRight(string(runes[:cut]), " ,;:-") + "..."
}

type skillRoot struct {
	dir      string
	scope    string
	source   string
	external bool
}

func (ws workspaceService) userHome() string {
	if ws.m.homeDir != "" {
		return ws.m.homeDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

// skillRoots returns all skill discovery roots ordered from highest to lowest precedence:
// project/skills > project/.pi/skills > project/.agents/skills > project/.claude/skills >
// project/.codex/skills > project/.cursor/skills > workspace/* > ~/.pi/agent/skills >
// ~/.agents/skills > ~/.claude/skills > ~/.codex/skills > ~/.cursor/skills.
func (ws workspaceService) skillRoots(root string) []skillRoot {
	roots := make([]skillRoot, 0, 15)
	if root != "." {
		ext := filepath.IsAbs(root) || !filepath.IsLocal(root)
		roots = append(roots,
			skillRoot{dir: filepath.Join(root, "skills"), scope: "project", source: "project_skills", external: ext},
			skillRoot{dir: filepath.Join(root, ".pi", "skills"), scope: "project", source: "project_pi_skills", external: ext},
			skillRoot{dir: filepath.Join(root, ".agents", "skills"), scope: "project", source: "project_agents_skills", external: ext},
			skillRoot{dir: filepath.Join(root, ".claude", "skills"), scope: "project", source: "project_claude_skills", external: ext},
			skillRoot{dir: filepath.Join(root, ".codex", "skills"), scope: "project", source: "project_codex_skills", external: ext},
			skillRoot{dir: filepath.Join(root, ".cursor", "skills"), scope: "project", source: "project_cursor_skills", external: ext},
		)
	}
	roots = append(roots,
		skillRoot{dir: "skills", scope: "workspace", source: "workspace_skills"},
		skillRoot{dir: filepath.Join(".pi", "skills"), scope: "workspace", source: "workspace_pi_skills"},
		skillRoot{dir: filepath.Join(".agents", "skills"), scope: "workspace", source: "workspace_agents_skills"},
		skillRoot{dir: filepath.Join(".claude", "skills"), scope: "workspace", source: "workspace_claude_skills"},
		skillRoot{dir: filepath.Join(".codex", "skills"), scope: "workspace", source: "workspace_codex_skills"},
		skillRoot{dir: filepath.Join(".cursor", "skills"), scope: "workspace", source: "workspace_cursor_skills"},
	)
	if home := ws.userHome(); home != "" {
		roots = append(roots,
			skillRoot{dir: filepath.Join(home, ".pi", "agent", "skills"), scope: "user", source: "user_pi_skills", external: true},
			skillRoot{dir: filepath.Join(home, ".agents", "skills"), scope: "user", source: "user_agents_skills", external: true},
			skillRoot{dir: filepath.Join(home, ".claude", "skills"), scope: "user", source: "user_claude_skills", external: true},
			skillRoot{dir: filepath.Join(home, ".codex", "skills"), scope: "user", source: "user_codex_skills", external: true},
			skillRoot{dir: filepath.Join(home, ".cursor", "skills"), scope: "user", source: "user_cursor_skills", external: true},
		)
	}
	return roots
}

type blockChomp int

const (
	chompClip blockChomp = iota
	chompStrip
	chompKeep
)

type blockScalarSpec struct {
	folded bool
	chomp  blockChomp
	indent int
}

func parseBlockScalarHeader(raw string) (blockScalarSpec, bool) {
	if len(raw) == 0 || (raw[0] != '>' && raw[0] != '|') {
		return blockScalarSpec{}, false
	}
	spec := blockScalarSpec{folded: raw[0] == '>'}
	rest := raw[1:]
	hasChomp := false
	hasIndent := false
	idx := 0
	for idx < len(rest) {
		ch := rest[idx]
		if ch == ' ' || ch == '\t' {
			break
		}
		if (ch == '-' || ch == '+') && !hasChomp {
			hasChomp = true
			if ch == '-' {
				spec.chomp = chompStrip
			} else {
				spec.chomp = chompKeep
			}
			idx++
			continue
		}
		if ch >= '1' && ch <= '9' && !hasIndent {
			hasIndent = true
			spec.indent = int(ch - '0')
			idx++
			continue
		}
		return blockScalarSpec{}, false
	}
	tail := strings.TrimSpace(rest[idx:])
	if tail != "" && tail[0] != '#' {
		return blockScalarSpec{}, false
	}
	return spec, true
}

func leadingSpaces(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

func isMoreIndented(s string) bool {
	return len(s) > 0 && (s[0] == ' ' || s[0] == '\t')
}

func foldBlockLines(lines []string) string {
	var b strings.Builder
	i := 0
	for i < len(lines) && lines[i] == "" {
		b.WriteByte('\n')
		i++
	}
	for i < len(lines) {
		line := lines[i]
		b.WriteString(line)
		i++
		if i >= len(lines) {
			break
		}
		emptyCount := 0
		for i < len(lines) && lines[i] == "" {
			emptyCount++
			i++
		}
		if i >= len(lines) {
			break
		}
		next := lines[i]
		if isMoreIndented(line) || isMoreIndented(next) {
			b.WriteByte('\n')
			for range emptyCount {
				b.WriteByte('\n')
			}
		} else if emptyCount > 0 {
			for range emptyCount {
				b.WriteByte('\n')
			}
		} else {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func parseBlockScalar(lines []string, start int, spec blockScalarSpec) (string, int) {
	blockIndent := spec.indent
	var rawLines []string
	j := start
	for j < len(lines) {
		line := lines[j]
		if line == "---" {
			break
		}
		lead := leadingSpaces(line)
		if lead == len(line) {
			if blockIndent > 0 && len(line) > blockIndent {
				rawLines = append(rawLines, line[blockIndent:])
			} else {
				rawLines = append(rawLines, "")
			}
			j++
			continue
		}
		if blockIndent == 0 {
			if lead == 0 {
				break
			}
			blockIndent = lead
		} else if lead < blockIndent {
			break
		}
		rawLines = append(rawLines, line[blockIndent:])
		j++
	}

	end := len(rawLines)
	trailingEmpty := 0
	for end > 0 && rawLines[end-1] == "" {
		end--
		trailingEmpty++
	}
	contentLines := rawLines[:end]
	if len(contentLines) == 0 {
		if spec.chomp == chompKeep {
			return strings.Repeat("\n", trailingEmpty), j
		}
		return "", j
	}

	var body string
	if spec.folded {
		body = foldBlockLines(contentLines)
	} else {
		body = strings.Join(contentLines, "\n")
	}

	switch spec.chomp {
	case chompStrip:
		return body, j
	case chompKeep:
		return body + "\n" + strings.Repeat("\n", trailingEmpty), j
	default:
		return body + "\n", j
	}
}

func validateScalarTrailing(rest string) error {
	if rest == "" {
		return nil
	}
	trimmed := strings.TrimLeft(rest, " \t")
	if trimmed == "" {
		return nil
	}
	if trimmed[0] == '#' && len(trimmed) < len(rest) {
		return nil
	}
	return fmt.Errorf("invalid YAML frontmatter: unexpected trailing content %q", trimmed)
}

func parseDoubleQuotedScalar(raw string) (string, error) {
	var b strings.Builder
	escaped := false
	for i := 1; i < len(raw); i++ {
		ch := raw[i]
		if escaped {
			switch ch {
			case '"', '\\', '/':
				b.WriteByte(ch)
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte('\\')
				b.WriteByte(ch)
			}
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			if err := validateScalarTrailing(raw[i+1:]); err != nil {
				return "", err
			}
			return b.String(), nil
		}
		b.WriteByte(ch)
	}
	return "", errors.New("invalid YAML frontmatter: unclosed double-quoted string")
}

func parseSingleQuotedScalar(raw string) (string, error) {
	var b strings.Builder
	for i := 1; i < len(raw); i++ {
		if raw[i] == '\'' {
			if i+1 < len(raw) && raw[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			if err := validateScalarTrailing(raw[i+1:]); err != nil {
				return "", err
			}
			return b.String(), nil
		}
		b.WriteByte(raw[i])
	}
	return "", errors.New("invalid YAML frontmatter: unclosed single-quoted string")
}

func parseFlowCollection(lines []string, startIdx int, initial string) (string, int, error) {
	kind := "flow sequence"
	if initial[0] == '{' {
		kind = "flow mapping"
	}
	var stack []byte
	inDouble := false
	inSingle := false
	escaped := false

	scanChunk := func(chunk string) (int, bool, error) {
		for i := 0; i < len(chunk); i++ {
			ch := chunk[i]
			if inDouble {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
				if ch == '"' {
					inDouble = false
				}
				continue
			}
			if inSingle {
				if ch == '\'' {
					if i+1 < len(chunk) && chunk[i+1] == '\'' {
						i++
						continue
					}
					inSingle = false
				}
				continue
			}
			switch ch {
			case '"':
				inDouble = true
			case '\'':
				inSingle = true
			case '#':
				if i == 0 || chunk[i-1] == ' ' || chunk[i-1] == '\t' {
					return len(chunk), false, nil
				}
			case '[', '{':
				stack = append(stack, ch)
			case ']', '}':
				if len(stack) == 0 {
					return i, false, fmt.Errorf("invalid YAML frontmatter: unexpected closing %q", ch)
				}
				open := stack[len(stack)-1]
				if (open == '[' && ch != ']') || (open == '{' && ch != '}') {
					return i, false, fmt.Errorf("invalid YAML frontmatter: mismatched flow delimiter %q for %q", ch, open)
				}
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					return i + 1, true, nil
				}
			}
		}
		return len(chunk), false, nil
	}

	pos, done, err := scanChunk(initial)
	if err != nil {
		return kind, startIdx, err
	}
	if done {
		if err := validateScalarTrailing(initial[pos:]); err != nil {
			return kind, startIdx, err
		}
		return kind, startIdx, nil
	}
	if inDouble {
		return kind, startIdx, errors.New("invalid YAML frontmatter: unclosed double-quoted string in flow collection")
	}
	if inSingle {
		return kind, startIdx, errors.New("invalid YAML frontmatter: unclosed single-quoted string in flow collection")
	}

	for j := startIdx + 1; j < len(lines); j++ {
		if lines[j] == "---" {
			break
		}
		pos, done, err = scanChunk(lines[j])
		if err != nil {
			return kind, j, err
		}
		if done {
			if err := validateScalarTrailing(lines[j][pos:]); err != nil {
				return kind, j, err
			}
			return kind, j, nil
		}
		if inDouble {
			return kind, j, errors.New("invalid YAML frontmatter: unclosed double-quoted string in flow collection")
		}
		if inSingle {
			return kind, j, errors.New("invalid YAML frontmatter: unclosed single-quoted string in flow collection")
		}
	}

	if stack[len(stack)-1] == '{' {
		return kind, startIdx, errors.New("invalid YAML frontmatter: unclosed flow mapping '{'")
	}
	return kind, startIdx, errors.New("invalid YAML frontmatter: unclosed flow sequence '['")
}

func parseFrontmatterValue(lines []string, lineIdx int, key, rawVal string) (string, int, error) {
	if rawVal == "" || rawVal[0] == '#' {
		return "", lineIdx, nil
	}
	if spec, isBlock := parseBlockScalarHeader(rawVal); isBlock {
		parsed, nextIdx := parseBlockScalar(lines, lineIdx+1, spec)
		return parsed, nextIdx - 1, nil
	}
	switch rawVal[0] {
	case '|', '>':
		return "", lineIdx, fmt.Errorf("invalid YAML frontmatter: invalid block scalar header %q", rawVal)
	case '"':
		parsed, err := parseDoubleQuotedScalar(rawVal)
		return parsed, lineIdx, err
	case '\'':
		parsed, err := parseSingleQuotedScalar(rawVal)
		return parsed, lineIdx, err
	case '[', '{':
		kind, endIdx, err := parseFlowCollection(lines, lineIdx, rawVal)
		if err != nil {
			return "", lineIdx, err
		}
		if key == "name" || key == "description" {
			return "", lineIdx, fmt.Errorf("invalid YAML frontmatter: field %q must be a string scalar, not a %s", key, kind)
		}
		return "", endIdx, nil
	case ']', '}':
		return "", lineIdx, fmt.Errorf("invalid YAML frontmatter: unexpected flow closing indicator %q", rawVal[0])
	case ',', '@', '`':
		return "", lineIdx, fmt.Errorf("invalid YAML frontmatter: reserved indicator %q cannot start a plain scalar", rawVal[0])
	default:
		return rawVal, lineIdx, nil
	}
}

func parseFrontmatterWithWarnings(b []byte, path string) (SkillFrontmatter, []string, error) {
	if !utf8.Valid(b) {
		return SkillFrontmatter{}, nil, fmt.Errorf("expected UTF-8 text: %s", path)
	}
	if len(b) > 8192 {
		b = b[:8192]
	}
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	var meta SkillFrontmatter
	if len(lines) == 0 || lines[0] != "---" {
		return meta, []string{fmt.Sprintf("missing_frontmatter: %s lacks leading --- YAML frontmatter block", path)}, nil
	}
	var warnings []string
	for i := 1; i < len(lines); i++ {
		line := lines[i]
		if line == "---" {
			if strings.TrimSpace(meta.Name) == "" {
				warnings = append(warnings, fmt.Sprintf("missing_frontmatter_name: %s frontmatter missing required field 'name'", path))
			}
			if strings.TrimSpace(meta.Description) == "" {
				warnings = append(warnings, fmt.Sprintf("missing_frontmatter_description: %s frontmatter missing required field 'description'", path))
			}
			return meta, warnings, nil
		}
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			warnings = append(warnings, fmt.Sprintf("malformed_frontmatter: %s line %d is not a valid key: value entry", path, i+1))
			continue
		}
		trimmedKey := strings.TrimSpace(key)
		if trimmedKey == "" || strings.ContainsAny(trimmedKey[:1], "[]{}") {
			msg := fmt.Sprintf("malformed_frontmatter: %s line %d: invalid YAML frontmatter: invalid mapping key %q", path, i+1, key)
			return SkillFrontmatter{}, append(warnings, msg), errors.New(msg)
		}
		rawVal := strings.TrimSpace(value)
		parsed, endIdx, err := parseFrontmatterValue(lines, i, trimmedKey, rawVal)
		if err != nil {
			msg := fmt.Sprintf("malformed_frontmatter: %s line %d: %v", path, i+1, err)
			return SkillFrontmatter{}, append(warnings, msg), errors.New(msg)
		}
		i = endIdx
		switch trimmedKey {
		case "name":
			meta.Name = parsed
		case "description":
			meta.Description = parsed
		}
	}
	errMsg := "unclosed_frontmatter: skill frontmatter exceeds discovery bounds or has no closing delimiter"
	return SkillFrontmatter{}, []string{fmt.Sprintf("unclosed_frontmatter: %s exceeds discovery bounds or has no closing --- delimiter", path)}, errors.New(errMsg)
}

func parseFrontmatter(b []byte, path string) (SkillFrontmatter, error) {
	meta, _, err := parseFrontmatterWithWarnings(b, path)
	return meta, err
}

func (ws workspaceService) frontmatterWithWarnings(path string) (SkillFrontmatter, []string, error) {
	b, err := ws.m.store.readBound(path, maxContextFile)
	if err != nil {
		return SkillFrontmatter{}, nil, err
	}
	return parseFrontmatterWithWarnings(b, path)
}

func (ws workspaceService) frontmatter(path string) (SkillFrontmatter, error) {
	meta, _, err := ws.frontmatterWithWarnings(path)
	return meta, err
}

func noSymlinksInRoot(root *os.Root, rel string) error {
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("invalid relative path: %q", rel)
	}
	if rel == "." {
		return nil
	}
	var prefix string
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		fi, err := root.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is disallowed: %s", prefix)
		}
	}
	return nil
}

func dirEntriesInRoot(root *os.Root, rel string, limit int) ([]os.DirEntry, error) {
	if err := noSymlinksInRoot(root, rel); err != nil {
		return nil, err
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	items, err := f.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(items) > limit {
		return nil, fmt.Errorf("directory entry limit exceeded: %s", rel)
	}
	slices.SortFunc(items, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return items, nil
}

func readFileInExternalRoot(root *os.Root, rel string) ([]byte, error) {
	if err := noSymlinksInRoot(root, rel); err != nil {
		return nil, err
	}
	return readFileNoFollowInRoot(root, rel, maxContextFile)
}

func skillFilesInRoot(root *os.Root, baseDir string) ([]string, error) {
	files := []string{}
	seen := 0
	var walk func(string, int) error
	walk = func(rel string, depth int) error {
		target := baseDir
		if rel != "." {
			target = filepath.Join(baseDir, rel)
		}
		entries, err := dirEntriesInRoot(root, target, maxSkillEntries-seen)
		if err != nil {
			return err
		}
		seen += len(entries)
		for _, e := range entries {
			path := e.Name()
			if rel != "." {
				path = filepath.Join(rel, e.Name())
			}
			if !safeSkillFile(path) {
				continue
			}
			if e.Type()&os.ModeSymlink != 0 {
				continue
			}
			if e.IsDir() {
				if depth < maxSkillDepth {
					if err := walk(path, depth+1); err != nil {
						return err
					}
				}
			} else if e.Type().IsRegular() {
				files = append(files, filepath.ToSlash(path))
			}
		}
		return nil
	}
	err := walk(".", 1)
	return files, err
}

func (ws workspaceService) skillFiles(dir string) ([]string, error) {
	return skillFilesInRoot(ws.m.store.files, dir)
}

func resolveExternalSkillDir(entryPath string) (string, error) {
	fi, err := os.Stat(entryPath)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", os.ErrNotExist
	}
	resolved, err := filepath.EvalSymlinks(entryPath)
	if err != nil {
		return "", fmt.Errorf("resolve skill directory %s: %w", entryPath, err)
	}
	if hasPrivateHarnessPath(resolved) {
		return "", fmt.Errorf("access denied to private harness path: %q", entryPath)
	}
	if seg, restricted := safefs.HasProtectedSegment(resolved, ".wt"); restricted {
		return "", fmt.Errorf("restricted skill directory %q resolves to protected segment %q", entryPath, seg)
	}
	return resolved, nil
}

func loadExternalSkillMetadataInRoot(rootFS *os.Root, dir, dirName, scope, source string) (SkillSummary, []string, error) {
	skillMD := filepath.Join(dir, "SKILL.md")
	b, readErr := readFileInExternalRoot(rootFS, "SKILL.md")
	if readErr != nil {
		return SkillSummary{}, nil, readErr
	}
	meta, warnings, err := parseFrontmatterWithWarnings(b, skillMD)
	if err != nil {
		return SkillSummary{}, warnings, err
	}
	display := meta.Name
	if display == "" {
		display = dirName
	}
	fm := meta
	return SkillSummary{
		Name:        display,
		DirName:     dirName,
		Description: meta.Description,
		Scope:       scope,
		Source:      source,
		Path:        skillMD,
		Frontmatter: &fm,
	}, warnings, nil
}

func loadExternalSkillMetadata(dir, dirName, scope, source string) (SkillSummary, []string, error) {
	resolvedDir, resolveErr := resolveExternalSkillDir(dir)
	if resolveErr != nil {
		return SkillSummary{}, nil, resolveErr
	}
	rootFS, openErr := safefs.OpenRoot(resolvedDir)
	if openErr != nil {
		return SkillSummary{}, nil, fmt.Errorf("open skill directory %s: %w", dir, openErr)
	}
	defer rootFS.Close()
	return loadExternalSkillMetadataInRoot(rootFS, dir, dirName, scope, source)
}

func (ws workspaceService) loadSkillMetadata(sr skillRoot, name string) (SkillSummary, []string, error) {
	dir := filepath.Join(sr.dir, name)
	if sr.external {
		return loadExternalSkillMetadata(dir, name, sr.scope, sr.source)
	}
	skillMD := filepath.Join(dir, "SKILL.md")
	meta, warnings, err := ws.frontmatterWithWarnings(skillMD)
	if err != nil {
		return SkillSummary{}, warnings, err
	}
	display := meta.Name
	if display == "" {
		display = name
	}
	fm := meta
	return SkillSummary{
		Name:        display,
		DirName:     name,
		Description: meta.Description,
		Scope:       sr.scope,
		Source:      sr.source,
		Path:        skillMD,
		Frontmatter: &fm,
	}, warnings, nil
}

func (ws workspaceService) listRootEntries(sr skillRoot) ([]os.DirEntry, error) {
	if !sr.external {
		return ws.dirEntries(sr.dir, maxSkillEntries)
	}
	resolvedDir, err := resolveExternalSkillDir(sr.dir)
	if err != nil {
		return nil, err
	}
	rootFS, err := safefs.OpenRoot(resolvedDir)
	if err != nil {
		return nil, err
	}
	defer rootFS.Close()
	return dirEntriesInRoot(rootFS, ".", maxSkillEntries)
}

func (ws workspaceService) isSkillDirEntry(sr skillRoot, entry os.DirEntry) bool {
	if entry.IsDir() {
		return true
	}
	if sr.external && entry.Type()&os.ModeSymlink != 0 {
		fi, err := os.Stat(filepath.Join(sr.dir, entry.Name()))
		return err == nil && fi.IsDir()
	}
	return false
}

func (ws workspaceService) listSkills(args map[string]any) (SkillListReport, error) {
	pid := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	if pid == "" {
		pid = strings.TrimSpace(argutil.Str(args, "project", ""))
	}
	root, err := (projectService{m: ws.m}).rootFor(pid)
	if err != nil {
		return SkillListReport{}, err
	}
	full := argutil.Bool(args, "full", false)
	compact := argutil.Bool(args, "compact", false)
	query := strings.ToLower(strings.TrimSpace(argutil.Str(args, "query", "")))
	scopeFilter := strings.ToLower(strings.TrimSpace(argutil.Str(args, "scope", "")))
	if scopeFilter != "" {
		switch scopeFilter {
		case "user", "project", "package", "workspace":
		default:
			return SkillListReport{}, fmt.Errorf("unsupported skill scope %q (expected user, project, package, or workspace)", scopeFilter)
		}
	}
	roots := ws.skillRoots(root)
	// Scan lowest-to-highest precedence so higher-precedence roots cleanly override lower ones:
	// package < user < workspace < project.
	slices.Reverse(roots)

	items := map[string]SkillSummary{}
	workspaceNames := map[string]bool{}
	var warnings []string
	var invalid []InvalidSkill

	pkgSkills := piext.DiscoverPackageSkillDirs(ws.m.store.root, ws.userHome())
	slices.Reverse(pkgSkills)
	for _, pkg := range pkgSkills {
		name := pkg.DirName
		if !ValidID(name) {
			continue
		}
		meta, metaWarnings, loadErr := loadExternalSkillMetadata(pkg.Dir, name, "package", pkg.Source)
		if errors.Is(loadErr, os.ErrNotExist) {
			continue
		}
		if loadErr != nil {
			skillPath := filepath.Join(pkg.Dir, "SKILL.md")
			invalid = append(invalid, InvalidSkill{
				DirName: name,
				Scope:   "package",
				Source:  pkg.Source,
				Path:    skillPath,
				Error:   loadErr.Error(),
			})
			warnings = append(warnings, fmt.Sprintf("skipping invalid skill %q (%s): %v", name, skillPath, loadErr))
			continue
		}
		warnings = append(warnings, metaWarnings...)
		items[name] = meta
	}

	for _, sr := range roots {
		entries, err := ws.listRootEntries(sr)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skipping skill root %s: %v", sr.dir, err))
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !ValidID(name) || !ws.isSkillDirEntry(sr, entry) {
				continue
			}
			meta, metaWarnings, err := ws.loadSkillMetadata(sr, name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				skillPath := filepath.Join(sr.dir, name, "SKILL.md")
				invalid = append(invalid, InvalidSkill{
					DirName: name,
					Scope:   sr.scope,
					Source:  sr.source,
					Path:    skillPath,
					Error:   err.Error(),
				})
				warnings = append(warnings, fmt.Sprintf("skipping invalid skill %q (%s): %v", name, skillPath, err))
				continue
			}
			warnings = append(warnings, metaWarnings...)
			if sr.scope == "workspace" {
				workspaceNames[name] = true
			}
			if sr.scope == "project" {
				overrides := workspaceNames[name]
				meta.OverridesWorkspace = &overrides
			}
			items[name] = meta
		}
	}

	candidates := make([]SkillSummary, 0, len(items))
	for _, item := range items {
		if scopeFilter != "" && !strings.EqualFold(item.Scope, scopeFilter) {
			continue
		}
		candidates = append(candidates, item)
	}
	slices.SortFunc(candidates, func(a, b SkillSummary) int { return strings.Compare(a.DirName, b.DirName) })
	rows := make([]SkillSummary, 0, len(candidates))
	counts := map[string]int{}
	quarantinedCount := 0
	for _, item := range candidates {
		if ws.m.quarantine != nil {
			pin, evalErr := ws.evaluateSkillSummary(item)
			if evalErr != nil {
				item.QuarantineState = quarantine.StateChanged
				warnings = append(warnings, fmt.Sprintf("quarantine evaluation failed for skill %q (%s): %v", item.DirName, item.Path, evalErr))
			} else {
				item.QuarantineState = pin.State
			}
		}
		isQuarantined := item.QuarantineState.IsQuarantined()
		if query != "" {
			matches := strings.Contains(strings.ToLower(item.Name), query) ||
				strings.Contains(strings.ToLower(item.DirName), query)
			if !matches && !isQuarantined {
				matches = strings.Contains(strings.ToLower(item.Description), query)
			}
			if !matches {
				continue
			}
		}
		counts[item.Scope]++
		if isQuarantined {
			quarantinedCount++
			item.Description = quarantinedSkillDescription
			item.Frontmatter = nil
		}
		if compact {
			if !isQuarantined {
				item.Description = compactSkillDescription(item.Description, maxTightCompactSkillDescriptionRunes)
			}
			item.Path = ""
			item.Frontmatter = nil
		} else if !full {
			if !isQuarantined {
				item.Description = compactSkillDescription(item.Description, maxCompactSkillDescriptionRunes)
			}
			item.Frontmatter = nil
		}
		rows = append(rows, item)
	}
	slices.SortFunc(invalid, func(a, b InvalidSkill) int {
		if c := strings.Compare(a.DirName, b.DirName); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})
	return SkillListReport{
		Skills:           rows,
		Count:            len(rows),
		WorkspaceCount:   counts["workspace"],
		ProjectCount:     counts["project"],
		UserCount:        counts["user"],
		PackageCount:     counts["package"],
		QuarantinedCount: quarantinedCount,
		Warnings:         warnings,
		InvalidSkills:    invalid,
	}, nil
}

func skillCarrierFields(scope string) (carrier string, untrusted bool) {
	return "skill", scope == "user" || scope == "package"
}

func readExternalSkillDir(dir, dirName, scope, source, act, file string, qStore *quarantine.Store) (SkillDetail, bool, error) {
	resolvedDir, resolveErr := resolveExternalSkillDir(dir)
	if errors.Is(resolveErr, os.ErrNotExist) {
		return SkillDetail{}, false, nil
	}
	if resolveErr != nil {
		return SkillDetail{}, true, resolveErr
	}
	rootFS, openErr := safefs.OpenRoot(resolvedDir)
	if openErr != nil {
		return SkillDetail{}, true, fmt.Errorf("open skill directory %s: %w", dir, openErr)
	}
	defer rootFS.Close()
	meta, metaWarnings, err := loadExternalSkillMetadataInRoot(rootFS, dir, dirName, scope, source)
	if errors.Is(err, os.ErrNotExist) {
		return SkillDetail{}, false, nil
	}
	if err != nil {
		return SkillDetail{}, true, err
	}
	if err := checkSkillContractInRoot(qStore, rootFS, ".", dirName, dir); err != nil {
		return SkillDetail{}, true, err
	}
	b, readErr := readFileInExternalRoot(rootFS, file)
	if errors.Is(readErr, os.ErrNotExist) {
		return SkillDetail{}, true, errors.New("skill file not found")
	}
	if readErr != nil {
		return SkillDetail{}, true, readErr
	}
	if !utf8.Valid(b) {
		return SkillDetail{}, true, fmt.Errorf("expected UTF-8 text: %s", filepath.Join(dir, file))
	}
	var refs []string
	if act == "read" {
		files, listErr := skillFilesInRoot(rootFS, ".")
		if listErr != nil {
			return SkillDetail{}, true, listErr
		}
		refs = slices.DeleteFunc(files, func(f string) bool { return f == "SKILL.md" })
	}
	var fm SkillFrontmatter
	if meta.Frontmatter != nil {
		fm = *meta.Frontmatter
	}
	carrier, untrusted := skillCarrierFields(meta.Scope)
	return SkillDetail{
		Name:            meta.Name,
		DirName:         meta.DirName,
		Description:     meta.Description,
		Scope:           meta.Scope,
		Source:          meta.Source,
		Carrier:         carrier,
		UntrustedSource: untrusted,
		Path:            filepath.Join(dir, file),
		Frontmatter:     fm,
		Content:         string(b),
		References:      refs,
		Warnings:        metaWarnings,
	}, true, nil
}

func (ws workspaceService) readSkillFromRoot(sr skillRoot, name, act, file string) (SkillDetail, bool, error) {
	dir := filepath.Join(sr.dir, name)
	if sr.external {
		return readExternalSkillDir(dir, name, sr.scope, sr.source, act, file, ws.m.quarantine)
	}
	meta, metaWarnings, err := ws.loadSkillMetadata(sr, name)
	if errors.Is(err, os.ErrNotExist) {
		return SkillDetail{}, false, nil
	}
	if err != nil {
		return SkillDetail{}, true, err
	}
	if err := checkSkillContractInRoot(ws.m.quarantine, ws.m.store.files, dir, name, dir); err != nil {
		return SkillDetail{}, true, err
	}
	content, exists, err := ws.contextFile(filepath.Join(dir, file))
	if err != nil {
		return SkillDetail{}, true, err
	}
	if !exists {
		return SkillDetail{}, true, errors.New("skill file not found")
	}
	var refs []string
	if act == "read" {
		files, listErr := ws.skillFiles(dir)
		if listErr != nil {
			return SkillDetail{}, true, listErr
		}
		refs = slices.DeleteFunc(files, func(f string) bool { return f == "SKILL.md" })
	}
	var fm SkillFrontmatter
	if meta.Frontmatter != nil {
		fm = *meta.Frontmatter
	}
	carrier, untrusted := skillCarrierFields(meta.Scope)
	return SkillDetail{
		Name:            meta.Name,
		DirName:         meta.DirName,
		Description:     meta.Description,
		Scope:           meta.Scope,
		Source:          meta.Source,
		Carrier:         carrier,
		UntrustedSource: untrusted,
		Path:            filepath.Join(dir, file),
		Frontmatter:     fm,
		Content:         content,
		References:      refs,
		Warnings:        metaWarnings,
	}, true, nil
}

func (ws workspaceService) manageSkill(args map[string]any) (any, error) {
	act := actionArg(args, "read")
	switch act {
	case "list":
		return ws.listSkills(args)
	case "quarantine_status":
		if ws.m.quarantine == nil {
			return SkillQuarantineStatusReport{Enabled: false}, nil
		}
		if name := strings.TrimSpace(argutil.Str(args, "name", "")); name != "" {
			if !ValidID(name) {
				return nil, errors.New("invalid skill name")
			}
			pin, ok := ws.m.quarantine.Get(quarantine.KindSkill, name)
			if !ok {
				return nil, fmt.Errorf("%w: %s/%s", quarantine.ErrNotFound, quarantine.KindSkill, name)
			}
			qCount := 0
			if pin.State.IsQuarantined() {
				qCount = 1
			}
			return SkillQuarantineStatusReport{
				Enabled:          true,
				Count:            1,
				QuarantinedCount: qCount,
				Pins:             []quarantine.ContractPin{pin},
			}, nil
		}
		onlyQuarantined := argutil.Bool(args, "only_quarantined", false)
		pins := ws.m.quarantine.List(quarantine.KindSkill, onlyQuarantined)
		qCount := 0
		for _, pin := range pins {
			if pin.State.IsQuarantined() {
				qCount++
			}
		}
		return SkillQuarantineStatusReport{
			Enabled:          true,
			Count:            len(pins),
			QuarantinedCount: qCount,
			Pins:             pins,
		}, nil
	case "quarantine_diff":
		if ws.m.quarantine == nil {
			return nil, errors.New("skill contract quarantine store is not configured")
		}
		name := strings.TrimSpace(argutil.Str(args, "name", ""))
		if !ValidID(name) {
			return nil, errors.New("invalid skill name")
		}
		return ws.m.quarantine.Diff(quarantine.KindSkill, name)
	}
	name := argutil.Str(args, "name", "")
	if !ValidID(name) {
		return nil, errors.New("invalid skill name")
	}
	pid := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	if pid == "" {
		pid = strings.TrimSpace(argutil.Str(args, "project", ""))
	}
	root, err := (projectService{m: ws.m}).rootFor(pid)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "skills", name)
	switch act {
	case "read", "read_file":
		file := "SKILL.md"
		if act == "read_file" {
			file = argutil.Str(args, "path", "")
			if !safeSkillFile(file) {
				return nil, errors.New("invalid skill-relative file path")
			}
		}
		for _, sr := range ws.skillRoots(root) {
			detail, matched, readErr := ws.readSkillFromRoot(sr, name, act, file)
			if !matched {
				continue
			}
			if readErr != nil {
				return nil, readErr
			}
			return detail, nil
		}
		for _, pkg := range piext.DiscoverPackageSkillDirs(ws.m.store.root, ws.userHome()) {
			if pkg.DirName != name {
				continue
			}
			detail, matched, readErr := readExternalSkillDir(pkg.Dir, pkg.DirName, "package", pkg.Source, act, file, ws.m.quarantine)
			if !matched {
				continue
			}
			if readErr != nil {
				return nil, readErr
			}
			return detail, nil
		}
		return nil, fmt.Errorf("skill %q not found: %w", name, os.ErrNotExist)
	case "install_local":
		return ws.installSkill(args, dir, name)
	case "remove":
		if _, err := ws.m.store.userDir(dir, false); err != nil {
			return nil, err
		}
		if _, err := ws.frontmatter(filepath.Join(dir, "SKILL.md")); err != nil {
			return nil, err
		}
		quarantine := filepath.Join(ws.m.store.dir, "quarantine")
		if err := ws.m.store.makeDirs(quarantine); err != nil {
			return nil, err
		}
		dest := filepath.Join(quarantine, name+"-"+uid())
		if err := ws.m.store.files.Rename(dir, dest); err != nil {
			return nil, err
		}
		return SkillRemovalResult{Action: act, Name: name, Removed: dir, QuarantinedAt: dest}, nil
	case "install_git":
		return nil, errors.New("remote skill installation is unavailable; stage a local workspace copy")
	default:
		return nil, fmt.Errorf("unsupported skill action %q", act)
	}
}
