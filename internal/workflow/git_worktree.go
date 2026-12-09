package workflow

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const maxGitOutput = 8 << 20

var oidPattern = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

type worktreeService struct {
	m *Manager
}

func git(ctx context.Context, repo string, args ...string) (string, error) {
	return gitWithIndex(ctx, repo, "", "", args...)
}

func gitWithIndex(ctx context.Context, repo, indexPath, input string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	base := []string{
		"-C", repo,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.attributesFile=/dev/null",
		"-c", "core.untrackedCache=false",
		"-c", "core.fileMode=true",
		"-c", "core.symlinks=true",
		"-c", "core.ignoreStat=false",
	}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Env = workflowGitEnv("")
	if indexPath != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+indexPath)
		cmd.Stdin = strings.NewReader(input)
	}
	out := safefs.NewStrictLimitedBuffer(maxGitOutput)
	stderr := safefs.NewStrictLimitedBuffer(maxGitOutput)
	cmd.Stdout, cmd.Stderr = out, stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, safefs.ErrBufferLimitExceeded) {
			return "", fmt.Errorf("git %s: Git output limit exceeded: %w", args[0], err)
		}
		msg := safefs.TrimAndTruncateUTF8(stderr.String(), MaxReasonBytes)
		return "", fmt.Errorf("git %s: %w %s", args[0], err, msg)
	}
	return out.String(), nil
}

func workflowGitEnv(protocol string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=/dev/null",
		"XDG_CONFIG_HOME=/dev/null",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_PROTOCOL_FROM_USER=0",
		"GIT_ALLOW_PROTOCOL=" + protocol,
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	}
}

func gitLine(ctx context.Context, repo string, args ...string) (string, error) {
	s, err := git(ctx, repo, args...)
	return strings.TrimSuffix(s, "\n"), err
}

func gitCode(err error, code int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == code
}

func commitOID(ctx context.Context, repo, spec string) (string, error) {
	s, err := gitLine(ctx, repo, "rev-parse", "--verify", "--end-of-options", spec+"^{commit}")
	if err != nil {
		return "", err
	}
	if !oidPattern.MatchString(s) {
		return "", errors.New("invalid resolved Git commit")
	}
	return s, nil
}

// ParseRefParts splits a pinned branch@full-commit reference into branch and commit SHA.
func ParseRefParts(ref string) (string, string, error) {
	at := strings.LastIndexByte(ref, '@')
	if at < 1 || !oidPattern.MatchString(ref[at+1:]) {
		return "", "", fmt.Errorf("expected branch@full-commit, got %q", ref)
	}
	return ref[:at], ref[at+1:], nil
}

func checkBranch(ctx context.Context, repo, branch string) error {
	if strings.HasPrefix(branch, "-") || strings.Contains(branch, "@") {
		return fmt.Errorf("invalid Git branch %q", branch)
	}
	_, err := git(ctx, repo, "check-ref-format", "refs/heads/"+branch)
	return err
}

func checkBase(ctx context.Context, repo, ref string) (string, error) {
	branch, sha, err := ParseRefParts(ref)
	if err != nil {
		return "", err
	}
	if err := checkBranch(ctx, repo, branch); err != nil {
		return "", err
	}
	tip, err := commitOID(ctx, repo, "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("stale base ref %s (observed %s): %w", ref, tip, err)
	}
	if tip != sha {
		return "", fmt.Errorf("stale base ref %s (observed %s)", ref, tip)
	}
	return sha, nil
}

func ancestor(ctx context.Context, repo, old, new string) error {
	_, err := git(ctx, repo, "merge-base", "--is-ancestor", old, new)
	if err != nil {
		return fmt.Errorf("%s is not a verified ancestor of %s: %w", old, new, err)
	}
	return nil
}

func within(path, scope string) bool {
	rel, err := filepath.Rel(scope, path)
	return err == nil && filepath.IsLocal(rel)
}

func (w worktreeService) repo(ctx context.Context, raw string) (string, error) {
	rel, err := w.m.store.userDir(raw, false)
	if err != nil {
		return "", err
	}
	return w.primaryRepo(ctx, rel)
}

