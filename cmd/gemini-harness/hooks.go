package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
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

func runShellHook(ctx context.Context, cwd, command string, timeoutSec int) (int, string, error) {
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	if timeoutSec > 300 {
		timeoutSec = 300
	}
	hctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(hctx, "sh", "-c", command)
	cmd.Dir = cwd
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := strings.TrimSpace(buf.String())
	if len(out) > 2000 {
		out = out[:2000] + "...[truncated]"
	}
	if err == nil {
		return 0, out, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), out, err
	}
	return 1, out, err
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
			code, out, runErr := runShellHook(ctx, cfg.WorkspaceRoot, cmdStr, rule.TimeoutSec)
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
	outcomes := make([]hookOutcome, 0, len(hcfg.OnCommit))
	for i, rule := range hcfg.OnCommit {
		if strings.TrimSpace(rule.Command) == "" {
			continue
		}
		label := strings.TrimSpace(rule.Name)
		if label == "" {
			label = fmt.Sprintf("on_commit[%d]", i)
		}
		code, out, runErr := runShellHook(ctx, repoRoot, rule.Command, rule.TimeoutSec)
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
