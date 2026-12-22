package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/server"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWatchProducersAuthorityAndStateLookup(t *testing.T) {
	wireWatchProducers(nil, nil)
	wireProcessOutputWatchProducer(nil, nil)
	bindWorkerOutcomeWatches(nil, nil)

	database := testdbfixture.Open(t, "watch_producers.db")
	rootDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, rootDir)
	repos := sessionstore.NewSQL(database)

	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	testdbseed.InsertChildSession(t, database, "child-prod-1", parent.ID)

	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-p1', ?, ?, 'child-prod-1', 'implementer', 'complete', 'work', 'work', '2026-05-01T10:00:00Z')`,
		testdbseed.DefaultProjectID, parent.ID)
	testutil.FailErr(t, "insert worker job", err)

	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock)
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession:           repos.Sessions.Get,
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				WorkerCycleIdle:      func(context.Context, *api.Session, string) (bool, error) { return true, nil },
			}
		},
	})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
	procs := processcontrol.New(database, repos.Sessions, nil, nil, nil)
	procs.Background = bg

	b := newTestWatchProducerBuilder(t, database, repos, procs, rt)
	wireWatchProducers(b, ws)
	wireProcessOutputWatchProducer(b, ws)

	if ok, code := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerPerson}}); !ok || code != "" {
		t.Fatalf("person authority = (%v, %q), want (true, \"\")", ok, code)
	}
	if ok, code := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerSession, SessionID: "missing"}}); ok || code != "SESSION_UNAVAILABLE" {
		t.Fatalf("missing session authority = (%v, %q), want (false, SESSION_UNAVAILABLE)", ok, code)
	}
	if ok, code := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerSession, SessionID: parent.ID, ProjectID: "other-proj"}}); ok || code != "PROJECT_MISMATCH" {
		t.Fatalf("project mismatch authority = (%v, %q), want (false, PROJECT_MISMATCH)", ok, code)
	}
	if ok, code := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerSession, SessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID}}); !ok || code != "" {
		t.Fatalf("valid session authority = (%v, %q), want (true, \"\")", ok, code)
	}

	snap, err := lookupCoordinatorWatchState(b, t.Context(), parent.ID)
	testutil.FailErr(t, "lookup coordinator watch state", err)
	if !snap.HasWorkerCycle || len(snap.SettledWorkers) != 1 || snap.SettledWorkers[0].Status != "complete" {
		t.Fatalf("coordinator watch state = %+v", snap)
	}
	gotParent, _, gotJob := resolveChildWorkerIdentity(b, t.Context(), "child-prod-1")
	if gotParent != parent.ID || gotJob != "job-p1" {
		t.Fatalf("resolveChildWorkerIdentity = (%q, %q), want (%q, job-p1)", gotParent, gotJob, parent.ID)
	}
}

func newTestWatchProducerBuilder(
	t *testing.T,
	database *db.Store,
	repos *sessionstore.Repositories,
	procs *processcontrol.Service,
	rt *coordinator.Runtime,
) *serveBuilder {
	t.Helper()
	res := newRuntimeResources()
	t.Cleanup(func() { _ = (&ServeApp{resources: res}).Close() })
	return &serveBuilder{
		startup: startupBootstrap{ctx: t.Context(), resources: res},
		storage: persistence.Runtime{Database: database, Sessions: repos},
		sessions: &sessions.Runtime{
			Decisions: sessiondecisions.NewSQL(database),
			Manager: &session.Host{
				Processes: procs,
				Coordinator: &coordinatorcontrol.Service{
					Workers: &coordinatorcontrol.Workers{},
					Scans:   &coordinatorcontrol.Scans{},
				},
			},
		},
		workerRuntime: &workerruntime.Runtime{Cancel: &worker.CancelService{}},
		server:        server.Runtime{Coordinator: rt},
	}
}

