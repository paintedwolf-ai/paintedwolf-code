package conditions_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
)

func TestToolRequiresProjectRootsDelegatesToToolScope(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "build conditions", err)
	for _, row := range []struct {
		tool  string
		needs bool
	}{
		{"command", true},
		{"write", true},
		{"ask_user", false},
	} {
		got, err := reg.Evaluate("tool_requires_project_roots", conditions.EvalContext{ToolName: row.tool})
		testutil.FailErr(t, "evaluate tool_requires_project_roots", err)
		if got != row.needs {
			t.Fatalf("tool=%q got=%v want=%v", row.tool, got, row.needs)
		}
	}
}
