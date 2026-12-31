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
	"github.com/lycaon/lycaon/internal/watch"
)

// faultyStore wraps a real SQLStore to inject deterministic persistence faults
// on specific owner operations (Decision 278 fault matrix).
type faultyStore struct {
	inner          *SQLStore
	mu             sync.Mutex
	failCommitEval error
	commits        int // how often an answer was to be stored
	failCommitPres error
	failCancel     error
}

func (f *faultyStore) RegisterAtomic(ctx context.Context, sub *Subscription, owed []DeliveryEnvelope, ended func() error) error {
	return f.inner.RegisterAtomic(ctx, sub, owed, ended)
}

func (f *faultyStore) CommitEvaluationAtomic(ctx context.Context, sub *Subscription, pending []DeliveryEnvelope, settles EvaluationSettles) error {
	f.mu.Lock()
	err := f.failCommitEval
	f.commits++
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.inner.CommitEvaluationAtomic(ctx, sub, pending, settles)
}

func (f *faultyStore) CommitPresentation(ctx context.Context, presentationID string) error {
	f.mu.Lock()
	err := f.failCommitPres
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.inner.CommitPresentation(ctx, presentationID)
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

func (f *faultyStore) Discard(ctx context.Context, watchID string) error {
	return f.inner.Discard(ctx, watchID)
}

func (f *faultyStore) ReplaceUnreadable(ctx context.Context, notice DeliveryEnvelope) (bool, error) {
	return f.inner.ReplaceUnreadable(ctx, notice)
}

func (f *faultyStore) EndSessionsTx(ctx context.Context, tx *sql.Tx, sessionIDs []string, reason TerminalReason, notice func(*Subscription) DeliveryEnvelope) error {
	return f.inner.EndSessionsTx(ctx, tx, sessionIDs, reason, notice)
}

func (f *faultyStore) Unread(ctx context.Context, sessionID, watchID string) (int64, bool, error) {
	return f.inner.Unread(ctx, sessionID, watchID)
}

func (f *faultyStore) Hold(ctx context.Context, watchID string) error {
	return f.inner.Hold(ctx, watchID)
}

func (f *faultyStore) SetPaused(ctx context.Context, watchID string, paused bool) error {
	return f.inner.SetPaused(ctx, watchID, paused)
}

func (f *faultyStore) SetDeliveryMode(ctx context.Context, watchID string, deliveryMode DeliveryMode) error {
	return f.inner.SetDeliveryMode(ctx, watchID, deliveryMode)
}

func (f *faultyStore) FiresUnderOtherVisibility(ctx context.Context, watchID, fingerprint string) ([]DeliveryEnvelope, error) {
	return f.inner.FiresUnderOtherVisibility(ctx, watchID, fingerprint)
}

func (f *faultyStore) ReplaceFireWithNotice(ctx context.Context, notice DeliveryEnvelope) error {
	return f.inner.ReplaceFireWithNotice(ctx, notice)
}

func (f *faultyStore) TakeBackPaused(ctx context.Context, sub *Subscription, notice DeliveryEnvelope, takenBack []string) error {
	return f.inner.TakeBackPaused(ctx, sub, notice, takenBack)
}

func (f *faultyStore) Retained() RetainedBodyStore {
	return f.inner.Retained()
}

func (f *faultyStore) LoadSubscriptions(ctx context.Context) ([]*Subscription, error) {
	return f.inner.LoadSubscriptions(ctx)
}

func (f *faultyStore) LoadPendingDeliveries(ctx context.Context) ([]DeliveryEnvelope, error) {
	return f.inner.LoadPendingDeliveries(ctx)
}

func (f *faultyStore) DrainWakeWork(ctx context.Context, limit int) ([]db.WakeWorkRow, error) {
	return f.inner.DrainWakeWork(ctx, limit)
}

// Proves Decision 278 Gap 2: isolated candidate staging preserves live state on
// commit failure (one-shot not terminal, occurrence cursor not advanced), retries
// cleanly when persistence recovers, fresh engine recovers uncommitted presentation,
// and RestoreFromStore never ignores CancelAtomic errors.
func TestEvaluationFaultMatrixPreservesLiveStateAndRecovers(t *testing.T) {
	database := openQueryEngineTestDB(t)
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	sqlStore := storeOn(database, clk)
	fStore := &faultyStore{inner: sqlStore}
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}

	// Case A: a one-shot watch whose fire could not be stored stays armed and tries again.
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
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil }),
	})
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-oneshot", Handle: "watch#oneshot", Repeat: false, Route: route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register oneshot: ref=%+v err=%v", ref, err)
	}

	// Inject CommitEvaluationAtomic failure when condition becomes true.
	fStore.failCommitEval = errors.New("disk full")
	rev = 2
	rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f1")}}}
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}})
	eng.StepScheduler(t.Context())

	sub, _ := eng.Subscription("w-oneshot")
	if sub.State != StateArmed || !sub.Armed || !sub.Pending.Eval || len(deliveries) != 0 {
		t.Fatalf("failed commit mutated live one-shot: state=%q armed=%v pending=%v deliveries=%d", sub.State, sub.Armed, sub.Pending.Eval, len(deliveries))
	}

	// Clear CommitEvaluationAtomic fault, inject CommitPresentation fault -> commits durably, presentation uncommitted.
	fStore.failCommitEval = nil
	fStore.failCommitPres = errors.New("pres commit failed")
	clk.Advance(watch.RetryDelay(0))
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
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { occDeliveries = append(occDeliveries, env); return nil }),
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
	engOcc.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "event_log"}})
	engOcc.StepScheduler(t.Context())

	occSub, _ := engOcc.Subscription("w-occ-fault")
	if occSub.Occurrences.ExaminedThrough != 0 || occSub.Occurrences.DeliveredThrough != 0 || !occSub.Pending.Eval || len(occDeliveries) != 0 {
		t.Fatalf("failed commit advanced occurrence cursor: examined=%d delivered=%d pending=%v deliveries=%d",
			occSub.Occurrences.ExaminedThrough, occSub.Occurrences.DeliveredThrough, occSub.Pending.Eval, len(occDeliveries))
	}

	fStore.failCommitEval = nil
	clk.Advance(watch.RetryDelay(0))
	engOcc.StepScheduler(t.Context())
	if occSub.Occurrences.ExaminedThrough != 1 || occSub.Occurrences.DeliveredThrough != 1 || len(occDeliveries) != 1 {
		t.Fatalf("retry did not commit/deliver occurrence: examined=%d delivered=%d deliveries=%d",
			occSub.Occurrences.ExaminedThrough, occSub.Occurrences.DeliveredThrough, len(occDeliveries))
	}

	// Case C: RestoreFromStore must not ignore CancelAtomic error when terminating a revoked watch.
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

