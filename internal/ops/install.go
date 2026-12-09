package ops

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// Workspace holds validated paths and I/O streams for a local Gemini Harness workspace.
type Workspace struct {
	root    string
	runtime string
	private string
	bin     string
	config  string
	out     io.Writer
	err     io.Writer
}

// OpenWorkspace resolves and validates the workspace directory layout and config file.
func OpenWorkspace(root, config string, stdout, stderr io.Writer) (Workspace, error) {
	if root == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return Workspace{}, err
	}
	root, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return Workspace{}, fmt.Errorf("resolve workspace root: %w", err)
	}
	ws := Workspace{root: root, runtime: filepath.Join(root, ".harness"), out: stdout, err: stderr}
	ws.private = filepath.Join(ws.runtime, "private")
	ws.bin = filepath.Join(ws.private, "bin")
	ws.config = config
	if err := checkDir(ws.root, 0o022, false); err != nil {
		return Workspace{}, err
	}
	if err := ws.checkRuntime(false); err != nil {
		return Workspace{}, err
	}
	configFile := ws.config
	if configFile == "" {
		configFile = filepath.Join(ws.runtime, "config.toml")
	}
	if err := checkFile(configFile, false, true); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Workspace{}, err
	}
	return ws, nil
}

func (ws Workspace) checkRuntime(create bool) error {
	dirs := []struct {
		path       string
		disallowed os.FileMode
	}{
		{ws.runtime, 0o022},
		{ws.private, 0o077},
		{ws.bin, 0o077},
	}
	for _, dir := range dirs {
		if err := checkDir(dir.path, dir.disallowed, create); err != nil {
			if !create && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
	}
	return nil
}

func checkDir(path string, disallowed os.FileMode, create bool) error {
	if create {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s must be a real directory (symlinks are refused)", path)
	}
	if int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return fmt.Errorf("%s must be owned by the current user", path)
	}
	if mode := info.Mode().Perm(); mode&disallowed != 0 {
		return fmt.Errorf("permissions are too broad on %s (use chmod %03o)", path, mode&^disallowed)
	}
	return nil
}

func checkFile(path string, executable, managed bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular file (symlinks are refused)", path)
	}
	if managed && int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return fmt.Errorf("%s must be owned by the current user", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s must not be writable by group or other users", path)
	}
	if executable && info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not executable", path)
	}
	return nil
}

func (ws Workspace) application(self string) (string, error) {
	path, err := filepath.Abs(self)
	if err != nil {
		return "", err
	}
	if err := checkFile(path, true, false); err != nil {
		return "", fmt.Errorf("cannot use the running executable: %w (pass --harness-binary)", err)
	}
	return path, nil
}

func (ws Workspace) command(binary string, args ...string) *exec.Cmd {
	base := []string{"--workspace-root", ws.root}
	if ws.config != "" {
		base = append(base, "--config", ws.config)
	}
	cmd := exec.Command(binary, append(base, args...)...)
	cmd.Dir = ws.root
	cmd.Stdout, cmd.Stderr = ws.out, ws.err
	return cmd
}

// InstallOptions configures building or verifying and installing the harness binary.
type InstallOptions struct {
	Source  string
	Package string
	SHA256  string
}

// Validate checks InstallOptions flag combinations and digest formatting.
func (o InstallOptions) Validate() error {
	if (o.Package == "") != (o.SHA256 == "") {
		return errors.New("--package and --sha256 must be supplied together")
	}
	if o.Package == "" {
		return nil
	}
	if o.Source != "" {
		return errors.New("--source-root and --package are mutually exclusive")
	}
	digest, err := hex.DecodeString(o.SHA256)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("--sha256 must be a 64-character hexadecimal digest")
	}
	return nil
}

