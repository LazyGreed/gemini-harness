// Package gitops provides workspace-confined, structured Git operations.
//
// Every path argument is resolved through internal/hostpath in confined mode,
// so callers cannot escape the workspace root (including through symlinks).
// Read commands disable external diff drivers and textconv filters, and all
// output is bounded. Write commands intentionally expose a narrow surface:
// commit only staged changes or explicit paths, branch deletion never forces,
// and push rejects force updates outright.
package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

const (
	defaultMaxOutput = 4 << 20
	defaultTimeout   = 30 * time.Second
	maxLogCount      = 1000
)

// ErrForcePush is returned whenever a push would rewrite remote history.
var ErrForcePush = errors.New("force push is not allowed")

// ErrAmendPublished is returned when --amend targets a commit already on a remote.
var ErrAmendPublished = errors.New("cannot amend a commit that has been published")

// CommandError describes a failed Git invocation.
type CommandError struct {
	Args   []string
	Code   int
	Stderr string
	Err    error
}

func (e *CommandError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if len(msg) > 1024 {
		msg = msg[:1024]
	}
	if msg == "" {
		return fmt.Sprintf("git %s: exit %d", strings.Join(e.Args, " "), e.Code)
	}
	return fmt.Sprintf("git %s: exit %d: %s", strings.Join(e.Args, " "), e.Code, msg)
}

func (e *CommandError) Unwrap() error { return e.Err }

// Repo is a Git checkout confined to one canonical workspace root.
type Repo struct {
	root      string
	git       string
	maxOutput int
}

// New opens the Git checkout at workspaceRoot. The root must be the checkout
// top level; operating on a subdirectory would silently affect files outside
// the declared workspace.
func New(workspaceRoot string) (*Repo, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, errors.New("workspace root is required")
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("workspace root must be a directory")
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return nil, errors.New("git executable not found")
	}
	r := &Repo{root: root, git: gitBin, maxOutput: defaultMaxOutput}

	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	top, _, err := r.runLine(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("workspace is not a Git checkout: %w", err)
	}
	canonicalTop, err := filepath.EvalSymlinks(strings.TrimSpace(top))
	if err != nil {
		return nil, fmt.Errorf("resolve Git top level: %w", err)
	}
	if canonicalTop != root {
		return nil, fmt.Errorf("workspace root must be the Git checkout top level (%s)", canonicalTop)
	}
	return r, nil
}

// Root returns the canonical workspace root.
func (r *Repo) Root() string { return r.root }

// Status describes the working tree and current branch.
type StatusResult struct {
	Branch    string        `json:"branch,omitempty"`
	Head      string        `json:"head,omitempty"`
	Upstream  string        `json:"upstream,omitempty"`
	Detached  bool          `json:"detached"`
	Ahead     int           `json:"ahead"`
	Behind    int           `json:"behind"`
	Clean     bool          `json:"clean"`
	Entries   []StatusEntry `json:"entries"`
	Truncated bool          `json:"truncated"`
}

// StatusEntry is one path reported by git status --porcelain.
type StatusEntry struct {
	Path     string `json:"path"`
	OrigPath string `json:"orig_path,omitempty"`
	Index    string `json:"index"`
	Worktree string `json:"worktree"`
	Status   string `json:"status"`
	Staged   bool   `json:"staged"`
	Unstaged bool   `json:"unstaged"`
}

// StatusOptions restricts status to explicit workspace paths.
type StatusOptions struct {
	Paths []string
}

