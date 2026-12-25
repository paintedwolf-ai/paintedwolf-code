package anchor

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	surfaceCoordinator = "coordinator"
	surfaceWorker      = "worker"
	surfacePhase       = "phase"
)

// SessionLookup reads the session a notice is queued for.
type SessionLookup func(ctx context.Context, sessionID string) (*api.Session, error)

// SessionSurface is the surface on which sess reads its notices.
func SessionSurface(sess *api.Session) string {
	if sess.IsWorkerChild() {
		return surfaceWorker
	}
	return surfaceCoordinator
}

// SetSessions lets a binding's surface select by the session that receives the
// notice. A bus without it matches the catalog surface of the notice.
func (b *Bus) SetSessions(sessions SessionLookup) {
	if b != nil {
		b.sessions = sessions
	}
}

// surfaceFor is the surface a notice for sessionID matches on. A workflow phase
// notice keeps its own. When the session cannot be read the surface is empty,
// so only bindings for every reader match.
func (b *Bus) surfaceFor(ctx context.Context, sessionID string, id ID) string {
	declared := anchorcatalog.SurfaceFor(string(id))
	if declared == surfacePhase || b.sessions == nil {
		return declared
	}
	sess, err := b.sessions(context.WithoutCancel(ctx), sessionID)
	if err != nil || sess == nil {
		slog.ErrorContext(ctx, "anchor inform receiver unread", "anchor", string(id), "session_id", sessionID, "error", err)
		return ""
	}
	return SessionSurface(sess)
}
