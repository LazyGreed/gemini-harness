// Package locks provides lightweight, persistent advisory resource leases
// (e.g., "gpu", "git", "build", "port:8091") so concurrent subagents and jobs
// can coordinate access to shared host resources without colliding.
package locks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	defaultTTLSec = 600
	minTTLSec     = 1
	maxTTLSec     = 86400
	maxLeases     = 128
	maxHolderLen  = 128
	maxNoteLen    = 256
)

var validResource = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,63}$`)

// Lease represents an active advisory lock on a named workspace resource.
type Lease struct {
	Resource   string    `json:"resource"`
	Holder     string    `json:"holder"`
	OwnerJobID string    `json:"owner_job_id,omitempty"`
	ProjectID  string    `json:"project_id,omitempty"`
	Note       string    `json:"note,omitempty"`
	TTLSec     int       `json:"ttl_sec"`
	AcquiredAt time.Time `json:"acquired_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// Manager coordinates advisory resource leases for a workspace.
type Manager struct {
	mu        sync.Mutex
	storeFile string
	leases    map[string]Lease
	now       func() time.Time
	logf      func(format string, args ...any)
	jobActive func(jobID string) bool
}

// New initializes a persistent advisory lock manager under <workspaceRoot>/.harness/private/locks.
func New(workspaceRoot string) (*Manager, error) {
	return NewWithClock(workspaceRoot, nil)
}

// NewWithClock initializes a persistent advisory lock manager with an optional clock function.
func NewWithClock(workspaceRoot string, now func() time.Time) (*Manager, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, errors.New("workspace root is required")
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(abs, ".harness", "private", "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create locks directory: %w", err)
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	m := &Manager{
		storeFile: filepath.Join(dir, "leases.json"),
		leases:    make(map[string]Lease),
		now:       now,
		logf:      log.Printf,
	}
	if err := m.load(); err != nil {
		return nil, err
	}
	return m, nil
}

// StorePath returns the path to the persisted leases JSON file.
func (m *Manager) StorePath() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.storeFile
}

// WithLogger overrides the logger used to report persistence errors in non-error-returning paths.
func (m *Manager) WithLogger(logf func(format string, args ...any)) *Manager {
	if m == nil || logf == nil {
		return m
	}
	m.mu.Lock()
	m.logf = logf
	m.mu.Unlock()
	return m
}

// SetJobActiveChecker registers an optional liveness callback so leases bound
// to an owner_job_id are automatically pruned once that job reaches a terminal state.
func (m *Manager) SetJobActiveChecker(fn func(jobID string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobActive = fn
}

// ActiveLeases prunes expired/dead leases and returns a sorted snapshot of live leases.
func (m *Manager) ActiveLeases() []Lease {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.pruneAndSaveLocked(); err != nil {
		if m.logf != nil {
			m.logf("locks: %v", err)
		}
	}
	return m.sortedLocked("")
}

// Call dispatches the resource_lock operation.
func (m *Manager) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name != "resource_lock" {
		return nil, fmt.Errorf("unknown lock tool %q", name)
	}
	action := strings.ToLower(strings.TrimSpace(argutil.Str(args, "action", "status")))
	if action == "" {
		action = "status"
	}
	switch action {
	case "status":
		return m.status(args)
	case "list":
		return m.list(args)
	case "acquire":
		return m.acquire(args)
	case "renew":
		return m.renew(args)
	case "release":
		return m.release(args)
	default:
		return nil, fmt.Errorf("unknown resource_lock action %q", action)
	}
}

func (m *Manager) status(args map[string]any) (any, error) {
	rawRes := strings.TrimSpace(argutil.Str(args, "resource", ""))
	if rawRes == "" {
		return m.list(args)
	}
	res, err := normalizeResource(rawRes)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.pruneAndSaveLocked(); err != nil {
		return nil, err
	}
	lease, locked := m.leases[res]
	out := map[string]any{
		"ok":       true,
		"resource": res,
		"locked":   locked,
	}
	if locked {
		out["lease"] = leaseView(lease, m.now())
	}
	return out, nil
}

func (m *Manager) list(args map[string]any) (any, error) {
	projectID := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.pruneAndSaveLocked(); err != nil {
		return nil, err
	}
	now := m.now()
	leases := m.sortedLocked(projectID)
	views := make([]map[string]any, 0, len(leases))
	for _, l := range leases {
		views = append(views, leaseView(l, now))
	}
	out := map[string]any{
		"ok":    true,
		"locks": views,
		"count": len(views),
	}
	if projectID != "" {
		out["project_id"] = projectID
	}
	return out, nil
}

