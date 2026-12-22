package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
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

// sqlTranscript persists host-kick messages into the real SQLite session_entries
// and messages tables so durable admission recovery observes committed rows.
type sqlTranscript struct {
	database *db.Store
	nextOrd  atomic.Int64
}

func (s *sqlTranscript) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, msg := range msgs {
		entryID := uuid.NewString()
		ord := s.nextOrd.Add(1)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`,
			entryID, sessionID, ord, now,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO messages (
				id, entry_id, session_id, role, content, origin, authority, trust_tier,
				kind, host_signal_id, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			msg.ID, entryID, sessionID, string(msg.Role), msg.Content,
			string(msg.Origin), string(msg.Authority), string(msg.TrustTier),
			string(msg.Kind), msg.HostSignalID, now,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func newRealGuidanceAdmissionOwner(t *testing.T, database *db.Store, transcript *sqlTranscript, failSettlement *atomic.Bool) *guidancedelivery.Service {
	t.Helper()
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	svc := guidancedelivery.New(nil, nil, transcript, nil, nil, nil)
	svc.Bind(kicks, anchor.NewBus(kicks))
	testutil.FailErr(t, "install anchor registry", svc.InstallAnchorRegistry())
	watchStore := watch.NewStore(database, nil)
	svc.SetKickAdmittedWithClaimObserver(func(ctx context.Context, sessionID, kickID, subject, receiptID string, claim kick.PresentationClaim) error {
		if failSettlement != nil && failSettlement.Load() {
			return errors.New("injected settlement storage failure after transcript commit")
		}
		return settleAdmittedKickPresentation(ctx, database, watchStore, sessionID, kickID, subject, receiptID, claim)
	})
	return svc
}

func TestProductionPresentationRecoveryCrashWindowsAndKickSettlement(t *testing.T) {
	setupanchor.Install()
	ctx := t.Context()
	database := testdbfixture.Open(t, "app-presentation-recovery.db")
	testdbseed.InsertSession(t, database, "coord-app", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "coord-other", testdbseed.DefaultProjectID)

	transcript := &sqlTranscript{database: database}
	var failSettlement atomic.Bool
	guidanceSvc := newRealGuidanceAdmissionOwner(t, database, transcript, &failSettlement)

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

	countMessages := func(sessionID string) int {
		t.Helper()
		var n int
		testutil.FailErr(t, "count messages", database.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&n))
		return n
	}

	// 1. Real admission & distinct refusal case:
	// Scans.FinishedErr reserves and emits with PresentationClaim; BEFORE
	// DeliverPending runs (refusal/no admission), presentation_arbitrations stays
	// 'reserved' and 0 messages exist. Once DeliverPending commits the transcript
	// row, presentation_arbitrations settles to 'presented' with the deterministic msg ID.
	rt.CoordinatorLoop().Waits.EnterSleep(ctx, "coord-app", time.Now().UTC().Add(time.Minute), "wait scan", []loopwake.WaitTrigger{loopwake.WaitTriggerScanDone}, nil, loopwake.SleepMoverHost)
	testutil.FailErr(t, "dispatch scan-real-1", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-real-1", Status: api.CodeScanStatusComplete}))

	var state, receipt string
	testutil.FailErr(t, "query pre-admission state", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-real-1'`).Scan(&state, &receipt))
	if state != "reserved" || countMessages("coord-app") != 0 {
		t.Fatalf("before admission: state=%q messages=%d, want reserved and 0", state, countMessages("coord-app"))
	}

	testutil.FailErr(t, "DeliverPending real admission", guidanceSvc.DeliverPending(ctx, "coord-app"))
	wantMsgID1 := questionledgers.DeterministicPresentationMessageID("coord-app", "task:scan_done:scan-real-1")
	testutil.FailErr(t, "query post-admission state", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-real-1'`).Scan(&state, &receipt))
	if state != "presented" || receipt != wantMsgID1 || countMessages("coord-app") != 1 {
		t.Fatalf("post-admission = (state=%q, receipt=%q, msgs=%d), want (presented, %q, 1)", state, receipt, countMessages("coord-app"), wantMsgID1)
	}

	// Cross-destination and cross-kind isolation.
	if _, ok, err := lookupDurableDestinationAdmission(ctx, database, "coord-other", "scan_done:scan-real-1"); err != nil || ok {
		t.Fatalf("cross-destination lookup = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := durableWorkerAdmissionLookup(database)(ctx, "coord-app", "scan-real-1", false); err != nil || ok {
		t.Fatalf("cross-kind lookup = (%v, %v), want (false, nil)", ok, err)
	}

	// 2. Crash gap between transcript commit and RecordDurableAdmissionTx
	// (including settlement storage failure):
	// DeliverPending commits the transcript row to messages, then settlement
	// fails with a storage error BEFORE RecordDurableAdmissionTx runs.
	// Across restart, the actual production PresentationRecoveryOwner reconciles
	// from the committed messages row with ZERO duplicate messages (exactly 1).
	failSettlement.Store(true)
	rt.CoordinatorLoop().Waits.EnterSleep(ctx, "coord-app", time.Now().UTC().Add(time.Minute), "wait crash gap", []loopwake.WaitTrigger{loopwake.WaitTriggerScanDone}, nil, loopwake.SleepMoverHost)
	testutil.FailErr(t, "dispatch scan-crash-gap", scans.FinishedErr(ctx, api.CodeScan{ID: "scan-crash-gap", Status: api.CodeScanStatusComplete}))
	if err := guidanceSvc.DeliverPending(ctx, "coord-app"); err == nil {
		t.Fatal("expected DeliverPending to propagate settlement storage failure")
	}
	failSettlement.Store(false)

	// Verify exact crash-boundary state: message IS committed in messages,
	// presentation_admissions has NO row, presentation_arbitrations is still 'reserved'.
	wantGapMsgID := questionledgers.DeterministicPresentationMessageID("coord-app", "task:scan_done:scan-crash-gap")
	var gapAdmissions int
	testutil.FailErr(t, "count presentation_admissions at crash gap", database.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM presentation_admissions
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-crash-gap'`).Scan(&gapAdmissions))
	testutil.FailErr(t, "query arbitration at crash gap", database.QueryRowContext(ctx, `
		SELECT state FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-crash-gap'`).Scan(&state))
	if gapAdmissions != 0 || state != "reserved" || countMessages("coord-app") != 2 {
		t.Fatalf("crash-gap state = (admissions=%d, state=%q, msgs=%d), want (0, reserved, 2)", gapAdmissions, state, countMessages("coord-app"))
	}

	// Simulate restart: brand-new guidance service + brand-new production
	// PresentationRecoveryOwner (no in-memory waiters, no test-only callback).
	restartedGuidance := newRealGuidanceAdmissionOwner(t, database, transcript, nil)
	var surfacedErrs []error
	productionOwner := &PresentationRecoveryOwner{
		Database: database,
		Guidance: restartedGuidance,
		OnError: func(err error) {
			surfacedErrs = append(surfacedErrs, err)
		},
	}
	testutil.FailErr(t, "production RecoverOnce across crash gap", productionOwner.RecoverOnce(ctx))
	testutil.FailErr(t, "query arbitration after crash-gap recovery", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-crash-gap'`).Scan(&state, &receipt))
	var gapMsgCount int
	testutil.FailErr(t, "count committed messages for crash-gap occurrence", database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE id = ?`, wantGapMsgID).Scan(&gapMsgCount))
	if state != "presented" || receipt != wantGapMsgID || gapMsgCount != 1 || countMessages("coord-app") != 2 {
		t.Fatalf("after crash-gap recovery = (state=%q, receipt=%q, gapMsgs=%d, totalMsgs=%d), want (presented, %q, 1, 2)",
			state, receipt, gapMsgCount, countMessages("coord-app"), wantGapMsgID)
	}

	// 3. Crash after reservation, BEFORE transcript append (no receipt, no
	// in-memory waiter): actual production PresentationRecoveryOwner redelivers
	// with bumped claim_generation=2 and commits exactly 1 message.
	txPre, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin pre-append reserve", err)
	resPre, err := questionledgers.ArbitratePresentation(ctx, txPre,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "scan_done:scan-pre-append"},
		"coord-app",
		questionledgers.Claimant{Kind: questionledgers.ClaimantAmbient, ID: "scan_wait:scan-pre-append", ReceiptID: "scan_wait:scan-pre-append"},
	)
	testutil.FailErr(t, "reserve pre-append", err)
	testutil.FailErr(t, "commit pre-append reserve", txPre.Commit())

	testutil.FailErr(t, "production RecoverOnce for unadmitted reservation", productionOwner.RecoverOnce(ctx))
	wantPreMsgID := questionledgers.DeterministicPresentationMessageID("coord-app", "task:scan_done:scan-pre-append")
	var preGen int64
	testutil.FailErr(t, "query recovered pre-append row", database.QueryRowContext(ctx,
		`SELECT state, claim_generation, receipt_id FROM presentation_arbitrations WHERE arbitration_id = ?`,
		resPre.ArbitrationID).Scan(&state, &preGen, &receipt))
	var preMsgCount int
	testutil.FailErr(t, "count pre-append messages", database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE id = ?`, wantPreMsgID).Scan(&preMsgCount))
	if state != "presented" || preGen != 2 || receipt != wantPreMsgID || preMsgCount != 1 || countMessages("coord-app") != 3 {
		t.Fatalf("pre-append recovery = (state=%q, gen=%d, receipt=%q, preMsgs=%d, totalMsgs=%d), want (presented, 2, %q, 1, 3)",
			state, preGen, receipt, preMsgCount, countMessages("coord-app"), wantPreMsgID)
	}

	// 4. Recovery failure surfacing: storage failure during RecoverOnce returns
	// an error and notifies OnError instead of silently discarding it.
	testutil.FailErr(t, "close db", database.Close())
	if err := productionOwner.RecoverOnce(ctx); err == nil {
		t.Fatal("expected RecoverOnce to return storage error on closed DB")
	}
	if len(surfacedErrs) != 1 {
		t.Fatalf("surfaced recovery errors = %d, want 1", len(surfacedErrs))
	}
}