func TestWatchProducersHooksAndOutcomeBridge(t *testing.T) {
	database := testdbfixture.Open(t, "watch_bridge.db")
	rootDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, rootDir)
	repos := sessionstore.NewSQL(database)

	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	testdbseed.InsertChildSession(t, database, "child-bridge-1", parent.ID)

	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock)
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)

	res := newRuntimeResources()
	b := &serveBuilder{
		startup: startupBootstrap{ctx: t.Context(), resources: res},
		storage: persistence.Runtime{Database: database, Sessions: repos},
		sessions: &sessions.Runtime{
			Manager: &session.Host{
				Coordinator: &coordinatorcontrol.Service{
					Workers: &coordinatorcontrol.Workers{},
					Scans:   &coordinatorcontrol.Scans{},
				},
			},
		},
		workerRuntime: &workerruntime.Runtime{Cancel: &worker.CancelService{}},
		server:        server.Runtime{Coordinator: rt},
	}
	wireWatchProducers(b, ws)

	mgr := b.sessions.Manager
	mgr.Coordinator.Workers.OnWatchTerminal(t.Context(), parent.ID, "job-1")
	mgr.Coordinator.Workers.OnWatchRunning(t.Context(), parent.ID, "job-1", "fixer", "notice", "notice", "occ-1", "working")
	_ = mgr.Coordinator.Scans.OnWatchScanFinished(t.Context(), parent.ID, api.CodeScan{
		ID:            "scan-1",
		Status:        api.CodeScanStatusComplete,
		Categories:    []api.ScanCategory{"security", "quality"},
		FindingsCount: 1,
	})
	b.workerRuntime.Cancel.OnJobRetired(t.Context(), "child-bridge-1", "job-1")

	bridge := &worker.SessionOutcomeBridge{}
	bindWorkerOutcomeWatches(b, bridge)
	bridge.OnJobRetired(t.Context(), "child-bridge-1", "job-1")
	probe := watchIngressProbe{
		store: ws, owner: watch.Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: parent.ID},
		matched: map[string]bool{},
	}
	failure := probe.register(t, awaitstore.Condition{Kind: "worker_failed", Handles: []string{"job-failed"}}, watch.Authority{})
	for _, st := range []string{"complete", "failed", "needs_decision"} {
		_ = bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-"+st, st, "done")
	}

	_ = bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-failed", "failed", "done")
	probe.expectMatch(t, failure, "worker_failed")

	repochange.Notify(t.Context(), repochange.Event{Kind: repochange.WorktreeChanged, ProjectDir: rootDir})
	testutil.FailErr(t, "close resources", (&ServeApp{resources: res}).Close())
}

type generatedWatchBridgeResults struct {
	tasks map[string]workeroutcomes.SummaryInput
}

func (g *generatedWatchBridgeResults) TaskByID(jobID string) (workeroutcomes.SummaryInput, bool) {
	task, ok := g.tasks[jobID]
	return task, ok
}

func (*generatedWatchBridgeResults) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, result api.WorkerResult) (string, error) {
	return result.Status, nil
}

func (*generatedWatchBridgeResults) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}

func (*generatedWatchBridgeResults) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}

func (*generatedWatchBridgeResults) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}

// I29: Over generated histories of parts, completions, refusals, failures, and
// instructions, a next_worker_done watch naming the worker gives the same
// answer whether it was armed before or after each step.
func TestNextWorkerDoneWatchMatchesBeforeOrAfterAcrossGeneratedHistories(t *testing.T) {
	refusals := []api.WorkerRoundNextRefused{
		api.WorkerRoundNextRefusedResultsWaiting,
		api.WorkerRoundNextRefusedSpendLimit,
		api.WorkerRoundNextRefusedWorkflowStopped,
		api.WorkerRoundNextRefusedApprovalWithdrawn,
		api.WorkerRoundNextRefusedWriteOverlap,
	}

	database := testdbfixture.Open(t, "watch_i29_histories.db")
	rootDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, rootDir)
	repos := sessionstore.NewSQL(database)
	records := workerrecords.New(database)
	clock := testutil.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock)
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)

	res := newRuntimeResources()
	t.Cleanup(func() { _ = (&ServeApp{resources: res}).Close() })
	b := &serveBuilder{
		startup: startupBootstrap{ctx: t.Context(), resources: res},
		storage: persistence.Runtime{Database: database, Sessions: repos},
		boards:  &boards.Runtime{WorkerRecords: records},
		server:  server.Runtime{Coordinator: rt},
	}
	wireWatchProducers(b, ws)

	results := &generatedWatchBridgeResults{tasks: map[string]workeroutcomes.SummaryInput{}}
	bridge := &worker.SessionOutcomeBridge{Results: results}
	bindWorkerOutcomeWatches(b, bridge)

	q := db.New(database)
	ctx := t.Context()

	const numHistories = 30
	for seed := int64(1); seed <= numHistories; seed++ {
		runGeneratedWatchHistory(t, ctx, database, repos, q, ws, clock, results, bridge, refusals, seed)
	}
}

