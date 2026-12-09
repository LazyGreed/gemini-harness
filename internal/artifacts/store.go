package artifacts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	blobSuffix = ".blob"
	metaSuffix = ".meta.json"
)

// Store persists typed artifacts and their binary payloads under a confined state directory.
type Store struct {
	stateDir string
	root     *os.Root
	mu       sync.RWMutex
}

// NewStore opens or creates a confined artifact store rooted at stateDir.
func NewStore(stateDir string) (*Store, error) {
	if strings.ContainsRune(stateDir, 0) || strings.TrimSpace(stateDir) == "" {
		return nil, fmt.Errorf("%w: state directory is required", ErrInvalidRequest)
	}
	cleanDir := filepath.Clean(stateDir)
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return nil, fmt.Errorf("artifacts: create state dir: %w", err)
	}
	root, err := safefs.OpenRoot(cleanDir)
	if err != nil {
		return nil, fmt.Errorf("artifacts: open root: %w", err)
	}
	return &Store{
		stateDir: cleanDir,
		root:     root,
	}, nil
}

// Close releases the underlying confined directory handle.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil {
		return nil
	}
	err := s.root.Close()
	s.root = nil
	if err != nil {
		return fmt.Errorf("artifacts: close root: %w", err)
	}
	return nil
}

// Put validates req, computes SHA-256/size/MIME metadata, and atomically persists the blob and metadata.
func (s *Store) Put(ctx context.Context, req PutRequest) (Artifact, error) {
	if err := ctx.Err(); err != nil {
		return Artifact{}, fmt.Errorf("artifacts: put canceled: %w", err)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || strings.ContainsRune(name, 0) {
		return Artifact{}, fmt.Errorf("%w: name is required", ErrInvalidRequest)
	}
	if !req.Kind.Valid() {
		return Artifact{}, fmt.Errorf("%w: %q", ErrInvalidKind, req.Kind)
	}

	sum := sha256.Sum256(req.Data)
	digest := hex.EncodeToString(sum[:])

	id := req.ID
	if id == "" {
		var err error
		id, err = generateArtifactID(req.Kind, digest)
		if err != nil {
			return Artifact{}, fmt.Errorf("artifacts: generate id: %w", err)
		}
	} else if err := id.Validate(); err != nil {
		return Artifact{}, err
	}

	mimeType := strings.TrimSpace(req.MIMEType)
	if mimeType == "" {
		mimeType = detectMIMEType(name, req.Data)
	}

	art := Artifact{
		ID:        id,
		Name:      name,
		Kind:      req.Kind,
		MIMEType:  mimeType,
		Size:      int64(len(req.Data)),
		SHA256:    digest,
		Labels:    cloneStringMap(req.Labels),
		SessionID: strings.TrimSpace(req.SessionID),
		CreatedAt: time.Now().UTC(),
	}

	metaJSON, err := json.Marshal(art)
	if err != nil {
		return Artifact{}, fmt.Errorf("artifacts: marshal metadata: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil {
		return Artifact{}, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	blobPath := filepath.Join(s.stateDir, string(id)+blobSuffix)
	metaPath := filepath.Join(s.stateDir, string(id)+metaSuffix)

	if err := safefs.WriteFileAtomic(blobPath, req.Data, 0o600); err != nil {
		return Artifact{}, fmt.Errorf("artifacts: write blob: %w", err)
	}
	if err := safefs.WriteFileAtomic(metaPath, metaJSON, 0o600); err != nil {
		_ = s.root.Remove(string(id) + blobSuffix)
		return Artifact{}, fmt.Errorf("artifacts: write metadata: %w", err)
	}

	return art, nil
}

// Get retrieves metadata for a single artifact by id.
func (s *Store) Get(ctx context.Context, id ArtifactID) (Artifact, error) {
	if err := ctx.Err(); err != nil {
		return Artifact{}, fmt.Errorf("artifacts: get canceled: %w", err)
	}
	if err := id.Validate(); err != nil {
		return Artifact{}, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.root == nil {
		return Artifact{}, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}
	return s.loadMetaLocked(id)
}

// Read returns up to maxBytes of the stored artifact payload (unlimited when maxBytes <= 0).
// The boolean return value is true when the artifact payload exceeded maxBytes and was truncated.
func (s *Store) Read(ctx context.Context, id ArtifactID, maxBytes int64) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("artifacts: read canceled: %w", err)
	}
	if err := id.Validate(); err != nil {
		return nil, false, err
	}
	if maxBytes < 0 {
		return nil, false, fmt.Errorf("%w: max_bytes must be >= 0", ErrInvalidRequest)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.root == nil {
		return nil, false, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	f, err := s.root.Open(string(id) + blobSuffix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, false, fmt.Errorf("artifacts: open blob %s: %w", id, err)
	}
	defer f.Close()

	if maxBytes == 0 {
		data, err := io.ReadAll(f)
		if err != nil {
			return nil, false, fmt.Errorf("artifacts: read blob %s: %w", id, err)
		}
		return data, false, nil
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("artifacts: read blob %s: %w", id, err)
	}
	if int64(len(data)) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}

// List returns artifacts matching filter sorted newest-first (with ArtifactID tie-breaking).
func (s *Store) List(ctx context.Context, filter ListFilter) ([]Artifact, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: list canceled: %w", err)
	}
	if filter.Kind != "" && !filter.Kind.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidKind, filter.Kind)
	}
	if filter.Limit < 0 {
		return nil, fmt.Errorf("%w: limit must be >= 0", ErrInvalidRequest)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.root == nil {
		return nil, fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	dirEntries, err := os.ReadDir(s.stateDir)
	if err != nil {
		return nil, fmt.Errorf("artifacts: read state dir: %w", err)
	}

	out := make([]Artifact, 0, len(dirEntries))
	for _, de := range dirEntries {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("artifacts: list canceled: %w", err)
		}
		if de.IsDir() || !strings.HasSuffix(de.Name(), metaSuffix) {
			continue
		}
		id := ArtifactID(strings.TrimSuffix(de.Name(), metaSuffix))
		if err := id.Validate(); err != nil {
			continue
		}
		art, err := s.loadMetaLocked(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, err
		}
		if !matchesFilter(art, filter) {
			continue
		}
		out = append(out, art)
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})

	if filter.Limit > 0 && len(out) > filter.Limit {
		out = out[:filter.Limit]
	}
	return out, nil
}

// Delete removes both metadata and blob files for id.
func (s *Store) Delete(ctx context.Context, id ArtifactID) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("artifacts: delete canceled: %w", err)
	}
	if err := id.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil {
		return fmt.Errorf("%w: store is closed", ErrInvalidRequest)
	}

	metaErr := s.root.Remove(string(id) + metaSuffix)
	blobErr := s.root.Remove(string(id) + blobSuffix)
	if errors.Is(metaErr, os.ErrNotExist) && errors.Is(blobErr, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if metaErr != nil && !errors.Is(metaErr, os.ErrNotExist) {
		return fmt.Errorf("artifacts: remove metadata %s: %w", id, metaErr)
	}
	if blobErr != nil && !errors.Is(blobErr, os.ErrNotExist) {
		return fmt.Errorf("artifacts: remove blob %s: %w", id, blobErr)
	}
	return nil
}

