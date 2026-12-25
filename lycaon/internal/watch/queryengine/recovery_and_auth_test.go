package queryengine

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/watch"
)

// unscreened keeps text as it is.
func unscreened(_ context.Context, text string) (string, error) { return text, nil }

// storeOn keeps everything in database, and rows by the engine's clock.
func storeOn(database *db.Store, clk watch.Clock) *SQLStore {
	return NewSQLStore(database, NewSQLRetainedBodyStore(database, clk, unscreened))
}

// openQueryEngineTestDB opens the host's store with the sessions the tests use.
func openQueryEngineTestDB(t *testing.T) *db.Store {
	t.Helper()
	database := testdbfixture.Open(t, "queryengine.db")
	for _, id := range []string{"s", "s1", "s2", "s-drain", "sess-1"} {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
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
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil }),
	})
	res, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-inv", Handle: "watch#inv", Repeat: true,
		Route:   RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", VisibilityFingerprint: "v1"},
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}
	if len(res.Fires) != 0 || len(deliveries) != 0 {
		t.Fatalf("unvalidated candidate was published: res.Fires=%+v deliveries=%+v", res.Fires, deliveries)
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
				// Simulate a write arriving while registration's initial eval is running.
				eng.SignalAdvance(AdvanceEvent{
					Kind:  AdvanceData,
					Store: StoreKey{Store: "main", Table: "scan_findings"},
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
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil }),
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
	// No second SignalAdvance is sent — the advance during registration must have been preserved.
	eng.StepScheduler(t.Context())
	if len(deliveries) != 1 || deliveries[0].Reason != DeliverySatisfied {
		t.Fatalf("advance during registration was lost; deliveries = %+v", deliveries)
	}
}

