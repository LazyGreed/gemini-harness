package routing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	// DefaultMaxTransferBytes is the default maximum single-file transfer size (64 MiB).
	DefaultMaxTransferBytes int64 = 64 << 20
	defaultTransferTimeout        = 2 * time.Minute
)

var (
	// ErrMachineRouteDisabled indicates machine routing / cross-machine transfer is disabled (allow_machine_route=false).
	ErrMachineRouteDisabled = errors.New("routing: machine routing is disabled (allow_machine_route=false)")
	// ErrTransferInvalid indicates malformed transfer parameters or path confinement violation.
	ErrTransferInvalid = errors.New("routing: invalid file transfer request")
	// ErrTransferChecksumMismatch indicates the destination SHA-256 did not match the source SHA-256.
	ErrTransferChecksumMismatch = errors.New("routing: transferred file SHA-256 mismatch")
	// ErrTransferSizeExceeded indicates the source file exceeds the configured MaxBytes limit.
	ErrTransferSizeExceeded = errors.New("routing: file exceeds maximum transfer size")
)

// TransferRequest specifies a SHA-256 verified file transfer between registered machines.
type TransferRequest struct {
	SourceMachine     MachineID     `json:"source_machine"`
	DestMachine       MachineID     `json:"dest_machine"`
	SourcePath        string        `json:"source_path"`
	DestPath          string        `json:"dest_path"`
	AllowMachineRoute bool          `json:"allow_machine_route"`
	Overwrite         bool          `json:"overwrite,omitempty"`
	MaxBytes          int64         `json:"max_bytes,omitempty"`
	Timeout           time.Duration `json:"timeout,omitempty"`
}

// TransferResult records the verified outcome of TransferFile.
type TransferResult struct {
	OK               bool             `json:"ok"`
	SourceMachine    MachineID        `json:"source_machine"`
	DestMachine      MachineID        `json:"dest_machine"`
	SourceTransport  MachineTransport `json:"source_transport"`
	DestTransport    MachineTransport `json:"dest_transport"`
	SourcePath       string           `json:"source_path"`
	DestPath         string           `json:"dest_path"`
	BytesTransferred int64            `json:"bytes_transferred"`
	SHA256           string           `json:"sha256"`
	Verified         bool             `json:"verified"`
	Duration         time.Duration    `json:"duration"`
}

type transferConfig struct {
	sshBinary         string
	connectTimeout    time.Duration
	allowNetwork      func() bool
	allowMachineRoute func() bool
}

// TransferOption configures TransferFile execution.
type TransferOption func(*transferConfig)

// WithTransferSSHBinary overrides the ssh executable path used for TransportSSH.
func WithTransferSSHBinary(path string) TransferOption {
	return func(c *transferConfig) {
		if trimmed := strings.TrimSpace(path); trimmed != "" {
			c.sshBinary = trimmed
		}
	}
}

// WithTransferConnectTimeout sets the SSH ConnectTimeout for file transfers.
func WithTransferConnectTimeout(d time.Duration) TransferOption {
	return func(c *transferConfig) {
		if d > 0 {
			c.connectTimeout = d
		}
	}
}

// WithTransferAllowNetwork sets a policy check invoked before SSH file transfers.
func WithTransferAllowNetwork(fn func() bool) TransferOption {
	return func(c *transferConfig) {
		c.allowNetwork = fn
	}
}

// WithTransferAllowMachineRoute sets a server-side policy check for allow_machine_route.
// When set, transfer is denied if the callback returns false regardless of req.AllowMachineRoute.
func WithTransferAllowMachineRoute(fn func() bool) TransferOption {
	return func(c *transferConfig) {
		c.allowMachineRoute = fn
	}
}

