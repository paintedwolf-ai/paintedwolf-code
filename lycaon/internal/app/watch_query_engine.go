package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (b *serveBuilder) wireWatchQueryEngine() (*queryengine.Engine, error) {
	if b.storage.Database == nil {
		return nil, nil
	}
	catalog := newWatchCatalog()
	// Fail closed: missing secret-screening authority must NEVER permit unscreened retention.
	screenFn := func(ctx context.Context, text string) (string, error) {
		if b.security == nil || b.security.Matcher == nil {
			return "", queryengine.ErrScreeningUnavailable
		}
		return b.security.Matcher.RedactString(ctx, text), nil
	}
	retained := queryengine.NewSQLRetainedBodyStoreStrict(b.storage.Database, nil, screenFn)
	store := queryengine.NewSQLStoreWithRetained(b.storage.Database, retained)
	// A fire asks for its turn once it is offered, and again when a wait that
	// held it ended.
	ask := func(sessionID string) {
		if b.sessions != nil && b.sessions.Manager != nil {
			b.sessions.Manager.Coordinator.Owed.Ask(context.Background(), sessionID)
		}
	}
	arbiter := queryengine.NewSQLDeliveryArbiter(b.storage.Database, retained, func(env queryengine.DeliveryEnvelope) { ask(env.RecipientSessionID) })
	arbiter.OnRelease(ask)

	clock := watch.RealClock{}
	evaluator := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:      b.storage.Database,
		clock:       clock,
		catalog:     catalog,
		open:        b.openWatchSource,
		liveResolve: b.resolveLiveWatchRoute,
	})

	pump := &watchQueryPump{store: store, evaluator: evaluator, arbiter: arbiter, wake: make(chan struct{}, 1)}
	engine := queryengine.NewEngine(queryengine.Config{
		OnScheduled:       pump.signal,
		Clock:             clock,
		Catalog:           catalog,
		Evaluator:         evaluator,
		KeyProvider:       &watchKeys{directory: b.storage.Directory},
		Store:             store,
		Arbiter:           arbiter,
		LiveRouteResolver: b.resolveLiveWatchRoute,
	})

	if b.execution.Host != nil && b.execution.Host.Commands != nil {
		b.execution.Host.Commands.SetWatchBuiltins(func(tc tools.ToolContext) command.WatchBuiltinPort {
			baseRoute := routeFromToolContext(tc)
			return &command.EngineWatchPort{
				Engine:  engine,
				Arbiter: arbiter,
				Route:   baseRoute,
				RouteFunc: func(ctx context.Context) (queryengine.RouteContext, error) {
					return b.resolveLiveWatchRouteForBase(ctx, baseRoute)
				},
				RecordsDB:   tc.Host.Databases != nil,
				Destination: "session_wake",
				Shown:       tc.Effects.Out.AddShownFire,
			}
		})
		b.execution.Host.Commands.SetProgramMaxSleep(func(ctx context.Context, sessionID string) time.Duration {
			limits := b.settings.SessionLimits
			if b.sessions != nil && b.sessions.Manager != nil {
				if sess, err := b.storage.Sessions.Sessions.Get(ctx, sessionID); err == nil {
					limits = b.sessions.Manager.Limits.Effective(ctx, sess)
				}
			}
			return limits.CoordinatorMaxSleep()
		})
	}

	if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.Coordinator.Owed != nil {
		b.sessions.Manager.Coordinator.Owed.Unread = arbiter.Waiting
	}

	pump.engine = engine
	if b.events != nil {
		pump.hub = b.events.Hub
	}
	b.storage.SetWatchWakeHintHandler(func([]db.WakeHintEntry) { pump.signal() })
	evaluator.OnObserved(func(store, sessionID string) {
		engine.SignalAdvance(queryengine.AdvanceEvent{Kind: queryengine.AdvanceObserved, Store: queryengine.StoreKey{Store: store}, SessionID: sessionID})
	})
	b.watchQueries = pump

	return engine, nil
}

// newWatchCatalog presents the record relations as watch sources.
func newWatchCatalog() *queryengine.RecordRelationsCatalog {
	return queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
		Kinds: map[recordrelations.Name][]sqlshape.KindSpec{recordrelations.Events: eventKinds()},
	})
}

