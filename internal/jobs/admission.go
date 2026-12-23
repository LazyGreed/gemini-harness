//go:build linux

package jobs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
)

const (
	// AdmissionGuardFile marks an open job manager session for crash detection.
	AdmissionGuardFile = "admission.open"
	// EmergencyStopFile persists an operator emergency stop across restarts.
	EmergencyStopFile = "emergency.stop"
	// EpochFile persists the monotonic control epoch across restarts, stops, and recoveries.
	EpochFile = "admission.epoch"
)

func (s *Store) readEpoch() (uint64, error) {
	data, err := s.read(EpochFile, 64)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return 0, nil
	}
	epoch, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid admission epoch %q: %w", text, err)
	}
	return epoch, nil
}

func (s *Store) writeEpoch(epoch uint64) error {
	payload := []byte(strconv.FormatUint(epoch, 10) + "\n")
	tmp, err := NewID()
	if err != nil {
		return err
	}
	tmp += ".epoch.tmp"
	file, err := s.file(tmp, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL)
	if err != nil {
		return err
	}
	defer syscall.Unlinkat(int(s.dir.Fd()), tmp)
	n, err := file.Write(payload)
	if err == nil && n != len(payload) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := syscall.Renameat(int(s.dir.Fd()), tmp, int(s.dir.Fd()), EpochFile); err != nil {
		return err
	}
	return s.syncDir()
}

func (s *Store) hasMarker(name string) (bool, error) {
	file, err := s.file(name, syscall.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, file.Close()
}

func (s *Store) setMarker(name string) error {
	file, err := s.file(name, syscall.O_RDONLY|syscall.O_CREAT)
	if err != nil {
		return err
	}
	if err = errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	return s.syncDir()
}

func (s *Store) clearMarker(name string) error {
	if err := syscall.Unlinkat(int(s.dir.Fd()), name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.syncDir()
}

func (m *Manager) restoreAdmission() error {
	guard, err := m.store.hasMarker(AdmissionGuardFile)
	if err != nil {
		return fmt.Errorf("read admission guard: %w", err)
	}
	stopped, err := m.store.hasMarker(EmergencyStopFile)
	if err != nil {
		return fmt.Errorf("read emergency stop: %w", err)
	}
	// Establish the guard before admission. A crash or an I/O error while
	// recording emergency stop then leaves a durable reason to deny admission.
	if err := m.store.setMarker(AdmissionGuardFile); err != nil {
		return fmt.Errorf("persist admission guard: %w", err)
	}
	prevEpoch, err := m.store.readEpoch()
	if err != nil {
		return fmt.Errorf("read admission epoch: %w", err)
	}
	m.epoch = prevEpoch + 1
	if err := m.store.writeEpoch(m.epoch); err != nil {
		return fmt.Errorf("persist admission epoch: %w", err)
	}
	m.unclean, m.stopped, m.stopDurable = guard && !stopped, stopped, stopped
	return nil
}

func (m *Manager) enforceStop() error {
	if !m.stopDurable {
		if err := m.store.setMarker(EmergencyStopFile); err != nil {
			return fmt.Errorf("persist emergency stop: %w", err)
		}
		m.stopDurable = true
	}
	var errs []error
	for _, j := range m.order {
		if j.active() && j.Signal != int(syscall.SIGKILL) {
			if err := m.requestStop(j, syscall.SIGKILL, "emergency", 0); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", j.ID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// Stop latches admission closed across restarts, cancels queued jobs and
// requests termination. A live job remains active until its exit is observed.
func (m *Manager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("job manager is closed")
	}
	m.stopped = true
	next := m.epoch + 1
	epochErr := m.store.writeEpoch(next)
	if epochErr == nil {
		m.epoch = next
	}
	m.stopErr = errors.Join(epochErr, m.enforceStop())
	m.notify()
	return m.stopErr
}

// ResetStop reopens admission after an operator has inspected a stopped or
// interrupted manager. An emergency stop must be durable and all its active
// jobs must have settled first. This method is reserved for local operators.
func (m *Manager) ResetStop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("job manager is closed")
	}
	if !m.stopped && !m.unclean {
		return nil
	}
	if m.stopped {
		if !m.stopDurable || m.stopErr != nil {
			return errors.New("emergency stop must succeed before reset")
		}
		for _, j := range m.order {
			if j.active() {
				return fmt.Errorf("job %s is still active", j.ID)
			}
		}
	}
	if err := m.store.clearMarker(EmergencyStopFile); err != nil {
		// Unlink may have succeeded before sync failed. Preserve the admission
		// guard on Close so restart still requires operator recovery.
		m.unclean, m.stopDurable = true, false
		return fmt.Errorf("clear emergency stop: %w", err)
	}
	next := m.epoch + 1
	if err := m.store.writeEpoch(next); err != nil {
		m.unclean, m.stopDurable = true, false
		return fmt.Errorf("persist admission epoch: %w", err)
	}
	m.epoch = next
	m.stopped, m.stopDurable, m.unclean = false, false, false
	m.notify()
	return nil
}

// CheckIdle checks every job, including restored jobs, regardless of owner.
// The caller must prevent new job admission until the idle workspace is released.
func (m *Manager) CheckIdle() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("workspace job tracking is closed; restart the harness before retrying")
	}
	if m.stopErr != nil {
		return errors.New("workspace job tracking has an unresolved emergency stop error; a local operator must inspect jobs and recover via the local Control Center dashboard")
	}
	if m.saveErr != nil {
		return errors.New("workspace job tracking has a persistence error; a local operator must inspect job state and recover via the local Control Center dashboard")
	}
	if m.unclean {
		return errors.New("workspace job tracking is paused after an unclean shutdown; a local operator must inspect jobs and recover via the local Control Center dashboard")
	}
	for _, j := range m.order {
		if j.active() {
			return errors.New("workspace has queued or active jobs; retry when they finish")
		}
	}
	return nil
}

func (m *Manager) admission() map[string]any {
	var stopError, persistenceError string
	if m.stopErr != nil {
		stopError = m.stopErr.Error()
	}
	if m.saveErr != nil {
		persistenceError = m.saveErr.Error()
	}
	return map[string]any{
		"accepting": !m.stopped && !m.unclean, "emergency_stop": m.stopped,
		"emergency_stop_durable": m.stopDurable, "unclean_shutdown": m.unclean,
		"unclean_auto_recovered": m.uncleanAutoRecovered, "epoch": m.epoch,
		"error": stopError, "persistence_error": persistenceError,
	}
}

func (m *Manager) admissionView(owner string) map[string]any {
	if owner == "" {
		return m.admission()
	}
	return map[string]any{
		"accepting":               !m.stopped && !m.unclean,
		"emergency_stop":          m.stopped,
		"emergency_stop_durable":  m.stopDurable,
		"unclean_shutdown":        m.unclean,
		"unclean_auto_recovered":  m.uncleanAutoRecovered,
		"epoch":                   m.epoch,
		"has_stop_error":          m.stopErr != nil,
		"has_persistence_error":   m.saveErr != nil,
		"local_recovery_required": m.stopped || m.unclean || m.stopErr != nil || m.saveErr != nil,
	}
}
