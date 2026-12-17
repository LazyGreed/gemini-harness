//go:build linux

package jobs

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

const (
	maxCommand = 96 << 10
	maxWait    = 600 * time.Second
)

func stringArg(args map[string]any, key, fallback string, limit int) (string, error) {
	value, err := argutil.ParseStr(args, key, fallback)
	if err != nil || len(value) > limit || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("%s must be a string of at most %d bytes without NUL", key, limit)
	}
	return value, nil
}

func boolArg(args map[string]any, key string) (bool, error) {
	return argutil.ParseBool(args, key, false)
}

func numberArg(args map[string]any, key string, fallback, maxVal float64, integer bool) (float64, error) {
	if integer {
		n, err := argutil.ParseInt64(args, key, int64(fallback), 0, int64(maxVal))
		if err != nil {
			return 0, fmt.Errorf("%s must be between 0 and %g and integral: %w", key, maxVal, err)
		}
		return float64(n), nil
	}
	value, err := argutil.ParseFloat64(args, key, fallback)
	if err != nil || value < 0 || value > maxVal {
		return 0, fmt.Errorf("%s must be between 0 and %g", key, maxVal)
	}
	return value, nil
}

func pathArgs(args map[string]any, key string) ([]string, error) {
	paths, err := argutil.ParseStrSlice(args, key)
	if err != nil {
		return nil, err
	}
	if paths == nil {
		return []string{}, nil
	}
	if len(paths) > 16 {
		return nil, fmt.Errorf("%s supports at most 16 paths", key)
	}
	clean := make([]string, 0, len(paths))
	for _, path := range paths {
		canonical, err := workspacePath(path)
		if err != nil || canonical == "." {
			return nil, fmt.Errorf("invalid %s entry %q", key, path)
		}
		clean = append(clean, canonical)
	}
	return clean, nil
}

func (m *Manager) startRequest(args map[string]any) (*Record, error) {
	r := &Record{Version: 1, Status: StatusQueued}
	for _, key := range []string{"memory_max", "cpu_quota", "tasks_max"} {
		if args[key] != nil {
			return nil, fmt.Errorf("per-job %s is unsupported; resource settings belong to the sandbox builder", key)
		}
	}
	var err error
	r.Command, err = stringArg(args, "command", "", maxCommand)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.Command) == "" {
		return nil, fmt.Errorf("command is required")
	}
	cwd, err := stringArg(args, "cwd", ".", 4096)
	if err != nil {
		return nil, err
	}
	r.CWD, err = m.resolveCWD(cwd)
	if err != nil {
		return nil, err
	}
	for _, entry := range []struct {
		key   string
		field *string
		limit int
	}{
		{"name", &r.Name, 256}, {"task_id", &r.TaskID, 256}, {"env_profile", &r.EnvProfile, 256}, {"project_id", &r.ProjectID, 256}, {"dedupe_key", &r.DedupeKey, 256}, {"metric_regex", &r.MetricRegex, 2048},
	} {
		*entry.field, err = stringArg(args, entry.key, "", entry.limit)
		if err != nil {
			return nil, err
		}
	}
	profile, err := stringArg(args, "credential_profile", "", 256)
	if err != nil {
		return nil, err
	}
	if profile != "" {
		if r.EnvProfile != "" && r.EnvProfile != profile {
			return nil, fmt.Errorf("env_profile and credential_profile disagree")
		}
		r.EnvProfile = profile
	}
	if r.MetricRegex != "" {
		if _, err := regexp.Compile(r.MetricRegex); err != nil {
			return nil, fmt.Errorf("metric_regex: %w", err)
		}
	}
	allowNetwork, allowGPU, manageNetwork := m.policy()
	if r.AllowGPU, err = boolArg(args, "allow_gpu"); err != nil {
		return nil, err
	}
	if r.AllowGPU && !allowGPU {
		return nil, fmt.Errorf("GPU jobs are disabled by configuration")
	}
	if manageNetwork {
		r.AllowNetwork = allowNetwork
	} else {
		if r.AllowNetwork, err = boolArg(args, "allow_network"); err != nil {
			return nil, err
		}
		if r.AllowNetwork && !allowNetwork {
			return nil, fmt.Errorf("network access for jobs is disabled by configuration")
		}
	}
	seconds, err := numberArg(args, "timeout_sec", 0, 30*24*60*60, true)
	if err != nil {
		return nil, err
	}
	r.TimeoutSec = int(seconds)
	priority, err := numberArg(args, "priority", 0, 1_000_000, true)
	if err != nil {
		return nil, err
	}
	r.Priority = int(priority)
	if r.ArtifactPaths, err = pathArgs(args, "artifact_paths"); err != nil {
		return nil, err
	}
	if r.CheckpointPaths, err = pathArgs(args, "checkpoint_paths"); err != nil {
		return nil, err
	}
	checkpoint, err := stringArg(args, "checkpoint_path", "", 1024)
	if err != nil {
		return nil, err
	}
	if checkpoint != "" {
		paths := append(r.CheckpointPaths, checkpoint)
		r.CheckpointPaths, err = pathArgs(map[string]any{"checkpoint_paths": paths}, "checkpoint_paths")
		if err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (m *Manager) resolveCWD(raw string) (string, error) {
	allowHost := m.isHostMode()
	resolved, err := hostpath.Resolve(m.root, raw, allowHost)
	if err != nil {
		return "", fmt.Errorf("invalid job cwd %q: %w", raw, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("invalid job cwd %q: %w", raw, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("job cwd %q is not a directory", raw)
	}
	rel, err := filepath.Rel(m.root, resolved)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		if rel == "." {
			return ".", nil
		}
		return filepath.ToSlash(rel), nil
	}
	if !allowHost {
		return "", fmt.Errorf("job cwd %q escapes workspace root", raw)
	}
	return resolved, nil
}

func validProjectID(id string) bool {
	return len(id) <= 256 && !strings.ContainsRune(id, 0)
}

func validDedupeKey(key string) bool {
	return len(key) <= 256 && !strings.ContainsRune(key, 0)
}

func scalar(value string) any {
	if n, err := strconv.ParseInt(value, 10, 64); err == nil {
		return n
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil && !math.IsInf(n, 0) && !math.IsNaN(n) {
		return n
	}
	return value
}
