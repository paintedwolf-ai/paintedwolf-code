package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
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
	catalog := queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
		DeliveryEffects: map[string][]sqlshape.DeliveryEffect{
			"session_wake": {
				{Relation: "messages"},
				{Relation: "message_parts"},
				{Relation: "watches"},
				{Relation: "watch_history"},
			},
		},
	})
	// Fail closed: missing secret-screening authority must NEVER permit unscreened retention.
	screenFn := func(ctx context.Context, text string) (string, error) {
		if b.security == nil || b.security.Matcher == nil {
			return "", queryengine.ErrScreeningUnavailable
		}
		return b.security.Matcher.RedactString(ctx, text), nil
	}
	retained := queryengine.NewSQLRetainedBodyStoreStrict(b.storage.Database, nil, screenFn)
	store := queryengine.NewSQLStoreWithRetained(b.storage.Database, retained)
	arbiter := queryengine.NewSQLDeliveryArbiter(b.storage.Database, nil)

	evaluator := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:      b.storage.Database,
		catalog:     catalog,
		liveResolve: b.resolveLiveWatchRoute,
	})
	keyProvider := newAppWatchKeyProvider(b.identity.Token)

	engine := queryengine.NewEngine(queryengine.Config{
		Clock:               watch.RealClock{},
		Catalog:             catalog,
		Evaluator:           evaluator,
		KeyProvider:         keyProvider,
		Store:               store,
		RetainedStore:       retained,
		Arbiter:             arbiter,
		LiveRouteResolver:   b.resolveLiveWatchRoute,
		DefaultWakeDatabase: "$db/records.db",
	})

	if b.execution.Host != nil && b.execution.Host.Commands != nil {
		b.execution.Host.Commands.SetWatchBuiltins(func(tc tools.ToolContext) command.WatchBuiltinPort {
			// Register the live workspace.Frame as the managed operand owner;
			// NEVER bind raw b.storage.Path or filepath.Join(frame.Namespace(), ...).
			evaluator.RegisterSessionFrame(tc.Identity.SessionID, tc.Host.Databases)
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
			}
		})
		b.execution.Host.Commands.SetProgramMaxSleep(func(_ context.Context, _ string) time.Duration {
			sec := b.settings.SessionLimits.CoordinatorMaxSleepSec
			if sec <= 0 {
				return 0
			}
			return time.Duration(sec) * time.Second
		})
	}

	// Event-driven wake pump: WatchRevisions.OnWakeHint signals wakeCh on every
	// committed transactional write to a watched table, draining watch_wake_work
	// with preserved Database identity and stepping the scheduler without manual stimulation.
	wakeCh := make(chan struct{}, 1)
	signalWake := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}
	b.storage.SetWatchWakeHintHandler(func(_ []db.WakeHintEntry) {
		signalWake()
	})
	evaluator.SetObservedWakeHandler(func(storeKey queryengine.StoreKey, rev int64) {
		engine.SignalAdvance(queryengine.AdvanceEvent{
			Kind:     queryengine.AdvanceData,
			Store:    storeKey,
			Revision: rev,
		})
		signalWake()
	})

	if b.startup.ctx != nil && b.startup.resources != nil {
		pumpCtx, cancelPump := context.WithCancel(b.startup.ctx)
		done := make(chan struct{})

		// Wire real production observed-advance producer from the host event hub.
		var obsSeq atomic.Int64
		var eventCh <-chan wire.EventEnvelope
		var eventUnsub func()
		if b.events != nil && b.events.Hub != nil {
			if ch, unsub, err := b.events.Hub.Subscribe(pumpCtx, events.Subscription{
				Viewer: people.Person{ID: "watch-query-engine", Role: wire.PersonRoleOwner},
			}); err == nil {
				eventCh = ch
				eventUnsub = unsub
			}
		}

		go func() {
			defer close(done)
			defer func() {
				if eventUnsub != nil {
					eventUnsub()
				}
			}()
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			drainAndStep := func() {
				if rows, err := store.DrainWakeWork(pumpCtx, 512); err == nil {
					for _, wr := range rows {
						dbOp, storeName := wakeWorkTarget(wr.Store)
						engine.SignalAdvance(queryengine.AdvanceEvent{
							Kind:           queryengine.AdvanceKind(wr.AdvanceKind),
							Store:          queryengine.StoreKey{Database: dbOp, Store: storeName, Table: wr.Table},
							Revision:       wr.Revision,
							CausalWatchIDs: wr.CausalWatchIDs,
						})
					}
				}
				engine.StepDueDeadlines(pumpCtx)
				engine.StepScheduler(pumpCtx)
			}
			for {
				select {
				case <-pumpCtx.Done():
					return
				case env, ok := <-eventCh:
					if !ok {
						eventCh = nil
						continue
					}
					seq := obsSeq.Add(1)
					evaluator.NotifyObservedAdvance(queryengine.StoreKey{
						Database: "$db/records.db",
						Store:    "observed",
						Table:    string(env.Topic),
					}, seq)
				case <-wakeCh:
					drainAndStep()
				case <-ticker.C:
					drainAndStep()
				}
			}
		}()
		b.startup.resources.Track("watch-query-engine", 70, func(context.Context) error {
			b.storage.SetWatchWakeHintHandler(nil)
			cancelPump()
			<-done
			return nil
		})
	}

	return engine, nil
}

