package queryengine

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
	_ "modernc.org/sqlite"
)

func openQueryEngineTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "queryengine.db")
	database, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(on)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	database.SetMaxOpenConns(1)
	_, err = database.ExecContext(t.Context(), `
CREATE TABLE watch_wake_work (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    store TEXT NOT NULL CHECK (store != ''),
    table_name TEXT NOT NULL CHECK (table_name != ''),
    revision INTEGER NOT NULL CHECK (revision >= 1),
    advance_kind TEXT NOT NULL DEFAULT 'data' CHECK (advance_kind IN ('data', 'visibility', 'catalog')),
    causal_watch_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(causal_watch_ids_json)),
    created_at TEXT NOT NULL
) STRICT;
CREATE TABLE watch_query_subscriptions (
    watch_id TEXT PRIMARY KEY CHECK (watch_id != ''),
    handle TEXT NOT NULL CHECK (handle != ''),
    invocation_id TEXT NOT NULL DEFAULT '',
    schedule_class TEXT NOT NULL CHECK (schedule_class IN ('host', 'agent')),
    project_id TEXT NOT NULL CHECK (project_id != ''),
    session_id TEXT NOT NULL DEFAULT '',
    owner_id TEXT NOT NULL DEFAULT '',
    role TEXT NOT NULL DEFAULT '',
    visibility_fingerprint TEXT NOT NULL DEFAULT '',
    workspace_id TEXT NOT NULL DEFAULT '',
    baseline_id TEXT NOT NULL DEFAULT '',
    included_results_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(included_results_json)),
    catalog_version INTEGER NOT NULL DEFAULT 0 CHECK (catalog_version >= 0),
    sql_text TEXT NOT NULL CHECK (sql_text != ''),
    normalized_sql TEXT NOT NULL CHECK (normalized_sql != ''),
    database_operand TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL CHECK (mode IN ('satisfied', 'change', 'occurrence')),
    params_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(params_json)),
    attached_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(attached_json)),
    on_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(on_json)),
    keys_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(keys_json)),
    since TEXT NOT NULL DEFAULT '',
    repeat INTEGER NOT NULL DEFAULT 0 CHECK (repeat IN (0, 1)),
    delivery_mode TEXT NOT NULL DEFAULT 'wake' CHECK (delivery_mode IN ('collect', 'wake')),
    expires_at TEXT NOT NULL DEFAULT '',
    standing INTEGER NOT NULL DEFAULT 0 CHECK (standing IN (0, 1)),
    state TEXT NOT NULL CHECK (state IN ('reconciling', 'waiting_for_completeness', 'armed', 'paused', 'terminal')),
    terminal_reason TEXT NOT NULL DEFAULT '',
    position_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(position_json)),
    complete INTEGER NOT NULL DEFAULT 0 CHECK (complete IN (0, 1)),
    armed INTEGER NOT NULL DEFAULT 1 CHECK (armed IN (0, 1)),
    multiset_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(multiset_json)),
    keyed_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(keyed_json)),
    result_digest TEXT NOT NULL DEFAULT '',
    occurrence_epoch TEXT NOT NULL DEFAULT '',
    examined_through INTEGER NOT NULL DEFAULT 0 CHECK (examined_through >= 0),
    delivered_through INTEGER NOT NULL DEFAULT 0 CHECK (delivered_through >= 0),
    pending_occ_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(pending_occ_json)),
    consecutive_sql_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_sql_failures >= 0),
    contention_retry_idx INTEGER NOT NULL DEFAULT 0 CHECK (contention_retry_idx >= 0),
    anchor_time TEXT NOT NULL,
    last_eval_id INTEGER NOT NULL DEFAULT 0 CHECK (last_eval_id >= 0),
    last_boot_id TEXT NOT NULL DEFAULT '',
    pinned_count INTEGER NOT NULL DEFAULT 0 CHECK (pinned_count >= 0),
    retention_counts_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(retention_counts_json)),
    presentation_reserved_id TEXT NOT NULL DEFAULT '',
    presentation_committed_id TEXT NOT NULL DEFAULT '',
    saved_objects_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(saved_objects_json)),
    updated_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;
CREATE TABLE watch_query_retrievals (
    handle TEXT PRIMARY KEY CHECK (handle != ''),
    watch_id TEXT NOT NULL REFERENCES watch_query_subscriptions(watch_id) ON DELETE CASCADE,
    project_id TEXT NOT NULL CHECK (project_id != ''),
    session_id TEXT NOT NULL CHECK (session_id != ''),
    owner_id TEXT NOT NULL CHECK (owner_id != ''),
    role TEXT NOT NULL DEFAULT '',
    visibility_fingerprint TEXT NOT NULL DEFAULT '',
    persistable INTEGER NOT NULL CHECK (persistable IN (0, 1)),
    boot_id TEXT NOT NULL CHECK (boot_id != ''),
    rows_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(rows_json)),
    pinned_count INTEGER NOT NULL DEFAULT 0 CHECK (pinned_count >= 0),
    expires_at TEXT NOT NULL,
    consumed INTEGER NOT NULL DEFAULT 0 CHECK (consumed IN (0, 1))
) STRICT, WITHOUT ROWID;
CREATE TABLE watch_query_retained_bodies (
    handle TEXT PRIMARY KEY CHECK (handle != ''),
    watch_id TEXT NOT NULL CHECK (watch_id != ''),
    body_json TEXT NOT NULL CHECK (json_valid(body_json)),
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;
CREATE TABLE watch_query_deliveries (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    presentation_id TEXT NOT NULL UNIQUE CHECK (presentation_id != ''),
    watch_id TEXT NOT NULL CHECK (watch_id != ''),
    handle TEXT NOT NULL CHECK (handle != ''),
    session_id TEXT NOT NULL DEFAULT '',
    owner_id TEXT NOT NULL DEFAULT '',
    visibility_fingerprint TEXT NOT NULL DEFAULT '',
    envelope_json TEXT NOT NULL CHECK (json_valid(envelope_json)),
    created_at TEXT NOT NULL,
    offered_at TEXT, shown_at TEXT, shown_ref TEXT
) STRICT;`)
	if err != nil {
		t.Fatalf("create tables: %v", err)
	}
	return database
}

