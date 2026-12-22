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
			if v.Kind == sqlshape.ParamText && strings.Contains(v.Text, "SECRET_") {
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
	dbConn := openWatchDB(t)
	clk := newFakeClock(time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC))
	retained := newMemoryRetainedStore(clk.Now)
	store := NewSQLStoreWithRetained(dbConn, retained)
	cat := newFakeCatalog()
	eval := newFakeEvaluator()

	// Build enough persistable rows to exceed MaxInlineBytes (2048) so omitted
	// rows produce a RetrievalHandle.
	bigText := strings.Repeat("x", 900)
	eval.snap = EvalSnapshot{
		Columns:  []string{"id", "payload"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "tasks"}: 1}},
		Rows: []Row{
			{Values: []sqlshape.ParamValue{{Kind: sqlshape.ParamText, Text: "t1"}, {Kind: sqlshape.ParamText, Text: bigText + "_SECRET_TOKEN"}}, Persistable: true},
			{Values: []sqlshape.ParamValue{{Kind: sqlshape.ParamText, Text: "t2"}, {Kind: sqlshape.ParamText, Text: bigText}}, Persistable: true},
			{Values: []sqlshape.ParamValue{{Kind: sqlshape.ParamText, Text: "t3"}, {Kind: sqlshape.ParamText, Text: bigText}}, Persistable: true},
			{Values: []sqlshape.ParamValue{{Kind: sqlshape.ParamText, Text: "t4"}, {Kind: sqlshape.ParamText, Text: bigText}}, Persistable: true},
		},
	}

	arbiter := newIdempotentArbiter()
	eng1 := NewEngine(Config{
		BootID:        "boot-1",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   fixedKeyProvider{},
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
			SQL:  "SELECT id, payload FROM tasks WHERE kind = 'worker' AND state = 'done'",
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
		KeyProvider:   fixedKeyProvider{},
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
	// Register an active watch under vis-wide, fail delivery on boot-2 so the
	// pending envelope stays in SQLite, then restart on boot-3 with current
	// route narrowed to vis-narrow (still authorized for `tasks`!).
	eval.snap = EvalSnapshot{
		Columns:  []string{"id"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "tasks"}: 2}},
		Rows:     nil,
	}
	fs := &faultyStore{inner: store}
	arb2 := newIdempotentArbiter()
	eng3 := NewEngine(Config{
		BootID:        "boot-3",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   fixedKeyProvider{},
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
			SQL:  "SELECT id FROM tasks WHERE kind = 'worker' AND state = 'done'",
			Mode: sqlshape.ModeSatisfied,
		},
		Repeat: false,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register w-narrow-pending failed: err=%v ref=%+v", err, ref)
	}

	// Trigger fire under vis-wide, but fail arbiter so envelope stays pending.
	eval.snap = EvalSnapshot{
		Columns:  []string{"id"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "tasks"}: 3}},
		Rows:     []Row{{Values: []sqlshape.ParamValue{{Kind: sqlshape.ParamText, Text: "secret-row-from-wide"}}, Persistable: true}},
	}
	arb2.failNext = errors.New("delivery transport down")
	eng3.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "tasks"}, Revision: 3})
	eng3.StepScheduler(ctx)
	if arb2.visibleCount != 0 {
		t.Fatalf("expected 0 visible deliveries on failed transport, got %d", arb2.visibleCount)
	}

	// Restart with narrowed route (still admitted on `tasks`, different visibility fingerprint).
	narrowRoute := wideRoute
	narrowRoute.VisibilityFingerprint = "vis-narrow"
	arb3 := newIdempotentArbiter()
	eng4 := NewEngine(Config{
		BootID:        "boot-4",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   fixedKeyProvider{},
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
//     raw in watch_query_pending_deliveries.
//   - Acknowledgement loss after PresentationArbiter.Present succeeds produces
//     exactly ONE recipient-visible effect across fresh-engine restart.
func TestNonPersistableNoEmptyShellsAndArbiterIdempotency(t *testing.T) {
	ctx := context.Background()
	dbConn := openWatchDB(t)
	clk := newFakeClock(time.Date(2026, 12, 22, 2, 10, 0, 0, time.UTC))
	retained := newMemoryRetainedStore(clk.Now)
	store := NewSQLStoreWithRetained(dbConn, retained)
	fs := &faultyStore{inner: store}
	cat := newFakeCatalog()
	eval := newFakeEvaluator()

	// 1. Non-persistable occurrence watch: fail delivery on boot-1, recover on boot-2.
	arb := newIdempotentArbiter()
	eng1 := NewEngine(Config{
		BootID:        "boot-1",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   fixedKeyProvider{},
		Store:         fs,
		RetainedStore: retained,
		Arbiter:       arb,
	})
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", Role: "coordinator", VisibilityFingerprint: "vis-1"}

	eval.snap = EvalSnapshot{
		Columns:             []string{"seq", "epoch", "kind"},
		Complete:            true,
		Position:            PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "events"}: 1}},
		OccurrenceEpoch:     "ep-1",
		LatestOccurrenceSeq: 1,
	}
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

	eval.snap = EvalSnapshot{
		Columns:             []string{"seq", "epoch", "kind"},
		Complete:            true,
		Position:            PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "events"}: 2}},
		OccurrenceEpoch:     "ep-1",
		LatestOccurrenceSeq: 2,
		Rows: []Row{{
			Values:          []sqlshape.ParamValue{{Kind: sqlshape.ParamInt, Int: 2}, {Kind: sqlshape.ParamText, Text: "ep-1"}, {Kind: sqlshape.ParamText, Text: "SENSITIVE_BODY"}},
			Persistable:     false,
			OccurrenceEpoch: "ep-1",
			OccurrenceSeq:   2,
		}},
	}
	arb.failNext = errors.New("delivery failed before restart")
	eng1.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "events"}, Revision: 2})
	eng1.StepScheduler(ctx)

	// Verify SENSITIVE_BODY never entered watch_query_pending_deliveries.
	var rawEnv string
	if err := dbConn.QueryRowContext(ctx, `SELECT envelope_json FROM watch_query_pending_deliveries WHERE watch_id = 'w-nonpersist'`).Scan(&rawEnv); err != nil {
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
		KeyProvider:   fixedKeyProvider{},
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
	eval.snap = EvalSnapshot{
		Columns:  []string{"id", "body"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "tasks"}: 10}},
	}
	eng3 := NewEngine(Config{
		BootID:        "boot-3",
		Clock:         clk,
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   fixedKeyProvider{},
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
			SQL:  "SELECT id, body FROM tasks WHERE kind = 'worker' AND state = 'done'",
			Mode: sqlshape.ModeSatisfied,
		},
		Repeat: false,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register w-ack-arbiter failed: err=%v ref=%+v", err, ref)
	}

	// Present succeeds, CommitPresentation FAILS (ack loss!).
	fs.failCommitPres = errors.New("sqlite busy on ack")
	eval.snap = EvalSnapshot{
		Columns:  []string{"id", "body"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "tasks"}: 11}},
		Rows: []Row{{
			Values:      []sqlshape.ParamValue{{Kind: sqlshape.ParamText, Text: "t99"}, {Kind: sqlshape.ParamText, Text: "SECRET_KEY_123"}},
			Persistable: true,
		}},
	}
	eng3.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "tasks"}, Revision: 11})
	eng3.StepScheduler(ctx)
	if arbAck.visibleCount != 1 {
		t.Fatalf("expected 1 visible presentation before ack loss, got %d", arbAck.visibleCount)
	}

	// Verify raw SQLite pending delivery holds retained_body_handle, NOT SECRET_KEY_123.
	if err := dbConn.QueryRowContext(ctx, `SELECT envelope_json FROM watch_query_pending_deliveries WHERE watch_id = 'w-ack-arbiter'`).Scan(&rawEnv); err != nil {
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
		KeyProvider:   fixedKeyProvider{},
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
	_ = dbConn.QueryRowContext(ctx, `SELECT count(*) FROM watch_query_pending_deliveries WHERE watch_id = 'w-ack-arbiter'`).Scan(&remaining)
	if remaining != 0 {
		t.Fatalf("expected pending delivery cleared after ack recovery, got %d", remaining)
	}
}

