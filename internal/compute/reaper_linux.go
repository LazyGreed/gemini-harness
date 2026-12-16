//go:build linux

package compute

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	prSetChildSubreaper = 36
	prGetChildSubreaper = 37
	computeTreeEnvKey   = "GEMINI_COMPUTE_TREE"
	maxProcEnvironBytes = 256 << 10
)

// EnableChildSubreaper enables Linux PR_SET_CHILD_SUBREAPER on the current process
// so orphaned or double-forked setsid() descendants are reparented to this process
// rather than PID 1, allowing deterministic reaping on teardown.
func EnableChildSubreaper() error {
	_, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0)
	if errno != 0 {
		return fmt.Errorf("compute: prctl(PR_SET_CHILD_SUBREAPER, 1): %w", errno)
	}
	return nil
}

// DisableChildSubreaper disables Linux PR_SET_CHILD_SUBREAPER on the current process.
func DisableChildSubreaper() error {
	_, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetChildSubreaper, 0, 0)
	if errno != 0 {
		return fmt.Errorf("compute: prctl(PR_SET_CHILD_SUBREAPER, 0): %w", errno)
	}
	return nil
}

// IsChildSubreaper reports whether Linux PR_GET_CHILD_SUBREAPER is enabled on the current process.
func IsChildSubreaper() (bool, error) {
	var val int32
	_, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prGetChildSubreaper, uintptr(unsafe.Pointer(&val)), 0)
	if errno != 0 {
		return false, fmt.Errorf("compute: prctl(PR_GET_CHILD_SUBREAPER): %w", errno)
	}
	return val != 0, nil
}

func newTreeToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func extractTreeMarker(env []string) string {
	prefix := computeTreeEnvKey + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) && len(entry) > len(prefix) {
			return entry
		}
	}
	return ""
}

type procSnapshot struct {
	pid   int
	ppid  int
	pgid  int
	sid   int
	state string
}

// ReapProcessTree terminates all descendants of rootPID (including children that
// called setsid() or double-forked while inheriting envMarker) using SIGKILL and
// returns the number of distinct processes signaled.
func ReapProcessTree(rootPID int, envMarker string) int {
	return reapProcessTree(rootPID, envMarker)
}

func reapProcessTree(rootPID int, envMarker string) int {
	selfPID := os.Getpid()
	selfPGID, _ := syscall.Getpgid(selfPID)
	uid := uint32(os.Getuid())
	markerBytes := []byte(envMarker)

	signaled := make(map[int]struct{})
	for round := 0; round < 3; round++ {
		procs := snapshotOwnProcesses(uid, selfPID)
		if len(procs) == 0 {
			break
		}
		targets := collectTreeTargets(procs, rootPID, markerBytes)
		if len(targets) == 0 {
			break
		}

		roundKills := 0
		killedGroups := make(map[int]struct{})
		for pid := range targets {
			if pid <= 1 || pid == selfPID {
				continue
			}
			info, ok := procs[pid]
			if !ok {
				continue
			}
			// If a descendant created its own process group (e.g. via setsid), kill its whole group.
			if info.pgid > 1 && info.pgid == pid && info.pgid != selfPGID {
				if _, done := killedGroups[info.pgid]; !done {
					killedGroups[info.pgid] = struct{}{}
					_ = syscall.Kill(-info.pgid, syscall.SIGKILL)
				}
			}
			err := syscall.Kill(pid, syscall.SIGKILL)
			if err == nil || !errors.Is(err, syscall.ESRCH) {
				if _, seen := signaled[pid]; !seen {
					signaled[pid] = struct{}{}
					roundKills++
				}
			}
			// Reap reparented non-root orphans owned by this subreaper without touching
			// any unrelated exec.Cmd child (never call wait4(-1)).
			if pid != rootPID && info.ppid == selfPID {
				var ws syscall.WaitStatus
				_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
			}
		}
		if roundKills == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Reap any reparented non-root orphans owned by this subreaper so they do not
	// remain zombies after SIGKILL (never call wait4(-1) to avoid interfering with exec.Cmd.Wait).
	reapDeadline := time.Now().Add(200 * time.Millisecond)
	pending := make(map[int]struct{}, len(signaled))
	for pid := range signaled {
		if pid != rootPID && pid > 1 && pid != selfPID {
			pending[pid] = struct{}{}
		}
	}
	for len(pending) > 0 {
		for pid := range pending {
			var ws syscall.WaitStatus
			wpid, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
			if wpid == pid || errors.Is(err, syscall.ECHILD) {
				delete(pending, pid)
			}
		}
		if len(pending) == 0 || !time.Now().Before(reapDeadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	return len(signaled)
}

func snapshotOwnProcesses(uid uint32, selfPID int) map[int]procSnapshot {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	out := make(map[int]procSnapshot, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		procDir := filepath.Join("/proc", entry.Name())
		fi, err := os.Stat(procDir)
		if err != nil {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != uid {
			continue
		}
		snap, err := readProcStat(pid, procDir)
		if err != nil {
			continue
		}
		out[pid] = snap
	}
	return out
}

func readProcStat(pid int, procDir string) (procSnapshot, error) {
	raw, err := os.ReadFile(filepath.Join(procDir, "stat"))
	if err != nil {
		return procSnapshot{}, err
	}
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 || end+1 >= len(raw) {
		return procSnapshot{}, errors.New("malformed stat")
	}
	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < 4 {
		return procSnapshot{}, errors.New("incomplete stat")
	}
	ppid, err1 := strconv.Atoi(fields[1])
	pgid, err2 := strconv.Atoi(fields[2])
	sid, err3 := strconv.Atoi(fields[3])
	if err := errors.Join(err1, err2, err3); err != nil {
		return procSnapshot{}, err
	}
	return procSnapshot{
		pid:   pid,
		ppid:  ppid,
		pgid:  pgid,
		sid:   sid,
		state: fields[0],
	}, nil
}

func collectTreeTargets(procs map[int]procSnapshot, rootPID int, marker []byte) map[int]struct{} {
	children := make(map[int][]int, len(procs))
	for pid, snap := range procs {
		children[snap.ppid] = append(children[snap.ppid], pid)
	}

	targets := make(map[int]struct{})
	queue := make([]int, 0, 16)
	enqueue := func(pid int) {
		if pid <= 1 {
			return
		}
		if _, seen := targets[pid]; seen {
			return
		}
		targets[pid] = struct{}{}
		queue = append(queue, pid)
	}

	if rootPID > 1 {
		// Seed with direct children of rootPID plus processes still in rootPID's group/session.
		for _, child := range children[rootPID] {
			enqueue(child)
		}
		for pid, snap := range procs {
			if snap.pgid == rootPID || snap.sid == rootPID {
				enqueue(pid)
			}
		}
	}

	if len(marker) > 0 {
		for pid, snap := range procs {
			if snap.state == "Z" || snap.state == "X" || snap.state == "x" {
				continue
			}
			if procHasEnvMarker(pid, marker) {
				enqueue(pid)
			}
		}
	}

	// BFS over all descendants of any seeded target.
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range children[cur] {
			enqueue(child)
		}
	}
	return targets
}

func procHasEnvMarker(pid int, marker []byte) bool {
	f, err := os.Open(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return false
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, maxProcEnvironBytes))
	if len(data) == 0 {
		return false
	}
	for _, entry := range bytes.Split(data, []byte{0}) {
		if bytes.Equal(entry, marker) {
			return true
		}
	}
	return false
}
