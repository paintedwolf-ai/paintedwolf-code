package session_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// coordinationRule answers as one approval rule on coordination records.
type coordinationRule struct {
	hitl.ApprovalGate
	effect string
}

func (r coordinationRule) Evaluate(_ context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	switch {
	case action.Resources.ApprovalSubject != string(recordrelations.CoordinationKind):
		return nil, nil
	case r.effect == "deny":
		return &hitl.ApprovalResult{Denied: true}, nil
	default:
		return &hitl.ApprovalResult{Decision: &gate.Decision{}}, nil
	}
}

// A rule on coordination, denying or asking, waits for the work it finds under
// way and no longer. Every state is also read by a host built anew over the same database,
// as after a restart.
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
	build := func() *session.Host {
		services := worker.NewSQLServices(database, 2)
		host := session.NewHost(sessionstore.NewSQL(database), session.Models{Limits: settings.DefaultSessionLimits()}, nil)
		host.SetWorkerQueue(services.Tasks, services.Queue, services.Investigations, services.Queue.Branches)
		host.SetWorkerFacts(workeroutcomes.WorkerFactsPort{Records: workerrecords.New(database)})
		return host
	}
	running := build()
	requireReads := func(state string, want bool) {
		t.Helper()
		for when, host := range map[string]*session.Host{"while the app runs": running, "after a restart": build()} {
			step := state + " " + when
			tc, err := host.ToolContext.Build(ctx, &api.Session{ID: coordinator, ProjectID: testdbseed.DefaultProjectID}, profile.ID, inject.Machine{})
			testutil.FailErr(t, step+": build the tool context", err)
			testutil.FailErr(t, step+": bind the records", tc.Host.BindRecords(ctx, &tc))
			tc.Host.RecordsApprovalGate = coordinationRule{effect: "deny"}
			reach, err := recordaccess.Reach(ctx, tc, boundary)
			testutil.FailErr(t, step+": decide under a denying rule", err)
			if got := reach.AllowedKind(recordrelations.CoordinationKind); got != want {
				t.Errorf("%s: reads coordination = %t, want %t", step, got, want)
			}
			tc.Host.RecordsApprovalGate = coordinationRule{effect: "ask"}
			asked, err := recordaccess.Reach(ctx, tc, boundary)
			testutil.FailErr(t, step+": decide under an asking rule", err)
			if got := asked.NeedsApproval(recordrelations.CoordinationKind); got == want {
				t.Errorf("%s: a read asks the person = %t, want %t", step, got, !want)
			}
		}
	}
	start := func(name string) {
		t.Helper()
		child := "child-" + name
		testdbseed.InsertChildSession(t, database, child, coordinator)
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
