package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/debugretention/debugretentiontest"
	"github.com/lycaon/lycaon/internal/observability/watchdiag"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWatchDiagProductionHooksCleanCollectAndAmbientWake(t *testing.T) {
	store, _, _, owner := openTestWatchStore(t)

	obs := newWatchDiagFixture(t, store, 16)

	// 1. Clean collect delivery boundary.
	collectRec, err := store.Register(t.Context(), RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-collect-1"}}},
	})
	testutil.FailErr(t, "register collect watch", err)
	_, ok, err := store.RecordMatch(t.Context(), collectRec.WatchID, MatchInput{
		SourceKind:   ConditionProcessDone,
		OccurrenceID: "occ-collect-1",
		Outcome:      "satisfied",
		Evidence:     map[string]any{"handle": "cmd-collect-1"},
	}, nil)
	testutil.FailErr(t, "record collect match", err)
	if !ok {
		t.Fatal("expected collect match recorded")
	}

	batch, hasMatches, err := ReserveCollectBatch(t.Context(), store, owner, inject.WatchDestination{Key: "req-clean-1"})
	testutil.FailErr(t, "reserve collect batch", err)
	if !hasMatches {
		t.Fatal("expected reserved collect batch")
	}
	testutil.FailErr(t, "commit collect batch", CommitCollectBatch(t.Context(), store, owner.SessionID, batch.DeliveryID))

	// 2. Clean ambient wake admission boundary.
	wakeRec, err := store.Register(t.Context(), RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryWake,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-wake-1"}}},
	})
	testutil.FailErr(t, "register wake watch", err)
	_, ok, err = store.RecordMatch(t.Context(), wakeRec.WatchID, MatchInput{
		SourceKind:   ConditionProcessDone,
		OccurrenceID: "occ-wake-1",
		Outcome:      "satisfied",
		Evidence:     map[string]any{"handle": "cmd-wake-1"},
	}, nil)
	testutil.FailErr(t, "record wake match", err)
	if !ok {
		t.Fatal("expected wake match recorded")
	}

	woke, err := TryScheduleAmbientWake(t.Context(), store, owner.SessionID, AmbientWakeGate{
		DispatchTurn: func(ctx context.Context, _, _, _ string, admission *sessionstore.SubmissionAdmission) error {
			return admitTestWake(ctx, store, admission)
		},
	})
	testutil.FailErr(t, "schedule ambient wake", err)
	if !woke {
		t.Fatal("expected ambient wake scheduled and admitted")
	}

	obs.Close()
	if obs.enqueued.Load() < 2 {
		t.Fatalf("expected >= 2 production observations enqueued, got %d", obs.enqueued.Load())
	}
	if len(obs.findings) != 0 {
		t.Fatalf("expected 0 contradictions on clean production paths, got %+v", obs.findings)
	}
}

