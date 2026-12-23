package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestDirectCommandOperationRejectsBeforeArgumentValidation(t *testing.T) {
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register operation", registry.RegisterOperation("chmod"))
	executor := NewExecutor(nil, registry, "implement")
	reject := executor.validateInvocation(t.Context(), "chmod", "implement", map[string]any{"unexpected": true}, &tools.ToolContext{})
	if reject == nil || reject.Code != policycode.ToolCommandOperation || reject.Data["need"] != "chmod" {
		t.Fatalf("direct operation rejection = %+v", reject)
	}
}
