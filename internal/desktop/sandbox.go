package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const (
	innerEntry    = "__desktop-supervisor"
	innerBinary   = "/gemini-desktop"
	innerDriver   = "/cua-driver"
	innerIPC      = "/run/cua-ipc"
	innerKey      = "/run/desktop-control.key"
	innerDesktop  = "/desktop"
	innerFixtures = "/fixtures"
	innerBrowser  = "/usr/bin/chromium"
)

type sandboxCommand struct {
	cmd       *exec.Cmd
	readInfo  *os.File
	writeInfo *os.File
	selfExe   *os.File
}

func (s *sandboxCommand) close() {
	if s.readInfo != nil {
		_ = s.readInfo.Close()
	}
	if s.writeInfo != nil {
		_ = s.writeInfo.Close()
	}
	if s.selfExe != nil {
		_ = s.selfExe.Close()
	}
}

func (m *Manager) command(ipc, desktop, driver, token, fixtures *os.File) (*sandboxCommand, error) {
	bwrap, err := systemFile("/usr/bin/bwrap", "/bin/bwrap")
	if err != nil {
		return nil, err
	}
	self, err := os.Open("/proc/self/exe")
	if err != nil {
		return nil, err
	}
	readInfo, writeInfo, err := os.Pipe()
	if err != nil {
		self.Close()
		return nil, err
	}
	// Keep the browser network private. Fixture HTTP and CDP use its loopback.
	argv := []string{
		"--unshare-all", "--unshare-user", "--disable-userns", "--uid", "0", "--gid", "0", "--clearenv", "--new-session",
		"--hostname", "gemini-desktop", "--proc", "/proc", "--dev", "/dev",
		"--tmpfs", "/tmp", "--tmpfs", "/var/tmp", "--tmpfs", "/var/lib/xkb", "--chdir", innerDesktop,
		"--bind-fd", "3", innerIPC, "--bind-fd", "4", innerDesktop,
		"--ro-bind-fd", "5", innerDriver, "--ro-bind-fd", "6", innerBinary,
		"--ro-bind-fd", "7", innerKey, "--info-fd", "8", "--ro-bind-fd", "9", innerFixtures,
		"--tmpfs", "/etc",
		"--setenv", "PATH", "/usr/bin:/bin", "--setenv", "LANG", "C.UTF-8",
	}
	for _, source := range []string{
		"/usr/lib", "/usr/lib64", "/lib", "/lib64", "/etc/ld.so.cache", "/etc/fonts",
		"/usr/share/fonts", "/usr/share/fontconfig", "/usr/share/X11/xkb", "/usr/share/X11/locale",
		"/usr/share/dbus-1/session.conf", "/usr/share/defaults/at-spi2", "/usr/share/at-spi2",
		"/usr/libexec/at-spi-bus-launcher", "/usr/libexec/at-spi2-registryd",
		"/usr/share/glib-2.0/schemas", "/usr/share/mime", "/usr/share/applications/chromium.desktop",
		"/usr/share/applications/google-chrome.desktop",
	} {
		argv = append(argv, "--ro-bind-try", source, source)
	}
	if shell, err := systemFile("/bin/sh"); err == nil {
		argv = append(argv, "--ro-bind", shell, "/bin/sh")
	}
	for _, name := range []string{"Xvfb", "xkbcomp", "dbus-daemon", "gdbus"} {
		source := "/usr/bin/" + name
		argv = append(argv, "--ro-bind-try", source, source)
	}
	for _, installed := range []string{"/usr/lib/chromium/chromium", "/usr/lib64/chromium-browser/chromium-browser", "/opt/google/chrome/chrome"} {
		if _, err := systemFile(installed); err == nil {
			if !within("/usr/lib", installed) && !within("/usr/lib64", installed) {
				parent := filepath.Dir(installed)
				argv = append(argv, "--ro-bind", parent, parent)
			}
			argv = append(argv, "--symlink", installed, innerBrowser)
			break
		}
	}
	argv = append(argv, "--", innerBinary, innerEntry, m.cfg.Display, m.cfg.Resolution, filepath.Base(m.cfg.SocketPath))
	cmd := exec.Command(bwrap, argv...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{ipc, desktop, driver, self, token, writeInfo, fixtures}
	return &sandboxCommand{
		cmd:       cmd,
		readInfo:  readInfo,
		writeInfo: writeInfo,
		selfExe:   self,
	}, nil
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

// StageDriver copies the validated driver executable into a private file descriptor.
func (m *Manager) StageDriver(source *os.File) (*os.File, error) {
	return m.stageDriver(source)
}

// Copy the selected executable out of the workspace before launching it. A
// read-only bind of the original inode would still let compute mutate its bytes.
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

func sandboxChild(ctx context.Context, source *os.File) (*os.Process, error) {
	deadline := time.Now().Add(5 * time.Second)
	if clientDeadline, ok := ctx.Deadline(); ok && clientDeadline.Before(deadline) {
		deadline = clientDeadline
	}
	if err := source.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	var info struct {
		PID int `json:"child-pid"`
	}
	if err := json.NewDecoder(io.LimitReader(source, 4096)).Decode(&info); err != nil {
		return nil, fmt.Errorf("read Bubblewrap namespace identity: %w", err)
	}
	if info.PID <= 1 {
		return nil, errors.New("invalid Bubblewrap namespace PID")
	}
	return os.FindProcess(info.PID)
}
