package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

type projectService struct {
	m *Manager
}

func (ps projectService) handle(ctx context.Context, args map[string]any) (any, error) {
	id := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	if id == "" {
		id = strings.TrimSpace(argutil.Str(args, "project", ""))
	}
	switch act := actionArg(args, "list"); act {
	case "list":
		items := []*Project{}
		for _, p := range ps.m.store.state.Projects {
			items = append(items, p)
		}
		slices.SortFunc(items, func(a, b *Project) int { return strings.Compare(a.ID, b.ID) })
		return ProjectListReport{OK: true, Projects: items, Count: len(items)}, nil
	case "get":
		if id == "" {
			return nil, errors.New("unknown project")
		}
		p, err := ps.resolveProject(id)
		if err != nil {
			return nil, err
		}
		return ProjectResult{OK: true, Project: p}, nil
	case "delete":
		return ps.deleteProject(id)
	case "refresh":
		return projectImportService{m: ps.m}.refresh(ctx, id)
	case "upsert":
		if args["repo_url"] != nil {
			return projectImportService{m: ps.m}.importRepo(ctx, args)
		}
		name := strings.TrimSpace(argutil.Str(args, "name", ""))
		if name == "" {
			return nil, errors.New("project name required")
		}
		root, err := ps.m.store.userDir(argutil.Str(args, "root_path", ""), false)
		if err != nil {
			return nil, err
		}
		resolvedID, err := ps.resolveID(id, root)
		if err != nil {
			return nil, err
		}
		p := &Project{ID: resolvedID, Name: name, Root: root, Description: argutil.Str(args, "description", "")}
		if previous := ps.m.store.state.Projects[resolvedID]; previous != nil {
			p.RepoURL = previous.RepoURL
		}
		return ps.save(p)
	default:
		return nil, fmt.Errorf("unsupported project action %q", act)
	}
}

func (ps projectService) deleteProject(id string) (ProjectDeleteResult, error) {
	if strings.TrimSpace(id) == "" {
		return ProjectDeleteResult{}, errors.New("project_id required for delete")
	}
	if ps.m.store.state.Projects[id] == nil {
		return ProjectDeleteResult{}, errors.New("unknown project")
	}
	next := ps.m.store.state
	next.Projects = maps.Clone(next.Projects)
	delete(next.Projects, id)
	body, err := ps.m.store.encodeState(next, false)
	if err != nil {
		return ProjectDeleteResult{}, err
	}
	if err := ps.m.store.writeState(body, ps.m.cancel); err != nil {
		return ProjectDeleteResult{}, err
	}
	ps.m.store.state = next
	return ProjectDeleteResult{OK: true, ProjectID: id}, nil
}

func (ps projectService) resolveID(id, root string) (string, error) {
	if id == "" {
		for _, p := range ps.m.store.state.Projects {
			if p.Root == root {
				id = p.ID
				break
			}
		}
		if id == "" {
			id = uid()
		}
	}
	if !ValidID(id) {
		return "", errors.New("invalid project_id")
	}
	if p := ps.m.store.state.Projects[id]; p != nil && p.Root != root {
		return "", errors.New("project root binding is immutable")
	}
	for _, t := range ps.m.store.state.Tasks {
		if t.ProjectID == id && t.Root != root {
			return "", errors.New("project root binding is immutable for existing tasks")
		}
	}
	if ps.m.store.state.Projects[id] == nil && len(ps.m.store.state.Projects) >= MaxTasks {
		return "", errors.New("project limit reached")
	}
	for _, p := range ps.m.store.state.Projects {
		if p.ID != id && p.Root == root {
			return "", errors.New("project root is already registered")
		}
	}
	return id, nil
}

func (ps projectService) save(p *Project) (ProjectResult, error) {
	ps.m.store.state.Projects[p.ID] = p
	if err := ps.m.persist(); err != nil {
		return ProjectResult{}, err
	}
	return ProjectResult{OK: true, Project: p}, nil
}

func normalizeProjectPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	clean := filepath.ToSlash(filepath.Clean(raw))
	if clean != "/" {
		clean = strings.TrimRight(clean, "/")
	}
	return clean
}

func (ps projectService) resolveProject(ref string) (*Project, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, nil
	}
	if p := ps.m.store.state.Projects[ref]; p != nil {
		return p, nil
	}

	var exactName []*Project
	for _, p := range ps.m.store.state.Projects {
		if p != nil && strings.TrimSpace(p.Name) == ref {
			exactName = append(exactName, p)
		}
	}
	if len(exactName) == 1 {
		return exactName[0], nil
	}
	if len(exactName) > 1 {
		return nil, fmt.Errorf("ambiguous project name %q matches %d projects", ref, len(exactName))
	}

	var foldName []*Project
	for _, p := range ps.m.store.state.Projects {
		if p != nil && strings.EqualFold(strings.TrimSpace(p.Name), ref) {
			foldName = append(foldName, p)
		}
	}
	if len(foldName) == 1 {
		return foldName[0], nil
	}
	if len(foldName) > 1 {
		return nil, fmt.Errorf("ambiguous project name %q matches %d projects", ref, len(foldName))
	}

	normRef := normalizeProjectPath(ref)
	var relNorm string
	if rel, err := ps.m.store.relative(ref); err == nil {
		relNorm = normalizeProjectPath(rel)
	}
	if normRef != "" || relNorm != "" {
		var rootMatches []*Project
		for _, p := range ps.m.store.state.Projects {
			if p == nil {
				continue
			}
			normRoot := normalizeProjectPath(p.Root)
			if normRoot == "" {
				continue
			}
			if normRoot == normRef || (relNorm != "" && normRoot == relNorm) {
				rootMatches = append(rootMatches, p)
			}
		}
		if len(rootMatches) == 1 {
			return rootMatches[0], nil
		}
		if len(rootMatches) > 1 {
			return nil, fmt.Errorf("ambiguous project root_path %q matches %d projects", ref, len(rootMatches))
		}
	}
	return nil, errors.New("unknown project")
}

func (ps projectService) matchProjectForPath(targetPath string) *Project {
	raw := strings.TrimSpace(targetPath)
	if raw == "" {
		return nil
	}
	candidate := raw
	if rel, err := ps.m.store.relative(raw); err == nil {
		candidate = rel
	}
	normTarget := normalizeProjectPath(candidate)
	if normTarget == "" {
		return nil
	}
	var best *Project
	bestLen := -1
	for _, p := range ps.m.store.state.Projects {
		if p == nil {
			continue
		}
		normRoot := normalizeProjectPath(p.Root)
		if normRoot == "" || normRoot == "." {
			continue
		}
		matched := normTarget == normRoot
		if !matched {
			prefix := normRoot + "/"
			if normRoot == "/" {
				prefix = "/"
			}
			matched = strings.HasPrefix(normTarget, prefix)
		}
		if !matched {
			continue
		}
		if len(normRoot) > bestLen || (len(normRoot) == bestLen && best != nil && p.ID < best.ID) {
			best = p
			bestLen = len(normRoot)
		}
	}
	return best
}

func (ps projectService) rootFor(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ".", nil
	}
	p, err := ps.resolveProject(id)
	if err != nil {
		return "", err
	}
	return ps.m.store.userDir(p.Root, false)
}
