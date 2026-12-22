package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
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
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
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
				kind, host_signal_id, ts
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

func (s *sqlTranscript) GetMessage(context.Context, string, string) (api.Message, error) {
	return api.Message{}, nil
}

func (s *sqlTranscript) GetMessages(context.Context, string) ([]api.Message, error) {
	return nil, nil
}

type testSessions struct{}

func (testSessions) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
}

type testWorkerTerminalEvents struct{}

func (testWorkerTerminalEvents) Terminal(context.Context, string, string)                       {}
func (testWorkerTerminalEvents) AfterTerminal(context.Context, string, string, anchor.Envelope) {}

type testProgressClosureArm struct{}

func (testProgressClosureArm) Arm(context.Context, string, string) {}

type testWorkerResultProjection struct {
	tasks map[string]workeroutcomes.SummaryInput
}

func (p *testWorkerResultProjection) TaskByID(id string) (workeroutcomes.SummaryInput, bool) {
	t, ok := p.tasks[id]
	return t, ok
}
func (*testWorkerResultProjection) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, res api.WorkerResult) (string, error) {
	return res.Status, nil
}
func (*testWorkerResultProjection) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}
func (*testWorkerResultProjection) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}
func (*testWorkerResultProjection) EnvelopeForTerminal(_ context.Context, _, jobID string) anchor.Envelope {
	return anchor.Envelope{Subject: jobID}
}

type recordedInform struct {
	SessionID string
	Inform    anchor.ID
	Envelope  anchor.Envelope
}

