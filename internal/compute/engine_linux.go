// Package compute provides workspace file tools and Bubblewrap/native Linux command execution.
package compute

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/masking"
)

// Config is trusted server configuration. Each Engine has one workspace root.
type Config struct {
	Root              string
	ExecutionMode     string
	AllowGPU          bool
	AllowNetwork      bool
	AllowGit          bool
	DefaultTimeoutSec int
	MaxTimeoutSec     int
	MaxOutputChars    int
	TasksMax          int
	MemoryMax         string
	TmpSize           string
	TmpHostPath       string
	CPUQuota          string
	// RepositoryRoots lists trusted nested primary repositories, relative to Root.
	// Managed worktrees may be created only under the startup-reserved .wt
	// directories. Drain full-workspace sandboxes before adding repositories.
	RepositoryRoots []string
	// RequireAggregateLimits rejects execution when a systemd scope is unavailable.
	RequireAggregateLimits bool
	// StagedCheckoutPrefix overrides the trusted relative prefix under .harness/state/
	// accepted by EnrollProjectMetadata for staged project clones.
	StagedCheckoutPrefix string
}

// Request describes a shell command. A zero TimeoutSec leaves Command's
// lifetime to the caller. Engine.Call supplies a finite default timeout.
type Request struct {
	Command    string
	CWD        string
	EnvProfile string
	ReadOnly   bool
	AllowGPU   bool
	LoginShell bool
	// Detached is for trusted job managers that supervise the command lifetime.
	Detached   bool
	TimeoutSec int
}

var workspaceSetupMu sync.Mutex

// Engine executes Bubblewrap-sandboxed or native Linux commands and workspace file operations.
type Engine struct {
	cfg                 Config
	root                *os.File
	mount               string
	bwrap               string
	systemd             string
	prlimit             string
	memory              uint64
	tmpSize             uint64
	tmpHost             *os.File
	hostEnv             []string
	socketFilter        *os.File
	socketFilterOffline *os.File
	socketFilterOnline  *os.File
	scoped              bool
	worktreeDirs        map[string]os.FileInfo
	metadataMu          sync.RWMutex
	startupMetadata     map[string]bool
	closeOnce           sync.Once
	closeErr            error

	writeMu     sync.Mutex
	mu          sync.Mutex
	active      map[*context.CancelFunc]struct{}
	spillVault  *masking.SecretVault
	spillMasker func(string) string
}

// SetSpillMasker configures a custom masking function applied to stdout/stderr
// before writing spill files to /tmp. When unset, Engine uses an internal
// masking.SecretVault so raw secrets are never persisted to disk.
func (e *Engine) SetSpillMasker(fn func(string) string) {
	e.mu.Lock()
	e.spillMasker = fn
	e.mu.Unlock()
}

func (e *Engine) maskSpillText(text string) string {
	if text == "" {
		return text
	}
	e.mu.Lock()
	fn := e.spillMasker
	vault := e.spillVault
	if fn == nil && vault == nil {
		vault = masking.NewSecretVault()
		e.spillVault = vault
	}
	e.mu.Unlock()
	if fn != nil {
		return fn(text)
	}
	masked, _ := vault.MaskString(text)
	return masked
}

// Root returns the canonical workspace root configured for this Engine.
func (e *Engine) Root() string {
	return e.cfg.Root
}

// BwrapPath returns the Bubblewrap binary path discovered or configured for this Engine.
func (e *Engine) BwrapPath() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.bwrap
}

// SetBwrapPath overrides the Bubblewrap binary path used for sandbox execution.
func (e *Engine) SetBwrapPath(path string) {
	e.mu.Lock()
	e.bwrap = path
	e.mu.Unlock()
}

// UsesSystemdScope reports whether sandbox execution currently wraps commands in a systemd user scope.
func (e *Engine) UsesSystemdScope() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.systemd != ""
}

// DisableSystemdScope disables systemd-run wrapping so commands fall back to prlimit.
func (e *Engine) DisableSystemdScope() {
	e.mu.Lock()
	e.systemd = ""
	e.mu.Unlock()
}

// TmpSizeBytes returns the configured sandbox tmpfs size limit in bytes.
func (e *Engine) TmpSizeBytes() uint64 { return e.tmpSize }

// HasTmpHost reports whether a host-backed /tmp directory is bound into the sandbox.
func (e *Engine) HasTmpHost() bool { return e.tmpHost != nil }

