package checkpoint

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/hostpath"
)

// Entry describes one backed-up file in a workspace checkpoint.
type Entry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode"`
	Blob   string `json:"blob"`
}

// Manifest describes a restorable workspace checkpoint.
type Manifest struct {
	ID        string    `json:"checkpoint_id"`
	Label     string    `json:"label,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Files     []Entry   `json:"files"`
}

// Manager stores and restores workspace file snapshots under .harness/private/checkpoints.
type Manager struct {
	root string
	dir  string
	mu   sync.Mutex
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
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	dir := filepath.Join(abs, ".harness", "private", "checkpoints")
	return &Manager{root: abs, dir: dir}, nil
}

// Call dispatches checkpoint_manage tool actions.
func (m *Manager) Call(_ context.Context, name string, args map[string]any) (any, error) {
	if name != "checkpoint_manage" {
		return nil, fmt.Errorf("unknown checkpoint tool %q", name)
	}
	action := strArg(args, "action", "list")
	switch action {
	case "create":
		return m.create(strArg(args, "label", ""), strSliceArg(args, "paths"))
	case "list":
		list, err := m.List()
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "checkpoints": list}, nil
	case "restore":
		return m.restore(strArg(args, "checkpoint_id", ""))
	case "delete":
		return m.delete(strArg(args, "checkpoint_id", ""))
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
			continue
		}
		var mf Manifest
		if json.Unmarshal(raw, &mf) == nil {
			out = append(out, mf)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *Manager) create(label string, paths []string) (any, error) {
	if len(paths) == 0 {
		return nil, errors.New("paths must contain at least one workspace-relative file")
	}
	if len(paths) > 100 {
		return nil, errors.New("checkpoint supports at most 100 files")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	id := newID()
	cpDir := filepath.Join(m.dir, id)
	if err := os.MkdirAll(cpDir, 0o700); err != nil {
		return nil, err
	}

	mf := Manifest{
		ID:        id,
		Label:     strings.TrimSpace(label),
		CreatedAt: time.Now().UTC(),
	}
	for i, rawPath := range paths {
		abs, rel, err := m.resolveFile(rawPath)
		if err != nil {
			_ = os.RemoveAll(cpDir)
			return nil, fmt.Errorf("path %q: %w", rawPath, err)
		}
		f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			_ = os.RemoveAll(cpDir)
			return nil, fmt.Errorf("path %q must be an existing regular file: %w", rel, err)
		}
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			_ = os.RemoveAll(cpDir)
			return nil, fmt.Errorf("path %q must be an existing regular file", rel)
		}
		data, readErr := io.ReadAll(f)
		_ = f.Close()
		if readErr != nil {
			_ = os.RemoveAll(cpDir)
			return nil, readErr
		}
		sum := sha256.Sum256(data)
		blobName := fmt.Sprintf("f_%03d.blob", i)
		if err := os.WriteFile(filepath.Join(cpDir, blobName), data, 0o600); err != nil {
			_ = os.RemoveAll(cpDir)
			return nil, err
		}
		mf.Files = append(mf.Files, Entry{
			Path:   rel,
			SHA256: hex.EncodeToString(sum[:]),
			Size:   int64(len(data)),
			Mode:   uint32(info.Mode().Perm()),
			Blob:   blobName,
		})
	}
	rawMF, err := json.MarshalIndent(mf, "", "  ")
	if err != nil {
		_ = os.RemoveAll(cpDir)
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(cpDir, "manifest.json"), rawMF, 0o600); err != nil {
		_ = os.RemoveAll(cpDir)
		return nil, err
	}
	return map[string]any{"ok": true, "checkpoint": mf}, nil
}

func (m *Manager) restore(id string) (any, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cpDir := filepath.Join(m.dir, id)
	raw, err := os.ReadFile(filepath.Join(cpDir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("checkpoint %q not found", id)
	}
	var mf Manifest
	if err := json.Unmarshal(raw, &mf); err != nil {
		return nil, err
	}
	restored := make([]string, 0, len(mf.Files))
	for _, f := range mf.Files {
		abs, rel, err := m.resolveFile(f.Path)
		if err != nil {
			return nil, err
		}
		blob, err := os.ReadFile(filepath.Join(cpDir, f.Blob))
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, err
		}
		// Re-verify canonical target and Lstat after MkdirAll so no symlink was introduced.
		abs, rel, err = m.resolveFile(rel)
		if err != nil {
			return nil, err
		}
		if linfo, lerr := os.Lstat(abs); lerr == nil {
			if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
				return nil, fmt.Errorf("cannot restore over non-regular or symlink path %q", rel)
			}
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return nil, lerr
		}
		mode := os.FileMode(f.Mode)
		if mode == 0 {
			mode = 0o644
		}
		outFile, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, mode)
		if err != nil {
			return nil, err
		}
		_, wErr := outFile.Write(blob)
		chErr := outFile.Chmod(mode)
		cErr := outFile.Close()
		if wErr != nil {
			return nil, wErr
		}
		if chErr != nil {
			return nil, chErr
		}
		if cErr != nil {
			return nil, cErr
		}
		restored = append(restored, rel)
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
	if strings.TrimSpace(raw) == "" {
		return "", "", errors.New("empty path")
	}
	if filepath.IsAbs(raw) {
		return "", "", errors.New("path must be relative to workspace")
	}
	cleaned := filepath.Clean(raw)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", errors.New("path escapes workspace")
	}
	for _, part := range strings.Split(cleaned, string(filepath.Separator)) {
		if part == ".harness" || part == ".git" {
			return "", "", errors.New("cannot checkpoint protected path")
		}
	}
	// Reject direct symlink targets before resolving symlinks.
	literalAbs := filepath.Join(m.root, cleaned)
	if linfo, err := os.Lstat(literalAbs); err == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return "", "", errors.New("cannot checkpoint or restore symlink")
	}
	canonical, err := hostpath.Resolve(m.root, cleaned, false)
	if err != nil {
		return "", "", err
	}
	canonRel, err := filepath.Rel(m.root, canonical)
	if err != nil || canonRel == ".." || strings.HasPrefix(canonRel, ".."+string(filepath.Separator)) {
		return "", "", errors.New("path escapes workspace")
	}
	for _, part := range strings.Split(canonRel, string(filepath.Separator)) {
		if part == ".harness" || part == ".git" {
			return "", "", errors.New("cannot checkpoint protected path")
		}
	}
	return canonical, canonRel, nil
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

func strArg(args map[string]any, key, def string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return def
}

func strSliceArg(args map[string]any, key string) []string {
	switch v := args[key].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		parts := strings.Split(v, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	default:
		return nil
	}
}
