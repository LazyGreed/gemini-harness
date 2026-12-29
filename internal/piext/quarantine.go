package piext

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/quarantine"
)

// ErrContractQuarantined reports that a Pi extension tool or command is
// quarantined because its contract is unapproved (pending) or mutated since
// approval (changed).
var ErrContractQuarantined = errors.New("piext: contract is quarantined")

type quarantinedEntry struct {
	kind    quarantine.ContractKind
	key     string
	extName string
	state   quarantine.ApprovalState
	evalErr error
}

func (q quarantinedEntry) error() error {
	if q.evalErr != nil {
		return fmt.Errorf(
			"%w: %s %q failed quarantine evaluation (%w); inspect with `gemini-harness quarantine diff %s %s` and approve with `gemini-harness quarantine approve %s %s`",
			ErrContractQuarantined, q.kind, q.key, q.evalErr, q.kind, q.key, q.kind, q.key,
		)
	}
	return fmt.Errorf(
		"%w: %s %q is %s; inspect with `gemini-harness quarantine diff %s %s` and approve with `gemini-harness quarantine approve %s %s`",
		ErrContractQuarantined, q.kind, q.key, q.state, q.kind, q.key, q.kind, q.key,
	)
}

// ContractKey returns the deterministic quarantine key for a Pi extension tool
// or command ("<extension>:<name>", or "<name>" when extension is empty).
func ContractKey(extension, name string) string {
	ext := strings.TrimSpace(extension)
	n := strings.TrimSpace(name)
	if ext == "" {
		return n
	}
	return ext + ":" + n
}

// SetQuarantineStore configures an in-process shared quarantine store used to
// pin and verify discovered Pi tool and command contracts during Reload.
// Passing nil disables quarantine enforcement to preserve legacy behavior.
//
// When a store is attached directly via SetQuarantineStore, Reload evaluates
// against that shared *quarantine.Store instance in memory. Callers that need
// Reload to pick up out-of-process CLI approvals (`gemini-harness quarantine
// approve`) from disk should use SetQuarantineStorePath instead.
func (m *Manager) SetQuarantineStore(store *quarantine.Store) {
	m.mu.Lock()
	m.quarantineStore = store
	m.quarantinePath = ""
	m.quarantinePolicy = ""
	m.mu.Unlock()
}

// SetQuarantineStorePath opens a disk-backed quarantine store at path and
// configures Reload to re-open the store from disk on every reload so that
// external host CLI approvals (`gemini-harness quarantine approve`) take effect
// live without restarting the manager.
func (m *Manager) SetQuarantineStorePath(path string, policy quarantine.FirstSeenPolicy) error {
	store, err := quarantine.OpenStore(path, policy)
	if err != nil {
		return fmt.Errorf("piext: open quarantine store: %w", err)
	}
	m.mu.Lock()
	m.quarantineStore = store
	m.quarantinePath = path
	m.quarantinePolicy = policy
	m.mu.Unlock()
	return nil
}

// QuarantineStore returns the currently configured quarantine store, or nil if
// quarantine enforcement is not configured.
func (m *Manager) QuarantineStore() *quarantine.Store {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.quarantineStore
}

// QuarantinedContracts returns all currently quarantined (pending or changed)
// Pi tool and command contract pins from the configured store, or nil if no
// quarantine store is configured.
func (m *Manager) QuarantinedContracts() []quarantine.ContractPin {
	store := m.QuarantineStore()
	if store == nil {
		return nil
	}
	all := store.List("", true)
	out := make([]quarantine.ContractPin, 0, len(all))
	for _, pin := range all {
		if pin.Kind == quarantine.KindPiTool || pin.Kind == quarantine.KindPiCommand {
			out = append(out, pin)
		}
	}
	return out
}

// QuarantineDiff returns the deterministic diff between the approved baseline
// and currently observed contract for a Pi tool or command.
func (m *Manager) QuarantineDiff(kind quarantine.ContractKind, key string) (quarantine.ContractDiff, error) {
	if kind != quarantine.KindPiTool && kind != quarantine.KindPiCommand {
		return quarantine.ContractDiff{}, fmt.Errorf("%w: %q", quarantine.ErrInvalidKind, kind)
	}
	store := m.QuarantineStore()
	if store == nil {
		return quarantine.ContractDiff{}, fmt.Errorf("piext: quarantine store is not configured: %w", quarantine.ErrNotFound)
	}
	return store.Diff(kind, key)
}

func (m *Manager) reloadQuarantineStore() (*quarantine.Store, error) {
	m.mu.RLock()
	store := m.quarantineStore
	path := m.quarantinePath
	policy := m.quarantinePolicy
	m.mu.RUnlock()

	if path == "" {
		return store, nil
	}
	reloaded, err := quarantine.OpenStore(path, policy)
	if err != nil {
		return nil, fmt.Errorf("piext: reload quarantine store: %w", err)
	}
	m.mu.Lock()
	if m.quarantinePath == path && m.quarantinePolicy == policy {
		m.quarantineStore = reloaded
	}
	m.mu.Unlock()
	return reloaded, nil
}

