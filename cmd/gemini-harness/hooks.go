package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

type hookRule struct {
	Name        string `toml:"name"`
	Glob        string `toml:"glob"`
	Command     string `toml:"command"`
	TimeoutSec  int    `toml:"timeout_sec"`
	BlockOnFail *bool  `toml:"block_on_fail"`
}

type hooksConfig struct {
	OnEdit   []hookRule `toml:"on_edit"`
	OnCommit []hookRule `toml:"on_commit"`
}

type hookOutcome struct {
	Hook     string `json:"hook"`
	Path     string `json:"path,omitempty"`
	OK       bool   `json:"ok"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output,omitempty"`
}

type fileBackup struct {
	rel     string
	abs     string
	existed bool
	mode    os.FileMode
	data    []byte
}

func loadHooksConfig(workspaceRoot string) (hooksConfig, bool, error) {
	path := filepath.Join(workspaceRoot, ".harness", "hooks.toml")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return hooksConfig{}, false, nil
	}
	var cfg hooksConfig
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return hooksConfig{}, false, fmt.Errorf("read .harness/hooks.toml: %w", err)
	}
	return cfg, true, nil
}

func (app *application) hasBlockingOnEditHooks() bool {
	cfg := app.currentConfig()
	hcfg, exists, err := loadHooksConfig(cfg.WorkspaceRoot)
	if !exists || err != nil {
		return false
	}
	for _, r := range hcfg.OnEdit {
		if strings.TrimSpace(r.Command) != "" && r.BlockOnFail != nil && *r.BlockOnFail {
			return true
		}
	}
	return false
}

const maxEditBackupBytes = 16 << 20

func snapshotEditBackups(workspaceRoot string, paths []string, hostMode bool) []fileBackup {
	seen := make(map[string]bool, len(paths))
	backups := make([]fileBackup, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := hostpath.Resolve(workspaceRoot, p, hostMode)
		if err != nil || seen[abs] {
			continue
		}
		seen[abs] = true
		info, err := os.Lstat(abs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				backups = append(backups, fileBackup{rel: p, abs: abs, existed: false})
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if info.Size() > maxEditBackupBytes {
			continue
		}
		f, err := os.Open(abs)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxEditBackupBytes+1))
		_ = f.Close()
		if err != nil || len(raw) > maxEditBackupBytes {
			continue
		}
		backups = append(backups, fileBackup{
			rel:     p,
			abs:     abs,
			existed: true,
			mode:    info.Mode().Perm(),
			data:    raw,
		})
	}
	return backups
}

func restoreEditBackups(backups []fileBackup) error {
	var errs []error
	for _, b := range backups {
		if !b.existed {
			if err := os.Remove(b.abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove %s: %w", b.rel, err))
			}
			continue
		}
		if err := os.WriteFile(b.abs, b.data, b.mode); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", b.rel, err))
		}
	}
	return errors.Join(errs...)
}

func hookMatchesPath(glob, path string) bool {
	glob = strings.TrimSpace(glob)
	if glob == "" {
		return true
	}
	if ok, _ := filepath.Match(glob, filepath.Base(path)); ok {
		return true
	}
	ok, _ := filepath.Match(glob, filepath.ToSlash(path))
	return ok
}

// runComputeCommand executes a shell command through the active compute engine
// (Bubblewrap in sandbox mode, host process group in host mode).
func (app *application) runComputeCommand(ctx context.Context, cwd, command string, timeoutSec int) (int, string, error) {
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	if timeoutSec > 600 {
		timeoutSec = 600
	}
	if strings.TrimSpace(cwd) == "" {
		cwd = "."
	}
	res, err := app.compute.Call(ctx, "shell_exec", map[string]any{
		"command":     command,
		"cwd":         cwd,
		"timeout_sec": timeoutSec,
		"allow_gpu":   false,
	})
	if err != nil {
		return 1, "", err
	}
	m, ok := res.(map[string]any)
	if !ok {
		return 1, "", errors.New("unexpected shell_exec result type")
	}
	code := intValue(m["exit_code"])
	stdout := stringValue(m["stdout"])
	stderr := stringValue(m["stderr"])
	combined := stdout
	if stderr != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += stderr
	}
	return code, combined, nil
}

func (app *application) runShellHook(ctx context.Context, cwd, command string, timeoutSec int) (int, string, error) {
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	if timeoutSec > 300 {
		timeoutSec = 300
	}
	code, combined, err := app.runComputeCommand(ctx, cwd, command, timeoutSec)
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

func (app *application) runOnEditHooks(ctx context.Context, paths []string) ([]hookOutcome, error) {
	cfg := app.currentConfig()
	hcfg, exists, err := loadHooksConfig(cfg.WorkspaceRoot)
	if !exists || err != nil || len(hcfg.OnEdit) == 0 || len(paths) == 0 {
		return nil, err
	}
	outcomes := make([]hookOutcome, 0)
	for _, p := range paths {
		for i, rule := range hcfg.OnEdit {
			if strings.TrimSpace(rule.Command) == "" || !hookMatchesPath(rule.Glob, p) {
				continue
			}
			label := strings.TrimSpace(rule.Name)
			if label == "" {
				label = fmt.Sprintf("on_edit[%d]", i)
			}
			cmdStr := strings.ReplaceAll(rule.Command, "{{path}}", shellQuote(p))
			code, out, runErr := app.runShellHook(ctx, ".", cmdStr, rule.TimeoutSec)
			outcomes = append(outcomes, hookOutcome{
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

func (app *application) runOnCommitHooks(ctx context.Context, repoRoot string) ([]hookOutcome, error) {
	cfg := app.currentConfig()
	hcfg, exists, err := loadHooksConfig(cfg.WorkspaceRoot)
	if !exists || err != nil || len(hcfg.OnCommit) == 0 {
		return nil, err
	}
	cwd := "."
	if rel, relErr := filepath.Rel(cfg.WorkspaceRoot, repoRoot); relErr == nil && rel != "" && !strings.HasPrefix(rel, "..") {
		cwd = rel
	} else if cfg.ExecutionMode == "host" && repoRoot != "" {
		cwd = repoRoot
	}
	outcomes := make([]hookOutcome, 0, len(hcfg.OnCommit))
	for i, rule := range hcfg.OnCommit {
		if strings.TrimSpace(rule.Command) == "" {
			continue
		}
		label := strings.TrimSpace(rule.Name)
		if label == "" {
			label = fmt.Sprintf("on_commit[%d]", i)
		}
		code, out, runErr := app.runShellHook(ctx, cwd, rule.Command, rule.TimeoutSec)
		outcomes = append(outcomes, hookOutcome{
			Hook: label, OK: runErr == nil, ExitCode: code, Output: out,
		})
		block := rule.BlockOnFail == nil || *rule.BlockOnFail // default true for on_commit
		if runErr != nil && block {
			return outcomes, fmt.Errorf("on_commit hook %q blocked commit (exit %d): %s", label, code, out)
		}
	}
	return outcomes, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
