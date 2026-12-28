// Package hooks loads declarative .harness/hooks.toml rules and orchestrates
// pre-edit backup/rollback, on_edit/on_commit shell hooks, and post-edit diagnostics.
package hooks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/config"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/quarantine"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	// MaxEditBackupBytes is the per-file size limit for pre-edit rollback snapshots.
	MaxEditBackupBytes   = 16 << 20
	maxHookContractBytes = 256 << 10
	hookContractRelPath  = ".harness/hooks.toml"
)

// Rule defines a declarative on_edit or on_commit shell hook.
type Rule struct {
	Name        string `toml:"name"`
	Glob        string `toml:"glob"`
	Command     string `toml:"command"`
	TimeoutSec  int    `toml:"timeout_sec"`
	BlockOnFail *bool  `toml:"block_on_fail"`
}

// Config represents the decoded .harness/hooks.toml file.
type Config struct {
	OnEdit   []Rule `toml:"on_edit"`
	OnCommit []Rule `toml:"on_commit"`
}

// Outcome records the execution result of a single hook invocation.
type Outcome struct {
	Hook     string `json:"hook"`
	Path     string `json:"path,omitempty"`
	OK       bool   `json:"ok"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output,omitempty"`
}

// FileBackup stores the pre-edit state of a file for rollback on blocking hook failure.
type FileBackup struct {
	Rel           string
	Abs           string
	Existed       bool
	Mode          os.FileMode
	Data          []byte
	PostEditStamp *safefs.FileStamp
}

// CommandRunner executes a shell command inside the active compute boundary.
type CommandRunner func(ctx context.Context, cwd, command string, timeoutSec int) (int, string, error)

// DiagnosticsFunc retrieves LSP diagnostics for a single edited path.
type DiagnosticsFunc func(ctx context.Context, path string) (any, error)

// EditMiddlewareOptions configures the shared pre-edit backup -> edit -> on_edit -> rollback -> LSP middleware.
type EditMiddlewareOptions struct {
	WorkspaceRoot   string
	HostMode        bool
	DryRun          bool
	WantDiagnostics bool
	PreEditPaths    []string
	RunCommand      CommandRunner
	Diagnostics     DiagnosticsFunc
}

// Load decodes and validates .harness/hooks.toml if it exists in workspaceRoot.
func Load(workspaceRoot string) (Config, bool, error) {
	path := filepath.Join(workspaceRoot, ".harness", "hooks.toml")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return Config{}, false, nil
	}
	var cfg Config
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return Config{}, false, fmt.Errorf("read .harness/hooks.toml: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return Config{}, false, fmt.Errorf("read .harness/hooks.toml: unknown key(s): %s", strings.Join(keys, ", "))
	}
	for i, rule := range cfg.OnEdit {
		if glob := strings.TrimSpace(rule.Glob); glob != "" {
			if _, matchErr := filepath.Match(glob, "sample.txt"); matchErr != nil {
				return Config{}, false, fmt.Errorf("read .harness/hooks.toml: invalid on_edit[%d] glob %q: %w", i, rule.Glob, matchErr)
			}
		}
	}
	return cfg, true, nil
}