func runGeneratedWatchHistory(
	t *testing.T,
	ctx context.Context,
	database *db.Store,
	repos *sessionstore.Repositories,
	q *db.Queries,
	ws *watch.Store,
	clock *testutil.FakeClock,
	results *generatedWatchBridgeResults,
	bridge *worker.SessionOutcomeBridge,
	refusals []api.WorkerRoundNextRefused,
	seed int64,
) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed * 9973))
	parent, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	childID := fmt.Sprintf("child-i29-%d", seed)
	testdbseed.InsertChildSession(t, database, childID, parent.ID)

	workerID := fmt.Sprintf("worker-i29-%d", seed)
	const workerName = "impl-worker"
	now := clock.Now().UTC().Format(time.RFC3339)
	testutil.FailErr(t, "insert worker", q.InsertWorker(ctx, db.InsertWorkerParams{
		ID:             workerID,
		ProjectID:      testdbseed.DefaultProjectID,
		SessionID:      parent.ID,
		Name:           workerName,
		AgentType:      "implementer",
		ScopeMode:      "write",
		CharterJson:    `{"goal":"implement"}`,
		ChildSessionID: db.NullString(childID),
		FilesJson:      `[]`,
		CriteriaJson:   `[]`,
		ResultsAhead:   8,
		OperationID:    fmt.Sprintf("op-create-%d", seed),
		CreatedAt:      now,
		UpdatedAt:      now,
	}))

	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: parent.ID}
	armWatch := func(invID string) watch.RegisterReceipt {
		t.Helper()
		rec, rErr := ws.Register(ctx, watch.RegisterRequest{
			Owner:        owner,
			InvocationID: invID,
			Conditions:   []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{workerName}}},
		})
		testutil.FailErr(t, "register watch "+invID, rErr)
		return rec
	}
	cancelWatch := func(rec watch.RegisterReceipt) {
		t.Helper()
		_, _ = ws.Cancel(ctx, owner, rec.Handle)
	}

	round := 0
	admitRound := func(status api.WorkerStatus, startedBy api.WorkerRoundStartedBy) string {
		t.Helper()
		round++
		jobID := fmt.Sprintf("job-s%d-r%d", seed, round)
		ts := clock.Now().UTC().Format(time.RFC3339)
		_, err := database.ExecContext(ctx, `INSERT INTO worker_jobs
			(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, ?, ?, 'implementer', ?, 'work', 'work', ?)`,
			jobID, testdbseed.DefaultProjectID, parent.ID, childID, string(status), ts)
		testutil.FailErr(t, "insert worker job", err)
		testutil.FailErr(t, "insert worker round", q.InsertWorkerRound(ctx, db.InsertWorkerRoundParams{
			WorkerID:        workerID,
			Ordinal:         int64(round),
			JobID:           jobID,
			ExecutionTarget: "local",
			OperationID:     fmt.Sprintf("op-admit-%d-%d", seed, round),
			CreatedAt:       ts,
			StartedBy:       string(startedBy),
		}))
		results.tasks[jobID] = workeroutcomes.SummaryInput{
			ParentSessionID: parent.ID,
			ChildSessionID:  childID,
			JobID:           jobID,
			WorkerRecordID:  workerID,
			Round:           round,
		}
		return jobID
	}

	// Start round 1 (queued or running).
	initStatus := api.WorkerStatusRunning
	if rng.Intn(2) == 0 {
		initStatus = api.WorkerStatusPending
	}
	activeJobID := admitRound(initStatus, api.WorkerRoundStartedByDispatch)

	// Armed watch while round 1 is active must not match immediately.
	afterStart := armWatch(fmt.Sprintf("s%d-start-after", seed))
	if afterStart.PendingMatches != 0 {
		t.Fatalf("seed=%d: watch armed while round 1 %s matched immediately", seed, initStatus)
	}
	cancelWatch(afterStart)

	steps := 6 + rng.Intn(7)
	for step := 0; step < steps; step++ {
		clock.Advance(time.Second)
		ts := clock.Now().UTC().Format(time.RFC3339)

		if activeJobID == "" {
			// Worker is currently stopped (after complete, refused part, or failure).
			// Coordinator instructs a new round (pending or running).
			nextStatus := api.WorkerStatusRunning
			if rng.Intn(2) == 0 {
				nextStatus = api.WorkerStatusPending
			}
			activeJobID = admitRound(nextStatus, api.WorkerRoundStartedByInstruction)
			// Watch armed after instruction while the new round is queued/running must NOT match old settled rounds.
			afterInstr := armWatch(fmt.Sprintf("s%d-step%d-instr-after", seed, step))
			if afterInstr.PendingMatches != 0 {
				t.Fatalf("seed=%d step=%d: watch armed after instruction (%s) spuriously matched earlier round", seed, step, nextStatus)
			}
			cancelWatch(afterInstr)
			continue
		}

		// Worker has an active round. Arm a watch BEFORE the round settles.
		beforeRec := armWatch(fmt.Sprintf("s%d-step%d-before", seed, step))
		if beforeRec.PendingMatches != 0 {
			t.Fatalf("seed=%d step=%d: before-watch matched while round %d (%s) was still active", seed, step, round, activeJobID)
		}

		// Pick an outcome: 0=continuing part, 1=refused part, 2=complete, 3=failure.
		action := rng.Intn(4)
		var wantMatch bool
		var wantOutcome, wantStatus string
		activeJobID, wantMatch, wantOutcome, wantStatus = settleGeneratedWatchStep(
			t, ctx, database, q, bridge, rng, refusals,
			seed, step, round, action, ts, activeJobID, armWatch, cancelWatch, admitRound,
		)

		// Inspect the watch armed BEFORE the step.
		beforeView, err := ws.Inspect(ctx, owner, beforeRec.Handle)
		testutil.FailErr(t, "inspect before-watch", err)
		beforeMatched := beforeView.PendingMatches > 0

		// Arm a fresh watch AFTER the step.
		afterRec := armWatch(fmt.Sprintf("s%d-step%d-after", seed, step))
		afterView, err := ws.Inspect(ctx, owner, afterRec.Handle)
		testutil.FailErr(t, "inspect after-watch", err)
		afterMatched := afterView.PendingMatches > 0

		if beforeMatched != wantMatch || afterMatched != wantMatch {
			t.Fatalf("seed=%d step=%d action=%d: beforeMatched=%v afterMatched=%v, want %v",
				seed, step, action, beforeMatched, afterMatched, wantMatch)
		}
		if wantMatch {
			if beforeView.LatestMatch == nil || afterView.LatestMatch == nil {
				t.Fatalf("seed=%d step=%d: missing latest match (before=%+v after=%+v)", seed, step, beforeView.LatestMatch, afterView.LatestMatch)
			}
			if beforeView.LatestMatch.OccurrenceID != afterView.LatestMatch.OccurrenceID {
				t.Fatalf("seed=%d step=%d: occurrence mismatch before=%q after=%q",
					seed, step, beforeView.LatestMatch.OccurrenceID, afterView.LatestMatch.OccurrenceID)
			}
			if beforeView.LatestMatch.Outcome != wantOutcome || afterView.LatestMatch.Outcome != wantOutcome {
				t.Fatalf("seed=%d step=%d: outcome mismatch before=%q after=%q want=%q",
					seed, step, beforeView.LatestMatch.Outcome, afterView.LatestMatch.Outcome, wantOutcome)
			}
			var evidence map[string]any
			testutil.FailErr(t, "unmarshal after evidence", json.Unmarshal(afterView.LatestMatch.Evidence, &evidence))
			if gotStatus, _ := evidence["status"].(string); gotStatus != wantStatus {
				t.Fatalf("seed=%d step=%d: after status=%q want=%q", seed, step, gotStatus, wantStatus)
			}
		}

		cancelWatch(beforeRec)
		cancelWatch(afterRec)
	}
}

