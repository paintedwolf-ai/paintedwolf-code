package queryengine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// memoryRetainedStore models the host retained-result store with screening and
// lifetime enforcement (SD21 §13).
type memoryRetainedStore struct {
	mu      sync.Mutex
	clock   func() time.Time
	seq     int
	entries map[string]retainedEntry
}

type retainedEntry struct {
	rows      []Row
	expiresAt time.Time
}

func newMemoryRetainedStore(clock func() time.Time) *memoryRetainedStore {
	return &memoryRetainedStore{clock: clock, entries: map[string]retainedEntry{}}
}

func (m *memoryRetainedStore) StoreRetainedRows(_ context.Context, watchID, refID string, rows []Row, expiresAt time.Time) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	// Apply screening: redact any secret-marked token before storage.
	screened := make([]Row, len(rows))
	for i, r := range rows {
		cp := r
		cp.Values = make([]sqlshape.ParamValue, len(r.Values))
		for j, v := range r.Values {
			if v.Type == sqlshape.ParamText && strings.Contains(v.Text, "SECRET_") {
				v.Text = "[REDACTED]"
			}
			cp.Values[j] = v
		}
		screened[i] = cp
	}
	h := fmt.Sprintf("retained_%s_%s_%d", watchID, refID, m.seq)
	m.entries[h] = retainedEntry{rows: screened, expiresAt: expiresAt}
	return h, nil
}

func (m *memoryRetainedStore) LoadRetainedRows(_ context.Context, handle string) ([]Row, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[handle]
	if !ok {
		return nil, ErrEvidenceExpired
	}
	if !e.expiresAt.IsZero() && !m.clock().Before(e.expiresAt) {
		delete(m.entries, handle)
		return nil, ErrEvidenceExpired
	}
	return e.rows, nil
}

func (m *memoryRetainedStore) DeleteRetainedRows(_ context.Context, handle string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, handle)
	return nil
}

// idempotentArbiter models the SD22 §5 presentation arbiter keyed by stable
// PresentationID so acknowledgement loss after presentation produces exactly
// ONE recipient-visible effect across retries and fresh-engine restarts.
type idempotentArbiter struct {
	mu           sync.Mutex
	seen         map[string]bool
	visibleCount int
	visibleEnvs  []DeliveryEnvelope
	failNext     error
}

func newIdempotentArbiter() *idempotentArbiter {
	return &idempotentArbiter{seen: map[string]bool{}}
}

func (a *idempotentArbiter) Present(_ context.Context, reservationID string, env DeliveryEnvelope) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failNext != nil {
		err := a.failNext
		a.failNext = nil
		return err
	}
	if reservationID != "" && a.seen[reservationID] {
		// Already presented under this reservation: idempotent no-op!
		return nil
	}
	if reservationID != "" {
		a.seen[reservationID] = true
	}
	a.visibleCount++
	a.visibleEnvs = append(a.visibleEnvs, env)
	return nil
}

func testPendingKeyProvider() HostKeyProvider {
	return staticKeyProvider{key: []byte("0123456789abcdef0123456789abcdef")}
}

