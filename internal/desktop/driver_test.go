package desktop

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCuaDriverLookup(t *testing.T) {
	m := newTestManager(t, Config{Root: testRoot(t)})
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if _, err := m.DriverPath(); !errors.Is(err, ErrDriverUnavailable) {
		t.Fatalf("missing driver: %v", err)
	}
	installed := filepath.Join(t.TempDir(), driverName)
	writeTestDriver(t, installed)
	pathLink := filepath.Join(bin, driverName)
	linkTestDriver(t, installed, pathLink)
	checkDriverPath(t, m, installed)

	override := filepath.Join(m.cfg.Root, ".harness", "bin", driverName)
	writeTestDriver(t, override)
	checkDriverPath(t, m, override)
	if err := os.Chmod(override, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DriverPath(); err == nil || errors.Is(err, ErrDriverUnavailable) {
		t.Fatalf("non-executable override must fail even with a PATH driver: %v", err)
	}
	legacy := filepath.Join(m.cfg.Root, ".harness", driverName, "releases", "some-version", driverName)
	writeTestDriver(t, legacy)
	linkTestDriver(t, "../cua-driver/releases/some-version/cua-driver", override)
	checkDriverPath(t, m, legacy)
	linkTestDriver(t, installed, override)
	if _, err := m.DriverPath(); err == nil || !strings.Contains(err.Error(), "override link must resolve inside") {
		t.Fatalf("override link outside local installation: %v", err)
	}
	linkTestDriver(t, "../cua-driver/missing", override)
	if _, err := m.DriverPath(); err == nil || errors.Is(err, ErrDriverUnavailable) {
		t.Fatalf("broken override link must fail even with a PATH driver: %v", err)
	}
}

func TestCuaDriverPATHTrust(t *testing.T) {
	m := newTestManager(t, Config{Root: testRoot(t)})
	projectBin := filepath.Join(m.cfg.Root, "project", "bin")
	projectDriver := filepath.Join(projectBin, driverName)
	writeTestDriver(t, projectDriver)
	outside := t.TempDir()
	t.Setenv("PATH", outside)
	linkTestDriver(t, projectDriver, filepath.Join(outside, driverName))
	checkWorkspaceRejection := func() {
		t.Helper()
		if _, err := m.DriverPath(); err == nil || !strings.Contains(err.Error(), "crosses the workspace") {
			t.Fatalf("expected workspace rejection, got %v", err)
		}
	}
	checkWorkspaceRejection()

	alias := filepath.Join(outside, "project-bin")
	linkTestDriver(t, projectBin, alias)
	t.Setenv("PATH", alias)
	checkWorkspaceRejection()

	installed := filepath.Join(t.TempDir(), driverName)
	writeTestDriver(t, installed)
	linkTestDriver(t, installed, projectDriver)
	t.Setenv("PATH", projectBin)
	checkWorkspaceRejection()
	t.Setenv("PATH", outside)
	checkWorkspaceRejection()

	unsafe := filepath.Join(t.TempDir(), "bin")
	linkTestDriver(t, installed, filepath.Join(unsafe, driverName))
	if err := os.Chmod(unsafe, 0777); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", unsafe)
	if _, err := m.DriverPath(); err == nil || !strings.Contains(err.Error(), "protected from group and world writes") {
		t.Fatalf("expected writable PATH directory rejection, got %v", err)
	}

	t.Chdir(filepath.Dir(installed))
	t.Setenv("PATH", ".")
	t.Setenv("GODEBUG", "execerrdot=1")
	if _, err := m.DriverPath(); !errors.Is(err, exec.ErrDot) {
		t.Fatalf("relative PATH must be rejected with exec.ErrDot: %v", err)
	}
	t.Setenv("GODEBUG", "execerrdot=0")
	if _, err := m.DriverPath(); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("relative PATH must be rejected even when exec.ErrDot is disabled: %v", err)
	}
}

func TestCuaDriverStaging(t *testing.T) {
	m := newTestManager(t, Config{Root: testRoot(t)})
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	path := filepath.Join(bin, driverName)
	writeTestDriver(t, path)
	dir, err := privateDir(m.private, true)
	if err != nil {
		t.Fatal(err)
	}
	dir.Close()

	source, err := m.openDriver()
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	staged, err := m.stageDriver(source)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	if err := os.Remove(staged.Name()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed source"), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(staged)
	if err != nil || string(data) != "driver fixture" {
		t.Fatalf("staged bytes changed with source: %q, %v", data, err)
	}

	// A short copy must leave no staged executable behind.
	if _, err := source.Seek(1, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if staged, err := m.stageDriver(source); err == nil || staged != nil {
		t.Fatalf("short copy was staged: %v, %v", staged, err)
	}
	if entries, err := os.ReadDir(m.private); err != nil || len(entries) != 0 {
		t.Fatalf("failed staging left private files: %v, %v", entries, err)
	}
	if err := os.Truncate(path, maxDriverSize+1); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DriverPath(); err == nil || !strings.Contains(err.Error(), "at most 128 MiB") {
		t.Fatalf("oversize driver: %v", err)
	}
	if err := os.Chmod(path, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DriverPath(); err == nil || !strings.Contains(err.Error(), "protected from group and world writes") {
		t.Fatalf("writable driver: %v", err)
	}
}

func checkDriverPath(t *testing.T, m *Manager, expected string) {
	t.Helper()
	if path, err := m.DriverPath(); err != nil || path != expected {
		t.Fatalf("driver path = %q, %v, want %q", path, err, expected)
	}
}

func writeTestDriver(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("driver fixture"), 0700); err != nil {
		t.Fatal(err)
	}
}

func linkTestDriver(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeDoctorReport(t *testing.T) {
	running := &desktopProcess{done: make(chan struct{})}
	stopped := &desktopProcess{done: make(chan struct{})}
	close(stopped.done)

	report := func() map[string]any {
		return map[string]any{
			"ok": true,
			"probes": []any{
				map[string]any{"label": "install dir", "status": "ok", "message": "/cua-driver (deleted)", "detail": "path: /cua-driver (deleted)"},
				map[string]any{"label": "X11 connection", "status": "warn", "message": "no top-level windows returned (possible disconnected or inaccessible X11 display)"},
			},
		}
	}

	s := &supervisor{services: map[string]*desktopProcess{"xvfb": running}}
	got := report()
	s.normalizeDoctorReport(got)
	probes := got["probes"].([]any)
	install := probes[0].(map[string]any)
	x11 := probes[1].(map[string]any)
	if install["message"] != "/cua-driver" || install["detail"] != "path: /cua-driver" {
		t.Fatalf("install dir not normalized: %v", install)
	}
	if x11["status"] != "ok" || !strings.Contains(x11["message"].(string), "active") {
		t.Fatalf("idle X11 probe not normalized: %v", x11)
	}

	sStopped := &supervisor{services: map[string]*desktopProcess{"xvfb": stopped}}
	gotStopped := report()
	sStopped.normalizeDoctorReport(gotStopped)
	if gotStopped["probes"].([]any)[1].(map[string]any)["status"] != "warn" {
		t.Fatal("X11 warn should remain when xvfb is not running")
	}
}
