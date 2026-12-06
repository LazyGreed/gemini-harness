package workflow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

type stream struct {
	ID          string         `json:"stream_id"`
	TaskID      string         `json:"task_id"`
	Worktree    string         `json:"worktree_path"`
	Branch      string         `json:"branch"`
	InitialRef  string         `json:"initial_ref"`
	BaseRef     string         `json:"base_ref"`
	Writes      []string       `json:"write_globs"`
	Reads       []string       `json:"read_globs"`
	Depends     []string       `json:"depends"`
	ReadDepends []string       `json:"read_depends"`
	Verdict     *verdictRecord `json:"verdict,omitempty"`
}

func globArgs(args record, key string) ([]string, error) {
	values, err := listArg(args, key)
	if err != nil {
		return nil, err
	}
	for i, g := range values {
		g = strings.TrimPrefix(g, "./")
		if strings.HasSuffix(g, "/") {
			g += "**"
		}
		if len(g) > 256 || strings.ContainsAny(g, "\\\r\n") {
			return nil, fmt.Errorf("invalid glob %q", g)
		}
		for _, p := range strings.Split(g, "/") {
			if p == "" || p == "." || p == ".." || (p != "**" && strings.Contains(p, "**")) {
				return nil, fmt.Errorf("invalid glob %q (use ** as a whole path component)", g)
			}
		}
		values[i] = g
	}
	slices.Sort(values)
	return slices.Compact(values), nil
}

func segmentMatch(a, b string, wildcardB bool) bool {
	x, y := []rune(a), []rune(b)
	memo := map[[2]int]bool{}
	var walk func(int, int) bool
	walk = func(i, j int) bool {
		key := [2]int{i, j}
		if v, ok := memo[key]; ok {
			return v
		}
		var ok bool
		switch {
		case i == len(x) && j == len(y):
			ok = true
		case i < len(x) && x[i] == '*':
			ok = walk(i+1, j) || (j < len(y) && walk(i, j+1))
		case wildcardB && j < len(y) && y[j] == '*':
			ok = walk(i, j+1) || (i < len(x) && walk(i+1, j))
		case i < len(x) && j < len(y):
			ok = (x[i] == y[j] || x[i] == '?' || (wildcardB && y[j] == '?')) && walk(i+1, j+1)
		}
		memo[key] = ok
		return ok
	}
	return walk(0, 0)
}

func pathMatch(a, b string, wildcardB bool) bool {
	x, y := strings.Split(a, "/"), strings.Split(b, "/")
	memo := map[[2]int]bool{}
	var walk func(int, int) bool
	walk = func(i, j int) bool {
		key := [2]int{i, j}
		if v, ok := memo[key]; ok {
			return v
		}
		var ok bool
		switch {
		case i == len(x) && j == len(y):
			ok = true
		case i < len(x) && x[i] == "**":
			ok = walk(i+1, j) || (j < len(y) && walk(i, j+1))
		case wildcardB && j < len(y) && y[j] == "**":
			ok = walk(i, j+1) || (i < len(x) && walk(i+1, j))
		case i < len(x) && j < len(y):
			ok = segmentMatch(x[i], y[j], wildcardB) && walk(i+1, j+1)
		}
		memo[key] = ok
		return ok
	}
	return walk(0, 0)
}

func matchesAny(path string, globs []string) bool {
	for _, g := range globs {
		if pathMatch(g, path, false) {
			return true
		}
	}
	return false
}

func overlapping(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if pathMatch(x, y, true) || pathMatch(y, x, true) {
				return true
			}
		}
	}
	return false
}

func deps(s *stream) []string { return append(slices.Clone(s.Depends), s.ReadDepends...) }

