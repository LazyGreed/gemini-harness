// Package routing resolves per-project workspace paths and compacts tool receipts.
package routing

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

// ProjectResolver resolves an explicit project_id to its registered root path.
type ProjectResolver func(ctx context.Context, projectID string) (string, error)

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

func extractProjectRoot(row map[string]any, ref string) (string, error) {
	root := strings.TrimSpace(argutil.Str(row, "root_path", ""))
	if root == "" {
		return "", fmt.Errorf("project %q has no root_path", ref)
	}
	return root, nil
}

type projectIndexEntry struct {
	root  string
	count int
}

// ProjectIndex provides O(1) lookup of registered project roots by project_id,
// unique name (exact or case-insensitive), or normalized root_path.
type ProjectIndex struct {
	byID       map[string]string
	byName     map[string]projectIndexEntry
	byFoldName map[string]projectIndexEntry
	byNormRoot map[string]projectIndexEntry
}

// NewProjectIndex builds an immutable O(1) lookup index over project registry rows.
func NewProjectIndex(rows []map[string]any) *ProjectIndex {
	n := len(rows)
	idx := &ProjectIndex{
		byID:       make(map[string]string, n),
		byName:     make(map[string]projectIndexEntry, n),
		byFoldName: make(map[string]projectIndexEntry, n),
		byNormRoot: make(map[string]projectIndexEntry, n),
	}
	addEntry := func(m map[string]projectIndexEntry, key, root string) {
		if key == "" {
			return
		}
		cur := m[key]
		cur.count++
		if cur.count == 1 {
			cur.root = root
		}
		m[key] = cur
	}
	for _, row := range rows {
		root := strings.TrimSpace(argutil.Str(row, "root_path", ""))
		if pid := strings.TrimSpace(argutil.Str(row, "project_id", "")); pid != "" {
			if _, exists := idx.byID[pid]; !exists {
				idx.byID[pid] = root
			}
		}
		if name := strings.TrimSpace(argutil.Str(row, "name", "")); name != "" {
			addEntry(idx.byName, name, root)
			addEntry(idx.byFoldName, strings.ToLower(name), root)
		}
		if norm := normalizeProjectPath(root); norm != "" {
			addEntry(idx.byNormRoot, norm, root)
		}
	}
	return idx
}

// Resolve looks up a project reference in O(1) time without scanning rows.
func (idx *ProjectIndex) Resolve(projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", nil
	}
	if root, ok := idx.byID[projectID]; ok {
		if root == "" {
			return "", fmt.Errorf("project %q has no root_path", projectID)
		}
		return root, nil
	}
	if entry, ok := idx.byName[projectID]; ok {
		if entry.count > 1 {
			return "", fmt.Errorf("ambiguous project name %q matches %d projects (pass project_id)", projectID, entry.count)
		}
		if entry.root == "" {
			return "", fmt.Errorf("project %q has no root_path", projectID)
		}
		return entry.root, nil
	}
	if entry, ok := idx.byFoldName[strings.ToLower(projectID)]; ok {
		if entry.count > 1 {
			return "", fmt.Errorf("ambiguous project name %q matches %d projects (pass project_id)", projectID, entry.count)
		}
		if entry.root == "" {
			return "", fmt.Errorf("project %q has no root_path", projectID)
		}
		return entry.root, nil
	}
	if normRef := normalizeProjectPath(projectID); normRef != "" {
		if entry, ok := idx.byNormRoot[normRef]; ok {
			if entry.count > 1 {
				return "", fmt.Errorf("ambiguous project root_path %q matches %d projects (pass project_id)", projectID, entry.count)
			}
			if entry.root == "" {
				return "", fmt.Errorf("project %q has no root_path", projectID)
			}
			return entry.root, nil
		}
	}
	return "", fmt.Errorf("unknown project_id %q (register via project_manage first)", projectID)
}

