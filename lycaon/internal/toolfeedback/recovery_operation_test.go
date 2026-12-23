package toolfeedback

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestArgumentRecoveryDoesNotChangeTheRequestedOperation(t *testing.T) {
	bp := stockBlockPlane(t)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"read", "command", "write"}))
	for _, rejected := range []*toolrejection.ToolReject{
		{Code: policycode.EditOldStringNotFound, Data: map[string]any{"path": "app.py", "total_lines": 12}},
		{Code: policycode.ToolArgsInvalid, Data: map[string]any{
			"suggested_tool": "command", "reason": "missing content", "argument_schema_tool": "write",
			"missing_required_arguments": `{"missing_required":["content"],"expected_types":{"content":"string"},"received_keys":["path"]}`,
		}},
	} {
		err := bp.RejectObservation(ctx, "write", "implement", nil, rejected)
		refusal, ok := guidance.RefusalFromError(err)
		if !ok || refusal.Code().String() != rejected.Code.String() {
			t.Fatalf("expected %s, got %v", rejected.Code, err)
		}
		if rejected.Code == policycode.ToolArgsInvalid {
			copy := refusal.Copy["fix"] + refusal.Copy["instead"]
			if !strings.Contains(copy, "content") {
				t.Fatalf("schema recovery lost its required argument: %s", copy)
			}
			if strings.Contains(copy, "`command`") {
				t.Fatalf("schema recovery changed operations: %s", copy)
			}
		}
	}
}
