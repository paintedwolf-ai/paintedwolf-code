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
	"github.com/lycaon/lycaon/internal/app/eventing"
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools/native/command"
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
		hostDB:  store,
		catalog: cat,
	})
	route := queryengine.RouteContext{
		ProjectID:             testdbseed.DefaultProjectID,
		SessionID:             "sess-vert-1",
		OwnerID:               "owner-vert-1",
		Role:                  "coordinator",
		VisibilityFingerprint: "vis-vert-1",
	}
	evaluator.BindManagedDatabase(route.SessionID, WatchDatabaseBinding{
		Operand:      "$db/records.db",
		AttachmentID: "att-records-1",
		DBPath:       hostDBPath,
		Complete:     true,
	})
	evaluator.BindManagedDatabase(route.SessionID, WatchDatabaseBinding{
		Operand:      "$db/root-b.db",
		AttachmentID: "att-root-b-1",
		DBPath:       rootBPath,
		Complete:     true,
	})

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
		BootID:              "boot-vert-2",
		Clock:               watch.RealClock{},
		Catalog:             cat,
		Evaluator:           evaluator,
		KeyProvider:         newAppWatchKeyProvider("vert-token"),
		Store:               qStore,
		RetainedStore:       retained,
		Arbiter:             arbiter,
		DefaultWakeDatabase: "$db/records.db",
	})
	restored, err := eng2.RestoreFromStore(ctx)
	if err != nil || restored != 1 {
		t.Fatalf("RestoreFromStore = (%d, %v), want (1, nil)", restored, err)
	}
	_ = recordrelations.All()
}