// ResolveProjectRoot looks up an explicitly registered project by project_id,
// unique project name (exact or case-insensitive), or normalized root_path.
// Unknown references fail explicitly without global active-project fallback.
func ResolveProjectRoot(ctx context.Context, listProjects func(context.Context) (any, error), projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", nil
	}
	res, err := listProjects(ctx)
	if err != nil {
		return "", fmt.Errorf("project lookup failed for %q: %w", projectID, err)
	}
	rows := FirstRows(res, "projects", 500)

	var (
		exactRow   map[string]any
		exactCount int
		foldRow    map[string]any
		foldCount  int
		rootRow    map[string]any
		rootCount  int
	)
	normRef := normalizeProjectPath(projectID)
	for _, row := range rows {
		if strings.TrimSpace(argutil.Str(row, "project_id", "")) == projectID {
			return extractProjectRoot(row, projectID)
		}
		if name := strings.TrimSpace(argutil.Str(row, "name", "")); name != "" {
			if name == projectID {
				exactCount++
				if exactCount == 1 {
					exactRow = row
				}
			}
			if strings.EqualFold(name, projectID) {
				foldCount++
				if foldCount == 1 {
					foldRow = row
				}
			}
		}
		if normRef != "" && normalizeProjectPath(argutil.Str(row, "root_path", "")) == normRef {
			rootCount++
			if rootCount == 1 {
				rootRow = row
			}
		}
	}

	if exactCount == 1 {
		return extractProjectRoot(exactRow, projectID)
	}
	if exactCount > 1 {
		return "", fmt.Errorf("ambiguous project name %q matches %d projects (pass project_id)", projectID, exactCount)
	}
	if foldCount == 1 {
		return extractProjectRoot(foldRow, projectID)
	}
	if foldCount > 1 {
		return "", fmt.Errorf("ambiguous project name %q matches %d projects (pass project_id)", projectID, foldCount)
	}
	if rootCount == 1 {
		return extractProjectRoot(rootRow, projectID)
	}
	if rootCount > 1 {
		return "", fmt.Errorf("ambiguous project root_path %q matches %d projects (pass project_id)", projectID, rootCount)
	}
	return "", fmt.Errorf("unknown project_id %q (register via project_manage first)", projectID)
}

// JoinProjectPath joins a project-relative path onto projectRoot unless raw is already absolute,
// home-relative, or already prefixed with projectRoot.
func JoinProjectPath(projectRoot, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "." {
		return projectRoot
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "~/") || raw == "~" {
		return raw
	}
	cleanRoot := filepath.Clean(projectRoot)
	cleaned := filepath.Clean(raw)
	if cleanRoot != "." && cleanRoot != "" {
		slashRoot := filepath.ToSlash(cleanRoot)
		slashPath := filepath.ToSlash(cleaned)
		if slashPath == slashRoot {
			return cleanRoot
		}
		if strings.HasPrefix(slashPath, slashRoot+"/") {
			return cleaned
		}
	}
	return filepath.Join(projectRoot, raw)
}

