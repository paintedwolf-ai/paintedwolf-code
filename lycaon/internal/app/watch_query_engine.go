package app

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (b *serveBuilder) wireWatchQueries() *queryengine.Engine {
	if b.storage.Database == nil {
		return nil
	}
	var agents profiles.AgentProfileResolver
	if b.agents.Registry != nil {
		agents = b.agents.Registry
	}
	queries := newWatchQueries(b.storage.Database, b.storage.Directory, newWatchRecipients(&b.storage, b.sessions, b.execution, b.security, agents), b.watchStore())
	b.watchStore().SetAmbientWakeGate(ambientWakeGate(b.sessions.Manager, b.server.Coordinator.CoordinatorLoop(), queries.arbiter.OwesTurn))
	if b.execution.Host != nil && b.execution.Host.Commands != nil {
		b.execution.Host.Commands.SetWatchBuiltins(queries.port)
		b.execution.Host.Commands.SetProgramMaxSleep(programMaxSleep(b.settings.SessionLimits, b.sessions.Manager, b.storage.Sessions.Sessions))
	}
	if b.sessions.Manager.Coordinator.Owed != nil {
		b.sessions.Manager.Coordinator.Owed.Unread = queries.arbiter.Waiting
	}
	if b.events != nil {
		queries.hub = b.events.Hub
	}
	b.storage.SetWatchWakeHintHandler(func([]db.WakeHintEntry) { queries.signal() })
	b.sessions.Manager.Workspace.OnDatabaseCommit(queries.Committed)
	if b.storage.Projects != nil {
		queries.projects = b.storage.Projects.List
	}
	queries.follow = b.followProjectFiles
	b.watchQueries = queries
	return queries.engine
}

// newWatchQueries assembles the engine over one database. watches starts the
// turn of a fire, within its wake budget: once the fire is offered, when a wait
// that held it ends, and when its subscription starts to wake.
func newWatchQueries(database *db.Store, keyDirectory string, recipients *watchRecipients, watches *watch.Store) *watchQueries {
	clock := watch.RealClock{}
	catalog := newWatchCatalog()
	retained := queryengine.NewSQLRetainedBodyStore(database, clock, recipients.screen)
	store := queryengine.NewSQLStore(database, retained)
	arbiter := queryengine.NewSQLDeliveryArbiter(database, retained, func(env queryengine.DeliveryEnvelope) { watches.OfferAmbientWake(env.RecipientSessionID) })
	arbiter.OnRelease(watches.OfferAmbientWake)

	liveRoute := func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error) {
		if sub == nil {
			return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
		}
		return recipients.route(ctx, sub.Route)
	}
	evaluator := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{clock: clock, hostDB: database, catalog: catalog, open: recipients.open, liveResolve: liveRoute})
	queries := &watchQueries{store: store, evaluator: evaluator, arbiter: arbiter, recipients: recipients, wake: make(chan struct{}, 1)}
	evaluator.followed.changed = queries.Noticed
	queries.engine = queryengine.NewEngine(queryengine.Config{
		OnScheduled:       queries.signal,
		OnDeliverWake:     watches.OfferAmbientWake,
		Clock:             clock,
		Catalog:           catalog,
		Evaluator:         evaluator,
		KeyProvider:       &watchKeys{directory: keyDirectory},
		Store:             store,
		Arbiter:           arbiter,
		LiveRouteResolver: liveRoute,
	})
	evaluator.OnObserved(func(part observedStore) {
		queries.engine.SignalAdvance(queryengine.AdvanceEvent{Kind: queryengine.AdvanceObserved, Store: queryengine.StoreKey{Root: part.root, Store: part.store}, ProjectID: part.project, SessionID: part.session})
	})
	return queries
}