func (e *Engine) isHostMode() bool {
	if e.scoped {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.ExecutionMode == "host"
}

// Policy returns the current live compute execution policy.
func (e *Engine) Policy() (executionMode string, allowNetwork, allowGPU, allowGit bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.ExecutionMode, e.cfg.AllowNetwork, e.cfg.AllowGPU, e.cfg.AllowGit
}

// SetPolicy updates mutable execution policy live (for SIGHUP reload and dashboard toggles).
// Changing execution_mode requires a restart; scoped engines cannot change policy at all.
func (e *Engine) SetPolicy(executionMode string, allowNetwork, allowGPU, allowGit bool) error {
	if e.scoped {
		return errors.New("cannot change policy on a scoped compute engine")
	}
	if executionMode != "" && executionMode != "sandbox" && executionMode != "host" {
		return errors.New("execution_mode must be sandbox or host")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if executionMode != "" && executionMode != e.cfg.ExecutionMode {
		return errors.New("execution_mode requires a restart to change")
	}
	e.cfg.AllowNetwork = allowNetwork
	e.cfg.AllowGPU = allowGPU
	e.cfg.AllowGit = allowGit
	if e.bwrap != "" {
		if allowNetwork {
			e.socketFilter = e.socketFilterOnline
		} else {
			e.socketFilter = e.socketFilterOffline
		}
	}
	return nil
}

// New opens a compute engine rooted at cfg.Root.
func New(cfg Config) (*Engine, error) {
	return newEngine(cfg, false)
}

// NewScoped opens one canonical checkout under .wt for the trusted workflow
// runner. It mounts only that checkout in sandbox mode and creates no host
// runtime directories. The caller must validate the checkout against its
// workspace and plan first.
func NewScoped(cfg Config) (*Engine, error) {
	cfg.ExecutionMode = "sandbox"
	cfg.AllowGPU = false
	cfg.AllowGit = false
	return newEngine(cfg, true)
}

func newEngine(cfg Config, scoped bool) (*Engine, error) {
	if cfg.Root == "" {
		return nil, errors.New("workspace root is required")
	}
	absolute, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, err
	}
	if scoped && cfg.Root != canonical {
		return nil, errors.New("scoped checkout requires a canonical absolute path")
	}
	cfg.Root = canonical
	workspaceSetupMu.Lock()
	defer workspaceSetupMu.Unlock()
	if err = validateRoot(cfg.Root, scoped, accountHomeDir()); err != nil {
		return nil, err
	}
	if cfg.ExecutionMode == "" {
		cfg.ExecutionMode = "sandbox"
	}
	if cfg.ExecutionMode != "sandbox" && cfg.ExecutionMode != "host" {
		return nil, errors.New("execution_mode must be sandbox or host")
	}
	if scoped && cfg.ExecutionMode != "sandbox" {
		return nil, errors.New("scoped checkouts require sandbox execution mode")
	}
	if cfg.MaxTimeoutSec <= 0 {
		cfg.MaxTimeoutSec = 14400
	}
	cfg.MaxTimeoutSec = min(cfg.MaxTimeoutSec, int(math.MaxInt64/int64(time.Second)))
	if cfg.DefaultTimeoutSec <= 0 {
		cfg.DefaultTimeoutSec = 60
	}
	cfg.DefaultTimeoutSec = min(cfg.DefaultTimeoutSec, cfg.MaxTimeoutSec)
	if cfg.MaxOutputChars <= 0 {
		cfg.MaxOutputChars = 12000
	}
	cfg.MaxOutputChars = min(cfg.MaxOutputChars, 1<<20)
	if cfg.TasksMax <= 0 {
		cfg.TasksMax = 512
	}
	if cfg.MemoryMax == "" {
		cfg.MemoryMax = "8G"
	}
	if cfg.TmpSize == "" {
		cfg.TmpSize = "1G"
	}
	if cfg.CPUQuota == "" {
		cfg.CPUQuota = "800%"
	}
	if err := validateQuota(cfg.CPUQuota); err != nil {
		return nil, err
	}
	memory, err := memoryBytes(cfg.MemoryMax)
	if err != nil {
		return nil, err
	}
	tmpSize, err := memoryBytes(cfg.TmpSize)
	if err != nil {
		return nil, fmt.Errorf("invalid tmp_size: %w", err)
	}
	var tmpHost *os.File
	if cfg.TmpHostPath != "" {
		tmpHost, cfg.TmpHostPath, err = openTmpHost(cfg.TmpHostPath, cfg.Root, accountHomeDir())
		if err != nil {
			return nil, err
		}
	}

	fd, err := syscall.Open(cfg.Root, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if tmpHost != nil {
			tmpHost.Close()
		}
		return nil, fmt.Errorf("open workspace directory: %w", err)
	}
	root := os.NewFile(uintptr(fd), cfg.Root)
	mount, err := mountID(root)
	if err != nil {
		root.Close()
		if tmpHost != nil {
			tmpHost.Close()
		}
		return nil, err
	}
	e := &Engine{
		cfg:     cfg,
		root:    root,
		mount:   mount,
		memory:  memory,
		tmpSize: tmpSize,
		tmpHost: tmpHost,
		scoped:  scoped,
		bwrap:   trustedTool("bwrap"),
		prlimit: trustedTool("prlimit"),
		hostEnv: []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=" + fmt.Sprintf("/run/user/%d", os.Getuid())},
		active:  make(map[*context.CancelFunc]struct{}),
	}
	if err = e.checkSubmounts(); err == nil {
		switch {
		case !scoped:
			var dir *os.File
			dir, err = e.openDir(".harness", true)
			if err == nil {
				dir.Close()
			}
		case e.bwrap == "":
			err = errors.New("Bubblewrap is required for a scoped checkout")
		default:
			var metadata *os.File
			metadata, _, err = e.openPath(".git")
			if err == nil {
				metadata.Close()
			}
		}
	}
	if err == nil && !scoped {
		err = e.reserveWorktreeDirs()
	}
	if err == nil {
		err = e.loadStartupMetadata()
	}
	if err != nil {
		root.Close()
		if tmpHost != nil {
			tmpHost.Close()
		}
		return nil, fmt.Errorf("prepare workspace: %w", err)
	}
	if e.bwrap != "" {
		e.socketFilterOffline, err = newSocketFilter(false)
		if err != nil {
			root.Close()
			if tmpHost != nil {
				tmpHost.Close()
			}
			return nil, fmt.Errorf("prepare offline socket isolation: %w", err)
		}
		e.socketFilterOnline, err = newSocketFilter(true)
		if err != nil {
			e.socketFilterOffline.Close()
			root.Close()
			if tmpHost != nil {
				tmpHost.Close()
			}
			return nil, fmt.Errorf("prepare online socket isolation: %w", err)
		}
		if cfg.AllowNetwork {
			e.socketFilter = e.socketFilterOnline
		} else {
			e.socketFilter = e.socketFilterOffline
		}
		e.systemd = e.probeSystemd()
	}
	return e, nil
}

// Close releases the engine after its calls have returned and any commands
// built with Command have started or been discarded.
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		e.closeErr = e.root.Close()
		if e.tmpHost != nil {
			e.closeErr = errors.Join(e.closeErr, e.tmpHost.Close())
		}
		if e.socketFilterOffline != nil {
			e.closeErr = errors.Join(e.closeErr, e.socketFilterOffline.Close())
		}
		if e.socketFilterOnline != nil {
			e.closeErr = errors.Join(e.closeErr, e.socketFilterOnline.Close())
		}
	})
	return e.closeErr
}

