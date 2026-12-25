package toolcontext

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A rule that denies coordination waits for the work it finds under way and no
// longer. Every state is also read by services built anew over the same
// database, as after a restart.
func TestCoordinationRuleHoldsOnceTheWorkHasReachedTheCoordinator(t *testing.T) {
	const coordinator = "coord"
	ctx := t.Context()
	database := testdbfixture.Open(t, "coordination-open.db")
	testdbseed.InsertSession(t, database, coordinator, testdbseed.DefaultProjectID)
	records := workerrecords.New(database)
	queue := worker.NewSQLServices(database, 2).Queue
	actor := workerrecords.Actor{SessionID: coordinator, Role: workerrecords.RoleCoordinator, PrincipalID: coordinator}

	profile := sandbox.ToolProfile{ID: "coordinator", Records: []recordrelations.Kind{recordrelations.SessionKind, recordrelations.CoordinationKind}}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{profile})
	rule := map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	build := func() *Service {
		tasks := worker.NewSQLServices(database, 2).Tasks
		state := workeroutcomes.NewState(workeroutcomes.StatePorts{
			Workers: tasks, WorkerFacts: workeroutcomes.WorkerFactsPort{Records: workerrecords.New(database)},
		})
		service := &Service{}
		service.SetWorkers(tasks, state.WorkerCycleIdle)
		return service
	}
	running := build()
	requireReads := func(state string, want bool) {
		t.Helper()
		for when, service := range map[string]*Service{"while the app runs": running, "after a restart": build()} {
			tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: coordinator, ProjectID: testdbseed.DefaultProjectID}}
			testutil.FailErr(t, state+": bind workers", service.bindWorkerSubtree(ctx, &api.Session{ID: coordinator, ProjectID: testdbseed.DefaultProjectID}, &tc))
			reach, ok := boundary.RecordsReach(ctx, coordinator, profile.ID, rule, nil, recordaccess.Topology(tc))
			if !ok {
				t.Fatalf("%s %s: no reach", state, when)
			}
			if got := reach.AllowedKind(recordrelations.CoordinationKind); got != want {
				t.Errorf("%s %s: reads coordination = %t, want %t", state, when, got, want)
			}
		}
	}
	start := func(name string) {
		t.Helper()
		child := "child-" + name
		testdbseed.InsertSession(t, database, child, testdbseed.DefaultProjectID)
		w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
			Name: name, AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead, ChildSessionID: child,
		})
		testutil.FailErr(t, "create "+name, err)
		_, err = queue.Enqueue(ctx, api.WorkerTask{
			ID: "job-" + name, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: coordinator, ChildSessionID: child,
			AgentType: "repo-researcher", Prompt: "survey", Brief: "survey", ExecutionTarget: api.ExecutionTargetLocal,
			Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		})
		testutil.FailErr(t, "enqueue "+name, err)
		_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-" + name}, w.WorkerID, workerrecords.RoundSpec{
			JobID: "job-" + name, StartedBy: api.WorkerRoundStartedByDispatch, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit "+name, err)
	}

	requireReads("never a worker", false)
	for _, name := range []string{"first", "second"} {
		start(name)
		requireReads(name+" worker queued", true)
		claimed, err := queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim "+name, err)
		requireReads(name+" worker running", true)
		_, err = queue.Complete(ctx, claimed, api.WorkerResult{
			Status: string(api.WorkerSummaryStatusComplete), Provenance: api.WorkerResultProvenanceCompleteLeg,
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", Brief: "surveyed"},
		})
		testutil.FailErr(t, "complete "+name, err)
		requireReads(name+" result not delivered", true)
		testutil.FailErr(t, "deliver "+name, queue.MarkOutcomeDelivered(ctx, "job-"+name))
		requireReads(name+" result delivered", false)
	}
}
