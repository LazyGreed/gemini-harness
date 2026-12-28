package quarantine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	// MaxExtensionHashFileBytes caps the size of any single hashed Pi handler file.
	MaxExtensionHashFileBytes = 1 << 20
	// MaxExtensionHashTotalBytes caps the total hashed JS/TS bytes per Pi extension.
	MaxExtensionHashTotalBytes = 8 << 20
	// MaxExtensionHashFiles caps the number of hashed JS/TS files per Pi extension.
	MaxExtensionHashFiles = 128
	// MaxExtensionHashDepth caps directory recursion depth when walking handler files.
	MaxExtensionHashDepth   = 4
	maxExtensionScanEntries = 512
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

// HashExtensionFiles hashes the local Pi extension entrypoint at entryPath and,
// when it belongs to a dedicated extension directory (containing package.json
// or an index.{js,mjs,cjs,ts,mts,cts} entrypoint), all bounded regular JS/TS
// handler files within that directory tree.
//
// It uses symlink-safe root-confined opens and never follows symlinks or reads
// non-regular files. Returns (nil, nil) when entryPath is empty.
func HashExtensionFiles(entryPath string) (map[string]string, error) {
	trimmed := strings.TrimSpace(entryPath)
	if trimmed == "" {
		return nil, nil
	}
	if strings.ContainsRune(trimmed, 0) {
		return nil, fmt.Errorf("%w: NUL byte", safefs.ErrInvalidPath)
	}
	cleaned := filepath.Clean(trimmed)
	dir := filepath.Dir(cleaned)
	base := filepath.Base(cleaned)
	if base == "" || base == "." || base == ".." {
		return nil, fmt.Errorf("%w: invalid extension path %q", safefs.ErrInvalidPath, entryPath)
	}

	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("quarantine: resolve extension directory %q: %w", dir, err)
	}
	rootFS, err := safefs.OpenRoot(resolvedDir)
	if err != nil {
		return nil, fmt.Errorf("quarantine: open extension directory %q: %w", dir, err)
	}
	defer rootFS.Close()

	if err := checkRegularEntryNoFollow(rootFS, base); err != nil {
		return nil, err
	}

	if isIndexHandlerFilename(base) || hasRegularFileInRoot(rootFS, "package.json") {
		return walkExtensionFilesInRoot(rootFS, base)
	}

	digest, _, err := hashFileNoFollowInRoot(rootFS, base, MaxExtensionHashFileBytes)
	if err != nil {
		return nil, err
	}
	return map[string]string{filepath.ToSlash(base): digest}, nil
}

// HashExtensionFilesInDir hashes entryPath and all bounded regular JS/TS
// handler files under rootDir, verifying that entryPath resides inside rootDir
// and is not a symlink. Returns (nil, nil) when entryPath is empty.
func HashExtensionFilesInDir(rootDir, entryPath string) (map[string]string, error) {
	trimmedEntry := strings.TrimSpace(entryPath)
	if trimmedEntry == "" {
		return nil, nil
	}
	trimmedRoot := strings.TrimSpace(rootDir)
	if trimmedRoot == "" {
		return HashExtensionFiles(trimmedEntry)
	}
	if strings.ContainsRune(trimmedEntry, 0) || strings.ContainsRune(trimmedRoot, 0) {
		return nil, fmt.Errorf("%w: NUL byte", safefs.ErrInvalidPath)
	}

	cleanedEntry := filepath.Clean(trimmedEntry)
	resolvedRoot, err := filepath.EvalSymlinks(filepath.Clean(trimmedRoot))
	if err != nil {
		return nil, fmt.Errorf("quarantine: resolve extension root %q: %w", rootDir, err)
	}
	resolvedEntryParent, err := filepath.EvalSymlinks(filepath.Dir(cleanedEntry))
	if err != nil {
		return nil, fmt.Errorf("quarantine: resolve extension entrypoint directory %q: %w", cleanedEntry, err)
	}
	entryBase := filepath.Base(cleanedEntry)
	relEntry, err := filepath.Rel(resolvedRoot, filepath.Join(resolvedEntryParent, entryBase))
	if err != nil || !filepath.IsLocal(relEntry) || relEntry == "." {
		return nil, fmt.Errorf("%w: extension entrypoint %q escapes root %q", safefs.ErrPathEscape, entryPath, rootDir)
	}

	rootFS, err := safefs.OpenRoot(resolvedRoot)
	if err != nil {
		return nil, fmt.Errorf("quarantine: open extension root %q: %w", rootDir, err)
	}
	defer rootFS.Close()

	if err := checkRegularEntryNoFollow(rootFS, relEntry); err != nil {
		return nil, err
	}
	return walkExtensionFilesInRoot(rootFS, relEntry)
}

