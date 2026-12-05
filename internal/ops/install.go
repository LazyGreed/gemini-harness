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
)

type workspace struct {
	root    string
	runtime string
	private string
	bin     string
	config  string
	out     io.Writer
	err     io.Writer
}

func openWorkspace(root, config string, stdout, stderr io.Writer) (workspace, error) {
	if root == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return workspace{}, err
	}
	root, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return workspace{}, fmt.Errorf("resolve workspace root: %w", err)
	}
	ws := workspace{root: root, runtime: filepath.Join(root, ".harness"), out: stdout, err: stderr}
	ws.private = filepath.Join(ws.runtime, "private")
	ws.bin = filepath.Join(ws.private, "bin")
	ws.config = config
	if err := checkDir(ws.root, 0o022, false); err != nil {
		return workspace{}, err
	}
	if err := ws.checkRuntime(false); err != nil {
		return workspace{}, err
	}
	configFile := ws.config
	if configFile == "" {
		configFile = filepath.Join(ws.runtime, "config.toml")
	}
	if err := checkFile(configFile, false, true); err != nil && !errors.Is(err, os.ErrNotExist) {
		return workspace{}, err
	}
	return ws, nil
}

func (ws workspace) checkRuntime(create bool) error {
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

func (ws workspace) application(self string) (string, error) {
	path, err := filepath.Abs(self)
	if err != nil {
		return "", err
	}
	if err := checkFile(path, true, false); err != nil {
		return "", fmt.Errorf("cannot use the running executable: %w (pass --harness-binary)", err)
	}
	return path, nil
}

func (ws workspace) command(binary string, args ...string) *exec.Cmd {
	base := []string{"--workspace-root", ws.root}
	if ws.config != "" {
		base = append(base, "--config", ws.config)
	}
	cmd := exec.Command(binary, append(base, args...)...)
	cmd.Dir = ws.root
	cmd.Stdout, cmd.Stderr = ws.out, ws.err
	return cmd
}

type installOptions struct {
	source string
	pkg    string
	sha256 string
}

func (o installOptions) validate() error {
	if (o.pkg == "") != (o.sha256 == "") {
		return errors.New("--package and --sha256 must be supplied together")
	}
	if o.pkg == "" {
		return nil
	}
	if o.source != "" {
		return errors.New("--source-root and --package are mutually exclusive")
	}
	digest, err := hex.DecodeString(o.sha256)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("--sha256 must be a 64-character hexadecimal digest")
	}
	return nil
}

func (o installOptions) run(ws workspace, self string, signals <-chan os.Signal) (int, error) {
	if o.pkg == "" && o.source == "" {
		if harnessCheckout(".") {
			o.source = "."
		} else if self != "" {
			sum, err := fileSHA256(self)
			if err != nil {
				return 1, fmt.Errorf("read the running executable: %w", err)
			}
			o.pkg, o.sha256 = self, sum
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
	defer os.Remove(staged.Name())
	if o.pkg == "" {
		if err := staged.Close(); err != nil {
			return 1, err
		}
		build, err := o.build(staged.Name(), ws.out, ws.err)
		if err != nil {
			return 1, err
		}
		if code, err := supervise(signals, service{name: "go build", cmd: build, hint: "use the Go candidate source checkout"}); code != 0 || err != nil {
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
	if err := os.Chmod(staged.Name(), 0o700); err != nil {
		return 1, err
	}
	init := ws.command(staged.Name(), "init")
	init.Stdout, init.Stderr = nil, nil
	if code, err := supervise(signals, service{name: "harness init", cmd: init, hint: "check workspace permissions and .harness/config.toml"}); code != 0 || err != nil {
		return code, err
	}
	if sig := pendingSignal(signals); sig != nil {
		return signalResult(sig)
	}
	if err := os.Rename(staged.Name(), dst); err != nil {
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

func (o installOptions) build(dst string, stdout, stderr io.Writer) (*exec.Cmd, error) {
	source := o.source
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

func (o installOptions) copyPackage(dst *os.File) error {
	src, err := os.OpenFile(o.pkg, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open prebuilt executable: %w", err)
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("prebuilt executable %s must be a regular file", o.pkg)
	}
	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(dst, hash), src); err != nil {
		return fmt.Errorf("copy prebuilt executable: %w", err)
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), o.sha256) {
		return errors.New("prebuilt executable SHA-256 mismatch; check the file and the trusted digest")
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	src, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer src.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, src); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