func settleGeneratedWatchStep(
	t *testing.T,
	ctx context.Context,
	database *db.Store,
	q *db.Queries,
	bridge *worker.SessionOutcomeBridge,
	rng *rand.Rand,
	refusals []api.WorkerRoundNextRefused,
	seed int64,
	step, round, action int,
	ts, settledJobID string,
	armWatch func(string) watch.RegisterReceipt,
	cancelWatch func(watch.RegisterReceipt),
	admitRound func(api.WorkerStatus, api.WorkerRoundStartedBy) string,
) (nextActiveJobID string, wantMatch bool, wantOutcome, wantStatus string) {
	t.Helper()
	switch action {
	case 0: // Continuing part: next_round admitted, worker keeps going.
		nextOrd := round + 1
		resObj := api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusPartial),
			NextRound:        nextOrd,
			Summary:          "part delivered",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		}
		resBytes, _ := json.Marshal(resObj)
		_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`,
			string(resBytes), ts, settledJobID)
		testutil.FailErr(t, "update continuing part job", err)
		_, err = q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(ts),
			NextRound: sql.NullInt64{Int64: int64(nextOrd), Valid: true},
			JobID:     settledJobID,
		})
		testutil.FailErr(t, "settle continuing part round", err)

		midRec := armWatch(fmt.Sprintf("s%d-step%d-part-mid", seed, step))
		if midRec.PendingMatches != 0 {
			t.Fatalf("seed=%d step=%d: watch armed after continuing part (before next round row) matched", seed, step)
		}
		cancelWatch(midRec)

		nextStatus := api.WorkerStatusRunning
		if rng.Intn(2) == 0 {
			nextStatus = api.WorkerStatusPending
		}
		nextActiveJobID = admitRound(nextStatus, api.WorkerRoundStartedByContinuation)
		testutil.FailErr(t, "deliver continuing part", bridge.OnWorkerComplete(ctx, settledJobID, resObj))
		return nextActiveJobID, false, "", ""

	case 1: // Refused part: next_refused stopped the worker.
		refusal := refusals[rng.Intn(len(refusals))]
		resObj := api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusPartial),
			NextRefused:      refusal,
			Summary:          "part refused: " + string(refusal),
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		}
		resBytes, _ := json.Marshal(resObj)
		_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`,
			string(resBytes), ts, settledJobID)
		testutil.FailErr(t, "update refused part job", err)
		_, err = q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt:   db.NullString(ts),
			NextRefused: string(refusal),
			JobID:       settledJobID,
		})
		testutil.FailErr(t, "settle refused part round", err)
		testutil.FailErr(t, "deliver refused part", bridge.OnWorkerComplete(ctx, settledJobID, resObj))
		return "", true, "satisfied", string(api.WorkerSummaryStatusPartial)

	case 2: // Complete: worker finished.
		resObj := api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusComplete),
			Summary:          "round complete",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		}
		resBytes, _ := json.Marshal(resObj)
		_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`,
			string(resBytes), ts, settledJobID)
		testutil.FailErr(t, "update complete job", err)
		_, err = q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(ts),
			JobID:     settledJobID,
		})
		testutil.FailErr(t, "settle complete round", err)
		testutil.FailErr(t, "deliver complete", bridge.OnWorkerComplete(ctx, settledJobID, resObj))
		return "", true, "satisfied", string(api.WorkerSummaryStatusComplete)

	default: // Failure: worker failed.
		_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'failed', error = 'worker failed', completed_at = ? WHERE id = ?`,
			ts, settledJobID)
		testutil.FailErr(t, "update failed job", err)
		_, err = q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(ts),
			JobID:     settledJobID,
		})
		testutil.FailErr(t, "settle failed round", err)
		testutil.FailErr(t, "deliver failure", bridge.OnWorkerFailed(ctx, settledJobID, errors.New("worker failed")))
		return "", true, "failed", string(api.WorkerSummaryStatusFailed)
	}
}
