//go:build linux

package jobs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	pidfdSendSignal    = 424
	pidfdOpen          = 434
	pidfdGroup         = 1 << 2
	maxStatusBytes     = 16 << 10
	jobTreeEnvKey      = "GEMINI_JOB_TREE_ID"
	maxJobEnvironBytes = 256 << 10
)

// ProcessIdentity records the kernel-verified identity of a job leader or sandbox child.
type ProcessIdentity struct {
	PID     int    `json:"pid"`
	Group   int    `json:"group"`
	Session int    `json:"session"`
	Start   uint64 `json:"start_ticks"`
	Inode   uint64 `json:"proc_inode"`
}

type proc struct {
	ProcessIdentity
	parent  int
	state   string
	rssKB   *int
	threads int
}

// CurrentProcessIdentity returns the verified /proc identity of the current process.
func CurrentProcessIdentity() (ProcessIdentity, error) {
	info, err := processInfo(os.Getpid())
	if err != nil {
		return ProcessIdentity{}, err
	}
	return info.ProcessIdentity, nil
}

func processInfo(pid int) (proc, error) {
	var info proc
	dir, err := os.Open(filepath.Join("/proc", strconv.Itoa(pid)))
	if err != nil {
		return info, err
	}
	defer dir.Close()
	var stat syscall.Stat_t
	if err := syscall.Fstat(int(dir.Fd()), &stat); err != nil {
		return info, err
	}
	file, err := safefs.OpenAtNoFollow(dir, "stat", syscall.O_RDONLY, 0)
	if err != nil {
		return info, err
	}
	data, err := io.ReadAll(io.LimitReader(file, 8192))
	_ = file.Close()
	if err != nil {
		return info, err
	}
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return info, errors.New("invalid /proc stat record")
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 22 {
		return info, errors.New("incomplete /proc stat record")
	}
	parent, e1 := strconv.Atoi(fields[1])
	group, e2 := strconv.Atoi(fields[2])
	session, e3 := strconv.Atoi(fields[3])
	threads, e4 := strconv.Atoi(fields[17])
	start, e5 := strconv.ParseUint(fields[19], 10, 64)
	rss, e6 := strconv.Atoi(fields[21])
	if err := errors.Join(e1, e2, e3, e4, e5, e6); err != nil {
		return info, err
	}
	info = proc{
		ProcessIdentity: ProcessIdentity{
			PID:     pid,
			Group:   group,
			Session: session,
			Start:   start,
			Inode:   stat.Ino,
		},
		parent:  parent,
		state:   fields[0],
		threads: threads,
	}
	if rss >= 0 {
		rssKB := rss * (os.Getpagesize() / 1024)
		info.rssKB = &rssKB
	}
	return info, nil
}

func (p proc) alive() bool {
	return p.state != "Z" && p.state != "X" && p.state != "x"
}

func (p proc) view() map[string]any {
	return map[string]any{"pid": p.PID, "state": p.state, "rss_kb": p.rssKB, "threads": p.threads}
}

// processGroupRSSKB sums resident set size (in KiB) across all live processes
// in pgid so shell-wrapped jobs (e.g. `sh -c "python bench.py"`) report their
// worker tree memory instead of only the shell leader's RSS.
func processGroupRSSKB(pgid int, fallback *int) *int {
	if pgid <= 1 {
		return fallback
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return fallback
	}
	total := 0
	found := false
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		info, err := processInfo(pid)
		if err != nil || !info.alive() || info.Group != pgid || info.rssKB == nil {
			continue
		}
		total += *info.rssKB
		found = true
	}
	if !found {
		return fallback
	}
	return &total
}

func syscallPIDFD(number uintptr) uintptr {
	switch runtime.GOARCH {
	case "mips", "mipsle":
		return 4000 + number
	case "mips64", "mips64le":
		return 5000 + number
	default:
		return number
	}
}

func openPidfd(pid int) (int, error) {
	if pid < 2 {
		return -1, errors.New("invalid job PID")
	}
	fd, _, err := syscall.Syscall(syscallPIDFD(pidfdOpen), uintptr(pid), 0, 0)
	if err != 0 {
		return -1, err
	}
	return int(fd), nil
}

func signalPidfd(fd int, sig syscall.Signal, flags uintptr) error {
	_, _, err := syscall.Syscall6(syscallPIDFD(pidfdSendSignal), uintptr(fd), uintptr(sig), 0, flags, 0, 0)
	if err != 0 {
		return err
	}
	return nil
}