// Status reports branch state and changed paths.
func (r *Repo) Status(ctx context.Context, opts StatusOptions) (StatusResult, error) {
	specs, err := r.pathspecs(opts.Paths)
	if err != nil {
		return StatusResult{}, err
	}
	args := []string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none"}
	if len(specs) > 0 {
		args = append(args, "--")
		args = append(args, specs...)
	}
	res, err := r.exec(ctx, args...)
	if err != nil {
		return StatusResult{}, err
	}
	result := StatusResult{Entries: parseStatus(res.stdout), Truncated: res.truncated}
	if branch, _, err := r.runLine(ctx, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		result.Branch = strings.TrimSpace(branch)
	} else {
		result.Detached = true
	}
	if head, _, err := r.runLine(ctx, "rev-parse", "--verify", "HEAD"); err == nil {
		result.Head = strings.TrimSpace(head)
	}
	if upstream, _, err := r.runLine(ctx, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); err == nil {
		result.Upstream = strings.TrimSpace(upstream)
	}
	if result.Upstream != "" {
		if out, _, err := r.runLine(ctx, "rev-list", "--left-right", "--count", result.Upstream+"...HEAD"); err == nil {
			if fields := strings.Fields(out); len(fields) == 2 {
				result.Behind, _ = strconv.Atoi(fields[0])
				result.Ahead, _ = strconv.Atoi(fields[1])
			}
		}
	}
	result.Clean = len(result.Entries) == 0
	return result, nil
}

func parseStatus(raw string) []StatusEntry {
	var entries []StatusEntry
	parts := strings.Split(raw, "\x00")
	for i := 0; i < len(parts); i++ {
		rec := parts[i]
		if rec == "" || len(rec) < 3 {
			continue
		}
		xy := rec[:2]
		path := rec[3:]
		entry := StatusEntry{
			Path:     path,
			Index:    string(xy[0]),
			Worktree: string(xy[1]),
			Status:   statusName(xy),
			Staged:   xy[0] != ' ' && xy[0] != '?',
			Unstaged: xy[1] != ' ' && xy[0] != '?',
		}
		if (xy[0] == 'R' || xy[0] == 'C') && i+1 < len(parts) {
			entry.OrigPath = parts[i+1]
			i++
		}
		entries = append(entries, entry)
	}
	return entries
}

func statusName(xy string) string {
	if xy == "??" {
		return "untracked"
	}
	if strings.ContainsAny(xy, "U") || xy == "AA" || xy == "DD" {
		return "conflicted"
	}
	switch {
	case xy[0] == 'R' || xy[1] == 'R':
		return "renamed"
	case xy[0] == 'C' || xy[1] == 'C':
		return "copied"
	case xy[0] == 'A' || xy[1] == 'A':
		return "added"
	case xy[0] == 'D' || xy[1] == 'D':
		return "deleted"
	default:
		return "modified"
	}
}

// DiffOptions describes a workspace diff.
type DiffOptions struct {
	// Staged compares the index against Ref (or HEAD when Ref is empty).
	Staged bool
	// Ref compares against a commit instead of the index/HEAD.
	Ref string
	// Paths limits the diff to explicit workspace paths.
	Paths []string
	// Context is the number of unified context lines (default 3, max 50).
	Context int
	// Stat includes --stat output in Text.
	Stat bool
}

// FileChange is one entry from git diff --name-status.
type FileChange struct {
	Status  string `json:"status"`
	Path    string `json:"path"`
	OldPath string `json:"old_path,omitempty"`
}

// DiffResult contains the textual diff and a structured file list.
type DiffResult struct {
	Text      string       `json:"text"`
	Files     []FileChange `json:"files"`
	Truncated bool         `json:"truncated"`
}

