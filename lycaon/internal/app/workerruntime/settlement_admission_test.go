package workerruntime

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerstate"
)

func TestClassifyAdmissionRefusal(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantRef workerstate.NextRefusal
		wantErr bool
	}{
		{
			name:    "blueprint_not_found",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "blueprint_not_found"}},
			wantRef: workerstate.RefusalApprovalWithdrawn,
		},
		{
			name:    "plan_not_approved",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "plan_not_approved"}},
			wantRef: workerstate.RefusalApprovalWithdrawn,
		},
		{
			name:    "implement_workflow_not_ready",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "implement_workflow_not_ready"}},
			wantRef: workerstate.RefusalApprovalWithdrawn,
		},
		{
			name:    "workflow_run_not_runnable",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "workflow_run_not_runnable"}},
			wantRef: workerstate.RefusalWorkflowStopped,
		},
		{
			name:    "blueprint_write_path_overlap",
			err:     &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{"reason": "blueprint_write_path_overlap"}},
			wantRef: workerstate.RefusalWriteOverlap,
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
				if err == nil || got != workerstate.RefusalNone {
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
