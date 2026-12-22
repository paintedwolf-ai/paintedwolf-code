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
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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

	// Wire the live managed database owner (workspace.Frame + toolhost.NewReadOnlyDatabaseBroker
	// + authoritative projected RecordReaders + live Reach) on both registration and recovery.
	evaluator := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:      b.storage.Database,
		catalog:     catalog,
		binder:      b.openLiveWatchBinding,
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

		// Wire real production observed-advance producer from the host event hub,
		// driven by the owning relation/store contracts declared in recordrelations.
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
					recordKeys, rootStores := observedContractsForEvent(env.Topic)
					for _, key := range recordKeys {
						evaluator.NotifyObservedAdvance(key, seq)
					}
					for _, rootStore := range rootStores {
						evaluator.NotifyObservedStore(rootStore, seq)
					}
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

// observedContractsForEvent derives observed StoreKeys and root-scoped stores
// directly from the Watch.RevisionInputs contracts declared in recordrelations.All().
func observedContractsForEvent(topic wire.EventTopic) (recordKeys []queryengine.StoreKey, rootStores []string) {
	seenKey := map[queryengine.StoreKey]bool{}
	seenStore := map[string]bool{}
	for _, rel := range recordrelations.All() {
		if rel.Watch == nil {
			continue
		}
		for _, inp := range rel.Watch.RevisionInputs {
			if inp.Contract != recordrelations.WatchContractObserved || inp.Store == "" {
				continue
			}
			if !eventTopicAdvancesObservedStore(topic, inp.Store) {
				continue
			}
			if rel.Database == "root" {
				if !seenStore[inp.Store] {
					seenStore[inp.Store] = true
					rootStores = append(rootStores, inp.Store)
				}
				continue
			}
			k := queryengine.StoreKey{
				Database: "$db/records.db",
				Store:    inp.Store,
				Table:    inp.Table,
			}
			if !seenKey[k] {
				seenKey[k] = true
				recordKeys = append(recordKeys, k)
			}
		}
	}
	return recordKeys, rootStores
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

// openLiveWatchBinding acquires a live managed database binding directly from
// the session workspace owner (b.sessions.Manager.Workspace.DatabaseFrame) and
// constructs the exact same read-only broker (toolhost.NewReadOnlyDatabaseBroker)
// used by ordinary managed sqlite3 and Portable Python reads — sharing the same
// survey.DatabaseView, graph.NewScopedSource, reachBroker, and authoritative
// projected RecordReaders on both registration and recovery.
func (b *serveBuilder) openLiveWatchBinding(ctx context.Context, route queryengine.RouteContext, operand string) (*WatchDatabaseBinding, error) {
	if b.storage.Sessions == nil || b.storage.Sessions.Sessions == nil {
		return nil, fmt.Errorf("%w: session store unavailable", queryengine.ErrAuthorityOutage)
	}
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Workspace == nil {
		return nil, fmt.Errorf("%w: workspace database owner unavailable", queryengine.ErrAuthorityOutage)
	}
	if b.execution.Host == nil || b.execution.Host.Boundary == nil {
		return nil, fmt.Errorf("%w: boundary owner unavailable", queryengine.ErrAuthorityOutage)
	}
	sess, err := b.storage.Sessions.Sessions.Get(ctx, route.SessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, sessionstore.ErrSessionNotFound) {
			return nil, queryengine.ErrAuthorityRevoked
		}
		return nil, fmt.Errorf("%w: session lookup: %v", queryengine.ErrAuthorityOutage, err)
	}
	if sess == nil || sess.ID != route.SessionID {
		return nil, queryengine.ErrAuthorityRevoked
	}

	var agentResolver profiles.AgentProfileResolver
	if b.agents.Registry != nil {
		agentResolver = b.agents.Registry
	}
	profileID := profiles.ResolveToolProfile(sess, agentResolver, "")
	if sess.AgentType == "" && route.Role != "" {
		profileID = route.Role
	}

	// Resolve live project roots and visible-root topology for this session.
	var sourceRoots []projectroot.RootRef
	visibleRoots := map[string]bool{}
	rootPathByID := map[string]string{}
	if b.storage.Projects != nil && sess.ProjectID != "" {
		proj, pErr := b.storage.Projects.Get(ctx, sess.ProjectID)
		if pErr != nil {
			if errors.Is(pErr, sql.ErrNoRows) || errors.Is(pErr, project.ErrNotFound) {
				return nil, queryengine.ErrAuthorityRevoked
			}
			return nil, fmt.Errorf("%w: project lookup: %v", queryengine.ErrAuthorityOutage, pErr)
		}
		if proj != nil {
			for _, r := range proj.Roots {
				outside := r.Kind == project.RootKindOutside
				sourceRoots = append(sourceRoots, projectroot.RootRef{
					ID:      r.ID,
					Label:   r.Label,
					Path:    r.Path,
					Outside: outside,
				})
				if !outside && r.ID != "" {
					visibleRoots[r.ID] = true
					rootPathByID[r.ID] = r.Path
				}
			}
		}
	}

	top := recordrelations.Topology{
		SessionID:    sess.ID,
		IsWorker:     sess.ParentSessionID != "",
		VisibleRoots: visibleRoots,
	}
	reach, ok := b.execution.Host.Boundary.RecordsReach(ctx, sess.ID, profileID, nil, nil, top)
	if !ok {
		return nil, queryengine.ErrAuthorityRevoked
	}

	frame := b.sessions.Manager.Workspace.DatabaseFrame(ctx, sess, profileID)
	if frame == nil {
		return nil, fmt.Errorf("managed database frame unavailable for session %q", sess.ID)
	}
	name := strings.TrimPrefix(strings.TrimSpace(operand), "$db/")
	entry, err := frame.Lookup(name)
	if err != nil {
		return nil, fmt.Errorf("operand %q not authorized in live workspace frame: %w", operand, err)
	}
	if err := frame.Guard(ctx, []string{entry.Key}, func() error { return nil }); err != nil {
		return nil, fmt.Errorf("workspace frame guard failed for %q: %w", operand, err)
	}

	// Map each frame entry's lease key to its authorized root ID and real path.
	rootByKey := map[string]projectroot.RootRef{}
	for _, fe := range frame.Entries() {
		if rid := fe.RootID(); rid != "" {
			if p, ok := rootPathByID[rid]; ok {
				rootByKey[fe.Key] = projectroot.RootRef{ID: rid, Path: p}
			}
		}
	}

	readers := b.authoritativeRecordReaders(sess, reach)
	rootReaders := func(rootKey string) *recordrelations.Readers {
		ref, found := rootByKey[rootKey]
		if !found {
			return nil
		}
		return b.authoritativeRootRecordReaders(sess, ref.ID, ref.Path, reach)
	}

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID:   sess.ProjectID,
			SessionID:   sess.ID,
			ToolProfile: profileID,
		},
		Source: tools.InvocationSource{
			Roots:        sourceRoots,
			ActiveRootID: sess.WorkspaceRootID,
			ReadOnly:     true,
		},
		Host: tools.InvocationHost{
			Databases:         frame,
			RecordReaders:     readers,
			RootRecordReaders: rootReaders,
		},
	}

	limits, lErr := toolcontract.CatalogProgramMemoryLimits()
	if lErr != nil {
		return nil, lErr
	}
	mem, mErr := toolcontract.NewProgramMemory(limits)
	if mErr != nil {
		return nil, mErr
	}
	budget := projectpaths.DatabaseBudget{Memory: mem}
	leaseID := fmt.Sprintf("%s/%s@%d", frame.Namespace(), entry.Key, frame.Epoch())

	broker, err := toolhost.NewReadOnlyDatabaseBroker(
		ctx,
		tc,
		b.execution.Host.Boundary,
		nil,
		mem,
		frame,
		sourceparse.New(),
		budget,
		"watch:"+leaseID,
	)
	if err != nil {
		return nil, fmt.Errorf("managed database broker for %q: %w", operand, err)
	}

	return &WatchDatabaseBinding{
		Operand:      operand,
		AttachmentID: leaseID,
		FrameDir:     projectpaths.DatabaseDir(tc),
		EntryName:    entry.Name,
		Broker:       broker,
		Budget:       budget,
		ValidateLease: func(vCtx context.Context) error {
			return frame.Guard(vCtx, []string{entry.Key}, func() error { return nil })
		},
		Complete: true,
	}, nil
}

