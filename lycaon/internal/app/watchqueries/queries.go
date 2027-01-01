package watchqueries

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/endpointprobe"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Config names what the queries of all sessions work on.
type Config struct {
	Database     *db.Store
	KeyDirectory string
	Recipients   *Recipients
	// Watches starts the turn of a fire, within its wake budget: once the fire is
	// offered, when a wait that held it ends, and when its subscription starts to
	// wake.
	Watches *watch.Store
	// Hub carries the events of stores that live in memory. Nil has none.
	Hub      events.ReplayHub
	Projects func(context.Context) ([]project.Project, error)
	// Follow keeps a project's files watched until release.
	Follow func(ctx context.Context, projectID string) (release func())
	// Probes observes the endpoints that waiting queries name. Nil observes none.
	Probes *endpointprobe.Prober
}

// New assembles the engine over one database.
func New(cfg Config) *Queries {
	clock := watch.RealClock{}
	catalog := newWatchCatalog()
	database, recipients, watches := cfg.Database, cfg.Recipients, cfg.Watches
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
	evaluated := newEvaluator(evaluatorConfig{clock: clock, hostDB: database, catalog: catalog, open: recipients.open, liveResolve: liveRoute, probes: cfg.Probes})
	queries := &Queries{
		store: store, evaluator: evaluated, arbiter: arbiter, recipients: recipients, wake: make(chan struct{}, 1),
		hub: cfg.Hub, projects: cfg.Projects, follow: cfg.Follow,
	}
	evaluated.followed.changed = queries.Noticed
	queries.engine = queryengine.NewEngine(queryengine.Config{
		OnScheduled:       queries.Wake,
		OnDeliverWake:     watches.OfferAmbientWake,
		Clock:             clock,
		Catalog:           catalog,
		Evaluator:         evaluated,
		KeyProvider:       &watchKeys{directory: cfg.KeyDirectory},
		Store:             store,
		Arbiter:           arbiter,
		LiveRouteResolver: liveRoute,
	})
	evaluated.OnObserved(func(part observedStore) {
		queries.engine.SignalAdvance(queryengine.AdvanceEvent{Kind: queryengine.AdvanceObserved, Store: queryengine.StoreKey{Root: part.root, Store: part.store}, ProjectID: part.project, SessionID: part.session})
	})
	return queries
}

// Engine evaluates the queries.
func (q *Queries) Engine() *queryengine.Engine { return q.engine }

// Arbiter holds the fires that wait to be told.
func (q *Queries) Arbiter() *queryengine.SQLDeliveryArbiter { return q.arbiter }

// Port is what the commands of one program may do with watched queries.
func (q *Queries) Port(tc tools.ToolContext) watchcommand.Port {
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

const (
	sourceCatalogStore  = "source_catalog"
	repositoryStore     = "repository"
	repositoryRefsStore = "repository_refs"
	endpointStore       = "endpoint_prober"
	commandStore        = "process_registry"
	commandOutputStore  = "command_output"
)

// EndpointChanged notes that an endpoint the session waits for answered
// otherwise than before.
func (q *Queries) EndpointChanged(projectID, sessionID string) {
	q.Noticed([]observedStore{{store: endpointStore, project: projectID, session: sessionID}})
}

// CommandChanged notes that a command of the session changed. Mere output only
// matters to what reads it, and to a repeating watch for silence that has fired
// and waits for the next write.
func (q *Queries) CommandChanged(sessionID string, beyondOutput bool) {
	q.Noticed([]observedStore{
		{store: commandOutputStore, session: sessionID},
		{store: commandStore, session: sessionID, rearms: !beyondOutput},
	})
}

// Screen redacts text that a watch is about to keep.
func (r *Recipients) Screen(ctx context.Context, text string) (string, error) {
	return r.screen(ctx, text)
}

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