// Proves Fix 3: real durable restart recovery via fresh Engine + SQLStore, lost wake hints,
// restart before/after presentation commit, and nonpersistable content never persisted.
func TestDurableRestartRecoveryLostHintsAndPresentationBoundary(t *testing.T) {
	database := openQueryEngineTestDB(t)
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	store := storeOn(database, clk)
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
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { del1 = append(del1, env); return nil }),
	})
	_, ref, err := eng1.Register(t.Context(), RegisterInput{
		WatchID: "w-dur", Handle: "watch#dur", Repeat: true, Route: route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT seq, epoch, kind FROM events WHERE kind = 'decision_opened'", Mode: sqlshape.ModeOccurrence},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}
	if len(del1) != 1 || len(del1[0].Rows) != 2 {
		t.Fatalf("expected the initial occurrences whole, got %+v", del1)
	}
	var bodies int
	if err := database.QueryRowContext(t.Context(), `SELECT count(*) FROM watch_query_retained_bodies`).Scan(&bodies); err != nil || bodies != 0 {
		t.Fatalf("nonpersistable rows were stored: %d bodies, %v", bodies, err)
	}

	// Simulate a crash before the presentation commit by re-inserting the pending
	// delivery AND insert a durable wake_work row (lost wake hint!).
	_, err = database.ExecContext(t.Context(), `
INSERT INTO watch_query_deliveries (presentation_id, watch_id, handle, envelope_json, created_at)
VALUES (?1, 'w-dur', 'watch#dur', ?2, ?3)
ON CONFLICT(presentation_id) DO UPDATE SET envelope_json = excluded.envelope_json, offered_at = NULL`,
		del1[0].PresentationID,
		`{"handle":"watch#dur","watch_id":"w-dur","mode":"occurrence","reason":"occurrences","visibility_fingerprint":"`+route.VisibilityFingerprint+`","presentation_id":"`+del1[0].PresentationID+`","complete":true}`,
		clk.Now().Format(time.RFC3339Nano),
	)
	if err != nil {
		t.Fatalf("insert pending delivery: %v", err)
	}
	_, err = database.ExecContext(t.Context(), `INSERT INTO watch_wake_work (store, table_name, revision, created_at) VALUES ('main', 'event_log', 2, ?)`, clk.Now().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatalf("insert durable wake work: %v", err)
	}
	rev = 2
	rowsToReturn = append(rowsToReturn, Row{Values: []sqlshape.ParamValue{sqlshape.IntParam(3), sqlshape.TextParam("ev3")}, OccurrenceEpoch: "ep1", OccurrenceSeq: 3, Persistable: true})

	// Fresh engine (boot-2) restores from SQLStore without any in-memory state or SignalAdvance.
	var del2 []DeliveryEnvelope
	eng2 := NewEngine(Config{
		BootID: "boot-2", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { del2 = append(del2, env); return nil }),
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

	// Restart after presentation commit (fresh boot-3 engine): must not re-present.
	var del3 []DeliveryEnvelope
	eng3 := NewEngine(Config{
		BootID: "boot-3", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { del3 = append(del3, env); return nil }),
	})
	if _, err := eng3.RestoreFromStore(t.Context()); err != nil {
		t.Fatalf("RestoreFromStore boot-3: %v", err)
	}
	if len(del3) != 0 {
		t.Fatalf("committed presentation was re-presented on boot-3: %+v", del3)
	}
}

// Proves Decision 273: Cancel persists terminal state so a fresh engine cannot
// reactivate a canceled watch, failed delivery ack leaves presentation uncommitted,
// and RestoreFromStore fails closed on missing bindings or revoked authority.
func TestCancelPersistenceFailClosedRestoreAndDeliveryAck(t *testing.T) {
	database := openQueryEngineTestDB(t)
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	store := storeOn(database, clk)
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
		Arbiter: offeredTo(func(_ DeliveryEnvelope) error { return deliveryErr }),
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
	if kept, ok := eng1.Subscription("w-ack"); !ok || len(kept.Undelivered) != 1 {
		t.Fatalf("failed delivery left %+v, want its fire kept", kept)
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
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { revokedDel = append(revokedDel, env); return nil }),
	})
	if n, rErr := engRevoked.RestoreFromStore(t.Context()); rErr != nil || n != 0 {
		t.Fatalf("RestoreFromStore revoked = %d, %v; want 0, nil", n, rErr)
	}
	if len(revokedDel) != 1 || revokedDel[0].Reason != DeliveryTerminal || revokedDel[0].TerminalReason != TerminalAuthorityLost || len(revokedDel[0].Rows) != 0 {
		t.Fatalf("revoked watch must emit only owed terminal(authority_lost) notice with 0 rows, got: %+v", revokedDel)
	}

	// 4. A restored watch keeps its typed parameter, and a canceled one is not restored.
	eng2 := NewEngine(Config{
		BootID: "b2", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(false),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		Arbiter: offeredTo(func(_ DeliveryEnvelope) error { return nil }),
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
		Arbiter: offeredTo(func(_ DeliveryEnvelope) error { return nil }),
	})
	if n, rErr := eng3.RestoreFromStore(t.Context()); rErr != nil || n != 1 {
		t.Fatalf("RestoreFromStore before cancel = %d, %v; want 1, nil", n, rErr)
	}
	sub, ok := eng3.Subscription("w-cancel")
	if !ok || len(sub.Request.Params) != 1 || sub.Request.Params[0].Type != sqlshape.ParamInteger || sub.Request.Params[0].Int64 != 42 {
		t.Fatalf("typed param not preserved on restore: %+v", sub)
	}

	// Cancel persists terminal state -> fresh engine b4 must not reactivate w-cancel.
	if err := eng3.Cancel(t.Context(), "w-cancel"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	eng4 := NewEngine(Config{
		BootID: "b4", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(false),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		Arbiter: offeredTo(func(_ DeliveryEnvelope) error { return nil }),
	})
	if n, rErr := eng4.RestoreFromStore(t.Context()); rErr != nil || n != 0 {
		t.Fatalf("fresh engine after Cancel restored %d watches (err=%v), want 0", n, rErr)
	}
}
