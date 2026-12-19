package hostenv_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/hostenv"
)

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}

func TestDefaultCommandEnvAppendsUserAndSystemDirsWithoutMutatingBase(t *testing.T) {
	home := t.TempDir()
	cargoBin := filepath.Join(home, ".cargo", "bin")
	localBin := filepath.Join(home, ".local", "bin")
	for _, dir := range []string{cargoBin, localBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)

	base := []string{"PATH=/usr/bin:/bin", "FOO=bar"}
	origCopy := append([]string(nil), base...)
	got := hostenv.DefaultCommandEnv(base)

	if base[0] != origCopy[0] || base[1] != origCopy[1] {
		t.Fatalf("DefaultCommandEnv mutated base slice: %v", base)
	}
	pathVal := envValue(got, "PATH")
	parts := strings.Split(pathVal, string(os.PathListSeparator))
	if len(parts) < 2 || parts[0] != "/usr/bin" || parts[1] != "/bin" {
		t.Fatalf("expected existing PATH prefix preserved, got %q", pathVal)
	}
	if !strings.Contains(pathVal, cargoBin) {
		t.Fatalf("expected %q in PATH, got %q", cargoBin, pathVal)
	}
	if !strings.Contains(pathVal, localBin) {
		t.Fatalf("expected %q in PATH, got %q", localBin, pathVal)
	}
	if envValue(got, "FOO") != "bar" {
		t.Fatalf("expected FOO=bar preserved, got %v", got)
	}
}

func TestAppendEnvDirsDeduplicatesAndSkipsMissing(t *testing.T) {
	existing := t.TempDir()
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	base := []string{"PATH=" + existing}
	got := hostenv.AppendEnvDirs(base, "PATH", []string{existing, missing, ""})
	if envValue(got, "PATH") != existing {
		t.Fatalf("expected PATH unchanged when only duplicates/missing supplied, got %q", envValue(got, "PATH"))
	}

	extra := t.TempDir()
	got = hostenv.AppendEnvDirs(nil, "PATH", []string{extra, extra})
	if envValue(got, "PATH") != extra {
		t.Fatalf("expected new PATH=%q, got %q", extra, envValue(got, "PATH"))
	}
}

func TestSandboxPATH(t *testing.T) {
	noGPU := hostenv.SandboxPATH(false)
	for _, want := range []string{"/usr/local/bin", "/usr/sbin", "/opt/cuda/bin", "/usr/local/cuda/bin"} {
		if !strings.Contains(noGPU, want) {
			t.Fatalf("SandboxPATH(false) missing %q: %q", want, noGPU)
		}
	}
	for _, forbid := range []string{"/usr/local/nvidia/bin", ".cargo/bin", ".local/bin"} {
		if strings.Contains(noGPU, forbid) {
			t.Fatalf("SandboxPATH(false) must not contain %q: %q", forbid, noGPU)
		}
	}

	withGPU := hostenv.SandboxPATH(true)
	if !strings.Contains(withGPU, "/usr/local/nvidia/bin") {
		t.Fatalf("SandboxPATH(true) missing /usr/local/nvidia/bin: %q", withGPU)
	}
}
