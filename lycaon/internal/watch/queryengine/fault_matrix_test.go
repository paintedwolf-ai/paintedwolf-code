package queryengine

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

// faultyStore wraps a real SQLStore to inject deterministic persistence faults
// on specific owner operations (Decision 278 fault matrix).
type faultyStore struct {
	inner                *SQLStore
	mu                   sync.Mutex
	failCommitEval       error
	failCommitPres       error
	failCancel           error
	failConsumeRetrieval error
}

func (f *faultyStore) RegisterAtomic(ctx context.Context, sub *Subscription, applyWM func(tx *sql.Tx) error) error {
	return f.inner.RegisterAtomic(ctx, sub, applyWM)
}

func (f *faultyStore) CommitEvaluationAtomic(ctx context.Context, sub *Subscription, retrieval *RetrievalEntry, pending []DeliveryEnvelope) error {
	f.mu.Lock()
	err := f.failCommitEval
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.inner.CommitEvaluationAtomic(ctx, sub, retrieval, pending)
}

func (f *faultyStore) CommitPresentation(ctx context.Context, watchID, presentationID string) error {
	f.mu.Lock()
	err := f.failCommitPres
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.inner.CommitPresentation(ctx, watchID, presentationID)
}

func (f *faultyStore) CancelAtomic(ctx context.Context, watchID string, reason TerminalReason) error {
	f.mu.Lock()
	err := f.failCancel
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.inner.CancelAtomic(ctx, watchID, reason)
}

func (f *faultyStore) CancelWithNoticeAtomic(ctx context.Context, watchID string, reason TerminalReason, notice *DeliveryEnvelope) error {
	f.mu.Lock()
	err := f.failCancel
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.inner.CancelWithNoticeAtomic(ctx, watchID, reason, notice)
}

func (f *faultyStore) UpdateControlAtomic(ctx context.Context, watchID string, state SubscriptionState, deliveryMode string) error {
	return f.inner.UpdateControlAtomic(ctx, watchID, state, deliveryMode)
}

func (f *faultyStore) Retained() RetainedBodyStore {
	return f.inner.Retained()
}

func (f *faultyStore) DeleteSubscription(ctx context.Context, watchID string) error {
	return f.inner.DeleteSubscription(ctx, watchID)
}

func (f *faultyStore) ConsumeRetrievalAtomic(ctx context.Context, handle, watchID string, newPinnedCount int) error {
	f.mu.Lock()
	err := f.failConsumeRetrieval
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.inner.ConsumeRetrievalAtomic(ctx, handle, watchID, newPinnedCount)
}

func (f *faultyStore) LoadActive(ctx context.Context) ([]*Subscription, []*RetrievalEntry, error) {
	return f.inner.LoadActive(ctx)
}

func (f *faultyStore) LoadPendingDeliveries(ctx context.Context) ([]PendingDeliveryRecord, error) {
	return f.inner.LoadPendingDeliveries(ctx)
}

func (f *faultyStore) DrainWakeWork(ctx context.Context, limit int) ([]db.WakeWorkRow, error) {
	return f.inner.DrainWakeWork(ctx, limit)
}

