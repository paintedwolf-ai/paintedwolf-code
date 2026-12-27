package scratch

import "context"

// Names resolves the durable assignment in either direction.
type Names interface {
	ListSessionWorkAreaNames(ctx context.Context) ([]string, error)
	NameFor(ctx context.Context, sessionID string) (name string, found bool, err error)
	SessionFor(ctx context.Context, name string) (sessionID string, found bool, err error)
}