// authoritativeRecordReaders projects records directly from their owning stores
// (findings, messages, sourceledger) under the live session scope and effective
// recordrelations.Reach — never inventing synthetic rows or crossing grants.
func (b *serveBuilder) authoritativeRecordReaders(sess *wire.Session, reach recordrelations.Reach) *recordrelations.Readers {
	return &recordrelations.Readers{
		SharedFindings: func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.SharedFindingsRow, error) {
			if b.storage.Database == nil || sess == nil || !reach.Kinds[recordrelations.CoordinationKind] {
				return nil, nil
			}
			rows, err := b.storage.Database.QueryContext(ctx,
				`SELECT id, agent, summary, body, ref, created_at FROM findings WHERE session_id = ?1 ORDER BY id ASC`,
				sess.ID,
			)
			if err != nil {
				return nil, err
			}
			defer func() { _ = rows.Close() }()
			var out []recordrelations.SharedFindingsRow
			for rows.Next() {
				var id int64
				var agent, summary, body, ref, createdAt string
				if err := rows.Scan(&id, &agent, &summary, &body, &ref, &createdAt); err != nil {
					return nil, err
				}
				aCopy := agent
				rCopy := ref
				out = append(out, recordrelations.SharedFindingsRow{
					FindingId: strconv.FormatInt(id, 10),
					Seq:       id,
					Agent:     &aCopy,
					Summary:   summary,
					Body:      body,
					Ref:       &rCopy,
					CreatedAt: createdAt,
				})
			}
			return out, rows.Err()
		},
		Messages: func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.MessagesRow, error) {
			if b.storage.Database == nil || sess == nil || !reach.Kinds[recordrelations.SessionKind] {
				return nil, nil
			}
			rows, err := b.storage.Database.QueryContext(ctx,
				`SELECT id, ord, role, kind, content, created_at FROM messages WHERE session_id = ?1 ORDER BY ord ASC`,
				sess.ID,
			)
			if err != nil {
				return nil, err
			}
			defer func() { _ = rows.Close() }()
			var out []recordrelations.MessagesRow
			for rows.Next() {
				var id, role, kind, content, createdAt string
				var ord int64
				if err := rows.Scan(&id, &ord, &role, &kind, &content, &createdAt); err != nil {
					return nil, err
				}
				var kindPtr *string
				if kind != "" {
					k := kind
					kindPtr = &k
				}
				out = append(out, recordrelations.MessagesRow{
					MessageId: id,
					Ord:       ord,
					Role:      role,
					Kind:      kindPtr,
					CreatedAt: createdAt,
					SourceSeq: ord,
					Body:      content,
				})
			}
			return out, rows.Err()
		},
		SourceChanges: func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.SourceChangesRow, error) {
			if b.storage.SourceLedger == nil || b.storage.SourceLedger.Walk == nil || sess == nil || sess.ProjectID == "" || !reach.Kinds[recordrelations.RootKind] {
				return nil, nil
			}
			walkRes, err := b.storage.SourceLedger.Walk.QueryWalk(
				ctx,
				sess.ProjectID,
				sourceledger.Baseline{
					Kind:               sourceledger.BaselineSession,
					SessionID:          sess.ID,
					WithOutsideChanges: true,
				},
				500,
				0,
				sourceledger.CommitLens{},
			)
			if err != nil {
				return nil, err
			}
			var out []recordrelations.SourceChangesRow
			for _, wf := range walkRes.Files {
				if wf.RootID != "" && len(reach.Topology.VisibleRoots) > 0 && !reach.Topology.VisibleRoots[wf.RootID] {
					continue
				}
				for _, eff := range wf.Effects {
					actor := eff.ActorLabel
					if actor == "" {
						actor = string(eff.Origin)
					}
					var rootPtr, causePtr, fromPathPtr, toolPtr, verPtr, parentVerPtr, workerPtr *string
					var turnPtr *int64
					if eff.RootID != "" {
						v := eff.RootID
						rootPtr = &v
					}
					if eff.Cause != "" {
						v := eff.Cause
						causePtr = &v
					}
					if eff.FromPath != "" {
						v := eff.FromPath
						fromPathPtr = &v
					}
					if eff.ToolName != "" {
						v := eff.ToolName
						toolPtr = &v
					}
					if eff.AfterVersionID != "" {
						v := eff.AfterVersionID
						verPtr = &v
					}
					if eff.BeforeVersionID != "" {
						v := eff.BeforeVersionID
						parentVerPtr = &v
					}
					if eff.JobID != "" {
						v := eff.JobID
						workerPtr = &v
					}
					if eff.Turn > 0 {
						t := int64(eff.Turn)
						turnPtr = &t
					}
					out = append(out, recordrelations.SourceChangesRow{
						Ordinal:         eff.Ordinal,
						RootId:          rootPtr,
						Path:            eff.Path,
						Actor:           actor,
						EffectKind:      string(eff.Op),
						Turn:            turnPtr,
						Tool:            toolPtr,
						Cause:           causePtr,
						FromPath:        fromPathPtr,
						VersionId:       verPtr,
						ParentVersionId: parentVerPtr,
						WorkerId:        workerPtr,
						Timestamp:       eff.TS.UTC().Format(time.RFC3339Nano),
					})
				}
			}
			return out, nil
		},
	}
}

