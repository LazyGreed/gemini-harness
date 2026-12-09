//go:build linux

package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const gateProgram = `IFS= read -r job_ready && [ "$job_ready" = go ] || exit 125
exec </dev/null
unset job_ready
`

const (
	launchPreparing = "preparing"
	releasePending  = "release_pending"
	releaseSent     = "release_sent"
)

// sandboxIndex finds Bubblewrap in the command built by compute. Trusted
// test builders can return a direct mock command.
func sandboxIndex(cmd *exec.Cmd) int {
	switch filepath.Base(cmd.Path) {
	case "bwrap":
		return 0
	case "systemd-run", "prlimit":
		index := slices.Index(cmd.Args, "--") + 1
		if index > 0 && index < len(cmd.Args) && filepath.Base(cmd.Args[index]) == "bwrap" {
			return index
		}
	}
	return -1
}

func (m *Manager) launch(j *entry) {
	m.mu.Lock()
	if j.Status != starting || m.stopped || m.closed {
		m.mu.Unlock()
		return
	}
	r := j.record
	m.mu.Unlock()

	// A shutdown can cancel construction. Once construction hands off to Start,
	// only the manager's identity-checked controls can cancel the payload.
	ctx, cancel := context.WithCancel(context.Background())
	stopCancel := context.AfterFunc(m.ctx, cancel)
	defer stopCancel()
	cmd, err := m.build(ctx, map[string]any{
		"command": gateProgram + r.Command, "cwd": r.CWD, "env_profile": r.EnvProfile,
		"allow_gpu": r.AllowGPU, "allow_network": r.AllowNetwork, "timeout_sec": r.TimeoutSec,
		"detached": true,
	})
	stopCancel()
	var statusFile *os.File
	releaseFiles := func() {}
	if cmd != nil {
		originalFiles := cmd.ExtraFiles
		released := false
		releaseFiles = func() {
			if released {
				return
			}
			released = true
			cmd.ExtraFiles = originalFiles
			if m.options.ReleaseCommandFiles != nil {
				m.options.ReleaseCommandFiles(cmd)
			}
			if statusFile != nil {
				statusFile.Close()
			}
		}
	}
	defer releaseFiles()
	if err != nil || cmd == nil || len(cmd.Args) == 0 {
		cancel()
		if err == nil {
			err = errors.New("sandbox builder returned an invalid command")
		}
		m.launchError(j, err)
		return
	}
	log, err := m.store.file(r.ID+".log", syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_APPEND)
	if err != nil {
		cancel()
		m.launchError(j, err)
		return
	}
	defer log.Close()
	index := sandboxIndex(cmd)
	if index >= 0 {
		options := cmd.Args[index+1:]
		if end := slices.Index(options, "--"); end >= 0 {
			options = options[:end]
		}
		if slices.Contains(options, "--die-with-parent") {
			cancel()
			m.launchError(j, errors.New("detached Bubblewrap command must omit --die-with-parent"))
			return
		}
		if slices.Contains(options, "--json-status-fd") {
			cancel()
			m.launchError(j, errors.New("the job manager owns the Bubblewrap status descriptor"))
			return
		}
		statusFile, err = m.store.file(r.ID+".status", syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_APPEND)
		if err != nil {
			cancel()
			m.launchError(j, err)
			return
		}
		count := len(cmd.ExtraFiles)
		fd := strconv.Itoa(3 + count)
		cmd.ExtraFiles = append(cmd.ExtraFiles[:count:count], statusFile)
		cmd.Args = slices.Insert(cmd.Args, index+1, "--json-status-fd", fd)
		r.Sandbox = true
	}
	gateRead, gateWrite, err := os.Pipe()
	if err != nil {
		cancel()
		m.launchError(j, err)
		return
	}
	released := false
	defer func() {
		gateWrite.Close()
		if !released {
			cancel()
		}
	}()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = gateRead, log, log
	attr := syscall.SysProcAttr{}
	if cmd.SysProcAttr != nil {
		attr = *cmd.SysProcAttr
	}
	attr.Setsid, attr.Setpgid, attr.Pdeathsig = true, false, 0
	cmd.SysProcAttr = &attr

	m.mu.Lock()
	if m.closed || m.stopped || j.Status != starting {
		m.mu.Unlock()
		gateRead.Close()
		cancel()
		m.launchError(j, errors.New("launch aborted before starting the sandbox"))
		return
	}
	err = cmd.Start()
	m.mu.Unlock()
	releaseFiles()
	gateRead.Close()
	if err != nil {
		cancel()
		m.launchError(j, err)
		return
	}
	leader, err := processInfo(cmd.Process.Pid)
	wait := startWait(cmd, cancel)
	var target identity
	if err == nil && r.Sandbox {
		target, err = m.awaitSandbox(r.ID, leader, wait)
	}
	if err != nil {
		gateWrite.Close()
		m.launchError(j, err)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if j.Status != starting {
		return
	}
	if m.closed || m.stopped {
		m.saveLaunchError(j, errors.New("admission closed before releasing job payload"))
		return
	}
	now := time.Now().UTC()
	r.Leader, r.Target, r.BootID = leader.identity, target, m.bootID
	r.LaunchPhase = releasePending
	if r.TimeoutSec > 0 {
		r.Deadline = now.Add(time.Duration(r.TimeoutSec) * time.Second)
	}
	if err := m.persist(j, r); err != nil {
		m.saveLaunchError(j, err)
		return
	}
	j.wait = wait
	if _, err := gateWrite.WriteString("go\n"); err != nil {
		r.Error = fmt.Sprintf("startup handshake failed: %v", err)
		m.persist(j, r)
		return
	}
	released = true
	r.Status, r.LaunchPhase, r.StartedAt = running, releaseSent, &now
	m.persist(j, r)
}

func (m *Manager) awaitSandbox(id string, leader proc, wait *waitState) (identity, error) {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := m.store.sandboxStatus(id)
		if err != nil {
			return identity{}, err
		}
		if status.ChildPID != 0 {
			return sandboxChild(status, leader)
		}
		select {
		case <-m.ctx.Done():
			return identity{}, m.ctx.Err()
		case <-wait.done:
			return identity{}, fmt.Errorf("sandbox exited before startup confirmation: %v", wait.err)
		case <-deadline.C:
			return identity{}, errors.New("sandbox startup confirmation timed out")
		case <-ticker.C:
		}
	}
}

