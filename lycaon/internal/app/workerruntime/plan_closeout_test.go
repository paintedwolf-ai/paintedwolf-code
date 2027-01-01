package workerruntime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// A session's closeout waits for its planned workers: an unstarted planned
// worker holds it, and withdrawing that worker releases it. The settlement
// hooks leave a plan with no workflow run alone.
func TestPlanCloseoutWaitsForPlannedWorkers(t *testing.T) {
	database := testdbfixture.Open(t, "plan-closeout.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	runtime := New(database, nil, worker.WorkersConfig{})
	runtime.Plan = plantest.New(t, plantest.Deps(runtime.Records))
	actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
	complete := func() bool {
		t.Helper()
		ok, err := runtime.PlanCloseoutComplete(t.Context(), "parent")
		testutil.FailErr(t, "plan closeout", err)
		return ok
	}

	if !complete() {
		t.Fatal("a session with nothing planned is not closed out")
	}
	planned, err := runtime.Records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "plan"}, workerrecords.WorkerSpec{
		Name: "leg", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
		WorkflowWorkID: "leg", BlueprintPath: ".lycaon/plans/p.md",
	})
	testutil.FailErr(t, "plan worker", err)
	if complete() {
		t.Fatal("an unstarted planned worker did not hold closeout")
	}

	// Neither settlement hook has a workflow run to advance yet.
	runtime.NotifyPromotedTask(t.Context(), api.WorkerTask{ParentSessionID: "parent"})
	testutil.FailErr(t, "scan closeout", runtime.OnScanCloseout(t.Context(), api.CodeScan{SessionID: "parent"}))
	if complete() {
		t.Fatal("a settlement hook closed out an unsettled plan")
	}

	_, err = runtime.Records.Close(t.Context(), actor, workerrecords.Op{ID: "withdraw"}, planned.WorkerID, "withdrawn")
	testutil.FailErr(t, "withdraw", err)
	if !complete() {
		t.Fatal("withdrawing the planned worker did not release closeout")
	}
	runtime.NotifySettledPlanCloseout(t.Context(), "parent")
}

// The workflow moves on when its last planned worker completes, whether the
// engine advances it at once or hands the step to its retry queue.
func TestLastPlannedWorkerAdvancesItsWorkflow(t *testing.T) {
	for name, retried := range map[string]bool{"at once": false, "through the retry queue": true} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			database := testdbfixture.Open(t, "plan-advance.db")
			dir := t.TempDir()
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, dir)
			sessions := store.NewSQL(database)
			sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			runtime := New(database, nil, worker.WorkersConfig{})
			plan := plantest.Deps(runtime.Records)
			plan.Jobs = runtime.Tasks
			runtime.Plan = plantest.New(t, plan)
			runtime.Queue.SetRoundDeliveryHooks(runtime.roundCriteriaOutcomes, runtime.NotifySettledPlanCloseout)

			manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
				ID: "delegated", Version: "1.0.0",
				Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
				PhaseDefs: []workflowdef.PhaseDef{
					{ID: "work", CompleteWhen: "delegation_closeout_complete", Next: "review"},
					{ID: "review"},
				},
			})
			manager := workflow.NewManager(workflowpersistence.New(database), sessions,
				workflowdef.NewRegistry(map[string]workflowdef.Manifest{workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest}), nil)
			workflowtest.WireBlueprintDeps(manager, dir)
			// A session without planned workers counts as settled, so the start is held until both are planned.
			planned := false
			registry, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{PlanCloseout: func(ctx context.Context, sessionID string) (bool, error) {
				if !planned {
					return false, nil
				}
				return runtime.PlanCloseoutComplete(ctx, sessionID)
			}})
			testutil.FailErr(t, "conditions", err)
			manager.SetConditionRegistry(registry)
			deps := Dependencies{Workflows: &workflows.Runtime{Manager: manager}}
			var queued []func(context.Context) error
			if retried {
				deps.Retry = func(_ context.Context, _ string, step func(context.Context) error) { queued = append(queued, step) }
			}
			runtime.SetDependencies(deps)

			run, err := manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: manifest.ID, WorkflowVersion: manifest.Version})
			testutil.FailErr(t, "start workflow", err)
			actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
			finish := map[string]func(){}
			for _, leg := range []string{"first", "last"} {
				created, err := runtime.Records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-" + leg}, workerrecords.WorkerSpec{
					Name: leg, AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead, Criteria: []string{"job:complete"},
					WorkflowRunID: run.ID, WorkflowPhase: "work", WorkflowWorkID: leg,
				})
				testutil.FailErr(t, "plan worker", err)
				jobID, err := runtime.Queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
					ParentSessionID: sess.ID, AgentType: "repo-researcher", Prompt: "p", Brief: "b", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue", err)
				_, err = runtime.Records.AdmitRound(ctx, actor, workerrecords.Op{ID: "round-" + leg}, created.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
				testutil.FailErr(t, "admit round", err)
				claimed, err := runtime.Queue.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
				testutil.FailErr(t, "claim", err)
				finish[leg] = func() {
					t.Helper()
					won, err := runtime.Queue.Complete(ctx, claimed, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete), Summary: "done"})
					testutil.FailErr(t, "complete", err)
					if !won {
						t.Fatal("completion lost its claim")
					}
				}
			}
			planned = true
			phase := func() string {
				t.Helper()
				current, err := manager.Store.Runs.Get(ctx, run.ID)
				testutil.FailErr(t, "read run", err)
				return current.CurrentPhase
			}

			finish["first"]()
			if got := phase(); got != "work" || len(queued) != 0 {
				t.Fatalf("phase %q with %d queued steps while a planned worker still runs", got, len(queued))
			}
			finish["last"]()
			if retried {
				if got := phase(); got != "work" || len(queued) != 1 {
					t.Fatalf("phase %q with %d queued steps, want the step left to the retry queue", got, len(queued))
				}
				testutil.FailErr(t, "queued step", queued[0](ctx))
			}
			if got := phase(); got != "review" {
				t.Fatalf("phase = %q after the last planned worker completed, want review", got)
			}

			// A run deleted meanwhile has nothing to advance, so its step is not tried again.
			if retried {
				runtime.OnPlanCloseout(ctx, sess.ID, "deleted-run")
				testutil.FailErr(t, "step of a deleted run", queued[1](ctx))
			}
		})
	}
}

