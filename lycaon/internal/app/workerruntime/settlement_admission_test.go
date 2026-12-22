package workerruntime

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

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
