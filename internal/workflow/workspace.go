package workflow

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	maxContextFile  = 256 << 10
	maxSkillEntries = 128
	maxSkillDepth   = 8
)

func (m *Manager) contextFile(path string) (string, bool, error) {
	b, err := m.readBound(path, maxContextFile)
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

func (m *Manager) bootstrap(args record) (any, error) {
	pid := str(args, "project_id")
	root, err := m.projectRoot(pid)
	if err != nil {
		return nil, err
	}
	base, overrides, effective := record{}, record{}, record{}
	for _, name := range []string{"IDENTITY.md", "PERSONALITY.md", "AGENTS.md", "MEMORY.md", "GEMINI.md"} {
		s, exists, err := m.contextFile(name)
		if err != nil {
			return nil, err
		}
		if exists {
			base[name] = s
			effective[name] = record{"source": "root", "content": s}
		}
		if root == "." {
			continue
		}
		s, exists, err = m.contextFile(filepath.Join(root, name))
		if err != nil {
			return nil, err
		}
		if exists {
			overrides[name] = s
			effective[name] = record{"source": "project", "content": s}
		}
	}
	items := []record{}
	for _, t := range m.state.Tasks {
		if (pid == "" || t.ProjectID == pid) && t.Status != "done" && t.Status != "cancelled" {
			items = append(items, record{"task_id": t.ID, "session_id": t.SessionID, "title": t.Title, "status": t.Status, "project_id": t.ProjectID})
		}
	}
	slices.SortFunc(items, func(a, b record) int { return strings.Compare(str(a, "task_id"), str(b, "task_id")) })
	if len(items) > 25 {
		items = items[:25]
	}
	projectRows := []*project{}
	for _, p := range m.state.Projects {
		projectRows = append(projectRows, p)
	}
	slices.SortFunc(projectRows, func(a, b *project) int { return strings.Compare(a.ID, b.ID) })
	if len(projectRows) > 20 {
		projectRows = projectRows[:20]
	}
	return record{"ok": true, "workspace_root": m.root, "project_id": pid, "project_dir": root, "root_context": base, "project_overrides": overrides, "effective_context": effective,
		"state": record{"projects": projectRows, "active_tasks": items, "cursor": m.state.Cursor}, "legacy_quarantined": m.legacy}, nil
}

type section struct{ Name, Body string }

func memorySections(body string) (string, []section) {
	lines := strings.Split(body, "\n")
	var sections []section
	start := 0
	preamble := body
	for i, line := range lines {
		if !strings.HasPrefix(line, "## ") {
			continue
		}
		if len(sections) == 0 {
			preamble = strings.Join(lines[:i], "\n")
		} else {
			sections[len(sections)-1].Body = strings.Join(lines[start:i], "\n")
		}
		sections = append(sections, section{Name: strings.TrimSpace(line[3:])})
		start = i + 1
	}
	if len(sections) > 0 {
		sections[len(sections)-1].Body = strings.Join(lines[start:], "\n")
	}
	return preamble, sections
}

func (m *Manager) memory(args record) (any, error) {
	root, err := m.projectRoot(str(args, "project_id"))
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, "MEMORY.md")
	body, exists, err := m.contextFile(path)
	if err != nil {
		return nil, err
	}
	sha := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	act := action(args, "read")
	name := strings.TrimSpace(str(args, "section"))
	if strings.ContainsAny(name, "\n\r") || len(name) > 256 {
		return nil, errors.New("invalid memory section")
	}
	preamble, sections := memorySections(body)
	idx := slices.IndexFunc(sections, func(s section) bool { return strings.EqualFold(s.Name, name) })
	switch act {
	case "read":
		names := []string{}
		for _, s := range sections {
			names = append(names, s.Name)
		}
		content := body
		if name != "" {
			content = ""
			if idx >= 0 {
				content = strings.Trim(sections[idx].Body, "\n")
			}
		}
		out := record{"path": path, "exists": exists, "sections": names, "section": name, "content": content, "sha256": nil}
		if exists {
			out["sha256"] = sha
		}
		return out, nil
	case "search":
		query := strings.TrimSpace(str(args, "query"))
		if query == "" {
			return nil, errors.New("memory query required")
		}
		matches := []record{}
		active := ""
		count := 0
		for i, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "## ") {
				active = strings.TrimSpace(line[3:])
			}
			if strings.Contains(strings.ToLower(line), strings.ToLower(query)) {
				count++
				if len(matches) < 200 {
					matches = append(matches, record{"line": i + 1, "section": active, "text": line})
				}
			}
		}
		return record{"path": path, "query": query, "count": count, "matches": matches, "truncated": count > len(matches)}, nil
	case "append", "replace_section":
		content := strings.Trim(str(args, "content"), "\n")
		if strings.TrimSpace(content) == "" || (act == "replace_section" && name == "") {
			return nil, errors.New("content and any required section must be nonempty")
		}
		if expected := str(args, "expected_sha256"); expected != "" && (!exists || expected != sha) {
			return nil, errors.New("memory revision is stale")
		}
		if name == "" {
			body = strings.TrimRight(body, "\n")
			if body != "" {
				body += "\n\n"
			}
			body += content + "\n"
		} else {
			if idx < 0 {
				sections = append(sections, section{Name: name, Body: content})
			} else if act == "replace_section" {
				sections[idx].Body = content
			} else {
				existing := strings.Trim(sections[idx].Body, "\n")
				if existing != "" {
					existing += "\n"
				}
				sections[idx].Body = existing + content
			}
			body = strings.TrimRight(preamble, "\n")
			for _, s := range sections {
				if body != "" {
					body += "\n\n"
				}
				body += "## " + s.Name + "\n\n" + strings.Trim(s.Body, "\n")
			}
			body += "\n"
		}
		if err := m.atomicWrite(path, []byte(body), maxContextFile); err != nil {
			return nil, err
		}
		return record{"action": act, "path": path, "section": name, "created_section": name != "" && idx < 0, "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}, nil
	default:
		return nil, fmt.Errorf("unsupported memory action %q", act)
	}
}