func openTmpHost(raw, workspaceRoot, accountHome string) (*os.File, string, error) {
	if !filepath.IsAbs(raw) || strings.ContainsRune(raw, 0) {
		return nil, "", errors.New("tmp_host_path must be an absolute path")
	}
	clean := filepath.Clean(raw)
	if err := os.MkdirAll(clean, 0o700); err != nil {
		return nil, "", fmt.Errorf("prepare tmp_host_path: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return nil, "", fmt.Errorf("resolve tmp_host_path: %w", err)
	}
	if canonical == "/" || canonical == workspaceRoot || strings.HasPrefix(canonical, workspaceRoot+"/") || strings.HasPrefix(workspaceRoot, canonical+"/") {
		return nil, "", errors.New("tmp_host_path must not overlap the filesystem root or workspace")
	}
	for _, dir := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc", "/opt", "/dev", "/proc", "/sys", "/run"} {
		if canonical == dir || strings.HasPrefix(canonical, dir+"/") {
			return nil, "", errors.New("tmp_host_path overlaps a sandbox system directory")
		}
	}
	accountHome = canonicalHomeDir(accountHome)
	envHome, _ := os.UserHomeDir()
	for _, home := range []string{accountHome, canonicalHomeDir(envHome)} {
		if home != "" && (canonical == home || strings.HasPrefix(home, canonical+"/")) {
			return nil, "", errors.New("tmp_host_path would expose the host home directory")
		}
	}
	fd, err := syscall.Open(canonical, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", fmt.Errorf("open tmp_host_path: %w", err)
	}
	return os.NewFile(uintptr(fd), canonical), canonical, nil
}

// ValidateRoot verifies that root is safe to use as a workspace or scoped checkout root.
func ValidateRoot(root string, scoped bool, accountHome string) error {
	return validateRoot(root, scoped, accountHome)
}