func (w worktreeService) primaryRepo(ctx context.Context, rel string) (string, error) {
	repo := filepath.Join(w.m.store.root, rel)
	gitDir := filepath.Join(rel, ".git")
	if err := w.m.store.noSymlinks(gitDir); err != nil {
		return "", err
	}
	fi, err := w.m.store.files.Stat(gitDir)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("primary checkout with a local .git directory required: %s", repo)
	}
	if err := w.safeGitConfig(ctx, repo); err != nil {
		return "", err
	}
	loc, err := gitLine(ctx, repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("not a primary checkout: %s: %w", repo, err)
	}
	if loc != repo {
		return "", fmt.Errorf("not a primary checkout: %s", repo)
	}
	return repo, nil
}

func (w worktreeService) safeGitConfig(ctx context.Context, repo string) error {
	rel, err := w.m.store.relative(repo)
	if err != nil {
		return err
	}
	cfg := filepath.Join(rel, ".git", "config")
	if _, err := w.m.store.readBound(cfg, MaxTextBytes); err != nil {
		return err
	}
	protected := []string{
		"HEAD", "index", "packed-refs", "shallow", "commondir",
		"objects", "objects/info", "objects/info/alternates", "objects/info/http-alternates",
		"refs", "worktrees", "info", "info/exclude", "info/attributes", "info/grafts",
	}
	for _, path := range protected {
		if err := w.m.store.noSymlinks(filepath.Join(rel, ".git", path)); err != nil {
			return err
		}
	}
	disallowed := []string{"commondir", "objects/info/alternates", "objects/info/http-alternates", "info/grafts", "shallow"}
	for _, path := range disallowed {
		if _, err := w.m.store.files.Lstat(filepath.Join(rel, ".git", path)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("external Git metadata is disallowed: %s", path)
		}
	}
	config, err := git(ctx, "/", "config", "--file", filepath.Join(repo, ".git", "config"), "--no-includes", "--name-only", "--null", "--list")
	if err != nil {
		return err
	}
	for k := range strings.SplitSeq(config, "\x00") {
		k = strings.ToLower(k)
		if strings.HasPrefix(k, "include.") || strings.HasPrefix(k, "includeif.") || strings.HasPrefix(k, "filter.") ||
			k == "extensions.worktreeconfig" || k == "core.worktree" || k == "extensions.partialclone" || strings.HasSuffix(k, ".promisor") {
			return fmt.Errorf("unsafe Git config key %s", k)
		}
	}
	return nil
}