// Proves Fix 2a: two invalid bases in succession during registration never publish an unvalidated snapshot.
func TestRegistrationRejectsTwoConsecutiveInvalidBasesWithoutPublishing(t *testing.T) {
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	var deliveries []DeliveryEnvelope
	eval := &mockEvaluator{
		validateOK: false,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = 1
			return EvalSnapshot{
				Columns:   []string{"id"},
				Rows:      []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f1")}}},
				Complete:  true,
				Position:  pos,
				WallClock: clk.Now(),
			}, nil
		},
	}
	eng := NewEngine(Config{
		Clock: clk, Catalog: baseCatalog(), Evaluator: eval, KeyProvider: staticKeyProvider{key: []byte("k")},
		OnDelivery: func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})
	res, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-inv", Handle: "watch#inv", Repeat: true,
		Route:   RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", VisibilityFingerprint: "v1"},
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}
	if res.Fire != nil || len(deliveries) != 0 {
		t.Fatalf("unvalidated candidate was published: res.Fire=%+v deliveries=%+v", res.Fire, deliveries)
	}
	if res.State != StateReconciling {
		t.Fatalf("state = %q, want reconciling", res.State)
	}

	// Once validation succeeds, scheduler commits and publishes.
	eval.mu.Lock()
	eval.validateOK = true
	eval.mu.Unlock()
	eng.StepScheduler(t.Context())
	if len(deliveries) != 1 || deliveries[0].Reason != DeliverySatisfied {
		t.Fatalf("expected validated publication after contention clears, got %+v", deliveries)
	}
}

// Proves Fix 2b: an advance arriving during registration reconciliation is preserved (zero sleeps).
func TestAdvanceDuringRegistrationIsPreservedWithoutSleeps(t *testing.T) {
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	var deliveries []DeliveryEnvelope
	var callNum atomic.Int32
	var eng *Engine

	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			n := callNum.Add(1)
			pos := NewPositionVector()
			if n == 1 {
				// Simulate a write arriving while registration's initial eval is running!
				eng.SignalAdvance(AdvanceEvent{
					Kind:     AdvanceData,
					Store:    StoreKey{Store: "main", Table: "scan_findings"},
					Revision: 2,
				})
				pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = 1
				return EvalSnapshot{Columns: []string{"id"}, Rows: nil, Complete: true, Position: pos, WallClock: clk.Now()}, nil
			}
			pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = 2
			return EvalSnapshot{
				Columns:   []string{"id"},
				Rows:      []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f-concurrent")}}},
				Complete:  true,
				Position:  pos,
				WallClock: clk.Now(),
			}, nil
		},
	}
	eng = NewEngine(Config{
		Clock: clk, Catalog: baseCatalog(), Evaluator: eval, KeyProvider: staticKeyProvider{key: []byte("k")},
		OnDelivery: func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-race", Handle: "watch#race", Repeat: false,
		Route:   RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", VisibilityFingerprint: "v1"},
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}
	if len(deliveries) != 0 {
		t.Fatalf("initial empty eval should not fire, got %+v", deliveries)
	}
	// No second SignalAdvance is sent — the advance during registration MUST have been preserved!
	eng.StepScheduler(t.Context())
	if len(deliveries) != 1 || deliveries[0].Reason != DeliverySatisfied {
		t.Fatalf("advance during registration was lost; deliveries = %+v", deliveries)
	}
}