func TestWatchDiagProductionHookWrongRecipientAtDeliveryBoundary(t *testing.T) {
	store, _, database, owner := openTestWatchStore(t)
	wrongSess := "wrong-recipient-session-2"
	testdbseed.InsertSession(t, database, wrongSess, testdbseed.DefaultProjectID)

	capture := debugretentiontest.NewCapture[watchdiag.Finding](t, debugpaths.KindWatchDiagnostics, watchdiag.Close)
	capture.Enable()

	rec, err := store.Register(t.Context(), RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-wr-1"}}},
	})
	testutil.FailErr(t, "register watch", err)

	// Seed a reserved delivery routed to wrongSess while watch_registrations is owned by owner.SessionID.
	batch := CollectedBatch{
		DeliveryID: "deliv-wrong-recipient-1",
		RequestKey: "req-wr-1",
		Matches: []RecordedMatch{
			{MatchID: "m-wr-1", WatchID: rec.WatchID, Handle: rec.Handle, OccurrenceID: "occ-wr-1"},
		},
	}
	pJSON, err := json.Marshal(batch)
	testutil.FailErr(t, "marshal batch", err)
	wJSON, err := json.Marshal([]string{rec.WatchID})
	testutil.FailErr(t, "marshal watch ids", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO watch_deliveries
		(delivery_id, session_id, destination_kind, destination_id, match_ids_json, watch_ids_json, payload_json, state, created_at)
		VALUES (?, ?, 'request', 'req-wr-1', '["m-wr-1"]', ?, ?, 'reserved', ?)`,
		batch.DeliveryID, wrongSess, string(wJSON), string(pJSON), store.clock.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "insert misrouted delivery", err)

	testutil.FailErr(t, "commit misrouted delivery", CommitCollectBatch(t.Context(), store, wrongSess, batch.DeliveryID))
	findings := capture.Read()
	found := false
	for _, f := range findings {
		if f.RuleID == watchdiag.RuleWrongRecipient && f.Disposition == watchdiag.DispositionContradiction {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected wrong_recipient contradiction from delivery boundary, got %+v", findings)
	}
}

func TestWatchDiagProductionHookDuplicateCommittedDeliverySeparateFromClaims(t *testing.T) {
	store, _, database, owner := openTestWatchStore(t)

	capture := debugretentiontest.NewCapture[watchdiag.Finding](t, debugpaths.KindWatchDiagnostics, watchdiag.Close)
	capture.Enable()

	rec, err := store.Register(t.Context(), RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-dup-1"}}},
	})
	testutil.FailErr(t, "register watch", err)
	_, ok, err := store.RecordMatch(t.Context(), rec.WatchID, MatchInput{
		SourceKind:   ConditionProcessDone,
		OccurrenceID: "occ-dup-1",
		Outcome:      "satisfied",
		Evidence:     map[string]any{"handle": "cmd-dup-1"},
	}, nil)
	testutil.FailErr(t, "record match", err)
	if !ok {
		t.Fatal("expected match recorded")
	}

	firstBatch, hasMatches, err := ReserveCollectBatch(t.Context(), store, owner, inject.WatchDestination{Key: "req-dup-1"})
	testutil.FailErr(t, "reserve first batch", err)
	if !hasMatches {
		t.Fatal("expected first batch")
	}
	testutil.FailErr(t, "commit first batch", CommitCollectBatch(t.Context(), store, owner.SessionID, firstBatch.DeliveryID))

	// Inject a second reserved delivery for the exact same (watch_id, occurrence_id) and commit it.
	secondBatch := CollectedBatch{
		DeliveryID: "deliv-dup-2",
		RequestKey: "req-dup-2",
		Matches: []RecordedMatch{
			{MatchID: "m-dup-2", WatchID: rec.WatchID, Handle: rec.Handle, OccurrenceID: "occ-dup-1"},
		},
	}
	pJSON, err := json.Marshal(secondBatch)
	testutil.FailErr(t, "marshal second batch", err)
	wJSON, err := json.Marshal([]string{rec.WatchID})
	testutil.FailErr(t, "marshal watch ids", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO watch_deliveries
		(delivery_id, session_id, destination_kind, destination_id, match_ids_json, watch_ids_json, payload_json, state, created_at)
		VALUES (?, ?, 'request', 'req-dup-2', '["m-dup-2"]', ?, ?, 'reserved', ?)`,
		secondBatch.DeliveryID, owner.SessionID, string(wJSON), string(pJSON), store.clock.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "insert duplicate delivery", err)

	testutil.FailErr(t, "commit duplicate delivery", CommitCollectBatch(t.Context(), store, owner.SessionID, secondBatch.DeliveryID))
	findings := capture.Read()
	foundDupDelivery := false
	foundDupClaim := false
	for _, f := range findings {
		if f.RuleID == watchdiag.RuleDuplicateCommittedDelivery && f.Disposition == watchdiag.DispositionContradiction {
			foundDupDelivery = true
		}
		if f.RuleID == watchdiag.RuleDuplicateCommittedPresentation {
			foundDupClaim = true
		}
	}
	if !foundDupDelivery {
		t.Fatalf("expected duplicate_committed_delivery contradiction from delivery boundary, got %+v", findings)
	}
	if foundDupClaim {
		t.Fatalf("expected delivery-row duplicate to stay separate from presentation claims, got %+v", findings)
	}
}