// authoritativeRootRecordReaders reads real git refs directly from the
// authorized root's on-disk git repository via gitexec — never fabricating refs.
func (b *serveBuilder) authoritativeRootRecordReaders(sess *wire.Session, rootID, rootPath string, reach recordrelations.Reach) *recordrelations.Readers {
	return &recordrelations.Readers{
		GitRefs: func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.GitRefsRow, error) {
			if sess == nil || rootID == "" || rootPath == "" || !reach.Kinds[recordrelations.RootKind] {
				return nil, nil
			}
			if len(reach.Topology.VisibleRoots) > 0 && !reach.Topology.VisibleRoots[rootID] {
				return nil, nil
			}
			headRef := ""
			if headOut, code, err := gitexec.Run(ctx, rootPath, []string{"symbolic-ref", "--quiet", "HEAD"}, gitexec.Opts{}); err == nil && code == 0 {
				headRef = strings.TrimSpace(string(headOut))
			}
			outBytes, code, err := gitexec.Run(ctx, rootPath, []string{"for-each-ref", "--format=%(refname)\t%(objectname)", "refs/heads", "refs/tags", "refs/remotes"}, gitexec.Opts{})
			if err != nil || code != 0 {
				return nil, nil
			}
			var out []recordrelations.GitRefsRow
			for _, line := range strings.Split(strings.TrimSpace(string(outBytes)), "\n") {
				if line == "" {
					continue
				}
				refName, sha, ok := strings.Cut(line, "\t")
				if !ok || refName == "" || sha == "" {
					continue
				}
				kind := "other"
				switch {
				case strings.HasPrefix(refName, "refs/heads/"):
					kind = "branch"
				case strings.HasPrefix(refName, "refs/tags/"):
					kind = "tag"
				case strings.HasPrefix(refName, "refs/remotes/"):
					kind = "remote"
				}
				var isHead int64
				if headRef != "" && refName == headRef {
					isHead = 1
				}
				out = append(out, recordrelations.GitRefsRow{
					Name:   refName,
					Kind:   kind,
					Sha:    sha,
					IsHead: isHead,
				})
			}
			return out, nil
		},
	}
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
