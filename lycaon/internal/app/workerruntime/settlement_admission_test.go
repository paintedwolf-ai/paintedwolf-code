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
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type fixedSpendLimits struct{ ceilingUSD float64 }

func (l fixedSpendLimits) Effective(context.Context, *wire.Session) settings.SessionLimits {
	return settings.SessionLimits{SpendCeilingEnabled: true, SessionSpendCeilingUSD: l.ceilingUSD}
}

type fixedSpendCosts struct{ spentUSD float64 }

func (c fixedSpendCosts) Summary(context.Context, wire.CostScope, string, string) (wire.CostSummary, error) {
	return wire.CostSummary{
		EstimatedNanoUsd: int64(c.spentUSD * 1e9),
		EstimateCoverage: wire.CostEstimateCoverageComplete,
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

func TestCheckSettlementAdmission(t *testing.T) {
	database := testdbfixture.Open(t, "settlement-admission.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	rt := New(database, nil, worker.WorkersConfig{})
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
}

func TestClassifyAdmissionRefusal(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantRef wire.WorkerRoundNextRefused
		wantErr bool
	}{
		{
			name:    "blueprint_not_found",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "blueprint_not_found"}},
			wantRef: wire.WorkerRoundNextRefusedApprovalWithdrawn,
		},
		{
			name:    "plan_not_approved",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "plan_not_approved"}},
			wantRef: wire.WorkerRoundNextRefusedApprovalWithdrawn,
		},
		{
			name:    "implement_workflow_not_ready",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "implement_workflow_not_ready"}},
			wantRef: wire.WorkerRoundNextRefusedApprovalWithdrawn,
		},
		{
			name:    "workflow_run_not_runnable",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "workflow_run_not_runnable"}},
			wantRef: wire.WorkerRoundNextRefusedWorkflowStopped,
		},
		{
			name:    "blueprint_write_path_overlap",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "blueprint_write_path_overlap"}},
			wantRef: wire.WorkerRoundNextRefusedWriteOverlap,
		},
		{
			name:    "unknown_reject_reason_returns_error",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "other"}},
			wantErr: true,
		},
		{
			name:    "storage_error_propagates",
			err:     errors.New("database locked"),
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classifyAdmissionRefusal(tc.err)
			if tc.wantErr {
				if err == nil || got != "" {
					t.Fatalf("classifyAdmissionRefusal = (%q, %v), want error", got, err)
				}
				return
			}
			if err != nil || got != tc.wantRef {
				t.Fatalf("classifyAdmissionRefusal = (%q, %v), want (%q, nil)", got, err, tc.wantRef)
			}
		})
	}
}

// Invariant I19: runs real checkSettlementAdmission from inside CompleteJob
// while the completion holds the SQLite writer transaction, exercising both a
// spend limit and a planned worker.
func TestCompleteJobThroughRealCheckSettlementAdmission(t *testing.T) {
	cases := []struct {
		name        string
		spentUSD    float64
		ceilingUSD  float64
		approved    bool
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