func registrations(ctx context.Context, repo string) ([]Checkout, error) {
	out, err := git(ctx, repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	rows := []Checkout{}
	var row Checkout
	for field := range strings.SplitSeq(out, "\x00") {
		key, val, _ := strings.Cut(field, " ")
		switch key {
		case "worktree":
			row.Path, row.Primary = val, val == repo
		case "HEAD":
			row.Head = val
		case "branch":
			row.Branch = strings.TrimPrefix(val, "refs/heads/")
		case "detached":
			row.Detached = true
		case "prunable", "bare":
			row.Prunable = true
		case "":
			if row.Path != "" {
				if row.Branch != "" {
					row.Ref = row.Branch + "@" + row.Head
				}
				rows = append(rows, row)
				row = Checkout{}
			}
		}
	}
	return rows, nil
}

func (w worktreeService) linked(ctx context.Context, repo, path string) (Checkout, error) {
	var empty Checkout
	if !within(path, filepath.Join(repo, ".wt")) || path == filepath.Join(repo, ".wt") {
		return empty, errors.New("linked checkout must be under the primary checkout's .wt directory")
	}
	if _, err := w.m.store.userDir(path, true); err != nil {
		return empty, err
	}
	if err := w.safeGitConfig(ctx, repo); err != nil {
		return empty, err
	}
	rows, err := registrations(ctx, repo)
	if err != nil {
		return empty, err
	}
	var row Checkout
	for _, r := range rows {
		if r.Path == path {
			row = r
		} else if !r.Primary && (within(r.Path, path) || within(path, r.Path)) {
			return empty, errors.New("overlapping linked checkout registrations")
		}
	}
	if row.Path == "" || row.Prunable || (row.Branch == "" && !row.Detached) || !oidPattern.MatchString(row.Head) {
		return empty, fmt.Errorf("missing or stale worktree registration: %s", path)
	}
	if err := w.validateLinkedAdminFiles(repo, path, &row); err != nil {
		return empty, err
	}
	if err := verifyLinkedHeadAndBranch(ctx, path, row); err != nil {
		return empty, err
	}
	loc, err := gitLine(ctx, path, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir")
	if err != nil || loc != strings.Join([]string{path, row.Admin, row.Common}, "\n") {
		return empty, errors.New("Git resolved an unexpected worktree or common directory")
	}
	return row, nil
}

func (w worktreeService) validateLinkedAdminFiles(repo, path string, row *Checkout) error {
	rel, err := w.m.store.relative(path)
	if err != nil {
		return err
	}
	ptr, err := w.m.store.readBound(filepath.Join(rel, ".git"), 4096)
	if err != nil {
		return err
	}
	admin, found := strings.CutPrefix(strings.TrimSuffix(string(ptr), "\n"), "gitdir: ")
	common := filepath.Join(repo, ".git")
	if !found || !filepath.IsAbs(admin) || filepath.Clean(admin) != admin || filepath.Dir(admin) != filepath.Join(common, "worktrees") {
		return errors.New("invalid linked Git admin location")
	}
	adminRel, err := w.m.store.relative(admin)
	if err != nil {
		return err
	}
	for _, f := range []string{"index", "HEAD", "commondir", "gitdir"} {
		if err := w.m.store.noSymlinks(filepath.Join(adminRel, f)); err != nil {
			return err
		}
	}
	back, err := w.m.store.readBound(filepath.Join(adminRel, "gitdir"), 4096)
	if err != nil || strings.TrimSuffix(string(back), "\n") != filepath.Join(path, ".git") {
		return errors.New("invalid linked Git backlink")
	}
	commonRef, err := w.m.store.readBound(filepath.Join(adminRel, "commondir"), 4096)
	if err != nil || string(commonRef) != "../..\n" {
		return errors.New("invalid linked Git common directory")
	}
	row.Common, row.Admin = common, admin
	return nil
}

func verifyLinkedHeadAndBranch(ctx context.Context, path string, row Checkout) error {
	head, err := commitOID(ctx, path, "HEAD")
	if err != nil || head != row.Head {
		return errors.New("worktree HEAD disagrees with Git registration")
	}
	branch, err := gitLine(ctx, path, "symbolic-ref", "--quiet", "HEAD")
	if row.Detached {
		if !gitCode(err, 1) {
			return errors.New("detached HEAD disagrees with Git registration")
		}
		return nil
	}
	if err != nil || branch != "refs/heads/"+row.Branch {
		return errors.New("worktree branch disagrees with Git registration")
	}
	return nil
}

func (w worktreeService) checkOperation(c Checkout) error {
	if c.Prunable || c.Admin == "" {
		return errors.New("valid linked Git admin directory required")
	}
	admin, err := w.m.store.relative(c.Admin)
	if err != nil {
		return err
	}
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-apply", "rebase-merge", "sequencer"} {
		_, err := w.m.store.files.Lstat(filepath.Join(admin, marker))
		if err == nil {
			return fmt.Errorf("Git operation in progress: %s", marker)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (w worktreeService) checkSubmodule(c Checkout, path string) error {
	rel, err := w.m.store.relative(filepath.Join(c.Path, path))
	if err != nil {
		return err
	}
	if err := w.m.store.noSymlinks(rel); err != nil {
		return err
	}
	root, err := w.m.store.files.OpenRoot(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); err != io.EOF {
		return fmt.Errorf("submodule is populated or unreadable: %q", path)
	}
	return nil
}

func (w worktreeService) indexEntries(ctx context.Context, c Checkout) (string, error) {
	index, err := git(ctx, c.Path, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return "", err
	}
	var entries strings.Builder
	for item := range strings.SplitSeq(index, "\x00") {
		if item == "" {
			continue
		}
		if len(item) < 3 || item[1] != ' ' {
			return "", errors.New("invalid Git index entry")
		}
		data := item[2:]
		meta, path, found := strings.Cut(data, "\t")
		if !found || path == "" || !strings.HasSuffix(meta, " 0") {
			return "", fmt.Errorf("invalid or unmerged Git index entry: %q", path)
		}
		if item[0] == 'S' || (item[0] >= 'a' && item[0] <= 'z') {
			return "", fmt.Errorf("hidden index entry: %q", path)
		}
		if strings.HasPrefix(meta, "160000 ") {
			if err := w.checkSubmodule(c, path); err != nil {
				return "", err
			}
		}
		entries.WriteString(data)
		entries.WriteByte(0)
	}
	return entries.String(), nil
}

func (w worktreeService) verifyTreeSubmodules(ctx context.Context, c Checkout) error {
	tree, err := git(ctx, c.Path, "ls-tree", "-r", "-z", c.Head, "--")
	if err != nil {
		return err
	}
	for item := range strings.SplitSeq(tree, "\x00") {
		if !strings.HasPrefix(item, "160000 commit ") {
			continue
		}
		_, path, found := strings.Cut(item, "\t")
		if !found || path == "" {
			return errors.New("invalid submodule tree entry")
		}
		if err := w.checkSubmodule(c, path); err != nil {
			return err
		}
	}
	return nil
}

func (w worktreeService) rebuildCleanIndex(ctx context.Context, c Checkout, indexPath string) error {
	entries, err := w.indexEntries(ctx, c)
	if err != nil {
		return err
	}
	_, err = gitWithIndex(ctx, c.Path, indexPath, entries, "-c", "core.splitIndex=false", "update-index", "-z", "--index-info")
	return err
}

func collectWorktreeDiffs(ctx context.Context, c Checkout, indexPath string, includeIgnored bool) ([]string, error) {
	diffFlags := []string{"--name-only", "--no-renames", "--no-relative", "--no-ext-diff", "--no-textconv", "-z"}
	staged, err := git(ctx, c.Path, append([]string{"diff", "--cached", "--ita-visible-in-index", "--ignore-submodules=none"}, append(diffFlags, c.Head, "--")...)...)
	if err != nil {
		return nil, err
	}
	stagedDeletes, err := git(ctx, c.Path, append([]string{"diff", "--cached", "--ita-invisible-in-index", "--diff-filter=D", "--ignore-submodules=none"}, append(diffFlags, c.Head, "--")...)...)
	if err != nil {
		return nil, err
	}
	unstaged, err := gitWithIndex(ctx, c.Path, indexPath, "", append([]string{"diff", "--ignore-submodules=all"}, append(diffFlags, "--")...)...)
	if err != nil {
		return nil, err
	}
	untracked, err := git(ctx, c.Path, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var ignored string
	if includeIgnored {
		ignored, err = git(ctx, c.Path, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
		if err != nil {
			return nil, err
		}
	}
	var changed []string
	for _, raw := range []string{staged, stagedDeletes, unstaged, untracked, ignored} {
		for path := range strings.SplitSeq(raw, "\x00") {
			if path != "" {
				changed = append(changed, path)
			}
		}
	}
	return changed, nil
}

func (w worktreeService) verifyCheckoutHeadStable(ctx context.Context, c Checkout) error {
	if err := w.checkOperation(c); err != nil {
		return err
	}
	head, err := commitOID(ctx, c.Path, "HEAD")
	if err != nil {
		return err
	}
	if head != c.Head {
		return errors.New("worktree HEAD changed during scan")
	}
	branch, err := gitLine(ctx, c.Path, "symbolic-ref", "--quiet", "HEAD")
	if c.Detached {
		if !gitCode(err, 1) {
			return errors.New("detached HEAD changed during scan")
		}
		return nil
	}
	if err != nil || branch != "refs/heads/"+c.Branch {
		return errors.New("worktree branch changed during scan")
	}
	return nil
}

func (w worktreeService) worktreeChanges(ctx context.Context, c Checkout, includeIgnored bool) ([]string, error) {
	if err := w.checkOperation(c); err != nil {
		return nil, err
	}
	if err := w.verifyTreeSubmodules(ctx, c); err != nil {
		return nil, err
	}
	// Rebuild the index without cached stat data. Git then compares actual file
	// contents and modes even if repository stat settings mask a modification.
	tmp, err := os.MkdirTemp("", "gemini-workflow-index-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	indexPath := filepath.Join(tmp, "index")
	if err := w.rebuildCleanIndex(ctx, c, indexPath); err != nil {
		return nil, err
	}
	changed, err := collectWorktreeDiffs(ctx, c, indexPath, includeIgnored)
	if err != nil {
		return nil, err
	}
	if err := w.verifyCheckoutHeadStable(ctx, c); err != nil {
		return nil, err
	}
	return changed, nil
}

func (w worktreeService) clean(ctx context.Context, c Checkout, includeIgnored bool) error {
	paths, err := w.worktreeChanges(ctx, c, includeIgnored)
	if err != nil {
		return err
	}
	if len(paths) != 0 {
		return fmt.Errorf("dirty worktree %s (first changed path %q)", c.Path, paths[0])
	}
	return nil
}

func (w worktreeService) snapshot(ctx context.Context, c Checkout) (string, error) {
	if err := w.clean(ctx, c, false); err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", c.Head, c.Ref)
	// Capture branch and index state plus ignored content that status excludes.
	index, err := w.m.store.relative(filepath.Join(c.Admin, "index"))
	if err != nil {
		return "", err
	}
	b, err := w.m.store.readBound(index, maxGitOutput)
	if err != nil {
		return "", err
	}
	h.Write(b)
	paths, err := git(ctx, c.Path, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	budget := 32 << 20
	for path := range strings.SplitSeq(paths, "\x00") {
		if path == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		name, err := w.m.store.relative(filepath.Join(c.Path, path))
		if err != nil {
			return "", err
		}
		if err := w.m.store.noSymlinks(filepath.Dir(name)); err != nil {
			return "", err
		}
		fi, err := w.m.store.files.Lstat(name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "\x00%q %d %d\x00", path, fi.Mode(), fi.Size())
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := w.m.store.files.Readlink(name)
			if err != nil {
				return "", err
			}
			budget -= len(target)
			_, _ = io.WriteString(h, target)
		} else {
			b, err := w.m.store.readBound(name, budget)
			if err != nil {
				return "", err
			}
			budget -= len(b)
			h.Write(b)
		}
		if budget < 0 {
			return "", errors.New("snapshot ignored content exceeds byte limit")
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func checkoutPath(repo, taskID, kind, streamID string, attempt int) (string, error) {
	if !ValidID(taskID) {
		return "", errors.New("invalid task_id")
	}
	root := filepath.Join(repo, ".wt", taskID)
	switch kind {
	case "integration":
		return filepath.Join(root, "_integration"), nil
	case "stream", "review":
		if !ValidID(streamID) {
			return "", errors.New("invalid stream_id")
		}
		if kind == "stream" {
			return filepath.Join(root, streamID), nil
		}
		if attempt > 0 {
			return filepath.Join(root, ".review", fmt.Sprintf("%s-%d", streamID, attempt)), nil
		}
		return "", errors.New("positive attempt required for a review checkout")
	default:
		return "", fmt.Errorf("unsupported checkout kind %q", kind)
	}
}

func (w worktreeService) handle(ctx context.Context, args map[string]any) (any, error) {
	act := actionArg(args, "list")
	raw := argutil.Str(args, "repo_path", "")
	if raw == "" {
		raw = "."
	}
	repo, err := w.repo(ctx, raw)
	if err != nil {
		return nil, err
	}
	tid := argutil.Str(args, "task_id", "")
	sid := argutil.Str(args, "stream_id", "")
	kind := argutil.Str(args, "kind", "")
	if kind == "" {
		kind = "stream"
	}
	if act == "list" {
		rows, err := registrations(ctx, repo)
		if err != nil {
			return nil, err
		}
		if tid != "" && !ValidID(tid) {
			return nil, errors.New("invalid task_id")
		}
		prefix := filepath.Join(repo, ".wt", tid)
		filtered := []Checkout{}
		for _, row := range rows {
			if (row.Primary && tid == "") || within(row.Path, prefix) {
				filtered = append(filtered, row)
			}
		}
		return WorktreeListReport{OK: true, Action: act, Repo: repo, Worktrees: filtered, Count: len(filtered)}, nil
	}
	var path string
	if rawPath := argutil.Str(args, "path", ""); rawPath != "" {
		if act == "create" {
			return nil, errors.New("create uses the canonical checkout path")
		}
		rel, err := w.m.store.relative(rawPath)
		if err != nil {
			return nil, err
		}
		path = filepath.Join(w.m.store.root, rel)
	} else {
		attempt, err := optionalBoundedInt(args, "attempt", 1, 100000)
		if err != nil {
			return nil, err
		}
		path, err = checkoutPath(repo, tid, kind, sid, attempt)
		if err != nil {
			return nil, err
		}
	}
	branch := argutil.Str(args, "branch", "")
	commit := argutil.Str(args, "commit", "")
	if act == "create" {
		c, err := w.createCheckout(ctx, repo, path, tid, sid, kind, branch, commit, argutil.Bool(args, "recover", false))
		if err != nil {
			return nil, err
		}
		return newWorktreeResult(act, c), nil
	}
	c, err := w.linked(ctx, repo, path)
	if err != nil {
		return nil, err
	}
	switch act {
	case "verify":
		if branch != "" && c.Branch != branch {
			return nil, errors.New("worktree branch mismatch")
		}
		if commit != "" {
			sha, err := commitOID(ctx, repo, commit)
			if err != nil || c.Head != sha {
				return nil, errors.New("worktree commit mismatch")
			}
		}
		return newWorktreeResult(act, c), nil
	case "remove":
		if argutil.Bool(args, "force", false) {
			return nil, errors.New("forced removal requires direct operator intervention")
		}
		if w.m.pathBusy(path) || w.m.pathBound(path) {
			return nil, errors.New("worktree is bound to a workflow; remove it directly after resolving the task")
		}
		if err := w.clean(ctx, c, true); err != nil {
			return nil, err
		}
		base, err := commitOID(ctx, repo, "HEAD")
		if err != nil {
			return nil, err
		}
		if err := ancestor(ctx, repo, c.Head, base); err != nil {
			return nil, fmt.Errorf("refusing to remove unlanded checkout: %w", err)
		}
		if _, err := git(ctx, repo, "worktree", "remove", "--", path); err != nil {
			return nil, err
		}
		return WorktreeRemoveResult{OK: true, Action: act, Removed: path, Branch: c.Branch, Head: c.Head, Forced: false}, nil
	default:
		return nil, fmt.Errorf("unsupported worktree action %q", act)
	}
}

func newWorktreeResult(act string, c Checkout) WorktreeResult {
	return WorktreeResult{
		OK:        true,
		Action:    act,
		Worktree:  c.Path,
		Branch:    c.Branch,
		Head:      c.Head,
		Ref:       c.Ref,
		Detached:  c.Detached,
		CommonDir: c.Common,
		GitDir:    c.Admin,
	}
}

func (w worktreeService) createCheckout(ctx context.Context, repo, path, tid, sid, kind, branch, commit string, recover bool) (Checkout, error) {
	var empty Checkout
	if t := w.m.store.state.Tasks[tid]; t != nil && filepath.Join(w.m.store.root, t.Root) != repo {
		return empty, errors.New("worktree repository disagrees with immutable task root")
	}
	if w.m.worktreeRootValidator != nil {
		if err := w.m.worktreeRootValidator(repo); err != nil {
			return empty, err
		}
	}
	if commit == "" {
		commit = "HEAD"
	}
	sha, err := commitOID(ctx, repo, commit)
	if err != nil {
		return empty, err
	}
	if kind == "review" {
		if branch != "" {
			return empty, errors.New("review worktrees must be detached")
		}
	} else {
		if branch == "" {
			branch = "wt/" + tid + "/" + sid
			if kind == "integration" {
				branch = "integration/" + tid
			}
		}
		if err := checkBranch(ctx, repo, branch); err != nil {
			return empty, err
		}
	}
	rel, err := w.m.store.relative(path)
	if err != nil {
		return empty, err
	}
	if err := w.m.store.noSymlinks(rel); err != nil {
		return empty, err
	}
	rows, err := registrations(ctx, repo)
	if err != nil {
		return empty, err
	}
	for _, row := range rows {
		if row.Primary {
			continue
		}
		if row.Path == path && recover {
			c, err := w.linked(ctx, repo, path)
			if err != nil || c.Branch != branch || c.Head != sha {
				return empty, errors.New("recovery checkout does not match requested branch and commit")
			}
			if err := w.clean(ctx, c, false); err != nil {
				return empty, err
			}
			if err := w.ensureWorktreeExclude(ctx, repo, sha, path); err != nil {
				return empty, err
			}
			return c, nil
		}
		if within(path, row.Path) || within(row.Path, path) || (branch != "" && row.Branch == branch) {
			return empty, fmt.Errorf("worktree path or branch overlaps %s", row.Path)
		}
	}
	if _, err := w.m.store.files.Lstat(rel); !errors.Is(err, os.ErrNotExist) {
		return empty, errors.New("worktree destination already exists or cannot be checked")
	}
	if err := w.ensureWorktreeExclude(ctx, repo, sha, path); err != nil {
		return empty, err
	}
	if err := w.m.store.makeDirs(filepath.Dir(rel)); err != nil {
		return empty, err
	}
	options := []string{"worktree", "add", "--detach"}
	if branch != "" {
		options = []string{"worktree", "add", "-b", branch}
	}
	if _, err := git(ctx, repo, append(options, "--", path, sha)...); err != nil {
		return empty, err
	}
	return w.linked(ctx, repo, path)
}

func (w worktreeService) ensureWorktreeExclude(ctx context.Context, repo, sha, path string) error {
	tracked, err := git(ctx, repo, "ls-files", "-z", "--", ".wt")
	if err != nil {
		return err
	}
	tree, err := git(ctx, repo, "ls-tree", "-z", sha, "--", ".wt")
	if err != nil {
		return err
	}
	if tracked != "" || tree != "" {
		return errors.New(".wt is tracked at the primary index or requested commit")
	}
	pathRel, err := filepath.Rel(repo, path)
	if err != nil {
		return err
	}
	if _, err := git(ctx, repo, "check-ignore", "--", pathRel+"/"); err == nil {
		return nil
	} else if !gitCode(err, 1) {
		return err
	}
	info, err := w.m.store.relative(filepath.Join(repo, ".git", "info"))
	if err != nil {
		return err
	}
	if err := w.m.store.makeDirs(info); err != nil {
		return err
	}
	exclude := filepath.Join(info, "exclude")
	body, err := w.m.store.readBound(exclude, MaxTextBytes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := w.m.store.atomicWrite(exclude, append(body, []byte("\n/.wt/\n")...), MaxTextBytes); err != nil {
		return err
	}
	_, err = git(ctx, repo, "check-ignore", "--", pathRel+"/")
	return err
}

// A Git name-status diff with rename detection disabled enumerates both sides
// of a rename and does not treat the unchanged source of a copy as a write.
func changedPaths(ctx context.Context, repo, old, new string) ([]string, error) {
	raw, err := git(ctx, repo, "diff-tree", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-commit-id", "--name-only", "-r", "-z", old, new, "--")
	if err != nil || raw == "" {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00"), nil
}

// Read dependencies observe both the source and destination of a copy or rename.
func readDependencyPaths(ctx context.Context, repo, old, head string) ([]string, error) {
	raw, err := git(ctx, repo, "diff", "--name-status", "-z", "-M", "-C", "--find-copies-harder", "-l0", "--no-relative", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", "-O/dev/null", old+".."+head, "--")
	if err != nil || raw == "" {
		return nil, err
	}
	data, ok := strings.CutSuffix(raw, "\x00")
	if !ok {
		return nil, errors.New("incomplete read dependency diff")
	}
	fields := strings.Split(data, "\x00")
	var paths []string
	for len(fields) > 0 {
		count := 1
		status := fields[0]
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			count = 2
		}
		if status == "" || len(fields) <= count {
			return nil, errors.New("incomplete read dependency diff")
		}
		for _, path := range fields[1 : count+1] {
			if path == "" {
				return nil, errors.New("empty path in read dependency diff")
			}
			paths = append(paths, path)
		}
		fields = fields[count+1:]
	}
	return paths, nil
}

func verifyOwnershipRange(ctx context.Context, repo, from, to string, writes []string, require bool) error {
	paths, err := changedPaths(ctx, repo, from, to)
	if err != nil {
		return err
	}
	if require && len(paths) == 0 {
		return errors.New("no net changes above base")
	}
	for _, p := range paths {
		if !matchesAny(p, writes) {
			return fmt.Errorf("out-of-ownership path %q in %s..%s", p, from, to)
		}
	}
	return nil
}

// LinearOwnership verifies linear commit history from base to c.Head and enforces
// per-commit and net write-glob ownership boundaries.
func LinearOwnership(ctx context.Context, c Checkout, base string, writes []string, requireChanges bool) error {
	if err := ancestor(ctx, c.Path, base, c.Head); err != nil {
		return err
	}
	raw, err := git(ctx, c.Path, "rev-list", "--max-count=1025", "--reverse", "--parents", base+".."+c.Head, "--")
	if err != nil {
		return err
	}
	prev := base
	s := bufio.NewScanner(strings.NewReader(raw))
	for count := 0; s.Scan(); count++ {
		parts := strings.Fields(s.Text())
		if count >= 1024 || len(parts) != 2 || parts[1] != prev {
			return errors.New("history exceeds limit or is not linear from base")
		}
		if err := verifyOwnershipRange(ctx, c.Path, prev, parts[0], writes, false); err != nil {
			return err
		}
		prev = parts[0]
	}
	if err := s.Err(); err != nil {
		return err
	}
	if prev != c.Head {
		return errors.New("history does not reach HEAD")
	}
	return verifyOwnershipRange(ctx, c.Path, base, c.Head, writes, requireChanges)
}
