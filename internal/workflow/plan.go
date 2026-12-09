package workflow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

type planService struct {
	m *Manager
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

func streamDeps(s *Stream) []string {
	return append(slices.Clone(s.Depends), s.ReadDepends...)
}

// OrderStreams returns a deterministic topological ordering of streams, checking for cycles
// and optionally rejecting missing dependency references.
func OrderStreams(streams map[string]*Stream, strict bool) ([]string, error) {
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
		for _, up := range streamDeps(s) {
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

func (p planService) streamCheckout(ctx context.Context, t *Task, s *Stream) (Checkout, string, error) {
	repo := filepath.Join(p.m.store.root, t.Root)
	c, err := (worktreeService{m: p.m}).linked(ctx, repo, s.Worktree)
	if err != nil {
		return Checkout{}, "", err
	}
	if c.Branch != s.Branch || c.Detached {
		return Checkout{}, "", errors.New("stale stream checkout branch")
	}
	base, err := checkBase(ctx, repo, s.BaseRef)
	if err != nil {
		return Checkout{}, "", err
	}
	if err := ancestor(ctx, c.Path, base, c.Head); err != nil {
		return Checkout{}, "", err
	}
	return c, base, nil
}

func (p planService) define(ctx context.Context, t *Task, args map[string]any) (DefineStreamResult, error) {
	id := argutil.Str(args, "stream_id", "")
	if !ValidID(id) {
		return DefineStreamResult{}, errors.New("invalid stream_id")
	}
	if t.Streams[id] != nil {
		return DefineStreamResult{}, errors.New("stream binding is immutable")
	}
	if len(t.Streams) >= MaxStreams {
		return DefineStreamResult{}, errors.New("stream limit reached")
	}
	if status := argutil.Str(args, "status", ""); status != "" && status != "planned" {
		return DefineStreamResult{}, errors.New("new streams start in planned state")
	}
	if TaskStatus(t.Status).IsClosed() {
		return DefineStreamResult{}, errors.New("task is closed")
	}
	wt := worktreeService{m: p.m}
	repo, err := wt.repo(ctx, t.Root)
	if err != nil {
		return DefineStreamResult{}, err
	}
	path, err := checkoutPath(repo, t.ID, "stream", id, 0)
	if err != nil {
		return DefineStreamResult{}, err
	}
	if raw := argutil.Str(args, "worktree_path", ""); raw != "" {
		rel, err := p.m.store.relative(raw)
		if err != nil || filepath.Join(p.m.store.root, rel) != path {
			return DefineStreamResult{}, errors.New("stream must use its canonical checkout path")
		}
	}
	c, err := wt.linked(ctx, repo, path)
	if err != nil {
		return DefineStreamResult{}, err
	}
	if c.Detached {
		return DefineStreamResult{}, errors.New("stream checkout must have a branch")
	}
	baseRef := argutil.Str(args, "base_ref", "")
	baseBranch, _, err := ParseRefParts(baseRef)
	if err != nil {
		return DefineStreamResult{}, err
	}
	if baseBranch == c.Branch {
		return DefineStreamResult{}, errors.New("stream must use a separate branch from base")
	}
	base, err := checkBase(ctx, repo, baseRef)
	if err != nil {
		return DefineStreamResult{}, err
	}
	if err := ancestor(ctx, c.Path, base, c.Head); err != nil {
		return DefineStreamResult{}, err
	}
	if err := wt.clean(ctx, c, false); err != nil {
		return DefineStreamResult{}, err
	}
	s, err := buildStreamFromArgs(t.ID, id, baseRef, c, args)
	if err != nil {
		return DefineStreamResult{}, err
	}
	if err := validateStreamDependencies(t, s); err != nil {
		return DefineStreamResult{}, err
	}
	t.Streams[id] = s
	if _, err := OrderStreams(t.Streams, false); err != nil {
		delete(t.Streams, id)
		return DefineStreamResult{}, err
	}
	if err := p.m.persist(); err != nil {
		return DefineStreamResult{}, err
	}
	return DefineStreamResult{OK: true, Action: "define_stream", Plan: s}, nil
}

func buildStreamFromArgs(taskID, id, baseRef string, c Checkout, args map[string]any) (*Stream, error) {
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
	hard, err := ParseListArg(args, "depends")
	if err != nil {
		return nil, err
	}
	read, err := ParseListArg(args, "read_depends")
	if err != nil {
		return nil, err
	}
	return &Stream{
		ID:          id,
		TaskID:      taskID,
		Worktree:    c.Path,
		Branch:      c.Branch,
		InitialRef:  c.Ref,
		BaseRef:     baseRef,
		Writes:      writes,
		Reads:       reads,
		Depends:     hard,
		ReadDepends: read,
	}, nil
}

func validateStreamDependencies(t *Task, s *Stream) error {
	seen := map[string]bool{}
	for _, d := range streamDeps(s) {
		if !ValidID(d) || seen[d] || d == s.ID {
			return fmt.Errorf("invalid or duplicate dependency %s", d)
		}
		seen[d] = true
	}
	for _, other := range t.Streams {
		if other.BaseRef != s.BaseRef {
			return errors.New("streams must share the same base ref")
		}
		if other.Branch == s.Branch || other.Worktree == s.Worktree || overlapping(s.Writes, other.Writes) {
			return fmt.Errorf("overlapping write ownership or checkout with %s", other.ID)
		}
		if overlapping(s.Reads, other.Writes) && !slices.Contains(s.ReadDepends, other.ID) {
			return fmt.Errorf("read overlap with %s requires read_depends", other.ID)
		}
		if overlapping(other.Reads, s.Writes) && !slices.Contains(other.ReadDepends, s.ID) {
			return fmt.Errorf("read overlap with %s requires read_depends", s.ID)
		}
	}
	for _, up := range s.ReadDepends {
		if other := t.Streams[up]; other != nil && !overlapping(s.Reads, other.Writes) {
			return fmt.Errorf("read dependency %s does not overlap read paths", up)
		}
	}
	for _, other := range t.Streams {
		if slices.Contains(other.ReadDepends, s.ID) && !overlapping(other.Reads, s.Writes) {
			return fmt.Errorf("read dependency from %s does not overlap read paths", other.ID)
		}
	}
	return nil
}

func (p planService) handle(ctx context.Context, args map[string]any) (any, error) {
	act := actionArg(args, "list")
	tid := argutil.Str(args, "task_id", "")
	sid := argutil.Str(args, "stream_id", "")
	if act == "list" {
		items := []*Stream{}
		for _, t := range p.m.store.state.Tasks {
			if tid == "" || tid == t.ID {
				for _, s := range t.Streams {
					items = append(items, s)
				}
			}
		}
		slices.SortFunc(items, func(a, b *Stream) int { return strings.Compare(a.TaskID+"/"+a.ID, b.TaskID+"/"+b.ID) })
		return PlanListReport{OK: true, Action: act, Plans: items, Count: len(items)}, nil
	}
	t := p.m.store.state.Tasks[tid]
	if t == nil {
		return nil, errors.New("unknown task")
	}
	if act == "define_stream" {
		return p.define(ctx, t, args)
	}
	if sid != "" && t.Streams[sid] == nil {
		return nil, errors.New("unknown stream")
	}
	if len(t.Streams) == 0 {
		return nil, errors.New("no streams planned")
	}
	order, err := OrderStreams(t.Streams, true)
	if err != nil {
		return nil, err
	}
	if raw := argutil.Str(args, "repo_path", ""); raw != "" {
		rel, err := p.m.store.relative(raw)
		if err != nil || rel != t.Root {
			return nil, errors.New("repository disagrees with immutable task root")
		}
	}
	if ref := argutil.Str(args, "base_ref", ""); ref != "" && ref != t.Streams[order[0]].BaseRef {
		return nil, errors.New("base ref disagrees with plan")
	}
	if act == "join_check" {
		return (verifyService{m: p.m}).joinCheck(ctx, t, order, args)
	}
	if act != "preflight" && act != "ready" && act != "invalidate" {
		return nil, fmt.Errorf("unsupported plan action %q", act)
	}
	return p.evaluatePlan(ctx, t, order, act, sid)
}

func (p planService) evaluatePlan(ctx context.Context, t *Task, order []string, act, sid string) (PlanCheckReport, error) {
	issues := []string{}
	observed := []StreamObservation{}
	selected := []string{}
	wt := worktreeService{m: p.m}
	for _, id := range order {
		if sid != "" && id != sid {
			continue
		}
		s := t.Streams[id]
		c, _, err := p.streamCheckout(ctx, t, s)
		if err == nil {
			err = wt.clean(ctx, c, false)
		}
		if err == nil && act == "ready" {
			_, err = p.dependencies(ctx, t, s)
		}
		if err == nil && act == "invalidate" {
			_, err = p.checkedPass(ctx, t, s, map[string]string{})
		}
		if err != nil {
			issues = append(issues, id+": "+err.Error())
			continue
		}
		selected = append(selected, id)
		observed = append(observed, StreamObservation{
			StreamID: id,
			Worktree: c.Path,
			Branch:   c.Branch,
			Head:     c.Head,
			Ref:      c.Ref,
		})
	}
	_, base, _ := ParseRefParts(t.Streams[order[0]].BaseRef)
	report := PlanCheckReport{
		OK:           len(issues) == 0,
		Action:       act,
		AdaptivePath: ComputeAdaptivePath(t, order),
		Order:        order,
		Errors:       issues,
		Base:         base,
		Streams:      observed,
	}
	if act == "ready" {
		report.ReadyStreams = &selected
	}
	if act == "invalidate" {
		report.ValidStreams = &selected
	}
	return report, nil
}

func (p planService) dependencies(ctx context.Context, t *Task, s *Stream) (map[string]string, error) {
	out := map[string]string{}
	memo := map[string]string{}
	for _, id := range streamDeps(s) {
		up := t.Streams[id]
		if up == nil {
			return nil, fmt.Errorf("missing dependency %s", id)
		}
		ref, err := p.checkedPass(ctx, t, up, memo)
		if err != nil {
			return nil, fmt.Errorf("dependency %s: %w", id, err)
		}
		out[id] = ref
	}
	return out, nil
}

func (p planService) checkedPass(ctx context.Context, t *Task, s *Stream, memo map[string]string) (string, error) {
	if ref := memo[s.ID]; ref != "" {
		return ref, nil
	}
	v := s.Verdict
	if v == nil || v.Verdict != "PASS" {
		return "", fmt.Errorf("no current PASS for %s", s.ID)
	}
	if p.m.pathBusy(s.Worktree) {
		return "", fmt.Errorf("dependency %s is busy", s.ID)
	}
	c, base, err := p.streamCheckout(ctx, t, s)
	if err != nil {
		return "", err
	}
	if c.Ref != v.Ref || s.BaseRef != v.BaseRef {
		return "", fmt.Errorf("stale PASS for %s", s.ID)
	}
	ev := p.m.store.state.Evidence[v.Evidence]
	if ev == nil || !ev.Passed || ev.Ref != v.Ref || ev.BaseRef != v.BaseRef || ev.TaskID != t.ID || ev.StreamID != s.ID || ev.Worktree != c.Path {
		return "", fmt.Errorf("missing bound evidence for %s", s.ID)
	}
	snapshot, err := (worktreeService{m: p.m}).snapshot(ctx, c)
	if err != nil {
		return "", err
	}
	if snapshot != ev.Snapshot {
		return "", fmt.Errorf("stale checkout snapshot for %s", s.ID)
	}
	if err := p.verifyUpstreamPasses(ctx, t, s, c, base, v, memo); err != nil {
		return "", err
	}
	memo[s.ID] = v.Ref
	return v.Ref, nil
}

func (p planService) verifyUpstreamPasses(ctx context.Context, t *Task, s *Stream, c Checkout, base string, v *Verdict, memo map[string]string) error {
	for _, id := range streamDeps(s) {
		up := t.Streams[id]
		if up == nil {
			return fmt.Errorf("missing dependency %s", id)
		}
		ref, err := p.checkedPass(ctx, t, up, memo)
		if err != nil {
			return err
		}
		seen := v.Dependencies[id]
		if seen == ref {
			continue
		}
		if !slices.Contains(s.ReadDepends, id) {
			return fmt.Errorf("stale hard dependency %s", id)
		}
		oldBranch, old, err := ParseRefParts(seen)
		_, head, _ := ParseRefParts(ref)
		if err != nil || oldBranch != up.Branch {
			return fmt.Errorf("invalid historical read binding %s", id)
		}
		if err := ancestor(ctx, c.Path, base, old); err != nil {
			return err
		}
		if err := ancestor(ctx, c.Path, old, head); err != nil {
			return err
		}
		paths, err := readDependencyPaths(ctx, c.Path, old, head)
		if err != nil {
			return err
		}
		for _, changed := range paths {
			if matchesAny(changed, s.Reads) {
				return fmt.Errorf("stale read dependency %s changed %q", id, changed)
			}
		}
	}
	return nil
}