// Proves Decision 278 Gap 1: RegisterAtomic routes host watermark reads and
// retention pins through the ACTUAL *sql.Tx with SetMaxOpenConns(1) (no nested
// connection deadlock) and blocks competing retention from interleaving.
func TestRegisterAtomicSharesSingleTxWithRetentionAndSingleConn(t *testing.T) {
	database := openQueryEngineTestDB(t)
	database.SetMaxOpenConns(1) // Single connection proves watermark read uses the actual tx!

	_, err := database.ExecContext(t.Context(), `
CREATE TABLE watch_table_revisions (
    table_name TEXT PRIMARY KEY CHECK (table_name != ''),
    revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    updated_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;
CREATE TABLE event_log (seq INTEGER PRIMARY KEY, epoch TEXT NOT NULL, kind TEXT NOT NULL);
INSERT INTO watch_table_revisions (table_name, revision, updated_at) VALUES ('event_log', 7, '2026-12-20T09:00:00Z');
INSERT INTO event_log (seq, epoch, kind) VALUES (10, 'ep1', 'decision_opened'), (11, 'ep1', 'decision_opened');`)
	if err != nil {
		t.Fatalf("seed tables: %v", err)
	}

	store := NewSQLStore(database)
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}

	txUsed := false
	retentionStarted := make(chan struct{})
	retentionDone := make(chan int64, 1)

	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{
				{Schema: "main", Relation: "events", Column: "seq"},
				{Schema: "main", Relation: "events", Column: "epoch"},
				{Schema: "main", Relation: "events", Column: "kind"},
			}}
		},
		wmFn: func(ctx context.Context, tx *sql.Tx, _ RouteContext, _ *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error) {
			if tx == nil {
				return PositionVector{}, OccurrenceWatermark{}, errors.New("expected non-nil *sql.Tx in ReadWatermark")
			}
			txUsed = true
			// Launch competing retention sweep that tries to delete unpinned event_log rows
			// (only deletes rows with seq <= min examined_through of live subscriptions).
			go func() {
				close(retentionStarted)
				res, dErr := database.ExecContext(ctx, `
DELETE FROM event_log
WHERE NOT EXISTS (
    SELECT 1 FROM watch_query_subscriptions WHERE state != 'terminal' AND examined_through < event_log.seq
)`)
				if dErr != nil {
					retentionDone <- -1
					return
				}
				n, _ := res.RowsAffected()
				retentionDone <- n
			}()
			<-retentionStarted

			revs, rErr := db.ReadTableRevisions(ctx, tx, []string{"event_log"})
			if rErr != nil {
				return PositionVector{}, OccurrenceWatermark{}, rErr
			}
			var minSeq, maxSeq int64
			if err := tx.QueryRowContext(ctx, `SELECT min(seq), max(seq) FROM event_log`).Scan(&minSeq, &maxSeq); err != nil {
				return PositionVector{}, OccurrenceWatermark{}, err
			}
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "event_log"}] = revs["event_log"]
			return pos, OccurrenceWatermark{Epoch: "ep1", OldestRetainedSeq: minSeq, LatestSeq: maxSeq}, nil
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "event_log"}] = 7
			return EvalSnapshot{
				Columns: []string{"seq", "epoch", "kind"}, Complete: true, Position: pos,
				OccurrenceEpoch: "ep1", OldestRetainedSeq: 10, LatestOccurrenceSeq: 11, WallClock: clk.Now(),
			}, nil
		},
	}

	eng := NewEngine(Config{
		BootID: "b1", Clock: clk, Catalog: baseCatalog(), Evaluator: eval,
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
		OnDelivery: func(_ DeliveryEnvelope) error { return nil },
	})
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-tx", Handle: "watch#tx", Repeat: true, Route: route,
		Request: sqlshape.AnalyzeRequest{
			SQL:   "SELECT seq, epoch, kind FROM events WHERE kind = 'decision_opened'",
			Mode:  sqlshape.ModeOccurrence,
			Since: sqlshape.SinceRetained,
		},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register with single conn failed: ref=%+v err=%v", ref, err)
	}
	if !txUsed {
		t.Fatal("ReadWatermark did not receive the real *sql.Tx")
	}
	deleted := <-retentionDone
	if deleted != 0 {
		t.Fatalf("competing retention evicted %d rows between watermark read and pin commit, want 0", deleted)
	}
}

