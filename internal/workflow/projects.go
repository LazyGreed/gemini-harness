package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

type projectService struct {
	m *Manager
}

func (ps projectService) handle(ctx context.Context, args map[string]any) (any, error) {
	id := argutil.Str(args, "project_id", "")
	switch act := actionArg(args, "list"); act {
	case "list":
		items := []*Project{}
		for _, p := range ps.m.store.state.Projects {
			items = append(items, p)
		}
		slices.SortFunc(items, func(a, b *Project) int { return strings.Compare(a.ID, b.ID) })
		return ProjectListReport{OK: true, Projects: items, Count: len(items)}, nil
	case "get":
		if p := ps.m.store.state.Projects[id]; p != nil {
			return ProjectResult{OK: true, Project: p}, nil
		}
		return nil, errors.New("unknown project")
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

func (ps projectService) rootFor(id string) (string, error) {
	if id == "" {
		return ".", nil
	}
	if p := ps.m.store.state.Projects[id]; p != nil {
		return ps.m.store.userDir(p.Root, false)
	}
	return "", errors.New("unknown project")
}