// Diff returns a bounded diff for the working tree, index, or a commit.
func (r *Repo) Diff(ctx context.Context, opts DiffOptions) (DiffResult, error) {
	specs, err := r.pathspecs(opts.Paths)
	if err != nil {
		return DiffResult{}, err
	}
	common := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none"}
	if opts.Staged {
		common = append(common, "--cached")
	}
	if strings.TrimSpace(opts.Ref) != "" {
		sha, err := r.commitISH(ctx, opts.Ref)
		if err != nil {
			return DiffResult{}, err
		}
		common = append(common, sha)
	}
	contextLines := opts.Context
	if contextLines <= 0 {
		contextLines = 3
	}
	if contextLines > 50 {
		contextLines = 50
	}
	textArgs := append(append([]string{}, common...), fmt.Sprintf("--unified=%d", contextLines))
	if opts.Stat {
		textArgs = append(textArgs, "--stat")
	}
	textArgs = append(textArgs, "--")
	textArgs = append(textArgs, specs...)

	textRes, err := r.exec(ctx, textArgs...)
	if err != nil {
		return DiffResult{}, err
	}
	nameArgs := append(append([]string{}, common...), "--name-status", "-z", "--")
	nameArgs = append(nameArgs, specs...)
	nameRes, err := r.exec(ctx, nameArgs...)
	if err != nil {
		return DiffResult{}, err
	}
	return DiffResult{
		Text:      textRes.stdout,
		Files:     parseNameStatus(nameRes.stdout),
		Truncated: textRes.truncated || nameRes.truncated,
	}, nil
}

func parseNameStatus(raw string) []FileChange {
	fields := strings.Split(raw, "\x00")
	var files []FileChange
	for i := 0; i < len(fields); i++ {
		status := fields[i]
		if status == "" {
			continue
		}
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i+2 >= len(fields) {
				break
			}
			files = append(files, FileChange{Status: status, OldPath: fields[i+1], Path: fields[i+2]})
			i += 2
			continue
		}
		if i+1 >= len(fields) {
			break
		}
		files = append(files, FileChange{Status: status, Path: fields[i+1]})
		i++
	}
	return files
}

// LogOptions describes a bounded commit log query.
type LogOptions struct {
	Ref      string
	Paths    []string
	MaxCount int
}

// LogEntry is one commit summary.
type LogEntry struct {
	Commit  string `json:"commit"`
	Short   string `json:"short"`
	Author  string `json:"author"`
	Email   string `json:"email"`
	Date    string `json:"date"`
	Subject string `json:"subject"`
}

// LogResult contains commit entries.
type LogResult struct {
	Entries   []LogEntry `json:"entries"`
	Truncated bool       `json:"truncated"`
}

// Log returns recent commits, confined to explicit paths when supplied.
func (r *Repo) Log(ctx context.Context, opts LogOptions) (LogResult, error) {
	count := opts.MaxCount
	if count <= 0 {
		count = 20
	}
	if count > maxLogCount {
		count = maxLogCount
	}
	ref := opts.Ref
	if strings.TrimSpace(ref) == "" {
		ref = "HEAD"
	}
	sha, err := r.commitISH(ctx, ref)
	if err != nil {
		return LogResult{}, err
	}
	specs, err := r.pathspecs(opts.Paths)
	if err != nil {
		return LogResult{}, err
	}
	args := []string{"log", "--no-color", "--no-decorate", "--no-show-signature",
		"--format=%H%x1f%h%x1f%an%x1f%ae%x1f%aI%x1f%s", "-n", strconv.Itoa(count), sha, "--"}
	args = append(args, specs...)
	res, err := r.exec(ctx, args...)
	if err != nil {
		return LogResult{}, err
	}
	out := strings.TrimRight(res.stdout, "\n")
	var entries []LogEntry
	if out != "" {
		for _, line := range strings.Split(out, "\n") {
			if line == "" {
				continue
			}
			f := strings.SplitN(line, "\x1f", 6)
			if len(f) != 6 {
				return LogResult{}, errors.New("unexpected git log output")
			}
			entries = append(entries, LogEntry{Commit: f[0], Short: f[1], Author: f[2], Email: f[3], Date: f[4], Subject: f[5]})
		}
	}
	return LogResult{Entries: entries, Truncated: res.truncated}, nil
}

// BranchOptions describes a branch action: list (default), create, or delete.
type BranchOptions struct {
	Action string
	Name   string
	Start  string
	// Force is deliberately unsupported; it exists only to make refusal explicit.
	Force bool
}