// eventKinds lists the kinds of the event ledger with the columns that each
// leaves empty.
func eventKinds() []sqlshape.KindSpec {
	var out []sqlshape.KindSpec
	for kind, event := range questionledgers.EventKindSpecs() {
		spec := sqlshape.KindSpec{Kind: kind}
		for column, filled := range map[string]bool{
			"task_id": event.HasTaskID, "requirement_id": event.HasRequirementID, "task_outcome": event.HasTaskOutcome,
			"requirement_state": event.HasRequirementState, "reason": event.HasReason,
		} {
			if !filled {
				spec.InapplicableColumns = append(spec.InapplicableColumns, column)
			}
		}
		out = append(out, spec)
	}
	return out
}

// observedStoresForEvent lists the observed stores an event advances.
func observedStoresForEvent(topic wire.EventTopic) []string {
	return slices.DeleteFunc(observedStores(), func(store string) bool { return !eventTopicAdvancesObservedStore(topic, store) })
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

func eventTopicAdvancesObservedStore(topic wire.EventTopic, store string) bool {
	switch store {
	case "process_registry":
		return topic == wire.EventTopicProcess || topic == wire.EventTopicProjectBackground
	case "endpoint_prober":
		return topic == wire.EventTopicProcess || topic == wire.EventTopicProjectBackground || topic == wire.EventTopicPreview
	case "source_catalog":
		return topic == wire.EventTopicSourceChanged || topic == wire.EventTopicSourceOperation || topic == wire.EventTopicSourceIndex
	case "repository":
		return topic == wire.EventTopicSourceChanged || topic == wire.EventTopicSourceOperation
	default:
		return false
	}
}

// resolveLiveWatchRoute resolves live principal, effective profile grants,
// workspace, root incarnation, and visibility at every disclosure boundary,
// distinguishing transient outages (ErrAuthorityOutage) from durable revocation
// (ErrAuthorityRevoked). It NEVER retains a stored fingerprint when any
// authority owner is absent.
func (b *serveBuilder) resolveLiveWatchRoute(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error) {
	if sub == nil {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
	}
	return b.resolveLiveWatchRouteForBase(ctx, sub.Route)
}

func (b *serveBuilder) resolveLiveWatchRouteForBase(ctx context.Context, base queryengine.RouteContext) (queryengine.RouteContext, error) {
	if base.SessionID == "" || base.OwnerID == "" {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
	}
	if b.security == nil || b.security.Matcher == nil {
		return queryengine.RouteContext{}, fmt.Errorf("%w: screening authority unavailable", queryengine.ErrAuthorityOutage)
	}

	out := base
	out.VisibilityFingerprint = ""

	// 1. Live session: principal, agent/profile, mode/posture, active workspace.
	sess, err := b.watchSession(ctx, base.SessionID)
	if err != nil {
		return queryengine.RouteContext{}, err
	}
	if sess.ProjectID != "" && base.ProjectID != "" && sess.ProjectID != base.ProjectID {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
	}
	if sess.ProjectID != "" {
		out.ProjectID = sess.ProjectID
	}
	if sess.AgentType != "" {
		out.Role = sess.AgentType
	}
	if sess.WorkspaceRootID != "" {
		out.WorkspaceID = sess.WorkspaceRootID
	}

	// 2. Live project: roots + root incarnation (RootsGeneration).
	var rootFingerprintParts []string
	if out.ProjectID != "" {
		if b.storage.Projects == nil {
			return queryengine.RouteContext{}, fmt.Errorf("%w: project registry unavailable", queryengine.ErrAuthorityOutage)
		}
		proj, pErr := b.storage.Projects.Get(ctx, out.ProjectID)
		if pErr != nil {
			if errors.Is(pErr, sql.ErrNoRows) || errors.Is(pErr, project.ErrNotFound) {
				return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
			}
			return queryengine.RouteContext{}, fmt.Errorf("%w: project lookup: %v", queryengine.ErrAuthorityOutage, pErr)
		}
		if proj == nil || proj.ID != out.ProjectID {
			return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
		}
		rootFingerprintParts = append(rootFingerprintParts, "roots_gen="+strconv.Itoa(proj.RootsGeneration))
		rootIDs := make([]string, 0, len(proj.Roots))
		for _, r := range proj.Roots {
			rootIDs = append(rootIDs, r.ID+"="+r.Path)
		}
		slices.Sort(rootIDs)
		rootFingerprintParts = append(rootFingerprintParts, rootIDs...)
	}

	// 3. Live effective profile grants & visibility owner (Boundary / Executor.Metadata).
	profileID := b.watchProfile(sess, base)
	reach, ok, gErr := b.resolveEffectiveProfileReach(ctx, sess.ID, profileID)
	if gErr != nil {
		return queryengine.RouteContext{}, gErr
	}
	if !ok {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
	}
	grantParts := formatReachFingerprintParts(profileID, reach)

	// 4. Live screening / redaction generation.
	screenGen := b.security.Matcher.CatalogVersion()

	out.VisibilityFingerprint = computeLiveVisibilityFingerprint(
		out.ProjectID,
		sess.ID,
		sess.OwnerPersonID,
		out.OwnerID,
		out.Role,
		out.WorkspaceID,
		sess.WorkspacePath,
		screenGen,
		rootFingerprintParts,
		grantParts,
	)
	if out.VisibilityFingerprint == "" {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
	}
	return out, nil
}

func (b *serveBuilder) resolveEffectiveProfileReach(ctx context.Context, sessionID, profileID string) (recordrelations.Reach, bool, error) {
	if b.execution.Host != nil && b.execution.Host.Boundary != nil {
		reach, ok := b.execution.Host.Boundary.ProfileRecordsReach(ctx, sessionID, profileID, recordrelations.Topology{})
		return reach, ok, nil
	}
	if b.execution.Host != nil && b.execution.Host.Executor != nil && b.execution.Host.Executor.Metadata != nil {
		reach, ok := b.execution.Host.Executor.Metadata.ProfileRecordsReach(ctx, sessionID, profileID, recordrelations.Topology{})
		return reach, ok, nil
	}
	return recordrelations.Reach{}, false, fmt.Errorf("%w: effective profile grant owner unavailable", queryengine.ErrAuthorityOutage)
}

func formatReachFingerprintParts(profileID string, reach recordrelations.Reach) []string {
	parts := []string{
		"profile=" + profileID,
		"scope=" + string(reach.CommandScope),
		"cmd_exec=" + strconv.FormatBool(reach.CommandExecution),
		"loopback=" + strconv.FormatBool(reach.LoopbackProbe),
	}
	kinds := make([]string, 0, len(reach.Kinds))
	for k, allowed := range reach.Kinds {
		if allowed {
			kinds = append(kinds, "kind:"+string(k))
		}
	}
	slices.Sort(kinds)
	parts = append(parts, kinds...)

	askKinds := make([]string, 0, len(reach.AskKinds))
	for k, asked := range reach.AskKinds {
		if asked {
			askKinds = append(askKinds, "ask:"+string(k))
		}
	}
	slices.Sort(askKinds)
	parts = append(parts, askKinds...)

	rootRels := slices.Clone(reach.RootRelations)
	slices.Sort(rootRels)
	for _, r := range rootRels {
		parts = append(parts, "root_rel:"+r)
	}
	return parts
}

func computeLiveVisibilityFingerprint(
	projectID, sessionID, principalID, ownerID, role, workspaceID, workspacePath, screenGen string,
	rootParts, grantParts []string,
) string {
	h := sha256.New()
	for _, part := range []string{
		projectID, sessionID, principalID, ownerID, role, workspaceID, workspacePath, screenGen,
	} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	for _, rp := range rootParts {
		h.Write([]byte(rp))
		h.Write([]byte{0})
	}
	h.Write([]byte{1})
	for _, gp := range grantParts {
		h.Write([]byte(gp))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func routeFromToolContext(tc tools.ToolContext) queryengine.RouteContext {
	ownerID := tc.Identity.WorkerJobID
	if ownerID == "" {
		ownerID = tc.Identity.SessionID
	}
	rootParts := make([]string, 0, len(tc.Source.Roots))
	for _, r := range tc.Source.Roots {
		rootParts = append(rootParts, r.ID+"="+r.Path)
	}
	slices.Sort(rootParts)
	return queryengine.RouteContext{
		ProjectID:             tc.Identity.ProjectID,
		SessionID:             tc.Identity.SessionID,
		OwnerID:               ownerID,
		Role:                  tc.ProfileID(),
		VisibilityFingerprint: computeLiveVisibilityFingerprint(tc.Identity.ProjectID, tc.Identity.SessionID, "", ownerID, tc.ProfileID(), tc.Source.ActiveRootID, tc.ActiveRootPath(), "", rootParts, nil),
		WorkspaceID:           tc.Source.ActiveRootID,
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
