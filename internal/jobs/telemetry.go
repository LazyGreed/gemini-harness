//go:build linux

package jobs

import (
	"context"
	"errors"
)

func (m *Manager) gpuStatus(ctx context.Context) (any, error) {
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return nil, errors.New("job manager is closed")
	}
	snap, err := m.telemetry.Snapshot(ctx, m.root)
	if err != nil {
		return nil, err
	}
	return snap.Map(), nil
}
