package ops

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"
)

// ShutdownGrace is the grace period between SIGTERM and SIGKILL when stopping supervised processes.
// The application allows up to 10 seconds to drain HTTP requests after desktop startup unwinds.
const ShutdownGrace = 15 * time.Second

const (
	tunnelReadinessTimeout = 20 * time.Second
	readyMessage           = "ready\n"
)

// Service describes one child process managed by Supervise.
type Service struct {
	Name            string
	Cmd             *exec.Cmd
	Hint            string
	BeforeStart     func()
	ReadyWithin     time.Duration
	MustStayRunning bool
}

type exitNotice struct {
	child *Service
	err   error
}

// Supervise starts services in order, enforces readiness probes, and shuts down
// all process groups cleanly when any service exits or a signal arrives.
func Supervise(signals <-chan os.Signal, services ...Service) (int, error) {
	exits := make(chan exitNotice, len(services))
	var started []*Service
	var exited exitNotice
	var interrupted os.Signal
	var startErr error
start:
	for i := range services {
		select {
		case exited = <-exits:
			break start
		case interrupted = <-signals:
			break start
		default:
		}
		child := &services[i]
		pipe, err := child.start()
		if err != nil {
			startErr = child.failure("could not start", err)
			break
		}
		started = append(started, child)
		pid := child.Cmd.Process.Pid
		go func() {
			_, err := waitChildExit(pid, 0)
			exits <- exitNotice{child, err}
		}()
		if pipe == nil {
			continue
		}

		select {
		case exited = <-exits:
			startErr = child.failure("exited before confirming readiness", exited.err)
		case interrupted = <-signals:
		case err := <-readiness(pipe, child.ReadyWithin):
			if err != nil {
				startErr = child.failure("could not confirm readiness", err)
			} else if exited, err := waitChildExit(pid, syscall.WNOHANG); exited || err != nil {
				// The exit notification can lag behind the ready message.
				startErr = child.failure("did not remain running after reporting readiness", err)
			}
		}
		_ = pipe.Close()
		if startErr != nil || interrupted != nil {
			break
		}
	}
	if exited.child == nil && interrupted == nil && startErr == nil {
		select {
		case exited = <-exits:
		case interrupted = <-signals:
		}
	}

	observed := 0
	if exited.child != nil {
		observed = 1
	}
	stopChildren(started, exits, observed, signals)
	var exitErr error
	for _, child := range started {
		err := child.Cmd.Wait()
		if child == exited.child {
			exitErr = err
		}
	}

	if startErr != nil {
		return 1, startErr
	}
	if interrupted != nil {
		return signalResult(interrupted)
	}
	if exited.err != nil {
		return 1, exited.child.failure("could not observe exit", exited.err)
	}
	if exitErr != nil {
		code := 1
		var failure *exec.ExitError
		if errors.As(exitErr, &failure) {
			status := failure.Sys().(syscall.WaitStatus)
			if status.Signaled() {
				code = 128 + int(status.Signal())
			} else {
				code = status.ExitStatus()
			}
		}
		return code, exited.child.failure("failed", exitErr)
	}
	if exited.child.MustStayRunning {
		return 1, exited.child.failure("exited while the harness was running", nil)
	}
	return 0, nil
}

func (child Service) start() (*os.File, error) {
	if child.BeforeStart != nil {
		child.BeforeStart()
	}
	child.Cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if child.ReadyWithin == 0 {
		return nil, child.Cmd.Start()
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer writer.Close()
	// The write end is unique to this launch. ExtraFiles assigns it descriptor 3.
	child.Cmd.ExtraFiles = []*os.File{writer}
	child.Cmd.Args = append(child.Cmd.Args, "--ready-fd=3")
	if err := child.Cmd.Start(); err != nil {
		_ = reader.Close()
		return nil, err
	}
	return reader, nil
}

func readiness(pipe *os.File, timeout time.Duration) <-chan error {
	result := make(chan error, 1)
	go func() {
		if err := pipe.SetReadDeadline(time.Now().Add(timeout)); err != nil {
			result <- err
			return
		}
		var message [len(readyMessage)]byte
		_, err := io.ReadFull(pipe, message[:])
		switch {
		case errors.Is(err, os.ErrDeadlineExceeded):
			err = fmt.Errorf("no readiness message within %s", timeout)
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			err = errors.New("the application closed its readiness pipe before confirming startup")
		case err == nil && string(message[:]) != readyMessage:
			err = errors.New("invalid readiness message from the application")
		}
		result <- err
	}()
	return result
}

func waitChildExit(pid int, options int) (bool, error) {
	// Leave the leader unreaped until after group signaling so its process ID
	// is never reused between exit notification and shutdown.
	const waitForPID = 1 // Linux waitid P_PID selector.
	var info struct {    // Linux siginfo_t is 128 bytes. WNOHANG leaves signo zero if the child is running.
		signo int32
		_     int32
		_     [15]uint64
	}
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, waitForPID, uintptr(pid), uintptr(unsafe.Pointer(&info)), uintptr(options|syscall.WEXITED|syscall.WNOWAIT), 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return false, errno
		}
		return info.signo != 0, nil
	}
}

func stopChildren(children []*Service, exits <-chan exitNotice, observed int, signals <-chan os.Signal) {
	if len(children) == 0 {
		return
	}
	for _, child := range children {
		_ = syscall.Kill(-child.Cmd.Process.Pid, syscall.SIGTERM)
	}
	timer := time.NewTimer(ShutdownGrace)
	defer timer.Stop()
wait:
	for observed < len(children) {
		select {
		case <-exits:
			observed++
		case <-timer.C:
			break wait
		case <-signals:
			break wait
		}
	}
	// A process group can still contain descendants after its leader exits.
	for _, child := range children {
		_ = syscall.Kill(-child.Cmd.Process.Pid, syscall.SIGKILL)
	}
}

func (child Service) failure(message string, err error) error {
	if err != nil {
		message += ": " + err.Error()
	}
	if child.Hint != "" {
		message += " (" + child.Hint + ")"
	}
	return fmt.Errorf("%s %s", child.Name, message)
}

func pendingSignal(signals <-chan os.Signal) os.Signal {
	select {
	case sig := <-signals:
		return sig
	default:
		return nil
	}
}

func signalResult(sig os.Signal) (int, error) {
	return 128 + int(sig.(syscall.Signal)), nil
}
