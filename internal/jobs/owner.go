//go:build linux

package jobs

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"
)

type ownerKey struct{}

// WithOwner scopes calls to an authenticated principal supplied by the service.
// A context with no owner binding is reserved for trusted local operators.
// An explicitly bound empty or invalid principal is rejected.
func WithOwner(ctx context.Context, principal string) context.Context {
	return context.WithValue(ctx, ownerKey{}, principal)
}

func validOwner(owner string) bool {
	return len(owner) <= 512 && utf8.ValidString(owner) && !strings.ContainsRune(owner, 0)
}

func callerOwner(ctx context.Context) (string, error) {
	owner, bound := ctx.Value(ownerKey{}).(string)
	if bound && (!validOwner(owner) || strings.TrimSpace(owner) == "") {
		return "", errors.New("job tools require an authenticated principal")
	}
	return owner, nil
}

func (r *record) visibleTo(owner string) bool {
	return owner == "" || r.Owner == owner
}

func (m *Manager) authorizeAssociation(ctx context.Context, r *record) error {
	if r.Owner == "" || r.TaskID == "" {
		return nil
	}
	if m.options.AuthorizeTask == nil {
		return errors.New("task association requires task ownership authorization")
	}
	if err := m.options.AuthorizeTask(ctx, r.Owner, r.TaskID); err != nil {
		return errors.New("task is unavailable to this principal")
	}
	return nil
}
