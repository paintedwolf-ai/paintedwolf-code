package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingTranscript struct {
	messages []api.Message
}

func (r *recordingTranscript) Append(_ context.Context, _ string, msgs ...api.Message) error {
	r.messages = append(r.messages, msgs...)
	return nil
}

func newRealGuidanceAdmissionOwner(t *testing.T, database *db.Store) (*guidancedelivery.Service, *recordingTranscript) {
	t.Helper()
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	transcript := &recordingTranscript{}
	svc := guidancedelivery.New(nil, nil, transcript, nil, nil, nil)
	svc.Bind(kicks, anchor.NewBus(kicks))
	testutil.FailErr(t, "install anchor registry", svc.InstallAnchorRegistry())
	watchStore := watch.NewStore(database, nil)
	svc.SetKickAdmittedWithClaimObserver(func(ctx context.Context, sessionID, kickID, subject, receiptID string, claim kick.PresentationClaim) error {
		return settleAdmittedKickPresentation(ctx, database, watchStore, sessionID, kickID, subject, receiptID, claim)
	})
	return svc, transcript
}

func TestProductionPresentationRecoveryCrashWindowsAndKickSettlement(t *testing.T) {
	setupanchor.Install()
	ctx := t.Context()
	database := testdbfixture.Open(t, "app-presentation-recovery.db")
	testdbseed.InsertSession(t, database, "coord-app", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "coord-other", testdbseed.DefaultProjectID)

	guidanceSvc, transcript := newRealGuidanceAdmissionOwner(t, database)

	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: func(_ context.Context, id string) (*api.Session, error) {
					return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
				},
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				WorkerCycleIdle:      func(context.Context, *api.Session, string) (bool, error) { return true, nil },
				QueueInform: func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
					guidanceSvc.Emit(ctx, sessionID, inform, env)
				},
			}
		},
	})
	scans := &coordinatorcontrol.Scans{
		Runtime:                 rt,
		Arbiter:                 database,
		DurableAdmissionReceipt: durableScanAdmissionLookup(database),
		Wait: coordinatorcontrol.ScanWaitState{
			Requested: func(context.Context, string, string) bool { return true },
		},
	}

	// 1. Real admission through guidancedelivery.Service.DeliverPending:
	// Scans.FinishedErr reserves and emits with PresentationClaim; BEFORE
	// DeliverPending runs, presentation_arbitrations stays 'reserved' (dispatch
	// alone never consumes the claim). Once DeliverPending commits the transcript
	// message, SetKickAdmittedWithClaimObserver automatically settles
	// presentation_arbitrations and records presentation_admissions with msg.ID.
	rt.CoordinatorLoop().Waits.EnterSleep(ctx, "coord-app", time.Now().UTC().Add(time.Minute), "wait scan", []loopwake.WaitTrigger{loopwake.WaitTriggerScanDone}, nil, loopwake.SleepMoverHost)
	testutil.FailErr(t, "dispatch scan-real-1", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-real-1", Status: api.CodeScanStatusComplete}))

	var state, receipt string
	testutil.FailErr(t, "query pre-admission state", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-real-1'`).Scan(&state, &receipt))
	if state != "reserved" {
		t.Fatalf("state before DeliverPending = %q, want reserved", state)
	}

	testutil.FailErr(t, "DeliverPending real admission", guidanceSvc.DeliverPending(ctx, "coord-app"))
	if len(transcript.messages) != 1 || transcript.messages[0].ID == "" {
		t.Fatalf("expected 1 committed transcript message, got %+v", transcript.messages)
	}
	admittedMsgID := transcript.messages[0].ID
	testutil.FailErr(t, "query post-admission state", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-real-1'`).Scan(&state, &receipt))
	if state != "presented" || receipt != admittedMsgID {
		t.Fatalf("post-admission row = (%q, %q), want (presented, %q)", state, receipt, admittedMsgID)
	}

	// Cross-destination and cross-kind isolation: durable admission for
	// (coord-app, scan_done:scan-real-1) does NOT satisfy coord-other or a different kind.
	if _, ok, err := lookupDurableDestinationAdmission(ctx, database, "coord-other", "scan_done:scan-real-1"); err != nil || ok {
		t.Fatalf("cross-destination lookup = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := durableWorkerAdmissionLookup(database)(ctx, "coord-app", "scan-real-1", false); err != nil || ok {
		t.Fatalf("cross-kind lookup = (%v, %v), want (false, nil)", ok, err)
	}

	// 2. Crash Window B (admitted before crash, presentation_arbitrations still
	// 'reserved'): RecoverPendingPresentations scans durable reserved rows
	// independently of any fresh callback or SessionsSleepingOn and reconciles
	// without issuing another delivery.
	txB, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin window B setup", err)
	resB, err := questionledgers.ArbitratePresentation(ctx, txB,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "scan_done:scan-crash-after-admit"},
		"coord-app",
		questionledgers.Claimant{Kind: questionledgers.ClaimantAmbient, ID: "scan_wait:scan-crash-after-admit", ReceiptID: "scan_wait:scan-crash-after-admit"},
	)
	testutil.FailErr(t, "reserve window B", err)
	testutil.FailErr(t, "record durable admission window B", questionledgers.RecordDurableAdmissionTx(
		ctx, txB, "task:scan_done:scan-crash-after-admit", "coord-app",
		questionledgers.ClaimantAmbient, "scan_wait:scan-crash-after-admit", "msg-crash-window-b",
	))
	testutil.FailErr(t, "commit window B setup", txB.Commit())

	var redispatched []string
	testutil.FailErr(t, "RecoverPendingPresentations window B", RecoverPendingPresentations(ctx, database, func(_ context.Context, p questionledgers.PendingPresentation) error {
		redispatched = append(redispatched, p.OccurrenceKey)
		return nil
	}))
	if len(redispatched) != 0 {
		t.Fatalf("window B must reconcile without redispatch, got %v", redispatched)
	}
	testutil.FailErr(t, "query reconciled window B", database.QueryRowContext(ctx,
		`SELECT state, receipt_id FROM presentation_arbitrations WHERE arbitration_id = ?`, resB.ArbitrationID).Scan(&state, &receipt))
	if state != "presented" || receipt != "msg-crash-window-b" {
		t.Fatalf("window B row = (%q, %q), want (presented, msg-crash-window-b)", state, receipt)
	}

	// 3. Crash Window A (crashed after reservation, BEFORE admission):
	// RecoverPendingPresentations discovers the unadmitted reserved row
	// independently of any fresh callback and redispatches through the real
	// admission owner, bumping claim_generation and settling on DeliverPending.
	txA, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin window A setup", err)
	resA, err := questionledgers.ArbitratePresentation(ctx, txA,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "scan_done:scan-crash-pre-admit"},
		"coord-app",
		questionledgers.Claimant{Kind: questionledgers.ClaimantAmbient, ID: "scan_wait:scan-crash-pre-admit", ReceiptID: "scan_wait:scan-crash-pre-admit"},
	)
	testutil.FailErr(t, "reserve window A", err)
	testutil.FailErr(t, "commit window A setup", txA.Commit())

	beforeMsgCount := len(transcript.messages)
	testutil.FailErr(t, "RecoverPendingPresentations window A", RecoverPendingPresentations(ctx, database, func(ctx context.Context, p questionledgers.PendingPresentation) error {
		scanID := strings.TrimPrefix(p.OccurrenceKey, "task:scan_done:")
		rt.CoordinatorLoop().Waits.EnterSleep(ctx, p.DestinationSessionID, time.Now().UTC().Add(time.Minute), "recover scan", []loopwake.WaitTrigger{loopwake.WaitTriggerScanDone}, nil, loopwake.SleepMoverHost)
		if err := scans.FinishedErr(ctx, api.CodeScan{ID: scanID, Status: api.CodeScanStatusComplete}); err != nil {
			return err
		}
		return guidanceSvc.DeliverPending(ctx, p.DestinationSessionID)
	}))
	if len(transcript.messages) != beforeMsgCount+1 {
		t.Fatalf("transcript messages after window A recovery = %d, want %d", len(transcript.messages), beforeMsgCount+1)
	}
	var genA int64
	testutil.FailErr(t, "query recovered window A", database.QueryRowContext(ctx,
		`SELECT state, claim_generation, receipt_id FROM presentation_arbitrations WHERE arbitration_id = ?`, resA.ArbitrationID).Scan(&state, &genA, &receipt))
	if state != "presented" || genA != 2 || receipt != transcript.messages[len(transcript.messages)-1].ID {
		t.Fatalf("window A row = (state=%q, gen=%d, receipt=%q), want (presented, 2, %q)", state, genA, receipt, transcript.messages[len(transcript.messages)-1].ID)
	}

	// 4. Storage failure during settlement propagates cleanly out of
	// guidancedelivery.Service.DeliverPending instead of being swallowed.
	rt.CoordinatorLoop().Waits.EnterSleep(ctx, "coord-app", time.Now().UTC().Add(time.Minute), "wait storage fail", []loopwake.WaitTrigger{loopwake.WaitTriggerScanDone}, nil, loopwake.SleepMoverHost)
	testutil.FailErr(t, "dispatch scan-storage-fail", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-storage-fail", Status: api.CodeScanStatusComplete}))
	testutil.FailErr(t, "close db to simulate storage failure", database.Close())
	if err := guidanceSvc.DeliverPending(ctx, "coord-app"); err == nil {
		t.Fatal("expected DeliverPending to propagate persistence error when settlement DB fails")
	}
}
