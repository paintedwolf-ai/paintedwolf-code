package workertopology_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDispatchUnitEnforcesCoordinationGateAndPreservesAdmittedWork(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "topology-coord-gate.db")
	const sessionID = "coord-topo-gate"
	const runID = "wf-run-gate"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	insertWorkflowRun(t, sqlDB, runID, sessionID)

	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 8)
	queue, tasks := services.Queue, services.Tasks
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
	rt := workertopology.New(records, queue, tasks)

	denied, asks := false, false
	var backendErr error
	rt.StartedByPerson = func(context.Context, string) (bool, error) { return false, backendErr }
	profiles := map[string]bool{"coordinator": true, "explore_readonly": true}
	rt.ResolveCallerProfile = func(context.Context, string) (string, bool) { return "coordinator", true }
	rt.CoordinationGate = &workeradmission.CoordinationRecordsGate{
		ProfileAllowsCoordination: func(_ context.Context, _, profileID string) (bool, bool) {
			allowed, ok := profiles[profileID]
			return allowed, ok
		},
		ResolveAgentProfile: func(agentType string) (string, bool) {
			if agentType == "path-explorer" {
				return "explore_readonly", true
			}
			return "", false
		},
		CheckRule: func(context.Context, string, string, string) (*workeradmission.CoordinationRule, error) {
			if backendErr != nil {
				return nil, backendErr
			}
			if !denied && !asks {
				return nil, nil
			}
			return &workeradmission.CoordinationRule{
				Asks:    !denied,
				Pattern: "coordination",
				UnitID:  "approvals/rules/deny-coordination",
				Scope:   "project",
			}, nil
		},
	}

	ctx := t.Context()
	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: runID,
		Pattern:       orchestration.TopologyFanOut,
	}, []orchestration.TopologyUnit{
		{ID: "u-1", WorkID: "leg-1", AgentType: "path-explorer", Prompt: "Scan A", Phase: "triage"},
		{ID: "u-2", WorkID: "leg-2", AgentType: "path-explorer", Prompt: "Scan B", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	// 1. First unit dispatches cleanly before the deny rule appears.
	dispatched, err := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "dispatch leg-1", err)
	if dispatched.JobID == "" {
		t.Fatal("leg-1 dispatched without a job ID")
	}

	// 2. Enable coordination deny rule: second topology unit is refused with
	//    COORDINATION_RECORDS_DENIED and leaves queue, rounds, and unit state untouched.
	denied = true
	_, err = rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != policycode.CoordinationRecordsDenied {
		t.Fatalf("DispatchUnit under deny = %v, want %s", err, policycode.CoordinationRecordsDenied)
	}
	u2, err := rt.GetUnit(ctx, batch.ID, units[1].ID)
	testutil.FailErr(t, "GetUnit leg-2 after deny", err)
	if u2.JobID != "" || u2.Status != api.LegStatusPending {
		t.Fatalf("refused unit mutated: %+v", u2)
	}
	coordActor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	u2Rounds, err := records.Rounds(ctx, coordActor, units[1].WorkerID)
	testutil.FailErr(t, "Rounds leg-2", err)
	if len(u2Rounds) != 0 {
		t.Fatalf("refused unit admitted %d rounds, want 0", len(u2Rounds))
	}

	// 3. Approval backend error fails closed as ErrCoordinationAuthorityUnavailable
	//    (not COORDINATION_RECORDS_DENIED).
	denied = false
	backendErr = errors.New("approval backend offline")
	_, err = rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	if !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) || errors.As(err, &rej) {
		t.Fatalf("DispatchUnit backend err = %v, want ErrCoordinationAuthorityUnavailable (not ToolReject)", err)
	}
	backendErr = nil

	// 4. Worker profile omitting coordination is refused with COORDINATION_RECORDS_PROFILE_REQUIRED.
	profiles["explore_readonly"] = false
	_, err = rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	if !errors.As(err, &rej) || rej.Code != policycode.CoordinationRecordsProfileRequired {
		t.Fatalf("DispatchUnit profile omission = %v, want %s", err, policycode.CoordinationRecordsProfileRequired)
	}
	profiles["explore_readonly"] = true

	// A rule that asks is answered by the person's start alone.
	asks = true
	_, err = rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	var failure *orchestration.RunFailure
	if !errors.As(err, &failure) || failure.Code != orchestration.RunFailureCodeStartNotAsked {
		t.Fatalf("DispatchUnit under a rule that asks and with no person = %v, want %s", err, orchestration.RunFailureCodeStartNotAsked)
	}

	// 5. Missing gate, missing resolver, and failed resolution (even with a nonempty
	//    profile string) all fail closed with ErrCoordinationAuthorityUnavailable and zero mutation.
	savedGate, savedResolver := rt.CoordinationGate, rt.ResolveCallerProfile
	rt.CoordinationGate = nil
	if _, err := rt.DispatchUnit(ctx, batch.ID, units[1].ID); !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("DispatchUnit nil gate = %v, want ErrCoordinationAuthorityUnavailable", err)
	}
	rt.CoordinationGate = savedGate
	rt.ResolveCallerProfile = nil
	if _, err := rt.DispatchUnit(ctx, batch.ID, units[1].ID); !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("DispatchUnit nil resolver = %v, want ErrCoordinationAuthorityUnavailable", err)
	}
	rt.ResolveCallerProfile = func(context.Context, string) (string, bool) { return "coordinator", false }
	if _, err := rt.DispatchUnit(ctx, batch.ID, units[1].ID); !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("DispatchUnit nonempty unresolved profile = %v, want ErrCoordinationAuthorityUnavailable", err)
	}
	u2After, err := rt.GetUnit(ctx, batch.ID, units[1].ID)
	testutil.FailErr(t, "GetUnit leg-2 after fail-closed checks", err)
	if u2After.JobID != "" || u2After.Status != api.LegStatusPending {
		t.Fatalf("fail-closed checks mutated leg-2: %+v", u2After)
	}
	u2RoundsAfter, err := records.Rounds(ctx, coordActor, units[1].WorkerID)
	testutil.FailErr(t, "Rounds leg-2 after fail-closed checks", err)
	if len(u2RoundsAfter) != 0 {
		t.Fatalf("fail-closed checks admitted %d rounds, want 0", len(u2RoundsAfter))
	}
	rt.ResolveCallerProfile = savedResolver

	// 6. Already-admitted leg-1 finishes cleanly even while deny rule is active (or gate unavailable).
	denied = true
	rt.CoordinationGate = nil
	claimed, err := queue.ClaimNext(ctx, worker.ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ClaimedBy:       "topology-fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim admitted leg-1 under deny", err)
	if claimed == nil || claimed.ID != dispatched.JobID {
		t.Fatalf("claimed = %+v, want job %s", claimed, dispatched.JobID)
	}
	ok, err := queue.Complete(ctx, claimed, api.WorkerResult{
		Status:  "complete",
		Summary: "Authorized leg-1 findings.",
	})
	testutil.FailErr(t, "complete admitted leg-1 under deny", err)
	if !ok {
		t.Fatal("complete admitted leg-1 returned settled=false")
	}
	settled, err := rt.GetUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "get settled leg-1", err)
	if settled.Status != api.LegStatusComplete || settled.Summary != "Authorized leg-1 findings." {
		t.Fatalf("admitted leg-1 settlement = %+v, want complete with findings", settled)
	}
}
