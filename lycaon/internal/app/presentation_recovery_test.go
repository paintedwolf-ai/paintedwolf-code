package app

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

type appTestWorkerResults struct {
	task workeroutcomes.SummaryInput
}

func (r *appTestWorkerResults) TaskByID(string) (workeroutcomes.SummaryInput, bool) {
	return r.task, true
}
func (r *appTestWorkerResults) ProjectResult(context.Context, workeroutcomes.SummaryInput, api.WorkerResult) (string, error) {
	return string(api.WorkerSummaryStatusComplete), nil
}
func (r *appTestWorkerResults) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}
func (r *appTestWorkerResults) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}
func (r *appTestWorkerResults) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}

type appTestWorkerEvents struct{ count int }

func (e *appTestWorkerEvents) Terminal(context.Context, string, string) {}
func (e *appTestWorkerEvents) AfterTerminal(context.Context, string, string, anchor.Envelope) {
	e.count++
}

type appTestWakeState struct{}

func (appTestWakeState) ShouldNudge(context.Context, string, string, string) bool { return true }

type appTestClosure struct{}

func (appTestClosure) Arm(context.Context, string, string) {}

func TestProductionPresentationRecoveryCrashWindowsAndKickSettlement(t *testing.T) {
	setupanchor.Install()
	ctx := t.Context()
	database := testdbfixture.Open(t, "app-presentation-recovery.db")
	testdbseed.InsertSession(t, database, "coord-app", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, "child-app", "coord-app")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := database.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, workspace_key, created_at)
		VALUES
			('job-admitted', ?, 'coord-app', 'child-app', 'implementer', 'complete', 'p', 'b', 'ws-1', ?),
			('job-unadmitted', ?, 'coord-app', 'child-app', 'implementer', 'complete', 'p', 'b', 'ws-2', ?)`,
		testdbseed.DefaultProjectID, now, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed worker_jobs", err)

	// 1. Crash after admission before ack: worker_outcome_deliveries has a real
	// durable row while presentation_arbitrations is still 'reserved'. The
	// production durableWorkerAdmissionLookup reconciles it with 0 duplicate wakes.
	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin reserve admitted", err)
	resAdmitted, err := questionledgers.ArbitratePresentation(
		ctx, tx,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "worker_terminal:job-admitted"},
		"coord-app",
		questionledgers.Claimant{Kind: questionledgers.ClaimantAmbient, ID: "worker_outcome:job-admitted", ReceiptID: "worker_outcome:job-admitted"},
	)
	testutil.FailErr(t, "reserve admitted job", err)
	testutil.FailErr(t, "commit reserve admitted", tx.Commit())

	_, err = database.ExecContext(ctx, `INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at) VALUES ('job-admitted', ?)`, now)
	testutil.FailErr(t, "seed durable worker_outcome_deliveries", err)

	events := &appTestWorkerEvents{}
	bridge := &worker.SessionOutcomeBridge{
		Workers:                 events,
		Results:                 &appTestWorkerResults{task: workeroutcomes.SummaryInput{ParentSessionID: "coord-app", ProjectID: testdbseed.DefaultProjectID}},
		State:                   appTestWakeState{},
		Closure:                 appTestClosure{},
		Arbiter:                 database,
		DurableAdmissionReceipt: durableWorkerAdmissionLookup(database),
	}
	testutil.FailErr(t, "reconcile admitted worker", bridge.OnWorkerComplete(ctx, "job-admitted", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
	if events.count != 0 {
		t.Fatalf("duplicate deliveries for durably admitted worker = %d, want 0", events.count)
	}
	var state string
	testutil.FailErr(t, "read reconciled worker row", database.QueryRowContext(ctx,
		`SELECT state FROM presentation_arbitrations WHERE arbitration_id = ?`, resAdmitted.ArbitrationID).Scan(&state))
	if state != "presented" {
		t.Fatalf("reconciled worker state = %q, want presented", state)
	}

	// 2. Crash after reservation before admission: no durable admission row
	// exists, so durableWorkerAdmissionLookup returns admitted=false and the
	// restarted bridge recovers with bumped generation and delivers once.
	tx2, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin reserve unadmitted", err)
	resUnadmitted, err := questionledgers.ArbitratePresentation(
		ctx, tx2,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "worker_terminal:job-unadmitted"},
		"coord-app",
		questionledgers.Claimant{Kind: questionledgers.ClaimantAmbient, ID: "worker_outcome:job-unadmitted", ReceiptID: "worker_outcome:job-unadmitted"},
	)
	testutil.FailErr(t, "reserve unadmitted job", err)
	testutil.FailErr(t, "commit reserve unadmitted", tx2.Commit())

	testutil.FailErr(t, "recover unadmitted worker", bridge.OnWorkerComplete(ctx, "job-unadmitted", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
	if events.count != 1 {
		t.Fatalf("deliveries for unadmitted crash recovery = %d, want 1", events.count)
	}
	var gen int64
	testutil.FailErr(t, "read recovered worker row", database.QueryRowContext(ctx,
		`SELECT state, claim_generation FROM presentation_arbitrations WHERE arbitration_id = ?`, resUnadmitted.ArbitrationID).Scan(&state, &gen))
	if state != "presented" || gen != 2 {
		t.Fatalf("recovered worker row = (%q, gen=%d), want (presented, gen=2)", state, gen)
	}

	// 3. Kick admission observer settles scan_done reservation using the real
	// committed transcript message ID, and Scans with durableScanAdmissionLookup
	// reconciles without duplicate wakes.
	tx3, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin scan reserve", err)
	resScan, err := questionledgers.ArbitratePresentation(
		ctx, tx3,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "scan_done:scan-kick-1"},
		"coord-app",
		questionledgers.Claimant{Kind: questionledgers.ClaimantAmbient, ID: "scan_wait:scan-kick-1", ReceiptID: "scan_wait:scan-kick-1"},
	)
	testutil.FailErr(t, "reserve scan", err)
	testutil.FailErr(t, "commit scan reserve", tx3.Commit())

	watchStore := watch.NewStore(database, nil)
	settleAdmittedKickPresentation(ctx, database, watchStore, "coord-app", anchor.ScanFinished.String(), "scan-kick-1", "msg-kick-receipt-1")

	var scanReceipt string
	testutil.FailErr(t, "read settled scan kick row", database.QueryRowContext(ctx,
		`SELECT state, receipt_id FROM presentation_arbitrations WHERE arbitration_id = ?`, resScan.ArbitrationID).Scan(&state, &scanReceipt))
	if state != "presented" || scanReceipt != "msg-kick-receipt-1" {
		t.Fatalf("settled scan kick row = (%q, %q), want (presented, msg-kick-receipt-1)", state, scanReceipt)
	}

	// Subsequent scan callback sees presented and emits 0 duplicate wakes.
	var scanWakes int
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
						scanWakes++
					}
				},
			}
		},
	})
	rt.CoordinatorLoop().Waits.EnterSleep(ctx, "coord-app", time.Now().UTC().Add(time.Minute), "wait scan", []loopwake.WaitTrigger{loopwake.WaitTriggerScanDone}, nil, loopwake.SleepMoverHost)
	scans := &coordinatorcontrol.Scans{
		Runtime:                 rt,
		Arbiter:                 database,
		DurableAdmissionReceipt: durableScanAdmissionLookup(database),
		Wait: coordinatorcontrol.ScanWaitState{
			Requested: func(context.Context, string, string) bool { return true },
		},
	}
	testutil.FailErr(t, "duplicate scan callback", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-kick-1", Status: api.CodeScanStatusComplete}))
	if scanWakes != 0 {
		t.Fatalf("duplicate scan wakes after kick admission = %d, want 0", scanWakes)
	}
}
