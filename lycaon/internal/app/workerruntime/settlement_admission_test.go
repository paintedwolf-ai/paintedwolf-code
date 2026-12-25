package workerruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubWorkflowRuns struct{ err error }

func (s stubWorkflowRuns) AssertRunnable(context.Context, string) error { return s.err }

type fixedSpendLimits struct{ ceilingUSD float64 }

func (l fixedSpendLimits) Effective(context.Context, *wire.Session) settings.SessionLimits {
	return settings.SessionLimits{SpendCeilingEnabled: true, SessionSpendCeilingUSD: l.ceilingUSD}
}

type fixedSpendCosts struct{ spentUSD float64 }

func (c fixedSpendCosts) Summary(context.Context, wire.CostScope, string, string) (wire.CostSummary, error) {
	return wire.CostSummary{
		EstimatedNanoUsd: int64(c.spentUSD * 1e9),
		EstimateCoverage: wire.CostEstimateComplete,
	}, nil
}
func (fixedSpendCosts) ClaimSpendWarning(context.Context, string, float64) (bool, error) {
	return false, nil
}
func (fixedSpendCosts) ClearSpendWarning(context.Context, string) error { return nil }

type approvedBlueprints struct{ approved bool }

func (a approvedBlueprints) IsApproved(context.Context, string, string) (bool, error) {
	return a.approved, nil
}

type unapprovedBlueprints struct{}

func (unapprovedBlueprints) IsApproved(context.Context, string, string) (bool, error) {
	return false, nil
}

const coordinatorProfile = "coordinator"

// allowCoordination lets the coordinator and every worker hold coordination.
func allowCoordination(rt *Runtime) {
	rt.Topology.CoordinationGate = admissiontest.Allow()
	rt.Topology.ResolveCallerProfile = func(context.Context, string) (string, bool) { return coordinatorProfile, true }
}

// withdrawCoordination takes the kind from one profile and leaves the others.
func withdrawCoordination(profile string) func(*workeradmission.CoordinationRecordsGate) {
	return func(gate *workeradmission.CoordinationRecordsGate) {
		gate.ProfileAllowsCoordination = func(_ context.Context, _, asked string) (bool, bool) { return asked != profile, true }
	}
}

func denyCoordination(gate *workeradmission.CoordinationRecordsGate) {
	gate.CheckRuleDenial = func(context.Context, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
		return &workeradmission.CoordinationRuleDenial{}, nil
	}
}

func TestCheckSettlementAdmission(t *testing.T) {
	database := testdbfixture.Open(t, "settlement-admission.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	rt := New(database, nil, worker.WorkersConfig{})
	allowCoordination(rt)
	actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}

	// Without Plan wired, admission passes cleanly.
	ref, err := rt.checkSettlementAdmission(t.Context(), worker.SettlementAdmissionRequest{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: "missing",
	})
	if err != nil || ref != "" {
		t.Fatalf("without plan = (%q, %v), want none", ref, err)
	}

	deps := plantest.Deps(rt.Records)
	deps.Approvals = unapprovedBlueprints{}
	rt.Plan = plantest.New(t, deps)

	// Unbound worker passes admission.
	w, err := rt.Records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create-plain"}, workerrecords.WorkerSpec{
		Name: "plain", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "create plain worker", err)
	ref, err = rt.checkSettlementAdmission(t.Context(), worker.SettlementAdmissionRequest{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: w.WorkerID, ScopeMode: workerrecords.ScopeWrite,
	})
	if err != nil || ref != "" {
		t.Fatalf("plain worker = (%q, %v), want none", ref, err)
	}

	// A rule that denies coordination refuses the same round, and rules that
	// cannot be read are an error, not a refusal.
	plain := worker.SettlementAdmissionRequest{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: w.WorkerID, ScopeMode: workerrecords.ScopeWrite,
	}
	denyCoordination(rt.Topology.CoordinationGate)
	ref, err = rt.checkSettlementAdmission(t.Context(), plain)
	if err != nil || ref != wire.WorkerRoundNextRefusedCoordinationDenied {
		t.Fatalf("denied coordination = (%q, %v), want coordination_denied", ref, err)
	}
	unread := errors.New("approvals unreadable")
	rt.Topology.CoordinationGate.CheckRuleDenial = func(context.Context, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
		return nil, unread
	}
	ref, err = rt.checkSettlementAdmission(t.Context(), plain)
	if !errors.Is(err, unread) || ref != "" {
		t.Fatalf("unreadable rules = (%q, %v), want (%q, %v)", ref, err, "", unread)
	}
	// So is a coordinator whose profile cannot be resolved.
	allowCoordination(rt)
	rt.Topology.ResolveCallerProfile = func(context.Context, string) (string, bool) { return "", false }
	ref, err = rt.checkSettlementAdmission(t.Context(), plain)
	if !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) || ref != "" {
		t.Fatalf("unresolved coordinator profile = (%q, %v), want an unavailable authority", ref, err)
	}
	allowCoordination(rt)

	// Blueprint worker whose approval is missing is refused with approval_withdrawn.
	bp, err := rt.Records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create-bp"}, workerrecords.WorkerSpec{
		Name: "bp", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
		BlueprintPath: ".paintedwolf/plans/missing.md",
	})
	testutil.FailErr(t, "create blueprint worker", err)
	ref, err = rt.checkSettlementAdmission(t.Context(), worker.SettlementAdmissionRequest{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: bp.WorkerID, ScopeMode: workerrecords.ScopeWrite,
	})
	if err != nil || ref != wire.WorkerRoundNextRefusedApprovalWithdrawn {
		t.Fatalf("unapproved blueprint worker = (%q, %v), want approval_withdrawn", ref, err)
	}

	// Missing worker propagates error instead of recording a refusal.
	ref, err = rt.checkSettlementAdmission(t.Context(), worker.SettlementAdmissionRequest{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: "no-such-worker",
	})
	if err == nil || ref != "" {
		t.Fatalf("missing worker = (%q, %v), want error", ref, err)
	}
	// Infrastructure error from workflow run check propagates instead of recording a refusal.
	deps2 := plantest.Deps(rt.Records)
	dbErr := errors.New("database locked")
	deps2.Runs = stubWorkflowRuns{err: dbErr}
	rt.Plan = plantest.New(t, deps2)
	testdbseed.InsertWorkflowRun(t, database, "run-err", "parent", testdbseed.DefaultProjectID)
	wfW, err := rt.Records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create-wf-err"}, workerrecords.WorkerSpec{
		Name: "wf-err", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, WorkflowRunID: "run-err",
	})
	testutil.FailErr(t, "create workflow worker", err)
	ref, err = rt.checkSettlementAdmission(t.Context(), worker.SettlementAdmissionRequest{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: wfW.WorkerID,
		ScopeMode: workerrecords.ScopeWrite, WorkflowRunID: "run-err",
	})
	if !errors.Is(err, dbErr) || ref != "" {
		t.Fatalf("storage error = (%q, %v), want (%q, %v)", ref, err, "", dbErr)
	}
}

