package watch

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestWatchWithoutStoreReturnsNoReceipt(t *testing.T) {
	deps := ToolDeps{
		ProfileConditions: map[string]map[string]bool{
			toolcontract.CoordinatorProfileID: {ConditionProcessDone: true},
		},
	}
	args := map[string]any{
		"conditions": []any{
			map[string]any{"kind": ConditionProcessDone, "handles": []any{"cmd-1"}},
		},
	}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: toolcontract.CoordinatorProfileID, SessionID: "session"},
	}
	if receipt, err := executeWatchTool(t.Context(), deps, args, tc); err == nil || receipt != "" {
		t.Fatalf("watch without a store: receipt=%q error=%v", receipt, err)
	}
}