// BranchInfo describes one local branch.
type BranchInfo struct {
	Name     string `json:"name"`
	Commit   string `json:"commit"`
	Current  bool   `json:"current"`
	Upstream string `json:"upstream,omitempty"`
}

// BranchResult contains branch data and the completed action.
type BranchResult struct {
	Action   string       `json:"action"`
	Branches []BranchInfo `json:"branches,omitempty"`
	Created  string       `json:"created,omitempty"`
	Deleted  string       `json:"deleted,omitempty"`
}

// Branch lists, creates, or safely deletes local branches.
func (r *Repo) Branch(ctx context.Context, opts BranchOptions) (BranchResult, error) {
	action := strings.ToLower(strings.TrimSpace(opts.Action))
	if action == "" {
		action = "list"
	}
	if opts.Force {
		return BranchResult{}, errors.New("forced branch operations are not allowed")
	}
	switch action {
	case "list":
		res, err := r.exec(ctx, "for-each-ref", "--format=%(refname:short)%1f%(objectname)%1f%(HEAD)%1f%(upstream:short)", "refs/heads")
		if err != nil {
			return BranchResult{}, err
		}
		var branches []BranchInfo
		for _, line := range strings.Split(strings.TrimRight(res.stdout, "\n"), "\n") {
			if line == "" {
				continue
			}
			f := strings.SplitN(line, "\x1f", 4)
			if len(f) != 4 {
				return BranchResult{}, errors.New("unexpected git branch output")
			}
			branches = append(branches, BranchInfo{Name: f[0], Commit: f[1], Current: strings.TrimSpace(f[2]) == "*", Upstream: f[3]})
		}
		for i := 1; i < len(branches); i++ {
			for j := i; j > 0 && branches[j].Name < branches[j-1].Name; j-- {
				branches[j], branches[j-1] = branches[j-1], branches[j]
			}
		}
		return BranchResult{Action: action, Branches: branches}, nil
	case "create":
		name := strings.TrimSpace(opts.Name)
		if err := r.validateBranch(ctx, name); err != nil {
			return BranchResult{}, err
		}
		start := strings.TrimSpace(opts.Start)
		if start == "" {
			start = "HEAD"
		}
		sha, err := r.commitISH(ctx, start)
		if err != nil {
			return BranchResult{}, err
		}
		if _, err := r.exec(ctx, "branch", "--", name, sha); err != nil {
			return BranchResult{}, err
		}
		return BranchResult{Action: action, Created: name}, nil
	case "delete":
		name := strings.TrimSpace(opts.Name)
		if err := r.validateBranch(ctx, name); err != nil {
			return BranchResult{}, err
		}
		// -d (never -D) refuses branches with unmerged commits.
		if _, err := r.exec(ctx, "branch", "-d", "--", name); err != nil {
			return BranchResult{}, err
		}
		return BranchResult{Action: action, Deleted: name}, nil
	default:
		return BranchResult{}, fmt.Errorf("unsupported branch action %q", action)
	}
}

func (r *Repo) validateBranch(ctx context.Context, name string) error {
	if name == "" {
		return errors.New("branch name is required")
	}
	if strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("invalid branch name %q", name)
	}
	// check-ref-format gets a prefixed ref, so the name cannot be parsed as an option.
	if _, err := r.exec(ctx, "check-ref-format", "refs/heads/"+name); err != nil {
		return fmt.Errorf("invalid branch name %q", name)
	}
	return nil
}

// CommitOptions describes a safe commit.
type CommitOptions struct {
	Message string
	// Paths commits only the named paths. With no paths, only the index is committed
	// unless IncludeUntracked is true.
	Paths            []string
	IncludeUntracked bool
	Amend            bool
	AllowEmpty       bool
	NoVerify         bool
}