func contractSource(ext DiscoveredExtension) string {
	if s := strings.TrimSpace(ext.Path); s != "" {
		return s
	}
	if s := strings.TrimSpace(ext.Source); s != "" {
		return s
	}
	return strings.TrimSpace(ext.Name)
}

func findPackageDirForExt(ext DiscoveredExtension) string {
	if strings.TrimSpace(ext.PackageName) == "" || strings.TrimSpace(ext.Path) == "" {
		return ""
	}
	dir := filepath.Dir(filepath.Clean(ext.Path))
	for depth := 0; depth < quarantine.MaxExtensionHashDepth; depth++ {
		base := filepath.Base(dir)
		if depth > 0 && (base == ".pi" || base == "packages" || base == "node_modules" || base == "agent") {
			break
		}
		if fi, err := os.Lstat(filepath.Join(dir, "package.json")); err == nil && fi.Mode().IsRegular() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func hashExtensionFiles(ext DiscoveredExtension) (map[string]string, error) {
	entryPath := strings.TrimSpace(ext.Path)
	if entryPath == "" {
		return nil, nil
	}
	if pkgDir := findPackageDirForExt(ext); pkgDir != "" {
		return quarantine.HashExtensionFilesInDir(pkgDir, entryPath)
	}
	return quarantine.HashExtensionFiles(entryPath)
}

func toolContractSnapshot(ext DiscoveredExtension, tool ToolSpec) (quarantine.ContractSnapshot, error) {
	extName := tool.Extension
	if extName == "" {
		extName = ext.Name
	}
	var schemaJSON string
	if tool.InputSchema != nil {
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			return quarantine.ContractSnapshot{}, fmt.Errorf("piext: marshal schema for tool %q: %w", tool.Name, err)
		}
		schemaJSON = string(raw)
	}
	files, err := hashExtensionFiles(ext)
	if err != nil {
		return quarantine.ContractSnapshot{}, fmt.Errorf("piext: hash handler files for tool %q: %w", tool.Name, err)
	}
	return quarantine.ContractSnapshot{
		Kind:        quarantine.KindPiTool,
		Key:         ContractKey(extName, tool.Name),
		Source:      contractSource(ext),
		Name:        tool.Name,
		Description: tool.Description,
		SchemaJSON:  schemaJSON,
		Files:       files,
	}, nil
}

func commandContractSnapshot(ext DiscoveredExtension, cmd CommandSpec) (quarantine.ContractSnapshot, error) {
	extName := cmd.Extension
	if extName == "" {
		extName = ext.Name
	}
	files, err := hashExtensionFiles(ext)
	if err != nil {
		return quarantine.ContractSnapshot{}, fmt.Errorf("piext: hash handler files for command %q: %w", cmd.Name, err)
	}
	return quarantine.ContractSnapshot{
		Kind:        quarantine.KindPiCommand,
		Key:         ContractKey(extName, cmd.Name),
		Source:      contractSource(ext),
		Name:        cmd.Name,
		Description: cmd.Description,
		Files:       files,
	}, nil
}

func evaluateToolContract(store *quarantine.Store, ext DiscoveredExtension, tool ToolSpec) (quarantinedEntry, bool) {
	if store == nil {
		return quarantinedEntry{}, false
	}
	extName := tool.Extension
	if extName == "" {
		extName = ext.Name
	}
	key := ContractKey(extName, tool.Name)
	snap, err := toolContractSnapshot(ext, tool)
	if err != nil {
		return quarantinedEntry{
			kind:    quarantine.KindPiTool,
			key:     key,
			extName: extName,
			state:   quarantine.StateChanged,
			evalErr: err,
		}, true
	}
	pin, err := store.Evaluate(snap)
	if err != nil {
		return quarantinedEntry{
			kind:    quarantine.KindPiTool,
			key:     key,
			extName: extName,
			state:   quarantine.StateChanged,
			evalErr: err,
		}, true
	}
	if pin.State.IsQuarantined() {
		return quarantinedEntry{
			kind:    quarantine.KindPiTool,
			key:     pin.Key,
			extName: extName,
			state:   pin.State,
		}, true
	}
	return quarantinedEntry{}, false
}

func evaluateCommandContract(store *quarantine.Store, ext DiscoveredExtension, cmd CommandSpec) (quarantinedEntry, bool) {
	if store == nil {
		return quarantinedEntry{}, false
	}
	extName := cmd.Extension
	if extName == "" {
		extName = ext.Name
	}
	key := ContractKey(extName, cmd.Name)
	snap, err := commandContractSnapshot(ext, cmd)
	if err != nil {
		return quarantinedEntry{
			kind:    quarantine.KindPiCommand,
			key:     key,
			extName: extName,
			state:   quarantine.StateChanged,
			evalErr: err,
		}, true
	}
	pin, err := store.Evaluate(snap)
	if err != nil {
		return quarantinedEntry{
			kind:    quarantine.KindPiCommand,
			key:     snap.Key,
			extName: extName,
			state:   quarantine.StateChanged,
			evalErr: err,
		}, true
	}
	if pin.State.IsQuarantined() {
		return quarantinedEntry{
			kind:    quarantine.KindPiCommand,
			key:     pin.Key,
			extName: extName,
			state:   pin.State,
		}, true
	}
	return quarantinedEntry{}, false
}