// Reopen a process handle before reading its identity. All signals use that
// handle, so a replacement PID cannot be signaled after validation.
func verifiedProcess(id ProcessIdentity) (int, proc, error) {
	var info proc
	if id.PID == 0 {
		return -1, info, nil
	}
	fd, err := openPidfd(id.PID)
	if errors.Is(err, syscall.ESRCH) {
		return -1, info, nil
	}
	if err != nil {
		return -1, info, err
	}
	info, err = processInfo(id.PID)
	if err == nil && info.Start == id.Start && info.Inode == id.Inode && info.alive() {
		err = signalPidfd(fd, 0, 0)
		if err == nil {
			return fd, info, nil
		}
	}
	_ = syscall.Close(fd)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		err = nil
	}
	return -1, info, err
}

type sandboxStatus struct {
	ChildPID     int    `json:"child-pid"`
	PIDNamespace uint64 `json:"pid-namespace"`
	ExitCode     *int   `json:"exit-code"`
}

func (s *Store) sandboxStatus(id string) (sandboxStatus, error) {
	var result sandboxStatus
	data, err := s.read(id+".status", maxStatusBytes)
	if err != nil {
		return result, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	for {
		var entry sandboxStatus
		if err := decoder.Decode(&entry); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return result, nil
			}
			return result, err
		}
		if entry.ChildPID != 0 {
			result.ChildPID, result.PIDNamespace = entry.ChildPID, entry.PIDNamespace
		}
		if entry.ExitCode != nil && *entry.ExitCode >= 0 && *entry.ExitCode <= 255 {
			result.ExitCode = entry.ExitCode
		}
	}
}

func sandboxChild(status sandboxStatus, leader proc) (ProcessIdentity, error) {
	if status.ChildPID <= 1 || status.PIDNamespace == 0 {
		return ProcessIdentity{}, errors.New("bubblewrap did not report an isolated PID namespace")
	}
	info, err := processInfo(status.ChildPID)
	if err != nil {
		return ProcessIdentity{}, err
	}
	if !info.alive() || info.Start < leader.Start || !descendsFrom(info, leader) {
		return ProcessIdentity{}, errors.New("bubblewrap child identity failed validation")
	}
	namespace, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", info.PID))
	if err != nil {
		return ProcessIdentity{}, err
	}
	outer, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ProcessIdentity{}, err
	}
	if namespace != fmt.Sprintf("pid:[%d]", status.PIDNamespace) || namespace == outer {
		return ProcessIdentity{}, errors.New("bubblewrap child PID namespace failed validation")
	}
	return info.ProcessIdentity, nil
}

func descendsFrom(child, ancestor proc) bool {
	for depth := 0; depth < 8 && child.parent > 1; depth++ {
		parent, err := processInfo(child.parent)
		if err != nil || parent.Start > child.Start || parent.Start < ancestor.Start {
			return false
		}
		if parent.PID == ancestor.PID {
			return parent.Inode == ancestor.Inode && parent.Start == ancestor.Start
		}
		child = parent
	}
	return false
}

func (m *Manager) jobProcess(rec *Record, sandboxOnly bool) (int, proc, error) {
	if rec.BootID != m.bootID {
		return -1, proc{}, nil
	}
	fd, info, err := verifiedProcess(rec.Target)
	if fd >= 0 || err != nil || sandboxOnly && rec.Sandbox {
		return fd, info, err
	}
	return verifiedProcess(rec.Leader)
}

func signalProcess(fd int, info proc, sandbox bool, jobID string, sig syscall.Signal) (bool, error) {
	// Snapshot /proc descendants before signaling the leader so parent-child chains
	// remain intact, then signal the leader FIRST so its exit status/signal delivery
	// is observed authoritatively before descendants are reaped.
	var preSnapshot map[int]proc
	var preTargets map[int]struct{}
	if !sandbox {
		selfPID := os.Getpid()
		preSnapshot = snapshotOwnJobProcesses(uint32(os.Getuid()), selfPID)
		var marker []byte
		if jobID != "" {
			marker = []byte(jobTreeEnvKey + "=" + jobID)
		}
		preTargets = collectJobTargets(preSnapshot, info.PID, info.Group, info.Session, marker)
		delete(preTargets, info.PID)
	}
	var err error
	if (sig != syscall.SIGKILL || !sandbox) && info.Group == info.PID {
		err = signalPidfd(fd, sig, pidfdGroup)
		if errors.Is(err, syscall.EINVAL) && sandbox {
			err = signalPidfd(fd, sig, 0)
		}
	} else {
		err = signalPidfd(fd, sig, 0)
	}
	if !sandbox {
		signalTargetSet(preSnapshot, preTargets, sig)
		_ = reapJobDescendants(info.PID, info.Group, info.Session, jobID, sig)
	}
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	return err == nil, err
}