// TransferFile performs a structured, SHA-256 verified file transfer across registered
// MachineRegistry targets (local or SSH BatchMode=yes), enforcing allow_machine_route=false
// fail-closed default and workspace path confinement on both endpoints.
func TransferFile(ctx context.Context, registry *MachineRegistry, req TransferRequest, opts ...TransferOption) (TransferResult, error) {
	cfg := transferConfig{
		sshBinary:      "ssh",
		connectTimeout: defaultSSHConnectTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	// Fail-closed allow_machine_route gate.
	if cfg.allowMachineRoute != nil {
		if !cfg.allowMachineRoute() {
			return TransferResult{}, ErrMachineRouteDisabled
		}
	} else if !req.AllowMachineRoute {
		return TransferResult{}, ErrMachineRouteDisabled
	}

	if registry == nil {
		return TransferResult{}, fmt.Errorf("%w: machine registry is required", ErrTransferInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	srcSpec, err := registry.Resolve(req.SourceMachine)
	if err != nil {
		return TransferResult{}, err
	}
	dstSpec, err := registry.Resolve(req.DestMachine)
	if err != nil {
		return TransferResult{}, err
	}
	if strings.TrimSpace(srcSpec.WorkspaceRoot) == "" {
		return TransferResult{}, fmt.Errorf("%w: source machine %q has no workspace_root", ErrTransferInvalid, srcSpec.ID)
	}
	if strings.TrimSpace(dstSpec.WorkspaceRoot) == "" {
		return TransferResult{}, fmt.Errorf("%w: destination machine %q has no workspace_root", ErrTransferInvalid, dstSpec.ID)
	}

	srcRel, err := validateConfinedRelativePath("source_path", req.SourcePath)
	if err != nil {
		return TransferResult{}, err
	}
	dstRel, err := validateConfinedRelativePath("dest_path", req.DestPath)
	if err != nil {
		return TransferResult{}, err
	}

	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxTransferBytes
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultTransferTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if (srcSpec.Transport == TransportSSH || dstSpec.Transport == TransportSSH) &&
		cfg.allowNetwork != nil && !cfg.allowNetwork() {
		return TransferResult{}, errors.New("routing: ssh file transfer is disabled by allow_network=false policy")
	}

	start := time.Now()
	var (
		data    []byte
		srcHash string
	)
	switch srcSpec.Transport {
	case TransportLocal:
		data, srcHash, err = readLocalTransferSource(srcSpec.WorkspaceRoot, srcRel, maxBytes)
	case TransportSSH:
		data, srcHash, err = readSSHTransferSource(runCtx, cfg, srcSpec, srcRel, maxBytes)
	default:
		err = fmt.Errorf("%w: unsupported source transport %q", ErrInvalidMachine, srcSpec.Transport)
	}
	if err != nil {
		return TransferResult{}, err
	}

	var dstHash string
	switch dstSpec.Transport {
	case TransportLocal:
		dstHash, err = writeLocalTransferDest(dstSpec.WorkspaceRoot, dstRel, data, req.Overwrite)
	case TransportSSH:
		dstHash, err = writeSSHTransferDest(runCtx, cfg, dstSpec, dstRel, data, srcHash, req.Overwrite)
	default:
		err = fmt.Errorf("%w: unsupported destination transport %q", ErrInvalidMachine, dstSpec.Transport)
	}
	if err != nil {
		return TransferResult{}, err
	}
	if dstHash != srcHash {
		return TransferResult{}, fmt.Errorf("%w: source=%s dest=%s", ErrTransferChecksumMismatch, srcHash, dstHash)
	}

	return TransferResult{
		OK:               true,
		SourceMachine:    srcSpec.ID,
		DestMachine:      dstSpec.ID,
		SourceTransport:  srcSpec.Transport,
		DestTransport:    dstSpec.Transport,
		SourcePath:       srcRel,
		DestPath:         dstRel,
		BytesTransferred: int64(len(data)),
		SHA256:           srcHash,
		Verified:         true,
		Duration:         time.Since(start),
	}, nil
}

// TransferFile executes TransferFile using this MachineExecutor's registry, SSH binary,
// connect timeout, and allow_network policy.
func (e *MachineExecutor) TransferFile(ctx context.Context, req TransferRequest, opts ...TransferOption) (TransferResult, error) {
	if e == nil || e.registry == nil {
		return TransferResult{}, fmt.Errorf("%w: machine registry is required", ErrTransferInvalid)
	}
	baseOpts := []TransferOption{
		WithTransferSSHBinary(e.sshBinary),
		WithTransferConnectTimeout(e.connectTimeout),
		WithTransferAllowNetwork(e.allowNetwork),
	}
	baseOpts = append(baseOpts, opts...)
	return TransferFile(ctx, e.registry, req, baseOpts...)
}

// BuildSSHReadArgs constructs non-interactive SSH arguments (BatchMode=yes) to read
// a workspace-confined file from spec.
func BuildSSHReadArgs(spec MachineSpec, relPath string, maxBytes int64, connectTimeout time.Duration) ([]string, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if spec.Transport != TransportSSH {
		return nil, fmt.Errorf("%w: machine %q transport is %q, not ssh", ErrInvalidMachine, spec.ID, spec.Transport)
	}
	cleaned, err := validateConfinedRelativePath("source_path", relPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.WorkspaceRoot) == "" {
		return nil, fmt.Errorf("%w: workspace_root is required for ssh transfer", ErrTransferInvalid)
	}
	remoteCmd := buildRemoteReadCommand(spec.WorkspaceRoot, cleaned, maxBytes)
	return buildBaseSSHArgs(spec, connectTimeout, remoteCmd), nil
}

// BuildSSHWriteArgs constructs non-interactive SSH arguments (BatchMode=yes) to atomically
// write stdin to a workspace-confined destination file and verify its SHA-256 on spec.
func BuildSSHWriteArgs(spec MachineSpec, relPath, expectedSHA256 string, overwrite bool, connectTimeout time.Duration) ([]string, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if spec.Transport != TransportSSH {
		return nil, fmt.Errorf("%w: machine %q transport is %q, not ssh", ErrInvalidMachine, spec.ID, spec.Transport)
	}
	cleaned, err := validateConfinedRelativePath("dest_path", relPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.WorkspaceRoot) == "" {
		return nil, fmt.Errorf("%w: workspace_root is required for ssh transfer", ErrTransferInvalid)
	}
	remoteCmd := buildRemoteWriteCommand(spec.WorkspaceRoot, cleaned, expectedSHA256, overwrite)
	return buildBaseSSHArgs(spec, connectTimeout, remoteCmd), nil
}

func buildBaseSSHArgs(spec MachineSpec, connectTimeout time.Duration, remoteCmd string) []string {
	timeoutSecs := int(connectTimeout / time.Second)
	if timeoutSecs <= 0 {
		timeoutSecs = int(defaultSSHConnectTimeout / time.Second)
	}
	args := []string{
		"-o", "BatchMode=yes",
		"-o", fmt.Sprintf("ConnectTimeout=%d", timeoutSecs),
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-T",
	}
	if spec.Port > 0 {
		args = append(args, "-p", strconv.Itoa(spec.Port))
	}
	target := spec.Host
	if spec.User != "" {
		target = spec.User + "@" + spec.Host
	}
	args = append(args, "--", target, remoteCmd)
	return args
}

func validateConfinedRelativePath(field, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s is required", ErrTransferInvalid, field)
	}
	for _, r := range trimmed {
		if r == 0 || unicode.IsControl(r) {
			return "", fmt.Errorf("%w: %s contains control or NUL character", ErrTransferInvalid, field)
		}
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "~") {
		return "", fmt.Errorf("%w: %s must be relative to workspace_root", ErrTransferInvalid, field)
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s escapes workspace_root", ErrTransferInvalid, field)
	}
	if seg := protectedWorkDirSegment(cleaned); seg != "" {
		return "", fmt.Errorf("%w: %s cannot access protected %s directory", ErrTransferInvalid, field, seg)
	}
	return filepath.ToSlash(cleaned), nil
}

func readLocalTransferSource(workspaceRoot, relPath string, maxBytes int64) ([]byte, string, error) {
	resolved, err := hostpath.Resolve(workspaceRoot, relPath, false)
	if err != nil {
		return nil, "", fmt.Errorf("%w: source_path: %v", ErrTransferInvalid, err)
	}
	file, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, "", fmt.Errorf("routing: open local source: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, "", fmt.Errorf("routing: stat local source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("%w: source_path must be a regular file", ErrTransferInvalid)
	}
	if info.Size() > maxBytes {
		return nil, "", fmt.Errorf("%w: source size %d exceeds limit %d", ErrTransferSizeExceeded, info.Size(), maxBytes)
	}

	hasher := sha256.New()
	data, err := io.ReadAll(io.TeeReader(io.LimitReader(file, maxBytes+1), hasher))
	if err != nil {
		return nil, "", fmt.Errorf("routing: read local source: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, "", fmt.Errorf("%w: source exceeds limit %d", ErrTransferSizeExceeded, maxBytes)
	}
	return data, hex.EncodeToString(hasher.Sum(nil)), nil
}

func writeLocalTransferDest(workspaceRoot, relPath string, data []byte, overwrite bool) (string, error) {
	resolved, err := hostpath.Resolve(workspaceRoot, relPath, false)
	if err != nil {
		return "", fmt.Errorf("%w: dest_path: %v", ErrTransferInvalid, err)
	}
	if !overwrite {
		if _, err := os.Lstat(resolved); err == nil {
			return "", fmt.Errorf("%w: destination file %q already exists (set overwrite=true)", ErrTransferInvalid, relPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("routing: stat local destination: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return "", fmt.Errorf("routing: create destination directory: %w", err)
	}
	if err := safefs.WriteFileAtomic(resolved, data, 0o600); err != nil {
		return "", fmt.Errorf("routing: write local destination: %w", err)
	}
	// Re-read written file from disk to verify SHA-256 end-to-end.
	verifyFile, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("routing: reopen local destination for verification: %w", err)
	}
	defer verifyFile.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, verifyFile); err != nil {
		return "", fmt.Errorf("routing: verify local destination hash: %w", err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func readSSHTransferSource(ctx context.Context, cfg transferConfig, spec MachineSpec, relPath string, maxBytes int64) ([]byte, string, error) {
	args, err := BuildSSHReadArgs(spec, relPath, maxBytes, cfg.connectTimeout)
	if err != nil {
		return nil, "", err
	}
	cmd := exec.CommandContext(ctx, cfg.sshBinary, args...)
	cmd.Env = filterBaseEnv(os.Environ(), true)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 500 * time.Millisecond

	var stdout bytes.Buffer
	stderr := safefs.NewLimitedBuffer(64 << 10)
	cmd.Stdout = &cappedWriter{dst: &stdout, limit: maxBytes + 1}
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, "", fmt.Errorf("routing: ssh read from %q: %w", spec.ID, ctx.Err())
		}
		msg := strings.TrimSpace(stderr.StringUTF8())
		if msg != "" {
			return nil, "", fmt.Errorf("routing: ssh read from %q: %w (%s)", spec.ID, err, msg)
		}
		return nil, "", fmt.Errorf("routing: ssh read from %q: %w", spec.ID, err)
	}
	data := stdout.Bytes()
	if int64(len(data)) > maxBytes {
		return nil, "", fmt.Errorf("%w: remote source exceeds limit %d", ErrTransferSizeExceeded, maxBytes)
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

func writeSSHTransferDest(ctx context.Context, cfg transferConfig, spec MachineSpec, relPath string, data []byte, expectedHash string, overwrite bool) (string, error) {
	args, err := BuildSSHWriteArgs(spec, relPath, expectedHash, overwrite, cfg.connectTimeout)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, cfg.sshBinary, args...)
	cmd.Env = filterBaseEnv(os.Environ(), true)
	cmd.Stdin = bytes.NewReader(data)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 500 * time.Millisecond

	stdout := safefs.NewLimitedBuffer(4096)
	stderr := safefs.NewLimitedBuffer(64 << 10)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("routing: ssh write to %q: %w", spec.ID, ctx.Err())
		}
		msg := strings.TrimSpace(stderr.StringUTF8())
		if strings.Contains(msg, "sha256 mismatch") {
			return "", fmt.Errorf("%w: remote verification failed (%s)", ErrTransferChecksumMismatch, msg)
		}
		if msg != "" {
			return "", fmt.Errorf("routing: ssh write to %q: %w (%s)", spec.ID, err, msg)
		}
		return "", fmt.Errorf("routing: ssh write to %q: %w", spec.ID, err)
	}
	fields := strings.Fields(strings.TrimSpace(stdout.StringUTF8()))
	if len(fields) == 0 {
		return "", fmt.Errorf("%w: remote write returned no checksum", ErrTransferChecksumMismatch)
	}
	return strings.ToLower(fields[0]), nil
}

func buildRemoteReadCommand(workspaceRoot, relPath string, maxBytes int64) string {
	return fmt.Sprintf(
		`set -eu; root=$(cd -P -- %s && pwd -P); target="$root/"%s; [ -f "$target" ] && [ ! -L "$target" ]; real=$(realpath -- "$target"); case "$real" in "$root"/*) ;; *) echo "path escapes workspace" >&2; exit 2;; esac; size=$(wc -c < "$real"); if [ "$size" -gt %d ]; then echo "file exceeds max transfer size" >&2; exit 3; fi; cat -- "$real"`,
		shellQuote(workspaceRoot),
		shellQuote(relPath),
		maxBytes,
	)
}

func buildRemoteWriteCommand(workspaceRoot, relPath, expectedSHA256 string, overwrite bool) string {
	overwriteFlag := "0"
	if overwrite {
		overwriteFlag = "1"
	}
	return fmt.Sprintf(
		`set -eu; root=$(cd -P -- %s && pwd -P); rel=%s; dest="$root/$rel"; dir=$(dirname -- "$dest"); anc="$dir"; while [ ! -e "$anc" ] && [ ! -L "$anc" ]; do parent=$(dirname -- "$anc"); if [ "$parent" = "$anc" ]; then break; fi; anc="$parent"; done; realanc=$(cd -P -- "$anc" && pwd -P); case "$realanc" in "$root"|"$root"/*) ;; *) echo "path escapes workspace" >&2; exit 2;; esac; mkdir -p -- "$dir"; realdir=$(cd -P -- "$dir" && pwd -P); case "$realdir" in "$root"|"$root"/*) ;; *) echo "path escapes workspace" >&2; exit 2;; esac; dest="$realdir/$(basename -- "$dest")"; if [ -L "$dest" ] || [ -d "$dest" ]; then echo "destination must not be a symlink or directory" >&2; exit 2; fi; if [ %s = "0" ] && { [ -e "$dest" ] || [ -L "$dest" ]; }; then echo "destination already exists" >&2; exit 4; fi; tmp=$(mktemp "$realdir/.transfer.XXXXXX"); trap 'rm -f -- "$tmp"' EXIT; cat > "$tmp"; got=$(sha256sum "$tmp" | awk '{print $1}'); if [ "$got" != %s ]; then echo "sha256 mismatch: got=$got" >&2; exit 5; fi; chmod 0600 "$tmp"; mv -T -f -- "$tmp" "$dest"; trap - EXIT; printf '%%s\n' "$got"`,
		shellQuote(workspaceRoot),
		shellQuote(relPath),
		overwriteFlag,
		shellQuote(strings.ToLower(expectedSHA256)),
	)
}

type cappedWriter struct {
	dst   *bytes.Buffer
	limit int64
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	rem := w.limit - int64(w.dst.Len())
	if rem <= 0 {
		return len(p), nil
	}
	if int64(len(p)) > rem {
		_, _ = w.dst.Write(p[:rem])
		return len(p), nil
	}
	return w.dst.Write(p)
}