func newRealGuidanceAdmissionOwner(t *testing.T, database *db.Store, transcript *sqlTranscript, failSettlement *atomic.Bool) *guidancedelivery.Service {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   []string{"recall", "scan_compare", "update_progress", "wait"},
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader", err)
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: filepath.Join("..", "..")}))
	svc := guidancedelivery.New(testSessions{}, transcript, transcript, nil, nil, nil)
	svc.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) {
		return reader, nil
	})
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
	testdbseed.InsertSession(t, database, "coord-restart", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "coord-other", testdbseed.DefaultProjectID)

	transcript := &sqlTranscript{database: database}
	var failSettlement atomic.Bool
	guidanceSvc := newRealGuidanceAdmissionOwner(t, database, transcript, &failSettlement)

	var firstInforms []recordedInform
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
					firstInforms = append(firstInforms, recordedInform{SessionID: sessionID, Inform: inform, Envelope: env})
					guidanceSvc.Emit(ctx, sessionID, inform, env)
				},
			}
		},
	})

	scanWithFindings := api.CodeScan{
		ID:            "scan-real-1",
		Status:        api.CodeScanStatusComplete,
		Categories:    []api.ScanCategory{api.ScanCategorySecurity},
		FindingsCount: 7,
	}
	fixedCompletedAt := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
	legTask := api.WorkerTask{
		ID:              "job-leg-1",
		ParentSessionID: "coord-app",
		LegID:           "leg-distinct-9",
		Status:          api.WorkerStatusComplete,
		CompletedAt:     &fixedCompletedAt,
	}

	scans := &coordinatorcontrol.Scans{
		Runtime:                 rt,
		Arbiter:                 database,
		DurableAdmissionReceipt: durableScanAdmissionLookup(database),
		Wait: coordinatorcontrol.ScanWaitState{
			Requested: func(context.Context, string, string) bool { return true },
		},
	}
	workerBridge := &worker.SessionOutcomeBridge{
		Workers:                 testWorkerTerminalEvents{},
		Loop:                    rt.CoordinatorLoop().Nudges,
		Closure:                 testProgressClosureArm{},
		Arbiter:                 database,
		DurableAdmissionReceipt: durableWorkerAdmissionLookup(database),
		Results: &testWorkerResultProjection{
			tasks: map[string]workeroutcomes.SummaryInput{
				legTask.ID: {
					JobID:           legTask.ID,
					ParentSessionID: legTask.ParentSessionID,
					LegID:           legTask.LegID,
					CompletedAt:     legTask.CompletedAt,
				},
			},
		},
	}

	countMessages := func(sessionID string) int {
		t.Helper()
		var n int
		testutil.FailErr(t, "count messages", database.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&n))
		return n
	}
	readMessage := func(msgID string) (string, string) {
		t.Helper()
		var content, signalID string
		testutil.FailErr(t, "read committed message", database.QueryRowContext(ctx,
			`SELECT content, host_signal_id FROM messages WHERE id = ?`, msgID).Scan(&content, &signalID))
		return content, signalID
	}

	// 1. Real scan first delivery (nonzero findings) & distinct refusal check:
	// Scans.FinishedErr reserves and emits with PresentationClaim; BEFORE
	// DeliverPending runs (refusal/no admission), presentation_arbitrations stays
	// 'reserved' and 0 messages exist. Once DeliverPending commits the transcript
	// row, presentation_arbitrations settles to 'presented' with the deterministic msg ID.
	rt.CoordinatorLoop().Waits.EnterSleep(ctx, "coord-app", time.Now().UTC().Add(time.Minute), "wait scan", []loopwake.WaitTrigger{loopwake.WaitTriggerScanDone}, nil, loopwake.SleepMoverHost)
	testutil.FailErr(t, "dispatch scan-real-1", scans.FinishedErr(ctx, scanWithFindings))

	var state, receipt string
	testutil.FailErr(t, "query pre-admission state", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-real-1'`).Scan(&state, &receipt))
	if state != "reserved" || countMessages("coord-app") != 0 {
		t.Fatalf("before admission: state=%q messages=%d, want reserved and 0", state, countMessages("coord-app"))
	}

	testutil.FailErr(t, "DeliverPending real scan admission", guidanceSvc.DeliverPending(ctx, "coord-app"))
	wantMsgID1 := questionledgers.DeterministicPresentationMessageID("coord-app", "task:scan_done:scan-real-1")
	testutil.FailErr(t, "query post-admission state", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-real-1'`).Scan(&state, &receipt))
	if state != "presented" || receipt != wantMsgID1 || countMessages("coord-app") != 1 {
		t.Fatalf("post-admission = (state=%q, receipt=%q, msgs=%d), want (presented, %q, 1)", state, receipt, countMessages("coord-app"), wantMsgID1)
	}
	if len(firstInforms) != 1 {
		t.Fatalf("first scan informs = %d, want 1", len(firstInforms))
	}
	firstScanInform := firstInforms[0]
	if firstScanInform.Inform != anchor.ScanFinished ||
		firstScanInform.Envelope.Subject != "scan-real-1" ||
		firstScanInform.Envelope.ScanID != "scan-real-1" ||
		firstScanInform.Envelope.ScanStatus != string(api.CodeScanStatusComplete) ||
		firstScanInform.Envelope.ScanCategories != "security" ||
		firstScanInform.Envelope.ScanFindingsCount != 7 ||
		firstScanInform.Envelope.PresentationClaim == nil ||
		firstScanInform.Envelope.PresentationClaim.OccurrenceKey != "task:scan_done:scan-real-1" ||
		firstScanInform.Envelope.PresentationClaim.ClaimGeneration != 1 {
		t.Fatalf("unexpected first scan typed envelope: %+v", firstScanInform)
	}
	firstScanContent, firstScanSignal := readMessage(wantMsgID1)
	if firstScanSignal != "coordinator-scan-finished" || firstScanContent == "" || strings.HasPrefix(firstScanContent, "[host:") {
		t.Fatalf("first scan committed message invalid: signal=%q content=%q", firstScanSignal, firstScanContent)
	}

	// 1b. Real worker leg first delivery with distinct leg ID and fixed completion time.
	testutil.FailErr(t, "dispatch worker leg-distinct-9", workerBridge.OnWorkerComplete(ctx, legTask.ID, api.WorkerResult{
		Status: string(api.WorkerSummaryStatusComplete),
	}))
	testutil.FailErr(t, "DeliverPending real leg admission", guidanceSvc.DeliverPending(ctx, "coord-app"))
	wantLegMsgID1 := questionledgers.DeterministicPresentationMessageID("coord-app", "task:worker_leg:job-leg-1")
	testutil.FailErr(t, "query post-leg-admission state", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:worker_leg:job-leg-1'`).Scan(&state, &receipt))
	if state != "presented" || receipt != wantLegMsgID1 || countMessages("coord-app") != 2 {
		t.Fatalf("post-leg-admission = (state=%q, receipt=%q, msgs=%d), want (presented, %q, 2)", state, receipt, countMessages("coord-app"), wantLegMsgID1)
	}
	if len(firstInforms) != 2 {
		t.Fatalf("first leg informs = %d, want 2", len(firstInforms))
	}
	firstLegInform := firstInforms[1]
	if firstLegInform.Inform != anchor.LegFinished ||
		firstLegInform.Envelope.Subject != "leg-distinct-9" ||
		firstLegInform.Envelope.Vars["leg_id"] != "leg-distinct-9" ||
		firstLegInform.Envelope.CompletedAt == nil ||
		!firstLegInform.Envelope.CompletedAt.Equal(fixedCompletedAt) ||
		firstLegInform.Envelope.PresentationClaim == nil ||
		firstLegInform.Envelope.PresentationClaim.OccurrenceKey != "task:worker_leg:job-leg-1" ||
		firstLegInform.Envelope.PresentationClaim.ClaimGeneration != 1 {
		t.Fatalf("unexpected first leg typed envelope: %+v", firstLegInform)
	}
	firstLegContent, firstLegSignal := readMessage(wantLegMsgID1)
	if firstLegSignal != "coordinator-leg-finished" || firstLegContent == "" || strings.HasPrefix(firstLegContent, "[host:") {
		t.Fatalf("first leg committed message invalid: signal=%q content=%q", firstLegSignal, firstLegContent)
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

	wantGapMsgID := questionledgers.DeterministicPresentationMessageID("coord-app", "task:scan_done:scan-crash-gap")
	var gapAdmissions int
	testutil.FailErr(t, "count presentation_admissions at crash gap", database.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM presentation_admissions
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-crash-gap'`).Scan(&gapAdmissions))
	testutil.FailErr(t, "query arbitration at crash gap", database.QueryRowContext(ctx, `
		SELECT state FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-crash-gap'`).Scan(&state))
	if gapAdmissions != 0 || state != "reserved" || countMessages("coord-app") != 3 {
		t.Fatalf("crash-gap state = (admissions=%d, state=%q, msgs=%d), want (0, reserved, 3)", gapAdmissions, state, countMessages("coord-app"))
	}

	// Simulate restart: brand-new guidance service + brand-new typed outcome
	// owners wired into the production PresentationRecoveryOwner (no in-memory
	// waiters, no test-only callback).
	restartedGuidance := newRealGuidanceAdmissionOwner(t, database, transcript, nil)
	baseRecoverDeliver := guidanceRecoverDeliver(restartedGuidance)
	var restartInforms []recordedInform
	recordingRecoverDeliver := func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) error {
		restartInforms = append(restartInforms, recordedInform{SessionID: sessionID, Inform: inform, Envelope: env})
		return baseRecoverDeliver(ctx, sessionID, inform, env)
	}

	var (
		scanLookupFn func(context.Context, string) (*api.CodeScan, error)
		taskLookupFn func(context.Context, string) (*api.WorkerTask, error)
	)
	restartedScans := &coordinatorcontrol.Scans{
		Arbiter:        database,
		RecoverDeliver: recordingRecoverDeliver,
		ScanLookup: func(ctx context.Context, scanID string) (*api.CodeScan, error) {
			return scanLookupFn(ctx, scanID)
		},
	}
	restartedWorkers := &worker.SessionOutcomeBridge{
		Arbiter:        database,
		RecoverDeliver: recordingRecoverDeliver,
		TaskLookup: func(ctx context.Context, jobID string) (*api.WorkerTask, error) {
			return taskLookupFn(ctx, jobID)
		},
	}
	var surfacedErrs []error
	productionOwner := &PresentationRecoveryOwner{
		Database: database,
		Scans:    restartedScans,
		Recoverers: []PresentationRecoverer{
			restartedScans,
			restartedWorkers,
		},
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
	if state != "presented" || receipt != wantGapMsgID || gapMsgCount != 1 || countMessages("coord-app") != 3 || len(restartInforms) != 0 {
		t.Fatalf("after crash-gap recovery = (state=%q, receipt=%q, gapMsgs=%d, totalMsgs=%d, redispatches=%d), want (presented, %q, 1, 3, 0)",
			state, receipt, gapMsgCount, countMessages("coord-app"), len(restartInforms), wantGapMsgID)
	}

	// 3. Restart recovery for a real completed scan with nonzero findings:
	// prove both owner failure and wrong-scan-object lookup fail closed before
	// mutating arbitration or committing any message, then prove successful
	// retry emits the exact same typed envelope and rendered message.
	scanOcc, scanClaimID, err := questionledgers.TaskOccurrence(questionledgers.TaskPresentationScanDone, scanWithFindings.ID)
	testutil.FailErr(t, "build scan occurrence", err)
	resScanPre, granted, err := questionledgers.ReservePresentation(ctx, database, scanOcc, "coord-restart", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient, ID: scanClaimID, ReceiptID: scanClaimID,
	})
	testutil.FailErr(t, "reserve scan pre-append", err)
	if !granted {
		t.Fatal("expected scan pre-append reservation to be granted")
	}

	assertScanStillReserved := func(label string) {
		t.Helper()
		var gen int64
		var admissions int
		testutil.FailErr(t, "query scan reservation "+label, database.QueryRowContext(ctx,
			`SELECT state, claim_generation FROM presentation_arbitrations WHERE arbitration_id = ?`,
			resScanPre.ArbitrationID).Scan(&state, &gen))
		testutil.FailErr(t, "count scan admissions "+label, database.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM presentation_admissions
			WHERE destination_session_id = 'coord-restart' AND occurrence_key = ?`, resScanPre.OccurrenceKey).Scan(&admissions))
		if state != "reserved" || gen != 1 || admissions != 0 || countMessages("coord-restart") != 0 || len(restartInforms) != 0 {
			t.Fatalf("%s = (state=%q, gen=%d, admissions=%d, msgs=%d, informs=%d), want (reserved, 1, 0, 0, 0)",
				label, state, gen, admissions, countMessages("coord-restart"), len(restartInforms))
		}
	}

	scanLookupFn = func(context.Context, string) (*api.CodeScan, error) {
		return nil, errors.New("scan store unavailable")
	}
	if err := productionOwner.RecoverOnce(ctx); err == nil {
		t.Fatal("expected RecoverOnce to return error when scan fact owner fails")
	}
	assertScanStillReserved("after scan owner failure")

	scanLookupFn = func(context.Context, string) (*api.CodeScan, error) {
		wrong := scanWithFindings
		wrong.ID = "scan-wrong-999"
		return &wrong, nil
	}
	if err := productionOwner.RecoverOnce(ctx); err == nil {
		t.Fatal("expected RecoverOnce to reject mismatched scan object")
	}
	assertScanStillReserved("after wrong scan object")

	scanLookupFn = func(_ context.Context, scanID string) (*api.CodeScan, error) {
		if scanID != scanWithFindings.ID {
			return nil, errors.New("scan not found")
		}
		cp := scanWithFindings
		return &cp, nil
	}
	testutil.FailErr(t, "production RecoverOnce for scan after owner recovers", productionOwner.RecoverOnce(ctx))
	wantRestartScanMsgID := questionledgers.DeterministicPresentationMessageID("coord-restart", resScanPre.OccurrenceKey)
	var scanPreGen int64
	testutil.FailErr(t, "query scan reservation after recovery", database.QueryRowContext(ctx,
		`SELECT state, claim_generation, receipt_id FROM presentation_arbitrations WHERE arbitration_id = ?`,
		resScanPre.ArbitrationID).Scan(&state, &scanPreGen, &receipt))
	if state != "presented" || scanPreGen != 2 || receipt != wantRestartScanMsgID || countMessages("coord-restart") != 1 || len(restartInforms) != 1 {
		t.Fatalf("after scan recovery = (state=%q, gen=%d, receipt=%q, msgs=%d, informs=%d), want (presented, 2, %q, 1, 1)",
			state, scanPreGen, receipt, countMessages("coord-restart"), len(restartInforms), wantRestartScanMsgID)
	}
	restartScanInform := restartInforms[0]
	if restartScanInform.Inform != firstScanInform.Inform ||
		restartScanInform.Envelope.Subject != firstScanInform.Envelope.Subject ||
		restartScanInform.Envelope.ScanID != firstScanInform.Envelope.ScanID ||
		restartScanInform.Envelope.ScanStatus != firstScanInform.Envelope.ScanStatus ||
		restartScanInform.Envelope.ScanCategories != firstScanInform.Envelope.ScanCategories ||
		restartScanInform.Envelope.ScanFindingsCount != firstScanInform.Envelope.ScanFindingsCount ||
		restartScanInform.Envelope.PresentationClaim == nil ||
		restartScanInform.Envelope.PresentationClaim.OccurrenceKey != resScanPre.OccurrenceKey ||
		restartScanInform.Envelope.PresentationClaim.ClaimGeneration != 2 {
		t.Fatalf("restart scan typed envelope mismatch:\nfirst:   %+v\nrestart: %+v", firstScanInform, restartScanInform)
	}
	restartScanContent, restartScanSignal := readMessage(wantRestartScanMsgID)
	if restartScanSignal != firstScanSignal || restartScanContent != firstScanContent {
		t.Fatalf("restart scan rendered message differed from first delivery:\nfirst:   signal=%q content=%q\nrestart: signal=%q content=%q",
			firstScanSignal, firstScanContent, restartScanSignal, restartScanContent)
	}

	// 4. Restart recovery for a worker leg with distinct leg ID and fixed completion time:
	// prove owner failure, wrong parent destination, wrong task ID, and empty leg_id
	// all fail closed (leaving reservation recoverable at gen=1 with 0 messages/receipts),
	// then prove successful retry delivers the exact same typed envelope and rendered message.
	restartLegTask := legTask
	restartLegTask.ParentSessionID = "coord-restart"
	legOcc, legClaimID, err := questionledgers.TaskOccurrence(questionledgers.TaskPresentationWorkerLeg, restartLegTask.ID)
	testutil.FailErr(t, "build leg occurrence", err)
	resLegPre, granted, err := questionledgers.ReservePresentation(ctx, database, legOcc, "coord-restart", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient, ID: legClaimID, ReceiptID: legClaimID,
	})
	testutil.FailErr(t, "reserve leg pre-append", err)
	if !granted {
		t.Fatal("expected leg pre-append reservation to be granted")
	}

	assertLegStillReserved := func(label string) {
		t.Helper()
		var gen int64
		var admissions int
		testutil.FailErr(t, "query leg reservation "+label, database.QueryRowContext(ctx,
			`SELECT state, claim_generation FROM presentation_arbitrations WHERE arbitration_id = ?`,
			resLegPre.ArbitrationID).Scan(&state, &gen))
		testutil.FailErr(t, "count leg admissions "+label, database.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM presentation_admissions
			WHERE destination_session_id = 'coord-restart' AND occurrence_key = ?`, resLegPre.OccurrenceKey).Scan(&admissions))
		if state != "reserved" || gen != 1 || admissions != 0 || countMessages("coord-restart") != 1 || len(restartInforms) != 1 {
			t.Fatalf("%s = (state=%q, gen=%d, admissions=%d, msgs=%d, informs=%d), want (reserved, 1, 0, 1, 1)",
				label, state, gen, admissions, countMessages("coord-restart"), len(restartInforms))
		}
	}

	taskLookupFn = func(context.Context, string) (*api.WorkerTask, error) {
		return nil, errors.New("worker task store unavailable")
	}
	if err := productionOwner.RecoverOnce(ctx); err == nil {
		t.Fatal("expected RecoverOnce to return error when worker task owner fails")
	}
	assertLegStillReserved("after worker owner failure")

	taskLookupFn = func(context.Context, string) (*api.WorkerTask, error) {
		wrongParent := restartLegTask
		wrongParent.ParentSessionID = "coord-other"
		return &wrongParent, nil
	}
	if err := productionOwner.RecoverOnce(ctx); err == nil {
		t.Fatal("expected RecoverOnce to reject worker task with wrong parent destination")
	}
	assertLegStillReserved("after wrong worker parent")

	taskLookupFn = func(context.Context, string) (*api.WorkerTask, error) {
		wrongID := restartLegTask
		wrongID.ID = "job-wrong-999"
		return &wrongID, nil
	}
	if err := productionOwner.RecoverOnce(ctx); err == nil {
		t.Fatal("expected RecoverOnce to reject worker task with wrong task ID")
	}
	assertLegStillReserved("after wrong worker task ID")

	taskLookupFn = func(context.Context, string) (*api.WorkerTask, error) {
		emptyLeg := restartLegTask
		emptyLeg.LegID = ""
		return &emptyLeg, nil
	}
	if err := productionOwner.RecoverOnce(ctx); err == nil {
		t.Fatal("expected RecoverOnce to reject worker leg with empty leg_id instead of substituting jobID")
	}
	assertLegStillReserved("after empty worker leg_id")

	taskLookupFn = func(_ context.Context, jobID string) (*api.WorkerTask, error) {
		if jobID != restartLegTask.ID {
			return nil, errors.New("task not found")
		}
		cp := restartLegTask
		return &cp, nil
	}
	testutil.FailErr(t, "production RecoverOnce for worker leg after owner recovers", productionOwner.RecoverOnce(ctx))
	wantRestartLegMsgID := questionledgers.DeterministicPresentationMessageID("coord-restart", resLegPre.OccurrenceKey)
	var legPreGen int64
	testutil.FailErr(t, "query leg reservation after recovery", database.QueryRowContext(ctx,
		`SELECT state, claim_generation, receipt_id FROM presentation_arbitrations WHERE arbitration_id = ?`,
		resLegPre.ArbitrationID).Scan(&state, &legPreGen, &receipt))
	if state != "presented" || legPreGen != 2 || receipt != wantRestartLegMsgID || countMessages("coord-restart") != 2 || len(restartInforms) != 2 {
		t.Fatalf("after leg recovery = (state=%q, gen=%d, receipt=%q, msgs=%d, informs=%d), want (presented, 2, %q, 2, 2)",
			state, legPreGen, receipt, countMessages("coord-restart"), len(restartInforms), wantRestartLegMsgID)
	}
	restartLegInform := restartInforms[1]
	if restartLegInform.Inform != firstLegInform.Inform ||
		restartLegInform.Envelope.Subject != firstLegInform.Envelope.Subject ||
		restartLegInform.Envelope.Vars["leg_id"] != firstLegInform.Envelope.Vars["leg_id"] ||
		restartLegInform.Envelope.CompletedAt == nil ||
		!restartLegInform.Envelope.CompletedAt.Equal(fixedCompletedAt) ||
		restartLegInform.Envelope.PresentationClaim == nil ||
		restartLegInform.Envelope.PresentationClaim.OccurrenceKey != resLegPre.OccurrenceKey ||
		restartLegInform.Envelope.PresentationClaim.ClaimGeneration != 2 {
		t.Fatalf("restart leg typed envelope mismatch:\nfirst:   %+v\nrestart: %+v", firstLegInform, restartLegInform)
	}
	restartLegContent, restartLegSignal := readMessage(wantRestartLegMsgID)
	if restartLegSignal != firstLegSignal || restartLegContent != firstLegContent {
		t.Fatalf("restart leg rendered message differed from first delivery:\nfirst:   signal=%q content=%q\nrestart: signal=%q content=%q",
			firstLegSignal, firstLegContent, restartLegSignal, restartLegContent)
	}

	// 5. Recovery failure surfacing on closed DB: storage failure during
	// RecoverOnce returns an error and notifies OnError.
	prevErrCount := len(surfacedErrs)
	testutil.FailErr(t, "close db", database.Close())
	if err := productionOwner.RecoverOnce(ctx); err == nil {
		t.Fatal("expected RecoverOnce to return storage error on closed DB")
	}
	if len(surfacedErrs) != prevErrCount+1 {
		t.Fatalf("surfaced recovery errors = %d, want %d", len(surfacedErrs), prevErrCount+1)
	}
}
