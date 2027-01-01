package app

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/app/server"
	"github.com/lycaon/lycaon/internal/app/watchqueries"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// queryEngine is nil until the watched queries are wired.
func (b *serveBuilder) queryEngine() *queryengine.Engine {
	if b.watchQueries == nil {
		return nil
	}
	return b.watchQueries.Engine()
}

func (b *serveBuilder) wireWatchQueries(watches *watch.Store) {
	if b.storage.Database == nil {
		return
	}
	var agents profiles.AgentProfileResolver
	if b.agents.Registry != nil {
		agents = b.agents.Registry
	}
	config := watchqueries.Config{
		Database: b.storage.Database, KeyDirectory: b.storage.Directory, Watches: watches,
		Recipients: watchqueries.NewRecipients(&b.storage, b.sessions, b.execution, b.security, agents),
		Follow:     followProjectFiles(&b.server),
		Probes:     b.sessions.Endpoints,
	}
	if b.events != nil {
		config.Hub = b.events.Hub
	}
	if b.storage.Projects != nil {
		config.Projects = b.storage.Projects.List
	}
	queries := watchqueries.New(config)
	b.watchQueries = queries
	watches.SetAmbientWakeGate(ambientWakeGate(b.sessions.Manager, b.server.Coordinator.CoordinatorLoop(), queries.Arbiter().OwesTurn))
	if b.execution.Host != nil && b.execution.Host.Authority != nil {
		b.sessions.ObserveEndpoints(b.execution.Host.Authority.ApprovalPosture, config.Recipients.Screen, queries.EndpointChanged)
	}
	if b.execution.Host != nil && b.execution.Host.Commands != nil {
		b.execution.Host.Commands.SetWatchBuiltins(queries.Port)
		b.execution.Host.Commands.SetBeforeWait(b.sessions.Manager.Coordinator.Guards.BeforeWait)
		b.execution.Host.Commands.SetProgramMaxSleep(programMaxSleep(b.settings.SessionLimits, b.sessions.Manager, b.storage.Sessions.Sessions))
	}
	if b.sessions.Manager.Coordinator.Owed != nil {
		b.sessions.Manager.Coordinator.Owed.Unread = queries.Arbiter().Waiting
	}
	b.storage.SetWatchWakeHintHandler(func([]db.WakeHintEntry) { queries.Wake() })
	b.sessions.Manager.Workspace.OnDatabaseCommit(queries.Committed)
}

// programMaxSleep reads how long a session's program may wait. A session that
// cannot be read has the default limits.
func programMaxSleep(defaults settings.SessionLimits, manager *session.Host, sessions sessionstore.SessionRepository) func(context.Context, string) time.Duration {
	return func(ctx context.Context, sessionID string) time.Duration {
		if sess, err := sessions.Get(ctx, sessionID); err == nil {
			if limits, err := manager.Limits.Effective(ctx, sess); err == nil {
				return limits.CoordinatorMaxSleep()
			}
		}
		return defaults.CoordinatorMaxSleep()
	}
}

// followProjectFiles keeps a project's files watched until release.
func followProjectFiles(host *server.Runtime) func(ctx context.Context, projectID string) (release func()) {
	return func(ctx context.Context, projectID string) (release func()) {
		release = host.ProjectLiveness.ClaimWorkspace(projectID)
		if host.Server != nil {
			host.Server.Sources.Watch.ScheduleSourceWatch(ctx, projectID)
		}
		return release
	}
}
