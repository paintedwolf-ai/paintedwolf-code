package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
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
		hostDBPath:  b.storage.Path,
		catalog:     catalog,
		liveResolve: b.resolveLiveWatchRoute,
	})
	keyProvider := newAppWatchKeyProvider(b.identity.Token)

	engine := queryengine.NewEngine(queryengine.Config{
		Clock:             watch.RealClock{},
		Catalog:           catalog,
		Evaluator:         evaluator,
		KeyProvider:       keyProvider,
		Store:             store,
		RetainedStore:     retained,
		Arbiter:           arbiter,
		LiveRouteResolver: b.resolveLiveWatchRoute,
	})

	if b.execution.Host != nil && b.execution.Host.Commands != nil {
		b.execution.Host.Commands.SetWatchBuiltins(func(tc tools.ToolContext) command.WatchBuiltinPort {
			// Register any live database frame entries for this session's bound operands.
			if tc.Host.Databases != nil {
				ns := tc.Host.Databases.Namespace()
				for _, entry := range tc.Host.Databases.Entries() {
					if entry.Name == "" {
						continue
					}
					if entry.Records() && b.storage.Path != "" {
						evaluator.BindDatabase(tc.Identity.SessionID, "$db/"+entry.Name, b.storage.Path)
						evaluator.BindDatabase(tc.Identity.SessionID, entry.Name, b.storage.Path)
						continue
					}
					if ns != "" {
						dbPath := filepath.Join(ns, entry.Name)
						evaluator.BindDatabase(tc.Identity.SessionID, "$db/"+entry.Name, dbPath)
						evaluator.BindDatabase(tc.Identity.SessionID, entry.Name, dbPath)
					}
				}
			}
			baseRoute := routeFromToolContext(tc)
			return &command.EngineWatchPort{
				Engine:  engine,
				Arbiter: arbiter,
				Route:   baseRoute,
				RouteFunc: func(ctx context.Context) (queryengine.RouteContext, error) {
					return b.resolveLiveWatchRouteForBase(ctx, baseRoute)
				},
				RecordsDB:   tc.Host.Databases != nil || b.storage.Path != "",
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
	// and stepping the scheduler without manual stimulation.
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
		go func() {
			defer close(done)
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			drainAndStep := func() {
				if rows, err := store.DrainWakeWork(pumpCtx, 512); err == nil {
					for _, wr := range rows {
						engine.SignalAdvance(queryengine.AdvanceEvent{
							Kind:           queryengine.AdvanceKind(wr.AdvanceKind),
							Store:          queryengine.StoreKey{Store: wr.Store, Table: wr.Table},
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

// resolveLiveWatchRoute resolves live principal, grants, profile, workspace,
// root incarnation, and visibility at every disclosure boundary, distinguishing
// transient outages (ErrAuthorityOutage) from durable revocation (ErrAuthorityRevoked).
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
	out := base

	// 1. Live session: principal, profile, mode/grants, active workspace.
	if b.storage.Sessions != nil && b.storage.Sessions.Sessions != nil {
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
		if b.storage.Projects != nil && out.ProjectID != "" {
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

		// 3. Live screening / redaction generation.
		var screenGen string
		if b.security != nil && b.security.Matcher != nil {
			screenGen = b.security.Matcher.CatalogVersion()
		}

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
		)
	}

	if out.VisibilityFingerprint == "" {
		return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
	}
	return out, nil
}

func computeLiveVisibilityFingerprint(
	projectID, sessionID, principalID, ownerID, role, posture, mode, workspaceID, workspacePath, screenGen string,
	rootParts []string,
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
		VisibilityFingerprint: computeLiveVisibilityFingerprint(tc.Identity.ProjectID, tc.Identity.SessionID, "", ownerID, tc.ProfileID(), "", mode, tc.Source.ActiveRootID, tc.ActiveRootPath(), "", rootParts),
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
