package app

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/app/deviceidentity"
	"github.com/lycaon/lycaon/internal/app/eventing"
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/security"
	appsessions "github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestVerticalOrdinaryAssemblyLiveManagedBindingsRebindRestartAndObservedHub(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.db")
	scratchDir := filepath.Join(dir, "scratch")
	rootDir := filepath.Join(dir, "repo-root")
	rootDir2 := filepath.Join(dir, "repo-root-2")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatalf("mkdir rootDir: %v", err)
	}
	if err := os.MkdirAll(rootDir2, 0o755); err != nil {
		t.Fatalf("mkdir rootDir2: %v", err)
	}

	// Initialize a REAL git repository in rootDir on a non-default branch
	// ('feature/watch-owner') with a real commit SHA (zero synthetic git refs!).
	runGit := func(dir string, args ...string) string {
		out, code, gErr := gitexec.Run(ctx, dir, args, gitexec.Opts{})
		if gErr != nil || code != 0 {
			t.Fatalf("git %v failed (code=%d err=%v): %s", args, code, gErr, string(out))
		}
		return string(out)
	}
	runGit(rootDir, "init")
	runGit(rootDir, "checkout", "-b", "feature/watch-owner")
	runGit(rootDir, "config", "user.email", "test@paintedwolf.ai")
	runGit(rootDir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(rootDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runGit(rootDir, "add", "README.md")
	runGit(rootDir, "commit", "-m", "initial commit")
	realHeadSHA := strings.TrimSpace(runGit(rootDir, "rev-parse", "HEAD"))
	if len(realHeadSHA) != 40 {
		t.Fatalf("expected 40-char real git HEAD SHA, got %q", realHeadSHA)
	}

	store, err := db.OpenWithOptions(ctx, dbPath, db.UpgradeHooks{}, db.StoreOptions{
		FastTestSync: true,
		WatchRevisions: &db.WatchRevisionConfig{
			StoreName:     "main",
			WatchedTables: map[string]bool{"findings": true},
		},
	})
	if err != nil {
		t.Fatalf("db.OpenWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	srcLedger := sourceledger.New(store, filepath.Join(dir, "source-content"), sourceledger.Timing{})

	sessions := sessionstore.NewSQL(store)
	projects := project.NewSQLRegistry(store)
	testdbseed.InsertProject(t, store, testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRoot(t, store, testdbseed.DefaultProjectID, rootDir)

	proj, err := projects.Get(ctx, testdbseed.DefaultProjectID)
	if err != nil || proj == nil || len(proj.Roots) == 0 {
		t.Fatalf("projects.Get: %+v err=%v", proj, err)
	}
	realRootID := ""
	for _, r := range proj.Roots {
		if r.Kind != project.RootKindOutside {
			realRootID = r.ID
			break
		}
	}
	if realRootID == "" {
		t.Fatalf("expected non-outside project root")
	}

	sess1, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID,
		Posture:   wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	if err != nil {
		t.Fatalf("create sess1: %v", err)
	}
	sess2, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID,
		Posture:   wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	if err != nil {
		t.Fatalf("create sess2: %v", err)
	}

	// Seed findings for BOTH sessions + a misleading finding with agent='source_catalog':
	// sess2's row MUST be withheld, and the misleading finding MUST NOT appear in source_changes!
	if _, err := store.ExecContext(ctx,
		`INSERT INTO findings (session_id, agent, summary, body, ref, created_at) VALUES (?1, 'worker', 'visible-finding', 'allowed-body', 'r1', '2026-12-22T00:00:00Z')`,
		sess1.ID,
	); err != nil {
		t.Fatalf("insert visible finding: %v", err)
	}
	if _, err := store.ExecContext(ctx,
		`INSERT INTO findings (session_id, agent, summary, body, ref, created_at) VALUES (?1, 'source_catalog', 'fake-from-findings.go', 'write', 'r3', '2026-12-22T00:00:00Z')`,
		sess1.ID,
	); err != nil {
		t.Fatalf("insert misleading finding: %v", err)
	}
	if _, err := store.ExecContext(ctx,
		`INSERT INTO findings (session_id, agent, summary, body, ref, created_at) VALUES (?1, 'worker', 'withheld-other-session', 'secret-body', 'r2', '2026-12-22T00:00:01Z')`,
		sess2.ID,
	); err != nil {
		t.Fatalf("insert withheld finding: %v", err)
	}

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	if err != nil {
		t.Fatalf("BuildMatcher: %v", err)
	}

	// Profile allows coordination + root (withholding sandbox/session/review kinds).
	profile := sandbox.ToolProfile{
		ID:             "coordinator",
		Tools:          map[string]bool{"command": true},
		CommandEffects: toolcontract.AllCommandEffects(),
		Records:        []recordrelations.Kind{recordrelations.CoordinationKind, recordrelations.RootKind},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{profile})

	buildApp := func(res *runtimeResources, hub events.ReplayHub) (*serveBuilder, *queryengine.Engine) {
		ws := scope.New(sessions.Sessions)
		ws.SetProjects(projects)
		folders := scratch.New(scratchDir)
		folders.BindNames(sessions.Sessions)
		if err := ws.BindDatabases(ctx, folders, boundary); err != nil {
			t.Fatalf("BindDatabases: %v", err)
		}
		t.Cleanup(func() { _ = ws.CloseDatabases() })

		b := &serveBuilder{
			startup:   startupBootstrap{ctx: ctx, resources: res},
			storage:   persistence.Runtime{Database: store, Sessions: sessions, Projects: projects, SourceLedger: srcLedger},
			identity:  deviceidentity.Credentials{Token: "ordinary-assembly-token"},
			settings:  configuration.Runtime{SessionLimits: settings.DefaultSessionLimits()},
			security:  &security.Runtime{Matcher: matcher},
			execution: execution.Runtime{Host: &toolhost.Runtime{Boundary: boundary}},
			sessions:  &appsessions.Runtime{Manager: &session.Host{Workspace: ws}},
			events:    &eventing.Runtime{Hub: hub},
		}
		eng, err := b.wireWatchQueryEngine()
		if err != nil {
			t.Fatalf("wireWatchQueryEngine: %v", err)
		}
		return b, eng
	}

	res1 := newRuntimeResources()
	hub1 := events.NewMemoryHub()
	b1, eng1 := buildApp(res1, hub1)

	// Look up the real authorized root entry name from the live managed workspace frame.
	liveFrame1 := b1.sessions.Manager.Workspace.DatabaseFrame(ctx, sess1, "coordinator")
	if liveFrame1 == nil || len(liveFrame1.Entries()) == 0 {
		t.Fatalf("expected live managed DatabaseFrame with root entries, got %+v", liveFrame1)
	}
	rootEntry := liveFrame1.Entries()[0]

	baseRoute := queryengine.RouteContext{
		ProjectID: testdbseed.DefaultProjectID,
		SessionID: sess1.ID,
		OwnerID:   sess1.ID,
		Role:      "coordinator",
	}
	port1 := &command.EngineWatchPort{
		Engine:  eng1,
		Arbiter: eng1.Arbiter().(*queryengine.SQLDeliveryArbiter),
		Route:   baseRoute,
		RouteFunc: func(c context.Context) (queryengine.RouteContext, error) {
			return b1.resolveLiveWatchRouteForBase(c, baseRoute)
		},
		RecordsDB:   true,
		Destination: "session_wake",
	}

	// 1. Projected rows & withheld facts through ordinary assembly (ZERO manual evaluator state!):
	//    MUST return ONLY sess1's rows and NEVER sess2's 'withheld-other-session'.
	waitRes, ref, err := port1.WaitQuery(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      "SELECT finding_id, summary FROM shared_findings WHERE summary != 'fake-from-findings.go'",
		Mode:     sqlshape.ModeSatisfied,
	}, nil, 2*time.Second)
	if err != nil || ref != nil {
		t.Fatalf("port1.WaitQuery(shared_findings): ref=%v err=%v", ref, err)
	}
	if waitRes.Envelope == nil || len(waitRes.Envelope.Rows) != 1 || waitRes.Envelope.Rows[0].Values[1].Text != "visible-finding" {
		t.Fatalf("expected only projected sess1 row 'visible-finding', got %+v", waitRes.Envelope)
	}

	// Misleading finding with agent='source_catalog' MUST NOT create a source_changes row!
	if prev, pErr := port1.Preview(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      "SELECT ordinal, path FROM source_changes",
		Mode:     sqlshape.ModeSatisfied,
	}); pErr != nil || !prev.Admitted || prev.RowCount != 0 {
		t.Fatalf("misleading finding must not appear in source_changes: prev=%+v err=%v", prev, pErr)
	}

	// Withheld relation kinds ('sandbox' -> endpoint_readiness, 'session' -> messages) MUST be refused!
	if _, withheldRef, wErr := port1.WaitQuery(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      "SELECT target FROM endpoint_readiness",
		Mode:     sqlshape.ModeSatisfied,
	}, nil, time.Second); wErr == nil && withheldRef == nil {
		t.Fatalf("expected withheld relation endpoint_readiness to be refused")
	}
	if _, withheldMsgRef, mErr := port1.WaitQuery(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      "SELECT message_id FROM messages",
		Mode:     sqlshape.ModeSatisfied,
	}, nil, time.Second); mErr == nil && withheldMsgRef == nil {
		t.Fatalf("expected withheld relation messages (SessionKind excluded) to be refused")
	}

	// 2. Real git root with non-default HEAD ('feature/watch-owner' + exact 40-char commit SHA)
	//    joined with projected records through the shared toolhost.NewReadOnlyDatabaseBroker!
	joinRes, joinRef, err := port1.WaitQuery(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		Attached: map[string]string{"r": "$db/" + rootEntry.Name},
		SQL:      "SELECT f.summary, r.name, r.sha FROM shared_findings f JOIN r.git_refs r ON r.is_head = 1 WHERE f.summary = 'visible-finding'",
		Mode:     sqlshape.ModeSatisfied,
	}, nil, 2*time.Second)
	if err != nil || joinRef != nil {
		t.Fatalf("port1.WaitQuery(join real git root): ref=%v err=%v", joinRef, err)
	}
	if joinRes.Envelope == nil || len(joinRes.Envelope.Rows) != 1 ||
		joinRes.Envelope.Rows[0].Values[0].Text != "visible-finding" ||
		joinRes.Envelope.Rows[0].Values[1].Text != "refs/heads/feature/watch-owner" ||
		joinRes.Envelope.Rows[0].Values[2].Text != realHeadSHA {
		t.Fatalf("expected real git root [visible-finding, refs/heads/feature/watch-owner, %s], got %+v", realHeadSHA, joinRes.Envelope)
	}

	// 3. Rejection of an old lease after root rebind!
	liveRouteBefore, err := b1.resolveLiveWatchRouteForBase(ctx, baseRoute)
	if err != nil {
		t.Fatalf("resolveLiveWatchRouteForBase: %v", err)
	}
	oldBinding, err := b1.openLiveWatchBinding(ctx, liveRouteBefore, "$db/"+rootEntry.Name)
	if err != nil {
		t.Fatalf("openLiveWatchBinding before rebind: %v", err)
	}
	if err := oldBinding.ValidateLease(ctx); err != nil {
		t.Fatalf("oldBinding.ValidateLease before rebind: %v", err)
	}
	// Rebind project root (point existing non-outside root to rootDir2 + bump roots_generation, invalidating old lease!).
	if _, err := store.ExecContext(ctx, `UPDATE project_roots SET path = ?1 WHERE project_id = ?2 AND kind != 'outside'`, rootDir2, testdbseed.DefaultProjectID); err != nil {
		t.Fatalf("rebind project_roots: %v", err)
	}
	if _, err := store.ExecContext(ctx, `UPDATE projects SET roots_generation = roots_generation + 1 WHERE id = ?`, testdbseed.DefaultProjectID); err != nil {
		t.Fatalf("bump roots_generation: %v", err)
	}
	if err := oldBinding.ValidateLease(ctx); err == nil {
		t.Fatalf("expected oldBinding.ValidateLease to reject stale lease after root rebind")
	}
	eval1 := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:      store,
		binder:      b1.openLiveWatchBinding,
		liveResolve: b1.resolveLiveWatchRoute,
	})
	staleSnap := queryengine.EvalSnapshot{
		VisibilityFingerprint: liveRouteBefore.VisibilityFingerprint,
		AttachmentIDs:         map[string]string{"$db/" + rootEntry.Name: oldBinding.AttachmentID},
	}
	if ok, err := eval1.ValidateBasis(ctx, liveRouteBefore, staleSnap); err != nil || ok {
		t.Fatalf("expected ValidateBasis to reject old lease after rebind, got ok=%v err=%v", ok, err)
	}

	// 4. Renewed binding after restart (fresh serveBuilder b2 + RestoreFromStore, ZERO manual state)!
	subRes, subRef, err := port1.Subscribe(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      "SELECT finding_id, summary FROM shared_findings WHERE summary = 'after-restart'",
		Mode:     sqlshape.ModeSatisfied,
	})
	if err != nil || subRef != nil {
		t.Fatalf("port1.Subscribe: ref=%v err=%v", subRef, err)
	}
	_ = res1.Close(ctx)

	res2 := newRuntimeResources()
	t.Cleanup(func() { _ = res2.Close(ctx) })
	hub2 := events.NewMemoryHub()
	b2, eng2 := buildApp(res2, hub2)
	restored, err := eng2.RestoreFromStore(ctx)
	if err != nil || restored < 1 {
		t.Fatalf("eng2.RestoreFromStore = (%d, %v), want >=1", restored, err)
	}
	if _, ok := eng2.SubscriptionByHandle(subRes.Handle); !ok {
		t.Fatalf("restored engine missing subscription handle %s", subRes.Handle)
	}
	// Verify renewed binding opens cleanly after restart with a fresh live frame!
	liveRouteAfter, err := b2.resolveLiveWatchRouteForBase(ctx, baseRoute)
	if err != nil {
		t.Fatalf("resolveLiveWatchRouteForBase after restart: %v", err)
	}
	renewedBinding, err := b2.openLiveWatchBinding(ctx, liveRouteAfter, "$db/records.db")
	if err != nil || renewedBinding.ValidateLease(ctx) != nil {
		t.Fatalf("renewed binding after restart failed: binding=%+v err=%v", renewedBinding, err)
	}

	// 5. Real observed relation change through the hub confirming emitted topic
	//    (EventTopicSourceChanged) maps to the exact subscribed catalog store key
	//    ({Database: "$db/records.db", Store: "source_catalog", Table: ""})!
	port2 := &command.EngineWatchPort{
		Engine:  eng2,
		Arbiter: eng2.Arbiter().(*queryengine.SQLDeliveryArbiter),
		Route:   baseRoute,
		RouteFunc: func(c context.Context) (queryengine.RouteContext, error) {
			return b2.resolveLiveWatchRouteForBase(c, baseRoute)
		},
		RecordsDB:   true,
		Destination: "session_wake",
	}
	obsSub, obsRef, err := port2.Subscribe(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      "SELECT ordinal, path FROM source_changes WHERE path = 'main.go'",
		Mode:     sqlshape.ModeSatisfied,
	})
	if err != nil || obsRef != nil {
		t.Fatalf("port2.Subscribe(source_changes): ref=%v err=%v", obsRef, err)
	}

	waitDone := make(chan command.WatchWaitResult, 1)
	waitErrCh := make(chan error, 1)
	go func() {
		wr, wErr := port2.WaitHandle(ctx, obsSub.Handle, nil, 3*time.Second)
		if wErr != nil {
			waitErrCh <- wErr
			return
		}
		waitDone <- wr
	}()
	// Give WaitHandle a moment to register its waiter, then record a REAL source mutation
	// via its owner (sourceledger.Store.Record) and publish EventTopicSourceChanged on hub2!
	time.Sleep(50 * time.Millisecond)
	if err := srcLedger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: realRootID, Path: "main.go"},
		ProjectID:      testdbseed.DefaultProjectID,
		SessionID:      sess1.ID,
		Op:             wire.SourceChangeOpWrite,
		Origin:         wire.SourceChangeOriginAgent,
		After:          []byte("package main\n"),
	}); err != nil {
		t.Fatalf("srcLedger.Record(main.go): %v", err)
	}
	if err := hub2.Publish(ctx, wire.EventTopicSourceChanged, events.PublishKey{Project: testdbseed.DefaultProjectID}, map[string]any{"path": "main.go"}); err != nil {
		t.Fatalf("hub2.Publish(EventTopicSourceChanged): %v", err)
	}
	select {
	case wErr := <-waitErrCh:
		t.Fatalf("port2.WaitHandle(source_changes) error: %v", wErr)
	case wr := <-waitDone:
		if wr.Envelope == nil || len(wr.Envelope.Rows) != 1 || wr.Envelope.Rows[0].Values[1].Text != "main.go" {
			t.Fatalf("expected observed source_changes row [*, main.go], got %+v", wr.Envelope)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for EventTopicSourceChanged -> source_catalog auto-wake delivery")
	}
}