func (s *Store) loadMetaLocked(id ArtifactID) (Artifact, error) {
	f, err := s.root.Open(string(id) + metaSuffix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Artifact{}, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return Artifact{}, fmt.Errorf("artifacts: open metadata %s: %w", id, err)
	}
	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return Artifact{}, fmt.Errorf("artifacts: read metadata %s: %w", id, err)
	}
	var art Artifact
	if err := json.Unmarshal(data, &art); err != nil {
		return Artifact{}, fmt.Errorf("artifacts: decode metadata %s: %w", id, err)
	}
	return art, nil
}

func matchesFilter(art Artifact, filter ListFilter) bool {
	if filter.Kind != "" && art.Kind != filter.Kind {
		return false
	}
	if filter.SessionID != "" && art.SessionID != filter.SessionID {
		return false
	}
	if filter.NamePrefix != "" && !strings.HasPrefix(art.Name, filter.NamePrefix) {
		return false
	}
	for k, want := range filter.Labels {
		if art.Labels[k] != want {
			return false
		}
	}
	return true
}

func detectMIMEType(name string, data []byte) string {
	if ext := filepath.Ext(name); ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt
		}
	}
	if len(data) == 0 {
		return "application/octet-stream"
	}
	return http.DetectContentType(data)
}

func generateArtifactID(kind ArtifactKind, shaHex string) (ArtifactID, error) {
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	prefix := shaHex
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return ArtifactID(string(kind) + "-" + prefix + "-" + hex.EncodeToString(rnd[:])), nil
}
