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
)

const (
	maxContextFile  = 256 << 10
	maxSkillEntries = 128
	maxSkillDepth   = 8
)

type workspaceService struct {
	m *Manager
}

func (ws workspaceService) contextFile(path string) (string, bool, error) {
	b, err := ws.m.store.readBound(path, maxContextFile)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !utf8.Valid(b) {
		return "", false, fmt.Errorf("expected UTF-8 text: %s", path)
	}
	return string(b), true, nil
}

func (ws workspaceService) bootstrap(args map[string]any) (BootstrapReport, error) {
	pid := argutil.Str(args, "project_id", "")
	root, err := (projectService{m: ws.m}).rootFor(pid)
	if err != nil {
		return BootstrapReport{}, err
	}
	effective := map[string]ContextDocument{}
	for _, name := range []string{"AGENTS.md", "GEMINI.md"} {
		s, exists, err := ws.contextFile(name)
		if err != nil {
			return BootstrapReport{}, err
		}
		if exists {
			effective[name] = ContextDocument{Source: "root", Content: s}
		}
		if root == "." {
			continue
		}
		s, exists, err = ws.contextFile(filepath.Join(root, name))
		if err != nil {
			return BootstrapReport{}, err
		}
		if exists {
			effective[name] = ContextDocument{Source: "project", Content: s}
		}
	}
	items := []ActiveTaskSummary{}
	for _, t := range ws.m.store.state.Tasks {
		if (pid == "" || t.ProjectID == pid) && !TaskStatus(t.Status).IsClosed() {
			items = append(items, ActiveTaskSummary{
				TaskID:    t.ID,
				SessionID: t.SessionID,
				Title:     t.Title,
				Status:    t.Status,
				ProjectID: t.ProjectID,
			})
		}
	}
	slices.SortFunc(items, func(a, b ActiveTaskSummary) int { return strings.Compare(a.TaskID, b.TaskID) })
	if len(items) > 25 {
		items = items[:25]
	}
	projectRows := []*Project{}
	for _, p := range ws.m.store.state.Projects {
		projectRows = append(projectRows, p)
	}
	slices.SortFunc(projectRows, func(a, b *Project) int { return strings.Compare(a.ID, b.ID) })
	if len(projectRows) > 20 {
		projectRows = projectRows[:20]
	}
	return BootstrapReport{
		OK:               true,
		WorkspaceRoot:    ws.m.store.root,
		ProjectID:        pid,
		ProjectDir:       root,
		EffectiveContext: effective,
		State: BootstrapStateSummary{
			Projects:    projectRows,
			ActiveTasks: items,
			Cursor:      ws.m.store.state.Cursor,
		},
		LegacyQuarantined: ws.m.store.legacy,
	}, nil
}

func (ws workspaceService) dirEntries(path string, limit int) ([]os.DirEntry, error) {
	if err := ws.m.store.noSymlinks(path); err != nil {
		return nil, err
	}
	f, err := ws.m.store.files.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	items, err := f.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(items) > limit {
		return nil, fmt.Errorf("directory entry limit exceeded: %s", path)
	}
	slices.SortFunc(items, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return items, nil
}

func (ws workspaceService) frontmatter(path string) (SkillFrontmatter, error) {
	b, err := ws.m.store.readBound(path, maxContextFile)
	if err != nil {
		return SkillFrontmatter{}, err
	}
	if len(b) > 8192 {
		b = b[:8192]
	}
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	var meta SkillFrontmatter
	if len(lines) == 0 || lines[0] != "---" {
		return meta, nil
	}
	for _, line := range lines[1:] {
		if line == "---" {
			return meta, nil
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		trimmed := strings.Trim(strings.TrimSpace(value), "\"'")
		switch key {
		case "name":
			meta.Name = trimmed
		case "description":
			meta.Description = trimmed
		}
	}
	return SkillFrontmatter{}, errors.New("skill frontmatter exceeds discovery bounds or has no closing delimiter")
}

func (ws workspaceService) skillMetadata(dir, name, scope string) (SkillSummary, error) {
	path := filepath.Join(dir, "SKILL.md")
	meta, err := ws.frontmatter(path)
	if err != nil {
		return SkillSummary{}, err
	}
	display := meta.Name
	if display == "" {
		display = name
	}
	return SkillSummary{
		Name:        display,
		DirName:     name,
		Description: meta.Description,
		Scope:       scope,
		Path:        path,
		Frontmatter: meta,
	}, nil
}

func (ws workspaceService) listSkills(args map[string]any) (SkillListReport, error) {
	root, err := (projectService{m: ws.m}).rootFor(argutil.Str(args, "project_id", ""))
	if err != nil {
		return SkillListReport{}, err
	}
	items := map[string]SkillSummary{}
	counts := map[string]int{}
	dirs, scopes := []string{"skills"}, []string{"workspace"}
	if root != "." {
		dirs = append(dirs, filepath.Join(root, "skills"))
		scopes = append(scopes, "project")
	}
	for i, dir := range dirs {
		entries, err := ws.dirEntries(dir, maxSkillEntries)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return SkillListReport{}, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if !ValidID(name) || !entry.IsDir() {
				continue
			}
			meta, err := ws.skillMetadata(filepath.Join(dir, name), name, scopes[i])
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return SkillListReport{}, err
			}
			if i == 1 {
				_, exists := items[name]
				meta.OverridesWorkspace = &exists
			}
			items[name] = meta
			counts[scopes[i]]++
		}
	}
	rows := make([]SkillSummary, 0, len(items))
	for _, item := range items {
		rows = append(rows, item)
	}
	slices.SortFunc(rows, func(a, b SkillSummary) int { return strings.Compare(a.DirName, b.DirName) })
	return SkillListReport{
		Skills:         rows,
		Count:          len(rows),
		WorkspaceCount: counts["workspace"],
		ProjectCount:   counts["project"],
	}, nil
}

