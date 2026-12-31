package anchor

import (
	"context"
	"errors"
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

var errNoSessionLookup = errors.New("no session lookup is bound")

func noSessions(context.Context, string) (*api.Session, error) {
	return nil, errNoSessionLookup
}

// SetSessions binds how the bus reads the session that receives a notice.
func (b *Bus) SetSessions(sessions SessionLookup) {
	b.sessions = sessions
}

// surfaceFor is the surface a notice for sessionID matches on. A workflow phase
// notice keeps its own. When the session cannot be read the surface is empty,
// so only bindings for every reader match.
func (b *Bus) surfaceFor(ctx context.Context, sessionID string, id ID) string {
	if anchorcatalog.SurfaceFor(string(id)) == surfacePhase {
		return surfacePhase
	}
	sess, err := b.sessions(context.WithoutCancel(ctx), sessionID)
	if err != nil || sess == nil {
		slog.ErrorContext(ctx, "anchor inform receiver unread", "anchor", string(id), "session_id", sessionID, "error", err)
		return ""
	}
	return SessionSurface(sess)
}