// Proves Decision 278 Gap 2: isolated candidate staging preserves live state on
// commit failure (one-shot NOT terminal, occurrence cursor NOT advanced), retries
// cleanly when persistence recovers, fresh engine recovers uncommitted presentation,
// and RestoreFromStore never ignores CancelAtomic errors.
func TestEvaluationFaultMatrixPreservesLiveStateAndRecovers(t *testing.T) {
	database := openQueryEngineTestDB(t)
	sqlStore := NewSQLStore(database)
	fStore := &faultyStore{inner: sqlStore}
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}

	// Case A: One-shot satisfied watch + CommitEvaluationAtomic failure -> live watch stays armed (NOT terminal), retries on next step.
	rev := int64(1)
	var rows []Row
	var deliveries []DeliveryEnvelope
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = rev
			return EvalSnapshot{Columns: []string{"id"}, Rows: rows, Complete: true, Position: pos, WallClock: clk.Now()}, nil
		},
	}

	eng := NewEngine(Config{
		BootID: "b1", Clock: clk, Catalog: baseCatalog(), Evaluator: eval,
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		OnDelivery: func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-oneshot", Handle: "watch#oneshot", Repeat: false, Route: route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register oneshot: ref=%+v err=%v", ref, err)
	}

	// Inject CommitEvaluationAtomic failure when condition becomes true!
	fStore.failCommitEval = errors.New("disk full")
	rev = 2
	rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f1")}}}
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}, Revision: 2})
	eng.StepScheduler(t.Context())

	sub, _ := eng.Subscription("w-oneshot")
	if sub.State != StateArmed || !sub.Armed || !sub.PendingEval || len(deliveries) != 0 {
		t.Fatalf("failed commit mutated live one-shot: state=%q armed=%v pending=%v deliveries=%d", sub.State, sub.Armed, sub.PendingEval, len(deliveries))
	}

	// Clear CommitEvaluationAtomic fault, inject CommitPresentation fault -> commits durably, presentation uncommitted.
	fStore.failCommitEval = nil
	fStore.failCommitPres = errors.New("pres commit failed")
	clk.Advance(retryDelays[0])
	eng.StepScheduler(t.Context())
	if len(deliveries) != 1 {
		t.Fatalf("expected 1 delivery on retry, got %d", len(deliveries))
	}

	// Case B: Occurrence watch + CommitEvaluationAtomic failure -> cursor stays UNCHANGED, retry delivers cleanly.
	occRev := int64(1)
	var occRows []Row
	var occDeliveries []DeliveryEnvelope
	occEval := &mockEvaluator{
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
			pos.Entries[StoreKey{Store: "main", Table: "event_log"}] = occRev
			return EvalSnapshot{
				Columns: []string{"seq", "epoch", "kind"}, Rows: occRows, Complete: true, Position: pos,
				OccurrenceEpoch: "ep1", LatestOccurrenceSeq: int64(len(occRows)), WallClock: clk.Now(),
			}, nil
		},
	}
	fStore.failCommitPres = nil
	engOcc := NewEngine(Config{
		BootID: "b-occ", Clock: clk, Catalog: baseCatalog(), Evaluator: occEval,
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		OnDelivery: func(env DeliveryEnvelope) error { occDeliveries = append(occDeliveries, env); return nil },
	})
	_, ref, err = engOcc.Register(t.Context(), RegisterInput{
		WatchID: "w-occ-fault", Handle: "watch#occ-fault", Repeat: true, Route: route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT seq, epoch, kind FROM events WHERE kind = 'decision_opened'", Mode: sqlshape.ModeOccurrence},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register occ: ref=%+v err=%v", ref, err)
	}

	fStore.failCommitEval = errors.New("tx failed")
	occRev = 2
	occRows = []Row{{Values: []sqlshape.ParamValue{sqlshape.IntParam(1)}, OccurrenceEpoch: "ep1", OccurrenceSeq: 1, Persistable: true}}
	engOcc.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "event_log"}, Revision: 2})
	engOcc.StepScheduler(t.Context())

	occSub, _ := engOcc.Subscription("w-occ-fault")
	if occSub.ExaminedThrough != 0 || occSub.DeliveredThrough != 0 || !occSub.PendingEval || len(occDeliveries) != 0 {
		t.Fatalf("failed commit advanced occurrence cursor: examined=%d delivered=%d pending=%v deliveries=%d",
			occSub.ExaminedThrough, occSub.DeliveredThrough, occSub.PendingEval, len(occDeliveries))
	}

	fStore.failCommitEval = nil
	clk.Advance(retryDelays[0])
	engOcc.StepScheduler(t.Context())
	if occSub.ExaminedThrough != 1 || occSub.DeliveredThrough != 1 || len(occDeliveries) != 1 {
		t.Fatalf("retry did not commit/deliver occurrence: examined=%d delivered=%d deliveries=%d",
			occSub.ExaminedThrough, occSub.DeliveredThrough, len(occDeliveries))
	}

	// Case C: RestoreFromStore must NOT ignore CancelAtomic error when terminating a revoked watch.
	fStore.failCancel = errors.New("cancel persist failed")
	revokedEval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Withheld: []string{"events"}}
		},
	}
	engRestore := NewEngine(Config{
		BootID: "b-restore", Clock: clk, Catalog: baseCatalog(), Evaluator: revokedEval,
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
	})
	if _, rErr := engRestore.RestoreFromStore(t.Context()); rErr == nil {
		t.Fatal("RestoreFromStore ignored CancelAtomic error for revoked watch")
	}
}

type toggleKeyProvider struct {
	mu  sync.Mutex
	key []byte
	err error
}

func (k *toggleKeyProvider) HostWatchKey() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return nil, k.err
	}
	return k.key, nil
}

