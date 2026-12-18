package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/quarantine"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	maxSkillHashFileBytes  = 1 << 20 // 1 MiB per sibling reference file
	maxSkillHashTotalBytes = 8 << 20 // 8 MiB total sibling asset bytes per skill
)

// ErrSkillQuarantined indicates a discovered skill is pending approval or has
// mutated since its approved contract baseline and cannot be loaded until
// reviewed and approved via the host CLI.
var ErrSkillQuarantined = errors.New("skill quarantined")

// SkillQuarantinedError is returned when a skill's contract pin is in a
// quarantined state (pending or changed) and cannot be loaded.
type SkillQuarantinedError struct {
	Key          string
	Name         string
	State        quarantine.ApprovalState
	Source       string
	ApprovedHash string
	CurrentHash  string
}

func (e *SkillQuarantinedError) Error() string {
	return fmt.Sprintf(
		"%s: skill %q is %s (run `gemini-harness quarantine diff --kind skill --key %s` to inspect and `gemini-harness quarantine approve --kind skill --key %s` to approve)",
		ErrSkillQuarantined.Error(), e.Key, e.State, e.Key, e.Key,
	)
}

func (e *SkillQuarantinedError) Unwrap() error {
	return ErrSkillQuarantined
}

func newSkillQuarantinedError(pin quarantine.ContractPin) error {
	return &SkillQuarantinedError{
		Key:          pin.Key,
		Name:         pin.CurrentSnapshot.Name,
		State:        pin.State,
		Source:       pin.Source,
		ApprovedHash: pin.ApprovedHash,
		CurrentHash:  pin.CurrentHash,
	}
}

