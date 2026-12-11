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
	pid := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	if pid == "" {
		pid = strings.TrimSpace(argutil.Str(args, "project", ""))
	}
	targetPath := strings.TrimSpace(argutil.Str(args, "path", ""))
	ps := projectService{m: ws.m}
	root := "."
	if pid != "" {
		p, err := ps.resolveProject(pid)
		if err != nil {
			return BootstrapReport{}, err
		}
		pid = p.ID
		root, err = ws.m.store.userDir(p.Root, false)
		if err != nil {
			return BootstrapReport{}, err
		}
	} else if targetPath != "" {
		if matched := ps.matchProjectForPath(targetPath); matched != nil {
			resolvedRoot, err := ws.m.store.userDir(matched.Root, false)
			if err != nil {
				return BootstrapReport{}, err
			}
			pid = matched.ID
			root = resolvedRoot
		}
	}
	effective, err := ws.loadEffectiveContext(root)
	if err != nil {
		return BootstrapReport{}, err
	}
	var skipDirs map[string]bool
	if root == "." {
		skipDirs = ws.registeredProjectRoots(".")
	}
	full := argutil.Bool(args, "full", false)
	nested := ws.discoverNestedGuidance(root, skipDirs, full)
	var pathGuidance []NestedGuidanceDocument
	if targetPath != "" {
		pathGuidance, err = ws.guidanceForPath(root, targetPath)
		if err != nil {
			return BootstrapReport{}, err
		}
		pathGuidance = deduplicateRootPathGuidance(pathGuidance, effective)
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
	var discoveredSkills []SkillSummary
	if skRep, skErr := ws.listSkills(map[string]any{"project_id": pid}); skErr == nil {
		discoveredSkills = skRep.Skills
	}
	return BootstrapReport{
		OK:               true,
		Skills:           discoveredSkills,
		SkillCount:       len(discoveredSkills),
		WorkspaceRoot:    ws.m.store.root,
		ProjectID:        pid,
		ProjectDir:       root,
		EffectiveContext: effective,
		NestedGuidance:   nested,
		PathGuidance:     pathGuidance,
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
	var (
		f   *os.File
		err error
	)
	if filepath.IsAbs(path) {
		f, err = os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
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
		return nil, fmt.Errorf("directory entry limit exceeded: %s", path)
	}
	slices.SortFunc(items, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return items, nil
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

func (ws workspaceService) installSkill(args map[string]any, dir, name string) (SkillInstallResult, error) {
	src, err := ws.m.store.userDir(argutil.Str(args, "source", ""), false)
	if err != nil {
		return SkillInstallResult{}, err
	}
	if src == "." || within(dir, src) || within(src, dir) {
		return SkillInstallResult{}, errors.New("skill source overlaps destination or workspace root")
	}
	meta, metaWarnings, err := ws.frontmatterWithWarnings(filepath.Join(src, "SKILL.md"))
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
	return SkillInstallResult{Action: "install_local", Name: name, Path: dir, Frontmatter: meta, Files: files, Warnings: metaWarnings}, nil
}
