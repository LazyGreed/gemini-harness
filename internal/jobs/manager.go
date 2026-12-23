//go:build linux

// Package jobs manages detached sandbox jobs and their private on-disk state.
package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/telemetry"
)

// Builder constructs a command from trusted workspace policy. Production
// builders must return Bubblewrap (optionally via a trusted resource wrapper)
// with a private PID namespace and without --die-with-parent for detached jobs.
// The supplied command is a shell program containing the startup handshake.
// The builder must preserve its stdin and mask .harness in the sandbox.
type Builder func(context.Context, map[string]any) (*exec.Cmd, error)

// Options sets service-side admission and the trusted telemetry executable.
// Zero limits select the defaults. GPU and network access default to off.
type Options struct {
	MaxRunning          int
	MaxQueued           int
	MaxGPU              int
	AllowGPU            bool
	AllowNetwork        bool
	NvidiaSMI           string
	DisableGPUTelemetry bool
	// ManageNetwork applies AllowNetwork to every new and restored queued job.
	ManageNetwork bool
	// AutoResumeUnclean clears an unclean-shutdown pause on startup once all
	// restored records are reconciled and zero active jobs remain (never clears emergency.stop).
	AutoResumeUnclean bool
	// AuthorizeTask checks a remote principal’s access to the supplied task ID.
	AuthorizeTask func(ctx context.Context, owner, taskID string) error
	// ReleaseCommandFiles releases builder-owned files after Start or abandonment.
	// The command has its original ExtraFiles when this callback runs.
	ReleaseCommandFiles func(*exec.Cmd)
}

// JobStatus identifies the lifecycle state of a background job.
type JobStatus string

const (
	StatusQueued      JobStatus = "queued"
	StatusStarting    JobStatus = "starting"
	StatusRunning     JobStatus = "running"
	StatusCompleted   JobStatus = "completed"
	StatusFailed      JobStatus = "failed"
	StatusKilled      JobStatus = "killed"
	StatusCanceled    JobStatus = "canceled"
	StatusInterrupted JobStatus = "interrupted"
	StatusTimedOut    JobStatus = "timed_out"

	pollEvery = 100 * time.Millisecond
)