// Run builds or copies a verified harness executable, runs init, and publishes it atomically.
func (o InstallOptions) Run(ws Workspace, self string, signals <-chan os.Signal) (int, error) {
	if o.Package == "" && o.Source == "" {
		if harnessCheckout(".") {
			o.Source = "."
		} else if self != "" {
			sum, err := hashFile(self, nil)
			if err != nil {
				return 1, fmt.Errorf("read the running executable: %w", err)
			}
			o.Package, o.SHA256 = self, sum
		} else {
			return 1, errors.New("set --source-root or --package (cannot determine an install source)")
		}
	}
	if err := ws.checkRuntime(true); err != nil {
		return 1, err
	}
	dst := filepath.Join(ws.bin, "gemini-harness")
	if err := checkFile(dst, false, true); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 1, err
	}
	staged, err := os.CreateTemp(ws.bin, ".gemini-harness-*")
	if err != nil {
		return 1, err
	}
	stagedPath := staged.Name()
	defer os.Remove(stagedPath)
	if o.Package == "" {
		if err := staged.Close(); err != nil {
			return 1, err
		}
		build, err := o.build(stagedPath, ws.out, ws.err)
		if err != nil {
			return 1, err
		}
		if code, err := Supervise(signals, Service{Name: "go build", Cmd: build, Hint: "use the Go candidate source checkout"}); code != 0 || err != nil {
			return code, err
		}
	} else {
		if err := o.copyPackage(staged); err != nil {
			_ = staged.Close()
			return 1, err
		}
		if err := staged.Close(); err != nil {
			return 1, err
		}
	}
	if err := os.Chmod(stagedPath, 0o700); err != nil {
		return 1, err
	}
	initCmd := ws.command(stagedPath, "init")
	initCmd.Stdout, initCmd.Stderr = nil, nil
	if code, err := Supervise(signals, Service{Name: "harness init", Cmd: initCmd, Hint: "check workspace permissions and .harness/config.toml"}); code != 0 || err != nil {
		return code, err
	}
	if sig := pendingSignal(signals); sig != nil {
		return signalResult(sig)
	}
	binary, err := safefs.ReadFileNoFollow(stagedPath, 0)
	if err != nil {
		return 1, fmt.Errorf("read staged executable: %w", err)
	}
	if err := safefs.WriteFileAtomic(dst, binary, 0o700); err != nil {
		return 1, fmt.Errorf("publish %s: %w", dst, err)
	}
	fmt.Fprintln(ws.out, "Installed", dst)
	return 0, nil
}

func harnessCheckout(root string) bool {
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(root, "cmd", "gemini-harness"))
	return err == nil && info.IsDir()
}

func (o InstallOptions) build(dst string, stdout, stderr io.Writer) (*exec.Cmd, error) {
	source := o.Source
	if source == "" {
		source = "."
	}
	if _, err := os.Stat(filepath.Join(source, "go.mod")); err != nil {
		return nil, fmt.Errorf("find the application go.mod (set --source-root): %w", err)
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return nil, fmt.Errorf("install Go or supply a verified --package: %w", err)
	}
	cmd := exec.Command(goBin, "build", "-mod=readonly", "-trimpath", "-o", dst, "./cmd/gemini-harness")
	cmd.Dir = source
	cmd.Env = append(os.Environ(), "GO111MODULE=on", "GOWORK=off")
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd, nil
}

func (o InstallOptions) copyPackage(dst io.Writer) error {
	digest, err := hashFile(o.Package, dst)
	if err != nil {
		return fmt.Errorf("copy prebuilt executable: %w", err)
	}
	if !strings.EqualFold(digest, o.SHA256) {
		return errors.New("prebuilt executable SHA-256 mismatch; check the file and the trusted digest")
	}
	return nil
}

func hashFile(path string, dst io.Writer) (string, error) {
	src, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("file %s must be a regular file", path)
	}
	hash := sha256.New()
	var sink io.Writer = hash
	if dst != nil {
		sink = io.MultiWriter(dst, hash)
	}
	if _, err := io.Copy(sink, src); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