// BuildContractSnapshot builds a deterministic RFC-0010 ContractSnapshot for
// .harness/hooks.toml under workspaceRoot without enabling quarantine checks by
// default. Returns exists=false when the hooks config file does not exist.
func BuildContractSnapshot(workspaceRoot, key, source string) (quarantine.ContractSnapshot, bool, error) {
	if strings.TrimSpace(workspaceRoot) == "" || strings.ContainsRune(workspaceRoot, 0) {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("%w: workspace root is required", safefs.ErrInvalidPath)
	}
	rootFS, err := safefs.OpenRoot(workspaceRoot)
	if err != nil {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("open workspace root %q: %w", workspaceRoot, err)
	}
	defer rootFS.Close()

	hInfo, err := rootFS.Lstat(".harness")
	if errors.Is(err, os.ErrNotExist) {
		return quarantine.ContractSnapshot{}, false, nil
	}
	if err != nil {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("inspect .harness: %w", err)
	}
	if hInfo.Mode()&os.ModeSymlink != 0 || !hInfo.IsDir() {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("invalid .harness directory for hook contract")
	}

	rootDir, err := rootFS.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("open workspace dir: %w", err)
	}
	defer rootDir.Close()

	hDir, err := safefs.OpenDirUnder(rootDir, ".harness", false, 0)
	if errors.Is(err, os.ErrNotExist) {
		return quarantine.ContractSnapshot{}, false, nil
	}
	if err != nil {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("open .harness dir: %w", err)
	}
	defer hDir.Close()

	f, err := safefs.OpenAtNoFollow(hDir, "hooks.toml", syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return quarantine.ContractSnapshot{}, false, nil
	}
	if err != nil {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("open %s: %w", hookContractRelPath, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("stat %s: %w", hookContractRelPath, err)
	}
	if !fi.Mode().IsRegular() {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("expected regular file: %s", hookContractRelPath)
	}
	if fi.Size() > maxHookContractBytes {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("%s exceeds %d bytes", hookContractRelPath, maxHookContractBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxHookContractBytes+1))
	if err != nil {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("read %s: %w", hookContractRelPath, err)
	}
	if int64(len(raw)) > maxHookContractBytes {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("%s exceeds %d bytes", hookContractRelPath, maxHookContractBytes)
	}
	if !utf8.Valid(raw) {
		return quarantine.ContractSnapshot{}, false, fmt.Errorf("expected UTF-8 text: %s", hookContractRelPath)
	}

	snapKey := strings.TrimSpace(key)
	if snapKey == "" {
		snapKey = hookContractRelPath
	}
	normSource := hookContractRelPath
	if trimmed := strings.TrimSpace(source); trimmed != "" {
		normSource = filepath.ToSlash(filepath.Clean(trimmed))
	}
	return quarantine.ContractSnapshot{
		Kind:    quarantine.KindHook,
		Key:     snapKey,
		Source:  normSource,
		Name:    "hooks.toml",
		Content: string(raw),
	}, true, nil
}

// EvaluateContract builds the canonical contract snapshot for .harness/hooks.toml
// and evaluates it against store. This helper is opt-in and does not alter default
// hook loading or execution behavior.
func EvaluateContract(store *quarantine.Store, workspaceRoot string) (quarantine.ContractPin, bool, error) {
	if store == nil {
		return quarantine.ContractPin{}, false, errors.New("quarantine store is required")
	}
	snap, exists, err := BuildContractSnapshot(workspaceRoot, "", "")
	if !exists || err != nil {
		return quarantine.ContractPin{}, exists, err
	}
	pin, err := store.Evaluate(snap)
	if err != nil {
		return quarantine.ContractPin{}, true, err
	}
	return pin, true, nil
}

func hasBlockingOnEditConfig(hcfg Config) bool {
	for _, r := range hcfg.OnEdit {
		if strings.TrimSpace(r.Command) != "" && r.BlockOnFail != nil && *r.BlockOnFail {
			return true
		}
	}
	return false
}

// HasBlockingOnEdit reports whether workspaceRoot configures any blocking on_edit hooks.
func HasBlockingOnEdit(workspaceRoot string) (bool, error) {
	hcfg, exists, err := Load(workspaceRoot)
	if !exists || err != nil {
		return false, err
	}
	return hasBlockingOnEditConfig(hcfg), nil
}

// SnapshotEditBackups captures bounded pre-edit snapshots of regular files (and missing-file markers).
// Symlinks, non-regular files, and files exceeding MaxEditBackupBytes are skipped cleanly.
func SnapshotEditBackups(workspaceRoot string, paths []string, hostMode bool) ([]FileBackup, error) {
	seen := make(map[string]bool, len(paths))
	backups := make([]FileBackup, 0, len(paths))
	var errs []error
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := hostpath.Resolve(workspaceRoot, p, hostMode)
		if err != nil {
			errs = append(errs, fmt.Errorf("backup resolve %s: %w", p, err))
			continue
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		info, err := os.Lstat(abs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				backups = append(backups, FileBackup{Rel: p, Abs: abs, Existed: false})
				continue
			}
			errs = append(errs, fmt.Errorf("backup stat %s: %w", p, err))
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if info.Size() > MaxEditBackupBytes {
			continue
		}
		raw, err := safefs.ReadFileNoFollow(abs, MaxEditBackupBytes)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "exceeds ") {
				continue
			}
			errs = append(errs, fmt.Errorf("backup read %s: %w", p, err))
			continue
		}
		backups = append(backups, FileBackup{
			Rel:     p,
			Abs:     abs,
			Existed: true,
			Mode:    info.Mode().Perm(),
			Data:    raw,
		})
	}
	return backups, errors.Join(errs...)
}