func (m *Manager) acquire(args map[string]any) (any, error) {
	res, err := normalizeResource(argutil.Str(args, "resource", ""))
	if err != nil {
		return nil, err
	}
	holder, err := normalizeHolder(args)
	if err != nil {
		return nil, err
	}
	ownerJobID := strings.TrimSpace(argutil.Str(args, "owner_job_id", ""))
	if len(ownerJobID) > 64 {
		return nil, errors.New("owner_job_id exceeds 64 bytes")
	}
	projectID := strings.TrimSpace(argutil.Str(args, "project_id", ""))
	if len(projectID) > 128 {
		return nil, errors.New("project_id exceeds 128 bytes")
	}
	note, err := parseNote(args)
	if err != nil {
		return nil, err
	}
	ttl, err := argutil.ParseInt(args, "ttl_sec", defaultTTLSec, minTTLSec, maxTTLSec)
	if err != nil {
		return nil, err
	}
	force := argutil.Bool(args, "force", false)

	m.mu.Lock()
	defer m.mu.Unlock()
	pruned := m.pruneLocked()

	now := m.now()
	existing, exists := m.leases[res]
	if exists && existing.Holder != holder && !force {
		if pruned {
			if err := m.saveLocked(); err != nil {
				return nil, fmt.Errorf("persist pruned leases: %w", err)
			}
		}
		return map[string]any{
			"ok":       false,
			"acquired": false,
			"conflict": true,
			"resource": res,
			"held_by":  leaseView(existing, now),
			"message":  fmt.Sprintf("resource %q is currently held by %q (expires in %ds)", res, existing.Holder, remainingSec(existing, now)),
		}, nil
	}
	if !exists && len(m.leases) >= maxLeases {
		if pruned {
			if err := m.saveLocked(); err != nil {
				return nil, fmt.Errorf("persist pruned leases: %w", err)
			}
		}
		return nil, fmt.Errorf("maximum active resource locks (%d) reached", maxLeases)
	}

	acquiredAt := now
	renewed := false
	if exists && existing.Holder == holder {
		acquiredAt = existing.AcquiredAt
		renewed = true
	}
	lease := Lease{
		Resource:   res,
		Holder:     holder,
		OwnerJobID: ownerJobID,
		ProjectID:  projectID,
		Note:       note,
		TTLSec:     ttl,
		AcquiredAt: acquiredAt,
		UpdatedAt:  now,
		ExpiresAt:  now.Add(time.Duration(ttl) * time.Second),
	}
	prev, hadPrev := m.leases[res]
	m.leases[res] = lease
	if err := m.saveLocked(); err != nil {
		if hadPrev {
			m.leases[res] = prev
		} else {
			delete(m.leases, res)
		}
		return nil, err
	}
	out := map[string]any{
		"ok":       true,
		"acquired": true,
		"renewed":  renewed,
		"lease":    leaseView(lease, now),
	}
	if exists && force && existing.Holder != holder {
		out["replaced_holder"] = existing.Holder
	}
	return out, nil
}

func (m *Manager) renew(args map[string]any) (any, error) {
	res, err := normalizeResource(argutil.Str(args, "resource", ""))
	if err != nil {
		return nil, err
	}
	holder, err := normalizeHolder(args)
	if err != nil {
		return nil, err
	}
	note, err := parseNote(args)
	if err != nil {
		return nil, err
	}
	ttl, err := argutil.ParseInt(args, "ttl_sec", defaultTTLSec, minTTLSec, maxTTLSec)
	if err != nil {
		return nil, err
	}
	force := argutil.Bool(args, "force", false)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.pruneAndSaveLocked(); err != nil {
		return nil, err
	}
	existing, exists := m.leases[res]
	if !exists {
		return map[string]any{
			"ok":       false,
			"renewed":  false,
			"resource": res,
			"message":  fmt.Sprintf("resource %q is not currently locked", res),
		}, nil
	}
	now := m.now()
	if existing.Holder != holder && !force {
		return map[string]any{
			"ok":       false,
			"renewed":  false,
			"conflict": true,
			"resource": res,
			"held_by":  leaseView(existing, now),
			"message":  fmt.Sprintf("resource %q is held by %q, not %q", res, existing.Holder, holder),
		}, nil
	}
	prev := existing
	existing.TTLSec = ttl
	existing.UpdatedAt = now
	existing.ExpiresAt = now.Add(time.Duration(ttl) * time.Second)
	if note != "" {
		existing.Note = note
	}
	m.leases[res] = existing
	if err := m.saveLocked(); err != nil {
		m.leases[res] = prev
		return nil, err
	}
	return map[string]any{
		"ok":      true,
		"renewed": true,
		"lease":   leaseView(existing, now),
	}, nil
}