// Record is the durable JSON representation of a job persisted in the workspace store.
type Record struct {
	Version          int             `json:"version"`
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	Command          string          `json:"command"`
	CWD              string          `json:"cwd"`
	Owner            string          `json:"owner,omitempty"`
	TaskID           string          `json:"task_id,omitempty"`
	EnvProfile       string          `json:"env_profile,omitempty"`
	AllowGPU         bool            `json:"allow_gpu,omitempty"`
	AllowNetwork     bool            `json:"allow_network,omitempty"`
	TimeoutSec       int             `json:"timeout_sec,omitempty"`
	MetricRegex      string          `json:"metric_regex,omitempty"`
	ArtifactPaths    []string        `json:"artifact_paths,omitempty"`
	CheckpointPaths  []string        `json:"checkpoint_paths,omitempty"`
	Priority         int             `json:"priority,omitempty"`
	ProjectID        string          `json:"project_id,omitempty"`
	DedupeKey        string          `json:"dedupe_key,omitempty"`
	ArtifactIndex    []PathIndex     `json:"artifact_index,omitempty"`
	CheckpointIndex  []PathIndex     `json:"checkpoint_index,omitempty"`
	LatestMetrics    map[string]any  `json:"latest_metrics,omitempty"`
	MetricsUpdatedAt *time.Time      `json:"metrics_updated_at,omitempty"`
	Status           JobStatus       `json:"status"`
	Error            string          `json:"error,omitempty"`
	BootID           string          `json:"boot_id,omitempty"`
	Leader           ProcessIdentity `json:"leader"`
	Target           ProcessIdentity `json:"target"`
	Sandbox          bool            `json:"sandbox,omitempty"`
	ExitCode         *int            `json:"exit_code,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	StartedAt        *time.Time      `json:"started_at,omitempty"`
	FinishedAt       *time.Time      `json:"finished_at,omitempty"`
	Deadline         time.Time       `json:"deadline,omitempty"`
	StopReason       string          `json:"stop_reason,omitempty"`
	KillAfter        time.Time       `json:"kill_after,omitempty"`
	LaunchPhase      LaunchPhase     `json:"launch_phase,omitempty"`
	ObservedExitCode *int            `json:"observed_exit_code,omitempty"`
	PendingSignal    int             `json:"pending_signal,omitempty"`
	Signal           int             `json:"signal,omitempty"`
	BirthEpoch       uint64          `json:"birth_epoch,omitempty"`
}

type entry struct {
	Record
	wait       *waitState
	refreshErr error
}

type waitState struct {
	done chan struct{}
	code *int
	err  error
}

func startWait(cmd *exec.Cmd, cancel context.CancelFunc) *waitState {
	wait := &waitState{done: make(chan struct{})}
	go func() {
		defer cancel()
		wait.err = cmd.Wait()
		if state := cmd.ProcessState; state != nil {
			code := state.ExitCode()
			if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				code = -int(status.Signal())
			}
			wait.code = &code
		}
		close(wait.done)
	}()
	return wait
}

// NewID generates a random job identifier prefixed with "job-".
func NewID() (string, error) {
	var value [12]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return "job-" + hex.EncodeToString(value[:]), nil
}

// ValidID reports whether id matches the canonical lowercase job identifier format.
func ValidID(id string) bool {
	if len(id) != 28 || !strings.HasPrefix(id, "job-") {
		return false
	}
	_, err := hex.DecodeString(id[4:])
	return err == nil && id == strings.ToLower(id)
}

func (r *Record) active() bool {
	return r.Status == StatusQueued || r.Status == StatusStarting || r.Status == StatusRunning
}

func (r *Record) monitoring() bool {
	return r.Status == StatusRunning || r.Status == StatusStarting && r.LaunchPhase == PhaseReleasePending
}

func (r *Record) validStatus() bool {
	return r.active() || r.Status == StatusCompleted || r.Status == StatusFailed || r.Status == StatusKilled || r.Status == StatusCanceled || r.Status == StatusInterrupted || r.Status == StatusTimedOut
}

func terminal(r *Record, status JobStatus, code *int, message string) {
	now := time.Now().UTC()
	r.Status, r.ExitCode, r.Error, r.FinishedAt = status, code, message, &now
}

func (r *Record) view() map[string]any {
	out := map[string]any{
		"id":            r.ID,
		"job_id":        r.ID,
		"name":          r.Name,
		"command":       r.Command,
		"cwd":           r.CWD,
		"status":        string(r.Status),
		"queued":        r.Status == StatusQueued,
		"started":       r.StartedAt != nil,
		"completed":     !r.active(),
		"allow_gpu":     r.AllowGPU,
		"allow_network": r.AllowNetwork,
		"created_at":    r.CreatedAt,
	}
	if !r.active() {
		out["ok"] = r.Status == StatusCompleted && (r.ExitCode == nil || *r.ExitCode == 0)
	}
	if r.PendingSignal != 0 {
		out["pending_signal"] = r.PendingSignal
	}
	if r.Signal != 0 {
		out["delivered_signal"] = r.Signal
	}
	if r.BirthEpoch != 0 {
		out["birth_epoch"] = r.BirthEpoch
	}
	if r.Owner != "" {
		out["owner"] = r.Owner
	}
	if r.TaskID != "" {
		out["task_id"] = r.TaskID
	}
	if r.EnvProfile != "" {
		out["env_profile"] = r.EnvProfile
	}
	if r.ProjectID != "" {
		out["project_id"] = r.ProjectID
	}
	if r.DedupeKey != "" {
		out["dedupe_key"] = r.DedupeKey
	}
	if r.Priority != 0 {
		out["priority"] = r.Priority
	}
	if r.Leader.PID != 0 {
		out["pid"] = r.Leader.PID
		out["pgid"] = r.Leader.Group
	}
	if r.ExitCode != nil {
		out["exit_code"] = *r.ExitCode
	}
	if r.Error != "" {
		out["error"] = r.Error
	}
	if r.TimeoutSec != 0 {
		out["timeout_sec"] = r.TimeoutSec
	}
	if r.MetricRegex != "" {
		out["metric_regex"] = r.MetricRegex
	}
	if len(r.ArtifactPaths) > 0 {
		out["artifact_paths"] = append([]string{}, r.ArtifactPaths...)
	}
	if len(r.CheckpointPaths) > 0 {
		out["checkpoint_paths"] = append([]string{}, r.CheckpointPaths...)
	}
	if len(r.ArtifactIndex) > 0 {
		out["artifacts"] = pathIndexViews(r.ArtifactIndex)
	}
	if len(r.CheckpointIndex) > 0 {
		out["checkpoints"] = pathIndexViews(r.CheckpointIndex)
	}
	if len(r.LatestMetrics) > 0 {
		out["latest_metrics"] = cloneMetrics(r.LatestMetrics)
	}
	if r.StartedAt != nil {
		out["started_at"] = *r.StartedAt
	}
	if r.FinishedAt != nil {
		out["finished_at"] = *r.FinishedAt
		out["completed_at"] = *r.FinishedAt
	}
	if r.StopReason != "" {
		out["stop_reason"] = r.StopReason
	}
	if r.LaunchPhase != "" {
		out["launch_phase"] = string(r.LaunchPhase)
	}
	if r.ObservedExitCode != nil {
		out["observed_exit_code"] = *r.ObservedExitCode
	}
	return out
}

func (r *Record) listView(now time.Time, includeCommand bool) map[string]any {
	out := map[string]any{
		"id":         r.ID,
		"job_id":     r.ID,
		"status":     string(r.Status),
		"created_at": r.CreatedAt.UTC().Format(time.RFC3339),
	}
	if r.Name != "" {
		out["name"] = r.Name
	}
	if includeCommand {
		out["command"] = truncateListCommand(r.Command, maxListCommandChars)
	}
	if r.CWD != "" && r.CWD != "." {
		out["cwd"] = r.CWD
	}
	if r.AllowGPU {
		out["allow_gpu"] = true
	}
	if r.AllowNetwork {
		out["allow_network"] = true
	}
	if r.Owner != "" {
		out["owner"] = r.Owner
	}
	if r.TaskID != "" {
		out["task_id"] = r.TaskID
	}
	if r.ProjectID != "" {
		out["project_id"] = r.ProjectID
	}
	if r.DedupeKey != "" {
		out["dedupe_key"] = r.DedupeKey
	}
	if r.Priority != 0 {
		out["priority"] = r.Priority
	}
	if r.active() && r.Leader.PID != 0 {
		out["pid"] = r.Leader.PID
	}
	if r.StartedAt != nil {
		out["elapsed_sec"] = elapsedSec(*r, now)
	}
	if r.ExitCode != nil {
		out["exit_code"] = *r.ExitCode
	}
	if r.Error != "" {
		out["error"] = r.Error
	}
	if r.StopReason != "" {
		out["stop_reason"] = r.StopReason
	}
	if len(r.ArtifactIndex) > 0 {
		out["artifacts"] = pathIndexViews(r.ArtifactIndex)
	}
	if len(r.CheckpointIndex) > 0 {
		out["checkpoints"] = pathIndexViews(r.CheckpointIndex)
	}
	if len(r.LatestMetrics) > 0 {
		out["latest_metrics"] = cloneMetrics(r.LatestMetrics)
	}
	return out
}

// Manager owns admission and monitoring for one workspace. Its private store
// is locked exclusively until Close. Every state transition is journaled.
type Manager struct {
	root      string
	store     *Store
	build     Builder
	options   Options
	bootID    string
	telemetry *telemetry.Collector
	ctx       context.Context
	cancel    context.CancelFunc
	wake      chan struct{}
	done      chan struct{}
	gpuSlot   chan struct{}

	mu                   sync.Mutex
	hostMode             func() bool
	closed               bool
	stopped              bool
	stopDurable          bool
	unclean              bool
	uncleanAutoRecovered bool
	epoch                uint64
	jobs                 map[string]*entry
	order                []*entry
	stopErr              error
	saveErr              error

	launches  sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

// New creates a Manager for root using default Options.
func New(root string, build Builder) (*Manager, error) {
	return NewWithOptions(root, build, Options{})
}

// NewWithOptions creates a Manager for root configured with options.
func NewWithOptions(root string, build Builder, options Options) (*Manager, error) {
	if root == "" || build == nil {
		return nil, errors.New("workspace root and sandbox builder are required")
	}
	if options.MaxRunning < 0 || options.MaxQueued < 0 || options.MaxGPU < 0 {
		return nil, errors.New("job limits must be nonnegative")
	}
	if options.MaxRunning == 0 {
		options.MaxRunning = 4
	}
	if options.MaxQueued == 0 {
		options.MaxQueued = 32
	}
	if options.MaxGPU == 0 {
		options.MaxGPU = 1
	}
	if options.NvidiaSMI == "" {
		options.NvidiaSMI = "/usr/bin/nvidia-smi"
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, fmt.Errorf("read Linux boot identity: %w", err)
	}
	probe, err := openPidfd(os.Getpid())
	if err != nil {
		return nil, fmt.Errorf("job control requires Linux pidfd support: %w", err)
	}
	err = signalPidfd(probe, 0, 0)
	_ = syscall.Close(probe)
	if err != nil {
		return nil, fmt.Errorf("job control requires pidfd signals: %w", err)
	}
	s, err := OpenStore(root)
	if err != nil {
		return nil, err
	}
	records, err := s.load()
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	sort.Slice(records, func(i, j int) bool { return records[i].CreatedAt.Before(records[j].CreatedAt) })
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		root:      root,
		store:     s,
		build:     build,
		options:   options,
		bootID:    strings.TrimSpace(string(boot)),
		telemetry: telemetry.NewCollector(telemetry.Options{NvidiaSMI: options.NvidiaSMI, DisableGPU: options.DisableGPUTelemetry}),
		ctx:       ctx,
		cancel:    cancel,
		wake:      make(chan struct{}, 1),
		done:      make(chan struct{}),
		gpuSlot:   make(chan struct{}, 1),
		jobs:      make(map[string]*entry),
	}
	if err := m.restoreAdmission(); err != nil {
		cancel()
		_ = s.Close()
		return nil, err
	}
	for _, r := range records {
		j := &entry{Record: *r}
		m.jobs[j.ID], m.order = j, append(m.order, j)
		if j.Status == StatusStarting && !j.monitoring() {
			terminal(&j.Record, StatusInterrupted, nil, "daemon exited before confirming launch")
			err = s.Save(&j.Record)
		} else if j.monitoring() {
			_, err = m.refresh(j, time.Now().UTC())
		} else if j.Status == StatusQueued {
			dirty := false
			if !m.stopped && !m.unclean && j.BirthEpoch != m.epoch {
				j.BirthEpoch = m.epoch
				dirty = true
			}
			if options.ManageNetwork && j.AllowNetwork != options.AllowNetwork {
				j.AllowNetwork = options.AllowNetwork
				dirty = true
			}
			if dirty {
				err = s.Save(&j.Record)
			}
		}
		if err != nil {
			cancel()
			_ = s.Close()
			return nil, err
		}
	}
	if options.AutoResumeUnclean && m.unclean && !m.stopped && m.saveErr == nil {
		if activeCount, _ := m.activeSummary(""); activeCount == 0 {
			m.unclean = false
			m.uncleanAutoRecovered = true
		}
	}
	go m.loop()
	m.notify()
	return m, nil
}

// UncleanAutoRecovered reports whether startup automatically cleared an unclean-shutdown pause.
func (m *Manager) UncleanAutoRecovered() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.uncleanAutoRecovered
}

// Epoch returns the manager's current monotonic control epoch.
func (m *Manager) Epoch() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.epoch
}

// BootID returns the Linux kernel boot ID observed when the manager opened.
func (m *Manager) BootID() string {
	return m.bootID
}

// SetHostMode configures whether job cwd resolution allows outside-workspace host paths.
// When unset, host mode defaults to true to match the native Linux runtime policy.
func (m *Manager) SetHostMode(fn func() bool) {
	m.mu.Lock()
	m.hostMode = fn
	m.mu.Unlock()
}

func (m *Manager) isHostMode() bool {
	m.mu.Lock()
	fn := m.hostMode
	m.mu.Unlock()
	if fn == nil {
		return true
	}
	return fn()
}

// SetSyncDirHook overrides store directory sync (pass nil to restore default sync).
func (m *Manager) SetSyncDirHook(fn func(next func() error) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fn == nil {
		m.store.syncDir = m.store.baseSync
		return
	}
	base := m.store.baseSync
	m.store.syncDir = func() error {
		return fn(base)
	}
}

func (m *Manager) persist(j *entry, next Record) error {
	if err := m.store.Save(&next); err != nil {
		if m.saveErr == nil {
			m.saveErr = err
		}
		return err
	}
	j.Record = next
	return nil
}

// SetPolicy updates the live job admission policy for network and GPU access.
func (m *Manager) SetPolicy(allowNetwork, allowGPU bool) {
	m.mu.Lock()
	m.options.AllowNetwork = allowNetwork
	m.options.AllowGPU = allowGPU
	if m.options.ManageNetwork {
		for _, j := range m.order {
			if j.Status == StatusQueued && j.AllowNetwork != allowNetwork {
				next := j.Record
				next.AllowNetwork = allowNetwork
				if err := m.persist(j, next); err != nil {
					j.refreshErr = err
				}
			}
		}
	}
	m.mu.Unlock()
	m.notify()
}

func (m *Manager) policy() (allowNetwork, allowGPU, manageNetwork bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.options.AllowNetwork, m.options.AllowGPU, m.options.ManageNetwork
}

func (m *Manager) notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) find(owner, id string) (*entry, error) {
	if m.closed {
		return nil, errors.New("job manager is closed")
	}
	job := m.jobs[id]
	if job == nil || !job.visibleTo(owner) {
		return nil, fmt.Errorf("unknown job_id %q", id)
	}
	return job, nil
}

func (m *Manager) findProject(owner, id, project string) (*entry, error) {
	job, err := m.find(owner, id)
	if err != nil {
		return nil, err
	}
	if project != "" && job.ProjectID != project {
		return nil, fmt.Errorf("unknown job_id %q", id)
	}
	return job, nil
}

// IsJobActive reports whether jobID exists and is still queued, starting, or running.
func (m *Manager) IsJobActive(jobID string) bool {
	if jobID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	j := m.jobs[jobID]
	if j == nil {
		return false
	}
	if j.monitoring() {
		if _, err := m.refresh(j, time.Now().UTC()); err != nil {
			j.refreshErr = err
		} else {
			j.refreshErr = nil
		}
	}
	return j.active()
}

func (m *Manager) loop() {
	defer close(m.done)
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		case <-m.wake:
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return
		}
		job := m.schedule()
		m.mu.Unlock()
		if job != nil {
			m.launches.Add(1)
			go func() {
				defer m.launches.Done()
				m.launch(job)
				m.notify()
			}()
			m.notify()
		}
	}
}

func (m *Manager) schedule() *entry {
	now := time.Now().UTC()
	if m.stopped {
		m.stopErr = m.enforceStop()
	}
	var cpuActive, gpuActive int
	for _, j := range m.order {
		if j.monitoring() {
			if _, err := m.refresh(j, now); err != nil {
				j.refreshErr = err
			} else {
				j.refreshErr = nil
			}
		}
		if j.Status == StatusRunning || j.Status == StatusStarting {
			if j.AllowGPU {
				gpuActive++
			} else {
				cpuActive++
			}
		}
	}
	if m.stopped || m.unclean {
		return nil
	}
	var candidate *entry
	for _, j := range m.order {
		if j.Status != StatusQueued {
			continue
		}
		next := j.Record
		if (j.AllowGPU && !m.options.AllowGPU) || (j.AllowNetwork && !m.options.AllowNetwork) {
			terminal(&next, StatusFailed, nil, "job permissions disabled by current configuration")
			if err := m.persist(j, next); err != nil {
				j.refreshErr = err
			}
			continue
		}
		if j.AllowGPU {
			if gpuActive >= m.options.MaxGPU {
				continue
			}
		} else if cpuActive >= m.options.MaxRunning {
			continue
		}
		// Higher priority wins within a lane. m.order is chronological, so a
		// strict comparison keeps the oldest job first among equal priorities.
		if candidate == nil || j.Priority > candidate.Priority {
			candidate = j
		}
	}
	if candidate == nil {
		return nil
	}
	next := candidate.Record
	next.Status, next.LaunchPhase = StatusStarting, PhasePreparing
	if err := m.persist(candidate, next); err != nil {
		candidate.refreshErr = err
		return nil
	}
	return candidate
}

func (m *Manager) laneLimit(allowGPU bool) int {
	if allowGPU {
		return m.options.MaxGPU
	}
	return m.options.MaxRunning
}

func (m *Manager) blockingJobID(owner string, target *Record) string {
	if target.Status != StatusQueued {
		return ""
	}
	limit := m.laneLimit(target.AllowGPU)
	active := 0
	var blocker string
	for _, j := range m.order {
		if j.ID == target.ID || j.AllowGPU != target.AllowGPU {
			continue
		}
		if j.Status == StatusRunning || j.Status == StatusStarting {
			active++
			if blocker == "" && j.visibleTo(owner) {
				blocker = j.ID
			}
		}
	}
	if active < limit {
		return ""
	}
	return blocker
}

func (m *Manager) activeSummary(owner string) (int, string) {
	activeCount := 0
	var visibleIDs []string
	for _, j := range m.order {
		if j.active() {
			activeCount++
			if j.visibleTo(owner) && len(visibleIDs) < 5 {
				visibleIDs = append(visibleIDs, j.ID)
			}
		}
	}
	if activeCount == 0 {
		return 0, "no active jobs remain"
	}
	if len(visibleIDs) == 0 {
		return activeCount, fmt.Sprintf("%d active job(s)", activeCount)
	}
	suffix := ""
	if activeCount > len(visibleIDs) {
		suffix = ", ..."
	}
	return activeCount, fmt.Sprintf("%d active job(s): %s%s", activeCount, strings.Join(visibleIDs, ", "), suffix)
}

func (m *Manager) admissionDeniedError(owner string) error {
	if m.closed {
		return errors.New("job manager is closed")
	}
	_, summary := m.activeSummary(owner)
	if m.stopped {
		if owner != "" {
			return fmt.Errorf("job manager is paused due to emergency stop (%s); a local operator must inspect jobs and recover via the local Control Center dashboard", summary)
		}
		return fmt.Errorf("job manager is paused due to emergency stop (%s); inspect jobs and recover with job_control(action=\"resume_admission\") or the local Control Center dashboard", summary)
	}
	if m.unclean {
		if owner != "" {
			return fmt.Errorf("job manager is paused after an unclean shutdown (%s); a local operator must inspect jobs and recover via the local Control Center dashboard", summary)
		}
		return fmt.Errorf("job manager is paused after an unclean shutdown (%s); inspect jobs and recover with job_control(action=\"resume_admission\") or the local Control Center dashboard", summary)
	}
	return errors.New("job manager is not accepting jobs")
}

func (m *Manager) start(ctx context.Context, owner string, args map[string]any) (any, error) {
	r, err := m.startRequest(args)
	if err != nil {
		return nil, err
	}
	cancelActive, err := boolArg(args, "cancel_active")
	if err != nil {
		return nil, err
	}
	r.Owner = owner
	if err := m.authorizeAssociation(ctx, r); err != nil {
		return nil, err
	}
	r.ID, err = NewID()
	if err != nil {
		return nil, err
	}
	if r.Name == "" {
		r.Name = r.ID
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.stopped || m.unclean {
		return nil, m.admissionDeniedError(owner)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.DedupeKey != "" {
		now := time.Now().UTC()
		for _, j := range m.order {
			if j.Owner != owner || j.ProjectID != r.ProjectID || j.DedupeKey != r.DedupeKey {
				continue
			}
			if j.monitoring() {
				if _, err := m.refresh(j, now); err != nil {
					j.refreshErr = err
					return nil, err
				}
				j.refreshErr = nil
			}
			if !j.active() {
				continue
			}
			view := j.view()
			view["deduplicated"] = true
			if blocker := m.blockingJobID(owner, &j.Record); blocker != "" {
				view["blocked_by"] = blocker
			}
			return view, nil
		}
	}
	active, pending := 0, 0
	for _, j := range m.order {
		switch j.Status {
		case StatusQueued:
			pending++
		case StatusStarting, StatusRunning:
			active++
		}
	}
	if pending >= m.options.MaxQueued {
		return nil, fmt.Errorf("queue_full: job queue is full (active=%d, queued=%d, max_queued=%d); wait for active jobs or retry later", active, pending, m.options.MaxQueued)
	}
	for _, path := range append(append([]string{}, r.ArtifactPaths...), r.CheckpointPaths...) {
		if _, err := m.store.artifact(path); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	var laneJobs []*entry
	for _, j := range m.order {
		if j.AllowGPU != r.AllowGPU {
			continue
		}
		if j.monitoring() {
			if _, err := m.refresh(j, now); err != nil {
				j.refreshErr = err
				return nil, err
			}
			j.refreshErr = nil
		}
		if j.Status == StatusRunning || j.Status == StatusStarting {
			laneJobs = append(laneJobs, j)
		}
	}
	if cancelActive && len(laneJobs) >= m.laneLimit(r.AllowGPU) {
		var cancelErrs []error
		for _, j := range laneJobs {
			if !j.visibleTo(owner) {
				continue
			}
			if err := m.requestStop(j, syscall.SIGTERM, "cancel_active", 5*time.Second); err != nil {
				cancelErrs = append(cancelErrs, fmt.Errorf("%s: %w", j.ID, err))
			}
		}
		if err := errors.Join(cancelErrs...); err != nil {
			return nil, err
		}
	}
	r.CreatedAt = time.Now().UTC()
	r.BirthEpoch = m.epoch
	j := &entry{}
	if err := m.persist(j, *r); err != nil {
		return nil, err
	}
	m.jobs[r.ID], m.order = j, append(m.order, j)
	m.notify()
	view := j.view()
	if blocker := m.blockingJobID(owner, &j.Record); blocker != "" {
		view["blocked_by"] = blocker
	}
	return view, nil
}

// Close stops scheduling and monitoring. Active sandbox jobs and queued jobs
// survive; the next manager adopts them. A launch without startup confirmation
// is aborted. Close leaves successfully released payloads untouched.
func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		m.cancel()
		m.mu.Unlock()
		<-m.done
		m.launches.Wait()
		var guardErr error
		if !m.unclean && (!m.stopped || m.stopDurable) && m.saveErr == nil {
			guardErr = m.store.clearMarker(AdmissionGuardFile)
		}
		m.closeErr = errors.Join(m.saveErr, m.stopErr, guardErr, m.store.Close())
	})
	return m.closeErr
}