func orderStreams(streams map[string]*stream, strict bool) ([]string, error) {
	ids := make([]string, 0, len(streams))
	for id := range streams {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	order := []string{}
	marks := map[string]int{}
	var visit func(string) error
	visit = func(id string) error {
		switch marks[id] {
		case 1:
			return fmt.Errorf("dependency cycle at %s", id)
		case 2:
			return nil
		}
		s := streams[id]
		if s == nil {
			if strict {
				return fmt.Errorf("missing dependency %s", id)
			}
			return nil
		}
		marks[id] = 1
		for _, up := range deps(s) {
			if err := visit(up); err != nil {
				return err
			}
		}
		marks[id] = 2
		order = append(order, id)
		return nil
	}
	for _, id := range ids {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return order, nil
}

func (m *Manager) streamCheckout(ctx context.Context, t *task, s *stream) (checkout, string, error) {
	repo := filepath.Join(m.root, t.Root)
	c, err := m.linked(ctx, repo, s.Worktree)
	if err != nil {
		return checkout{}, "", err
	}
	if c.Branch != s.Branch || c.Detached {
		return checkout{}, "", errors.New("stale stream checkout branch")
	}
	base, err := checkBase(ctx, repo, s.BaseRef)
	if err != nil {
		return checkout{}, "", err
	}
	if err := ancestor(ctx, c.Path, base, c.Head); err != nil {
		return checkout{}, "", err
	}
	return c, base, nil
}

func (m *Manager) define(ctx context.Context, t *task, args record) (any, error) {
	id := str(args, "stream_id")
	if !validID(id) {
		return nil, errors.New("invalid stream_id")
	}
	if t.Streams[id] != nil {
		return nil, errors.New("stream binding is immutable")
	}
	if len(t.Streams) >= maxStreams {
		return nil, errors.New("stream limit reached")
	}
	if act := str(args, "status"); act != "" && act != "planned" {
		return nil, errors.New("new streams start in planned state")
	}
	if t.Status == "done" || t.Status == "cancelled" {
		return nil, errors.New("task is closed")
	}
	repo, err := m.repo(ctx, t.Root)
	if err != nil {
		return nil, err
	}
	path, err := checkoutPath(repo, t.ID, "stream", id, 0)
	if err != nil {
		return nil, err
	}
	if raw := str(args, "worktree_path"); raw != "" {
		rel, err := m.relative(raw)
		if err != nil || filepath.Join(m.root, rel) != path {
			return nil, errors.New("stream must use its canonical checkout path")
		}
	}
	c, err := m.linked(ctx, repo, path)
	if err != nil {
		return nil, err
	}
	if c.Detached {
		return nil, errors.New("stream checkout must have a branch")
	}
	baseRef := str(args, "base_ref")
	baseBranch, _, err := refParts(baseRef)
	if err != nil {
		return nil, err
	}
	if baseBranch == c.Branch {
		return nil, errors.New("stream must use a separate branch from base")
	}
	base, err := checkBase(ctx, repo, baseRef)
	if err != nil {
		return nil, err
	}
	if err := ancestor(ctx, c.Path, base, c.Head); err != nil {
		return nil, err
	}
	if err := m.clean(ctx, c, false); err != nil {
		return nil, err
	}
	writes, err := globArgs(args, "write_globs")
	if err != nil {
		return nil, err
	}
	if len(writes) == 0 {
		return nil, errors.New("nonempty write_globs required")
	}
	reads, err := globArgs(args, "read_globs")
	if err != nil {
		return nil, err
	}
	hard, err := listArg(args, "depends")
	if err != nil {
		return nil, err
	}
	read, err := listArg(args, "read_depends")
	if err != nil {
		return nil, err
	}
	s := &stream{ID: id, TaskID: t.ID, Worktree: path, Branch: c.Branch, InitialRef: c.Ref, BaseRef: baseRef, Writes: writes, Reads: reads, Depends: hard, ReadDepends: read}
	seen := map[string]bool{}
	for _, d := range deps(s) {
		if !validID(d) || seen[d] || d == id {
			return nil, fmt.Errorf("invalid or duplicate dependency %s", d)
		}
		seen[d] = true
	}
	for _, other := range t.Streams {
		if other.BaseRef != baseRef {
			return nil, errors.New("streams must share the same base ref")
		}
		if other.Branch == c.Branch || other.Worktree == c.Path || overlapping(writes, other.Writes) {
			return nil, fmt.Errorf("overlapping write ownership or checkout with %s", other.ID)
		}
		if overlapping(reads, other.Writes) && !slices.Contains(read, other.ID) {
			return nil, fmt.Errorf("read overlap with %s requires read_depends", other.ID)
		}
		if overlapping(other.Reads, writes) && !slices.Contains(other.ReadDepends, id) {
			return nil, fmt.Errorf("read overlap with %s requires read_depends", id)
		}
	}
	for _, up := range read {
		if other := t.Streams[up]; other != nil && !overlapping(reads, other.Writes) {
			return nil, fmt.Errorf("read dependency %s does not overlap read paths", up)
		}
	}
	for _, other := range t.Streams {
		if slices.Contains(other.ReadDepends, id) && !overlapping(other.Reads, writes) {
			return nil, fmt.Errorf("read dependency from %s does not overlap read paths", other.ID)
		}
	}
	t.Streams[id] = s
	if _, err := orderStreams(t.Streams, false); err != nil {
		delete(t.Streams, id)
		return nil, err
	}
	if err := m.persist(); err != nil {
		return nil, err
	}
	return record{"ok": true, "action": "define_stream", "plan": s}, nil
}

func (m *Manager) plans(ctx context.Context, args record) (any, error) {
	act := action(args, "list")
	tid, sid := str(args, "task_id"), str(args, "stream_id")
	if act == "list" {
		items := []*stream{}
		for _, t := range m.state.Tasks {
			if tid == "" || tid == t.ID {
				for _, s := range t.Streams {
					items = append(items, s)
				}
			}
		}
		slices.SortFunc(items, func(a, b *stream) int { return strings.Compare(a.TaskID+"/"+a.ID, b.TaskID+"/"+b.ID) })
		return record{"ok": true, "action": act, "plans": items, "count": len(items)}, nil
	}
	t := m.state.Tasks[tid]
	if t == nil {
		return nil, errors.New("unknown task")
	}
	if act == "define_stream" {
		return m.define(ctx, t, args)
	}
	if sid != "" && t.Streams[sid] == nil {
		return nil, errors.New("unknown stream")
	}
	if len(t.Streams) == 0 {
		return nil, errors.New("no streams planned")
	}
	order, err := orderStreams(t.Streams, true)
	if err != nil {
		return nil, err
	}
	if raw := str(args, "repo_path"); raw != "" {
		rel, err := m.relative(raw)
		if err != nil || rel != t.Root {
			return nil, errors.New("repository disagrees with immutable task root")
		}
	}
	if ref := str(args, "base_ref"); ref != "" && ref != t.Streams[order[0]].BaseRef {
		return nil, errors.New("base ref disagrees with plan")
	}
	issues := []string{}
	observed := []record{}
	if act == "join_check" {
		return m.joinCheck(ctx, t, order, args)
	}
	if act != "preflight" && act != "ready" && act != "invalidate" {
		return nil, fmt.Errorf("unsupported plan action %q", act)
	}
	selected := []string{}
	for _, id := range order {
		if sid != "" && id != sid {
			continue
		}
		s := t.Streams[id]
		c, _, err := m.streamCheckout(ctx, t, s)
		if err == nil {
			err = m.clean(ctx, c, false)
		}
		if err == nil && act == "ready" {
			_, err = m.dependencies(ctx, t, s)
		}
		if err == nil && act == "invalidate" {
			_, err = m.checkedPass(ctx, t, s, map[string]string{})
		}
		if err != nil {
			issues = append(issues, id+": "+err.Error())
			continue
		}
		selected = append(selected, id)
		observed = append(observed, record{"stream_id": id, "worktree": c.Path, "branch": c.Branch, "head": c.Head, "ref": c.Ref})
	}
	_, base, _ := refParts(t.Streams[order[0]].BaseRef)
	out := record{
		"ok":            len(issues) == 0,
		"action":        act,
		"adaptive_path": adaptivePath(t, order),
		"order":         order,
		"errors":        issues,
		"base":          base,
		"streams":       observed,
	}
	if act == "ready" {
		out["ready_streams"] = selected
	}
	if act == "invalidate" {
		out["valid_streams"] = selected
	}
	return out, nil
}

func adaptivePath(t *task, order []string) string {
	for _, id := range order {
		if s := t.Streams[id]; s != nil && (len(s.Depends) > 0 || len(s.ReadDepends) > 0) {
			return "promoted_dag"
		}
	}
	if len(order) <= 1 {
		return "single_stream_fast"
	}
	return "independent_parallel"
}

func (m *Manager) dependencies(ctx context.Context, t *task, s *stream) (map[string]string, error) {
	out := map[string]string{}
	memo := map[string]string{}
	for _, id := range deps(s) {
		up := t.Streams[id]
		if up == nil {
			return nil, fmt.Errorf("missing dependency %s", id)
		}
		ref, err := m.checkedPass(ctx, t, up, memo)
		if err != nil {
			return nil, fmt.Errorf("dependency %s: %w", id, err)
		}
		out[id] = ref
	}
	return out, nil
}

func (m *Manager) checkedPass(ctx context.Context, t *task, s *stream, memo map[string]string) (string, error) {
	if ref := memo[s.ID]; ref != "" {
		return ref, nil
	}
	v := s.Verdict
	if v == nil || v.Verdict != "PASS" {
		return "", fmt.Errorf("no current PASS for %s", s.ID)
	}
	if m.pathBusy(s.Worktree) {
		return "", fmt.Errorf("dependency %s is busy", s.ID)
	}
	c, base, err := m.streamCheckout(ctx, t, s)
	if err != nil {
		return "", err
	}
	if c.Ref != v.Ref || s.BaseRef != v.BaseRef {
		return "", fmt.Errorf("stale PASS for %s", s.ID)
	}
	ev := m.state.Evidence[v.Evidence]
	if ev == nil || !ev.Passed || ev.Ref != v.Ref || ev.BaseRef != v.BaseRef || ev.TaskID != t.ID || ev.StreamID != s.ID || ev.Worktree != c.Path {
		return "", fmt.Errorf("missing bound evidence for %s", s.ID)
	}
	snapshot, err := m.snapshot(ctx, c)
	if err != nil {
		return "", err
	}
	if snapshot != ev.Snapshot {
		return "", fmt.Errorf("stale checkout snapshot for %s", s.ID)
	}
	for _, id := range deps(s) {
		up := t.Streams[id]
		if up == nil {
			return "", fmt.Errorf("missing dependency %s", id)
		}
		ref, err := m.checkedPass(ctx, t, up, memo)
		if err != nil {
			return "", err
		}
		seen := v.Dependencies[id]
		if seen == ref {
			continue
		}
		if !slices.Contains(s.ReadDepends, id) {
			return "", fmt.Errorf("stale hard dependency %s", id)
		}
		oldBranch, old, err := refParts(seen)
		_, head, _ := refParts(ref)
		if err != nil || oldBranch != up.Branch {
			return "", fmt.Errorf("invalid historical read binding %s", id)
		}
		if err := ancestor(ctx, c.Path, base, old); err != nil {
			return "", err
		}
		if err := ancestor(ctx, c.Path, old, head); err != nil {
			return "", err
		}
		paths, err := readDependencyPaths(ctx, c.Path, old, head)
		if err != nil {
			return "", err
		}
		for _, p := range paths {
			if matchesAny(p, s.Reads) {
				return "", fmt.Errorf("stale read dependency %s changed %q", id, p)
			}
		}
	}
	memo[s.ID] = v.Ref
	return v.Ref, nil
}