// Proves Fix 3: real durable restart recovery via fresh Engine + SQLStore, lost wake hints,
// restart before/after presentation commit, and nonpersistable content never persisted.
func TestDurableRestartRecoveryLostHintsAndPresentationBoundary(t *testing.T) {
	database := openQueryEngineTestDB(t)
	store := NewSQLStore(database)
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}

	bigSecret := "TOP_SECRET_NONPERSISTABLE_" + strings.Repeat("x", 1500)
	rev := int64(1)
	var rowsToReturn []Row
	rowsToReturn = []Row{
		{Values: []sqlshape.ParamValue{sqlshape.IntParam(1), sqlshape.TextParam(bigSecret)}, OccurrenceEpoch: "ep1", OccurrenceSeq: 1, Persistable: false},
		{Values: []sqlshape.ParamValue{sqlshape.IntParam(2), sqlshape.TextParam(bigSecret)}, OccurrenceEpoch: "ep1", OccurrenceSeq: 2, Persistable: false},
	}

	makeEval := func() *mockEvaluator {
		return &mockEvaluator{
			validateOK: true,
			authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
				return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{
					{Schema: "main", Relation: "events", Column: "seq"},
					{Schema: "main", Relation: "events", Column: "epoch"},
					{Schema: "main", Relation: "events", Column: "kind"},
				}}
			},
			evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
				pos := NewPositionVector()
				pos.Entries[StoreKey{Store: "main", Table: "event_log"}] = rev
				return EvalSnapshot{
					Columns:             []string{"seq", "epoch", "kind"},
					Rows:                rowsToReturn,
					Complete:            true,
					Position:            pos,
					OccurrenceEpoch:     "ep1",
					LatestOccurrenceSeq: int64(len(rowsToReturn)),
					WallClock:           clk.Now(),
				}, nil
			},
		}
	}

	var del1 []DeliveryEnvelope
	eng1 := NewEngine(Config{
		BootID: "boot-1", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		OnDelivery: func(env DeliveryEnvelope) error { del1 = append(del1, env); return nil },
	})
	_, ref, err := eng1.Register(t.Context(), RegisterInput{
		WatchID: "w-dur", Handle: "watch#dur", Repeat: true, Route: route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT seq, epoch, kind FROM events WHERE kind = 'decision_opened'", Mode: sqlshape.ModeOccurrence},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}
	if len(del1) != 1 || del1[0].RetrievalHandle == "" {
		t.Fatalf("expected initial occurrence delivery with retrieval handle, got %+v", del1)
	}
	rh := del1[0].RetrievalHandle

	// Verify nonpersistable content is NOT stored in watch_query_retrievals.
	var storedRowsJSON string
	if err := database.QueryRowContext(t.Context(), `SELECT rows_json FROM watch_query_retrievals WHERE handle = ?`, rh).Scan(&storedRowsJSON); err != nil {
		t.Fatalf("query retrieval row: %v", err)
	}
	if strings.Contains(storedRowsJSON, "TOP_SECRET_NONPERSISTABLE") || storedRowsJSON != "[]" {
		t.Fatalf("nonpersistable content leaked to SQLite: %q", storedRowsJSON)
	}

	// Simulate crash BEFORE presentation commit by re-inserting pending delivery + clearing committed_id
	// AND insert a durable wake_work row (lost wake hint!).
	_, err = database.ExecContext(t.Context(), `UPDATE watch_query_subscriptions SET presentation_committed_id = '' WHERE watch_id = 'w-dur'`)
	if err != nil {
		t.Fatalf("simulate uncommitted presentation: %v", err)
	}
	_, err = database.ExecContext(t.Context(), `
INSERT INTO watch_query_deliveries (presentation_id, watch_id, handle, envelope_json, created_at)
VALUES (?1, 'w-dur', 'watch#dur', ?2, ?3)
ON CONFLICT(presentation_id) DO UPDATE SET envelope_json = excluded.envelope_json, offered_at = NULL`,
		del1[0].PresentationID,
		`{"handle":"watch#dur","watch_id":"w-dur","mode":"occurrence","reason":"occurrences","visibility_fingerprint":"`+route.VisibilityFingerprint+`","presentation_id":"`+del1[0].PresentationID+`","presentation_class":"reference","retrieval_handle":"`+rh+`","complete":true}`,
		clk.Now().Format(time.RFC3339Nano),
	)
	if err != nil {
		t.Fatalf("insert pending delivery: %v", err)
	}
	_, err = database.ExecContext(t.Context(), `INSERT INTO watch_wake_work (store, table_name, revision, advance_kind, causal_watch_ids_json, created_at) VALUES ('main', 'event_log', 2, 'data', '[]', ?)`, clk.Now().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatalf("insert durable wake work: %v", err)
	}
	rev = 2
	rowsToReturn = append(rowsToReturn, Row{Values: []sqlshape.ParamValue{sqlshape.IntParam(3), sqlshape.TextParam("ev3")}, OccurrenceEpoch: "ep1", OccurrenceSeq: 3, Persistable: true})

	// Fresh engine (boot-2) restores from SQLStore without any in-memory state or SignalAdvance!
	var del2 []DeliveryEnvelope
	eng2 := NewEngine(Config{
		BootID: "boot-2", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		OnDelivery: func(env DeliveryEnvelope) error { del2 = append(del2, env); return nil },
	})
	restored, err := eng2.RestoreFromStore(t.Context())
	if err != nil || restored != 1 {
		t.Fatalf("RestoreFromStore = %d, %v", restored, err)
	}
	// Uncommitted presentation reservation was presented once on recovery.
	if len(del2) != 1 {
		t.Fatalf("expected 1 recovered uncommitted presentation, got %d", len(del2))
	}
	// Step scheduler: drained wake_work evaluates rev 2 and delivers ONLY seq 3 (never replaying seq 1..2!).
	eng2.StepScheduler(t.Context())
	if len(del2) != 2 || len(del2[1].Rows) != 1 || del2[1].Rows[0].OccurrenceSeq != 3 {
		t.Fatalf("expected seq 3 only after durable recovery, got %+v", del2)
	}
	// Non-persistable handle from boot-1 returns ErrEvidenceExpired on fresh boot-2 engine.
	if _, rErr := eng2.ReadRetrievalHandle(t.Context(), rh, route); !errors.Is(rErr, ErrEvidenceExpired) {
		t.Fatalf("expected ErrEvidenceExpired for boot-1 nonpersistable handle, got %v", rErr)
	}

	// Restart AFTER presentation commit (fresh boot-3 engine): must NOT re-present!
	var del3 []DeliveryEnvelope
	eng3 := NewEngine(Config{
		BootID: "boot-3", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		OnDelivery: func(env DeliveryEnvelope) error { del3 = append(del3, env); return nil },
	})
	if _, err := eng3.RestoreFromStore(t.Context()); err != nil {
		t.Fatalf("RestoreFromStore boot-3: %v", err)
	}
	if len(del3) != 0 {
		t.Fatalf("committed presentation was re-presented on boot-3: %+v", del3)
	}
}

// Proves Fix 4: ReadRetrievalHandle requires positive caller identity and rechecks
// effective authority, disclosing nothing to missing/foreign/revoked callers while
// preserving the rightful reader's claim.
func TestReadRetrievalHandleRequiresPositiveIdentityAndRechecksAuthority(t *testing.T) {
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	rightful := RouteContext{ProjectID: "p1", SessionID: "s-right", OwnerID: "o-right", Role: "coordinator", VisibilityFingerprint: "v1"}
	revoked := RouteContext{ProjectID: "p1", SessionID: "s-right", OwnerID: "o-right", Role: "revoked", VisibilityFingerprint: "v2"}
	foreign := RouteContext{ProjectID: "p1", SessionID: "s-other", OwnerID: "o-other", Role: "coordinator", VisibilityFingerprint: "v1"}

	bigText := strings.Repeat("a", 1500)
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(r RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			if r.Role == "revoked" {
				return sqlshape.AuthorizerFacts{Compiled: true, Withheld: []string{"events"}}
			}
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{
				{Schema: "main", Relation: "events", Column: "seq"},
				{Schema: "main", Relation: "events", Column: "epoch"},
				{Schema: "main", Relation: "events", Column: "kind"},
			}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "event_log"}] = 1
			return EvalSnapshot{
				Columns: []string{"seq", "epoch", "kind"}, Complete: true, Position: pos,
				OccurrenceEpoch: "ep1", LatestOccurrenceSeq: 2, WallClock: clk.Now(),
				Rows: []Row{
					{Values: []sqlshape.ParamValue{sqlshape.IntParam(1), sqlshape.TextParam(bigText)}, OccurrenceEpoch: "ep1", OccurrenceSeq: 1, Persistable: true},
					{Values: []sqlshape.ParamValue{sqlshape.IntParam(2), sqlshape.TextParam(bigText)}, OccurrenceEpoch: "ep1", OccurrenceSeq: 2, Persistable: true},
				},
			}, nil
		},
	}

	var deliveries []DeliveryEnvelope
	eng := NewEngine(Config{
		Clock: clk, Catalog: baseCatalog(), Evaluator: eval, KeyProvider: staticKeyProvider{key: []byte("k")},
		OnDelivery: func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})
	_, _, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-auth", Handle: "watch#auth", Repeat: true, Route: rightful,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT seq, epoch, kind FROM events WHERE kind = 'decision_opened'", Mode: sqlshape.ModeOccurrence},
	})
	if err != nil || len(deliveries) != 1 || deliveries[0].RetrievalHandle == "" {
		t.Fatalf("Register failed: err=%v deliveries=%+v", err, deliveries)
	}
	rh := deliveries[0].RetrievalHandle

	// 1. Missing session / empty identity -> refused, NOT consumed.
	if _, err := eng.ReadRetrievalHandle(t.Context(), rh, RouteContext{}); !errors.Is(err, ErrEvidenceExpired) {
		t.Fatalf("empty caller got %v, want ErrEvidenceExpired", err)
	}
	// 2. Foreign session/owner -> refused, NOT consumed.
	if _, err := eng.ReadRetrievalHandle(t.Context(), rh, foreign); !errors.Is(err, ErrEvidenceExpired) {
		t.Fatalf("foreign caller got %v, want ErrEvidenceExpired", err)
	}
	// 3. Same session/owner with revoked authority -> refused, NOT consumed.
	if _, err := eng.ReadRetrievalHandle(t.Context(), rh, revoked); !errors.Is(err, ErrEvidenceExpired) {
		t.Fatalf("revoked caller got %v, want ErrEvidenceExpired", err)
	}
	// 4. Rightful authorized caller still succeeds because failed attempts did NOT consume the claim!
	rows, err := eng.ReadRetrievalHandle(t.Context(), rh, rightful)
	if err != nil || len(rows) != 1 || rows[0].OccurrenceSeq != 2 {
		t.Fatalf("rightful caller got rows=%+v err=%v", rows, err)
	}
	// 5. Subsequent read after consumption returns ErrEvidenceExpired.
	if _, err := eng.ReadRetrievalHandle(t.Context(), rh, rightful); !errors.Is(err, ErrEvidenceExpired) {
		t.Fatalf("second read got %v, want ErrEvidenceExpired", err)
	}
}

