package hostenv

import (
	"os"
	"path/filepath"
	"strings"
)

// DefaultCommandEnv enriches a base environment slice with standard system,
// CUDA/NVIDIA, user-local/Cargo, and Conda directories that exist on disk.
// It preserves existing PATH/LD_LIBRARY_PATH ordering and never mutates base.
func DefaultCommandEnv(base []string) []string {
	home, _ := os.UserHomeDir()
	pathCandidates := []string{
		"/usr/local/sbin",
		"/usr/sbin",
		"/sbin",
		"/opt/cuda/bin",
		"/usr/local/cuda/bin",
		"/usr/local/nvidia/bin",
	}
	if home != "" {
		pathCandidates = append(pathCandidates,
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "miniforge3", "bin"),
			filepath.Join(home, "mambaforge", "bin"),
			filepath.Join(home, "miniconda3", "bin"),
			filepath.Join(home, "anaconda3", "bin"),
		)
	}
	pathCandidates = append(pathCandidates,
		"/opt/conda/bin",
		"/opt/miniconda3/bin",
		"/run/current-system/sw/bin",
	)
	ldCandidates := []string{
		"/opt/cuda/lib64",
		"/usr/local/cuda/lib64",
		"/usr/local/cuda/targets/x86_64-linux/lib",
		"/usr/local/nvidia/lib64",
		"/usr/local/nvidia/lib",
	}

	out := append([]string(nil), base...)
	out = AppendEnvDirs(out, "PATH", pathCandidates)
	out = AppendEnvDirs(out, "LD_LIBRARY_PATH", ldCandidates)
	return out
}

// SandboxPATH returns the isolated Bubblewrap PATH without exposing host $HOME dirs.
func SandboxPATH(allowGPU bool) string {
	base := "/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin:/opt/cuda/bin:/usr/local/cuda/bin"
	if allowGPU {
		return base + ":/usr/local/nvidia/bin"
	}
	return base
}

// AppendEnvDirs appends existing, non-duplicate directories from candidates to key in env.
func AppendEnvDirs(env []string, key string, candidates []string) []string {
	prefix := key + "="
	idx := -1
	current := ""
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			idx = i
			current = strings.TrimPrefix(entry, prefix)
			break
		}
	}
	seen := make(map[string]bool)
	var parts []string
	for _, p := range strings.Split(current, string(os.PathListSeparator)) {
		if p != "" {
			seen[p] = true
			parts = append(parts, p)
		}
	}
	added := false
	for _, dir := range candidates {
		if dir == "" || seen[dir] {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			seen[dir] = true
			parts = append(parts, dir)
			added = true
		}
	}
	if !added {
		return env
	}
	val := prefix + strings.Join(parts, string(os.PathListSeparator))
	if idx >= 0 {
		env[idx] = val
		return env
	}
	return append(env, val)
}
