package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// resolveProjectRoot looks up an explicitly registered project_id and returns its root_path.
// No global active project exists; unknown project_ids fail explicitly.
func (app *application) resolveProjectRoot(ctx context.Context, projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", nil
	}
	res, err := app.workflow.Call(ctx, "project_manage", map[string]any{"action": "list"})
	if err != nil {
		return "", fmt.Errorf("project lookup failed for %q: %w", projectID, err)
	}
	for _, row := range firstRows(res, "projects", 500) {
		if strings.TrimSpace(stringValue(row["project_id"])) == projectID {
			root := strings.TrimSpace(stringValue(row["root_path"]))
			if root == "" {
				return "", fmt.Errorf("project %q has no root_path", projectID)
			}
			return root, nil
		}
	}
	return "", fmt.Errorf("unknown project_id %q (register via project_manage first)", projectID)
}

func joinProjectPath(projectRoot, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "." {
		return projectRoot
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "~/") || raw == "~" {
		return raw
	}
	return filepath.Join(projectRoot, raw)
}

// applyProjectRouting rewrites relative paths in tool arguments against an explicitly
// supplied project_id's root_path, isolating concurrent multi-project operations without
// any global active-project state.
func (app *application) applyProjectRouting(ctx context.Context, opName string, args map[string]any) (map[string]any, error) {
	if args == nil {
		return args, nil
	}
	pid := strings.TrimSpace(stringValue(args["project_id"]))
	if pid == "" {
		return args, nil
	}
	// Workflow, jobs, bootstrap, handoff, skills, and browser_cdp handle project_id natively.
	switch opName {
	case "project_manage", "task_manage", "worker_manage", "workspace_bootstrap", "session_handoff",
		"skill_list", "skill_manage", "job_inspect", "job_progress", "resource_lock", "browser_cdp":
		return args, nil
	}

	projectRoot, err := app.resolveProjectRoot(ctx, pid)
	if err != nil {
		return nil, err
	}

	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}

	switch opName {
	case "file_read", "file_search", "file_tree", "file_write", "file_edit", "repo_map", "symbol_search":
		out["path"] = joinProjectPath(projectRoot, stringValue(out["path"]))
		delete(out, "project_id")
	case "git_ops", "test_run":
		out["repo_path"] = joinProjectPath(projectRoot, stringValue(out["repo_path"]))
		delete(out, "project_id")
	case "shell_exec", "pty_session", "code_run":
		out["cwd"] = joinProjectPath(projectRoot, stringValue(out["cwd"]))
		delete(out, "project_id")
	case "job_start":
		// Keep project_id for job metadata filtering while routing cwd to the project root.
		out["cwd"] = joinProjectPath(projectRoot, stringValue(out["cwd"]))
	case "lsp_query":
		if p := strings.TrimSpace(stringValue(out["path"])); p != "" {
			out["path"] = joinProjectPath(projectRoot, p)
		}
		if r := strings.TrimSpace(stringValue(out["root"])); r != "" {
			out["root"] = joinProjectPath(projectRoot, r)
		} else if strings.TrimSpace(stringValue(out["path"])) == "" {
			out["root"] = projectRoot
		}
		delete(out, "project_id")
	case "monitor":
		kind := strings.ToLower(strings.TrimSpace(stringValue(out["kind"])))
		if kind == "file" || kind == "log" {
			out["target"] = joinProjectPath(projectRoot, stringValue(out["target"]))
		}
		delete(out, "project_id")
	case "multi_edit":
		if rawEdits, ok := out["edits"].([]any); ok {
			rewritten := make([]any, len(rawEdits))
			for i, item := range rawEdits {
				if m, ok := item.(map[string]any); ok {
					cp := make(map[string]any, len(m))
					for k, v := range m {
						cp[k] = v
					}
					cp["path"] = joinProjectPath(projectRoot, stringValue(cp["path"]))
					rewritten[i] = cp
				} else {
					rewritten[i] = item
				}
			}
			out["edits"] = rewritten
		}
		delete(out, "project_id")
	case "checkpoint_manage":
		if paths := stringValues(out["paths"]); len(paths) > 0 {
			rewritten := make([]any, len(paths))
			for i, p := range paths {
				rewritten[i] = joinProjectPath(projectRoot, p)
			}
			out["paths"] = rewritten
		}
		delete(out, "project_id")
	case "apply_patch":
		if patch := stringValue(out["patch"]); patch != "" && projectRoot != "." {
			out["patch"] = prefixPatchPaths(patch, projectRoot)
		}
		delete(out, "project_id")
	}
	return out, nil
}

func prefixPatchPaths(patch, projectRoot string) string {
	lines := strings.Split(patch, "\n")
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "--- a/"):
			lines[i] = "--- a/" + filepath.ToSlash(joinProjectPath(projectRoot, strings.TrimPrefix(line, "--- a/")))
		case strings.HasPrefix(line, "+++ b/"):
			lines[i] = "+++ b/" + filepath.ToSlash(joinProjectPath(projectRoot, strings.TrimPrefix(line, "+++ b/")))
		}
	}
	return strings.Join(lines, "\n")
}

// compactToolReceipt strips noisy default-false, nil, and empty fields from execution
// receipts to reduce MCP tool-result token overhead without dropping semantic data.
func compactToolReceipt(opName string, res any) any {
	m, ok := res.(map[string]any)
	if !ok {
		return res
	}
	switch opName {
	case "shell_exec", "code_run":
		for _, k := range []string{"canceled", "timed_out", "truncated", "used_systemd_scope", "read_only"} {
			if b, ok := m[k].(bool); ok && !b {
				delete(m, k)
			}
		}
		if m["spill_path"] == nil {
			delete(m, "spill_path")
		}
		if s, ok := m["stderr"].(string); ok && s == "" {
			delete(m, "stderr")
		}
	case "file_write", "file_edit", "multi_edit", "apply_patch":
		for _, k := range []string{"diff_truncated", "dry_run"} {
			if b, ok := m[k].(bool); ok && !b {
				delete(m, k)
			}
		}
	}
	return m
}