// RestoreEditBackups rolls back files from their pre-edit snapshots.
// When PostEditStamp is populated, rollback refuses to clobber concurrent external
// modifications that occurred while on_edit hooks were running.
func RestoreEditBackups(backups []FileBackup) error {
	var errs []error
	for _, b := range backups {
		if !b.Existed {
			if b.PostEditStamp != nil {
				cur, err := safefs.StampFile(b.absPath(), MaxEditBackupBytes)
				if err != nil {
					errs = append(errs, fmt.Errorf("verify %s before rollback remove: %w", b.Rel, err))
					continue
				}
				if !cur.Existed {
					continue
				}
				if !b.PostEditStamp.Matches(cur) {
					errs = append(errs, fmt.Errorf("rollback %s: %w", b.Rel, safefs.ErrConcurrentModification))
					continue
				}
			}
			if err := os.Remove(b.absPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove %s: %w", b.Rel, err))
			}
			continue
		}
		if err := safefs.WriteFileAtomicCAS(b.absPath(), b.Data, b.Mode, b.PostEditStamp); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", b.Rel, err))
		}
	}
	return errors.Join(errs...)
}

func (b FileBackup) absPath() string {
	return b.Abs
}

// MatchesPath checks whether path matches the hook's glob pattern (matching either basename or slash path).
func MatchesPath(glob, path string) (bool, error) {
	glob = strings.TrimSpace(glob)
	if glob == "" {
		return true, nil
	}
	ok, err := filepath.Match(glob, filepath.Base(path))
	if err != nil {
		return false, fmt.Errorf("invalid hook glob %q: %w", glob, err)
	}
	if ok {
		return true, nil
	}
	ok, err = filepath.Match(glob, filepath.ToSlash(path))
	if err != nil {
		return false, fmt.Errorf("invalid hook glob %q: %w", glob, err)
	}
	return ok, nil
}

func runShellHook(ctx context.Context, run CommandRunner, cwd, command string, timeoutSec int) (int, string, error) {
	if run == nil {
		return 1, "", errors.New("hook command runner is unavailable")
	}
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	if timeoutSec > 300 {
		timeoutSec = 300
	}
	code, combined, err := run(ctx, cwd, command, timeoutSec)
	out := strings.TrimSpace(combined)
	if len(out) > 2000 {
		out = out[:2000] + "...[truncated]"
	}
	if err != nil {
		return 1, out, err
	}
	if code != 0 {
		return code, out, fmt.Errorf("exit status %d", code)
	}
	return 0, out, nil
}

// RunOnEdit runs matching on_edit hooks for each edited path.
func RunOnEdit(ctx context.Context, workspaceRoot string, paths []string, run CommandRunner) ([]Outcome, error) {
	hcfg, exists, err := Load(workspaceRoot)
	if !exists || err != nil {
		return nil, err
	}
	return runOnEditWithConfig(ctx, hcfg, paths, run)
}

func runOnEditWithConfig(ctx context.Context, hcfg Config, paths []string, run CommandRunner) ([]Outcome, error) {
	if len(hcfg.OnEdit) == 0 || len(paths) == 0 {
		return nil, nil
	}
	outcomes := make([]Outcome, 0)
	for _, p := range paths {
		for i, rule := range hcfg.OnEdit {
			if strings.TrimSpace(rule.Command) == "" {
				continue
			}
			matched, matchErr := MatchesPath(rule.Glob, p)
			if matchErr != nil {
				return outcomes, matchErr
			}
			if !matched {
				continue
			}
			label := strings.TrimSpace(rule.Name)
			if label == "" {
				label = fmt.Sprintf("on_edit[%d]", i)
			}
			cmdStr := strings.ReplaceAll(rule.Command, "{{path}}", shellQuote(p))
			code, out, runErr := runShellHook(ctx, run, ".", cmdStr, rule.TimeoutSec)
			outcomes = append(outcomes, Outcome{
				Hook: label, Path: p, OK: runErr == nil, ExitCode: code, Output: out,
			})
			block := rule.BlockOnFail != nil && *rule.BlockOnFail
			if runErr != nil && block {
				return outcomes, fmt.Errorf("on_edit hook %q failed on %s (exit %d): %s", label, p, code, out)
			}
		}
	}
	return outcomes, nil
}