// TestCompletedOneShotRetrievalAndVisibilityNarrowingRestart verifies Decision 294 #1:
//   - A completed one-shot watch with omitted persistable rows restores its
//     completed owner, retrieval handle, and pin accounting across a fresh
//     engine restart, allowing the rightful authorized caller to retrieve rows
//     through RetainedBodyStore and release pins.
//   - Visibility narrowing WITHOUT losing relation-level admission blocks
//     disclosure of rows captured under the wider route and delivers
//     basis_changed instead.
func TestCompletedOneShotRetrievalAndVisibilityNarrowingRestart(t *testing.T) {
	ctx := context.Background()
	dbConn := openQueryEngineTestDB(t)
	clk := &manualClock{now: time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC)}
	retained := newMemoryRetainedStore(clk.Now)
	store := NewSQLStoreWithRetained(dbConn, retained)
	cat := baseCatalog()

	bigText := strings.Repeat("x", 900)
	curSnap := EvalSnapshot{
		Columns:  []string{"id", "severity"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}},
		Rows: []Row{
			{Values: []sqlshape.ParamValue{sqlshape.TextParam("f1"), sqlshape.TextParam(bigText + "_SECRET_TOKEN")}, Persistable: true},
			{Values: []sqlshape.ParamValue{sqlshape.TextParam("f2"), sqlshape.TextParam(bigText)}, Persistable: true},
			{Values: []sqlshape.ParamValue{sqlshape.TextParam("f3"), sqlshape.TextParam(bigText)}, Persistable: true},
			{Values: []sqlshape.ParamValue{sqlshape.TextParam("f4"), sqlshape.TextParam(bigText)}, Persistable: true},
		},
	}
	eval := &mockEvaluator{
		validateOK: true,
		wm:         PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}},
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{
				Compiled: true,
				Reads: []sqlshape.AuthorizerRead{
					{Schema: "main", Relation: "scan_findings", Column: "id"},
					{Schema: "main", Relation: "scan_findings", Column: "severity"},
				},
			}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			return curSnap, nil
		},
	}

	arbiter := newIdempotentArbiter()
	eng1 := NewEngine(Config{
		BootID:        "boot-1",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   testPendingKeyProvider(),
		Store:         store,
		RetainedStore: retained,
		Arbiter:       arbiter,
	})

	wideRoute := RouteContext{
		ProjectID:             "p1",
		SessionID:             "s1",
		OwnerID:               "u1",
		Role:                  "coordinator",
		VisibilityFingerprint: "vis-wide",
	}

	res, ref, err := eng1.Register(ctx, RegisterInput{
		WatchID: "w-oneshot-ret",
		Handle:  "watch#oneshot-ret",
		Class:   ClassAgent,
		Route:   wideRoute,
		Request: sqlshape.AnalyzeRequest{
			SQL:  "SELECT id, severity FROM scan_findings",
			Mode: sqlshape.ModeSatisfied,
		},
		Repeat: false,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register failed: err=%v ref=%+v", err, ref)
	}
	if res.State != StateTerminal || res.Fire == nil || res.Fire.RetrievalHandle == "" {
		t.Fatalf("expected completed one-shot with RetrievalHandle, got state=%s fire=%+v", res.State, res.Fire)
	}
	retHandle := res.Fire.RetrievalHandle

	// Fresh engine restart (boot-2): completed one-shot owner MUST restore its
	// unconsumed retrieval handle so rightful caller can read omitted rows.
	eng2 := NewEngine(Config{
		BootID:        "boot-2",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   testPendingKeyProvider(),
		Store:         store,
		RetainedStore: retained,
		Arbiter:       arbiter,
	})
	if _, err := eng2.RestoreFromStore(ctx); err != nil {
		t.Fatalf("RestoreFromStore failed: %v", err)
	}
	omitted, err := eng2.ReadRetrievalHandle(ctx, retHandle, wideRoute)
	if err != nil {
		t.Fatalf("ReadRetrievalHandle after restart for completed one-shot failed: %v", err)
	}
	if len(omitted) == 0 {
		t.Fatalf("expected omitted rows from RetainedBodyStore, got 0")
	}

	// Second part: visibility narrowing WITHOUT losing relation-level admission.
	curSnap = EvalSnapshot{
		Columns:  []string{"id", "severity"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 2}},
		Rows:     nil,
	}
	eval.wm = PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 2}}
	fs := &faultyStore{inner: store}
	arb2 := newIdempotentArbiter()
	eng3 := NewEngine(Config{
		BootID:        "boot-3",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   testPendingKeyProvider(),
		Store:         fs,
		RetainedStore: retained,
		Arbiter:       arb2,
	})
	_, ref, err = eng3.Register(ctx, RegisterInput{
		WatchID: "w-narrow-pending",
		Handle:  "watch#narrow-pending",
		Class:   ClassAgent,
		Route:   wideRoute,
		Request: sqlshape.AnalyzeRequest{
			SQL:  "SELECT id, severity FROM scan_findings",
			Mode: sqlshape.ModeSatisfied,
		},
		Repeat: false,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register w-narrow-pending failed: err=%v ref=%+v", err, ref)
	}

	// Trigger fire under vis-wide, but fail arbiter so envelope stays pending.
	curSnap = EvalSnapshot{
		Columns:  []string{"id", "severity"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 3}},
		Rows:     []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f9"), sqlshape.TextParam("wide-only")}, Persistable: true}},
	}
	arb2.failNext = errors.New("delivery transport down")
	eng3.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}, Revision: 3})
	eng3.StepScheduler(ctx)
	if arb2.visibleCount != 0 {
		t.Fatalf("expected 0 visible deliveries on failed transport, got %d", arb2.visibleCount)
	}

	// Restart with narrowed route (still admitted on scan_findings, different visibility fingerprint).
	narrowRoute := wideRoute
	narrowRoute.VisibilityFingerprint = "vis-narrow"
	arb3 := newIdempotentArbiter()
	eng4 := NewEngine(Config{
		BootID:        "boot-4",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   testPendingKeyProvider(),
		Store:         store,
		RetainedStore: retained,
		Arbiter:       arb3,
		RouteResolver: func(_ context.Context, _ *Subscription) (RouteContext, bool) {
			return narrowRoute, true
		},
	})
	if _, err := eng4.RestoreFromStore(ctx); err != nil {
		t.Fatalf("RestoreFromStore under narrowed route failed: %v", err)
	}
	if arb3.visibleCount != 1 {
		t.Fatalf("expected 1 basis_changed delivery for narrowed completed one-shot, got %d", arb3.visibleCount)
	}
	got := arb3.visibleEnvs[0]
	if got.Reason != DeliveryBasisChanged || len(got.Rows) != 0 || got.DeliveredCount != 0 {
		t.Fatalf("expected suppressed pre-narrowing rows with DeliveryBasisChanged, got reason=%s rows=%d delivered=%d",
			got.Reason, len(got.Rows), got.DeliveredCount)
	}
}

