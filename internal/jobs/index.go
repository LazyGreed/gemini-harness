//go:build linux

package jobs

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// PathIndex is a durable snapshot of a declared artifact or checkpoint path.
// It records only metadata observed through workspace-confined descriptors, so
// restarting the manager does not require following symlinks or reading payload
// contents.
type PathIndex struct {
	Path       string     `json:"path"`
	Available  bool       `json:"available"`
	Directory  bool       `json:"directory,omitempty"`
	Size       int64      `json:"size_bytes,omitempty"`
	ModifiedAt *time.Time `json:"modified_at,omitempty"`
	Error      string     `json:"error,omitempty"`
}

func (p PathIndex) view() map[string]any {
	entry := map[string]any{"path": p.Path, "available": p.Available}
	if p.Directory {
		entry["directory"] = true
	}
	if p.Available {
		entry["size_bytes"] = p.Size
		if p.ModifiedAt != nil {
			entry["modified_at"] = *p.ModifiedAt
		}
	}
	if p.Error != "" {
		entry["error"] = p.Error
	}
	return entry
}

func pathIndexViews(indexes []PathIndex) []map[string]any {
	views := make([]map[string]any, 0, len(indexes))
	for _, index := range indexes {
		views = append(views, index.view())
	}
	return views
}

func sameIndexes(left, right []PathIndex) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		a, b := left[i], right[i]
		if a.Path != b.Path || a.Available != b.Available || a.Directory != b.Directory || a.Size != b.Size || a.Error != b.Error {
			return false
		}
		switch {
		case a.ModifiedAt == nil && b.ModifiedAt == nil:
		case a.ModifiedAt == nil || b.ModifiedAt == nil:
			return false
		case !a.ModifiedAt.Equal(*b.ModifiedAt):
			return false
		}
	}
	return true
}

func cloneMetrics(source map[string]any) map[string]any {
	clone := make(map[string]any, len(source))
	for key, value := range source {
		clone[key] = cloneMetricValue(value)
	}
	return clone
}

func cloneMetricValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneMetrics(typed)
	case []any:
		clone := make([]any, len(typed))
		for i, item := range typed {
			clone[i] = cloneMetricValue(item)
		}
		return clone
	default:
		return value
	}
}

func sameMetrics(left, right map[string]any) bool {
	return reflect.DeepEqual(left, right)
}

// indexPath resolves a workspace-relative path with openat and O_NOFOLLOW at
// every component. The final entry is inspected without opening it for read.
func (s *Store) indexPath(path string) (PathIndex, error) {
	canonical, err := workspacePath(path)
	if err != nil {
		return PathIndex{Path: path}, err
	}
	index := PathIndex{Path: canonical}
	parts := strings.Split(canonical, "/")
	parent := s.workspace
	defer func() {
		if parent != s.workspace {
			_ = parent.Close()
		}
	}()
	for component, part := range parts {
		file, err := safefs.OpenAtNoFollow(parent, part, openPath, 0)
		if errors.Is(err, os.ErrNotExist) {
			return index, nil
		}
		if err != nil {
			return index, err
		}
		if parent != s.workspace {
			_ = parent.Close()
		}
		parent = file
		info, err := file.Stat()
		if err != nil {
			return index, err
		}
		if !info.IsDir() && (component < len(parts)-1 || !info.Mode().IsRegular()) {
			return index, fmt.Errorf("unsafe artifact path %q", canonical)
		}
		if component == len(parts)-1 {
			index.Available, index.Directory, index.Size = true, info.IsDir(), info.Size()
			modified := info.ModTime().UTC()
			index.ModifiedAt = &modified
		}
	}
	return index, nil
}

func (m *Manager) indexPaths(paths []string) []PathIndex {
	indexes := make([]PathIndex, 0, len(paths))
	for _, path := range paths {
		index, err := m.store.indexPath(path)
		if err != nil {
			index.Error = err.Error()
		}
		indexes = append(indexes, index)
	}
	return indexes
}

func (m *Manager) pathStatuses(paths []string) ([]map[string]any, []PathIndex) {
	indexes := m.indexPaths(paths)
	return pathIndexViews(indexes), indexes
}

// captureIndex refreshes the durable artifact, checkpoint, and metric snapshot.
// Callers hold m.mu and only pay for a write when the snapshot changed.
func (m *Manager) captureIndex(j *entry) error {
	next := j.Record
	artifactIndex := m.indexPaths(next.ArtifactPaths)
	checkpointIndex := m.indexPaths(next.CheckpointPaths)
	changed := !sameIndexes(next.ArtifactIndex, artifactIndex) || !sameIndexes(next.CheckpointIndex, checkpointIndex)
	if !changed {
		next.ArtifactIndex, next.CheckpointIndex = artifactIndex, checkpointIndex
	}
	if log, err := m.store.inspectLog(next, nil, 0); err == nil && len(log.metrics) > 0 && !sameMetrics(next.LatestMetrics, log.metrics) {
		now := time.Now().UTC()
		next.LatestMetrics, next.MetricsUpdatedAt = cloneMetrics(log.metrics), &now
		changed = true
	}
	if !changed {
		return nil
	}
	next.ArtifactIndex, next.CheckpointIndex = artifactIndex, checkpointIndex
	return m.persist(j, next)
}