func TestVerticalRealSQLiteExecutionAttachedDatabasesAndAutoWake(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir := t.TempDir()
	hostDBPath := filepath.Join(dir, "host.db")
	wakeCh := make(chan struct{}, 8)

	store, err := db.OpenWithOptions(ctx, hostDBPath, db.UpgradeHooks{}, db.StoreOptions{
		FastTestSync: true,
		WatchRevisions: &db.WatchRevisionConfig{
			StoreName:     "main",
			WatchedTables: map[string]bool{"watch_test_items": true},
			OnWakeHint: func(_ []db.WakeHintEntry) {
				select {
				case wakeCh <- struct{}{}:
				default:
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("db.OpenWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if _, err := store.ExecContext(ctx, `CREATE TABLE watch_test_items (id TEXT PRIMARY KEY, state TEXT NOT NULL, note TEXT NOT NULL)`); err != nil {
		t.Fatalf("create watch_test_items: %v", err)
	}

	rootBPath := filepath.Join(dir, "root-b.db")
	rootBDB, err := sql.Open("sqlite", "file:"+rootBPath+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open root-b.db: %v", err)
	}
	t.Cleanup(func() { _ = rootBDB.Close() })
	if _, err := rootBDB.ExecContext(ctx, `
CREATE TABLE watch_test_items (id TEXT PRIMARY KEY, state TEXT NOT NULL, note TEXT NOT NULL);
CREATE TABLE watch_table_revisions (table_name TEXT PRIMARY KEY, revision INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL);
INSERT INTO watch_test_items (id, state, note) VALUES ('b1', 'ready', 'attached-row');
INSERT INTO watch_table_revisions (table_name, revision, updated_at) VALUES ('watch_test_items', 1, '2026-12-22T00:00:00Z');
`); err != nil {
		t.Fatalf("seed root-b.db: %v", err)
	}

	cat := queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
		ExtraRelations: map[string]sqlshape.RelationSpec{
			"watch_test_items": {
				Name:          "watch_test_items",
				Watchable:     true,
				Kind:          sqlshape.RelationState,
				RevisionScope: sqlshape.ScopeProject,
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "main", Table: "watch_test_items", Contract: sqlshape.ContractTransactional},
				},
				Columns: []string{"id", "state", "note"},
				Keys:    []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
			},
		},
	})

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	if err != nil {
		t.Fatalf("BuildMatcher: %v", err)
	}
	retained := queryengine.NewSQLRetainedBodyStoreStrict(store, nil, func(c context.Context, s string) (string, error) {
		return matcher.RedactString(c, s), nil
	})
	qStore := queryengine.NewSQLStoreWithRetained(store, retained)

	deliveredCh := make(chan queryengine.DeliveryEnvelope, 8)
	arbiter := queryengine.NewSQLDeliveryArbiter(store, func(env queryengine.DeliveryEnvelope) {
		deliveredCh <- env
	})

	evaluator := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:  store,
		catalog: cat,
		binder: func(_ context.Context, _ queryengine.RouteContext, operand string) (*WatchDatabaseBinding, error) {
			switch operand {
			case "$db/records.db":
				return &WatchDatabaseBinding{Operand: "$db/records.db", AttachmentID: "att-records-1", DBPath: hostDBPath, Complete: true}, nil
			case "$db/root-b.db":
				return &WatchDatabaseBinding{Operand: "$db/root-b.db", AttachmentID: "att-root-b-1", DBPath: rootBPath, Complete: true}, nil
			default:
				return nil, errors.New("unbound: " + operand)
			}
		},
	})
	route := queryengine.RouteContext{
		ProjectID:             testdbseed.DefaultProjectID,
		SessionID:             "sess-vert-1",
		OwnerID:               "owner-vert-1",
		Role:                  "coordinator",
		VisibilityFingerprint: "vis-vert-1",
	}

	if facts, err := evaluator.Authorize(ctx, route, sqlshape.AnalyzeRequest{
		Database: "$db/records.db",
		SQL:      "DELETE FROM watch_test_items",
	}); err != nil || facts.Compiled {
		t.Fatalf("expected SQLite authorizer to deny DELETE, got compiled=%v err=%v", facts.Compiled, err)
	}
	if facts, err := evaluator.Authorize(ctx, route, sqlshape.AnalyzeRequest{
		Database: "$db/unbound.db",
		SQL:      "SELECT id FROM watch_test_items",
	}); err != nil || facts.Compiled {
		t.Fatalf("expected unbound database to fail closed, got compiled=%v err=%v", facts.Compiled, err)
	}

	eng := queryengine.NewEngine(queryengine.Config{
		BootID:              "boot-vert-1",
		Clock:               watch.RealClock{},
		Catalog:             cat,
		Evaluator:           evaluator,
		KeyProvider:         newAppWatchKeyProvider("vert-token"),
		Store:               qStore,
		RetainedStore:       retained,
		Arbiter:             arbiter,
		DefaultWakeDatabase: "$db/records.db",
	})

	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-wakeCh:
				if rows, err := qStore.DrainWakeWork(ctx, 512); err == nil {
					for _, wr := range rows {
						dbOp, storeName := wakeWorkTarget(wr.Store)
						eng.SignalAdvance(queryengine.AdvanceEvent{
							Kind:           queryengine.AdvanceKind(wr.AdvanceKind),
							Store:          queryengine.StoreKey{Database: dbOp, Store: storeName, Table: wr.Table},
							Revision:       wr.Revision,
							CausalWatchIDs: wr.CausalWatchIDs,
						})
					}
				}
				eng.StepScheduler(ctx)
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-pumpDone
	})

	_, ref, err := eng.Register(ctx, queryengine.RegisterInput{
		WatchID: "w-vert-auto",
		Handle:  "w_vert_auto",
		Route:   route,
		Request: sqlshape.AnalyzeRequest{
			Database: "$db/records.db",
			Attached: map[string]string{"other": "$db/root-b.db"},
			SQL:      "SELECT a.id, a.state, b.note FROM watch_test_items a JOIN other.watch_test_items b ON b.state = 'ready' WHERE a.state = ?",
			Params:   []sqlshape.ParamValue{sqlshape.TextParam("open")},
			Mode:     sqlshape.ModeSatisfied,
		},
		Repeat: true,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register failed: ref=%v err=%v", ref, err)
	}

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_test_items (id, state, note) VALUES ('r1', 'open', 'rolled-back')`); err != nil {
		t.Fatalf("insert rolled-back: %v", err)
	}
	_ = tx.Rollback()

	if _, err := store.ExecContext(ctx, `INSERT INTO watch_test_items (id, state, note) VALUES ('c1', 'closed', 'quiet')`); err != nil {
		t.Fatalf("insert false-predicate: %v", err)
	}
	select {
	case env := <-deliveredCh:
		t.Fatalf("false predicate or rollback must not deliver, got %+v", env)
	case <-time.After(150 * time.Millisecond):
	}

	if _, err := store.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("wal_checkpoint with active watch: %v", err)
	}

	if _, err := store.ExecContext(ctx, `INSERT INTO watch_test_items (id, state, note) VALUES ('m1', 'open', 'matched')`); err != nil {
		t.Fatalf("insert matching row: %v", err)
	}
	select {
	case env := <-deliveredCh:
		if len(env.Rows) != 1 || len(env.Rows[0].Values) != 3 ||
			env.Rows[0].Values[0].Text != "m1" || env.Rows[0].Values[2].Text != "attached-row" {
			t.Fatalf("expected real joined row [m1, open, attached-row], got %+v", env.Rows)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for automatic event-driven wake delivery")
	}

	if _, err := rootBDB.ExecContext(ctx, `UPDATE watch_table_revisions SET revision = 9 WHERE table_name = 'watch_test_items'`); err != nil {
		t.Fatalf("bump root-b revision: %v", err)
	}
	sub, _ := eng.Subscription("w-vert-auto")
	pos, _, err := evaluator.ReadWatermark(ctx, nil, route, sub.Analysis)
	if err != nil {
		t.Fatalf("ReadWatermark: %v", err)
	}
	revMain := pos.Entries[queryengine.StoreKey{Database: "$db/records.db", Store: "main", Table: "watch_test_items"}]
	revB := pos.Entries[queryengine.StoreKey{Database: "$db/root-b.db", Store: "main", Table: "watch_test_items"}]
	if revB != 9 || revMain == revB {
		t.Fatalf("expected independent per-database revisions (main=%d, root-b=%d want 9)", revMain, revB)
	}
}

func TestVerticalLiveAuthorityPermissionLossOutageAndStrictScreening(t *testing.T) {
	ctx := t.Context()
	store, err := db.OpenWithOptions(ctx, filepath.Join(t.TempDir(), "auth.db"), db.UpgradeHooks{}, db.StoreOptions{FastTestSync: true})
	if err != nil {
		t.Fatalf("db.OpenWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	sessions := sessionstore.NewSQL(store)
	projects := project.NewSQLRegistry(store)
	testdbseed.InsertProject(t, store, testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRoot(t, store, testdbseed.DefaultProjectID, t.TempDir())

	sess, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID,
		Posture:   wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	if err != nil {
		t.Fatalf("BuildMatcher: %v", err)
	}

	var profMu sync.Mutex
	liveProfile := sandbox.ToolProfile{
		ID:      "coordinator",
		Tools:   map[string]bool{"command": true},
		Records: nil,
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{liveProfile})
	boundary.SetProfileSource(func(_ context.Context, _ string) []sandbox.ToolProfile {
		profMu.Lock()
		defer profMu.Unlock()
		return []sandbox.ToolProfile{liveProfile}
	})

	b := &serveBuilder{
		startup:   startupBootstrap{ctx: ctx},
		storage:   persistence.Runtime{Database: store, Sessions: sessions, Projects: projects},
		identity:  deviceidentity.Credentials{Token: "tok"},
		settings:  configuration.Runtime{SessionLimits: settings.DefaultSessionLimits()},
		security:  &security.Runtime{Matcher: nil},
		execution: execution.Runtime{Host: &toolhost.Runtime{Boundary: boundary}},
	}
	strictStore := queryengine.NewSQLRetainedBodyStoreStrict(store, nil, func(c context.Context, s string) (string, error) {
		if b.security == nil || b.security.Matcher == nil {
			return "", queryengine.ErrScreeningUnavailable
		}
		return b.security.Matcher.RedactString(c, s), nil
	})
	if _, err := strictStore.StoreRetainedRows(ctx, "w-1", "r-1", []queryengine.Row{{
		Values:      []sqlshape.ParamValue{sqlshape.TextParam("ghp_1234567890abcdefghijklmnopqrstuvwxyz1234")},
		Persistable: true,
	}}, time.Now().UTC().Add(time.Hour)); !errors.Is(err, queryengine.ErrScreeningUnavailable) {
		t.Fatalf("expected ErrScreeningUnavailable when Matcher is nil, got %v", err)
	}

	b.security.Matcher = matcher
	secret := "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"
	rh, err := strictStore.StoreRetainedRows(ctx, "w-1", "r-2", []queryengine.Row{{
		Values:      []sqlshape.ParamValue{sqlshape.TextParam("token=" + secret)},
		Persistable: true,
	}}, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("StoreRetainedRows with matcher: %v", err)
	}
	loaded, err := strictStore.LoadRetainedRows(ctx, rh)
	if err != nil || len(loaded) != 1 || loaded[0].Values[0].Text == "token="+secret {
		t.Fatalf("expected redacted text, got %+v err=%v", loaded, err)
	}

	baseRoute := queryengine.RouteContext{
		ProjectID:             testdbseed.DefaultProjectID,
		SessionID:             sess.ID,
		OwnerID:               sess.ID,
		Role:                  "coordinator",
		VisibilityFingerprint: "stale-stored-fp",
	}
	live1, err := b.resolveLiveWatchRouteForBase(ctx, baseRoute)
	if err != nil || live1.VisibilityFingerprint == "" || live1.VisibilityFingerprint == "stale-stored-fp" {
		t.Fatalf("resolveLiveWatchRouteForBase(1): %+v err=%v", live1, err)
	}
	profMu.Lock()
	liveProfile.Records = []recordrelations.Kind{recordrelations.CoordinationKind}
	liveProfile.CommandScope = recordrelations.CommandScopeRecords
	profMu.Unlock()

	live2, err := b.resolveLiveWatchRouteForBase(ctx, baseRoute)
	if err != nil || live2.VisibilityFingerprint == live1.VisibilityFingerprint {
		t.Fatalf("expected same-ID profile grant narrowing to change VisibilityFingerprint: err=%v", err)
	}
	eval := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:      store,
		liveResolve: b.resolveLiveWatchRoute,
	})
	if ok, err := eval.ValidateBasis(ctx, live1, queryengine.EvalSnapshot{VisibilityFingerprint: live1.VisibilityFingerprint}); err != nil || ok {
		t.Fatalf("expected ValidateBasis to reject narrowed profile grants, got ok=%v err=%v", ok, err)
	}

	bNoSessions := *b
	bNoSessions.storage.Sessions = nil
	if _, err := bNoSessions.resolveLiveWatchRouteForBase(ctx, live1); !errors.Is(err, queryengine.ErrAuthorityOutage) {
		t.Fatalf("expected ErrAuthorityOutage when session owner is nil, got %v", err)
	}
	bNoGrants := *b
	bNoGrants.execution = execution.Runtime{}
	if _, err := bNoGrants.resolveLiveWatchRouteForBase(ctx, live1); !errors.Is(err, queryengine.ErrAuthorityOutage) {
		t.Fatalf("expected ErrAuthorityOutage when grant owner is nil, got %v", err)
	}

	if err := sessions.Sessions.Delete(ctx, sess.ID); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if _, err := b.resolveLiveWatchRouteForBase(ctx, baseRoute); !errors.Is(err, queryengine.ErrAuthorityRevoked) {
		t.Fatalf("expected ErrAuthorityRevoked for deleted session, got %v", err)
	}

	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, err := b.resolveLiveWatchRouteForBase(canceledCtx, baseRoute); !errors.Is(err, queryengine.ErrAuthorityOutage) {
		t.Fatalf("expected ErrAuthorityOutage on canceled DB lookup, got %v", err)
	}
}

func TestVerticalPerDatabaseWakeObservedAdvanceRollbackAndFailedWatermark(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir := t.TempDir()
	hostDBPath := filepath.Join(dir, "obs_host.db")
	store, err := db.OpenWithOptions(ctx, hostDBPath, db.UpgradeHooks{}, db.StoreOptions{FastTestSync: true})
	if err != nil {
		t.Fatalf("db.OpenWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if _, err := store.ExecContext(ctx, `CREATE TABLE watch_test_items (id TEXT PRIMARY KEY, state TEXT NOT NULL)`); err != nil {
		t.Fatalf("create tables: %v", err)
	}

	cat := queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
		ExtraRelations: map[string]sqlshape.RelationSpec{
			"watch_test_items": {
				Name:          "watch_test_items",
				Watchable:     true,
				Kind:          sqlshape.RelationState,
				RevisionScope: sqlshape.ScopeProject,
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "main", Table: "watch_test_items", Contract: sqlshape.ContractTransactional},
				},
				Columns: []string{"id", "state"},
				Keys:    []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
			},
			"broken_occ": {
				Name:          "broken_occ",
				Watchable:     true,
				Kind:          sqlshape.RelationOccurrence,
				OccurrenceKey: "seq",
				EpochColumn:   "epoch",
				RevisionScope: sqlshape.ScopeProject,
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "main", Table: "broken_occ", Contract: sqlshape.ContractTransactional},
				},
				Columns: []string{"seq", "epoch"},
			},
		},
	})

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	if err != nil {
		t.Fatalf("BuildMatcher: %v", err)
	}
	retained := queryengine.NewSQLRetainedBodyStoreStrict(store, nil, func(c context.Context, s string) (string, error) {
		return matcher.RedactString(c, s), nil
	})
	qStore := queryengine.NewSQLStoreWithRetained(store, retained)
	arbiter := queryengine.NewSQLDeliveryArbiter(store, nil)

	evaluator := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:  store,
		catalog: cat,
		binder: func(_ context.Context, _ queryengine.RouteContext, operand string) (*WatchDatabaseBinding, error) {
			if operand == "$db/records.db" {
				return &WatchDatabaseBinding{Operand: "$db/records.db", AttachmentID: "att-obs-records", DBPath: hostDBPath, Complete: true}, nil
			}
			return nil, errors.New("unbound: " + operand)
		},
	})
	route := queryengine.RouteContext{
		ProjectID:             testdbseed.DefaultProjectID,
		SessionID:             "sess-obs-1",
		OwnerID:               "owner-obs-1",
		Role:                  "coordinator",
		VisibilityFingerprint: "vis-obs-1",
	}

	eng := queryengine.NewEngine(queryengine.Config{
		BootID:              "boot-obs-1",
		Clock:               watch.RealClock{},
		Catalog:             cat,
		Evaluator:           evaluator,
		KeyProvider:         newAppWatchKeyProvider("obs-token"),
		Store:               qStore,
		RetainedStore:       retained,
		Arbiter:             arbiter,
		DefaultWakeDatabase: "$db/records.db",
	})

	_, ref, err := eng.Register(ctx, queryengine.RegisterInput{
		WatchID: "w-db-iso",
		Handle:  "w_db_iso",
		Route:   route,
		Request: sqlshape.AnalyzeRequest{
			Database: "$db/records.db",
			SQL:      "SELECT id FROM watch_test_items WHERE state = 'go'",
			Mode:     sqlshape.ModeSatisfied,
		},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register w-db-iso: ref=%v err=%v", ref, err)
	}
	if _, err := store.ExecContext(ctx, `INSERT INTO watch_test_items (id, state) VALUES ('x1', 'go')`); err != nil {
		t.Fatalf("insert watch_test_items: %v", err)
	}
	eng.SignalAdvance(queryengine.AdvanceEvent{
		Kind:     queryengine.AdvanceData,
		Store:    queryengine.StoreKey{Database: "$db/other-root.db", Store: "main", Table: "watch_test_items"},
		Revision: 5,
	})
	eng.SignalAdvance(queryengine.AdvanceEvent{
		Kind:     queryengine.AdvanceData,
		Store:    queryengine.StoreKey{Database: "", Store: "main", Table: "watch_test_items"},
		Revision: 6,
	})
	if n := eng.StepScheduler(ctx); n != 0 {
		t.Fatalf("expected 0 evaluations on wrong/absent database advance, got %d", n)
	}

	// Verify observedContractsForEvent derives real catalog StoreKeys from recordrelations.All().
	keys, rootStores := observedContractsForEvent(wire.EventTopicSourceChanged)
	if len(keys) != 1 || keys[0] != (queryengine.StoreKey{Database: "$db/records.db", Store: "source_catalog", Table: ""}) {
		t.Fatalf("unexpected observedContractsForEvent(source_changed) keys: %+v", keys)
	}
	if len(rootStores) != 1 || rootStores[0] != "repository" {
		t.Fatalf("unexpected observedContractsForEvent(source_changed) rootStores: %+v", rootStores)
	}
	_ = people.Person{}

	brokenAnalysis := &sqlshape.Analysis{
		Mode:          sqlshape.ModeOccurrence,
		ReadRelations: []string{"main.broken_occ"},
		RevisionInputs: []sqlshape.RevisionInput{
			{Database: "$db/records.db", Store: "main", Table: "broken_occ", Contract: sqlshape.ContractTransactional},
		},
	}
	if _, _, err := evaluator.ReadWatermark(ctx, nil, route, brokenAnalysis); err == nil {
		t.Fatalf("expected ReadWatermark to propagate occurrence lookup failure, got nil")
	}
}

func TestVerticalWatchAndManagedReadProjectionParityAndCompleteness(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "parity.db")
	scratchDir := filepath.Join(dir, "scratch")
	nonGitRootDir := filepath.Join(dir, "non-git-root")
	if err := os.MkdirAll(nonGitRootDir, 0o755); err != nil {
		t.Fatalf("mkdir nonGitRootDir: %v", err)
	}

	store, err := db.OpenWithOptions(ctx, dbPath, db.UpgradeHooks{}, db.StoreOptions{FastTestSync: true})
	if err != nil {
		t.Fatalf("db.OpenWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	srcLedger := sourceledger.New(store, filepath.Join(dir, "source-content"), sourceledger.Timing{})
	sessions := sessionstore.NewSQL(store)
	projects := project.NewSQLRegistry(store)
	testdbseed.InsertProject(t, store, testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRoot(t, store, testdbseed.DefaultProjectID, nonGitRootDir)

	proj, err := projects.Get(ctx, testdbseed.DefaultProjectID)
	if err != nil || proj == nil {
		t.Fatalf("projects.Get: %v", err)
	}
	rootID := ""
	for _, r := range proj.Roots {
		if r.Kind != project.RootKindOutside {
			rootID = r.ID
			break
		}
	}
	sess, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID,
		Posture:   wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	// (a) Seed session_entries + messages with DISTINCT ord vs seq AND a withheld internal message!
	if _, err := store.ExecContext(ctx, `
INSERT INTO session_entries (id, session_id, ord, created_at) VALUES
  ('e-1', ?1, 1, '2026-12-22T01:00:00Z'),
  ('e-2', ?1, 2, '2026-12-22T02:00:00Z'),
  ('e-3', ?1, 3, '2026-12-22T03:00:00Z');
INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, visibility, seq, ord, ts) VALUES
  ('m-1', 'e-1', ?1, 'user', 'first-visible', 'user', 'user', 'trusted', 'transcript', 10, 1, '2026-12-22T01:00:00Z'),
  ('m-2', 'e-2', ?1, 'assistant', 'second-visible', 'model', 'none', 'trusted', 'transcript', 5, 2, '2026-12-22T02:00:00Z'),
  ('m-3', 'e-3', ?1, 'system', 'internal-withheld', 'host', 'system', 'trusted', 'internal', 99, 3, '2026-12-22T03:00:00Z');