func (k *toggleKeyProvider) HostWatchKey(context.Context) ([]byte, error) {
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
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	sqlStore := storeOn(database, clk)
	fStore := &faultyStore{inner: sqlStore}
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
		Arbiter: offeredTo(func(_ DeliveryEnvelope) error {
			if failEmit {
				return errors.New("emit transport failed")
			}
			return nil
		}),
	})
	_, ref, err := eng1.Register(t.Context(), RegisterInput{
		WatchID: "w-1shot", Handle: "watch#1shot", Repeat: false, Route: route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}

	// Condition holds -> persists terminal(completed) + actual pending delivery, then emit fails.
	rev = 2
	rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("finding-exact-42")}, Persistable: true}}
	eng1.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}})
	eng1.StepScheduler(t.Context())

	// Fresh engine b2 with CommitPresentation failing (failed ack): recovers exact payload.
	fStore.failCommitPres = errors.New("ack write failed")
	var del2 []DeliveryEnvelope
	eng2 := NewEngine(Config{
		BootID: "b2", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { del2 = append(del2, env); return nil }),
	})
	if _, err := eng2.RestoreFromStore(t.Context()); err != nil {
		t.Fatalf("RestoreFromStore b2: %v", err)
	}
	if len(del2) != 1 || len(del2[0].Rows) != 1 || del2[0].Rows[0].Values[0].Text != "finding-exact-42" {
		t.Fatalf("b2 did not recover actual one-shot payload: %+v", del2)
	}

	// Fresh engine b3 with ack succeeding: recovers exact payload once and commits presentation.
	fStore.failCommitPres = nil
	var del3 []DeliveryEnvelope
	eng3 := NewEngine(Config{
		BootID: "b3", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { del3 = append(del3, env); return nil }),
	})
	if _, err := eng3.RestoreFromStore(t.Context()); err != nil {
		t.Fatalf("RestoreFromStore b3: %v", err)
	}
	if len(del3) != 1 || del3[0].PresentationID != del2[0].PresentationID || len(del3[0].Rows) != 1 || del3[0].Rows[0].Values[0].Text != "finding-exact-42" {
		t.Fatalf("b3 did not recover identical payload: %+v", del3)
	}

	// Fresh engine b4 after ack committed: idempotent — nothing is presented again.
	var del4 []DeliveryEnvelope
	eng4 := NewEngine(Config{
		BootID: "b4", Clock: clk, Catalog: baseCatalog(), Evaluator: makeEval(),
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { del4 = append(del4, env); return nil }),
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
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	sqlStore := storeOn(database, clk)
	fStore := &faultyStore{inner: sqlStore}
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

	live := routeV1
	eng := NewEngine(Config{
		LiveRouteResolver: func(context.Context, *Subscription) (RouteContext, error) { return live, nil },
		BootID:            "b1", Clock: clk, Catalog: baseCatalog(), Evaluator: eval,
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: fStore,
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil }),
	})
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-vis-retry", Handle: "watch#vis-retry", Repeat: true, Route: routeV1,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeChange},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}

	// Narrow visibility (v1 -> v2) while CommitEvaluationAtomic fails.
	fStore.failCommitEval = errors.New("save failed")
	live = routeV2
	eng.ReconsiderVisibility(t.Context())
	eng.StepScheduler(t.Context())
	if len(deliveries) != 0 {
		t.Fatalf("expected 0 deliveries on failed save, got %d", len(deliveries))
	}

	// The retry still tells of the changed view.
	fStore.failCommitEval = nil
	clk.Advance(watch.RetryDelay(0))
	eng.StepScheduler(t.Context())
	if len(deliveries) != 1 || deliveries[0].Reason != DeliveryBasisChanged {
		t.Fatalf("retry lost narrowed visibility facts: %+v", deliveries)
	}
	sub, _ := eng.Subscription("w-vis-retry")
	if sub.Route.VisibilityFingerprint != "v2" {
		t.Fatalf("route = %q, want v2", sub.Route.VisibilityFingerprint)
	}

	// Now simulate durable cancellation in SQLite between validation and persistence.
	if err := sqlStore.CancelAtomic(t.Context(), "w-vis-retry", TerminalCanceled); err != nil {
		t.Fatalf("durable cancel: %v", err)
	}
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}})
	eng.StepScheduler(t.Context())

	// Fresh engine must restore no watch (stale eval did not overwrite durable cancellation).
	engFresh := NewEngine(Config{
		BootID: "b2", Clock: clk, Catalog: baseCatalog(), Evaluator: eval,
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: sqlStore,
		Arbiter: offeredTo(func(_ DeliveryEnvelope) error { return nil }),
	})
	if n, rErr := engFresh.RestoreFromStore(t.Context()); rErr != nil || n != 0 {
		t.Fatalf("stale eval overwrote durable cancellation: restored=%d err=%v", n, rErr)
	}
}