// A delivering round is judged against its worker's typed criteria, and the
// outcomes are what its result records.
func TestDeliveringRoundRecordsItsCriteriaOutcomes(t *testing.T) {
	database := testdbfixture.Open(t, "round-criteria.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	runtime := New(database, nil, worker.WorkersConfig{})
	runtime.Plan = plantest.New(t, plantest.Deps(runtime.Records))
	actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
	created, err := runtime.Records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "leg", AgentType: "implementer", ScopeMode: workerrecords.ScopeRead, Criteria: []string{"job:complete", "summary:present"},
	})
	testutil.FailErr(t, "create worker", err)
	jobID, err := runtime.Queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent", AgentType: "implementer", Prompt: "p", Brief: "b", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	_, err = runtime.Records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "round"}, created.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)

	task := &api.WorkerTask{ID: jobID, ParentSessionID: "parent"}
	got := runtime.roundCriteriaOutcomes(t.Context(), task, true, "", worker.RoundChanges{}, nil)
	want := workerrecords.EncodeCriteriaOutcomes([]workerrecords.CriterionOutcome{
		{Criterion: "job:complete", Passed: true},
		{Criterion: "summary:present", Detail: "summary_empty"},
	})
	if got != want {
		t.Fatalf("outcomes = %s, want %s", got, want)
	}
	if none := runtime.roundCriteriaOutcomes(t.Context(), &api.WorkerTask{ID: "no-such-job", ParentSessionID: "parent"}, true, "", worker.RoundChanges{}, nil); none != workerrecords.EncodeCriteriaOutcomes(nil) {
		t.Fatalf("a job of no worker produced outcomes %s", none)
	}
}

// What a person edits in the project while a worker runs is not the worker's work.
func TestAPersonsEditMeetsNoWorkersCriterion(t *testing.T) {
	database := testdbfixture.Open(t, "round-person.db")
	project := t.TempDir()
	edited := filepath.Join(project, "edited.txt")
	testutil.FailErr(t, "write the file", os.WriteFile(edited, []byte("before\n"), 0o600))
	gittest.InitCommit(t, project, "baseline")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, project)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	runtime := New(database, nil, worker.WorkersConfig{})
	plan := plantest.Deps(runtime.Records)
	plan.Jobs = runtime.Tasks
	runtime.Plan = plantest.New(t, plan)
	runtime.Queue.SetRoundDeliveryHooks(runtime.roundCriteriaOutcomes, runtime.NotifySettledPlanCloseout)
	actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
	created, err := runtime.Records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "leg", AgentType: "implementer", ScopeMode: workerrecords.ScopeRead, Criteria: []string{"file:modified:edited.txt"},
	})
	testutil.FailErr(t, "create worker", err)
	jobID, err := runtime.Queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent", AgentType: "implementer", Prompt: "p", Brief: "b", ExecutionTarget: api.ExecutionTargetLocal, WorkspacePath: project,
	})
	testutil.FailErr(t, "enqueue", err)
	_, err = runtime.Records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "round"}, created.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	claimed, err := runtime.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	testutil.FailErr(t, "the person edits", os.WriteFile(edited, []byte("after\n"), 0o600))
	won, err := runtime.Queue.Complete(t.Context(), claimed, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete), Summary: "done"})
	testutil.FailErr(t, "complete", err)
	if !won {
		t.Fatal("completion lost its claim")
	}
	results, err := runtime.Records.Dispositions(t.Context(), actor, created.WorkerID)
	testutil.FailErr(t, "read the result", err)
	if len(results) != 1 || len(results[0].CriteriaOutcomes) != 1 || results[0].CriteriaOutcomes[0].Passed {
		t.Fatalf("the worker was credited with the person's edit: %+v", results)
	}
}