func validateRoot(root string, scoped bool, accountHome string) error {
	if root == "/" || root == "/tmp" || root == "/var" || root == "/var/tmp" ||
		root == "/tmp/compute-home" || strings.HasPrefix(root, "/tmp/compute-home/") {
		return errors.New("workspace root must be a dedicated directory")
	}
	for _, dir := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc", "/opt", "/dev", "/proc", "/sys", "/run"} {
		if root == dir || strings.HasPrefix(root, dir+"/") {
			return errors.New("workspace root overlaps a system directory")
		}
	}
	accountHome = canonicalHomeDir(accountHome)
	envHome, _ := os.UserHomeDir()
	for _, home := range []string{accountHome, canonicalHomeDir(envHome)} {
		if root == home || strings.HasPrefix(home, root+"/") {
			return errors.New("workspace root would expose the host home directory")
		}
	}
	if scoped {
		if !strings.Contains(filepath.Dir(root)+"/", "/.wt/") || !validScopedRoot(root) {
			return errors.New("scoped checkout must be below .wt and outside protected paths")
		}
		return nil
	}
	for parent := filepath.Dir(root); ; parent = filepath.Dir(parent) {
		if parent != accountHome {
			if _, err := os.Lstat(filepath.Join(parent, ".harness")); err == nil {
				return fmt.Errorf("workspace root is nested inside the compute workspace %q. Run the harness from that directory and schedule the checkout under its .wt directory with task_manage/schedule", parent)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if parent == "/" {
			return nil
		}
	}
}

func accountHomeDir() string {
	// A static Go build can fall back to HOME in os/user. Only the account record can grant the exemption.
	passwd, err := os.Open("/etc/passwd")
	if err != nil {
		return ""
	}
	defer passwd.Close()
	uid := strconv.Itoa(os.Geteuid())
	scanner := bufio.NewScanner(passwd)
	for scanner.Scan() {
		fields := strings.SplitN(scanner.Text(), ":", 7)
		if len(fields) == 7 && fields[2] == uid {
			return fields[5]
		}
	}
	return ""
}

func canonicalHomeDir(home string) string {
	if !filepath.IsAbs(home) {
		return ""
	}
	canonical, _ := filepath.EvalSymlinks(home)
	return canonical
}

func validScopedRoot(root string) bool {
	for part := range strings.SplitSeq(root, "/") {
		if part == ".git" || part == ".harness" {
			return false
		}
	}
	return true
}

func trustedTool(name string) string {
	for _, dir := range []string{"/usr/bin", "/bin"} {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return path
		}
	}
	return ""
}

// Stop cancels the foreground Call executions currently registered with this
// Engine. The caller owns the lifetime of commands obtained through Command.
func (e *Engine) Stop() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for cancel := range e.active {
		(*cancel)()
	}
}

func (e *Engine) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, ok := args["root"]; ok {
		return nil, errors.New("workspace root is fixed by the server")
	}
	if _, ok := args["workspace_root"]; ok {
		return nil, errors.New("workspace root is fixed by the server")
	}
	input := arguments{values: args}
	switch name {
	case "shell_exec", "code_run":
		return e.run(ctx, name, &input)
	case "file_read", "file_search", "file_tree", "file_write", "file_edit":
		if e.scoped {
			return nil, errors.New("scoped checkout only supports command execution")
		}
		return e.fileCall(ctx, name, &input)
	case "apply_patch":
		if e.scoped {
			return nil, errors.New("scoped checkout only supports command execution")
		}
		return e.applyPatch(&input)
	default:
		return nil, fmt.Errorf("unknown compute tool %q", name)
	}
}

type arguments struct {
	values map[string]any
	err    error
}

func (a *arguments) invalid(key, kind string) {
	if a.err == nil {
		a.err = fmt.Errorf("%s must be %s", key, kind)
	}
}

func (a *arguments) str(key, fallback string) string {
	val, err := argutil.ParseStr(a.values, key, fallback)
	if err != nil {
		a.invalid(key, "a string")
		return fallback
	}
	return val
}

func (a *arguments) required(key string) string {
	if a.values[key] == nil {
		a.invalid(key, "a string")
		return ""
	}
	return a.str(key, "")
}

func (a *arguments) boolean(key string, fallback bool) bool {
	val, err := argutil.ParseBool(a.values, key, fallback)
	if err != nil {
		a.invalid(key, "a boolean")
		return fallback
	}
	return val
}

func (a *arguments) integer(key string, fallback, low, high int) int {
	n, err := argutil.ParseInt64(a.values, key, int64(fallback), int64(low), math.MaxInt)
	if err != nil {
		a.invalid(key, fmt.Sprintf("an integer >= %d", low))
		return fallback
	}
	return min(int(n), high)
}