func wakeWorkTarget(rawStore string) (database, store string) {
	if strings.HasPrefix(rawStore, "$db/") {
		return rawStore, "main"
	}
	if rawStore == "" || strings.EqualFold(rawStore, "main") {
		return "$db/records.db", "main"
	}
	return rawStore, rawStore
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
	// Never retain a stored fingerprint when live authority owners are absent!
	if b.storage.Sessions == nil || b.storage.Sessions.Sessions == nil {
		return queryengine.RouteContext{}, fmt.Errorf("%w: session store unavailable", queryengine.ErrAuthorityOutage)
	}
	if b.security == nil || b.security.Matcher == nil {
		return queryengine.RouteContext{}, fmt.Errorf("%w: screening authority unavailable", queryengine.ErrAuthorityOutage)
	}

	out := base
	out.VisibilityFingerprint = ""

	// 1. Live session: principal, agent/profile, mode/posture, active workspace.
	sess, err := b.storage.Sessions.Sessions.Get(ctx, base.SessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, sessionstore.ErrSessionNotFound) {
			return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
		}
		return queryengine.RouteContext{}, fmt.Errorf("%w: session lookup: %v", queryengine.ErrAuthorityOutage, err)
	}
	if sess == nil || sess.ID != base.SessionID {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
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
	var agentResolver profiles.AgentProfileResolver
	if b.agents.Registry != nil {
		agentResolver = b.agents.Registry
	}
	profileID := profiles.ResolveToolProfile(sess, agentResolver, "")
	if sess.AgentType == "" && base.Role != "" {
		profileID = base.Role
	}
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
		string(sess.Posture),
		string(sess.Mode),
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
	projectID, sessionID, principalID, ownerID, role, posture, mode, workspaceID, workspacePath, screenGen string,
	rootParts, grantParts []string,
) string {
	h := sha256.New()
	for _, part := range []string{
		projectID, sessionID, principalID, ownerID, role, posture, mode, workspaceID, workspacePath, screenGen,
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
	mode := "rw"
	if tc.Source.ReadOnly {
		mode = "ro"
	} else if tc.Source.AskMode {
		mode = "ask"
	}
	return queryengine.RouteContext{
		ProjectID:             tc.Identity.ProjectID,
		SessionID:             tc.Identity.SessionID,
		OwnerID:               ownerID,
		Role:                  tc.ProfileID(),
		VisibilityFingerprint: computeLiveVisibilityFingerprint(tc.Identity.ProjectID, tc.Identity.SessionID, "", ownerID, tc.ProfileID(), "", mode, tc.Source.ActiveRootID, tc.ActiveRootPath(), "", rootParts, nil),
		WorkspaceID:           tc.Source.ActiveRootID,
	}
}

type appWatchKeyProvider struct {
	mu  sync.Mutex
	key []byte
}

func newAppWatchKeyProvider(token string) *appWatchKeyProvider {
	var key []byte
	if token != "" {
		sum := sha256.Sum256([]byte("paintedwolf-watch-root-v1:" + token))
		key = sum[:]
	} else {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	}
	return &appWatchKeyProvider{key: key}
}

func (p *appWatchKeyProvider) HostWatchKey() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.key) == 0 {
		return nil, errors.New("watch root key unavailable")
	}
	out := make([]byte, len(p.key))
	copy(out, p.key)
	return out, nil
}