// CommitResult describes the created commit.
type CommitResult struct {
	Commit  string `json:"commit"`
	Short   string `json:"short"`
	Branch  string `json:"branch,omitempty"`
	Subject string `json:"subject"`
	Amended bool   `json:"amended"`
}

// Commit creates a commit from staged changes or explicit paths.
// It never stages files implicitly and refuses to amend published commits.
func (r *Repo) Commit(ctx context.Context, opts CommitOptions) (CommitResult, error) {
	message := strings.TrimSpace(opts.Message)
	if message == "" {
		return CommitResult{}, errors.New("commit message is required")
	}
	specs, err := r.pathspecs(opts.Paths)
	if err != nil {
		return CommitResult{}, err
	}
	if opts.Amend {
		published, err := r.headPublished(ctx)
		if err != nil {
			return CommitResult{}, err
		}
		if published {
			return CommitResult{}, ErrAmendPublished
		}
	}

	if len(specs) > 0 {
		addArgs := append([]string{"add", "--"}, specs...)
		if _, err := r.exec(ctx, addArgs...); err != nil {
			return CommitResult{}, err
		}
	} else if opts.IncludeUntracked {
		if _, err := r.exec(ctx, "add", "-A"); err != nil {
			return CommitResult{}, err
		}
	}

	if !opts.Amend && len(specs) == 0 && !opts.AllowEmpty {
		res, err := r.exec(ctx, "diff", "--cached", "--quiet", "--ignore-submodules=none", "--")
		if err == nil {
			_ = res
			return CommitResult{}, errors.New("no staged changes to commit")
		}
		var cmdErr *CommandError
		if !errors.As(err, &cmdErr) || cmdErr.Code != 1 {
			return CommitResult{}, err
		}
	}

	args := []string{"commit", "--no-gpg-sign", "-m", message}
	if opts.Amend {
		args = append(args, "--amend")
	}
	if opts.AllowEmpty {
		args = append(args, "--allow-empty")
	}
	if opts.NoVerify {
		args = append(args, "--no-verify")
	}
	if len(specs) > 0 {
		args = append(args, "--")
		args = append(args, specs...)
	}
	if _, err := r.exec(ctx, args...); err != nil {
		return CommitResult{}, err
	}

	result := CommitResult{Amended: opts.Amend}
	if out, _, err := r.runLine(ctx, "rev-parse", "HEAD"); err == nil {
		result.Commit = strings.TrimSpace(out)
	}
	if out, _, err := r.runLine(ctx, "rev-parse", "--short", "HEAD"); err == nil {
		result.Short = strings.TrimSpace(out)
	}
	if out, _, err := r.runLine(ctx, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		result.Branch = strings.TrimSpace(out)
	}
	if out, _, err := r.runLine(ctx, "log", "-1", "--format=%s", "HEAD"); err == nil {
		result.Subject = strings.TrimSpace(out)
	}
	return result, nil
}

func (r *Repo) headPublished(ctx context.Context) (bool, error) {
	if _, err := r.commitISH(ctx, "HEAD"); err != nil {
		return false, nil
	}
	if upstream, _, err := r.runLine(ctx, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); err == nil && strings.TrimSpace(upstream) != "" {
		if _, err := r.exec(ctx, "merge-base", "--is-ancestor", "HEAD", "@{upstream}"); err == nil {
			return true, nil
		}
	}
	out, _, err := r.runLine(ctx, "branch", "-r", "--contains", "HEAD", "--format=%(refname:short)")
	if err != nil {
		return false, nil
	}
	return strings.TrimSpace(out) != "", nil
}

// PushOptions describes a non-force push.
type PushOptions struct {
	Remote      string
	Refspecs    []string
	SetUpstream bool
	// Force is always rejected; it exists so unsafe callers fail loudly.
	Force bool
}

// PushResult describes a completed push.
type PushResult struct {
	Remote   string   `json:"remote"`
	Refspecs []string `json:"refspecs"`
	Output   string   `json:"output"`
}

