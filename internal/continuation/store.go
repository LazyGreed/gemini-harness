package continuation

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	maxBundleFileBytes = 256 << 10
	hmacKeyFilename    = ".hmac.key"
	hmacKeyBytes       = 32
	minHMACKeyBytes    = 16
)

// ListFilter optionally filters bundles returned by Store.List.
type ListFilter struct {
	SourceAccount AccountID
	TargetAccount AccountID
	ProjectID     string
	Status        BundleStatus
}

// StoreOption configures a Store.
type StoreOption func(*Store)

// WithClock overrides the Store clock (useful for deterministic expiration tests).
func WithClock(now func() time.Time) StoreOption {
	return func(s *Store) {
		if now != nil {
			s.now = now
		}
	}
}

// WithHMACKey configures the secret key used for keyed HMAC-SHA256 bundle integrity.
// When omitted, NewStore loads or auto-generates a 0600 key file in the store directory.
func WithHMACKey(key []byte) StoreOption {
	cp := append([]byte(nil), key...)
	return func(s *Store) {
		if len(cp) > 0 {
			s.hmacKey = cp
		}
	}
}

// Store persists ContinuationBundles atomically in a dedicated directory.
type Store struct {
	dir     string
	now     func() time.Time
	hmacKey []byte
	mu      sync.RWMutex
}

// NewStore creates or opens a ContinuationBundle store at dir.
func NewStore(dir string, opts ...StoreOption) (*Store, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return nil, fmt.Errorf("%w: store directory is required", ErrInvalidBundle)
	}
	cleaned := filepath.Clean(trimmed)
	if err := os.MkdirAll(cleaned, 0o700); err != nil {
		return nil, fmt.Errorf("continuation: create store dir: %w", err)
	}
	s := &Store{
		dir: cleaned,
		now: func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if len(s.hmacKey) == 0 {
		key, err := loadOrCreateHMACKey(cleaned)
		if err != nil {
			return nil, err
		}
		s.hmacKey = key
	}
	return s, nil
}

// VerifyDigest verifies a bundle's keyed HMAC-SHA256 digest using this store's secret key.
func (s *Store) VerifyDigest(bundle ContinuationBundle) error {
	return VerifyHMACDigest(bundle, s.hmacKey)
}

func loadOrCreateHMACKey(dir string) ([]byte, error) {
	keyPath, err := safefs.ResolveRelative(dir, hmacKeyFilename)
	if err != nil {
		return nil, fmt.Errorf("continuation: resolve hmac key path: %w", err)
	}
	data, err := safefs.ReadFileNoFollow(keyPath, 1024)
	if err == nil {
		if len(data) < minHMACKeyBytes {
			return nil, fmt.Errorf("%w: hmac key file is too short", ErrInvalidBundle)
		}
		return data, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("continuation: read hmac key: %w", err)
	}
	key := make([]byte, hmacKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("continuation: generate hmac key: %w", err)
	}
	if err := safefs.WriteFileAtomic(keyPath, key, 0o600); err != nil {
		return nil, fmt.Errorf("continuation: persist hmac key: %w", err)
	}
	return key, nil
}