func TestWatchDiagHistoricalStopFencePreservedAfterSessionResume(t *testing.T) {
	store, clk, database, owner := openTestWatchStore(t)

	// Block the observer worker briefly so we can clear stopped_at (session resume)
	// before the async Fetch executes, proving historical fence preservation.
	gate := make(chan struct{})
	var closeGateOnce sync.Once
	closeGate := func() { closeGateOnce.Do(func() { close(gate) }) }
	entered := make(chan struct{})

	obs := newWatchDiagFixture(t, store, 16)
	t.Cleanup(closeGate)

	// Occupy the single observer worker until we clear stopped_at.
	if !obs.SubmitTask(watchdiag.Task{
		SessionID: owner.SessionID,
		Fetch: func(ctx context.Context) (watchdiag.Observation, error) {
			close(entered)
			select {
			case <-gate:
			case <-ctx.Done():
			}
			return watchdiag.Observation{}, nil
		},
	}) {
		t.Fatal("blocker task should enqueue")
	}
	<-entered

	rec, err := store.Register(t.Context(), RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryWake,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-stop-1"}}},
	})
	testutil.FailErr(t, "register wake watch", err)
	_, ok, err := store.RecordMatch(t.Context(), rec.WatchID, MatchInput{
		SourceKind:   ConditionProcessDone,
		OccurrenceID: "occ-stop-1",
		Outcome:      "satisfied",
		Evidence:     map[string]any{"handle": "cmd-stop-1"},
	}, nil)
	testutil.FailErr(t, "record wake match", err)
	if !ok {
		t.Fatal("expected wake match")
	}

	batch, _, hasWork, err := prepareAmbientWakeBatch(t.Context(), store, owner.SessionID, clk.Now(), false)
	testutil.FailErr(t, "prepare ambient wake batch", err)
	if !hasWork {
		t.Fatal("expected reserved ambient wake batch")
	}

	testutil.FailErr(t, "fence session", store.FenceSessions(t.Context(), []string{owner.SessionID}))
	clk.Advance(2 * time.Second)
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin admission", err)
	_, err = commitAmbientWakeTx(t.Context(), store, tx, owner.SessionID, batch)
	_ = tx.Rollback()
	if !errors.Is(err, errWakeWithdrawn) {
		t.Fatalf("stop did not revoke admission: %v", err)
	}
	// Inject a contradictory observation directly at the diagnostics boundary.
	var seq int64
	var stopped sql.NullString
	testutil.FailErr(t, "read fence", database.QueryRowContext(t.Context(), "SELECT stop_fence_seq,stopped_at FROM watch_session_state WHERE session_id=?", owner.SessionID).Scan(&seq, &stopped))
	observeCommittedDeliveryBoundary(store, store.diagnostics, owner.SessionID, "", batch.DeliveryID, "ambient_wake", true, nil, parseHistoricalStopFence(owner.SessionID, seq, stopped, diagClockDomain(clk)), batch, clk.Now())

	// Resume session (clear stopped_at) BEFORE releasing the async diagnostic worker.
	_, err = database.ExecContext(t.Context(), `UPDATE watch_session_state SET stopped_at = NULL WHERE session_id = ?`, owner.SessionID)
	testutil.FailErr(t, "clear stopped_at to simulate session resume", err)

	closeGate()
	obs.Close()

	findings := obs.findings
	found := false
	for _, f := range findings {
		if f.RuleID == watchdiag.RuleWatchTurnPastStopFence && f.Disposition == watchdiag.DispositionContradiction {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected watch_turn_past_stop_fence contradiction preserved across resume, got %+v", findings)
	}
}