// Push updates a remote without any force option or force refspec.
func (r *Repo) Push(ctx context.Context, opts PushOptions) (PushResult, error) {
	if opts.Force {
		return PushResult{}, ErrForcePush
	}
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = "origin"
	}
	if strings.HasPrefix(remote, "-") || strings.ContainsAny(remote, "\r\n\x00") {
		return PushResult{}, fmt.Errorf("invalid remote %q", remote)
	}
	refspecs := make([]string, 0, len(opts.Refspecs))
	for _, spec := range opts.Refspecs {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		if strings.HasPrefix(spec, "+") || strings.HasPrefix(spec, "-") || strings.HasPrefix(spec, ":") || strings.ContainsAny(spec, "\r\n\x00") {
			return PushResult{}, ErrForcePush
		}
		refspecs = append(refspecs, spec)
	}
	args := []string{"push", "--porcelain"}
	if opts.SetUpstream {
		args = append(args, "--set-upstream")
	}
	args = append(args, remote)
	args = append(args, refspecs...)
	res, err := r.execRemote(ctx, args...)
	if err != nil {
		return PushResult{}, err
	}
	return PushResult{Remote: remote, Refspecs: refspecs, Output: res.stdout}, nil
}

// FetchOptions describes a bounded remote fetch.
type FetchOptions struct {
	Remote string
	Prune  bool
	Tags   bool
}

// FetchResult summarizes a completed git fetch.
type FetchResult struct {
	Remote string `json:"remote"`
	Output string `json:"output"`
}

// Fetch updates remote-tracking refs without modifying the working tree.
func (r *Repo) Fetch(ctx context.Context, opts FetchOptions) (FetchResult, error) {
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = "origin"
	}
	if strings.HasPrefix(remote, "-") || strings.ContainsAny(remote, "\r\n\x00") {
		return FetchResult{}, fmt.Errorf("invalid remote %q", remote)
	}
	args := []string{"fetch"}
	if opts.Prune {
		args = append(args, "--prune")
	}
	if opts.Tags {
		args = append(args, "--tags")
	}
	args = append(args, remote)
	res, err := r.execRemote(ctx, args...)
	if err != nil {
		return FetchResult{}, err
	}
	out := strings.TrimSpace(res.stdout)
	if out == "" {
		out = res.stderr
	}
	return FetchResult{Remote: remote, Output: out}, nil
}

// PullOptions describes a safe fast-forward or rebase pull.
type PullOptions struct {
	Remote string
	Branch string
	Rebase bool
}

// PullResult summarizes a completed git pull.
type PullResult struct {
	Remote string `json:"remote"`
	Branch string `json:"branch,omitempty"`
	Rebase bool   `json:"rebase"`
	Output string `json:"output"`
}

// Pull integrates remote changes using --ff-only by default (or --rebase when requested).
func (r *Repo) Pull(ctx context.Context, opts PullOptions) (PullResult, error) {
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = "origin"
	}
	if strings.HasPrefix(remote, "-") || strings.ContainsAny(remote, "\r\n\x00") {
		return PullResult{}, fmt.Errorf("invalid remote %q", remote)
	}
	branch := strings.TrimSpace(opts.Branch)
	if branch != "" && (strings.HasPrefix(branch, "-") || strings.ContainsAny(branch, "\r\n\x00")) {
		return PullResult{}, fmt.Errorf("invalid branch %q", branch)
	}
	args := []string{"pull"}
	if opts.Rebase {
		args = append(args, "--rebase")
	} else {
		args = append(args, "--ff-only")
	}
	args = append(args, remote)
	if branch != "" {
		args = append(args, branch)
	}
	res, err := r.execRemote(ctx, args...)
	if err != nil {
		return PullResult{}, err
	}
	out := strings.TrimSpace(res.stdout)
	if out == "" {
		out = res.stderr
	}
	return PullResult{Remote: remote, Branch: branch, Rebase: opts.Rebase, Output: out}, nil
}

