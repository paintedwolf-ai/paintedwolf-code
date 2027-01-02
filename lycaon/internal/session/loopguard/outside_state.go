package loopguard

import (
	"context"
	"log/slog"
)

// SetOutsideStateResolver wires the identity of what others can change for a session:
// a person's approval, a finished job, a worker's result, a file. A refused call may
// depend on any of it. Returning known=false means it is unknown whether something
// changed, which counts as changed so a call is never wrongly stopped.
func (g *MemoryDoomLoopGuard) SetOutsideStateResolver(resolve func(context.Context, string) (string, bool, error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.outsideState = resolve
}

func (g *MemoryDoomLoopGuard) readOutsideState(ctx context.Context, sessionID string) (string, bool, error) {
	g.mu.RLock()
	resolve := g.outsideState
	g.mu.RUnlock()
	if resolve == nil {
		return "", true, nil
	}
	state, known, err := resolve(ctx, sessionID)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, err
		}
		slog.WarnContext(ctx, "outside state unread; treating as unknown", "session_id", sessionID, "error", err)
		return "", false, nil
	}
	return state, known, nil
}