func hashFileNoFollowInRoot(root *os.Root, rel string, maxBytes int64) (string, int64, error) {
	cleaned := filepath.Clean(rel)
	if cleaned == "" || cleaned == "." || !filepath.IsLocal(cleaned) {
		return "", 0, fmt.Errorf("invalid relative path: %q", rel)
	}
	if err := noSymlinksInRoot(root, cleaned); err != nil {
		return "", 0, err
	}
	rootDir, err := root.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", 0, err
	}
	defer rootDir.Close()

	parentDir := rootDir
	if dirRel := filepath.Dir(cleaned); dirRel != "." {
		subDir, err := safefs.OpenDirUnder(rootDir, dirRel, false, 0)
		if err != nil {
			return "", 0, err
		}
		defer subDir.Close()
		parentDir = subDir
	}

	f, err := safefs.OpenAtNoFollow(parentDir, filepath.Base(cleaned), syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !fi.Mode().IsRegular() {
		return "", 0, fmt.Errorf("expected regular file: %s", rel)
	}
	if fi.Size() > maxBytes {
		return "", 0, fmt.Errorf("skill file exceeds %d bytes: %s", maxBytes, rel)
	}

	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", 0, fmt.Errorf("hash skill file %s: %w", rel, err)
	}
	if n > maxBytes {
		return "", 0, fmt.Errorf("skill file exceeds %d bytes: %s", maxBytes, rel)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func buildSkillSnapshotInRoot(root *os.Root, baseDir, key, source string) (quarantine.ContractSnapshot, error) {
	skillMDRel := "SKILL.md"
	if baseDir != "" && baseDir != "." {
		skillMDRel = filepath.Join(baseDir, "SKILL.md")
	}
	raw, err := readFileInExternalRoot(root, skillMDRel)
	if err != nil {
		return quarantine.ContractSnapshot{}, fmt.Errorf("read skill contract %s: %w", skillMDRel, err)
	}
	if !utf8.Valid(raw) {
		return quarantine.ContractSnapshot{}, fmt.Errorf("expected UTF-8 text: %s", skillMDRel)
	}
	meta, err := parseFrontmatter(raw, skillMDRel)
	if err != nil {
		return quarantine.ContractSnapshot{}, fmt.Errorf("parse skill frontmatter %s: %w", skillMDRel, err)
	}

	snapKey := strings.TrimSpace(key)
	if snapKey == "" {
		snapKey = strings.TrimSpace(meta.Name)
	}
	if snapKey == "" {
		return quarantine.ContractSnapshot{}, fmt.Errorf("%w: skill key is required", quarantine.ErrInvalidKey)
	}

	displayName := strings.TrimSpace(meta.Name)
	if displayName == "" {
		displayName = snapKey
	}

	walkBase := "."
	if baseDir != "" && baseDir != "." {
		walkBase = baseDir
	}
	files, err := skillFilesInRoot(root, walkBase)
	if err != nil {
		return quarantine.ContractSnapshot{}, fmt.Errorf("list skill files %s: %w", walkBase, err)
	}

	var refHashes map[string]string
	remaining := int64(maxSkillHashTotalBytes)
	for _, rel := range files {
		if rel == "SKILL.md" {
			continue
		}
		target := filepath.FromSlash(rel)
		if walkBase != "." {
			target = filepath.Join(walkBase, target)
		}
		limit := min(int64(maxSkillHashFileBytes), remaining)
		digest, n, hashErr := hashFileNoFollowInRoot(root, target, limit)
		if hashErr != nil {
			return quarantine.ContractSnapshot{}, fmt.Errorf("hash skill reference %s: %w", rel, hashErr)
		}
		remaining -= n
		if refHashes == nil {
			refHashes = make(map[string]string, len(files))
		}
		refHashes[rel] = digest
	}

	normSource := ""
	if trimmed := strings.TrimSpace(source); trimmed != "" {
		normSource = filepath.ToSlash(filepath.Clean(trimmed))
	}

	return quarantine.ContractSnapshot{
		Kind:        quarantine.KindSkill,
		Key:         snapKey,
		Source:      normSource,
		Name:        displayName,
		Description: meta.Description,
		Content:     string(raw),
		Files:       refHashes,
	}, nil
}

// BuildSkillSnapshot builds a deterministic RFC-0010 ContractSnapshot for the
// skill directory at skillDir, capturing SKILL.md and SHA-256 digests of all
// bounded, non-symlink sibling files inside the skill directory.
func BuildSkillSnapshot(skillDir, key, source string) (quarantine.ContractSnapshot, error) {
	cleaned := filepath.Clean(skillDir)
	if cleaned == "" || cleaned == "." {
		return quarantine.ContractSnapshot{}, fmt.Errorf("invalid skill directory %q", skillDir)
	}
	resolvedDir, err := resolveExternalSkillDir(cleaned)
	if err != nil {
		return quarantine.ContractSnapshot{}, err
	}
	rootFS, err := safefs.OpenRoot(resolvedDir)
	if err != nil {
		return quarantine.ContractSnapshot{}, fmt.Errorf("open skill directory %s: %w", skillDir, err)
	}
	defer rootFS.Close()

	effectiveKey := strings.TrimSpace(key)
	if effectiveKey == "" {
		effectiveKey = filepath.Base(cleaned)
	}
	effectiveSource := strings.TrimSpace(source)
	if effectiveSource == "" {
		effectiveSource = cleaned
	}
	return buildSkillSnapshotInRoot(rootFS, ".", effectiveKey, effectiveSource)
}

// EvaluateSkillContract builds the skill's deterministic contract snapshot and
// evaluates it against store, returning the resulting ContractPin.
func EvaluateSkillContract(store *quarantine.Store, skillDir, key, source string) (quarantine.ContractPin, error) {
	if store == nil {
		return quarantine.ContractPin{}, errors.New("quarantine store is required")
	}
	snap, err := BuildSkillSnapshot(skillDir, key, source)
	if err != nil {
		return quarantine.ContractPin{}, err
	}
	return store.Evaluate(snap)
}

// CheckSkillContract evaluates the skill at skillDir against store and returns
// a *SkillQuarantinedError (wrapping ErrSkillQuarantined) if the skill is
// pending or changed.
func CheckSkillContract(store *quarantine.Store, skillDir, key, source string) (quarantine.ContractPin, error) {
	pin, err := EvaluateSkillContract(store, skillDir, key, source)
	if err != nil {
		return quarantine.ContractPin{}, err
	}
	if pin.State.IsQuarantined() {
		return pin, newSkillQuarantinedError(pin)
	}
	return pin, nil
}

// EvaluateSkills evaluates a slice of discovered SkillSummary entries against
// store, annotating each summary's QuarantineState and partitioning them into
// approved skills and quarantined ContractPins. Relative skill paths are
// resolved against workspaceRoot when provided.
func EvaluateSkills(store *quarantine.Store, workspaceRoot string, skills []SkillSummary) (approved []SkillSummary, quarantined []quarantine.ContractPin, err error) {
	if store == nil {
		return nil, nil, errors.New("quarantine store is required")
	}
	approved = make([]SkillSummary, 0, len(skills))
	for _, skill := range skills {
		skillDir := filepath.Dir(skill.Path)
		diskDir := skillDir
		if !filepath.IsAbs(skillDir) && strings.TrimSpace(workspaceRoot) != "" {
			diskDir = filepath.Join(workspaceRoot, skillDir)
		}
		key := strings.TrimSpace(skill.DirName)
		if key == "" {
			key = strings.TrimSpace(skill.Name)
		}
		pin, evalErr := EvaluateSkillContract(store, diskDir, key, skillDir)
		if evalErr != nil {
			return nil, nil, fmt.Errorf("evaluate skill %q: %w", key, evalErr)
		}
		skill.QuarantineState = pin.State
		if pin.State.IsQuarantined() {
			quarantined = append(quarantined, pin)
		} else {
			approved = append(approved, skill)
		}
	}
	return approved, quarantined, nil
}

func checkSkillContractInRoot(store *quarantine.Store, root *os.Root, baseDir, key, source string) error {
	if store == nil {
		return nil
	}
	snap, err := buildSkillSnapshotInRoot(root, baseDir, key, source)
	if err != nil {
		return err
	}
	pin, err := store.Evaluate(snap)
	if err != nil {
		return err
	}
	if pin.State.IsQuarantined() {
		return newSkillQuarantinedError(pin)
	}
	return nil
}

func (ws workspaceService) evaluateSkillSummary(item SkillSummary) (quarantine.ContractPin, error) {
	dir := filepath.Dir(item.Path)
	key := item.DirName
	if key == "" {
		key = item.Name
	}
	if !filepath.IsAbs(dir) && filepath.IsLocal(dir) {
		snap, err := buildSkillSnapshotInRoot(ws.m.store.files, dir, key, dir)
		if err != nil {
			return quarantine.ContractPin{}, err
		}
		return ws.m.quarantine.Evaluate(snap)
	}
	return EvaluateSkillContract(ws.m.quarantine, dir, key, dir)
}