// ApplyProjectRouting rewrites relative paths in tool arguments against an explicitly
// supplied project_id's root_path, isolating concurrent multi-project operations.
func ApplyProjectRouting(ctx context.Context, opName string, args map[string]any, resolve ProjectResolver) (map[string]any, error) {
	if args == nil || resolve == nil {
		return args, nil
	}
	pid := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	usedAlias := false
	if pid == "" {
		if alias := strings.TrimSpace(argutil.Str(args, "project", "")); alias != "" {
			pid = alias
			usedAlias = true
		}
	}
	if pid == "" {
		return args, nil
	}
	// Workflow, jobs, bootstrap, handoff, skills, and browser_cdp handle project_id natively.
	switch opName {
	case "project_manage", "task_manage", "worker_manage", "workspace_bootstrap", "session_handoff",
		"skill_list", "skill_manage", "job_inspect", "job_progress", "resource_lock", "browser_cdp", "codemode":
		if usedAlias {
			out := make(map[string]any, len(args))
			for k, v := range args {
				out[k] = v
			}
			out["project_id"] = pid
			delete(out, "project")
			return out, nil
		}
		return args, nil
	}

	projectRoot, err := resolve(ctx, pid)
	if err != nil {
		return nil, err
	}

	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}
	if usedAlias {
		out["project_id"] = pid
		delete(out, "project")
	}

	switch opName {
	case "file_read", "file_search", "file_tree", "file_write", "repo_map", "symbol_search", "semantic_nav":
		out["path"] = JoinProjectPath(projectRoot, argutil.Str(out, "path", ""))
		delete(out, "project_id")
	case "file_edit":
		if !rewriteEditPaths(out, projectRoot) {
			out["path"] = JoinProjectPath(projectRoot, argutil.Str(out, "path", ""))
		}
		delete(out, "project_id")
	case "git_ops", "test_run":
		out["repo_path"] = JoinProjectPath(projectRoot, argutil.Str(out, "repo_path", ""))
		delete(out, "project_id")
	case "shell_exec", "pty_session", "code_run":
		out["cwd"] = JoinProjectPath(projectRoot, argutil.Str(out, "cwd", ""))
		delete(out, "project_id")
	case "job_start":
		// Keep project_id for job metadata filtering while routing cwd to the project root.
		out["cwd"] = JoinProjectPath(projectRoot, argutil.Str(out, "cwd", ""))
	case "lsp_query":
		if p := strings.TrimSpace(argutil.Str(out, "path", "")); p != "" {
			out["path"] = JoinProjectPath(projectRoot, p)
		}
		if r := strings.TrimSpace(argutil.Str(out, "root", "")); r != "" {
			out["root"] = JoinProjectPath(projectRoot, r)
		} else if strings.TrimSpace(argutil.Str(out, "path", "")) == "" {
			out["root"] = projectRoot
		}
		delete(out, "project_id")
	case "monitor":
		kind := strings.ToLower(strings.TrimSpace(argutil.Str(out, "kind", "")))
		if kind == "file" || kind == "log" {
			out["target"] = JoinProjectPath(projectRoot, argutil.Str(out, "target", ""))
		}
		delete(out, "project_id")
	case "multi_edit":
		rewriteEditPaths(out, projectRoot)
		delete(out, "project_id")
	case "checkpoint_manage":
		if paths := StringValues(out["paths"]); len(paths) > 0 {
			rewritten := make([]any, len(paths))
			for i, p := range paths {
				rewritten[i] = JoinProjectPath(projectRoot, p)
			}
			out["paths"] = rewritten
		}
		delete(out, "project_id")
	case "apply_patch":
		if patch := argutil.Str(out, "patch", ""); patch != "" && projectRoot != "." {
			out["patch"] = PrefixPatchPaths(patch, projectRoot)
		}
		delete(out, "project_id")
	}
	return out, nil
}

func rewriteEditPaths(out map[string]any, projectRoot string) bool {
	rawEdits, ok := out["edits"].([]any)
	if !ok {
		return false
	}
	topPath := strings.TrimSpace(argutil.Str(out, "path", ""))
	rewritten := make([]any, len(rawEdits))
	for i, item := range rawEdits {
		if m, ok := item.(map[string]any); ok {
			cp := make(map[string]any, len(m))
			for k, v := range m {
				cp[k] = v
			}
			editPath := strings.TrimSpace(argutil.Str(cp, "path", ""))
			if editPath == "" && topPath != "" {
				editPath = topPath
			}
			cp["path"] = JoinProjectPath(projectRoot, editPath)
			rewritten[i] = cp
		} else {
			rewritten[i] = item
		}
	}
	out["edits"] = rewritten
	if topPath != "" {
		out["path"] = JoinProjectPath(projectRoot, topPath)
	}
	return true
}

// PrefixPatchPaths prefixes unified-diff header paths with projectRoot.
func PrefixPatchPaths(patch, projectRoot string) string {
	lines := strings.Split(patch, "\n")
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "--- a/"):
			lines[i] = "--- a/" + filepath.ToSlash(JoinProjectPath(projectRoot, strings.TrimPrefix(line, "--- a/")))
		case strings.HasPrefix(line, "+++ b/"):
			lines[i] = "+++ b/" + filepath.ToSlash(JoinProjectPath(projectRoot, strings.TrimPrefix(line, "+++ b/")))
		}
	}
	return strings.Join(lines, "\n")
}

// FirstRows extracts up to maxRows object rows from result[key].
func FirstRows(result any, key string, maxRows int) []map[string]any {
	object, _ := result.(map[string]any)
	switch rows := object[key].(type) {
	case []map[string]any:
		return rows[:min(maxRows, len(rows))]
	case []any:
		limit := min(maxRows, len(rows))
		out := make([]map[string]any, 0, limit)
		for _, row := range rows[:limit] {
			if item, ok := row.(map[string]any); ok {
				out = append(out, item)
			}
		}
		return out
	default:
		return []map[string]any{}
	}
}

// StringValues extracts string elements from []any or []string.
func StringValues(raw any) []string {
	switch values := raw.(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				out = append(out, text)
			}
		}
		return out
	case []string:
		return values
	default:
		return nil
	}
}