// RunOnCommit runs on_commit hooks for repoRoot before committing.
func RunOnCommit(ctx context.Context, workspaceRoot, repoRoot string, mode config.ExecutionMode, run CommandRunner) ([]Outcome, error) {
	hcfg, exists, err := Load(workspaceRoot)
	if !exists || err != nil || len(hcfg.OnCommit) == 0 {
		return nil, err
	}
	cwd := "."
	if rel, relErr := filepath.Rel(workspaceRoot, repoRoot); relErr == nil && rel != "" && !strings.HasPrefix(rel, "..") {
		cwd = rel
	} else if mode.IsHost() && repoRoot != "" {
		cwd = repoRoot
	}
	outcomes := make([]Outcome, 0, len(hcfg.OnCommit))
	for i, rule := range hcfg.OnCommit {
		if strings.TrimSpace(rule.Command) == "" {
			continue
		}
		label := strings.TrimSpace(rule.Name)
		if label == "" {
			label = fmt.Sprintf("on_commit[%d]", i)
		}
		code, out, runErr := runShellHook(ctx, run, cwd, rule.Command, rule.TimeoutSec)
		outcomes = append(outcomes, Outcome{
			Hook: label, OK: runErr == nil, ExitCode: code, Output: out,
		})
		block := rule.BlockOnFail == nil || *rule.BlockOnFail
		if runErr != nil && block {
			return outcomes, fmt.Errorf("on_commit hook %q blocked commit (exit %d): %s", label, code, out)
		}
	}
	return outcomes, nil
}

// RunWithEditMiddleware executes an edit operation wrapped in pre-edit backup snapshots,
// post-edit hooks with rollback on blocking failure, and optional bounded LSP diagnostics.
func RunWithEditMiddleware(
	ctx context.Context,
	opts EditMiddlewareOptions,
	apply func() (map[string]any, []string, error),
) (map[string]any, error) {
	var (
		hcfg     Config
		hasHooks bool
		backups  []FileBackup
	)
	if !opts.DryRun {
		var err error
		hcfg, hasHooks, err = Load(opts.WorkspaceRoot)
		if err != nil {
			return nil, err
		}
		if hasHooks && hasBlockingOnEditConfig(hcfg) && len(opts.PreEditPaths) > 0 {
			backups, err = SnapshotEditBackups(opts.WorkspaceRoot, opts.PreEditPaths, opts.HostMode)
			if err != nil {
				return nil, fmt.Errorf("pre-edit backup failed: %w", err)
			}
		}
	}

	res, editedPaths, err := apply()
	if err != nil {
		return res, err
	}
	if opts.DryRun || res == nil {
		return res, nil
	}

	if hasHooks && len(editedPaths) > 0 {
		for i := range backups {
			st, sErr := safefs.StampFile(backups[i].absPath(), MaxEditBackupBytes)
			if sErr != nil {
				return nil, fmt.Errorf("post-edit stamp %s: %w", backups[i].Rel, sErr)
			}
			backups[i].PostEditStamp = &st
		}
		hookRes, hookErr := runOnEditWithConfig(ctx, hcfg, editedPaths, opts.RunCommand)
		if hookErr != nil {
			if len(backups) > 0 {
				if rbErr := RestoreEditBackups(backups); rbErr != nil {
					return nil, fmt.Errorf("%w (rollback failed: %v)", hookErr, rbErr)
				}
			}
			return nil, hookErr
		}
		if len(hookRes) > 0 {
			res["hooks"] = hookRes
		}
	}

	if opts.WantDiagnostics && opts.Diagnostics != nil && len(editedPaths) > 0 {
		diagPaths := editedPaths
		if len(diagPaths) > 5 {
			diagPaths = diagPaths[:5]
		}
		diagCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		diags := make([]any, len(diagPaths))
		sem := make(chan struct{}, 5)
		var wg sync.WaitGroup
		for i, p := range diagPaths {
			wg.Add(1)
			go func(idx int, path string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				fd, diagErr := opts.Diagnostics(diagCtx, path)
				if diagErr != nil {
					entry := map[string]any{"path": path, "error": diagErr.Error()}
					if errors.Is(diagErr, context.DeadlineExceeded) {
						entry["timed_out"] = true
					}
					diags[idx] = entry
					return
				}
				diags[idx] = fd
			}(i, p)
		}
		wg.Wait()
		res["diagnostics"] = diags
	}
	return res, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