func (m *Manager) dirEntries(path string, limit int) ([]os.DirEntry, error) {
	if err := m.noSymlinks(path); err != nil {
		return nil, err
	}
	f, err := m.files.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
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

func (m *Manager) frontmatter(path string) (record, error) {
	if err := m.noSymlinks(path); err != nil {
		return nil, err
	}
	f, err := m.files.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxContextFile {
		return nil, errors.New("skill entrypoint must be a bounded regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, 8192))
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	meta := record{}
	if len(lines) == 0 || lines[0] != "---" {
		return meta, nil
	}
	for _, line := range lines[1:] {
		if line == "---" {
			return meta, nil
		}
		key, value, found := strings.Cut(line, ":")
		if found && (key == "name" || key == "description") {
			meta[key] = strings.Trim(strings.TrimSpace(value), "\"'")
		}
	}
	return nil, errors.New("skill frontmatter exceeds discovery bounds or has no closing delimiter")
}

func (m *Manager) skillMetadata(dir, name, scope string) (record, error) {
	path := filepath.Join(dir, "SKILL.md")
	meta, err := m.frontmatter(path)
	if err != nil {
		return nil, err
	}
	display := str(meta, "name")
	if display == "" {
		display = name
	}
	return record{"name": display, "dir_name": name, "description": str(meta, "description"), "scope": scope, "path": path, "frontmatter": meta}, nil
}

func (m *Manager) skills(args record) (any, error) {
	root, err := m.projectRoot(str(args, "project_id"))
	if err != nil {
		return nil, err
	}
	items := map[string]record{}
	counts := map[string]int{}
	dirs, scopes := []string{"skills"}, []string{"workspace"}
	if root != "." {
		dirs = append(dirs, filepath.Join(root, "skills"))
		scopes = append(scopes, "project")
	}
	for i, dir := range dirs {
		entries, err := m.dirEntries(dir, maxSkillEntries)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if !validID(name) || !entry.IsDir() {
				continue
			}
			meta, err := m.skillMetadata(filepath.Join(dir, name), name, scopes[i])
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if i == 1 {
				meta["overrides_workspace"] = items[name] != nil
			}
			items[name] = meta
			counts[scopes[i]]++
		}
	}
	rows := []record{}
	for _, item := range items {
		rows = append(rows, item)
	}
	slices.SortFunc(rows, func(a, b record) int { return strings.Compare(str(a, "dir_name"), str(b, "dir_name")) })
	return record{"skills": rows, "count": len(rows), "workspace_count": counts["workspace"], "project_count": counts["project"]}, nil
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

func (m *Manager) skillFiles(dir string) ([]string, error) {
	files := []string{}
	seen := 0
	var walk func(string, int) error
	walk = func(rel string, depth int) error {
		entries, err := m.dirEntries(filepath.Join(dir, rel), maxSkillEntries-seen)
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

func (m *Manager) skill(args record) (any, error) {
	name := str(args, "name")
	if !validID(name) {
		return nil, errors.New("invalid skill name")
	}
	root, err := m.projectRoot(str(args, "project_id"))
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "skills", name)
	act := action(args, "read")
	scope := "workspace"
	if root != "." {
		scope = "project"
	}
	switch act {
	case "read", "read_file":
		meta, err := m.skillMetadata(dir, name, scope)
		if errors.Is(err, os.ErrNotExist) && scope == "project" {
			dir = filepath.Join("skills", name)
			meta, err = m.skillMetadata(dir, name, "workspace")
		}
		if err != nil {
			return nil, err
		}
		file := "SKILL.md"
		if act == "read_file" {
			file = str(args, "path")
			if !safeSkillFile(file) {
				return nil, errors.New("invalid skill-relative file path")
			}
		}
		content, exists, err := m.contextFile(filepath.Join(dir, file))
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, errors.New("skill file not found")
		}
		meta["content"] = content
		meta["path"] = filepath.Join(dir, file)
		if act == "read" {
			files, err := m.skillFiles(dir)
			if err != nil {
				return nil, err
			}
			meta["references"] = slices.DeleteFunc(files, func(f string) bool { return f == "SKILL.md" })
		}
		return meta, nil
	case "install_local":
		return m.installSkill(args, dir, name)
	case "remove":
		if _, err := m.userDir(dir, false); err != nil {
			return nil, err
		}
		if _, err := m.frontmatter(filepath.Join(dir, "SKILL.md")); err != nil {
			return nil, err
		}
		quarantine := filepath.Join(m.dir, "quarantine")
		if err := m.makeDirs(quarantine); err != nil {
			return nil, err
		}
		dest := filepath.Join(quarantine, name+"-"+uid())
		if err := m.files.Rename(dir, dest); err != nil {
			return nil, err
		}
		return record{"action": act, "name": name, "removed": dir, "quarantined_at": dest}, nil
	case "install_git":
		return nil, errors.New("remote skill installation is unavailable; stage a local workspace copy")
	default:
		return nil, fmt.Errorf("unsupported skill action %q", act)
	}
}

func (m *Manager) installSkill(args record, dir, name string) (any, error) {
	src, err := m.userDir(str(args, "source"), false)
	if err != nil {
		return nil, err
	}
	if src == "." || within(dir, src) || within(src, dir) {
		return nil, errors.New("skill source overlaps destination or workspace root")
	}
	meta, err := m.frontmatter(filepath.Join(src, "SKILL.md"))
	if err != nil {
		return nil, err
	}
	if err := m.noSymlinks(dir); err != nil {
		return nil, err
	}
	if _, err := m.files.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("destination skill already exists or cannot be inspected")
	}
	files, err := m.skillFiles(src)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(dir)
	if err := m.makeDirs(parent); err != nil {
		return nil, err
	}
	stage := filepath.Join(parent, ".workflow-"+uid())
	if err := m.files.Mkdir(stage, 0700); err != nil {
		return nil, err
	}
	defer m.files.RemoveAll(stage)
	budget := 2 << 20
	for _, file := range files {
		b, err := m.readBound(filepath.Join(src, file), min(maxContextFile, budget))
		if err != nil {
			return nil, err
		}
		budget -= len(b)
		path := filepath.Join(stage, file)
		if err := m.makeDirs(filepath.Dir(path)); err != nil {
			return nil, err
		}
		if err := m.atomicWrite(path, b, maxContextFile); err != nil {
			return nil, err
		}
	}
	if err := m.files.Rename(stage, dir); err != nil {
		return nil, err
	}
	return record{"action": "install_local", "name": name, "path": dir, "frontmatter": meta, "files": files}, nil
}