// Invariant I19: runs real checkSettlementAdmission from inside CompleteJob
// while the completion holds the SQLite writer transaction. What a round was
// started under may change while it runs; its settlement goes by what holds then.
func TestCompleteJobThroughRealCheckSettlementAdmission(t *testing.T) {
	cases := []struct {
		name        string
		spentUSD    float64
		ceilingUSD  float64
		approved    bool
		duringRound func(*workeradmission.CoordinationRecordsGate)
		wantNext    bool
		wantRefused wire.WorkerRoundNextRefused
	}{
		{
			name:        "spend_limit_reached_refuses_inside_complete_job",
			spentUSD:    5.0,
			ceilingUSD:  5.0,
			approved:    true,
			wantNext:    false,
			wantRefused: wire.WorkerRoundNextRefusedSpendLimit,
		},
		{
			name:        "planned_worker_approval_withdrawn_refuses_inside_complete_job",
			spentUSD:    1.0,
			ceilingUSD:  5.0,
			approved:    false,
			wantNext:    false,
			wantRefused: wire.WorkerRoundNextRefusedApprovalWithdrawn,
		},
		{
			name:        "planned_worker_approved_under_spend_admits_next_round",
			spentUSD:    1.0,
			ceilingUSD:  5.0,
			approved:    true,
			wantNext:    true,
			wantRefused: "",
		},
		{
			name:        "worker_profile_loses_coordination_during_round",
			spentUSD:    1.0,
			ceilingUSD:  5.0,
			approved:    true,
			duringRound: withdrawCoordination("worker"),
			wantRefused: wire.WorkerRoundNextRefusedCoordinationProfileRequired,
		},
		{
			name:        "coordinator_profile_loses_coordination_during_round",
			spentUSD:    1.0,
			ceilingUSD:  5.0,
			approved:    true,
			duringRound: withdrawCoordination(coordinatorProfile),
			wantRefused: wire.WorkerRoundNextRefusedCoordinationProfileRequired,
		},
		{
			name:        "rule_denies_coordination_during_round",
			spentUSD:    1.0,
			ceilingUSD:  5.0,
			approved:    true,
			duringRound: denyCoordination,
			wantRefused: wire.WorkerRoundNextRefusedCoordinationDenied,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			database := testdbfixture.Open(t, "real-settlement-admission.db")
			testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-1", t.TempDir())
			testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
			now := timelayout.Format(time.Now().UTC())
			_, err := database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
				VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'parent', 'implementer', ?, ?, ?, 'parent', NULL)`,
				testdbseed.DefaultProjectID, now, now, now)
			testutil.FailErr(t, "insert child session", err)

			repos := sessionstore.NewSQL(database)
			spendSvc := spendguard.New(repos.Sessions, fixedSpendLimits{ceilingUSD: tc.ceilingUSD}, fixedSpendCosts{spentUSD: tc.spentUSD})
			rt := New(database, nil, worker.WorkersConfig{})
			allowCoordination(rt)
			rt.SetDependencies(Dependencies{
				Storage: persistence.Runtime{
					Database: database,
					Sessions: repos,
				},
				Sessions: &sessions.Runtime{
					Manager: &session.Host{
						Submissions: &submissions.Service{Spend: spendSvc},
					},
				},
			})

			deps := plantest.Deps(rt.Records)
			deps.Approvals = approvedBlueprints{approved: tc.approved}
			rt.Plan = plantest.New(t, deps)
			worker.SetSettlementContinuation(rt.Queue, rt.Records, rt.checkSettlementAdmission)

			actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
			bp, err := rt.Records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create-bp"}, workerrecords.WorkerSpec{
				Name: "planned-w", AgentType: "implementer", ScopeMode: workerrecords.ScopeRead, ChildSessionID: "child",
				Charter: wire.WorkerTaskCharter{Goal: "Implement the parser"}, BlueprintPath: ".paintedwolf/plans/parser.md",
			})
			testutil.FailErr(t, "create planned worker", err)

			_, err = rt.Queue.Enqueue(t.Context(), wire.WorkerTask{
				ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "parent", ChildSessionID: "child",
				AgentType: "implementer", Prompt: "round 1", Brief: "work-1", ExecutionTarget: wire.ExecutionTargetLocal,
				Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead},
			})
			testutil.FailErr(t, "enqueue job-1", err)
			_, err = rt.Records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "admit-1"}, bp.WorkerID, workerrecords.RoundSpec{
				JobID: "job-1", StartedBy: wire.WorkerRoundStartedByDispatch, ExecutionTarget: "local",
			})
			testutil.FailErr(t, "admit round 1", err)
			claimed, err := rt.Queue.ClaimNext(t.Context(), worker.ClaimRequest{
				ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: wire.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim job-1", err)
			if tc.duringRound != nil {
				tc.duringRound(rt.Topology.CoordinationGate)
			}

			ok, err := rt.Queue.Complete(t.Context(), claimed, wire.WorkerResult{
				Status:     string(wire.WorkerSummaryStatusPartial),
				Provenance: wire.WorkerResultProvenanceCompleteLeg,
				Summary:    "part 1",
				CompletionReport: &wire.WorkerCompletionReport{
					LegStatus: "partial",
					Brief:     "part 1",
				},
			})
			testutil.FailErr(t, "complete job-1 through real checkSettlementAdmission", err)
			if !ok {
				t.Fatal("complete did not commit")
			}

			rounds, err := rt.Records.Rounds(t.Context(), actor, bp.WorkerID)
			testutil.FailErr(t, "list rounds", err)
			if tc.wantNext {
				if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[0].NextRefused != "" {
					t.Fatalf("rounds = %+v, want round 2 admitted", rounds)
				}
			} else {
				if len(rounds) != 1 || rounds[0].NextRound != 0 || rounds[0].NextRefused != tc.wantRefused {
					t.Fatalf("rounds = %+v, want refused=%q", rounds, tc.wantRefused)
				}
			}
		})
	}
}

// Invariant I39 (D5): a workflow run that no longer resolves is refused with
// workflow_stopped rather than returning a retryable error that rolls back
// settlement forever.
func TestCheckSettlementAdmissionUnresolvableRunRefusedWorkflowStopped(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "version_unavailable", err: &runstate.WorkflowVersionUnavailableError{WorkflowID: "wf-1", Version: "1.0.0"}},
		{name: "run_not_found", err: runstate.ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			database := testdbfixture.Open(t, "unresolvable-run-"+tc.name+".db")
			testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
			testdbseed.InsertWorkflowRun(t, database, "run-gone", "parent", testdbseed.DefaultProjectID)
			rt := New(database, nil, worker.WorkersConfig{})
			allowCoordination(rt)
			deps := plantest.Deps(rt.Records)
			deps.Runs = stubWorkflowRuns{err: tc.err}
			rt.Plan = plantest.New(t, deps)
			actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}

			w, err := rt.Records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create-wf"}, workerrecords.WorkerSpec{
				Name: "wf-worker", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
				WorkflowRunID: "run-gone",
			})
			testutil.FailErr(t, "create workflow worker", err)

			ref, err := rt.checkSettlementAdmission(t.Context(), worker.SettlementAdmissionRequest{
				ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkerID: w.WorkerID,
				ScopeMode: workerrecords.ScopeWrite, WorkflowRunID: "run-gone",
			})
			if err != nil || ref != wire.WorkerRoundNextRefusedWorkflowStopped {
				t.Fatalf("unresolvable run = (%q, %v), want (%q, nil)", ref, err, wire.WorkerRoundNextRefusedWorkflowStopped)
			}
		})
	}
}