func (m *Manager) release(args map[string]any) (any, error) {
	res, err := normalizeResource(argutil.Str(args, "resource", ""))
	if err != nil {
		return nil, err
	}
	holder, err := normalizeHolder(args)
	if err != nil {
		return nil, err
	}
	force := argutil.Bool(args, "force", false)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.pruneAndSaveLocked(); err != nil {
		return nil, err
	}
	existing, exists := m.leases[res]
	if !exists {
		return map[string]any{
			"ok":       true,
			"released": false,
			"resource": res,
		}, nil
	}
	now := m.now()
	if existing.Holder != holder && !force {
		return map[string]any{
			"ok":       false,
			"released": false,
			"conflict": true,
			"resource": res,
			"held_by":  leaseView(existing, now),
			"message":  fmt.Sprintf("resource %q is held by %q, not %q (pass force: true to override)", res, existing.Holder, holder),
		}, nil
	}
	delete(m.leases, res)
	if err := m.saveLocked(); err != nil {
		m.leases[res] = existing
		return nil, err
	}
	return map[string]any{
		"ok":       true,
		"released": true,
		"resource": res,
		"previous": leaseView(existing, now),
	}, nil
}

func (m *Manager) pruneAndSaveLocked() error {
	if !m.pruneLocked() {
		return nil
	}
	if err := m.saveLocked(); err != nil {
		return fmt.Errorf("persist pruned leases: %w", err)
	}
	return nil
}

func (m *Manager) pruneLocked() bool {
	now := m.now()
	changed := false
	for k, l := range m.leases {
		if !now.Before(l.ExpiresAt) {
			delete(m.leases, k)
			changed = true
			continue
		}
		if l.OwnerJobID != "" && m.jobActive != nil && !m.jobActive(l.OwnerJobID) {
			delete(m.leases, k)
			changed = true
		}
	}
	return changed
}

func (m *Manager) sortedLocked(projectID string) []Lease {
	out := make([]Lease, 0, len(m.leases))
	for _, l := range m.leases {
		if projectID != "" && l.ProjectID != projectID {
			continue
		}
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Resource < out[j].Resource })
	return out
}

func (m *Manager) load() error {
	data, err := os.ReadFile(m.storeFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read leases: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	var list []Lease
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("parse leases: %w", err)
	}
	for _, l := range list {
		if l.Resource != "" {
			m.leases[l.Resource] = l
		}
	}
	return m.pruneAndSaveLocked()
}

func (m *Manager) saveLocked() error {
	list := m.sortedLocked("")
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return safefs.WriteFileAtomic(m.storeFile, data, 0o600)
}

func normalizeResource(raw string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(raw))
	if r == "" {
		return "", errors.New("resource is required (e.g. \"gpu\", \"git\", \"build\")")
	}
	if !validResource.MatchString(r) {
		return "", fmt.Errorf("invalid resource name %q (use 1-64 chars: a-z, 0-9, ., _, :, /, -)", raw)
	}
	return r, nil
}

func normalizeHolder(args map[string]any) (string, error) {
	holder := strings.TrimSpace(argutil.Str(args, "holder", ""))
	if holder == "" {
		return "default", nil
	}
	if len(holder) > maxHolderLen {
		return "", fmt.Errorf("holder exceeds %d bytes", maxHolderLen)
	}
	return holder, nil
}

func parseNote(args map[string]any) (string, error) {
	note := strings.TrimSpace(argutil.Str(args, "note", ""))
	if len(note) > maxNoteLen {
		return "", fmt.Errorf("note exceeds %d bytes", maxNoteLen)
	}
	return note, nil
}

func remainingSec(l Lease, now time.Time) int {
	rem := int(l.ExpiresAt.Sub(now).Seconds())
	if rem < 0 {
		return 0
	}
	return rem
}

func leaseView(l Lease, now time.Time) map[string]any {
	v := map[string]any{
		"resource":      l.Resource,
		"holder":        l.Holder,
		"ttl_sec":       l.TTLSec,
		"remaining_sec": remainingSec(l, now),
		"acquired_at":   l.AcquiredAt.Format(time.RFC3339),
		"expires_at":    l.ExpiresAt.Format(time.RFC3339),
	}
	if l.OwnerJobID != "" {
		v["owner_job_id"] = l.OwnerJobID
	}
	if l.ProjectID != "" {
		v["project_id"] = l.ProjectID
	}
	if l.Note != "" {
		v["note"] = l.Note
	}
	return v
}
