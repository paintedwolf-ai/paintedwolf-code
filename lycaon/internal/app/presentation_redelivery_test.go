package app

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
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

type alwaysNudge struct{}

func (alwaysNudge) ShouldNudge(context.Context, string, string, string) bool { return true }

type testProgressClosureArm struct{}

func (testProgressClosureArm) Arm(context.Context, string, string) {}

// testTasks holds finished tasks as the worker task store does.
type testTasks map[string]api.WorkerTask

func (tasks testTasks) Get(id string) (*api.WorkerTask, bool) {
	task, ok := tasks[id]
	return &task, ok
}

// testWorkerResultProjection skips the transcript projection and keeps the
// real task facts and terminal envelope.
type testWorkerResultProjection struct{ *workeroutcomes.Results }

func (testWorkerResultProjection) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, res api.WorkerResult) (string, error) {
	return res.Status, nil
}
func (testWorkerResultProjection) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}

func newTestWorkerResults(tasks testTasks) testWorkerResultProjection {
	return testWorkerResultProjection{workeroutcomes.NewResults(workeroutcomes.ResultPorts{Tasks: tasks, Digests: workeroutcomes.NewDigests()})}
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

	terminalTask := api.WorkerTask{
		ID:              "job-terminal-1",
		ParentSessionID: "coord-app",
		Status:          api.WorkerStatusComplete,
		CompletedAt:     &fixedCompletedAt,
	}

	presentations := newTaskPresenter(database)
	scans := &coordinatorcontrol.Scans{
		Runtime:       rt,
		Presentations: presentations,
		Wait: coordinatorcontrol.ScanWaitState{
			Requested: func(context.Context, string, string) bool { return true },
		},
	}
	workerBridge := &worker.SessionOutcomeBridge{
		Workers:       &coordinatorcontrol.Workers{Runtime: rt},
		Loop:          rt.CoordinatorLoop().Nudges,
		State:         alwaysNudge{},
		Closure:       testProgressClosureArm{},
		Presentations: presentations,
		Results:       newTestWorkerResults(testTasks{legTask.ID: legTask, terminalTask.ID: terminalTask}),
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
	if firstScanSignal != string(anchor.ScanFinished) || firstScanContent == "" || strings.HasPrefix(firstScanContent, "[host:") {
		t.Fatalf("first scan committed message invalid: signal=%q content=%q", firstScanSignal, firstScanContent)
	}

	// 1b. First delivery of a finished leg and of a finished worker carries the
	// task's own completion time.
	type workerCase struct {
		kind    questionledgers.TaskPresentationKind
		task    api.WorkerTask
		inform  anchor.ID
		subject string
		first   anchor.Envelope
		content string
	}
	workerCases := []*workerCase{
		{kind: questionledgers.TaskPresentationWorkerLeg, task: legTask, inform: anchor.LegFinished, subject: legTask.LegID},
		{kind: questionledgers.TaskPresentationWorkerTerminal, task: terminalTask, inform: anchor.WorkerTaskFinished, subject: terminalTask.ID},
	}
	assertWorkerInform := func(label string, tc *workerCase, got recordedInform, generation int64) {
		t.Helper()
		claim := got.Envelope.PresentationClaim
		legID, _ := got.Envelope.Vars["leg_id"].(string)
		if got.Inform != tc.inform || got.Envelope.Subject != tc.subject || legID != tc.task.LegID ||
			got.Envelope.CompletedAt == nil || !got.Envelope.CompletedAt.Equal(fixedCompletedAt) ||
			claim == nil || claim.OccurrenceKey != "task:"+string(tc.kind)+":"+tc.task.ID || claim.ClaimGeneration != generation {
			t.Fatalf("%s %s envelope = %+v claim %+v", label, tc.kind, got, claim)
		}
	}
	for i, tc := range workerCases {
		occKey, wantMsgs := "task:"+string(tc.kind)+":"+tc.task.ID, 2+i
		testutil.FailErr(t, "dispatch "+occKey, workerBridge.OnWorkerComplete(ctx, tc.task.ID, api.WorkerResult{
			Status: string(api.WorkerSummaryStatusComplete),
		}))
		testutil.FailErr(t, "admit "+occKey, guidanceSvc.DeliverPending(ctx, "coord-app"))
		msgID := questionledgers.DeterministicPresentationMessageID("coord-app", occKey)
		testutil.FailErr(t, "query "+occKey, database.QueryRowContext(ctx, `
			SELECT state, receipt_id FROM presentation_arbitrations
			WHERE destination_session_id = 'coord-app' AND occurrence_key = ?`, occKey).Scan(&state, &receipt))
		if state != "presented" || receipt != msgID || countMessages("coord-app") != wantMsgs || len(firstInforms) != wantMsgs {
			t.Fatalf("%s = (state=%q, receipt=%q, msgs=%d, informs=%d), want (presented, %q, %d, %d)", occKey, state, receipt, countMessages("coord-app"), len(firstInforms), msgID, wantMsgs, wantMsgs)
		}
		assertWorkerInform("first", tc, firstInforms[i+1], 1)
		tc.first = firstInforms[i+1].Envelope
		var signal string
		if tc.content, signal = readMessage(msgID); signal != string(tc.inform) || tc.content == "" {
			t.Fatalf("first %s message = signal %q content %q", occKey, signal, tc.content)
		}
	}

	// Cross-destination and cross-kind isolation.
	if _, ok, err := lookupDurableDestinationAdmission(ctx, database, "coord-other", questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "scan_done:scan-real-1"}); err != nil || ok {
		t.Fatalf("cross-destination lookup = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := lookupDurableDestinationAdmission(ctx, database, "coord-app", questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "worker_terminal:scan-real-1"}); err != nil || ok {
		t.Fatalf("cross-kind lookup = (%v, %v), want (false, nil)", ok, err)
	}

	// 2. Crash gap between transcript commit and RecordDurableAdmissionTx
	// (including settlement storage failure):
	// DeliverPending commits the transcript row to messages, then settlement
	// fails with a storage error BEFORE RecordDurableAdmissionTx runs.
	// Across restart, the actual production PresentationRedelivery reconciles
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
	if gapAdmissions != 0 || state != "reserved" || countMessages("coord-app") != 4 {
		t.Fatalf("crash-gap state = (admissions=%d, state=%q, msgs=%d), want (0, reserved, 4)", gapAdmissions, state, countMessages("coord-app"))
	}

	// Simulate restart: brand-new guidance service + brand-new typed outcome
	// owners wired into the production PresentationRedelivery (no in-memory
	// waiters, no test-only callback).
	restartedGuidance := newRealGuidanceAdmissionOwner(t, database, transcript, nil)
	baseRecoverDeliver := guidanceRedeliver(restartedGuidance)
	var restartInforms []recordedInform
	recordingRecoverDeliver := func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) error {
		restartInforms = append(restartInforms, recordedInform{SessionID: sessionID, Inform: inform, Envelope: env})
		return baseRecoverDeliver(ctx, sessionID, inform, env)
	}

	var (
		scanLookupFn func(context.Context, string) (*api.CodeScan, error)
		taskLookupFn func(context.Context, string) (*api.WorkerTask, error)
	)
	restartedPresentations := newTaskPresenter(database)
	restartedScans := &coordinatorcontrol.Scans{
		Presentations: restartedPresentations,
		Redeliver:     recordingRecoverDeliver,
		ScanLookup: func(ctx context.Context, scanID string) (*api.CodeScan, error) {
			return scanLookupFn(ctx, scanID)
		},
	}
	restartedWorkers := &worker.SessionOutcomeBridge{
		Presentations: restartedPresentations,
		Results:       newTestWorkerResults(testTasks{legTask.ID: legTask, terminalTask.ID: terminalTask}),
		Redeliver:     recordingRecoverDeliver,
		TaskLookup: func(ctx context.Context, jobID string) (*api.WorkerTask, error) {
			return taskLookupFn(ctx, jobID)
		},
	}
	var surfacedErrs []error
	productionOwner := &PresentationRedelivery{
		Database:      database,
		Presentations: restartedPresentations,
		Scans:         restartedScans,
		Redeliverers: []PresentationRedeliverer{
			restartedScans,
			restartedWorkers,
		},
		OnError: func(err error) {
			surfacedErrs = append(surfacedErrs, err)
		},
	}

	testutil.FailErr(t, "production Pass across crash gap", productionOwner.Pass(ctx))
	testutil.FailErr(t, "query arbitration after crash-gap recovery", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE destination_session_id = 'coord-app' AND occurrence_key = 'task:scan_done:scan-crash-gap'`).Scan(&state, &receipt))
	var gapMsgCount int
	testutil.FailErr(t, "count committed messages for crash-gap occurrence", database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE id = ?`, wantGapMsgID).Scan(&gapMsgCount))
	if state != "presented" || receipt != wantGapMsgID || gapMsgCount != 1 || countMessages("coord-app") != 4 || len(restartInforms) != 0 {
		t.Fatalf("after crash-gap recovery = (state=%q, receipt=%q, gapMsgs=%d, totalMsgs=%d, redispatches=%d), want (presented, %q, 1, 4, 0)",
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
	if err := productionOwner.Pass(ctx); err == nil {
		t.Fatal("expected Pass to return error when scan fact owner fails")
	}
	assertScanStillReserved("after scan owner failure")

	scanLookupFn = func(context.Context, string) (*api.CodeScan, error) {
		wrong := scanWithFindings
		wrong.ID = "scan-wrong-999"
		return &wrong, nil
	}
	if err := productionOwner.Pass(ctx); err == nil {
		t.Fatal("expected Pass to reject mismatched scan object")
	}
	assertScanStillReserved("after wrong scan object")

	scanLookupFn = func(_ context.Context, scanID string) (*api.CodeScan, error) {
		if scanID != scanWithFindings.ID {
			return nil, errors.New("scan not found")
		}
		cp := scanWithFindings
		return &cp, nil
	}
	testutil.FailErr(t, "production Pass for scan after owner recovers", productionOwner.Pass(ctx))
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

	// 4. Restart recovery of an unadmitted leg and worker. A failed lookup, a
	// task other than the reserved one, or one that has not finished leaves the
	// reservation untouched. The right task then yields the first delivery's
	// envelope and message.
	for i, tc := range workerCases {
		task := tc.task
		task.ParentSessionID = "coord-restart"
		occ, claimID, err := questionledgers.TaskOccurrence(tc.kind, task.ID)
		testutil.FailErr(t, "build occurrence", err)
		pre, granted, err := questionledgers.ReservePresentation(ctx, database, occ, "coord-restart", questionledgers.Claimant{
			Kind: questionledgers.ClaimantAmbient, ID: claimID, ReceiptID: claimID,
		})
		testutil.FailErr(t, "reserve before the crash", err)
		if !granted {
			t.Fatalf("%s reservation not granted", tc.kind)
		}
		query := func() (state, receipt string, gen int64) {
			t.Helper()
			testutil.FailErr(t, "query reservation", database.QueryRowContext(ctx,
				`SELECT state, receipt_id, claim_generation FROM presentation_arbitrations WHERE arbitration_id = ?`,
				pre.ArbitrationID).Scan(&state, &receipt, &gen))
			return state, receipt, gen
		}
		refusals := map[string]func(*api.WorkerTask) error{
			"failed lookup": func(*api.WorkerTask) error { return errors.New("worker task store unavailable") },
			"wrong parent":  func(task *api.WorkerTask) error { task.ParentSessionID = "coord-other"; return nil },
			"wrong task":    func(task *api.WorkerTask) error { task.ID = "job-wrong-999"; return nil },
			"unfinished":    func(task *api.WorkerTask) error { task.CompletedAt = nil; return nil },
		}
		if task.LegID != "" {
			refusals["no leg"] = func(task *api.WorkerTask) error { task.LegID = ""; return nil }
		}
		for name, change := range refusals {
			taskLookupFn = func(context.Context, string) (*api.WorkerTask, error) {
				changed := task
				err := change(&changed)
				return &changed, err
			}
			if err := productionOwner.Pass(ctx); err == nil {
				t.Fatalf("%s recovered from %s", tc.kind, name)
			}
			if state, _, gen := query(); state != "reserved" || gen != 1 || countMessages("coord-restart") != i+1 || len(restartInforms) != i+1 {
				t.Fatalf("%s after %s = (state=%q, gen=%d, msgs=%d, informs=%d)", tc.kind, name, state, gen, countMessages("coord-restart"), len(restartInforms))
			}
		}
		taskLookupFn = func(context.Context, string) (*api.WorkerTask, error) { return &task, nil }
		testutil.FailErr(t, "recover "+string(tc.kind), productionOwner.Pass(ctx))
		msgID := questionledgers.DeterministicPresentationMessageID("coord-restart", pre.OccurrenceKey)
		if state, receipt, gen := query(); state != "presented" || gen != 2 || receipt != msgID || countMessages("coord-restart") != i+2 || len(restartInforms) != i+2 {
			t.Fatalf("recovered %s = (state=%q, gen=%d, receipt=%q, msgs=%d, informs=%d)", tc.kind, state, gen, receipt, countMessages("coord-restart"), len(restartInforms))
		}
		assertWorkerInform("recovered", tc, restartInforms[i+1], 2)
		recovered, first := restartInforms[i+1].Envelope, tc.first
		recovered.PresentationClaim, first.PresentationClaim = nil, nil
		if !reflect.DeepEqual(recovered, first) {
			t.Fatalf("recovered %s envelope = %+v, first delivery %+v", tc.kind, recovered, first)
		}
		if content, signal := readMessage(msgID); signal != string(tc.inform) || content != tc.content {
			t.Fatalf("recovered %s message = signal %q content %q, first delivery %q", tc.kind, signal, content, tc.content)
		}
	}

	// 5. Recovery failure surfacing on closed DB: storage failure during
	// Pass returns an error and notifies OnError.
	prevErrCount := len(surfacedErrs)
	testutil.FailErr(t, "close db", database.Close())
	if err := productionOwner.Pass(ctx); err == nil {
		t.Fatal("expected Pass to return storage error on closed DB")
	}
	if len(surfacedErrs) != prevErrCount+1 {
		t.Fatalf("surfaced recovery errors = %d, want %d", len(surfacedErrs), prevErrCount+1)
	}
}