func signalTargetSet(procs map[int]proc, targets map[int]struct{}, sig syscall.Signal) int {
	if len(targets) == 0 {
		return 0
	}
	selfPID := os.Getpid()
	selfPGID, _ := syscall.Getpgid(selfPID)
	signaledGroups := make(map[int]struct{})
	count := 0
	for pid := range targets {
		if pid <= 1 || pid == selfPID {
			continue
		}
		if info, ok := procs[pid]; ok && info.Group > 1 && info.Group == pid && info.Group != selfPGID {
			if _, done := signaledGroups[info.Group]; !done {
				signaledGroups[info.Group] = struct{}{}
				_ = syscall.Kill(-info.Group, sig)
			}
		}
		err := syscall.Kill(pid, sig)
		if err == nil || !errors.Is(err, syscall.ESRCH) {
			count++
		}
	}
	return count
}

// reapJobDescendants signals every live same-UID descendant of a non-sandbox job
// (including children that called setsid() or double-forked while inheriting
// GEMINI_JOB_TREE_ID=<jobID>). Returns the count of distinct PIDs signaled.
func reapJobDescendants(rootPID, group, session int, jobID string, sig syscall.Signal) int {
	selfPID := os.Getpid()
	selfPGID, _ := syscall.Getpgid(selfPID)
	uid := uint32(os.Getuid())
	var marker []byte
	if jobID != "" {
		marker = []byte(jobTreeEnvKey + "=" + jobID)
	}

	rounds := 1
	if sig == syscall.SIGKILL {
		rounds = 3
	}
	signaled := make(map[int]struct{})
	for round := 0; round < rounds; round++ {
		procs := snapshotOwnJobProcesses(uid, selfPID)
		if len(procs) == 0 {
			break
		}
		targets := collectJobTargets(procs, rootPID, group, session, marker)
		delete(targets, rootPID)
		if len(targets) == 0 {
			break
		}

		roundCount := 0
		signaledGroups := make(map[int]struct{})
		for pid := range targets {
			if pid <= 1 || pid == selfPID {
				continue
			}
			info, ok := procs[pid]
			if !ok {
				continue
			}
			if info.Group > 1 && info.Group == pid && info.Group != selfPGID {
				if _, done := signaledGroups[info.Group]; !done {
					signaledGroups[info.Group] = struct{}{}
					_ = syscall.Kill(-info.Group, sig)
				}
			}
			err := syscall.Kill(pid, sig)
			if err == nil || !errors.Is(err, syscall.ESRCH) {
				if _, seen := signaled[pid]; !seen {
					signaled[pid] = struct{}{}
					roundCount++
				}
			}
		}
		if roundCount == 0 || round+1 >= rounds {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return len(signaled)
}

func snapshotOwnJobProcesses(uid uint32, selfPID int) map[int]proc {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	out := make(map[int]proc, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		fi, err := os.Stat(filepath.Join("/proc", entry.Name()))
		if err != nil {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != uid {
			continue
		}
		info, err := processInfo(pid)
		if err != nil || !info.alive() {
			continue
		}
		out[pid] = info
	}
	return out
}

func collectJobTargets(procs map[int]proc, rootPID, group, session int, marker []byte) map[int]struct{} {
	children := make(map[int][]int, len(procs))
	for pid, info := range procs {
		children[info.parent] = append(children[info.parent], pid)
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
		for _, child := range children[rootPID] {
			enqueue(child)
		}
	}
	for pid, info := range procs {
		if (group > 1 && info.Group == group) || (session > 1 && info.Session == session) {
			enqueue(pid)
		}
	}
	if len(marker) > 0 {
		for pid := range procs {
			if jobProcHasEnvMarker(pid, marker) {
				enqueue(pid)
			}
		}
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range children[cur] {
			enqueue(child)
		}
	}
	return targets
}

func jobProcHasEnvMarker(pid int, marker []byte) bool {
	f, err := os.Open(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return false
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, maxJobEnvironBytes))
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
