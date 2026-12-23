package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// scratchWriteAuthority decides from stored facts whether a session may save a
// result to its scratch folder. It needs no live call and creates no folder.
type scratchWriteAuthority struct {
	database *db.Store
	sessions *sessionstore.Repositories
	policy   toolpolicy.Engine
	tasks    *worker.SQLQueue
}

func (b *serveBuilder) scratchWrites() scratchWriteAuthority {
	authority := scratchWriteAuthority{database: b.storage.Database, sessions: b.storage.Sessions}
	if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.Coordinator != nil && b.sessions.Manager.Coordinator.Guards != nil {
		authority.policy = b.sessions.Manager.Coordinator.Guards.Policy()
	}
	if b.workerRuntime != nil {
		authority.tasks = b.workerRuntime.Queue
	}
	return authority
}

// authorize requires an Agent mode root and an offered write. A worker also
// needs a task with write scope.
func (a scratchWriteAuthority) authorize(ctx context.Context, sessionID string, dest scratch.Destination) error {
	if _, err := scratch.NormalizeDestination(dest.RelPath); err != nil {
		return err
	}
	if a.sessions == nil || a.sessions.Sessions == nil {
		return scratchexport.ErrWriteNotAuthorized
	}
	rootAuth, err := a.sessions.ResolveEffectiveMode(ctx, sessionID)
	if err != nil || rootAuth.RootSessionID == "" || rootAuth.Mode != wire.SessionModeAgent {
		return scratchexport.ErrWriteNotAuthorized
	}
	sess, err := a.sessions.Sessions.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return scratchexport.ErrWriteNotAuthorized
	}
	profileID := prompts.CoordinatorProfileID
	if sess.IsWorkerChild() {
		resolved, pErr := prompts.ToolProfileForAgent(sess.AgentType)
		if pErr != nil {
			return scratchexport.ErrWriteNotAuthorized
		}
		profileID = resolved
	}
	if !toolpolicy.IsScratchWriteAllowed(ctx, a.policy, sess, profileID, dest.DisplayPath) {
		return scratchexport.ErrWriteNotAuthorized
	}
	if sess.IsWorkerChild() {
		if !toolpolicy.IsOperationVisible(ctx, a.policy, sess, "write") {
			return scratchexport.ErrWriteNotAuthorized
		}
		if a.database == nil {
			return scratchexport.ErrWriteNotAuthorized
		}
		job, jobErr := db.New(a.database).GetLatestWorkerJobByChildSession(ctx, sql.NullString{String: sessionID, Valid: true})
		if jobErr != nil || strings.TrimSpace(job.ID) == "" || !job.ScopeJson.Valid || strings.TrimSpace(job.ScopeJson.String) == "" {
			return scratchexport.ErrWriteNotAuthorized
		}
		var scope wire.TaskScope
		if unmarshalErr := json.Unmarshal([]byte(job.ScopeJson.String), &scope); unmarshalErr != nil || !scope.Normalized().IsWrite() {
			return scratchexport.ErrWriteNotAuthorized
		}
		if a.tasks != nil {
			task, found, taskErr := a.tasks.ReadTask(ctx, job.ID)
			if taskErr != nil || !found || task == nil || !task.EffectiveScope().IsWrite() {
				return scratchexport.ErrWriteNotAuthorized
			}
		}
	}
	return nil
}
