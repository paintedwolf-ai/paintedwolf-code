package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestDirectCommandOperationRejectsBeforeArgumentValidation(t *testing.T) {
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register operation", registry.RegisterOperation("write"))
	executor := NewExecutor(nil, registry, "implement")
	reject := executor.validateInvocation(t.Context(), "write", "implement", map[string]any{"unexpected": true}, &tools.ToolContext{})
	if reject == nil || reject.Code != policycode.ToolCommandOperation || reject.Data["need"] != "write" {
		t.Fatalf("direct operation rejection = %+v", reject)
	}
}