// Create validates, computes the SHA-256 digest, and atomically persists a new ContinuationBundle.
func (s *Store) Create(bundle ContinuationBundle) (ContinuationBundle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := cloneBundle(bundle)
	if out.ID == "" {
		id, err := NewContinuationID()
		if err != nil {
			return ContinuationBundle{}, err
		}
		out.ID = id
	}
	now := s.now().UTC()
	if out.CreatedAt.IsZero() {
		out.CreatedAt = now
	} else {
		out.CreatedAt = out.CreatedAt.UTC()
	}
	if out.ExpiresAt.IsZero() {
		out.ExpiresAt = out.CreatedAt.Add(defaultBundleTTL)
	} else {
		out.ExpiresAt = out.ExpiresAt.UTC()
	}
	out.Status = StatusActive
	out.ConsumedAt = nil
	out.ConsumedBy = ""
	out.RevokedAt = nil

	if err := out.Validate(); err != nil {
		return ContinuationBundle{}, err
	}
	digest, err := ComputeHMACDigest(out, s.hmacKey)
	if err != nil {
		return ContinuationBundle{}, err
	}
	out.Digest = digest

	path, err := s.bundlePath(out.ID)
	if err != nil {
		return ContinuationBundle{}, err
	}
	if _, err := os.Stat(path); err == nil {
		return ContinuationBundle{}, fmt.Errorf("%w: bundle %q already exists", ErrInvalidBundle, out.ID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ContinuationBundle{}, fmt.Errorf("continuation: stat bundle: %w", err)
	}

	if err := s.writeBundleLocked(path, out); err != nil {
		return ContinuationBundle{}, err
	}
	return cloneBundle(out), nil
}

// Get loads a ContinuationBundle by ID and verifies its SHA-256 digest.
func (s *Store) Get(id ContinuationID) (ContinuationBundle, error) {
	if err := id.Validate(); err != nil {
		return ContinuationBundle{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	bundle, err := s.readBundleLocked(id)
	if err != nil {
		return ContinuationBundle{}, err
	}
	return s.withEffectiveStatus(bundle), nil
}

// Consume verifies target-account authorization, integrity, and liveness, then
// atomically transitions the bundle to StatusConsumed.
func (s *Store) Consume(id ContinuationID, claimingAccount AccountID) (ContinuationBundle, error) {
	if err := id.Validate(); err != nil {
		return ContinuationBundle{}, err
	}
	if err := claimingAccount.Validate(); err != nil {
		return ContinuationBundle{}, fmt.Errorf("claiming_account: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	bundle, err := s.readBundleLocked(id)
	if err != nil {
		return ContinuationBundle{}, err
	}
	if bundle.TargetAccount != claimingAccount {
		return ContinuationBundle{}, fmt.Errorf("%w: account %q is not authorized target %q", ErrUnauthorizedAccount, claimingAccount, bundle.TargetAccount)
	}
	if bundle.Status == StatusRevoked {
		return ContinuationBundle{}, fmt.Errorf("%w: %q", ErrRevoked, id)
	}
	if bundle.Status == StatusConsumed {
		return ContinuationBundle{}, fmt.Errorf("%w: %q", ErrAlreadyConsumed, id)
	}
	now := s.now().UTC()
	if !now.Before(bundle.ExpiresAt) {
		return ContinuationBundle{}, fmt.Errorf("%w: %q expired at %s", ErrExpired, id, bundle.ExpiresAt.Format(time.RFC3339))
	}

	bundle.Status = StatusConsumed
	bundle.ConsumedAt = &now
	bundle.ConsumedBy = claimingAccount

	path, err := s.bundlePath(id)
	if err != nil {
		return ContinuationBundle{}, err
	}
	if err := s.writeBundleLocked(path, bundle); err != nil {
		return ContinuationBundle{}, err
	}
	return cloneBundle(bundle), nil
}

// Claim is an alias for Consume.
func (s *Store) Claim(id ContinuationID, claimingAccount AccountID) (ContinuationBundle, error) {
	return s.Consume(id, claimingAccount)
}

// Revoke transitions an active bundle to StatusRevoked. Only SourceAccount or TargetAccount may revoke.
func (s *Store) Revoke(id ContinuationID, actor AccountID) (ContinuationBundle, error) {
	if err := id.Validate(); err != nil {
		return ContinuationBundle{}, err
	}
	if err := actor.Validate(); err != nil {
		return ContinuationBundle{}, fmt.Errorf("actor: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	bundle, err := s.readBundleLocked(id)
	if err != nil {
		return ContinuationBundle{}, err
	}
	if actor != bundle.SourceAccount && actor != bundle.TargetAccount {
		return ContinuationBundle{}, fmt.Errorf("%w: account %q cannot revoke bundle %q", ErrUnauthorizedAccount, actor, id)
	}
	if bundle.Status == StatusConsumed {
		return ContinuationBundle{}, fmt.Errorf("%w: %q", ErrAlreadyConsumed, id)
	}
	if bundle.Status == StatusRevoked {
		return cloneBundle(bundle), nil
	}

	now := s.now().UTC()
	bundle.Status = StatusRevoked
	bundle.RevokedAt = &now

	path, err := s.bundlePath(id)
	if err != nil {
		return ContinuationBundle{}, err
	}
	if err := s.writeBundleLocked(path, bundle); err != nil {
		return ContinuationBundle{}, err
	}
	return cloneBundle(bundle), nil
}

// List returns all verified bundles matching filter, sorted newest first.
func (s *Store) List(filter ListFilter) ([]ContinuationBundle, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("continuation: list store dir: %w", err)
	}
	out := make([]ContinuationBundle, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := ContinuationID(strings.TrimSuffix(entry.Name(), ".json"))
		if err := id.Validate(); err != nil {
			continue
		}
		bundle, err := s.readBundleLocked(id)
		if err != nil {
			return nil, err
		}
		bundle = s.withEffectiveStatus(bundle)
		if filter.SourceAccount != "" && bundle.SourceAccount != filter.SourceAccount {
			continue
		}
		if filter.TargetAccount != "" && bundle.TargetAccount != filter.TargetAccount {
			continue
		}
		if filter.ProjectID != "" && bundle.ProjectID != filter.ProjectID {
			continue
		}
		if filter.Status != "" && bundle.Status != filter.Status {
			continue
		}
		out = append(out, bundle)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *Store) bundlePath(id ContinuationID) (string, error) {
	if err := id.Validate(); err != nil {
		return "", err
	}
	return safefs.ResolveRelative(s.dir, string(id)+".json")
}

func (s *Store) readBundleLocked(id ContinuationID) (ContinuationBundle, error) {
	path, err := s.bundlePath(id)
	if err != nil {
		return ContinuationBundle{}, err
	}
	data, err := safefs.ReadFileNoFollow(path, maxBundleFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ContinuationBundle{}, fmt.Errorf("%w: %q", ErrNotFound, id)
		}
		return ContinuationBundle{}, fmt.Errorf("continuation: read bundle %q: %w", id, err)
	}
	var bundle ContinuationBundle
	if err := json.Unmarshal(data, &bundle); err != nil {
		return ContinuationBundle{}, fmt.Errorf("continuation: decode bundle %q: %w", id, err)
	}
	if err := VerifyHMACDigest(bundle, s.hmacKey); err != nil {
		return ContinuationBundle{}, err
	}
	return bundle, nil
}

func (s *Store) writeBundleLocked(path string, bundle ContinuationBundle) error {
	data, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return fmt.Errorf("continuation: encode bundle: %w", err)
	}
	data = append(data, '\n')
	if err := safefs.WriteFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("continuation: write bundle: %w", err)
	}
	return nil
}

func (s *Store) withEffectiveStatus(b ContinuationBundle) ContinuationBundle {
	cp := cloneBundle(b)
	if cp.Status == StatusActive && !s.now().UTC().Before(cp.ExpiresAt) {
		cp.Status = StatusExpired
	}
	return cp
}