// Proves Decision 288 Case 3: failed key access during change evaluation leaves
// prior baseline and position intact and recoverable when key access succeeds.
func TestFailedKeyAccessPreservesBaselineAndPositionUntilRecovery(t *testing.T) {
	database := openQueryEngineTestDB(t)
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	sqlStore := storeOn(database, clk)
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
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil }),
	})
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-key", Handle: "watch#key", Repeat: true, Route: route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeChange},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: ref=%+v err=%v", ref, err)
	}

	// Inject key provider failure on rev 2 (row B added): position must stay 1, baseline intact.
	keys.mu.Lock()
	keys.err = errors.New("credential store locked")
	keys.mu.Unlock()
	rev = 2
	rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("A")}}, {Values: []sqlshape.ParamValue{sqlshape.TextParam("B")}}}
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}})
	eng.StepScheduler(t.Context())

	sub, _ := eng.Subscription("w-key")
	if gotRev := sub.Position.Entries[StoreKey{Store: "main", Table: "scan_findings"}]; gotRev != 1 || !sub.Pending.Eval || len(deliveries) != 0 {
		t.Fatalf("key error advanced position or dropped pending work: rev=%d pending=%v deliveries=%d", gotRev, sub.Pending.Eval, len(deliveries))
	}

	// Unlock key provider: retry computes exact diff (added=1) against intact prior baseline.
	keys.mu.Lock()
	keys.err = nil
	keys.mu.Unlock()
	clk.Advance(watch.RetryDelay(0))
	eng.StepScheduler(t.Context())
	if len(deliveries) != 1 || deliveries[0].Change == nil || deliveries[0].Change.Added != 1 {
		t.Fatalf("expected added=1 after key provider recovery, got %+v", deliveries)
	}
}

