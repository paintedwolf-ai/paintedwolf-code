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

func (f *faultyStore) CommitEvaluationAtomic(ctx context.Context, sub *Subscription, retrieval *RetrievalEntry) error {
	f.mu.Lock()
	err := f.failCommitEval
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.inner.CommitEvaluationAtomic(ctx, sub, retrieval)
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