// port is what the commands of one program may do with watched queries.
func (q *watchQueries) port(tc tools.ToolContext) watchcommand.Port {
	base := routeFromToolContext(tc)
	return &watchcommand.EnginePort{
		Engine:  q.engine,
		Arbiter: q.arbiter,
		Route:   base,
		RouteFunc: func(ctx context.Context) (queryengine.RouteContext, error) {
			return q.recipients.route(ctx, base)
		},
		RecordsDB:   tc.Host.Databases != nil,
		Destination: "session_wake",
		Shown:       tc.Effects.Out.AddShownFire,
	}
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
func (b *serveBuilder) followProjectFiles(ctx context.Context, projectID string) (release func()) {
	release = b.server.ProjectLiveness.ClaimWorkspace(projectID)
	if b.server.Server != nil {
		b.server.Server.Sources.Watch.ScheduleSourceWatch(ctx, projectID)
	}
	return release
}

const (
	sourceCatalogStore  = "source_catalog"
	repositoryStore     = "repository"
	repositoryRefsStore = "repository_refs"
)

// observedStoresForEvent lists the observed stores an event advances.
func observedStoresForEvent(event wire.EventEnvelope) []string {
	return slices.DeleteFunc(observedStores(), func(store string) bool {
		return !eventTopicAdvancesObservedStore(event.Topic, store) || store == repositoryRefsStore && changesOnlyFiles(event)
	})
}

// observedStores lists the stores the catalog's watch contracts observe through
// events.
func observedStores() []string {
	var stores []string
	for _, rel := range recordrelations.All() {
		if rel.Watch == nil {
			continue
		}
		for _, inp := range rel.Watch.RevisionInputs {
			if inp.Contract == recordrelations.WatchContractObserved && !slices.Contains(stores, inp.Store) {
				stores = append(stores, inp.Store)
			}
		}
	}
	return stores
}

// eventTopicChangesVisibility reports whether an event may change what a
// session's reader may see: its own record, the roots of its project or the
// grants and rules in the settings.
func eventTopicChangesVisibility(topic wire.EventTopic) bool {
	return topic == wire.EventTopicSession || topic == wire.EventTopicProject || topic == wire.EventTopicSettings
}

func eventTopicAdvancesObservedStore(topic wire.EventTopic, store string) bool {
	switch store {
	case "process_registry":
		return topic == wire.EventTopicProcess || topic == wire.EventTopicProjectBackground
	case "endpoint_prober":
		return topic == wire.EventTopicProcess || topic == wire.EventTopicProjectBackground || topic == wire.EventTopicPreview
	case sourceCatalogStore:
		return topic == wire.EventTopicSourceChanged || topic == wire.EventTopicSourceOperation || topic == wire.EventTopicSourceIndex
	case repositoryStore:
		return topic == wire.EventTopicSourceChanged || topic == wire.EventTopicSourceOperation || topic == wire.EventTopicEditorDocument
	case repositoryRefsStore:
		return topic == wire.EventTopicSourceChanged || topic == wire.EventTopicSourceOperation
	default:
		return false
	}
}

// watchKeys holds the root key of the hashes that change watches keep. The key
// outlives the host, as the hashes do.
type watchKeys struct {
	directory string

	mu  sync.Mutex
	key []byte
}

func (k *watchKeys) HostWatchKey(ctx context.Context) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.key == nil {
		key, err := credentialstore.DeviceKey(ctx, k.directory, credentialstore.NamespaceWatchKeys)
		if err != nil {
			return nil, fmt.Errorf("read the watch key: %w", err)
		}
		k.key = key
	}
	return slices.Clone(k.key), nil
}

func newWatchCatalog() *queryengine.RecordRelationsCatalog {
	return queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
		Kinds: map[recordrelations.Name][]sqlshape.KindSpec{recordrelations.Events: eventKinds()},
	})
}

func eventKinds() []sqlshape.KindSpec {
	var out []sqlshape.KindSpec
	for kind, event := range questionledgers.EventKindSpecs() {
		spec := sqlshape.KindSpec{Kind: kind}
		for column, filled := range map[string]bool{
			"task_id": event.HasTaskID, "requirement_id": event.HasRequirementID, "task_outcome": event.HasTaskOutcome,
			"requirement_state": event.HasRequirementState,
		} {
			if !filled {
				spec.InapplicableColumns = append(spec.InapplicableColumns, column)
			}
		}
		out = append(out, spec)
	}
	return out
}
