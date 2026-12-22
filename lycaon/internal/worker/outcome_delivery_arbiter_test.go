package worker

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingTxDB struct {
	fail atomic.Bool
	real PresentationTxDB
}

func (f *failingTxDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if f.fail.Load() {
		return nil, errors.New("injected begin tx failure")
	}
	return f.real.BeginTx(ctx, opts)
}

type countingTerminalEvents struct {
	mu         sync.Mutex
	deliveries []string
	onDeliver  func(parentID, jobID string)
}

func (c *countingTerminalEvents) Terminal(context.Context, string, string) {}

func (c *countingTerminalEvents) AfterTerminal(_ context.Context, parentID, jobID string, _ anchor.Envelope) {
	c.mu.Lock()
	c.deliveries = append(c.deliveries, parentID+":"+jobID)
	cb := c.onDeliver
	c.mu.Unlock()
	if cb != nil {
		cb(parentID, jobID)
	}
}

func (c *countingTerminalEvents) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.deliveries)
}

type stubArbiterResults struct {
	task workeroutcomes.SummaryInput
}

func (s *stubArbiterResults) TaskByID(string) (workeroutcomes.SummaryInput, bool) {
	return s.task, true
}
func (s *stubArbiterResults) ProjectResult(context.Context, workeroutcomes.SummaryInput, api.WorkerResult) (string, error) {
	return string(api.WorkerSummaryStatusComplete), nil
}
func (s *stubArbiterResults) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}
func (s *stubArbiterResults) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}
func (s *stubArbiterResults) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}

type stubAlwaysNudge struct{}

func (stubAlwaysNudge) ShouldNudge(context.Context, string, string, string) bool { return true }

type stubNoopClosure struct{}

func (stubNoopClosure) Arm(context.Context, string, string) {}

