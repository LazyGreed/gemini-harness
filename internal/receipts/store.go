package receipts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// LogStore persists ground-truth raw execution logs and receipt records atomically
// inside a confined directory.
type LogStore struct {
	root string
}

// NewLogStore creates a LogStore rooted at dir, creating the directory if needed.
func NewLogStore(dir string) (*LogStore, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: log store directory is required", safefs.ErrInvalidPath)
	}
	clean := filepath.Clean(trimmed)
	if err := os.MkdirAll(clean, 0o700); err != nil {
		return nil, fmt.Errorf("create receipt log store directory: %w", err)
	}
	return &LogStore{root: clean}, nil
}

// WriteRawLog writes raw execution output atomically and returns the relative log reference.
func (s *LogStore) WriteRawLog(receiptID string, content []byte) (string, error) {
	rel, err := sanitizeReceiptFileName(receiptID, ".log")
	if err != nil {
		return "", err
	}
	target, err := safefs.ResolveRelative(s.root, rel)
	if err != nil {
		return "", fmt.Errorf("resolve raw log path: %w", err)
	}
	if err := safefs.WriteFileAtomic(target, content, 0o600); err != nil {
		return "", fmt.Errorf("write raw log atomically: %w", err)
	}
	return rel, nil
}

// ReadRawLog reads a previously stored raw log by its relative reference.
func (s *LogStore) ReadRawLog(ref string) ([]byte, error) {
	target, err := safefs.ResolveRelative(s.root, ref)
	if err != nil {
		return nil, fmt.Errorf("resolve raw log reference: %w", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return nil, fmt.Errorf("read raw log %q: %w", ref, err)
	}
	return data, nil
}

// WriteReceipt persists a validated ExecutionReceipt as JSON atomically.
func (s *LogStore) WriteReceipt(rec ExecutionReceipt) (string, error) {
	if err := rec.Validate(); err != nil {
		return "", fmt.Errorf("validate receipt before save: %w", err)
	}
	rel, err := sanitizeReceiptFileName(rec.ID, ".json")
	if err != nil {
		return "", err
	}
	target, err := safefs.ResolveRelative(s.root, rel)
	if err != nil {
		return "", fmt.Errorf("resolve receipt path: %w", err)
	}
	encoded, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal receipt %q: %w", rec.ID, err)
	}
	if err := safefs.WriteFileAtomic(target, encoded, 0o600); err != nil {
		return "", fmt.Errorf("write receipt atomically: %w", err)
	}
	return rel, nil
}

// ReadReceipt loads and validates a stored ExecutionReceipt by its relative reference.
func (s *LogStore) ReadReceipt(ref string) (ExecutionReceipt, error) {
	target, err := safefs.ResolveRelative(s.root, ref)
	if err != nil {
		return ExecutionReceipt{}, fmt.Errorf("resolve receipt reference: %w", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return ExecutionReceipt{}, fmt.Errorf("read receipt %q: %w", ref, err)
	}
	var rec ExecutionReceipt
	if err := json.Unmarshal(data, &rec); err != nil {
		return ExecutionReceipt{}, fmt.Errorf("decode receipt %q: %w", ref, err)
	}
	if err := rec.Validate(); err != nil {
		return ExecutionReceipt{}, fmt.Errorf("invalid stored receipt %q: %w", ref, err)
	}
	return rec, nil
}

func sanitizeReceiptFileName(id, ext string) (string, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return "", fmt.Errorf("%w: receipt id is required", ErrInvalidReceipt)
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := b.String()
	if name == "" {
		return "", fmt.Errorf("%w: receipt id has no valid characters", ErrInvalidReceipt)
	}
	sum := sha256.Sum256([]byte(trimmed))
	return name + "_" + hex.EncodeToString(sum[:6]) + ext, nil
}