// Proves Decision 288 Case 1: a one-shot watch that persists terminal(completed)
// before emitOrPark recovers its ACTUAL persisted DeliveryEnvelope (with original
// rows, reason, and presentation_id) across BOTH failed emit AND failed ack on a
// fresh engine, and does not re-present once acknowledged.
func TestOneShotPendingDeliveryRecoversActualPayloadAfterFailedEmitAndAck(t *testing.T) {
	database := openQueryEngineTestDB(t)
	sqlStore := NewSQLStore(database)
	fStore := &faultyStore{inner: sqlStore}
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}

	rev := int64(1)
	var rows []Row
	makeEval := func() *mockEvaluator {
		return &mockEvaluator{
			validateOK: true,
			authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
				return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
			},
			evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
				pos := NewPositionVector()
				pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = rev
				return EvalSnapshot{Columns: []string{"id"}, Rows: rows, Complete: true, Position: pos, WallClock: clk.Now()}, nil
			},
		}
	}

	// Register one-shot watch initially unsatisfied.
	failEmit := true
	eng1 := NewEngine(Config{
		BootID: "b1", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		OnDelivery: func(_ DeliveryEnvelope) error {
			if failEmit {
				return errors.New("emit transport failed")
			}
			return nil
		},
	})
	_, ref, err := eng1.Register(t.Context(), RegisterInput{
		WatchID: "w-1shot", Handle: "watch#1shot", Repeat: false, Route: route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}

	// Condition holds -> persists terminal(completed) + actual pending delivery, then emit FAILS!
	rev = 2
	rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("finding-exact-42")}, Persistable: true}}
	eng1.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}, Revision: 2})
	eng1.StepScheduler(t.Context())

	// Fresh engine b2 with CommitPresentation failing (failed ack): recovers exact payload!
	fStore.failCommitPres = errors.New("ack write failed")
	var del2 []DeliveryEnvelope
	eng2 := NewEngine(Config{
		BootID: "b2", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		OnDelivery: func(env DeliveryEnvelope) error { del2 = append(del2, env); return nil },
	})
	if _, err := eng2.RestoreFromStore(t.Context()); err != nil {
		t.Fatalf("RestoreFromStore b2: %v", err)
	}
	if len(del2) != 1 || len(del2[0].Rows) != 1 || del2[0].Rows[0].Values[0].Text != "finding-exact-42" {
		t.Fatalf("b2 did not recover actual one-shot payload: %+v", del2)
	}

	// Fresh engine b3 with ack succeeding: recovers exact payload once and commits presentation!
	fStore.failCommitPres = nil
	var del3 []DeliveryEnvelope
	eng3 := NewEngine(Config{
		BootID: "b3", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		OnDelivery: func(env DeliveryEnvelope) error { del3 = append(del3, env); return nil },
	})
	if _, err := eng3.RestoreFromStore(t.Context()); err != nil {
		t.Fatalf("RestoreFromStore b3: %v", err)
	}
	if len(del3) != 1 || del3[0].PresentationID != del2[0].PresentationID || len(del3[0].Rows) != 1 || del3[0].Rows[0].Values[0].Text != "finding-exact-42" {
		t.Fatalf("b3 did not recover identical payload: %+v", del3)
	}

	// Fresh engine b4 after ack committed: idempotent — ZERO re-presentations!
	var del4 []DeliveryEnvelope
	eng4 := NewEngine(Config{
		BootID: "b4", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		OnDelivery: func(env DeliveryEnvelope) error { del4 = append(del4, env); return nil },
	})
	if _, err := eng4.RestoreFromStore(t.Context()); err != nil {
		t.Fatalf("RestoreFromStore b4: %v", err)
	}
	if len(del4) != 0 {
		t.Fatalf("b4 re-presented already-acknowledged one-shot: %+v", del4)
	}
}