func TestOutcomeBridgePresentationArbiterFailsClosedConcurrentAndRecovers(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "outcome-arbiter.db")
	testdbseed.InsertSession(t, database, "coord-1", testdbseed.DefaultProjectID)

	// 1. Transaction failure fails closed (0 destination deliveries, error returned
	// to preserve wake for retry); subsequent retry delivers once and commits presented.
	t.Run("tx_failure_fails_closed_then_retries_once", func(t *testing.T) {
		faultDB := &failingTxDB{real: database}
		faultDB.fail.Store(true)
		term := &countingTerminalEvents{}
		bridge := &SessionOutcomeBridge{
			Workers: term,
			Results: &stubArbiterResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}},
			State:   stubAlwaysNudge{},
			Closure: stubNoopClosure{},
			Arbiter: faultDB,
		}
		err := bridge.OnWorkerComplete(ctx, "job-tx-fail", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
		if err == nil {
			t.Fatal("expected error when arbitration BeginTx fails")
		}
		if term.count() != 0 {
			t.Fatalf("deliveries on failed tx = %d, want 0", term.count())
		}

		faultDB.fail.Store(false)
		testutil.FailErr(t, "retry after tx recovery", bridge.OnWorkerComplete(ctx, "job-tx-fail", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		if term.count() != 1 {
			t.Fatalf("deliveries after retry = %d, want 1", term.count())
		}

		var state, receipt string
		testutil.FailErr(t, "read arbiter state", database.QueryRowContext(ctx, `
			SELECT state, receipt_id FROM presentation_arbitrations
			WHERE destination_session_id = 'coord-1' AND occurrence_key = 'task:worker_terminal:job-tx-fail'`,
		).Scan(&state, &receipt))
		if state != "presented" || receipt != "worker_outcome:job-tx-fail" {
			t.Fatalf("arbiter row = (%q, %q), want (presented, worker_outcome:job-tx-fail)", state, receipt)
		}
	})

	// 2. Concurrent callbacks while first delivery is live: second callback is
	// denied and destination receives exactly 1 delivery.
	t.Run("concurrent_callbacks_deliver_once", func(t *testing.T) {
		term := &countingTerminalEvents{}
		bridge := &SessionOutcomeBridge{
			Workers: term,
			Results: &stubArbiterResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}},
			State:   stubAlwaysNudge{},
			Closure: stubNoopClosure{},
			Arbiter: database,
		}
		var nestedErr error
		var once sync.Once
		term.onDeliver = func(_, _ string) {
			once.Do(func() {
				// Simulate a concurrent/re-entrant callback while the first
				// reservation is live and not yet acknowledged.
				nestedErr = bridge.OnWorkerComplete(ctx, "job-concurrent", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
			})
		}
		testutil.FailErr(t, "primary callback", bridge.OnWorkerComplete(ctx, "job-concurrent", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		testutil.FailErr(t, "concurrent callback", nestedErr)
		if term.count() != 1 {
			t.Fatalf("destination deliveries under concurrent callback = %d, want 1", term.count())
		}
	})

	// 3. Restart between admission and acknowledgment: durable admission
	// evidence settles the reservation to presented with 0 duplicate deliveries.
	t.Run("restart_between_admission_and_ack_recovers_from_durable_evidence", func(t *testing.T) {
		tx, err := database.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin reserve tx", err)
		res, err := questionledgers.ArbitratePresentation(
			ctx, tx,
			questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "worker_terminal:job-crash"},
			"coord-1",
			questionledgers.Claimant{
				Kind:      questionledgers.ClaimantAmbient,
				ID:        "worker_outcome:job-crash",
				ReceiptID: "worker_outcome:job-crash",
			},
		)
		testutil.FailErr(t, "reserve before crash", err)
		if !res.Granted {
			t.Fatalf("expected initial reservation granted: %+v", res)
		}
		testutil.FailErr(t, "commit reserve before crash", tx.Commit())

		// Simulate restart: reservation is still 'reserved', durable admission
		// evidence confirms delivery with the same receipt.
		term := &countingTerminalEvents{}
		bridge := &SessionOutcomeBridge{
			Workers: term,
			Results: &stubArbiterResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}},
			State:   stubAlwaysNudge{},
			Closure: stubNoopClosure{},
			Arbiter: database,
			DurableAdmissionReceipt: func(context.Context, string, string, bool) (string, bool, error) {
				return "worker_outcome:job-crash", true, nil
			},
		}
		testutil.FailErr(t, "recover after crash", bridge.OnWorkerComplete(ctx, "job-crash", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		if term.count() != 0 {
			t.Fatalf("duplicate deliveries after durable admission recovery = %d, want 0", term.count())
		}
		var state, receipt string
		testutil.FailErr(t, "read settled state", database.QueryRowContext(ctx, `
			SELECT state, receipt_id FROM presentation_arbitrations
			WHERE destination_session_id = 'coord-1' AND occurrence_key = 'task:worker_terminal:job-crash'`,
		).Scan(&state, &receipt))
		if state != "presented" || receipt != "worker_outcome:job-crash" {
			t.Fatalf("settled row = (%q, %q), want (presented, worker_outcome:job-crash)", state, receipt)
		}
	})

	// 4. Crash after reservation, BEFORE admission: DurableAdmissionReceipt
	// returns admitted=false, so a restarted bridge recovers with a bumped
	// claim_generation, fences the dead pre-crash owner, and delivers once.
	t.Run("restart_between_reservation_and_admission_recovers_with_fenced_generation", func(t *testing.T) {
		tx, err := database.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin reserve tx", err)
		res, err := questionledgers.ArbitratePresentation(
			ctx, tx,
			questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "worker_terminal:job-crash-pre-admit"},
			"coord-1",
			questionledgers.Claimant{
				Kind:      questionledgers.ClaimantAmbient,
				ID:        "worker_outcome:job-crash-pre-admit",
				ReceiptID: "worker_outcome:job-crash-pre-admit",
			},
		)
		testutil.FailErr(t, "reserve before crash", err)
		if !res.Granted || res.ClaimGeneration != 1 {
			t.Fatalf("expected gen=1 reservation: %+v", res)
		}
		testutil.FailErr(t, "commit reserve before crash", tx.Commit())

		term := &countingTerminalEvents{}
		bridge := &SessionOutcomeBridge{
			Workers: term,
			Results: &stubArbiterResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}},
			State:   stubAlwaysNudge{},
			Closure: stubNoopClosure{},
			Arbiter: database,
			DurableAdmissionReceipt: func(context.Context, string, string, bool) (string, bool, error) {
				return "", false, nil
			},
		}
		testutil.FailErr(t, "recover unadmitted reservation", bridge.OnWorkerComplete(ctx, "job-crash-pre-admit", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		if term.count() != 1 {
			t.Fatalf("deliveries after pre-admission crash recovery = %d, want 1", term.count())
		}
		var state string
		var gen int64
		testutil.FailErr(t, "read recovered row", database.QueryRowContext(ctx, `
			SELECT state, claim_generation FROM presentation_arbitrations
			WHERE arbitration_id = ?`, res.ArbitrationID).Scan(&state, &gen))
		if state != "presented" || gen != 2 {
			t.Fatalf("recovered row = (state=%q, gen=%d), want (presented, 2)", state, gen)
		}
	})
}