// TestDefaultRetainPendingFactsAndDurableOwedTerminalNotice verifies Decision 294 #3:
//   - Failed readmission Authorize and failed CancelWithNoticeAtomic retain ALL
//     pending visibility/route/catalog facts by default via defer.
//   - Owed terminal notices (e.g. feeds_own_delivery or authority_lost) are
//     durably persisted in watch_query_pending_deliveries and delivered on
//     fresh-engine restart if immediate delivery fails.
func TestDefaultRetainPendingFactsAndDurableOwedTerminalNotice(t *testing.T) {
	ctx := context.Background()
	dbConn := openWatchDB(t)
	clk := newFakeClock(time.Date(2026, 12, 22, 2, 20, 0, 0, time.UTC))
	store := NewSQLStore(dbConn)
	fs := &faultyStore{inner: store}
	cat := newFakeCatalog()
	eval := newFakeEvaluator()

	arb := newIdempotentArbiter()
	eng1 := NewEngine(Config{
		BootID:      "boot-1",
		Clock:       clk,
		Catalog:     cat,
		Evaluator:   eval,
		KeyProvider: fixedKeyProvider{},
		Store:       fs,
		Arbiter:     arb,
	})

	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", Role: "coordinator", VisibilityFingerprint: "vis-1"}
	eval.snap = EvalSnapshot{
		Columns:  []string{"id"},
		Complete: true,
		Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "tasks"}: 1}},
	}
	_, ref, err := eng1.Register(ctx, RegisterInput{
		WatchID: "w-term-notice",
		Handle:  "watch#term-notice",
		Class:   ClassAgent,
		Route:   route,
		Request: sqlshape.AnalyzeRequest{
			SQL:  "SELECT id FROM tasks WHERE kind = 'worker' AND state = 'done'",
			Mode: sqlshape.ModeSatisfied,
		},
		Repeat: true,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register failed: err=%v ref=%+v", err, ref)
	}

	// 1. Signal a visibility advance + revoke authority, AND inject CancelWithNoticeAtomic failure.
	// Defer MUST retain PendingVisReason + PendingNewRoute so retry succeeds once store heals!
	revokedRoute := route
	revokedRoute.VisibilityFingerprint = "vis-revoked"
	eval.authFn = func(_ RouteContext, _ sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
		return sqlshape.AuthorizerFacts{Compiled: true, Withheld: []string{"tasks"}}, nil
	}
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
	// MUST persist durably, and fresh engine on boot-2 MUST deliver the owed
	// terminal notice!
	fs.failCancel = nil
	arb.failNext = errors.New("delivery transport down for terminal notice")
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
		KeyProvider: fixedKeyProvider{},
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