// TestNonPersistableNoEmptyShellsAndArbiterIdempotency verifies Decision 294 #2:
//   - Non-persistable rows NEVER persist or recover as empty-shell rows in
//     DeliveryEnvelope.Rows; instead Rows is empty, DeliveredCount is 0,
//     CompactedCount and EvidenceExpired reflect compaction, and occurrence
//     keys are preserved separately in OccurrenceKeys.
//   - Persistable rows are screened through RetainedBodyStore and NOT stored
//     raw in watch_query_deliveries.
//   - Acknowledgement loss after PresentationArbiter.Present succeeds produces
//     exactly ONE recipient-visible effect across fresh-engine restart.
func TestNonPersistableNoEmptyShellsAndArbiterIdempotency(t *testing.T) {
	ctx := context.Background()
	dbConn := openQueryEngineTestDB(t)
	clk := &manualClock{now: time.Date(2026, 12, 22, 2, 10, 0, 0, time.UTC)}
	retained := newMemoryRetainedStore(clk.Now)
	store := NewSQLStoreWithRetained(dbConn, retained)
	fs := &faultyStore{inner: store}
	cat := baseCatalog()

	curSnap := EvalSnapshot{
		Columns:             []string{"seq", "epoch", "kind"},
		Complete:            true,
		Position:            PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "event_log"}: 1}},
		OccurrenceEpoch:     "ep-1",
		LatestOccurrenceSeq: 1,
	}
	eval := &mockEvaluator{
		validateOK: true,
		wm:         PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "event_log"}: 1}},
		occWM:      OccurrenceWatermark{Epoch: "ep-1", LatestSeq: 1, OldestRetainedSeq: 1},
		authFn: func(_ RouteContext, req sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			if strings.Contains(req.SQL, "scan_findings") {
				return sqlshape.AuthorizerFacts{
					Compiled: true,
					Reads: []sqlshape.AuthorizerRead{
						{Schema: "main", Relation: "scan_findings", Column: "id"},
						{Schema: "main", Relation: "scan_findings", Column: "severity"},
					},
				}
			}
			return sqlshape.AuthorizerFacts{
				Compiled: true,
				Reads: []sqlshape.AuthorizerRead{
					{Schema: "main", Relation: "events", Column: "seq"},
					{Schema: "main", Relation: "events", Column: "epoch"},
					{Schema: "main", Relation: "events", Column: "kind"},
				},
			}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			return curSnap, nil
		},
	}

	arb := newIdempotentArbiter()
	eng1 := NewEngine(Config{
		BootID:        "boot-1",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   testPendingKeyProvider(),
		Store:         fs,
		RetainedStore: retained,
		Arbiter:       arb,
	})
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", Role: "coordinator", VisibilityFingerprint: "vis-1"}

	_, ref, err := eng1.Register(ctx, RegisterInput{
		WatchID: "w-nonpersist",
		Handle:  "watch#nonpersist",
		Class:   ClassAgent,
		Route:   route,
		Request: sqlshape.AnalyzeRequest{
			SQL:  "SELECT seq, epoch, kind FROM events WHERE kind = 'decision_opened'",
			Mode: sqlshape.ModeOccurrence,
		},
		Repeat: true,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register w-nonpersist failed: err=%v ref=%+v", err, ref)
	}

	curSnap = EvalSnapshot{
		Columns:             []string{"seq", "epoch", "kind"},
		Complete:            true,
		Position:            PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "event_log"}: 2}},
		OccurrenceEpoch:     "ep-1",
		LatestOccurrenceSeq: 2,
		Rows: []Row{{
			Values:          []sqlshape.ParamValue{sqlshape.IntParam(2), sqlshape.TextParam("ep-1"), sqlshape.TextParam("SENSITIVE_BODY")},
			Persistable:     false,
			OccurrenceEpoch: "ep-1",
			OccurrenceSeq:   2,
		}},
	}
	arb.failNext = errors.New("delivery failed before restart")
	eng1.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "event_log"}, Revision: 2})
	eng1.StepScheduler(ctx)

	var rawEnv string
	if err := dbConn.QueryRowContext(ctx, `SELECT envelope_json FROM watch_query_deliveries WHERE watch_id = 'w-nonpersist' AND offered_at IS NULL`).Scan(&rawEnv); err != nil {
		t.Fatalf("query pending delivery: %v", err)
	}
	if strings.Contains(rawEnv, "SENSITIVE_BODY") {
		t.Fatalf("non-persistable content leaked into SQLite: %s", rawEnv)
	}

	// Recover on fresh engine (boot-2): MUST NOT emit empty-shell rows!
	eng2 := NewEngine(Config{
		BootID:        "boot-2",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   testPendingKeyProvider(),
		Store:         store,
		RetainedStore: retained,
		Arbiter:       arb,
	})
	if _, err := eng2.RestoreFromStore(ctx); err != nil {
		t.Fatalf("RestoreFromStore failed: %v", err)
	}
	if arb.visibleCount != 1 {
		t.Fatalf("expected 1 recovered delivery, got %d", arb.visibleCount)
	}
	env := arb.visibleEnvs[0]
	if len(env.Rows) != 0 || env.DeliveredCount != 0 {
		t.Fatalf("expected NO empty-shell rows on non-persistable recovery, got rows=%+v delivered=%d", env.Rows, env.DeliveredCount)
	}
	if env.CompactedCount != 1 || !env.EvidenceExpired {
		t.Fatalf("expected CompactedCount=1 and EvidenceExpired=true, got compacted=%d expired=%v", env.CompactedCount, env.EvidenceExpired)
	}
	if len(env.OccurrenceKeys) != 1 || env.OccurrenceKeys[0].Seq != 2 {
		t.Fatalf("expected preserved OccurrenceKeys [{ep-1 2}], got %+v", env.OccurrenceKeys)
	}

	// 2. Persistable watch with screening + ack-loss idempotency via arbiter.
	arbAck := newIdempotentArbiter()
	curSnap = EvalSnapshot{
		Columns:  []string{"id", "severity"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 10}},
	}
	eval.wm = PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 10}}
	eng3 := NewEngine(Config{
		BootID:        "boot-3",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   testPendingKeyProvider(),
		Store:         fs,
		RetainedStore: retained,
		Arbiter:       arbAck,
	})
	_, ref, err = eng3.Register(ctx, RegisterInput{
		WatchID: "w-ack-arbiter",
		Handle:  "watch#ack-arbiter",
		Class:   ClassAgent,
		Route:   route,
		Request: sqlshape.AnalyzeRequest{
			SQL:  "SELECT id, severity FROM scan_findings",
			Mode: sqlshape.ModeSatisfied,
		},
		Repeat: false,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register w-ack-arbiter failed: err=%v ref=%+v", err, ref)
	}

	// Present succeeds, CommitPresentation FAILS (ack loss!).
	fs.failCommitPres = errors.New("sqlite busy on ack")
	curSnap = EvalSnapshot{
		Columns:  []string{"id", "severity"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 11}},
		Rows: []Row{{
			Values:      []sqlshape.ParamValue{sqlshape.TextParam("f99"), sqlshape.TextParam("SECRET_KEY_123")},
			Persistable: true,
		}},
	}
	eng3.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}, Revision: 11})
	eng3.StepScheduler(ctx)
	if arbAck.visibleCount != 1 {
		t.Fatalf("expected 1 visible presentation before ack loss, got %d", arbAck.visibleCount)
	}

	if err := dbConn.QueryRowContext(ctx, `SELECT envelope_json FROM watch_query_deliveries WHERE watch_id = 'w-ack-arbiter' AND offered_at IS NULL`).Scan(&rawEnv); err != nil {
		t.Fatalf("query ack-loss pending delivery: %v", err)
	}
	if strings.Contains(rawEnv, "SECRET_KEY_123") || !strings.Contains(rawEnv, "retained_body_handle") {
		t.Fatalf("expected screened retained_body_handle in SQLite, got %s", rawEnv)
	}

	// Restart fresh engine (boot-4) with same arbiter: ack succeeds, and arbiter
	// deduplicates by PresentationID -> STILL exactly 1 recipient-visible effect!
	fs.failCommitPres = nil
	eng4 := NewEngine(Config{
		BootID:        "boot-4",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   testPendingKeyProvider(),
		Store:         store,
		RetainedStore: retained,
		Arbiter:       arbAck,
	})
	if _, err := eng4.RestoreFromStore(ctx); err != nil {
		t.Fatalf("RestoreFromStore on boot-4 failed: %v", err)
	}
	if arbAck.visibleCount != 1 {
		t.Fatalf("arbiter MUST produce exactly 1 recipient-visible effect across ack-loss restart, got %d", arbAck.visibleCount)
	}
	var remaining int
	_ = dbConn.QueryRowContext(ctx, `SELECT count(*) FROM watch_query_deliveries WHERE watch_id = 'w-ack-arbiter' AND offered_at IS NULL`).Scan(&remaining)
	if remaining != 0 {
		t.Fatalf("expected pending delivery cleared after ack recovery, got %d", remaining)
	}
}

