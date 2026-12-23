package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// scratchWriteAuthority decides from stored facts whether a session may save a
// result to its scratch folder. It needs no live call and creates no folder.
type scratchWriteAuthority struct {
	database *db.Store
	sessions *sessionstore.Repositories
	policy   toolpolicy.Engine
}

func (b *serveBuilder) scratchWrites() scratchWriteAuthority {
	authority := scratchWriteAuthority{database: b.storage.Database, sessions: b.storage.Sessions}
	if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.Coordinator != nil && b.sessions.Manager.Coordinator.Guards != nil {
		authority.policy = b.sessions.Manager.Coordinator.Guards.Policy()
	}
	return authority
}

// authorize requires an Agent mode root and an offered write. A worker also
// needs a task with write scope. ErrWriteNotAuthorized is the only refusal: any
// other error means that the answer could not be read.
func (a scratchWriteAuthority) authorize(ctx context.Context, sessionID string, _ scratch.Destination) error {
	if a.sessions == nil || a.sessions.Sessions == nil {
		return scratchexport.ErrWriteNotAuthorized
	}
	if err := toolcontext.RequireAgentRoot(ctx, a.sessions, sessionID); err != nil {
		return err
	}
	sess, err := a.sessions.Sessions.Get(ctx, sessionID)
	switch {
	case errors.Is(err, sessionstore.ErrSessionNotFound):
		return scratchexport.ErrWriteNotAuthorized
	case err != nil:
		return fmt.Errorf("read session: %w", err)
	}
	allowed, err := toolpolicy.SessionMayWriteScratch(ctx, a.policy, sess, "")
	if err != nil {
		return fmt.Errorf("read scratch write policy: %w", err)
	}
	if allowed && sess.IsWorkerChild() {
		allowed, err = a.workerHasWriteScope(ctx, sessionID)
	}
	if err == nil && !allowed {
		err = scratchexport.ErrWriteNotAuthorized
	}
	return err
}

func (a scratchWriteAuthority) workerHasWriteScope(ctx context.Context, sessionID string) (bool, error) {
	if a.database == nil {
		return false, nil
	}
	job, err := db.New(a.database).GetLatestWorkerJobByChildSession(ctx, sql.NullString{String: sessionID, Valid: true})
	if db.IsNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read worker task: %w", err)
	}
	var scope wire.TaskScope
	if err := db.UnmarshalJSON(job.ScopeJson, &scope); err != nil {
		return false, fmt.Errorf("read scope of worker task %q: %w", job.ID, err)
	}
	return scope.Normalized().IsWrite(), nil
}
