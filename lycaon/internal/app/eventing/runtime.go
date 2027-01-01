package eventing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hostpower"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/pkg/api"
)

type ResourceLifetime interface {
	Track(string, int, func(context.Context) error)
	// TrackInput tracks an observer or a watch of something outside the engine.
	TrackInput(string, int, func(context.Context) error)
}
type ProjectSessions interface {
	ListProjectSessions(context.Context, store.SummaryQuery) (api.SessionListPage, error)
}
type WorkerJobs interface {
	GetLatestByChildSessionID(context.Context, string) (*api.WorkerTask, bool, error)
}
type Runtime struct {
	Hub       events.ReplayHub
	Outbox    *eventoutbox.Outbox
	Presence  *events.Presence
	Publisher *events.Publisher
	Agents    *agentpresence.Tracker
	workers   WorkerJobs
}

func (b *Runtime) BindWorkers(jobs WorkerJobs) { b.workers = jobs }
func (b *Runtime) latestWorker(ctx context.Context, child string) (*api.WorkerTask, bool, error) {
	if b.workers == nil {
		return nil, false, errors.New("worker queue not bound")
	}
	return b.workers.GetLatestByChildSessionID(ctx, child)
}
func Build(ctx context.Context, database *db.Store, sessions *store.Repositories, projects *project.SQLRegistry, power *hostpower.Controller, states events.SessionStateSource, pending store.PromptPendingSource, listing ProjectSessions, resources ResourceLifetime, preparation PreparationObserver) (*Runtime, error) {
	// Without a database the outbox records nothing and every store wired below
	// would drop its events.
	if database == nil {
		return nil, fmt.Errorf("event outbox: no database")
	}
	b := &Runtime{}

	b.Hub = events.WrapDebugHub(events.NewMemoryHub())
	if preparation != nil {
		b.Hub = &preparationHub{ReplayHub: b.Hub, observer: preparation}
	}
	b.Outbox = eventoutbox.New(database, b.Hub)
	resources.Track("event-outbox", 120, func(context.Context) error { return b.Outbox.Close() })
	projects.SetEventOutbox(b.Outbox)
	b.Presence = events.NewPresence(b.Hub, events.DefaultUserActionWindow)
	eventLookup := project.ScopeLookup{Registry: projects}
	b.Publisher = &events.Publisher{
		Hub:               b.Hub,
		Lookup:            eventLookup,
		Untrusted:         sessions.Evidence,
		UserTurns:         sessions.Transcript,
		ActivityObserver:  power,
		TurnClockObserver: power,
		SessionProject: func(ctx context.Context, sessionID string) (string, bool) {
			if sessions == nil {
				return "", false
			}
			sess, err := sessions.Sessions.Get(ctx, sessionID)
			if err != nil || sess == nil || strings.TrimSpace(sess.ProjectID) == "" {
				return "", false
			}
			return sess.ProjectID, true
		},
		SessionLister: events.FuncSessionLister(func(ctx context.Context, projectID string) ([]string, error) {
			if listing == nil {
				return nil, nil
			}
			page, err := listing.ListProjectSessions(ctx, store.SummaryQuery{ProjectID: projectID, Limit: 64})
			if err != nil {
				return nil, err
			}
			ids := make([]string, 0, len(page.Sessions))
			for _, summary := range page.Sessions {
				ids = append(ids, summary.ID)
			}
			return ids, nil
		}),
		SessionRoots: events.FuncSessionRoots(func(ctx context.Context, sessionID string) (string, bool) {
			if sessions == nil {
				return "", false
			}
			sess, err := sessions.Sessions.Get(ctx, sessionID)
			if err != nil || sess == nil {
				return "", false
			}
			path := strings.TrimSpace(sess.WorkspacePath)
			if path == "" {
				return "", false
			}
			return path, true
		}),
	}
	resources.Track("event-publisher", 125, b.Publisher.Close)
	// Chats follow their turns from session events; documents arrive with the server.
	b.Agents = agentpresence.New(&presenceChats{store: sessions.Sessions, workerJobs: b.latestWorker}, b.Publisher)
	b.Publisher.SessionObserver = b.Agents
	// One revision counter across the direct and outbox session-event paths.
	sessions.SetEventOutbox(b.Outbox, b.Publisher)
	// Both paths read prompt_pending from the manager.
	sessions.SetPromptPending(pending)
	b.Publisher.SessionState = states
	b.Outbox.OnDelivered = func(ctx context.Context, delivered eventoutbox.DeliveredEvent) {
		if err := power.ObserveDelivered(delivered.Topic, delivered.Data); err != nil {
			slog.WarnContext(ctx, "observe host power activity", "topic", delivered.Topic, "error", err)
		}
		if err := b.Agents.ObserveDelivered(ctx, delivered.Topic, delivered.Data); err != nil {
			slog.WarnContext(ctx, "observe agent presence", "topic", delivered.Topic, "error", err)
		}
		if events.AttentionLifecycleTopic(delivered.Topic) {
			b.Publisher.PublishAttention(ctx)
		}
	}
	b.Outbox.Start(ctx)

	unbind := sourcefeed.Bind(outboxSourceFeed{outbox: b.Outbox, lookup: eventLookup})
	unobserve := sourcecatalog.Process().Trees.ObserveCoverage(sourceIndexCoverageObserver(ctx, b.Hub))
	resources.TrackInput("source-feeds", 80, func(context.Context) error { unbind(); unobserve(); return nil })
	return b, nil
}
