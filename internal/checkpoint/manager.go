package checkpoint

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const defaultMaxAutoCheckpoints = 20

// Entry describes one backed-up file in a workspace checkpoint.
type Entry struct {
	Path    string `json:"path"`
	Existed bool   `json:"existed"`
	SHA256  string `json:"sha256,omitempty"`
	Size    int64  `json:"size,omitempty"`
	Mode    uint32 `json:"mode,omitempty"`
	Blob    string `json:"blob,omitempty"`
}

// Manifest describes a restorable workspace checkpoint.
type Manifest struct {
	ID        string    `json:"checkpoint_id"`
	Label     string    `json:"label,omitempty"`
	Auto      bool      `json:"auto,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Files     []Entry   `json:"files"`
}

// Checkpoint is a domain alias for Manifest.
type Checkpoint = Manifest

// Manager stores and restores workspace file snapshots under .harness/private/checkpoints.
type Manager struct {
	root          string
	rawRoot       string
	dir           string
	mu            sync.Mutex
	lastCreatedAt time.Time
}

// New creates a checkpoint manager rooted at workspaceRoot.
func New(workspaceRoot string) (*Manager, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, errors.New("workspace root is required")
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	rawRoot := filepath.Clean(abs)
	canonical := rawRoot
	if resolved, err := filepath.EvalSymlinks(rawRoot); err == nil {
		canonical = resolved
	}
	dir := filepath.Join(canonical, ".harness", "private", "checkpoints")
	return &Manager{root: canonical, rawRoot: rawRoot, dir: dir}, nil
}

// Call dispatches checkpoint_manage tool actions.
func (m *Manager) Call(_ context.Context, name string, args map[string]any) (any, error) {
	if name != "checkpoint_manage" {
		return nil, fmt.Errorf("unknown checkpoint tool %q", name)
	}
	action := argutil.Str(args, "action", "list")
	switch action {
	case "create":
		return m.create(argutil.Str(args, "label", ""), parsePathsArg(args))
	case "list":
		list, err := m.List()
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "checkpoints": list}, nil
	case "restore":
		return m.restore(argutil.Str(args, "checkpoint_id", ""))
	case "delete":
		return m.delete(argutil.Str(args, "checkpoint_id", ""))
	default:
		return nil, fmt.Errorf("unsupported checkpoint_manage action %q", action)
	}
}

// List returns checkpoints sorted newest-first.
func (m *Manager) List() ([]Manifest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, err := os.ReadDir(m.dir)
	if errors.Is(err, os.ErrNotExist) {
		return []Manifest{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]Manifest, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(m.dir, e.Name(), "manifest.json"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read checkpoint %s manifest: %w", e.Name(), err)
		}
		var mf Manifest
		if err := json.Unmarshal(raw, &mf); err != nil {
			return nil, fmt.Errorf("corrupt checkpoint %s manifest: %w", e.Name(), err)
		}
		out = append(out, mf)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// Create snapshots the specified workspace-confined file paths (relative or in-workspace absolute)
// into a manual checkpoint. Non-existent target paths are recorded with Existed: false so Restore
// removes newly created files.
func (m *Manager) Create(label string, paths []string) (Checkpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createLocked(label, paths, false)
}

// AutoCheckpoint snapshots paths into an auto-checkpoint and prunes the oldest
// auto-checkpoints beyond maxKeep without deleting manual checkpoints.
func (m *Manager) AutoCheckpoint(label string, paths []string, maxKeep int) (Checkpoint, error) {
	if maxKeep <= 0 {
		maxKeep = defaultMaxAutoCheckpoints
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cp, err := m.createLocked(label, paths, true)
	if err != nil {
		return Checkpoint{}, err
	}
	if err := m.pruneAutoCheckpointsLocked(maxKeep); err != nil {
		return cp, err
	}
	return cp, nil
}

func (m *Manager) create(label string, paths []string) (any, error) {
	mf, err := m.Create(label, paths)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "checkpoint": mf}, nil
}

func (m *Manager) createLocked(label string, paths []string, auto bool) (Checkpoint, error) {
	if len(paths) == 0 {
		return Checkpoint{}, errors.New("paths must contain at least one workspace-confined file")
	}
	if len(paths) > 100 {
		return Checkpoint{}, errors.New("checkpoint supports at most 100 files")
	}

	id := newID()
	cpDir := filepath.Join(m.dir, id)
	if err := os.MkdirAll(cpDir, 0o700); err != nil {
		return Checkpoint{}, err
	}
	cleanupDir := true
	defer func() {
		if cleanupDir {
			_ = os.RemoveAll(cpDir)
		}
	}()

	now := time.Now().UTC()
	if !now.After(m.lastCreatedAt) {
		now = m.lastCreatedAt.Add(time.Nanosecond)
	}
	m.lastCreatedAt = now

	mf := Manifest{
		ID:        id,
		Label:     strings.TrimSpace(label),
		Auto:      auto,
		CreatedAt: now,
	}
	for i, rawPath := range paths {
		abs, rel, err := m.resolveFile(rawPath)
		if err != nil {
			return Checkpoint{}, fmt.Errorf("path %q: %w", rawPath, err)
		}
		info, err := os.Lstat(abs)
		if errors.Is(err, os.ErrNotExist) {
			mf.Files = append(mf.Files, Entry{
				Path:    rel,
				Existed: false,
			})
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			if err != nil {
				return Checkpoint{}, fmt.Errorf("path %q must be a regular file: %w", rel, err)
			}
			return Checkpoint{}, fmt.Errorf("path %q must be a regular file", rel)
		}
		data, err := safefs.ReadFileNoFollow(abs, 0)
		if err != nil {
			return Checkpoint{}, fmt.Errorf("path %q must be a regular file: %w", rel, err)
		}
		sum := sha256.Sum256(data)
		blobName := fmt.Sprintf("f_%03d.blob", i)
		if err := safefs.WriteFileAtomic(filepath.Join(cpDir, blobName), data, 0o600); err != nil {
			return Checkpoint{}, err
		}
		mf.Files = append(mf.Files, Entry{
			Path:    rel,
			Existed: true,
			SHA256:  hex.EncodeToString(sum[:]),
			Size:    int64(len(data)),
			Mode:    uint32(info.Mode().Perm()),
			Blob:    blobName,
		})
	}
	rawMF, err := json.MarshalIndent(mf, "", "  ")
	if err != nil {
		return Checkpoint{}, err
	}
	if err := safefs.WriteFileAtomic(filepath.Join(cpDir, "manifest.json"), rawMF, 0o600); err != nil {
		return Checkpoint{}, err
	}
	cleanupDir = false
	return mf, nil
}

func (m *Manager) pruneAutoCheckpointsLocked(maxKeep int) error {
	entries, err := os.ReadDir(m.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	autos := make([]Manifest, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(m.dir, e.Name(), "manifest.json"))
		if err != nil {
			continue
		}
		var mf Manifest
		if err := json.Unmarshal(raw, &mf); err != nil {
			continue
		}
		if mf.Auto {
			autos = append(autos, mf)
		}
	}
	if len(autos) <= maxKeep {
		return nil
	}
	sort.Slice(autos, func(i, j int) bool {
		if !autos[i].CreatedAt.Equal(autos[j].CreatedAt) {
			return autos[i].CreatedAt.After(autos[j].CreatedAt)
		}
		return autos[i].ID > autos[j].ID
	})
	for _, old := range autos[maxKeep:] {
		if err := os.RemoveAll(filepath.Join(m.dir, old.ID)); err != nil {
			return err
		}
	}
	return nil
}

// Restore reverts all files recorded in checkpoint id, removing files that did not exist
// when the checkpoint was created.
func (m *Manager) Restore(id string) ([]string, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cpDir := filepath.Join(m.dir, id)
	raw, err := os.ReadFile(filepath.Join(cpDir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("checkpoint %q not found: %w", id, err)
	}
	var mf Manifest
	if err := json.Unmarshal(raw, &mf); err != nil {
		return nil, fmt.Errorf("corrupt checkpoint %q manifest: %w", id, err)
	}

	backups := safefs.NewBackupSet()
	rollback := func(cause error) error {
		if rbErr := backups.Restore(); rbErr != nil {
			return errors.Join(cause, fmt.Errorf("rollback failed: %w", rbErr))
		}
		return cause
	}

	restored := make([]string, 0, len(mf.Files))
	for _, f := range mf.Files {
		abs, rel, err := m.resolveFile(f.Path)
		if err != nil {
			return nil, rollback(err)
		}
		// Backwards compatibility: older manifests without Existed always have a Blob.
		existed := f.Existed || f.Blob != ""
		if !existed {
			linfo, lerr := os.Lstat(abs)
			if errors.Is(lerr, os.ErrNotExist) {
				restored = append(restored, rel)
				continue
			}
			if lerr != nil {
				return nil, rollback(lerr)
			}
			if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
				return nil, rollback(fmt.Errorf("cannot remove non-regular or symlink path %q", rel))
			}
			if err := backups.Snapshot(abs); err != nil {
				return nil, rollback(err)
			}
			if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, rollback(err)
			}
			restored = append(restored, rel)
			continue
		}

		if f.Blob == "" || filepath.Base(f.Blob) != f.Blob || !filepath.IsLocal(f.Blob) {
			return nil, rollback(fmt.Errorf("invalid checkpoint blob name %q", f.Blob))
		}
		blob, err := safefs.ReadFileNoFollow(filepath.Join(cpDir, f.Blob), 64<<20)
		if err != nil {
			return nil, rollback(fmt.Errorf("read checkpoint blob %q: %w", f.Blob, err))
		}
		if f.SHA256 != "" {
			sum := sha256.Sum256(blob)
			if hex.EncodeToString(sum[:]) != f.SHA256 {
				return nil, rollback(fmt.Errorf("checkpoint blob %q failed SHA-256 integrity check", f.Blob))
			}
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, rollback(err)
		}
		// Re-verify canonical target and Lstat after MkdirAll so no symlink was introduced.
		abs, rel, err = m.resolveFile(rel)
		if err != nil {
			return nil, rollback(err)
		}
		if linfo, lerr := os.Lstat(abs); lerr == nil {
			if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
				return nil, rollback(fmt.Errorf("cannot restore over non-regular or symlink path %q", rel))
			}
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return nil, rollback(lerr)
		}
		mode := os.FileMode(f.Mode)
		if mode == 0 {
			mode = 0o644
		}
		if err := backups.WriteAtomic(abs, blob, mode); err != nil {
			return nil, rollback(err)
		}
		restored = append(restored, rel)
	}
	return restored, nil
}

func (m *Manager) restore(id string) (any, error) {
	restored, err := m.Restore(id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "checkpoint_id": id, "restored": restored}, nil
}

func (m *Manager) delete(id string) (any, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cpDir := filepath.Join(m.dir, id)
	if _, err := os.Stat(cpDir); err != nil {
		return nil, fmt.Errorf("checkpoint %q not found", id)
	}
	if err := os.RemoveAll(cpDir); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "checkpoint_id": id, "deleted": true}, nil
}

func (m *Manager) resolveFile(raw string) (string, string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", "", fmt.Errorf("%w: NUL byte", safefs.ErrInvalidPath)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", fmt.Errorf("%w: empty path", safefs.ErrInvalidPath)
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		return "", "", workspaceConfinedError(raw)
	}

	relInput := trimmed
	if filepath.IsAbs(trimmed) {
		rel, ok := m.relInWorkspace(trimmed)
		if !ok {
			return "", "", workspaceConfinedError(raw)
		}
		relInput = rel
	}

	cleaned, err := safefs.ValidateRelativePath(relInput, ".wt")
	if err != nil {
		if errors.Is(err, safefs.ErrPathEscape) {
			return "", "", workspaceConfinedError(raw)
		}
		return "", "", err
	}
	// Reject direct symlink targets before resolving symlinks.
	literalAbs := filepath.Join(m.root, cleaned)
	if linfo, err := os.Lstat(literalAbs); err == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return "", "", errors.New("cannot checkpoint or restore symlink")
	}
	canonical, err := safefs.ResolveRelative(m.root, cleaned, ".wt")
	if err != nil {
		if errors.Is(err, safefs.ErrPathEscape) {
			return "", "", workspaceConfinedError(raw)
		}
		return "", "", err
	}
	canonRel, err := filepath.Rel(m.root, canonical)
	if err != nil || !filepath.IsLocal(canonRel) {
		return "", "", workspaceConfinedError(raw)
	}
	return canonical, canonRel, nil
}

func (m *Manager) relInWorkspace(absPath string) (string, bool) {
	clean := filepath.Clean(absPath)
	if rel, err := filepath.Rel(m.root, clean); err == nil && (rel == "." || filepath.IsLocal(rel)) {
		return rel, true
	}
	if m.rawRoot != "" && m.rawRoot != m.root {
		if rel, err := filepath.Rel(m.rawRoot, clean); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return rel, true
		}
	}
	return "", false
}

func workspaceConfinedError(raw string) error {
	return fmt.Errorf("%w: checkpoints are strictly workspace-confined (even in host mode); %q is outside workspace root", safefs.ErrPathEscape, raw)
}

func validateID(id string) error {
	if !strings.HasPrefix(id, "cp_") || len(id) < 8 || strings.ContainsAny(id, `/\..`) {
		return errors.New("invalid checkpoint_id")
	}
	return nil
}

func newID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "cp_" + hex.EncodeToString(b[:])
}

func parsePathsArg(args map[string]any) []string {
	if raw, ok := args["paths"].(string); ok {
		parts := strings.Split(raw, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	raw := argutil.StrSlice(args, "paths")
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}
