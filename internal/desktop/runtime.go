package desktop

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const (
	innerEntry        = "__desktop-supervisor"
	envRuntimeDir     = "GEMINI_DESKTOP_RUNTIME_DIR"
	envIPCDir         = "GEMINI_DESKTOP_IPC_DIR"
	envDriverPath     = "GEMINI_DESKTOP_DRIVER"
	envControlKeyPath = "GEMINI_DESKTOP_CONTROL_KEY"
	envFixturesDir    = "GEMINI_DESKTOP_FIXTURES_DIR"
)

func (m *Manager) command(runtimeDir, ipcDir, driverPath, tokenPath, fixturesDir string) (*exec.Cmd, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve desktop supervisor executable: %w", err)
	}
	cmd := exec.Command(self, innerEntry, m.cfg.Display, m.cfg.Resolution, filepath.Base(m.cfg.SocketPath))
	cmd.Dir = runtimeDir
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"LANG=C.UTF-8",
		envRuntimeDir + "=" + runtimeDir,
		envIPCDir + "=" + ipcDir,
		envDriverPath + "=" + driverPath,
		envControlKeyPath + "=" + tokenPath,
		envFixturesDir + "=" + fixturesDir,
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, nil
}

func systemFile(candidates ...string) (string, error) {
	for _, name := range candidates {
		info, err := os.Stat(name)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return name, nil
		}
	}
	return "", fmt.Errorf("required desktop executable unavailable: %v", candidates)
}

func findBrowser() (string, error) {
	return systemFile(
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/usr/bin/google-chrome",
		"/usr/lib/chromium/chromium",
		"/usr/lib64/chromium-browser/chromium-browser",
		"/opt/google/chrome/chrome",
	)
}

// StageDriver copies the validated driver executable into a private file descriptor.
func (m *Manager) StageDriver(source *os.File) (*os.File, error) {
	return m.stageDriver(source)
}

// Copy the selected executable into a private file before launching so a
// mutable source cannot be altered underneath the running process.
func (m *Manager) stageDriver(source *os.File) (result *os.File, err error) {
	size, err := driverSize(source)
	if err != nil {
		return nil, err
	}
	dir, err := privateDir(m.private, false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	name := ".desktop-bin-" + randomID()
	staged, err := openAt(dir, name, os.O_RDWR|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return nil, err
	}
	defer staged.Close()
	defer func() {
		if result == nil {
			_ = syscall.Unlinkat(int(dir.Fd()), name)
		}
	}()
	copied, err := io.Copy(staged, io.LimitReader(source, size+1))
	if err != nil {
		return nil, err
	}
	if copied != size {
		return nil, fmt.Errorf("cua-driver %q changed size during staging", source.Name())
	}
	if err := staged.Chmod(0500); err != nil {
		return nil, err
	}
	return openDriverAt(dir, name)
}
