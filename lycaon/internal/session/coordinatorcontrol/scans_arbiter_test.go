package coordinatorcontrol

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingScanArbiter struct {
	fail atomic.Bool
	db   interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}
}

func (f *failingScanArbiter) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if f.fail.Load() {
		return nil, errors.New("injected scan arbiter begin failure")
	}
	return f.db.BeginTx(ctx, opts)
}

func TestScansFinishedArbiterFailsClosedAndRecoversDurableAdmission(t *testing.T) {
	setupanchor.Install()
	ctx := t.Context()
	database := testdbfixture.Open(t, "scans-arbiter.db")
	testdbseed.InsertSession(t, database, "coord-scan", testdbseed.DefaultProjectID)

	var wakeCount int
	var admitOnInform atomic.Bool
	admitOnInform.Store(true)
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: func(_ context.Context, id string) (*api.Session, error) {
					return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
				},
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				WorkerCycleIdle:      func(context.Context, *api.Session, string) (bool, error) { return true, nil },
				QueueInform: func(_ context.Context, _ string, inform anchor.ID, env anchor.Envelope) {
					if inform == anchor.ScanFinished {
						wakeCount++
						if admitOnInform.Load() && env.PresentationClaim != nil {
							c := env.PresentationClaim
							tx, err := database.BeginTx(ctx, nil)
							testutil.FailErr(t, "begin scan admit tx", err)
							owner := questionledgers.PresentationOwner{
								Kind:       questionledgers.ClaimantKind(c.ClaimantKind),
								ID:         c.ClaimantID,
								Generation: c.ClaimGeneration,
							}
							testutil.FailErr(t, "mark scan presented", questionledgers.MarkPresentedWithOccurrenceTx(ctx, tx, c.ArbitrationID, c.OccurrenceKey, owner, "msg-scan-"+env.ScanID))
							testutil.FailErr(t, "commit scan admit tx", tx.Commit())
						}
					}
				},
				RunWaitResume: func(_ context.Context, _ string, _ loopwake.WaitDelivery) (*promptresult.Result, error) {
					wakeCount++
					return nil, nil
				},
			}
		},
	})
	loop := rt.CoordinatorLoop()
	sleep := func() {
		loop.Waits.EnterSleep(
			ctx,
			"coord-scan",
			time.Now().UTC().Add(5*time.Minute),
			"waiting for scan",
			[]loopwake.WaitTrigger{loopwake.WaitTriggerScanDone},
			nil,
			loopwake.SleepMoverHost,
		)
	}
	sleep()

	arb := &failingScanArbiter{db: database}
	arb.fail.Store(true)
	scans := &Scans{
		Runtime:       rt,
		Presentations: questionledgers.NewTaskPresenter(arb, nil),
		Wait: ScanWaitState{
			Requested: func(_ context.Context, sessionID, _ string) bool {
				return sessionID == "coord-scan"
			},
		},
	}

	// 1. Transaction failure fails CLOSED: returns error, zero destination wakes.
	if err := scans.FinishedErr(ctx, api.CodeScan{ID: "scan-tx-fail", Status: api.CodeScanStatusComplete}); err == nil {
		t.Fatal("expected error when scan arbiter BeginTx fails")
	}
	if wakeCount != 0 {
		t.Fatalf("wakeCount after BeginTx failure = %d, want 0", wakeCount)
	}

	// 2. Retry after DB recovers delivers once; duplicate callback after admission is denied.
	arb.fail.Store(false)
	testutil.FailErr(t, "retry scan finished", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-tx-fail", Status: api.CodeScanStatusComplete}))
	if wakeCount != 1 {
		t.Fatalf("wakeCount after retry = %d, want 1", wakeCount)
	}
	sleep()
	testutil.FailErr(t, "duplicate scan finished", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-tx-fail", Status: api.CodeScanStatusComplete}))
	if wakeCount != 1 {
		t.Fatalf("wakeCount after duplicate = %d, want 1", wakeCount)
	}

	// 3. Refusal (dispatch without admission) does NOT consume the claim.
	admitOnInform.Store(false)
	sleep()
	testutil.FailErr(t, "refused scan dispatch", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-refused", Status: api.CodeScanStatusComplete}))
	var refusedState string
	testutil.FailErr(t, "query refused scan state", database.QueryRowContext(ctx, `
		SELECT state FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-scan' AND occurrence_key = 'task:scan_done:scan-refused'`).Scan(&refusedState))
	if refusedState != "reserved" {
		t.Fatalf("state after refused scan dispatch = %q, want reserved", refusedState)
	}
	admitOnInform.Store(true)

	// 4. Restart between admission and acknowledgment settles from durable
	// admission evidence without issuing a second wake.
	occ := questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "scan_done:scan-restart"}
	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin restart reserve", err)
	res, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-scan", questionledgers.Claimant{
		Kind:      questionledgers.ClaimantAmbient,
		ID:        "scan_wait:scan-restart",
		ReceiptID: "scan_wait:scan-restart",
	})
	testutil.FailErr(t, "reserve restart scan", err)
	if !res.Granted {
		t.Fatalf("restart reserve not granted: %+v", res)
	}
	testutil.FailErr(t, "commit restart reserve", tx.Commit())

	scans.Presentations = questionledgers.NewTaskPresenter(arb, func(_ context.Context, sessionID string, occ questionledgers.OccurrenceIdentity) (string, bool, error) {
		if sessionID == "coord-scan" && occ.TaskID == "scan_done:scan-restart" {
			return "msg-scan-restart", true, nil
		}
		return "", false, nil
	})
	beforeRestartWakes := wakeCount
	sleep()
	testutil.FailErr(t, "restart recovery scan finished", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-restart", Status: api.CodeScanStatusComplete}))
	if wakeCount != beforeRestartWakes {
		t.Fatalf("wakeCount after durable-admission restart recovery = %d, want %d (no duplicate)", wakeCount, beforeRestartWakes)
	}
	var state, receipt string
	testutil.FailErr(t, "query settled scan row", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE arbitration_id = ?`, res.ArbitrationID).Scan(&state, &receipt))
	if state != string(questionledgers.PresentationPresented) || receipt != "msg-scan-restart" {
		t.Fatalf("settled scan row = (%q, %q), want (presented, msg-scan-restart)", state, receipt)
	}

	// 5. Crash after reservation, BEFORE admission: the admission lookup
	// returns admitted=false, so a restarted Scans recovers with bumped
	// claim_generation and delivers once.
	occPre := questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "scan_done:scan-pre-admit"}
	txPre, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin pre-admit reserve", err)
	resPre, err := questionledgers.ArbitratePresentation(ctx, txPre, occPre, "coord-scan", questionledgers.Claimant{
		Kind:      questionledgers.ClaimantAmbient,
		ID:        "scan_wait:scan-pre-admit",
		ReceiptID: "scan_wait:scan-pre-admit",
	})
	testutil.FailErr(t, "reserve pre-admit scan", err)
	testutil.FailErr(t, "commit pre-admit reserve", txPre.Commit())

	restartedScans := &Scans{
		Runtime:       rt,
		Presentations: questionledgers.NewTaskPresenter(arb, nil),
		Wait:          scans.Wait,
	}
	beforePreWakes := wakeCount
	sleep()
	testutil.FailErr(t, "recover unadmitted scan", restartedScans.FinishedErr(ctx, api.CodeScan{ID: "scan-pre-admit", Status: api.CodeScanStatusComplete}))
	if wakeCount != beforePreWakes+1 {
		t.Fatalf("wakeCount after pre-admission crash recovery = %d, want %d", wakeCount, beforePreWakes+1)
	}
	var preState string
	var preGen int64
	testutil.FailErr(t, "query recovered pre-admit scan row", database.QueryRowContext(ctx, `
		SELECT state, claim_generation FROM presentation_arbitrations
		WHERE arbitration_id = ?`, resPre.ArbitrationID).Scan(&preState, &preGen))
	if preState != string(questionledgers.PresentationPresented) || preGen != 2 {
		t.Fatalf("recovered pre-admit scan row = (%q, gen=%d), want (presented, gen=2)", preState, preGen)
	}

	// 6. Storage failure on Scans.Finished enqueues pending retry; RetryPending
	// delivers once after storage recovers and clears the pending queue.
	arb.fail.Store(true)
	sleep()
	beforeRetryWakes := wakeCount
	restartedScans.Finished(ctx, api.CodeScan{ID: "scan-retry-queue", Status: api.CodeScanStatusComplete})
	if restartedScans.PendingRetryCount() != 1 || wakeCount != beforeRetryWakes {
		t.Fatalf("after failed Finished: pending=%d wakeCount=%d, want 1 and %d", restartedScans.PendingRetryCount(), wakeCount, beforeRetryWakes)
	}
	arb.fail.Store(false)
	testutil.FailErr(t, "RetryPending after storage recovery", restartedScans.RetryPending(ctx))
	if restartedScans.PendingRetryCount() != 0 || wakeCount != beforeRetryWakes+1 {
		t.Fatalf("after RetryPending: pending=%d wakeCount=%d, want 0 and %d", restartedScans.PendingRetryCount(), wakeCount, beforeRetryWakes+1)
	}
}