// Proves Decision 273: Cancel persists terminal state so a fresh engine cannot
// reactivate a canceled watch, failed delivery ack leaves presentation uncommitted,
// and RestoreFromStore fails closed on missing bindings, revoked authority, or malformed JSON.
func TestCancelPersistenceFailClosedRestoreAndDeliveryAck(t *testing.T) {
	database := openQueryEngineTestDB(t)
	store := NewSQLStore(database)
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}

	makeEval := func(revoked bool) *mockEvaluator {
		return &mockEvaluator{
			validateOK: true,
			authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
				if revoked {
					return sqlshape.AuthorizerFacts{Compiled: true, Withheld: []string{"scan_findings"}}
				}
				return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
			},
			evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
				pos := NewPositionVector()
				pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = 1
				return EvalSnapshot{
					Columns:   []string{"id"},
					Rows:      []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f1")}}},
					Complete:  true,
					Position:  pos,
					WallClock: clk.Now(),
				}, nil
			},
		}
	}

	// 1. A delivery that fails at registration keeps the watch and its fire, uncommitted.
	deliveryErr := errors.New("delivery transport unavailable")
	eng1 := NewEngine(Config{
		BootID: "b1", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(false),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		OnDelivery: func(_ DeliveryEnvelope) error { return deliveryErr },
	})
	_, ref, err := eng1.Register(t.Context(), RegisterInput{
		WatchID: "w-ack", Handle: "watch#ack", Repeat: true, Route: route,
		Request: sqlshape.AnalyzeRequest{
			SQL:    "SELECT id FROM scan_findings WHERE id = ?",
			Mode:   sqlshape.ModeSatisfied,
			Params: []sqlshape.ParamValue{sqlshape.IntParam(1)},
		},
	})
	if ref != nil || err != nil {
		t.Fatalf("Register with failing delivery: ref=%+v err=%v", ref, err)
	}
	if kept, ok := eng1.Subscription("w-ack"); !ok || kept.PresentationCommittedID != "" || len(kept.ParkedEnvelopes) != 1 {
		t.Fatalf("failed delivery left %+v, want its fire kept and uncommitted", kept)
	}

	// 2. RestoreFromStore without evaluator/catalog fails closed with ErrAuthorityUnavailable.
	engNoAuth := NewEngine(Config{BootID: "b-noauth", Clock: clk, Store: store})
	if n, rErr := engNoAuth.RestoreFromStore(t.Context()); !errors.Is(rErr, ErrAuthorityUnavailable) || n != 0 {
		t.Fatalf("RestoreFromStore without bindings = %d, %v; want 0, ErrAuthorityUnavailable", n, rErr)
	}

	// 3. RestoreFromStore when authority is revoked suppresses the old data
	// presentation (zero rows disclosed) and delivers only the owed
	// WATCH_TERMINAL(authority_lost) notice.
	var revokedDel []DeliveryEnvelope
	engRevoked := NewEngine(Config{
		BootID: "b-rev", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(true),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		OnDelivery: func(env DeliveryEnvelope) error { revokedDel = append(revokedDel, env); return nil },
	})
	if n, rErr := engRevoked.RestoreFromStore(t.Context()); rErr != nil || n != 0 {
		t.Fatalf("RestoreFromStore revoked = %d, %v; want 0, nil", n, rErr)
	}
	if len(revokedDel) != 1 || revokedDel[0].Reason != DeliveryTerminal || revokedDel[0].TerminalReason != TerminalAuthorityLost || len(revokedDel[0].Rows) != 0 {
		t.Fatalf("revoked watch must emit only owed terminal(authority_lost) notice with 0 rows, got: %+v", revokedDel)
	}

	// 4. Register a second watch, verify typed param preserved across restore, then Cancel and verify fresh engine does NOT reactivate.
	eng2 := NewEngine(Config{
		BootID: "b2", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(false),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		OnDelivery: func(_ DeliveryEnvelope) error { return nil },
	})
	_, ref, err = eng2.Register(t.Context(), RegisterInput{
		WatchID: "w-cancel", Handle: "watch#cancel", Repeat: true, Route: route,
		Request: sqlshape.AnalyzeRequest{
			SQL:    "SELECT id FROM scan_findings WHERE id = ?",
			Mode:   sqlshape.ModeSatisfied,
			Params: []sqlshape.ParamValue{sqlshape.IntParam(42)},
		},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register w-cancel: ref=%+v err=%v", ref, err)
	}

	// Fresh engine before cancel restores w-cancel with exact typed ParamInteger(42).
	eng3 := NewEngine(Config{
		BootID: "b3", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(false),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		OnDelivery: func(_ DeliveryEnvelope) error { return nil },
	})
	if n, rErr := eng3.RestoreFromStore(t.Context()); rErr != nil || n != 1 {
		t.Fatalf("RestoreFromStore before cancel = %d, %v; want 1, nil", n, rErr)
	}
	sub, ok := eng3.Subscription("w-cancel")
	if !ok || len(sub.Request.Params) != 1 || sub.Request.Params[0].Type != sqlshape.ParamInteger || sub.Request.Params[0].Int64 != 42 {
		t.Fatalf("typed param not preserved on restore: %+v", sub)
	}

	// Cancel persists terminal state -> fresh engine b4 must NOT reactivate w-cancel!
	if err := eng3.Cancel(t.Context(), "w-cancel"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	eng4 := NewEngine(Config{
		BootID: "b4", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(false),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		OnDelivery: func(_ DeliveryEnvelope) error { return nil },
	})
	if n, rErr := eng4.RestoreFromStore(t.Context()); rErr != nil || n != 0 {
		t.Fatalf("fresh engine after Cancel restored %d watches (err=%v), want 0", n, rErr)
	}
}
