package teamboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

var validProfileName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

type persistedProfiles struct {
	Version  int                          `json:"version"`
	Profiles map[string]CredentialProfile `json:"profiles"`
}

// ProfileStore manages named remote Team Board credential profiles persisted
// under <workspaceRoot>/.harness/private/teamboard-profiles.json with 0600 permissions.
type ProfileStore struct {
	mu       sync.RWMutex
	filePath string
	profiles map[string]CredentialProfile
	now      func() time.Time
}

// NewProfileStore opens or initializes the profile store under <workspaceRoot>/.harness/private/teamboard-profiles.json.
func NewProfileStore(workspaceRoot string) (*ProfileStore, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, fmt.Errorf("%w: workspace root is required", ErrInvalidArgument)
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	filePath := filepath.Join(abs, ".harness", "private", "teamboard-profiles.json")
	return NewProfileStoreAt(filePath)
}

// NewProfileStoreAt opens or initializes a profile store at an explicit file path.
func NewProfileStoreAt(filePath string) (*ProfileStore, error) {
	if strings.TrimSpace(filePath) == "" {
		return nil, fmt.Errorf("%w: profile store path is required", ErrInvalidArgument)
	}
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return nil, fmt.Errorf("resolve profile store path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("create profile store directory: %w", err)
	}
	ps := &ProfileStore{
		filePath: abs,
		profiles: make(map[string]CredentialProfile),
		now:      func() time.Time { return time.Now().UTC() },
	}
	if err := ps.load(); err != nil {
		return nil, err
	}
	return ps, nil
}

// FilePath returns the on-disk path of the profile store JSON file.
func (ps *ProfileStore) FilePath() string {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.filePath
}

// Set creates or updates a named credential profile and persists it atomically (0600).
func (ps *ProfileStore) Set(name, rawURL, token string) error {
	return ps.SetWithBoard(name, rawURL, token, "")
}

// SetWithBoard creates or updates a named credential profile with an optional default board name.
func (ps *ProfileStore) SetWithBoard(name, rawURL, token, board string) error {
	return ps.SetFull(name, rawURL, token, board, "")
}

// SetFull creates or updates a named credential profile with optional default board and role ("viewer" or "human").
func (ps *ProfileStore) SetFull(name, rawURL, token, board, role string) error {
	cleanName := strings.TrimSpace(name)
	if !validProfileName.MatchString(cleanName) {
		return fmt.Errorf("%w: invalid profile name %q (use 1-64 chars: a-z, A-Z, 0-9, ., _, -)", ErrInvalidArgument, name)
	}
	cleanURL := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if cleanURL == "" {
		return fmt.Errorf("%w: profile url is required", ErrInvalidArgument)
	}
	if _, err := ValidateBoardURL(context.Background(), cleanURL); err != nil {
		return fmt.Errorf("%w: invalid profile url: %w", ErrInvalidArgument, err)
	}
	cleanToken := strings.TrimSpace(token)
	if cleanToken == "" {
		return fmt.Errorf("%w: profile token is required", ErrInvalidArgument)
	}
	cleanBoard := strings.TrimSpace(board)
	if cleanBoard != "" {
		normalized, err := normalizeBoardName(cleanBoard)
		if err != nil {
			return fmt.Errorf("%w: invalid profile board: %w", ErrInvalidArgument, err)
		}
		cleanBoard = normalized
	}
	cleanRole := strings.ToLower(strings.TrimSpace(role))
	if cleanRole != "" && cleanRole != "viewer" && cleanRole != "human" {
		return fmt.Errorf("%w: invalid profile role %q (expected viewer or human)", ErrInvalidArgument, role)
	}

	ps.mu.Lock()
	defer ps.mu.Unlock()

	prev, hadPrev := ps.profiles[cleanName]
	ps.profiles[cleanName] = CredentialProfile{
		Name:      cleanName,
		URL:       cleanURL,
		Token:     cleanToken,
		Board:     cleanBoard,
		Role:      cleanRole,
		UpdatedAt: ps.now(),
	}
	if err := ps.saveLocked(); err != nil {
		if hadPrev {
			ps.profiles[cleanName] = prev
		} else {
			delete(ps.profiles, cleanName)
		}
		return err
	}
	return nil
}

// Get retrieves a named credential profile including its token.
func (ps *ProfileStore) Get(name string) (CredentialProfile, bool) {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	p, ok := ps.profiles[strings.TrimSpace(name)]
	return p, ok
}

// List returns redacted profile summaries sorted by name. Raw tokens are never included.
func (ps *ProfileStore) List() []CredentialProfileSummary {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	out := make([]CredentialProfileSummary, 0, len(ps.profiles))
	for _, p := range ps.profiles {
		out = append(out, CredentialProfileSummary{
			Name:      p.Name,
			URL:       p.URL,
			Board:     p.Board,
			Role:      p.Role,
			HasToken:  p.Token != "",
			UpdatedAt: p.UpdatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Delete removes a named credential profile and persists the change atomically.
func (ps *ProfileStore) Delete(name string) error {
	cleanName := strings.TrimSpace(name)
	if cleanName == "" {
		return fmt.Errorf("%w: profile name is required", ErrInvalidArgument)
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	prev, exists := ps.profiles[cleanName]
	if !exists {
		return fmt.Errorf("%w: credential profile %q", ErrNotFound, cleanName)
	}
	delete(ps.profiles, cleanName)
	if err := ps.saveLocked(); err != nil {
		ps.profiles[cleanName] = prev
		return err
	}
	return nil
}

func (ps *ProfileStore) load() error {
	data, err := os.ReadFile(ps.filePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read credential profiles: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	var disk persistedProfiles
	if err := json.Unmarshal(data, &disk); err != nil {
		return fmt.Errorf("parse credential profiles: %w", err)
	}
	for k, v := range disk.Profiles {
		if v.Name == "" {
			v.Name = k
		}
		ps.profiles[v.Name] = v
	}
	return nil
}

func (ps *ProfileStore) saveLocked() error {
	disk := persistedProfiles{
		Version:  stateSchemaVersion,
		Profiles: ps.profiles,
	}
	data, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal credential profiles: %w", err)
	}
	if err := safefs.WriteFileAtomic(ps.filePath, data, 0o600); err != nil {
		return fmt.Errorf("write credential profiles: %w", err)
	}
	return nil
}