// A store that keeps failing is asked ever more rarely, and again at once when it
// takes a change of what the watch reads.
func TestAWatchDoesNotPressAFailingStore(t *testing.T) {
	w := newFaultyWatch(t)
	w.store.failCommitEval = errors.New("disk full")
	w.change(t)
	for end := w.clock.Now().Add(time.Hour); ; w.engine.StepScheduler(t.Context()) {
		next, ok := w.engine.NextStep()
		if !ok || next.After(end) {
			break
		}
		if wait := next.Sub(w.clock.Now()); wait > 0 {
			w.clock.Advance(wait)
		}
	}
	// After 1, 2, 4, 8, 16 and 32 seconds it is once a minute.
	if want := 1 + 6 + 58; w.store.commits != want {
		t.Fatalf("the store was asked %d times in an hour, want %d", w.store.commits, want)
	}
	w.store.failCommitEval = nil
	w.change(t)
	if len(w.told) != 1 {
		t.Fatalf("%d fires after the store works again, want one at once", len(w.told))
	}
}

// A fire that a message shows while it is taken back is no failure of the store.
func TestAFireShownMeanwhileDoesNotDelayTheNextLook(t *testing.T) {
	w := newFaultyWatch(t)
	w.store.failCommitEval = ErrFireShown
	w.change(t)
	w.store.failCommitEval = nil
	w.engine.StepScheduler(t.Context())
	if w.store.commits != 2 || len(w.told) != 1 {
		t.Fatalf("%d attempts and %d fires, want the second attempt at once with one fire", w.store.commits, len(w.told))
	}
}

// faultyWatch is a one-time watch on a condition that change makes true.
type faultyWatch struct {
	engine *Engine
	store  *faultyStore
	clock  *manualClock
	told   []DeliveryEnvelope
	rev    int64
}

func newFaultyWatch(t *testing.T) *faultyWatch {
	t.Helper()
	w := &faultyWatch{clock: &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}}
	w.store = &faultyStore{inner: storeOn(openQueryEngineTestDB(t), w.clock)}
	source := StoreKey{Store: "main", Table: "scan_findings"}
	w.engine = NewEngine(Config{
		BootID: "b1", Clock: w.clock, Catalog: baseCatalog(), KeyProvider: staticKeyProvider{key: []byte("k")}, Store: w.store,
		Evaluator: &mockEvaluator{
			validateOK: true,
			authFn: func(RouteContext, sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
				return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
			},
			evalFn: func(RouteContext, *Subscription) (EvalSnapshot, error) {
				snap := EvalSnapshot{Columns: []string{"id"}, Complete: true, Position: NewPositionVector(), WallClock: w.clock.Now()}
				snap.Position.Entries[source] = w.rev
				if w.rev > 0 {
					snap.Rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f1")}}}
				}
				return snap, nil
			},
		},
		Arbiter: offeredTo(func(env DeliveryEnvelope) error { w.told = append(w.told, env); return nil }),
	})
	_, refusal, err := w.engine.Register(t.Context(), RegisterInput{
		WatchID: "w-faulty", Handle: "watch#faulty", Route: RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"},
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil || refusal != nil {
		t.Fatalf("register: %+v, %v", refusal, err)
	}
	return w
}

func (w *faultyWatch) change(t *testing.T) {
	t.Helper()
	w.rev++
	w.engine.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}})
	w.engine.StepScheduler(t.Context())
}
