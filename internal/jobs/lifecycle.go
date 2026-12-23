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

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/hostenv"
)

const gateProgram = `IFS= read -r job_ready && [ "$job_ready" = go ] || exit 125
exec </dev/null
unset job_ready
if [ -n "${GEMINI_JOB_EXIT_FD:-}" ]; then
  __job_exit_fd="$GEMINI_JOB_EXIT_FD"
  unset GEMINI_JOB_EXIT_FD
  trap '__ec=$?; printf "%d\n" "$__ec" >&"$__job_exit_fd" 2>/dev/null || true' EXIT
fi
`

// LaunchPhase tracks the startup handshake state of a job launch.
type LaunchPhase string

const (
	// PhasePreparing indicates the job command is being constructed.
	PhasePreparing LaunchPhase = "preparing"
	// PhaseReleasePending indicates the process started and awaits gate confirmation.
	PhaseReleasePending LaunchPhase = "release_pending"
	// PhaseReleaseSent indicates the startup gate was released to the payload.
	PhaseReleaseSent LaunchPhase = "release_sent"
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

type launchResources struct {
	cmd          *exec.Cmd
	logFile      *os.File
	statusFile   *os.File
	exitFile     *os.File
	gateRead     *os.File
	gateWrite    *os.File
	cancel       context.CancelFunc
	releaseFiles func()
	released     bool
}

func (lr *launchResources) cleanup() {
	if lr.gateWrite != nil {
		_ = lr.gateWrite.Close()
	}
	if lr.gateRead != nil {
		_ = lr.gateRead.Close()
	}
	if lr.exitFile != nil {
		_ = lr.exitFile.Close()
	}
	if lr.statusFile != nil {
		_ = lr.statusFile.Close()
	}
	if lr.logFile != nil {
		_ = lr.logFile.Close()
	}
	if lr.releaseFiles != nil {
		lr.releaseFiles()
	}
	if !lr.released && lr.cancel != nil {
		lr.cancel()
	}
}

func (m *Manager) launch(j *entry) {
	r, ok := m.claimLaunchRecord(j)
	if !ok {
		return
	}
	res, err := m.prepareLaunch(r)
	defer res.cleanup()
	if err != nil {
		m.launchError(j, err)
		return
	}

	leader, target, wait, err := m.startAndAwaitSandbox(j, r, res)
	if err != nil {
		m.launchError(j, err)
		return
	}
	res.released = m.releaseLaunchGate(j, r, leader, target, wait, res.gateWrite)
}

func (m *Manager) claimLaunchRecord(j *entry) (Record, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j.Status != StatusStarting || m.stopped || m.closed {
		return Record{}, false
	}
	if j.BirthEpoch == 0 {
		j.BirthEpoch = m.epoch
	} else if j.BirthEpoch != m.epoch {
		return Record{}, false
	}
	return j.Record, true
}

func (m *Manager) prepareLaunch(r Record) (*launchResources, error) {
	// A shutdown can cancel construction. Once construction hands off to Start,
	// only the manager's identity-checked controls can cancel the payload.
	ctx, cancel := context.WithCancel(context.Background())
	res := &launchResources{cancel: cancel}
	stopCancel := context.AfterFunc(m.ctx, cancel)
	cmd, err := m.build(ctx, map[string]any{
		"command": gateProgram + r.Command, "cwd": r.CWD, "env_profile": r.EnvProfile,
		"allow_gpu": r.AllowGPU, "allow_network": r.AllowNetwork, "timeout_sec": r.TimeoutSec,
		"detached": true,
	})
	stopCancel()
	if cmd != nil {
		originalFiles := cmd.ExtraFiles
		released := false
		res.releaseFiles = func() {
			if released {
				return
			}
			released = true
			cmd.ExtraFiles = originalFiles
			if m.options.ReleaseCommandFiles != nil {
				m.options.ReleaseCommandFiles(cmd)
			}
		}
	}
	if err != nil || cmd == nil || len(cmd.Args) == 0 {
		if err == nil {
			err = errors.New("job builder returned an invalid command")
		}
		return res, err
	}
	res.cmd = cmd
	res.logFile, err = m.store.file(r.ID+".log", syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_APPEND)
	if err != nil {
		return res, err
	}
	if err := m.attachSandboxStatus(&r, res); err != nil {
		return res, err
	}
	res.gateRead, res.gateWrite, err = os.Pipe()
	if err != nil {
		return res, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = res.gateRead, res.logFile, res.logFile
	// Host jobs lack bwrap --json-status-fd; persist their exit code via an
	// inherited receipt FD so recovered host jobs report an authoritative exit code.
	if res.statusFile == nil {
		res.exitFile, err = m.store.file(r.ID+".exit", syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL)
		if err != nil {
			return res, err
		}
		exitFD := 3 + len(cmd.ExtraFiles)
		cmd.ExtraFiles = append(cmd.ExtraFiles, res.exitFile)
		if cmd.Env == nil {
			cmd.Env = hostenv.DefaultCommandEnv(os.Environ())
		}
		cmd.Env = append(cmd.Env,
			"GEMINI_JOB_EXIT_FD="+strconv.Itoa(exitFD),
			jobTreeEnvKey+"="+r.ID,
		)
	}
	attr := syscall.SysProcAttr{}
	if cmd.SysProcAttr != nil {
		attr = *cmd.SysProcAttr
	}
	attr.Setsid, attr.Setpgid, attr.Pdeathsig = true, false, 0
	cmd.SysProcAttr = &attr
	return res, nil
}

func (m *Manager) attachSandboxStatus(r *Record, res *launchResources) error {
	index := sandboxIndex(res.cmd)
	if index < 0 {
		return nil
	}
	options := res.cmd.Args[index+1:]
	if end := slices.Index(options, "--"); end >= 0 {
		options = options[:end]
	}
	if slices.Contains(options, "--die-with-parent") {
		return errors.New("detached Bubblewrap command must omit --die-with-parent")
	}
	if slices.Contains(options, "--json-status-fd") {
		return errors.New("the job manager owns the Bubblewrap status descriptor")
	}
	statusFile, err := m.store.file(r.ID+".status", syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_APPEND)
	if err != nil {
		return err
	}
	res.statusFile = statusFile
	count := len(res.cmd.ExtraFiles)
	fd := strconv.Itoa(3 + count)
	res.cmd.ExtraFiles = append(res.cmd.ExtraFiles[:count:count], statusFile)
	res.cmd.Args = slices.Insert(res.cmd.Args, index+1, "--json-status-fd", fd)
	return nil
}

func (m *Manager) startAndAwaitSandbox(j *entry, r Record, res *launchResources) (ProcessIdentity, ProcessIdentity, *waitState, error) {
	m.mu.Lock()
	if m.closed || m.stopped || j.Status != StatusStarting || (r.BirthEpoch != 0 && r.BirthEpoch != m.epoch) {
		m.mu.Unlock()
		return ProcessIdentity{}, ProcessIdentity{}, nil, errors.New("launch aborted before starting the job")
	}
	err := res.cmd.Start()
	m.mu.Unlock()
	res.releaseFiles()
	_ = res.gateRead.Close()
	res.gateRead = nil
	if err != nil {
		return ProcessIdentity{}, ProcessIdentity{}, nil, err
	}
	leader, err := processInfo(res.cmd.Process.Pid)
	wait := startWait(res.cmd, res.cancel)
	var target ProcessIdentity
	if err == nil && res.statusFile != nil {
		target, err = m.awaitSandbox(r.ID, leader, wait)
	}
	if err != nil {
		_ = res.gateWrite.Close()
		res.gateWrite = nil
		return ProcessIdentity{}, ProcessIdentity{}, nil, err
	}
	return leader.ProcessIdentity, target, wait, nil
}

func (m *Manager) releaseLaunchGate(j *entry, r Record, leader, target ProcessIdentity, wait *waitState, gateWrite *os.File) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j.Status != StatusStarting {
		return false
	}
	if m.closed || m.stopped || (r.BirthEpoch != 0 && r.BirthEpoch != m.epoch) {
		m.saveLaunchError(j, errors.New("admission closed or fenced by epoch advance before releasing job payload"))
		return false
	}
	now := time.Now().UTC()
	r.Leader, r.Target, r.BootID = leader, target, m.bootID
	r.Sandbox = target.PID != 0
	r.LaunchPhase = PhaseReleasePending
	if r.TimeoutSec > 0 {
		r.Deadline = now.Add(time.Duration(r.TimeoutSec) * time.Second)
	}
	if err := m.persist(j, r); err != nil {
		m.saveLaunchError(j, err)
		return false
	}
	j.wait = wait
	if _, err := gateWrite.WriteString("go\n"); err != nil {
		r.Error = fmt.Sprintf("startup handshake failed: %v", err)
		if pErr := m.persist(j, r); pErr != nil {
			j.refreshErr = pErr
		}
		return false
	}
	r.Status, r.LaunchPhase, r.StartedAt = StatusRunning, PhaseReleaseSent, &now
	if err := m.persist(j, r); err != nil {
		j.refreshErr = err
	}
	return true
}

func (m *Manager) awaitSandbox(id string, leader proc, wait *waitState) (ProcessIdentity, error) {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := m.store.sandboxStatus(id)
		if err != nil {
			return ProcessIdentity{}, err
		}
		if status.ChildPID != 0 {
			return sandboxChild(status, leader)
		}
		select {
		case <-m.ctx.Done():
			return ProcessIdentity{}, m.ctx.Err()
		case <-wait.done:
			return ProcessIdentity{}, fmt.Errorf("sandbox exited before startup confirmation: %v", wait.err)
		case <-deadline.C:
			return ProcessIdentity{}, errors.New("sandbox startup confirmation timed out")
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
	if j.Status != StatusStarting {
		return
	}
	next := j.Record
	status := StatusFailed
	if m.closed {
		status = StatusInterrupted
	}
	terminal(&next, status, nil, err.Error())
	if pErr := m.persist(j, next); pErr != nil {
		j.refreshErr = pErr
	}
}

func (m *Manager) refresh(j *entry, now time.Time) (*proc, error) {
	if !j.monitoring() {
		return nil, nil
	}
	fd, info, err := m.jobProcess(&j.Record, false)
	if err != nil {
		return nil, err
	}
	if fd >= 0 {
		_ = syscall.Close(fd)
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
	if code == nil && !j.Sandbox {
		exitCode, err := m.store.hostExitCode(j.ID)
		if err != nil {
			return nil, err
		}
		code = exitCode
	}
	next := j.Record
	switch {
	case j.LaunchPhase == PhaseReleasePending || j.LaunchPhase == "" && code != nil && *code == 125:
		next.ObservedExitCode = code
		terminal(&next, StatusInterrupted, nil, "payload release was not confirmed")
	case j.PendingSignal != 0:
		next.ObservedExitCode = code
		terminal(&next, StatusInterrupted, nil, "signal delivery was not confirmed")
	case code == nil:
		terminal(&next, StatusInterrupted, nil, "job exited without a verified exit code")
	case *code == 0:
		terminal(&next, StatusCompleted, code, "")
	case *code < 0 || j.Signal != 0 && *code == 128+j.Signal:
		status := StatusKilled
		if j.StopReason == "timeout" {
			status = StatusTimedOut
		}
		terminal(&next, status, code, "")
	default:
		terminal(&next, StatusFailed, code, next.Error)
	}
	if err := m.persist(j, next); err != nil {
		return nil, err
	}
	if !next.Sandbox && (next.StopReason != "" || next.Signal != 0) {
		_ = reapJobDescendants(next.Leader.PID, next.Leader.Group, next.Leader.Session, next.ID, syscall.SIGKILL)
	}
	return nil, m.captureIndex(j)
}

func (m *Manager) requestStop(j *entry, sig syscall.Signal, reason string, grace time.Duration) error {
	next := j.Record
	if !j.monitoring() {
		if !j.active() {
			return nil
		}
		terminal(&next, StatusCanceled, nil, "")
		next.StopReason = reason
		return m.persist(j, next)
	}
	if next.Signal == int(syscall.SIGKILL) || sig == syscall.SIGTERM && next.PendingSignal == int(syscall.SIGKILL) {
		return nil
	}
	fd, info, err := m.jobProcess(&next, true)
	if fd < 0 {
		if !next.Sandbox && sig == syscall.SIGKILL {
			_ = reapJobDescendants(next.Leader.PID, next.Leader.Group, next.Leader.Session, next.ID, syscall.SIGKILL)
		}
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
	delivered, err := signalProcess(fd, info, next.Sandbox, next.ID, sig)
	if err != nil {
		return err
	}
	if delivered {
		next.Signal = int(sig)
		next.PendingSignal = 0
	} else {
		// A disappearing process on a retry cannot disprove an earlier pending
		// delivery. Keep that uncertainty if the retry did not deliver a signal.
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
	if owner != "" {
		return nil, errors.New("resume_admission is reserved for local operators")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("job manager is closed")
	}
	now := time.Now().UTC()
	for _, j := range m.order {
		if j.monitoring() {
			if _, err := m.refresh(j, now); err != nil {
				j.refreshErr = err
				m.mu.Unlock()
				return nil, err
			}
			j.refreshErr = nil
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
	progressEnabled := wait > 0 && gateway.HasProgressReporter(ctx)
	progressInterval := gateway.ProgressInterval(ctx)
	waitStart := time.Now()
	lastProgress := waitStart
	totalSec := wait.Seconds()
	if progressEnabled {
		gateway.ReportProgress(ctx, gateway.ProgressUpdate{
			Progress: 0,
			Total:    &totalSec,
			Message:  fmt.Sprintf("job_control %s %s: waiting", action, id),
		})
	}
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
		status := j.Status
		if !j.active() || !time.Now().Before(deadline) {
			view := j.view()
			if action == "wait" {
				if log, logErr := m.store.inspectLog(j.Record, nil, 20); logErr == nil {
					view["log_tail"] = strings.Join(log.lines, "\n")
				}
			}
			m.mu.Unlock()
			if progressEnabled {
				elapsed := min(time.Since(waitStart).Seconds(), totalSec)
				gateway.ReportProgress(ctx, gateway.ProgressUpdate{
					Progress: elapsed,
					Total:    &totalSec,
					Message:  fmt.Sprintf("job_control %s %s: %s", action, id, status),
				})
			}
			return view, nil
		}
		m.mu.Unlock()
		if progressEnabled && time.Since(lastProgress) >= progressInterval {
			lastProgress = time.Now()
			elapsed := min(time.Since(waitStart).Seconds(), totalSec)
			gateway.ReportProgress(ctx, gateway.ProgressUpdate{
				Progress: elapsed,
				Total:    &totalSec,
				Message:  fmt.Sprintf("job_control %s %s: %s (%.1fs)", action, id, status, elapsed),
			})
		}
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
		if mode, _ := args["mode"].(string); strings.EqualFold(strings.TrimSpace(mode), "progress") {
			return m.progress(ctx, owner, args)
		}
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