// TagOptions describes listing, creating, or deleting local Git tags.
type TagOptions struct {
	Action  string // list, create, delete
	Name    string
	Ref     string
	Message string
}

// TagResult summarizes a tag operation.
type TagResult struct {
	Action string   `json:"action"`
	Name   string   `json:"name,omitempty"`
	Tags   []string `json:"tags,omitempty"`
}

// Tag lists, creates (annotated when Message is set), or deletes a local tag.
func (r *Repo) Tag(ctx context.Context, opts TagOptions) (TagResult, error) {
	action := strings.ToLower(strings.TrimSpace(opts.Action))
	if action == "" {
		action = "list"
	}
	switch action {
	case "list":
		res, err := r.exec(ctx, "tag", "--sort=-v:refname")
		if err != nil {
			return TagResult{}, err
		}
		tags := []string{}
		for _, line := range strings.Split(res.stdout, "\n") {
			if t := strings.TrimSpace(line); t != "" {
				tags = append(tags, t)
			}
		}
		return TagResult{Action: "list", Tags: tags}, nil
	case "create":
		name := strings.TrimSpace(opts.Name)
		if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, "\r\n\x00") {
			return TagResult{}, fmt.Errorf("invalid tag name %q", opts.Name)
		}
		args := []string{"tag"}
		if msg := strings.TrimSpace(opts.Message); msg != "" {
			args = append(args, "-a", name, "-m", msg)
		} else {
			args = append(args, name)
		}
		if ref := strings.TrimSpace(opts.Ref); ref != "" {
			sha, err := r.commitISH(ctx, ref)
			if err != nil {
				return TagResult{}, err
			}
			args = append(args, sha)
		}
		if _, err := r.exec(ctx, args...); err != nil {
			return TagResult{}, err
		}
		return TagResult{Action: "create", Name: name}, nil
	case "delete":
		name := strings.TrimSpace(opts.Name)
		if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, "\r\n\x00") {
			return TagResult{}, fmt.Errorf("invalid tag name %q", opts.Name)
		}
		if _, err := r.exec(ctx, "tag", "-d", name); err != nil {
			return TagResult{}, err
		}
		return TagResult{Action: "delete", Name: name}, nil
	default:
		return TagResult{}, fmt.Errorf("unknown tag action %q", opts.Action)
	}
}

// StashOptions describes stash list, push, pop, apply, or drop operations.
type StashOptions struct {
	Action           string // list, push, pop, apply, drop
	Message          string
	StashRef         string
	IncludeUntracked bool
}

// StashResult summarizes a stash operation.
type StashResult struct {
	Action  string   `json:"action"`
	Entries []string `json:"entries,omitempty"`
	Output  string   `json:"output,omitempty"`
}

// Stash manages local Git stash entries cleanly.
func (r *Repo) Stash(ctx context.Context, opts StashOptions) (StashResult, error) {
	action := strings.ToLower(strings.TrimSpace(opts.Action))
	if action == "" {
		action = "list"
	}
	stashRef := strings.TrimSpace(opts.StashRef)
	if stashRef != "" && (strings.HasPrefix(stashRef, "-") || strings.ContainsAny(stashRef, "\r\n\x00")) {
		return StashResult{}, fmt.Errorf("invalid stash ref %q", opts.StashRef)
	}
	switch action {
	case "list":
		res, err := r.exec(ctx, "stash", "list")
		if err != nil {
			return StashResult{}, err
		}
		entries := []string{}
		for _, line := range strings.Split(res.stdout, "\n") {
			if s := strings.TrimSpace(line); s != "" {
				entries = append(entries, s)
			}
		}
		return StashResult{Action: "list", Entries: entries}, nil
	case "push":
		args := []string{"stash", "push"}
		if opts.IncludeUntracked {
			args = append(args, "--include-untracked")
		}
		if msg := strings.TrimSpace(opts.Message); msg != "" {
			args = append(args, "-m", msg)
		}
		res, err := r.exec(ctx, args...)
		if err != nil {
			return StashResult{}, err
		}
		return StashResult{Action: "push", Output: strings.TrimSpace(res.stdout)}, nil
	case "pop", "apply", "drop":
		args := []string{"stash", action}
		if stashRef != "" {
			args = append(args, stashRef)
		}
		res, err := r.exec(ctx, args...)
		if err != nil {
			return StashResult{}, err
		}
		return StashResult{Action: action, Output: strings.TrimSpace(res.stdout)}, nil
	default:
		return StashResult{}, fmt.Errorf("unknown stash action %q", opts.Action)
	}
}

