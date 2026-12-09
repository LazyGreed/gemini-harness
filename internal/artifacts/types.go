package artifacts

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrNotFound indicates the requested artifact does not exist.
	ErrNotFound = errors.New("artifacts: artifact not found")
	// ErrInvalidID indicates a malformed or unsafe artifact identifier.
	ErrInvalidID = errors.New("artifacts: invalid artifact id")
	// ErrInvalidKind indicates an unrecognized artifact kind.
	ErrInvalidKind = errors.New("artifacts: invalid artifact kind")
	// ErrInvalidRequest indicates invalid put, read, or filter parameters.
	ErrInvalidRequest = errors.New("artifacts: invalid request")
)

// ArtifactID uniquely identifies a persisted artifact in a Store.
type ArtifactID string

// String returns the raw identifier string.
func (id ArtifactID) String() string {
	return string(id)
}

// Validate verifies that id is a safe single-component identifier without path separators.
func (id ArtifactID) Validate() error {
	s := string(id)
	if s == "" || len(s) > 128 {
		return fmt.Errorf("%w: must be 1..128 characters", ErrInvalidID)
	}
	if s == "." || s == ".." {
		return fmt.Errorf("%w: %q", ErrInvalidID, s)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' {
			return fmt.Errorf("%w: illegal character %q in %q", ErrInvalidID, c, s)
		}
	}
	return nil
}

// ArtifactKind classifies stored artifacts using a closed domain enum.
type ArtifactKind string

const (
	KindReport     ArtifactKind = "report"
	KindScreenshot ArtifactKind = "screenshot"
	KindBinary     ArtifactKind = "binary"
	KindLog        ArtifactKind = "log"
	KindDiff       ArtifactKind = "diff"
	KindOther      ArtifactKind = "other"
)

// Valid reports whether k is a supported ArtifactKind.
func (k ArtifactKind) Valid() bool {
	switch k {
	case KindReport, KindScreenshot, KindBinary, KindLog, KindDiff, KindOther:
		return true
	default:
		return false
	}
}

// ParseKind validates and parses a string into an ArtifactKind.
func ParseKind(raw string) (ArtifactKind, error) {
	k := ArtifactKind(strings.ToLower(strings.TrimSpace(raw)))
	if !k.Valid() {
		return "", fmt.Errorf("%w: %q", ErrInvalidKind, raw)
	}
	return k, nil
}

// Artifact holds typed metadata for a persisted artifact blob.
type Artifact struct {
	ID        ArtifactID        `json:"id"`
	Name      string            `json:"name"`
	Kind      ArtifactKind      `json:"kind"`
	MIMEType  string            `json:"mime_type"`
	Size      int64             `json:"size"`
	SHA256    string            `json:"sha256"`
	Labels    map[string]string `json:"labels,omitempty"`
	SessionID string            `json:"session_id,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

// PutRequest describes an artifact to store atomically.
type PutRequest struct {
	ID        ArtifactID        `json:"id,omitempty"`
	Name      string            `json:"name"`
	Kind      ArtifactKind      `json:"kind"`
	MIMEType  string            `json:"mime_type,omitempty"`
	Data      []byte            `json:"-"`
	Labels    map[string]string `json:"labels,omitempty"`
	SessionID string            `json:"session_id,omitempty"`
}

// ListFilter filters stored artifacts by kind, session, name prefix, labels, and limit.
type ListFilter struct {
	Kind       ArtifactKind      `json:"kind,omitempty"`
	SessionID  string            `json:"session_id,omitempty"`
	NamePrefix string            `json:"name_prefix,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Limit      int               `json:"limit,omitempty"`
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
