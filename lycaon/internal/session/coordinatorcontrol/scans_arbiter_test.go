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
	db   interface{ BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) }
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
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: func(_ context.Context, id string) (*api.Session, error) {
					return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
				},
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				WorkerCycleIdle:      func(context.Context, *api.Session, string) (bool, error) { return true, nil },
				QueueInform: func(_ context.Context, _ string, inform anchor.ID, _ anchor.Envelope) {
					if inform == anchor.ScanFinished {
						wakeCount++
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
		Runtime: rt,
		Arbiter: arb,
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

	// 2. Retry after DB recovers delivers exactly once; duplicate callback is denied.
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

	// 3. Restart between admission and acknowledgment settles from durable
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

	scans.DurableAdmissionReceipt = func(_ context.Context, sessionID, scanID string) (string, bool, error) {
		if sessionID == "coord-scan" && scanID == "scan-restart" {
			return "scan_wait:scan-restart", true, nil
		}
		return "", false, nil
	}
	sleep()
	testutil.FailErr(t, "restart recovery scan finished", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-restart", Status: api.CodeScanStatusComplete}))
	if wakeCount != 1 {
		t.Fatalf("wakeCount after durable-admission restart recovery = %d, want 1 (no duplicate)", wakeCount)
	}
	var state, receipt string
	testutil.FailErr(t, "query settled scan row", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE arbitration_id = ?`, res.ArbitrationID).Scan(&state, &receipt))
	if state != string(questionledgers.PresentationPresented) || receipt != "scan_wait:scan-restart" {
		t.Fatalf("settled scan row = (%q, %q), want (presented, scan_wait:scan-restart)", state, receipt)
	}
}
