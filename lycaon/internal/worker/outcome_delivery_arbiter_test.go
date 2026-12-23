package worker

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingTxDB struct {
	fail atomic.Bool
	real questionledgers.PresentationTxDB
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
	claims     []*kick.PresentationClaim
	onDeliver  func(parentID, jobID string, env anchor.Envelope)
}

func (c *countingTerminalEvents) Terminal(context.Context, string, string) {}

func (c *countingTerminalEvents) AfterTerminal(_ context.Context, parentID, jobID string, env anchor.Envelope) {
	c.mu.Lock()
	c.deliveries = append(c.deliveries, parentID+":"+jobID)
	c.claims = append(c.claims, env.PresentationClaim)
	cb := c.onDeliver
	c.mu.Unlock()
	if cb != nil {
		cb(parentID, jobID, env)
	}
}

func (c *countingTerminalEvents) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.deliveries)
}

type recordingLegWakes struct {
	legIDs []string
	envs   []anchor.Envelope
}

func (r *recordingLegWakes) NudgeLegFinished(_ context.Context, _, legID string, env anchor.Envelope) *actionoutcome.Ticket {
	r.legIDs = append(r.legIDs, legID)
	r.envs = append(r.envs, env)
	return nil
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

func settleClaimInTest(t *testing.T, ctx context.Context, db questionledgers.PresentationTxDB, claim *kick.PresentationClaim, receipt string) {
	t.Helper()
	if claim == nil {
		t.Fatal("expected non-nil PresentationClaim carried on envelope")
	}
	tx, err := db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin settle claim tx", err)
	owner := questionledgers.PresentationOwner{
		Kind:       questionledgers.ClaimantKind(claim.ClaimantKind),
		ID:         claim.ClaimantID,
		Generation: claim.ClaimGeneration,
	}
	testutil.FailErr(t, "MarkPresentedWithOccurrenceTx", questionledgers.MarkPresentedWithOccurrenceTx(ctx, tx, claim.ArbitrationID, claim.OccurrenceKey, owner, receipt))
	testutil.FailErr(t, "commit settle claim tx", tx.Commit())
}

func TestOutcomeBridgePresentationArbiterFailsClosedConcurrentAndRecovers(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "outcome-arbiter.db")
	testdbseed.InsertSession(t, database, "coord-1", testdbseed.DefaultProjectID)

	// 1. Transaction failure fails closed (0 destination deliveries, error returned
	// to preserve wake for retry); subsequent retry carries the claim and only
	// actual admission transitions the row to presented.
	t.Run("tx_failure_fails_closed_then_retries_once", func(t *testing.T) {
		faultDB := &failingTxDB{real: database}
		faultDB.fail.Store(true)
		term := &countingTerminalEvents{
			onDeliver: func(_, _ string, env anchor.Envelope) {
				settleClaimInTest(t, ctx, database, env.PresentationClaim, "msg-tx-fail-admitted")
			},
		}
		bridge := &SessionOutcomeBridge{
			Workers:       term,
			Results:       &stubArbiterResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}},
			State:         stubAlwaysNudge{},
			Closure:       stubNoopClosure{},
			Presentations: questionledgers.NewTaskPresenter(faultDB, nil),
		}
		err := bridge.OnWorkerComplete(ctx, "job-tx-fail", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
		if err == nil {
			t.Fatal("expected error when presentation arbitration tx fails")
		}
		if term.count() != 0 {
			t.Fatalf("deliveries after tx failure = %d, want 0 (fail closed)", term.count())
		}

		faultDB.fail.Store(false)
		testutil.FailErr(t, "retry after tx recovery", bridge.OnWorkerComplete(ctx, "job-tx-fail", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		if term.count() != 1 {
			t.Fatalf("deliveries after retry = %d, want 1", term.count())
		}
		// Duplicate callback after actual admission must NOT deliver again.
		testutil.FailErr(t, "duplicate callback", bridge.OnWorkerComplete(ctx, "job-tx-fail", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		if term.count() != 1 {
			t.Fatalf("deliveries after duplicate = %d, want 1", term.count())
		}
	})

	// 2. Refusal (dispatch without actual admission) NEVER consumes the claim.
	t.Run("refusal_does_not_consume_claim_and_mismatched_occurrence_rejected", func(t *testing.T) {
		term := &countingTerminalEvents{} // does NOT admit
		bridge := &SessionOutcomeBridge{
			Workers:       term,
			Results:       &stubArbiterResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}},
			State:         stubAlwaysNudge{},
			Closure:       stubNoopClosure{},
			Presentations: questionledgers.NewTaskPresenter(database, nil),
		}
		testutil.FailErr(t, "dispatch refused", bridge.OnWorkerComplete(ctx, "job-refused", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		if term.count() != 1 || term.claims[0] == nil {
			t.Fatalf("expected 1 dispatch carrying claim, got count=%d", term.count())
		}
		var state string
		testutil.FailErr(t, "query state after refusal", database.QueryRowContext(ctx,
			`SELECT state FROM presentation_arbitrations WHERE arbitration_id = ?`, term.claims[0].ArbitrationID).Scan(&state))
		if state != "reserved" {
			t.Fatalf("state after refused/unadmitted dispatch = %q, want reserved", state)
		}

		// A receipt claiming a different occurrence cannot settle this arbitration.
		tx, err := database.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin mismatch tx", err)
		owner := questionledgers.PresentationOwner{
			Kind:       questionledgers.ClaimantKind(term.claims[0].ClaimantKind),
			ID:         term.claims[0].ClaimantID,
			Generation: term.claims[0].ClaimGeneration,
		}
		err = questionledgers.MarkPresentedWithOccurrenceTx(ctx, tx, term.claims[0].ArbitrationID, "task:worker_terminal:other-job", owner, "msg-wrong-occ")
		_ = tx.Rollback()
		if !errors.Is(err, questionledgers.ErrPresentationOccurrenceMismatch) {
			t.Fatalf("wrong-occurrence ack err = %v, want ErrPresentationOccurrenceMismatch", err)
		}
	})

	// 3. Distinct job and leg IDs: leg reservation carries worker_leg:<jobID>
	// even when kick subject is task.LegID, distinct from worker_terminal:<jobID>.
	t.Run("distinct_job_and_leg_ids_carry_typed_occurrence", func(t *testing.T) {
		legs := &recordingLegWakes{}
		bridge := &SessionOutcomeBridge{
			Workers: &countingTerminalEvents{},
			Loop:    legs,
			Results: &stubArbiterResults{task: workeroutcomes.SummaryInput{
				ParentSessionID: "coord-1",
				ProjectID:       testdbseed.DefaultProjectID,
				LegID:           "leg-distinct-A",
			}},
			State:         stubAlwaysNudge{},
			Closure:       stubNoopClosure{},
			Presentations: questionledgers.NewTaskPresenter(database, nil),
		}
		testutil.FailErr(t, "leg complete", bridge.OnWorkerComplete(ctx, "job-distinct-42", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		if len(legs.envs) != 1 || legs.envs[0].PresentationClaim == nil {
			t.Fatalf("expected leg wake with PresentationClaim, got %+v", legs.envs)
		}
		c := legs.envs[0].PresentationClaim
		if legs.legIDs[0] != "leg-distinct-A" || c.OccurrenceKey != "task:worker_leg:job-distinct-42" || c.ClaimantID != "worker_leg_outcome:job-distinct-42" {
			t.Fatalf("leg wake = (legID=%q, claim=%+v), want leg-distinct-A + task:worker_leg:job-distinct-42", legs.legIDs[0], c)
		}
	})

	// 4. Concurrent live callbacks for the same worker occurrence deliver once.
	t.Run("concurrent_callbacks_deliver_once", func(t *testing.T) {
		var bridge *SessionOutcomeBridge
		var nestedErr error
		term := &countingTerminalEvents{}
		term.onDeliver = func(_, _ string, env anchor.Envelope) {
			if term.count() == 1 {
				nestedErr = bridge.OnWorkerComplete(ctx, "job-concurrent", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
			}
			settleClaimInTest(t, ctx, database, env.PresentationClaim, "msg-concurrent")
		}
		bridge = &SessionOutcomeBridge{
			Workers:       term,
			Results:       &stubArbiterResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}},
			State:         stubAlwaysNudge{},
			Closure:       stubNoopClosure{},
			Presentations: questionledgers.NewTaskPresenter(database, nil),
		}
		testutil.FailErr(t, "primary callback", bridge.OnWorkerComplete(ctx, "job-concurrent", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		testutil.FailErr(t, "nested concurrent callback", nestedErr)
		if term.count() != 1 {
			t.Fatalf("concurrent callback deliveries = %d, want 1", term.count())
		}
	})

	// 5. Restart between admission and acknowledgment: durable admission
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

		term := &countingTerminalEvents{}
		bridge := &SessionOutcomeBridge{
			Workers: term,
			Results: &stubArbiterResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}},
			State:   stubAlwaysNudge{},
			Closure: stubNoopClosure{},
			Presentations: questionledgers.NewTaskPresenter(database, func(context.Context, string, questionledgers.OccurrenceIdentity) (string, bool, error) {
				return "msg-durable-crash", true, nil
			}),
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
		if state != "presented" || receipt != "msg-durable-crash" {
			t.Fatalf("settled row = (%q, %q), want (presented, msg-durable-crash)", state, receipt)
		}
	})

	// 6. Crash after reservation, BEFORE admission: the admission lookup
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

		term := &countingTerminalEvents{
			onDeliver: func(_, _ string, env anchor.Envelope) {
				settleClaimInTest(t, ctx, database, env.PresentationClaim, "msg-pre-admit-recovered")
			},
		}
		bridge := &SessionOutcomeBridge{
			Workers: term,
			Results: &stubArbiterResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-1", ProjectID: testdbseed.DefaultProjectID}},
			State:   stubAlwaysNudge{},
			Closure: stubNoopClosure{},
			Presentations: questionledgers.NewTaskPresenter(database, func(context.Context, string, questionledgers.OccurrenceIdentity) (string, bool, error) {
				return "", false, nil
			}),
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