func (m *Manager) launchError(j *entry, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saveLaunchError(j, err)
}

func (m *Manager) saveLaunchError(j *entry, err error) {
	if j.Status != starting {
		return
	}
	next := j.record
	status := failed
	if m.closed {
		status = interrupted
	}
	terminal(&next, status, nil, err.Error())
	m.persist(j, next)
}

func (m *Manager) refresh(j *entry, now time.Time) (*proc, error) {
	if !j.monitoring() {
		return nil, nil
	}
	fd, info, err := m.jobProcess(&j.record, false)
	if err != nil {
		return nil, err
	}
	if fd >= 0 {
		syscall.Close(fd)
		if j.StopReason == "" && !j.Deadline.IsZero() && !now.Before(j.Deadline) {
			err = m.requestStop(j, syscall.SIGKILL, "timeout", 0)
		} else if !j.KillAfter.IsZero() && !now.Before(j.KillAfter) && j.Signal != int(syscall.SIGKILL) {
			err = m.requestStop(j, syscall.SIGKILL, j.StopReason, 0)
		}
		return &info, err
	}
	var code *int
	if j.Sandbox {
		status, err := m.store.sandboxStatus(j.ID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		code = status.ExitCode
	}
	if code == nil && j.wait != nil {
		select {
		case <-j.wait.done:
			if !j.Sandbox {
				code = j.wait.code
			}
		default:
			return nil, nil
		}
	}
	next := j.record
	switch {
	case j.LaunchPhase == releasePending || j.LaunchPhase == "" && code != nil && *code == 125:
		next.ObservedExitCode = code
		terminal(&next, interrupted, nil, "payload release was not confirmed")
	case j.PendingSignal != 0:
		next.ObservedExitCode = code
		terminal(&next, interrupted, nil, "signal delivery was not confirmed")
	case code == nil:
		terminal(&next, interrupted, nil, "job exited without a verified exit code")
	case *code == 0:
		terminal(&next, completed, code, "")
	case *code < 0 || j.Signal != 0 && *code == 128+j.Signal:
		status := killed
		if j.StopReason == "timeout" {
			status = timedOut
		}
		terminal(&next, status, code, "")
	default:
		terminal(&next, failed, code, next.Error)
	}
	if err := m.persist(j, next); err != nil {
		return nil, err
	}
	return nil, m.captureIndex(j)
}

func (m *Manager) requestStop(j *entry, sig syscall.Signal, reason string, grace time.Duration) error {
	next := j.record
	if !j.monitoring() {
		if !j.active() {
			return nil
		}
		terminal(&next, canceled, nil, "")
		next.StopReason = reason
		return m.persist(j, next)
	}
	if next.Signal == int(syscall.SIGKILL) || sig == syscall.SIGTERM && next.PendingSignal == int(syscall.SIGKILL) {
		return nil
	}
	fd, info, err := m.jobProcess(&next, true)
	if fd < 0 {
		return err
	}
	defer syscall.Close(fd)
	if next.StopReason == "" || reason == "emergency" {
		next.StopReason = reason
	}
	if sig == syscall.SIGKILL {
		grace = 0
	}
	killAfter := time.Now().UTC().Add(grace)
	if next.KillAfter.IsZero() || next.KillAfter.After(killAfter) {
		next.KillAfter = killAfter
	}
	previousPending := j.PendingSignal
	next.PendingSignal = int(sig)
	if err := m.persist(j, next); err != nil {
		return fmt.Errorf("persist signal intent: %w", err)
	}
	delivered, err := signalProcess(fd, info, next.Sandbox, sig)
	if err != nil {
		return err
	}
	if delivered {
		next.Signal = int(sig)
	}
	// A disappearing process on a retry cannot disprove an earlier pending
	// delivery. Keep that uncertainty if the retry did not deliver a signal.
	if delivered {
		next.PendingSignal = 0
	} else {
		next.PendingSignal = previousPending
	}
	if err := m.persist(j, next); err != nil {
		return fmt.Errorf("persist signal result: %w", err)
	}
	return nil
}

func (m *Manager) control(ctx context.Context, owner string, args map[string]any) (any, error) {
	action, err := stringArg(args, "action", "stop", 32)
	if err != nil {
		return nil, err
	}
	if action == "resume_admission" {
		return m.resumeAdmission(owner)
	}
	if action != "stop" && action != "kill" && action != "wait" {
		return nil, fmt.Errorf("unsupported job action %q", action)
	}
	return m.controlAction(ctx, owner, args, action)
}

func (m *Manager) resumeAdmission(owner string) (any, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("job manager is closed")
	}
	now := time.Now().UTC()
	for _, j := range m.order {
		if j.monitoring() {
			_, _ = m.refresh(j, now)
		}
	}
	activeCount, summary := m.activeSummary(owner)
	m.mu.Unlock()
	if activeCount > 0 {
		return nil, fmt.Errorf("cannot resume admission while %s; stop or wait for active jobs first", summary)
	}
	if err := m.ResetStop(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	adm := m.admission()
	m.mu.Unlock()
	return map[string]any{
		"ok":        true,
		"action":    "resume_admission",
		"admission": adm,
	}, nil
}

func (m *Manager) stopJob(ctx context.Context, owner string, args map[string]any) (any, error) {
	return m.controlAction(ctx, owner, args, "stop")
}

func (m *Manager) controlAction(ctx context.Context, owner string, args map[string]any, action string) (any, error) {
	id, err := stringArg(args, "job_id", "", 64)
	if err != nil {
		return nil, err
	}
	seconds, err := numberArg(args, "wait_sec", 5, maxWait.Seconds(), false)
	if err != nil {
		return nil, err
	}
	wait := time.Duration(seconds * float64(time.Second))
	m.mu.Lock()
	j, err := m.find(owner, id)
	if err == nil {
		_, err = m.refresh(j, time.Now().UTC())
	}
	if err == nil && action != "wait" {
		sig := syscall.SIGTERM
		if action == "kill" {
			sig = syscall.SIGKILL
		}
		err = m.requestStop(j, sig, action, wait)
	}
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	m.notify()
	deadline := time.Now().Add(wait)
	for {
		m.mu.Lock()
		j, err := m.find(owner, id)
		if err == nil {
			_, err = m.refresh(j, time.Now().UTC())
		}
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		if !j.active() || !time.Now().Before(deadline) {
			view := j.view()
			m.mu.Unlock()
			return view, nil
		}
		m.mu.Unlock()
		if err := m.waitPoll(ctx, deadline); err != nil {
			return nil, err
		}
	}
}

func (m *Manager) waitPoll(ctx context.Context, deadline time.Time) error {
	timer := time.NewTimer(min(pollEvery, time.Until(deadline)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-m.ctx.Done():
		return errors.New("job manager is closed")
	case <-timer.C:
		return nil
	}
}

func (m *Manager) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	owner, err := callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"root", "workspace_root", "detached", "nvidia_smi", "owner", "principal"} {
		if _, ok := args[key]; ok {
			return nil, fmt.Errorf("%s is fixed by the service", key)
		}
	}
	switch name {
	case "job_start":
		return m.start(ctx, owner, args)
	case "job_inspect":
		return m.inspect(ctx, owner, args)
	case "job_progress":
		return m.progress(ctx, owner, args)
	case "job_control":
		return m.control(ctx, owner, args)
	case "job_stop":
		return m.stopJob(ctx, owner, args)
	case "gpu_status":
		return m.gpuStatus(ctx)
	default:
		return nil, fmt.Errorf("unknown job tool %q", strings.TrimSpace(name))
	}
}