func walkExtensionFilesInRoot(root *os.Root, entryRel string) (map[string]string, error) {
	hashes := make(map[string]string)
	remaining := int64(MaxExtensionHashTotalBytes)
	scanned := 0

	var walk func(rel string, depth int) error
	walk = func(rel string, depth int) error {
		entries, err := readExtensionDirEntries(root, rel, maxExtensionScanEntries-scanned)
		if err != nil {
			return err
		}
		scanned += len(entries)
		for _, e := range entries {
			name := e.Name()
			if shouldSkipExtensionEntry(name) || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			child := name
			if rel != "." {
				child = filepath.Join(rel, name)
			}
			if e.IsDir() {
				if depth < MaxExtensionHashDepth {
					if err := walk(child, depth+1); err != nil {
						return err
					}
				}
				continue
			}
			if !e.Type().IsRegular() || !isHandlerScriptFilename(name) {
				continue
			}
			if len(hashes) >= MaxExtensionHashFiles {
				return fmt.Errorf("quarantine: extension handler file limit (%d) exceeded", MaxExtensionHashFiles)
			}
			limit := min(int64(MaxExtensionHashFileBytes), remaining)
			digest, n, err := hashFileNoFollowInRoot(root, child, limit)
			if err != nil {
				return err
			}
			remaining -= n
			hashes[filepath.ToSlash(child)] = digest
		}
		return nil
	}

	if err := walk(".", 1); err != nil {
		return nil, err
	}

	entrySlash := filepath.ToSlash(filepath.Clean(entryRel))
	if _, seen := hashes[entrySlash]; !seen {
		if len(hashes) >= MaxExtensionHashFiles {
			return nil, fmt.Errorf("quarantine: extension handler file limit (%d) exceeded", MaxExtensionHashFiles)
		}
		limit := min(int64(MaxExtensionHashFileBytes), remaining)
		digest, _, err := hashFileNoFollowInRoot(root, entryRel, limit)
		if err != nil {
			return nil, err
		}
		hashes[entrySlash] = digest
	}
	return hashes, nil
}

func readExtensionDirEntries(root *os.Root, rel string, limit int) ([]os.DirEntry, error) {
	if limit < 0 {
		return nil, fmt.Errorf("quarantine: extension directory entry limit (%d) exceeded", maxExtensionScanEntries)
	}
	if err := noSymlinksInRoot(root, rel); err != nil {
		return nil, err
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("quarantine: open extension directory %q: %w", rel, err)
	}
	defer f.Close()
	items, err := f.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("quarantine: read extension directory %q: %w", rel, err)
	}
	if len(items) > limit {
		return nil, fmt.Errorf("quarantine: extension directory entry limit (%d) exceeded at %q", maxExtensionScanEntries, rel)
	}
	slices.SortFunc(items, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return items, nil
}

func hashFileNoFollowInRoot(root *os.Root, rel string, maxBytes int64) (string, int64, error) {
	cleaned := filepath.Clean(rel)
	if cleaned == "" || cleaned == "." || !filepath.IsLocal(cleaned) {
		return "", 0, fmt.Errorf("%w: invalid relative path %q", safefs.ErrInvalidPath, rel)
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
		return "", 0, fmt.Errorf("quarantine: extension handler is not a regular file: %s", rel)
	}
	if fi.Size() > maxBytes {
		return "", 0, fmt.Errorf("quarantine: extension handler exceeds %d bytes: %s", maxBytes, rel)
	}

	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", 0, fmt.Errorf("quarantine: hash extension handler %s: %w", rel, err)
	}
	if n > maxBytes {
		return "", 0, fmt.Errorf("quarantine: extension handler exceeds %d bytes: %s", maxBytes, rel)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func noSymlinksInRoot(root *os.Root, rel string) error {
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("%w: invalid relative path %q", safefs.ErrInvalidPath, rel)
	}
	if rel == "." {
		return nil
	}
	var prefix string
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		fi, err := root.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("quarantine: symlink is disallowed: %s", prefix)
		}
	}
	return nil
}

func checkRegularEntryNoFollow(root *os.Root, rel string) error {
	if err := noSymlinksInRoot(root, rel); err != nil {
		return err
	}
	fi, err := root.Lstat(rel)
	if err != nil {
		return fmt.Errorf("quarantine: stat extension entrypoint %q: %w", rel, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("quarantine: symlink extension entrypoint is disallowed: %s", rel)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("quarantine: extension entrypoint is not a regular file: %s", rel)
	}
	return nil
}

func hasRegularFileInRoot(root *os.Root, name string) bool {
	fi, err := root.Lstat(name)
	return err == nil && fi.Mode().IsRegular()
}

func shouldSkipExtensionEntry(name string) bool {
	return name == "node_modules" || name == ".git" || name == ".harness" || strings.HasPrefix(name, ".")
}

func isHandlerScriptFilename(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts":
		return true
	default:
		return false
	}
}

func isIndexHandlerFilename(name string) bool {
	lower := strings.ToLower(name)
	switch lower {
	case "index.js", "index.mjs", "index.cjs", "index.ts", "index.mts", "index.cts":
		return true
	default:
		return false
	}
}
