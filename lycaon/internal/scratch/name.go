package scratch

import "context"

// WorkArea includes legacy and assigned names and the chat's verified mode.
// An empty EffectiveMode means the assignment could not be verified.
type WorkArea struct {
	ID            string
	ScratchName   string
	RootSessionID string
	EffectiveMode string
}

// Names resolves the durable assignment in either direction.
type Names interface {
	WorkAreas(ctx context.Context, rootID string) ([]WorkArea, error)
	NameFor(ctx context.Context, sessionID string) (name string, found bool, err error)
	SessionFor(ctx context.Context, name string) (sessionID string, found bool, err error)
}