func safeSkillFile(path string) bool {
	if !filepath.IsLocal(path) || filepath.Clean(path) != path {
		return false
	}
	parts := strings.Split(path, "/")
	if len(parts) > maxSkillDepth {
		return false
	}
	for _, part := range parts {
		if part == "." || strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

func (ws workspaceService) skillFiles(dir string) ([]string, error) {
	files := []string{}
	seen := 0
	var walk func(string, int) error
	walk = func(rel string, depth int) error {
		entries, err := ws.dirEntries(filepath.Join(dir, rel), maxSkillEntries-seen)
		if err != nil {
			return err
		}
		seen += len(entries)
		for _, e := range entries {
			path := filepath.Join(rel, e.Name())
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
				files = append(files, path)
			}
		}
		return nil
	}
	err := walk(".", 1)
	return files, err
}

func (ws workspaceService) manageSkill(args map[string]any) (any, error) {
	name := argutil.Str(args, "name", "")
	if !ValidID(name) {
		return nil, errors.New("invalid skill name")
	}
	root, err := (projectService{m: ws.m}).rootFor(argutil.Str(args, "project_id", ""))
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "skills", name)
	act := actionArg(args, "read")
	scope := "workspace"
	if root != "." {
		scope = "project"
	}
	switch act {
	case "read", "read_file":
		meta, err := ws.skillMetadata(dir, name, scope)
		if errors.Is(err, os.ErrNotExist) && scope == "project" {
			dir = filepath.Join("skills", name)
			meta, err = ws.skillMetadata(dir, name, "workspace")
		}
		if err != nil {
			return nil, err
		}
		file := "SKILL.md"
		if act == "read_file" {
			file = argutil.Str(args, "path", "")
			if !safeSkillFile(file) {
				return nil, errors.New("invalid skill-relative file path")
			}
		}
		content, exists, err := ws.contextFile(filepath.Join(dir, file))
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, errors.New("skill file not found")
		}
		detail := SkillDetail{
			Name:        meta.Name,
			DirName:     meta.DirName,
			Description: meta.Description,
			Scope:       meta.Scope,
			Path:        filepath.Join(dir, file),
			Frontmatter: meta.Frontmatter,
			Content:     content,
		}
		if act == "read" {
			files, err := ws.skillFiles(dir)
			if err != nil {
				return nil, err
			}
			detail.References = slices.DeleteFunc(files, func(f string) bool { return f == "SKILL.md" })
		}
		return detail, nil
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

func (ws workspaceService) installSkill(args map[string]any, dir, name string) (SkillInstallResult, error) {
	src, err := ws.m.store.userDir(argutil.Str(args, "source", ""), false)
	if err != nil {
		return SkillInstallResult{}, err
	}
	if src == "." || within(dir, src) || within(src, dir) {
		return SkillInstallResult{}, errors.New("skill source overlaps destination or workspace root")
	}
	meta, err := ws.frontmatter(filepath.Join(src, "SKILL.md"))
	if err != nil {
		return SkillInstallResult{}, err
	}
	if err := ws.m.store.noSymlinks(dir); err != nil {
		return SkillInstallResult{}, err
	}
	if _, err := ws.m.store.files.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return SkillInstallResult{}, errors.New("destination skill already exists or cannot be inspected")
	}
	files, err := ws.skillFiles(src)
	if err != nil {
		return SkillInstallResult{}, err
	}
	parent := filepath.Dir(dir)
	if err := ws.m.store.makeDirs(parent); err != nil {
		return SkillInstallResult{}, err
	}
	stage := filepath.Join(parent, ".workflow-"+uid())
	if err := ws.m.store.files.Mkdir(stage, 0o700); err != nil {
		return SkillInstallResult{}, err
	}
	defer ws.m.store.files.RemoveAll(stage)
	budget := 2 << 20
	for _, file := range files {
		b, err := ws.m.store.readBound(filepath.Join(src, file), min(maxContextFile, budget))
		if err != nil {
			return SkillInstallResult{}, err
		}
		budget -= len(b)
		path := filepath.Join(stage, file)
		if err := ws.m.store.makeDirs(filepath.Dir(path)); err != nil {
			return SkillInstallResult{}, err
		}
		if err := ws.m.store.atomicWrite(path, b, maxContextFile); err != nil {
			return SkillInstallResult{}, err
		}
	}
	if err := ws.m.store.files.Rename(stage, dir); err != nil {
		return SkillInstallResult{}, err
	}
	return SkillInstallResult{Action: "install_local", Name: name, Path: dir, Frontmatter: meta, Files: files}, nil
}
