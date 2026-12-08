//go:build linux

package jobs

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxCommand = 16 << 10
	maxWait    = 30 * time.Second
)

func stringArg(args map[string]any, key, fallback string, limit int) (string, error) {
	if args[key] == nil {
		return fallback, nil
	}
	value, ok := args[key].(string)
	if !ok || len(value) > limit || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("%s must be a string of at most %d bytes without NUL", key, limit)
	}
	return value, nil
}

func boolArg(args map[string]any, key string) (bool, error) {
	if args[key] == nil {
		return false, nil
	}
	value, ok := args[key].(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a boolean", key)
	}
	return value, nil
}

func numberArg(args map[string]any, key string, fallback, max float64, integer bool) (float64, error) {
	value := fallback
	switch v := args[key].(type) {
	case nil:
	case json.Number:
		number, err := v.Float64()
		if err != nil {
			return 0, fmt.Errorf("invalid %s: %w", key, err)
		}
		value = number
	case float64:
		value = v
	case int:
		value = float64(v)
	case int64:
		value = float64(v)
	default:
		return 0, fmt.Errorf("%s must be numeric", key)
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > max || integer && value != math.Trunc(value) {
		return 0, fmt.Errorf("%s must be between 0 and %g%s", key, max, integerSuffix(integer))
	}
	return value, nil
}

func integerSuffix(integer bool) string {
	if integer {
		return " and integral"
	}
	return ""
}

func pathArgs(args map[string]any, key string) ([]string, error) {
	var paths []string
	switch value := args[key].(type) {
	case nil:
		return []string{}, nil
	case []string:
		paths = value
	case []any:
		if len(value) > 16 {
			return nil, fmt.Errorf("%s supports at most 16 paths", key)
		}
		for _, item := range value {
			path, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s must contain only strings", key)
			}
			paths = append(paths, path)
		}
	default:
		return nil, fmt.Errorf("%s must be an array of paths", key)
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

func (m *Manager) startRequest(args map[string]any) (*record, error) {
	r := &record{Version: 1, Status: queued}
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
	if filepath.IsAbs(cwd) {
		cwd, err = filepath.Rel(m.root, cwd)
		if err != nil {
			return nil, err
		}
	}
	r.CWD, err = workspacePath(cwd)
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
	if r.AllowGPU, err = boolArg(args, "allow_gpu"); err != nil {
		return nil, err
	}
	if r.AllowGPU && !m.options.AllowGPU {
		return nil, fmt.Errorf("GPU jobs are disabled by configuration")
	}
	if m.options.ManageNetwork {
		r.AllowNetwork = m.options.AllowNetwork
	} else {
		if r.AllowNetwork, err = boolArg(args, "allow_network"); err != nil {
			return nil, err
		}
		if r.AllowNetwork && !m.options.AllowNetwork {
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
