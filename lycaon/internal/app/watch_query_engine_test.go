package app

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/app/deviceidentity"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestVerticalRealSQLiteExecutionAttachedDatabasesAndAutoWake(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir := t.TempDir()
	hostDBPath := filepath.Join(dir, "host.db")
	wakeCh := make(chan struct{}, 8)

	// Open real on-disk host DB with production WatchRevisions enabled on a watched table.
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

	// Create a second independent attached SQLite database with the IDENTICAL relation name!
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

	var delMu sync.Mutex
	var delivered []queryengine.DeliveryEnvelope
	deliveredCh := make(chan queryengine.DeliveryEnvelope, 8)
	arbiter := queryengine.NewSQLDeliveryArbiter(store, func(env queryengine.DeliveryEnvelope) {
		delMu.Lock()
		delivered = append(delivered, env)
		delMu.Unlock()
		deliveredCh <- env
	})

	evaluator := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:     store,
		hostDBPath: hostDBPath,
		catalog:    cat,
	})
	route := queryengine.RouteContext{
		ProjectID:             testdbseed.DefaultProjectID,
		SessionID:             "sess-vert-1",
		OwnerID:               "owner-vert-1",
		Role:                  "coordinator",
		VisibilityFingerprint: "vis-vert-1",
	}
	evaluator.BindDatabase(route.SessionID, "$db/records.db", hostDBPath)
	evaluator.BindDatabase(route.SessionID, "$db/root-b.db", rootBPath)

	// 1. Real SQLite authorizer MUST deny mutating SQL (DELETE / INSERT) and unbound DBs!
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
		BootID:        "boot-vert-1",
		Clock:         watch.RealClock{},
		Catalog:       cat,
		Evaluator:     evaluator,
		KeyProvider:   newAppWatchKeyProvider("vert-token"),
		Store:         qStore,
		RetainedStore: retained,
		Arbiter:       arbiter,
	})

	// Start the real event-driven wake pump (no manual StepScheduler calls!).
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
						eng.SignalAdvance(queryengine.AdvanceEvent{
							Kind:           queryengine.AdvanceKind(wr.AdvanceKind),
							Store:          queryengine.StoreKey{Store: wr.Store, Table: wr.Table},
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

	// 2. Register a subscription joining main.watch_test_items with attached other.watch_test_items
	//    using a bound parameter (? = 'open').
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

	// 3. Rolled-back write MUST stay quiet.
	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_test_items (id, state, note) VALUES ('r1', 'open', 'rolled-back')`); err != nil {
		t.Fatalf("insert rolled-back: %v", err)
	}
	_ = tx.Rollback()

	// 4. False-predicate committed write ('closed' != 'open') MUST stay quiet.
	if _, err := store.ExecContext(ctx, `INSERT INTO watch_test_items (id, state, note) VALUES ('c1', 'closed', 'quiet')`); err != nil {
		t.Fatalf("insert false-predicate: %v", err)
	}
	select {
	case env := <-deliveredCh:
		t.Fatalf("false predicate or rollback must not deliver, got %+v", env)
	case <-time.After(150 * time.Millisecond):
	}

	// 5. WAL checkpoint with active watches must succeed cleanly.
	if _, err := store.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("wal_checkpoint with active watch: %v", err)
	}

	// 6. Matching committed write ('open') MUST wake automatically via WatchRevisions -> wakeCh
	//    with ZERO manual StepScheduler calls and return the REAL joined row from SQLite!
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

	// 7. Verify independent revision on attached root-b.db vs main.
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

	// 8. Restart recovery into fresh Engine restores subscription cleanly.
	eng2 := queryengine.NewEngine(queryengine.Config{
		BootID:        "boot-vert-2",
		Clock:         watch.RealClock{},
		Catalog:       cat,
		Evaluator:     evaluator,
		KeyProvider:   newAppWatchKeyProvider("vert-token"),
		Store:         qStore,
		RetainedStore: retained,
		Arbiter:       arbiter,
	})
	restored, err := eng2.RestoreFromStore(ctx)
	if err != nil || restored != 1 {
		t.Fatalf("RestoreFromStore = (%d, %v), want (1, nil)", restored, err)
	}
	// Ensure recordrelations import stays exercised.
	_ = recordrelations.All()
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

	// 1. Missing secret screening authority MUST fail closed (never permit unscreened retention).
	bNoScreen := &serveBuilder{
		startup:  startupBootstrap{ctx: ctx},
		storage:  persistence.Runtime{Database: store, Sessions: sessions, Projects: projects},
		identity: deviceidentity.Credentials{Token: "tok"},
		settings: configuration.Runtime{SessionLimits: settings.DefaultSessionLimits()},
		security: &security.Runtime{Matcher: nil},
	}
	strictStore := queryengine.NewSQLRetainedBodyStoreStrict(store, nil, func(c context.Context, s string) (string, error) {
		if bNoScreen.security == nil || bNoScreen.security.Matcher == nil {
			return "", queryengine.ErrScreeningUnavailable
		}
		return bNoScreen.security.Matcher.RedactString(c, s), nil
	})
	if _, err := strictStore.StoreRetainedRows(ctx, "w-1", "r-1", []queryengine.Row{{
		Values:      []sqlshape.ParamValue{sqlshape.TextParam("ghp_1234567890abcdefghijklmnopqrstuvwxyz1234")},
		Persistable: true,
	}}, time.Now().UTC().Add(time.Hour)); !errors.Is(err, queryengine.ErrScreeningUnavailable) {
		t.Fatalf("expected ErrScreeningUnavailable when Matcher is nil, got %v", err)
	}

	// 2. With live Matcher, secrets are redacted before persistence.
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	if err != nil {
		t.Fatalf("BuildMatcher: %v", err)
	}
	bNoScreen.security.Matcher = matcher
	secret := "ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"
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

	// 3. Live authority resolution changes visibility fingerprint while session remains alive
	//    (e.g. project RootsGeneration bumps -> ValidateBasis fails closed!).
	baseRoute := queryengine.RouteContext{
		ProjectID: testdbseed.DefaultProjectID,
		SessionID: sess.ID,
		OwnerID:   sess.ID,
	}
	live1, err := bNoScreen.resolveLiveWatchRouteForBase(ctx, baseRoute)
	if err != nil || live1.VisibilityFingerprint == "" {
		t.Fatalf("resolveLiveWatchRouteForBase(1): %+v err=%v", live1, err)
	}
	// Bump project roots_generation while session stays alive.
	if _, err := store.ExecContext(ctx, `UPDATE projects SET roots_generation = roots_generation + 1 WHERE id = ?`, testdbseed.DefaultProjectID); err != nil {
		t.Fatalf("bump roots_generation: %v", err)
	}
	live2, err := bNoScreen.resolveLiveWatchRouteForBase(ctx, baseRoute)
	if err != nil {
		t.Fatalf("resolveLiveWatchRouteForBase(2): %v", err)
	}
	if live2.VisibilityFingerprint == live1.VisibilityFingerprint {
		t.Fatalf("expected live visibility fingerprint to change on root incarnation bump")
	}
	eval := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:      store,
		liveResolve: bNoScreen.resolveLiveWatchRoute,
	})
	if ok, err := eval.ValidateBasis(ctx, live1, queryengine.EvalSnapshot{VisibilityFingerprint: live1.VisibilityFingerprint}); err != nil || ok {
		t.Fatalf("expected ValidateBasis to reject stale root incarnation, got ok=%v err=%v", ok, err)
	}

	// 4. Deleting the session produces ErrAuthorityRevoked (not outage).
	if err := sessions.Sessions.Delete(ctx, sess.ID); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if _, err := bNoScreen.resolveLiveWatchRouteForBase(ctx, baseRoute); !errors.Is(err, queryengine.ErrAuthorityRevoked) {
		t.Fatalf("expected ErrAuthorityRevoked for deleted session, got %v", err)
	}

	// 5. Canceled context (transient outage) produces ErrAuthorityOutage (not revocation).
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, err := bNoScreen.resolveLiveWatchRouteForBase(canceledCtx, baseRoute); !errors.Is(err, queryengine.ErrAuthorityOutage) {
		t.Fatalf("expected ErrAuthorityOutage on canceled DB lookup, got %v", err)
	}
}