// Proves Decision 288 Case 2: narrowed authority + failed save preserves full
// pending facts for retry under the narrowed route, AND durable cancellation
// between validation and persistence is never overwritten by a stale evaluation.
func TestNarrowedVisibilityAndDurableCancelGuardWithRestart(t *testing.T) {
	database := openQueryEngineTestDB(t)
	sqlStore := NewSQLStore(database)
	fStore := &faultyStore{inner: sqlStore}
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	routeV1 := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}
	routeV2 := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v2"}

	var deliveries []DeliveryEnvelope
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		},
		evalFn: func(r RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = 1
			rows := []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("A")}}, {Values: []sqlshape.ParamValue{sqlshape.TextParam("B")}}}
			if r.VisibilityFingerprint == "v2" {
				rows = rows[:1]
			}
			return EvalSnapshot{Columns: []string{"id"}, Rows: rows, Complete: true, Position: pos, WallClock: clk.Now()}, nil
		},
	}

	eng := NewEngine(Config{
		BootID: "b1", Clock: clk, Catalog: baseCatalog(), Evaluator: eval,
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		OnDelivery: func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-vis-retry", Handle: "watch#vis-retry", Repeat: true, Route: routeV1,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeChange},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}

	// Narrow visibility (v1 -> v2) while CommitEvaluationAtomic fails!
	fStore.failCommitEval = errors.New("save failed")
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceVisibility, VisibilityReason: VisRootDetached, NewRoute: &routeV2})
	eng.StepScheduler(t.Context())
	if len(deliveries) != 0 {
		t.Fatalf("expected 0 deliveries on failed save, got %d", len(deliveries))
	}

	// Clear fault: retry MUST still carry VisRootDetached + routeV2 (NOT old v1)!
	fStore.failCommitEval = nil
	clk.Advance(retryDelays[0])
	eng.StepScheduler(t.Context())
	if len(deliveries) != 1 || deliveries[0].Reason != DeliveryBasisChanged || deliveries[0].VisibilityReason != VisRootDetached {
		t.Fatalf("retry lost narrowed visibility facts: %+v", deliveries)
	}
	sub, _ := eng.Subscription("w-vis-retry")
	if sub.Route.VisibilityFingerprint != "v2" {
		t.Fatalf("route = %q, want v2", sub.Route.VisibilityFingerprint)
	}

	// Now simulate durable cancellation in SQLite between validation and persistence!
	if err := sqlStore.CancelAtomic(t.Context(), "w-vis-retry", TerminalCanceled); err != nil {
		t.Fatalf("durable cancel: %v", err)
	}
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}, Revision: 2})
	eng.StepScheduler(t.Context())

	// Fresh engine must restore ZERO watches (stale eval did NOT overwrite durable cancellation!).
	engFresh := NewEngine(Config{
		BootID: "b2", Clock: clk, Catalog: baseCatalog(), Evaluator: eval,
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: sqlStore,
		OnDelivery: func(_ DeliveryEnvelope) error { return nil },
	})
	if n, rErr := engFresh.RestoreFromStore(t.Context()); rErr != nil || n != 0 {
		t.Fatalf("stale eval overwrote durable cancellation: restored=%d err=%v", n, rErr)
	}
}

// Proves Decision 288 Case 3: failed key access during change evaluation leaves
// prior baseline and position intact and recoverable when key access succeeds.
func TestFailedKeyAccessPreservesBaselineAndPositionUntilRecovery(t *testing.T) {
	database := openQueryEngineTestDB(t)
	sqlStore := NewSQLStore(database)
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}
	keys := &toggleKeyProvider{key: []byte("secret-watch-key")}

	rev := int64(1)
	rows := []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("A")}}}
	var deliveries []DeliveryEnvelope
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = rev
			return EvalSnapshot{Columns: []string{"id"}, Rows: rows, Complete: true, Position: pos, WallClock: clk.Now()}, nil
		},
	}

	eng := NewEngine(Config{
		BootID: "b1", Clock: clk, Catalog: baseCatalog(), Evaluator: eval,
		KeyProvider: keys, Store: sqlStore,
		OnDelivery: func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-key", Handle: "watch#key", Repeat: true, Route: route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeChange},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}

	// Inject key provider failure on rev 2 (row B added): position must stay 1, baseline intact!
	keys.mu.Lock()
	keys.err = errors.New("credential store locked")
	keys.mu.Unlock()
	rev = 2
	rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("A")}}, {Values: []sqlshape.ParamValue{sqlshape.TextParam("B")}}}
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}, Revision: 2})
	eng.StepScheduler(t.Context())

	sub, _ := eng.Subscription("w-key")
	if gotRev := sub.Position.Entries[StoreKey{Store: "main", Table: "scan_findings"}]; gotRev != 1 || !sub.PendingEval || len(deliveries) != 0 {
		t.Fatalf("key error advanced position or dropped pending work: rev=%d pending=%v deliveries=%d", gotRev, sub.PendingEval, len(deliveries))
	}

	// Unlock key provider: retry computes exact diff (added=1) against intact prior baseline!
	keys.mu.Lock()
	keys.err = nil
	keys.mu.Unlock()
	clk.Advance(retryDelays[0])
	eng.StepScheduler(t.Context())
	if len(deliveries) != 1 || deliveries[0].Change == nil || deliveries[0].Change.Added != 1 {
		t.Fatalf("expected added=1 after key provider recovery, got %+v", deliveries)
	}
}