// TestDefaultRetainPendingFactsAndDurableOwedTerminalNotice verifies Decision 294 #3:
//   - Failed CancelWithNoticeAtomic during authority-loss termination retains
//     ALL pending visibility/route facts by default via defer.
//   - Owed terminal notices are durably persisted in watch_query_deliveries
//     and delivered on fresh-engine restart if immediate delivery fails.
func TestDefaultRetainPendingFactsAndDurableOwedTerminalNotice(t *testing.T) {
	ctx := context.Background()
	dbConn := openQueryEngineTestDB(t)
	clk := &manualClock{now: time.Date(2026, 12, 22, 2, 20, 0, 0, time.UTC)}
	store := NewSQLStore(dbConn)
	fs := &faultyStore{inner: store}
	cat := baseCatalog()

	revoked := false
	curSnap := EvalSnapshot{
		Columns:  []string{"id", "severity"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}},
	}
	eval := &mockEvaluator{
		validateOK: true,
		wm:         PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}},
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			if revoked {
				return sqlshape.AuthorizerFacts{Compiled: true, Withheld: []string{"scan_findings"}}
			}
			return sqlshape.AuthorizerFacts{
				Compiled: true,
				Reads: []sqlshape.AuthorizerRead{
					{Schema: "main", Relation: "scan_findings", Column: "id"},
					{Schema: "main", Relation: "scan_findings", Column: "severity"},
				},
			}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			return curSnap, nil
		},
	}

	arb := newIdempotentArbiter()
	eng1 := NewEngine(Config{
		BootID:      "boot-1",
		Clock:       clk,
		Catalog:     cat,
		Evaluator:   eval,
		KeyProvider: testPendingKeyProvider(),
		Store:       fs,
		Arbiter:     arb,
	})

	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", Role: "coordinator", VisibilityFingerprint: "vis-1"}
	_, ref, err := eng1.Register(ctx, RegisterInput{
		WatchID: "w-term-notice",
		Handle:  "watch#term-notice",
		Class:   ClassAgent,
		Route:   route,
		Request: sqlshape.AnalyzeRequest{
			SQL:  "SELECT id, severity FROM scan_findings",
			Mode: sqlshape.ModeSatisfied,
		},
		Repeat: true,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register failed: err=%v ref=%+v", err, ref)
	}

	// 1. Signal visibility advance + revoke authority + inject CancelWithNoticeAtomic failure.
	revokedRoute := route
	revokedRoute.VisibilityFingerprint = "vis-revoked"
	revoked = true
	fs.failCancel = errors.New("sqlite busy on terminal cancel")
	eng1.SignalAdvance(AdvanceEvent{
		Kind:             AdvanceVisibility,
		VisibilityReason: VisReadGrantChanged,
		NewRoute:         &revokedRoute,
	})
	eng1.StepScheduler(ctx)

	sub, _ := eng1.Subscription("w-term-notice")
	if sub.State == StateTerminal {
		t.Fatalf("live sub must NOT become terminal when CancelWithNoticeAtomic failed")
	}
	if !sub.PendingEval || sub.PendingVisReason != VisReadGrantChanged || sub.PendingNewRoute == nil || sub.PendingNewRoute.VisibilityFingerprint != "vis-revoked" {
		t.Fatalf("defer MUST retain full pending visibility facts on failed terminal cancel, got pending=%v vis=%q route=%+v",
			sub.PendingEval, sub.PendingVisReason, sub.PendingNewRoute)
	}

	// 2. Store heals, but delivery transport fails: terminal state + owed notice
	// MUST persist durably, and fresh engine on boot-2 MUST deliver the owed notice!
	fs.failCancel = nil
	arb.failNext = errors.New("delivery transport down for terminal notice")
	clk.Advance(retryDelays[0])
	eng1.StepScheduler(ctx)
	if sub.State != StateTerminal || sub.Terminal != TerminalAuthorityLost {
		t.Fatalf("expected terminal(authority_lost) after store healed, got %s(%s)", sub.State, sub.Terminal)
	}
	if arb.visibleCount != 0 {
		t.Fatalf("expected 0 deliveries while transport down, got %d", arb.visibleCount)
	}

	eng2 := NewEngine(Config{
		BootID:      "boot-2",
		Clock:       clk,
		Catalog:     cat,
		Evaluator:   eval,
		KeyProvider: testPendingKeyProvider(),
		Store:       store,
		Arbiter:     arb,
	})
	if _, err := eng2.RestoreFromStore(ctx); err != nil {
		t.Fatalf("RestoreFromStore failed: %v", err)
	}
	if arb.visibleCount != 1 {
		t.Fatalf("expected 1 durably recovered owed terminal notice, got %d", arb.visibleCount)
	}
	if arb.visibleEnvs[0].Reason != DeliveryTerminal || arb.visibleEnvs[0].TerminalReason != TerminalAuthorityLost {
		t.Fatalf("expected DeliveryTerminal(authority_lost), got %s(%s)", arb.visibleEnvs[0].Reason, arb.visibleEnvs[0].TerminalReason)
	}
}