func TestVerticalBoundFrameRestrictedRecordsWithheldRowRebindAndRestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	hostDBPath := filepath.Join(dir, "host.db")
	store, err := db.OpenWithOptions(ctx, hostDBPath, db.UpgradeHooks{}, db.StoreOptions{FastTestSync: true})
	if err != nil {
		t.Fatalf("db.OpenWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Create a permission-projected records SQLite DB where a restricted view hides
	// the withheld row ('secret-1') and exposes only visible rows ('pub-1').
	projDBPath := filepath.Join(dir, "projected_records.db")
	projDB, err := sql.Open("sqlite", "file:"+projDBPath)
	if err != nil {
		t.Fatalf("open projected db: %v", err)
	}
	t.Cleanup(func() { _ = projDB.Close() })
	if _, err := projDB.ExecContext(ctx, `
CREATE TABLE watch_table_revisions (table_name TEXT PRIMARY KEY, revision INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL);
CREATE TABLE raw_items (id TEXT PRIMARY KEY, visibility TEXT NOT NULL, note TEXT NOT NULL);
CREATE VIEW restricted_items AS SELECT id, note FROM raw_items WHERE visibility = 'allowed';
INSERT INTO raw_items (id, visibility, note) VALUES ('pub-1', 'allowed', 'visible-note'), ('secret-1', 'withheld', 'hidden-note');
INSERT INTO watch_table_revisions (table_name, revision, updated_at) VALUES ('restricted_items', 1, '2026-12-22T00:00:00Z');
`); err != nil {
		t.Fatalf("seed projected db: %v", err)
	}

	rootAPath := filepath.Join(dir, "root-a.db")
	rootADB, err := sql.Open("sqlite", "file:"+rootAPath)
	if err != nil {
		t.Fatalf("open root-a.db: %v", err)
	}
	t.Cleanup(func() { _ = rootADB.Close() })
	if _, err := rootADB.ExecContext(ctx, `
CREATE TABLE watch_table_revisions (table_name TEXT PRIMARY KEY, revision INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL);
CREATE TABLE root_notes (id TEXT PRIMARY KEY, tag TEXT NOT NULL);
INSERT INTO root_notes (id, tag) VALUES ('pub-1', 'root-a-tag'), ('secret-1', 'root-a-secret');
INSERT INTO watch_table_revisions (table_name, revision, updated_at) VALUES ('root_notes', 1, '2026-12-22T00:00:00Z');
`); err != nil {
		t.Fatalf("seed root-a.db: %v", err)
	}

	cat := queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
		ExtraRelations: map[string]sqlshape.RelationSpec{
			"raw_items": {
				Name:          "raw_items",
				Watchable:     true,
				Kind:          sqlshape.RelationState,
				RevisionScope: sqlshape.ScopeProject,
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "main", Table: "restricted_items", Contract: sqlshape.ContractTransactional},
				},
				Columns: []string{"id", "visibility", "note"},
				Keys:    []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
			},
			"restricted_items": {
				Name:          "restricted_items",
				Watchable:     true,
				Kind:          sqlshape.RelationState,
				RevisionScope: sqlshape.ScopeProject,
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "main", Table: "restricted_items", Contract: sqlshape.ContractTransactional},
				},
				Columns: []string{"id", "note"},
				Keys:    []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
			},
			"root_notes": {
				Name:          "root_notes",
				Watchable:     true,
				Kind:          sqlshape.RelationState,
				RevisionScope: sqlshape.ScopeProject,
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "main", Table: "root_notes", Contract: sqlshape.ContractTransactional},
				},
				Columns: []string{"id", "tag"},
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
	arbiter := queryengine.NewSQLDeliveryArbiter(store, nil)

	var attMu sync.Mutex
	rootAAttachmentID := "root-a@epoch-1"
	recordsBound := true

	evaluator := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:  store,
		catalog: cat,
		binder: func(_ context.Context, _ queryengine.RouteContext, operand string) (*WatchDatabaseBinding, error) {
			attMu.Lock()
			defer attMu.Unlock()
			switch operand {
			case "$db/records.db":
				if !recordsBound {
					return nil, errors.New("records binding unavailable")
				}
				return &WatchDatabaseBinding{
					Operand:      "$db/records.db",
					AttachmentID: "records@epoch-1",
					DBPath:       projDBPath,
					Complete:     true,
				}, nil
			case "$db/root-a.db":
				return &WatchDatabaseBinding{
					Operand:      "$db/root-a.db",
					AttachmentID: rootAAttachmentID,
					DBPath:       rootAPath,
					Complete:     true,
				}, nil
			default:
				return nil, errors.New("unbound operand: " + operand)
			}
		},
	})

	eng := queryengine.NewEngine(queryengine.Config{
		BootID:              "boot-frame-1",
		Clock:               watch.RealClock{},
		Catalog:             cat,
		Evaluator:           evaluator,
		KeyProvider:         newAppWatchKeyProvider("frame-token"),
		Store:               qStore,
		RetainedStore:       retained,
		Arbiter:             arbiter,
		DefaultWakeDatabase: "$db/records.db",
	})
	route := queryengine.RouteContext{
		ProjectID:             testdbseed.DefaultProjectID,
		SessionID:             "sess-frame-1",
		OwnerID:               "owner-frame-1",
		Role:                  "coordinator",
		VisibilityFingerprint: "vis-frame-1",
	}
	port := &command.EngineWatchPort{
		Engine:      eng,
		Arbiter:     arbiter,
		Route:       route,
		RecordsDB:   true,
		Destination: "session_wake",
	}

	// 1. Public command WaitQuery through managed binding joins restricted records view + root attachment:
	//    MUST return ONLY visible 'pub-1' and NEVER withheld 'secret-1'!
	res, ref, err := port.WaitQuery(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		Attached: map[string]string{"ra": "$db/root-a.db"},
		SQL:      "SELECT r.id, r.note, ra.tag FROM restricted_items r JOIN ra.root_notes ra ON ra.id = r.id",
		Mode:     sqlshape.ModeSatisfied,
	}, nil, 2*time.Second)
	if err != nil || ref != nil {
		t.Fatalf("port.WaitQuery: ref=%v err=%v", ref, err)
	}
	if res.Envelope == nil || len(res.Envelope.Rows) != 1 || res.Envelope.Rows[0].Values[0].Text != "pub-1" || res.Envelope.Rows[0].Values[2].Text != "root-a-tag" {
		t.Fatalf("expected only authorized visible row [pub-1, visible-note, root-a-tag], got %+v", res.Envelope)
	}

	// 2. Rebinding root-a (new AttachmentID) MUST invalidate basis!
	sub, _ := eng.Subscription(res.Envelope.WatchID)
	snap, err := evaluator.Evaluate(ctx, route, sub)
	if err != nil {
		t.Fatalf("Evaluate before rebind: %v", err)
	}
	if ok, err := evaluator.ValidateBasis(ctx, route, snap); err != nil || !ok {
		t.Fatalf("ValidateBasis before rebind = (%v, %v), want (true, nil)", ok, err)
	}
	attMu.Lock()
	rootAAttachmentID = "root-a@epoch-2"
	attMu.Unlock()
	if ok, err := evaluator.ValidateBasis(ctx, route, snap); err != nil || ok {
		t.Fatalf("ValidateBasis after rebind = (%v, %v), want (false, nil)", ok, err)
	}

	// 3. Unbound records MUST fail closed (never fall back to raw host DB path).
	attMu.Lock()
	recordsBound = false
	attMu.Unlock()
	if facts, err := evaluator.Authorize(ctx, route, sqlshape.AnalyzeRequest{
		Database: "$db/records.db",
		SQL:      "SELECT id FROM restricted_items",
	}); err != nil || facts.Compiled {
		t.Fatalf("expected unbound records to fail closed, got compiled=%v err=%v", facts.Compiled, err)
	}

	// 4. Restart restores subscription cleanly.
	attMu.Lock()
	recordsBound = true
	attMu.Unlock()
	if _, subRef, err := port.Subscribe(ctx, queryengine.ParsedBuiltin{
		Database: "$db/records.db",
		Attached: map[string]string{"ra": "$db/root-a.db"},
		SQL:      "SELECT r.id FROM restricted_items r JOIN ra.root_notes ra ON ra.id = r.id WHERE r.id = 'never'",
		Mode:     sqlshape.ModeSatisfied,
	}); err != nil || subRef != nil {
		t.Fatalf("port.Subscribe: ref=%v err=%v", subRef, err)
	}
	eng2 := queryengine.NewEngine(queryengine.Config{
		BootID:              "boot-frame-2",
		Clock:               watch.RealClock{},
		Catalog:             cat,
		Evaluator:           evaluator,
		KeyProvider:         newAppWatchKeyProvider("frame-token"),
		Store:               qStore,
		RetainedStore:       retained,
		Arbiter:             arbiter,
		DefaultWakeDatabase: "$db/records.db",
	})
	if restored, err := eng2.RestoreFromStore(ctx); err != nil || restored < 1 {
		t.Fatalf("RestoreFromStore = (%d, %v), want >=1", restored, err)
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

	// Live profile grant owner via real sandbox.Boundary with dynamic per-session ProfileSource.
	var profMu sync.Mutex
	liveProfile := sandbox.ToolProfile{
		ID:      "coordinator",
		Tools:   map[string]bool{"command": true},
		Records: nil, // all 5 kinds initially
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{liveProfile})
	boundary.SetProfileSource(func(_ context.Context, _ string) []sandbox.ToolProfile {
		profMu.Lock()
		defer profMu.Unlock()
		return []sandbox.ToolProfile{liveProfile}
	})

	// 1. Missing secret screening authority MUST fail closed (never permit unscreened retention).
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

	// 2. With live Matcher, secrets are redacted before persistence.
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

	// 3. Same-ID permission narrowing WITHOUT changing session Mode or Roots MUST change
	//    the live visibility fingerprint and block disclosure via ValidateBasis!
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
	// Narrow profile grants for the SAME ID ("coordinator") without touching session Mode or Roots!
	profMu.Lock()
	liveProfile.Records = []recordrelations.Kind{recordrelations.CoordinationKind}
	liveProfile.CommandScope = recordrelations.CommandScopeRecords
	profMu.Unlock()

	live2, err := b.resolveLiveWatchRouteForBase(ctx, baseRoute)
	if err != nil {
		t.Fatalf("resolveLiveWatchRouteForBase(2): %v", err)
	}
	if live2.VisibilityFingerprint == live1.VisibilityFingerprint {
		t.Fatalf("expected same-ID profile grant narrowing to change VisibilityFingerprint")
	}
	eval := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:      store,
		liveResolve: b.resolveLiveWatchRoute,
	})
	if ok, err := eval.ValidateBasis(ctx, live1, queryengine.EvalSnapshot{VisibilityFingerprint: live1.VisibilityFingerprint}); err != nil || ok {
		t.Fatalf("expected ValidateBasis to reject narrowed profile grants, got ok=%v err=%v", ok, err)
	}

	// 4. Missing session owner OR missing grant owner MUST return ErrAuthorityOutage
	//    (NEVER retaining stored VisibilityFingerprint) with zero disclosure!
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

	// 5. Root incarnation bump changes live fingerprint while session stays alive.
	if _, err := store.ExecContext(ctx, `UPDATE projects SET roots_generation = roots_generation + 1 WHERE id = ?`, testdbseed.DefaultProjectID); err != nil {
		t.Fatalf("bump roots_generation: %v", err)
	}
	live3, err := b.resolveLiveWatchRouteForBase(ctx, baseRoute)
	if err != nil || live3.VisibilityFingerprint == live2.VisibilityFingerprint {
		t.Fatalf("expected root incarnation bump to change fingerprint: err=%v", err)
	}

	// 6. Deleting the session produces ErrAuthorityRevoked (not outage).
	if err := sessions.Sessions.Delete(ctx, sess.ID); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if _, err := b.resolveLiveWatchRouteForBase(ctx, baseRoute); !errors.Is(err, queryengine.ErrAuthorityRevoked) {
		t.Fatalf("expected ErrAuthorityRevoked for deleted session, got %v", err)
	}

	// 7. Canceled context (transient outage) produces ErrAuthorityOutage (not revocation).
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

	if _, err := store.ExecContext(ctx, `
CREATE TABLE watch_obs_items (id TEXT PRIMARY KEY, ready INTEGER NOT NULL);
CREATE TABLE watch_test_items (id TEXT PRIMARY KEY, state TEXT NOT NULL);
`); err != nil {
		t.Fatalf("create tables: %v", err)
	}

	cat := queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
		ExtraRelations: map[string]sqlshape.RelationSpec{
			"watch_obs_items": {
				Name:          "watch_obs_items",
				Watchable:     true,
				Kind:          sqlshape.RelationState,
				RevisionScope: sqlshape.ScopeProject,
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "observed", Table: string(wire.EventTopicSettings), Contract: sqlshape.ContractObserved},
				},
				Columns: []string{"id", "ready"},
				Keys:    []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
			},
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
	deliveredCh := make(chan queryengine.DeliveryEnvelope, 8)
	arbiter := queryengine.NewSQLDeliveryArbiter(store, func(env queryengine.DeliveryEnvelope) {
		deliveredCh <- env
	})

	evaluator := newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB:  store,
		catalog: cat,
	})
	route := queryengine.RouteContext{
		ProjectID:             testdbseed.DefaultProjectID,
		SessionID:             "sess-obs-1",
		OwnerID:               "owner-obs-1",
		Role:                  "coordinator",
		VisibilityFingerprint: "vis-obs-1",
	}
	evaluator.BindManagedDatabase(route.SessionID, WatchDatabaseBinding{
		Operand:      "$db/records.db",
		AttachmentID: "att-obs-records",
		DBPath:       hostDBPath,
		Complete:     true,
	})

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

	// 1. Strict per-database wake: advancing a different database OR absent database
	//    with the SAME table name MUST NOT wake $db/records.db!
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
	// Wrong database (same table name): must NOT schedule evaluation.
	eng.SignalAdvance(queryengine.AdvanceEvent{
		Kind:     queryengine.AdvanceData,
		Store:    queryengine.StoreKey{Database: "$db/other-root.db", Store: "main", Table: "watch_test_items"},
		Revision: 5,
	})
	// Absent database (must NEVER wildcard!): must NOT schedule evaluation.
	eng.SignalAdvance(queryengine.AdvanceEvent{
		Kind:     queryengine.AdvanceData,
		Store:    queryengine.StoreKey{Database: "", Store: "main", Table: "watch_test_items"},
		Revision: 6,
	})
	if n := eng.StepScheduler(ctx); n != 0 {
		t.Fatalf("expected 0 evaluations on wrong/absent database advance, got %d", n)
	}

	// 2. Real observed-advance path via events.Hub -> NotifyObservedAdvance -> scheduler!
	hub := events.NewMemoryHub()
	b := &serveBuilder{
		startup: startupBootstrap{ctx: ctx},
		events:  &eventing.Runtime{Hub: hub},
	}
	_ = b // hub used directly below identically to wireWatchQueryEngine
	wakeCh := make(chan struct{}, 4)
	evaluator.SetObservedWakeHandler(func(storeKey queryengine.StoreKey, rev int64) {
		eng.SignalAdvance(queryengine.AdvanceEvent{
			Kind:     queryengine.AdvanceData,
			Store:    storeKey,
			Revision: rev,
		})
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	})
	evCh, unsub, err := hub.Subscribe(ctx, events.Subscription{
		Viewer: people.Person{ID: "watch-query-engine", Role: wire.PersonRoleOwner},
	})
	if err != nil {
		t.Fatalf("hub.Subscribe: %v", err)
	}
	defer unsub()
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		var seq int64
		for {
			select {
			case <-ctx.Done():
				return
			case env := <-evCh:
				seq++
				evaluator.NotifyObservedAdvance(queryengine.StoreKey{
					Database: "$db/records.db",
					Store:    "observed",
					Table:    string(env.Topic),
				}, seq)
			case <-wakeCh:
				eng.StepScheduler(ctx)
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-pumpDone
	})

	_, ref, err = eng.Register(ctx, queryengine.RegisterInput{
		WatchID: "w-obs-delayed",
		Handle:  "w_obs_delayed",
		Route:   route,
		Request: sqlshape.AnalyzeRequest{
			Database: "$db/records.db",
			SQL:      "SELECT id FROM watch_obs_items WHERE ready = 1",
			Mode:     sqlshape.ModeSatisfied,
		},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register w-obs-delayed: ref=%v err=%v", ref, err)
	}
	// Insert row and publish observed event on hub -> MUST wake automatically!
	if _, err := store.ExecContext(ctx, `INSERT INTO watch_obs_items (id, ready) VALUES ('obs-1', 1)`); err != nil {
		t.Fatalf("insert watch_obs_items: %v", err)
	}
	if err := hub.Publish(ctx, wire.EventTopicSettings, events.PublishKey{Facet: "test"}, wire.SettingsEvent{Action: "updated"}); err != nil {
		t.Fatalf("hub.Publish: %v", err)
	}
	select {
	case env := <-deliveredCh:
		if env.WatchID != "w-obs-delayed" || len(env.Rows) != 1 || env.Rows[0].Values[0].Text != "obs-1" {
			t.Fatalf("unexpected observed delivery: %+v", env)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for delayed observed advance delivery")
	}

	// 3. Failed occurrence watermark read MUST return an error and NEVER Complete: true!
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