`, sess.ID); err != nil {
		t.Fatalf("seed messages: %v", err)
	}

	// (b) Seed 3 real source mutations while configuring a 2-row page limit so
	//     NextBeforeOrdinal != 0 marks source_changes INCOMPLETE!
	for _, name := range []string{"a.go", "b.go", "c.go"} {
		if err := srcLedger.Record(ctx, sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: rootID, Path: name},
			ProjectID:      testdbseed.DefaultProjectID,
			SessionID:      sess.ID,
			Op:             wire.SourceChangeOpWrite,
			Origin:         wire.SourceChangeOriginAgent,
			After:          []byte("package p\n"),
		}); err != nil {
			t.Fatalf("srcLedger.Record(%s): %v", name, err)
		}
	}

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	if err != nil {
		t.Fatalf("BuildMatcher: %v", err)
	}
	profile := sandbox.ToolProfile{
		ID:             "coordinator",
		Tools:          map[string]bool{"command": true},
		CommandEffects: toolcontract.AllCommandEffects(),
		Records:        []recordrelations.Kind{recordrelations.SessionKind, recordrelations.CoordinationKind, recordrelations.RootKind},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{profile})
	ws := scope.New(sessions.Sessions)
	ws.SetProjects(projects)
	folders := scratch.New(scratchDir)
	folders.BindNames(sessions.Sessions)
	if err := ws.BindDatabases(ctx, folders, boundary); err != nil {
		t.Fatalf("BindDatabases: %v", err)
	}
	t.Cleanup(func() { _ = ws.CloseDatabases() })

	res := newRuntimeResources()
	t.Cleanup(func() { _ = res.Close(ctx) })
	b := &serveBuilder{
		startup:                  startupBootstrap{ctx: ctx, resources: res},
		storage:                  persistence.Runtime{Database: store, Sessions: sessions, Projects: projects, SourceLedger: srcLedger},
		identity:                 deviceidentity.Credentials{Token: "parity-token"},
		settings:                 configuration.Runtime{SessionLimits: settings.DefaultSessionLimits()},
		security:                 &security.Runtime{Matcher: matcher},
		execution:                execution.Runtime{Host: &toolhost.Runtime{Boundary: boundary}},
		sessions:                 &appsessions.Runtime{Manager: &session.Host{Workspace: ws}},
		events:                   &eventing.Runtime{Hub: events.NewMemoryHub()},
		recordSourceChangesLimit: 2,
	}
	eng, err := b.wireWatchQueryEngine()
	if err != nil {
		t.Fatalf("wireWatchQueryEngine: %v", err)
	}
	baseRoute := queryengine.RouteContext{
		ProjectID: testdbseed.DefaultProjectID,
		SessionID: sess.ID,
		OwnerID:   sess.ID,
		Role:      "coordinator",
	}
	port := &command.EngineWatchPort{
		Engine:  eng,
		Arbiter: eng.Arbiter().(*queryengine.SQLDeliveryArbiter),
		Route:   baseRoute,
		RouteFunc: func(c context.Context) (queryengine.RouteContext, error) {
			return b.resolveLiveWatchRouteForBase(c, baseRoute)
		},
		RecordsDB:   true,
		Destination: "session_wake",
	}

	// (a) Verify ordinary managed shell.OpenReader read on messages uses
	//     session_entries.created_at, distinct ord vs source_seq (1/10, 2/5),
	//     and withholds internal message m-3 — while watching messages is refused
	//     as unwatchable (feeds delivery). Then verify byte-for-byte parity between
	//     managed and watch reads on subscribable shared_findings!
	if _, err := store.ExecContext(ctx,
		`INSERT INTO findings (session_id, agent, summary, body, ref, created_at) VALUES (?1, 'worker', 'parity-finding', 'parity-body', 'pf-1', '2026-12-22T04:00:00Z')`,
		sess.ID,
	); err != nil {
		t.Fatalf("seed parity finding: %v", err)
	}
	liveRoute, err := b.resolveLiveWatchRouteForBase(ctx, baseRoute)
	if err != nil {
		t.Fatalf("resolveLiveWatchRouteForBase: %v", err)
	}
	managedBinding, err := b.openLiveWatchBinding(ctx, liveRoute, "$db/records.db")
	if err != nil {
		t.Fatalf("openLiveWatchBinding: %v", err)
	}
	msgSQL := "SELECT message_id, ord, source_seq, created_at, body FROM messages ORDER BY ord ASC"
	managedReader, err := shell.OpenReader(ctx, shell.Invocation{
		Args:        []string{bindingOperandPath(managedBinding)},
		Broker:      managedBinding.Broker,
		Budget:      managedBinding.Budget,
		OperationID: "managed-parity-read",
	})
	if err != nil {
		t.Fatalf("shell.OpenReader: %v", err)
	}
	managedCur, err := managedReader.Execute(msgSQL, shell.Parameters{})
	if err != nil {
		t.Fatalf("managedReader.Execute(messages): %v", err)
	}
	var managedMsgRows [][]any
	for {
		row, nErr := managedCur.Next()
		if nErr != nil {
			t.Fatalf("managedCur.Next: %v", nErr)
		}
		if row == nil {
			break
		}
		managedMsgRows = append(managedMsgRows, row)
	}
	_ = managedCur.Close()
	if len(managedMsgRows) != 2 ||
		managedMsgRows[0][0] != "m-1" || managedMsgRows[0][1] != int64(1) || managedMsgRows[0][2] != int64(10) ||
		managedMsgRows[0][3] != "2026-12-22T01:00:00Z" ||
		managedMsgRows[1][0] != "m-2" || managedMsgRows[1][1] != int64(2) || managedMsgRows[1][2] != int64(5) ||
		managedMsgRows[1][3] != "2026-12-22T02:00:00Z" {
		t.Fatalf("unexpected managed messages projection (ord/source_seq/created_at/withholding): %+v", managedMsgRows)
	}
	// Watching messages MUST be refused (unwatchable: feeds delivery).
	if _, msgRef, mErr := port.WaitQuery(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      msgSQL,
		Mode:     sqlshape.ModeSatisfied,
	}, nil, time.Second); mErr == nil && msgRef == nil {
		t.Fatalf("expected watch on unwatchable messages relation to be refused")
	}

	// Byte-for-byte parity between managed shell.OpenReader and watch WaitQuery on shared_findings!
	findSQL := "SELECT finding_id, summary, body, created_at FROM shared_findings ORDER BY seq ASC"
	findCur, err := managedReader.Execute(findSQL, shell.Parameters{})
	if err != nil {
		t.Fatalf("managedReader.Execute(shared_findings): %v", err)
	}
	var managedFindRows [][]any
	for {
		row, nErr := findCur.Next()
		if nErr != nil {
			t.Fatalf("findCur.Next: %v", nErr)
		}
		if row == nil {
			break
		}
		managedFindRows = append(managedFindRows, row)
	}
	_ = findCur.Close()
	_ = managedReader.Close()

	watchFindRes, watchFindRef, err := port.WaitQuery(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      findSQL,
		Mode:     sqlshape.ModeSatisfied,
	}, nil, 2*time.Second)
	if err != nil || watchFindRef != nil {
		t.Fatalf("port.WaitQuery(shared_findings): ref=%v err=%v", watchFindRef, err)
	}
	if len(managedFindRows) != 1 || watchFindRes.Envelope == nil || len(watchFindRes.Envelope.Rows) != 1 {
		t.Fatalf("expected 1 finding on both paths: managed=%d watch=%+v", len(managedFindRows), watchFindRes.Envelope)
	}
	wVals := watchFindRes.Envelope.Rows[0].Values
	if wVals[0].Text != managedFindRows[0][0] || wVals[1].Text != managedFindRows[0][1] ||
		wVals[2].Text != managedFindRows[0][2] || wVals[3].Text != managedFindRows[0][3] {
		t.Fatalf("managed vs watch shared_findings mismatch: managed=%v watch=%+v", managedFindRows[0], wVals)
	}

	// (b) Paged source history (NextBeforeOrdinal != 0): MUST report Complete: false,
	//     CANNOT prove absence, and CANNOT advance a complete watermark!
	prev, err := port.Preview(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      "SELECT ordinal, path FROM source_changes",
		Mode:     sqlshape.ModeSatisfied,
	})
	if err != nil || !prev.Admitted {
		t.Fatalf("Preview(source_changes): prev=%+v err=%v", prev, err)
	}
	if prev.Complete || !strings.Contains(prev.IncompleteReason, "source_changes:paged_ledger_window_incomplete") {
		t.Fatalf("expected Complete=false with paged_ledger_window_incomplete, got complete=%v reason=%q", prev.Complete, prev.IncompleteReason)
	}
	absSub, absRef, err := port.Subscribe(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		SQL:      "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM source_changes WHERE path = 'nonexistent.go')",
		Mode:     sqlshape.ModeSatisfied,
	})
	if err != nil || absRef != nil {
		t.Fatalf("Subscribe(ModeAbsence on incomplete source_changes): ref=%v err=%v", absRef, err)
	}
	subState, ok := eng.SubscriptionByHandle(absSub.Handle)
	if !ok {
		t.Fatalf("missing absence subscription %s", absSub.Handle)
	}
	if subState.Complete || subState.State != queryengine.StateWaitingForCompleteness {
		t.Fatalf("incomplete source_changes must NOT prove absence or advance complete watermark: state=%s complete=%v", subState.State, subState.Complete)
	}

	// (c) Failed root read (non-git directory): MUST propagate error (NEVER empty success)!
	liveFrame := ws.DatabaseFrame(ctx, sess, "coordinator")
	if liveFrame == nil || len(liveFrame.Entries()) == 0 {
		t.Fatalf("expected live frame with non-git root entry")
	}
	nonGitEntry := liveFrame.Entries()[0]
	// Watch path: evaluating git_refs on non-git root MUST fail with an error, NOT empty success!
	if res, ref, gErr := port.WaitQuery(ctx, queryengine.ParsedBuiltin{
		Database: "$db/" + nonGitEntry.Name,
		SQL:      "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM git_refs)",
		Mode:     sqlshape.ModeSatisfied,
	}, nil, time.Second); gErr == nil && ref == nil && res.Envelope != nil {
		t.Fatalf("failed git root read must NOT succeed or prove absence: res=%+v", res)
	}
}
