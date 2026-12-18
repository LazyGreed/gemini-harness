package quarantine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

type canonicalFile struct {
	Path string `json:"path"`
	Hash string `json:"hash"`
}

type canonicalPayload struct {
	Kind        ContractKind    `json:"kind"`
	Key         string          `json:"key"`
	Source      string          `json:"source"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	SchemaJSON  string          `json:"schema_json"`
	Content     string          `json:"content"`
	Files       []canonicalFile `json:"files"`
}

// CanonicalHash computes a deterministic SHA-256 hex digest ("sha256:...") for snap.
// It canonicalizes SchemaJSON (sorted keys, compact encoding) when non-empty,
// sorts Files keys deterministically, and normalizes CRLF line endings to LF.
func CanonicalHash(snap ContractSnapshot) (string, error) {
	if !snap.Kind.Valid() {
		return "", fmt.Errorf("%w: %q", ErrInvalidKind, snap.Kind)
	}
	if strings.TrimSpace(snap.Key) == "" {
		return "", ErrInvalidKey
	}

	canonSchema, err := canonicalizeJSON(snap.SchemaJSON, false)
	if err != nil {
		return "", err
	}

	files := make([]canonicalFile, 0, len(snap.Files))
	if len(snap.Files) > 0 {
		keys := make([]string, 0, len(snap.Files))
		for k := range snap.Files {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			files = append(files, canonicalFile{
				Path: normalizeLineEndings(k),
				Hash: normalizeLineEndings(snap.Files[k]),
			})
		}
	}

	payload := canonicalPayload{
		Kind:        snap.Kind,
		Key:         normalizeLineEndings(snap.Key),
		Source:      normalizeLineEndings(snap.Source),
		Name:        normalizeLineEndings(snap.Name),
		Description: normalizeLineEndings(snap.Description),
		SchemaJSON:  canonSchema,
		Content:     normalizeLineEndings(snap.Content),
		Files:       files,
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", fmt.Errorf("quarantine: encode canonical payload: %w", err)
	}

	data := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func normalizeLineEndings(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func canonicalizeJSON(raw string, pretty bool) (string, error) {
	trimmed := strings.TrimSpace(normalizeLineEndings(raw))
	if trimmed == "" {
		return "", nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidSchemaJSON, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return "", fmt.Errorf("%w: trailing JSON value", ErrInvalidSchemaJSON)
		}
		return "", fmt.Errorf("%w: trailing data: %w", ErrInvalidSchemaJSON, err)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if pretty {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(val); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidSchemaJSON, err)
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