func (r *Repo) commitISH(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "HEAD"
	}
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("invalid Git ref %q", ref)
	}
	out, _, err := r.runLine(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("invalid Git ref %q: %w", ref, err)
	}
	sha := strings.TrimSpace(out)
	if len(sha) != 40 && len(sha) != 64 {
		return "", fmt.Errorf("invalid Git ref %q", ref)
	}
	return sha, nil
}

func (r *Repo) pathspecs(paths []string) ([]string, error) {
	specs := make([]string, 0, len(paths))
	for _, raw := range paths {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		resolved, err := hostpath.Resolve(r.root, raw, false)
		if err != nil {
			return nil, fmt.Errorf("path %q: %w", raw, err)
		}
		rel, err := filepath.Rel(r.root, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("path %q escapes workspace root", raw)
		}
		// Literal pathspec magic prevents wildcard or pathspec-expression tricks.
		specs = append(specs, ":(literal)"+filepath.ToSlash(rel))
	}
	return specs, nil
}

type execResult struct {
	stdout    string
	stderr    string
	truncated bool
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string { return b.buf.String() }

func (r *Repo) baseArgs() []string {
	return []string{
		"-C", r.root,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.quotepath=false",
		"-c", "commit.gpgsign=false",
		"-c", "gc.auto=0",
	}
}

func (r *Repo) env() []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=/dev/null",
		"XDG_CONFIG_HOME=/dev/null",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_PAGER=cat",
		"PAGER=cat",
		"GIT_EDITOR=true",
		"LC_ALL=C",
	}
}

func (r *Repo) exec(ctx context.Context, args ...string) (execResult, error) {
	return r.execWithEnv(ctx, r.env(), args...)
}

func (r *Repo) execRemote(ctx context.Context, args ...string) (execResult, error) {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_PAGER=cat",
		"PAGER=cat",
		"GIT_EDITOR=true",
		"LC_ALL=C",
	}
	for _, key := range []string{"HOME", "USER", "SSH_AUTH_SOCK", "XDG_CONFIG_HOME", "GH_TOKEN", "GITHUB_TOKEN"} {
		if val := os.Getenv(key); val != "" {
			env = append(env, key+"="+val)
		}
	}
	return r.execWithEnv(ctx, env, args...)
}

func (r *Repo) execWithEnv(ctx context.Context, env []string, args ...string) (execResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, r.git, append(r.baseArgs(), args...)...)
	cmd.Dir = r.root
	cmd.Env = env
	stdout := &limitedBuffer{limit: r.maxOutput}
	stderr := &limitedBuffer{limit: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	res := execResult{stdout: stdout.String(), stderr: strings.TrimSpace(stderr.String()), truncated: stdout.truncated}
	if err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return res, &CommandError{Args: args, Code: exitErr.ExitCode(), Stderr: res.stderr, Err: err}
		}
		return res, err
	}
	return res, nil
}

func (r *Repo) runLine(ctx context.Context, args ...string) (string, bool, error) {
	res, err := r.exec(ctx, args...)
	return strings.TrimRight(res.stdout, "\r\n"), res.truncated, err
}
