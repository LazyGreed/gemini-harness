//go:build linux

package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// ErrInstanceAlreadyRunning indicates another gemini-harness instance holds the workspace lock.
var ErrInstanceAlreadyRunning = errors.New("another gemini-harness instance is already running for this workspace")

// InstanceLock holds an exclusive advisory flock on a workspace lockfile to prevent
// duplicate daemon launches and named-tunnel hijacking.
type InstanceLock struct {
	file *os.File
	path string
}

type instanceLockMeta struct {
	PID       int    `json:"pid"`
	Mode      string `json:"mode"`
	Port      int    `json:"port,omitempty"`
	StartedAt string `json:"started_at"`
}

// AcquireInstanceLock acquires a non-blocking exclusive flock under <privateDir>/instance.lock.
func AcquireInstanceLock(privateDir, mode string, port int) (*InstanceLock, error) {
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create private dir: %w", err)
	}
	lockPath := filepath.Join(privateDir, "instance.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open instance lock: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat instance lock: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("instance lock %s must be a regular file", lockPath)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrInstanceAlreadyRunning
		}
		return nil, fmt.Errorf("acquire instance lock: %w", err)
	}
	meta := instanceLockMeta{
		PID:       os.Getpid(),
		Mode:      mode,
		Port:      port,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("marshal instance lock metadata: %w", err)
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("truncate instance lock: %w", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("seek instance lock: %w", err)
	}
	if _, err := f.Write(append(payload, '\n')); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write instance lock: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("sync instance lock: %w", err)
	}
	return &InstanceLock{file: f, path: lockPath}, nil
}

// Release unlocks and closes the instance lockfile.
func (l *InstanceLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}

// FindAvailablePort probes preferredPort on host and backs off deterministically
// up to maxAttempts increments when the preferred port is occupied.
func FindAvailablePort(host string, preferredPort, maxAttempts int) (int, error) {
	if host == "" {
		host = "127.0.0.1"
	}
	if preferredPort < 1 || preferredPort > 65535 {
		return 0, fmt.Errorf("invalid preferred port %d", preferredPort)
	}
	if maxAttempts <= 0 {
		maxAttempts = 16
	}
	for i := 0; i < maxAttempts; i++ {
		candidate := preferredPort + i
		if candidate > 65535 {
			break
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(candidate)))
		if err == nil {
			_ = ln.Close()
			return candidate, nil
		}
	}
	return 0, fmt.Errorf("no available port in range %d..%d on %s", preferredPort, preferredPort+maxAttempts-1, host)
}
