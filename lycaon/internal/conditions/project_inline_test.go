package conditions_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
)

// Every catalog-scoped rootless tool is refused at zero roots exactly when the
// call carries an argument outside its rootless set.
func TestRootlessCallsFollowTheCatalogArgumentSet(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "build conditions", err)
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native manifest", err)
	rows := cfg.RootlessCallArgRows()
	if len(rows) == 0 {
		t.Fatal("rootless_call_args is empty")
	}
	const outside = "argument_outside_the_rootless_set"
	for _, row := range rows {
		all := map[string]any{}
		for _, arg := range row.Args {
			all[arg] = "value"
			cases := []struct {
				args  map[string]any
				needs bool
			}{
				{map[string]any{arg: "value"}, false},
				{map[string]any{arg: "value", outside: "value"}, true},
			}
			for _, c := range cases {
				got, err := reg.Evaluate("tool_requires_project_roots", conditions.EvalContext{ToolName: row.Tool, ToolArgs: c.args})
				testutil.FailErr(t, "evaluate rootless call", err)
				if got != c.needs {
					t.Errorf("%s args=%v: requires roots %v, want %v", row.Tool, c.args, got, c.needs)
				}
			}
		}
		got, err := reg.Evaluate("tool_requires_project_roots", conditions.EvalContext{ToolName: row.Tool, ToolArgs: all})
		testutil.FailErr(t, "evaluate rootless call", err)
		if got {
			t.Errorf("%s with every rootless argument requires roots", row.Tool)
		}
	}
}