func TestWatchDiagEnabledBackpressureDoesNotBlockDeliveryAndReportsOverflow(t *testing.T) {
	store, _, _, owner := openTestWatchStore(t)

	gate := make(chan struct{})
	var closeGateOnce sync.Once
	closeGate := func() { closeGateOnce.Do(func() { close(gate) }) }
	entered := make(chan struct{})

	obs := newWatchDiagFixture(t, store, 1)
	t.Cleanup(closeGate)

	// Hold the diagnostic reader goroutine on gate.
	if !obs.SubmitTask(watchdiag.Task{
		SessionID: owner.SessionID,
		Fetch: func(ctx context.Context) (watchdiag.Observation, error) {
			close(entered)
			select {
			case <-gate:
			case <-ctx.Done():
			}
			return watchdiag.Observation{}, nil
		},
	}) {
		t.Fatal("blocker task should enqueue")
	}
	<-entered

	// While the diagnostic reader is held, commit 5 real collect deliveries;
	// every CommitCollectBatch must complete without blocking.
	for i := 0; i < 5; i++ {
		handle := fmt.Sprintf("cmd-bp-%d", i)
		rec, err := store.Register(t.Context(), RegisterRequest{
			Owner:      owner,
			Delivery:   DeliveryCollect,
			Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{handle}}},
		})
		testutil.FailErr(t, "register collect watch", err)
		_, ok, err := store.RecordMatch(t.Context(), rec.WatchID, MatchInput{
			SourceKind:   ConditionProcessDone,
			OccurrenceID: fmt.Sprintf("occ-bp-%d", i),
			Outcome:      "satisfied",
			Evidence:     map[string]any{"handle": handle, "iter": i},
		}, nil)
		testutil.FailErr(t, "record match", err)
		if !ok {
			t.Fatalf("expected match %d recorded", i)
		}
		batch, hasMatches, err := ReserveCollectBatch(t.Context(), store, owner, inject.WatchDestination{Key: fmt.Sprintf("req-bp-%d", i)})
		testutil.FailErr(t, "reserve collect batch", err)
		if !hasMatches {
			t.Fatalf("expected reserved batch %d", i)
		}
		testutil.FailErr(t, "commit collect batch under diagnostic backpressure", CommitCollectBatch(t.Context(), store, owner.SessionID, batch.DeliveryID))
	}

	closeGate()
	obs.Close()

	dropped := obs.dropped.Load()
	if dropped == 0 {
		t.Fatal("expected bounded queue drops under held diagnostic reader")
	}
	findings := obs.findings
	sawOverflow := false
	for _, f := range findings {
		if f.RuleID == watchdiag.RuleCaptureOverflow && f.Disposition == watchdiag.DispositionOverflow && f.DroppedCount == dropped {
			sawOverflow = true
		}
	}
	if !sawOverflow {
		t.Fatalf("expected capture_overflow finding with dropped_count=%d, got %+v", dropped, findings)
	}
}

func TestWatchDiagProductionHooksDisabledZeroOverhead(t *testing.T) {
	store, _, _, owner := openTestWatchStore(t)

	t.Setenv(debugpaths.FullDebugEnv, "")
	t.Setenv("LYCAON_DEV_WATCH_DIAGNOSTICS", "")
	path := filepath.Join(t.TempDir(), "watch-diagnostics.jsonl")
	t.Setenv("LYCAON_DEV_WATCH_DIAGNOSTICS_FILE", path)
	watchdiag.Close()
	t.Cleanup(watchdiag.Close)

	rec, err := store.Register(t.Context(), RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-off-1"}}},
	})
	testutil.FailErr(t, "register watch", err)
	_, _, err = store.RecordMatch(t.Context(), rec.WatchID, MatchInput{
		SourceKind:   ConditionProcessDone,
		OccurrenceID: "occ-off-1",
		Outcome:      "satisfied",
		Evidence:     map[string]any{"handle": "cmd-off-1"},
	}, nil)
	testutil.FailErr(t, "record match", err)

	batch, hasMatches, err := ReserveCollectBatch(t.Context(), store, owner, inject.WatchDestination{Key: "req-off-1"})
	testutil.FailErr(t, "reserve collect batch", err)
	if !hasMatches {
		t.Fatal("expected reserved batch")
	}
	testutil.FailErr(t, "commit collect batch", CommitCollectBatch(t.Context(), store, owner.SessionID, batch.DeliveryID))

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected no diagnostic file when disabled: %v", err)
	}
}

type watchDiagFixture struct {
	*watchdiag.Observer
	enqueued atomic.Int64
	dropped  atomic.Int64
	findings []watchdiag.Finding
}

func newWatchDiagFixture(t *testing.T, store *Store, capacity int) *watchDiagFixture {
	t.Helper()
	fixture := &watchDiagFixture{}
	fixture.Observer = watchdiag.NewObserver(watchdiag.Config{
		Enabled:       true,
		QueueCapacity: capacity,
		Sink:          func(f watchdiag.Finding) { fixture.findings = append(fixture.findings, f) },
	})
	store.diagnostics = fixture
	t.Cleanup(fixture.Close)
	return fixture
}

func (f *watchDiagFixture) Enabled() bool {
	return true
}

func (f *watchDiagFixture) SubmitTask(task watchdiag.Task) bool {
	if f.Observer.SubmitTask(task) {
		f.enqueued.Add(1)
		return true
	}
	f.dropped.Add(1)
	return false
}
