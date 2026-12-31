package loopwake

import (
	"context"
	"maps"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerClaimsRecoverAcrossAdmissionAndSettlement(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "restart.db")
	database := testdbfixture.OpenPath(t, path)
	const session = "parent"
	const project = testdbseed.DefaultProjectID
	testdbseed.InsertSession(t, database, session, project)
	wait := &awaitstore.Store{DB: database}
	lease, err := wait.Arm(ctx, awaitstore.Lease{SessionID: session, ProjectID: project, ToolCallID: "wait", ProfileID: "implement", UntilComplete: true, Conditions: []awaitstore.Condition{{Kind: awaitstore.AllWorkersIdle}}})
	testutil.FailErr(t, "arm", err)
	var workers []workeroutcomes.WorkerReading
	var results []api.WorkerResultRef
	want := awaitstore.BatchClaims{}
	for index := range 3 {
		ref := api.WorkerResultRef{JobID: uuid.NewString(), Attempt: index + 1, ResultID: uuid.NewString()}
		attemptID := uuid.NewString()
		_, err := database.ExecContext(ctx, `INSERT INTO worker_jobs(id,project_id,parent_session_id,agent_type,status,prompt,brief,created_at) VALUES(?,?,?,'researcher','complete','inspect','report',CURRENT_TIMESTAMP)`, ref.JobID, project, session)
		testutil.FailErr(t, "commit job", err)
		_, err = database.ExecContext(ctx, `INSERT INTO worker_attempts(id,worker_job_id,attempt,claim_token,status,started_at) VALUES(?,?,?,?,'succeeded',CURRENT_TIMESTAMP)`, attemptID, ref.JobID, ref.Attempt, uuid.NewString())
		testutil.FailErr(t, "claim", err)
		_, err = database.ExecContext(ctx, `INSERT INTO worker_results(id,worker_job_id,worker_attempt_id,status,created_at) VALUES(?,?,?,'complete',CURRENT_TIMESTAMP)`, ref.ResultID, ref.JobID, attemptID)
		testutil.FailErr(t, "commit result", err)
		_, err = database.ExecContext(ctx, `INSERT INTO worker_outcome_deliveries(worker_job_id,delivered_at) VALUES(?,CURRENT_TIMESTAMP)`, ref.JobID)
		testutil.FailErr(t, "record producer delivery", err)
		workers = append(workers, workeroutcomes.WorkerReading{UnaccountedJobs: []string{ref.JobID}})
		results = append(results, ref)
		want[awaitstore.WorkerClaim{JobID: ref.JobID, Attempt: ref.Attempt}] = struct{}{}
	}
	won, err := wait.SettleLease(ctx, lease.ID, "resolved", awaitstore.Condition{Kind: awaitstore.AllWorkersIdle, Outcome: "satisfied"})
	if err != nil || !won {
		t.Fatalf("lease winner %v %v", won, err)
	}
	boot := func() (*LoopEngine, awaitstore.BatchClaims) {
		testutil.FailErr(t, "close at durable boundary", database.Close())
		database = testdbfixture.OpenPath(t, path)
		wait = &awaitstore.Store{DB: database}
		loop := NewLoopEngine()
		loop.Subscriptions.SetWaitStore(wait)
		projection := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Presentation: store.NewSQL(database).WorkerPresentation})
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: session, ProjectID: project}, nil
		}
		deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{Known: true, Workers: workers}, nil
		}
		deps.ObserveCompletion = projection.ObserveCompletion
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		queued := awaitstore.BatchClaims{}
		deps.QueueInform = func(_ context.Context, _ string, id anchor.ID, env anchor.Envelope) {
			if id == anchor.WorkerTaskFinished {
				key := awaitstore.WorkerClaim{JobID: env.Subject, Attempt: env.WorkerAttempt}
				if _, duplicate := queued[key]; duplicate {
					t.Errorf("duplicate recovery %+v", key)
				}
				queued[key] = struct{}{}
			}
		}
		loop.SetDeps(deps)
		// Stop at dispatch so each restart observes exactly the durable boundary.
		loop.Admission.BeginPromptExecution(ctx, session)
		t.Cleanup(func() { loop.ForgetSession(context.Background(), session) })
		testutil.FailErr(t, "recover", RecoverWaitLeases(ctx, loop.Subscriptions, wait))
		return loop, queued
	}
	before, kicks := boot()
	winner, ok := before.Deliveries.waitWinner(session)
	if !ok || len(kicks) != 0 {
		t.Fatalf("pending resume %v, independent kicks %v", ok, kicks)
	}
	entry := &activeBatchResume{leaseID: lease.ID, winner: winner}
	testutil.FailErr(t, "admit recovered lease", before.Deliveries.markWaitWinnerDelivered(ctx, session, winner, entry))
	_, claims := before.Deliveries.BatchSnapshot(session, lease.ID)
	if !maps.Equal(claims, want) {
		t.Fatalf("recovered winner claims %v, want %v", claims, want)
	}
	_, reissued := boot()
	if !maps.Equal(reissued, want) {
		t.Fatalf("admission retired claims %v, want %v", reissued, want)
	}
	repository := store.NewSQL(database)
	turn, err := repository.Turns.BeginTurn(ctx, store.TurnStart{SessionID: session, ProjectID: project, Origin: store.TurnOriginLoopWake, InputJSON: "{}"})
	testutil.FailErr(t, "start own notice turn", err)
	var notices []string
	for _, ref := range results[1:] {
		msg := api.Message{ID: uuid.NewString(), Role: api.MessageRoleUser, Kind: api.MessageKindHostKick, Origin: api.MessageOriginHost, Content: "worker result", ContentParts: []api.MessageContentPart{{Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, Content: "worker result", Source: api.ContentSourceWorkerResultData}}}
		_, err := repository.Transcript.AppendWorkerNotice(ctx, session, msg, ref)
		testutil.FailErr(t, "commit notice", err)
		notices = append(notices, msg.ID)
		delete(want, awaitstore.WorkerClaim{JobID: ref.JobID, Attempt: ref.Attempt})
	}
	committed, err := repository.Turns.SettleModelOutput(ctx, store.ModelOutput{ID: uuid.NewString(), TurnAttemptID: turn.Attempt.ID, SessionID: session, Iteration: 1, MessageID: uuid.NewString(), Content: "done", WorkerNotices: notices})
	testutil.FailErr(t, "settle subset", err)
	_, remaining := boot()
	restored := store.NewSQL(database)
	_, err = restored.Turns.SettleModelOutput(ctx, committed)
	testutil.FailErr(t, "replay exact output after restart", err)
	committed.WorkerNotices = nil
	if _, err = restored.Turns.SettleModelOutput(ctx, committed); err == nil {
		t.Fatal("replay lost retained claims")
	}
	if !maps.Equal(want, remaining) {
		t.Fatalf("restart after output reissued %v, want %v", remaining, want)
	}
	// The next request shows the last result by its summary alone. A stop before
	// its answer is stored raises the result again; a stop after it does not.
	restored = store.NewSQL(database)
	summary := api.Message{ID: uuid.NewString(), Role: api.MessageRoleTool, Content: "worker result", WorkerSummary: &api.WorkerSummaryMeta{WorkerID: results[0].JobID, ResultHandle: results[0].ResultID, AgentType: "researcher", Status: api.WorkerSummaryStatusComplete}}
	testutil.FailErr(t, "store the shown summary", restored.Transcript.AppendMessages(ctx, session, api.Message{ID: committed.MessageID, Role: api.MessageRoleAssistant, Content: committed.Content}, summary))
	if _, unanswered := boot(); !maps.Equal(want, unanswered) {
		t.Fatalf("restart before the answer was stored reissued %v, want %v", unanswered, want)
	}
	answer := store.ModelOutput{ID: uuid.NewString(), TurnAttemptID: turn.Attempt.ID, SessionID: session, Iteration: 2, MessageID: uuid.NewString(), Content: "seen", WorkerSummaries: []string{summary.ID}}
	_, err = store.NewSQL(database).Turns.SettleModelOutput(ctx, answer)
	testutil.FailErr(t, "settle the answer", err)
	if _, repeated := boot(); len(repeated) != 0 {
		t.Fatalf("restart reissued shown results %v", repeated)
	}
}
